package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// promClient speaks the Prometheus HTTP API, which VictoriaMetrics serves too. Queries
// are POSTed: a workload's pod list makes them too long for a URL.
type promClient struct {
	base string
	http *http.Client
}

type promSeries struct {
	Metric map[string]string
	Times  []int64
	Values []float64
}

func (c promClient) query(ctx context.Context, q string, at time.Time) ([]promSeries, error) {
	return c.do(ctx, "/api/v1/query", url.Values{"query": {q}, "time": {unix(at)}})
}

func (c promClient) queryRange(ctx context.Context, q string, start, end time.Time, step time.Duration) ([]promSeries, error) {
	return c.do(ctx, "/api/v1/query_range", url.Values{
		"query": {q}, "start": {unix(start)}, "end": {unix(end)}, "step": {strconv.Itoa(int(step.Seconds()))},
	})
}

func unix(t time.Time) string { return strconv.FormatInt(t.Unix(), 10) }

func (c promClient) do(ctx context.Context, path string, form url.Values) ([]promSeries, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(c.base, "/")+path, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	var out struct {
		Status string `json:"status"`
		Error  string `json:"error"`
		Data   struct {
			ResultType string `json:"resultType"`
			Result     []struct {
				Metric map[string]string `json:"metric"`
				Value  []any             `json:"value"`
				Values [][]any           `json:"values"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("%s: HTTP %d: %.200s", path, resp.StatusCode, body)
	}
	if out.Status != "success" {
		return nil, fmt.Errorf("%s: %s", path, out.Error)
	}
	series := make([]promSeries, 0, len(out.Data.Result))
	for _, r := range out.Data.Result {
		s := promSeries{Metric: r.Metric}
		pairs := r.Values
		if r.Value != nil {
			pairs = [][]any{r.Value}
		}
		for _, p := range pairs {
			ts, v, ok := sample(p)
			// NaN and ±Inf would not survive JSON, and the engine skips them anyway.
			if ok && !math.IsNaN(v) && !math.IsInf(v, 0) {
				s.Times, s.Values = append(s.Times, ts), append(s.Values, v)
			}
		}
		series = append(series, s)
	}
	return series, nil
}

// sample reads one [<unix seconds>, "<value>"] pair.
func sample(p []any) (int64, float64, bool) {
	if len(p) != 2 {
		return 0, 0, false
	}
	ts, ok := p[0].(float64)
	if !ok {
		return 0, 0, false
	}
	raw, ok := p[1].(string)
	if !ok {
		return 0, 0, false
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return 0, 0, false
	}
	return int64(math.Round(ts)), v, true
}
