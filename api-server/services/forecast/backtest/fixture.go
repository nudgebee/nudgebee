// Package backtest replays the forecast engine against series recorded from a real
// cluster and scores each run against what the same series did next. The exporter
// (./export) records the fixtures; backtest_test.go (build tag backtest) replays them.
// See README.md.
package backtest

import (
	"compress/gzip"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"nudgebee/services/forecast"
	"nudgebee/services/observability"
)

// Fixture is one workload (and, for memory, one container) under one condition, over
// the whole recorded span: exactly the series Evaluate fetches, at its 5m step.
type Fixture struct {
	Meta Meta `json:"meta"`
	// Series is keyed by utilisation key, as Evaluate's Series is.
	Series map[string]Series `json:"series"`
}

// Meta says what a fixture is and how it was recorded.
type Meta struct {
	Cluster   string             `json:"cluster,omitempty"`
	Namespace string             `json:"namespace"`
	Workload  string             `json:"workload"`
	Kind      string             `json:"kind"`
	Container string             `json:"container,omitempty"`
	Condition forecast.Condition `json:"condition"`
	Start     time.Time          `json:"start"`
	End       time.Time          `json:"end"`
	// StepSeconds is the sample step; Evaluate fetches at 300.
	StepSeconds int `json:"step_seconds"`
	// Pods are the pods the queries were scoped to; PodCount is their number.
	Pods     []string `json:"pods,omitempty"`
	PodCount int      `json:"pod_count"`
	// Discovery says how the workload and its pods were found.
	Discovery string `json:"discovery,omitempty"`
	// Thresholds, when set, replace the condition's default grid for this fixture: use
	// it for a workload whose configured SLO threshold is known.
	Thresholds []float64 `json:"thresholds,omitempty"`
	// Anonymised says namespace, workload, container and pod names are salted hashes.
	Anonymised bool      `json:"anonymised,omitempty"`
	ExportedAt time.Time `json:"exported_at"`
}

// Series is one recorded query: the PromQL that ran and its finite samples, in
// ascending time. Non-finite samples are dropped at export; hourly() skips them anyway.
type Series struct {
	Query      string    `json:"query"`
	Timestamps []int64   `json:"timestamps"`
	Values     []float64 `json:"values"`
}

// Name is the fixture's file name, without directory.
func (f Fixture) Name() string {
	var parts []string
	for _, p := range []string{f.Meta.Cluster, f.Meta.Namespace, f.Meta.Workload, string(f.Meta.Condition), f.Meta.Container} {
		if p != "" {
			parts = append(parts, safeName(p))
		}
	}
	return strings.Join(parts, "__") + ".json.gz"
}

func safeName(s string) string {
	out := []rune(s)
	for i, r := range out {
		ok := r == '-' || r == '_' || r == '.' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
		if !ok {
			out[i] = '_'
		}
	}
	return string(out)
}

// Request is the forecast request the fixture records, at threshold.
func (f Fixture) Request(threshold float64) forecast.Request {
	return forecast.Request{
		Namespace: f.Meta.Namespace, Name: f.Meta.Workload, Kind: f.Meta.Kind, Container: f.Meta.Container,
		Condition: f.Meta.Condition, ThresholdPct: threshold,
	}
}

// Window is the fixture's series with only the samples in [start, end], as the engine
// would have fetched them then. Slices share the fixture's arrays.
func (f Fixture) Window(start, end time.Time) forecast.Series {
	out := forecast.Series{}
	for key, s := range f.Series {
		lo := searchTS(s.Timestamps, start.Unix())
		hi := searchTS(s.Timestamps, end.Unix()+1)
		out[key] = observability.QueryResult{QueryKey: key, Query: s.Query, Payload: []observability.Result{{
			Timestamps: s.Timestamps[lo:hi], Values: s.Values[lo:hi],
		}}}
	}
	return out
}

// searchTS is the index of the first timestamp >= ts.
func searchTS(ts []int64, at int64) int {
	lo, hi := 0, len(ts)
	for lo < hi {
		mid := (lo + hi) / 2
		if ts[mid] < at {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo
}

// Save writes the fixture gzipped to path.
func Save(path string, f Fixture) (err error) {
	file, err := os.Create(path)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := file.Close(); err == nil {
			err = cerr
		}
	}()
	zw := gzip.NewWriter(file)
	if err := json.NewEncoder(zw).Encode(f); err != nil {
		return err
	}
	return zw.Close()
}

// Load reads a fixture written by Save.
func Load(path string) (Fixture, error) {
	var f Fixture
	file, err := os.Open(path)
	if err != nil {
		return f, err
	}
	defer func() { _ = file.Close() }()
	zr, err := gzip.NewReader(file)
	if err != nil {
		return f, fmt.Errorf("%s: %w", path, err)
	}
	defer func() { _ = zr.Close() }()
	if err := json.NewDecoder(zr).Decode(&f); err != nil {
		return f, fmt.Errorf("%s: %w", path, err)
	}
	for key, s := range f.Series {
		if len(s.Timestamps) != len(s.Values) {
			return f, fmt.Errorf("%s: series %s has %d timestamps and %d values", path, key, len(s.Timestamps), len(s.Values))
		}
	}
	return f, nil
}
