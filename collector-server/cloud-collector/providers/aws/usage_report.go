package aws

import (
	"archive/zip"
	"compress/gzip"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"nudgebee/collector/cloud/common"
	"nudgebee/collector/cloud/providers"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"context"

	"github.com/aws/aws-sdk-go-v2/service/costandusagereportservice"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/samber/lo"
)

// known headers
// identity/LineItemId,identity/TimeInterval,
// bill/InvoiceId,bill/BillingEntity,bill/BillType,bill/PayerAccountId,bill/BillingPeriodStartDate,bill/BillingPeriodEndDate,
// lineItem/UsageAccountId,lineItem/LineItemType,lineItem/UsageStartDate,lineItem/UsageEndDate,lineItem/ProductCode,lineItem/UsageType,lineItem/Operation,lineItem/AvailabilityZone,lineItem/ResourceId,lineItem/UsageAmount,lineItem/NormalizationFactor,lineItem/NormalizedUsageAmount,lineItem/CurrencyCode,lineItem/UnblendedRate,lineItem/UnblendedCost,lineItem/BlendedRate,lineItem/BlendedCost,lineItem/LineItemDescription,lineItem/TaxType,lineItem/LegalEntity,
// product/ProductName,product/SizeFlex,product/abdInstanceClass,product/availability,product/availabilityZone,product/capacitystatus,product/category,product/ciType,product/classicnetworkingsupport,product/clockSpeed,product/contentType,product/currentGeneration,product/databaseEngine,product/dedicatedEbsThroughput,product/deploymentOption,product/description,product/durability,product/ecu,product/endpointType,product/engineCode,product/enhancedNetworkingSupported,product/equivalentondemandsku,product/feeCode,product/feeDescription,product/findingGroup,product/findingSource,product/findingStorage,product/fromLocation,product/fromLocationType,product/fromRegionCode,product/gpuMemory,product/group,product/groupDescription,product/instanceFamily,product/instanceType,product/instanceTypeFamily,product/intelAvx2Available,product/intelAvxAvailable,product/intelTurboAvailable,product/licenseModel,product/location,product/locationType,product/logsDestination,product/marketoption,product/maxIopsBurstPerformance,product/maxIopsvolume,product/maxThroughputvolume,product/maxVolumeSize,product/memory,product/messageDeliveryFrequency,product/messageDeliveryOrder,product/minVolumeSize,product/networkPerformance,product/normalizationSizeFactor,product/operatingSystem,product/operation,product/origin,product/physicalProcessor,product/platopricingtype,product/platostoragetype,product/platousagetype,product/platovolumetype,product/preInstalledSw,product/pricingUnit,product/processorArchitecture,product/processorFeatures,product/productFamily,product/queueType,product/recipient,product/region,product/regionCode,product/servicecode,product/servicename,product/sku,product/standardGroup,product/standardStorage,product/storage,product/storageClass,product/storageMedia,product/storageType,product/tenancy,product/tiertype,product/toLocation,product/toLocationType,product/toRegionCode,product/transferType,product/usagetype,product/vcpu,product/version,product/volumeApiName,product/volumeType,product/vpcnetworkingsupport,
// pricing/LeaseContractLength,pricing/OfferingClass,pricing/PurchaseOption,pricing/RateCode,pricing/RateId,pricing/currency,pricing/publicOnDemandCost,pricing/publicOnDemandRate,pricing/term,pricing/unit,
// reservation/AmortizedUpfrontCostForUsage,reservation/AmortizedUpfrontFeeForBillingPeriod,reservation/EffectiveCost,reservation/EndTime,reservation/ModificationStatus,reservation/NormalizedUnitsPerReservation,reservation/NumberOfReservations,reservation/RecurringFeeForUsage,reservation/ReservationARN,reservation/StartTime,reservation/SubscriptionId,reservation/TotalReservedNormalizedUnits,reservation/TotalReservedUnits,reservation/UnitsPerReservation,reservation/UnusedAmortizedUpfrontFeeForBillingPeriod,reservation/UnusedNormalizedUnitQuantity,reservation/UnusedQuantity,reservation/UnusedRecurringFee,reservation/UpfrontValue,
// savingsPlan/TotalCommitmentToDate,savingsPlan/SavingsPlanARN,savingsPlan/SavingsPlanRate,savingsPlan/UsedCommitment,savingsPlan/SavingsPlanEffectiveCost,savingsPlan/AmortizedUpfrontCommitmentForBillingPeriod,savingsPlan/RecurringCommitmentForBillingPeriod,
// resourceTags/aws:autoscaling:groupName,resourceTags/aws:cloudformation:logical-id,resourceTags/aws:cloudformation:stack-id,resourceTags/aws:cloudformation:stack-name,resourceTags/aws:createdBy,resourceTags/aws:ec2:fleet-id,resourceTags/aws:ec2launchtemplate:id,resourceTags/aws:ec2launchtemplate:version,resourceTags/aws:eks:cluster-name,resourceTags/user:AWS.SSM.AppManager.EKS.Cluster.ARN,resourceTags/user:CSIVolumeName,resourceTags/user:KubernetesCluster,resourceTags/user:Name,resourceTags/user:aws-node-termination-handler/managed,resourceTags/user:cluster.k8s.amazonaws.com/name,resourceTags/user:created_by,resourceTags/user:ebs.csi.aws.com/cluster,resourceTags/user:eks:cluster-name,resourceTags/user:eks:nodegroup-name,resourceTags/user:k8s.io/cluster-autoscaler/enabled,resourceTags/user:k8s.io/cluster-autoscaler/nudgebee-dev,resourceTags/user:karpenter.sh/provisioner-name,resourceTags/user:kubernetes.io/cluster/nudgebee-dev,resourceTags/user:kubernetes.io/created-for/pv/name,resourceTags/user:kubernetes.io/created-for/pvc/name,resourceTags/user:kubernetes.io/created-for/pvc/namespace,resourceTags/user:kubernetes.io/service-name,resourceTags/user:node.k8s.amazonaws.com/instance_id,resourceTags/user:test,resourceTags/user:updated_by,resourceTags/user:velero.io/backup,resourceTags/user:velero.io/pv,resourceTags/user:velero.io/schedule-name,resourceTags/user:velero.io/storage-location

// lowerHeader is header lowercased once per file by the caller; the switch
// matches on it so column names aren't re-lowercased for every row.
func convertToUsageReportItem(header []string, lowerHeader []string, row []string) (providers.UsageReportItem, error) {
	item := providers.UsageReportItem{}
	tags := map[string][]string{}
	for i, value := range row {
		switch lowerHeader[i] {
		case "lineitem/lineitemtype":
			item.CostCategory = providers.UsageReportCostCategory(strings.Clone(value))
		case "lineitem/usagestartdate":
			parsedDate, err := time.Parse("2006-01-02T15:04:05Z", value)
			if err != nil {
				return item, err
			}
			item.StartDate = parsedDate
		case "lineitem/usageenddate":
			parsedDate, err := time.Parse("2006-01-02T15:04:05Z", value)
			if err != nil {
				return item, err
			}
			item.EndDate = parsedDate
		case "lineitem/productcode":
			item.ProductCode = strings.Clone(value)
		case "lineitem/usagetype":
			item.CostSubCategory = strings.Clone(value)
		case "lineitem/operation":
			item.ResourceOperation = strings.Clone(value)
		case "lineitem/resourceid":
			item.ResourceId = strings.Clone(value)
		case "lineitem/unblendedcost":
			data, err := strconv.ParseFloat(value, 64)
			if err == nil {
				item.Cost = data
			}
		case "lineitem/currencycode":
			item.CostCurrency = strings.Clone(value)
		case "lineitem/taxtype":
			item.CostSubCategory = strings.Clone(value)
		case "product/region":
			item.ResourceRegionCode = strings.Clone(value)
		case "product/servicecode":
			item.ProductServiceCode = strings.Clone(value)
		case "product/productfamily":
			item.ResourceType = strings.Clone(value)
		default:
			if value != "" && strings.HasPrefix(header[i], "resourceTags/") {
				tagsSplits := strings.SplitN(header[i], "/", 2)
				tags[tagsSplits[1]] = append(tags[tagsSplits[1]], strings.Clone(value))
			}
		}
	}

	// Normalize cost-line fields: canonicalize known product codes and fill in
	// resourceType/serviceCode defaults that the billing export leaves blank.
	if item.ProductCode == "awskms" {
		item.ProductCode = "AWSKMS"
	}

	if item.ProductServiceCode == "" {
		item.ProductServiceCode = item.ProductCode
	}
	if item.ResourceType == "" {
		item.ResourceType = string(item.CostCategory)
	}

	item.ResourceType = strings.ToLower(strings.ReplaceAll(item.ResourceType, " ", "-"))
	if strings.HasPrefix(item.ResourceId, "arn:aws") {
		parts := strings.Split(item.ResourceId, ":")
		// update existing arns to follow nb format
		// default format results in issues like same arn for different types causing issues
		// example - arn:aws:rds:us-east-1:123456789012:db:main used for different types like instance/cost/data-transfer
		if len(parts) == 7 {
			item.ResourceType = parts[5]
			if item.ResourceId == "" || strings.HasPrefix(item.ResourceId, "arn:aws") {
				item.ResourceId = parts[6]
			}
		} else if len(parts) == 6 {
			if strings.Contains(parts[len(parts)-1], "/") {
				resourceSplits := strings.SplitN(parts[len(parts)-1], "/", 2)
				if len(resourceSplits) == 2 {
					if resourceSplits[0] != "" {
						item.ResourceType = resourceSplits[0]
					}
					item.ResourceId = resourceSplits[1]
				}
			} else {
				item.ResourceId = parts[len(parts)-1]
			}
		}
	}

	// Normalize resource type to canonical form (e.g., "instance" → "compute-instance")
	// so usage-report resources match those created by the API-sync path.
	item.ResourceType = getAwsServiceResourceType(item.ProductCode, item.ResourceType)

	if item.CostSubCategory == "" {
		item.CostSubCategory = item.ResourceType
	}

	item.ResourceTags = tags

	// For Credit/Refund items, preserve original resource for traceability
	// then clear ResourceId so cloud_resource_id becomes NULL in DB
	// (avoids unique constraint violation on spends table)
	if item.CostCategory == "Credit" || item.CostCategory == "Refund" {
		if item.ResourceId != "" {
			tags["nb_credit_source_resource"] = []string{item.ResourceId}
		}
		item.ResourceId = ""
	}

	return item, nil
}

// scanAwsBillingReport parses a CUR CSV and calls fn for each line item, in
// file order.
func scanAwsBillingReport(data io.Reader, fn func(providers.UsageReportItem) error) error {
	reader := csv.NewReader(data)
	headers, err := reader.Read()
	if err != nil {
		return err
	}
	// Reuse the record slice across rows: every value kept from a row is cloned
	// in convertToUsageReportItem. The header must be copied first, or the next
	// Read overwrites it.
	headers = slices.Clone(headers)
	reader.ReuseRecord = true
	lowerHeaders := make([]string, len(headers))
	for i, h := range headers {
		lowerHeaders[i] = strings.ToLower(h)
	}
	for {
		row, err := reader.Read()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		item, err := convertToUsageReportItem(headers, lowerHeaders, row)
		if err != nil {
			return err
		}
		if err := fn(item); err != nil {
			return err
		}
	}
}

// streamAwsBillingReport hands one CUR file's line items to emit in batches of
// providers.UsageReportBatchSize. A DAILY report is streamed row by row, so only
// one batch is held. An HOURLY report has to be rolled up to days across the
// whole file first, so it is parsed whole and then emitted in batches; onboarding
// only accepts DAILY reports (curMatchesIngestionFilter), so that path is a
// fallback, not a memory-bounded one.
func streamAwsBillingReport(data io.Reader, timeUnit string, emit func([]providers.UsageReportItem) error) error {
	if strings.ToUpper(timeUnit) == "HOURLY" {
		items, err := readAwsBillingReport(data, timeUnit)
		if err != nil {
			return err
		}
		for start := 0; start < len(items); start += providers.UsageReportBatchSize {
			if err := emit(items[start:min(start+providers.UsageReportBatchSize, len(items))]); err != nil {
				return err
			}
		}
		return nil
	}
	batch := make([]providers.UsageReportItem, 0, providers.UsageReportBatchSize)
	err := scanAwsBillingReport(data, func(item providers.UsageReportItem) error {
		batch = append(batch, item)
		if len(batch) < providers.UsageReportBatchSize {
			return nil
		}
		if err := emit(batch); err != nil {
			return err
		}
		batch = make([]providers.UsageReportItem, 0, providers.UsageReportBatchSize)
		return nil
	})
	if err != nil {
		return err
	}
	if len(batch) > 0 {
		return emit(batch)
	}
	return nil
}

func readAwsBillingReport(data io.Reader, timeUnit string) ([]providers.UsageReportItem, error) {
	items := []providers.UsageReportItem{}
	err := scanAwsBillingReport(data, func(item providers.UsageReportItem) error {
		items = append(items, item)
		return nil
	})
	if err != nil {
		return items, err
	}

	if strings.ToUpper(timeUnit) == "HOURLY" {
		aggregatedItemsMap := make(map[string]providers.UsageReportItem)

		for i, item := range items {
			// Use UTC for consistent date formatting
			dayStartDate := item.StartDate.UTC().Truncate(24 * time.Hour)
			dayKey := dayStartDate.Format("2006-01-02")

			// Build aggregation key (match key used in updateSpendsFromUsageReport)
			// Ensure region code has a default if empty for consistent keying
			regionCode := item.ResourceRegionCode
			if regionCode == "" {
				regionCode = "global" // Or another consistent default
			}
			aggKey := fmt.Sprintf("%s:%s:%s:%s:%s:%s", item.ProductCode, item.CostCategory, regionCode, item.ResourceType, item.ResourceId, dayKey)

			if existingItem, ok := aggregatedItemsMap[aggKey]; ok {
				// Key exists, aggregate cost
				existingItem.Cost += item.Cost
				aggregatedItemsMap[aggKey] = existingItem
				// Free memory on duplicate items — first occurrence's Tags are kept in the map
				items[i].ResourceTags = nil
			} else {
				// Key doesn't exist, create new aggregated item
				newItem := item                  // Copy base item
				newItem.Cost = item.Cost         // Set initial cost
				newItem.StartDate = dayStartDate // Set StartDate to the beginning of the day
				newItem.EndDate = dayStartDate

				aggregatedItemsMap[aggKey] = newItem
			}
		}
		// Convert map back to slice — old items backing array becomes unreachable for GC
		items = slices.Collect(maps.Values(aggregatedItemsMap))
	}

	return items, nil
}

func getUsageBucketFromCostReport(ctx providers.CloudProviderContext, account providers.Account, reportName string, bucketName string) (string, string, string, string, string, string, string, error) {
	cfg, err := getAwsConfigFromAccount(ctx.GetContext(), account)
	if err != nil {
		ctx.GetLogger().Error("failed to create aws session", "error", err, "accountNumber", account.AccountNumber)
		return "", "", "", "GZIP", "", "", "", err
	}
	svc := costandusagereportservice.NewFromConfig(curServiceConfig(cfg))
	var nextToken *string
	for {
		input := &costandusagereportservice.DescribeReportDefinitionsInput{
			NextToken: nextToken,
		}
		result, err := svc.DescribeReportDefinitions(context.TODO(), input)
		if err != nil {
			ctx.GetLogger().Error("failed to fetch cost report", "error", err, "accountNumber", account.AccountNumber)
			return "", "", "", "GZIP", "", "", "", err
		}
		for _, report := range result.ReportDefinitions {
			if reportName != "" && *report.ReportName != reportName {
				continue
			}
			if bucketName != "" && *report.S3Bucket != bucketName {
				continue
			}
			if report.Format != "textORcsv" {
				continue
			}
			// we only support daily reports for now
			if report.TimeUnit != "DAILY" {
				continue
			}
			return *report.S3Bucket, string(report.S3Region), *report.S3Prefix + "/" + *report.ReportName, string(report.Compression), string(report.ReportVersioning), *report.ReportName, string(report.TimeUnit), nil
		}
		nextToken = result.NextToken
		if nextToken == nil {
			break
		}
	}
	// Enumeration succeeded and simply matched nothing — the account has no
	// usable CUR. That is a supported state (cost is optional at onboarding),
	// not a fault, so flag it as such and let the caller ACK instead of
	// dead-lettering. A DescribeReportDefinitions failure above is a real
	// error and stays one.
	return "", "", "", "GZIP", "", "", "", providers.ErrCostNotConfigured
}

func getS3KeysFromUsageReport(
	s3Svc *s3.Client,
	s3Bucket, pathPrefix, reportVersion string,
	reportName string,
	month time.Month,
	year int,
	timeunit string,
) ([]string, error) {

	s3Keys := []string{}

	if !strings.HasSuffix(pathPrefix, "/") {
		pathPrefix += "/"
	}

	startTime := time.Date(year, month, 1, 0, 0, 0, 0, time.UTC)

	// End date = first day of next month (handles Dec → Jan automatically)
	endTime := startTime.AddDate(0, 1, 0)

	startKey := startTime.Format("20060102")
	endKey := endTime.Format("20060102")

	path := pathPrefix + startKey + "-" + endKey + "/"
	manifestFile := path + fmt.Sprintf("%s-Manifest.json", reportName)

	input := &s3.GetObjectInput{
		Bucket: &s3Bucket,
		Key:    &manifestFile,
	}

	slog.Debug("aws: fetching cost report manifest",
		"bucket", s3Bucket,
		"key", manifestFile,
		"month", month,
		"year", year,
	)

	result, err := s3Svc.GetObject(context.TODO(), input)
	if err != nil {
		var noSuchKey *types.NoSuchKey
		if errors.As(err, &noSuchKey) {
			slog.Warn("aws: cost report manifest not found",
				"bucket", s3Bucket,
				"key", manifestFile,
				"month", month,
				"year", year,
				"hint", "Report may not be configured, generated yet, or check S3 path configuration",
			)
			return s3Keys, nil
		}

		slog.Error("aws: failed to fetch cost report manifest",
			"bucket", s3Bucket,
			"key", manifestFile,
			"error", err,
		)

		return s3Keys, fmt.Errorf(
			"aws: failed to fetch cost report manifest for bucket %q key %q: %w",
			s3Bucket,
			manifestFile,
			err,
		)
	}

	defer func() {
		if err := result.Body.Close(); err != nil {
			slog.Error("aws: unable to close result body",
				"error", err,
				"bucket", s3Bucket,
				"key", manifestFile,
			)
		}
	}()

	bodyData, err := io.ReadAll(result.Body)
	if err != nil {
		return s3Keys, err
	}

	manifest := map[string]any{}
	if err := common.UnmarshalJson(bodyData, &manifest); err != nil {
		return s3Keys, err
	}

	reportKeysRaw, ok := manifest["reportKeys"]
	if !ok {
		return s3Keys, errors.New("unable to find reportKeys in manifest")
	}

	reportKeys, ok := reportKeysRaw.([]any)
	if !ok {
		return s3Keys, errors.New("reportKeys has unexpected type")
	}

	for _, key := range reportKeys {
		if s, ok := key.(string); ok {
			s3Keys = append(s3Keys, s)
		} else {
			slog.Warn("aws: non-string key found in manifest reportKeys, skipping", "key", key)
		}
	}

	return lo.Uniq(s3Keys), nil
}

// resolveCostReportDefinition determines the CUR S3 location and format for an
// account. For auto-registered accounts (org or single) all CUR details are
// pre-populated from the CloudFormation callback and used directly; otherwise it
// falls back to the DescribeReportDefinitions API.
func resolveCostReportDefinition(ctx providers.CloudProviderContext, account providers.Account) (s3Bucket, region, pathPrefix, compression, reportVersion, reportName, timeUnit string, err error) {
	if account.Data != nil {
		accountData := map[string]any{}
		if perr := common.UnmarshalJson([]byte(*account.Data), &accountData); perr != nil {
			ctx.GetLogger().Error("unable to parse accountData", "error", perr)
		}
		if name, ok := accountData["cost_report_name"]; ok {
			reportName = name.(string)
		}
		if bucket, ok := accountData["cost_report_s3_bucket"]; ok {
			s3Bucket = bucket.(string)
		}

		// For auto-registered accounts (org or single), all CUR details are pre-populated
		// from the CF callback. Skip DescribeReportDefinitions API call and use stored values.
		if curSource, ok := accountData["cur_source"]; ok && (curSource == "org_callback" || curSource == "auto_callback") {
			if v, ok := accountData["cost_report_s3_region"]; ok {
				region = v.(string)
			}
			if v, ok := accountData["cost_report_s3_prefix"]; ok {
				pathPrefix = v.(string)
			}
			if v, ok := accountData["cost_report_compression"]; ok {
				compression = v.(string)
			} else {
				compression = "GZIP"
			}
			if v, ok := accountData["cost_report_versioning"]; ok {
				reportVersion = v.(string)
			}
			if v, ok := accountData["cost_report_time_unit"]; ok {
				timeUnit = v.(string)
			}
			ctx.GetLogger().Info("aws: using pre-populated CUR config from org callback",
				"bucket", s3Bucket, "region", region, "prefix", pathPrefix,
				"reportName", reportName, "accountNumber", account.AccountNumber)
		}
	}

	// Capture whether the account carries stored CUR config BEFORE the call
	// below, which overwrites reportName/s3Bucket with its own return values
	// (empty on error) and would otherwise destroy the signal.
	hadStoredCurConfig := reportName != "" || s3Bucket != ""

	// Only call DescribeReportDefinitions if CUR details were not pre-populated
	if region == "" {
		s3Bucket, region, pathPrefix, compression, reportVersion, reportName, timeUnit, err = getUsageBucketFromCostReport(ctx, account, reportName, s3Bucket)
		// An account onboarded without a CUR has no stored report name or
		// bucket, and typically no cur:DescribeReportDefinitions permission
		// either. For that account a permission denial is the steady state we
		// now support, not a fault — so classify it as not-configured and let
		// the queue ACK, rather than dead-lettering one message per day and
		// failing every manual sync with a 500.
		//
		// An account that DOES have stored CUR config and then loses the
		// permission is a genuine regression and stays a hard error.
		if err != nil && !hadStoredCurConfig && isCurAuthorizationDenied(err) {
			err = fmt.Errorf("%w: %w", providers.ErrCostNotConfigured, err)
		}
		if err != nil {
			// Not-configured is expected for accounts onboarded without a CUR
			// and is logged at info; anything else is a genuine failure.
			if errors.Is(err, providers.ErrCostNotConfigured) {
				ctx.GetLogger().Info("aws: no cost report configured for account", "accountNumber", account.AccountNumber)
			} else {
				ctx.GetLogger().Error("unable to find cost report", "error", err)
			}
			return "", "", "", "", "", "", "", err
		}
	}

	if s3Bucket == "" {
		return "", "", "", "", "", "", "", providers.ErrCostNotConfigured
	}

	return s3Bucket, region, pathPrefix, compression, reportVersion, reportName, timeUnit, nil
}

// isCurAuthorizationDenied reports whether err is AWS refusing the call on
// authorization grounds specifically — the shape produced by a role without
// cur:DescribeReportDefinitions.
//
// It borrows IsAWSPermissionError's typed inspection (errors.As over
// smithy.APIError) rather than matching strings, but deliberately narrows the
// result to the two access-denied codes. That helper also treats
// ExpiredTokenException, InvalidClientTokenId and AuthFailure as permission
// errors; those are broken credentials, not an account without cost reporting,
// and classifying them as not-configured would silently swallow a real
// credential failure behind an empty cost page.
// classifyCurReadError maps AWS refusing to read the CUR's S3 objects onto
// ErrCostNotConfigured, which the ETL treats as a supported steady state rather
// than a fault.
//
// Onboarding already accepts an account whose CUR S3 access is missing: the
// validator reports "CUR S3 Bucket Access" under MissingPermissions and still
// returns Success=true. Without this, the runtime disagreed with that decision —
// the spend sync returned a hard error, so /v1/cloud/store_usage answered 500
// ("Sync now" failed), and agentStatusForUsageSync marked the WHOLE agent
// disconnected, putting a red banner over a feature table whose every other row
// read Connected. That is precisely the outcome that function's comment exists to
// prevent, reached by a different route.
//
// A denial is deliberately treated the same whether or not CUR config is stored.
// The stored-config case is not necessarily a regression: onboarding
// auto-discovers a report via cur:DescribeReportDefinitions, so a role that may
// list reports but not read the bucket — an explicit s3:GetObject Deny, say —
// stores config it was never able to use. Either way there is nothing the system
// can do differently, and the reason is not lost: it is wrapped, so it still
// reaches the Spends error column, and the permission audit records it.
//
// A missing object is already benign (NoSuchKey, handled at each read site); this
// closes the gap where a *denied* object was not.
func classifyCurReadError(err error) error {
	if err == nil || errors.Is(err, providers.ErrCostNotConfigured) {
		return err
	}
	if isCurAuthorizationDenied(err) {
		return fmt.Errorf("%w: %w", providers.ErrCostNotConfigured, err)
	}
	return err
}

func isCurAuthorizationDenied(err error) bool {
	// A role that can no longer be assumed fails every cost call with the same
	// AccessDenied code as a refused bucket, because the SDK fetches credentials
	// inside the call. That is a dead credential, not an account without cost
	// reporting: filing it as not-configured kept such accounts showing
	// Connected while nothing was collected from them.
	if _, refused := assumeRoleRefusal(err); refused {
		return false
	}
	_, code, _, ok := IsAWSPermissionError(err)
	if !ok {
		return false
	}
	return code == "AccessDenied" || code == "AccessDeniedException"
}

// discoverAvailableBillingPeriods lists the CUR bucket prefix and returns the
// billing periods (months) that actually have a YYYYMMDD-YYYYMMDD/ folder,
// limited to at most the last maxMonths trailing months (including the current
// month). Folders outside that window or in the future are ignored. On a
// listing error it returns the error; the caller falls back gracefully.
func discoverAvailableBillingPeriods(ctx providers.CloudProviderContext, account providers.Account, maxMonths int) ([]providers.UsageReportPeriod, error) {
	if maxMonths <= 0 {
		return nil, nil
	}

	cfg, err := getAwsConfigFromAccount(ctx.GetContext(), account)
	if err != nil {
		return nil, err
	}

	s3Bucket, region, pathPrefix, _, _, _, _, err := resolveCostReportDefinition(ctx, account)
	if err != nil {
		return nil, err
	}

	if !strings.HasSuffix(pathPrefix, "/") {
		pathPrefix += "/"
	}

	cfg.Region = region
	s3Svc := s3.NewFromConfig(cfg)

	// Oldest month we are willing to backfill (first day of month, maxMonths-1 months back).
	now := time.Now().UTC()
	currentMonthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	oldestAllowed := currentMonthStart.AddDate(0, -(maxMonths - 1), 0)

	delimiter := "/"
	paginator := s3.NewListObjectsV2Paginator(s3Svc, &s3.ListObjectsV2Input{
		Bucket:    &s3Bucket,
		Prefix:    &pathPrefix,
		Delimiter: &delimiter,
	})

	seen := map[string]struct{}{}
	periods := []providers.UsageReportPeriod{}
	for paginator.HasMorePages() {
		page, err := paginator.NextPage(ctx.GetContext())
		if err != nil {
			return nil, fmt.Errorf("aws: failed to list CUR billing periods for bucket %q prefix %q: %w", s3Bucket, pathPrefix, err)
		}
		for _, cp := range page.CommonPrefixes {
			if cp.Prefix == nil {
				continue
			}
			start, ok := parseBillingPeriodStart(*cp.Prefix, pathPrefix)
			if !ok {
				continue
			}
			// Within the trailing window and not in the future.
			if start.Before(oldestAllowed) || start.After(currentMonthStart) {
				continue
			}
			key := start.Format("2006-01")
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			periods = append(periods, providers.UsageReportPeriod{Month: start.Month(), Year: start.Year()})
		}
	}

	slices.SortFunc(periods, func(a, b providers.UsageReportPeriod) int {
		if a.Year != b.Year {
			return a.Year - b.Year
		}
		return int(a.Month) - int(b.Month)
	})

	ctx.GetLogger().Info("aws: discovered CUR billing periods for backfill",
		"bucket", s3Bucket, "prefix", pathPrefix, "count", len(periods), "maxMonths", maxMonths)
	return periods, nil
}

// parseBillingPeriodStart extracts the billing-period start date from a CUR
// folder common-prefix of the form "<pathPrefix>YYYYMMDD-YYYYMMDD/". Returns
// false if the trailing segment does not match the expected legacy CUR layout.
func parseBillingPeriodStart(commonPrefix, pathPrefix string) (time.Time, bool) {
	segment := strings.TrimSuffix(strings.TrimPrefix(commonPrefix, pathPrefix), "/")
	parts := strings.Split(segment, "-")
	if len(parts) != 2 || len(parts[0]) != 8 || len(parts[1]) != 8 {
		return time.Time{}, false
	}
	start, err := time.Parse("20060102", parts[0])
	if err != nil {
		return time.Time{}, false
	}
	return start, true
}

// openCurZipCsv reads a ZIP-compressed CUR file and opens the first .csv in
// it. Every failure is an error: skipping the file would store the month
// without its rows and replace the complete month already stored (#43333).
//
// zip needs random access, so the body is spooled to a temp file rather than
// read into memory: a large account's monthly file is hundreds of MB, and
// several accounts syncing at once ran the shared collector out of memory
// (#44888). The file is removed when the returned reader is closed and on
// every error path. It stays linked while in use so the kubelet's emptyDir
// sizeLimit, which measures the directory, counts it. No size cap: real
// reports are legitimately large.
func openCurZipCsv(ctx providers.CloudProviderContext, body io.Reader) (io.ReadCloser, error) {
	spool, err := os.CreateTemp("", "cur-*.zip")
	if err != nil {
		return nil, fmt.Errorf("create ZIP spool file: %w", err)
	}
	closeSpool := sync.OnceFunc(func() {
		if err := spool.Close(); err != nil {
			ctx.GetLogger().Error("unable to close ZIP spool file", "error", err)
		}
		if err := os.Remove(spool.Name()); err != nil {
			ctx.GetLogger().Error("unable to remove ZIP spool file", "error", err, "file", spool.Name())
		}
	})
	size, err := io.Copy(spool, body)
	if err != nil {
		closeSpool()
		return nil, fmt.Errorf("spool ZIP body: %w", err)
	}
	zipReader, err := zip.NewReader(spool, size)
	if err != nil {
		closeSpool()
		return nil, fmt.Errorf("open ZIP archive: %w", err)
	}
	for _, zf := range zipReader.File {
		if !strings.HasSuffix(strings.ToLower(zf.Name), ".csv") {
			continue
		}
		ctx.GetLogger().Info("Found CSV file in ZIP archive", "zipFileName", zf.Name)
		rc, err := zf.Open()
		if err != nil {
			closeSpool()
			return nil, fmt.Errorf("open %q in ZIP archive: %w", zf.Name, err)
		}
		return &spooledZipEntry{ReadCloser: rc, closeSpool: closeSpool}, nil
	}
	closeSpool()
	return nil, errors.New("no .csv file in ZIP archive")
}

// spooledZipEntry is a ZIP entry reader that also releases the spool file the
// archive is read from.
type spooledZipEntry struct {
	io.ReadCloser
	closeSpool func()
}

func (e *spooledZipEntry) Close() error {
	err := e.ReadCloser.Close()
	e.closeSpool()
	return err
}

func getAwsUsageReport(ctx providers.CloudProviderContext, account providers.Account, month time.Month, year int) (providers.GetUsageReportResponse, error) {
	items := []providers.UsageReportItem{}
	err := streamAwsUsageReport(ctx, account, month, year, func(batch []providers.UsageReportItem) error {
		items = append(items, batch...)
		return nil
	})
	if err != nil {
		return providers.GetUsageReportResponse{}, err
	}
	return providers.GetUsageReportResponse{Items: items, Dates: []time.Time{}}, nil
}

// streamAwsUsageReport reads the month's CUR files in order and hands their line
// items to emit in batches (see streamAwsBillingReport).
func streamAwsUsageReport(ctx providers.CloudProviderContext, account providers.Account, month time.Month, year int, emit func([]providers.UsageReportItem) error) error {
	cfg, err := getAwsConfigFromAccount(ctx.GetContext(), account)
	if err != nil {
		return fmt.Errorf("failed to get AWS config for usage report: %w", err)
	}
	s3Bucket, region, pathPrefix, compression, reportVersion, reportName, timeUnit, err := resolveCostReportDefinition(ctx, account)
	if err != nil {
		return err
	}

	// Get the report from S3
	cfg.Region = region
	s3Svc := s3.NewFromConfig(cfg)

	//search for the report based on path prefix
	s3Keys, err := getS3KeysFromUsageReport(s3Svc, s3Bucket, pathPrefix, reportVersion, reportName, month, year, timeUnit)
	if err != nil {
		ctx.GetLogger().Warn("unable to find cost report", "bucket", s3Bucket, "pathPrefix", pathPrefix)
		return classifyCurReadError(err)
	}

	if len(s3Keys) == 0 {
		ctx.GetLogger().Warn("unable to find cost report", "bucket", s3Bucket, "pathPrefix", pathPrefix)
		return nil
	}

	for _, key := range s3Keys {
		// Wrap each key in an IIFE so that defers fire per-iteration, not when the
		// outer function returns — preventing S3 response bodies from accumulating.
		iterErr := func(key string) error {
			keyWithoutLeadingSlash := strings.TrimPrefix(key, "/")
			input := &s3.GetObjectInput{
				Bucket: &s3Bucket,
				Key:    &keyWithoutLeadingSlash,
			}
			result, err := s3Svc.GetObject(ctx.GetContext(), input)
			if err != nil {
				// Check if error is NoSuchKey - file doesn't exist yet or was removed
				var noSuchKey *types.NoSuchKey
				if errors.As(err, &noSuchKey) {
					// The manifest lists this file, so the month is incomplete
					// without it — AWS is usually mid-way through rewriting the
					// report. Fail the run so the stored month is kept (#43333).
					ctx.GetLogger().Warn("aws: cost report file listed in manifest not found, failing the report",
						"bucket", s3Bucket,
						"key", key,
						"hint", "AWS may be regenerating the report; the next run retries")
					return fmt.Errorf("%w: aws cost report file %q is listed in the manifest but missing: %w",
						providers.ErrCostFetchFailedCredentialOK, key, err)
				}
				// For other S3 errors (permissions, etc), return the error
				ctx.GetLogger().Error("failed to fetch cost report", "error", err, "bucket", s3Bucket, "key", key)
				return err
			}
			defer func() {
				if err := result.Body.Close(); err != nil {
					ctx.GetLogger().Error("unable to close result body", "error", err)
				}
			}()
			var stream io.Reader
			switch compression {
			case "GZIP":
				gzr, err := gzip.NewReader(result.Body)
				if err != nil {
					ctx.GetLogger().Error("failed to decompress cost report", "error", err, "bucket", s3Bucket, "key", key)
					return err
				}
				stream = gzr
			case "ZIP":
				csv, err := openCurZipCsv(ctx, result.Body)
				if err != nil {
					ctx.GetLogger().Error("failed to read ZIP cost report", "error", err, "bucket", s3Bucket, "key", key)
					return fmt.Errorf("%w: aws cost report file %q: %w", providers.ErrCostFetchFailedCredentialOK, key, err)
				}
				stream = csv
			}

			if stream == nil {
				return errors.New("unable to find cost report")
			}

			streamCloser, ok := stream.(io.ReadCloser)
			if !ok {
				streamCloser = io.NopCloser(stream)
			}
			defer func() {
				if err := streamCloser.Close(); err != nil {
					ctx.GetLogger().Error("unable to close streamCloser", "error", err)
				}
			}()

			if err := streamAwsBillingReport(stream, timeUnit, emit); err != nil {
				ctx.GetLogger().Error("failed to process cost report", "error", err, "bucket", s3Bucket, "key", key)
				return err
			}
			return nil
		}(key)
		if iterErr != nil {
			return classifyCurReadError(iterErr)
		}
	}

	return nil
}
