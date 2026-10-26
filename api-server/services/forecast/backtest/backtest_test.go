//go:build backtest

package backtest

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"nudgebee/services/forecast"

	"github.com/stretchr/testify/require"
)

// engines are replayed on every fixture; the first is the baseline. To A/B a gate, add
// it here as Params (a flag on forecast.Params) or as Run (a prototype outside the
// engine). The 7-day ETA cap is the horizon cap #42060 proposes.
var engines = []Engine{
	Today,
	{Name: "eta<=7d", Params: func(c forecast.Condition) forecast.Params {
		p := forecast.ConfiguredParams(c)
		p.MaxETAHours = 7 * 24
		return p
	}},
}

// TestBacktest replays every fixture in BACKTEST_FIXTURES (default testdata), prints a
// table per fixture and the totals, and writes BACKTEST_REPORT (default
// testdata/report.json). It skips when there are no fixtures.
func TestBacktest(t *testing.T) {
	dir := envOr("BACKTEST_FIXTURES", "testdata")
	paths, err := filepath.Glob(filepath.Join(dir, "*.json.gz"))
	require.NoError(t, err)
	if len(paths) == 0 {
		t.Skipf("no fixtures in %s; record some with ./export (see README.md)", dir)
	}

	var scores []Score
	for _, p := range paths {
		f, err := Load(p)
		require.NoError(t, err)
		scores = append(scores, Run(f, engines)...)
	}
	totals := Total(scores)

	require.NoError(t, Print(os.Stdout, scores))
	fmt.Println()
	require.NoError(t, Print(os.Stdout, totals))

	names := make([]string, len(engines))
	for i, e := range engines {
		names[i] = e.Name
	}
	report, err := json.MarshalIndent(map[string]any{
		"generated_at": time.Now().UTC(), "fixtures": len(paths), "engines": names,
		"thresholds": Thresholds, "scores": scores, "totals": totals,
	}, "", "  ")
	require.NoError(t, err)
	out := envOr("BACKTEST_REPORT", filepath.Join("testdata", "report.json"))
	require.NoError(t, os.WriteFile(out, report, 0o644))
	t.Logf("%d fixtures, report in %s", len(paths), out)
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
