package opencostengine

import (
	"errors"
	"math"
	"testing"
	"time"

	"github.com/opencost/opencost/core/pkg/opencost"
)

var day0 = time.Date(2026, 10, 28, 0, 0, 0, 0, time.UTC)

func TestChunkWindows(t *testing.T) {
	at := func(d time.Duration) time.Time { return day0.Add(d) }
	cases := []struct {
		name       string
		start, end time.Time
		want       []time.Duration // chunk lengths
	}{
		{"aligned hours", at(0), at(3 * time.Hour), []time.Duration{time.Hour, time.Hour, time.Hour}},
		{"partial last hour", at(0), at(2*time.Hour + 30*time.Minute), []time.Duration{time.Hour, time.Hour, 30 * time.Minute}},
		// 2m past the hour is shorter than the 5m resolution, so it joins the last hour.
		{"tail shorter than resolution", at(0), at(2*time.Hour + 2*time.Minute), []time.Duration{time.Hour, time.Hour + 2*time.Minute}},
		{"shorter than one chunk", at(0), at(20 * time.Minute), []time.Duration{20 * time.Minute}},
		{"shorter than resolution", at(0), at(2 * time.Minute), []time.Duration{2 * time.Minute}},
		{"empty", at(time.Hour), at(time.Hour), nil},
		{"unaligned start", at(time.Second), at(2*time.Hour + time.Second), []time.Duration{time.Hour, time.Hour}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := chunkWindows(tc.start, tc.end, time.Hour, 5*time.Minute)
			if len(got) != len(tc.want) {
				t.Fatalf("got %d chunks %v, want %d", len(got), got, len(tc.want))
			}
			next := tc.start
			for i, w := range got {
				if !w.Start().Equal(next) {
					t.Fatalf("chunk %d starts %s, want %s (chunks must be contiguous)", i, w.Start(), next)
				}
				if w.Duration() != tc.want[i] {
					t.Fatalf("chunk %d is %s, want %s", i, w.Duration(), tc.want[i])
				}
				next = *w.End()
			}
			if len(got) > 0 && !next.Equal(tc.end) {
				t.Fatalf("chunks end at %s, want %s", next, tc.end)
			}
		})
	}
}

// hourlyCluster fakes a cluster's hourly computes: a long-running pod present in
// every hour, and a short-lived runner pod in each even hour only. Each call
// builds fresh allocations, as QueryAllocation does.
func hourlyCluster(calls *[]opencost.Window) allocationQuery {
	return func(w opencost.Window, step time.Duration) (*opencost.AllocationSetRange, error) {
		*calls = append(*calls, w)
		start, end := *w.Start(), *w.End()
		svc := opencost.NewMockUnitAllocation("ci/web", start, end.Sub(start), &opencost.AllocationProperties{
			Namespace: "ci", Pod: "web", Labels: map[string]string{"app": "web"},
			Annotations: map[string]string{"a": "b"}, NamespaceLabels: map[string]string{"team": "x"},
		})
		as := opencost.NewAllocationSet(start, end, svc)
		if start.Hour()%2 == 0 {
			runner := opencost.NewMockUnitAllocation("ci/runner-"+start.Format("15"), start, end.Sub(start),
				&opencost.AllocationProperties{Namespace: "ci", Pod: "runner-" + start.Format("15")})
			if err := as.Set(runner); err != nil {
				return nil, err
			}
		}
		return opencost.NewAllocationSetRange(as), nil
	}
}

func TestQueryAllocationChunkedMatchesUpstreamAccumulation(t *testing.T) {
	var calls []opencost.Window
	window := opencost.NewClosedWindow(day0, day0.Add(24*time.Hour))
	got, err := queryAllocationChunked(hourlyCluster(&calls), window, 24*time.Hour, time.Hour, 5*time.Minute, day0.Add(48*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(calls) != 24 {
		t.Fatalf("made %d computes, want 24 hourly ones", len(calls))
	}
	for _, c := range calls {
		if c.Duration() != time.Hour {
			t.Fatalf("computed a %s window, want 1h", c.Duration())
		}
	}

	// Upstream's own accumulation of the same 24 hourly sets.
	var ignore []opencost.Window
	query := hourlyCluster(&ignore)
	hourly := opencost.NewAllocationSetRange()
	for h := 0; h < 24; h++ {
		s := day0.Add(time.Duration(h) * time.Hour)
		part, _ := query(opencost.NewClosedWindow(s, s.Add(time.Hour)), time.Hour)
		hourly.Append(part.Allocations[0])
	}
	want, err := hourly.Accumulate(opencost.AccumulateOptionAll)
	if err != nil {
		t.Fatal(err)
	}

	if len(got.Allocations) != 1 {
		t.Fatalf("got %d sets, want 1", len(got.Allocations))
	}
	gs, ws := got.Allocations[0], want.Allocations[0]
	if !gs.Start().Equal(day0) || !gs.End().Equal(day0.Add(24*time.Hour)) {
		t.Fatalf("set window %s - %s, want the requested day", gs.Start(), gs.End())
	}
	if len(gs.Allocations) != len(ws.Allocations) || len(gs.Allocations) != 13 {
		t.Fatalf("got %d allocations, upstream %d, want 13 (web + 12 runners)", len(gs.Allocations), len(ws.Allocations))
	}
	for name, w := range ws.Allocations {
		g := gs.Allocations[name]
		if g == nil {
			t.Fatalf("missing %s", name)
		}
		if math.Abs(g.TotalCost()-w.TotalCost()) > 1e-9 || math.Abs(g.Minutes()-w.Minutes()) > 1e-9 ||
			math.Abs(g.CPUCoreRequestAverage-w.CPUCoreRequestAverage) > 1e-9 {
			t.Fatalf("%s: cost %v minutes %v cpuReqAvg %v, upstream %v %v %v", name,
				g.TotalCost(), g.Minutes(), g.CPUCoreRequestAverage, w.TotalCost(), w.Minutes(), w.CPUCoreRequestAverage)
		}
	}
	web := gs.Allocations["ci/web"]
	if web.TotalCost() == ws.Allocations["ci/runner-00"].TotalCost() {
		t.Fatal("long-running pod was not summed across hours")
	}
	p := web.Properties
	// Merging may leave empty maps behind; omitempty drops those from the JSON.
	if len(p.Labels)+len(p.Annotations)+len(p.NamespaceLabels)+len(p.NamespaceAnnotations) != 0 {
		t.Fatalf("labels/annotations kept: %+v", p)
	}
}

func TestQueryAllocationChunkedStopsAtNow(t *testing.T) {
	var calls []opencost.Window
	window := opencost.NewClosedWindow(day0, day0.Add(24*time.Hour))
	now := day0.Add(6*time.Hour + 30*time.Minute)
	got, err := queryAllocationChunked(hourlyCluster(&calls), window, 24*time.Hour, time.Hour, 5*time.Minute, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(calls) != 7 || !calls[6].End().Equal(now) {
		t.Fatalf("computes %v, want 6 full hours plus 06:00-06:30", calls)
	}
	// The set keeps upstream's [start, start+step) window even when computed to now.
	if !got.Allocations[0].End().Equal(day0.Add(24 * time.Hour)) {
		t.Fatalf("set ends %s, want end of day", got.Allocations[0].End())
	}
}

func TestQueryAllocationChunkedOneSetPerStep(t *testing.T) {
	var calls []opencost.Window
	window := opencost.NewClosedWindow(day0, day0.Add(3*24*time.Hour))
	got, err := queryAllocationChunked(hourlyCluster(&calls), window, 24*time.Hour, 6*time.Hour, 5*time.Minute, day0.Add(30*24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Allocations) != 3 || len(calls) != 12 {
		t.Fatalf("got %d sets from %d computes, want 3 daily sets from 12 6h computes", len(got.Allocations), len(calls))
	}
	for i, set := range got.Allocations {
		if !set.Start().Equal(day0.Add(time.Duration(i) * 24 * time.Hour)) {
			t.Fatalf("set %d starts %s", i, set.Start())
		}
	}
}

func TestComputeChunkEnv(t *testing.T) {
	for raw, want := range map[string]time.Duration{"": time.Hour, "30m": 30 * time.Minute, "garbage": time.Hour, "-1h": time.Hour, "0s": time.Hour} {
		t.Setenv("COST_COMPUTE_CHUNK", raw)
		if got := computeChunk(); got != want {
			t.Errorf("COST_COMPUTE_CHUNK=%q: got %s, want %s", raw, got, want)
		}
	}
}

func TestQueryAllocationChunkedRetriesAFailedChunk(t *testing.T) {
	saved := chunkRetryWaits
	chunkRetryWaits = []time.Duration{0, 0}
	defer func() { chunkRetryWaits = saved }()

	window := opencost.NewClosedWindow(day0, day0.Add(2*time.Hour))
	for _, tc := range []struct {
		failures int
		wantErr  bool
	}{{0, false}, {2, false}, {3, true}} {
		var calls []opencost.Window
		inner := hourlyCluster(&calls)
		failed := 0
		flaky := func(w opencost.Window, step time.Duration) (*opencost.AllocationSetRange, error) {
			// The second hour fails tc.failures times before it answers.
			if w.Start().Equal(day0.Add(time.Hour)) && failed < tc.failures {
				failed++
				return nil, errors.New("502 Bad Gateway")
			}
			return inner(w, step)
		}
		got, err := queryAllocationChunked(flaky, window, 2*time.Hour, time.Hour, 5*time.Minute, day0.Add(48*time.Hour))
		if (err != nil) != tc.wantErr {
			t.Fatalf("%d failures: err=%v, wantErr=%v", tc.failures, err, tc.wantErr)
		}
		oneHour := opencost.NewMockUnitAllocation("ci/web", day0, time.Hour, nil).TotalCost()
		if !tc.wantErr && math.Abs(got.Allocations[0].Allocations["ci/web"].TotalCost()-2*oneHour) > 1e-9 {
			t.Fatalf("%d failures: web cost %v, want both hours (%v)", tc.failures, got.Allocations[0].Allocations["ci/web"].TotalCost(), 2*oneHour)
		}
	}
}
