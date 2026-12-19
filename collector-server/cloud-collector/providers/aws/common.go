package aws

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"nudgebee/collector/cloud/common"
	"nudgebee/collector/cloud/providers"
	"os"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go"
)

// isRegionEndpointMissing reports whether err is a DNS NXDOMAIN from the AWS
// SDK transport, indicating that the service has no endpoint in the target
// region (e.g. SES in ap-east-2, DirectConnect in me-south-1). DescribeRegions
// returns every region the account opted into, even ones where a given service
// doesn't ship — those calls fail at the DNS layer and should be skipped, not
// surfaced as feature sync failures.
func isRegionEndpointMissing(err error) bool {
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return dnsErr.IsNotFound
	}
	return false
}

// isRegionUnreachable reports whether err is a connection-establishment failure
// to a regional endpoint — a dial-phase timeout, connection refused, or
// no-route-to-host. DescribeRegions returns every region the account opted into,
// including ones the collector's network egress can't actually reach (e.g. a
// far opt-in region like me-south-1 that resolves via DNS but whose TCP endpoint
// is unroutable from the cluster). The SDK retries before surfacing the error,
// so a dial failure here is persistent, not a blip. Such a region should be
// skipped — it can't be fixed from the account config and must not poison the
// whole resources feature with a sync error. A mid-request timeout against a
// reachable-but-slow region is NOT a dial-phase failure and still surfaces.
func isRegionUnreachable(err error) bool {
	// A failed DNS lookup means the endpoint could not be resolved from here, which
	// says nothing about what exists in the region. It must be skipped like a failed
	// dial rather than counted as an observed empty region.
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return true
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return opErr.Op == "dial"
	}
	return false
}

// isGatewayFailureWithoutRequestID reports whether err is a 5xx response that did
// not come from AWS. Every AWS API response carries a request id; a 5xx without one
// (an HTML 504 page, say) was produced by something between the collector and the
// regional endpoint. It is the same condition as a failed dial — the region cannot
// be reached — seen from a network path where a gateway answers on the region's
// behalf, after the SDK has retried it (~30s per attempt). A 5xx from AWS itself
// has a request id and is handled by isAWSServerError.
func isGatewayFailureWithoutRequestID(err error) bool {
	var respErr *awshttp.ResponseError
	if !errors.As(err, &respErr) {
		return false
	}
	if respErr.HTTPStatusCode() < 500 || respErr.ServiceRequestID() != "" {
		return false
	}
	// An AWS error code means AWS answered, whatever the headers say.
	var apiErr smithy.APIError
	return !errors.As(err, &apiErr) || apiErr.ErrorCode() == ""
}

// isAWSServerError reports whether err is a 5xx response, still failing after the
// SDK's retries. It is AWS failing in that region — nothing the account owner or
// the collector can fix — so the region is skipped this sync instead of failing the
// whole feature. Direct Connect DescribeConnections in me-central-1 answers 500
// DirectConnectServerException every day for accounts that use neither.
func isAWSServerError(err error) bool {
	var respErr *awshttp.ResponseError
	return errors.As(err, &respErr) && respErr.HTTPStatusCode() >= 500
}

// isServiceUnavailableInRegion reports whether err is an API-level rejection that
// means the service has no functional endpoint in the target region, even though
// DNS resolved and the TCP connection succeeded. DescribeRegions returns every
// opted-in region, including ones where a service ships only a stub endpoint that
// rejects the operation — e.g. SES ListIdentities returns HTTP 400 "InvalidAction"
// in far opt-in regions like eu-south-2 where SES isn't offered. Like
// isRegionEndpointMissing, such a region should be skipped rather than poisoning
// the whole feature sync: the account cannot own resources for a service the
// region doesn't serve. Scoped tightly to the "service not here" error codes so a
// genuine malformed request (which fails in every region, primaries included) is
// still surfaced.
func isServiceUnavailableInRegion(err error) bool {
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode() {
		case "InvalidAction", "UnknownOperationException", "UnknownOperation":
			return true
		}
		return strings.Contains(strings.ToLower(apiErr.ErrorMessage()), "is not supported in this region")
	}
	return false
}

// isRegionDisabled reports whether err is the auth-layer rejection AWS returns
// when calling into a region that is not enabled (opted in) for the account:
// IAM data and global-endpoint STS tokens are not propagated to disabled
// opt-in regions, so calls fail fast with a token/subscription error rather
// than a network error. Every mature multi-account scanner (CloudQuery,
// Cartography, Fix Inventory) skips this class per region. Scoped to the
// canonical disabled-region codes — plain AccessDenied is NOT included, since
// a permissions gap must still surface as a real error.
func isRegionDisabled(err error) bool {
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode() {
		case "InvalidClientTokenId", "UnrecognizedClientException", "AuthFailure",
			"OptInRequired", "SubscriptionRequiredException":
			return true
		}
	}
	return false
}

// isThrottleError reports whether err is an API-level rate-limit rejection —
// HTTP 429, or an AWS throttle error code. Unlike the three region-skip guards
// above, the endpoint here resolved, connected, and answered; it just
// rate-limited us. That means a 429 slips past isRegionEndpointMissing,
// isServiceUnavailableInRegion, and isRegionUnreachable and would otherwise
// surface as a hard fetch error that poisons the whole resources feature sync
// (connection_status.resources.err) and pages "Feature Sync Errors". Throttling
// is transient — the AWS SDK has already exhausted its own retries by the time
// this reaches us, but a later sync cycle succeeds — so the region is skipped
// this cycle rather than surfaced. Matched by HTTP status via the
// HTTPStatusCode() interface (satisfied by both smithy-go and aws-sdk
// ResponseError wrappers) and by the canonical AWS throttle error codes for
// services that answer with a throttle code but no 429.
func isThrottleError(err error) bool {
	var httpStatus interface{ HTTPStatusCode() int }
	if errors.As(err, &httpStatus) && httpStatus.HTTPStatusCode() == 429 {
		return true
	}
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode() {
		case "Throttling", "ThrottlingException", "ThrottledException",
			"TooManyRequestsException", "RequestThrottled", "RequestThrottledException",
			"RequestLimitExceeded", "ProvisionedThroughputExceededException",
			"SlowDown", "EC2ThrottledException":
			return true
		}
	}
	return false
}

// GetAwsConfigFromAccount creates an AWS config for the given account, handling
// static credentials, cross-account role assumption, and profile-based auth.
func GetAwsConfigFromAccount(ctx context.Context, account providers.Account) (aws.Config, error) {
	return getAwsConfigFromAccount(ctx, account)
}

// collectorHTTPClient is shared by every AWS config built from account
// credentials. The SDK's default 30s dial timeout, multiplied by the 5 retry
// attempts configured below, lets a single unroutable regional endpoint (an
// opted-in far region the cluster's egress can't reach, surfacing as
// "StatusCode: 0") burn ~2m45s per API call — enough to blow the post-report
// sync budget for multi-region accounts. AWS endpoints establish connections
// in well under a second, so 5s is generous; a transiently slow dial still
// gets the retryer's remaining attempts. One shared instance so all service
// clients reuse a single connection pool.
var collectorHTTPClient = awshttp.NewBuildableClient().WithDialerOptions(func(d *net.Dialer) {
	d.Timeout = 5 * time.Second
})

func getAwsConfigFromAccount(ctx context.Context, account providers.Account) (aws.Config, error) {
	region := "us-east-1"
	if account.Region != nil {
		region = *account.Region
	}

	opts := []func(*config.LoadOptions) error{
		config.WithRegion(region),
		// Standard mode with a raised attempt ceiling: exponential backoff +
		// jitter rides out brief 429 throttling in low-quota opt-in regions, and
		// errors that still surface are handled by isThrottleError. Adaptive mode
		// was tried here but its client-side rate limiter is explicitly
		// anti-recommended by AWS for multi-tenant use, and because this config
		// is rebuilt per call the limiter's state never survived across calls
		// anyway — it could only delay first attempts, never learn.
		config.WithRetryMode(aws.RetryModeStandard),
		config.WithRetryMaxAttempts(5),
		// Bound the connection-establishment phase; see collectorHTTPClient.
		config.WithHTTPClient(collectorHTTPClient),
	}

	// Allow AWS profile to be configured via environment variable
	// Falls back to default profile if not set
	if profile := os.Getenv("AWS_PROFILE"); profile != "" {
		opts = append(opts, config.WithSharedConfigProfile(profile))
	} else if profile := os.Getenv("CLOUD_COLLECTOR_AWS_PROFILE"); profile != "" {
		// Also support a cloud-collector specific env var to avoid conflicts
		opts = append(opts, config.WithSharedConfigProfile(profile))
	}

	if account.AccessKey != nil && account.AccessSecret != nil && *account.AccessSecret != "" {
		decryptedAccessSecret, err := common.Decrypt(*account.AccessSecret)
		if err != nil {
			return aws.Config{}, err
		}
		creds := credentials.NewStaticCredentialsProvider(*account.AccessKey, decryptedAccessSecret, "")
		opts = append(opts, config.WithCredentialsProvider(creds))
	} else if account.AssumeRole != nil {
		baseCfg, err := config.LoadDefaultConfig(ctx, opts...)
		if err != nil {
			return aws.Config{}, err
		}
		stsClient := sts.NewFromConfig(baseCfg)
		assumeRoleProvider := stscreds.NewAssumeRoleProvider(stsClient, *account.AssumeRole, func(o *stscreds.AssumeRoleOptions) {
			o.RoleSessionName = "nudgebee-cloud-collector"
			// Must match what the onboarding validator sends
			// (buildAWSConfigForValidation). A trust policy carrying an
			// sts:ExternalId condition rejects a call that omits it, so
			// dropping it here made accounts validate green and then fail
			// every sync with AccessDenied.
			if account.ExternalId != nil {
				if extID := strings.TrimSpace(*account.ExternalId); extID != "" {
					o.ExternalID = aws.String(extID)
				}
			}
		})
		opts = append(opts, config.WithCredentialsProvider(aws.NewCredentialsCache(assumeRoleProvider)))
	}

	cfg, err := config.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return aws.Config{}, err
	}

	// Attach permission audit middleware if audit context is present
	if info := getPermAuditInfo(ctx); info != nil {
		cfg.APIOptions = append(cfg.APIOptions, addPermissionAuditMiddleware(info))
	}

	return cfg, nil
}

// curServiceConfig returns cfg with its region forced to us-east-1 — the
// only region the Cost & Usage Report API (costandusagereportservice) is
// hosted in, regardless of the account's configured operating region.
// Without this, accounts outside us-east-1 fail CUR discovery with a DNS
// lookup error against a nonexistent regional endpoint (e.g.
// cur.eu-west-1.amazonaws.com). Mirrors the identical override already
// applied in common/cloud_credential_validator_aws.go's buildAWSConfigForValidation.
func curServiceConfig(cfg aws.Config) aws.Config {
	curCfg := cfg.Copy()
	curCfg.Region = "us-east-1"
	return curCfg
}

func isPublicSubnet(ctx context.Context, cfg aws.Config, subnetId string) bool {
	client := ec2.NewFromConfig(cfg)
	input := &ec2.DescribeSubnetsInput{
		SubnetIds: []string{subnetId},
	}
	result, err := client.DescribeSubnets(ctx, input)
	if err != nil {
		return false
	}
	if len(result.Subnets) == 0 {
		return false
	}
	return aws.ToBool(result.Subnets[0].MapPublicIpOnLaunch)
}

func structToMap(v any) map[string]any {
	data, err := json.Marshal(v)
	if err != nil {
		slog.Warn("structToMap: marshal failed", "error", err, "type", fmt.Sprintf("%T", v))
		return map[string]any{}
	}
	if len(data) == 0 || string(data) == "null" {
		return map[string]any{}
	}
	var result map[string]any
	if err := json.Unmarshal(data, &result); err != nil {
		slog.Warn("structToMap: unmarshal failed", "error", err, "type", fmt.Sprintf("%T", v))
		return map[string]any{}
	}
	return result
}

const (
	ServiceNameCloudTrail       = "AWSCloudTrail"
	ServiceNameCloudWatch       = "AmazonCloudWatch"
	ServiceNameCodeArtifact     = "AWSCodeArtifact"
	ServiceNameEc2              = "AmazonEC2"
	ServiceNameECRPublic        = "AmazonECRPublic"
	ServiceNameECR              = "AmazonECR"
	ServiceNameEKS              = "AmazonEKS"
	ServiceNameELB              = "AWSELB"
	ServiceNameKMS              = "AWSKMS"
	ServiceNameLambda           = "AWSLambda"
	ServiceNameRDS              = "AmazonRDS"
	ServiceNameS3               = "AmazonS3"
	ServiceNameSecretsManager   = "AWSSecretsManager"
	ServiceNameSES              = "AmazonSES"
	ServiceNameSNS              = "AmazonSNS"
	ServiceNameSQS              = "AWSQueueService"
	ServiceNameVPC              = "AmazonVPC"
	ServiceNameElastiCache      = "AmazonElastiCache"
	ServiceNameSecurityHub      = "AWSSecurityHub"
	ServiceNameMSK              = "AmazonMSK"
	ServiceNameCloudFormation   = "AWSCloudFormation"
	ServiceNameAutoScaling      = "AutoScaling"
	ServiceNameCFM              = "AWSCFM"
	ServiceNameIAM              = "AWSIAM"
	ServiceNameRoute53          = "AmazonRoute53"
	ServiceNameEventBridge      = "AmazonEventBridge"
	ServiceNameQ                = "AmazonQ"
	ServiceNameSSM              = "AWSSSM"
	ServiceNameGlue             = "AWSGlue"
	ServiceNameCloudShell       = "AWSCloudShell"
	ServiceNameMigrationHub     = "AWSMigrationHubRefactorSpaces"
	ServiceNameLocationService  = "AmazonLocationService"
	ServiceNameSavingPlan       = "ComputeSavingsPlans"
	ServiceNameRedshift         = "AmazonRedshift"
	ServiceNameDataTransfer     = "AWSDataTransfer"
	ServiceNameBackup           = "AWSBackup"
	ServiceNameBedrock          = "AmazonBedrock"
	ServiceNameEFS              = "AmazonEFS"
	ServiceNameFSx              = "AmazonFSx"
	ServiceNameES               = "AmazonES"
	ServiceNameSageMaker        = "AmazonSageMaker"
	ServiceNameCloudFront       = "AmazonCloudFront"
	ServiceNameECS              = "AmazonECS"
	ServiceNameFargate          = "AWSFargate"
	ServiceNameDynamoDB         = "AmazonDynamoDB"
	ServiceNameGuardDuty        = "AmazonGuardDuty"
	ServiceNameXray             = "AWSXRay"
	ServiceNameElasticBeanstalk = "AWSElasticBeanstalk"
	ServiceNameStepFunctions    = "AWSStepFunctions"
	ServiceNameDirectConnect    = "AWSDirectConnect"
	ServiceNameWAF              = "AWSWAF"
	ServiceNameInspector        = "AmazonInspector"
	ServiceNameConfig           = "AWSConfig"
	ServiceNameSystemsManager   = "AWSSystemsManager"
	ServiceNameRoute53Domains   = "AmazonRoute53Domains"
)

var serviceResourceTypeMap = map[string]map[string]string{
	ServiceNameCloudTrail:     {"trail": "trail", "eventdatastore": "eventdatastore"},
	ServiceNameCloudWatch:     {"alarm": "alarm", "log-group": "log-group", "metric": "metric", "dashboard": "dashboard"},
	ServiceNameCodeArtifact:   {"repository": "repository"},
	ServiceNameEc2:            {"compute-instance": "compute-instance", "instance": "compute-instance", "subnet": "subnect", "vpc": "vpc", "security_group": "security_group", "key_pair": "key_pair", "snapshot": "snapshot", "volume": "storage", "storage": "storage", "networkinterface": "network-interface", "network-interface": "network-interface"},
	ServiceNameECRPublic:      {"repository": "repository"},
	ServiceNameECR:            {"repository": "repository"},
	ServiceNameEKS:            {"cluster": "cluster"},
	ServiceNameELB:            {"load_balancer": "loadbalancer", "loadbalancer": "loadbalancer", "application_loadbalancer": "application_loadbalancer", "network_loadbalancer": "network_loadbalancer", "gateway_loadbalancer": "gateway_loadbalancer"},
	ServiceNameKMS:            {"key": "key"},
	ServiceNameLambda:         {"function": "function"},
	ServiceNameRDS:            {"instance": "db", "db": "db"},
	ServiceNameS3:             {"bucket": "storage", "storage": "storage"},
	ServiceNameSecretsManager: {"secret": "secret"},
	ServiceNameSES:            {"email": "email", "identity": "identity", "configuration": "configuration"},
	ServiceNameSNS:            {"topic": "topic"},
	ServiceNameSQS:            {"queue": "queue"},
	ServiceNameVPC:            {"subnet": "subnet", "vpc": "vpc", "security_group": "security_group"},
	ServiceNameElastiCache:    {"cluster": "cluster"},
	ServiceNameMSK:            {"cluster": "cluster"},
	ServiceNameECS:            {"cluster": "cluster", "service": "service", "task": "task"},
	ServiceNameFargate:        {"service": "service", "task": "task"},
}

func getAwsServiceResourceType(serviceName string, resourceType string) string {
	if resourceTypeMap, ok := serviceResourceTypeMap[serviceName]; ok {
		if resourceType, ok := resourceTypeMap[resourceType]; ok {
			return resourceType
		}
	}
	return resourceType
}

// averageFloat64 calculates the average of a slice of float64 values.
// Returns 0 if the slice is empty.
func averageFloat64(values []float64) float64 {
	if len(values) == 0 {
		return 0
	}
	sum := 0.0
	for _, v := range values {
		sum += v
	}
	return sum / float64(len(values))
}
