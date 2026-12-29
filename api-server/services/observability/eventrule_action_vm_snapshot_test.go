package observability

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"nudgebee/services/common"
	"nudgebee/services/eventrule/playbooks"
	"nudgebee/services/relay"
)

// presentationTimeRE matches one common.PresentationTime, for a notice stamped with the wall clock.
const presentationTimeRE = `[A-Z][a-z]{2} \d{2}, \d{4} \d{2}:\d{2}:\d{2} UTC`

// The SSH-target rules are copied from llm-server's vm_execute. Both test
// suites run this one fixture, so neither copy can change alone.
const vmSSHTargetFixture = "../../../llm/llm-server/tools/testdata/vm_ssh_target.json"

type vmSSHTargetCases struct {
	InventorySQL  string `json:"inventory_sql"`
	SSHSourcesSQL string `json:"ssh_sources_sql"`
	Addresses     []struct {
		Name       string          `json:"name"`
		ResourceID string          `json:"resource_id"`
		Meta       json.RawMessage `json:"meta"`
		Want       []string        `json:"want"`
		WantError  bool            `json:"want_error"`
	} `json:"addresses"`
	Allows []struct {
		Name   string          `json:"name"`
		Labels json.RawMessage `json:"labels"`
		IP     string          `json:"ip"`
		Want   bool            `json:"want"`
	} `json:"allows"`
	Selection []struct {
		Name      string   `json:"name"`
		Addresses []string `json:"addresses"`
		Sources   []struct {
			ID     string          `json:"id"`
			Name   string          `json:"name"`
			Key    string          `json:"key"`
			Labels json.RawMessage `json:"labels"`
		} `json:"sources"`
		WantSource string `json:"want_source"`
		WantIP     string `json:"want_ip"`
		WantError  string `json:"want_error"` // "ambiguous" or "none"
	} `json:"selection"`
}

func TestVMSnapshotSSHTargetSharedFixture(t *testing.T) {
	raw, err := os.ReadFile(vmSSHTargetFixture)
	if err != nil {
		t.Fatal(err)
	}
	var cases vmSSHTargetCases
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	if strings.Join(strings.Fields(vmSnapshotInventorySQL), " ") != cases.InventorySQL {
		t.Errorf("VM lookup differs from the fixture:\n%s", vmSnapshotInventorySQL)
	}
	if strings.Join(strings.Fields(vmSnapshotSSHSourcesSQL), " ") != cases.SSHSourcesSQL {
		t.Errorf("SSH datasource lookup differs from the fixture:\n%s", vmSnapshotSSHSourcesSQL)
	}
	for _, tc := range cases.Addresses {
		addrs, err := vmSnapshotAddresses(vmSnapshotVM{ResourceID: tc.ResourceID, Meta: tc.Meta})
		var got []string
		for _, a := range addrs {
			got = append(got, a.String())
		}
		if (err != nil) != tc.WantError || strings.Join(got, ",") != strings.Join(tc.Want, ",") {
			t.Errorf("addresses %q: got %v, %v", tc.Name, got, err)
		}
	}
	for _, tc := range cases.Allows {
		if got := vmSnapshotSSHAllows(tc.Labels, netip.MustParseAddr(tc.IP)); got != tc.Want {
			t.Errorf("allows %q: got %v", tc.Name, got)
		}
	}
	for _, tc := range cases.Selection {
		var sources []vmSnapshotSSHSource
		for _, s := range tc.Sources {
			sources = append(sources, vmSnapshotSSHSource{ID: s.ID, Name: s.Name, Key: s.Key, Labels: s.Labels})
		}
		var addrs []netip.Addr
		for _, a := range tc.Addresses {
			addrs = append(addrs, netip.MustParseAddr(a))
		}
		got, ip, err := chooseVMSnapshotSSHSource(sources, addrs)
		switch tc.WantError {
		case "ambiguous":
			if err == nil || !strings.Contains(err.Error(), "multiple") {
				t.Errorf("selection %q: want ambiguous, got %v", tc.Name, err)
			}
		case "none":
			if !errors.Is(err, errNoVMSnapshotSSHSource) {
				t.Errorf("selection %q: want no source, got %v", tc.Name, err)
			}
		default:
			if err != nil || got.ID != tc.WantSource || ip.String() != tc.WantIP {
				t.Errorf("selection %q: got %q at %v, %v", tc.Name, got.ID, ip, err)
			}
		}
	}
}

// sampleVMSnapshotOutput is the command's output in the shape an Ubuntu 22.04
// VM prints it (free/df/ps/journalctl formats as of procps 3.3 and systemd 249).
const sampleVMSnapshotOutput = `==nb:uptime==
 04:49:40 up 27 min,  1 user,  load average: 1.20, 0.80, 0.35
==nb:cores==
2
==nb:cpu_stat==
cpu  10000 0 2000 80000 500 0 100 0 0 0
cpu  10045 0 2005 80050 500 0 100 0 0 0
==nb:memory==
               total        used        free      shared  buff/cache   available
Mem:            3861        3415         140           3         305         406
Swap:              0           0           0
==nb:disk==
Filesystem      Size  Used Avail Use% Mounted on
/dev/root        29G  2.1G   27G   7% /
/dev/sda15      105M  6.1M   99M   6% /boot/efi
/dev/sdb1        16G   28K   15G   1% /mnt
==nb:top_memory==
    PID USER     %CPU %MEM   RSS COMMAND
   9225 nbadmin  97.3 75.1 2969600 stress-ng-vm
    812 root      0.4  1.9 77028 site24x7monage
==nb:top_cpu==
    PID USER     %CPU %MEM   RSS COMMAND
   9225 nbadmin  97.3 75.1 2969600 stress-ng-vm
==nb:errors==
2026-10-27T04:47:12+0000 ad-vm-01 app[901]: db connect failed: postgres://svc:hunter2@10.0.0.5/app
2026-10-27T04:48:01+0000 ad-vm-01 app[901]: retrying with password=Sup3rSecret! token: abcd
==nb:errors_source==
journal
==nb:oom==
2026-10-27T04:46:02+0000 ad-vm-01 kernel: Out of memory: Killed process 8811 (java) total-vm:4096000kB, anon-rss:2900000kB
==nb:oom_source==
journal
==nb:new_processes==
    PID   AGE_S USER        %CPU %MEM COMMAND
   9225     140 nbadmin     97.3 75.1 stress-ng-vm
==nb:sar==
==nb:processes==
NetworkManager
nginx
sshd
stress-ng-vm
systemd
`

func TestParseAndRenderVMSnapshot(t *testing.T) {
	snap := parseVMSnapshot(sampleVMSnapshotOutput)
	if snap.empty() || snap.cores != 2 || len(snap.errors) != 2 || len(snap.oom) != 1 || !snap.processes["nginx"] {
		t.Fatalf("parsed snapshot = %+v", snap)
	}
	if pct, ok := memoryUsedPercent(snap.memory); !ok || int(pct) != 89 {
		t.Fatalf("memory used = %v %v, want 89%% ((3861-406)/3861)", pct, ok)
	}
	if mount, pct, ok := fullestDisk(snap.disk); !ok || mount != "/" || pct != 7 {
		t.Fatalf("fullest disk = %s %d %v", mount, pct, ok)
	}

	// 100 ticks over the second: 90 user, 10 system, nothing idle.
	if pct, ok := cpuBusyPercent([]string{"cpu  10000 0 2000 80000 500 0 100 0 0 0", "cpu  10090 0 2010 80000 500 0 100 0 0 0"}); !ok || int(pct) != 100 {
		t.Fatalf("cpu busy = %v %v, want 100%%", pct, ok)
	}
	if pct, ok := cpuBusyPercent([]string{"cpu  0 0 0 0 0 0 0 0", "cpu  25 0 0 75 0 0 0 0"}); !ok || int(pct) != 25 {
		t.Fatalf("cpu busy = %v %v, want 25%%", pct, ok)
	}

	captured := time.Date(2026, 10, 27, 4, 49, 40, 0, time.UTC)
	alertStart := captured.Add(-78 * time.Second)
	snap.lookbackMin = 30
	md := renderVMSnapshot(snap, "ad-vm-01", "10.0.0.4", captured, vmSnapshotAlert{start: &alertStart})
	for _, want := range []string{
		"Captured **Oct 27, 2026 04:49:40 UTC**, 1 min after the alert started, on **ad-vm-01** (10.0.0.4).",
		"Memory 89% used · CPU 50% busy · Fullest disk / at 7% · Load 1.20 on 2 cores",
		"#### Top processes by memory",
		"stress-ng-vm",
		"#### Recent system errors (last 30 min)",
		"#### Out-of-memory kills (last 30 min)",
		"Killed process 8811 (java)",
		"#### Processes started in the last 30 min",
		"postgres://[redacted]@10.0.0.5/app",
		"password=[redacted]",
	} {
		if !strings.Contains(md, want) {
			t.Errorf("rendered card is missing %q\n%s", want, md)
		}
	}
	for _, leak := range []string{"hunter2", "Sup3rSecret!"} {
		if strings.Contains(md, leak) {
			t.Errorf("rendered card leaks %q", leak)
		}
	}
}

func TestParseVMSnapshotWithoutOutput(t *testing.T) {
	if !parseVMSnapshot("").empty() || !parseVMSnapshot("Permission denied\n").empty() {
		t.Fatal("output without markers must read as empty, so no card is stored")
	}
}

// "No errors" and "could not read them" must not look the same on the card.
func TestRenderVMSnapshotErrorsSource(t *testing.T) {
	const head = "==nb:uptime==\n 10:00 up 1 min, load average: 0.00\n==nb:errors==\n"
	cases := map[string]string{
		head + "==nb:errors_source==\njournal\n":                     "None.",
		head + "==nb:errors_source==\nunreadable\n":                  "Not readable: there is no system journal or syslog the SSH user can read.",
		head + "Oct 27 kernel: oops\n==nb:errors_source==\nsyslog\n": "#### Last lines of /var/log/syslog",
		head + "Oct 27 app: failed\n==nb:errors_source==\njournal\n": "#### Recent system errors\n```\nOct 27 app: failed",
	}
	for out, want := range cases {
		if md := renderVMSnapshot(parseVMSnapshot(out), "vm", "10.0.0.1", time.Now(), vmSnapshotAlert{}); !strings.Contains(md, want) {
			t.Errorf("want %q in:\n%s", want, md)
		}
	}
}

func TestRedactVMSnapshotLine(t *testing.T) {
	cases := map[string]string{
		// secrets that must go
		`auth failed for user=svc password=hunter2`:         `auth failed for user=svc password=[redacted]`,
		`env DB_PASSWORD=hunter2 client_secret=abcd1234`:    `env DB_PASSWORD=[redacted] client_secret=[redacted]`,
		`refresh access_token=abc123; retry`:                `refresh access_token=[redacted]; retry`,
		`config {"password": "hunter2", "user": "svc"}`:     `config {"password": [redacted], "user": "svc"}`,
		`api_key="sk-live-123"`:                             `api_key=[redacted]`,
		`Authorization: Bearer abc.def.ghi`:                 `Authorization: [redacted]`,
		`curl -H "Bearer s3cr3t" failed`:                    `curl -H "Bearer [redacted] failed`,
		`Cookie: session=abcdef12; theme=dark`:              `Cookie: [redacted]`,
		`dial https://admin:p4ss@db.internal:5432 failed`:   `dial https://[redacted]@db.internal:5432 failed`,
		`using AKIAIOSFODNN7EXAMPLE for s3`:                 `using [redacted] for s3`,
		`mysql -usvc -phunter2 app failed`:                  `mysql -usvc -p[redacted] app failed`,
		`key ZXlKaGJHY2lPaUpJVXpJMU5pSXNJblI1Y0NJNklrcFhWQ`: `key [redacted]`,
		// ordinary lines that must survive
		`sshd[3045]: Failed password for root from 10.0.0.1 port 22`:              `sshd[3045]: Failed password for root from 10.0.0.1 port 22`,
		`app: invalid token signature`:                                            `app: invalid token signature`,
		`systemd[1]: nginx.service: Failed with result 'exit-code'.`:              `systemd[1]: nginx.service: Failed with result 'exit-code'.`,
		`/usr/lib/systemd/system/some-very-long-service-name-here.service failed`: `/usr/lib/systemd/system/some-very-long-service-name-here.service failed`,
	}
	for in, want := range cases {
		if got := redactVMSnapshotLine(in); got != want {
			t.Errorf("redact(%q)\n got  %q\n want %q", in, got, want)
		}
	}
	long := strings.Repeat("x ", 400)
	if got := redactVMSnapshotLine(long); len(got) > vmSnapshotLineChars+len("…") {
		t.Errorf("a long line must be capped, got %d chars", len(got))
	}
}

// TestVMSnapshotCardShape pins the JSON the investigate page reads: it renders
// this card through TextEnricherDynamicCard because actual_action_name is
// "text_enricher" (app/src/pages/investigate.jsx), and that card reads
// top-level `title` and a markdown `data`.
func TestVMSnapshotCardShape(t *testing.T) {
	card := newVMSnapshotCard("**body**")
	if card.GetFormatName() != "markdown" || card.GetData() != "**body**" {
		t.Fatalf("format/data = %s %v", card.GetFormatName(), card.GetData())
	}
	raw, err := json.Marshal(card)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got["title"] != "Host snapshot" || got["data"] != "**body**" {
		t.Fatalf("top-level title/data = %v / %v", got["title"], got["data"])
	}
	info, _ := got["additional_info"].(map[string]any)
	if info["actual_action_name"] != "text_enricher" || info["action_name"] != vmSnapshotActionName {
		t.Fatalf("additional_info = %v", info)
	}
}

type fakeVMSnapshotGates struct{ vm bool }

func (g fakeVMSnapshotGates) isVMAccount(string, string) bool { return g.vm }

// The snapshot runs on every VM account because no provider gives a VM alert
// host metrics: the metrics auto-action keys its query on a Kubernetes workload
// kind, never "vm". If this fails, `metrics` has gained a VM path: gate
// vm_host_snapshot on it, so a VM the provider covers gets one card, not two.
func TestVMSnapshotRunsBecauseMetricsHasNoVMPath(t *testing.T) {
	ev := playbooks.PlaybookEvent{SubjectType: "vm", SubjectName: "web-01", SubjectNamespace: "vms", CloudResourceId: "vm-1"}
	if _, kind := workloadMetricTarget(ev); kind == "vm" {
		t.Fatal("the metrics auto-action now queries VMs: gate vm_host_snapshot on whether that query covers the VM")
	}
}

func vmSnapshotTestContext(resourceID string) playbooks.PlaybookActionContext {
	return playbooks.NewPlaybookActionContext("tenant-1", "account-1", slog.Default(), playbooks.PlaybookEvent{
		EventId: "event-1", CloudResourceId: resourceID,
	})
}

func TestVMSnapshotEligible(t *testing.T) {
	now := time.Date(2026, 10, 27, 5, 0, 0, 0, time.UTC)
	open := fakeVMSnapshotGates{vm: true}
	cases := []struct {
		name     string
		resource string
		gates    fakeVMSnapshotGates
		want     bool
	}{
		{"VM account", "vm-1", open, true},
		{"event not linked to a VM", "", open, false},
		{"not a VM account", "vm-1", fakeVMSnapshotGates{}, false},
	}
	for _, tc := range cases {
		if got := vmSnapshotEligible(vmSnapshotTestContext(tc.resource), tc.gates, newVMSnapshotLimiter(), now); got != tc.want {
			t.Errorf("%s: eligible = %v, want %v", tc.name, got, tc.want)
		}
	}

	limits := newVMSnapshotLimiter()
	if !vmSnapshotEligible(vmSnapshotTestContext("vm-1"), open, limits, now) {
		t.Fatal("first alert on the VM must be eligible")
	}
	if vmSnapshotEligible(vmSnapshotTestContext("vm-1"), open, limits, now.Add(time.Minute)) {
		t.Error("a VM snapshotted within the cooldown must be skipped")
	}
	if !vmSnapshotEligible(vmSnapshotTestContext("vm-1"), open, limits, now.Add(vmSnapshotCooldown)) {
		t.Error("the VM must be eligible again once the cooldown has passed")
	}
	if !vmSnapshotEligible(vmSnapshotTestContext("vm-2"), open, limits, now.Add(time.Minute)) {
		t.Error("the cooldown is per VM, not per account")
	}
	// An open breaker still gives the alert a card, saying why there is no
	// snapshot; AutoExecute shows it without a login.
	limits.trip("account-1", now, "notice")
	if !vmSnapshotEligible(vmSnapshotTestContext("vm-3"), open, limits, now.Add(time.Minute)) {
		t.Error("an alert while the breaker is open must still get the reason")
	}
	if !strings.Contains(limits.blocked("account-1", "vm-4", now.Add(time.Minute)), "breaker") {
		t.Error("an open account breaker must block a login on every VM of the account")
	}
	if limits.blocked("account-1", "vm-4", now.Add(vmSnapshotBreaker)) != "" {
		t.Error("the breaker must close after its window")
	}
}

func stubVMSnapshot(t *testing.T, relayResult map[string]any, relayErr error) *map[string]any {
	t.Helper()
	sent := map[string]any{}
	oldExec, oldTarget, oldLimits, oldGates := vmSnapshotExecuteFn, vmSnapshotTargetFn, vmSnapshotLimits, vmSnapshotGates
	t.Cleanup(func() {
		vmSnapshotExecuteFn, vmSnapshotTargetFn, vmSnapshotLimits, vmSnapshotGates = oldExec, oldTarget, oldLimits, oldGates
	})
	vmSnapshotLimits = newVMSnapshotLimiter()
	vmSnapshotGates = fakeVMSnapshotGates{vm: true}
	vmSnapshotTargetFn = func(_, _, _ string) (vmSnapshotVM, vmSnapshotSSHSource, netip.Addr, error) {
		return vmSnapshotVM{Name: "ad-vm-01"}, vmSnapshotSSHSource{ID: "ssh-1", Key: "local:ad", Agent: "proxy"}, netip.MustParseAddr("10.0.0.4"), nil
	}
	vmSnapshotExecuteFn = func(_ context.Context, accountID, action, datasourceID string, params map[string]any, timeoutSeconds int, agentType string) (map[string]any, error) {
		sent["account"], sent["action"], sent["datasource"], sent["timeout"], sent["agent"] = accountID, action, datasourceID, timeoutSeconds, agentType
		for k, v := range params {
			sent[k] = v
		}
		return relayResult, relayErr
	}
	return &sent
}

func TestVMSnapshotExecuteSendsTheFixedCommand(t *testing.T) {
	sent := stubVMSnapshot(t, map[string]any{"stdout": sampleVMSnapshotOutput, "stderr": "", "exit_code": float64(0)}, nil)
	resp, err := (&vmHostSnapshotAction{}).Execute(vmSnapshotTestContext("vm-1"), map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	s := *sent
	if s["action"] != "ssh_command" || s["datasource"] != "local:ad" || s["host"] != "10.0.0.4" || s["agent"] != "proxy" {
		t.Fatalf("relay call = %v", s)
	}
	if s["command"] != vmSnapshotCommand(vmSnapshotMinLookback) || s["timeout_ms"] != 15000 || s["timeout"] != 20 {
		t.Fatalf("command/timeouts = %v / %v / %v", s["command"], s["timeout_ms"], s["timeout"])
	}
	md, _ := resp.GetData().(string)
	if !strings.Contains(md, "Memory 89% used") || resp.GetAdditionalInfo()["action_name"] != vmSnapshotActionName {
		t.Fatalf("card = %v\n%s", resp.GetAdditionalInfo(), md)
	}
}

func TestVMSnapshotExecuteFailureTripsTheBreaker(t *testing.T) {
	sent := stubVMSnapshot(t, nil, errors.New("relay: agent not connected"))
	md := vmSnapshotCardText(t, vmSnapshotTestContext("vm-1"), true)
	if !strings.Contains(md, "**No host snapshot:** the VM agent for this account did not answer") || !strings.Contains(md, "relay: agent not connected") {
		t.Fatalf("no-answer card:\n%s", md)
	}
	if !strings.Contains(vmSnapshotLimits.blocked("account-1", "vm-other", time.Now()), "breaker") {
		t.Fatal("no answer from the agent must open the account breaker")
	}
	// Another VM of the account, while the breaker is open: the same reason, no login.
	*sent = map[string]any{}
	if md := vmSnapshotCardText(t, vmSnapshotTestContext("vm-other"), false); !strings.Contains(md, "did not answer") || len(*sent) != 0 {
		t.Fatalf("held account: card %q, relay call %v", md, *sent)
	}
}

// vmSnapshotCardText runs the action (Execute when execute, else AutoExecute)
// and returns its card's markdown.
func vmSnapshotCardText(t *testing.T, ctx playbooks.PlaybookActionContext, execute bool) string {
	t.Helper()
	var resp playbooks.PlaybookActionResponse
	var err error
	if execute {
		resp, err = (&vmHostSnapshotAction{}).Execute(ctx, map[string]any{})
	} else {
		resp, err = (&vmHostSnapshotAction{}).AutoExecute(ctx)
	}
	if err != nil || resp == nil {
		t.Fatalf("want a card, got %v, %v", resp, err)
	}
	md, _ := resp.GetData().(string)
	return md
}

// The agent answering with an SSH failure is one VM being down: its healthy
// neighbours must still get snapshots.
func TestVMSnapshotAgentReportedFailureHoldsTheVMOnly(t *testing.T) {
	sent := stubVMSnapshot(t, nil, fmt.Errorf("%w: ssh_command: ssh dial tcp 10.0.0.4:22: i/o timeout", relay.ErrProxyAgent))
	md := vmSnapshotCardText(t, vmSnapshotTestContext("vm-1"), true)
	if !strings.Contains(md, "SSH to **ad-vm-01** (10.0.0.4) failed at") || !strings.Contains(md, "ssh_command: ssh dial tcp 10.0.0.4:22: i/o timeout") ||
		strings.Contains(md, "proxy agent error") || !strings.Contains(md, "This VM is not tried again until") {
		t.Fatalf("agent-reported failure card:\n%s", md)
	}
	if !regexp.MustCompile(`failed at ` + presentationTimeRE + `: .*This VM is not tried again until ` + presentationTimeRE + `\.`).MatchString(md) {
		t.Fatalf("the failure card's times must be full presentation times (#44561):\n%s", md)
	}
	// A later alert on the held VM, past the cooldown: the same reason, no login.
	*sent = map[string]any{}
	oldNow := vmSnapshotNow
	t.Cleanup(func() { vmSnapshotNow = oldNow })
	vmSnapshotNow = func() time.Time { return time.Now().Add(vmSnapshotCooldown) }
	if again := vmSnapshotCardText(t, vmSnapshotTestContext("vm-1"), false); again != md || len(*sent) != 0 {
		t.Fatalf("held VM: card %q, relay call %v", again, *sent)
	}
	now := time.Now()
	if reason := vmSnapshotLimits.blocked("account-1", "vm-other", now); reason != "" {
		t.Fatalf("another VM of the account must stay eligible, got %q", reason)
	}
	if !strings.Contains(vmSnapshotLimits.blocked("account-1", "vm-1", now.Add(vmSnapshotCooldown)), "VM failed") {
		t.Fatal("the failed VM must be held off past the cooldown")
	}
	if vmSnapshotLimits.blocked("account-1", "vm-1", now.Add(vmSnapshotBreaker)) != "" {
		t.Fatal("the hold must lift after the breaker window")
	}
}

// A second alert on a VM within the cooldown gets the first alert's snapshot,
// stamped against its own start, with no second login.
func TestVMSnapshotReusedForASecondAlert(t *testing.T) {
	sent := stubVMSnapshot(t, map[string]any{"stdout": sampleVMSnapshotOutput}, nil)
	captured := time.Date(2026, 10, 27, 5, 0, 0, 0, time.UTC)
	oldNow := vmSnapshotNow
	t.Cleanup(func() { vmSnapshotNow = oldNow })
	vmSnapshotNow = func() time.Time { return captured }

	first := vmSnapshotTestContext("vm-1")
	if !vmSnapshotEligible(first, vmSnapshotGates, vmSnapshotLimits, captured) {
		t.Fatal("first alert must be eligible")
	}
	if _, err := (&vmHostSnapshotAction{}).AutoExecute(first); err != nil {
		t.Fatal(err)
	}

	later := captured.Add(70 * time.Second)
	vmSnapshotNow = func() time.Time { return later }
	alertStart := captured.Add(40 * time.Second)
	second := playbooks.NewPlaybookActionContext("tenant-1", "account-1", slog.Default(), playbooks.PlaybookEvent{
		EventId: "event-2", CloudResourceId: "vm-1", StartedAt: &alertStart,
	})
	if !vmSnapshotEligible(second, vmSnapshotGates, vmSnapshotLimits, later) {
		t.Fatal("a second alert within the cooldown must be eligible for the reused snapshot")
	}
	*sent = map[string]any{}
	resp, err := (&vmHostSnapshotAction{}).AutoExecute(second)
	if err != nil {
		t.Fatal(err)
	}
	if len(*sent) != 0 {
		t.Fatalf("the reused snapshot must not log in again: %v", *sent)
	}
	md, _ := resp.GetData().(string)
	if !strings.Contains(md, "40 s before this alert started") || !strings.Contains(md, "Memory 89% used") {
		t.Fatalf("reused card:\n%s", md)
	}

	vmSnapshotNow = func() time.Time { return captured.Add(vmSnapshotCooldown) }
	if _, ok := vmSnapshotLimits.recent("vm-1", vmSnapshotNow()); ok {
		t.Fatal("a snapshot older than the cooldown must not be reused")
	}
}

func TestVMSnapshotExecuteWithoutOutputSaysSo(t *testing.T) {
	stubVMSnapshot(t, map[string]any{"stdout": "", "stderr": "sh: 1: permission denied", "exit_code": float64(126)}, nil)
	md := vmSnapshotCardText(t, vmSnapshotTestContext("vm-1"), true)
	if !strings.Contains(md, "returned no output: sh: 1: permission denied.") {
		t.Fatalf("no-output card:\n%s", md)
	}
}

func TestVMSnapshotExecuteTakesTheVMFromParams(t *testing.T) {
	stubVMSnapshot(t, map[string]any{"stdout": sampleVMSnapshotOutput}, nil)
	var asked string
	vmSnapshotTargetFn = func(_, _, resourceID string) (vmSnapshotVM, vmSnapshotSSHSource, netip.Addr, error) {
		asked = resourceID
		return vmSnapshotVM{Name: "ad-vm-01"}, vmSnapshotSSHSource{ID: "ssh-1", Key: "local:ad"}, netip.MustParseAddr("10.0.0.4"), nil
	}
	if _, err := (&vmHostSnapshotAction{}).Execute(vmSnapshotTestContext(""), map[string]any{"cloud_resource_id": " vm-9 "}); err != nil || asked != "vm-9" {
		t.Fatalf("run by hand: asked %q, err %v", asked, err)
	}
	if _, err := (&vmHostSnapshotAction{}).Execute(vmSnapshotTestContext(""), map[string]any{}); err == nil {
		t.Fatal("no VM on the event and none in params must fail")
	}
}

// From a real run on an Azure Ubuntu 22.04 VM: efivarfs shows up in df, and
// the free/ps headers are indented to sit over their columns.
func TestVMSnapshotRealOutputLayout(t *testing.T) {
	out := "==nb:memory==\n               total        used        free      shared  buff/cache   available\n" +
		"Mem:            3861         504        2682           3         674        3124\n" +
		"==nb:disk==\nFilesystem      Size  Used Avail Use% Mounted on\n/dev/root        29G  2.9G   27G  10% /\n" +
		"efivarfs        128K   40K   84K  33% /sys/firmware/efi/efivars\n/dev/sda15      105M  6.1M   99M   6% /boot/efi\n" +
		"==nb:top_memory==\n    PID USER     %CPU %MEM   RSS COMMAND\n   1154 swagent   0.6  4.8 192468 uams-otel-colle\n"
	snap := parseVMSnapshot(out)
	if !strings.HasPrefix(snap.memory, "               total") || !strings.HasPrefix(snap.topMemory, "    PID") {
		t.Fatalf("table headers lost their indentation:\n%q\n%q", snap.memory, snap.topMemory)
	}
	if mount, pct, ok := fullestDisk(snap.disk); !ok || mount != "/" || pct != 10 {
		t.Fatalf("fullest disk = %s %d %v, want / at 10%% (efivarfs and /boot are not where a host fills up)", mount, pct, ok)
	}
}

// A burst of alerts on one VM, checked concurrently, must yield one snapshot:
// the check and the claim are one step.
func TestVMSnapshotEligibleClaimsAtomically(t *testing.T) {
	limits := newVMSnapshotLimiter()
	gates := fakeVMSnapshotGates{vm: true}
	now := time.Now()
	results := make(chan bool, 50)
	for i := 0; i < 50; i++ {
		go func() { results <- vmSnapshotEligible(vmSnapshotTestContext("vm-1"), gates, limits, now) }()
	}
	passed := 0
	for i := 0; i < 50; i++ {
		if <-results {
			passed++
		}
	}
	if passed != 1 {
		t.Fatalf("%d of 50 concurrent alerts passed, want exactly 1", passed)
	}
}

func vmSnapshotDeadlineContext(deadline time.Time) playbooks.PlaybookActionContext {
	return playbooks.NewPlaybookActionContext("tenant-1", "account-1", slog.Default(), playbooks.PlaybookEvent{
		EventId: "event-1", CloudResourceId: "vm-1", Deadline: deadline,
	})
}

func TestVMSnapshotSkipsWhenTheBudgetIsTooShort(t *testing.T) {
	sent := stubVMSnapshot(t, map[string]any{"stdout": sampleVMSnapshotOutput}, nil)
	if md := vmSnapshotCardText(t, vmSnapshotDeadlineContext(time.Now().Add(time.Second)), true); !strings.Contains(md, "ran out of time") {
		t.Fatalf("budget card:\n%s", md)
	}
	if len(*sent) != 0 {
		t.Fatalf("no SSH call may be made without the budget to finish it: %v", *sent)
	}
	if vmSnapshotLimits.blocked("account-1", "vm-other", time.Now()) != "" {
		t.Fatal("skipping for budget must not open the account breaker")
	}
}

func TestVMSnapshotBudgetExpiryDoesNotTripTheBreaker(t *testing.T) {
	stubVMSnapshot(t, nil, nil)
	vmSnapshotExecuteFn = func(ctx context.Context, _, _, _ string, _ map[string]any, _ int, _ string) (map[string]any, error) {
		<-ctx.Done() // the event's budget runs out mid-call
		return nil, ctx.Err()
	}
	if md := vmSnapshotCardText(t, vmSnapshotDeadlineContext(time.Now().Add(vmSnapshotMinBudget+200*time.Millisecond)), true); !strings.Contains(md, "ran out of time while waiting for **ad-vm-01**") {
		t.Fatalf("budget card:\n%s", md)
	}
	if vmSnapshotLimits.blocked("account-1", "vm-other", time.Now()) != "" {
		t.Fatal("running out of the event's own budget says nothing about the agent: the breaker must stay closed")
	}
}

// An alert that has already ended still gets a snapshot, and the card says the
// readings are from after it recovered.
func TestVMSnapshotAlertAlreadyEnded(t *testing.T) {
	stubVMSnapshot(t, map[string]any{"stdout": sampleVMSnapshotOutput}, nil)
	start := time.Now().Add(-20 * time.Minute)
	end := time.Now().Add(-5 * time.Minute).UTC()
	ctx := playbooks.NewPlaybookActionContext("tenant-1", "account-1", slog.Default(), playbooks.PlaybookEvent{
		EventId: "event-1", CloudResourceId: "vm-1", Status: "CLOSED", DetectedAt: &start, EndedAt: &end,
	})
	if !vmSnapshotEligible(ctx, vmSnapshotGates, vmSnapshotLimits, time.Now()) {
		t.Fatal("an alert that has ended must still be eligible")
	}
	md := vmSnapshotCardText(t, ctx, false)
	if !strings.Contains(md, "The alert had already ended (at "+common.PresentationTime(end)+") when this was captured") {
		t.Fatalf("ended card:\n%s", md)
	}
	firing := playbooks.NewPlaybookActionContext("tenant-1", "account-1", slog.Default(), playbooks.PlaybookEvent{
		EventId: "event-2", CloudResourceId: "vm-2", Status: "FIRING", DetectedAt: &start, EndedAt: &end,
	})
	if md := vmSnapshotCardText(t, firing, false); strings.Contains(md, "already ended") {
		t.Fatalf("a firing alert must not say it ended:\n%s", md)
	}
}

// The card says whether what the alert measured is still the case, using the
// alert's own threshold when it carries one.
func TestVMSnapshotAlertNow(t *testing.T) {
	snap := parseVMSnapshot(sampleVMSnapshotOutput) // memory 89%, CPU 50%, fullest disk 7%, nginx running
	cases := []struct {
		name   string
		ev     playbooks.PlaybookEvent
		want   string
		absent bool
	}{
		{"memory past the alert level", playbooks.PlaybookEvent{Name: "Host memory saturated", Labels: map[string]string{"condition": "system.memory.utilization.aggregated >= 40"}},
			"Memory now 89% used, still past the alert level (>= 40).", false},
		{"memory back within the alert level", playbooks.PlaybookEvent{Labels: map[string]string{"condition": "system.memory.utilization > 95"}},
			"Memory now 89% used, within the alert level (> 95).", false},
		{"cpu", playbooks.PlaybookEvent{Labels: map[string]string{"condition": "system.cpu.utilization >= 80%"}},
			"CPU now 50% busy, within the alert level (>= 80).", false},
		{"disk usage", playbooks.PlaybookEvent{Labels: map[string]string{"condition": "system.disk.usage.percent > 5"}},
			"Fullest disk / now at 7%, still past the alert level (> 5).", false},
		{"disk latency is not disk usage", playbooks.PlaybookEvent{Labels: map[string]string{"condition": "system.disk.latency.ms > 200"}}, "", true},
		{"no threshold in the alert", playbooks.PlaybookEvent{Name: "Memory Utilization", Labels: map[string]string{"checks": "Memory Utilization"}}, "", true},
		{"named process running", playbooks.PlaybookEvent{Name: "Process nginx [Path -", Labels: map[string]string{"checks": "Process nginx [Path -"}},
			"Process nginx is running now.", false},
		{"named process not running", playbooks.PlaybookEvent{Name: "Process postgres [Path -"}, "Process postgres is not running now.", false},
		{"quoted process", playbooks.PlaybookEvent{Name: "'sshd' (PROCESS) is in Trouble"}, "Process sshd is running now.", false},
		{"no process named", playbooks.PlaybookEvent{Name: "Process is down"}, "", true},
		{"a word after process is not a process", playbooks.PlaybookEvent{Name: "Process monitoring on host X"}, "", true},
		{"process names match whatever their case", playbooks.PlaybookEvent{Name: "Process NetworkManager [Path -"}, "Process networkmanager is running now.", false},
		{"load average is not CPU busy", playbooks.PlaybookEvent{Labels: map[string]string{"condition": "system.cpu.load.average.1m >= 4"}}, "", true},
		{"bytes used is not a share", playbooks.PlaybookEvent{Labels: map[string]string{"condition": "system.memory.used >= 2000000000"}}, "", true},
		{"disk I/O utilization is not disk space", playbooks.PlaybookEvent{Labels: map[string]string{"condition": "system.disk.io.utilization >= 90"}}, "", true},
	}
	for _, tc := range cases {
		got := vmSnapshotAlertNow(snap, vmSnapshotConditionFrom(tc.ev))
		if tc.absent && got != "" || !tc.absent && got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestVMSnapshotLookback(t *testing.T) {
	now := time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC)
	at := func(d time.Duration) *time.Time { t := now.Add(-d); return &t }
	cases := []struct {
		start *time.Time
		want  int
	}{
		{nil, vmSnapshotMinLookback},
		{at(5 * time.Minute), vmSnapshotMinLookback},
		{at(2 * time.Hour), 130},
		{at(48 * time.Hour), vmSnapshotMaxLookback},
	}
	for _, tc := range cases {
		if got := vmSnapshotLookback(tc.start, now); got != tc.want {
			t.Errorf("lookback from %v = %d, want %d", tc.start, got, tc.want)
		}
	}
	cmd := vmSnapshotCommand(130)
	if !strings.HasPrefix(cmd, "export LC_ALL=C; nb_m=130; ") || strings.Contains(cmd, vmSnapshotLookbackToken) {
		t.Fatalf("the window must be filled in once:\n%s", cmd[:80])
	}
	if strings.Count(vmSnapshotCommandTemplate, vmSnapshotLookbackToken) != 1 {
		t.Fatal("the window token must appear exactly once in the command")
	}
}

func TestVMSnapshotIsWindows(t *testing.T) {
	cases := map[string]bool{
		`{"os_family": "windows", "os_version": "Server 2022"}`: true,
		`{"Platform": "Windows"}`:                               true,
		`{"osType": "Windows"}`:                                 true,
		`{"os_family": "linux"}`:                                false,
		`{}`:                                                    false,
		`not json`:                                              false,
	}
	for meta, want := range cases {
		if got := vmSnapshotIsWindows([]byte(meta)); got != want {
			t.Errorf("windows(%s) = %v", meta, got)
		}
	}
}

// When no snapshot can be taken, the card says why and what would fix it, and
// a second alert within the cooldown gets the same card without a lookup.
func TestVMSnapshotNoTargetSaysWhy(t *testing.T) {
	sent := stubVMSnapshot(t, map[string]any{"stdout": sampleVMSnapshotOutput}, nil)
	lookups := 0
	vmSnapshotTargetFn = func(_, _, _ string) (vmSnapshotVM, vmSnapshotSSHSource, netip.Addr, error) {
		lookups++
		reason := vmSnapshotNoSourceReason("ad-vm-01", []netip.Addr{netip.MustParseAddr("10.0.0.4")}, errNoVMSnapshotSSHSource)
		return vmSnapshotVM{Name: "ad-vm-01"}, vmSnapshotSSHSource{}, netip.Addr{}, vmSnapshotSkipError{reason}
	}
	ctx := vmSnapshotTestContext("vm-1")
	if !vmSnapshotEligible(ctx, vmSnapshotGates, vmSnapshotLimits, time.Now()) {
		t.Fatal("first alert must be eligible")
	}
	md := vmSnapshotCardText(t, ctx, false)
	if !strings.Contains(md, "**No host snapshot:** no SSH login on this account's VM agent covers **ad-vm-01** (10.0.0.4).") {
		t.Fatalf("no-login card:\n%s", md)
	}
	if !vmSnapshotEligible(ctx, vmSnapshotGates, vmSnapshotLimits, time.Now()) {
		t.Fatal("a second alert within the cooldown must get the reason too")
	}
	if again := vmSnapshotCardText(t, ctx, false); again != md || lookups != 1 || len(*sent) != 0 {
		t.Fatalf("second alert: same card %v, lookups %d, relay %v", again == md, lookups, *sent)
	}

	ambiguous := vmSnapshotNoSourceReason("ad-vm-01", nil, errors.New("multiple SSH datasources cover this VM: a (1), b (2)"))
	if !strings.HasPrefix(ambiguous, "multiple SSH datasources cover this VM: a (1), b (2). Remove one") {
		t.Fatalf("ambiguous reason = %q", ambiguous)
	}

	// A failure on our side is an error, not a card.
	vmSnapshotLimits = newVMSnapshotLimiter()
	vmSnapshotTargetFn = func(_, _, _ string) (vmSnapshotVM, vmSnapshotSSHSource, netip.Addr, error) {
		return vmSnapshotVM{}, vmSnapshotSSHSource{}, netip.Addr{}, errors.New("SSH datasource lookup: connection refused")
	}
	if resp, err := (&vmHostSnapshotAction{}).Execute(ctx, map[string]any{}); err == nil || resp != nil {
		t.Fatalf("a database error must not become a card: %v, %v", resp, err)
	}
}

// Time passes between CanAutoExecute and AutoExecute. An alert that passed on
// a reusable card which then expired must claim the VM itself, so a burst
// crossing the cooldown boundary still costs one login.
func TestVMSnapshotReuseExpiringBeforeAutoExecuteClaims(t *testing.T) {
	sent := stubVMSnapshot(t, map[string]any{"stdout": sampleVMSnapshotOutput}, nil)
	t0 := time.Date(2026, 10, 27, 5, 0, 0, 0, time.UTC)
	oldNow := vmSnapshotNow
	t.Cleanup(func() { vmSnapshotNow = oldNow })
	vmSnapshotNow = func() time.Time { return t0 }
	if !vmSnapshotEligible(vmSnapshotTestContext("vm-1"), vmSnapshotGates, vmSnapshotLimits, t0) {
		t.Fatal("first alert must be eligible")
	}
	vmSnapshotCardText(t, vmSnapshotTestContext("vm-1"), false)

	// Two alerts pass on the reusable card just before it expires ...
	at := t0.Add(vmSnapshotCooldown - time.Second)
	a := playbooks.NewPlaybookActionContext("tenant-1", "account-1", slog.Default(), playbooks.PlaybookEvent{EventId: "event-a", CloudResourceId: "vm-1"})
	b := playbooks.NewPlaybookActionContext("tenant-1", "account-1", slog.Default(), playbooks.PlaybookEvent{EventId: "event-b", CloudResourceId: "vm-1"})
	if !vmSnapshotEligible(a, vmSnapshotGates, vmSnapshotLimits, at) || !vmSnapshotEligible(b, vmSnapshotGates, vmSnapshotLimits, at) {
		t.Fatal("alerts within the cooldown must be eligible for the reused card")
	}
	// ... and run after it has.
	*sent = map[string]any{}
	vmSnapshotNow = func() time.Time { return t0.Add(vmSnapshotCooldown + time.Second) }
	vmSnapshotCardText(t, a, false)
	if len(*sent) == 0 {
		t.Fatal("the first alert past the boundary must log in")
	}
	// The first login's card is reused by the second alert.
	*sent = map[string]any{}
	if md := vmSnapshotCardText(t, b, false); len(*sent) != 0 || !strings.Contains(md, "Memory 89% used") {
		t.Fatalf("second alert past the boundary: relay %v, card %q", *sent, md)
	}

	// With the first login still running (claimed, no card yet), a second
	// alert gets no card rather than a second login.
	vmSnapshotLimits = newVMSnapshotLimiter()
	if reason := vmSnapshotLimits.acquire("account-1", "vm-1", "event-a", t0); reason != "" {
		t.Fatal(reason)
	}
	*sent = map[string]any{}
	vmSnapshotNow = func() time.Time { return t0 }
	if _, err := (&vmHostSnapshotAction{}).AutoExecute(b); err == nil || len(*sent) != 0 {
		t.Fatalf("a second alert during a running login: err %v, relay %v", err, *sent)
	}
}
