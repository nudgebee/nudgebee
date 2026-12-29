package site24x7client

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// AppLogs search (spec PR 4). Verified on a live account, 2026-11-23:
//   - GET /applog/search/{start}/{end}/{from}-{to}/{asc|desc}?query=…
//   - start and end are "DD-MM-YYYY HH:mm:ss" in the Site24x7 account's time zone,
//     which only a search answer names ("timezone");
//   - from-to is 1-based; 1-1000 is served whole;
//   - a query starts with exactly one logtype="<display name>".

// AppLogTime is the layout of the search path's start and end.
const AppLogTime = "02-01-2006 15:04:05"

// InfrastructureEvents is the built-in log type every account has.
const InfrastructureEvents = "Infrastructure Events"

// infrastructureFields are the fields Infrastructure Events rows carry.
var infrastructureFields = []string{"message", "severity", "sourcename", "ipaddress", "monitorid", "eventtype", "layer"}

// LogType is one AppLogs log type: its display name (what a query names) and the
// fields its rows carry, lower-cased.
type LogType struct {
	DisplayName string
	Name        string
	Fields      []string
	BuiltIn     bool
	Usage       int64 // bytes collected (log_usage), to pick the most active types
}

// Has reports whether rows of this type carry field.
func (t LogType) Has(field string) bool {
	for _, f := range t.Fields {
		if f == field {
			return true
		}
	}
	return false
}

// patternField matches a $Name$ or $Name:type$ token of a log pattern.
var patternField = regexp.MustCompile(`\$([A-Za-z_][A-Za-z0-9_]*)(?::[^$]*)?\$`)

// patternFields reads the fields of a log type from its log_pattern list: every
// $Name$ token, lower-cased, as the search answers name them.
func patternFields(raw string) []string {
	var patterns []struct {
		Pattern string `json:"pattern"`
	}
	if json.Unmarshal([]byte(raw), &patterns) != nil {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for _, p := range patterns {
		for _, m := range patternField.FindAllStringSubmatch(p.Pattern, -1) {
			f := strings.ToLower(m[1])
			if f == "datetime" || seen[f] {
				continue
			}
			seen[f] = true
			out = append(out, f)
		}
	}
	return out
}

// LogTypes lists the account's log types: the custom ones from /applog/logtypes,
// then Infrastructure Events, which that list leaves out.
func (c *Client) LogTypes(ctx context.Context) ([]LogType, error) {
	var rows []struct {
		DisplayName string          `json:"display_name"`
		Name        string          `json:"logtype"`
		Pattern     json.RawMessage `json:"log_pattern"`
		Usage       json.RawMessage `json:"log_usage"`
	}
	if err := c.get(ctx, "/applog/logtypes", nil, &rows); err != nil {
		return nil, err
	}
	out := make([]LogType, 0, len(rows)+1)
	for _, r := range rows {
		name := strings.TrimSpace(r.DisplayName)
		// A query names the type in double quotes, and escaping is undocumented: a
		// name holding a quote or backslash could not be named safely, so it is left out.
		if name == "" || strings.ContainsAny(name, "\"\\") {
			continue
		}
		// log_pattern arrives as a JSON string holding a JSON list.
		var pattern string
		if json.Unmarshal(r.Pattern, &pattern) != nil {
			pattern = string(r.Pattern)
		}
		lt := LogType{DisplayName: name, Name: strings.TrimSpace(r.Name), Fields: patternFields(pattern)}
		if u, ok := number(r.Usage); ok {
			lt.Usage = int64(u)
		}
		out = append(out, lt)
	}
	out = append(out, LogType{DisplayName: InfrastructureEvents, Name: "s247oneindex", Fields: infrastructureFields, BuiltIn: true})
	return out, nil
}

// LogRow is one AppLogs search result.
type LogRow struct {
	At     time.Time
	Fields map[string]string // every non-metadata field, as text
}

// LogSearch is one search's answer.
type LogSearch struct {
	Rows     []LogRow
	Total    int64  // numFound; -1 when absent
	TimeZone string // the account's zone, as the answer names it; "" when absent
}

// SearchLogs runs one query between start and end (wall-clock times in the
// account's zone, already formatted with AppLogTime), returning rows from (1-based)
// through to, newest first unless asc.
func (c *Client) SearchLogs(ctx context.Context, query, start, end string, from, to int, asc bool) (LogSearch, error) {
	order := "desc"
	if asc {
		order = "asc"
	}
	if from < 1 || to < from {
		return LogSearch{}, fmt.Errorf("site24x7: bad AppLogs range %d-%d", from, to)
	}
	path := "/applog/search/" + url.PathEscape(start) + "/" + url.PathEscape(end) + "/" +
		strconv.Itoa(from) + "-" + strconv.Itoa(to) + "/" + order
	var data struct {
		TimeZone string                       `json:"timezone"`
		NumFound json.RawMessage              `json:"numFound"`
		Docs     []map[string]json.RawMessage `json:"docs"`
	}
	if err := c.get(ctx, path, url.Values{"query": {query}}, &data); err != nil {
		return LogSearch{}, err
	}
	out := LogSearch{TimeZone: strings.TrimSpace(data.TimeZone), Total: -1}
	if n, ok := number(data.NumFound); ok {
		out.Total = int64(n)
	}
	for _, doc := range data.Docs {
		ms, ok := number(doc["_zl_timestamp"])
		if !ok {
			continue // a row without its timestamp cannot be placed in the window
		}
		row := LogRow{At: time.UnixMilli(int64(ms)).UTC(), Fields: map[string]string{}}
		for k, raw := range doc {
			if strings.HasPrefix(k, "_z") || strings.HasPrefix(k, "s247") {
				continue // Site24x7's own metadata (_zl_*, _zlf_*, s247*)
			}
			if v := rawText(raw); v != "" {
				row.Fields[strings.ToLower(k)] = v
			}
		}
		out.Rows = append(out.Rows, row)
	}
	return out, nil
}

// rawText renders a field as text: strings as they are, numbers and other JSON as
// their JSON text. Lists and objects (configdata, tag ids) are kept as JSON.
func rawText(raw json.RawMessage) string {
	t := strings.TrimSpace(string(raw))
	if t == "" || t == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	return t
}
