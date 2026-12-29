package observability

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"nudgebee/services/common"
	"nudgebee/services/eventrule/playbooks"
	"nudgebee/services/integrations"
	"nudgebee/services/integrations/site24x7client"
	"nudgebee/services/security"
)

// site24x7_monitor_data and site24x7_alarms attach what Site24x7 measured around a
// Site24x7 alert: the monitor's CPU, memory and disk at poll resolution, and its
// alarms of the last 24 hours. One API call each.
//
// The connection is the one linked to the event's account. Successful reads are
// reused only while they cover the event's outage; fresh reads are throttled per
// monitor, alert class and account to stay inside Site24x7's documented ~200 calls
// per monitor per day. Nothing relies on cache TTLs: the default in-memory cache
// ignores them. See docs/site24x7-integration-spec.md (PR 2).
func init() {
	playbooks.RegisterAction(s247PerfActionName, &site24x7Action{kind: s247KindPerf})
	playbooks.RegisterAction(s247AlarmsActionName, &site24x7Action{kind: s247KindAlarms})
	common.CacheCreateNamespace(s247CardNamespace, common.CacheNamespaceWithExpiration(time.Hour))
}

const (
	s247PerfActionName   = "site24x7_monitor_data"
	s247AlarmsActionName = "site24x7_alarms"
	s247PerfTitle        = "Site24x7 monitor data"
	s247AlarmsTitle      = "Site24x7 recent alarms"
	s247WebhookSource    = "site24x7_webhook"
	s247CardNamespace    = "site24x7_card"

	s247KindPerf   = "perf"
	s247KindAlarms = "alarms"

	s247LeadIn        = 30 * time.Minute
	s247MaxWindow     = 6 * time.Hour
	s247ActionTimeout = 20 * time.Second
	s247CallTimeout   = 10 * time.Second
	s247MinBudget     = 8 * time.Second
	s247RetryAfter    = time.Second
	s247ReuseFor      = 30 * time.Minute
	s247FetchEvery    = 20 * time.Minute
	s247ConfigTTL     = 60 * time.Second
	s247BreakFor      = 5 * time.Minute
	s247MaxAlarmRows  = 10
	s247MaxReasonLen  = 160
)

type site24x7Action struct{ kind string }

// VariantKey keeps the two actions apart: they share a type, and auto-run
// dedups by type, so without it only one of them would ever run.
func (a *site24x7Action) VariantKey() string { return a.kind }

// site24x7Reader is the part of the client the actions use; tests replace it.
type site24x7Reader interface {
	Performance(ctx context.Context, monitorID string, start, end time.Time) ([]site24x7client.Series, error)
	Alarms(ctx context.Context, monitorID string) ([]site24x7client.Alarm, error)
}

// Seams for tests.
var (
	s247Now       = time.Now
	s247GetConfig = func(sc *security.RequestContext, accountID string) (site24x7client.Config, error) {
		return integrations.GetSite24x7ConfigForAccount(sc, accountID)
	}
	s247NewReader = func(cfg site24x7client.Config) (site24x7Reader, error) { return site24x7client.New(cfg) }
	s247Shared    = newS247Store(sharedS247Cache{})
	s247Sleep     = func(ctx context.Context, d time.Duration) {
		select {
		case <-ctx.Done():
		case <-time.After(d):
		}
	}
)

// s247Read is a stored successful read. Its times travel inside the value, so a
// cache that ignores TTLs cannot serve it beyond the rules below.
type s247Read struct {
	FetchedAt time.Time               `json:"fetched_at"`
	DataEnd   time.Time               `json:"data_end"`
	Start     time.Time               `json:"start"`
	Series    []site24x7client.Series `json:"series,omitempty"`
	Alarms    []site24x7client.Alarm  `json:"alarms,omitempty"`
	Monitor   string                  `json:"monitor"`
}

type s247CardCache interface {
	Get(key string) ([]byte, bool)
	Set(key string, value []byte)
}

type sharedS247Cache struct{}

func (sharedS247Cache) Get(key string) ([]byte, bool) { return common.CacheGet(s247CardNamespace, key) }
func (sharedS247Cache) Set(key string, v []byte) {
	_ = common.CacheSet(s247CardNamespace, key, v, common.CacheSetWithExpiration(time.Hour))
}

type s247ConfigEntry struct {
	cfg site24x7client.Config
	err error
	at  time.Time
}

// s247Store holds the per-pod tiers and the breakers.
type s247Store struct {
	shared   s247CardCache
	mu       sync.Mutex
	reads    map[string]s247Read
	configs  map[string]s247ConfigEntry
	breakers map[string]time.Time
	failures map[string]s247Failure
}

// s247Failure is a read that will fail the same way again (not readable).
type s247Failure struct {
	reason string
	at     time.Time
}

func (s *s247Store) fail(key, reason string, at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failures[key] = s247Failure{reason: reason, at: at}
	for k, f := range s.failures {
		if at.Sub(f.at) >= s247FetchEvery {
			delete(s.failures, k)
		}
	}
}

func (s *s247Store) failure(key string) (s247Failure, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, ok := s.failures[key]
	return f, ok
}

func newS247Store(shared s247CardCache) *s247Store {
	return &s247Store{shared: shared, reads: map[string]s247Read{}, configs: map[string]s247ConfigEntry{},
		breakers: map[string]time.Time{}, failures: map[string]s247Failure{}}
}

func (s *s247Store) read(key string) (s247Read, bool) {
	s.mu.Lock()
	r, ok := s.reads[key]
	s.mu.Unlock()
	if raw, found := s.shared.Get(key); found {
		var shared s247Read
		if json.Unmarshal(raw, &shared) == nil && (!ok || shared.FetchedAt.After(r.FetchedAt)) {
			r, ok = shared, true
		}
	}
	return r, ok
}

func (s *s247Store) remember(key string, r s247Read) {
	s.mu.Lock()
	s.reads[key] = r
	for k, e := range s.reads {
		if s247Now().Sub(e.FetchedAt) > s247ReuseFor+s247FetchEvery {
			delete(s.reads, k)
		}
	}
	s.mu.Unlock()
	if raw, err := json.Marshal(r); err == nil {
		s.shared.Set(key, raw)
	}
}

func (s *s247Store) config(ctx playbooks.PlaybookActionContext, now time.Time) (site24x7client.Config, error) {
	key := ctx.GetTenantId() + "|" + ctx.GetAccountId()
	s.mu.Lock()
	if e, ok := s.configs[key]; ok && now.Sub(e.at) < s247ConfigTTL {
		s.mu.Unlock()
		return e.cfg, e.err
	}
	s.mu.Unlock()
	sc := security.NewRequestContextForTenantAdmin(ctx.GetTenantId(), ctx.GetLogger(), nil, nil)
	cfg, err := s247GetConfig(sc, ctx.GetAccountId())
	s.mu.Lock()
	s.configs[key] = s247ConfigEntry{cfg: cfg, err: err, at: now}
	s.mu.Unlock()
	return cfg, err
}

func (s *s247Store) open(keys ...string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, k := range keys {
		if until, ok := s.breakers[k]; ok && s247Now().Before(until) {
			return true
		}
	}
	return false
}

// trip opens the breaker that fits the failure: refused credentials stop the whole
// integration, an unreachable Site24x7 only this account's calls. A monitor that is
// not readable with this connection is this event's problem alone.
func (s *s247Store) trip(err error, integrationID, accountID string) {
	var key string
	switch {
	case errors.Is(err, site24x7client.ErrCredentials), errors.Is(err, site24x7client.ErrQuota):
		// Zoho's token cap and Site24x7's limits are per client, not per account.
		key = integrationID
	case errors.Is(err, site24x7client.ErrUnreachable):
		key = integrationID + "|" + accountID
	default:
		return
	}
	s.mu.Lock()
	s.breakers[key] = s247Now().Add(s247BreakFor)
	s.mu.Unlock()
}

// s247MonitorID is the Site24x7 monitor of the alert, digits only.
func s247MonitorID(labels map[string]string) string {
	id := strings.TrimSpace(labels["s247_monitor_id"])
	if id == "" {
		return ""
	}
	for _, r := range id {
		if r < '0' || r > '9' {
			return ""
		}
	}
	return id
}

// s247Anchor is the outage start: the webhook's outage time when it is a plausible
// epoch (the same bound as the webhook's firing key), else the event start, else now.
func s247Anchor(labels map[string]string, eventStart *time.Time, now time.Time) time.Time {
	if ms, err := strconv.ParseInt(strings.TrimSpace(labels["s247_outage_id"]), 10, 64); err == nil {
		t := time.UnixMilli(ms).UTC()
		if t.Year() >= 2000 && !t.After(now.Add(24*time.Hour)) {
			return t
		}
	}
	if eventStart != nil && !eventStart.IsZero() {
		return eventStart.UTC()
	}
	return now.UTC()
}

func (a *site24x7Action) name() string {
	if a.kind == s247KindAlarms {
		return s247AlarmsActionName
	}
	return s247PerfActionName
}

func (a *site24x7Action) title() string {
	if a.kind == s247KindAlarms {
		return s247AlarmsTitle
	}
	return s247PerfTitle
}

// CanAutoExecute checks the cheapest conditions first. A tenant with no Site24x7
// connection stops at the config lookup and gets no card at all.
func (a *site24x7Action) CanAutoExecute(ctx playbooks.PlaybookActionContext) bool {
	ev := ctx.GetEvent()
	if ev.Source != s247WebhookSource {
		return false
	}
	if s := strings.ToUpper(ev.Status); s == "RESOLVED" || s == "CLOSED" {
		return false
	}
	if ev.ExistingEvidenceActions[a.name()] || s247MonitorID(ev.Labels) == "" || ctx.GetTenantId() == "" || ctx.GetAccountId() == "" {
		return false
	}
	now := s247Now()
	if !ev.Deadline.IsZero() && ev.Deadline.Sub(now) < s247MinBudget {
		return false
	}
	_, err := s247Shared.config(ctx, now)
	return !errors.Is(err, integrations.ErrNoSite24x7Integration)
}

func (a *site24x7Action) AutoExecute(ctx playbooks.PlaybookActionContext) (playbooks.PlaybookActionResponse, error) {
	return a.Execute(ctx, map[string]any{})
}

// Execute reads the event's own monitor, also when run by hand; no caller-supplied
// monitor is accepted. Every outcome is a card; only a missing monitor id is an error.
func (a *site24x7Action) Execute(ctx playbooks.PlaybookActionContext, _ map[string]any) (playbooks.PlaybookActionResponse, error) {
	ev := ctx.GetEvent()
	monitorID := s247MonitorID(ev.Labels)
	if monitorID == "" {
		return nil, errors.New(a.name() + ": no numeric s247_monitor_id on the event")
	}
	monitor := site24x7client.Clean(ev.SubjectName, 120)
	if monitor == "" {
		monitor = "monitor " + monitorID
	}
	now := s247Now()
	cfg, err := s247Shared.config(ctx, now)
	if err != nil {
		return a.notice(fmt.Sprintf("Site24x7 data not read for %s: %s.", monitor, strings.TrimSuffix(err.Error(), "."))), nil
	}
	accountID := ctx.GetAccountId()
	if s247Shared.open(cfg.IntegrationID, cfg.IntegrationID+"|"+accountID) {
		return a.notice(fmt.Sprintf("Site24x7 data not read for %s: a recent call to Site24x7 failed, so calls are paused for a few minutes.", monitor)), nil
	}

	anchor := s247Anchor(ev.Labels, ev.AlertStart(), now)
	class := ev.Labels["s247_class"]
	key := strings.Join([]string{a.kind, cfg.IntegrationID, accountID, monitorID, class}, "|")

	if f, ok := s247Shared.failure(key); ok && now.Sub(f.at) < s247FetchEvery {
		return a.notice(fmt.Sprintf("Site24x7 data not read for %s: %s (not retried before %s).",
			monitor, f.reason, common.PresentationTime(f.at.Add(s247FetchEvery)))), nil
	}
	if prev, ok := s247Shared.read(key); ok {
		age := now.Sub(prev.FetchedAt)
		switch {
		case !prev.DataEnd.Before(anchor) && age < s247ReuseFor:
			return a.card(prev, monitor, monitorID), nil
		case age < s247FetchEvery:
			return a.notice(fmt.Sprintf("Site24x7 data for %s was last read at %s, before this outage began at %s. It is not read again within %d minutes, to stay inside Site24x7's API limit.",
				monitor, common.PresentationTime(prev.FetchedAt), common.PresentationTime(anchor), int(s247FetchEvery.Minutes()))), nil
		}
	}

	timeout := s247ActionTimeout
	if !ev.Deadline.IsZero() {
		if left := ev.Deadline.Sub(now) - 2*time.Second; left < timeout {
			timeout = left
		}
	}
	if timeout <= 0 {
		return a.notice(fmt.Sprintf("Site24x7 data not read for %s: the enrichment time budget ran out.", monitor)), nil
	}
	runCtx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	reader, err := s247NewReader(cfg)
	if err != nil {
		return a.notice(fmt.Sprintf("Site24x7 data not read for %s: %s.", monitor, err.Error())), nil
	}
	start := anchor.Add(-s247LeadIn)
	if now.Sub(start) > s247MaxWindow {
		start = now.Add(-s247MaxWindow)
	}
	read := s247Read{FetchedAt: now, Start: start, Monitor: monitor}
	err = a.fetchWithRetry(runCtx, reader, monitorID, start, now, &read)
	if err != nil {
		s247Shared.trip(err, cfg.IntegrationID, accountID)
		reason := site24x7client.Clean(err.Error(), 240)
		if errors.Is(err, site24x7client.ErrNotReadable) {
			// Not transient: a monitor this connection cannot read stays unreadable,
			// so each later event would spend a call on the same answer.
			s247Shared.fail(key, reason, now)
		}
		ctx.GetLogger().Warn(a.name()+": read failed", "monitor_id", monitorID, "error", err)
		return a.notice(fmt.Sprintf("Site24x7 data not read for %s: %s", monitor, reason)), nil
	}
	if a.kind == s247KindPerf && len(read.Series) == 0 {
		return a.notice(fmt.Sprintf("Site24x7 has no CPU, memory or disk samples for %s in %s (a suspended or non-server monitor has none).",
			monitor, common.PresentationRange(start, now))), nil
	}
	s247Shared.remember(key, read)
	return a.card(read, monitor, monitorID), nil
}

// fetchWithRetry makes the action's one call, retrying once on a transient failure.
func (a *site24x7Action) fetchWithRetry(ctx context.Context, r site24x7Reader, monitorID string, start, end time.Time, out *s247Read) error {
	var err error
	for attempt := 0; attempt < 2; attempt++ {
		callCtx, cancel := context.WithTimeout(ctx, s247CallTimeout)
		// DataEnd is how far the read reaches: the last sample, or the newest alarm's
		// start. A read made before the outage's own sample or alarm arrived does not
		// cover that outage, so it is never reused for it.
		out.DataEnd = time.Time{}
		if a.kind == s247KindAlarms {
			out.Alarms, err = r.Alarms(callCtx, monitorID)
			if err == nil && len(out.Alarms) > 0 {
				out.DataEnd = out.Alarms[0].Start
			}
		} else {
			out.Series, err = r.Performance(callCtx, monitorID, start, end)
			for _, s := range out.Series {
				if n := len(s.Points); n > 0 && s.Points[n-1].At.After(out.DataEnd) {
					out.DataEnd = s.Points[n-1].At
				}
			}
		}
		cancel()
		if err == nil || !errors.Is(err, site24x7client.ErrUnreachable) || ctx.Err() != nil {
			return err
		}
		s247Sleep(ctx, s247RetryAfter)
	}
	return err
}

func (a *site24x7Action) card(r s247Read, monitor, monitorID string) playbooks.PlaybookActionResponse {
	if a.kind == s247KindAlarms {
		return newS247AlarmsCard(r, monitor)
	}
	return newS247PerfCard(r, monitor, monitorID)
}

func newS247PerfCard(r s247Read, monitor, monitorID string) playbooks.PlaybookActionResponse {
	var output OutputMetricQuery
	var insights []playbooks.PlaybookActionResponseInsight
	for _, s := range r.Series {
		res := Result{Metric: map[string]string{
			"__name__":        s.Chart,
			"monitor":         monitor,
			"s247_monitor_id": monitorID,
			"unit":            s.Unit,
		}}
		total, max := 0.0, math.Inf(-1)
		for _, p := range s.Points {
			res.Timestamps = append(res.Timestamps, p.At.Unix())
			res.Values = append(res.Values, p.Value)
			total += p.Value
			max = math.Max(max, p.Value)
		}
		output.Results = append(output.Results, QueryResult{
			QueryKey: s.Chart,
			Query:    "site24x7 performance " + monitorID,
			Payload:  []Result{res},
		})
		last := s.Points[len(s.Points)-1]
		insights = append(insights, playbooks.PlaybookActionResponseInsight{Severity: "Info", Message: fmt.Sprintf(
			"Site24x7 %s on %s, %s: last %s, avg %s, max %s",
			strings.ToLower(s.Title), monitor, common.PresentationRange(s.Points[0].At, last.At),
			s247Value(last.Value, s.Unit), s247Value(total/float64(len(s.Points)), s.Unit), s247Value(max, s.Unit))})
	}
	title := fmt.Sprintf("%s (up to %s)", s247PerfTitle, common.PresentationTime(r.DataEnd))
	metadata := map[string]any{
		"query-result-version": "1.0",
		"query": map[string]any{
			"provider":        "site24x7",
			"s247_monitor_id": monitorID,
			"start":           r.Start.UTC().Format(time.RFC3339),
			"end":             r.DataEnd.UTC().Format(time.RFC3339),
		},
	}
	return playbooks.NewPlaybookActionResponseJson(map[string]any{"data": output}, map[string]any{
		"title":              title,
		"action_name":        s247PerfActionName,
		"actual_action_name": "metrics",
	}, insights, metadata)
}

func s247Value(v float64, unit string) string {
	if unit == "%" {
		return fmt.Sprintf("%.1f%%", v)
	}
	s := strings.TrimRight(strings.TrimRight(fmt.Sprintf("%.2f", v), "0"), ".")
	if unit == "" {
		return s
	}
	return s + " " + unit
}

func newS247AlarmsCard(r s247Read, monitor string) playbooks.PlaybookActionResponse {
	asOf := common.PresentationTime(r.FetchedAt)
	if len(r.Alarms) == 0 {
		return newS247Markdown(s247AlarmsActionName, s247AlarmsTitle,
			fmt.Sprintf("Site24x7 recorded no alarms for %s in the 24 hours before %s.", monitor, asOf))
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Alarms Site24x7 recorded for %s in the 24 hours before %s (newest first):\n\n", monitor, asOf)
	b.WriteString("| Start | End | Kind | Reason |\n|---|---|---|---|\n")
	for i, al := range r.Alarms {
		if i == s247MaxAlarmRows {
			fmt.Fprintf(&b, "\n%d older alarms not shown.\n", len(r.Alarms)-s247MaxAlarmRows)
			break
		}
		end := "ongoing"
		if !al.End.IsZero() {
			end = common.PresentationTime(al.End)
		}
		fmt.Fprintf(&b, "| %s | %s | %s | %s |\n", common.PresentationTime(al.Start), end, al.Kind, s247Cell(al.Reason))
	}
	latest := r.Alarms[0]
	summary := fmt.Sprintf("Site24x7: %d alarms for %s in the 24 hours before %s; the most recent: %s from %s",
		len(r.Alarms), monitor, asOf, latest.Kind, common.PresentationTime(latest.Start))
	if latest.Reason != "" {
		summary += " (" + s247Cell(latest.Reason) + ")"
	}
	card := newS247Markdown(s247AlarmsActionName, s247AlarmsTitle, b.String())
	card.Insight = []playbooks.PlaybookActionResponseInsight{{Message: summary, Severity: "Info"}}
	return card
}

// s247Cell cleans a host-supplied reason for one table cell and one prompt line.
func s247Cell(s string) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, s)
	s = strings.ReplaceAll(strings.TrimSpace(s), "|", "/")
	if r := []rune(s); len(r) > s247MaxReasonLen {
		s = string(r[:s247MaxReasonLen]) + "…"
	}
	if s == "" {
		return "-"
	}
	return s
}

// s247Markdown is a markdown card: a notice, or the alarms table.
type s247Markdown struct {
	Data           string                                    `json:"data"`
	Title          string                                    `json:"title"`
	AdditionalInfo map[string]any                            `json:"additional_info"`
	Insight        []playbooks.PlaybookActionResponseInsight `json:"insight"`
}

func (c s247Markdown) GetFormatName() string             { return "markdown" }
func (c s247Markdown) GetData() any                      { return c.Data }
func (c s247Markdown) GetAdditionalInfo() map[string]any { return c.AdditionalInfo }
func (c s247Markdown) GetInsights() []playbooks.PlaybookActionResponseInsight {
	return c.Insight
}

func newS247Markdown(action, title, text string) s247Markdown {
	return s247Markdown{
		Data:  text,
		Title: title,
		AdditionalInfo: map[string]any{
			"title":              title,
			"action_name":        action,
			"actual_action_name": "text_enricher",
		},
		Insight: []playbooks.PlaybookActionResponseInsight{{Message: text, Severity: "Info"}},
	}
}

func (a *site24x7Action) notice(text string) playbooks.PlaybookActionResponse {
	return newS247Markdown(a.name(), a.title(), text)
}
