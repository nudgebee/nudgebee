package site24x7client

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// siteTime is the format of every Site24x7 report timestamp (2026-11-17T18:59:51+0530).
const siteTime = "2006-01-02T15:04:05-0700"

// Point is one sample.
type Point struct {
	At    time.Time
	Value float64
}

// Series is one chart line, oldest sample first.
type Series struct {
	Chart  string // the chart's own name, e.g. OverallCPUChart
	Title  string // what it measures, e.g. "CPU usage"
	Unit   string
	Points []Point
}

// knownChart says how to read one overall chart. Column is the 1-based value
// column: report rows are [time, v1, v2, …] and Site24x7 does not name the columns.
type knownChart struct {
	title  string
	unit   string
	column int
}

// knownCharts are the overall charts whose meaning is verified. Others (a URL
// monitor's response-time breakdown, whose six columns are unnamed) are skipped
// rather than guessed.
var knownCharts = map[string]knownChart{
	"OverallCPUChart":    {"CPU usage", "%", 1},
	"OverallMemoryChart": {"Memory usage", "%", 1},
	// Column 2 is used %, column 1 free %: on the trial, at 18:59 IST the row was
	// [86.41, 13.59] while the per-poll log's "Disk Used (%)" read 13.42 and the "/"
	// partition 18% used. The spike first read column 1 as used; it is not.
	"OverallDiskUtilization": {"Disk used", "%", 2},
}

// Performance reads a monitor's overall charts between start and end at raw (poll)
// resolution, in one call.
func (c *Client) Performance(ctx context.Context, monitorID string, start, end time.Time) ([]Series, error) {
	q := url.Values{
		"period":       {"50"}, // custom range
		"unit_of_time": {"1"},  // raw polls
		"start_date":   {start.UTC().Format(siteTime)},
		"end_date":     {end.UTC().Format(siteTime)},
	}
	var data struct {
		ChartData []map[string]json.RawMessage `json:"chart_data"`
	}
	if err := c.get(ctx, "/reports/performance/"+url.PathEscape(monitorID), q, &data); err != nil {
		return nil, err
	}
	return parsePerformance(data.ChartData), nil
}

// parsePerformance keeps the known overall charts. Each chart_data entry is
// {"<location>": {"<Chart>": {"chart_data": [[time, v…], …]}}}; per-child charts
// (CPU cores, partitions) arrive as lists instead and are not used.
func parsePerformance(entries []map[string]json.RawMessage) []Series {
	var out []Series
	for _, entry := range entries {
		for _, raw := range entry {
			var charts map[string]json.RawMessage
			if json.Unmarshal(raw, &charts) != nil {
				continue // a child list
			}
			for name, chartRaw := range charts {
				known, ok := knownCharts[name]
				if !ok {
					continue
				}
				var chart struct {
					ChartData [][]json.RawMessage `json:"chart_data"`
				}
				if json.Unmarshal(chartRaw, &chart) != nil {
					continue
				}
				s := Series{Chart: name, Title: known.title, Unit: known.unit}
				for _, row := range chart.ChartData {
					if len(row) <= known.column {
						continue
					}
					var ts string
					if json.Unmarshal(row[0], &ts) != nil {
						continue
					}
					at, err := time.Parse(siteTime, ts)
					if err != nil {
						continue
					}
					v, ok := number(row[known.column])
					if !ok {
						continue // Site24x7 sends "" for a missed poll
					}
					s.Points = append(s.Points, Point{At: at.UTC(), Value: v})
				}
				if len(s.Points) == 0 {
					continue
				}
				sort.Slice(s.Points, func(i, j int) bool { return s.Points[i].At.Before(s.Points[j].At) })
				out = append(out, s)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return chartOrder(out[i].Chart) < chartOrder(out[j].Chart) })
	return out
}

func chartOrder(name string) int {
	switch name {
	case "OverallCPUChart":
		return 0
	case "OverallMemoryChart":
		return 1
	default:
		return 2
	}
}

// number reads a sample. A missed poll arrives as "" or null and is no sample,
// not a zero; NaN and Inf are refused too (they cannot be stored or charted).
func number(raw json.RawMessage) (float64, bool) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return 0, false
	}
	var f float64
	if json.Unmarshal(raw, &f) != nil {
		var s string
		if json.Unmarshal(raw, &s) != nil || strings.TrimSpace(s) == "" {
			return 0, false
		}
		v, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
		if err != nil {
			return 0, false
		}
		f = v
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	return f, true
}

// Alarm is one entry of the alarms report: a down, trouble or critical period.
type Alarm struct {
	Start  time.Time
	End    time.Time // zero while ongoing
	Kind   string
	Reason string
}

// alarmKinds maps the report's type to words (Site24x7 status codes).
var alarmKinds = map[int]string{0: "down", 2: "trouble", 3: "critical", 5: "suspended", 7: "maintenance"}

// Alarms reads the monitor's alarms of the last 24 hours, newest first. The alarms
// report has downs and troubles; the outage report has downs only.
func (c *Client) Alarms(ctx context.Context, monitorID string) ([]Alarm, error) {
	var data struct {
		OutageDetails []struct {
			Outages []struct {
				Start  string          `json:"start_time"`
				End    string          `json:"end_time"`
				Type   json.RawMessage `json:"type"`
				Reason *string         `json:"reason"`
			} `json:"outages"`
		} `json:"outage_details"`
	}
	if err := c.get(ctx, "/reports/alarm/"+url.PathEscape(monitorID), url.Values{"period": {"1"}}, &data); err != nil {
		return nil, err
	}
	var out []Alarm
	for _, d := range data.OutageDetails {
		for _, o := range d.Outages {
			start, err := time.Parse(siteTime, o.Start)
			if err != nil {
				continue
			}
			a := Alarm{Start: start.UTC(), Kind: "alarm"}
			if end, err := time.Parse(siteTime, o.End); err == nil {
				a.End = end.UTC()
			}
			if t, ok := number(o.Type); ok {
				if k, ok := alarmKinds[int(t)]; ok {
					a.Kind = k
				} else {
					a.Kind = fmt.Sprintf("type %d", int(t))
				}
			}
			if o.Reason != nil {
				a.Reason = strings.TrimSpace(*o.Reason)
			}
			out = append(out, a)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Start.After(out[j].Start) })
	return out, nil
}
