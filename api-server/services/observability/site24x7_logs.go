package observability

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"nudgebee/services/integrations/site24x7client"
	"nudgebee/services/query"
	"nudgebee/services/security"
)

// Site24x7LogSource reads Site24x7 AppLogs (spec PR 4) for the VM Logs tab.
//
// AppLogs answers one log type per search, and answers three things with HTTP 200
// and no rows rather than an error: `not ( … )`, a second log type, and a field the
// type lacks. This source never sends any of them: negation is pushed down to its
// negated operator, each type is read by its own search and the rows merged by
// time, and each type's clause is folded first (a positive condition on a missing
// field is false, a negative one true). The source speaks canonical names;
// GetLabelMapping holds aliases only.
type Site24x7LogSource struct{}

const (
	s247LogsMaxTypes     = 4
	s247LogsMaxRows      = 1000
	s247LogsDefaultLimit = 100
	s247LogsMaxWindow    = 7 * 24 * time.Hour
	s247LogTypesTTL      = 10 * time.Minute
	s247ZoneTTL          = 24 * time.Hour
	s247LogValuesTTL     = 10 * time.Minute
	s247LogValuesWindow  = 24 * time.Hour
	s247PresenceTTL      = 2 * time.Minute
	s247LogTypeLabel     = "log_type"
)

// s247LogAliases are the alias names FetchLogs maps onto the source's canonical
// names before the source sees a clause.
var s247LogAliases = map[string]string{
	"content":  "message",
	"body":     "message",
	"_body":    "message",
	"log":      "message",
	"node":     "host",
	"hostname": "host",
	"level":    "severity",
}

// s247LogFields maps each canonical name to the fields that can carry it, by
// preference. Infrastructure Events name the machine `sourcename`.
var s247LogFields = map[string][]string{
	"message":  {"message"},
	"host":     {"host", "sourcename"},
	"app":      {"process"},
	"severity": {"severity"},
	"ip":       {"ipaddress"},
}

func (s *Site24x7LogSource) ProviderRef() providerRef {
	return providerRef{Provider: "site24x7", Source: "user"}
}

func (s *Site24x7LogSource) GetLabelMapping() map[string]string { return s247LogAliases }

// GetSupportedOperators lists what renders honestly. `_icontains` is CONTAINS,
// which matches whole words in any case; `_contains` is a case-sensitive LIKE over
// the first 100 characters. A case-insensitive substring does not exist in AppLogs,
// so `_ilike` is refused.
func (s *Site24x7LogSource) GetSupportedOperators() []string {
	return []string{
		string(query.Eq), string(query.Nq), string(query.In), string(query.NotIn),
		string(query.IContains), string(query.NIContains), string(query.Contains),
		string(query.Like), string(query.NLike),
	}
}

// RefusedLogFields are the canonical fields AppLogs has no field for.
func (s *Site24x7LogSource) RefusedLogFields() []string {
	return []string{"namespace", "pod", "container", "service", "cluster", "trace_id"}
}

// s247Tri is a folded condition: false, true, or an expression to send.
type s247Tri int

const (
	s247False s247Tri = iota
	s247True
	s247Expr
)

// s247Folded is one clause folded for one log type.
type s247Folded struct {
	tri  s247Tri
	expr string
}

var (
	s247FalseClause = s247Folded{tri: s247False}
	s247TrueClause  = s247Folded{tri: s247True}
)

// s247FieldFor is the field of t that carries a canonical (or native) name.
func s247FieldFor(t site24x7client.LogType, name string) (string, bool) {
	if canonical, ok := s247LogAliases[name]; ok {
		name = canonical
	}
	for _, f := range s247LogFields[name] {
		if t.Has(f) {
			return f, true
		}
	}
	// A native field typed by name (process, sourcename, eventtype, …).
	if _, canonical := s247LogFields[name]; !canonical && t.Has(name) {
		return name, true
	}
	return "", false
}

// s247Negative reports whether an operator matches rows that lack the field.
func s247Negative(op query.BinaryWhereClauseType) bool {
	switch op {
	case query.Nq, query.NotIn, query.NIContains, query.NLike:
		return true
	}
	return false
}

// s247Negate is the operator a `_not` pushes down to.
var s247Negate = map[query.BinaryWhereClauseType]query.BinaryWhereClauseType{
	query.Eq:         query.Nq,
	query.Nq:         query.Eq,
	query.In:         query.NotIn,
	query.NotIn:      query.In,
	query.IContains:  query.NIContains,
	query.NIContains: query.IContains,
}

// s247Quote renders one value as a quoted AppLogs string. Escaping is undocumented
// and the probe did not behave as escaping, so a quote or backslash is refused.
func s247Quote(v any) (string, error) {
	var s string
	switch x := v.(type) {
	case string:
		s = x
	case float64:
		s = strconv.FormatFloat(x, 'f', -1, 64)
	case int, int64, int32, bool:
		s = fmt.Sprint(x)
	default:
		return "", fmt.Errorf("Site24x7 AppLogs filters take text values; got %T", v)
	}
	if strings.ContainsAny(s, "\"\\") {
		return "", fmt.Errorf("Site24x7 AppLogs cannot filter on a value holding a quote or backslash: %q", s)
	}
	return `"` + s + `"`, nil
}

func s247Quotes(v any) ([]string, error) {
	var items []any
	switch x := v.(type) {
	case []any:
		items = x
	case []string:
		for _, s := range x {
			items = append(items, s)
		}
	default:
		items = []any{v}
	}
	out := make([]string, 0, len(items))
	for _, it := range items {
		q, err := s247Quote(it)
		if err != nil {
			return nil, err
		}
		out = append(out, q)
	}
	return out, nil
}

// s247Render renders one condition on a field the type has.
func s247Render(field string, op query.BinaryWhereClauseType, v any) (s247Folded, error) {
	single := func(tmpl string) (s247Folded, error) {
		q, err := s247Quote(v)
		if err != nil {
			return s247Folded{}, err
		}
		return s247Folded{tri: s247Expr, expr: fmt.Sprintf(tmpl, field, q)}, nil
	}
	switch op {
	case query.Eq:
		return single("%s=%s")
	case query.Nq:
		return single("%s!=%s")
	case query.IContains:
		return single("%s CONTAINS %s")
	case query.NIContains:
		return single("%s NOTCONTAINS %s")
	case query.In, query.NotIn:
		vals, err := s247Quotes(v)
		if err != nil {
			return s247Folded{}, err
		}
		if len(vals) == 0 {
			if op == query.In {
				return s247FalseClause, nil
			}
			return s247TrueClause, nil
		}
		fn := "in"
		if op == query.NotIn {
			fn = "notin"
		}
		return s247Folded{tri: s247Expr, expr: fmt.Sprintf("%s %s(%s)", field, fn, strings.Join(vals, ","))}, nil
	case query.Contains:
		raw, ok := v.(string)
		if !ok || strings.Contains(raw, "*") {
			return s247Folded{}, fmt.Errorf("Site24x7 AppLogs _contains takes text without *")
		}
		q, err := s247Quote("*" + raw + "*")
		if err != nil {
			return s247Folded{}, err
		}
		return s247Folded{tri: s247Expr, expr: field + " LIKE " + q}, nil
	case query.Like:
		raw, ok := v.(string)
		if !ok {
			return s247Folded{}, fmt.Errorf("Site24x7 AppLogs _like takes a text pattern")
		}
		q, err := s247Quote(strings.ReplaceAll(raw, "%", "*"))
		if err != nil {
			return s247Folded{}, err
		}
		return s247Folded{tri: s247Expr, expr: field + " LIKE " + q}, nil
	case query.NLike:
		// The Builder sends a "not icontains" chip as _nlike with the bare value.
		raw, ok := v.(string)
		if !ok || strings.ContainsAny(raw, "%*") {
			return s247Folded{}, errors.New("Site24x7 AppLogs has no NOT LIKE: use _nicontains (whole words, any case) instead of a _nlike pattern")
		}
		return single("%s NOTCONTAINS %s")
	case query.ILike:
		return s247Folded{}, errors.New("Site24x7 AppLogs has no case-insensitive substring match: use _icontains (whole words, any case) or _contains (case-sensitive, first 100 characters)")
	}
	return s247Folded{}, fmt.Errorf("Site24x7 AppLogs does not support the %s operator", op)
}

// s247Folder folds clauses for the log types of one connection. known holds every
// field some type has, so a field only one type carries is not "unknown" to another.
type s247Folder struct {
	known map[string]bool
}

// condition folds one condition for one type.
func (fo s247Folder) condition(t site24x7client.LogType, name string, op query.BinaryWhereClauseType, v any) (s247Folded, error) {
	if strings.TrimSpace(name) == s247LogTypeLabel {
		return s247LogTypeCondition(t, op, v)
	}
	field, ok := s247FieldFor(t, name)
	if !ok {
		if _, alias := s247LogAliases[name]; alias {
			name = s247LogAliases[name]
		}
		if _, canonical := s247LogFields[name]; !canonical && !fo.known[name] {
			return s247Folded{}, fmt.Errorf("Site24x7 AppLogs has no field %q", name)
		}
		// Site24x7 answers a missing field with no rows: decide here instead.
		if s247Negative(op) {
			return s247TrueClause, nil
		}
		return s247FalseClause, nil
	}
	return s247Render(field, op, v)
}

// s247LogTypeCondition evaluates log_type against the type itself.
func s247LogTypeCondition(t site24x7client.LogType, op query.BinaryWhereClauseType, v any) (s247Folded, error) {
	names := []string{}
	switch x := v.(type) {
	case string:
		names = append(names, x)
	case []any:
		for _, it := range x {
			names = append(names, fmt.Sprint(it))
		}
	case []string:
		names = x
	default:
		return s247Folded{}, errors.New("log_type takes a log type's display name")
	}
	match := false
	for _, n := range names {
		if strings.EqualFold(strings.TrimSpace(n), t.DisplayName) {
			match = true
		}
	}
	switch op {
	case query.Eq, query.In:
	case query.Nq, query.NotIn:
		match = !match
	default:
		return s247Folded{}, errors.New("log_type takes _eq, _in, _neq or _not_in")
	}
	if match {
		return s247TrueClause, nil
	}
	return s247FalseClause, nil
}

// fold folds a where clause for one type.
func (fo s247Folder) fold(t site24x7client.LogType, w query.QueryWhereClause) (s247Folded, error) {
	var parts []s247Folded
	// Binary conditions, in a stable order so the query text is deterministic.
	fields := make([]string, 0, len(w.Binary))
	for f := range w.Binary {
		fields = append(fields, f)
	}
	sort.Strings(fields)
	for _, f := range fields {
		ops := make([]string, 0, len(w.Binary[f]))
		for op := range w.Binary[f] {
			ops = append(ops, string(op))
		}
		sort.Strings(ops)
		for _, op := range ops {
			c, err := fo.condition(t, f, query.BinaryWhereClauseType(op), w.Binary[f][query.BinaryWhereClauseType(op)])
			if err != nil {
				return s247Folded{}, err
			}
			parts = append(parts, c)
		}
	}
	for _, sub := range w.And {
		c, err := fo.fold(t, sub)
		if err != nil {
			return s247Folded{}, err
		}
		parts = append(parts, c)
	}
	if len(w.Or) > 0 {
		var alts []s247Folded
		for _, sub := range w.Or {
			c, err := fo.fold(t, sub)
			if err != nil {
				return s247Folded{}, err
			}
			alts = append(alts, c)
		}
		parts = append(parts, s247Join(alts, "or"))
	}
	if w.Not != nil {
		c, err := fo.foldNot(t, *w.Not)
		if err != nil {
			return s247Folded{}, err
		}
		parts = append(parts, c)
	}
	return s247Join(parts, "and"), nil
}

// foldNot pushes a negation down to one negatable condition. AppLogs' own
// `not ( … )` answers with no rows, so anything else is refused.
func (fo s247Folder) foldNot(t site24x7client.LogType, w query.QueryWhereClause) (s247Folded, error) {
	if len(w.And) > 0 || len(w.Or) > 0 || w.Not != nil || len(w.Binary) != 1 {
		return s247Folded{}, errors.New("Site24x7 AppLogs cannot negate a group of conditions: negate each condition (!=, notin, NOTCONTAINS) instead")
	}
	for f, ops := range w.Binary {
		if len(ops) != 1 {
			return s247Folded{}, errors.New("Site24x7 AppLogs cannot negate a group of conditions: negate each condition instead")
		}
		for op, v := range ops {
			neg, ok := s247Negate[op]
			if !ok {
				return s247Folded{}, fmt.Errorf("Site24x7 AppLogs cannot negate %s; use _neq, _not_in or _nicontains", op)
			}
			return fo.condition(t, f, neg, v)
		}
	}
	return s247TrueClause, nil
}

// s247Join folds conditions with and/or.
func s247Join(parts []s247Folded, with string) s247Folded {
	var exprs []string
	for _, p := range parts {
		switch {
		case with == "and" && p.tri == s247False:
			return s247FalseClause
		case with == "or" && p.tri == s247True:
			return s247TrueClause
		case p.tri == s247Expr:
			exprs = append(exprs, p.expr)
		}
	}
	switch {
	case len(exprs) == 0 && with == "and":
		return s247TrueClause
	case len(exprs) == 0:
		return s247FalseClause
	case len(exprs) == 1:
		return s247Folded{tri: s247Expr, expr: exprs[0]}
	}
	return s247Folded{tri: s247Expr, expr: "(" + strings.Join(exprs, " "+with+" ") + ")"}
}

// s247TypeQuery is one log type's search.
type s247TypeQuery struct {
	Type  site24x7client.LogType
	Query string
}

// s247Plan renders the where clause into one search per log type whose clause
// does not fold to false. More than s247LogsMaxTypes is refused: there is no way
// to tell the reader a subset was read.
func s247Plan(types []site24x7client.LogType, w query.QueryWhereClause) ([]s247TypeQuery, error) {
	fo := s247Folder{known: map[string]bool{}}
	for _, t := range types {
		for _, f := range t.Fields {
			fo.known[f] = true
		}
	}
	var out []s247TypeQuery
	for _, t := range types {
		f, err := fo.fold(t, w)
		if err != nil {
			return nil, err
		}
		if f.tri == s247False {
			continue
		}
		q := `logtype="` + t.DisplayName + `"`
		if f.tri == s247Expr {
			q += " and " + f.expr
		}
		out = append(out, s247TypeQuery{Type: t, Query: q})
	}
	if len(out) == 0 {
		return nil, errors.New("no log type of this Site24x7 connection can match this filter (a field it names is in no log type, or log_type names none)")
	}
	if len(out) > s247LogsMaxTypes {
		names := make([]string, len(out))
		for i, q := range out {
			names[i] = q.Type.DisplayName
		}
		return nil, fmt.Errorf("this filter would read %d Site24x7 log types (%s); Site24x7 searches one log type per call, so pick at most %d with log_type", len(out), strings.Join(names, ", "), s247LogsMaxTypes)
	}
	return out, nil
}

// s247CodeHead is the one form a Code-mode query may start with: logtype="<name>",
// optionally followed by `and <conditions>`. Every other logtype operator (!=, in,
// notin, LIKE) selects several types or none, which AppLogs answers with no rows.
var s247CodeHead = regexp.MustCompile(`(?is)^logtype\s*=\s*"([^"\\]+)"(?:\s+and\s+(.+))?$`)

// s247ParseCodeQuery splits one Code-mode query into its log type and the rest.
func s247ParseCodeQuery(line string) (string, string, bool) {
	m := s247CodeHead.FindStringSubmatch(strings.TrimSpace(line))
	if m == nil {
		return "", "", false
	}
	return m[1], m[2], true
}

// s247CodeQueries checks Code-mode text: one or more lines, each one search starting
// with logtype="<name>", naming no other logtype and holding no bare `not` (which
// AppLogs answers with no rows).
func s247CodeQueries(text string) ([]string, error) {
	var out []string
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		_, rest, ok := s247ParseCodeQuery(line)
		if !ok {
			return nil, errors.New(`each Site24x7 AppLogs query must start with exactly one logtype="<log type>"; to read several, put one query per line`)
		}
		for _, w := range s247Words(rest) {
			lw := strings.ToLower(w)
			if lw == "not" {
				return nil, errors.New(`Site24x7 AppLogs answers "not ( … )" with no rows: negate each condition (!=, notin, NOTCONTAINS) instead`)
			}
			if strings.HasPrefix(lw, "logtype") {
				return nil, errors.New(`each Site24x7 AppLogs query names exactly one logtype; to read several, put one query per line`)
			}
		}
		out = append(out, line)
	}
	if len(out) == 0 {
		return nil, errors.New("the query is empty")
	}
	if len(out) > s247LogsMaxTypes {
		return nil, fmt.Errorf("at most %d Site24x7 AppLogs queries (one per log type) per request", s247LogsMaxTypes)
	}
	return out, nil
}

// s247Words splits a query into words outside quoted values (double or single).
func s247Words(q string) []string {
	var words []string
	var cur strings.Builder
	var quote rune
	flush := func() {
		if cur.Len() > 0 {
			words = append(words, cur.String())
			cur.Reset()
		}
	}
	for _, r := range q {
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
				cur.WriteString(`""`) // keep the token shape without its content
			}
		case r == '"' || r == '\'':
			quote = r
		case r == ' ' || r == '\t' || r == '(' || r == ')' || r == ',':
			flush()
		default:
			cur.WriteRune(r)
		}
	}
	flush()
	return words
}

// ---- Session reads -----------------------------------------------------------------

// logTypes is the connection's log types, cached 10 minutes.
func (s *s247Session) logTypes(ctx context.Context) ([]site24x7client.LogType, error) {
	key := s.keyPrefix() + ":logtypes"
	if v, ok := s247CacheLoad[[]site24x7client.LogType](key); ok {
		return v, nil
	}
	v, err := s.detached(ctx, key, func(c context.Context) (any, error) {
		if v, ok := s247CacheLoad[[]site24x7client.LogType](key); ok {
			return v, nil
		}
		types, err := s.api.LogTypes(c)
		if err != nil {
			return nil, s247LogsError(err)
		}
		s247CacheStore(key, types, s247LogTypesTTL)
		return types, nil
	})
	if err != nil {
		return nil, err
	}
	return v.([]site24x7client.LogType), nil
}

// zone is the Site24x7 account's time zone, which search paths are written in and
// only a search answer names. It is learned from a search over a window 40 to 14
// hours ago in UTC wall-clock time, in the past for every zone (an answer for a
// past window names the zone even when empty; one for a future window does not),
// and cached a day. Reads refuse rather than guess when it cannot be learned.
func (s *s247Session) zone(ctx context.Context) (*time.Location, error) {
	key := s.keyPrefix() + ":zone"
	name, ok := s247CacheLoad[string](key)
	if !ok {
		v, err := s.detached(ctx, key, func(c context.Context) (any, error) {
			if v, ok := s247CacheLoad[string](key); ok {
				return v, nil
			}
			now := s247Now().UTC()
			res, err := s.api.SearchLogs(c, `logtype="`+site24x7client.InfrastructureEvents+`"`,
				now.Add(-40*time.Hour).Format(site24x7client.AppLogTime), now.Add(-14*time.Hour).Format(site24x7client.AppLogTime), 1, 1, false)
			if err != nil {
				return nil, s247LogsError(err)
			}
			if res.TimeZone == "" {
				return nil, errors.New("could not learn the Site24x7 account's time zone: its AppLogs search did not name one")
			}
			s247CacheStore(key, res.TimeZone, s247ZoneTTL)
			return res.TimeZone, nil
		})
		if err != nil {
			return nil, err
		}
		name = v.(string)
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return nil, fmt.Errorf("could not use the Site24x7 account's time zone %q: %w", name, err)
	}
	return loc, nil
}

// search runs one search and applies the interactive breaker rules to a failure.
func (s *s247Session) search(ctx context.Context, q string, start, end time.Time, loc *time.Location, n int, asc bool) (site24x7client.LogSearch, error) {
	// The path takes whole seconds: the end is rounded up so the last second's rows
	// come back, and the filter below trims to the exact window.
	pathEnd := end.Truncate(time.Second)
	if pathEnd.Before(end) {
		pathEnd = pathEnd.Add(time.Second)
	}
	res, err := s.api.SearchLogs(ctx, q, start.In(loc).Format(site24x7client.AppLogTime), pathEnd.In(loc).Format(site24x7client.AppLogTime), 1, n, asc)
	if err != nil {
		s.note(err)
		return res, s247LogsError(err)
	}
	// Keep only rows inside the window: the path's wall-clock times are whole
	// seconds, the rows' epoch milliseconds are exact.
	kept := res.Rows[:0]
	for _, r := range res.Rows {
		if !r.At.Before(start) && !r.At.After(end) {
			kept = append(kept, r)
		}
	}
	res.Rows = kept
	return res, nil
}

// s247LogsError names the missing scope when Site24x7 refuses an AppLogs read.
func s247LogsError(err error) error {
	if errors.Is(err, site24x7client.ErrCredentials) {
		return fmt.Errorf("%w (%w)", errS247LogsScope, err)
	}
	return err
}

// ---- LogSource -----------------------------------------------------------------------

// s247LogWindow is the request's window: the last hour by default, at most 7 days.
func s247LogWindow(req FetchLogRequest) (time.Time, time.Time, error) {
	end := s247Now().UTC()
	if req.EndTime > 0 {
		end = time.UnixMilli(req.EndTime).UTC()
	}
	start := end.Add(-time.Hour)
	if req.StartTime > 0 {
		start = time.UnixMilli(req.StartTime).UTC()
	}
	if !start.Before(end) {
		return start, end, errors.New("the window's start must be before its end")
	}
	if end.Sub(start) > s247LogsMaxWindow {
		return start, end, errors.New("Site24x7 AppLogs reads at most 7 days per request; narrow the window")
	}
	return start, end, nil
}

func s247LogAsc(req FetchLogRequest) bool {
	for _, sf := range req.SortFields {
		switch strings.ToLower(sf.ColumnName) {
		case "timestamp", "time", "_zl_timestamp", "datetime":
			return strings.EqualFold(sf.Order, "asc")
		}
	}
	return false
}

// GetQuery renders the Builder clause: one search per line, one per log type.
func (s *Site24x7LogSource) GetQuery(ctx *security.RequestContext, req FetchLogRequest) (string, error) {
	sess, err := openS247LogsSession(ctx, req.AccountId)
	if err != nil {
		return "", err
	}
	types, err := sess.logTypes(ctx.GetContext())
	if err != nil {
		return "", err
	}
	plan, err := s247Plan(types, req.QueryRequest.Where)
	if err != nil {
		return "", err
	}
	lines := make([]string, len(plan))
	for i, p := range plan {
		lines[i] = p.Query
	}
	return strings.Join(lines, "\n"), nil
}

func (s *Site24x7LogSource) QueryLogs(ctx *security.RequestContext, req FetchLogRequest) ([]OutputLog, error) {
	logs, _, err := s.QueryLogsDetailed(ctx, req)
	return logs, err
}

// QueryLogsDetailed reads each log type for offset+limit rows, merges them by time
// and returns the requested page. Total is the sum of the types' matches.
func (s *Site24x7LogSource) QueryLogsDetailed(ctx *security.RequestContext, req FetchLogRequest) ([]OutputLog, LogQueryDetails, error) {
	start, end, err := s247LogWindow(req)
	if err != nil {
		return nil, LogQueryDetails{}, err
	}
	limit := req.Limit
	if limit <= 0 {
		limit = s247LogsDefaultLimit
	}
	offset := max(req.Offset, 0)
	if offset+limit > s247LogsMaxRows {
		return nil, LogQueryDetails{}, fmt.Errorf("Site24x7 AppLogs returns at most %d rows per search; offset+limit is %d", s247LogsMaxRows, offset+limit)
	}
	sess, err := openS247LogsSession(ctx, req.AccountId)
	if err != nil {
		return nil, LogQueryDetails{}, err
	}
	c := ctx.GetContext()

	var queries []string
	if strings.TrimSpace(req.Query) != "" {
		if queries, err = s247CodeQueries(req.Query); err != nil {
			return nil, LogQueryDetails{}, err
		}
	} else {
		types, err := sess.logTypes(c)
		if err != nil {
			return nil, LogQueryDetails{}, err
		}
		plan, err := s247Plan(types, req.QueryRequest.Where)
		if err != nil {
			return nil, LogQueryDetails{}, err
		}
		for _, p := range plan {
			queries = append(queries, p.Query)
		}
	}
	loc, err := sess.zone(c)
	if err != nil {
		return nil, LogQueryDetails{}, err
	}

	asc := s247LogAsc(req)
	type tagged struct {
		row     site24x7client.LogRow
		logType string
	}
	var rows []tagged
	var total, returned int64
	for _, q := range queries {
		res, err := sess.search(c, q, start, end, loc, offset+limit, asc)
		if err != nil {
			return nil, LogQueryDetails{}, err
		}
		lt := s247QueryLogType(q)
		for _, r := range res.Rows {
			rows = append(rows, tagged{row: r, logType: lt})
		}
		returned += int64(len(res.Rows))
		if res.Total > 0 {
			total += res.Total
		}
	}
	sort.SliceStable(rows, func(i, j int) bool {
		if asc {
			return rows[i].row.At.Before(rows[j].row.At)
		}
		return rows[i].row.At.After(rows[j].row.At)
	})
	if offset >= len(rows) {
		rows = nil
	} else {
		rows = rows[offset:min(len(rows), offset+limit)]
	}
	out := make([]OutputLog, 0, len(rows))
	for _, t := range rows {
		out = append(out, s247LogLine(t.row, t.logType))
	}
	return out, LogQueryDetails{Total: &total, TotalRelation: "eq", Returned: returned}, nil
}

// s247QueryLogType reads the log type a query names, with the same parser that
// checks Code-mode text, so a row's log_type is always the type it was read from.
func s247QueryLogType(q string) string {
	name, _, _ := s247ParseCodeQuery(q)
	return name
}

// s247LogLine is one row as a log line: `timestamp` RFC 3339 and labels.timestamp
// epoch nanoseconds, the contract every log card shares. Infrastructure Events name
// the machine `sourcename`; it is also returned as `host`.
func s247LogLine(r site24x7client.LogRow, logType string) OutputLog {
	labels := make(map[string]any, len(r.Fields)+3)
	for k, v := range r.Fields {
		if k != "message" {
			labels[k] = v
		}
	}
	if _, ok := labels["host"]; !ok {
		if src, ok := r.Fields["sourcename"]; ok {
			labels["host"] = src
		}
	}
	if p, ok := r.Fields["process"]; ok {
		labels["app"] = p
	}
	labels[s247LogTypeLabel] = logType
	labels["timestamp"] = r.At.UnixNano()
	return OutputLog{
		Timestamp: r.At.UTC().Format(time.RFC3339Nano),
		Message:   r.Fields["message"],
		Severity:  strings.ToLower(r.Fields["severity"]),
		Labels:    labels,
	}
}

// QueryLabels lists the canonical names some log type of the connection answers,
// plus log_type. No search is made.
func (s *Site24x7LogSource) QueryLabels(ctx *security.RequestContext, req FetchLogLabelRequest) ([]OutputLogLabel, error) {
	sess, err := openS247LogsSession(ctx, req.AccountId)
	if err != nil {
		return nil, err
	}
	types, err := sess.logTypes(ctx.GetContext())
	if err != nil {
		return nil, err
	}
	out := []OutputLogLabel{{Label: s247LogTypeLabel, Attributes: map[string]any{"dataType": "string"}}}
	names := make([]string, 0, len(s247LogFields))
	for name := range s247LogFields {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		for _, t := range types {
			if _, ok := s247FieldFor(t, name); ok {
				out = append(out, OutputLogLabel{Label: name, Attributes: map[string]any{"dataType": "string"}})
				break
			}
		}
	}
	return out, nil
}

// s247ActiveTypes are the custom types with the most collected bytes first, then
// Infrastructure Events; at most n.
func s247ActiveTypes(types []site24x7client.LogType, n int, includeBuiltIn bool) []site24x7client.LogType {
	var custom []site24x7client.LogType
	var builtIn []site24x7client.LogType
	for _, t := range types {
		if t.BuiltIn {
			builtIn = append(builtIn, t)
		} else {
			custom = append(custom, t)
		}
	}
	sort.SliceStable(custom, func(i, j int) bool { return custom[i].Usage > custom[j].Usage })
	out := custom
	if includeBuiltIn {
		out = append(out, builtIn...)
	}
	if len(out) > n {
		out = out[:n]
	}
	return out
}

// QueryLabelValues lists log_type from the type list, and other labels from the
// latest rows of the last 24 hours of each type that has the field (at most 4,
// most active first), cached 10 minutes. The request's own window is ignored; the
// Builder accepts typed values for anything not listed.
func (s *Site24x7LogSource) QueryLabelValues(ctx *security.RequestContext, req FetchLogLabelValuesRequest) ([]OutputLogLabelValue, error) {
	name := strings.TrimSpace(req.LabelName)
	if alias, ok := s247LogAliases[name]; ok {
		name = alias
	}
	if name == "message" {
		return []OutputLogLabelValue{}, nil
	}
	sess, err := openS247LogsSession(ctx, req.AccountId)
	if err != nil {
		return nil, err
	}
	c := ctx.GetContext()
	types, err := sess.logTypes(c)
	if err != nil {
		return nil, err
	}
	if name == s247LogTypeLabel {
		out := make([]OutputLogLabelValue, 0, len(types))
		for _, t := range types {
			out = append(out, OutputLogLabelValue{Value: t.DisplayName})
		}
		return out, nil
	}
	key := sess.keyPrefix() + ":logvalues:" + name
	if v, ok := s247CacheLoad[[]string](key); ok {
		return s247ValueList(v), nil
	}
	var having []site24x7client.LogType
	for _, t := range s247ActiveTypes(types, len(types), true) {
		if _, ok := s247FieldFor(t, name); ok {
			having = append(having, t)
		}
	}
	if len(having) > s247LogsMaxTypes {
		having = having[:s247LogsMaxTypes]
	}
	if len(having) == 0 {
		return []OutputLogLabelValue{}, nil
	}
	loc, err := sess.zone(c)
	if err != nil {
		return nil, err
	}
	end := s247Now().UTC()
	seen := map[string]bool{}
	var values []string
	for _, t := range having {
		res, err := sess.search(c, `logtype="`+t.DisplayName+`"`, end.Add(-s247LogValuesWindow), end, loc, s247LogsMaxRows, false)
		if err != nil {
			return nil, err
		}
		field, _ := s247FieldFor(t, name)
		for _, r := range res.Rows {
			if v := r.Fields[field]; v != "" && !seen[v] {
				seen[v] = true
				values = append(values, v)
			}
		}
	}
	sort.Strings(values)
	s247CacheStore(key, values, s247LogValuesTTL)
	return s247ValueList(values), nil
}

func s247ValueList(values []string) []OutputLogLabelValue {
	out := make([]OutputLogLabelValue, 0, len(values))
	for _, v := range values {
		out = append(out, OutputLogLabelValue{Value: v})
	}
	return out
}

// LogPresenceSource answers the VM logs status check with whether logs arrived,
// for a source whose labels say nothing about it.
type LogPresenceSource interface {
	HasRecentLogs(ctx *security.RequestContext, accountID string, since, until time.Time) (bool, error)
}

// HasRecentLogs reads the 4 most active custom log types (by collected bytes) for
// one row each over the window, cached 2 minutes. Infrastructure Events do not
// count: they exist whether or not AppLogs ships.
func (s *Site24x7LogSource) HasRecentLogs(ctx *security.RequestContext, accountID string, since, until time.Time) (bool, error) {
	sess, err := openS247LogsSession(ctx, accountID)
	if err != nil {
		return false, err
	}
	key := sess.keyPrefix() + ":presence"
	if v, ok := s247CacheLoad[bool](key); ok {
		return v, nil
	}
	c := ctx.GetContext()
	types, err := sess.logTypes(c)
	if err != nil {
		return false, err
	}
	loc, err := sess.zone(c)
	if err != nil {
		return false, err
	}
	found := false
	for _, t := range s247ActiveTypes(types, s247LogsMaxTypes, false) {
		res, err := sess.search(c, `logtype="`+t.DisplayName+`"`, since.UTC(), until.UTC(), loc, 1, false)
		if err != nil {
			return false, err
		}
		if len(res.Rows) > 0 {
			found = true
			break
		}
	}
	s247CacheStore(key, found, s247PresenceTTL)
	return found, nil
}
