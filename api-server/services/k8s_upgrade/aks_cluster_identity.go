package k8s_upgrade

import (
	"fmt"
	"regexp"
	"strings"

	"nudgebee/services/internal/database"
	"nudgebee/services/security"
)

// The AKS agent reports the cluster's node resource group (the MC_... group
// Azure creates for the nodes) as k8s_provider_resource_group and no
// k8s_provider_cluster_name, but `az aks` commands need the cluster's own
// resource group and name. The linked Azure account's inventory row for the
// cluster (type managedclusters) carries both, plus the node resource group to
// find it by (#41302).

var (
	azureSubscriptionIDRegex = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	// Azure resource group names: letters and digits of any script, underscore,
	// hyphen, period, parentheses. Nothing a shell or shlex treats specially.
	azureResourceGroupRegex = regexp.MustCompile(`^[\p{L}\p{N}_.()-]{1,90}$`)
	aksClusterNameRegex     = regexp.MustCompile(`^[A-Za-z0-9_-]{1,63}$`)
)

// aksClusterRow is the inventory row of one AKS cluster.
type aksClusterRow struct {
	ResourceID string `db:"resourse_id"`
	Name       string `db:"name"`
}

// findAKSClusterByNodeResourceGroup reads the linked Azure account's AKS
// cluster whose node resource group is the one the agent reported. A variable
// so tests can stand in for the database.
var findAKSClusterByNodeResourceGroup = func(cloudAccountID, nodeResourceGroup string) (*aksClusterRow, error) {
	dbm, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return nil, fmt.Errorf("failed to get database manager: %w", err)
	}
	var rows []aksClusterRow
	err = dbm.Db.Select(&rows, `
		SELECT resourse_id, COALESCE(name, '') AS name
		FROM cloud_resourses
		WHERE account = $1::uuid
		  AND cloud_provider = 'Azure'
		  AND type = 'managedclusters'
		  AND is_active = true
		  AND lower(meta::jsonb -> 'properties' ->> 'nodeResourceGroup') = lower($2)
		ORDER BY created_at
		LIMIT 1`, cloudAccountID, nodeResourceGroup)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	return &rows[0], nil
}

// resolveAKSClusterIdentity replaces the agent-reported node resource group with
// the cluster's own, and fills in the cluster name, from the inventory. When no
// inventory row matches, the attributes are left as the agent reported them.
func resolveAKSClusterIdentity(ctx *security.RequestContext, attributes map[string]string) {
	if !strings.EqualFold(attributes["k8s_provider"], "AKS") || attributes["cloud_account_id"] == "" || attributes["k8s_provider_resource_group"] == "" {
		return
	}
	row, err := findAKSClusterByNodeResourceGroup(attributes["cloud_account_id"], attributes["k8s_provider_resource_group"])
	if err != nil {
		ctx.GetLogger().Warn("failed to look up AKS cluster in inventory", "cloud_account_id", attributes["cloud_account_id"], "error", err)
		return
	}
	if row == nil {
		ctx.GetLogger().Info("no inventoried AKS cluster has the reported node resource group",
			"cloud_account_id", attributes["cloud_account_id"], "node_resource_group", attributes["k8s_provider_resource_group"])
		return
	}
	if rg := azureResourceGroupFromID(row.ResourceID); rg != "" {
		attributes["k8s_provider_resource_group"] = rg
	}
	if sub := azureSubscriptionFromID(row.ResourceID); sub != "" {
		attributes[aksSubscriptionAttribute] = sub
	}
	if attributes["k8s_provider_cluster_name"] == "" && row.Name != "" {
		attributes["k8s_provider_cluster_name"] = row.Name
	}
}

// aksSubscriptionAttribute carries the cluster's own subscription, read from its
// inventory resource id, to the node-pool command. It is set here, never by the agent.
const aksSubscriptionAttribute = "aks_cluster_subscription_id"

// azureResourceGroupFromID returns the resource group segment of an ARM id, or "".
func azureResourceGroupFromID(id string) string {
	return armSegment(id, "resourcegroups")
}

// azureSubscriptionFromID returns the subscription segment of an ARM id, or "".
func azureSubscriptionFromID(id string) string {
	return armSegment(id, "subscriptions")
}

func armSegment(id, key string) string {
	parts := strings.Split(id, "/")
	for i := 0; i+1 < len(parts); i++ {
		if strings.EqualFold(parts[i], key) {
			return parts[i+1]
		}
	}
	return ""
}

// aksSubscription is the subscription to run the cluster's `az aks` commands in:
// the cluster's own, from inventory, else what the agent reported.
func aksSubscription(attributes map[string]string) string {
	if sub := attributes[aksSubscriptionAttribute]; sub != "" {
		return sub
	}
	return attributes["k8s_provider_account_number"]
}

// aksNodePoolListCommand builds the node-pool listing. The subscription is
// passed explicitly: the collector's CLI login sets its default subscription
// from the account's whole subscription list, which is not one subscription
// when the account holds several. Every token is validated before it is
// interpolated into the command.
func aksNodePoolListCommand(subscription, resourceGroup, clusterName string) (string, error) {
	if !azureResourceGroupRegex.MatchString(resourceGroup) {
		return "", fmt.Errorf("invalid AKS resource group %q", resourceGroup)
	}
	if !aksClusterNameRegex.MatchString(clusterName) {
		return "", fmt.Errorf("invalid AKS cluster name %q", clusterName)
	}
	cmd := fmt.Sprintf("az aks nodepool list --resource-group %s --cluster-name %s --output json", resourceGroup, clusterName)
	if azureSubscriptionIDRegex.MatchString(subscription) {
		cmd += " --subscription " + subscription
	}
	return cmd, nil
}
