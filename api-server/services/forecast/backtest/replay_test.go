package backtest

import (
	"bytes"
	"math"
	"path/filepath"
	"testing"
	"time"

	"nudgebee/services/forecast"
	"nudgebee/services/observability"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var spanStart = time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)

// fixed is the engine under test with fixed guard rails, so no deployment config moves
// the expected answers.
var fixed = Engine{Name: "fixed", Params: func(forecast.Condition) forecast.Params {
	return forecast.Params{MinHours: 48, MinRisePct: 10, HighWithinHours: 48}
}}

// memoryFixture records hours of one container at 5m: RSS as a share of a 1024 MiB
// limit, given by ratio (0..1) at each hour, and oom restarts in the trailing 6h.
func memoryFixture(hours int, ratio func(h float64) float64, oom func(h float64) float64) Fixture {
	keys := map[observability.UtilisationKey]func(h float64) float64{
		observability.KeyContainerMemoryRSSLimitRatio:  ratio,
		observability.KeyContainerMemoryLimitPerPodMiB: func(float64) float64 { return 1024 },
		observability.KeyContainerMemoryRSSMiB:         func(h float64) float64 { return ratio(h) * 1024 },
		observability.KeyContainerRestartsLastOOM6h:    oom,
	}
	f := Fixture{
		Meta: Meta{Namespace: "shop", Workload: "orders", Kind: "deployment", Container: "api",
			Condition: forecast.ConditionMemorySaturation, Start: spanStart, End: spanStart.Add(time.Duration(hours) * time.Hour),
			StepSeconds: 300, Thresholds: []float64{80}},
		Series: map[string]Series{},
	}
	for key, fn := range keys {
		var s Series
		for t := f.Meta.Start; !t.After(f.Meta.End); t = t.Add(5 * time.Minute) {
			s.Timestamps = append(s.Timestamps, t.Unix())
			s.Values = append(s.Values, fn(t.Sub(f.Meta.Start).Hours()))
		}
		f.Series[string(key)] = s
	}
	return f
}

func noOOM(float64) float64 { return 0 }

// wobble is deterministic noise of about ±2 points with no trend.
func wobble(h float64) float64 {
	return 0.02*math.Sin(h*1.7) + 0.01*math.Sin(h*0.37)
}

func only(t *testing.T, scores []Score) Score {
	t.Helper()
	require.Len(t, scores, 1)
	return scores[0]
}

// A steady leak, 40% climbing 0.3 points an hour, crosses 80% at hour 133 and is
// OOM-killed at 100% (hour 200). Every projection comes true, early enough.
func TestRun_LeakIsATrueBreach(t *testing.T) {
	f := memoryFixture(240, func(h float64) float64 { return math.Min(0.40+0.003*h, 1) },
		func(h float64) float64 {
			if h >= 200 && h < 206 {
				return 1
			}
			return 0
		})
	s := only(t, Run(f, []Engine{fixed}))

	assert.Equal(t, 240-72+1, s.Runs, "hourly from the first full 72h window to the span end")
	assert.Positive(t, s.TrueBreach)
	assert.Zero(t, s.FalseProjection)
	assert.Zero(t, s.Missed)
	assert.Less(t, s.ETAErrP50, 0.25, "a straight leak's ETA is close")
	assert.Equal(t, 2, s.Changes, "MEDIUM -> HIGH -> BREACHED; the first run has nothing to change from")
	assert.Equal(t, 1, s.HighPages)
	require.Positive(t, s.OOMRuns, "the OOM kill is truth for the runs before it")
	assert.Equal(t, s.OOMRuns, s.OOMWarned, "and every one of them was warned or breached")
}

// The same climb stops at 61.6% and stays there: what was projected never happens.
func TestRun_ClimbThatStopsIsAFalseProjection(t *testing.T) {
	f := memoryFixture(240, func(h float64) float64 { return 0.40 + 0.003*math.Min(h, 72) }, noOOM)
	s := only(t, Run(f, []Engine{fixed}))

	assert.Positive(t, s.Projected)
	assert.Positive(t, s.FalseProjection)
	assert.Zero(t, s.TrueBreach)
	assert.Zero(t, s.Missed)
}

func TestRun_FlatWobbleProjectsNothing(t *testing.T) {
	f := memoryFixture(240, func(h float64) float64 { return 0.60 + wobble(h) }, noOOM)
	s := only(t, Run(f, []Engine{fixed}))

	assert.Zero(t, s.Projected)
	assert.Zero(t, s.Changes)
	assert.Zero(t, s.Missed)
	assert.Equal(t, s.Runs, s.Statuses[forecast.StatusNotProjected])
}

// A sudden jump to 90% at hour 150 cannot be forecast from the flat history before it:
// the runs in the 48h before it missed it. (The runs just after it project the step,
// issue #42060's second case, and those come true at once.)
func TestRun_JumpIsMissed(t *testing.T) {
	f := memoryFixture(240, func(h float64) float64 {
		if h >= 150 {
			return 0.90
		}
		return 0.50
	}, noOOM)
	s := only(t, Run(f, []Engine{fixed}))

	assert.Zero(t, s.FalseProjection)
	assert.InDelta(t, 48, s.Missed, 6, "the runs within 48h before the jump")
}

// Two engines on the same fixture are an A/B; the hook sees only what a run at its end
// could have fetched.
func TestRun_ComparesEnginesWithoutLookAhead(t *testing.T) {
	f := memoryFixture(240, func(h float64) float64 { return math.Min(0.40+0.003*h, 1) }, noOOM)
	var lookAhead int
	capped := Engine{Name: "cap24", Params: func(c forecast.Condition) forecast.Params {
		p := fixed.Params(c)
		p.MaxETAHours = 24
		return p
	}}
	hook := Engine{Name: "hook", Params: fixed.Params, History: 120 * time.Hour,
		Run: func(req forecast.Request, series forecast.Series, end time.Time, p forecast.Params) forecast.Result {
			for _, r := range series {
				for _, ts := range r.Payload[0].Timestamps {
					if ts > end.Unix() || ts < end.Add(-120*time.Hour).Unix() {
						lookAhead++
					}
				}
			}
			res, _ := forecast.Replay(req, series, end, p)
			return res
		}}
	scores := Run(f, []Engine{fixed, capped, hook})
	require.Len(t, scores, 3)
	assert.Less(t, scores[1].Projected, scores[0].Projected, "the 24h cap projects less of the same leak")
	assert.Zero(t, lookAhead)
	assert.Equal(t, 240-72+1, scores[2].Runs, "a longer history runs at the same hours")

	var out bytes.Buffer
	require.NoError(t, Print(&out, append(scores, Total(scores)...)))
	assert.Contains(t, out.String(), "cap24")
	assert.Contains(t, out.String(), "TOTAL")
}

// The event layer damps a single clean run, and a clean close starts the cooldown.
func TestEventSim_PagesLikeSync(t *testing.T) {
	e := newEventSim()
	e.coolFor = 24 * time.Hour
	at := func(h int) time.Time { return spanStart.Add(time.Duration(h) * time.Hour) }
	high := forecast.Result{Status: forecast.StatusProjected, Level: forecast.LevelHigh}
	medium := forecast.Result{Status: forecast.StatusProjected, Level: forecast.LevelMedium}
	clean := forecast.Result{Status: forecast.StatusNotProjected}

	e.apply(at(0), high)
	e.apply(at(1), clean)
	e.apply(at(2), high)
	assert.Equal(t, 1, e.pages[forecast.LevelHigh], "one clean run between two does not close the alert")
	e.apply(at(3), clean)
	e.apply(at(4), clean)
	e.apply(at(5), high)
	assert.Equal(t, 1, e.pages[forecast.LevelHigh], "closed clean, so it cools down")
	e.apply(at(6), medium)
	e.apply(at(7), high)
	assert.Equal(t, 1, e.pages[forecast.LevelMedium])
	e.apply(at(29), clean)
	e.apply(at(30), clean)
	e.apply(at(31), high)
	assert.Equal(t, 2, e.pages[forecast.LevelHigh], "after the cooldown it pages again")
}

// A failed run closes an alert only once no run has confirmed it for a day, and that
// close starts no cooldown.
func TestEventSim_ErrorsCloseOnlyAfterADay(t *testing.T) {
	e := newEventSim()
	e.coolFor = 24 * time.Hour
	at := func(h int) time.Time { return spanStart.Add(time.Duration(h) * time.Hour) }
	failed := forecast.Result{Status: forecast.StatusError}

	e.apply(at(0), forecast.Result{Status: forecast.StatusProjected, Level: forecast.LevelHigh})
	e.apply(at(23), failed)
	assert.Contains(t, e.open, forecast.LevelHigh)
	e.apply(at(24), failed)
	assert.NotContains(t, e.open, forecast.LevelHigh)
	e.apply(at(25), forecast.Result{Status: forecast.StatusProjected, Level: forecast.LevelHigh})
	assert.Equal(t, 2, e.pages[forecast.LevelHigh], "no cooldown after an unverified close")
}

func TestFixture_SaveLoadAndWindow(t *testing.T) {
	f := memoryFixture(100, func(float64) float64 { return 0.5 }, noOOM)
	path := filepath.Join(t.TempDir(), f.Name())
	require.NoError(t, Save(path, f))
	got, err := Load(path)
	require.NoError(t, err)
	assert.Equal(t, f, got)
	assert.Equal(t, "shop__orders__memory_saturation__api.json.gz", f.Name())

	w := got.Window(spanStart.Add(time.Hour), spanStart.Add(2*time.Hour))
	ts := w[string(observability.KeyContainerMemoryRSSMiB)].Payload[0].Timestamps
	require.Len(t, ts, 13, "both ends inclusive, as query_range is")
	assert.Equal(t, spanStart.Add(time.Hour).Unix(), ts[0])
}
