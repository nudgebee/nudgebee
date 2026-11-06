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

// Azure Cosmos DB data-plane logs → CALLS edges (issue #43099).
//
// Cosmos records each request's client IP in its DataPlaneRequests diagnostic
// logs. For every Cosmos account in the build this source runs one
// resource-scoped Log Analytics query (Azure searches every workspace the
// account sends logs to, in either table mode), counts the requests per client
// IP and resolves private IPs to the app or VM that sent them (see
// azure_cosmos_callers_resolver.go). Only observed requests make an edge;
// network settings only narrow the candidates. Public IPs, ambiguous and
// unreachable matches become near-miss rows, never edges.
//
// Switched off by config kg_azure_cosmos_callers_enabled=false (default true).
// Scheduling, backoff and the per-build time budget belong to the shared
// data-plane engine (dataplane_engine.go): each Cosmos account is queried once
// per interval, persisted across runs, and a failing one backs off 1 h → 24 h.

const (
	azureCosmosDataPlaneSourceName = "azure-cosmos-dataplane"

	defaultCosmosWindow        = 24 * time.Hour
	cosmosTopCallersPerAccount = 50
	cosmosPublicNearMissLimit  = 20
)

// cosmosCallerQuery counts distinct requests per client IP. A resource sending
// to two workspaces reports each request in both, hence dcount on the activity
// id. Rejected callers (401/403) are not callers; throttled (429) and other
// failed requests are, and are counted separately. The empty print leg keeps
// the union valid when neither table exists yet (SEM0529). Aliases avoid
// first/last, which KQL reserves.
var cosmosCallerQuery = `union isfuzzy=true
 (CDBDataPlaneRequests | project aid=tostring(ActivityId), rid=tolower(_ResourceId), ip=tostring(ClientIpAddress), st=tostring(StatusCode), ua=tostring(UserAgent), t=TimeGenerated),
 (AzureDiagnostics | where Category == "DataPlaneRequests" | project aid=tostring(activityId_g), rid=tolower(_ResourceId), ip=tostring(clientIpAddress_s), st=tostring(statusCode_s), ua=tostring(userAgent_s), t=TimeGenerated),
 (print probe=1 | where false | project aid="", rid="", ip="", st="", ua="", t=now())
| where st !in ("401", "403", "")
| extend ip=tostring(split(ip, ",")[0])
| summarize request_count=dcount(aid), failed_request_count=dcountif(aid, toint(st) >= 400), last_seen=max(t), user_agent=take_any(ua) by rid, ip
| sort by rid asc, request_count desc
| extend rk=row_number(1, prev(rid) != rid)
| where rk <= ` + strconv.Itoa(cosmosTopCallersPerAccount)

// cosmosResources lists the Cosmos accounts a build covers.
func cosmosResources(req *core.FlowSourceBuildRequest) []dataPlaneResource {
	filter := make(map[string]bool, len(req.CloudAccountIDs))
	for _, id := range req.CloudAccountIDs {
		filter[id] = true
	}
	var out []dataPlaneResource
	for _, n := range req.ExistingNodes {
		if !azureNode(n) || n.SpecificType != "AzureCosmosDB" {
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

// defaultClaimStore opens the claims table on the metastore.
func defaultClaimStore() (claimStore, error) {
	db, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return nil, err
	}
	return newPgClaimStore(db.Db, ""), nil
}

func init() {
	registerDataPlaneTarget(azureCosmosDataPlaneSourceName, cosmosResources)
	RegisterFlowSourceFactory(
		azureCosmosDataPlaneSourceName,
		func(logger *slog.Logger) (core.FlowSourceInterface, error) {
			return NewAzureCosmosDataPlaneSource(logger), nil
		},
		"Azure Cosmos DB data-plane logs (CALLS from the app or VM behind each private client IP)",
		string(core.FlowSourceCategoryLogs),
	)
}

// cosmosCaller is one (Cosmos account, client IP) row of the query.
type cosmosCaller struct {
	IP                 string
	RequestCount       int64
	FailedRequestCount int64
	LastSeen           string
	UserAgent          string
}

// AzureCosmosDataPlaneSource turns Cosmos data-plane logs into CALLS edges.
type AzureCosmosDataPlaneSource struct {
	*BaseFlowSource
	window time.Duration

	// Seams for tests; production wiring is in NewAzureCosmosDataPlaneSource.
	claims     func() (claimStore, error)
	now        func() time.Time
	queryLogs  func(reqCtx *security.RequestContext, accountID, resourceID, kql string, start, end time.Time) ([]cloud.LogMessage, error)
	recordMiss func(c core.UncertainClassificationCandidate)
}

// NewAzureCosmosDataPlaneSource creates the source; kg_azure_cosmos_callers_enabled
// (default true) switches it off.
func NewAzureCosmosDataPlaneSource(logger *slog.Logger) *AzureCosmosDataPlaneSource {
	window := defaultCosmosWindow
	if h := config.Config.KGAzureCosmosCallersWindowHours; h > 0 {
		window = time.Duration(h) * time.Hour
	}
	if h := config.Config.KGAzureDataplaneWindowHours; h > 0 { // the shared key wins
		window = time.Duration(h) * time.Hour
	}
	base := NewBaseFlowSource(azureCosmosDataPlaneSourceName, core.FlowSourceCategoryLogs, config.Config.KGAzureCosmosCallersEnabled, logger)
	return &AzureCosmosDataPlaneSource{
		BaseFlowSource: base,
		window:         window,
		claims:         defaultClaimStore,
		now:            time.Now,
		queryLogs:      queryCosmosLogs,
		recordMiss:     recordCosmosNearMiss,
	}
}

// cosmosAccountStats is what one Cosmos account's run logs.
type cosmosAccountStats struct {
	Outcome       string // read_ok | no_rows
	ReachMode     string
	UnresolvedPEs int
	Rows          int
	Edges         int
	NearMisses    map[string]int
}

// BuildFlowRelationships is the FlowSourceInterface entry point.
func (s *AzureCosmosDataPlaneSource) BuildFlowRelationships(
	reqCtx *security.RequestContext,
	req *core.FlowSourceBuildRequest,
) ([]*core.DbEdge, []*core.DbNode, error) {
	startTime := TimeNow()
	defer s.TrackBuildTime(startTime)

	store, err := s.claims()
	if err != nil {
		s.IncrementErrorCount()
		return nil, nil, fmt.Errorf("azure cosmos callers: %w", err)
	}
	idx := newCosmosCallerIndex(req.ExistingNodes)
	byID := make(map[string]*core.DbNode, len(idx.cosmos))
	for _, n := range idx.cosmos {
		byID[lowerResourceID(n)] = n
	}
	edges := make([]*core.DbEdge, 0)
	ctx := context.Background()
	if reqCtx != nil {
		ctx = reqCtx.GetContext()
	}
	engine := newDataPlaneEngine(store, s.now, s.window)
	run, err := engine.run(ctx, req, azureCosmosDataPlaneSourceName, cosmosResources(req), func(r dataPlaneResource) dataPlaneOutcome {
		cosmos := byID[r.ID]
		end := s.now()
		rows, qerr := s.queryLogs(reqCtx, r.AccountID, r.ID, cosmosCallerQuery, end.Add(-s.window), end)
		if qerr != nil {
			s.IncrementErrorCount()
			outcome := classifyAzureQueryError(qerr)
			s.logger.Warn("azure cosmos caller query failed",
				"tenant_id", req.TenantID, "cloud_account_id", r.AccountID, "cosmos_account", r.ID,
				"account_level", outcome == outcomeFailedAccount, "error", qerr)
			return outcome
		}
		callers := parseCosmosCallers(rows)
		accountEdges, stats := s.resolveAccount(req.TenantID, idx, cosmos, callers)
		edges = append(edges, accountEdges...)
		s.logger.Info("azure cosmos callers",
			"tenant_id", req.TenantID, "cloud_account_id", r.AccountID,
			"cosmos_account", r.ID, "outcome", stats.Outcome, "reach_mode", stats.ReachMode,
			"unresolved_private_endpoints", stats.UnresolvedPEs, "rows", stats.Rows, "edges", stats.Edges,
			"near_misses", stats.NearMisses,
			// Reach is built from the accounts in this build: the tenant's KG
			// filter intersected with onboarded accounts.
			"reach_scope", "accounts_in_build")
		// Raw rows, not parsed callers: rows the parser drops are a bug to see
		// hourly, not a quiet account to skip for a day.
		if len(rows) == 0 {
			return outcomeNoRows
		}
		return outcomeOK
	})
	s.logger.Info("azure data-plane run",
		"tenant_id", req.TenantID, "flow_source", azureCosmosDataPlaneSourceName,
		"resources", run.Resources, "due", run.Due, "queried", run.Queried, "failed", run.Failed, "no_rows", run.NoRows,
		"skipped_budget", run.SkippedBudget, "skipped_cap", run.SkippedCap, "skipped_account", run.SkippedAccount,
		"claimed_elsewhere", run.ClaimedElsewhere, "write_errors", run.WriteErrors,
		"allowance", run.Allowance.String(), "accounts_stopped", run.AccountsStopped)
	if run.WriteErrors > 0 {
		s.IncrementErrorCount()
	}
	if err != nil {
		s.IncrementErrorCount()
		return nil, nil, fmt.Errorf("azure cosmos callers: %w", err)
	}

	s.AddRelationshipsCreated(len(edges))
	return edges, []*core.DbNode{}, nil
}

// resolveAccount turns one Cosmos account's callers into edges and near-misses.
func (s *AzureCosmosDataPlaneSource) resolveAccount(tenantID string, idx *cosmosCallerIndex, cosmos *core.DbNode, callers []cosmosCaller) ([]*core.DbEdge, cosmosAccountStats) {
	reach := idx.reachFor(cosmos)
	stats := cosmosAccountStats{Outcome: "read_ok", ReachMode: reach.mode, UnresolvedPEs: reach.unresolvedPEs, Rows: len(callers), NearMisses: map[string]int{}}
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
		top    cosmosCaller
		total  cosmosCaller
		ips    []string
	}
	totals := make(map[string]*callerTotal)
	var order []string
	publicRecorded := 0
	for _, c := range callers {
		res := idx.resolve(cosmos, reach, c.IP)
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
		if res.reasonCode == "" {
			continue
		}
		if res.reasonCode == cosmosIPPublic {
			if publicRecorded >= cosmosPublicNearMissLimit {
				continue
			}
			publicRecorded++
		}
		stats.NearMisses[res.reasonCode]++
		s.recordMiss(cosmosNearMiss(tenantID, cosmos, c, res))
	}

	edges := make([]*core.DbEdge, 0, len(order))
	for _, id := range order {
		t := totals[id]
		accountID := t.caller.CloudAccountID
		if accountID == "" {
			accountID = cosmos.CloudAccountID
		}
		edges = append(edges, s.CreateEdge(t.caller, cosmos, core.RelationshipCalls, map[string]interface{}{
			"connection_type":      "cosmos_data_plane",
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

func cosmosNearMiss(tenantID string, cosmos *core.DbNode, c cosmosCaller, res cosmosResolution) core.UncertainClassificationCandidate {
	candidateType := "private_ip"
	if res.reasonCode == cosmosIPPublic {
		candidateType = "public_ip"
	}
	evidence := map[string]interface{}{
		"cosmos_account":       lowerResourceID(cosmos),
		"cosmos_name":          stringProp(cosmos, "name"),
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
		Source:             azureCosmosDataPlaneSourceName,
		ClassificationKind: "node_match",
		CandidateType:      candidateType,
		CandidateName:      c.IP,
		CandidateNamespace: lowerResourceID(cosmos),
		CandidateCluster:   "",
		ReasonCode:         res.reasonCode,
		ReasonDescription:  "Cosmos DB data-plane client IP not attributed to a single app or VM",
		Evidence:           evidence,
	}
}

// parseCosmosCallers reads the query's rows (the collector returns each column
// as a label).
func parseCosmosCallers(rows []cloud.LogMessage) []cosmosCaller {
	out := make([]cosmosCaller, 0, len(rows))
	for _, row := range rows {
		var c cosmosCaller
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

// queryCosmosLogs runs a resource-scoped Log Analytics query through the
// collector, under the Cosmos account's own cloud account.
func queryCosmosLogs(reqCtx *security.RequestContext, accountID, resourceID, kql string, start, end time.Time) ([]cloud.LogMessage, error) {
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
		return nil, fmt.Errorf("cosmos caller query status %q", resp.Status)
	}
	return resp.Results, nil
}

// recordCosmosNearMiss writes a near-miss row, fire-and-forget, off the build's
// context.
func recordCosmosNearMiss(c core.UncertainClassificationCandidate) {
	dbManager, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	core.RecordUncertainClassification(ctx, dbManager, c)
}
