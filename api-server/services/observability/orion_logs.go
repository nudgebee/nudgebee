package observability

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"nudgebee/services/common"
	"nudgebee/services/eventrule/playbooks"
	"nudgebee/services/integrations"
	"nudgebee/services/integrations/core"
	"nudgebee/services/integrations/orionclient"
	"nudgebee/services/query"
	"nudgebee/services/security"
)

// OrionLogSource reads SolarWinds Platform (Orion) Log Analyzer lines (#44100): the
// account's default log provider when that is an Orion integration. It serves the
// VM Logs tab, the logs agent and the logs API like any other source, and alerts
// through the `logs` action (PlaybookQueryGenerator).
//
// Log Analyzer keeps lines only for nodes with log monitoring turned on, in
// Orion.OLM.LogEntry, one row per line: no pod, namespace or container, so those
// fields are refused rather than stripped (RefusedLogFields).
//
// Every statement runs on the customer's own SolarWinds SQL Server, and our client
// timeout does not stop a query running there. So the limits are on what is sent:
// a bounded window, a bounded row count, and a message search only when something
// else narrows it (orionLogsCheckCost). Values are always bound as SWQL parameters.
type OrionLogSource struct{}

const (
	orionLogsDefaultLimit = 100
	orionLogsMaxRows      = 1000
	orionLogsDefaultRange = time.Hour
	// A window across every machine is at most orionLogsMaxWideRange; filtered to
	// machines, orionLogsMaxNodeRange.
	orionLogsMaxWideRange = 24 * time.Hour
	orionLogsMaxNodeRange = 7 * 24 * time.Hour
	// A message search with nothing else narrowing it is allowed only over this.
	orionLogsMaxSearchRange   = 6 * time.Hour
	orionLogsStatementTimeout = 30 * time.Second
)

// Provider-space fields and the SWQL expression each reads. DateTime is when the
// Orion server received the line (UTC); MessageDateTime is not the device clock
// (a line stamped three hours earlier was stored with the same value), so it is
// not offered.
var orionLogFields = map[string]struct {
	expr     string
	dataType string
}{
	"DateTime":  {"e.DateTime", query.LabelTypeTimestamp},
	"Message":   {"e.Message", query.LabelTypeString},
	"Level":     {"e.Level", query.LabelTypeString},
	"Caption":   {"n.Caption", query.LabelTypeString},
	"IPAddress": {"n.IPAddress", query.LabelTypeString},
	"LogType":   {"e.LogType.DisplayName", query.LabelTypeString},
	"NodeID":    {"e.NodeID", query.LabelTypeNumber},
}

// orionLogLabelMapping maps the canonical names (and a few natural ones) onto
// orionLogFields.
var orionLogLabelMapping = map[string]string{
	"message":   "Message",
	"body":      "Message",
	"_body":     "Message",
	"content":   "Message",
	"level":     "Level",
	"severity":  "Level",
	"node":      "Caption",
	"host":      "Caption",
	"hostname":  "Caption",
	"ip":        "IPAddress",
	"log_type":  "LogType",
	"node_id":   "NodeID",
	"timestamp": "DateTime",
}

// orionLogNodeFields narrow a query to machines.
var orionLogNodeFields = map[string]bool{"Caption": true, "IPAddress": true, "NodeID": true}

// orionLogTimeLayout keeps the fraction of a second: Log Analyzer stores DateTime
// to 100 ns, and lines often share a second, so a bound cut to whole seconds
// (the metrics layout) moves a ">= 19:16:46.5" filter or a window's end onto the
// wrong lines.
const orionLogTimeLayout = "2006-01-02T15:04:05.0000000Z"

const orionLogsSelect = `e.DateTime, e.Level, e.Message, n.Caption, n.IPAddress, e.LogType.DisplayName AS LogType, e.NodeID ` +
	`FROM Orion.OLM.LogEntry e JOIN Orion.Nodes n ON n.NodeID = e.NodeID ` +
	`WHERE e.DateTime >= @start AND e.DateTime <= @end`

func (s *OrionLogSource) ProviderRef() providerRef {
	return providerRef{Provider: "orion", Source: "user"}
}

func (s *OrionLogSource) GetLabelMapping() map[string]string { return orionLogLabelMapping }

func (s *OrionLogSource) GetSupportedOperators() []string {
	return []string{
		string(query.Eq), string(query.Nq), string(query.In), string(query.NotIn),
		string(query.Contains), string(query.IContains), string(query.NIContains),
		string(query.Like), string(query.ILike), string(query.NLike), string(query.IsNull),
		string(query.Gt), string(query.Gte), string(query.Lt), string(query.Lte),
	}
}

// RefusedLogFields are the canonical fields Log Analyzer has no column for. They
// are refused with an error, never stripped: a stripped `pod = x` returns every
// machine's lines as if they were that pod's.
func (s *OrionLogSource) RefusedLogFields() []string {
	return []string{"namespace", "pod", "container", "app", "service", "cluster", "trace_id"}
}

func (s *OrionLogSource) QueryLabels(_ *security.RequestContext, _ FetchLogLabelRequest) ([]OutputLogLabel, error) {
	names := make([]string, 0, len(orionLogFields))
	for name := range orionLogFields {
		names = append(names, name)
	}
	sort.Strings(names)
	labels := make([]OutputLogLabel, 0, len(names))
	for _, name := range names {
		labels = append(labels, OutputLogLabel{Label: name, Attributes: map[string]any{"dataType": orionLogFields[name].dataType}})
	}
	return labels, nil
}

// orionLogValueQueries list a field's values from the small tables only: never a
// DISTINCT over Orion.OLM.LogEntry, which on a real install is the big one.
var orionLogValueQueries = map[string]string{
	// Only log-monitored machines: a machine missing here has no lines, and that is
	// how the picker tells the user why.
	"Caption":   `SELECT DISTINCT n.Caption AS v FROM Orion.OLM.Nodes o JOIN Orion.Nodes n ON n.NodeID = o.NodeID`,
	"IPAddress": `SELECT DISTINCT n.IPAddress AS v FROM Orion.OLM.Nodes o JOIN Orion.Nodes n ON n.NodeID = o.NodeID`,
	"NodeID":    `SELECT DISTINCT o.NodeID AS v FROM Orion.OLM.Nodes o`,
	"LogType":   `SELECT DisplayName AS v FROM Orion.OLM.LogEntryType`,
}

// orionLogLevels are Log Analyzer's levels (syslog <11>/<12>/<14> arrive as
// Error/Warning/Informational).
var orionLogLevels = []string{"Emergency", "Alert", "Critical", "Error", "Warning", "Notice", "Informational", "Debug"}

func (s *OrionLogSource) QueryLabelValues(ctx *security.RequestContext, req FetchLogLabelValuesRequest) ([]OutputLogLabelValue, error) {
	field := req.LabelName
	if mapped, ok := orionLogLabelMapping[field]; ok {
		field = mapped
	}
	if field == "Level" {
		out := make([]OutputLogLabelValue, 0, len(orionLogLevels))
		for _, l := range orionLogLevels {
			out = append(out, OutputLogLabelValue{Value: l})
		}
		return out, nil
	}
	stmt, ok := orionLogValueQueries[field]
	if !ok {
		return []OutputLogLabelValue{}, nil
	}
	cfg, err := orionLogsConfig(ctx, req.AccountId)
	if err != nil {
		return nil, err
	}
	callCtx, cancel := context.WithTimeout(ctx.GetContext(), orionLogsStatementTimeout)
	defer cancel()
	rows, err := cfg.Query(callCtx, stmt, nil)
	if err != nil {
		return nil, err
	}
	out := make([]OutputLogLabelValue, 0, len(rows))
	for _, row := range rows {
		if v := orionLabel(row["v"]); v != "" {
			out = append(out, OutputLogLabelValue{Value: v})
		}
	}
	return out, nil
}

// GetQuery shows the Builder query with its values written in, so the statement
// that seeds the Code editor runs as typed; QueryLogs still sends that same
// statement with its values bound (orionLogStatement).
func (s *OrionLogSource) GetQuery(_ *security.RequestContext, req FetchLogRequest) (string, error) {
	stmt, params, err := buildOrionLogQuery(req)
	if err != nil {
		return "", err
	}
	return orionInlineValues(stmt, params), nil
}

// orionInlineValues writes the builder's @pN values into the statement as SWQL
// literals: a number bare, text quoted with ' doubled. @start and @end stay bound.
func orionInlineValues(stmt string, params map[string]any) string {
	// One pass, so a value that itself reads "@p0" is never rewritten.
	return orionParamRef.ReplaceAllStringFunc(stmt, func(ref string) string {
		v, ok := params[ref[1:]]
		if !ok {
			return ref
		}
		if n, isInt := v.(int64); isInt {
			return strconv.FormatInt(n, 10)
		}
		return "'" + strings.ReplaceAll(fmt.Sprint(v), "'", "''") + "'"
	})
}

var orionParamRef = regexp.MustCompile(`@p\d+\b`)

func (s *OrionLogSource) QueryLogs(ctx *security.RequestContext, req FetchLogRequest) ([]OutputLog, error) {
	stmt, params, err := orionLogStatement(req)
	if err != nil {
		return nil, err
	}
	cfg, err := orionLogsConfig(ctx, req.AccountId)
	if err != nil {
		return nil, err
	}
	callCtx, cancel := context.WithTimeout(ctx.GetContext(), orionLogsStatementTimeout)
	defer cancel()
	rows, err := cfg.Query(callCtx, stmt, params)
	if err != nil {
		var qe *orionclient.QueryError
		if errors.As(err, &qe) && qe.EntityMissing() {
			return nil, errors.New("SolarWinds Log Analyzer is not installed on this SolarWinds Platform server, so it holds no logs")
		}
		return nil, err
	}
	return orionLogRows(rows)
}

func orionLogsConfig(ctx *security.RequestContext, accountID string) (orionclient.Config, error) {
	cfg, err := orionLogsConfigFn(ctx, accountID)
	if err != nil {
		return cfg, err
	}
	cfg.Timeout = orionLogsStatementTimeout
	return cfg, nil
}

// orionLogsConfigFn is a seam so tests need no database.
var orionLogsConfigFn = func(ctx *security.RequestContext, accountID string) (orionclient.Config, error) {
	return integrations.GetOrionConfigFor(ctx, accountID, core.DefaultLogProvider)
}

// ---- Statements ---------------------------------------------------------------

// orionLogWindow is the request's window, 1 hour back from now when it has none.
func orionLogWindow(req FetchLogRequest, now time.Time) (time.Time, time.Time) {
	end := now
	if req.EndTime > 0 {
		end = time.UnixMilli(req.EndTime)
	}
	start := end.Add(-orionLogsDefaultRange)
	if req.StartTime > 0 {
		start = time.UnixMilli(req.StartTime)
	}
	return start.UTC(), end.UTC()
}

// orionLogStatement is what QueryLogs sends. The logs tab hands back the
// statement GetQuery built for a Builder query, which is rebuilt here to get its
// parameters; any other text is a statement typed in Code mode (or generated for
// an alert), and runs as written within orionCheckTypedStatement's rules.
func orionLogStatement(req FetchLogRequest) (string, map[string]any, error) {
	stmt, params, err := buildOrionLogQuery(req)
	typed := strings.TrimSuffix(strings.TrimSpace(req.Query), ";")
	if typed == "" || (err == nil && typed == orionInlineValues(stmt, params)) {
		return stmt, params, err
	}
	start, end := orionLogWindow(req, orionLogsNow())
	if err := orionCheckTypedStatement(typed, end.Sub(start)); err != nil {
		return "", nil, err
	}
	return typed, map[string]any{"start": orionLogTimeLow(start), "end": orionLogTimeHigh(end)}, nil
}

var (
	orionTopClause = regexp.MustCompile(`(?i)\bselect\s+(?:distinct\s+)?top\s+(\d+)\b`)
	orionWithRows  = regexp.MustCompile(`(?i)\bwith\s+rows\s+(\d+)\s+to\s+(\d+)\b`)
)

// orionCheckTypedStatement holds a typed statement to part of what a built one
// keeps: the request's window through @start and @end, at most orionLogsMaxRows
// rows through TOP or WITH ROWS, and a window of at most orionLogsMaxNodeRange.
// It does not apply the across-every-machine or message-search limits, which need
// the filter's meaning, not its text.
//
// It is a guard against accidents, not a boundary: it reads the text with comments
// and string literals removed, but a statement written to get past it (a TOP in a
// subquery, "OR 1=1" after the window) will. Whoever can type here can also type
// any SWQL into the Orion metrics Code tab; what bounds both is the credential
// check in orionclient and the SolarWinds account the integration uses.
func orionCheckTypedStatement(stmt string, window time.Duration) error {
	stmt = orionStripCommentsAndStrings(stmt)
	lower := strings.ToLower(stmt)
	if !strings.Contains(lower, "@start") || !strings.Contains(lower, "@end") {
		return errors.New("a SolarWinds Platform log query must limit its time with @start and @end " +
			"(for example WHERE e.DateTime >= @start AND e.DateTime <= @end); they are bound to the selected time range")
	}
	rows := -1
	if m := orionTopClause.FindStringSubmatch(stmt); m != nil {
		rows, _ = strconv.Atoi(m[1])
	} else if m := orionWithRows.FindStringSubmatch(stmt); m != nil {
		from, _ := strconv.Atoi(m[1])
		to, _ := strconv.Atoi(m[2])
		rows = to - from + 1
	}
	if rows < 0 || rows > orionLogsMaxRows {
		return fmt.Errorf("a SolarWinds Platform log query must return at most %d rows: add TOP n (n ≤ %d) or WITH ROWS a TO b", orionLogsMaxRows, orionLogsMaxRows)
	}
	if window > orionLogsMaxNodeRange {
		return fmt.Errorf("the time range is %s; a SolarWinds Platform log query covers at most %s", orionDuration(window), orionDuration(orionLogsMaxNodeRange))
	}
	return nil
}

// orionStripCommentsAndStrings blanks out -- and /* */ comments and '...' literals
// (” escapes included), so a word inside them does not count as SWQL.
func orionStripCommentsAndStrings(stmt string) string {
	var b strings.Builder
	for i := 0; i < len(stmt); i++ {
		switch {
		case strings.HasPrefix(stmt[i:], "--"):
			for i < len(stmt) && stmt[i] != '\n' {
				i++
			}
			b.WriteByte(' ')
		case strings.HasPrefix(stmt[i:], "/*"):
			end := strings.Index(stmt[i+2:], "*/")
			if end < 0 {
				return b.String()
			}
			i += end + 3
			b.WriteByte(' ')
		case stmt[i] == '\'':
			i++
			for i < len(stmt) {
				if stmt[i] == '\'' {
					if i+1 < len(stmt) && stmt[i+1] == '\'' {
						i += 2
						continue
					}
					break
				}
				i++
			}
			b.WriteString("''")
		default:
			b.WriteByte(stmt[i])
		}
	}
	return b.String()
}

// buildOrionLogQuery renders a Builder request. Field names arrive in provider
// space (prepareLogRequestWhere has mapped them).
func buildOrionLogQuery(req FetchLogRequest) (string, map[string]any, error) {
	start, end := orionLogWindow(req, orionLogsNow())
	if !start.Before(end) {
		return "", nil, errors.New("the time range is empty: its start is not before its end")
	}
	b := &orionWhereBuilder{params: map[string]any{
		// Both edges include their millisecond (timeComparison says why).
		"start": orionLogTimeLow(start),
		"end":   orionLogTimeHigh(end),
	}}
	clause, err := b.where(req.QueryRequest.Where)
	if err != nil {
		return "", nil, err
	}
	if err := orionLogsCheckCost(req.QueryRequest.Where, end.Sub(start)); err != nil {
		return "", nil, err
	}

	limit := req.Limit
	if limit <= 0 {
		limit = orionLogsDefaultLimit
	}
	limit = min(limit, orionLogsMaxRows)
	order := "DESC"
	for _, f := range req.SortFields {
		if strings.EqualFold(f.ColumnName, "DateTime") || strings.EqualFold(f.ColumnName, "timestamp") {
			if strings.EqualFold(f.Order, "asc") {
				order = "ASC"
			}
		}
	}

	var sb strings.Builder
	if req.Offset > 0 {
		sb.WriteString("SELECT ")
	} else {
		fmt.Fprintf(&sb, "SELECT TOP %d ", limit)
	}
	sb.WriteString(orionLogsSelect)
	if clause != "" {
		sb.WriteString(" AND " + clause)
	}
	sb.WriteString(" ORDER BY e.DateTime " + order)
	if req.Offset > 0 {
		fmt.Fprintf(&sb, " WITH ROWS %d TO %d", req.Offset+1, req.Offset+limit)
	}
	return sb.String(), b.params, nil
}

// orionLogsCheckCost refuses what would scan the customer's log table without
// bound: a window over orionLogsMaxWideRange across every machine (or over
// orionLogsMaxNodeRange at all), and a message search over orionLogsMaxSearchRange
// with neither a machine nor a level to narrow it.
func orionLogsCheckCost(where query.QueryWhereClause, window time.Duration) error {
	byNode := orionNarrowedBy(where, func(f string) bool { return orionLogNodeFields[f] })
	if window > orionLogsMaxNodeRange {
		return fmt.Errorf("the time range is %s; SolarWinds Platform logs can be read at most %s at a time", orionDuration(window), orionDuration(orionLogsMaxNodeRange))
	}
	if window > orionLogsMaxWideRange && !byNode {
		return fmt.Errorf("the time range is %s; across every machine SolarWinds Platform logs can be read at most %s at a time — filter on a node, ip or node_id to read up to %s",
			orionDuration(window), orionDuration(orionLogsMaxWideRange), orionDuration(orionLogsMaxNodeRange))
	}
	if window > orionLogsMaxSearchRange && orionSearchesMessage(where) && !byNode &&
		!orionNarrowedBy(where, func(f string) bool { return f == "Level" }) {
		return fmt.Errorf("searching the message over %s needs a node, ip, node_id or level filter as well, or a range of %s or less: "+
			"the search runs on the SolarWinds server's database", orionDuration(window), orionDuration(orionLogsMaxSearchRange))
	}
	return nil
}

// orionNarrowedBy reports whether every row the clause admits must match an
// equality (or IN) on a field accepted by isField: a top-level or AND-ed _eq/_in,
// not one under _or or _not.
func orionNarrowedBy(where query.QueryWhereClause, isField func(string) bool) bool {
	for field, ops := range where.Binary {
		if !isField(field) {
			continue
		}
		if _, ok := ops[query.Eq]; ok {
			return true
		}
		if _, ok := ops[query.In]; ok {
			return true
		}
	}
	for _, c := range where.And {
		if orionNarrowedBy(c, isField) {
			return true
		}
	}
	return false
}

// orionSearchesMessage reports a filter on the message. Any comparison counts,
// not only LIKE: the column has no index, so finding a page of matches scans the
// window whatever the operator. Only "is (not) null" is cheap enough to leave out.
func orionSearchesMessage(where query.QueryWhereClause) bool {
	for field, ops := range where.Binary {
		if field != "Message" {
			continue
		}
		for op := range ops {
			if op != query.IsNull {
				return true
			}
		}
	}
	for _, group := range [][]query.QueryWhereClause{where.And, where.Or} {
		for _, c := range group {
			if orionSearchesMessage(c) {
				return true
			}
		}
	}
	return where.Not != nil && orionSearchesMessage(*where.Not)
}

// orionDuration says a range the way a person reads it: "24 hours", "7 days",
// "4 days 4 hours", "6h30m".
func orionDuration(d time.Duration) string {
	plural := func(n int, unit string) string {
		if n == 1 {
			return "1 " + unit
		}
		return fmt.Sprintf("%d %ss", n, unit)
	}
	if d >= 24*time.Hour {
		days, hours := int(d/(24*time.Hour)), int((d%(24*time.Hour)).Round(time.Hour)/time.Hour)
		if hours == 24 {
			days, hours = days+1, 0
		}
		if days == 1 && hours == 0 {
			return "24 hours"
		}
		if hours == 0 {
			return plural(days, "day")
		}
		return plural(days, "day") + " " + plural(hours, "hour")
	}
	if d >= time.Hour {
		d = d.Round(time.Minute)
		h, m := int(d/time.Hour), int((d%time.Hour)/time.Minute)
		if m == 0 {
			return fmt.Sprintf("%dh", h)
		}
		return fmt.Sprintf("%dh%dm", h, m)
	}
	return d.Round(time.Second).String()
}

// orionWhereBuilder renders a where clause with every value bound as @pN.
type orionWhereBuilder struct {
	params map[string]any
	n      int
}

func (b *orionWhereBuilder) bind(v any) string {
	name := fmt.Sprintf("p%d", b.n)
	b.n++
	b.params[name] = v
	return "@" + name
}

func (b *orionWhereBuilder) where(w query.QueryWhereClause) (string, error) {
	var parts []string
	fields := make([]string, 0, len(w.Binary))
	for f := range w.Binary {
		fields = append(fields, f)
	}
	sort.Strings(fields) // deterministic statement text, so GetQuery's text matches QueryLogs'
	for _, field := range fields {
		ops := w.Binary[field]
		names := make([]string, 0, len(ops))
		for op := range ops {
			names = append(names, string(op))
		}
		sort.Strings(names)
		for _, op := range names {
			part, err := b.binary(field, query.BinaryWhereClauseType(op), ops[query.BinaryWhereClauseType(op)])
			if err != nil {
				return "", err
			}
			parts = append(parts, part)
		}
	}
	for _, group := range []struct {
		clauses []query.QueryWhereClause
		joiner  string
	}{{w.And, " AND "}, {w.Or, " OR "}} {
		var sub []string
		for _, c := range group.clauses {
			part, err := b.where(c)
			if err != nil {
				return "", err
			}
			if part != "" {
				sub = append(sub, part)
			}
		}
		switch len(sub) {
		case 0:
		case 1:
			parts = append(parts, sub[0])
		default:
			parts = append(parts, "("+strings.Join(sub, group.joiner)+")")
		}
	}
	if w.Not != nil {
		part, err := b.where(*w.Not)
		if err != nil {
			return "", err
		}
		if part != "" {
			parts = append(parts, "NOT ("+part+")")
		}
	}
	switch len(parts) {
	case 0:
		return "", nil
	case 1:
		return parts[0], nil
	}
	return "(" + strings.Join(parts, " AND ") + ")", nil
}

func (b *orionWhereBuilder) binary(field string, op query.BinaryWhereClauseType, val any) (string, error) {
	f, ok := orionLogFields[field]
	if !ok {
		return "", fmt.Errorf("SolarWinds Platform logs cannot filter on %q; the fields are node, ip, node_id, level, log_type and message", field)
	}
	col := f.expr
	if field == "DateTime" {
		if clause, ok, err := b.timeComparison(col, op, val); ok || err != nil {
			return clause, err
		}
	}
	value := func() (any, error) { return orionLogValue(field, val) }
	switch op {
	case query.Eq, query.Nq, query.Gt, query.Gte, query.Lt, query.Lte:
		v, err := value()
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("%s %s %s", col, orionComparison[op], b.bind(v)), nil
	case query.In, query.NotIn:
		items := orionList(val)
		if len(items) == 0 {
			// Nothing is IN an empty set; everything is NOT IN it.
			if op == query.NotIn {
				return "1 = 1", nil
			}
			return "1 = 0", nil
		}
		bound := make([]string, 0, len(items))
		for _, item := range items {
			v, err := orionLogValue(field, item)
			if err != nil {
				return "", err
			}
			bound = append(bound, b.bind(v))
		}
		keyword := "IN"
		if op == query.NotIn {
			keyword = "NOT IN"
		}
		return fmt.Sprintf("%s %s (%s)", col, keyword, strings.Join(bound, ", ")), nil
	case query.Contains, query.IContains:
		return fmt.Sprintf("%s LIKE %s", col, b.bind("%"+orionLikeLiteral(fmt.Sprint(val))+"%")), nil
	case query.NIContains:
		return fmt.Sprintf("%s NOT LIKE %s", col, b.bind("%"+orionLikeLiteral(fmt.Sprint(val))+"%")), nil
	case query.Like, query.ILike:
		// SolarWinds' database compares case-insensitively, so ILIKE is LIKE.
		return fmt.Sprintf("%s LIKE %s", col, b.bind(fmt.Sprint(val))), nil
	case query.NLike:
		return fmt.Sprintf("%s NOT LIKE %s", col, b.bind(fmt.Sprint(val))), nil
	case query.IsNull:
		switch strings.ToLower(fmt.Sprint(val)) {
		case "true", "":
			return col + " IS NULL", nil
		case "false":
			return col + " IS NOT NULL", nil
		}
		return "", fmt.Errorf("_is_null takes true or false, not %q", fmt.Sprint(val))
	}
	return "", fmt.Errorf("SolarWinds Platform logs do not support the %s operator", op)
}

// orionLikeLiteral makes text match itself inside a LIKE pattern: a contains
// filter's value is text, so its % and _ are not wildcards. SWQL has no ESCAPE
// clause (a syntax error on 2026.4.0), but the pattern reaches SQL Server, where
// a character in brackets is literal. The _like operators keep their wildcards.
func orionLikeLiteral(s string) string {
	return orionLikeEscaper.Replace(s)
}

var orionLikeEscaper = strings.NewReplacer("[", "[[]", "%", "[%]", "_", "[_]")

// timeComparison renders a comparison on DateTime to the millisecond: the
// precision the API takes and the log table shows. Log Analyzer stores a line's
// time a fraction of a microsecond below the value it returns (a line shown as
// 19:16:45.8300000 does not match ">= 19:16:45.8300000Z" but does match
// ">= 19:16:45.8299999Z", seen on 2026.4.0), so comparing to the shown value
// drops that line from ">=" and keeps it in "<". Lower bounds move down half a
// millisecond, upper bounds up, and "=" is that millisecond.
func (b *orionWhereBuilder) timeComparison(col string, op query.BinaryWhereClauseType, val any) (string, bool, error) {
	switch op {
	case query.Eq, query.Nq, query.Gt, query.Gte, query.Lt, query.Lte:
	default:
		return "", false, nil
	}
	t, err := orionLogTimeValue(val)
	if err != nil {
		return "", true, err
	}
	lo, hi := orionLogTimeLow(t), orionLogTimeHigh(t)
	switch op {
	case query.Gte, query.Lt:
		return fmt.Sprintf("%s %s %s", col, orionComparison[op], b.bind(lo)), true, nil
	case query.Gt, query.Lte:
		return fmt.Sprintf("%s %s %s", col, orionComparison[op], b.bind(hi)), true, nil
	case query.Eq:
		return fmt.Sprintf("(%s >= %s AND %s < %s)", col, b.bind(lo), col, b.bind(hi)), true, nil
	}
	return fmt.Sprintf("(%s < %s OR %s >= %s)", col, b.bind(lo), col, b.bind(hi)), true, nil
}

// orionLogTimeLow and orionLogTimeHigh are a time's millisecond as bounds, for
// the reason timeComparison gives.
func orionLogTimeLow(t time.Time) string {
	return t.Add(-500 * time.Microsecond).UTC().Format(orionLogTimeLayout)
}

func orionLogTimeHigh(t time.Time) string {
	return t.Add(500 * time.Microsecond).UTC().Format(orionLogTimeLayout)
}

var orionComparison = map[query.BinaryWhereClauseType]string{
	query.Eq: "=", query.Nq: "<>", query.Gt: ">", query.Gte: ">=", query.Lt: "<", query.Lte: "<=",
}

// orionLogValue types a value for its field: a whole number for NodeID, a UTC
// time for DateTime (the logs agent bounds time with RFC 3339 strings), text
// otherwise.
func orionLogValue(field string, val any) (any, error) {
	s := strings.TrimSpace(fmt.Sprint(val))
	switch field {
	case "NodeID":
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("node_id must be a whole number, not %q", s)
		}
		return n, nil
	case "DateTime":
		t, err := orionLogTimeValue(val)
		if err != nil {
			return nil, err
		}
		return t.UTC().Format(orionLogTimeLayout), nil
	}
	return s, nil
}

// orionLogTimeValue reads a time filter value: RFC 3339 (how the logs agent bounds
// time) or epoch milliseconds.
func orionLogTimeValue(val any) (time.Time, error) {
	s := strings.TrimSpace(fmt.Sprint(val))
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t, nil
	}
	if ms, err := strconv.ParseInt(s, 10, 64); err == nil {
		return time.UnixMilli(ms), nil
	}
	return time.Time{}, fmt.Errorf("timestamp must be an RFC 3339 time or epoch milliseconds, not %q", s)
}

func orionList(val any) []any {
	switch list := val.(type) {
	case nil:
		return nil
	case []any:
		return list
	case []string:
		out := make([]any, 0, len(list))
		for _, s := range list {
			out = append(out, s)
		}
		return out
	}
	return []any{val}
}

// ---- Rows -----------------------------------------------------------------------

// orionLogRows maps rows to lines. A statement typed in Code mode may select any
// columns, but a log line needs DateTime and Message. `timestamp` is RFC 3339 and
// labels.timestamp epoch nanoseconds, the contract every log card shares.
func orionLogRows(rows []orionclient.Row) ([]OutputLog, error) {
	logs := make([]OutputLog, 0, len(rows))
	for _, row := range rows {
		t, ok := orionTime(row["DateTime"])
		if !ok {
			return nil, errors.New("a SolarWinds Platform log query must select DateTime (and Message) from Orion.OLM.LogEntry")
		}
		if _, ok := row["Message"]; !ok {
			return nil, errors.New("a SolarWinds Platform log query must select Message (and DateTime) from Orion.OLM.LogEntry")
		}
		labels := make(map[string]any, len(row)+1)
		for k, v := range row {
			if k != "DateTime" && k != "Message" && v != nil {
				labels[k] = v
			}
		}
		// The machine is the line's source. Callers that name a line's origin
		// (the logs agent's <source> column) read `host`, not Orion's Caption.
		if caption := orionLabel(row["Caption"]); caption != "" {
			labels["host"] = caption
		}
		labels["timestamp"] = t.UnixNano()
		level := orionLabel(row["Level"])
		logs = append(logs, OutputLog{
			Timestamp: t.UTC().Format(time.RFC3339Nano),
			Message:   orionLabel(row["Message"]),
			Severity:  orionLogSeverity(level),
			Labels:    labels,
		})
	}
	return logs, nil
}

// orionLogSeverity maps Log Analyzer's levels to the canonical ones.
func orionLogSeverity(level string) string {
	switch strings.ToLower(level) {
	case "emergency", "alert", "critical":
		return "critical"
	case "error":
		return "error"
	case "warning":
		return "warning"
	case "notice", "informational", "information":
		return "info"
	case "debug":
		return "debug"
	}
	return strings.ToLower(level)
}

// ---- Alerts (the `logs` action) -------------------------------------------------

// CanGenerateQuery answers for an alert that names a machine (an IP or a
// hostname) and is not about a pod or workload, once that machine is found on the
// account's Orion server with log monitoring on. Most monitored machines do not
// have it on, and for those this says no without a log query.
func (s *OrionLogSource) CanGenerateQuery(ctx playbooks.PlaybookActionContext) bool {
	ev := ctx.GetEvent()
	if orionLogsWorkloadSubject(ev) {
		return false
	}
	id := orionLogsIdentityFrom(ev)
	if id.empty() {
		return false
	}
	return orionLogsAlertNode(ctx, id).nodeID != ""
}

// GenerateQuery is the node's lines in the alert window, as a statement that keeps
// the typed-statement rules; the `logs` action binds the window.
func (s *OrionLogSource) GenerateQuery(ctx playbooks.PlaybookActionContext) (string, map[string]any, error) {
	id := orionLogsIdentityFrom(ctx.GetEvent())
	n := orionLogsAlertNode(ctx, id)
	if n.nodeID == "" {
		return "", nil, fmt.Errorf("orion logs: %s", n.reason)
	}
	// NodeID came from matchOrionNode, which returns only whole numbers.
	return fmt.Sprintf("SELECT TOP %d %s AND e.NodeID = %s ORDER BY e.DateTime DESC", orionLogsMaxRows, orionLogsSelect, n.nodeID), map[string]any{}, nil
}

// orionLogsWorkloadSubject is an alert about a Kubernetes object: Orion has no
// pod or workload, and a pod's IP is not a machine.
func orionLogsWorkloadSubject(ev playbooks.PlaybookEvent) bool {
	switch strings.ToLower(ev.SubjectType) {
	case "pod", "deployment", "statefulset", "daemonset", "replicaset", "job", "cronjob", "workload", "container":
		return true
	}
	return ev.Labels["pod"] != "" || ev.Labels["namespace"] != ""
}

// orionLogsAlertResult is the alert's machine on the account's Orion server, or why
// there is none.
type orionLogsAlertResult struct {
	nodeID string
	reason string
}

// orionLogsAlertNode finds the alert's machine and checks it is log-monitored,
// from the cache when it can. An alert storm on an unreachable server costs one
// wait, then is held off; the alert's own budget running out holds nothing off.
func orionLogsAlertNode(ctx playbooks.PlaybookActionContext, id orionLogsIdentity) orionLogsAlertResult {
	key := ctx.GetAccountId() + "|" + id.key()
	if r, ok := orionLogsLimits.node(key, orionLogsNow()); ok {
		return r
	}
	// Alerts on one machine arriving together share one lookup.
	call, leader := orionLogsLimits.join(key)
	if leader {
		r := lookupOrionAlertNode(ctx, id, key)
		orionLogsLimits.finish(key, call, r)
		return r
	}
	wait := orionLogsCallTimeout + time.Second
	if d := ctx.GetEvent().Deadline; !d.IsZero() && time.Until(d) < wait {
		wait = time.Until(d)
	}
	if wait < 0 {
		wait = 0
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-call.done:
		return call.result
	case <-timer.C:
		return orionLogsAlertResult{reason: "another lookup of this machine is still running"}
	}
}

func lookupOrionAlertNode(ctx playbooks.PlaybookActionContext, id orionLogsIdentity, key string) orionLogsAlertResult {
	accountID := ctx.GetAccountId()
	now := orionLogsNow()
	if notice, held := orionLogsLimits.held(accountID, now); held {
		return orionLogsAlertResult{reason: notice}
	}

	deadline := now.Add(orionLogsCallTimeout)
	if d := ctx.GetEvent().Deadline; !d.IsZero() && d.Before(deadline) {
		deadline = d
	}
	if deadline.Sub(now) < orionLogsMinBudget {
		return orionLogsAlertResult{reason: "the alert's enrichment ran out of time"}
	}
	runCtx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	budget := ctx.GetEvent().Deadline

	logger := orionLogsLogger(ctx).With("account_id", accountID)
	sc := security.NewRequestContextForTenantAdmin(ctx.GetTenantId(), logger, nil, nil)
	cfg, err := orionLogsConfigFn(sc, accountID)
	if err != nil {
		return orionLogsAlertResult{reason: err.Error()}
	}
	cfg.Timeout = orionLogsCallTimeout

	holdOff := func(err error) {
		// Out of the alert's own budget: says nothing about the server.
		if !budget.IsZero() && !orionLogsNow().Before(budget) {
			return
		}
		failedAt := orionLogsNow()
		what := "did not answer"
		var qe *orionclient.QueryError
		if errors.As(err, &qe) {
			what = "refused the lookup"
		}
		orionLogsLimits.trip(accountID, failedAt, fmt.Sprintf("the SolarWinds Platform server %s at %s (%s); it is asked again after %s",
			what, common.PresentationTime(failedAt), orionLogsErrorDetail(err), common.PresentationTime(failedAt.Add(orionLogsBreaker))))
	}

	var (
		match    orionNodeMatch
		refErr   error
		answered bool
	)
	for _, meta := range id.metas() {
		match = matchOrionNode(runCtx, logger, cfg, meta)
		answered = answered || match.Answered
		if match.NodeID != "" || match.Ambiguous != nil {
			break
		}
		if match.Err != nil {
			refErr = match.Err
			var refused *orionclient.QueryError
			if !errors.As(match.Err, &refused) {
				holdOff(match.Err)
				return orionLogsAlertResult{reason: orionLogsErrorDetail(match.Err)}
			}
		}
	}
	var r orionLogsAlertResult
	switch {
	case match.NodeID != "":
		monitored, mErr := cfg.Query(runCtx, `SELECT NodeID FROM Orion.OLM.Nodes WHERE NodeID = @node`, map[string]any{"node": orionAtoi(match.NodeID)})
		switch {
		case mErr != nil:
			var refused *orionclient.QueryError
			if !errors.As(mErr, &refused) {
				holdOff(mErr)
			}
			return orionLogsAlertResult{reason: orionLogsErrorDetail(mErr)}
		case len(monitored) == 0:
			r.reason = fmt.Sprintf("node %s does not have log monitoring turned on", match.NodeID)
		default:
			r.nodeID = match.NodeID
		}
	case match.Ambiguous != nil:
		r.reason = "more than one node matches " + id.label()
	case refErr != nil && !answered:
		// Every lookup refused, a rotated password most often. One refused probe
		// among answered ones (a column an older Orion lacks) is not that.
		holdOff(refErr)
		return orionLogsAlertResult{reason: orionLogsErrorDetail(refErr)}
	default:
		r.reason = "no node matches " + id.label()
	}
	orionLogsLimits.rememberNode(key, r, now)
	logger.Info("orion logs: alert machine", "host", id.label(), "node_id", r.nodeID, "reason", r.reason)
	return r
}

func orionAtoi(s string) int {
	n, _ := strconv.Atoi(s)
	return n
}

const (
	orionLogsCallTimeout = 10 * time.Second
	orionLogsMinBudget   = 3 * time.Second
	orionLogsBreaker     = 5 * time.Minute
	orionLogsNodeTTL     = 10 * time.Minute
	orionLogsMaxHosts    = 3
)

var orionLogsNow = time.Now

func orionLogsLogger(ctx playbooks.PlaybookActionContext) *slog.Logger {
	if l := ctx.GetLogger(); l != nil {
		return l
	}
	return slog.Default()
}

func orionLogsErrorDetail(err error) string {
	msg := strings.TrimPrefix(err.Error(), "orion: ")
	msg = strings.TrimSuffix(strings.Join(strings.Fields(msg), " "), ".")
	if len(msg) > 300 {
		msg = msg[:300] + "…"
	}
	return msg
}

// orionLogsIdentity is what an alert says about its machine: an IP and up to
// orionLogsMaxHosts names, strongest first.
type orionLogsIdentity struct {
	ip    string
	hosts []string
}

// orionLogsIdentityFrom reads the alert's names for its machine. `instance` comes
// before the subject: linking an alert to an inventory VM can rename the subject
// to the cloud VM's name, while `instance` keeps what the sender called it.
func orionLogsIdentityFrom(ev playbooks.PlaybookEvent) orionLogsIdentity {
	l := ev.Labels
	return orionLogsIdentityFromValues([]string{
		l["ip"], l["instance"], l["host"], l["hostname"], l["orion_object"], l["entity"], ev.SubjectName,
	})
}

func orionLogsIdentityFromValues(values []string) orionLogsIdentity {
	var id orionLogsIdentity
	seen := map[string]bool{}
	for _, raw := range values {
		v := strings.TrimSpace(raw)
		if v == "" || !vmIdentifierSafe.MatchString(v) {
			continue
		}
		// host:port, as a Prometheus instance label carries it.
		if ap, err := netip.ParseAddrPort(v); err == nil {
			v = ap.Addr().String()
		}
		if addr, err := netip.ParseAddr(v); err == nil {
			if id.ip == "" {
				id.ip = addr.String()
			}
			continue
		}
		if h, _, ok := strings.Cut(v, ":"); ok {
			v = h
		}
		if strings.Contains(v, "/") || seen[strings.ToLower(v)] || len(id.hosts) == orionLogsMaxHosts {
			continue
		}
		seen[strings.ToLower(v)] = true
		id.hosts = append(id.hosts, v)
	}
	return id
}

func (id orionLogsIdentity) empty() bool { return id.ip == "" && len(id.hosts) == 0 }

func (id orionLogsIdentity) key() string {
	return strings.ToLower(id.ip + "|" + strings.Join(id.hosts, "|"))
}

func (id orionLogsIdentity) label() string {
	if len(id.hosts) > 0 {
		return id.hosts[0]
	}
	return id.ip
}

// metas are the matcher's inputs: the IP rides with the first name, and each
// further name is a lookup of its own.
func (id orionLogsIdentity) metas() []RequestMetadata {
	if len(id.hosts) == 0 {
		return []RequestMetadata{{VMIP: id.ip}}
	}
	out := make([]RequestMetadata, 0, len(id.hosts))
	for i, h := range id.hosts {
		m := RequestMetadata{VMHostname: h}
		if i == 0 {
			m.VMIP = id.ip
		}
		out = append(out, m)
	}
	return out
}

// orionLogsLimits is per replica: a storm costs at most one lookup per replica per
// TTL or hold.
var orionLogsLimits = newOrionLogsLimiter()

type orionLogsLimiter struct {
	mu       sync.Mutex
	nodes    map[string]orionLogsCachedNode // account|identity -> machine or reason
	tripped  map[string]orionLogsHold       // account -> held off
	inflight map[string]*orionLogsCall      // account|identity -> lookup running
}

type orionLogsCall struct {
	done   chan struct{}
	result orionLogsAlertResult
}

// join returns the lookup running for key, or starts one: leader is true for the
// caller that must run it and call finish.
func (l *orionLogsLimiter) join(key string) (call *orionLogsCall, leader bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if c, ok := l.inflight[key]; ok {
		return c, false
	}
	c := &orionLogsCall{done: make(chan struct{})}
	l.inflight[key] = c
	return c, true
}

func (l *orionLogsLimiter) finish(key string, c *orionLogsCall, r orionLogsAlertResult) {
	l.mu.Lock()
	defer l.mu.Unlock()
	c.result = r
	delete(l.inflight, key)
	close(c.done)
}

type orionLogsCachedNode struct {
	result orionLogsAlertResult
	at     time.Time
}

type orionLogsHold struct {
	until  time.Time
	notice string
}

func newOrionLogsLimiter() *orionLogsLimiter {
	return &orionLogsLimiter{nodes: map[string]orionLogsCachedNode{}, tripped: map[string]orionLogsHold{}, inflight: map[string]*orionLogsCall{}}
}

func (l *orionLogsLimiter) node(key string, now time.Time) (orionLogsAlertResult, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	n, ok := l.nodes[key]
	if !ok || now.Sub(n.at) >= orionLogsNodeTTL {
		return orionLogsAlertResult{}, false
	}
	return n.result, true
}

func (l *orionLogsLimiter) rememberNode(key string, r orionLogsAlertResult, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for k, n := range l.nodes {
		if now.Sub(n.at) >= orionLogsNodeTTL {
			delete(l.nodes, k)
		}
	}
	l.nodes[key] = orionLogsCachedNode{result: r, at: now}
}

func (l *orionLogsLimiter) held(accountID string, now time.Time) (string, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	h, ok := l.tripped[accountID]
	if !ok || !now.Before(h.until) {
		return "", false
	}
	return h.notice, true
}

func (l *orionLogsLimiter) trip(accountID string, now time.Time, notice string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for k, h := range l.tripped {
		if !now.Before(h.until) {
			delete(l.tripped, k)
		}
	}
	l.tripped[accountID] = orionLogsHold{until: now.Add(orionLogsBreaker), notice: notice}
}
