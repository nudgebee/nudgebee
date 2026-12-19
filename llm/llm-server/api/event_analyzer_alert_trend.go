package api

import (
	"fmt"
	"strings"

	"nudgebee/llm/agents/core"
	"nudgebee/llm/events"
)

// alertTrendActions are the api-server playbook actions (forecast/alert_trend.go)
// whose card is the daily trend behind a CPUThrottlingHigh or PodMemoryReachingLimit
// alert: one row per day plus a "now" row, with the verdict as its insight.
var alertTrendActions = map[string]bool{
	"cpu_throttling_trend_enricher": true,
	"memory_limit_trend_enricher":   true,
}

// Bounds on a trend card rendered into the investigation prompt. The card holds
// a few days; the bounds only guard against a card read back larger than that.
const (
	maxAlertTrendBytes = 1500
	maxAlertTrendRows  = 10
	maxAlertTrendCell  = 40
)

// renderAlertTrendCards renders the trend card of a CPUThrottlingHigh or
// PodMemoryReachingLimit alert as a markdown table. Returns "" when the event
// has none. The card's verdict is already in Collected Insights.
//
// It has its own section because the table is how the alert's value got where
// it is. The verdict sentence reached the investigation through Collected
// Insights, but the rows were only in the workspace JSON, so the answer measured
// the value again and never showed the days.
func renderAlertTrendCards(ev events.InvestigateData) string {
	var b strings.Builder
	for _, card := range ev.Others {
		action, _ := card.AdditionalInfo["action_name"].(string)
		if !alertTrendActions[action] {
			continue
		}
		table := renderTrendTable(card.Data)
		if table == "" {
			continue
		}
		if title, _ := card.AdditionalInfo["title"].(string); strings.TrimSpace(title) != "" {
			b.WriteString(core.TruncateHead(strings.TrimSpace(title), maxAlertTrendCell*2) + "\n")
		}
		b.WriteString(table + "\n")
	}
	if b.Len() == 0 {
		return ""
	}
	out := core.TruncateHead(b.String(), maxAlertTrendBytes)
	if i := strings.LastIndexByte(out, '\n'); i >= 0 {
		// A cut row would run into the instruction below.
		out = out[:i+1]
	}
	return out + "Show this table in your answer as the trend of the alert's value, and cite it as evidence rather than measuring the same value again.\n"
}

// renderTrendTable renders a card's {headers, rows} data as a markdown table.
func renderTrendTable(data any) string {
	m, ok := parseEvidenceData(data).(map[string]any)
	if !ok {
		return ""
	}
	headers, _ := m["headers"].([]any)
	rows, _ := m["rows"].([]any)
	if len(headers) == 0 || len(rows) == 0 {
		return ""
	}
	var b strings.Builder
	line := func(cells []any, n int) {
		b.WriteString("|")
		for i := range n {
			cell := ""
			if i < len(cells) && cells[i] != nil {
				cell = fmt.Sprint(cells[i])
			}
			cell = strings.ReplaceAll(strings.ReplaceAll(cell, "|", "/"), "\n", " ")
			b.WriteString(" " + core.TruncateHead(cell, maxAlertTrendCell) + " |")
		}
		b.WriteString("\n")
	}
	line(headers, len(headers))
	b.WriteString("|" + strings.Repeat(" --- |", len(headers)) + "\n")
	for i, r := range rows {
		if i == maxAlertTrendRows {
			break
		}
		cells, _ := r.([]any)
		line(cells, len(headers))
	}
	return b.String()
}
