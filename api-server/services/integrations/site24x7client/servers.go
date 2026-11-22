package site24x7client

import (
	"context"
	"encoding/json"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Monitor is one row of /monitors.
type Monitor struct {
	ID         string
	Name       string // display_name
	Type       string // SERVER, URL, …
	Hostname   string
	IP         string
	ServerType string // LINUX, WINDOWS, …
	State      int    // 5 = suspended
}

// MonitorTypeServer is the only type whose reports carry named series.
const MonitorTypeServer = "SERVER"

// Monitors lists every monitor the client can see.
func (c *Client) Monitors(ctx context.Context) ([]Monitor, error) {
	var rows []struct {
		ID         json.RawMessage `json:"monitor_id"`
		Name       string          `json:"display_name"`
		Type       string          `json:"type"`
		Hostname   string          `json:"hostname"`
		IP         string          `json:"ipaddress"`
		ServerType string          `json:"server_type"`
		State      json.RawMessage `json:"state"`
	}
	if err := c.get(ctx, "/monitors", nil, &rows); err != nil {
		return nil, err
	}
	out := make([]Monitor, 0, len(rows))
	for _, r := range rows {
		id := idText(r.ID)
		if id == "" {
			continue
		}
		m := Monitor{ID: id, Name: strings.TrimSpace(r.Name), Type: strings.ToUpper(strings.TrimSpace(r.Type)),
			Hostname: strings.TrimSpace(r.Hostname), IP: strings.TrimSpace(r.IP), ServerType: strings.TrimSpace(r.ServerType)}
		if v, ok := number(r.State); ok {
			m.State = int(v)
		}
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// idText reads a monitor id that Site24x7 sends as a string or a number. A number
// is decoded as text so ids above 2^53 keep every digit.
func idText(raw json.RawMessage) string {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return ""
	}
	if strings.HasPrefix(s, `"`) {
		var v string
		if json.Unmarshal(raw, &v) != nil {
			return ""
		}
		s = strings.TrimSpace(v)
	}
	if _, err := strconv.ParseUint(s, 10, 64); err != nil {
		return ""
	}
	return s
}

// ServerStatus is one server monitor's newest poll, from /current_status/type/SERVER.
// A suspended monitor carries no attributes and no poll time.
type ServerStatus struct {
	MonitorID  string
	Name       string
	Status     int
	LastPolled time.Time // zero when absent
	CPU        *float64  // %
	Memory     *float64  // %
	Disk       *float64  // %
}

// ServerStatuses reads every server monitor's newest attributes in one call.
// Verified on a live monitor: attributes [{attribute_key: cpu|mem|disk,
// attribute_value: 6.5, unit: "%"}] and last_polled_time.
func (c *Client) ServerStatuses(ctx context.Context) ([]ServerStatus, error) {
	var data struct {
		Monitors []struct {
			ID         json.RawMessage `json:"monitor_id"`
			Name       string          `json:"name"`
			Status     json.RawMessage `json:"status"`
			LastPolled string          `json:"last_polled_time"`
			Attributes []struct {
				Key   string          `json:"attribute_key"`
				Value json.RawMessage `json:"attribute_value"`
			} `json:"attributes"`
		} `json:"monitors"`
	}
	if err := c.get(ctx, "/current_status/type/SERVER", nil, &data); err != nil {
		return nil, err
	}
	out := make([]ServerStatus, 0, len(data.Monitors))
	for _, m := range data.Monitors {
		id := idText(m.ID)
		if id == "" {
			continue
		}
		s := ServerStatus{MonitorID: id, Name: strings.TrimSpace(m.Name)}
		if v, ok := number(m.Status); ok {
			s.Status = int(v)
		}
		if t, err := time.Parse(siteTime, m.LastPolled); err == nil {
			s.LastPolled = t.UTC()
		}
		for _, a := range m.Attributes {
			v, ok := number(a.Value)
			if !ok {
				continue
			}
			switch a.Key {
			case "cpu":
				s.CPU = &v
			case "mem":
				s.Memory = &v
			case "disk":
				s.Disk = &v
			}
		}
		out = append(out, s)
	}
	return out, nil
}

// Attribute is one named series of a server monitor's performance report: the
// table_data attribute name, the report_attribute family that returns it, and its
// title and unit as Site24x7 gives them.
type Attribute struct {
	Name            string
	ReportAttribute string
	Title           string
	Unit            string
}

// Attributes are the server attributes verified on a live monitor (2026-11-22).
// Each table_data series matched its chart for every row. Other families answer
// HTTP 500 ("Invalid data provided"), and URL monitors have no table_data.
var Attributes = []Attribute{
	{Name: "CPUUSEDPERCENT", ReportAttribute: "CPU", Title: "CPU Usage", Unit: "%"},
	{Name: "MEMUSEDPERCENT", ReportAttribute: "MEMORY", Title: "Memory Utilization", Unit: "%"},
	{Name: "DISKUSEDPERCENT", ReportAttribute: "DISK", Title: "Overall Disk Usage", Unit: "%"},
	{Name: "SYSTEMLOAD5", ReportAttribute: "SYSTEMLOAD", Title: "5 min Avg", Unit: "Load"},
	{Name: "BLOCKEDPROCESS", ReportAttribute: "PROCESS", Title: "Blocked Process", Unit: "Count"},
}

// AttributeFor finds a verified attribute by its name.
func AttributeFor(name string) (Attribute, bool) {
	for _, a := range Attributes {
		if a.Name == name {
			return a, true
		}
	}
	return Attribute{}, false
}

// Report resolutions (unit_of_time).
const (
	UnitRaw    = 1 // every poll; Site24x7 keeps 30 days
	UnitHourly = 2 // hourly averages, stamped at the account's local hour
)

// AttributeSeries reads one attribute of one server monitor between start and end
// from the report's table_data, which names the series itself. Rows are kept as
// Site24x7 sent them, oldest first: an exact duplicate (same time and value) is
// collapsed, and two rows sharing a time with different values are both kept in
// the order Site24x7 sent them.
func (c *Client) AttributeSeries(ctx context.Context, monitorID string, a Attribute, start, end time.Time, unit int) ([]Point, error) {
	q := url.Values{
		"period":           {"50"},
		"unit_of_time":     {strconv.Itoa(unit)},
		"start_date":       {start.UTC().Format(siteTime)},
		"end_date":         {end.UTC().Format(siteTime)},
		"report_attribute": {a.ReportAttribute},
	}
	var data struct {
		TableData map[string]json.RawMessage `json:"table_data"`
	}
	if err := c.get(ctx, "/reports/performance/"+url.PathEscape(monitorID), q, &data); err != nil {
		return nil, err
	}
	return tableSeries(data.TableData, a.Name), nil
}

// tableSeries reads table_data[location][name].chart_data: [[time, value], …].
// An entry that is not an object is skipped rather than failing the read.
func tableSeries(table map[string]json.RawMessage, name string) []Point {
	var out []Point
	locations := make([]string, 0, len(table))
	for loc := range table {
		locations = append(locations, loc)
	}
	sort.Strings(locations)
	for _, loc := range locations {
		var attrs map[string]json.RawMessage
		if json.Unmarshal(table[loc], &attrs) != nil {
			continue
		}
		raw, ok := attrs[name]
		if !ok {
			continue
		}
		var series struct {
			ChartData [][]json.RawMessage `json:"chart_data"`
		}
		if json.Unmarshal(raw, &series) != nil {
			continue
		}
		for _, row := range series.ChartData {
			if len(row) < 2 {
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
			v, ok := number(row[1])
			if !ok {
				continue // a missed poll is no sample, not a zero
			}
			out = append(out, Point{At: at.UTC(), Value: v})
		}
		break // one location ("0") per server monitor
	}
	return DedupePoints(out)
}

// DedupePoints sorts by time, keeping the order Site24x7 sent rows that share a
// time, and drops exact duplicates.
func DedupePoints(points []Point) []Point {
	sort.SliceStable(points, func(i, j int) bool { return points[i].At.Before(points[j].At) })
	out := points[:0]
	for _, p := range points {
		dup := false
		for k := len(out) - 1; k >= 0 && out[k].At.Equal(p.At); k-- {
			if out[k].Value == p.Value {
				dup = true
				break
			}
		}
		if !dup {
			out = append(out, p)
		}
	}
	return out
}
