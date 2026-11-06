package observability

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"

	"nudgebee/services/eventrule/playbooks"
	"nudgebee/services/integrations"
	"nudgebee/services/integrations/sl1client"
	"nudgebee/services/security"
)

// sl1_device_metrics attaches the alerting device's recent ScienceLogic SL1
// metrics to an SL1 alert, so the investigation has the device's numbers.
//
// It reads only the device the alert names: the alert is already in the account
// (routed there by the webhook's account mapping), so that is the account's
// permission to see this device, and no organization list is consulted. The SL1
// integration is read tenant-wide (one SL1 serves many customer accounts).
func init() {
	playbooks.RegisterAction(sl1DeviceMetricsActionName, &sl1DeviceMetricsAction{})
}

const (
	sl1DeviceMetricsActionName = "sl1_device_metrics"
	sl1DeviceMetricsTitle      = "SL1 device metrics"
	sl1WebhookSource           = "sciencelogic_webhook"

	sl1LeadIn        = 60 * time.Minute
	sl1MaxWindow     = 6 * time.Hour
	sl1ActionTimeout = 20 * time.Second
	sl1MinBudget     = 8 * time.Second
	sl1Cooldown      = 2 * time.Minute
	sl1Breaker       = 5 * time.Minute
	sl1ConfigTTL     = 60 * time.Second
	sl1MaxInsights   = 4
)

type sl1DeviceMetricsAction struct{}

// Seams for tests.
var (
	sl1Now       = time.Now
	sl1GetConfig = func(sc *security.RequestContext) (sl1client.Config, error) {
		return integrations.GetSL1ConfigForTenant(sc)
	}
	sl1NewSource = func(cfg sl1client.Config) sl1Source { return cfg }
)

type sl1ConfigEntry struct {
	cfg sl1client.Config
	err error
	at  time.Time
}

type sl1CardEntry struct {
	card playbooks.PlaybookActionResponse
	at   time.Time
}

// sl1State holds the per-process caches: config per tenant, the last card per
// device, and a breaker per integration.
type sl1State struct {
	mu      sync.Mutex
	configs map[string]sl1ConfigEntry
	cards   map[string]sl1CardEntry
	broken  map[string]time.Time
}

var sl1Shared = &sl1State{configs: map[string]sl1ConfigEntry{}, cards: map[string]sl1CardEntry{}, broken: map[string]time.Time{}}

// config builds the request context only on a cache miss: it costs a lookup.
func (s *sl1State) config(ctx playbooks.PlaybookActionContext, now time.Time) (sl1client.Config, error) {
	tenantID := ctx.GetTenantId()
	s.mu.Lock()
	if e, ok := s.configs[tenantID]; ok && now.Sub(e.at) < sl1ConfigTTL {
		s.mu.Unlock()
		return e.cfg, e.err
	}
	s.mu.Unlock()
	cfg, err := sl1GetConfig(sl1Requests(ctx))
	s.mu.Lock()
	s.configs[tenantID] = sl1ConfigEntry{cfg: cfg, err: err, at: now}
	s.mu.Unlock()
	return cfg, err
}

func (s *sl1State) isBroken(key string, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	until, ok := s.broken[key]
	return ok && now.Before(until)
}

func (s *sl1State) trip(key string, now time.Time) {
	s.mu.Lock()
	s.broken[key] = now.Add(sl1Breaker)
	s.mu.Unlock()
}

func (s *sl1State) recent(key string, now time.Time) (playbooks.PlaybookActionResponse, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.cards[key]
	if !ok || now.Sub(e.at) >= sl1Cooldown {
		return nil, false
	}
	return e.card, true
}

func (s *sl1State) remember(key string, card playbooks.PlaybookActionResponse, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cards[key] = sl1CardEntry{card: card, at: now}
	for k, e := range s.cards {
		if now.Sub(e.at) >= sl1Cooldown {
			delete(s.cards, k)
		}
	}
}

// sl1DeviceID is the SL1 device an alert is about. PR 1's webhook sets
// sl1_device_id only for device entities (entity type 1); an alert on a device's
// sub-entity (an interface, a component) still carries its device there.
func sl1DeviceID(labels map[string]string) string {
	id := strings.TrimSpace(labels["sl1_device_id"])
	for _, r := range id {
		if r < '0' || r > '9' {
			return ""
		}
	}
	return id
}

var sl1Requests = func(ctx playbooks.PlaybookActionContext) *security.RequestContext {
	return security.NewRequestContextForTenantAdmin(ctx.GetTenantId(), ctx.GetLogger(), nil, nil)
}

// CanAutoExecute checks the cheapest conditions first; a tenant without an SL1
// integration stops at the config lookup and gets no card at all.
func (a *sl1DeviceMetricsAction) CanAutoExecute(ctx playbooks.PlaybookActionContext) bool {
	ev := ctx.GetEvent()
	if ev.Source != sl1WebhookSource {
		return false
	}
	if s := strings.ToUpper(ev.Status); s == "RESOLVED" || s == "CLOSED" {
		return false
	}
	if ev.ExistingEvidenceActions[sl1DeviceMetricsActionName] {
		return false
	}
	if sl1DeviceID(ev.Labels) == "" || ctx.GetTenantId() == "" {
		return false
	}
	now := sl1Now()
	if !ev.Deadline.IsZero() && ev.Deadline.Sub(now) < sl1MinBudget {
		return false
	}
	cfg, err := sl1Shared.config(ctx, now)
	if err != nil {
		if !errors.Is(err, integrations.ErrNoSL1Integration) {
			ctx.GetLogger().Warn("sl1_device_metrics: SL1 integration not usable", "error", err)
		}
		return false
	}
	return !sl1Shared.isBroken(cfg.Key, now)
}

func (a *sl1DeviceMetricsAction) AutoExecute(ctx playbooks.PlaybookActionContext) (playbooks.PlaybookActionResponse, error) {
	return a.Execute(ctx, map[string]any{})
}

// Execute reads the device from the event, or from an `sl1_device_id` param when
// run by hand. Every outcome that says something about the device is a card;
// only a missing device id is an error.
func (a *sl1DeviceMetricsAction) Execute(ctx playbooks.PlaybookActionContext, rawParams map[string]any) (playbooks.PlaybookActionResponse, error) {
	ev := ctx.GetEvent()
	deviceID := sl1DeviceID(ev.Labels)
	if p, ok := rawParams["sl1_device_id"].(string); ok && deviceID == "" {
		deviceID = sl1DeviceID(map[string]string{"sl1_device_id": p})
	}
	if deviceID == "" {
		return nil, errors.New("sl1_device_metrics: no numeric sl1_device_id on the event")
	}
	device := ev.SubjectName
	if device == "" {
		device = "device " + deviceID
	}

	now := sl1Now()
	cfg, err := sl1Shared.config(ctx, now)
	if err != nil {
		return newSL1NoticeCard(fmt.Sprintf("SL1 metrics not collected for %s: %s.", device, err.Error())), nil
	}
	cacheKey := cfg.Key + "|" + deviceID
	if card, ok := sl1Shared.recent(cacheKey, now); ok {
		return card, nil
	}

	end := now
	begin := end.Add(-sl1LeadIn)
	if start := ev.AlertStart(); start != nil && !start.IsZero() {
		begin = start.Add(-sl1LeadIn)
	}
	if end.Sub(begin) > sl1MaxWindow {
		begin = end.Add(-sl1MaxWindow)
	}

	timeout := sl1ActionTimeout
	if !ev.Deadline.IsZero() {
		if left := ev.Deadline.Sub(now) - 2*time.Second; left < timeout {
			timeout = left
		}
	}
	if timeout <= 0 {
		return newSL1NoticeCard(fmt.Sprintf("SL1 metrics not collected for %s: the enrichment time budget ran out.", device)), nil
	}
	runCtx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	output, stats, err := fetchSL1DeviceMetrics(runCtx, sl1NewSource(cfg), deviceID, device, begin, end)
	if err != nil {
		if sl1BreakerWorthy(err) {
			sl1Shared.trip(cfg.Key, now)
		}
		ctx.GetLogger().Warn("sl1_device_metrics: fetch failed", "device_id", deviceID, "error", err)
		card := newSL1NoticeCard(fmt.Sprintf("SL1 metrics not collected for %s: %s", device, err.Error()))
		sl1Shared.remember(cacheKey, card, now)
		return card, nil
	}

	var card playbooks.PlaybookActionResponse
	if firstSeriesWithData(output) == nil {
		card = newSL1NoticeCard(fmt.Sprintf("SL1 has no supported metric with data for %s between %s and %s UTC.",
			device, begin.UTC().Format("15:04"), end.UTC().Format("15:04")))
	} else {
		card = newSL1MetricsCard(output, stats, device, deviceID, begin, end)
	}
	sl1Shared.remember(cacheKey, card, now)
	return card, nil
}

// sl1BreakerWorthy is a failure that would repeat for every device: credentials,
// reachability, timeouts. A device SL1 does not know (404) is not.
func sl1BreakerWorthy(err error) bool {
	var httpErr *sl1client.HTTPError
	if errors.As(err, &httpErr) {
		return httpErr.Status == 401 || httpErr.Status == 403 || httpErr.Status >= 500
	}
	var netErr net.Error
	if errors.As(err, &netErr) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	return strings.Contains(err.Error(), "cannot reach")
}

func newSL1MetricsCard(output OutputMetricQuery, stats []sl1Stat, device, deviceID string, begin, end time.Time) playbooks.PlaybookActionResponse {
	insights := make([]playbooks.PlaybookActionResponseInsight, 0, sl1MaxInsights)
	for _, s := range sl1InsightOrder(stats) {
		if len(insights) == sl1MaxInsights {
			break
		}
		insights = append(insights, playbooks.PlaybookActionResponseInsight{Message: sl1InsightLine(s, device), Severity: "Info"})
	}
	metadata := map[string]any{
		"query-result-version": "1.0",
		"query": map[string]any{
			"provider":      "sciencelogic",
			"sl1_device_id": deviceID,
			"start":         begin.UTC().Format(time.RFC3339),
			"end":           end.UTC().Format(time.RFC3339),
		},
	}
	return playbooks.NewPlaybookActionResponseJson(map[string]any{"data": output}, map[string]any{
		"title":              sl1DeviceMetricsTitle,
		"action_name":        sl1DeviceMetricsActionName,
		"actual_action_name": "metrics",
	}, insights, metadata)
}

// sl1NoticeCard says why there are no numbers, so a missing card never has to be
// read as "nothing was wrong".
type sl1NoticeCard struct {
	Data           string                                    `json:"data"`
	Title          string                                    `json:"title"`
	AdditionalInfo map[string]any                            `json:"additional_info"`
	Insight        []playbooks.PlaybookActionResponseInsight `json:"insight"`
}

func (c sl1NoticeCard) GetFormatName() string             { return "markdown" }
func (c sl1NoticeCard) GetData() any                      { return c.Data }
func (c sl1NoticeCard) GetAdditionalInfo() map[string]any { return c.AdditionalInfo }
func (c sl1NoticeCard) GetInsights() []playbooks.PlaybookActionResponseInsight {
	return c.Insight
}

func newSL1NoticeCard(text string) sl1NoticeCard {
	return sl1NoticeCard{
		Data:  text,
		Title: sl1DeviceMetricsTitle,
		AdditionalInfo: map[string]any{
			"title":              sl1DeviceMetricsTitle,
			"action_name":        sl1DeviceMetricsActionName,
			"actual_action_name": "text_enricher",
		},
		Insight: []playbooks.PlaybookActionResponseInsight{{Message: text, Severity: "Info"}},
	}
}
