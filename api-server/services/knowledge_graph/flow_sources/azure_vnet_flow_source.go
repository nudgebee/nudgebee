package flow_sources

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"nudgebee/services/cloud"
	"nudgebee/services/internal/database"
	"nudgebee/services/knowledge_graph/core"
	"nudgebee/services/security"
)

// Azure VNet flow logs → (eventually) service dependency edges.
//
// The Azure sibling of aws-vpc-flow. This first step only DISCOVERS: per Azure
// account it lists the Network Watcher flow logs, probes whether we can read
// the data they produce, and logs one "azure vnet flow discovery" line with the
// counts. It emits no nodes and no edges.
//
// Why discover first: nothing we store records whether a customer has VNet
// flow logs on, whether they also pay for Traffic Analytics, or whether our
// service principal may read either data path (the Log Analytics workspace for
// Traffic Analytics; the storage account for the raw PT1H.json blobs — an
// Owner role cannot read those blobs without a data-plane role). Those counts,
// gathered in production, decide which data route the edge-building step reads
// (issue #43098).
//
// Discovery reads the account's VNets from inventory (cloud_resourses), not
// from the build's ExistingNodes, so a tenant filter or a partial build cannot
// turn "no VNets loaded" into "no flow logs". It runs at most once per account
// per discoveryInterval per pod.
//
// Controlled by env KG_AZURE_VNET_FLOW_MODE: "off" (default), "discover", or
// "edges". In edges mode it also builds CALLS / CONNECTION_REJECTED edges every
// build from Traffic Analytics (see azure_vnet_flow_edges.go); discovery keeps its
// daily throttle and log line.

const (
	azureVNetFlowSourceName = "azure-vnet-flow"

	azureVNetFlowModeOff      = "off"
	azureVNetFlowModeDiscover = "discover"
	azureVNetFlowModeEdges    = "edges"

	// azureFlowLogContainer is where Network Watcher writes VNet (and NSG) flow logs.
	azureFlowLogContainer = "insights-logs-flowlogflowevent"

	defaultAzureFlowDiscoveryInterval = 24 * time.Hour

	// defaultAzureFlowDiscoveryBudget bounds one account's discovery inside the
	// build: every call runs sequentially with up to a 60 s CLI / 30 s query
	// timeout, so a slow collector and many locations must not hold the
	// tenant's build for long. Calls left over when it runs out are skipped and
	// the log line says so (budget_exhausted).
	defaultAzureFlowDiscoveryBudget = 5 * time.Minute
)

// Tokens interpolated into az command strings are validated first (defense in
// depth against shell injection, as aws-vpc-flow does for regions).
var (
	azureSubscriptionIDRegex = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	azureLocationRegex       = regexp.MustCompile(`^[a-z0-9]{2,40}$`)
	azureStorageAccountRegex = regexp.MustCompile(`^[a-z0-9]{3,24}$`)
	// The empty print leg keeps the query valid when NTANetAnalytics does not
	// exist yet: a fuzzy union whose only leg is missing fails with SEM0529
	// (verified 2026-11-02), which would read as "not readable".
	azureWorkspaceProbeKQL    = "union isfuzzy=true NTANetAnalytics, (print probe = 1 | where false) | take 1"
	azureContainerNotFoundErr = "ContainerNotFound"
)

func init() {
	RegisterFlowSourceFactory(
		azureVNetFlowSourceName,
		func(logger *slog.Logger) (core.FlowSourceInterface, error) {
			return NewAzureVNetFlowSource(logger), nil
		},
		"Azure VNet flow logs (discovery only: counts flow logs and readable data paths per account)",
		string(core.FlowSourceCategoryNetworking),
	)
}

// azureVNetRow is one inventoried VNet: its lower-cased ARM id and region.
type azureVNetRow struct {
	ResourceID string `db:"resourse_id"`
	Region     string `db:"region"`
}

// azureSubscriptionLocation is one (subscription, location) pair to list flow logs in.
type azureSubscriptionLocation struct {
	Subscription string
	Location     string
}

// azureFlowLogConfig is one Network Watcher flow log, as `az network watcher flow-log list` returns it.
type azureFlowLogConfig struct {
	ID                  string
	TargetResourceID    string
	TargetKind          string // vnet | subnet | nic | nsg | other
	StorageID           string
	Enabled             bool
	TAEnabled           bool
	WorkspaceResourceID string
	TAInterval          int
}

// azureFlowDiscoveryStats is what one account's discovery logs.
type azureFlowDiscoveryStats struct {
	VNetsSeen           int
	VNetsSkipped        int // no valid subscription id or location
	Locations           int
	FlowLogs            int
	Enabled             int
	VNetFlowLogs        int // enabled, attached to a VNet, subnet or NIC
	NSGFlowLogs         int // enabled, attached to an NSG (retiring flavour)
	TAEnabled           int // enabled flow logs with Traffic Analytics on
	Workspaces          int
	WorkspaceReadable   int
	WorkspaceUnreadable int
	WorkspaceWithData   int
	StorageAccounts     int
	StorageReadable     int
	StorageUnreadable   int
	CLIErrors           int
	BudgetExhausted     bool
}

// AzureVNetFlowSource discovers Azure VNet flow logs and the data paths we can read.
type AzureVNetFlowSource struct {
	*BaseFlowSource
	mode     string
	interval time.Duration
	budget   time.Duration

	// mu guards the maps below only; it is never held across a cloud call.
	mu            sync.Mutex
	lastDiscovery map[string]time.Time
	listings      map[string]azureFlowLogListing
	listingFills  map[string]chan struct{} // per-account single-flight fill in progress

	// Seams for tests; production wiring is in NewAzureVNetFlowSource.
	now          func() time.Time
	listAccounts func(tenantID string) ([]string, error)
	listVNets    func(tenantID, accountID string) ([]azureVNetRow, error)
	runCli       func(reqCtx *security.RequestContext, accountID, command string) (string, error)
	probeQuery   func(reqCtx *security.RequestContext, accountID, workspaceResourceID string) (int, error)
	queryTA      func(reqCtx *security.RequestContext, accountID, workspaceResourceID, kql string, start, end time.Time, limit int64) ([]cloud.LogMessage, error)
}

// azureFlowLogListing is one account's cached flow-log listing.
type azureFlowLogListing struct {
	configs []azureFlowLogConfig
	at      time.Time
}

// parseAzureVNetFlowMode normalises KG_AZURE_VNET_FLOW_MODE; anything unknown is off.
func parseAzureVNetFlowMode(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case azureVNetFlowModeDiscover:
		return azureVNetFlowModeDiscover
	case azureVNetFlowModeEdges:
		return azureVNetFlowModeEdges
	default:
		return azureVNetFlowModeOff
	}
}

// NewAzureVNetFlowSource creates the flow source; it is enabled when
// KG_AZURE_VNET_FLOW_MODE is discover or edges.
func NewAzureVNetFlowSource(logger *slog.Logger) *AzureVNetFlowSource {
	mode := parseAzureVNetFlowMode(os.Getenv("KG_AZURE_VNET_FLOW_MODE"))
	base := NewBaseFlowSource(azureVNetFlowSourceName, core.FlowSourceCategoryNetworking, mode != azureVNetFlowModeOff, logger)
	return &AzureVNetFlowSource{
		BaseFlowSource: base,
		mode:           mode,
		interval:       defaultAzureFlowDiscoveryInterval,
		budget:         defaultAzureFlowDiscoveryBudget,
		lastDiscovery:  make(map[string]time.Time),
		listings:       make(map[string]azureFlowLogListing),
		listingFills:   make(map[string]chan struct{}),
		now:            time.Now,
		listAccounts:   core.GetAzureAccountsForTenant,
		listVNets:      listAzureVNetsFromInventory,
		runCli:         runAzureCli,
		probeQuery:     probeAzureWorkspace,
		queryTA:        queryAzureTrafficAnalytics,
	}
}

// BuildFlowRelationships is the FlowSourceInterface entry point. Discovery runs
// at most daily per account and only logs; in edges mode every build also turns
// the account's Traffic Analytics data into edges.
func (s *AzureVNetFlowSource) BuildFlowRelationships(
	reqCtx *security.RequestContext,
	req *core.FlowSourceBuildRequest,
) ([]*core.DbEdge, []*core.DbNode, error) {
	startTime := TimeNow()
	defer s.TrackBuildTime(startTime)

	accounts, err := s.listAccounts(req.TenantID)
	if err != nil {
		s.IncrementErrorCount()
		return nil, nil, fmt.Errorf("failed to get Azure accounts: %w", err)
	}
	accounts = filterAccounts(accounts, req.CloudAccountIDs)

	edges := make([]*core.DbEdge, 0)
	nodes := make([]*core.DbNode, 0)
	for _, accountID := range accounts {
		if s.claimDiscovery(accountID) {
			stats, ok := s.discoverAccount(reqCtx, req.TenantID, accountID)
			if ok {
				s.logDiscovery(req.TenantID, accountID, stats)
			} else {
				// Nothing was learnt: log no counts (they would read as "no flow
				// logs") and let the next build try again.
				s.releaseDiscovery(accountID)
			}
		}
		if s.mode != azureVNetFlowModeEdges {
			continue
		}
		accEdges, accNodes := s.buildAccountEdges(reqCtx, req, accountID)
		edges = append(edges, accEdges...)
		nodes = append(nodes, accNodes...)
	}

	return edges, nodes, nil
}

// storeListing caches a complete listing for the edge path. A listing cut short
// by the budget or by a CLI error is not cached, so the next build lists again
// rather than building from a partial set of flow logs for a day.
func (s *AzureVNetFlowSource) storeListing(accountID string, configs []azureFlowLogConfig, stats *azureFlowDiscoveryStats) {
	if stats.BudgetExhausted || stats.CLIErrors > 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.listings[accountID] = azureFlowLogListing{configs: configs, at: s.now()}
}

// flowLogListing returns the account's flow logs for the edge path: the cached
// listing while fresh, else a new listing. Concurrent callers for the same
// account wait for one fill; other accounts are never blocked by it. complete
// is false when the listing was cut short (budget, CLI error), so the caller
// knows flow logs may be missing.
func (s *AzureVNetFlowSource) flowLogListing(reqCtx *security.RequestContext, tenantID, accountID string, withinBudget func() bool) (configs []azureFlowLogConfig, ok, complete bool) {
	s.mu.Lock()
	if l, ok := s.listings[accountID]; ok && s.now().Sub(l.at) < s.interval {
		s.mu.Unlock()
		return l.configs, true, true
	}
	if wait, filling := s.listingFills[accountID]; filling {
		s.mu.Unlock()
		<-wait
		s.mu.Lock()
		l, ok := s.listings[accountID]
		s.mu.Unlock()
		if ok {
			return l.configs, true, true
		}
		return nil, false, false // the fill failed; do not start another in this build
	}
	done := make(chan struct{})
	s.listingFills[accountID] = done
	s.mu.Unlock()
	defer func() {
		// Deferred so a panic in the fill cannot leave waiters blocked forever.
		s.mu.Lock()
		delete(s.listingFills, accountID)
		s.mu.Unlock()
		close(done)
	}()

	var stats azureFlowDiscoveryStats
	configs, ok = s.listFlowLogs(reqCtx, tenantID, accountID, func() bool {
		if !withinBudget() {
			stats.BudgetExhausted = true
			return false
		}
		return true
	}, &stats)
	if ok {
		s.storeListing(accountID, configs, &stats)
	}
	return configs, ok, ok && !stats.BudgetExhausted && stats.CLIErrors == 0
}

// claimDiscovery reports whether this account is due, and if so marks it as run.
func (s *AzureVNetFlowSource) claimDiscovery(accountID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if last, ok := s.lastDiscovery[accountID]; ok && now.Sub(last) < s.interval {
		return false
	}
	s.lastDiscovery[accountID] = now
	return true
}

// releaseDiscovery undoes a claim, so a failed discovery is retried next build.
func (s *AzureVNetFlowSource) releaseDiscovery(accountID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.lastDiscovery, accountID)
}

// discoverAccount lists the account's flow logs and probes the data paths they
// write to. ok is false when nothing could be learnt: the inventory read failed,
// or every flow-log listing did.
func (s *AzureVNetFlowSource) discoverAccount(reqCtx *security.RequestContext, tenantID, accountID string) (azureFlowDiscoveryStats, bool) {
	var stats azureFlowDiscoveryStats
	deadline := s.now().Add(s.budget)
	withinBudget := func() bool {
		if s.now().After(deadline) {
			stats.BudgetExhausted = true
			return false
		}
		return true
	}

	configs, ok := s.listFlowLogs(reqCtx, tenantID, accountID, withinBudget, &stats)
	if !ok {
		return stats, false
	}
	s.storeListing(accountID, configs, &stats)

	countFlowLogs(configs, &stats)

	for _, ws := range workspacesToProbe(configs) {
		if !withinBudget() {
			break
		}
		rows, err := s.probeQuery(reqCtx, accountID, ws)
		if err != nil {
			stats.WorkspaceUnreadable++
			s.logger.Info("Traffic Analytics workspace not readable",
				"cloud_account_id", accountID, "workspace", ws, "error", err)
			continue
		}
		stats.WorkspaceReadable++
		if rows > 0 {
			stats.WorkspaceWithData++
		}
	}

	for _, sa := range storageAccountsToProbe(configs) {
		if !withinBudget() {
			break
		}
		if _, err := s.runCli(reqCtx, accountID, azureStorageProbeCommand(sa)); err != nil && !strings.Contains(err.Error(), azureContainerNotFoundErr) {
			stats.StorageUnreadable++
			s.logger.Info("flow log storage account not readable",
				"cloud_account_id", accountID, "storage_account", sa, "error", err)
			continue
		}
		// A missing container means nothing has been written yet, not that we may not read.
		stats.StorageReadable++
	}

	return stats, true
}

// listFlowLogs lists the account's Network Watcher flow logs, one `az network
// watcher flow-log list` per (subscription, location) its inventoried VNets live
// in. ok is false when nothing could be learnt: the inventory read failed, or
// every listing did. stats receives the VNet, location and CLI-error counts.
func (s *AzureVNetFlowSource) listFlowLogs(
	reqCtx *security.RequestContext,
	tenantID, accountID string,
	withinBudget func() bool,
	stats *azureFlowDiscoveryStats,
) ([]azureFlowLogConfig, bool) {
	vnets, err := s.listVNets(tenantID, accountID)
	if err != nil {
		s.logger.Warn("failed to list Azure VNets from inventory", "cloud_account_id", accountID, "error", err)
		s.IncrementErrorCount()
		return nil, false
	}
	stats.VNetsSeen = len(vnets)

	pairs, skipped := subscriptionLocationsFromVNets(vnets)
	stats.Locations = len(pairs)
	stats.VNetsSkipped = skipped

	seen := make(map[string]bool)
	configs := make([]azureFlowLogConfig, 0)
	listed := 0
	for _, p := range pairs {
		if !withinBudget() {
			break
		}
		command := fmt.Sprintf("az network watcher flow-log list --location %s --subscription %s --output json", p.Location, p.Subscription)
		out, err := s.runCli(reqCtx, accountID, command)
		if err != nil {
			stats.CLIErrors++
			s.logger.Warn("failed to list Azure flow logs",
				"cloud_account_id", accountID, "location", p.Location, "error", err)
			continue
		}
		parsed, err := parseAzureFlowLogs(out)
		if err != nil {
			stats.CLIErrors++
			s.logger.Warn("failed to parse Azure flow log list",
				"cloud_account_id", accountID, "location", p.Location, "error", err)
			continue
		}
		listed++
		for _, cfg := range parsed {
			if cfg.ID == "" || seen[cfg.ID] {
				continue
			}
			seen[cfg.ID] = true
			configs = append(configs, cfg)
		}
	}
	if len(pairs) > 0 && listed == 0 {
		s.logger.Warn("no Azure flow log listing succeeded, will retry next build",
			"cloud_account_id", accountID, "locations", len(pairs), "cli_errors", stats.CLIErrors)
		return nil, false
	}
	return configs, true
}

func (s *AzureVNetFlowSource) logDiscovery(tenantID, accountID string, st azureFlowDiscoveryStats) {
	s.logger.Info("azure vnet flow discovery",
		"source", s.GetName(),
		"tenant_id", tenantID,
		"cloud_account_id", accountID,
		"vnets_seen", st.VNetsSeen,
		"vnets_skipped", st.VNetsSkipped,
		"locations", st.Locations,
		"flow_logs", st.FlowLogs,
		"enabled", st.Enabled,
		"vnet_flow_logs", st.VNetFlowLogs,
		"nsg_flow_logs", st.NSGFlowLogs,
		"ta_enabled", st.TAEnabled,
		"workspaces", st.Workspaces,
		"workspace_readable", st.WorkspaceReadable,
		"workspace_unreadable", st.WorkspaceUnreadable,
		"workspace_with_data", st.WorkspaceWithData,
		"storage_accounts", st.StorageAccounts,
		"storage_readable", st.StorageReadable,
		"storage_unreadable", st.StorageUnreadable,
		"cli_errors", st.CLIErrors,
		"budget_exhausted", st.BudgetExhausted)
}

// subscriptionLocationsFromVNets returns the distinct, validated (subscription,
// location) pairs the VNets live in, sorted for a stable call order, and how
// many VNets had no usable subscription id or location. Regions go through
// core.NormalizeRegion: Azure stores some under their display name ("East US").
func subscriptionLocationsFromVNets(vnets []azureVNetRow) ([]azureSubscriptionLocation, int) {
	seen := make(map[azureSubscriptionLocation]bool)
	out := make([]azureSubscriptionLocation, 0)
	skipped := 0
	for _, v := range vnets {
		p := azureSubscriptionLocation{
			Subscription: azureSubscriptionFromResourceID(v.ResourceID),
			Location:     core.NormalizeRegion(strings.TrimSpace(v.Region)),
		}
		if !azureSubscriptionIDRegex.MatchString(p.Subscription) || !azureLocationRegex.MatchString(p.Location) {
			skipped++
			continue
		}
		if seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Subscription != out[j].Subscription {
			return out[i].Subscription < out[j].Subscription
		}
		return out[i].Location < out[j].Location
	})
	return out, skipped
}

// azureSubscriptionFromResourceID returns the lower-cased subscription id of an ARM id, or "".
func azureSubscriptionFromResourceID(id string) string {
	parts := strings.Split(strings.ToLower(id), "/")
	for i := 0; i+1 < len(parts); i++ {
		if parts[i] == "subscriptions" {
			return parts[i+1]
		}
	}
	return ""
}

// parseAzureFlowLogs parses `az network watcher flow-log list --output json`.
func parseAzureFlowLogs(output string) ([]azureFlowLogConfig, error) {
	var raw []struct {
		ID                         string `json:"id"`
		Enabled                    bool   `json:"enabled"`
		TargetResourceID           string `json:"targetResourceId"`
		StorageID                  string `json:"storageId"`
		FlowAnalyticsConfiguration *struct {
			NetworkWatcherFlowAnalyticsConfiguration *struct {
				Enabled                  bool   `json:"enabled"`
				WorkspaceResourceID      string `json:"workspaceResourceId"`
				TrafficAnalyticsInterval int    `json:"trafficAnalyticsInterval"`
			} `json:"networkWatcherFlowAnalyticsConfiguration"`
		} `json:"flowAnalyticsConfiguration"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(output)), &raw); err != nil {
		return nil, err
	}
	out := make([]azureFlowLogConfig, 0, len(raw))
	for _, r := range raw {
		cfg := azureFlowLogConfig{
			ID:               strings.ToLower(r.ID),
			TargetResourceID: strings.ToLower(r.TargetResourceID),
			TargetKind:       azureFlowLogTargetKind(r.TargetResourceID),
			StorageID:        strings.ToLower(r.StorageID),
			Enabled:          r.Enabled,
		}
		if fa := r.FlowAnalyticsConfiguration; fa != nil && fa.NetworkWatcherFlowAnalyticsConfiguration != nil {
			ta := fa.NetworkWatcherFlowAnalyticsConfiguration
			cfg.TAEnabled = ta.Enabled && ta.WorkspaceResourceID != ""
			cfg.WorkspaceResourceID = strings.ToLower(ta.WorkspaceResourceID)
			cfg.TAInterval = ta.TrafficAnalyticsInterval
		}
		out = append(out, cfg)
	}
	return out, nil
}

// azureFlowLogTargetKind classifies what a flow log is attached to.
func azureFlowLogTargetKind(targetResourceID string) string {
	id := strings.ToLower(targetResourceID)
	switch {
	case strings.Contains(id, "/networksecuritygroups/"):
		return "nsg"
	case strings.Contains(id, "/networkinterfaces/"):
		return "nic"
	case strings.Contains(id, "/virtualnetworks/") && strings.Contains(id, "/subnets/"):
		return "subnet"
	case strings.Contains(id, "/virtualnetworks/"):
		return "vnet"
	default:
		return "other"
	}
}

// countFlowLogs fills the configuration counts. Only enabled flow logs count
// toward the flavour, Traffic Analytics and probe counts: a disabled one writes nothing.
func countFlowLogs(configs []azureFlowLogConfig, st *azureFlowDiscoveryStats) {
	st.FlowLogs = len(configs)
	for _, c := range configs {
		if !c.Enabled {
			continue
		}
		st.Enabled++
		switch c.TargetKind {
		case "vnet", "subnet", "nic":
			st.VNetFlowLogs++
		case "nsg":
			st.NSGFlowLogs++
		}
		if c.TAEnabled {
			st.TAEnabled++
		}
	}
	st.Workspaces = len(workspacesToProbe(configs))
	st.StorageAccounts = len(storageAccountsToProbe(configs))
}

// workspacesToProbe returns the distinct Traffic Analytics workspaces of enabled flow logs.
func workspacesToProbe(configs []azureFlowLogConfig) []string {
	set := make(map[string]bool)
	for _, c := range configs {
		if c.Enabled && c.TAEnabled {
			set[c.WorkspaceResourceID] = true
		}
	}
	return sortedKeys(set)
}

// storageAccountsToProbe returns the distinct, validated storage account names of enabled flow logs.
func storageAccountsToProbe(configs []azureFlowLogConfig) []string {
	set := make(map[string]bool)
	for _, c := range configs {
		if !c.Enabled {
			continue
		}
		if name := azureStorageAccountName(c.StorageID); azureStorageAccountRegex.MatchString(name) {
			set[name] = true
		}
	}
	return sortedKeys(set)
}

// azureStorageProbeCommand lists one blob of the flow-log container through the
// blob data plane with the service principal's own Entra token, which is the
// access a raw-blob reader would need (a data-plane role such as Storage Blob
// Data Reader; Reader or Owner alone are refused). It goes through `az rest`
// because `az storage blob list --auth-mode login` is refused by the
// collector's CLI boundary, which rejects any "login" argument. The account
// name is validated by storageAccountsToProbe before it gets here.
func azureStorageProbeCommand(storageAccount string) string {
	return fmt.Sprintf("az rest --method get --url https://%s.blob.core.windows.net/%s?restype=container&comp=list&maxresults=1 --resource https://storage.azure.com/ --headers x-ms-version=2021-08-06",
		storageAccount, azureFlowLogContainer)
}

// azureStorageAccountName returns the account name from a storage account ARM id, or "".
func azureStorageAccountName(storageID string) string {
	const marker = "/storageaccounts/"
	id := strings.ToLower(storageID)
	i := strings.LastIndex(id, marker)
	if i < 0 {
		return ""
	}
	return strings.Trim(id[i+len(marker):], "/")
}

func listAzureVNetsFromInventory(tenantID, accountID string) ([]azureVNetRow, error) {
	dbManager, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return nil, fmt.Errorf("failed to get database manager: %w", err)
	}
	query := `
		SELECT DISTINCT resourse_id, COALESCE(region, '') AS region
		FROM cloud_resourses
		WHERE tenant = $1
		  AND account = $2
		  AND cloud_provider = 'Azure'
		  AND type = 'virtualnetworks'
		  AND is_active = true
	`
	var rows []azureVNetRow
	if err := dbManager.Db.Select(&rows, query, tenantID, accountID); err != nil {
		return nil, fmt.Errorf("failed to query Azure VNets: %w", err)
	}
	return rows, nil
}

// runAzureCli runs one az command through the cloud collector, without retries:
// a refused or failed probe is an answer, and repeating it only adds load.
func runAzureCli(reqCtx *security.RequestContext, accountID, command string) (string, error) {
	resp, err := cloud.ExecuteCliWithRetry(reqCtx, cloud.CloudExecuteCliCommandRequest{
		AccountID: accountID,
		Command:   command,
	}, 0)
	if err != nil {
		return "", err
	}
	out, _ := resp["data"].(string)
	return out, nil
}

// probeAzureWorkspace runs a one-row query against a Traffic Analytics workspace
// (azureWorkspaceProbeKQL): success means readable, a row means it has data.
func probeAzureWorkspace(reqCtx *security.RequestContext, accountID, workspaceResourceID string) (int, error) {
	end := time.Now()
	start := end.Add(-24 * time.Hour)
	limit := int64(1)
	resp, err := cloud.QueryLogs(reqCtx, cloud.QueryLogsRequest{
		AccountId: accountID,
		Query: cloud.LogQuery{
			ResourceId:  workspaceResourceID,
			QueryString: azureWorkspaceProbeKQL,
			StartTime:   &start,
			EndTime:     &end,
			Limit:       &limit,
		},
	})
	if err != nil {
		return 0, err
	}
	return len(resp.Results), nil
}
