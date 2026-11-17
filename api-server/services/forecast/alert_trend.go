package forecast

import (
	"fmt"
	"strings"
	"time"

	"nudgebee/services/event"
	"nudgebee/services/eventrule/playbooks"
	"nudgebee/services/security"
)

// A limit alert says a ratio crossed a bar for a few minutes. It cannot say whether
// that was one busy stretch or the latest step of a climb that has run for days, and
// the fix differs: a burst needs nothing, a climb or a standing shortage needs a
// larger limit (or, for memory, a leak fixed). The forecast engine already reads that
// history for an SLO, so these enrichers run it when the alert fires, on workloads
// with no SLO configured too, and state which it is. They only add evidence; raising
// forecast events stays with the SLO.
func init() {
	for _, a := range alertTrends {
		playbooks.RegisterAction(a.action, a)
	}
}

const (
	throttlingTrendActionName = "cpu_throttling_trend_enricher"
	throttlingAlertKey        = "CPUThrottlingHigh"
	memoryTrendActionName     = "memory_limit_trend_enricher"
	memoryAlertKey            = "PodMemoryReachingLimit"
)

// alertTrend is one alert's enricher: the forecast preset it reads, and how its card
// is worded.
type alertTrend struct {
	action    string
	alertKey  string
	condition Condition
	title     string
	headers   []string
	// resource is the limit the alert is about, "cpu" or "memory": the container to
	// measure is the alert's own, or else the workload's only one limited on it.
	resource string
	// insight words the verdict; whole is observed's whole days (all of observed when
	// there are none), which a decision about the workload's normal load reads.
	insight func(res Result, observed, whole []DailyRow, v trendVerdict) playbooks.PlaybookActionResponseInsight
}

var (
	throttlingTrend = &alertTrend{
		action: throttlingTrendActionName, alertKey: throttlingAlertKey, condition: ConditionThrottling,
		title:    "CPU throttling, last 3 days",
		headers:  []string{"day", "cpu throttling (daily mean)", "cpu usage per pod", "cpu limit per pod"},
		resource: "cpu",
		insight:  throttlingInsight,
	}
	memoryTrend = &alertTrend{
		action: memoryTrendActionName, alertKey: memoryAlertKey, condition: ConditionMemorySaturation,
		title:    "Memory RSS, last 3 days",
		headers:  []string{"day", "memory rss % of limit (daily mean of hourly peaks)", "rss per pod (busiest)", "memory limit per pod"},
		resource: "memory",
		insight:  memoryInsight,
	}
	alertTrends = []*alertTrend{throttlingTrend, memoryTrend}
)

// Seams for tests.
var (
	evaluateTrend      = EvaluateWithSeries
	limitedContainerOf = event.SingleLimitedContainer
)

// trendVerdict is what the history behind the alert reads as.
type trendVerdict string

const (
	// verdictClimbing: the fitted line rose by at least the forecast's minimum.
	verdictClimbing trendVerdict = "climbing"
	// verdictStanding: no climb, but every day of the window was over the threshold.
	verdictStanding trendVerdict = "standing"
	// verdictBurst: no climb, and the daily mean stayed under the threshold.
	verdictBurst trendVerdict = "burst"
	// verdictNoClimb: no climb, with some days over the threshold and some under.
	verdictNoClimb trendVerdict = "no_climb"
)

// VariantKey tells auto-discovery the enrichers are not aliases of one another: they
// share a Go type but read different alerts.
func (a *alertTrend) VariantKey() string { return a.action }

func (a *alertTrend) CanAutoExecute(ctx playbooks.PlaybookActionContext) bool {
	e := ctx.GetEvent()
	return e.AggregationKey == a.alertKey && ctx.GetAccountId() != "" &&
		e.SubjectNamespace != "" && e.SubjectOwner != "" && workloadKindOf(e.SubjectOwnerKind) != ""
}

func (a *alertTrend) AutoExecute(ctx playbooks.PlaybookActionContext) (playbooks.PlaybookActionResponse, error) {
	e := ctx.GetEvent()
	return a.Execute(ctx, map[string]any{
		"namespace": e.SubjectNamespace,
		"workload":  e.SubjectOwner,
		"kind":      e.SubjectOwnerKind,
	})
}

// Execute returns no card, rather than an error, when the history cannot answer: the
// workload's metrics provider is not supported, there is too little data since the
// limit last changed, there is no limit, or no container can be measured on its own.
func (a *alertTrend) Execute(ctx playbooks.PlaybookActionContext, rawParams map[string]any) (playbooks.PlaybookActionResponse, error) {
	namespace, _ := rawParams["namespace"].(string)
	workload, _ := rawParams["workload"].(string)
	rawKind, _ := rawParams["kind"].(string)
	kind := workloadKindOf(rawKind)
	if namespace == "" || workload == "" || kind == "" {
		return nil, fmt.Errorf("%s: namespace, workload and a deployment, statefulset or daemonset kind are required", a.action)
	}
	accountId := ctx.GetAccountId()
	if accountId == "" {
		return nil, fmt.Errorf("%s: account id is required", a.action)
	}
	// The alert names one container. Measured on its own: a workload-wide figure
	// dilutes it among sidecars, and the card would call a climb a burst.
	container := ctx.GetEvent().Labels["container"]
	if container == "" {
		container = limitedContainerOf(accountId, namespace, kind, workload, a.resource)
	}
	if container == "" {
		ctx.GetLogger().Info(a.action+": skipped, the alert names no container and the workload has no single "+a.resource+"-limited one",
			"namespace", namespace, "workload", workload, "kind", kind)
		return nil, nil
	}
	end := time.Now().UTC()
	if at := ctx.GetEvent().AlertStart(); at != nil && !at.IsZero() {
		end = at.UTC()
	}
	tenantID := ctx.GetTenantId()
	if tenantID == "" {
		return nil, fmt.Errorf("%s: tenant id is required", a.action)
	}
	reqCtx := security.NewRequestContextForTenantAdmin(tenantID, ctx.GetLogger(), nil, nil)
	res, _ := evaluateTrend(reqCtx, Request{
		AccountId: accountId, Namespace: namespace, Name: workload, Kind: kind,
		Container: container, ScopeToContainer: true, Condition: a.condition, EndTime: end,
	})
	verdict, ok := classifyTrend(res, paramsFor(a.condition), end)
	if !ok {
		ctx.GetLogger().Info(a.action+": skipped, the history cannot answer",
			"namespace", namespace, "workload", workload, "status", res.Status, "reason", res.Reason, "hours", res.HoursOfData)
		return nil, nil
	}
	return a.card(res, verdict, end), nil
}

// workloadKindOf is the forecast's kind for an owner kind, or "" for one it cannot
// forecast (a bare pod, a job).
func workloadKindOf(ownerKind string) string {
	switch strings.ToLower(ownerKind) {
	case "deployment", "statefulset", "daemonset":
		return strings.ToLower(ownerKind)
	default:
		return ""
	}
}

// classifyTrend reads a forecast whose window ended at end as climbing, standing, burst
// or no climb. Climbing, burst and no climb need the whole-day fit's slope, so they
// answer only once the forecast had its minimum history. Standing needs no slope:
// every whole day over the bar says it alone, so a workload whose limit changed (or
// that started) a day ago still gets it.
func classifyTrend(res Result, p Params, end time.Time) (trendVerdict, bool) {
	observed := observedDays(res)
	if len(observed) == 0 {
		return "", false
	}
	// The first hourly bucket is HoursOfData-1 hours before the last one, which is
	// end's own hour.
	counted, whole := fullDays(observed, firstBucket(res, end), end)
	if !slopeFitted(res, p) {
		// Breached only: it is decided on the last 6h, so the data is current. A short
		// insufficient history may have ended a day ago, and "standing" would describe
		// a workload that has since gone quiet.
		if res.Status != StatusBreached {
			return "", false
		}
		if whole && allOver(counted, res.ThresholdPct) {
			return verdictStanding, true
		}
		return "", false
	}
	switch res.Status {
	case StatusBreached, StatusProjected, StatusNotProjected:
	default:
		return "", false
	}
	// Over the bar every whole day is standing even while it rises: "a climb led to
	// this alert" would hide that it has been over the bar all along.
	if allOver(counted, res.ThresholdPct) {
		return verdictStanding, true
	}
	// The same rise the fit's guard measures: the slope over the whole days fitted.
	days := float64((res.HoursOfData/24)*24-1) / 24
	if res.SlopePctPerDay > 0 && res.SlopePctPerDay*days >= p.MinRisePct {
		return verdictClimbing, true
	}
	over := 0
	for _, d := range counted {
		if d.ValuePct >= res.ThresholdPct {
			over++
		}
	}
	if over == 0 {
		return verdictBurst, true
	}
	return verdictNoClimb, true
}

// slopeFitted reports whether the forecast had the history its whole-day fit needs; a
// shorter one carries a zero slope that was never measured.
func slopeFitted(res Result, p Params) bool {
	return res.HoursOfData >= max(p.MinHours, minFitHours)
}

func allOver(days []DailyRow, threshold float64) bool {
	for _, d := range days {
		if d.ValuePct < threshold {
			return false
		}
	}
	return len(days) > 0
}

// fullDays keeps the days the window [start, end] covers whole, or all of days when
// it covers none; whole says which. start is the first hourly bucket. Days are UTC dates, so a window ending mid-day
// starts and ends on a partial one, and a two-hour sliver of the alert's own burst
// must not count as a day over the threshold.
func fullDays(days []DailyRow, start, end time.Time) ([]DailyRow, bool) {
	start = start.UTC()
	var out []DailyRow
	for _, d := range days {
		day, err := time.Parse("2006-01-02", d.Date)
		if err == nil && !day.Before(start) && !day.Add(24*time.Hour).After(end) {
			out = append(out, d)
		}
	}
	if len(out) == 0 {
		return days, false
	}
	return out, true
}

func observedDays(res Result) []DailyRow {
	var out []DailyRow
	for _, d := range res.Daily {
		if !d.Projected {
			out = append(out, d)
		}
	}
	return out
}

// card is the daily table with the verdict as its insight. Nubi's investigation reads
// insights inline, so the sentence carries the numbers, not just the label.
// firstBucket is the time of a forecast's first hourly bucket: HoursOfData-1 hours
// before the last one, which is end's own hour.
func firstBucket(res Result, end time.Time) time.Time {
	return end.Truncate(time.Hour).Add(-time.Duration(res.HoursOfData-1) * time.Hour)
}

func (a *alertTrend) card(res Result, verdict trendVerdict, end time.Time) playbooks.PlaybookActionResponseTable {
	observed := observedDays(res)
	start := firstBucket(res, end)
	whole, _ := fullDays(observed, start, end)
	rows := make([][]any, 0, len(observed)+1)
	for _, d := range observed {
		rows = append(rows, []any{dayLabel(d.Date, start, end), trimFloat(d.ValuePct) + "%", amount(d.PerPodUsage, res.LimitUnit), amount(d.PerPodLimit, res.LimitUnit)})
	}
	rows = append(rows, []any{"now (last 6h)", trimFloat(res.CurrentPct) + "%", "", amount(res.PerPodLimit, res.LimitUnit)})
	// The 6h mean averages away the spike the alert fired on; for hourly peaks, the
	// peak itself is the figure to set against the alert's bar.
	if Presets[res.Condition].HourlyPeak && res.RecentPeakPct > 0 {
		rows = append(rows, []any{recentPeakLabel, trimFloat(res.RecentPeakPct) + "%", "", amount(res.PerPodLimit, res.LimitUnit)})
	}
	info := map[string]any{
		"title":              a.title,
		"action_name":        a.action,
		"actual_action_name": a.action,
		"trend":              string(verdict),
		"slope_pct_per_day":  res.SlopePctPerDay,
	}
	for i, d := range observed {
		observed[i].Date = dayLabel(d.Date, start, end)
	}
	if res.Container != "" {
		info["container"] = res.Container
	}
	return playbooks.PlaybookActionResponseTable{
		Headers:        a.headers,
		Rows:           rows,
		AdditionalInfo: info,
		Insight:        []playbooks.PlaybookActionResponseInsight{a.insight(res, observed, whole, verdict)},
	}
}

// dayLabel is a day's row label: its date, marked partial when the window [start, end]
// does not cover it whole. The alert fires mid-day, so its own day is a few hours
// that may be a quiet stretch, and without the mark it reads as a day the value fell.
func dayLabel(date string, start, end time.Time) string {
	day, err := time.Parse("2006-01-02", date)
	if err != nil {
		return date
	}
	fromPartial := day.Before(start.UTC())
	toPartial := day.Add(24 * time.Hour).After(end)
	switch {
	case day.Before(start.UTC().Truncate(24 * time.Hour)):
		return date
	case fromPartial && toPartial:
		return fmt.Sprintf("%s (partial, %s to %s UTC)", date, start.UTC().Format("15:04"), end.UTC().Format("15:04"))
	case fromPartial:
		return fmt.Sprintf("%s (partial, from %s UTC)", date, start.UTC().Format("15:04"))
	case toPartial:
		return fmt.Sprintf("%s (partial, to %s UTC)", date, end.UTC().Format("15:04"))
	}
	return date
}

// amount is a limit or usage cell; a missing figure stays blank rather than "0m".
func amount(v float64, unit string) string {
	if v <= 0 {
		return ""
	}
	return quantity(v, unit)
}

func maxDaily(observed []DailyRow) float64 {
	m := 0.0
	for _, d := range observed {
		m = max(m, d.ValuePct)
	}
	return m
}

// nowAndTrend is "now N% (last 6h)", with the fitted slope when there is one.
func nowAndTrend(res Result) string {
	now := fmt.Sprintf("now %s%% (last 6h)", trimFloat(res.CurrentPct))
	if !slopeFitted(res, paramsFor(res.Condition)) {
		return now
	}
	return now + ", " + slopePhrase(res.SlopePctPerDay)
}

func dailyMeans(observed []DailyRow) string {
	means := make([]string, 0, len(observed))
	for _, d := range observed {
		means = append(means, fmt.Sprintf("%s %s%%", d.Date, trimFloat(d.ValuePct)))
	}
	return strings.Join(means, ", ")
}

// usageMove words the first and last day's usage against the current limit, or ""
// when either is missing.
func usageMove(res Result, observed []DailyRow, what string) string {
	first, last := observed[0], observed[len(observed)-1]
	if first.PerPodUsage <= 0 || last.PerPodUsage <= 0 || res.PerPodLimit <= 0 {
		return ""
	}
	return fmt.Sprintf(". %s went from %s to %s against a %s limit", what,
		quantity(first.PerPodUsage, res.LimitUnit), quantity(last.PerPodUsage, res.LimitUnit), quantity(res.PerPodLimit, res.LimitUnit))
}

// burstyShareOfLimit is the average usage, as a share of the CPU limit, below which
// throttling comes from bursts, not from load.
const burstyShareOfLimit = 0.5

// cfsPeriod is the kernel's default CFS bandwidth period; the quota is limit x period.
const cfsPeriod = 100 * time.Millisecond

// cpuRemedy says what the throttling needs. A container averaging well under its
// limit is throttled by bursts: CFS grants limit x 100ms of CPU per 100ms period, and a
// burst that spends it before the period ends is held for the rest, whatever the
// average. The pod figure is an average, so one hot pod among idle ones looks bursty
// too; replicas then help, so they are offered, not ruled out.
func cpuRemedy(res Result, whole []DailyRow) string {
	// The newest whole day, not the alert's own partial one: an alert fires mid-day, and
	// that sliver may be a quiet hour (measured: 42m against the 125m of the day before).
	usage := 0.0
	if len(whole) > 0 {
		usage = whole[len(whole)-1].PerPodUsage
	}
	if res.LimitUnit == UnitCores && res.PerPodLimit > 0 && usage > 0 && usage < burstyShareOfLimit*res.PerPodLimit {
		quota := time.Duration(res.PerPodLimit * float64(cfsPeriod))
		return fmt.Sprintf("Average usage is only %s of the %s limit, so this is burst throttling: the limit grants %s of CPU per %s "+
			"CFS period, and short bursts use it up before the period ends. A higher limit removes it; spreading bursty load "+
			"over more replicas may help.", quantity(usage, res.LimitUnit), quantity(res.PerPodLimit, res.LimitUnit),
			quota.Round(100*time.Microsecond), cfsPeriod)
	}
	return fmt.Sprintf("The CPU limit (%s per pod) is too low for the normal load.", quantity(res.PerPodLimit, res.LimitUnit))
}

func throttlingInsight(res Result, observed, whole []DailyRow, verdict trendVerdict) playbooks.PlaybookActionResponseInsight {
	history := fmt.Sprintf("CPU throttling of container %s by day (daily mean): %s; %s",
		res.Container, dailyMeans(observed), nowAndTrend(res))
	threshold := trimFloat(res.ThresholdPct) + "%"
	switch verdict {
	case verdictClimbing:
		msg := "A multi-day climb led to this alert. " + history + usageMove(res, observed, "CPU usage per pod")
		if res.Status == StatusProjected && res.ETAHours != nil {
			msg += fmt.Sprintf(". The trend line reaches %s in ~%s", threshold, humanHours(*res.ETAHours))
		}
		msg += ". It will keep firing until this changes. " + cpuRemedy(res, whole)
		return playbooks.PlaybookActionResponseInsight{Message: msg, Severity: "warning"}
	case verdictStanding:
		return playbooks.PlaybookActionResponseInsight{
			Message: fmt.Sprintf("A standing CPU shortage, not a one-off: throttling was above %s on every full day of data. %s. %s",
				threshold, history, cpuRemedy(res, whole)),
			Severity: "warning",
		}
	case verdictBurst:
		return playbooks.PlaybookActionResponseInsight{
			Message: fmt.Sprintf("No multi-day climb behind this alert: the daily mean stayed under %s. %s. "+
				"This firing is a short burst, not a growing CPU shortage.", threshold, history),
			Severity: "info",
		}
	default:
		return playbooks.PlaybookActionResponseInsight{
			Message:  fmt.Sprintf("No multi-day climb behind this alert. %s.", history),
			Severity: "info",
		}
	}
}

// memoryAlertBarPct is PodMemoryReachingLimit's bar: working set over 80% of the limit.
const memoryAlertBarPct = 80

// recentPeakLabel is the table row and insight wording for Result.RecentPeakPct.
const recentPeakLabel = "peak (2h before the alert)"

// memoryInsight reads RSS, not the working set the alert fires on: working set also
// counts page cache, most of which the kernel reclaims before it OOM-kills. So a firing
// whose RSS peak stayed under the alert's own bar is likely cache, and the card says so
// instead of calling it a burst. The peak decides, not the daily means: a container
// whose RSS spikes over the bar for an hour keeps its daily means far under it, and
// the working set over the bar is then RSS, not cache. It never says an OOM kill is not
// coming: memory-backed emptyDir counts in working set, not in RSS, and is not reclaimed.
func memoryInsight(res Result, observed, _ []DailyRow, verdict trendVerdict) playbooks.PlaybookActionResponseInsight {
	history := fmt.Sprintf("Memory RSS of container %s by day (daily mean of hourly peaks, %% of its limit): %s; %s",
		res.Container, dailyMeans(observed), nowAndTrend(res))
	threshold := trimFloat(res.ThresholdPct) + "%"
	var msg, severity string
	switch verdict {
	case verdictClimbing:
		msg = "RSS has climbed for days before this alert. " + history + usageMove(res, observed, "RSS of the busiest pod")
		if res.Status == StatusProjected && res.ETAHours != nil {
			msg += fmt.Sprintf(". The trend line reaches %s of the limit in ~%s", threshold, humanHours(*res.ETAHours))
		}
		msg += ". Unless the growth stops the container will be OOM-killed; if it is a leak, a larger limit only delays that."
		severity = "warning"
	case verdictStanding:
		msg = fmt.Sprintf("RSS stayed at or above %s of the limit on every full day of data. %s. "+
			"The memory limit (%s per pod) is too low for the normal load, and the container runs close to an OOM kill.",
			threshold, history, quantity(res.PerPodLimit, res.LimitUnit))
		severity = "warning"
	case verdictBurst:
		bar := trimFloat(memoryAlertBarPct) + "%"
		peak := fmt.Sprintf("its %s was %s%%", recentPeakLabel, trimFloat(res.RecentPeakPct))
		switch {
		case maxDaily(observed) < memoryAlertBarPct && res.RecentPeakPct <= 0:
			// No sample in the last hour: whether RSS crossed the bar is unknown, so
			// the card claims neither cache nor a spike.
			msg = fmt.Sprintf("No multi-day climb in RSS behind this alert. %s.", history)
		case maxDaily(observed) < memoryAlertBarPct && res.RecentPeakPct < memoryAlertBarPct:
			msg = fmt.Sprintf("RSS stayed under %s of the limit, the alert's own bar, on every day of the window, and %s. %s. "+
				"The alert measures working set, which also counts page cache; the kernel reclaims most of that before it "+
				"OOM-kills, but not memory-backed emptyDir (tmpfs). So the working set over the bar is likely cache: "+
				"check the pod's tmpfs use before raising the limit.", bar, peak, history)
		case maxDaily(observed) < memoryAlertBarPct:
			msg = fmt.Sprintf("RSS itself crossed the alert's %s bar: %s, while its daily means stayed under the bar. %s. "+
				"This firing is a spike in RSS with no multi-day climb, not page cache; a larger spike can push it into an OOM kill.",
				bar, peak, history)
		default:
			msg = fmt.Sprintf("RSS is close to the limit with no multi-day climb: it stayed between %s and %s of the limit. %s. "+
				"A load spike can push it into an OOM kill.", bar, threshold, history)
		}
		severity = "info"
	default:
		msg = fmt.Sprintf("No multi-day climb in RSS behind this alert. %s.", history)
		severity = "info"
	}
	if res.OOMRestarts6h > 0 {
		times := "times"
		if res.OOMRestarts6h == 1 {
			times = "time"
		}
		msg += fmt.Sprintf(" The container restarted %d %s in the last 6h with its last exit OOMKilled.", res.OOMRestarts6h, times)
		severity = "warning"
	}
	return playbooks.PlaybookActionResponseInsight{Message: msg, Severity: severity}
}
