package backtest

import (
	"fmt"
	"io"
	"math"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"nudgebee/services/config"
	"nudgebee/services/forecast"
)

// Engine is one configuration of the forecast engine to replay. Two engines on the same
// fixtures are an A/B: today's against a candidate gate.
type Engine struct {
	Name string
	// Params are the guard rails per condition; nil is forecast.ConfiguredParams.
	Params func(forecast.Condition) forecast.Params
	// History is how much history each run sees; zero is the production 72h. Today's
	// Fit fits all of it, so a longer History alone changes the baseline too. Every
	// engine runs at the same hours, from the first full 72h window, so the early runs
	// of a longer History see only what was recorded.
	History time.Duration
	// Run replaces the engine, for a gate prototyped outside it; nil is forecast.Replay.
	Run func(req forecast.Request, series forecast.Series, end time.Time, p forecast.Params) forecast.Result
}

// Today is the engine as the deployment configures it.
var Today = Engine{Name: "today"}

const defaultHistory = 72 * time.Hour

// Thresholds is the grid each condition is scored at. The thresholds users actually
// configure are not in the series, so every fixture is scored at each; a fixture's
// Meta.Thresholds replaces the grid.
var Thresholds = map[forecast.Condition][]float64{
	forecast.ConditionThrottling:       {25, 50, 75},
	forecast.ConditionSaturation:       {80, 90},
	forecast.ConditionMemorySaturation: {80, 90},
}

// Scoring windows. A projection is a true breach when the threshold is reached within
// etaSlack × its ETA (at least minBreachWindow, so an "imminent" ETA of 0 can come
// true); a run that projected nothing missed a breach that came within missWindow.
const (
	etaSlack        = 1.5
	minBreachWindow = 6 * time.Hour
	missWindow      = 48 * time.Hour
	oomWindow       = 24 * time.Hour
	currentBuckets  = 6
)

// Score is one engine on one fixture at one threshold. Counts are of hourly runs.
type Score struct {
	Engine       string             `json:"engine"`
	Fixture      string             `json:"fixture"`
	Condition    forecast.Condition `json:"condition"`
	ThresholdPct float64            `json:"threshold_pct"`
	Runs         int                `json:"runs"`
	Weeks        float64            `json:"weeks"`

	Statuses  map[forecast.Status]int `json:"statuses"`
	Projected int                     `json:"projected"`
	High      int                     `json:"high"`
	// Each projected run is exactly one of these four.
	TrueBreach      int `json:"true_breach"`
	FalseProjection int `json:"false_projection"`
	// LateOrNear came within MinRise/2 of the threshold, or breached after the slack.
	LateOrNear int `json:"late_or_near"`
	// Unresolved ran out of recorded span before its slack ended.
	Unresolved int `json:"unresolved"`
	// Missed runs projected nothing, yet the threshold was reached within missWindow.
	Missed int `json:"missed"`
	// ETAErrors is |actual − ETA| / actual for each true breach, sorted.
	ETAErrors []float64 `json:"-"`
	ETAErrP50 float64   `json:"eta_err_p50"`

	// Changes counts alert state changes (none, MEDIUM, HIGH, BREACHED) between runs.
	Changes        int     `json:"changes"`
	ChangesPerWeek float64 `json:"changes_per_week"`
	// HighPages counts HIGH alerts opened, after the event layer's damping and cooldown.
	HighPages        int     `json:"high_pages"`
	HighPagesPerWeek float64 `json:"high_pages_per_week"`

	// OOMRuns are runs followed by an OOM kill within oomWindow (memory only), and
	// OOMWarned those that were projected or breached at the time.
	OOMRuns   int `json:"oom_runs"`
	OOMWarned int `json:"oom_warned"`
}

// finish derives the rates and the ETA median from the counts.
func (s *Score) finish() {
	if s.Weeks > 0 {
		s.ChangesPerWeek = float64(s.Changes) / s.Weeks
		s.HighPagesPerWeek = float64(s.HighPages) / s.Weeks
	}
	sort.Float64s(s.ETAErrors)
	if n := len(s.ETAErrors); n > 0 {
		s.ETAErrP50 = s.ETAErrors[n/2]
	}
}

// Run replays every engine over the fixture at each of its thresholds.
func Run(f Fixture, engines []Engine) []Score {
	thresholds := f.Meta.Thresholds
	if len(thresholds) == 0 {
		thresholds = Thresholds[f.Meta.Condition]
	}
	truth := newTruth(f)
	var out []Score
	for _, thr := range thresholds {
		for _, e := range engines {
			out = append(out, replay(f, e, thr, truth))
		}
	}
	return out
}

// truth is what the recorded series actually did: the engine's own hourly value
// series over the whole span, and its trailing 6-bucket mean, which is how the engine
// decides "breached".
type truth struct {
	at    []time.Time
	mean6 []float64
	oom   []observedOOM
	end   time.Time
}

type observedOOM struct {
	t time.Time
	n float64
}

func newTruth(f Fixture) truth {
	_, values := forecast.Replay(f.Request(0), f.Window(f.Meta.Start, f.Meta.End), f.Meta.End, forecast.Params{})
	tr := truth{end: f.Meta.End}
	for i := range values {
		lo := max(0, i-currentBuckets+1)
		sum := 0.0
		for _, p := range values[lo : i+1] {
			sum += p.V
		}
		tr.at = append(tr.at, values[i].T)
		tr.mean6 = append(tr.mean6, sum/float64(i+1-lo))
	}
	if p, ok := forecast.PresetFor(f.Meta.Condition); ok && p.OOMRestarts != "" {
		s := f.Series[string(p.OOMRestarts)]
		for i, ts := range s.Timestamps {
			tr.oom = append(tr.oom, observedOOM{time.Unix(ts, 0).UTC(), s.Values[i]})
		}
	}
	return tr
}

// firstAtOrAbove is when the 6h mean first reached thr after t, and the highest 6h
// mean after t.
func (tr truth) firstAtOrAbove(t time.Time, thr float64) (first time.Time, peak float64) {
	peak = math.Inf(-1)
	for i, at := range tr.at {
		if !at.After(t) {
			continue
		}
		if first.IsZero() && tr.mean6[i] >= thr {
			first = at
		}
		peak = max(peak, tr.mean6[i])
	}
	return first, peak
}

// oomWithin reports whether the container was OOM-killed in (t, t+w]. The key is
// restarts over the trailing 6h, so its samples from t+6h to t+w cover that window.
func (tr truth) oomWithin(t time.Time, w time.Duration) bool {
	for _, o := range tr.oom {
		if !o.t.Before(t.Add(6*time.Hour)) && !o.t.After(t.Add(w)) && o.n >= 0.5 {
			return true
		}
	}
	return false
}

func replay(f Fixture, e Engine, thr float64, tr truth) Score {
	history := e.History
	if history == 0 {
		history = defaultHistory
	}
	paramsOf := e.Params
	if paramsOf == nil {
		paramsOf = forecast.ConfiguredParams
	}
	params := paramsOf(f.Meta.Condition)
	run := e.Run
	if run == nil {
		run = func(req forecast.Request, series forecast.Series, end time.Time, p forecast.Params) forecast.Result {
			res, _ := forecast.Replay(req, series, end, p)
			return res
		}
	}

	s := Score{Engine: e.Name, Fixture: f.Name(), Condition: f.Meta.Condition, ThresholdPct: thr, Statuses: map[forecast.Status]int{}}
	sim := newEventSim()
	state := ""
	req := f.Request(thr)
	// Hourly, as the SLO run is, from the first end with a full window. Each run sees
	// only samples at or before its end, so nothing it is scored on leaks into it.
	first := f.Meta.Start.Add(defaultHistory)
	if t := first.Truncate(time.Hour); !t.Equal(first) {
		first = t.Add(time.Hour)
	}
	for end := first; !end.After(f.Meta.End); end = end.Add(time.Hour) {
		res := run(req, f.Window(end.Add(-history), end), end, params)
		s.Runs++
		s.Statuses[res.Status]++
		sim.apply(end, res)

		next := alertState(res, state)
		if s.Runs > 1 && next != state {
			s.Changes++
		}
		state = next
		s.score(res, end, thr, params, tr)
	}
	s.Weeks = float64(s.Runs) / (7 * 24)
	s.HighPages = sim.pages[forecast.LevelHigh]
	s.finish()
	return s
}

func (s *Score) score(res forecast.Result, end time.Time, thr float64, params forecast.Params, tr truth) {
	first, peak := tr.firstAtOrAbove(end, thr)
	switch res.Status {
	case forecast.StatusProjected:
		s.Projected++
		if res.Level == forecast.LevelHigh {
			s.High++
		}
		eta := 0.0
		if res.ETAHours != nil {
			eta = *res.ETAHours
		}
		slack := max(time.Duration(eta*etaSlack*float64(time.Hour)), minBreachWindow)
		switch {
		case !first.IsZero() && !first.After(end.Add(slack)):
			s.TrueBreach++
			actual := first.Sub(end).Hours()
			s.ETAErrors = append(s.ETAErrors, math.Abs(actual-eta)/max(actual, 1))
		case end.Add(slack).After(tr.end):
			s.Unresolved++
		case peak < thr-params.MinRisePct/2:
			s.FalseProjection++
		default:
			s.LateOrNear++
		}
	case forecast.StatusNotProjected, forecast.StatusInsufficientHistory:
		if !first.IsZero() && !first.After(end.Add(missWindow)) {
			s.Missed++
		}
	}
	if tr.oomWithin(end, oomWindow) {
		s.OOMRuns++
		if res.Status == forecast.StatusProjected || res.Status == forecast.StatusBreached {
			s.OOMWarned++
		}
	}
}

// alertState is what an on-call would see after the run: no alert, MEDIUM, HIGH or
// BREACHED. A failed run changes nothing, as in Sync.
func alertState(res forecast.Result, prev string) string {
	switch res.Status {
	case forecast.StatusError, forecast.StatusProviderUnsupported:
		return prev
	case forecast.StatusBreached:
		return string(forecast.LevelBreached)
	case forecast.StatusProjected:
		return string(res.Level)
	}
	return ""
}

// eventSim is forecast.Sync's alert lifecycle without a database: a clean run closes an
// alert only once its last projecting run is over 1.5 runs old, a close that says the
// workload is healthy or breached starts the re-fire cooldown, and a level change does
// not. It exists to count pages, the cost a false projection actually has.
type eventSim struct {
	open     map[forecast.Level]time.Time // level -> last confirming run
	cooldown map[forecast.Level]time.Time // level -> last close that starts a cooldown
	pages    map[forecast.Level]int
	coolFor  time.Duration
}

func newEventSim() *eventSim {
	return &eventSim{
		open: map[forecast.Level]time.Time{}, cooldown: map[forecast.Level]time.Time{}, pages: map[forecast.Level]int{},
		coolFor: time.Duration(config.Config.NBForecastRefireCooldownHours) * time.Hour,
	}
}

const (
	stableAfter     = 90 * time.Minute
	unverifiedAfter = 24 * time.Hour
)

func (e *eventSim) apply(now time.Time, res forecast.Result) {
	high, medium, breached := forecast.LevelHigh, forecast.LevelMedium, forecast.LevelBreached
	switch res.Status {
	case forecast.StatusError:
		// A failed run closes only what no run has confirmed for a day, with no cooldown.
		for _, l := range []forecast.Level{medium, high, breached} {
			if last, ok := e.open[l]; ok && !last.After(now.Add(-unverifiedAfter)) {
				delete(e.open, l)
			}
		}
	case forecast.StatusBreached:
		e.close(now, medium, true, false)
		e.close(now, high, true, false)
		e.raise(now, breached)
	case forecast.StatusProjected:
		e.close(now, breached, true, true)
		other := high
		if res.Level == high {
			other = medium
		}
		e.close(now, other, false, false)
		e.raise(now, res.Level)
	case forecast.StatusNotProjected:
		if res.RiseHolding {
			e.close(now, breached, true, true)
			return
		}
		for _, l := range []forecast.Level{medium, high, breached} {
			e.close(now, l, true, true)
		}
	case forecast.StatusInsufficientHistory:
		for _, l := range []forecast.Level{medium, high, breached} {
			e.close(now, l, false, true)
		}
	default:
		for _, l := range []forecast.Level{medium, high, breached} {
			e.close(now, l, true, true)
		}
	}
}

func (e *eventSim) raise(now time.Time, l forecast.Level) {
	if _, ok := e.open[l]; !ok {
		if at, ok := e.cooldown[l]; ok && now.Sub(at) < e.coolFor {
			return
		}
		e.pages[l]++
	}
	e.open[l] = now
}

func (e *eventSim) close(now time.Time, l forecast.Level, cools, stable bool) {
	last, ok := e.open[l]
	if !ok || (stable && last.After(now.Add(-stableAfter))) {
		return
	}
	delete(e.open, l)
	if cools {
		e.cooldown[l] = now
	}
}

// Total sums scores per condition, threshold and engine.
func Total(scores []Score) []Score {
	type key struct {
		engine string
		c      forecast.Condition
		thr    float64
	}
	byKey := map[key]*Score{}
	var order []key
	for _, s := range scores {
		k := key{s.Engine, s.Condition, s.ThresholdPct}
		t := byKey[k]
		if t == nil {
			t = &Score{Engine: s.Engine, Fixture: "TOTAL", Condition: s.Condition, ThresholdPct: s.ThresholdPct, Statuses: map[forecast.Status]int{}}
			byKey[k] = t
			order = append(order, k)
		}
		t.Runs += s.Runs
		t.Weeks += s.Weeks
		for st, n := range s.Statuses {
			t.Statuses[st] += n
		}
		t.Projected += s.Projected
		t.High += s.High
		t.TrueBreach += s.TrueBreach
		t.FalseProjection += s.FalseProjection
		t.LateOrNear += s.LateOrNear
		t.Unresolved += s.Unresolved
		t.Missed += s.Missed
		t.ETAErrors = append(t.ETAErrors, s.ETAErrors...)
		t.Changes += s.Changes
		t.HighPages += s.HighPages
		t.OOMRuns += s.OOMRuns
		t.OOMWarned += s.OOMWarned
	}
	// Stable, so the engines keep the order they were given in: the baseline first.
	sort.SliceStable(order, func(i, j int) bool {
		a, b := order[i], order[j]
		if a.c != b.c {
			return a.c < b.c
		}
		return a.thr < b.thr
	})
	out := make([]Score, 0, len(order))
	for _, k := range order {
		t := byKey[k]
		t.finish()
		out = append(out, *t)
	}
	return out
}

// Print writes scores as one aligned table.
func Print(w io.Writer, scores []Score) error {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', tabwriter.AlignRight)
	_, _ = fmt.Fprintln(tw, "fixture\tengine\tthr\truns\tproj\thigh\ttrue\tfalse\tlate/near\tunres\tmissed\tETA err p50\tchanges/wk\tHIGH pages/wk\tOOM warned\t")
	for _, s := range scores {
		oom := "-"
		if s.OOMRuns > 0 {
			oom = fmt.Sprintf("%d/%d", s.OOMWarned, s.OOMRuns)
		}
		eta := "-"
		if len(s.ETAErrors) > 0 {
			eta = fmt.Sprintf("%.0f%%", s.ETAErrP50*100)
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%g\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%s\t%.1f\t%.1f\t%s\t\n",
			strings.TrimSuffix(s.Fixture, ".json.gz"), s.Engine, s.ThresholdPct, s.Runs, s.Projected, s.High,
			s.TrueBreach, s.FalseProjection, s.LateOrNear, s.Unresolved, s.Missed, eta,
			s.ChangesPerWeek, s.HighPagesPerWeek, oom)
	}
	return tw.Flush()
}
