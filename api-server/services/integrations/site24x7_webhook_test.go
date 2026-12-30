package integrations

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"nudgebee/services/event"
	"nudgebee/services/integrations/core"
	"nudgebee/services/security"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The fixtures in testdata/site24x7 are real posts from a Site24x7 trial (India DC,
// 2026-11-22), with ids, names, tags and the RCA token replaced: a CPU threshold
// alert and its recovery, then an agent stop and its recovery, on one Linux server
// monitor. MONITOR_ID keeps the JSON type Site24x7 sent (a number on TROUBLE/UP, a
// string on DOWN). One command line was given a planted --password to prove
// command lines never reach the description.
const (
	s247TestIntegrationId = "5c1e9f0a-2b7d-4e43-9a61-0d8f3c2b7a15"
	s247TestMonitorId     = "91234000000007007"
)

func s247Fixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "site24x7", name))
	require.NoError(t, err)
	return string(b)
}

// s247Edit rewrites fields of a fixture. A nil value deletes the field.
func s247Edit(t *testing.T, body string, edits map[string]any) string {
	t.Helper()
	var m map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(body), &m))
	for k, v := range edits {
		if v == nil {
			delete(m, k)
			continue
		}
		raw, err := json.Marshal(v)
		require.NoError(t, err)
		m[k] = raw
	}
	out, err := json.Marshal(m)
	require.NoError(t, err)
	return string(out)
}

func s247Settings() []core.IntegrationConfigValue {
	return []core.IntegrationConfigValue{{Name: core.SyntheticIntegrationIdKey, Value: s247TestIntegrationId}}
}

func processS247(body string) ([]core.EventIncomingWebhook, error) {
	sc := security.NewRequestContextForSuperAdmin(nil, nil, nil)
	return Site24x7Webhook{}.ProcessEventWebook(sc, s247Settings(), "acct-1", body)
}

func mustProcessS247(t *testing.T, body string) []core.EventIncomingWebhook {
	t.Helper()
	got, err := processS247(body)
	require.NoError(t, err)
	return got
}

func s247Class(e core.EventIncomingWebhook) string {
	return e.Investigation.Labels["s247_class"]
}

// s247Pick returns the delivery for one alert class.
func s247Pick(t *testing.T, events []core.EventIncomingWebhook, class string) core.EventIncomingWebhook {
	t.Helper()
	for _, e := range events {
		if s247Class(e) == class {
			return e
		}
	}
	t.Fatalf("no %s delivery in %d events", class, len(events))
	return core.EventIncomingWebhook{}
}

func TestSite24x7_TroubleFiresThresholdAndResolvesDown(t *testing.T) {
	events := mustProcessS247(t, s247Fixture(t, "server_trouble_cpu.json"))
	require.Len(t, events, 2)

	fire := events[0]
	assert.Equal(t, site24x7ClassThreshold, s247Class(fire), "the stated item comes first: the stored row is built from item 0")
	assert.Equal(t, string(event.EventStatusFiring), fire.EventStatus)
	assert.Equal(t, "s247:"+s247TestIntegrationId+":"+s247TestMonitorId+"|threshold", fire.EventId)
	assert.Equal(t, fire.EventId, fire.Investigation.Fingerprint)
	assert.Equal(t, "1795349470075", fire.FiringKey)
	assert.Equal(t, time.UnixMilli(1795349470075).UTC(), fire.EventCreatedAt)
	assert.Equal(t, string(event.EventPriorityMedium), fire.EventPriority)
	assert.Equal(t, "CPU Usage exceeds 90 % on web-portal-01", fire.EventTitle)
	assert.Equal(t, "Site24x7 SERVER threshold", fire.Investigation.RuleName)
	assert.Equal(t, "web-portal-01", fire.EventSubjectName)
	assert.Equal(t, "host", fire.EventSubjectKind)
	assert.Equal(t, "https://www.site24x7.in/app/client#/home/monitors/"+s247TestMonitorId+"/Summary", fire.EventUrl)

	labels := fire.Investigation.Labels
	assert.Equal(t, "10.0.0.4", labels["instance"], "links the event to the VM through ResolveVMSubject")
	assert.Equal(t, "Site24x7", labels["source_tool"])
	assert.Equal(t, s247TestMonitorId, labels["s247_monitor_id"])
	assert.Equal(t, "TROUBLE", labels["s247_status"])
	assert.Equal(t, "CPUUSEDPERCENT", labels["s247_condition"])
	assert.Equal(t, "cpu_alerts", labels["s247_alarm_category"])
	assert.Equal(t, "owner:platform-team,sr_role:Web Server,sr_category:mid-tier-server", labels["s247_tags"])
	assert.Equal(t, "true", labels["nb_skip_workload_match"])
	assert.NotContains(t, labels, "url", "a server's MONITORURL is its name, not a link")

	desc := fire.EventDescription
	lines := strings.Split(desc, "\n")
	assert.Contains(t, lines, "- CPUUSEDPERCENT: CPU Usage exceeds 90 % (poll value 100.0 %)", "one failed attribute per line")
	assert.Contains(t, lines, "| sh | 4162 | 49.75 | 0.0 |", "the culprit process is a row of a markdown table")
	assert.Contains(t, lines, "| Process | PID | CPU % | Memory MB |")
	assert.Contains(t, desc, "Top processes by memory")

	down := events[1]
	assert.Equal(t, site24x7ClassDown, s247Class(down))
	assert.Equal(t, string(event.EventStatusResolved), down.EventStatus)
	assert.Empty(t, down.FiringKey, "an implied resolve names no outage of the class it ends")
	assert.Equal(t, time.UnixMilli(1795349470075).UTC(), down.EventEndsAt, "ALERT_TIME guards the fingerprint close")
	assert.NotEqual(t, fire.WebhookId, down.WebhookId)
}

func TestSite24x7_CommandLinesNeverReachTheEvent(t *testing.T) {
	for _, e := range mustProcessS247(t, s247Fixture(t, "server_trouble_cpu.json")) {
		for _, text := range []string{e.EventDescription, e.EventTitle} {
			assert.NotContains(t, text, "hunter2")
			assert.NotContains(t, text, "while :")
			assert.NotContains(t, text, "/opt/")
		}
		for k, v := range e.Investigation.Labels {
			assert.NotContains(t, v, "hunter2", "label %s", k)
		}
	}
}

func TestSite24x7_UpResolvesBothWithTheFiringItEnds(t *testing.T) {
	trouble := s247Pick(t, mustProcessS247(t, s247Fixture(t, "server_trouble_cpu.json")), site24x7ClassThreshold)
	up := mustProcessS247(t, s247Fixture(t, "server_up_cpu.json"))
	require.Len(t, up, 2)
	for _, e := range up {
		assert.Equal(t, string(event.EventStatusResolved), e.EventStatus)
		assert.Equal(t, "1795349470075", e.FiringKey)
		assert.Equal(t, time.UnixMilli(1795349709933).UTC(), e.EventEndsAt)
	}
	threshold := s247Pick(t, up, site24x7ClassThreshold)
	assert.Equal(t, trouble.EventId, threshold.EventId)
	assert.Equal(t, trouble.Investigation.RuleName, threshold.Investigation.RuleName)
	assert.Equal(t, "CPU Usage exceeds 90 % on web-portal-01", threshold.EventTitle, `" (Resolved)" is dropped`)

	down := mustProcessS247(t, s247Fixture(t, "server_down_agent.json"))
	require.Len(t, down, 2)
	fire := down[0]
	assert.Equal(t, site24x7ClassDown, s247Class(fire), "the stated item comes first")
	endsThreshold := down[1]
	assert.Equal(t, site24x7ClassThreshold, s247Class(endsThreshold))
	assert.Equal(t, string(event.EventStatusResolved), endsThreshold.EventStatus, "Site24x7 ends a TROUBLE outage when the monitor goes DOWN")
	assert.Empty(t, endsThreshold.FiringKey)
	assert.Equal(t, time.UnixMilli(1795349932036).UTC(), endsThreshold.EventEndsAt)
	assert.Equal(t, string(event.EventStatusFiring), fire.EventStatus)
	assert.Equal(t, string(event.EventPriorityHigh), fire.EventPriority)
	assert.Equal(t, s247TestMonitorId, fire.Investigation.Labels["s247_monitor_id"], "MONITOR_ID sent as a string")
	assert.Equal(t, "AVAILABILITY", fire.Investigation.Labels["s247_condition"])
	assert.Equal(t, "Site24x7 SERVER down", fire.Investigation.RuleName)
	assert.Equal(t, "Agent service for host is stopped since 22 November 2026, 5:48 pm IST on web-portal-01", fire.EventTitle,
		"the reason's closing full stop is dropped")

	agentUp := s247Pick(t, mustProcessS247(t, s247Fixture(t, "server_up_agent.json")), site24x7ClassDown)
	assert.Equal(t, fire.EventId, agentUp.EventId)
	assert.Equal(t, fire.FiringKey, agentUp.FiringKey)
}

func TestSite24x7_MonitorIdAbove2To53StaysExact(t *testing.T) {
	// No MONITOR_ID_IN_TEXT: the numeric MONITOR_ID is the only id. Decoded as a
	// float64 it would round to ...008.
	body := `{"STATUS":"DOWN","MONITOR_ID":91234000000007007,"MONITORNAME":"web-portal-01","OUTAGE_TIME_UNIX_FORMAT":"1795349932036"}`
	e := s247Pick(t, mustProcessS247(t, body), site24x7ClassDown)
	assert.Equal(t, s247TestMonitorId, e.Investigation.Labels["s247_monitor_id"])
	assert.True(t, strings.HasSuffix(e.EventId, ":"+s247TestMonitorId+"|down"))
}

func TestSite24x7_RejectsBodiesWithoutIncidentParameters(t *testing.T) {
	base := s247Fixture(t, "server_down_agent.json")
	cases := map[string]string{
		"payload":            "status=down",
		"STATUS":             s247Edit(t, base, map[string]any{"STATUS": nil}),
		"MONITOR_ID_IN_TEXT": s247Edit(t, base, map[string]any{"MONITOR_ID_IN_TEXT": nil, "MONITOR_ID": nil}),
		"MONITORNAME":        s247Edit(t, base, map[string]any{"MONITORNAME": ""}),
	}
	for field, body := range cases {
		t.Run(field, func(t *testing.T) {
			err := Site24x7Webhook{}.ValidateWebhookPayload(body)
			var verr *core.WebhookValidationError
			require.True(t, errors.As(err, &verr), "want a validation error, got %v", err)
			require.NotEmpty(t, verr.Items)
			assert.Equal(t, field, verr.Items[0].Field)
		})
	}
	assert.NoError(t, Site24x7Webhook{}.ValidateWebhookPayload(base))
}

func TestSite24x7_UnknownStatusIsSkippedNotRejected(t *testing.T) {
	body := s247Edit(t, s247Fixture(t, "server_down_agent.json"), map[string]any{"STATUS": "MAINTENANCE"})
	assert.NoError(t, Site24x7Webhook{}.ValidateWebhookPayload(body), "a status Site24x7 adds later must not 400")
	_, err := processS247(body)
	assert.True(t, errors.Is(err, core.ErrEventNotSupported))
}

func TestSite24x7_CriticalIsHighThreshold(t *testing.T) {
	body := s247Edit(t, s247Fixture(t, "server_trouble_cpu.json"), map[string]any{"STATUS": "critical"})
	fire := mustProcessS247(t, body)[0]
	assert.Equal(t, site24x7ClassThreshold, s247Class(fire))
	assert.Equal(t, string(event.EventPriorityHigh), fire.EventPriority)
}

func TestSite24x7_LinksAndDescriptionAreBounded(t *testing.T) {
	long := strings.Repeat("x", 300) + "|\x1b[31m"
	body := s247Edit(t, s247Fixture(t, "server_trouble_cpu.json"), map[string]any{
		"MONITOR_DASHBOARD_LINK": "https://evil.example.com/site24x7",
		"TOP_PROCESS_BY_CPU": []map[string]any{
			{"Process Name": long, "Process Id": "1", "CPU Usage(%)": 99, "Memory Usage(MB)": "1"},
		},
	})
	fire := mustProcessS247(t, body)[0]
	assert.Empty(t, fire.EventUrl, "only a Site24x7 host is kept as the event link")
	assert.NotContains(t, fire.EventDescription, "\x1b")
	assert.NotContains(t, fire.EventDescription, "x|", "a pipe in a cell would break the table")
	assert.LessOrEqual(t, len(fire.EventDescription), site24x7MaxDescription+len("…"))

	url := s247Edit(t, s247Fixture(t, "server_down_agent.json"), map[string]any{
		"MONITORTYPE": "URL", "MONITORURL": "https://svc:s3cret@portal.example.com/health?token=abc#x", "IPv4": nil,
		"MONITORNAME": "portal\x00\x1b[2Jhealth",
	})
	e := mustProcessS247(t, url)[0]
	assert.Equal(t, "other", e.EventSubjectKind)
	assert.Equal(t, "https://portal.example.com/health", e.Investigation.Labels["url"], "credentials, query and fragment are dropped")
	assert.NotContains(t, e.Investigation.Labels, "instance")
	assert.NotContains(t, e.EventSubjectName, "\x1b")

	for _, host := range []string{"https://site24x7.in.attacker.example/x", "http://www.site24x7.in/x"} {
		body := s247Edit(t, s247Fixture(t, "server_down_agent.json"), map[string]any{"MONITOR_DASHBOARD_LINK": host})
		assert.Empty(t, mustProcessS247(t, body)[0].EventUrl, host)
	}
	badIP := s247Edit(t, s247Fixture(t, "server_down_agent.json"), map[string]any{"IPv4": []string{"not-an-ip"}})
	assert.NotContains(t, mustProcessS247(t, badIP)[0].Investigation.Labels, "instance")
}

func TestSite24x7_ImplausibleOutageTimeGivesNoFiringKey(t *testing.T) {
	for _, outage := range []string{"0", "abc", "99999999999999999"} {
		body := s247Edit(t, s247Fixture(t, "server_down_agent.json"), map[string]any{"OUTAGE_TIME_UNIX_FORMAT": outage})
		e := mustProcessS247(t, body)[0]
		assert.Empty(t, e.FiringKey, outage)
		assert.Equal(t, time.UnixMilli(1795349932036).UTC(), e.EventCreatedAt, "falls back to ALERT_TIME")
	}
}

func TestSite24x7_SkipsResolvedReplay(t *testing.T) {
	assert.True(t, Site24x7Webhook{}.SkipResolvedReplay())
}

// s247Store models what the event service does with these deliveries, as far as
// open/closed goes: a firing opens a row unless the alert has an open row
// (firingRowQuery prefers it) or a closed row of the same firing; a resolve closes
// rows by fingerprint when starts_at <= ends_at (ResolveEventQuery), and by the
// firing's finding_id when it carries a FiringKey (resolveEvent).
type s247Row struct {
	findingId, fingerprint string
	startsAt               time.Time
	open                   bool
}

type s247Store struct{ rows []*s247Row }

func (s *s247Store) apply(e core.EventIncomingWebhook) {
	switch e.EventStatus {
	case string(event.EventStatusFiring):
		for _, r := range s.rows {
			if r.fingerprint == e.Investigation.Fingerprint && (r.open || r.startsAt.Equal(e.EventCreatedAt)) {
				return
			}
		}
		s.rows = append(s.rows, &s247Row{core.FiringFindingID(e.EventId, e.FiringKey), e.Investigation.Fingerprint, e.EventCreatedAt, true})
	case string(event.EventStatusResolved):
		firingId := core.FiringFindingID(e.EventId, e.FiringKey)
		for _, r := range s.rows {
			byFingerprint := r.fingerprint == e.EventId && !r.startsAt.After(e.EventEndsAt)
			byFiring := e.FiringKey != "" && r.findingId == firingId
			if r.open && (byFingerprint || byFiring) {
				r.open = false
			}
		}
	}
}

func (s *s247Store) open() []string {
	var out []string
	for _, r := range s.rows {
		if r.open {
			out = append(out, r.findingId)
		}
	}
	return out
}

// s247Post builds one post at minute n. A firing status starts a new outage when
// the monitor's previous status differed, as Site24x7 does; UP carries the outage
// it ends.
func s247Post(t *testing.T, status string, outage, minute int64) string {
	t.Helper()
	base := int64(1795349400000)
	return s247Edit(t, s247Fixture(t, "server_trouble_cpu.json"), map[string]any{
		"STATUS":                  status,
		"OUTAGE_TIME_UNIX_FORMAT": strconv.FormatInt(base+outage*60000, 10),
		"ALERT_TIME":              strconv.FormatInt(base+minute*60000, 10),
	})
}

func TestSite24x7_EverySequenceEndingInUpLeavesNothingOpen(t *testing.T) {
	statuses := []string{"DOWN", "TROUBLE", "CRITICAL"}
	var sequences [][]string
	var grow func(seq []string)
	grow = func(seq []string) {
		if len(seq) > 0 {
			sequences = append(sequences, append(append([]string{}, seq...), "UP"))
		}
		if len(seq) == 4 {
			return
		}
		for _, s := range statuses {
			grow(append(append([]string{}, seq...), s))
		}
	}
	grow(nil)
	require.Len(t, sequences, 3+9+27+81)

	for _, seq := range sequences {
		t.Run(strings.Join(seq, ">"), func(t *testing.T) {
			store := &s247Store{}
			var outage int64
			prev := ""
			for i, status := range seq {
				if status != "UP" && status != prev {
					outage = int64(i)
				}
				for _, e := range mustProcessS247(t, s247Post(t, status, outage, int64(i))) {
					store.apply(e)
				}
				prev = status
			}
			assert.Empty(t, store.open())
		})
	}
}

// Live on the trial: TROUBLE(CPU) at 19:50:18, agent stopped → DOWN at 19:52:41, UP
// at 19:55:09. Site24x7's alarm report ends the TROUBLE outage at 19:52:41.
func TestSite24x7_HostDownIsItsOwnEventAndEndsTheThreshold(t *testing.T) {
	store := &s247Store{}
	for _, e := range mustProcessS247(t, s247Post(t, "TROUBLE", 0, 0)) {
		store.apply(e)
	}
	for _, e := range mustProcessS247(t, s247Post(t, "DOWN", 3, 3)) {
		store.apply(e)
	}
	open := store.open()
	require.Len(t, open, 1, "the host-down event is its own event, with its own investigation")
	assert.Contains(t, open[0], "|down-", "and the CPU event ends where Site24x7 ends it")
	require.Len(t, store.rows, 2)
	for _, e := range mustProcessS247(t, s247Post(t, "UP", 3, 6)) {
		store.apply(e)
	}
	assert.Empty(t, store.open())
}

func TestSite24x7_DelayedTroubleDoesNotCloseANewerDown(t *testing.T) {
	store := &s247Store{}
	apply := func(body string) {
		for _, e := range mustProcessS247(t, body) {
			store.apply(e)
		}
	}
	apply(s247Post(t, "TROUBLE", 0, 0))
	apply(s247Post(t, "UP", 0, 2))
	apply(s247Post(t, "DOWN", 5, 5))
	apply(s247Post(t, "TROUBLE", 0, 0)) // a retry of the first post, processed late
	open := store.open()
	require.Len(t, open, 1, "the late TROUBLE reopens nothing it closed, and the down event stays open")
	assert.Contains(t, open, core.FiringFindingID(site24x7Fingerprint(s247TestIntegrationId, s247TestMonitorId, site24x7ClassDown), "1795349700000"))
}

func TestSite24x7_LateDownRetryAfterUpStaysClosed(t *testing.T) {
	store := &s247Store{}
	apply := func(body string) {
		for _, e := range mustProcessS247(t, body) {
			store.apply(e)
		}
	}
	apply(s247Post(t, "DOWN", 0, 0))
	apply(s247Post(t, "UP", 0, 3))
	apply(s247Post(t, "DOWN", 0, 0)) // a retry of the DOWN, processed after its UP
	assert.Empty(t, store.open())
}
