package flow_sources

import (
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"nudgebee/services/knowledge_graph/core"
	"nudgebee/services/security"
)

const (
	testAzureSubA = "00000000-0000-0000-0000-00000000000a"
	testAzureSubB = "00000000-0000-0000-0000-00000000000b"
)

func testVNetID(sub, rg, name string) string {
	return "/subscriptions/" + sub + "/resourcegroups/" + rg + "/providers/microsoft.network/virtualnetworks/" + name
}

func TestParseAzureVNetFlowMode(t *testing.T) {
	cases := map[string]string{
		"":          azureVNetFlowModeOff,
		"off":       azureVNetFlowModeOff,
		"discover":  azureVNetFlowModeDiscover,
		" Discover": azureVNetFlowModeDiscover,
		"true":      azureVNetFlowModeOff, // not a mode: stays off rather than guessing
		"edges":     azureVNetFlowModeEdges,
		" EDGES ":   azureVNetFlowModeEdges,
	}
	for in, want := range cases {
		if got := parseAzureVNetFlowMode(in); got != want {
			t.Errorf("parseAzureVNetFlowMode(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSubscriptionLocationsFromVNets(t *testing.T) {
	vnets := []azureVNetRow{
		{ResourceID: testVNetID(testAzureSubB, "rg1", "vnet-1"), Region: "eastus"},
		{ResourceID: testVNetID(testAzureSubA, "rg1", "vnet-2"), Region: "westeurope"},
		{ResourceID: testVNetID(testAzureSubA, "rg2", "vnet-3"), Region: "westeurope"},  // same pair
		{ResourceID: testVNetID(testAzureSubA, "rg3", "vnet-4"), Region: "EastUS"},      // case folded
		{ResourceID: testVNetID(testAzureSubB, "rg5", "vnet-6"), Region: "West Europe"}, // display name
		{ResourceID: testVNetID(testAzureSubA, "rg4", "vnet-5"), Region: "eastus;rm"},   // rejected
		{ResourceID: "/subscriptions/not-a-guid/resourcegroups/x/providers/microsoft.network/virtualnetworks/y", Region: "eastus"},
		{ResourceID: "", Region: "eastus"},
	}
	got, skipped := subscriptionLocationsFromVNets(vnets)
	want := []azureSubscriptionLocation{
		{Subscription: testAzureSubA, Location: "eastus"},
		{Subscription: testAzureSubA, Location: "westeurope"},
		{Subscription: testAzureSubB, Location: "eastus"},
		{Subscription: testAzureSubB, Location: "westeurope"},
	}
	if skipped != 3 {
		t.Errorf("skipped = %d, want 3 (bad region, bad subscription, empty id)", skipped)
	}
	if len(got) != len(want) {
		t.Fatalf("got %d pairs %+v, want %d", len(got), got, len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("pair %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}

// testFlowLogList mirrors the shape `az network watcher flow-log list --output json` returns.
const testFlowLogList = `[
  {
    "enabled": true,
    "id": "/subscriptions/00000000-0000-0000-0000-00000000000a/resourceGroups/NetworkWatcherRG/providers/Microsoft.Network/networkWatchers/NetworkWatcher_eastus/flowLogs/vnet-ta",
    "targetResourceId": "/subscriptions/00000000-0000-0000-0000-00000000000a/resourceGroups/rg1/providers/Microsoft.Network/virtualNetworks/vnet-1",
    "storageId": "/subscriptions/00000000-0000-0000-0000-00000000000a/resourceGroups/rg1/providers/Microsoft.Storage/storageAccounts/flowlogsa1",
    "flowAnalyticsConfiguration": {"networkWatcherFlowAnalyticsConfiguration": {
      "enabled": true, "trafficAnalyticsInterval": 60,
      "workspaceResourceId": "/subscriptions/00000000-0000-0000-0000-00000000000a/resourceGroups/rg1/providers/Microsoft.OperationalInsights/workspaces/law-1"}}
  },
  {
    "enabled": true,
    "id": "/subscriptions/00000000-0000-0000-0000-00000000000a/resourceGroups/NetworkWatcherRG/providers/Microsoft.Network/networkWatchers/NetworkWatcher_eastus/flowLogs/subnet-blobs",
    "targetResourceId": "/subscriptions/00000000-0000-0000-0000-00000000000a/resourceGroups/rg1/providers/Microsoft.Network/virtualNetworks/vnet-2/subnets/app",
    "storageId": "/subscriptions/00000000-0000-0000-0000-00000000000a/resourceGroups/rg1/providers/Microsoft.Storage/storageAccounts/flowlogsa2",
    "flowAnalyticsConfiguration": {"networkWatcherFlowAnalyticsConfiguration": {"enabled": false, "trafficAnalyticsInterval": 0}}
  },
  {
    "enabled": true,
    "id": "/subscriptions/00000000-0000-0000-0000-00000000000a/resourceGroups/NetworkWatcherRG/providers/Microsoft.Network/networkWatchers/NetworkWatcher_eastus/flowLogs/nsg-old",
    "targetResourceId": "/subscriptions/00000000-0000-0000-0000-00000000000a/resourceGroups/rg1/providers/Microsoft.Network/networkSecurityGroups/nsg-1",
    "storageId": "/subscriptions/00000000-0000-0000-0000-00000000000a/resourceGroups/rg1/providers/Microsoft.Storage/storageAccounts/flowlogsa1"
  },
  {
    "enabled": false,
    "id": "/subscriptions/00000000-0000-0000-0000-00000000000a/resourceGroups/NetworkWatcherRG/providers/Microsoft.Network/networkWatchers/NetworkWatcher_eastus/flowLogs/off",
    "targetResourceId": "/subscriptions/00000000-0000-0000-0000-00000000000a/resourceGroups/rg1/providers/Microsoft.Network/networkInterfaces/nic-1",
    "storageId": "/subscriptions/00000000-0000-0000-0000-00000000000a/resourceGroups/rg1/providers/Microsoft.Storage/storageAccounts/flowlogsa3",
    "flowAnalyticsConfiguration": {"networkWatcherFlowAnalyticsConfiguration": {
      "enabled": true,
      "workspaceResourceId": "/subscriptions/00000000-0000-0000-0000-00000000000a/resourceGroups/rg1/providers/Microsoft.OperationalInsights/workspaces/law-2"}}
  }
]`

func TestParseAzureFlowLogs(t *testing.T) {
	cfgs, err := parseAzureFlowLogs(testFlowLogList)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(cfgs) != 4 {
		t.Fatalf("got %d configs, want 4", len(cfgs))
	}
	wantKinds := []string{"vnet", "subnet", "nsg", "nic"}
	for i, k := range wantKinds {
		if cfgs[i].TargetKind != k {
			t.Errorf("config %d kind = %q, want %q", i, cfgs[i].TargetKind, k)
		}
	}
	if !cfgs[0].TAEnabled || cfgs[0].TAInterval != 60 || !strings.HasSuffix(cfgs[0].WorkspaceResourceID, "/workspaces/law-1") {
		t.Errorf("config 0 Traffic Analytics not parsed: %+v", cfgs[0])
	}
	if cfgs[1].TAEnabled || cfgs[2].TAEnabled {
		t.Errorf("configs 1 and 2 have no Traffic Analytics: %+v %+v", cfgs[1], cfgs[2])
	}
	if cfgs[3].Enabled {
		t.Errorf("config 3 is disabled: %+v", cfgs[3])
	}

	if _, err := parseAzureFlowLogs("ERROR: not json"); err == nil {
		t.Error("expected an error for non-JSON output")
	}
}

func TestAzureStorageAccountName(t *testing.T) {
	cases := map[string]string{
		"/subscriptions/x/resourceGroups/rg/providers/Microsoft.Storage/storageAccounts/FlowLogSA1": "flowlogsa1",
		"/subscriptions/x/resourceGroups/rg/providers/Microsoft.Storage/storageAccounts/sa/":        "sa",
		"": "",
		"/subscriptions/x/resourceGroups/rg/providers/Microsoft.Network/virtualNetworks/v": "",
	}
	for in, want := range cases {
		if got := azureStorageAccountName(in); got != want {
			t.Errorf("azureStorageAccountName(%q) = %q, want %q", in, got, want)
		}
	}
}

func newTestAzureVNetFlowSource() *AzureVNetFlowSource {
	s := NewAzureVNetFlowSource(slog.Default())
	s.listVNets = func(_, _ string) ([]azureVNetRow, error) {
		return []azureVNetRow{
			{ResourceID: testVNetID(testAzureSubA, "rg1", "vnet-1"), Region: "eastus"},
			{ResourceID: testVNetID(testAzureSubA, "rg1", "vnet-2"), Region: "eastus"},
			{ResourceID: testVNetID(testAzureSubB, "rg9", "vnet-9"), Region: "westus"},
		}, nil
	}
	return s
}

func TestDiscoverAccountCounts(t *testing.T) {
	s := newTestAzureVNetFlowSource()
	var commands []string
	s.runCli = func(_ *security.RequestContext, _ string, command string) (string, error) {
		commands = append(commands, command)
		switch {
		case strings.Contains(command, "--subscription "+testAzureSubB):
			return "", errors.New("cloud collector returned status 500: AuthorizationFailed")
		case strings.Contains(command, "flow-log list"):
			return testFlowLogList, nil
		case strings.Contains(command, "https://flowlogsa1.blob.core.windows.net/"):
			return "[]", nil
		case strings.Contains(command, "https://flowlogsa2.blob.core.windows.net/"):
			return "", errors.New("cloud collector returned status 500: az CLI command failed, Stderr: ErrorCode:ContainerNotFound")
		}
		return "", errors.New("unexpected command: " + command)
	}
	probed := 0
	s.probeQuery = func(_ *security.RequestContext, _, ws string) (int, error) {
		probed++
		if strings.HasSuffix(ws, "/workspaces/law-1") {
			return 1, nil
		}
		return 0, errors.New("unexpected workspace " + ws)
	}

	st, ok := s.discoverAccount(nil, "tenant-1", "acct-1")
	if !ok {
		t.Fatal("discovery with one successful listing should be ok")
	}

	want := azureFlowDiscoveryStats{
		VNetsSeen:         3,
		Locations:         2,
		FlowLogs:          4,
		Enabled:           3,
		VNetFlowLogs:      2,
		NSGFlowLogs:       1,
		TAEnabled:         1,
		Workspaces:        1, // law-2 belongs to a disabled flow log
		WorkspaceReadable: 1,
		WorkspaceWithData: 1,
		StorageAccounts:   2, // flowlogsa3 belongs to a disabled flow log
		StorageReadable:   2, // flowlogsa2's missing container is "nothing written yet"
		CLIErrors:         1,
	}
	if st != want {
		t.Errorf("stats = %+v\nwant    %+v", st, want)
	}
	if probed != 1 {
		t.Errorf("probed %d workspaces, want 1", probed)
	}
	for _, c := range commands {
		if strings.Contains(c, "flowlogsa3") {
			t.Errorf("probed the storage account of a disabled flow log: %q", c)
		}
	}
}

func TestDiscoverAccountUnreadablePaths(t *testing.T) {
	s := newTestAzureVNetFlowSource()
	s.runCli = func(_ *security.RequestContext, _ string, command string) (string, error) {
		if strings.Contains(command, "flow-log list") {
			return testFlowLogList, nil
		}
		return "", errors.New("cloud collector returned status 500: AuthorizationPermissionMismatch")
	}
	s.probeQuery = func(_ *security.RequestContext, _, _ string) (int, error) {
		return 0, errors.New("cloud collector returned status 500: InsufficientAccessError")
	}

	st, _ := s.discoverAccount(nil, "tenant-1", "acct-1")
	if st.WorkspaceReadable != 0 || st.WorkspaceUnreadable != 1 {
		t.Errorf("workspace readable/unreadable = %d/%d, want 0/1", st.WorkspaceReadable, st.WorkspaceUnreadable)
	}
	if st.StorageReadable != 0 || st.StorageUnreadable != 2 {
		t.Errorf("storage readable/unreadable = %d/%d, want 0/2", st.StorageReadable, st.StorageUnreadable)
	}
}

func TestDiscoverAccountNoVNets(t *testing.T) {
	s := NewAzureVNetFlowSource(slog.Default())
	s.listVNets = func(_, _ string) ([]azureVNetRow, error) { return nil, nil }
	s.runCli = func(_ *security.RequestContext, _, command string) (string, error) {
		t.Errorf("no VNets, so no CLI call expected; got %q", command)
		return "", nil
	}
	st, ok := s.discoverAccount(nil, "tenant-1", "acct-1")
	if !ok || st != (azureFlowDiscoveryStats{}) {
		t.Errorf("stats = %+v ok=%v, want zero and ok (no VNets is a real answer)", st, ok)
	}
}

func TestDiscoverAccountFailuresAreNotZeroCounts(t *testing.T) {
	s := newTestAzureVNetFlowSource()
	s.listVNets = func(_, _ string) ([]azureVNetRow, error) { return nil, errors.New("connection refused") }
	if _, ok := s.discoverAccount(nil, "tenant-1", "acct-1"); ok {
		t.Error("an inventory read failure must not report ok")
	}

	s = newTestAzureVNetFlowSource()
	s.runCli = func(_ *security.RequestContext, _, command string) (string, error) {
		if strings.Contains(command, "--subscription "+testAzureSubB) {
			return "", errors.New("cloud collector did not answer within 60s")
		}
		return "ERROR: not json", nil // unparsable listing counts as a failed one
	}
	st, ok := s.discoverAccount(nil, "tenant-1", "acct-1")
	if ok {
		t.Errorf("every listing failed, so ok must be false; stats %+v", st)
	}
	if st.CLIErrors != 2 {
		t.Errorf("cli errors = %d, want 2", st.CLIErrors)
	}
}

func TestDiscoverAccountWorkspaceWithoutData(t *testing.T) {
	s := newTestAzureVNetFlowSource()
	s.runCli = func(_ *security.RequestContext, _, command string) (string, error) {
		if strings.Contains(command, "flow-log list") {
			return testFlowLogList, nil
		}
		return "[]", nil
	}
	s.probeQuery = func(_ *security.RequestContext, _, _ string) (int, error) { return 0, nil }
	st, _ := s.discoverAccount(nil, "tenant-1", "acct-1")
	if st.WorkspaceReadable != 1 || st.WorkspaceWithData != 0 {
		t.Errorf("readable/with-data = %d/%d, want 1/0", st.WorkspaceReadable, st.WorkspaceWithData)
	}
}

func TestDiscoverAccountBudget(t *testing.T) {
	s := newTestAzureVNetFlowSource()
	now := time.Date(2026, 11, 2, 18, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	s.budget = 90 * time.Second
	calls := 0
	s.runCli = func(_ *security.RequestContext, _, command string) (string, error) {
		calls++
		now = now.Add(time.Minute) // every call takes a minute
		if strings.Contains(command, "flow-log list") {
			return testFlowLogList, nil
		}
		return "[]", nil
	}
	s.probeQuery = func(_ *security.RequestContext, _, _ string) (int, error) {
		calls++
		now = now.Add(time.Minute)
		return 1, nil
	}
	st, ok := s.discoverAccount(nil, "tenant-1", "acct-1")
	if !ok || !st.BudgetExhausted {
		t.Errorf("ok=%v budget_exhausted=%v, want true/true", ok, st.BudgetExhausted)
	}
	// 2 listings (0 and 1 min elapsed), then the workspace probe at 2 min is past the 90 s budget.
	if calls != 2 {
		t.Errorf("calls = %d, want 2", calls)
	}
}

func TestBuildFlowRelationshipsScopesAndRetries(t *testing.T) {
	s := newTestAzureVNetFlowSource()
	s.listAccounts = func(string) ([]string, error) { return []string{"acct-1", "acct-2"}, nil }
	var discovered []string
	failing := true
	s.listVNets = func(_, account string) ([]azureVNetRow, error) {
		discovered = append(discovered, account)
		if failing {
			return nil, errors.New("connection refused")
		}
		return nil, nil
	}
	req := &core.FlowSourceBuildRequest{TenantID: "tenant-1", CloudAccountIDs: []string{"acct-2"}}

	edges, nodes, err := s.BuildFlowRelationships(nil, req)
	if err != nil || len(edges) != 0 || len(nodes) != 0 {
		t.Fatalf("got edges=%d nodes=%d err=%v, want none", len(edges), len(nodes), err)
	}
	failing = false
	_, _, _ = s.BuildFlowRelationships(nil, req) // failed run released its claim: retried
	_, _, _ = s.BuildFlowRelationships(nil, req) // successful run holds the claim: skipped

	if want := []string{"acct-2", "acct-2"}; strings.Join(discovered, ",") != strings.Join(want, ",") {
		t.Errorf("discovered %v, want %v (only the requested account, retried once after failure)", discovered, want)
	}

	s.listAccounts = func(string) ([]string, error) { return nil, errors.New("db down") }
	if _, _, err := s.BuildFlowRelationships(nil, &core.FlowSourceBuildRequest{TenantID: "tenant-1"}); err == nil {
		t.Error("an account lookup failure should be returned")
	}
}

func TestClaimDiscoveryThrottle(t *testing.T) {
	s := NewAzureVNetFlowSource(slog.Default())
	now := time.Date(2026, 11, 2, 18, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }

	if !s.claimDiscovery("acct-1") {
		t.Fatal("first claim should run")
	}
	now = now.Add(23 * time.Hour)
	if s.claimDiscovery("acct-1") {
		t.Error("claim within the interval should be skipped")
	}
	if !s.claimDiscovery("acct-2") {
		t.Error("another account is independent")
	}
	now = now.Add(time.Hour)
	if !s.claimDiscovery("acct-1") {
		t.Error("claim after the interval should run")
	}
}

// The collector's Azure CLI boundary refuses any command with a "login"
// argument (it is how it blocks `az login`), so `--auth-mode login` would make
// every storage probe read as "not readable". Verified against the dev
// collector on 2026-11-02; this keeps the probe off that path.
func TestAzureStorageProbeCommandAvoidsLoginArgument(t *testing.T) {
	cmd := azureStorageProbeCommand("flowlogsa1")
	for _, arg := range strings.Fields(cmd) {
		if arg == "login" {
			t.Fatalf("probe command carries a bare login argument: %q", cmd)
		}
	}
	for _, want := range []string{"az rest --method get", "https://flowlogsa1.blob.core.windows.net/" + azureFlowLogContainer + "?", "--resource https://storage.azure.com/"} {
		if !strings.Contains(cmd, want) {
			t.Errorf("probe command %q missing %q", cmd, want)
		}
	}
}
