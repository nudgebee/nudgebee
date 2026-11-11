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
	// query must return one row per (target, client IP) with the columns rid
	// (the target's lowercased id), ip, request_count, failed_request_count,
	// last_seen and user_agent.
	query     string
	isTarget  func(n *core.DbNode) bool
	reachSpec func(n *core.DbNode) reachSpec
	// unitOf, when set, names the resource a target is queried through (SQL:
	// its server, whose scope is the only one that returns server-level audit
	// rows). The engine schedules, claims and backs off units; one query feeds
	// every target of the unit, routed by the rid column. Unset (Cosmos,
	// Storage): the unit is the target itself and every row is its own.
	unitOf func(n *core.DbNode) string
}

// unitID is the query unit of a target.
func (svc callerService) unitID(n *core.DbNode) string {
	if svc.unitOf != nil {
		return strings.ToLower(svc.unitOf(n))
	}
	return lowerResourceID(n)
}

// resources lists the query units a build covers, one per unit.
func (svc callerService) resources(req *core.FlowSourceBuildRequest) []dataPlaneResource {
	filter := make(map[string]bool, len(req.CloudAccountIDs))
	for _, id := range req.CloudAccountIDs {
		filter[id] = true
	}
	var out []dataPlaneResource
	seen := make(map[string]bool)
	for _, n := range req.ExistingNodes {
		if !azureNode(n) || !svc.isTarget(n) {
			continue
		}
		if len(filter) > 0 && !filter[n.CloudAccountID] {
			continue
		}
		if id := svc.unitID(n); id != "" && !seen[id] {
			seen[id] = true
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
	RID                string // the target's lowercased id (routes rows when a unit has several targets)
	IP                 string
	RequestCount       int64
	FailedRequestCount int64
	LastSeen           string
	UserAgent          string
	// CountKind, when a service's query emits it, says what request_count
	// counts (MySQL: connections, or audit_events when query rows were seen).
	CountKind string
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
	Outcome                string // read_ok | no_rows
	ReachMode              string
	UnresolvedPEs          int
	UnresolvedPrivateVNets int
	Rows                   int
	Edges                  int
	NearMisses             map[string]int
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
	targetsByUnit := make(map[string][]*core.DbNode, len(resources))
	for _, n := range req.ExistingNodes {
		if azureNode(n) && s.svc.isTarget(n) {
			unit := s.svc.unitID(n)
			targetsByUnit[unit] = append(targetsByUnit[unit], n)
		}
	}
	edges := make([]*core.DbEdge, 0)
	ctx := context.Background()
	if reqCtx != nil {
		ctx = reqCtx.GetContext()
	}
	engine := newDataPlaneEngine(store, s.now, s.window)
	run, err := engine.run(ctx, req, s.svc.source, resources, func(r dataPlaneResource) dataPlaneOutcome {
		targets := targetsByUnit[r.ID]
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
		groups, dropped := s.routeRows(targets, parseDataPlaneCallers(rows))
		misses := newUnitMisses(r.ID, s.svc.unitOf != nil)
		stats := callerTargetStats{Outcome: "read_ok", NearMisses: map[string]int{}}
		for i, target := range targets {
			targetEdges, ts := s.resolveTarget(req.TenantID, idx, target, groups[i], misses)
			edges = append(edges, targetEdges...)
			stats.Rows += ts.Rows
			stats.Edges += ts.Edges
			if i == 0 { // a unit's targets share one network setting
				stats.ReachMode, stats.UnresolvedPEs, stats.UnresolvedPrivateVNets = ts.ReachMode, ts.UnresolvedPEs, ts.UnresolvedPrivateVNets
			}
		}
		for code, n := range misses.flush(s.recordMiss) {
			stats.NearMisses[code] = n
		}
		if stats.Rows == 0 {
			stats.Outcome = "no_rows"
		}
		s.logger.Info("azure "+prefix+" callers",
			"tenant_id", req.TenantID, "cloud_account_id", r.AccountID,
			prefix+"_account", r.ID, "outcome", stats.Outcome, "reach_mode", stats.ReachMode,
			"unresolved_private_endpoints", stats.UnresolvedPEs, "unresolved_private_vnets", stats.UnresolvedPrivateVNets, "rows", stats.Rows, "edges", stats.Edges,
			"near_misses", stats.NearMisses, "elapsed", elapsed.String(),
			"targets", len(targets), "rows_dropped", dropped,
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
func (s *azureCallerSource) resolveTarget(tenantID string, idx *callerIndex, target *core.DbNode, callers []dataPlaneCaller, misses *unitMisses) ([]*core.DbEdge, callerTargetStats) {
	reach := idx.reachFor(s.svc.target, s.svc.reachSpec(target))
	stats := callerTargetStats{Outcome: "read_ok", ReachMode: reach.mode, UnresolvedPEs: reach.unresolvedPEs,
		UnresolvedPrivateVNets: reach.unresolvedPrivateVNets, Rows: len(callers)}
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
			if countKindRank(c.CountKind) > countKindRank(t.total.CountKind) {
				t.total.CountKind = c.CountKind
			}
			if c.LastSeen > t.total.LastSeen { // RFC 3339 UTC strings sort by time
				t.total.LastSeen = c.LastSeen
			}
			t.ips = append(t.ips, c.IP)
		}
		if res.reason == "" {
			continue
		}
		misses.add(s, tenantID, target, c, res, s.svc.target.prefix+"_"+res.reason)
	}

	edges := make([]*core.DbEdge, 0, len(order))
	for _, id := range order {
		t := totals[id]
		accountID := t.caller.CloudAccountID
		if accountID == "" {
			accountID = target.CloudAccountID
		}
		props := map[string]interface{}{
			"connection_type":      s.svc.connectionType,
			"request_count":        t.total.RequestCount,
			"failed_request_count": t.total.FailedRequestCount,
			"last_seen":            t.total.LastSeen,
			"client_ip":            t.top.IP, // the busiest one
			"client_ips":           t.ips,
			"user_agent":           t.top.UserAgent,
			"window_hours":         int(s.window / time.Hour),
			"reach":                t.reach,
		}
		if t.total.CountKind != "" { // only services whose query reports it
			props["count_kind"] = t.total.CountKind
		}
		edges = append(edges, s.CreateEdge(t.caller, target, core.RelationshipCalls, props, tenantID, accountID))
	}
	stats.Edges = len(edges)
	return edges, stats
}

// countKindRank orders the count kinds a query can report when one caller's
// rows disagree: the weakest guarantee wins, so the edge never overstates what
// was counted (attempts may include failures; connections exclude statements).
func countKindRank(kind string) int {
	switch kind {
	case "connections":
		return 1
	case "audit_events":
		return 2
	case "connection_attempts":
		return 3
	default:
		return 0
	}
}

// routeRows splits a unit's rows across its targets (same order as targets).
// With no unitOf every row belongs to the one target. Otherwise a row goes to
// the target its rid names; a row naming no target in the build (master, a
// database outside the build) is dropped and counted.
func (s *azureCallerSource) routeRows(targets []*core.DbNode, callers []dataPlaneCaller) ([][]dataPlaneCaller, int) {
	groups := make([][]dataPlaneCaller, len(targets))
	if len(targets) == 0 {
		return groups, len(callers)
	}
	if s.svc.unitOf == nil {
		groups[0] = callers
		return groups, 0
	}
	pos := make(map[string]int, len(targets))
	for i, t := range targets {
		pos[lowerResourceID(t)] = i
	}
	dropped := 0
	for _, c := range callers {
		i, ok := pos[c.RID]
		if !ok {
			dropped++
			continue
		}
		groups[i] = append(groups[i], c)
	}
	return groups, dropped
}

// unitMisses collects a unit's near-miss rows: one per (IP, reason) however
// many of the unit's targets saw it, and at most publicNearMissLimit public
// ones. With several targets per unit the row is filed under the unit and lists
// the targets in its evidence.
type unitMisses struct {
	unit           string
	multi          bool
	publicRecorded int
	byKey          map[string]*core.UncertainClassificationCandidate
	order          []string
}

func newUnitMisses(unit string, multi bool) *unitMisses {
	return &unitMisses{unit: unit, multi: multi, byKey: make(map[string]*core.UncertainClassificationCandidate)}
}

func (m *unitMisses) add(s *azureCallerSource, tenantID string, target *core.DbNode, c dataPlaneCaller, res callerResolution, code string) {
	// Single-target units keep every row, as before units existed.
	key := strconv.Itoa(len(m.order))
	if m.multi {
		key = c.IP + "|" + code
		if e := m.byKey[key]; e != nil {
			if e.Evidence == nil {
				e.Evidence = map[string]interface{}{}
			}
			targets, _ := e.Evidence["targets"].([]string)
			e.Evidence["targets"] = append(targets, lowerResourceID(target))
			return
		}
	}
	if res.reason == ipPublic {
		if m.publicRecorded >= publicNearMissLimit {
			return
		}
		m.publicRecorded++
	}
	cand := s.nearMiss(tenantID, target, c, res, code)
	if m.multi {
		cand.CandidateNamespace = m.unit
		if cand.Evidence == nil {
			cand.Evidence = map[string]interface{}{}
		}
		cand.Evidence["targets"] = []string{lowerResourceID(target)}
	}
	m.byKey[key] = &cand
	m.order = append(m.order, key)
}

// flush records the collected rows in the order first seen and returns the
// count per reason code.
func (m *unitMisses) flush(record func(core.UncertainClassificationCandidate)) map[string]int {
	counts := make(map[string]int)
	for _, key := range m.order {
		c := m.byKey[key]
		counts[c.ReasonCode]++
		record(*c)
	}
	return counts
}

func (s *azureCallerSource) nearMiss(tenantID string, target *core.DbNode, c dataPlaneCaller, res callerResolution, code string) core.UncertainClassificationCandidate {
	candidateType := "private_ip"
	switch res.reason {
	case ipPublic:
		candidateType = "public_ip"
	case ipLoopback:
		candidateType = "loopback"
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
	if c.CountKind != "" {
		evidence["count_kind"] = c.CountKind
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
			case "rid":
				c.RID = strings.ToLower(strings.TrimSpace(l.Value))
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
			case "count_kind":
				c.CountKind = l.Value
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
