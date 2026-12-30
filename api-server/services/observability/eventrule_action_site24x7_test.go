package observability

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"nudgebee/services/eventrule/playbooks"
	"nudgebee/services/integrations"
	"nudgebee/services/integrations/site24x7client"
	"nudgebee/services/security"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeS247 serves the two reads and counts them.
type fakeS247 struct {
	mu         sync.Mutex
	perfCalls  int
	alarmCalls int
	perfErrs   []error // returned in order, then nil
	series     []site24x7client.Series
	alarms     []site24x7client.Alarm
}

func (f *fakeS247) Performance(_ context.Context, _ string, _, _ time.Time) ([]site24x7client.Series, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.perfCalls++
	if len(f.perfErrs) > 0 {
		err := f.perfErrs[0]
		f.perfErrs = f.perfErrs[1:]
		if err != nil {
			return nil, err
		}
	}
	return f.series, nil
}

func (f *fakeS247) Alarms(context.Context, string) ([]site24x7client.Alarm, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.alarmCalls++
	return f.alarms, nil
}

type memS247Cache struct {
	mu sync.Mutex
	m  map[string][]byte
}

func (c *memS247Cache) Get(k string) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.m[k]
	return v, ok
}
func (c *memS247Cache) Set(k string, v []byte) { c.mu.Lock(); c.m[k] = v; c.mu.Unlock() }

// The trial's CPU alert: outage at 14:08:18 UTC.
var s247Outage = time.Date(2026, 11, 22, 14, 8, 18, 0, time.UTC)

type s247Harness struct {
	now    time.Time
	fake   *fakeS247
	cfgErr error
}

func useS247(t *testing.T) *s247Harness {
	t.Helper()
	h := &s247Harness{now: s247Outage.Add(90 * time.Second), fake: &fakeS247{}}
	points := func(base float64) []site24x7client.Point {
		var ps []site24x7client.Point
		for i := 0; i < 5; i++ {
			ps = append(ps, site24x7client.Point{At: s247Outage.Add(time.Duration(i-3) * time.Minute), Value: base + float64(i)})
		}
		return ps
	}
	h.fake.series = []site24x7client.Series{
		{Chart: "OverallCPUChart", Title: "CPU usage", Unit: "%", Points: points(95)},
		{Chart: "OverallMemoryChart", Title: "Memory usage", Unit: "%", Points: points(20)},
	}
	origGet, origReader, origNow, origShared, origSleep := s247GetConfig, s247NewReader, s247Now, s247Shared, s247Sleep
	s247GetConfig = func(*security.RequestContext, string) (site24x7client.Config, error) {
		return site24x7client.Config{IntegrationID: "int-1", DataCenter: "in"}, h.cfgErr
	}
	s247NewReader = func(site24x7client.Config) (site24x7Reader, error) { return h.fake, nil }
	s247Now = func() time.Time { return h.now }
	s247Shared = newS247Store(&memS247Cache{m: map[string][]byte{}})
	s247Sleep = func(context.Context, time.Duration) {}
	t.Cleanup(func() {
		s247GetConfig, s247NewReader, s247Now, s247Shared, s247Sleep = origGet, origReader, origNow, origShared, origSleep
	})
	return h
}

func s247Event(account string, mod func(*playbooks.PlaybookEvent)) playbooks.PlaybookActionContext {
	start := s247Outage
	ev := playbooks.PlaybookEvent{
		EventId: "ev-1", Source: "site24x7_webhook", Status: "FIRING", SubjectName: "web-portal-01",
		Labels:    map[string]string{"s247_monitor_id": "91234000000007007", "s247_outage_id": "1795356498000", "s247_class": "threshold"},
		StartedAt: &start,
	}
	if mod != nil {
		mod(&ev)
	}
	return playbooks.NewPlaybookActionContext("tenant-1", account, slog.Default(), ev)
}

var (
	s247Perf   = &site24x7Action{kind: s247KindPerf}
	s247Alarms = &site24x7Action{kind: s247KindAlarms}
)

func s247Text(t *testing.T, resp playbooks.PlaybookActionResponse) string {
	t.Helper()
	md, ok := resp.(s247Markdown)
	require.True(t, ok, "a markdown card, got %T", resp)
	return md.Data
}

func TestSite24x7Action_Gate(t *testing.T) {
	h := useS247(t)
	assert.True(t, s247Perf.CanAutoExecute(s247Event("acct-1", nil)))
	cases := map[string]func(*playbooks.PlaybookEvent){
		"other source": func(e *playbooks.PlaybookEvent) { e.Source = "sciencelogic_webhook" },
		"resolved":     func(e *playbooks.PlaybookEvent) { e.Status = "RESOLVED" },
		"already ran": func(e *playbooks.PlaybookEvent) {
			e.ExistingEvidenceActions = map[string]bool{s247PerfActionName: true}
		},
		"no monitor":   func(e *playbooks.PlaybookEvent) { delete(e.Labels, "s247_monitor_id") },
		"non-numeric":  func(e *playbooks.PlaybookEvent) { e.Labels["s247_monitor_id"] = "1; drop" },
		"short budget": func(e *playbooks.PlaybookEvent) { e.Deadline = h.now.Add(3 * time.Second) },
	}
	for name, mod := range cases {
		assert.False(t, s247Perf.CanAutoExecute(s247Event("acct-1", mod)), name)
	}

	h.cfgErr = integrations.ErrNoSite24x7Integration
	assert.False(t, s247Perf.CanAutoExecute(s247Event("acct-2", nil)), "no connection in the tenant: no card")
	h.cfgErr = integrations.ErrSite24x7NotLinked
	assert.True(t, s247Perf.CanAutoExecute(s247Event("acct-3", nil)), "a connection exists but is not linked: a notice")
	card, err := s247Perf.Execute(s247Event("acct-3", nil), nil)
	require.NoError(t, err)
	assert.Contains(t, s247Text(t, card), "not linked to this account")
}

func TestSite24x7Action_Anchor(t *testing.T) {
	now := s247Outage.Add(time.Hour)
	start := s247Outage.Add(-time.Minute)
	assert.Equal(t, time.UnixMilli(1795356498000).UTC(), s247Anchor(map[string]string{"s247_outage_id": "1795356498000"}, &start, now))
	for _, bad := range []string{"", "0", "abc", "99999999999999999", "1795349470"} { // the last is seconds, not ms
		assert.Equal(t, start.UTC(), s247Anchor(map[string]string{"s247_outage_id": bad}, &start, now), bad)
	}
	assert.Equal(t, now.UTC(), s247Anchor(map[string]string{}, nil, now))
}

func TestSite24x7Action_PerfCard(t *testing.T) {
	h := useS247(t)
	resp, err := s247Perf.Execute(s247Event("acct-1", nil), nil)
	require.NoError(t, err)
	output, j := cardJSON(t, resp)
	assert.Equal(t, "Site24x7 monitor data (up to Nov 22, 2026 14:09:18 UTC)", j.GetAdditionalInfo()["title"])
	assert.Equal(t, "metrics", j.GetAdditionalInfo()["actual_action_name"])
	require.Len(t, output.Results, 2)
	cpu := output.Results[0].Payload[0]
	assert.Equal(t, "OverallCPUChart", cpu.Metric["__name__"])
	assert.Equal(t, "%", cpu.Metric["unit"])
	assert.Equal(t, "91234000000007007", cpu.Metric["s247_monitor_id"])
	assert.Len(t, cpu.Values, 5)

	ins := j.GetInsights()
	require.Len(t, ins, 2)
	assert.Equal(t, "Site24x7 cpu usage on web-portal-01, Nov 22, 2026 14:05:18 UTC – Nov 22, 2026 14:09:18 UTC: last 99.0%, avg 97.0%, max 99.0%", ins[0].Message)
	for _, i := range ins {
		assert.NotContains(t, strings.ToLower(i.Message), "latest")
	}
	assert.Equal(t, 1, h.fake.perfCalls)
}

func TestSite24x7Action_ReuseRules(t *testing.T) {
	h := useS247(t)
	_, _ = s247Perf.Execute(s247Event("acct-1", nil), nil)
	require.Equal(t, 1, h.fake.perfCalls)

	// Same outage, 10 minutes later: the card covers it and is reused.
	h.now = h.now.Add(10 * time.Minute)
	_, _ = s247Perf.Execute(s247Event("acct-1", nil), nil)
	assert.Equal(t, 1, h.fake.perfCalls, "covering card reused")

	// A new outage after the data ended, within 20 minutes of the fetch: a pointer, never stale insights.
	later := s247Outage.Add(12 * time.Minute)
	newOutage := func(e *playbooks.PlaybookEvent) {
		e.Labels["s247_outage_id"] = itoa64(later.UnixMilli())
		e.StartedAt = &later
	}
	resp, _ := s247Perf.Execute(s247Event("acct-1", newOutage), nil)
	assert.Equal(t, 1, h.fake.perfCalls)
	text := s247Text(t, resp)
	assert.Contains(t, text, "before this outage began at Nov 22, 2026 14:20:18 UTC")
	assert.NotContains(t, text, "last 99")

	// Another account never gets this account's card.
	_, _ = s247Perf.Execute(s247Event("acct-2", nil), nil)
	assert.Equal(t, 2, h.fake.perfCalls)

	// The DOWN class has its own throttle: it fetches right away.
	_, _ = s247Perf.Execute(s247Event("acct-1", func(e *playbooks.PlaybookEvent) {
		newOutage(e)
		e.Labels["s247_class"] = "down"
	}), nil)
	assert.Equal(t, 3, h.fake.perfCalls, "a DOWN after its TROUBLE reads its own data")

	// 20 minutes after the first fetch the new outage is read.
	h.now = s247Outage.Add(90*time.Second + 21*time.Minute)
	_, _ = s247Perf.Execute(s247Event("acct-1", newOutage), nil)
	assert.Equal(t, 4, h.fake.perfCalls)

	// A covering card older than 30 minutes is not reused.
	h.now = h.now.Add(31 * time.Minute)
	_, _ = s247Perf.Execute(s247Event("acct-1", newOutage), nil)
	assert.Equal(t, 5, h.fake.perfCalls)
}

func TestSite24x7Action_FailuresAndBreakers(t *testing.T) {
	h := useS247(t)
	notReadable := &site24x7client.Error{Kind: site24x7client.ErrNotReadable, Detail: "Site24x7 answered HTTP 404: Monitor not found"}
	unreachable := &site24x7client.Error{Kind: site24x7client.ErrUnreachable, Detail: "Site24x7 did not answer in time"}
	refused := &site24x7client.Error{Kind: site24x7client.ErrCredentials, Detail: "Zoho rejected the client (invalid_client)"}

	// A monitor this connection cannot read: a notice for this event, no breaker, nothing cached.
	h.fake.perfErrs = []error{notReadable}
	resp, _ := s247Perf.Execute(s247Event("acct-1", nil), nil)
	assert.Contains(t, s247Text(t, resp), "Monitor not found")
	resp, _ = s247Perf.Execute(s247Event("acct-1", nil), nil)
	assert.Contains(t, s247Text(t, resp), "not retried before")
	assert.Equal(t, 1, h.fake.perfCalls, "an unreadable monitor is not asked again within 20 minutes")
	_, _ = s247Perf.Execute(s247Event("acct-2", nil), nil)
	assert.Equal(t, 2, h.fake.perfCalls, "another account is not affected: no breaker")
	h.now = h.now.Add(21 * time.Minute)
	_, _ = s247Perf.Execute(s247Event("acct-1", nil), nil)
	assert.Equal(t, 3, h.fake.perfCalls)

	// Unreachable: retried once, then this account's calls pause; another account's do not.
	h = useS247(t)
	h.fake.perfErrs = []error{unreachable, unreachable}
	resp, _ = s247Perf.Execute(s247Event("acct-1", nil), nil)
	assert.Equal(t, 2, h.fake.perfCalls, "one retry")
	assert.Contains(t, s247Text(t, resp), "did not answer")
	resp, _ = s247Perf.Execute(s247Event("acct-1", nil), nil)
	assert.Contains(t, s247Text(t, resp), "paused")
	_, _ = s247Perf.Execute(s247Event("acct-2", nil), nil)
	assert.Equal(t, 3, h.fake.perfCalls)

	// A transient failure that recovers on the retry gives the card.
	h = useS247(t)
	h.fake.perfErrs = []error{unreachable}
	resp, _ = s247Perf.Execute(s247Event("acct-1", nil), nil)
	_, isJSON := resp.(playbooks.PlaybookActionResponseJson)
	assert.True(t, isJSON)

	// Refused credentials stop every account on the integration.
	h = useS247(t)
	h.fake.perfErrs = []error{refused}
	_, _ = s247Perf.Execute(s247Event("acct-1", nil), nil)
	resp, _ = s247Perf.Execute(s247Event("acct-2", nil), nil)
	assert.Contains(t, s247Text(t, resp), "paused")
	assert.Equal(t, 1, h.fake.perfCalls)
	h.now = h.now.Add(6 * time.Minute)
	_, _ = s247Perf.Execute(s247Event("acct-2", nil), nil)
	assert.Equal(t, 2, h.fake.perfCalls, "the breaker closes after 5 minutes")
}

func TestSite24x7Action_NoSamplesIsANotice(t *testing.T) {
	h := useS247(t)
	h.fake.series = nil
	resp, _ := s247Perf.Execute(s247Event("acct-1", nil), nil)
	assert.Contains(t, s247Text(t, resp), "no CPU, memory or disk samples")
}

func TestSite24x7Action_AlarmsCard(t *testing.T) {
	h := useS247(t)
	h.fake.alarms = []site24x7client.Alarm{
		{Start: s247Outage, Kind: "trouble", Reason: "CPU Usage exceeds 90 %"},
		{Start: s247Outage.Add(-time.Hour), End: s247Outage.Add(-50 * time.Minute), Kind: "down", Reason: "Agent service | stopped\nagain"},
	}
	resp, err := s247Alarms.Execute(s247Event("acct-1", nil), nil)
	require.NoError(t, err)
	md := resp.(s247Markdown)
	assert.Equal(t, s247AlarmsTitle, md.Title)
	assert.Contains(t, md.Data, "| Nov 22, 2026 14:08:18 UTC | ongoing | trouble | CPU Usage exceeds 90 % |")
	assert.Contains(t, md.Data, "| down | Agent service / stopped again |", "pipes and newlines cannot break the table")
	require.Len(t, md.Insight, 1)
	assert.Equal(t, "Site24x7: 2 alarms for web-portal-01 in the 24 hours before Nov 22, 2026 14:09:48 UTC; the most recent: trouble from Nov 22, 2026 14:08:18 UTC (CPU Usage exceeds 90 %)", md.Insight[0].Message)
	assert.Equal(t, 1, h.fake.alarmCalls)
	assert.Equal(t, 0, h.fake.perfCalls, "each action makes its own one call")

	h.fake.alarms = nil
	resp, _ = s247Alarms.Execute(s247Event("acct-9", nil), nil)
	assert.Contains(t, s247Text(t, resp), "recorded no alarms")
}

func itoa64(v int64) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// Auto-run dedups actions by type; the two Site24x7 actions share one, so their
// variant keys must differ or the alarms card would never run.
func TestSite24x7Action_BothActionsAutoRun(t *testing.T) {
	perf, ok := playbooks.GetAction(s247PerfActionName)
	require.True(t, ok)
	alarms, ok := playbooks.GetAction(s247AlarmsActionName)
	require.True(t, ok)
	assert.NotEqual(t, perf.(playbooks.PlaybookActionVariant).VariantKey(), alarms.(playbooks.PlaybookActionVariant).VariantKey())
}

func TestSite24x7Action_DataEndIsTheLastSampleNotTheFetchTime(t *testing.T) {
	h := useS247(t)
	h.now = s247Outage.Add(10 * time.Minute) // the last sample is at 14:09:18
	resp, _ := s247Perf.Execute(s247Event("acct-1", nil), nil)
	_, j := cardJSON(t, resp)
	assert.Equal(t, "Site24x7 monitor data (up to Nov 22, 2026 14:09:18 UTC)", j.GetAdditionalInfo()["title"])

	// An outage anchored after the last sample but before the fetch is not covered.
	gap := s247Outage.Add(5 * time.Minute)
	resp, _ = s247Perf.Execute(s247Event("acct-1", func(e *playbooks.PlaybookEvent) {
		e.Labels["s247_outage_id"] = itoa64(gap.UnixMilli())
		e.StartedAt = &gap
	}), nil)
	assert.Contains(t, s247Text(t, resp), "before this outage began")
	assert.Equal(t, 1, h.fake.perfCalls)
}

func TestSite24x7Action_AlarmsCoverOnlyOnceTheAlarmIsListed(t *testing.T) {
	h := useS247(t)
	h.fake.alarms = []site24x7client.Alarm{{Start: s247Outage.Add(-time.Hour), Kind: "down"}} // this outage not listed yet
	_, _ = s247Alarms.Execute(s247Event("acct-1", nil), nil)
	resp, _ := s247Alarms.Execute(s247Event("acct-1", nil), nil)
	assert.Contains(t, s247Text(t, resp), "before this outage began", "an early read is not reused as if it listed this outage")
	assert.Equal(t, 1, h.fake.alarmCalls)
}

func TestSite24x7Action_QuotaPausesTheWholeIntegration(t *testing.T) {
	h := useS247(t)
	h.fake.perfErrs = []error{&site24x7client.Error{Kind: site24x7client.ErrQuota, Detail: "Zoho refused a new access token"}}
	_, _ = s247Perf.Execute(s247Event("acct-1", nil), nil)
	resp, _ := s247Perf.Execute(s247Event("acct-2", nil), nil)
	assert.Contains(t, s247Text(t, resp), "paused")
	assert.Equal(t, 1, h.fake.perfCalls)
}

func TestSite24x7Action_HostTextIsCleaned(t *testing.T) {
	useS247(t)
	resp, _ := s247Alarms.Execute(s247Event("acct-1", func(e *playbooks.PlaybookEvent) { e.SubjectName = "web\n| injected" }), nil)
	assert.NotContains(t, s247Text(t, resp), "\n|")
}
