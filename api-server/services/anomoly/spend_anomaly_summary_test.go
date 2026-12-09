package anomoly

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func summaryTestConfig() spendAnomalyConfig {
	return spendAnomalyConfig{
		BaselineDays:               30,
		ZScoreThreshold:            3,
		ResolutionStddevMultiplier: 1,
		ResolutionConsecutiveDays:  2,
		CurrencySymbol:             "₹",
	}
}

// summaryByMetric indexes the rows by their metric name, as value and meaning.
func summaryByMetric(t *testing.T, rows []any) map[string][2]string {
	t.Helper()
	out := map[string][2]string{}
	for _, r := range rows {
		row, ok := r.([]any)
		require.True(t, ok)
		require.Len(t, row, 3, "every row has a metric, a value and what it means")
		out[row[0].(string)] = [2]string{row[1].(string), row[2].(string)}
	}
	return out
}

func openSpendAnomaly() *Anomaly {
	return &Anomaly{
		CurrentValue: 2433.26,
		OldValue: map[string]any{
			"mean":             232.73,
			"stddev":           24.33,
			"start_date":       "2026-09-14",
			"anomaly_days":     float64(51),
			"total_impact":     218129.11,
			"max_daily_impact": 8246.99,
		},
	}
}

func TestSpendSummaryRows_ExplainsAnOpenAnomalyInItsOwnNumbers(t *testing.T) {
	got := summaryByMetric(t, spendSummaryRows(openSpendAnomaly(), "GCP", summaryTestConfig()))

	assert.Equal(t, [2]string{"₹2433.26", "The most recent billed day checked"}, got["Latest day's spend"])
	assert.Equal(t, [2]string{"₹232.73", "The average day in up to 30 days before 2026-09-14"}, got["Normal daily spend"])
	assert.Equal(t, [2]string{"₹24.33", "Standard deviation: a normal day typically landed within ₹24.33 of ₹232.73"},
		got["Normal day-to-day swing"])
	assert.Equal(t, [2]string{"+₹2200.53 (+945.5%)", "About 10× the normal day"}, got["Compared with normal"])
	assert.Equal(t, [2]string{"90× the normal swing", "Z-score 90.45; a new anomaly needs 3 or more"}, got["How unusual"])
	assert.Equal(t, [2]string{"GCP", ""}, got["Cloud provider"])
	assert.Equal(t, [2]string{"51 (since 2026-09-14)", "Days with spend over ₹257.06; it closes after 2 days in a row at or under that"},
		got["Days above normal"])
	assert.Equal(t, [2]string{"₹218129.11", "Spend above ₹232.73 on those days, added up"}, got["Extra spent so far"])
	assert.Equal(t, [2]string{"₹8246.99", "The largest single day's spend above normal"}, got["Highest extra in one day"])
	assert.NotContains(t, got, "Closed on")
	assert.NotContains(t, got, "Extra spent in total")
}

func TestSpendSummaryRows_SaysHowAClosedAnomalyEnded(t *testing.T) {
	recovered := openSpendAnomaly()
	recovered.CurrentValue = 240
	recovered.OldValue["end_date"] = "2026-11-03"

	got := summaryByMetric(t, spendSummaryRows(recovered, "GCP", summaryTestConfig()))
	assert.Equal(t, [2]string{"2026-11-03", "First of 2 days in a row at or under ₹257.06"}, got["Closed on"])
	assert.Equal(t, "Days with spend over ₹257.06", got["Days above normal"][1], "a closed anomaly no longer has a close rule ahead of it")
	assert.Contains(t, got, "Extra spent in total")
	assert.NotContains(t, got, "Extra spent so far")
	assert.Equal(t, "3% more than the normal day", got["Compared with normal"][1])
	assert.Equal(t, "Within the normal swing", got["How unusual"][0])

	recovered.OldValue["marked_expected"] = true
	got = summaryByMetric(t, spendSummaryRows(recovered, "GCP", summaryTestConfig()))
	assert.Equal(t, [2]string{"2026-11-03", "Marked expected"}, got["Closed on"])
}

func TestSpendSummaryRows_FirstDayHasNoRunningTotals(t *testing.T) {
	first := openSpendAnomaly()
	first.CurrentValue = 400
	first.OldValue["anomaly_days"] = float64(1)

	got := summaryByMetric(t, spendSummaryRows(first, "AWS", summaryTestConfig()))
	assert.Len(t, got, 6)
	assert.Equal(t, "72% more than the normal day", got["Compared with normal"][1])
	assert.Equal(t, "6.9× the normal swing", got["How unusual"][0])
}

func TestSpendSummaryRows_RiseFromNoSpend(t *testing.T) {
	fromZero := openSpendAnomaly()
	fromZero.OldValue["mean"] = 0.0

	got := summaryByMetric(t, spendSummaryRows(fromZero, "GCP", summaryTestConfig()))
	assert.Equal(t, "Up from no spend before", got["Compared with normal"][1], "the meaning is never left blank")
}

func TestSpendSummaryRows_NoSwingToCompareWith(t *testing.T) {
	flat := openSpendAnomaly()
	flat.OldValue["stddev"] = 0.0

	got := summaryByMetric(t, spendSummaryRows(flat, "GCP", summaryTestConfig()))
	assert.Equal(t, "Not measured", got["How unusual"][0])
}

func TestSpendSummaryRows_BackUnderNormal(t *testing.T) {
	under := openSpendAnomaly()
	under.CurrentValue = 200

	got := summaryByMetric(t, spendSummaryRows(under, "GCP", summaryTestConfig()))
	assert.Equal(t, [2]string{"-₹32.73 (-14.1%)", "Back at or under the normal day"}, got["Compared with normal"])
	assert.Equal(t, "1.3× the normal swing, below normal", got["How unusual"][0])

	under.CurrentValue = 0
	got = summaryByMetric(t, spendSummaryRows(under, "GCP", summaryTestConfig()))
	assert.Equal(t, "9.6× the normal swing, below normal", got["How unusual"][0], "spend that stopped is not within the normal swing")
}

func TestSpendSummaryRows_OneDayAnomalyStillSaysHowItClosed(t *testing.T) {
	oneDay := openSpendAnomaly()
	oneDay.OldValue["anomaly_days"] = float64(1)
	oneDay.OldValue["end_date"] = "2026-09-15"
	oneDay.OldValue["marked_expected"] = true

	got := summaryByMetric(t, spendSummaryRows(oneDay, "GCP", summaryTestConfig()))
	assert.Equal(t, [2]string{"2026-09-15", "Marked expected"}, got["Closed on"])
	assert.NotContains(t, got, "Days above normal", "one day has no running totals")
}
