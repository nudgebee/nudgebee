package api

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"nudgebee/llm/common"
	"nudgebee/llm/events"
	"nudgebee/llm/security"
	"nudgebee/llm/services_server"
	"nudgebee/llm/tools"
)

// The "Will it happen again" line of an alert investigation is computed here and
// written into the report by code. Left to the agent, the line was missing
// from most investigations and rarely gave a time: it only
// asked whether the alert's metric climbs toward a limit, and only when the
// agent chose to fetch and analyse it. Following the SRE books, it answers from
// whether the problem repeats and whether its cause is still in place, and
// gives a time only where a rate or a cadence supports one.

// firingHistorySpan is how far back an alert's own firings are read.
const firingHistorySpan = 30 * 24 * time.Hour

// firingMergeGap folds firings closer than this into one: an alert flapping on
// its threshold is one occurrence, not many.
const firingMergeGap = 15 * time.Minute

// An alert that has not cleared. An alert can close for a few minutes and
// re-open, over and over for days, while its cause never goes away: a crash
// loop's alert closes between back-offs and each re-open is a new firing,
// hours after the last one started. Gaps between starts then read as bursts
// (on dev: "fires in bursts … likely again by 15:50" for a crash loop that had
// been closed 5 minutes at a time, never more than 20, for 8 days). An open run
// is the firings linked from the latest back while each earlier one closed at
// most openRunReopenGap before the next opened. It is read before the patterns
// below, from end times, which they do not use.
//
// Backtested on dev only (30 days, 6299 alert series): 85 series' latest firing
// was in such a run (59 of them for a day or more), 77 of them from PagerDuty.
// Firings that overlap end a run: kubernetes_api_server events stay open long
// after what they report (an OOM-kill event a median 35 hours), so a daily kill
// would read as never clearing; they keep the patterns below. The same rule
// misses a workload whose pods fire at the same time.
const (
	openRunReopenGap   = 30 * time.Minute
	openRunMinFirings  = 3
	openRunMinSpan     = 6 * time.Hour
	openRunMaxClosedOf = 0.1 // of the run's span
)

// Firing patterns. Backtested on 60 days of firings (1459 alerts with 5+
// occurrences), cutting each history at every occurrence and predicting the
// next one:
//   - regular: the last 3–4 gaps within ±30% of their median. The next came
//     within ±25% of that median for 43% of alerts and by its upper end for
//     67%; misses were mostly an extra early firing or a skipped cycle.
//   - burst: short gaps broken by at least two gaps 6x the median, the last
//     gap short. It fired again within 1.2x the longest in-burst gap for 79%.
//   - clock: the same time of day on most days, with stray firings and skipped
//     days around it, which gaps cannot show. Backtested on 30 days of alerts
//     that were not regular, in two environments (33 and 14 alerts): it fired
//     again at that time the next day for 83% and 43%, and within 3 days for
//     98% and 72%; 12 hours away from that time, the next day, for 21% and 2%.
//   - irregular: no time from history. The gap after a burst (14%) and a
//     shrinking gap (58% vs 63%) predicted no better.
const (
	firingRegularSpread = 0.3
	firingRegularWindow = 0.25
	firingBurstFactor   = 6
	firingBurstSlack    = 1.2
)

// The clock pattern. firingClockOtherFactor drops hourly crons and flappers,
// which land in every window: its window must hold twice the days of any
// half-hour bucket firingClockOtherGap away. Weekdays need firingClockWeekdayDays
// days because a daily alert's days all land on Monday to Friday by chance
// (19% of the time for 5 days, 7% for 8). The pattern allows skipped days, so
// it has stopped only after firingClockMisses expected times without a firing.
const (
	firingClockWindow      = 15 * time.Minute
	firingClockMinDays     = 5
	firingClockMinShare    = 0.5
	firingClockOtherFactor = 2
	firingClockOtherGap    = time.Hour
	firingClockWeekdayDays = 8
	firingClockMisses      = 3
)

// memoryNearLimitPct is the hourly-peak share of the memory limit at which a
// container's next spike can reach the limit. Peaks are RSS, which runs below
// the working set the kernel kills on (one container killed 4 times in 5 days
// had RSS peaks at 89% and working-set peaks at 95% of its limit).
const memoryNearLimitPct = 80

// outlookFetchTimeout bounds the memory forecast read, which holds up saving
// the investigation; past it the line is written from the firing history
// alone. The read usually takes 0.5–4 s.
const outlookFetchTimeout = 8 * time.Second

type firingPattern string

const (
	firingFirst     firingPattern = "first"
	firingFew       firingPattern = "few"
	firingRegular   firingPattern = "regular"
	firingClock     firingPattern = "clock"
	firingBurst     firingPattern = "burst"
	firingIrregular firingPattern = "irregular"
	firingOpen      firingPattern = "open"
)

// firingHistory is what an alert's own firings say about the next one.
type firingHistory struct {
	pattern firingPattern
	count   int
	sent    int // firings read, before merging: an alert re-sent while it keeps firing keeps its start (#44095)
	last    time.Time
	gaps    []time.Duration // latest up to 4
	every   time.Duration   // regular: the median gap
	next    time.Time       // regular: last + every; clock: the next expected time after now
	lo, hi  time.Time       // regular: the window around next
	by      time.Time       // burst and irregular: likely again by
	overdue bool            // the window or by has passed without a firing
	clock   dailyClock      // clock: the time of day it keeps
	missed  int             // clock: expected times passed since last
	open    openRun         // open: the run it has not cleared in
}

// openRun is a run of firings in which the alert never stayed closed for long.
type openRun struct {
	since       time.Time     // the run's first start
	atLeast     bool          // the run reaches the oldest firing read, so it may have started earlier
	longest     time.Duration // the longest the alert stayed closed in the run
	usualClosed time.Duration // the median of those times
}

// dailyClock is a time of day an alert keeps.
type dailyClock struct {
	usual    time.Time // the latest firing's day, at the usual time of day
	days     int       // days it fired at that time
	of       int       // days, or weekdays, from the first of them to the latest firing
	weekdays bool      // it keeps the time on Monday to Friday only
}

// after is the first expected time after t.
func (c dailyClock) after(t time.Time) time.Time {
	t = t.AddDate(0, 0, 1)
	for c.weekdays && isWeekend(t) {
		t = t.AddDate(0, 0, 1)
	}
	return t
}

// readFirings classifies firings (oldest first) as of now.
func readFirings(times []time.Time, now time.Time) firingHistory {
	occ := mergeFirings(times)
	h := firingHistory{count: len(occ), sent: len(times), last: occ[len(occ)-1], pattern: firingFirst}
	if len(occ) == 1 {
		return h
	}
	gaps := make([]time.Duration, len(occ)-1)
	for i := 1; i < len(occ); i++ {
		gaps[i-1] = occ[i].Sub(occ[i-1])
	}
	h.gaps = gaps[max(0, len(gaps)-4):]
	if len(occ) < 4 {
		h.pattern = firingFew
		return h
	}
	med := medianDuration(h.gaps)
	regular := !slices.ContainsFunc(h.gaps, func(g time.Duration) bool {
		return math.Abs(float64(g-med)) > firingRegularSpread*float64(med)
	})
	clock, onClock := readClock(occ)
	// On a Friday a weekday alert's last gaps are all a day, and a cadence would
	// name Saturday.
	if regular && (!onClock || !clock.weekdays) {
		h.pattern, h.every = firingRegular, med
		h.next = h.last.Add(med)
		h.lo = h.last.Add(scaleDuration(med, 1-firingRegularWindow))
		h.hi = h.last.Add(scaleDuration(med, 1+firingRegularWindow))
		h.overdue = now.After(h.hi)
		return h
	}
	if onClock {
		h.pattern, h.clock = firingClock, clock
		h.next = clock.after(clock.usual)
		for now.After(h.next.Add(firingClockWindow)) {
			h.next = clock.after(h.next)
			h.missed++
		}
		h.overdue = h.missed >= firingClockMisses
		return h
	}
	if len(gaps) >= 5 {
		all := medianDuration(gaps)
		var longs int
		var longestShort time.Duration
		for _, g := range gaps {
			if g >= firingBurstFactor*all {
				longs++
				continue
			}
			longestShort = max(longestShort, g)
		}
		if longs >= 2 && gaps[len(gaps)-1] < firingBurstFactor*all {
			h.pattern = firingBurst
			h.by = h.last.Add(scaleDuration(longestShort, firingBurstSlack))
			h.overdue = now.After(h.by)
			return h
		}
	}
	h.pattern = firingIrregular
	h.by = h.last.Add(slices.Max(h.gaps))
	h.overdue = now.After(h.by)
	return h
}

// readFiringHistory classifies firings (oldest first) as of now: an open run
// when the alert has not cleared, else the pattern of their starts.
func readFiringHistory(firings []events.Firing, now time.Time) firingHistory {
	fs := collapseFirings(firings)
	if h, ok := readOpenRun(fs, now); ok {
		return h
	}
	starts := make([]time.Time, len(fs))
	for i, f := range fs {
		starts[i] = f.StartsAt
	}
	h := readFirings(starts, now)
	// Re-sends of a firing share its start and were collapsed above; sent counts them as read, so a re-sent alert
	// reads "sent N times", not "the first firing" (#44095).
	h.sent = len(firings)
	return h
}

// collapseFirings makes firings (oldest first) that share a start, an alert
// sent again, one firing: open if any of them is, else ending at the latest end.
func collapseFirings(firings []events.Firing) []events.Firing {
	var out []events.Firing
	for _, f := range firings {
		if n := len(out); n > 0 && out[n-1].StartsAt.Equal(f.StartsAt) {
			if prev := out[n-1].EndsAt; prev != nil && (f.EndsAt == nil || f.EndsAt.After(*prev)) {
				out[n-1].EndsAt = f.EndsAt
			}
			continue
		}
		out = append(out, f)
	}
	return out
}

// readOpenRun reads the run the latest of firings (collapsed, oldest first) is
// in, linking each firing to the one before while that one closed at most
// openRunReopenGap before it opened. ok is false unless the alert is still in
// the run (the latest firing open, or closed less than openRunReopenGap ago)
// and the run has openRunMinFirings, spans openRunMinSpan from first to latest
// start, and was closed at most openRunMaxClosedOf of that span.
func readOpenRun(firings []events.Firing, now time.Time) (firingHistory, bool) {
	n := len(firings)
	if n < openRunMinFirings {
		return firingHistory{}, false
	}
	last := firings[n-1]
	if last.EndsAt != nil && now.Sub(*last.EndsAt) > openRunReopenGap {
		return firingHistory{}, false
	}
	first := n - 1
	var closed []time.Duration
	for ; first > 0; first-- {
		// An earlier firing still open is one its source never closed, or an
		// overlap; so is one that ended after the next started.
		prev := firings[first-1].EndsAt
		if prev == nil {
			break
		}
		gap := firings[first].StartsAt.Sub(*prev)
		if gap < 0 || gap > openRunReopenGap {
			break
		}
		closed = append(closed, gap)
	}
	span := last.StartsAt.Sub(firings[first].StartsAt)
	if n-first < openRunMinFirings || span < openRunMinSpan {
		return firingHistory{}, false
	}
	var total time.Duration
	for _, g := range closed {
		total += g
	}
	if float64(total) > openRunMaxClosedOf*float64(span) {
		return firingHistory{}, false
	}
	return firingHistory{
		pattern: firingOpen,
		count:   n - first,
		last:    last.StartsAt,
		open: openRun{
			since:       firings[first].StartsAt,
			atLeast:     first == 0,
			longest:     slices.Max(closed),
			usualClosed: medianDuration(closed),
		},
	}, true
}

// readClock looks for a time of day the alert keeps, around its latest firing.
// A firing away from that time, or a day without one, does not break it, which
// is what gaps cannot do.
func readClock(occ []time.Time) (dailyClock, bool) {
	latest := occ[len(occ)-1]
	at := minuteOfDay(latest)
	days := map[time.Time]bool{}
	others := map[int]map[time.Time]bool{}
	var offsets []int
	for _, t := range occ {
		day, minute := t.Truncate(24*time.Hour), minuteOfDay(t)
		if off := minutesApart(minute, at); abs(off) <= int(firingClockWindow.Minutes()) {
			days[day] = true
			offsets = append(offsets, off)
		}
		bucket := minute / 30
		if abs(minutesApart(bucket*30+15, at)) > int(firingClockOtherGap.Minutes()) {
			if others[bucket] == nil {
				others[bucket] = map[time.Time]bool{}
			}
			others[bucket][day] = true
		}
	}
	if len(days) < firingClockMinDays {
		return dailyClock{}, false
	}
	first := latest
	weekdays := len(days) >= firingClockWeekdayDays
	for day := range days {
		if day.Before(first) {
			first = day
		}
		weekdays = weekdays && !isWeekend(day)
	}
	var of int
	for day := first; !day.After(latest); day = day.AddDate(0, 0, 1) {
		if !weekdays || !isWeekend(day) {
			of++
		}
	}
	if float64(len(days)) < firingClockMinShare*float64(of) {
		return dailyClock{}, false
	}
	for _, other := range others {
		if len(days) < firingClockOtherFactor*len(other) {
			return dailyClock{}, false
		}
	}
	slices.Sort(offsets)
	usual := latest.Add(time.Duration(offsets[len(offsets)/2]) * time.Minute).Truncate(time.Minute)
	return dailyClock{usual: usual, days: len(days), of: of, weekdays: weekdays}, true
}

func minuteOfDay(t time.Time) int { return t.Hour()*60 + t.Minute() }

// minutesApart is a minus b on a 24-hour clock, from -720 to 720.
func minutesApart(a, b int) int {
	d := (a - b + 1440) % 1440
	if d > 720 {
		d -= 1440
	}
	return d
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

func isWeekend(t time.Time) bool {
	return t.Weekday() == time.Saturday || t.Weekday() == time.Sunday
}

// memoryHeadroom is a container's hourly memory peaks against its limit, from
// api-server's memory_saturation forecast.
type memoryHeadroom struct {
	container    string
	limitMiB     float64
	currentPct   float64
	firstPct     float64 // the first day of the forecast's daily table
	firstDate    string
	slopePerDay  float64
	etaAt        *time.Time // when the peaks reach thresholdPct, if projected
	thresholdPct float64
}

// eventOutlookLine computes the line for one alert investigation as of now, or
// "" when the event has no firing history to read.
func eventOutlookLine(ctx *security.RequestContext, repo *events.EventAnalysisRepository, accountId string, event events.Event, now time.Time) string {
	now = now.UTC()
	workload := event.SubjectOwner
	if workload == "" {
		workload = event.SubjectName
	}
	firings, err := repo.ListWorkloadFirings(ctx, accountId, event.AggregationKey, event.SubjectNamespace, workload, now.Add(-firingHistorySpan), now)
	if err != nil {
		ctx.GetLogger().Warn("analyzer: unable to read alert firing history", "error", err)
		return ""
	}
	if event.StartsAt != nil && !slices.ContainsFunc(firings, func(f events.Firing) bool { return f.StartsAt.Equal(*event.StartsAt) }) && !event.StartsAt.After(now) {
		firings = append(firings, events.Firing{StartsAt: *event.StartsAt, EndsAt: event.EndsAt})
		slices.SortFunc(firings, func(a, b events.Firing) int { return a.StartsAt.Compare(b.StartsAt) })
	}
	if len(firings) == 0 {
		return ""
	}
	return outlookLine(readFiringHistory(firings, now), fetchMemoryHeadroom(ctx, accountId, event, now), now)
}

// fetchMemoryHeadroom reads the hourly memory peaks, over the 3 days up to now,
// of the container an OOM kill hit, or nil when the event names no OOM-killed
// container of a workload or the forecast has no answer.
func fetchMemoryHeadroom(ctx *security.RequestContext, accountId string, event events.Event, now time.Time) *memoryHeadroom {
	kind := strings.ToLower(event.SubjectOwnerKind)
	if event.SubjectOwner == "" || event.SubjectNamespace == "" || !slices.Contains([]string{"deployment", "statefulset", "daemonset"}, kind) {
		return nil
	}
	container := oomKilledContainer(event.Evidences)
	if container == "" {
		return nil
	}
	qctx, cancel := context.WithTimeout(ctx.GetContext(), outlookFetchTimeout)
	defer cancel()
	rctx := security.NewRequestContext(qctx, ctx.GetSecurityContext(), ctx.GetLogger(), ctx.GetTracer(), ctx.GetMeter())
	raw, err := services_server.GenerateForecast(*rctx, services_server.ForecastRequest{
		AccountId: accountId, WorkloadNamespace: event.SubjectNamespace, WorkloadName: event.SubjectOwner,
		Kind: kind, Metric: "memory_saturation", Container: container, EndTime: now.UnixMilli(),
	})
	if err != nil {
		ctx.GetLogger().Warn("analyzer: memory headroom not read", "error", err, "workload", event.SubjectOwner, "container", container)
		return nil
	}
	var f struct {
		Status         string     `json:"status"`
		ThresholdPct   float64    `json:"threshold_pct"`
		CurrentPct     float64    `json:"current_pct"`
		SlopePctPerDay float64    `json:"slope_pct_per_day"`
		ETAAt          *time.Time `json:"eta_at"`
		PerPodLimit    float64    `json:"per_pod_limit"`
		LimitUnit      string     `json:"limit_unit"`
		Daily          []struct {
			Date      string  `json:"date"`
			ValuePct  float64 `json:"value_pct"`
			Projected bool    `json:"projected"`
		} `json:"daily"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		ctx.GetLogger().Warn("analyzer: memory headroom unreadable", "error", err)
		return nil
	}
	if !slices.Contains([]string{"projected", "not_projected", "breached"}, f.Status) || f.LimitUnit != "MiB" || f.PerPodLimit <= 0 {
		ctx.GetLogger().Info("analyzer: memory headroom has no answer", "status", f.Status, "workload", event.SubjectOwner)
		return nil
	}
	m := &memoryHeadroom{container: container, limitMiB: f.PerPodLimit, currentPct: f.CurrentPct, slopePerDay: f.SlopePctPerDay, thresholdPct: f.ThresholdPct}
	if f.Status == "projected" {
		m.etaAt = f.ETAAt
	}
	if len(f.Daily) > 0 && !f.Daily[0].Projected {
		m.firstPct, m.firstDate = f.Daily[0].ValuePct, f.Daily[0].Date
	}
	return m
}

// oomKilledContainer finds, in the event's evidence, the container whose last
// termination was an OOM kill: a containerStatuses entry naming it.
func oomKilledContainer(evidence events.InvestigateData) string {
	raw, err := json.Marshal(evidence)
	if err != nil {
		return ""
	}
	var doc any
	if json.Unmarshal(raw, &doc) != nil {
		return ""
	}
	var found string
	var walk func(v any)
	walk = func(v any) {
		if found != "" {
			return
		}
		switch t := v.(type) {
		case map[string]any:
			if name, ok := t["name"].(string); ok && name != "" && terminatedOOM(t) {
				found = name
				return
			}
			for _, c := range t {
				walk(c)
			}
		case []any:
			for _, c := range t {
				walk(c)
			}
		case string:
			// Pod objects are sometimes carried as JSON text inside the evidence.
			if strings.Contains(t, "OOMKilled") && strings.HasPrefix(strings.TrimSpace(t), "{") {
				var inner any
				if json.Unmarshal([]byte(t), &inner) == nil {
					walk(inner)
				}
			}
		}
	}
	walk(doc)
	return found
}

// terminatedOOM reports whether a container status ended, or last ended, in an
// OOM kill.
func terminatedOOM(status map[string]any) bool {
	for _, key := range []string{"lastState", "state", "last_state"} {
		st, _ := status[key].(map[string]any)
		term, _ := st["terminated"].(map[string]any)
		if reason, _ := term["reason"].(string); reason == "OOMKilled" {
			return true
		}
	}
	return false
}

// outlookLine turns the firing history and the memory headroom into the line.
// The verdict follows the SRE books: a repeat problem whose cause is still in
// place comes back; a first firing is not called recurring without a cause in
// place ("since it happened once, it must be happening again" is a pitfall).
func outlookLine(h firingHistory, m *memoryHeadroom, now time.Time) string {
	var verdict string
	var parts []string
	causeInPlace := m != nil && (m.etaAt != nil || m.currentPct >= memoryNearLimitPct)
	if m != nil {
		parts = append(parts, headroomWords(m))
	}
	switch {
	case causeInPlace, h.pattern == firingOpen:
		// The cause is in place, or the alert has not cleared.
		verdict = "Yes"
	case h.pattern == firingFirst || h.overdue:
		// A first firing, or a pattern whose next time has passed without a
		// firing: the history no longer says it comes back.
		verdict = "Not known"
	default:
		verdict = "Likely"
	}
	parts = append(parts, firingWords(h))
	return fmt.Sprintf("- **Will it happen again:** %s. %s (as of %s)", verdict, strings.Join(parts, " "), firingWhen(now))
}

func headroomWords(m *memoryHeadroom) string {
	limit := fmt.Sprintf("%g MiB", math.Round(m.limitMiB))
	peaks := fmt.Sprintf("Container %s's hourly memory peaks are at %s%% of its %s limit", m.container, fmtPct(m.currentPct), limit)
	if m.firstDate != "" && math.Abs(m.currentPct-m.firstPct) >= 1 {
		peaks += fmt.Sprintf(" (%s%% on %s)", fmtPct(m.firstPct), m.firstDate)
	}
	switch {
	case m.etaAt != nil:
		return peaks + fmt.Sprintf(", rising about %s points a day; at that rate they reach %s%% of it around %s.", fmtPct(m.slopePerDay), fmtPct(m.thresholdPct), firingWhen(*m.etaAt))
	case m.currentPct >= memoryNearLimitPct:
		return peaks + ", so any spike above the usual peak can reach the limit again while it stays at " + limit + "."
	default:
		return peaks + ", so this kill came from a spike well above the usual peak."
	}
}

func firingWords(h firingHistory) string {
	switch h.pattern {
	case firingOpen:
		since := "since "
		if h.open.atLeast {
			since = "since at least "
		}
		longest := closedSpan(h.open.longest)
		s := fmt.Sprintf("It has not cleared %s%s: each time it closed it re-opened within %s", since, firingWhen(h.open.since), longest)
		if usual := closedSpan(h.open.usualClosed); usual != longest {
			s += " (usually " + usual + ")"
		}
		return s + "."
	case firingFirst:
		if h.sent > 1 {
			// Its re-sends are counted elsewhere on the page ("10th of 10"); "first" beside them read as a contradiction.
			return fmt.Sprintf("This is the only firing on this workload in 30 days: it started %s and has been sent %d times.", firingWhen(h.last), h.sent)
		}
		return "This is the first firing on this workload in 30 days."
	case firingFew:
		return fmt.Sprintf("It fired %d times on this workload in 30 days (gaps %s), too few to show a pattern.", h.count, firingGaps(h.gaps))
	case firingRegular:
		s := fmt.Sprintf("It fires about every %s (%d times in 30 days); next around %s (between %s and %s).",
			firingSpan(h.every), h.count, firingWhen(h.next), firingWhen(h.lo), firingWhen(h.hi))
		if h.overdue {
			s += " That window has passed without a firing, so the cadence may have stopped."
		}
		return s
	case firingClock:
		on, days := "", "days"
		if h.clock.weekdays {
			on, days = " on weekdays", "weekdays"
		}
		// nosemgrep: nb-time-utc-suffix -- a recurring time of day, not one instant: it has no date to localize
		s := fmt.Sprintf("It fires around %s UTC%s (on %d of the last %d %s, %d firings in 30 days in all); next around %s.",
			h.clock.usual.Format("15:04"), on, h.clock.days, h.clock.of, days, h.count, firingWhen(h.next))
		if h.overdue {
			s += fmt.Sprintf(" The last %d expected times passed without a firing, so it may have stopped.", h.missed)
		}
		return s
	case firingBurst:
		s := fmt.Sprintf("It fires in bursts (%d times in 30 days, latest gaps %s); likely again by %s.", h.count, firingGaps(h.gaps), firingWhen(h.by))
		if h.overdue {
			s += " That time has passed without a firing, so this burst has likely ended; when the next starts is not regular."
		}
		return s
	default:
		s := fmt.Sprintf("It fired %d times on this workload in 30 days at irregular gaps (latest %s), so no time can be given; it has come back within %s so far, which would be by %s.",
			h.count, firingGaps(h.gaps), firingSpan(slices.Max(h.gaps)), firingWhen(h.by))
		if h.overdue {
			s += " That time has passed without a firing."
		}
		return s
	}
}

// criticalLevel is the next level an alert's metric can reach.
type criticalLevel struct {
	value float64
	name  string // the rule that fires there, or "" for the metric's own limit
}

// nextCriticalLevel finds the level past the alert's own: the nearest one on
// another rule over the same series and direction, which is what the account
// itself calls worse, or else the end of the series' scale. A rule's severity
// says nothing here: the two pool rules on the demo shop are both critical.
func nextCriticalLevel(rules []events.EventRuleExpr, alert, series, op string, level float64) (criticalLevel, bool) {
	above := !strings.HasPrefix(op, "<")
	further := func(v float64) bool { return (above && v > level) || (!above && v < level) }
	var best criticalLevel
	found := false
	for _, r := range rules {
		s, o, l, ok := tools.AlertLevelQuery(r.Expr)
		if !ok || r.Alert == alert || s != series || strings.HasPrefix(o, "<") == above || !further(l) {
			continue
		}
		if !found || (above && l < best.value) || (!above && l > best.value) {
			best, found = criticalLevel{value: l, name: r.Alert}, true
		}
	}
	if found {
		return best, true
	}
	if limit, _, ok := tools.AlertSeriesLimit(series, op); ok && further(limit) {
		return criticalLevel{value: limit}, true
	}
	return criticalLevel{}, false
}

// alertNextLevel is the next level for an alert's series, read from the account's
// rules.
func alertNextLevel(ctx *security.RequestContext, repo *events.EventAnalysisRepository, accountId, alert, series, op string, level float64) (criticalLevel, bool) {
	rules, err := repo.ListEventRuleExprs(ctx, accountId)
	if err != nil {
		ctx.GetLogger().Warn("analyzer: rules not read for the critical level", "error", err)
	}
	return nextCriticalLevel(rules, alert, series, op, level)
}

// nextLevelNote tells the investigation the level its "Becomes critical" line
// answers for. The agent passed only the alert's own level to the analysis and
// ignored the tool's hint to pass the next one; a limit it was never told is
// not one it can look up.
func nextLevelNote(next criticalLevel, hasLevel bool) string {
	if !hasLevel {
		return " No further level is defined for this metric."
	}
	level := strconv.FormatFloat(next.value, 'g', -1, 64)
	if next.name != "" {
		return fmt.Sprintf(" The next level is %s, where `%s` fires. Pass it as a threshold to analyze_metric_series on the now view.", level, next.name)
	}
	return fmt.Sprintf(" The next level is %s, the limit this metric is a share of. Pass it as a threshold to analyze_metric_series on the now view.", level)
}

// alertCriticalLine reads the saved history against the next level. It is read
// when the investigation starts: the metric can cross the level before the
// report is written, and what was known at the alert is the point of the line.
func alertCriticalLine(next criticalLevel, hasLevel bool, series, op string, level float64, history []byte, asOf time.Time) string {
	_, scale, share := tools.AlertSeriesLimit(series, op)
	if !hasLevel && share {
		return "" // already at the end of its scale, and the alert says so
	}
	direction := "above"
	if strings.HasPrefix(op, "<") {
		direction = "below"
	}
	target := next.value
	if !hasLevel {
		target = level
	}
	p, ok := tools.ProjectAlertHistory(history, target, direction, asOf)
	if !ok {
		return ""
	}
	return criticalWords(p, next, hasLevel, share && scale == 1)
}

// criticalWords gives the crossing as clock times only: the report is read
// long after it is written, so "in 24 minutes" would stop being true. fraction
// prints a share of 1 as a percentage. Without a level or a climb there is
// nothing to say.
func criticalWords(p tools.AlertProjection, next criticalLevel, hasLevel, fraction bool) string {
	num := func(v float64) string {
		if fraction {
			return fmtPct(v*100) + "%"
		}
		return fmtPct(v)
	}
	now := fmt.Sprintf("Now %s at %s", num(p.Current), firingWhen(p.At))
	if !hasLevel {
		if !p.Rising {
			return ""
		}
		return fmt.Sprintf("- **Becomes critical:** No critical level is set for this metric. %s, %s.", now, climbWords(p, fraction))
	}
	where := fmt.Sprintf("the limit is %s", num(next.value))
	if next.name != "" {
		where = fmt.Sprintf("`%s` fires at %s", next.name, num(next.value))
	}
	switch {
	case p.Past:
		return fmt.Sprintf("- **Became critical:** Yes, at %s, where %s. %s.", firingWhen(p.PastSince), where, now)
	case !p.Earliest.IsZero():
		when := "Around " + firingWhen(p.Earliest)
		if !p.Latest.IsZero() && p.Latest.Sub(p.Earliest) >= time.Minute {
			when = fmt.Sprintf("Between %s and %s", firingWhen(p.Earliest), firingWhen(p.Latest))
		}
		return fmt.Sprintf("- **Becomes critical:** %s, about %s after this reading. %s; %s; %s.",
			when, firingSpan(time.Duration(p.Hours*float64(time.Hour))), now, where, climbWords(p, fraction))
	default:
		return fmt.Sprintf("- **Becomes critical:** No time can be given: %s. %s; %s.", p.Reason, now, where)
	}
}

func climbWords(p tools.AlertProjection, fraction bool) string {
	unit, rate := "", p.RatePerHour
	if fraction {
		unit, rate = " points", rate*100
	}
	words := fmt.Sprintf("about %s%s an hour", fmtPct(rate), unit)
	if rate >= 60 {
		words = fmt.Sprintf("about %s%s a minute", fmtPct(rate/60), unit)
	}
	if !p.Since.IsZero() {
		return fmt.Sprintf("moving %s since %s", words, firingWhen(p.Since))
	}
	return "moving " + words
}

// criticalLineRe matches a "Becomes critical" line, the agent's or the computed one.
var criticalLineRe = regexp.MustCompile(`(?m)^[ \t]*[-*][ \t]+\*\*Bec(omes|ame) critical:\*\*`)

// fallbackCriticalLine is the computed line when the report has no line of its
// own: the agent's carries its citation, so it is the one to keep.
func fallbackCriticalLine(report, line string) string {
	if criticalLineRe.MatchString(report) {
		return ""
	}
	return line
}

// joinOutlookLines puts the lines that are set under one another.
func joinOutlookLines(lines ...string) string {
	return strings.Join(slices.DeleteFunc(lines, func(l string) bool { return l == "" }), "\n")
}

// outlookLineRe matches an outlook line the agent or an earlier run wrote.
var outlookLineRe = regexp.MustCompile(`(?m)^[ \t]*[-*][ \t]+\*\*(Getting worse|Will it happen again):\*\*.*\n?`)

// outlookAsOfRe reads the time an outlook line was computed for: "(as of Nov 18, 2026 06:14:00 UTC)" (group 1), or
// "(as of Nov 18 06:14 UTC)" (group 2) in a report stored before #44561.
var outlookAsOfRe = regexp.MustCompile(`\*\*Will it happen again:\*\*.*\(as of (?:(\w+ \d\d, \d{4} \d\d:\d\d:\d\d UTC)|(\w+ \d+ \d\d:\d\d) UTC)\)`)

// outlookLineCurrent reports whether report already has an outlook line
// computed at or after the firing that started at startsAt: then a re-poll, or
// another firing reusing the report, keeps it. An agent-written "Getting
// worse" line never counts.
func outlookLineCurrent(report string, startsAt *time.Time) bool {
	m := outlookAsOfRe.FindStringSubmatch(report)
	if m == nil {
		return false
	}
	if startsAt == nil {
		return true
	}
	start := startsAt.UTC()
	if m[1] != "" {
		asOf, err := time.Parse(common.PresentationTimeLayout, m[1])
		return err == nil && !asOf.Before(start.Truncate(time.Second))
	}
	asOf, err := time.Parse("2006 Jan 2 15:04", fmt.Sprintf("%d %s", start.Year(), m[2]))
	if err != nil {
		return false
	}
	// A line stored before #44561 carries no year: put it in the year that keeps
	// it nearest the firing, across a new year either way.
	if d := asOf.Sub(start); d > 180*24*time.Hour {
		asOf = asOf.AddDate(-1, 0, 0)
	} else if d < -180*24*time.Hour {
		asOf = asOf.AddDate(1, 0, 0)
	}
	return !asOf.Before(start.Truncate(time.Minute))
}

// withOutlookLine puts line into the report's Quick Investigation section after
// "Hurting now", replacing any outlook line already there. Without that
// section, the line opens the report after the Event Summary.
func withOutlookLine(report, line string) string {
	if line == "" {
		return report
	}
	report = outlookLineRe.ReplaceAllString(report, "")
	lines := strings.Split(report, "\n")
	quick := slices.IndexFunc(lines, func(l string) bool { return strings.HasPrefix(l, "### ") && strings.Contains(l, "Quick Investigation") })
	if quick < 0 {
		at := slices.IndexFunc(lines, func(l string) bool {
			return strings.HasPrefix(l, "### ") && !strings.Contains(l, "Event Summary")
		})
		block := []string{"### 🔍 Quick Investigation", line, ""}
		if at < 0 {
			return strings.TrimRight(report, "\n") + "\n\n" + strings.Join(block, "\n")
		}
		return strings.Join(slices.Insert(lines, at, block...), "\n")
	}
	at := quick + 1
	for i := quick + 1; i < len(lines) && !strings.HasPrefix(lines[i], "### "); i++ {
		if strings.Contains(lines[i], "**Hurting now:**") {
			at = pastWrappedLines(lines, i+1)
			if at < len(lines) && criticalLineRe.MatchString(lines[at]) {
				at = pastWrappedLines(lines, at+1)
			}
			break
		}
	}
	return strings.Join(slices.Insert(lines, at, line), "\n")
}

// pastWrappedLines is the first line from at that does not continue a bullet.
func pastWrappedLines(lines []string, at int) int {
	for ; at < len(lines) && strings.TrimSpace(lines[at]) != "" &&
		(lines[at][0] == ' ' || lines[at][0] == '\t') && !strings.HasPrefix(strings.TrimSpace(lines[at]), "- "); at++ {
	}
	return at
}

// mergeFirings folds firings closer than firingMergeGap to the previous one.
func mergeFirings(times []time.Time) []time.Time {
	if len(times) == 0 {
		return nil
	}
	occ := []time.Time{times[0].UTC()}
	for _, t := range times[1:] {
		if t.Sub(occ[len(occ)-1]) >= firingMergeGap {
			occ = append(occ, t.UTC())
		}
	}
	return occ
}

func medianDuration(ds []time.Duration) time.Duration {
	if len(ds) == 0 {
		return 0
	}
	s := slices.Clone(ds)
	slices.Sort(s)
	if len(s)%2 == 1 {
		return s[len(s)/2]
	}
	return (s[len(s)/2-1] + s[len(s)/2]) / 2
}

func scaleDuration(d time.Duration, f float64) time.Duration {
	return time.Duration(float64(d) * f)
}

func firingGaps(gaps []time.Duration) string {
	out := make([]string, len(gaps))
	for i, g := range gaps {
		out[i] = firingSpan(g)
	}
	return strings.Join(out, ", ")
}

func firingSpan(d time.Duration) string {
	switch h := d.Hours(); {
	case h < 1.5:
		return fmt.Sprintf("%d min", int(math.Round(d.Minutes())))
	case h < 48:
		return fmt.Sprintf("%g hours", math.Round(h*10)/10)
	default:
		return fmt.Sprintf("%g days", math.Round(h/24*10)/10)
	}
}

// closedSpan is how long an alert stayed closed, in words.
func closedSpan(d time.Duration) string {
	if d < time.Minute {
		return "a minute"
	}
	return firingSpan(d)
}

func firingWhen(t time.Time) string {
	return common.PresentationTime(t)
}

func fmtPct(v float64) string {
	return strconv.FormatFloat(math.Round(v*10)/10, 'f', -1, 64)
}
