package flow_sources

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"nudgebee/services/cloud"
	"nudgebee/services/config"
	"nudgebee/services/internal/database"
	"nudgebee/services/knowledge_graph/core"
	"nudgebee/services/security"
)

// The body shared by the Azure data-plane caller sources (epic #43471): for
// every target resource of one service in the build, one resource-scoped Log
// Analytics query (Azure searches every workspace the resource sends logs to,
// in either table mode) counts requests per client IP, and private IPs are
// resolved to the app or VM that sent them (azure_dataplane_callers_resolver.go).
// Only observed requests make an edge; network settings only narrow the
// candidates. Public IPs, ambiguous and unreachable matches become near-miss
// rows, never edges. Scheduling, backoff and the per-build time budget belong to
// the shared engine (dataplane_engine.go).
//
// Each service is a callerService: its own flow source name (edge `source`,
// Coverage checkbox, priority), query, targets and reach settings.

const (
	defaultDataPlaneWindow       = 24 * time.Hour
	dataPlaneTopCallersPerTarget = 50
	publicNearMissLimit          = 20
)

// callerService is everything that differs between the services.
type callerService struct {
	source         string // flow source name: the edge `source`
	label          string // "Cosmos DB": near-miss text
	connectionType string // edge connection_type
	target         callerTarget
	// query must return one row per (target, client IP) with the columns ip,
	// request_count, failed_request_count, last_seen and user_agent.
	query     string
	isTarget  func(n *core.DbNode) bool
	reachSpec func(n *core.DbNode) reachSpec
}

// resources lists the service's targets a build covers.
func (svc callerService) resources(req *core.FlowSourceBuildRequest) []dataPlaneResource {
	filter := make(map[string]bool, len(req.CloudAccountIDs))
	for _, id := range req.CloudAccountIDs {
		filter[id] = true
	}
	var out []dataPlaneResource
	for _, n := range req.ExistingNodes {
		if !azureNode(n) || !svc.isTarget(n) {
			continue
		}
		if len(filter) > 0 && !filter[n.CloudAccountID] {
			continue
		}
		if id := lowerResourceID(n); id != "" {
			out = append(out, dataPlaneResource{ID: id, AccountID: n.CloudAccountID})
		}
	}
	return out
}

// dataPlaneWindow is how far back each query looks: the shared key, else a
// service's own legacy key, else 24 h.
func dataPlaneWindow(legacyHours int) time.Duration {
	if h := config.Config.KGAzureDataplaneWindowHours; h > 0 {
		return time.Duration(h) * time.Hour
	}
	if legacyHours > 0 {
		return time.Duration(legacyHours) * time.Hour
	}
	return defaultDataPlaneWindow
}

// registerCallerService registers a service's engine target and flow source.
func registerCallerService(svc callerService, description string, newSource func(logger *slog.Logger) core.FlowSourceInterface) {
	registerDataPlaneTarget(svc.source, svc.resources)
	RegisterFlowSourceFactory(
		svc.source,
		func(logger *slog.Logger) (core.FlowSourceInterface, error) { return newSource(logger), nil },
		description,
		string(core.FlowSourceCategoryLogs),
	)
}

// defaultClaimStore opens the claims table on the metastore.
func defaultClaimStore() (claimStore, error) {
	db, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return nil, err
	}
	return newPgClaimStore(db.Db, ""), nil
}

// dataPlaneCaller is one (target, client IP) row of a query.
type dataPlaneCaller struct {
	IP                 string
	RequestCount       int64
	FailedRequestCount int64
	LastSeen           string
	UserAgent          string
}

// azureCallerSource turns one service's data-plane logs into CALLS edges.
type azureCallerSource struct {
	*BaseFlowSource
	svc    callerService
	window time.Duration

	// Seams for tests; production wiring is in newAzureCallerSource.
	claims     func() (claimStore, error)
	now        func() time.Time
	queryLogs  func(reqCtx *security.RequestContext, accountID, resourceID, kql string, start, end time.Time) ([]cloud.LogMessage, error)
	recordMiss func(c core.UncertainClassificationCandidate)
}

func newAzureCallerSource(svc callerService, enabled bool, window time.Duration, logger *slog.Logger) *azureCallerSource {
	return &azureCallerSource{
		BaseFlowSource: NewBaseFlowSource(svc.source, core.FlowSourceCategoryLogs, enabled, logger),
		svc:            svc,
		window:         window,
		claims:         defaultClaimStore,
		now:            time.Now,
		queryLogs:      queryAzureResourceLogs,
		recordMiss:     recordDataPlaneNearMiss,
	}
}

// callerTargetStats is what one target's run logs.
type callerTargetStats struct {
	Outcome       string // read_ok | no_rows
	ReachMode     string
	UnresolvedPEs int
	Rows          int
	Edges         int
	NearMisses    map[string]int
}

// BuildFlowRelationships is the FlowSourceInterface entry point.
func (s *azureCallerSource) BuildFlowRelationships(
	reqCtx *security.RequestContext,
	req *core.FlowSourceBuildRequest,
) ([]*core.DbEdge, []*core.DbNode, error) {
	startTime := TimeNow()
	defer s.TrackBuildTime(startTime)

	prefix := s.svc.target.prefix
	store, err := s.claims()
	if err != nil {
		s.IncrementErrorCount()
		return nil, nil, fmt.Errorf("azure %s callers: %w", prefix, err)
	}
	idx := newCallerIndex(req.ExistingNodes)
	resources := s.svc.resources(req)
	byID := make(map[string]*core.DbNode, len(resources))
	for _, n := range req.ExistingNodes {
		if azureNode(n) && s.svc.isTarget(n) {
			byID[lowerResourceID(n)] = n
		}
	}
	edges := make([]*core.DbEdge, 0)
	ctx := context.Background()
	if reqCtx != nil {
		ctx = reqCtx.GetContext()
	}
	engine := newDataPlaneEngine(store, s.now, s.window)
	run, err := engine.run(ctx, req, s.svc.source, resources, func(r dataPlaneResource) dataPlaneOutcome {
		target := byID[r.ID]
		end := s.now()
		rows, qerr := s.queryLogs(reqCtx, r.AccountID, r.ID, s.svc.query, end.Add(-s.window), end)
		elapsed := s.now().Sub(end)
		if qerr != nil {
			s.IncrementErrorCount()
			outcome := classifyAzureQueryError(qerr)
			s.logger.Warn("azure "+prefix+" caller query failed",
				"tenant_id", req.TenantID, "cloud_account_id", r.AccountID, prefix+"_account", r.ID,
				"account_level", outcome == outcomeFailedAccount, "elapsed", elapsed.String(), "error", qerr)
			return outcome
		}
		callers := parseDataPlaneCallers(rows)
		targetEdges, stats := s.resolveTarget(req.TenantID, idx, target, callers)
		edges = append(edges, targetEdges...)
		s.logger.Info("azure "+prefix+" callers",
			"tenant_id", req.TenantID, "cloud_account_id", r.AccountID,
			prefix+"_account", r.ID, "outcome", stats.Outcome, "reach_mode", stats.ReachMode,
			"unresolved_private_endpoints", stats.UnresolvedPEs, "rows", stats.Rows, "edges", stats.Edges,
			"near_misses", stats.NearMisses, "elapsed", elapsed.String(),
			// Reach is built from the accounts in this build: the tenant's KG
			// filter intersected with onboarded accounts.
			"reach_scope", "accounts_in_build")
		// Raw rows, not parsed callers: rows the parser drops are a bug to see
		// hourly, not a quiet resource to skip for a day.
		if len(rows) == 0 {
			return outcomeNoRows
		}
		return outcomeOK
	})
	s.logger.Info("azure data-plane run",
		"tenant_id", req.TenantID, "flow_source", s.svc.source,
		"resources", run.Resources, "due", run.Due, "queried", run.Queried, "failed", run.Failed, "no_rows", run.NoRows,
		"skipped_budget", run.SkippedBudget, "skipped_cap", run.SkippedCap, "skipped_account", run.SkippedAccount,
		"claimed_elsewhere", run.ClaimedElsewhere, "write_errors", run.WriteErrors,
		"allowance", run.Allowance.String(), "accounts_stopped", run.AccountsStopped)
	if run.WriteErrors > 0 {
		s.IncrementErrorCount()
	}
	if err != nil {
		s.IncrementErrorCount()
		return nil, nil, fmt.Errorf("azure %s callers: %w", prefix, err)
	}

	s.AddRelationshipsCreated(len(edges))
	return edges, []*core.DbNode{}, nil
}

// resolveTarget turns one target's callers into edges and near-misses.
func (s *azureCallerSource) resolveTarget(tenantID string, idx *callerIndex, target *core.DbNode, callers []dataPlaneCaller) ([]*core.DbEdge, callerTargetStats) {
	reach := idx.reachFor(s.svc.target, s.svc.reachSpec(target))
	stats := callerTargetStats{Outcome: "read_ok", ReachMode: reach.mode, UnresolvedPEs: reach.unresolvedPEs, Rows: len(callers), NearMisses: map[string]int{}}
	if len(callers) == 0 {
		stats.Outcome = "no_rows"
	}
	// One caller can call from several IPs (an app's instances on its
	// integration subnet, a VM's NICs). Edges are deduplicated per node pair,
	// so the rows are summed per caller first; otherwise only the busiest IP's
	// counts would survive.
	type callerTotal struct {
		caller *core.DbNode
		reach  string
		top    dataPlaneCaller
		total  dataPlaneCaller
		ips    []string
	}
	totals := make(map[string]*callerTotal)
	var order []string
	publicRecorded := 0
	for _, c := range callers {
		res := idx.resolve(target, reach, c.IP)
		if res.caller != nil {
			t := totals[res.caller.ID]
			if t == nil {
				t = &callerTotal{caller: res.caller, reach: res.reach, top: c}
				totals[res.caller.ID] = t
				order = append(order, res.caller.ID)
			}
			t.total.RequestCount += c.RequestCount
			t.total.FailedRequestCount += c.FailedRequestCount
			if c.LastSeen > t.total.LastSeen { // RFC 3339 UTC strings sort by time
				t.total.LastSeen = c.LastSeen
			}
			t.ips = append(t.ips, c.IP)
		}
		if res.reason == "" {
			continue
		}
		if res.reason == ipPublic {
			if publicRecorded >= publicNearMissLimit {
				continue
			}
			publicRecorded++
		}
		code := s.svc.target.prefix + "_" + res.reason
		stats.NearMisses[code]++
		s.recordMiss(s.nearMiss(tenantID, target, c, res, code))
	}

	edges := make([]*core.DbEdge, 0, len(order))
	for _, id := range order {
		t := totals[id]
		accountID := t.caller.CloudAccountID
		if accountID == "" {
			accountID = target.CloudAccountID
		}
		edges = append(edges, s.CreateEdge(t.caller, target, core.RelationshipCalls, map[string]interface{}{
			"connection_type":      s.svc.connectionType,
			"request_count":        t.total.RequestCount,
			"failed_request_count": t.total.FailedRequestCount,
			"last_seen":            t.total.LastSeen,
			"client_ip":            t.top.IP, // the busiest one
			"client_ips":           t.ips,
			"user_agent":           t.top.UserAgent,
			"window_hours":         int(s.window / time.Hour),
			"reach":                t.reach,
		}, tenantID, accountID))
	}
	stats.Edges = len(edges)
	return edges, stats
}

func (s *azureCallerSource) nearMiss(tenantID string, target *core.DbNode, c dataPlaneCaller, res callerResolution, code string) core.UncertainClassificationCandidate {
	candidateType := "private_ip"
	if res.reason == ipPublic {
		candidateType = "public_ip"
	}
	prefix := s.svc.target.prefix
	evidence := map[string]interface{}{
		prefix + "_account":    lowerResourceID(target),
		prefix + "_name":       stringProp(target, "name"),
		"request_count":        c.RequestCount,
		"failed_request_count": c.FailedRequestCount,
		"last_seen":            c.LastSeen,
		"user_agent":           c.UserAgent,
		"reach_mode":           res.reachMode,
	}
	if len(res.candidates) > 0 {
		evidence["candidate_ids"] = candidateIDs(res.candidates)
		if plans := serverFarmIDs(res.candidates); len(plans) > 0 {
			evidence["server_farm_ids"] = plans
		}
	}
	if res.caller != nil {
		evidence["edge_caller"] = lowerResourceID(res.caller)
	}
	return core.UncertainClassificationCandidate{
		TenantID:           tenantID,
		Source:             s.svc.source,
		ClassificationKind: "node_match",
		CandidateType:      candidateType,
		CandidateName:      c.IP,
		CandidateNamespace: lowerResourceID(target),
		CandidateCluster:   "",
		ReasonCode:         code,
		ReasonDescription:  s.svc.label + " data-plane client IP not attributed to a single app or VM",
		Evidence:           evidence,
	}
}

// parseDataPlaneCallers reads a query's rows (the collector returns each
// column as a label).
func parseDataPlaneCallers(rows []cloud.LogMessage) []dataPlaneCaller {
	out := make([]dataPlaneCaller, 0, len(rows))
	for _, row := range rows {
		var c dataPlaneCaller
		for _, l := range row.Labels {
			switch l.Label {
			case "ip":
				c.IP = strings.TrimSpace(l.Value)
			case "request_count":
				c.RequestCount = parseCount(l.Value)
			case "failed_request_count":
				c.FailedRequestCount = parseCount(l.Value)
			case "last_seen":
				c.LastSeen = l.Value
			case "user_agent":
				c.UserAgent = l.Value
			}
		}
		if c.IP != "" {
			out = append(out, c)
		}
	}
	return out
}

func parseCount(v string) int64 {
	f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
	if err != nil {
		return 0
	}
	return int64(f)
}

// queryAzureResourceLogs runs a resource-scoped Log Analytics query through the
// collector, under the resource's own cloud account.
func queryAzureResourceLogs(reqCtx *security.RequestContext, accountID, resourceID, kql string, start, end time.Time) ([]cloud.LogMessage, error) {
	resp, err := cloud.QueryLogs(reqCtx, cloud.QueryLogsRequest{
		AccountId: accountID,
		Query: cloud.LogQuery{
			ResourceId:  resourceID,
			QueryString: kql,
			StartTime:   &start,
			EndTime:     &end,
		},
	})
	if err != nil {
		return nil, err
	}
	if !strings.EqualFold(resp.Status, "Complete") && resp.Status != "" {
		return nil, fmt.Errorf("data-plane caller query status %q", resp.Status)
	}
	return resp.Results, nil
}

// recordDataPlaneNearMiss writes a near-miss row, fire-and-forget, off the
// build's context.
func recordDataPlaneNearMiss(c core.UncertainClassificationCandidate) {
	dbManager, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	core.RecordUncertainClassification(ctx, dbManager, c)
}
