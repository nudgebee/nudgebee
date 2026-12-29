package forecast

import (
	"log/slog"
	"math"
	"strings"
	"testing"
	"time"

	"nudgebee/services/eventrule/playbooks"
	"nudgebee/services/observability"
	"nudgebee/services/security"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type trendCtx struct{ event playbooks.PlaybookEvent }

func (c trendCtx) GetAccountId() string              { return "acc" }
func (c trendCtx) GetTenantId() string               { return "tenant" }
func (c trendCtx) GetLogger() *slog.Logger           { return slog.Default() }
func (c trendCtx) GetEvent() playbooks.PlaybookEvent { return c.event }

func throttlingAlert() playbooks.PlaybookEvent {
	at := testEnd
	return playbooks.PlaybookEvent{
		AggregationKey: throttlingAlertKey, SubjectNamespace: "shop", SubjectOwner: "order",
		SubjectOwnerKind: "Deployment", DetectedAt: &at,
	}
}

// trendSeams fixes the container lookup; the forecast itself runs for real on fakes'
// metrics unless a test replaces evaluateTrend.
func trendSeams(t *testing.T, container string) {
	t.Helper()
	origEval, origContainer := evaluateTrend, limitedContainerOf
	t.Cleanup(func() { evaluateTrend, limitedContainerOf = origEval, origContainer })
	limitedContainerOf = func(string, string, string, string, string) string { return container }
}

func days(values ...float64) []DailyRow {
	out := make([]DailyRow, 0, len(values))
	for i, v := range values {
		out = append(out, DailyRow{Date: time.Date(2026, 10, 7+i, 0, 0, 0, 0, time.UTC).Format("2006-01-02"), ValuePct: v})
	}
	return out
}

// dated is days(values...) starting at first instead of 2026-10-07.
func dated(first string, values ...float64) []DailyRow {
	start, _ := time.Parse("2006-01-02", first)
	out := make([]DailyRow, 0, len(values))
	for i, v := range values {
		out = append(out, DailyRow{Date: start.AddDate(0, 0, i).Format("2006-01-02"), ValuePct: v})
	}
	return out
}

func TestClassifyTrend(t *testing.T) {
	p := Params{MinHours: 48, MinRisePct: 5}
	cases := []struct {
		name  string
		res   Result
		want  trendVerdict
		known bool
	}{
		{"a rise of at least the minimum is a climb, breached or not",
			Result{Status: StatusBreached, HoursOfData: 72, SlopePctPerDay: 6, ThresholdPct: 25, Daily: days(14, 20, 27)}, verdictClimbing, true},
		{"every day over the threshold with no climb is a standing shortage",
			Result{Status: StatusBreached, HoursOfData: 72, SlopePctPerDay: 0.5, ThresholdPct: 25, Daily: days(31, 33, 30)}, verdictStanding, true},
		{"every day under the threshold with no climb is a burst",
			Result{Status: StatusNotProjected, HoursOfData: 72, SlopePctPerDay: 0.2, ThresholdPct: 25, Daily: days(4, 6, 5)}, verdictBurst, true},
		{"a falling trend through the threshold is neither burst nor standing",
			Result{Status: StatusNotProjected, HoursOfData: 72, SlopePctPerDay: -8, ThresholdPct: 25, Daily: days(40, 30, 20)}, verdictNoClimb, true},
		{"a slope under the minimum rise is not a climb",
			Result{Status: StatusNotProjected, HoursOfData: 72, SlopePctPerDay: 1, ThresholdPct: 25, Daily: days(4, 5, 6)}, verdictBurst, true},
		{"projected rows are not days the workload lived",
			Result{Status: StatusNotProjected, HoursOfData: 72, ThresholdPct: 25,
				Daily: append(days(4, 5, 6), DailyRow{Date: "2026-10-10", ValuePct: 30, Projected: true})}, verdictBurst, true},
		// 30h before testEnd starts at 2026-10-08 18:00, so 2026-10-09 is the one whole day.
		{"short history: every whole day over the bar is standing, with no slope needed",
			Result{Status: StatusBreached, HoursOfData: 30, ThresholdPct: 25, Daily: dated("2026-10-08", 40, 45)}, verdictStanding, true},
		{"short history not breached gives no verdict: its data may have ended a day ago",
			Result{Status: StatusInsufficientHistory, HoursOfData: 30, ThresholdPct: 25, Daily: dated("2026-10-08", 30, 28)}, "", false},
		{"short history: a whole day under the bar gives no verdict, since burst needs a slope",
			Result{Status: StatusBreached, HoursOfData: 30, ThresholdPct: 25, Daily: dated("2026-10-08", 40, 20)}, "", false},
		{"short history: no whole day at all gives no verdict",
			Result{Status: StatusBreached, HoursOfData: 12, ThresholdPct: 25, Daily: dated("2026-10-09", 60)}, "", false},
		{"short history with no data at all gives no verdict",
			Result{Status: StatusInsufficientHistory, HoursOfData: 0, ThresholdPct: 25}, "", false},
		{"insufficient history cannot answer",
			Result{Status: StatusInsufficientHistory, HoursOfData: 72, Daily: days(4, 5, 6)}, "", false},
		{"an unsupported provider cannot answer", Result{Status: StatusProviderUnsupported}, "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := classifyTrend(tc.res, p, testEnd)
			assert.Equal(t, tc.known, ok)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestClassifyTrend_PartialDaysDoNotDecide(t *testing.T) {
	p := Params{MinHours: 48, MinRisePct: 5}
	// The alert fires at 01:30 UTC: the window runs from 01:30 three days back, so the
	// first and last dates are partial, and the last one is the burst itself.
	end := time.Date(2026, 10, 10, 1, 30, 0, 0, time.UTC)
	res := Result{Status: StatusNotProjected, HoursOfData: 72, SlopePctPerDay: 0.3, ThresholdPct: 25,
		Daily: append(days(2, 2, 3), DailyRow{Date: "2026-10-10", ValuePct: 30})}
	got, ok := classifyTrend(res, p, end)
	require.True(t, ok)
	assert.Equal(t, verdictBurst, got, "only 2026-10-08 and 2026-10-09 are whole days, both under 25%")

	res.Daily = append(days(31, 33, 30), DailyRow{Date: "2026-10-10", ValuePct: 10})
	got, _ = classifyTrend(res, p, end)
	assert.Equal(t, verdictStanding, got, "a quiet sliver after the alert does not undo three days over 25%")
}

func TestThrottlingTrend_CanAutoExecute(t *testing.T) {
	a := throttlingTrend
	assert.True(t, a.CanAutoExecute(trendCtx{throttlingAlert()}))

	other := throttlingAlert()
	other.AggregationKey = "CPUThrottlingPredicted"
	assert.False(t, a.CanAutoExecute(trendCtx{other}), "only the alert; a forecast event already carries its trend")

	bare := throttlingAlert()
	bare.SubjectOwnerKind = "Pod"
	assert.False(t, a.CanAutoExecute(trendCtx{bare}), "a bare pod has no workload to forecast")

	ownerless := throttlingAlert()
	ownerless.SubjectOwner = ""
	assert.False(t, a.CanAutoExecute(trendCtx{ownerless}))
}

func TestThrottlingTrend_ClimbFromTheRealFit(t *testing.T) {
	trendSeams(t, "app")
	var asked observability.GetUtilisationTrendRequest
	fakes(t, "prometheus", []string{"order-a"}, func(req observability.GetUtilisationTrendRequest) (observability.OutputMetricQuery, error) {
		asked = req
		return climbing(req)
	})

	resp, err := throttlingTrend.AutoExecute(trendCtx{throttlingAlert()})
	require.NoError(t, err)
	require.NotNil(t, resp)

	assert.Equal(t, testEnd.UnixMilli(), asked.EndTime, "the window ends at the alert, not at processing time")
	assert.Equal(t, "app", asked.Request["container_name"], "measured on the throttled container, not the workload's total")
	card := resp.(playbooks.PlaybookActionResponseTable)
	assert.Equal(t, "table", card.GetFormatName())
	assert.Equal(t, "climbing", card.AdditionalInfo["trend"])
	assert.Equal(t, throttlingTrendActionName, card.AdditionalInfo["action_name"])
	assert.Equal(t, []string{"day", "cpu throttling (daily mean)", "cpu usage per pod", "cpu limit per pod"}, card.Headers)
	last := card.Rows[len(card.Rows)-1]
	assert.Equal(t, "now (last 6h)", last[0])
	assert.Equal(t, "500m", last[3], "2 cores over 4 pods")

	require.Len(t, card.Insight, 1)
	msg := card.Insight[0].Message
	assert.Equal(t, "warning", card.Insight[0].Severity)
	assert.Contains(t, msg, "A multi-day climb led to this alert. CPU throttling of container app by day (daily mean): 2026-10-07 ")
	assert.Contains(t, msg, "rising 6 pp/day")
	assert.Contains(t, msg, "against a 500m limit")
	assert.Contains(t, msg, "It will keep firing until this changes. The CPU limit (500m per pod) is too low for the normal load.",
		"274m of a 500m limit is over half, so it is load, not bursts")
	assert.NotContains(t, msg, "SLO", "there is no SLO behind the alert")
}

func TestThrottlingTrend_StandingAndBurstWording(t *testing.T) {
	standing := Result{Status: StatusBreached, Condition: ConditionThrottling, Container: "app", HoursOfData: 72, SlopePctPerDay: 0,
		ThresholdPct: 25, CurrentPct: 32, PerPodLimit: 0.25, LimitUnit: UnitCores, Daily: days(31, 33, 30)}
	msg := throttlingTrend.card(standing, verdictStanding, testEnd).Insight[0].Message
	assert.Equal(t, "A standing CPU shortage, not a one-off: throttling was above 25% on every full day of data. "+
		"CPU throttling of container app by day (daily mean): 2026-10-07 (partial, from Oct 07, 2026 01:00:00 UTC) 31%, 2026-10-08 33%, 2026-10-09 30%; now 32% (last 6h), flat. "+
		"The CPU limit (250m per pod) is too low for the normal load.", msg)

	burst := Result{Status: StatusNotProjected, Condition: ConditionThrottling, Container: "app", HoursOfData: 72, SlopePctPerDay: -0.4,
		ThresholdPct: 25, CurrentPct: 6, Daily: days(4, 6, 5)}
	card := throttlingTrend.card(burst, verdictBurst, testEnd)
	assert.Equal(t, "info", card.Insight[0].Severity)
	assert.Equal(t, "No multi-day climb behind this alert: the daily mean stayed under 25%. "+
		"CPU throttling of container app by day (daily mean): 2026-10-07 (partial, from Oct 07, 2026 01:00:00 UTC) 4%, 2026-10-08 6%, 2026-10-09 5%; now 6% (last 6h), falling 0.4 pp/day. "+
		"This firing is a short burst, not a growing CPU shortage.", card.Insight[0].Message)
	assert.Equal(t, []any{"2026-10-07 (partial, from Oct 07, 2026 01:00:00 UTC)", "4%", "", ""}, card.Rows[0], "missing usage and limit stay blank, not 0m")
	assert.Equal(t, "now (last 6h)", card.Rows[len(card.Rows)-1][0], "throttling buckets are hourly means: no peak row")
}

// The figures are nudgebee/k8s-collector's on the dev cluster, the alert of 2026-10-26.
func TestThrottlingTrend_LiveCollectorIsStandingBurstThrottling(t *testing.T) {
	end := time.Date(2026, 10, 26, 9, 47, 0, 0, time.UTC)
	res := Result{Status: StatusBreached, Condition: ConditionThrottling, Container: "k8s-collector", HoursOfData: 73,
		ThresholdPct: 25, CurrentPct: 40.1, SlopePctPerDay: 1.92, PerPodLimit: 1, LimitUnit: UnitCores,
		Daily: []DailyRow{
			{Date: "2026-10-23", ValuePct: 30.2, PerPodUsage: 0.184, PerPodLimit: 1},
			{Date: "2026-10-24", ValuePct: 29.2, PerPodUsage: 0.171, PerPodLimit: 1},
			{Date: "2026-10-25", ValuePct: 31.2, PerPodUsage: 0.148, PerPodLimit: 1},
			{Date: "2026-10-26", ValuePct: 35.5, PerPodUsage: 0.201, PerPodLimit: 1},
		}}
	v, ok := classifyTrend(res, Params{MinHours: 48, MinRisePct: 5}, end)
	require.True(t, ok)
	assert.Equal(t, verdictStanding, v, "over 25% every whole day; its 5.7 pp rise must not read as \"a climb led to this alert\"")

	msg := throttlingTrend.card(res, v, end).Insight[0].Message
	assert.Contains(t, msg, "now 40.1% (last 6h), rising 1.9 pp/day.", "the rise is still stated")
	assert.True(t, strings.HasSuffix(msg, "Average usage is only 148m of the 1000m limit, so this is burst throttling: the limit grants "+
		"100ms of CPU per 100ms CFS period, and short bursts use it up before the period ends. A higher limit removes it; "+
		"spreading bursty load over more replicas may help."), msg)
	assert.NotContains(t, msg, "too low for the normal load", "20% of the limit is not a load the limit is too low for")
}

// nb-forecast-test-cpu-standing on the dev cluster, its alert of 2026-10-30 00:33: the
// alert's own partial day was a 33-minute quiet window at 42m, the day before 125m.
func TestThrottlingTrend_PartialAlertDayDoesNotDecideTheRemedy(t *testing.T) {
	res := Result{Status: StatusBreached, Condition: ConditionThrottling, Container: "worker", HoursOfData: 55, ThresholdPct: 25,
		CurrentPct: 34.3, PerPodLimit: 0.2, LimitUnit: UnitCores, Daily: []DailyRow{
			{Date: "2026-10-27", ValuePct: 33.9, PerPodUsage: 0.159},
			{Date: "2026-10-28", ValuePct: 39.4, PerPodUsage: 0.146},
			{Date: "2026-10-29", ValuePct: 38.9, PerPodUsage: 0.125},
			{Date: "2026-10-30", ValuePct: 5.6, PerPodUsage: 0.042},
		}}
	msg := throttlingTrend.card(res, verdictStanding, time.Date(2026, 10, 30, 0, 33, 30, 0, time.UTC)).Insight[0].Message
	assert.True(t, strings.HasSuffix(msg, "The CPU limit (200m per pod) is too low for the normal load."),
		"the newest whole day ran 125m of 200m, which is load; the alert's 42m quiet sliver must not call it burst throttling: %s", msg)
}

func TestThrottlingTrend_BurstQuotaIsStatedForASubCoreLimit(t *testing.T) {
	res := Result{Status: StatusBreached, Condition: ConditionThrottling, Container: "app", HoursOfData: 72, ThresholdPct: 25,
		CurrentPct: 40, PerPodLimit: 0.064, LimitUnit: UnitCores, Daily: []DailyRow{{Date: "2026-10-09", ValuePct: 40, PerPodUsage: 0.02}}}
	assert.Contains(t, cpuRemedy(res, res.Daily), "the limit grants 6.4ms of CPU per 100ms CFS period",
		"under a core one thread can spend the quota alone, so no thread count is claimed")
}

func TestFullDays_ADayStartingAtTheFirstBucketIsWhole(t *testing.T) {
	end := time.Date(2026, 10, 10, 0, 30, 0, 0, time.UTC)
	// 24 buckets: 2026-10-09 00:00 through 23:00 is exactly one whole day.
	first := end.Truncate(time.Hour).Add(-23 * time.Hour)
	_, whole := fullDays(dated("2026-10-09", 30), first, end)
	assert.False(t, whole, "the last bucket is 2026-10-10 00:00, so 2026-10-09 23:00 starts it at 01:00: 23 buckets, not whole")
	first = end.Truncate(time.Hour).Add(-24 * time.Hour)
	_, whole = fullDays(dated("2026-10-09", 30), first, end)
	assert.True(t, whole, "25 buckets from 2026-10-09 00:00 cover it whole")
}

func TestThrottlingTrend_ShortHistoryStandingHasNoUnmeasuredSlope(t *testing.T) {
	short := Result{Status: StatusBreached, Condition: ConditionThrottling, Container: "app", HoursOfData: 30,
		ThresholdPct: 25, CurrentPct: 41, PerPodLimit: 0.064, LimitUnit: UnitCores, Daily: dated("2026-10-08", 40, 45)}
	msg := throttlingTrend.card(short, verdictStanding, testEnd).Insight[0].Message
	assert.Contains(t, msg, "2026-10-08 (partial, from Oct 08, 2026 19:00:00 UTC) 40%, 2026-10-09 45%; now 41% (last 6h). The CPU limit (64m per pod)",
		"30h is too short to fit a slope, so none is stated: a zero slope there was never measured")
	assert.NotContains(t, msg, "flat")
}

func TestThrottlingTrend_MeasuresTheAlertedContainer(t *testing.T) {
	trendSeams(t, "")
	limitedContainerOf = func(string, string, string, string, string) string {
		t.Fatal("the alert names its container; no inventory lookup")
		return ""
	}
	var asked Request
	evaluateTrend = func(_ *security.RequestContext, req Request) (Result, Series) {
		asked = req
		return Result{Status: StatusInsufficientHistory}, nil
	}
	alert := throttlingAlert()
	alert.Labels = map[string]string{"container": "app"}
	_, err := throttlingTrend.AutoExecute(trendCtx{alert})
	require.NoError(t, err)
	assert.Equal(t, "app", asked.Container, "a CPU-limited sidecar beside it no longer skips the card")
	assert.True(t, asked.ScopeToContainer)
	assert.Equal(t, ConditionThrottling, asked.Condition)
}

func TestEvaluate_ScopeToContainerNarrowsAWorkloadWidePreset(t *testing.T) {
	var asked observability.GetUtilisationTrendRequest
	fakes(t, "prometheus", []string{"order-a"}, func(req observability.GetUtilisationTrendRequest) (observability.OutputMetricQuery, error) {
		asked = req
		return climbing(req)
	})
	base := Request{AccountId: "acc", Namespace: "shop", Name: "order", Kind: "Deployment", Container: "app",
		Condition: ConditionThrottling, EndTime: testEnd}

	res := Evaluate(nil, base)
	assert.NotContains(t, asked.Request, "container_name", "an SLO's container is ignored by a workload-wide preset, as before")
	assert.Empty(t, res.Container)

	base.ScopeToContainer = true
	res = Evaluate(nil, base)
	assert.Equal(t, "app", asked.Request["container_name"])
	assert.Equal(t, "app", res.Container)

	base.Container = ""
	assert.Equal(t, StatusError, Evaluate(nil, base).Status, "scoped to no container is a caller error, never a silent workload total")
}

func TestThrottlingTrend_SkipsWhatTheHistoryCannotAnswer(t *testing.T) {
	t.Run("no container label and no single CPU-limited container", func(t *testing.T) {
		trendSeams(t, "")
		evaluateTrend = func(*security.RequestContext, Request) (Result, Series) {
			t.Fatal("must not fetch metrics without a container to measure")
			return Result{}, nil
		}
		resp, err := throttlingTrend.AutoExecute(trendCtx{throttlingAlert()})
		assert.NoError(t, err)
		assert.Nil(t, resp)
	})
	t.Run("too little history since the limit changed", func(t *testing.T) {
		trendSeams(t, "app")
		evaluateTrend = func(*security.RequestContext, Request) (Result, Series) {
			return Result{Status: StatusInsufficientHistory, HoursOfData: 12}, nil
		}
		resp, err := throttlingTrend.AutoExecute(trendCtx{throttlingAlert()})
		assert.NoError(t, err)
		assert.Nil(t, resp)
	})
}

func memoryAlert(container string) playbooks.PlaybookEvent {
	e := throttlingAlert()
	e.AggregationKey = memoryAlertKey
	e.Labels = map[string]string{}
	if container != "" {
		e.Labels["container"] = container
	}
	return e
}

func TestAlertTrends_AreDistinctVariants(t *testing.T) {
	seen := map[string]bool{}
	for _, name := range []string{throttlingTrendActionName, memoryTrendActionName} {
		action, found := playbooks.GetAction(name)
		require.True(t, found, "%s is registered", name)
		v, ok := action.(playbooks.PlaybookActionVariant)
		require.True(t, ok, "one Go type under two names must say it is not an alias, or auto-discovery runs only one")
		assert.False(t, seen[v.VariantKey()])
		seen[v.VariantKey()] = true
	}
	assert.False(t, memoryTrend.CanAutoExecute(trendCtx{throttlingAlert()}), "each enricher reads only its own alert")
	assert.False(t, throttlingTrend.CanAutoExecute(trendCtx{memoryAlert("api")}))
	assert.True(t, memoryTrend.CanAutoExecute(trendCtx{memoryAlert("api")}))
}

func TestMemoryTrend_ClimbFromTheRealFit(t *testing.T) {
	trendSeams(t, "")
	limitedContainerOf = func(string, string, string, string, string) string {
		t.Fatal("the alert's own container label is used; no lookup")
		return ""
	}
	var asked observability.GetUtilisationTrendRequest
	fetch := memorySeries(512, 4)
	fakes(t, "prometheus", []string{"order-a"}, func(req observability.GetUtilisationTrendRequest) (observability.OutputMetricQuery, error) {
		asked = req
		return fetch(req)
	})

	resp, err := memoryTrend.AutoExecute(trendCtx{memoryAlert("api")})
	require.NoError(t, err)
	require.NotNil(t, resp)

	assert.Equal(t, "api", asked.Request["container_name"])
	assert.Equal(t, testEnd.UnixMilli(), asked.EndTime)
	card := resp.(playbooks.PlaybookActionResponseTable)
	assert.Equal(t, "Memory RSS, last 3 days", card.AdditionalInfo["title"])
	assert.Equal(t, memoryTrendActionName, card.AdditionalInfo["action_name"])
	assert.Equal(t, "climbing", card.AdditionalInfo["trend"])
	assert.Equal(t, "api", card.AdditionalInfo["container"])
	assert.Equal(t, "512 MiB", card.Rows[len(card.Rows)-1][3])
	assert.Equal(t, "peak (2h before the alert)", card.Rows[len(card.Rows)-1][0], "memory buckets are hourly peaks: the peak gets a row")
	assert.Equal(t, "now (last 6h)", card.Rows[len(card.Rows)-2][0])

	msg := card.Insight[0].Message
	assert.Equal(t, "warning", card.Insight[0].Severity)
	assert.Contains(t, msg, "RSS has climbed for days before this alert. Memory RSS of container api by day (daily mean of hourly peaks, % of its limit): 2026-10-07 ")
	assert.Contains(t, msg, "rising 6 pp/day")
	assert.Contains(t, msg, "against a 512 MiB limit")
	assert.Contains(t, msg, "if it is a leak, a larger limit only delays that.")
	assert.Contains(t, msg, "The container restarted 4 times in the last 6h with its last exit OOMKilled.")
}

func TestMemoryTrend_BurstWording(t *testing.T) {
	flat := func(daily ...float64) Result {
		return Result{Status: StatusNotProjected, Condition: ConditionMemorySaturation, Container: "api", HoursOfData: 72,
			ThresholdPct: 90, CurrentPct: daily[len(daily)-1], RecentPeakPct: daily[len(daily)-1] + 3, PerPodLimit: 512,
			LimitUnit: UnitMiB, Daily: days(daily...)}
	}
	p := Params{MinHours: 48, MinRisePct: 10}

	t.Run("RSS under the alert's 80% bar: likely cache, and tmpfs is named", func(t *testing.T) {
		res := flat(40, 42, 41)
		v, ok := classifyTrend(res, p, testEnd)
		require.True(t, ok)
		require.Equal(t, verdictBurst, v)
		in := memoryTrend.card(res, v, testEnd).Insight[0]
		assert.Equal(t, "info", in.Severity)
		assert.Equal(t, "RSS stayed under 80% of the limit, the alert's own bar, on every day of the window, and its peak (2h before the alert) was 44%. "+
			"Memory RSS of container api by day (daily mean of hourly peaks, % of its limit): 2026-10-07 (partial, from Oct 07, 2026 01:00:00 UTC) 40%, 2026-10-08 42%, 2026-10-09 41%; now 41% (last 6h), flat. "+
			"The alert measures working set, which also counts page cache; the kernel reclaims most of that before it OOM-kills, "+
			"but not memory-backed emptyDir (tmpfs). So the working set over the bar is likely cache: check the pod's tmpfs use before raising the limit.", in.Message)
		assert.NotContains(t, in.Message, "not mean an OOM kill", "flat RSS cannot rule out a tmpfs-driven kill")
	})
	t.Run("RSS peak over the bar with daily means under it: a spike in RSS, not cache", func(t *testing.T) {
		// A measured case: daily means of 21-42% and a 6h mean of 67.4%, while RSS
		// peaked at 82% the hour the alert fired, with ~14 MiB of cache.
		res := flat(22, 37, 36, 42)
		res.CurrentPct, res.RecentPeakPct = 67.4, 82
		v, ok := classifyTrend(res, p, testEnd)
		require.True(t, ok)
		require.Equal(t, verdictBurst, v)
		card := memoryTrend.card(res, v, testEnd)
		in := card.Insight[0]
		assert.Equal(t, "info", in.Severity)
		assert.True(t, strings.HasPrefix(in.Message, "RSS itself crossed the alert's 80% bar: its peak (2h before the alert) was 82%, "+
			"while its daily means stayed under the bar. "), in.Message)
		assert.True(t, strings.HasSuffix(in.Message, "This firing is a spike in RSS with no multi-day climb, not page cache; "+
			"a larger spike can push it into an OOM kill."), in.Message)
		assert.NotContains(t, in.Message, "likely cache")
		assert.Equal(t, []any{"peak (2h before the alert)", "82%", "", "512 MiB"}, card.Rows[len(card.Rows)-1])
		assert.Equal(t, "now (last 6h)", card.Rows[len(card.Rows)-2][0])
	})
	t.Run("no sample in the last hour: neither cache nor a spike is claimed", func(t *testing.T) {
		res := flat(40, 42, 41)
		res.RecentPeakPct = 0
		card := memoryTrend.card(res, verdictBurst, testEnd)
		assert.True(t, strings.HasPrefix(card.Insight[0].Message, "No multi-day climb in RSS behind this alert. "), card.Insight[0].Message)
		assert.NotContains(t, card.Insight[0].Message, "cache")
		assert.Equal(t, "now (last 6h)", card.Rows[len(card.Rows)-1][0], "an unknown peak gets no row")
	})
	t.Run("RSS between 80% and 90% is close to the limit, not cache", func(t *testing.T) {
		res := flat(85, 86, 85)
		v, _ := classifyTrend(res, p, testEnd)
		require.Equal(t, verdictBurst, v)
		msg := memoryTrend.card(res, v, testEnd).Insight[0].Message
		assert.True(t, strings.HasPrefix(msg, "RSS is close to the limit with no multi-day climb: it stayed between 80% and 90% of the limit. "), msg)
		assert.True(t, strings.HasSuffix(msg, "A load spike can push it into an OOM kill."), msg)
		assert.NotContains(t, msg, "cache")
	})
	t.Run("an OOM restart raises the severity and the text does not contradict it", func(t *testing.T) {
		res := flat(40, 42, 41)
		res.OOMRestarts6h = 1
		in := memoryTrend.card(res, verdictBurst, testEnd).Insight[0]
		assert.Equal(t, "warning", in.Severity, "an OOM restart outranks a calm RSS")
		assert.True(t, strings.HasSuffix(in.Message, "check the pod's tmpfs use before raising the limit. "+
			"The container restarted 1 time in the last 6h with its last exit OOMKilled."), in.Message)
	})
}

// A measured alert: RSS sat at ~70% of the limit and rose to 81.6% for one 5-minute
// sample just before the alert. The hourly bucket averages that sample away (75%), so
// the peak is read from the raw samples.
func TestMemoryTrend_ShortSpikeBeforeTheAlertIsNotCache(t *testing.T) {
	trendSeams(t, "")
	end := testEnd
	step := int64(sampleStep.Seconds())
	series := func(v func(ts int64) float64) observability.QueryResult {
		var ts []int64
		var vs []float64
		for at := end.Add(-historyWindow).Unix(); at <= end.Unix(); at += step {
			ts = append(ts, at)
			vs = append(vs, v(at))
		}
		return observability.QueryResult{Payload: []observability.Result{{Timestamps: ts, Values: vs}}}
	}
	ratio := func(ts int64) float64 {
		if ts == end.Add(-sampleStep).Unix() {
			return 0.816
		}
		return 0.70
	}
	fakes(t, "prometheus", []string{"order-a"}, func(observability.GetUtilisationTrendRequest) (observability.OutputMetricQuery, error) {
		r, l, u := series(ratio), series(func(int64) float64 { return 3072 }), series(func(ts int64) float64 { return ratio(ts) * 3072 })
		r.QueryKey, l.QueryKey, u.QueryKey = string(observability.KeyContainerMemoryRSSLimitRatio),
			string(observability.KeyContainerMemoryLimitPerPodMiB), string(observability.KeyContainerMemoryRSSMiB)
		return observability.OutputMetricQuery{Results: []observability.QueryResult{r, l, u}}, nil
	})

	resp, err := memoryTrend.AutoExecute(trendCtx{memoryAlert("api")})
	require.NoError(t, err)
	require.NotNil(t, resp)
	card := resp.(playbooks.PlaybookActionResponseTable)
	assert.Equal(t, "burst", card.AdditionalInfo["trend"])
	assert.Equal(t, []any{"peak (2h before the alert)", "81.6%", "", "3072 MiB"}, card.Rows[len(card.Rows)-1])
	assert.Contains(t, card.Insight[0].Message, "RSS itself crossed the alert's 80% bar: its peak (2h before the alert) was 81.6%, "+
		"while its daily means stayed under the bar.", "the hourly buckets average the spike away; the raw samples keep it")
	assert.NotContains(t, card.Insight[0].Message, "likely cache")
}

func TestMemoryTrend_ContainerFallbackAndSkip(t *testing.T) {
	t.Run("no container label: the only memory-limited container", func(t *testing.T) {
		trendSeams(t, "")
		var resource string
		limitedContainerOf = func(_, _, _, _, r string) string { resource = r; return "api" }
		var asked Request
		evaluateTrend = func(_ *security.RequestContext, req Request) (Result, Series) {
			asked = req
			return Result{Status: StatusInsufficientHistory}, nil
		}
		_, err := memoryTrend.AutoExecute(trendCtx{memoryAlert("")})
		require.NoError(t, err)
		assert.Equal(t, "memory", resource)
		assert.Equal(t, "api", asked.Container)
		assert.Equal(t, ConditionMemorySaturation, asked.Condition)
	})
	t.Run("no label and no single limited container: skipped before any fetch", func(t *testing.T) {
		trendSeams(t, "")
		evaluateTrend = func(*security.RequestContext, Request) (Result, Series) {
			t.Fatal("must not fetch without a container")
			return Result{}, nil
		}
		resp, err := memoryTrend.AutoExecute(trendCtx{memoryAlert("")})
		assert.NoError(t, err)
		assert.Nil(t, resp)
	})
	t.Run("a container without a memory limit: no card", func(t *testing.T) {
		trendSeams(t, "")
		evaluateTrend = func(*security.RequestContext, Request) (Result, Series) {
			return Result{Status: StatusNoLimit}, nil
		}
		resp, err := memoryTrend.AutoExecute(trendCtx{memoryAlert("sidecar")})
		assert.NoError(t, err)
		assert.Nil(t, resp)
	})
}

// An alert firing mid-day has its own day as a few hours, which may be a quiet one
// (event c76fa5df: 16.2% for 00:00-00:48 against 39% on the days before).
func TestDayLabel_MarksPartialDays(t *testing.T) {
	start := time.Date(2026, 10, 31, 1, 0, 0, 0, time.UTC)
	end := time.Date(2026, 11, 3, 0, 48, 0, 0, time.UTC)
	assert.Equal(t, "2026-10-31 (partial, from Oct 31, 2026 01:00:00 UTC)", dayLabel("2026-10-31", start, end))
	assert.Equal(t, "2026-11-01", dayLabel("2026-11-01", start, end))
	assert.Equal(t, "2026-11-03 (partial, to Nov 03, 2026 00:48:00 UTC)", dayLabel("2026-11-03", start, end))
	assert.Equal(t, "not-a-date", dayLabel("not-a-date", start, end))
	sameDay := time.Date(2026, 10, 31, 5, 0, 0, 0, time.UTC)
	assert.Equal(t, "2026-10-31 (partial, Oct 31, 2026 01:00:00 UTC – Oct 31, 2026 05:00:00 UTC)", dayLabel("2026-10-31", start, sameDay))
}

func TestMaxBetween(t *testing.T) {
	end := testEnd
	r := observability.QueryResult{Payload: []observability.Result{{
		Timestamps: []int64{end.Add(-2 * time.Hour).Unix(), end.Add(-time.Hour).Unix(), end.Add(-time.Minute).Unix(), end.Unix(), end.Add(5 * time.Minute).Unix()},
		Values:     []float64{0.99, 0.70, math.NaN(), 0.80, 0.95},
	}}}
	assert.Equal(t, 0.80, maxBetween(r, end.Add(-time.Hour), end), "older and later samples are out; NaN is skipped; both ends count")
	assert.Zero(t, maxBetween(observability.QueryResult{}, end.Add(-time.Hour), end))
}

func TestMemoryTrend_PeakAtTheBarCountsAsCrossed(t *testing.T) {
	res := Result{Status: StatusNotProjected, Condition: ConditionMemorySaturation, Container: "api", HoursOfData: 72,
		ThresholdPct: 90, CurrentPct: 60, RecentPeakPct: 80, PerPodLimit: 512, LimitUnit: UnitMiB, Daily: days(60, 61, 60)}
	msg := memoryTrend.card(res, verdictBurst, testEnd).Insight[0].Message
	assert.True(t, strings.HasPrefix(msg, "RSS itself crossed the alert's 80% bar"), msg)
}
