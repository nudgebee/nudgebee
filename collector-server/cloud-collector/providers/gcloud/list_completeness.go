package gcloud

import (
	"fmt"
	"nudgebee/collector/cloud/providers"
)

// swallowGCPListError reports whether a failed list call is one the lister turns
// into a shorter list (permission denied, API disabled, not found, invalid), and
// marks the crawl incomplete when it is. Such a list did not observe the
// resources it failed to read, so the caller must not archive off its absence.
func swallowGCPListError(ctx providers.CloudProviderContext, err error) bool {
	if !isGCPPermissionOrNotFoundError(err) {
		return false
	}
	markGCPListIncomplete(ctx, err)
	return true
}

// markGCPListIncomplete marks the crawl incomplete for a list error the lister
// logs and continues past.
func markGCPListIncomplete(ctx providers.CloudProviderContext, err error) {
	reason := "gcp list failed"
	if info := GetGCPAuditInfo(ctx.GetContext()); info != nil {
		reason = fmt.Sprintf("gcp list failed (%s)", info.ServiceName)
	}
	providers.MarkCrawlIncomplete(ctx.GetContext(), fmt.Sprintf("%s: %v", reason, err))
}
