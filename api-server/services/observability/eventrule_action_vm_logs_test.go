package observability

import (
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	"nudgebee/services/eventrule/playbooks"
	"nudgebee/services/query"
	"nudgebee/services/security"
)

// hostLogSource is a log source that maps "host" the way Orion does and may
// declare keys it drops.
type hostLogSource struct {
	mockLogSource
	ignored []string
}

func (s *hostLogSource) GetIgnoredQueryRequestKeys() []string { return s.ignored }

// stubHostLogs replaces the branch's lookups for one test and restores them after.
func stubHostLogs(t *testing.T, source LogSource, fetch func(*security.RequestContext, FetchLogRequest) (FetchLogsResult, string, error)) {
	t.Helper()
	isVM, src, mapping, resource, fetchFn := vmMetricsIsVMAccount, vmLogsSource, vmLogsMapping, vmLogsResource, vmLogsFetch
	t.Cleanup(func() {
		vmMetricsIsVMAccount, vmLogsSource, vmLogsMapping, vmLogsResource, vmLogsFetch = isVM, src, mapping, resource, fetchFn
	})
	vmMetricsIsVMAccount = func(string, string) bool { return true }
	vmLogsSource = func(*security.RequestContext, string) (LogSource, error) {
		if source == nil {
			return nil, errors.New("no log provider in this test")
		}
		return source, nil
	}
	vmLogsMapping = func(*security.RequestContext, string, LogSource) map[string]string {
		return map[string]string{"host": "Caption", "ip": "IPAddress"}
	}
	vmLogsResource = func(string, string, string) (vmMetricsIdentity, error) {
		return vmMetricsIdentity{}, errors.New("no inventory row in this test")
	}
	if fetch != nil {
		vmLogsFetch = fetch
	}
}

func hostLogsCtx(ev playbooks.PlaybookEvent) playbooks.PlaybookActionContext {
	return playbooks.NewPlaybookActionContext("tenant-1", "account-1", slog.Default(), ev)
}

// whereOf returns the single key and value a host-logs request filters on.
func whereOf(t *testing.T, req FetchLogRequest) (string, any) {
	t.Helper()
	b := req.QueryRequest.Where.Binary
	if len(b) != 1 {
		t.Fatalf("want one condition, got %v", b)
	}
	for k, ops := range b {
		return k, ops[query.Eq]
	}
	return "", nil
}

func TestVMHostLogs_OnlyHostEvents(t *testing.T) {
	if !isVMHostEvent(hostEvent("PRD-DB-CLAIMS01", nil)) {
		t.Fatal("a host event is a VM host event")
	}
	website := playbooks.PlaybookEvent{SubjectType: "website", SubjectName: "customer-portal"}
	if isVMHostEvent(website) {
		t.Fatal("a website check on a VM account keeps the other log paths")
	}
	linked := playbooks.PlaybookEvent{SubjectType: "vm", CloudResourceId: "row-1"}
	if !isVMHostEvent(linked) {
		t.Fatal("a VM event linked to its inventory row is a host event even without a name")
	}
}

func TestVMHostLogs_CanAutoExecute(t *testing.T) {
	ev := hostEvent("PRD-DB-CLAIMS01", nil)

	stubHostLogs(t, &hostLogSource{}, nil)
	if !(&observabilityLogAction{}).CanAutoExecute(hostLogsCtx(ev)) {
		t.Fatal("a connected provider that keeps the host filter runs the card")
	}

	// A provider that drops the host condition would return every server's lines
	// as this one's.
	stubHostLogs(t, &hostLogSource{ignored: []string{"Caption"}}, nil)
	if (&observabilityLogAction{}).CanAutoExecute(hostLogsCtx(ev)) {
		t.Fatal("no card when the provider drops the host filter")
	}

	stubHostLogs(t, nil, nil)
	if (&observabilityLogAction{}).CanAutoExecute(hostLogsCtx(ev)) {
		t.Fatal("no card without a log provider")
	}
}

func TestVMHostLogs_AsksForTheHostAroundTheAlert(t *testing.T) {
	var got []FetchLogRequest
	stubHostLogs(t, &hostLogSource{}, func(_ *security.RequestContext, req FetchLogRequest) (FetchLogsResult, string, error) {
		got = append(got, req)
		return FetchLogsResult{Provider: "orion", Logs: []OutputLog{
			{Timestamp: "2026-11-12T14:46:01Z", Message: "nginx: upstream timed out", Severity: "error"},
		}}, "", nil
	})
	ev := hostEvent("PRD-DB-CLAIMS01", nil)

	resp, err := (&observabilityLogAction{}).AutoExecute(hostLogsCtx(ev))
	if err != nil || resp == nil {
		t.Fatalf("want a card, got %v, %v", resp, err)
	}
	if len(got) != 1 {
		t.Fatalf("want one query, got %d", len(got))
	}
	if k, v := whereOf(t, got[0]); k != "host" || v != "PRD-DB-CLAIMS01" {
		t.Fatalf("want host = PRD-DB-CLAIMS01, got %s = %v", k, v)
	}
	if want := ev.StartedAt.Add(-vmLogsLead).UnixMilli(); got[0].StartTime != want {
		t.Fatalf("window starts %v, want 15 min before the alert", time.UnixMilli(got[0].StartTime).UTC())
	}
	if got[0].Limit != vmLogsLimit {
		t.Fatalf("limit %d, want %d", got[0].Limit, vmLogsLimit)
	}
	if title := resp.GetAdditionalInfo()["title"]; title != vmLogsTitle {
		t.Fatalf("title %v, want %q", title, vmLogsTitle)
	}
}

func TestVMHostLogs_FallsBackToTheAlertsAddress(t *testing.T) {
	var keys []string
	stubHostLogs(t, &hostLogSource{}, func(_ *security.RequestContext, req FetchLogRequest) (FetchLogsResult, string, error) {
		k, _ := whereOf(t, req)
		keys = append(keys, k)
		if k == "host" {
			return FetchLogsResult{}, "", nil // the log store knows the server by its address
		}
		return FetchLogsResult{Logs: []OutputLog{{Message: "kernel: Out of memory"}}}, "", nil
	})

	resp, _ := (&observabilityLogAction{}).AutoExecute(hostLogsCtx(hostEvent("PRD-DB-CLAIMS01", map[string]string{"ip": "10.0.0.5"})))
	if resp == nil {
		t.Fatal("want a card from the address lookup")
	}
	if len(keys) != 2 || keys[0] != "host" || keys[1] != "ip" {
		t.Fatalf("want host then ip, got %v", keys)
	}
}

func TestVMHostLogs_NoLinesNoCard(t *testing.T) {
	stubHostLogs(t, &hostLogSource{}, func(*security.RequestContext, FetchLogRequest) (FetchLogsResult, string, error) {
		return FetchLogsResult{}, "", nil
	})
	resp, err := (&observabilityLogAction{}).AutoExecute(hostLogsCtx(hostEvent("PRD-DB-CLAIMS01", nil)))
	if err != nil || resp != nil {
		t.Fatalf("want no card and no error, got %v, %v", resp, err)
	}
}

func TestVMHostLogs_StopsWaitingAtTheDeadline(t *testing.T) {
	release := make(chan struct{})
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(release) }) })
	stubHostLogs(t, &hostLogSource{}, func(*security.RequestContext, FetchLogRequest) (FetchLogsResult, string, error) {
		<-release
		return FetchLogsResult{}, "", nil
	})
	ev := hostEvent("PRD-DB-CLAIMS01", nil)
	ev.Deadline = time.Now().Add(2*time.Second + 300*time.Millisecond)

	began := time.Now()
	resp, err := (&observabilityLogAction{}).AutoExecute(hostLogsCtx(ev))
	if err != nil || resp != nil {
		t.Fatalf("want no card and no error, got %v, %v", resp, err)
	}
	if waited := time.Since(began); waited > 2*time.Second {
		t.Fatalf("waited %v for a provider that never answered", waited)
	}
}

func TestVMHostLogs_Window(t *testing.T) {
	now := time.Date(2026, 11, 15, 20, 0, 0, 0, time.UTC)
	started := now.Add(-3 * time.Hour)
	ended := started.Add(4 * time.Minute)

	start, end := vmLogsWindow(playbooks.PlaybookEvent{StartedAt: &started, EndedAt: &ended}, now)
	if !start.Equal(started.Add(-vmLogsLead)) || !end.Equal(ended) {
		t.Fatalf("ended alert: got %v..%v", start, end)
	}

	// Still firing after hours: the lines around its start, not hours of them.
	start, end = vmLogsWindow(playbooks.PlaybookEvent{StartedAt: &started}, now)
	if got := end.Sub(start); got != vmLogsMaxRange {
		t.Fatalf("long-running alert: window %v, want %v", got, vmLogsMaxRange)
	}

	// Just fired: never past now.
	recent := now.Add(-time.Minute)
	_, end = vmLogsWindow(playbooks.PlaybookEvent{StartedAt: &recent}, now)
	if end.After(now) {
		t.Fatalf("window ends %v, after now", end)
	}
}
