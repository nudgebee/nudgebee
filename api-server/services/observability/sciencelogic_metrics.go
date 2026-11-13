package observability

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"nudgebee/services/integrations"
	"nudgebee/services/integrations/sl1client"
	"nudgebee/services/security"
)

// SL1MetricSource reads ScienceLogic SL1 (Skylar One) device metrics for one
// account, within the SL1 organizations that account may see.
//
// Its query language is one selector, written like a PromQL series selector so
// the existing tools can carry it, with no functions:
//
//	sl1{device="web-01", app="Linux: CPU Performance", presentation="CPU Overall Usage %"}
//
// device is an exact SL1 device name; presentation is required; app narrows a
// presentation name that several Dynamic Applications share. Anything else,
// including ordinary PromQL from a dashboard, is refused by name rather than
// answered wrongly.
type SL1MetricSource struct{}

const (
	sl1MetricName        = "sl1"
	sl1MaxQueryKeys      = 4
	sl1MaxRawWindow      = 24 * time.Hour
	sl1DeviceCacheTTL    = 60 * time.Second
	sl1MaxSuggestions    = 5
	sl1LabelDevice       = "device"
	sl1LabelApp          = "app"
	sl1LabelPresentation = "presentation"
)

// ErrSL1NoContainerMetrics refuses jobs that need per-pod or per-container
// series. SL1 models a workload as one device with totals, so rightsizing and
// volume analysis would run and find nothing; they are refused with this reason.
var ErrSL1NoContainerMetrics = errors.New("ScienceLogic SL1 has no per-pod or per-container metrics, so rightsizing and volume analysis cannot run on an account whose metrics provider is SL1")

// RightsizingUnsupported returns ErrSL1NoContainerMetrics for SL1, nil otherwise.
func RightsizingUnsupported(provider string) error {
	if provider == "sciencelogic" {
		return ErrSL1NoContainerMetrics
	}
	return nil
}

var errSL1NotSelector = errors.New(`ScienceLogic SL1 answers only sl1{…} selectors, e.g. sl1{device="web-01", presentation="CPU Overall Usage %"}; PromQL is not supported`)

// sl1Selector is a parsed sl1{…} selector.
type sl1Selector struct {
	Device       string
	App          string
	Presentation string
}

func (s sl1Selector) String() string {
	parts := []string{fmt.Sprintf("%s=%q", sl1LabelDevice, s.Device)}
	if s.App != "" {
		parts = append(parts, fmt.Sprintf("%s=%q", sl1LabelApp, s.App))
	}
	if s.Presentation != "" {
		parts = append(parts, fmt.Sprintf("%s=%q", sl1LabelPresentation, s.Presentation))
	}
	return sl1MetricName + "{" + strings.Join(parts, ", ") + "}"
}

// parseSL1Selector reads sl1{label="value", …} with exact matchers only.
func parseSL1Selector(q string) (sl1Selector, error) {
	q = strings.TrimSpace(q)
	rest, ok := strings.CutPrefix(q, sl1MetricName)
	if !ok {
		return sl1Selector{}, errSL1NotSelector
	}
	rest = strings.TrimSpace(rest)
	if !strings.HasPrefix(rest, "{") || !strings.HasSuffix(rest, "}") {
		return sl1Selector{}, errSL1NotSelector
	}
	body := rest[1 : len(rest)-1]

	var sel sl1Selector
	seen := map[string]bool{}
	for i := 0; i < len(body); {
		for i < len(body) && (body[i] == ' ' || body[i] == ',' || body[i] == '\t' || body[i] == '\n') {
			i++
		}
		if i >= len(body) {
			break
		}
		start := i
		for i < len(body) && (body[i] == '_' || body[i] >= 'a' && body[i] <= 'z' || body[i] >= 'A' && body[i] <= 'Z' || body[i] >= '0' && body[i] <= '9') {
			i++
		}
		label := body[start:i]
		for i < len(body) && body[i] == ' ' {
			i++
		}
		if label == "" || i >= len(body) || body[i] != '=' {
			return sl1Selector{}, fmt.Errorf("sl1 selector: expected label=\"value\" near %q", sl1Excerpt(body[start:]))
		}
		i++
		if i < len(body) && (body[i] == '~' || body[i] == '=') {
			return sl1Selector{}, fmt.Errorf("sl1 selector: only exact matches (label=\"value\") are supported")
		}
		for i < len(body) && body[i] == ' ' {
			i++
		}
		if i >= len(body) || body[i] != '"' {
			return sl1Selector{}, fmt.Errorf("sl1 selector: the value of %s must be in double quotes", label)
		}
		i++
		var value strings.Builder
		closed := false
		for i < len(body) {
			c := body[i]
			if c == '\\' && i+1 < len(body) {
				value.WriteByte(body[i+1])
				i += 2
				continue
			}
			i++
			if c == '"' {
				closed = true
				break
			}
			value.WriteByte(c)
		}
		if !closed {
			return sl1Selector{}, fmt.Errorf("sl1 selector: unterminated value for %s", label)
		}
		if seen[label] {
			return sl1Selector{}, fmt.Errorf("sl1 selector: %s is given twice", label)
		}
		seen[label] = true
		v := strings.TrimSpace(value.String())
		switch label {
		case sl1LabelDevice:
			sel.Device = v
		case sl1LabelApp:
			sel.App = v
		case sl1LabelPresentation:
			sel.Presentation = v
		default:
			return sl1Selector{}, fmt.Errorf("sl1 selector: unknown label %q; use device, app and presentation", label)
		}
	}
	if sel.Device == "" {
		return sl1Selector{}, fmt.Errorf(`sl1 selector: device is required, e.g. sl1{device="web-01", presentation="CPU Overall Usage %%"}`)
	}
	return sel, nil
}

func sl1Excerpt(s string) string {
	if len(s) > 30 {
		return s[:30] + "…"
	}
	return s
}

// sl1ProviderSource is what the provider needs from SL1; sl1client.Config
// satisfies it.
type sl1ProviderSource interface {
	sl1Source
	ListDevices(ctx context.Context, f sl1client.DeviceFilter) (sl1client.DevicePage, error)
	ClusterDevices(ctx context.Context, clusterID string) (sl1client.Cluster, error)
}

// Seams for tests.
var (
	sl1AccountConfig = func(sc *security.RequestContext, accountID string) (sl1client.Config, integrations.SL1Scope, error) {
		return integrations.GetSL1ConfigForAccount(sc, accountID)
	}
	sl1NewProviderSource = func(cfg sl1client.Config) sl1ProviderSource { return cfg }
)

// sl1Session is one request's view of SL1: its config, what the account may see,
// and the breaker bookkeeping.
type sl1Session struct {
	cfg     sl1client.Config
	scope   integrations.SL1Scope
	src     sl1ProviderSource
	account string
	logger  interface {
		Warn(msg string, args ...any)
	}
}

func openSL1Session(ctx *security.RequestContext, accountID string) (*sl1Session, error) {
	cfg, scope, err := sl1AccountConfig(ctx, accountID)
	if err != nil {
		return nil, err
	}
	if sl1Breakers.isOpen(cfg.Key, accountID, sl1Now()) {
		return nil, sl1BreakerOpenError()
	}
	return &sl1Session{cfg: cfg, scope: scope, src: sl1NewProviderSource(cfg), account: accountID, logger: ctx.GetLogger()}, nil
}

// fail records a failed SL1 call for the breakers and returns it.
func (s *sl1Session) fail(err error) error {
	sl1Breakers.record(err, s.cfg.Key, s.account, sl1Now())
	return err
}

// listDevices reads one page of devices and keeps only those the account may
// see. SL1's organization filter narrows the request; it is not trusted as the
// check: every device's own organization is compared here, exactly.
//
// It also returns how many devices SL1 sent on the page and matched in all, for
// paging.
func (s *sl1Session) listDevices(ctx context.Context, f sl1client.DeviceFilter) ([]sl1client.Device, int, int, error) {
	callCtx, cancel := context.WithTimeout(ctx, sl1PerCallTimeout)
	defer cancel()
	page, err := s.src.ListDevices(callCtx, f)
	if err != nil {
		return nil, 0, 0, s.fail(err)
	}
	visible := page.Devices[:0:0]
	for _, d := range page.Devices {
		if !s.scope.Allows(d.OrgID) {
			if f.Org != "" {
				// SL1 returned a device outside the organization it was asked for.
				s.logger.Warn("observability: SL1 organization filter returned a device of another organization; refused",
					"integration_id", s.cfg.Key, "asked_org", f.Org, "device_id", d.ID, "device_org", d.OrgID)
			}
			continue
		}
		visible = append(visible, d)
	}
	return visible, len(page.Devices), page.TotalMatched, nil
}

// orgs is the list of organizations to ask SL1 about: none (every one) for the
// service provider's account.
func (s *sl1Session) orgs() []string {
	if s.scope.All {
		return []string{""}
	}
	return s.scope.OrgIDs
}

type sl1DeviceCacheEntry struct {
	devices []sl1client.Device
	at      time.Time
}

var (
	sl1DeviceCacheMu sync.Mutex
	sl1DeviceCache   = map[string]sl1DeviceCacheEntry{}
)

// devicesNamed finds the visible devices with exactly this name. A lookup per
// organization is cached for a minute, keyed by integration, organization and
// name: it is the same answer for every account, and only reaches an account
// after its own organization check.
func (s *sl1Session) devicesNamed(ctx context.Context, name string) ([]sl1client.Device, error) {
	var out []sl1client.Device
	now := sl1Now()
	for _, org := range s.orgs() {
		key := s.cfg.Key + "|" + org + "|" + name
		sl1DeviceCacheMu.Lock()
		e, ok := sl1DeviceCache[key]
		sl1DeviceCacheMu.Unlock()
		if !ok || now.Sub(e.at) >= sl1DeviceCacheTTL {
			devices, _, _, err := s.listDevices(ctx, sl1client.DeviceFilter{Org: org, Name: name, Limit: 20})
			if err != nil {
				return nil, err
			}
			e = sl1DeviceCacheEntry{devices: devices, at: now}
			sl1DeviceCacheMu.Lock()
			sl1DeviceCache[key] = e
			for k, old := range sl1DeviceCache {
				if now.Sub(old.at) >= sl1DeviceCacheTTL {
					delete(sl1DeviceCache, k)
				}
			}
			sl1DeviceCacheMu.Unlock()
		}
		for _, d := range e.devices {
			// Exact name, and the organization check again: a cached entry may have
			// been filled by another account's lookup of the same organization.
			if d.Name == name && s.scope.Allows(d.OrgID) {
				out = append(out, d)
			}
		}
	}
	return out, nil
}

// resolveDevice finds the one visible device with this name. A device the
// account may not see is reported exactly like one that does not exist, so a
// customer cannot learn what another customer's devices are called.
func (s *sl1Session) resolveDevice(ctx context.Context, name string) (sl1client.Device, error) {
	devices, err := s.devicesNamed(ctx, name)
	if err != nil {
		return sl1client.Device{}, err
	}
	switch len(devices) {
	case 1:
		return devices[0], nil
	case 0:
		msg := fmt.Sprintf("no SL1 device named %q in this account's SL1 organizations", name)
		if similar := s.similarDevices(ctx, name); len(similar) > 0 {
			msg += "; similar names: " + strings.Join(similar, ", ")
		}
		return sl1client.Device{}, errors.New(msg)
	default:
		ids := make([]string, 0, len(devices))
		for _, d := range devices {
			ids = append(ids, d.ID)
		}
		return sl1client.Device{}, fmt.Errorf("%d SL1 devices are named %q (ids %s); SL1 names are not unique across organizations, so this one cannot be told apart",
			len(devices), name, strings.Join(ids, ", "))
	}
}

// similarDevices offers a few visible names containing the asked name, so a
// near miss ("web-01" for "web-01.example.com") is one step from an answer.
func (s *sl1Session) similarDevices(ctx context.Context, name string) []string {
	seen := map[string]bool{}
	var out []string
	for _, org := range s.orgs() {
		devices, _, _, err := s.listDevices(ctx, sl1client.DeviceFilter{Org: org, NameContains: name, Limit: sl1MaxSuggestions})
		if err != nil {
			return out
		}
		for _, d := range devices {
			if !seen[d.Name] {
				seen[d.Name] = true
				out = append(out, d.Name)
			}
			if len(out) == sl1MaxSuggestions {
				return out
			}
		}
	}
	return out
}

// presentations reads the device's metrics that SL1 has data for and still
// collects.
func (s *sl1Session) presentations(ctx context.Context, deviceID string) ([]sl1client.Presentation, error) {
	callCtx, cancel := context.WithTimeout(ctx, sl1PerCallTimeout)
	defer cancel()
	index, err := s.src.PerformanceIndex(callCtx, deviceID)
	if err != nil {
		return nil, s.fail(err)
	}
	out := index[:0:0]
	for _, p := range index {
		if p.DataFound && p.CollectionEnabled {
			out = append(out, p)
		}
	}
	return out, nil
}

// pickPresentation matches a selector against what the device has. A miss names
// what is there, so the next query can be right.
func pickPresentation(sel sl1Selector, device sl1client.Device, index []sl1client.Presentation) (sl1client.Presentation, error) {
	if sel.Presentation == "" {
		return sl1client.Presentation{}, fmt.Errorf(`sl1 selector: presentation is required; list them with label "presentation" for device %q`, device.Name)
	}
	var matches []sl1client.Presentation
	for _, p := range index {
		if p.Name == sel.Presentation && (sel.App == "" || p.App == sel.App) {
			matches = append(matches, p)
		}
	}
	switch len(matches) {
	case 1:
		return matches[0], nil
	case 0:
		names := make([]string, 0, len(index))
		for _, p := range index {
			if sel.App == "" || p.App == sel.App {
				names = append(names, p.Name)
			}
		}
		sort.Strings(names)
		if len(names) > 20 {
			names = append(names[:20], "…")
		}
		where := ""
		if sel.App != "" {
			where = " in " + sel.App
		}
		return sl1client.Presentation{}, fmt.Errorf("device %q has no presentation %q%s with data; it has: %s",
			device.Name, sel.Presentation, where, strings.Join(names, "; "))
	default:
		apps := make([]string, 0, len(matches))
		for _, p := range matches {
			apps = append(apps, p.App)
		}
		return sl1client.Presentation{}, fmt.Errorf("presentation %q is in several apps on %q (%s); add app=\"…\"",
			sel.Presentation, device.Name, strings.Join(apps, "; "))
	}
}

// sl1MetricFor returns the catalog entry with its verified unit, or an entry that
// keeps SL1's number and says so. An uncatalogued metric with many indexes is
// reduced to avg and max rather than summed: a sum is only right for throughput.
func sl1MetricFor(p sl1client.Presentation) sl1Metric {
	for _, m := range sl1PresentationCatalog {
		if m.App == p.App && m.Pres == p.Name {
			return m
		}
	}
	return sl1Metric{App: p.App, Pres: p.Name, Unit: sl1UnitAsReported, Scale: 1, Percent: true}
}

// FetchMetricsQuery answers up to four selectors. A selector that fails carries
// its error on its own result; only an account SL1 is not available to fails the
// request.
func (s *SL1MetricSource) FetchMetricsQuery(ctx *security.RequestContext, req FetchMetricsRequest) (OutputMetricQuery, error) {
	if err := sl1RejectMatchers(req); err != nil {
		return OutputMetricQuery{}, err
	}
	if len(req.Queries) > sl1MaxQueryKeys {
		return OutputMetricQuery{}, fmt.Errorf("ScienceLogic SL1 answers at most %d selectors per request; got %d", sl1MaxQueryKeys, len(req.Queries))
	}
	session, err := openSL1Session(ctx, req.AccountId)
	if err != nil {
		return OutputMetricQuery{}, err
	}

	begin, end := orionWindow(req.StartTime, req.EndTime)
	clipped := false
	if end.Sub(begin) > sl1MaxRawWindow {
		begin, clipped = end.Add(-sl1MaxRawWindow), true
	}

	results := make([]QueryResult, 0, len(req.Queries))
	for _, key := range sortedKeys(req.Queries) {
		result := QueryResult{QueryKey: key, Query: req.Queries[key], Payload: []Result{}}
		payload, note, qErr := session.query(ctx.GetContext(), req.Queries[key], begin, end, req.Instant)
		if qErr != nil {
			msg := qErr.Error()
			result.Error = &msg
		} else {
			result.Payload = payload
			result.Note = note
			if clipped {
				result.Note += "; SL1 keeps about 24 h of raw samples, so the window was cut to the last 24 h"
			}
		}
		results = append(results, result)
	}
	return OutputMetricQuery{Results: results}, nil
}

func (s *sl1Session) query(ctx context.Context, q string, begin, end time.Time, instant bool) ([]Result, string, error) {
	sel, err := parseSL1Selector(q)
	if err != nil {
		return nil, "", err
	}
	device, err := s.resolveDevice(ctx, sel.Device)
	if err != nil {
		return nil, "", err
	}
	index, err := s.presentations(ctx, device.ID)
	if err != nil {
		return nil, "", err
	}
	p, err := pickPresentation(sel, device, index)
	if err != nil {
		return nil, "", err
	}
	callCtx, cancel := context.WithTimeout(ctx, sl1PerCallTimeout)
	defer cancel()
	series, err := s.src.PresentationData(callCtx, device.ID, p.ID, begin, end)
	if err != nil {
		return nil, "", s.fail(err)
	}
	m := sl1MetricFor(p)
	payload := reduceSL1Series(series, m, device.ID, device.Name)
	if instant {
		for i := range payload {
			n := len(payload[i].Values)
			if n > 0 {
				payload[i].Timestamps = payload[i].Timestamps[n-1:]
				payload[i].Values = payload[i].Values[n-1:]
			}
		}
	}
	note := fmt.Sprintf("unit: %s; %s / %s on device %s (id %s); SL1 polls about every 5 minutes", m.Unit, p.App, p.Name, device.Name, device.ID)
	if len(payload) == 0 {
		note = fmt.Sprintf("SL1 has no samples for %s / %s on device %s in this window", p.App, p.Name, device.Name)
	}
	return payload, note, nil
}

// GetQuery returns the selector, normalised, after checking it parses.
func (s *SL1MetricSource) GetQuery(_ *security.RequestContext, req FetchMetricsRequest) (string, error) {
	if err := sl1RejectMatchers(req); err != nil {
		return "", err
	}
	keys := sortedKeys(req.Queries)
	if len(keys) == 0 {
		return "", nil
	}
	sel, err := parseSL1Selector(req.Queries[keys[0]])
	if err != nil {
		return "", err
	}
	return sel.String(), nil
}

// WrapAggregate implements MetricAggregateWrapper: the selector has no functions,
// so an aggregate is refused rather than wrapped in PromQL SL1 cannot run.
func (s *SL1MetricSource) WrapAggregate(expr string, aggregateOperator string) (string, error) {
	if aggregateOperator == "" {
		return expr, nil
	}
	return "", fmt.Errorf("aggregate_operator %q is not supported for ScienceLogic SL1: its selectors have no functions; SL1 itself reduces a metric with many indexes to avg and max", aggregateOperator)
}

// FetchMetricList names the one metric this source has. The device's actual
// metrics are its presentations, listed per device through label values.
func (s *SL1MetricSource) FetchMetricList(_ *security.RequestContext, _ FetchMetricsListRequest) ([]OutputMetrics, error) {
	return []OutputMetrics{{Metric: sl1MetricName, Attributes: map[string]any{
		"description": `sl1{device="…", app="…", presentation="…"}; list devices, then a device's apps and presentations, with label values`,
	}}}, nil
}

// FetchMetricsLabels lists the selector's labels.
func (s *SL1MetricSource) FetchMetricsLabels(_ *security.RequestContext, _ FetchMetricLabelsRequest) ([]OutputMetricLabels, error) {
	return []OutputMetricLabels{{Label: sl1LabelDevice}, {Label: sl1LabelApp}, {Label: sl1LabelPresentation}}, nil
}

// FetchMetricLabelValues lists devices the account may see (filtered on the SL1
// side by request.filter, at most 500), or one device's apps or presentations
// (request.metric_name naming the device, as sl1{device="…"} or by name).
func (s *SL1MetricSource) FetchMetricLabelValues(ctx *security.RequestContext, req FetchMetricsLabelValueRequest) ([]OutputMetricsLabelValues, error) {
	session, err := openSL1Session(ctx, req.AccountId)
	if err != nil {
		return nil, err
	}
	switch req.Label {
	case sl1LabelDevice:
		return session.deviceValues(ctx.GetContext(), strings.TrimSpace(orionRequestString(req.Request, "filter")))
	case sl1LabelApp, sl1LabelPresentation:
		target := strings.TrimSpace(orionRequestString(req.Request, "metric_name"))
		if target == "" {
			target = strings.TrimSpace(orionRequestString(req.Request, "metric"))
		}
		sel := sl1Selector{Device: target}
		if parsed, perr := parseSL1Selector(target); perr == nil {
			sel = parsed
		} else if strings.HasPrefix(target, sl1MetricName+"{") {
			return nil, perr
		}
		if sel.Device == "" {
			return nil, fmt.Errorf(`name the device in metric, e.g. sl1{device="web-01"}, to list its %ss`, req.Label)
		}
		device, err := session.resolveDevice(ctx.GetContext(), sel.Device)
		if err != nil {
			return nil, err
		}
		index, err := session.presentations(ctx.GetContext(), device.ID)
		if err != nil {
			return nil, err
		}
		return sl1IndexValues(index, req.Label, sel.App), nil
	}
	return nil, fmt.Errorf("ScienceLogic SL1 has labels device, app and presentation; %q is not one", req.Label)
}

func (s *sl1Session) deviceValues(ctx context.Context, filter string) ([]OutputMetricsLabelValues, error) {
	var out []OutputMetricsLabelValues
	seen := map[string]bool{}
	more := false
	for _, org := range s.orgs() {
		for offset := 0; ; {
			if len(out) >= sl1client.MaxDeviceLimit {
				more = true
				break
			}
			devices, sent, total, err := s.listDevices(ctx, sl1client.DeviceFilter{Org: org, NameContains: filter,
				Limit: sl1client.MaxDeviceLimit - len(out), Offset: offset})
			if err != nil {
				return nil, err
			}
			for _, d := range devices {
				if !seen[d.Name] && len(out) < sl1client.MaxDeviceLimit {
					seen[d.Name] = true
					out = append(out, OutputMetricsLabelValues{Value: d.Name, Attributes: map[string]any{"sl1_device_id": d.ID, "ip": d.IP}})
				}
			}
			offset += sent
			if sent == 0 || offset >= total {
				break
			}
		}
		if more {
			break
		}
	}
	if more && len(out) > 0 {
		out[len(out)-1].Attributes["truncated"] = fmt.Sprintf("more than %d devices; narrow with filter", sl1client.MaxDeviceLimit)
	}
	return out, nil
}

func sl1IndexValues(index []sl1client.Presentation, label, app string) []OutputMetricsLabelValues {
	seen := map[string]bool{}
	var out []OutputMetricsLabelValues
	for _, p := range index {
		if label == sl1LabelApp {
			if !seen[p.App] {
				seen[p.App] = true
				out = append(out, OutputMetricsLabelValues{Value: p.App})
			}
			continue
		}
		if app != "" && p.App != app {
			continue
		}
		key := p.App + "\x00" + p.Name
		if !seen[key] {
			seen[key] = true
			out = append(out, OutputMetricsLabelValues{Value: p.Name, Attributes: map[string]any{"app": p.App, "unit": sl1MetricFor(p).Unit}})
		}
	}
	return out
}

// GetSupportedOperators is empty: label matchers are not applied by this source.
func (s *SL1MetricSource) GetSupportedOperators() []string {
	return []string{}
}

// sl1RejectMatchers fails a request carrying a filter this source cannot apply,
// rather than answering it unfiltered.
func sl1RejectMatchers(req FetchMetricsRequest) error {
	if len(req.LabelMatchers) == 0 && len(req.Labels) == 0 {
		return nil
	}
	return fmt.Errorf("label filters are not supported for ScienceLogic SL1; put device, app and presentation in the sl1{…} selector")
}
