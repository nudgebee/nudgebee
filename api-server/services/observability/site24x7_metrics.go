package observability

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"

	"nudgebee/services/integrations/site24x7client"
	"nudgebee/services/security"
)

// Site24x7MetricSource reads a server monitor's named series (spec PR 3). Nubi
// queries it today; Query Metrics and the Builder follow for Kubernetes screens.
//
// A query is one selector on one monitor, named by Site24x7's own attribute name:
//
//	CPUUSEDPERCENT{monitor="PRD-WEB-PORTAL01"}
//	MEMUSEDPERCENT{ip="10.0.0.4"}
//
// monitor (display name), monitor_id, ip and host each identify a monitor, and
// all of those given must name the same one. Only = is accepted. Values come from
// the report's table_data, never from an unnamed chart column.
type Site24x7MetricSource struct{}

const (
	s247MaxQueryKeys   = 4
	s247LabelMonitor   = "monitor"
	s247LabelMonitorID = "monitor_id"
	s247LabelIP        = "ip"
	s247LabelHost      = "host"
	s247MaxLabelValues = 500
)

var s247Labels = []string{s247LabelMonitor, s247LabelMonitorID, s247LabelIP, s247LabelHost}

var errS247NotSelector = errors.New(`Site24x7 answers one selector on one monitor, e.g. CPUUSEDPERCENT{monitor="web-01"} (or with monitor_id, ip or host); PromQL functions and aggregations are not supported`)

// s247Selector is a parsed query.
type s247Selector struct {
	Metric string
	Labels map[string]string
}

func (s s247Selector) String() string {
	keys := make([]string, 0, len(s.Labels))
	for k := range s.Labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s=%q", k, s.Labels[k]))
	}
	return s.Metric + "{" + strings.Join(parts, ", ") + "}"
}

func s247MetricNames() string {
	names := make([]string, len(site24x7client.Attributes))
	for i, a := range site24x7client.Attributes {
		names[i] = a.Name
	}
	return strings.Join(names, ", ")
}

func s247KnownLabel(name string) bool {
	for _, l := range s247Labels {
		if l == name {
			return true
		}
	}
	return false
}

// parseS247Selector reads a query. The attribute names are valid PromQL
// identifiers, so the PromQL selector parser reads them, and anything that is not
// a plain selector (sum(, rate() fails in the parser.
func parseS247Selector(q string) (s247Selector, error) {
	q = strings.TrimSpace(q)
	if q == "" {
		return s247Selector{}, errS247NotSelector
	}
	matchers, err := promQLParser.ParseMetricSelector(q)
	if err != nil {
		return s247Selector{}, errS247NotSelector
	}
	sel := s247Selector{Labels: map[string]string{}}
	for _, m := range matchers {
		if m.Type != labels.MatchEqual {
			return s247Selector{}, fmt.Errorf("Site24x7 filters on exact matches only (=); %s%s%q is not supported", m.Name, m.Type, m.Value)
		}
		if m.Name == model.MetricNameLabel {
			sel.Metric = m.Value
			continue
		}
		if !s247KnownLabel(m.Name) {
			return s247Selector{}, fmt.Errorf("Site24x7 has labels %s; %q is not one", strings.Join(s247Labels, ", "), m.Name)
		}
		if strings.TrimSpace(m.Value) == "" {
			continue
		}
		sel.Labels[m.Name] = strings.TrimSpace(m.Value)
	}
	if _, ok := site24x7client.AttributeFor(sel.Metric); !ok {
		return s247Selector{}, fmt.Errorf("Site24x7 has no metric %q; its server metrics are %s", sel.Metric, s247MetricNames())
	}
	return sel, nil
}

// withMatchers adds the Builder's chips and internal callers' labels. Exact
// matches only; a filter that cannot be applied is refused, never ignored.
func (s s247Selector) withMatchers(matchers []LabelMatcher, eq map[string]string) (s247Selector, error) {
	out := s247Selector{Metric: s.Metric, Labels: map[string]string{}}
	for k, v := range s.Labels {
		out.Labels[k] = v
	}
	add := func(label, value string) error {
		label, value = strings.TrimSpace(label), strings.TrimSpace(value)
		if label == "" || value == "" {
			return nil
		}
		if !s247KnownLabel(label) {
			return fmt.Errorf("Site24x7 has labels %s; %q is not one", strings.Join(s247Labels, ", "), label)
		}
		if prev, ok := out.Labels[label]; ok && prev != value {
			return fmt.Errorf("%s is given twice (%q and %q)", label, prev, value)
		}
		out.Labels[label] = value
		return nil
	}
	for _, m := range matchers {
		switch m.Operator {
		case "_eq", "=", "":
		default:
			return s247Selector{}, fmt.Errorf("Site24x7 filters on exact matches only (=); %s %s is not supported", m.Label, m.Operator)
		}
		if err := add(m.Label, m.Value); err != nil {
			return s247Selector{}, err
		}
	}
	for k, v := range eq {
		if err := add(k, v); err != nil {
			return s247Selector{}, err
		}
	}
	return out, nil
}

// s247Resolve finds the one monitor a selector names.
func s247Resolve(monitors []site24x7client.Monitor, sel s247Selector) (site24x7client.Monitor, error) {
	var found []site24x7client.Monitor
	pick := func(m site24x7client.Monitor) { found = append(found, m) }

	if id := sel.Labels[s247LabelMonitorID]; id != "" {
		var hit *site24x7client.Monitor
		for i := range monitors {
			if monitors[i].ID == id {
				hit = &monitors[i]
				break
			}
		}
		if hit == nil {
			return site24x7client.Monitor{}, fmt.Errorf("no Site24x7 monitor has id %s", id)
		}
		pick(*hit)
	}
	if name := sel.Labels[s247LabelMonitor]; name != "" {
		var hits []site24x7client.Monitor
		for _, m := range monitors {
			if strings.EqualFold(m.Name, name) {
				hits = append(hits, m)
			}
		}
		switch len(hits) {
		case 0:
			return site24x7client.Monitor{}, fmt.Errorf("no Site24x7 monitor is named %q", name)
		case 1:
			pick(hits[0])
		default:
			ids := make([]string, len(hits))
			for i, h := range hits {
				ids[i] = h.ID
			}
			return site24x7client.Monitor{}, fmt.Errorf("%d Site24x7 monitors are named %q (monitor ids %s); name one with monitor_id", len(hits), name, strings.Join(ids, ", "))
		}
	}
	// ip and host are separate picks, so a selector naming two machines is refused
	// rather than answered for whichever matched first.
	if ip := sel.Labels[s247LabelIP]; ip != "" {
		m := s247MatchMonitor(monitors, s247Identity{IP: ip})
		if !m.Found {
			return site24x7client.Monitor{}, errors.New(m.Reason)
		}
		pick(m.Monitor)
	}
	if host := sel.Labels[s247LabelHost]; host != "" {
		// host is the monitor's hostname, as the label's values list it.
		var hits []site24x7client.Monitor
		for _, m := range monitors {
			if m.Type == site24x7client.MonitorTypeServer && s247SameHost(m.Hostname, host) {
				hits = append(hits, m)
			}
		}
		switch len(hits) {
		case 0:
			return site24x7client.Monitor{}, fmt.Errorf("no Site24x7 server monitor has hostname %q", host)
		case 1:
			pick(hits[0])
		default:
			ids := make([]string, len(hits))
			for i, h := range hits {
				ids[i] = h.ID
			}
			return site24x7client.Monitor{}, fmt.Errorf("%d Site24x7 server monitors have hostname %q (monitor ids %s); name one with monitor_id", len(hits), host, strings.Join(ids, ", "))
		}
	}
	if len(found) == 0 {
		return site24x7client.Monitor{}, fmt.Errorf(`name the monitor: %s{monitor="web-01"}, or with monitor_id, ip or host`, sel.Metric)
	}
	for _, m := range found[1:] {
		if m.ID != found[0].ID {
			return site24x7client.Monitor{}, fmt.Errorf("the labels name different Site24x7 monitors (%s and %s)", found[0].ID, m.ID)
		}
	}
	if found[0].Type != site24x7client.MonitorTypeServer {
		return site24x7client.Monitor{}, fmt.Errorf("%s is a %s monitor; Site24x7 names its series for server monitors only", found[0].Name, found[0].Type)
	}
	return found[0], nil
}

// query answers one selector.
func (s *s247Session) query(ctx context.Context, q string, matchers []LabelMatcher, eq map[string]string, begin, end time.Time, instant bool) ([]Result, string, error) {
	sel, err := parseS247Selector(q)
	if err != nil {
		return nil, "", err
	}
	if sel, err = sel.withMatchers(matchers, eq); err != nil {
		return nil, "", err
	}
	monitors, err := s.monitors(ctx)
	if err != nil {
		return nil, "", err
	}
	monitor, err := s247Resolve(monitors, sel)
	if err != nil {
		return nil, "", err
	}
	attr, _ := site24x7client.AttributeFor(sel.Metric)
	if instant {
		begin = end.Add(-s247InstantWindow)
	}
	begin, unit, note := s247Unit(begin, end)
	points, err := s.series(ctx, monitor.ID, attr, begin, end, unit)
	if err != nil {
		return nil, "", err
	}
	if len(points) == 0 {
		return []Result{}, fmt.Sprintf("Site24x7 has no %s samples for %s in this window", attr.Name, monitor.Name), nil
	}
	series := s247Result(map[string]string{
		model.MetricNameLabel: attr.Name,
		s247LabelMonitor:      monitor.Name,
		s247LabelMonitorID:    monitor.ID,
		s247LabelHost:         monitor.Hostname,
		s247LabelIP:           monitor.IP,
		"server_type":         monitor.ServerType,
		"unit":                attr.Unit,
	}, points)
	if instant {
		lastSampleOnly(&series)
	}
	if unit == site24x7client.UnitHourly {
		note = strings.TrimPrefix(note+"; hourly averages, because the window is longer than 24 h", "; ")
	}
	return []Result{series}, note, nil
}

// FetchMetricsQuery answers each selector. One selector's failure is its own
// result's error; only a connection failure fails the request.
func (s *Site24x7MetricSource) FetchMetricsQuery(ctx *security.RequestContext, req FetchMetricsRequest) (OutputMetricQuery, error) {
	if len(req.Queries) > s247MaxQueryKeys {
		return OutputMetricQuery{}, fmt.Errorf("Site24x7 answers at most %d selectors per request; got %d", s247MaxQueryKeys, len(req.Queries))
	}
	session, err := openS247Session(ctx, req.AccountId)
	if err != nil {
		return OutputMetricQuery{}, err
	}
	begin, end := orionWindow(req.StartTime, req.EndTime)
	results := make([]QueryResult, 0, len(req.Queries))
	for _, key := range sortedKeys(req.Queries) {
		result := QueryResult{QueryKey: key, Query: req.Queries[key], Payload: []Result{}}
		payload, note, qErr := session.query(ctx.GetContext(), req.Queries[key], req.LabelMatchers, req.Labels, begin, end, req.Instant)
		if qErr != nil {
			msg := qErr.Error()
			result.Error = &msg
		} else {
			result.Payload, result.Note = payload, note
		}
		results = append(results, result)
	}
	return OutputMetricQuery{Results: results}, nil
}

// GetQuery returns the selector with the Builder's chips folded in.
func (s *Site24x7MetricSource) GetQuery(_ *security.RequestContext, req FetchMetricsRequest) (string, error) {
	keys := sortedKeys(req.Queries)
	if len(keys) == 0 {
		return "", nil
	}
	sel, err := parseS247Selector(req.Queries[keys[0]])
	if err != nil {
		return "", err
	}
	if sel, err = sel.withMatchers(req.LabelMatchers, req.Labels); err != nil {
		return "", err
	}
	return sel.String(), nil
}

// WrapAggregate refuses: a selector names one monitor's series, and Site24x7 cannot
// aggregate across monitors in a query.
func (s *Site24x7MetricSource) WrapAggregate(expr string, aggregateOperator string) (string, error) {
	if aggregateOperator == "" {
		return expr, nil
	}
	return "", fmt.Errorf("aggregate_operator %q is not supported for Site24x7 metrics: a query reads one monitor's series", aggregateOperator)
}

// FetchMetricList returns Site24x7's own attribute names for server monitors.
func (s *Site24x7MetricSource) FetchMetricList(_ *security.RequestContext, _ FetchMetricsListRequest) ([]OutputMetrics, error) {
	out := make([]OutputMetrics, 0, len(site24x7client.Attributes))
	for _, a := range site24x7client.Attributes {
		out = append(out, OutputMetrics{Metric: a.Name, Attributes: map[string]any{"title": a.Title, "unit": a.Unit}})
	}
	return out, nil
}

// FetchMetricsLabels lists the labels that identify a monitor.
func (s *Site24x7MetricSource) FetchMetricsLabels(_ *security.RequestContext, _ FetchMetricLabelsRequest) ([]OutputMetricLabels, error) {
	out := make([]OutputMetricLabels, 0, len(s247Labels))
	for _, l := range s247Labels {
		out = append(out, OutputMetricLabels{Label: l})
	}
	return out, nil
}

// LabelValuesApplyLabelMatchers marks Site24x7MetricSource as applying
// request.label_matchers in FetchMetricLabelValues (ScopedMetricLabelValuesSource).
func (s *Site24x7MetricSource) LabelValuesApplyLabelMatchers() {}

// s247LabelMatchers reads request.label_matchers; exact matches only.
func s247LabelMatchers(req FetchMetricsLabelValueRequest) ([]LabelMatcher, error) {
	raw, _ := req.Request["label_matchers"].([]any)
	out := make([]LabelMatcher, 0, len(raw))
	for _, item := range raw {
		m, ok := item.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("label_matchers must be a list of {label, operator, value}")
		}
		label, _ := m["label"].(string)
		value, _ := m["value"].(string)
		operator, _ := m["operator"].(string)
		label, value, operator = strings.TrimSpace(label), strings.TrimSpace(value), strings.TrimSpace(operator)
		if label == "" || value == "" {
			continue
		}
		switch operator {
		case "_eq", "=", "":
		default:
			return nil, fmt.Errorf("Site24x7 filters on exact matches only (=); %s %s is not supported", label, operator)
		}
		if !s247KnownLabel(label) {
			return nil, fmt.Errorf("Site24x7 has labels %s; %q is not one", strings.Join(s247Labels, ", "), label)
		}
		out = append(out, LabelMatcher{Label: label, Operator: "_eq", Value: value})
	}
	return out, nil
}

// s247LabelValue is a monitor's value for one label.
func s247LabelValue(m site24x7client.Monitor, label string) string {
	switch label {
	case s247LabelMonitor:
		return m.Name
	case s247LabelMonitorID:
		return m.ID
	case s247LabelIP:
		return m.IP
	case s247LabelHost:
		return m.Hostname
	}
	return ""
}

func s247MatcherHolds(m site24x7client.Monitor, lm LabelMatcher) bool {
	switch lm.Label {
	case s247LabelMonitor:
		return strings.EqualFold(m.Name, lm.Value)
	case s247LabelHost:
		return s247SameHost(m.Hostname, lm.Value)
	default:
		return s247LabelValue(m, lm.Label) == lm.Value
	}
}

// FetchMetricLabelValues lists server monitors' values for one label, narrowed by
// the other labels' chips and by Nubi's filter (a case-insensitive substring), so
// a monitor past the value cap can still be found.
func (s *Site24x7MetricSource) FetchMetricLabelValues(ctx *security.RequestContext, req FetchMetricsLabelValueRequest) ([]OutputMetricsLabelValues, error) {
	if !s247KnownLabel(req.Label) {
		return nil, fmt.Errorf("Site24x7 has labels %s; %q is not one", strings.Join(s247Labels, ", "), req.Label)
	}
	matchers, err := s247LabelMatchers(req)
	if err != nil {
		return nil, err
	}
	matchers = withoutLabel(matchers, req.Label)
	session, err := openS247Session(ctx, req.AccountId)
	if err != nil {
		return nil, err
	}
	monitors, err := session.monitors(ctx.GetContext())
	if err != nil {
		return nil, err
	}
	filter := strings.ToLower(strings.TrimSpace(orionRequestString(req.Request, "filter")))
	seen := map[string]bool{}
	var values []string
	for _, m := range monitors {
		if m.Type != site24x7client.MonitorTypeServer {
			continue
		}
		ok := true
		for _, lm := range matchers {
			if !s247MatcherHolds(m, lm) {
				ok = false
				break
			}
		}
		v := s247LabelValue(m, req.Label)
		if !ok || v == "" || seen[v] || (filter != "" && !strings.Contains(strings.ToLower(v), filter)) {
			continue
		}
		seen[v] = true
		values = append(values, v)
	}
	sort.Strings(values)
	if len(values) > s247MaxLabelValues {
		values = values[:s247MaxLabelValues]
	}
	out := make([]OutputMetricsLabelValues, 0, len(values))
	for _, v := range values {
		out = append(out, OutputMetricsLabelValues{Value: v})
	}
	return out, nil
}

// GetSupportedOperators is exact match only: the Builder needs at least one
// operator to reach the value step (playbook; ScienceLogic #42963).
func (s *Site24x7MetricSource) GetSupportedOperators() []string {
	return []string{"_eq"}
}
