package opencostengine

import (
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/opencost/opencost/core/pkg/log"
	"github.com/opencost/opencost/core/pkg/opencost"
	promenv "github.com/opencost/opencost/modules/prometheus-source/pkg/env"
)

// defaultComputeChunk is how much time one allocation compute covers.
//
// Peak memory of a compute is set by the pods that ran in its window: every pod
// becomes series in ~40 Prometheus results, a label map, and a pod record, all
// held until the compute ends. A cluster that runs CI on Kubernetes can start
// 100k+ pods a day, which in one day-long compute is several GiB. An hour of the
// same cluster is ~1/24 of that.
const defaultComputeChunk = time.Hour

// computeChunk reads COST_COMPUTE_CHUNK (a Go duration). An install can raise it
// to trade memory for fewer Prometheus queries, or lower it for a busier cluster.
func computeChunk() time.Duration {
	raw := strings.TrimSpace(os.Getenv("COST_COMPUTE_CHUNK"))
	if raw == "" {
		return defaultComputeChunk
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		log.Warnf("cost-server: ignoring COST_COMPUTE_CHUNK=%q, using %s", raw, defaultComputeChunk)
		return defaultComputeChunk
	}
	return d
}

// allocationQuery computes one AllocationSetRange for a window and step. In
// production it is the cluster's CostModel.QueryAllocation with the spend
// sync's options; tests pass a fake.
type allocationQuery func(window opencost.Window, step time.Duration) (*opencost.AllocationSetRange, error)

// queryAllocationChunked returns what query(window, step) would, but never asks
// it for more than one chunk of time at once.
//
// Sets are laid out as upstream's QueryAllocation lays them out: consecutive
// steps from the window's start, each [s, s+step). Each set is filled by
// computing its chunks one after another and inserting every chunk's
// allocations into it. Insert merges an allocation it already holds, the way
// upstream's own accumulation does, so a pod that ran all day becomes one
// allocation with the day's cost. Each chunk's query data is garbage once its
// allocations are inserted, so only one chunk's worth is alive at a time.
//
// Pod labels and annotations are dropped before insert. Nothing downstream
// reads them (the collector keys spend on namespace/pod), and on a long-lived
// pod they would otherwise be re-merged on every chunk.
func queryAllocationChunked(query allocationQuery, window opencost.Window, step, chunk, minChunk time.Duration, now time.Time) (*opencost.AllocationSetRange, error) {
	if window.IsOpen() || window.IsNegative() {
		return nil, fmt.Errorf("illegal window: %s", window)
	}
	if step <= 0 {
		return nil, fmt.Errorf("illegal step: %s", step)
	}
	asr := opencost.NewAllocationSetRange()
	for setStart := *window.Start(); window.End().After(setStart); setStart = setStart.Add(step) {
		setEnd := setStart.Add(step)
		set := opencost.NewAllocationSet(setStart, setEnd)
		// No point asking Prometheus about the future: the current day's set
		// is computed up to now and keeps its full [start, start+step) window,
		// as upstream's does.
		computeEnd := setEnd
		if computeEnd.After(now) {
			computeEnd = now
		}
		for _, c := range chunkWindows(setStart, computeEnd, chunk, minChunk) {
			part, err := queryWithRetry(query, c)
			if err != nil {
				return nil, fmt.Errorf("computing allocations for %s: %w", c, err)
			}
			for _, as := range part.Allocations {
				if as == nil {
					continue
				}
				for _, alloc := range as.Allocations {
					if alloc == nil {
						continue
					}
					dropLabels(alloc)
					if err := set.Insert(alloc); err != nil {
						return nil, fmt.Errorf("accumulating %s: %w", c, err)
					}
				}
			}
		}
		asr.Append(set)
	}
	return asr, nil
}

// chunkRetryWaits are the pauses before each retry of a failed chunk.
//
// A day is now 24 computes of ~40 Prometheus queries each through the relay, so
// one transient 5xx is far likelier to land somewhere in it than in the single
// compute it replaced, and any failure throws away the whole day until the
// next sync. A chunk is retried before the request gives up.
var chunkRetryWaits = []time.Duration{2 * time.Second, 10 * time.Second}

func queryWithRetry(query allocationQuery, c opencost.Window) (*opencost.AllocationSetRange, error) {
	part, err := query(c, c.Duration())
	for _, wait := range chunkRetryWaits {
		if err == nil {
			return part, nil
		}
		log.Warnf("cost-server: computing allocations for %s failed, retrying in %s: %s", c, wait, err)
		time.Sleep(wait)
		part, err = query(c, c.Duration())
	}
	return part, err
}

// chunkWindows splits [start, end) into consecutive windows of chunk length.
// A remainder shorter than minChunk joins the window before it: a compute
// shorter than one Prometheus resolution step has no samples to work from.
func chunkWindows(start, end time.Time, chunk, minChunk time.Duration) []opencost.Window {
	if !end.After(start) {
		return nil
	}
	var out []opencost.Window
	for s := start; end.After(s); {
		e := s.Add(chunk)
		if !e.Before(end) || end.Sub(e) < minChunk {
			e = end
		}
		out = append(out, opencost.NewClosedWindow(s, e))
		s = e
	}
	return out
}

func dropLabels(alloc *opencost.Allocation) {
	if alloc.Properties == nil {
		return
	}
	alloc.Properties.Labels = nil
	alloc.Properties.Annotations = nil
	alloc.Properties.NamespaceLabels = nil
	alloc.Properties.NamespaceAnnotations = nil
}

// queryResolution is the shortest window worth computing on its own.
func queryResolution() time.Duration {
	return promenv.GetPrometheusQueryResolution()
}
