package api

import (
	"strings"
	"testing"

	"nudgebee/llm/events"
)

func TestRenderAlertTrendCards(t *testing.T) {
	ev := events.InvestigateData{Others: []events.InvestigateDataInsight{
		{
			Data:           map[string]any{"headers": []any{"day", "x"}, "rows": []any{[]any{"2026-11-01", "1"}}},
			AdditionalInfo: map[string]any{"action_name": "some_other_table"},
		},
		{
			Data: `{"headers":["day","cpu throttling (daily mean)","cpu limit per pod"],"rows":[["2026-11-01","39.2%","200m"],["now (last 6h)","36%"]]}`,
			AdditionalInfo: map[string]any{
				"action_name": "cpu_throttling_trend_enricher",
				"title":       "CPU throttling, last 3 days",
			},
		},
	}}
	got := renderAlertTrendCards(ev)
	for _, want := range []string{
		"CPU throttling, last 3 days\n",
		"| day | cpu throttling (daily mean) | cpu limit per pod |\n| --- | --- | --- |\n",
		"| 2026-11-01 | 39.2% | 200m |\n",
		"| now (last 6h) | 36% |  |\n",
		"Show this table in your answer",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "some_other_table") || strings.Contains(got, "| 1 |") {
		t.Fatalf("rendered a card that is not a trend card:\n%s", got)
	}
	if !strings.Contains(buildInvestigationEvidenceContext(ev), "### Alert Trend\n") {
		t.Fatal("trend section missing from the investigation evidence")
	}
}

func TestRenderAlertTrendCards_None(t *testing.T) {
	if got := renderAlertTrendCards(events.InvestigateData{}); got != "" {
		t.Fatalf("want empty, got %q", got)
	}
	bad := events.InvestigateData{Others: []events.InvestigateDataInsight{{
		Data: "not json", AdditionalInfo: map[string]any{"action_name": "memory_limit_trend_enricher"},
	}}}
	if got := renderAlertTrendCards(bad); got != "" {
		t.Fatalf("want empty for unreadable data, got %q", got)
	}
}
