package sources

import (
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"nudgebee/services/cloud"
	"nudgebee/services/internal/database"
	"nudgebee/services/security"
	"strings"
)

// GetResourceIDFromARN extracts the resource ID from an AWS ARN.
// ARN formats vary by AWS service:
//   - arn:partition:service:region:account-id:resource-type/resource-id
//   - arn:partition:service:region:account-id:resource-type:resource-id
//   - arn:partition:service:region:account-id:resource-id
//
// Examples:
//   - arn:aws:ec2:us-east-1:123456789012:instance/i-1234567890abcdef0 -> i-1234567890abcdef0
//   - arn:aws:rds:us-east-1:123456789012:db:my-database -> my-database
//   - arn:aws:s3:::my-bucket -> my-bucket
//   - arn:aws:elasticloadbalancing:us-east-1:123456789012:loadbalancer/app/my-lb/50dc6c495c0c9188 -> my-lb/50dc6c495c0c9188
func GetResourceIDFromARN(arn string) string {
	if arn == "" {
		return ""
	}

	// Split ARN by colons
	parts := strings.Split(arn, ":")

	// ARN must have at least 6 parts: arn:partition:service:region:account-id:resource
	if len(parts) < 6 {
		return ""
	}

	// The resource part is everything after the 5th colon
	// This could be "resource-type/resource-id" or "resource-type:resource-id" or just "resource-id"
	resourcePart := strings.Join(parts[5:], ":")

	// Handle different resource formats:

	// Case 1: resource-type/resource-id (e.g., instance/i-12345)
	if slashIndex := strings.Index(resourcePart, "/"); slashIndex != -1 {
		resourceID := resourcePart[slashIndex+1:]
		return resourceID
	}

	// Case 2: resource-type:resource-id (e.g., db:my-database)
	if colonIndex := strings.Index(resourcePart, ":"); colonIndex != -1 {
		resourceID := resourcePart[colonIndex+1:]
		return resourceID
	}

	// Case 3: just resource-id (e.g., S3 buckets)
	return resourcePart
}

// GetResourceTypeFromARN extracts the resource type from an AWS ARN.
// Returns the resource type portion of the ARN, or empty string if not found.
//
// Examples:
//   - arn:aws:ec2:us-east-1:123456789012:instance/i-1234567890abcdef0 -> instance
//   - arn:aws:rds:us-east-1:123456789012:db:my-database -> db
//   - arn:aws:s3:::my-bucket -> (empty - S3 buckets don't have a resource type prefix)
func GetResourceTypeFromARN(arn string) string {
	if arn == "" {
		return ""
	}

	// Split ARN by colons
	parts := strings.Split(arn, ":")

	// ARN must have at least 6 parts
	if len(parts) < 6 {
		return ""
	}

	// The resource part is everything after the 5th colon
	resourcePart := strings.Join(parts[5:], ":")

	// Handle different resource formats:

	// Case 1: resource-type/resource-id
	if slashIndex := strings.Index(resourcePart, "/"); slashIndex != -1 {
		return resourcePart[:slashIndex]
	}

	// Case 2: resource-type:resource-id
	if colonIndex := strings.Index(resourcePart, ":"); colonIndex != -1 {
		return resourcePart[:colonIndex]
	}

	// Case 3: just resource-id (no type prefix)
	return ""
}

// GetServiceFromARN extracts the AWS service name from an ARN.
// Returns the service portion of the ARN (3rd component), or empty string if not found.
//
// Examples:
//   - arn:aws:ec2:us-east-1:123456789012:instance/i-1234567890abcdef0 -> ec2
//   - arn:aws:rds:us-east-1:123456789012:db:my-database -> rds
//   - arn:aws:s3:::my-bucket -> s3
func GetServiceFromARN(arn string) string {
	if arn == "" {
		return ""
	}

	parts := strings.Split(arn, ":")
	if len(parts) < 3 {
		return ""
	}

	return parts[2]
}

// GetRegionFromARN extracts the AWS region from an ARN.
// Returns the region portion of the ARN (4th component), or empty string if not found.
// Note: Some ARNs (like S3) may not have a region.
//
// Examples:
//   - arn:aws:ec2:us-east-1:123456789012:instance/i-1234567890abcdef0 -> us-east-1
//   - arn:aws:s3:::my-bucket -> (empty - S3 is global)
func GetRegionFromARN(arn string) string {
	if arn == "" {
		return ""
	}

	parts := strings.Split(arn, ":")
	if len(parts) < 4 {
		return ""
	}

	return parts[3]
}

// GetAccountIDFromARN extracts the AWS account ID from an ARN.
// Returns the account ID portion of the ARN (5th component), or empty string if not found.
// Note: Some ARNs (like S3) may not have an account ID.
//
// Examples:
//   - arn:aws:ec2:us-east-1:123456789012:instance/i-1234567890abcdef0 -> 123456789012
//   - arn:aws:s3:::my-bucket -> (empty - S3 doesn't include account ID)
func GetAccountIDFromARN(arn string) string {
	if arn == "" {
		return ""
	}

	parts := strings.Split(arn, ":")
	if len(parts) < 5 {
		return ""
	}

	return parts[4]
}

// GetCloudAccountAttributes retrieves cloud account attributes from the database.
// It queries the cloud_account_attrs table for k8s-related attributes and optionally
// looks up the cloud account ID if k8s_provider_account_number is present.
//
// Returns a map of attribute names to values, including:
//   - k8s_provider: The Kubernetes provider (e.g., eks, aks, gke)
//   - k8s_provider_account_number: The cloud provider account number
//   - k8s_provider_cluster_name: The cluster name
//   - cloud_account_id: The internal cloud account ID (added only if an active account with that
//     account_number exists in the same tenant)
func GetCloudAccountAttributes(ctx *security.RequestContext, accountID string) (map[string]string, error) {
	databaseManager, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return nil, fmt.Errorf("failed to get database manager: %w", err)
	}

	query := `
		select
			name,
			value
		from
			cloud_account_attrs
		where
			cloud_account_id = $1
			and name in (
				'k8s_provider',
				'k8s_provider_account_number',
				'k8s_provider_cluster_name'
			)
	`

	rows, err := databaseManager.Db.Queryx(query, accountID)
	if err != nil {
		return nil, fmt.Errorf("failed to query cloud account attributes: %w", err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			ctx.GetLogger().Error("Failed to close attribute rows", "error", err)
		}
	}()

	attributes := make(map[string]string)
	for rows.Next() {
		var name, value string
		err := rows.Scan(&name, &value)
		if err != nil {
			return nil, fmt.Errorf("failed to scan cloud account attribute: %w", err)
		}
		attributes[name] = value
	}

	if accountNumber, exists := attributes["k8s_provider_account_number"]; exists && accountNumber != "" {
		// account_number is not unique across tenants; pin the lookup to the
		// tenant that owns the k8s account being enriched.
		cloudAccountQuery := `select ca.id from cloud_accounts ca where ` + cloud.K8sProviderAccountMatchSQL("ca", "$1") + `
			and ca.status = 'active'
			and ca.tenant = (select tenant from cloud_accounts where id = $2::uuid)
			order by ca.created_at
			limit 1`

		var cloudAccountID string
		err := databaseManager.Db.QueryRowx(cloudAccountQuery, accountNumber, accountID).Scan(&cloudAccountID)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			// The cloud account isn't connected for this tenant: keep the other
			// attributes and just omit cloud_account_id.
			return attributes, nil
		case err != nil:
			return nil, fmt.Errorf("failed to query cloud account ID for account_number %s: %w", accountNumber, err)
		}

		attributes["cloud_account_id"] = cloudAccountID
	}

	return attributes, nil
}

// IsELBv2LoadBalancerARN reports whether arn is an Application/Network/Gateway
// load-balancer ARN (i.e., addressable via `aws elbv2`). Classic LB ARNs have
// the shape `…:loadbalancer/<name>` (no type segment) and must go through the
// v1 `aws elb` API — sending them to `aws elbv2 describe-target-groups` always
// fails with ValidationError.
func IsELBv2LoadBalancerARN(arn string) bool {
	return strings.Contains(arn, ":loadbalancer/app/") ||
		strings.Contains(arn, ":loadbalancer/net/") ||
		strings.Contains(arn, ":loadbalancer/gwy/")
}

// ExtractEndpointAddress reads a connection endpoint that some cloud APIs return
// as a bare string and others as {"Address": "...", "Port": ...}. Shared by AWS
// (cache/db endpoints) and reachable from the per-cloud subpackages.
func ExtractEndpointAddress(v interface{}) string {
	switch val := v.(type) {
	case string:
		return val
	case map[string]interface{}:
		if addr, ok := val["Address"].(string); ok {
			return addr
		}
	}
	return ""
}

// TruncateString truncates s to maxLen characters, appending "..." when cut.
// Shared by AWS and GCP (CLI-response logging).
func TruncateString(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}

// ExtractCLIOutput extracts the JSON string payload from a cloud-collector CLI
// response, which may carry it under "data", "output", or "result". Shared by the
// Azure source and the Azure private-DNS enricher.
func ExtractCLIOutput(resp map[string]any) string {
	if dataStr, ok := resp["data"].(string); ok && dataStr != "" {
		return dataStr
	}
	if outputStr, ok := resp["output"].(string); ok && outputStr != "" {
		return outputStr
	}
	if resultStr, ok := resp["result"].(string); ok && resultStr != "" {
		return resultStr
	}
	return ""
}

// RepoURIHost returns the host portion of a container-registry repository URI of
// the form `<account>.dkr.ecr.<region>.amazonaws.com/<repo>` (or
// `public.ecr.aws/...`, GCP Artifact Registry, etc.). Returns "" for unparseable
// inputs. Providers sometimes emit the URI without a scheme; url.Parse accepts
// that and treats the whole thing as a path, so we patch in `https://` when
// missing. Shared by AWS and GCP.
func RepoURIHost(uri string) string {
	uri = strings.TrimSpace(uri)
	if uri == "" {
		return ""
	}
	if !strings.Contains(uri, "://") {
		uri = "https://" + uri
	}
	parsed, err := url.Parse(uri)
	if err != nil || parsed.Host == "" {
		return ""
	}
	return parsed.Host
}
