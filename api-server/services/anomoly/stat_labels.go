package anomoly

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// Alerts show a couple of numbers ("current vs baseline"), but notifications
// never see event evidences: the post-process consumer nils Evidences before
// building the map it publishes, so anything an alert needs must ride on
// Labels, which survive that step. These keys are the contract with
// notifications-server (message_templates/slack/grouped_anomaly_notification.py).
const (
	LabelAnomalyCurrent  = "anomaly_current"
	LabelAnomalyBaseline = "anomaly_baseline"
	LabelAnomalyZScore   = "anomaly_zscore"
	LabelAnomalyChange   = "anomaly_change"

	// A spend anomaly's first-day facts (spend_anomaly_facts), for the Slack
	// anomaly digest. Written when the anomaly first fires; the event upsert
	// never changes labels, so they stay the first day's.
	LabelAnomalyID           = "anomaly_id"
	LabelAnomalyTop          = "anomaly_top"
	LabelAnomalyTopShare     = "anomaly_top_share"
	LabelAnomalyTopFirstSeen = "anomaly_top_first_seen"
	LabelAnomalyTopNew       = "anomaly_top_new"
	LabelAnomalyBillingGap   = "anomaly_billing_gap"
	// A change of ours on the top contributor, and the largest cluster change,
	// around the start: each a sentence and its date.
	LabelAnomalyOurChange         = "anomaly_our_change"
	LabelAnomalyOurChangeDate     = "anomaly_our_change_date"
	LabelAnomalyClusterChange     = "anomaly_cluster_change"
	LabelAnomalyClusterChangeDate = "anomaly_cluster_change_date"
)

// metricStatLabels renders the observed value and, when the reference data
// carries one, the baseline it deviated from.
func metricStatLabels(anomaly *Anomaly) map[string]string {
	if anomaly == nil {
		return nil
	}
	labels := map[string]string{
		LabelAnomalyCurrent: formatMetricValue(anomaly.AnomalyType, anomaly.CurrentValue),
	}
	if baseline, ok := metricBaseline(anomaly.OldValue); ok {
		labels[LabelAnomalyBaseline] = formatMetricValue(anomaly.AnomalyType, baseline)
	}
	return labels
}

// spendStatLabels renders the money figures behind a spend anomaly. The
// observed-vs-baseline sentence already reaches the channel through the event
// description, so this adds what that sentence drops.
func spendStatLabels(anomaly *Anomaly, money func(float64) string) map[string]string {
	if anomaly == nil || money == nil {
		return nil
	}
	labels := map[string]string{
		LabelAnomalyCurrent: money(anomaly.CurrentValue),
	}
	if zScore, ok := toFloat(anomaly.OldValue["z_score"]); ok {
		labels[LabelAnomalyZScore] = strconv.FormatFloat(zScore, 'f', 2, 64)
	}
	mean, hasMean := toFloat(anomaly.OldValue["mean"])
	if hasMean {
		labels[LabelAnomalyBaseline] = money(mean)
	}
	if pctChange, ok := toFloat(anomaly.OldValue["pct_change"]); ok && hasMean {
		change := anomaly.CurrentValue - mean
		sign := "+"
		if change < 0 {
			sign = "-"
			change = -change
			pctChange = math.Abs(pctChange)
		}
		labels[LabelAnomalyChange] = fmt.Sprintf("%s%s (%s%.1f%%)", sign, money(change), sign, pctChange)
	}
	return labels
}

// spendFactsLabels renders the first-day facts the digest shows: the anomaly
// (for Mark expected), where the rise is, whether that contributor is new, and
// any billing gap just before the jump.
func spendFactsLabels(anomalyID string, facts *spendFacts) map[string]string {
	labels := map[string]string{}
	if anomalyID != "" {
		labels[LabelAnomalyID] = anomalyID
	}
	if facts == nil {
		return labels
	}
	if len(facts.Contributors) > 0 {
		top := facts.Contributors[0]
		if top.Share != nil && *top.Share > 0 {
			labels[LabelAnomalyTop] = top.Name
			labels[LabelAnomalyTopShare] = shareLabel(*top.Share)
			if top.FirstSeen != "" {
				labels[LabelAnomalyTopFirstSeen] = top.FirstSeen
				if start, err := time.Parse("2006-01-02", facts.StartDate); err == nil && isNewAt(top.FirstSeen, start) {
					labels[LabelAnomalyTopNew] = "true"
				}
			}
		}
	}
	for _, c := range facts.Checks {
		if c.Check == "billing_gap" && len(c.Dates) > 0 {
			labels[LabelAnomalyBillingGap] = strings.Join(c.Dates, ",")
		}
	}
	if ctx := facts.Context; ctx != nil {
		// Our changes are sorted with the one on the top contributor first; one
		// elsewhere in the window is often a coincidence, so it stays off.
		if len(ctx.OurChanges) > 0 && ctx.OurChanges[0].OnTopContributor {
			labels[LabelAnomalyOurChange] = ourChangeText(ctx.OurChanges[0])
			labels[LabelAnomalyOurChangeDate] = ctx.OurChanges[0].Date
		}
		if len(ctx.ClusterChanges) > 0 {
			labels[LabelAnomalyClusterChange] = clusterChangeText(ctx.ClusterChanges[0])
			labels[LabelAnomalyClusterChangeDate] = ctx.ClusterChanges[0].Date
		}
	}
	return labels
}

// shareLabel is a share of the rise as people read it: "92%", ">99%" short of
// all of it, "<1%" for a sliver.
func shareLabel(share float64) string {
	if share > 0.99 && share < 1 {
		return ">99%"
	}
	pct := math.Round(share * 100)
	if pct == 0 {
		return "<1%"
	}
	return strconv.FormatFloat(pct, 'f', 0, 64) + "%"
}

// factsOf returns the spend_anomaly_facts an evidence list carries.
func factsOf(evidences []any) *spendFacts {
	for _, e := range evidences {
		if m, ok := e.(map[string]any); ok && m["type"] == "spend_anomaly_facts" {
			if f, ok := m["data"].(*spendFacts); ok {
				return f
			}
		}
	}
	return nil
}

// metricBaseline digs the comparison value out of the reference map. The two
// detectors shape it differently: the ML server nests it under insights, while
// the Prometheus path writes a historical_<N>_days_value key.
func metricBaseline(reference map[string]any) (float64, bool) {
	if reference == nil {
		return 0, false
	}

	for _, insight := range asMaps(reference["insights"]) {
		if value, ok := toFloat(insight["baseline_value"]); ok {
			return value, true
		}
	}

	for key, value := range reference {
		if strings.HasPrefix(key, "historical_") && strings.HasSuffix(key, "_days_value") {
			if parsed, ok := toFloat(value); ok {
				return parsed, true
			}
		}
	}

	return 0, false
}

// asMaps normalizes a slice of structs that may have been marshalled as
// []any or kept as []map[string]any.
func asMaps(value any) []map[string]any {
	switch typed := value.(type) {
	case []map[string]any:
		return typed
	case []any:
		maps := make([]map[string]any, 0, len(typed))
		for _, item := range typed {
			if m, ok := item.(map[string]any); ok {
				maps = append(maps, m)
			}
		}
		return maps
	}
	return nil
}

// toFloat accepts every shape a reference value arrives in: native numbers from
// the in-memory struct, json.Number from a decoder configured with UseNumber,
// and the strings some producers persist. json.Number is a named string type,
// so it needs its own case — the string case below does not match it.
func toFloat(value any) (float64, bool) {
	switch typed := value.(type) {
	case float64:
		return typed, true
	case float32:
		return float64(typed), true
	case int:
		return float64(typed), true
	case int32:
		return float64(typed), true
	case int64:
		return float64(typed), true
	case json.Number:
		parsed, err := typed.Float64()
		return parsed, err == nil
	case string:
		parsed, err := strconv.ParseFloat(strings.TrimSpace(typed), 64)
		return parsed, err == nil
	}
	return 0, false
}

func formatMetricValue(anomalyType AnomalyType, value float64) string {
	switch anomalyType {
	case MetricAnomolyTypeMemory:
		return formatBytes(value)
	case MetricAnomolyTypeCPU:
		return formatCores(value)
	default:
		// Units for the remaining metrics aren't consistent across detectors,
		// so show the bare number rather than assert a wrong one.
		return trimFloat(value)
	}
}

func formatBytes(value float64) string {
	const mib = 1024 * 1024
	switch {
	case math.Abs(value) >= 1024*mib:
		return trimFloat(value/(1024*mib)) + " Gi"
	case math.Abs(value) >= mib:
		return trimFloat(value/mib) + " Mi"
	default:
		return trimFloat(value) + " B"
	}
}

func formatCores(value float64) string {
	if math.Abs(value) < 1 {
		return fmt.Sprintf("%dm", int(math.Round(value*1000)))
	}
	trimmed := trimFloat(value)
	if trimmed == "1" {
		return "1 core"
	}
	return trimmed + " cores"
}

func trimFloat(value float64) string {
	formatted := strconv.FormatFloat(value, 'f', 2, 64)
	if strings.Contains(formatted, ".") {
		formatted = strings.TrimRight(formatted, "0")
		formatted = strings.TrimSuffix(formatted, ".")
	}
	if formatted == "" || formatted == "-" {
		return "0"
	}
	return formatted
}
