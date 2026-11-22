package observability

import (
	"context"
	"fmt"
	"time"

	"nudgebee/services/eventrule/playbooks"
	"nudgebee/services/query"
	"nudgebee/services/security"
)

// The logs card of a VM account's host event: what the server logged around the
// alert, from the account's log provider. The workload path cannot serve it, since a
// host has no namespace or workload, so without this an alert about a server got no
// logs card at all.

const (
	vmLogsTitle = "Host logs"
	// vmLogsLead is how long before the alert the card starts: what led up to it.
	vmLogsLead = 15 * time.Minute
	// vmLogsMaxRange caps the window, so a long-running alert reads the lines
	// around its start rather than scanning hours of a log store.
	vmLogsMaxRange = 45 * time.Minute
	vmLogsLimit    = 100
	vmLogsTimeout  = 20 * time.Second
)

// Swappable in tests.
var (
	vmLogsSource = func(ctx *security.RequestContext, accountID string) (LogSource, error) {
		return getLogSourceForAccount(ctx, accountID, "", "")
	}
	vmLogsMapping  = getMergedLabelMapping
	vmLogsResource = lookupVMMetricsResource
	vmLogsFetch    = fetchCardLogs
)

// isVMHostEvent reports whether an event on a VM account is about a host: one
// that names it, or one linked to its inventory row. A website check or a switch
// alerting on the same account is not, and keeps the other log paths.
func isVMHostEvent(ev playbooks.PlaybookEvent) bool {
	return vmMetricsHost(ev) != "" || (isHostSubjectType(ev.SubjectType) && ev.CloudResourceId != "")
}

// logFilterKeySurvivesStrip reports whether a condition on the canonical key
// reaches the provider. A source strips the keys it ignores after label mapping
// (see FetchLogs), so the check is against the mapped name. A condition that is
// stripped turns "this server's logs" into every server's logs.
func logFilterKeySurvivesStrip(mapping map[string]string, filter QueryRequestKeyFilter, key string) bool {
	mappedKey := key
	if mapping[key] != "" {
		mappedKey = mapping[key]
	}
	for _, ignored := range filter.GetIgnoredQueryRequestKeys() {
		if ignored == mappedKey {
			return false
		}
	}
	return true
}

func vmLogsFilterSurvives(ctx *security.RequestContext, accountID string, source LogSource, key string) bool {
	filter, ok := source.(QueryRequestKeyFilter)
	if !ok {
		return true
	}
	return logFilterKeySurvivesStrip(vmLogsMapping(ctx, accountID, source), filter, key)
}

// canAutoExecuteLogsForVM is CanAutoExecute for a host event on a VM account: a
// log provider is connected, and it keeps a filter on the host.
func canAutoExecuteLogsForVM(ctx playbooks.PlaybookActionContext) bool {
	requestCtx := security.NewRequestContextForTenantAdmin(ctx.GetTenantId(), ctx.GetLogger(), nil, nil)
	source, err := vmLogsSource(requestCtx, ctx.GetAccountId())
	if err != nil || source == nil {
		return false
	}
	if !vmHostLogsCardSupported(source.ProviderRef().Provider) {
		return false
	}
	return vmLogsFilterSurvives(requestCtx, ctx.GetAccountId(), source, "host")
}

// vmHostLogsCardSupported reports whether the Host logs card runs for a log
// provider. Site24x7 AppLogs search one log type per call, so the card could cost
// several calls per alert against an allowance AppLogs' share of is unknown; its
// alerts keep the site24x7_monitor_data and site24x7_alarms cards instead.
func vmHostLogsCardSupported(provider string) bool {
	return provider != "site24x7"
}

// vmLogsWindow runs from vmLogsLead before the alert to its end (now while it
// fires), capped at vmLogsMaxRange.
func vmLogsWindow(ev playbooks.PlaybookEvent, now time.Time) (time.Time, time.Time) {
	start := now.Add(-vmLogsLead)
	if ev.StartedAt != nil {
		start = ev.StartedAt.Add(-vmLogsLead)
	}
	end := now
	if ev.EndedAt != nil && ev.EndedAt.After(start) {
		end = *ev.EndedAt
	}
	if end.Sub(start) > vmLogsMaxRange {
		end = start.Add(vmLogsMaxRange)
	}
	if end.After(now) {
		end = now
	}
	return start, end
}

// autoExecuteLogsByHost asks the log provider for the host's lines by name, then
// by its address: the alert's own ip label first (the address the monitoring tool
// knows it by), then the inventory row's. No lines, no card.
func (a *observabilityLogAction) autoExecuteLogsByHost(ctx playbooks.PlaybookActionContext) (playbooks.PlaybookActionResponse, error) {
	ev := ctx.GetEvent()
	logger := ctx.GetLogger()
	tenantID, accountID := ctx.GetTenantId(), ctx.GetAccountId()

	requestCtx := security.NewRequestContextForTenantAdmin(tenantID, logger, nil, nil)
	source, err := vmLogsSource(requestCtx, accountID)
	if err != nil || source == nil {
		logger.Info("logs action: no host logs, no log provider", "error", err)
		return nil, nil
	}

	var row vmMetricsIdentity
	if ev.CloudResourceId != "" {
		if row, err = vmLogsResource(tenantID, accountID, ev.CloudResourceId); err != nil {
			logger.Info("logs action: VM inventory row not read, using the alert's host name",
				"cloud_resource_id", ev.CloudResourceId, "error", err)
		}
	}
	host := vmMetricsHost(ev)
	if host == "" {
		host = row.Hostname
	}
	ip := firstIP(ev.Labels["ip"], row.IP)

	type attempt struct{ key, value string }
	var attempts []attempt
	if host != "" && vmLogsFilterSurvives(requestCtx, accountID, source, "host") {
		attempts = append(attempts, attempt{"host", host})
	}
	if ip != "" && vmLogsFilterSurvives(requestCtx, accountID, source, "ip") {
		attempts = append(attempts, attempt{"ip", ip})
	}
	if len(attempts) == 0 {
		return nil, nil
	}

	// The provider is a server the customer runs: one that is slow or down must
	// cost this card, not the event's enrichment.
	timeout := vmLogsTimeout
	if !ev.Deadline.IsZero() {
		if left := time.Until(ev.Deadline) - 2*time.Second; left < timeout {
			timeout = left
		}
	}
	if timeout <= 0 {
		logger.Info("logs action: no host logs, the enrichment time budget ran out")
		return nil, nil
	}
	runCtx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	fetchCtx := security.NewRequestContext(runCtx, security.NewSecurityContextForTenantAdmin(tenantID), logger, nil, nil)

	start, end := vmLogsWindow(ev, time.Now())
	for _, at := range attempts {
		result, truncation, err := fetchVMLogsBounded(runCtx, fetchCtx, FetchLogRequest{
			AccountId: accountID,
			StartTime: start.UnixMilli(),
			EndTime:   end.UnixMilli(),
			Limit:     vmLogsLimit,
			QueryRequest: LogsQueryBuilderRequest{
				Where: query.QueryWhereClause{Binary: query.BinaryWhereClause{at.key: {query.Eq: at.value}}},
			},
		})
		if err != nil {
			logger.Info("logs action: host logs query failed", "filter", at.key, "error", err)
			if runCtx.Err() != nil {
				return nil, nil
			}
			continue
		}
		if len(result.Logs) == 0 {
			continue
		}
		logger.Info("logs action: host logs found", "filter", at.key, "count", len(result.Logs), "provider", result.Provider)
		additionalInfo := putLogTruncation(addExecutedQueryInfo(map[string]any{"title": vmLogsTitle}, result), truncation)
		return a.buildLogResponse(result.Logs, map[string]any{
			at.key:   at.value,
			"start":  start.UTC().Format(time.RFC3339),
			"end":    end.UTC().Format(time.RFC3339),
			"source": "configured_integration",
		}, additionalInfo)
	}
	logger.Info("logs action: no host logs in the window", "host", host, "ip", ip)
	return nil, nil
}

// fetchVMLogsBounded stops waiting for the provider when runCtx ends, whether or
// not the provider reads the context; a fetch left behind has its result dropped.
func fetchVMLogsBounded(runCtx context.Context, fetchCtx *security.RequestContext, req FetchLogRequest) (FetchLogsResult, string, error) {
	type fetched struct {
		result FetchLogsResult
		note   string
		err    error
	}
	done := make(chan fetched, 1)
	fetch := vmLogsFetch // read once here: a fetch left behind must not read the variable later
	go func() {
		defer func() {
			if r := recover(); r != nil {
				done <- fetched{err: fmt.Errorf("host logs query panicked: %v", r)}
			}
		}()
		result, note, err := fetch(fetchCtx, req)
		done <- fetched{result: result, note: note, err: err}
	}()
	select {
	case f := <-done:
		return f.result, f.note, f.err
	case <-runCtx.Done():
		return FetchLogsResult{}, "", fmt.Errorf("host logs query did not answer in time: %w", runCtx.Err())
	}
}
