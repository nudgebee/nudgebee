package observability

import (
	"encoding/json"
	"fmt"
	"math"
	"net/url"

	"github.com/nudgebee/logparser"
	"github.com/prometheus/prometheus/util/strutil"

	"nudgebee/services/common"
	"nudgebee/services/eventrule/playbooks"
	"nudgebee/services/query"
	"nudgebee/services/relay"
	"nudgebee/services/security"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// LokiSource is a LogSource implementation for Loki.
type LokiSource struct{}

// regexEscapePattern is compiled once for efficiency
var regexEscapePattern = regexp.MustCompile(`([.+*?^$()[\]{}|\\])`)

// Regex validation constants
const (
	maxRegexLength     = 500 // Maximum pattern length in characters
	maxRegexComplexity = 50  // Maximum count of special regex characters
)

// regexDangerousPatterns detects potentially malicious regex patterns (ReDoS attack vectors)
// Patterns like (a+)+, (.*)+, etc. can cause exponential time complexity in some engines
// Note: Go's RE2 engine is safe from ReDoS, but we still validate to prevent resource exhaustion
var regexDangerousPatterns = regexp.MustCompile(`\([^)]*[*+][^)]*\)[*+]|\([^)]*[*+][^)]*\)\{`)

// validateUserRegex validates user-provided regex patterns for safety
// Returns error if pattern is invalid, dangerous, or too complex
func validateUserRegex(pattern string) error {
	// 1. Check for empty pattern
	if pattern == "" {
		return fmt.Errorf("regex pattern cannot be empty")
	}

	// 2. Check length (prevent resource exhaustion)
	if len(pattern) > maxRegexLength {
		return fmt.Errorf("regex pattern too long (max %d characters)", maxRegexLength)
	}

	// 3. Count complexity (special regex chars that affect performance)
	complexity := strings.Count(pattern, "(") +
		strings.Count(pattern, "[") +
		strings.Count(pattern, "{") +
		strings.Count(pattern, "*") +
		strings.Count(pattern, "+")
	if complexity > maxRegexComplexity {
		return fmt.Errorf("regex pattern too complex (max %d special characters)", maxRegexComplexity)
	}

	// 4. Detect dangerous patterns (ReDoS attack vectors)
	// Patterns like (a+)+, (.*)+, etc. can cause exponential time complexity
	if regexDangerousPatterns.MatchString(pattern) {
		return fmt.Errorf("regex pattern contains potentially dangerous nested quantifiers")
	}

	// 5. Validate syntax by compiling
	// Note: Go's regexp package uses RE2, which is ReDoS-safe by design
	// No timeout needed - RE2 guarantees linear time complexity
	_, err := regexp.Compile(pattern)
	if err != nil {
		return fmt.Errorf("invalid regex syntax: %w", err)
	}

	return nil
}

// LogsFilterMap is the canonical → Loki field mapping. "log" is not a Loki stream
// label; buildWhere/buildLabelSelector special-case it into a line filter (`|=` / `|~`).
//
// `_body` is llm-server's canonical log-text token: QueryLabels (llm/llm-server/tools/
// tool_logs.go) appends it to EVERY provider's advertised field list, so the canonical
// query generator emits it even on backends that never reported such a field — measured
// on dev Loki over the 7 days to 2026-09-29, `_body` outnumbered `content` 48 to 9.
// Without this entry it survives convertWhereClauseWithMApping unmapped and
// BuildLokiQuery renders it as a STREAM LABEL matcher (`{_body=~"..."}`), which matches
// no stream and returns zero rows with HTTP 200 — the same silent-empty failure the
// Elasticsearch source fixed via esCanonicalBodyField.
var LogsFilterMap = map[string]string{
	"content": "log",
	"_body":   "log",
	// The canonical spelling every producer is moving to (#39573). `log` is not a
	// Loki stream label — buildWhere/buildLabelSelector special-case it into a line
	// filter — so all three spellings converge on the same `|=` / `|~` clause.
	"message": "log",
}

func (s *LokiSource) BuildLokiQuery(req LogsQueryBuilderRequest) (string, error) {
	var sb strings.Builder

	// 1. Labels selector (from Binary Eq/Nq that apply to labels)
	labelSelectors, err := extractLabelSelectors(req.Where)
	if err != nil {
		return "", fmt.Errorf("failed to extract label selectors: %w", err)
	}

	// 2. Filters (from Binary like, contains, etc.)
	filterExpr, err := buildWhere(req.Where)
	if err != nil {
		return "", fmt.Errorf("failed to build where clause: %w", err)
	}

	if labelSelectors == "" {
		if filterExpr != "" {
			// Loki rejects a bare "{}" stream selector, but a line-filter-only
			// query (e.g. trace_id correlation, which must not be scoped to one
			// namespace since traces cross namespaces) is legitimate. Use a
			// non-empty-compatible catch-all matcher to satisfy the parser.
			sb.WriteString(`{namespace=~".+"}`)
		} else {
			sb.WriteString("{}")
		}
	} else {
		sb.WriteString("{")
		sb.WriteString(labelSelectors)
		sb.WriteString("}")
	}

	if filterExpr != "" {
		sb.WriteString(" ")
		sb.WriteString(filterExpr)
	}

	return sb.String(), nil
}

// labelSelector represents a parsed label selector with field, operator, and value
type labelSelector struct {
	field    string
	operator string // "=", "!=", "=~", "!~"
	value    string
}

func extractLabelSelectors(where query.QueryWhereClause) (string, error) {
	selectors, err := extractLabelSelectorsRecursive(where)
	if err != nil {
		return "", err
	}

	// Merge selectors - combine same field with OR into regex alternation
	merged := mergeSelectors(selectors)

	// Loki requires at least one positive matcher (= or =~) whose value is not
	// empty-compatible.  When every selector is negative (!= or !~), pick the
	// first negated field and prepend a positive existence check (field=~".+")
	// so that Loki accepts the query.
	if len(merged) > 0 {
		hasPositive := false
		for _, sel := range merged {
			if sel.operator == "=" || sel.operator == "=~" {
				hasPositive = true
				break
			}
		}
		if !hasPositive {
			merged = append([]labelSelector{
				{field: merged[0].field, operator: "=~", value: ".+"},
			}, merged...)
		}
	}

	// Sort for deterministic output (helps with testing and debugging)
	sort.Slice(merged, func(i, j int) bool {
		if merged[i].field != merged[j].field {
			return merged[i].field < merged[j].field
		}
		return merged[i].operator < merged[j].operator
	})

	// Convert back to strings
	var parts []string
	for _, sel := range merged {
		parts = append(parts, fmt.Sprintf(`%s%s"%s"`, sel.field, sel.operator, sel.value))
	}

	return strings.Join(parts, ", "), nil
}

func extractLabelSelectorsRecursive(where query.QueryWhereClause) ([]labelSelector, error) {
	var selectors []labelSelector

	// Process Binary clauses
	binarySelectors, err := processBinaryLabelSelectors(where.Binary)
	if err != nil {
		return nil, err
	}
	selectors = append(selectors, binarySelectors...)

	// Process AND clauses
	andSelectors, err := processAndLabelSelectors(where.And)
	if err != nil {
		return nil, err
	}
	selectors = append(selectors, andSelectors...)

	// Process OR clauses
	orSelectors, err := processOrLabelSelectors(where.Or)
	if err != nil {
		return nil, err
	}
	selectors = append(selectors, orSelectors...)

	// Process NOT clause
	if where.Not != nil {
		notSelectors, err := processNotLabelSelectors(*where.Not)
		if err != nil {
			return nil, err
		}
		selectors = append(selectors, notSelectors...)
	}

	return selectors, nil
}

func processBinaryLabelSelectors(binary map[string]map[query.BinaryWhereClauseType]any) ([]labelSelector, error) {
	var selectors []labelSelector
	for field, ops := range binary {
		for op, val := range ops {
			selector, err := buildLabelSelector(field, op, val)
			if err != nil {
				return nil, err
			}
			if selector.field != "" {
				// The field is written bare into the stream selector.
				if !isLokiLabelName(selector.field) {
					return nil, fmt.Errorf("invalid label name %q", selector.field)
				}
				selectors = append(selectors, selector)
			}
		}
	}
	return selectors, nil
}

func buildLabelSelector(field string, op query.BinaryWhereClauseType, val any) (labelSelector, error) {
	// Skip "log" and "trace_id" fields - they are handled by buildWhere as line
	// filters, not label selectors. trace_id is not an indexed stream label in
	// Loki; the canonical trace→logs correlation (as Grafana's trace-to-logs
	// feature does it) is a line filter on the trace id token.
	if field == "log" || field == "trace_id" {
		return labelSelector{}, nil
	}

	switch op {
	case query.Eq:
		escaped := escapeLabelValue(fmt.Sprintf("%v", val))
		return labelSelector{field: field, operator: "=", value: escaped}, nil
	case query.Nq:
		escaped := escapeLabelValue(fmt.Sprintf("%v", val))
		return labelSelector{field: field, operator: "!=", value: escaped}, nil
	case query.In:
		arr, err := toStringArray(val)
		if err != nil {
			return labelSelector{}, fmt.Errorf("expected array for 'in' operator on field %s: %w", field, err)
		}
		// Escape each value for regex, then make sure it reads as a LogQL string
		escaped := make([]string, len(arr))
		for i, v := range arr {
			regexValue := escapeRegexValue(v)
			escaped[i] = lokiStringBody(regexValue, func() string { return escapePromQLString(regexValue) })
		}
		return labelSelector{field: field, operator: "=~", value: strings.Join(escaped, "|")}, nil
	case query.NotIn:
		arr, err := toStringArray(val)
		if err != nil {
			return labelSelector{}, fmt.Errorf("expected array for 'not in' operator on field %s: %w", field, err)
		}
		// Escape each value for regex, then make sure it reads as a LogQL string
		escaped := make([]string, len(arr))
		for i, v := range arr {
			regexValue := escapeRegexValue(v)
			escaped[i] = lokiStringBody(regexValue, func() string { return escapePromQLString(regexValue) })
		}
		return labelSelector{field: field, operator: "!~", value: strings.Join(escaped, "|")}, nil
	case query.Contains:
		// Substring match: wrap escaped value with .* (NO anchors)
		// Example: Contains("api") → =~".*api.*"
		escaped := escapeRegexValue(fmt.Sprintf("%v", val))
		escaped = escapeLabelValue(escaped) // Escape quotes to prevent LogQL injection
		return labelSelector{field: field, operator: "=~", value: fmt.Sprintf(".*%s.*", escaped)}, nil
	case query.Like:
		// SQL LIKE pattern to anchored regex (full string match)
		// Example: Like("api-%") → =~"^api-.*$"
		pattern := convertSQLLikeToRegex(fmt.Sprintf("%v", val))
		return labelSelector{field: field, operator: "=~", value: pattern}, nil
	case query.ILike:
		// Case-insensitive SQL LIKE pattern with anchors
		// Example: ILike("API-%") → =~"^(?i)API-.*$"
		// Note: (?i) must come after ^ for proper regex syntax
		pattern := convertSQLLikeToRegex(fmt.Sprintf("%v", val))
		// Remove anchors, add (?i), re-add anchors
		patternWithoutAnchors := strings.TrimPrefix(strings.TrimSuffix(pattern, "$"), "^")
		return labelSelector{field: field, operator: "=~", value: fmt.Sprintf("^(?i)%s$", patternWithoutAnchors)}, nil
	case query.NLike:
		// Negative SQL LIKE pattern with anchors
		// Example: NLike("test-%") → !~"^test-.*$"
		pattern := convertSQLLikeToRegex(fmt.Sprintf("%v", val))
		return labelSelector{field: field, operator: "!~", value: pattern}, nil
	case query.IContains:
		// Case-insensitive substring match: wrap escaped value with .* and (?i)
		// Example: IContains("api") → =~"(?i).*api.*"
		// Note: (?i) at the start enables case-insensitive mode for the entire pattern
		sval := fmt.Sprintf("%v", val)
		if sval == "" {
			// Empty string: skip filter (return empty selector)
			return labelSelector{}, nil
		}
		escaped := escapeRegexValue(sval)   // Escape regex metacharacters
		escaped = escapeLabelValue(escaped) // Escape quotes to prevent LogQL injection
		return labelSelector{field: field, operator: "=~", value: fmt.Sprintf("(?i).*%s.*", escaped)}, nil
	case query.NIContains:
		// Negation of IContains
		// Example: NIContains("debug") → !~"(?i).*debug.*"
		sval := fmt.Sprintf("%v", val)
		if sval == "" {
			// Empty string: skip filter
			return labelSelector{}, nil
		}
		escaped := escapeRegexValue(sval)
		escaped = escapeLabelValue(escaped)
		return labelSelector{field: field, operator: "!~", value: fmt.Sprintf("(?i).*%s.*", escaped)}, nil
	case query.Regex:
		// User-provided raw regex (NO SQL LIKE conversion, NO anchoring)
		// Security: validate before use to prevent ReDoS attacks
		// Example: Regex("error|warning") → =~"error|warning"
		pattern := fmt.Sprintf("%v", val)
		if err := validateUserRegex(pattern); err != nil {
			return labelSelector{}, fmt.Errorf("invalid regex pattern for field %s: %w", field, err)
		}
		// Escape quotes only (user is responsible for regex syntax)
		escaped := escapeLabelValue(pattern)
		return labelSelector{field: field, operator: "=~", value: escaped}, nil
	case query.NRegex:
		// Negation of Regex
		// Example: NRegex("test-.*") → !~"test-.*"
		pattern := fmt.Sprintf("%v", val)
		if err := validateUserRegex(pattern); err != nil {
			return labelSelector{}, fmt.Errorf("invalid regex pattern for field %s: %w", field, err)
		}
		escaped := escapeLabelValue(pattern)
		return labelSelector{field: field, operator: "!~", value: escaped}, nil
	}
	return labelSelector{}, nil
}

func processAndLabelSelectors(andClauses []query.QueryWhereClause) ([]labelSelector, error) {
	var selectors []labelSelector
	for _, andClause := range andClauses {
		andSelectors, err := extractLabelSelectorsRecursive(andClause)
		if err != nil {
			return nil, err
		}
		selectors = append(selectors, andSelectors...)
	}
	return selectors, nil
}

func processOrLabelSelectors(orClauses []query.QueryWhereClause) ([]labelSelector, error) {
	if len(orClauses) == 0 {
		return nil, nil
	}

	// Collect all selectors from OR clauses
	var allSelectors []labelSelector
	for _, orClause := range orClauses {
		orSelectors, err := extractLabelSelectorsRecursive(orClause)
		if err != nil {
			return nil, err
		}
		allSelectors = append(allSelectors, orSelectors...)
	}

	// Group by field to check if we can merge into regex alternation
	fieldGroups := make(map[string][]labelSelector)
	for _, sel := range allSelectors {
		fieldGroups[sel.field] = append(fieldGroups[sel.field], sel)
	}

	// If multiple fields in OR, we can't represent this in Loki label selectors
	// For now, we'll return all selectors and let them be joined (best effort)
	// Note: This is a limitation of LogQL - true cross-field OR needs line filters
	return allSelectors, nil
}

func processNotLabelSelectors(notClause query.QueryWhereClause) ([]labelSelector, error) {
	notSelectors, err := extractLabelSelectorsRecursive(notClause)
	if err != nil {
		return nil, err
	}

	// Negate each selector
	negated := make([]labelSelector, len(notSelectors))
	for i, sel := range notSelectors {
		negated[i] = negateLabelSelector(sel)
	}
	return negated, nil
}

func negateLabelSelector(sel labelSelector) labelSelector {
	switch sel.operator {
	case "=":
		return labelSelector{field: sel.field, operator: "!=", value: sel.value}
	case "!=":
		return labelSelector{field: sel.field, operator: "=", value: sel.value}
	case "=~":
		return labelSelector{field: sel.field, operator: "!~", value: sel.value}
	case "!~":
		return labelSelector{field: sel.field, operator: "=~", value: sel.value}
	default:
		return sel
	}
}

func mergeSelectors(selectors []labelSelector) []labelSelector {
	// Group by field and operator
	type key struct {
		field    string
		operator string
	}
	groups := make(map[key][]string)

	for _, sel := range selectors {
		k := key{field: sel.field, operator: sel.operator}
		groups[k] = append(groups[k], sel.value)
	}

	// Merge values for same field+operator using regex alternation
	var merged []labelSelector
	for k, values := range groups {
		// Edge case: skip empty value arrays (defensive programming)
		if len(values) == 0 {
			continue
		}

		if len(values) == 1 {
			merged = append(merged, labelSelector{
				field:    k.field,
				operator: k.operator,
				value:    values[0],
			})
		} else {
			merged = append(merged, mergeMultipleValues(k.field, k.operator, values))
		}
	}

	return merged
}

func mergeMultipleValues(field, operator string, values []string) labelSelector {
	// For = and !=, convert to regex and re-escape values
	if operator == "=" {
		return labelSelector{
			field:    field,
			operator: "=~",
			value:    convertLiteralToRegexValues(values),
		}
	}
	if operator == "!=" {
		return labelSelector{
			field:    field,
			operator: "!~",
			value:    convertLiteralToRegexValues(values),
		}
	}
	// Already regex, values are already regex-escaped, just merge
	return labelSelector{
		field:    field,
		operator: operator,
		value:    strings.Join(values, "|"),
	}
}

func convertLiteralToRegexValues(literalValues []string) string {
	// Values are literal-escaped, need to be regex-escaped for regex operator
	regexValues := make([]string, len(literalValues))
	for i, v := range literalValues {
		// Unescape literal quotes first, then escape for regex
		unescaped := strings.ReplaceAll(v, `\"`, `"`)
		regexValues[i] = lokiStringBody(escapeRegexValue(unescaped), func() string {
			literal, _ := strutil.Unquote(`"` + v + `"`) // v is a valid string body
			return escapePromQLString(escapeRegexValue(literal))
		})
	}
	return strings.Join(regexValues, "|")
}

// escapeLabelValue escapes a value for a double-quoted LogQL string.
func escapeLabelValue(s string) string {
	return lokiStringBody(strings.ReplaceAll(s, `"`, `\"`), func() string { return escapePromQLString(s) })
}

// lokiStringBody returns the text to write between the double quotes of a
// LogQL string. sent is the text this code has always written there. Loki reads
// "…" with Go string rules, so sent is kept whenever it reads as one string:
// queries that work keep their exact meaning. When it does not (a regex escape
// such as \. or \d, a backslash before a quote that would end the string, a
// line break), Loki rejected the query or the value ended early, and full()
// is used instead: the value with backslashes, then quotes, escaped.
func lokiStringBody(sent string, full func() string) string {
	if _, err := strutil.Unquote(`"` + sent + `"`); err == nil {
		return sent
	}
	return full()
}

// isLokiLabelName reports whether name is a valid Loki stream label name.
// Loki label names follow Prometheus's, without the colon.
func isLokiLabelName(name string) bool {
	return promqlLabelNameRe.MatchString(name) && !strings.Contains(name, ":")
}

// escapeRegexValue escapes regex metacharacters in values
func escapeRegexValue(s string) string {
	// Escape regex special characters using pre-compiled pattern
	return regexEscapePattern.ReplaceAllString(s, `\$1`)
}

// convertSQLLikeToRegex converts SQL LIKE pattern to anchored regex pattern
// SQL LIKE: % = zero or more chars, _ = single char, \% = literal %, \_ = literal _, \\ = literal \
// Returns pattern with ^ and $ anchors for full string matching (SQL LIKE semantics)
func convertSQLLikeToRegex(pattern string) string {
	// Step 1: Replace escaped characters with placeholders to protect them
	// Use placeholders that won't be affected by wildcard conversion
	// Order matters: process \\ first, then \%, then \_
	pattern = strings.ReplaceAll(pattern, `\\`, "<<<BACKSLASH>>>")
	pattern = strings.ReplaceAll(pattern, `\%`, "<<<PERCENT>>>")
	pattern = strings.ReplaceAll(pattern, `\_`, "<<<UNDERSCORE>>>")

	// Step 2: Escape regex metacharacters (but not % and _)
	// This escapes: . + * ? ^ $ ( ) [ ] { } | and any remaining \
	pattern = regexEscapePattern.ReplaceAllString(pattern, `\$1`)

	// Step 3: Convert SQL wildcards to regex
	pattern = strings.ReplaceAll(pattern, "%", ".*")
	pattern = strings.ReplaceAll(pattern, "_", ".")

	// Step 4: Restore escaped literals from placeholders
	// For backslash: need to double-escape for regex (SQL \\ → regex \\\\)
	pattern = strings.ReplaceAll(pattern, "<<<PERCENT>>>", "%")
	pattern = strings.ReplaceAll(pattern, "<<<UNDERSCORE>>>", "_")
	regexPattern := strings.ReplaceAll(pattern, "<<<BACKSLASH>>>", `\\`)
	pattern = strings.ReplaceAll(pattern, "<<<BACKSLASH>>>", `\\\\`)

	// Step 5: Escape quotes to prevent LogQL injection. When that text is not
	// a valid LogQL string, escape the plain regex fully instead.
	pattern = lokiStringBody(strings.ReplaceAll(pattern, `"`, `\"`), func() string { return escapePromQLString(regexPattern) })

	// Step 6: Add anchors for full string match (SQL LIKE semantics)
	return fmt.Sprintf("^%s$", pattern)
}

// toStringArray converts various array types to []string
func toStringArray(val any) ([]string, error) {
	switch v := val.(type) {
	case []string:
		return v, nil
	case []interface{}:
		result := make([]string, len(v))
		for i, item := range v {
			result[i] = fmt.Sprintf("%v", item)
		}
		return result, nil
	default:
		return nil, fmt.Errorf("expected array, got %T", val)
	}
}

func buildWhere(where query.QueryWhereClause) (string, error) {
	var parts []string

	// Binary filters on log content
	for field, ops := range where.Binary {
		for op, val := range ops {
			sval := fmt.Sprintf("%v", val)

			// Interpret "log" as message content filter. trace_id is matched the
			// same way: it lives in the log line (or structured metadata), not in
			// the stream labels, so an equality on it becomes a `|=` line filter.
			if field == "log" || field == "trace_id" {
				switch op {
				case query.Contains, query.Eq:
					// Contains: substring match using |= (no regex needed)
					// Escape quotes to prevent LogQL injection
					escaped := escapeLabelValue(sval)
					parts = append(parts, fmt.Sprintf(`|= "%s"`, escaped))
				case query.Nq:
					// Not contains: negative substring match using !=
					escaped := escapeLabelValue(sval)
					parts = append(parts, fmt.Sprintf(`!= "%s"`, escaped))
				case query.Like:
					// SQL LIKE pattern: convert to regex with anchors
					// Use |~ for regex matching
					pattern := convertSQLLikeToRegex(sval)
					parts = append(parts, fmt.Sprintf(`|~ "%s"`, pattern))
				case query.ILike:
					// Case-insensitive SQL LIKE pattern
					pattern := convertSQLLikeToRegex(sval)
					// Remove anchors, add (?i), re-add anchors
					patternWithoutAnchors := strings.TrimPrefix(strings.TrimSuffix(pattern, "$"), "^")
					parts = append(parts, fmt.Sprintf(`|~ "^(?i)%s$"`, patternWithoutAnchors))
				case query.NLike:
					// Negative SQL LIKE pattern: convert to regex with anchors
					// Use !~ for negative regex matching
					pattern := convertSQLLikeToRegex(sval)
					parts = append(parts, fmt.Sprintf(`!~ "%s"`, pattern))
				case query.IContains:
					// Case-insensitive substring match using regex with (?i) flag
					// Example: IContains("error") → |~ "(?i).*error.*"
					// Note: NO anchors, NO SQL LIKE conversion
					if sval == "" {
						// Empty string: skip filter (no-op)
						continue
					}
					escaped := escapeRegexValue(sval)   // Escape regex metacharacters
					escaped = escapeLabelValue(escaped) // Escape quotes to prevent LogQL injection
					parts = append(parts, fmt.Sprintf(`|~ "(?i).*%s.*"`, escaped))
				case query.NIContains:
					// Negation of IContains
					if sval == "" {
						// Empty string: skip filter
						continue
					}
					escaped := escapeRegexValue(sval)
					escaped = escapeLabelValue(escaped)
					parts = append(parts, fmt.Sprintf(`!~ "(?i).*%s.*"`, escaped))
				case query.Regex:
					// User-provided raw regex pattern for line matching
					// Security: validate before use
					if err := validateUserRegex(sval); err != nil {
						return "", fmt.Errorf("invalid regex pattern for log filter: %w", err)
					}
					escaped := escapeLabelValue(sval) // Only escape quotes
					parts = append(parts, fmt.Sprintf(`|~ "%s"`, escaped))
				case query.NRegex:
					// Negation of Regex
					if err := validateUserRegex(sval); err != nil {
						return "", fmt.Errorf("invalid regex pattern for log filter: %w", err)
					}
					escaped := escapeLabelValue(sval)
					parts = append(parts, fmt.Sprintf(`!~ "%s"`, escaped))
				}
			}
		}
	}

	// AND
	for _, andClause := range where.And {
		andPart, err := buildWhere(andClause)
		if err != nil {
			return "", err
		}
		parts = append(parts, andPart)
	}

	// OR — render log-content branches as a single regex alternation line filter.
	//
	// LogQL has NO `(|~ "a" or |~ "b")` syntax; chaining line filters is always
	// an implicit AND. An OR over log content must therefore collapse into one
	// regex with `|`-separated branches: `|~ "a|b"`. Label-level OR branches
	// (e.g. app=A OR app=B) are NOT line filters — they are merged into a
	// `field=~"A|B"` label selector by extractLabelSelectors — so here we skip
	// pure-label branches and only emit a line filter when content branches
	// exist. Negations and nested boolean clauses cannot be expressed inside a
	// single line-filter regex and are rejected rather than mis-rendered.
	if len(where.Or) > 0 {
		frags := make([]string, 0, len(where.Or))
		for _, orClause := range where.Or {
			frag, skip, err := lokiOrContentFragment(orClause)
			if err != nil {
				return "", err
			}
			if skip {
				continue
			}
			frags = append(frags, frag)
		}
		if len(frags) > 0 {
			parts = append(parts, fmt.Sprintf(`|~ "%s"`, strings.Join(frags, "|")))
		}
	}

	// NOT
	if where.Not != nil {
		notPart, err := buildWhere(*where.Not)
		if err != nil {
			return "", err
		}
		parts = append(parts, "!("+notPart+")")
	}

	return strings.Join(parts, " "), nil
}

// lokiOrContentFragment turns one branch of an `_or` clause into a bare regex
// fragment suitable for embedding in a `|~ "frag1|frag2"` alternation (see the
// OR branch of buildWhere). Each fragment carries its own case-sensitivity via a
// scoped `(?i:...)` group where the operator is case-insensitive, so mixed-case
// branches compose correctly under RE2. Quote-escaping is applied per fragment
// (mirroring the single-filter path) so the caller must NOT re-escape the join.
//
// It returns skip=true for a branch that carries no log-content filter — a
// pure-label branch (e.g. app=A) or an empty branch — because those are handled
// by extractLabelSelectors, not by a line filter. Negations (which need `!~`)
// and nested boolean clauses cannot be expressed inside a single line-filter
// regex and return an error rather than silently producing invalid LogQL.
func lokiOrContentFragment(where query.QueryWhereClause) (frag string, skip bool, err error) {
	if len(where.And) > 0 || len(where.Or) > 0 || where.Not != nil {
		return "", false, fmt.Errorf("loki: nested boolean clauses are not supported inside an _or content filter")
	}
	// No conditions, or only label (non-"log") conditions → no line filter.
	logOps, ok := where.Binary["log"]
	if !ok {
		return "", true, nil
	}
	if len(where.Binary) != 1 {
		return "", false, fmt.Errorf("loki: an _or branch may not combine a log content filter with a label condition")
	}
	if len(logOps) != 1 {
		return "", false, fmt.Errorf("loki: each _or content branch must have exactly one operator, got %d", len(logOps))
	}
	for op, val := range logOps {
		sval := fmt.Sprintf("%v", val)
		if sval == "" {
			return "", false, fmt.Errorf("loki: empty value in _or branch for operator %v", op)
		}
		switch op {
		case query.Contains, query.Eq:
			// Literal substring → regex-escaped so |~ matches it verbatim.
			return escapeLabelValue(regexp.QuoteMeta(sval)), false, nil
		case query.ILike:
			// Case-insensitive SQL LIKE: strip the full-line anchors and
			// scope the (?i) flag to this branch only.
			pattern := convertSQLLikeToRegex(sval)
			inner := strings.TrimPrefix(strings.TrimSuffix(pattern, "$"), "^")
			return fmt.Sprintf("(?i:%s)", inner), false, nil
		case query.Like:
			// Case-sensitive SQL LIKE: keep anchors as-is.
			return convertSQLLikeToRegex(sval), false, nil
		case query.IContains:
			escaped := escapeRegexValue(sval)
			escaped = escapeLabelValue(escaped)
			return fmt.Sprintf("(?i:.*%s.*)", escaped), false, nil
		case query.Regex:
			if err := validateUserRegex(sval); err != nil {
				return "", false, fmt.Errorf("invalid regex pattern in _or branch: %w", err)
			}
			return escapeLabelValue(sval), false, nil
		default:
			return "", false, fmt.Errorf("loki: operator %v cannot be used inside an _or content filter (negations and non-content operators are not expressible in a line-filter alternation)", op)
		}
	}
	return "", false, fmt.Errorf("loki: empty _or branch")
}

func (s *LokiSource) BuildLokiAPIRequest(req FetchLogRequest) (string, error) {
	// Build the core LogQL query string
	logql, err := s.BuildLokiQuery(req.QueryRequest)
	if err != nil {
		return "", fmt.Errorf("failed to build loki query: %w", err)
	}
	params := url.Values{}
	params.Set("query", logql)

	// Limit
	if req.Limit > 0 {
		params.Set("limit", strconv.Itoa(req.Limit))
	}

	// Step interval
	if req.StepInterval > 0 {
		params.Set("step", strconv.FormatInt(int64(req.StepInterval), 10))
	}

	// Start / End
	if req.StartTime > 0 {
		params.Set("start", strconv.FormatInt(req.StartTime*1000000, 10))
	}
	if req.EndTime > 0 {
		params.Set("end", strconv.FormatInt(req.EndTime*1000000, 10))
	}

	// direction (default = backward)
	params.Set("direction", "backward")

	// Build final URL
	fullURL := params.Encode()
	return fullURL, nil
}

// ensureCompleteLokiQuery ensures that the query string in FetchLogRequest is a complete
// Loki API query URL. If the query is empty, it builds one from the request's other attributes.
// If the query is partial, it fills in the missing parameters like start, end, limit, etc.
func (s *LokiSource) ensureCompleteLokiQuery(fetchLogRequest *FetchLogRequest) (string, error) {
	if fetchLogRequest.Query == "" {
		// If the query string is empty, build it entirely from the FetchLogRequest fields.
		return s.BuildLokiAPIRequest(*fetchLogRequest)
	}

	// If fetchLogRequest.Query is provided, ensure it's a well-formed Loki API query.
	// It might be a raw LogQL query or a partial URL query.
	parsedExistingQuery, err := url.ParseQuery(fetchLogRequest.Query)
	if err != nil {
		// If parsing fails, assume the entire fetchLogRequest.Query is the LogQL part.
		parsedExistingQuery = url.Values{}
		parsedExistingQuery.Set("query", fetchLogRequest.Query)
	}

	// Extract the LogQL part from the parsed query.
	logql := parsedExistingQuery.Get("query")
	if logql == "" {
		// If no 'query' parameter was found, assume the original fetchLogRequest.Query was the LogQL.
		logql = fetchLogRequest.Query
	}

	// Create new URL values to construct the final query string.
	finalParams := url.Values{}
	finalParams.Set("query", logql) // Always set the LogQL part

	// Use existing parameters from the query string, but let fetchLogRequest fields fill in if the param is missing.
	if val := parsedExistingQuery.Get("start"); val != "" {
		finalParams.Set("start", val)
	} else if fetchLogRequest.StartTime > 0 {
		finalParams.Set("start", strconv.FormatInt(fetchLogRequest.StartTime*1000000, 10))
	}

	if val := parsedExistingQuery.Get("end"); val != "" {
		finalParams.Set("end", val)
	} else if fetchLogRequest.EndTime > 0 {
		finalParams.Set("end", strconv.FormatInt(fetchLogRequest.EndTime*1000000, 10))
	}

	if val := parsedExistingQuery.Get("limit"); val != "" {
		finalParams.Set("limit", val)
	} else if fetchLogRequest.Limit > 0 {
		finalParams.Set("limit", strconv.Itoa(fetchLogRequest.Limit))
	}

	if val := parsedExistingQuery.Get("step"); val != "" {
		finalParams.Set("step", val)
	} else if fetchLogRequest.StepInterval > 0 {
		finalParams.Set("step", strconv.FormatInt(int64(fetchLogRequest.StepInterval), 10))
	}

	if val := parsedExistingQuery.Get("direction"); val != "" {
		finalParams.Set("direction", val)
	} else {
		finalParams.Set("direction", "backward") // Default direction
	}

	return finalParams.Encode(), nil
}

// prepareQueryParams validates the request and builds the Loki API query string for it.
// The result is a URL-encoded parameter list (query, start, end, limit, step, direction)
// that /loki/api/v1/query_range accepts verbatim — the agent relay simply forwards it, and
// LokiSaasSource appends it to the configured endpoint. Kept transport-free so both paths
// share one implementation of the validation, limit rules and LogQL construction.
func (s *LokiSource) prepareQueryParams(fetchLogRequest *FetchLogRequest) (string, error) {
	if fetchLogRequest.AccountId == "" {
		return "", fmt.Errorf("loki: account ID is required")
	}

	// LogQL requires at least one positive label matcher inside {…}. If the caller provides
	// neither a raw query nor a builder where-clause, BuildLokiQuery emits "{}", and Loki
	// rejects it with an opaque parse error. Fail fast with a clear message instead.
	if strings.TrimSpace(fetchLogRequest.Query) == "" && isEmptyWhereClause(fetchLogRequest.QueryRequest.Where) {
		return "", fmt.Errorf("loki: query must contain at least one label selector")
	}

	// Default limit before building the query so it gets included in the Loki API request.
	if fetchLogRequest.Limit == 0 {
		fetchLogRequest.Limit = 5000
	} else if fetchLogRequest.Limit > 5000 {
		return "", fmt.Errorf("loki: limit exceeds maximum of 5000")
	}

	// Check if structured query_request is provided (builder mode)
	if !isEmptyWhereClause(fetchLogRequest.QueryRequest.Where) {
		// Build LogQL query from structured request
		lokiQuery, err := s.BuildLokiQuery(fetchLogRequest.QueryRequest)
		if err != nil {
			return "", fmt.Errorf("failed to build loki query from query_request: %w", err)
		}
		// Store the built query so ensureCompleteLokiQuery can add time range, limit, etc.
		fetchLogRequest.Query = lokiQuery
	}

	params, err := s.ensureCompleteLokiQuery(fetchLogRequest)
	if err != nil {
		return "", fmt.Errorf("failed to build complete loki query: %w", err)
	}
	return params, nil
}

func (s *LokiSource) QueryLogs(ctx *security.RequestContext, fetchLogRequest FetchLogRequest) ([]OutputLog, error) {
	params, err := s.prepareQueryParams(&fetchLogRequest)
	if err != nil {
		return nil, err
	}
	fetchLogRequest.Query = params

	lokiRequest := relay.ActionExecuteBody{
		AccountID:  fetchLogRequest.AccountId,
		ActionName: "query_loki",
		ActionParams: map[string]any{
			"query": fetchLogRequest.Query,
		},
		NoSinks: true,
	}

	relayRequest := relay.RelayExecuteRequest{
		NoSinks: true,
		Cache:   false,
		Body:    lokiRequest,
	}
	if fetchLogRequest.Timeout > 0 {
		relayRequest.TimeoutSeconds = int(math.Ceil(fetchLogRequest.Timeout.Seconds()))
		relayRequest.MaxAttempts = 1
	}
	resp, err := relay.Execute(relayRequest)
	if err != nil {
		return nil, fmt.Errorf("failed to execute loki query: %w", err)
	}

	body, err := lokiRelayBody(resp, "loki.QueryLogs")
	if err != nil {
		return nil, err
	}
	data3, ok := body["data"].(map[string]any)
	if !ok || data3 == nil {
		return nil, fmt.Errorf("loki.QueryLogs data3 field not found, is not a map, or is nil from response: %v", resp["data"])
	}
	data, err := common.MarshalJson(data3)
	if err != nil {
		return nil, fmt.Errorf("loki.QueryLogs failed to marshal json: %w", err)
	}
	outputLog, err := s.convertLokiResponse(data)
	if err != nil {
		return nil, fmt.Errorf("loki.QueryLogs failed to convert loki response in nudgebee log: %w", err)
	}
	return outputLog, nil
}

// lokiRelayBody unwraps a query_loki relay response to the Loki API body it carries
// ({status, data: {resultType, result}}). op prefixes the errors.
func lokiRelayBody(resp map[string]any, op string) (map[string]any, error) {
	if dataStr, ok := resp["data"].(string); ok {
		return nil, fmt.Errorf("%s received an error response from the service: %s", op, dataStr)
	}
	data1, ok := resp["data"].(map[string]any)
	if !ok || data1 == nil {
		return nil, fmt.Errorf("%s data1 field not found or is nil from response: %v", op, resp["data"])
	}
	data2, ok := data1["data"]
	if !ok || data2 == nil {
		return nil, fmt.Errorf("%s data2 field not found or is nil from response: %v", op, data1["data"])
	}
	switch v := data2.(type) {
	case string:
		return nil, fmt.Errorf("%s received an error response from the service: %s", op, v)
	case map[string]any:
		return v, nil
	default:
		return nil, fmt.Errorf("%s unexpected type for data2 field from response: %T", op, v)
	}
}

func (s *LokiSource) ExtractDataSliceFromRelay(resp map[string]any) ([]any, error) {
	data, ok := resp["data"].(map[string]any)
	if !ok || data == nil {
		return nil, fmt.Errorf("'data' field not found or is nil in response")
	}
	nestedData, ok := data["data"].(map[string]any)
	if !ok || nestedData == nil {
		return nil, fmt.Errorf("nested 'data' field not found or is nil in response: %v", data["data"])
	}
	// Loki returns {"status":"success"} with a null/absent data array when the
	// query is valid but no labels exist in the time range (e.g. the range is
	// past retention). Treat that as an empty result, not an error.
	if nestedData["data"] == nil {
		if status, _ := nestedData["status"].(string); status == "success" {
			return []any{}, nil
		}
		return nil, fmt.Errorf("relay response has no 'data' and status is not success: %v", nestedData)
	}
	values, ok := nestedData["data"].([]interface{})
	if !ok {
		return nil, fmt.Errorf("expected 'data' to be a slice but it was not or was nil")
	}
	return values, nil
}

func (s *LokiSource) QueryLabels(ctx *security.RequestContext, fetchLogRequest FetchLogLabelRequest) ([]OutputLogLabel, error) {

	query := ""
	if fetchLogRequest.Request != nil {
		if queryStr, ok := fetchLogRequest.Request["query"].(string); ok {
			query = queryStr
		}
	}

	if query == "" {
		query = fmt.Sprintf("start=%d&end=%d", fetchLogRequest.StartTime*1_000_000, fetchLogRequest.EndTime*1_000_000)
	}

	lokiRequest := relay.ActionExecuteBody{
		AccountID:  fetchLogRequest.AccountId,
		ActionName: "query_loki_labels",
		ActionParams: map[string]any{
			"query": query,
		},
		NoSinks: true,
	}

	resp, err := relay.Execute(relay.RelayExecuteRequest{
		NoSinks: true,
		Cache:   false,
		Body:    lokiRequest,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to execute loki query: %w", err)
	}

	data3, err := s.ExtractDataSliceFromRelay(resp)
	if err != nil {
		return nil, err
	}

	output := []OutputLogLabel{}
	for _, v := range data3 {
		if str, ok := v.(string); ok {
			output = append(output, OutputLogLabel{
				Label:      str,
				Attributes: map[string]interface{}{},
			})
		}
	}
	return output, nil
}

func (s *LokiSource) QueryLabelValues(ctx *security.RequestContext, fetchLogRequest FetchLogLabelValuesRequest) ([]OutputLogLabelValue, error) {
	// Prefer an explicit query from Request; otherwise, when the caller supplied a time
	// window, fall back to it (mirrors QueryLabels) so callers that set StartTime/EndTime —
	// e.g. the empty-result value validator probing a widened window — actually scope the
	// value lookup. Callers that pass neither keep the prior pass-through (nil) behaviour.
	var query any
	if fetchLogRequest.Request != nil {
		query = fetchLogRequest.Request["query"]
	}
	if str, ok := query.(string); (!ok || str == "") && fetchLogRequest.StartTime > 0 && fetchLogRequest.EndTime > 0 {
		query = fmt.Sprintf("start=%d&end=%d", fetchLogRequest.StartTime*1_000_000, fetchLogRequest.EndTime*1_000_000)
	}
	if len(fetchLogRequest.CurrentFilters) > 0 {
		raw, _ := query.(string)
		scoped, err := lokiScopedLabelValuesQuery(raw, fetchLogRequest.CurrentFilters)
		if err != nil {
			return nil, err
		}
		query = scoped
	}

	lokiRequest := relay.ActionExecuteBody{
		AccountID:  fetchLogRequest.AccountId,
		ActionName: "query_grafana_loki_label_values",
		ActionParams: map[string]any{
			"query": query,
			"label": fetchLogRequest.LabelName,
		},
		NoSinks: true,
	}

	resp, err := relay.Execute(relay.RelayExecuteRequest{
		NoSinks: true,
		Cache:   false,
		Body:    lokiRequest,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to execute loki query: %w", err)
	}

	data3, err := s.ExtractDataSliceFromRelay(resp)
	if err != nil {
		return nil, err
	}

	var output []OutputLogLabelValue
	for _, v := range data3 {
		if str, ok := v.(string); ok {
			output = append(output, OutputLogLabelValue{
				Value:      str,
				Attributes: map[string]interface{}{},
			})
		}
	}
	return output, nil
}

func (s *LokiSource) GetQuery(ctx *security.RequestContext, fetchLogRequest FetchLogRequest) (string, error) {
	query, err := s.BuildLokiQuery(fetchLogRequest.QueryRequest)
	if err != nil {
		return "", fmt.Errorf("failed to build loki query: %w", err)
	}
	return query, nil
}

func (s *LokiSource) GetLabelMapping() map[string]string {
	return LogsFilterMap
}

func (s *LokiSource) GetSupportedOperators() []string {
	return []string{"_eq", "_neq", "_contains", "_like", "_ilike", "_nlike", "_icontains", "_nicontains", "_regex", "_nregex"}
}

func (s *LokiSource) CanGenerateQuery(ctx playbooks.PlaybookActionContext) bool {
	return ctx.GetEvent().SubjectName != "" &&
		getEventNamespace(ctx.GetEvent()) != ""
}

func (s *LokiSource) GenerateQuery(ctx playbooks.PlaybookActionContext) (string, map[string]any, error) {
	workloadName := escapeLokiLabelValue(ctx.GetEvent().SubjectName)
	namespace := escapeLokiLabelValue(getEventNamespace(ctx.GetEvent()))

	// Use regex to match pods belonging to this workload
	kind := ""
	if ctx.GetEvent().Labels != nil {
		kind = ctx.GetEvent().Labels["kind"]
	}
	if kind == "" {
		kind = ctx.GetEvent().SubjectType
	}
	podMatcher := fmt.Sprintf(`pod=~"%s-.*"`, workloadName)
	if strings.EqualFold(kind, "pod") || kind == "" {
		podMatcher = fmt.Sprintf(`pod="%s"`, workloadName)
	}

	logql := fmt.Sprintf(`{%s, namespace="%s"}`, podMatcher, namespace)
	return logql, map[string]any{}, nil
}

// withLineFilter narrows a LogQL query to the lines matching pattern (RE2). Only a log
// query — a stream selector and its pipeline — can take a line filter; a metric query,
// or a query already encoded as API parameters, cannot, and is reported as such.
//
// The level a line comes back with is logparser.GuessLevel's reading of the line itself
// (extractSeverity), never a default, which is what lineFilterSource requires.
func (s *LokiSource) withLineFilter(query, pattern string) (string, bool) {
	query = strings.TrimSpace(query)
	if !strings.HasPrefix(query, "{") || strings.Contains(pattern, "`") {
		return "", false
	}
	// A raw string, so the pattern needs no escaping.
	return query + " |~ `" + pattern + "`", true
}

// lokiScopedLabelValuesQuery adds a stream selector built from currentFilters to a
// label-values query string, so Loki returns only the values found in streams
// carrying those labels — "pods in namespace demo" rather than every pod. The raw
// string is what callers already send ("start=<ns>&end=<ns>"); its own query, if
// any, is replaced.
func lokiScopedLabelValuesQuery(raw string, currentFilters map[string]string) (string, error) {
	params, err := url.ParseQuery(raw)
	if err != nil {
		return "", fmt.Errorf("loki: invalid label values query %q: %w", raw, err)
	}
	matchers := make([]string, 0, len(currentFilters))
	for _, label := range sortedKeys(currentFilters) {
		if !promqlLabelNameRe.MatchString(label) || strings.Contains(label, ":") {
			return "", fmt.Errorf("loki: invalid label name %q in current_filters", label)
		}
		matchers = append(matchers, label+"="+strconv.Quote(currentFilters[label]))
	}
	params.Set("query", "{"+strings.Join(matchers, ",")+"}")
	return params.Encode(), nil
}

// escapeLokiLabelValue escapes special characters in LogQL label values.
func escapeLokiLabelValue(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return s
}

// convertLokiResponse converts Loki response to the desired format
func (s *LokiSource) convertLokiResponse(lokiData []byte) ([]OutputLog, error) {
	var lokiResponse LokiResponse
	if err := json.Unmarshal(lokiData, &lokiResponse); err != nil {
		return nil, fmt.Errorf("failed to unmarshal Loki response: %w", err)
	}

	logEntries := []OutputLog{}

	for _, result := range lokiResponse.Result {
		// Use stream labels for log queries, metric labels for metric queries.
		labels := result.Stream
		if labels == nil {
			labels = result.Metric
		}

		for _, value := range result.Values {
			if len(value) != 2 {
				continue // Skip invalid entries
			}

			// Parse timestamp: can be a JSON string (stream/log queries: nanoseconds)
			// or a JSON number (metric queries: unix seconds as float).
			var timestamp string
			var tsStr string
			if err := json.Unmarshal(value[0], &tsStr); err == nil {
				// Stream query: timestamp is a string of nanoseconds.
				timestampNs, err := strconv.ParseInt(tsStr, 10, 64)
				if err != nil {
					continue
				}
				timestamp = time.Unix(0, timestampNs).UTC().Format(time.RFC3339Nano)
			} else {
				// Metric query: timestamp is a float (unix seconds).
				var tsFloat float64
				if err := json.Unmarshal(value[0], &tsFloat); err != nil {
					continue
				}
				sec := int64(tsFloat)
				nsec := int64((tsFloat - float64(sec)) * 1e9)
				timestamp = time.Unix(sec, nsec).UTC().Format(time.RFC3339Nano)
			}

			// Parse the second element: always a string in both response types.
			var message string
			if err := json.Unmarshal(value[1], &message); err != nil {
				continue
			}

			severity := s.extractSeverity(message)

			logEntry := OutputLog{
				Timestamp: timestamp,
				Message:   message,
				Labels:    labels,
				Severity:  severity,
			}

			logEntries = append(logEntries, logEntry)
		}
	}

	return logEntries, nil
}

// extractSeverity determines the severity level of a log line.
//
// logparser.GuessLevel inspects the leading fields of the line — where a level
// conventionally appears — and understands glog, `level=` prefixes and the usual
// abbreviations. Matching on the whole line instead (the previous approach) reads
// the level off any log that merely mentions one in its text, e.g.
// `level=info msg="error count: 0"` classifies as error.
func (s *LokiSource) extractSeverity(message string) string {
	switch logparser.GuessLevel(message) {
	case logparser.LevelCritical:
		return "critical"
	case logparser.LevelError:
		return "error"
	case logparser.LevelWarning:
		return "warning"
	case logparser.LevelInfo:
		return "info"
	case logparser.LevelDebug:
		return "debug"
	default:
		return "unknown"
	}
}

// LokiResponse represents the structure of the Loki logs response
type LokiResponse struct {
	ResultType string `json:"resultType"`
	Result     []struct {
		Stream map[string]interface{} `json:"stream"`
		Metric map[string]interface{} `json:"metric"`
		Values [][]json.RawMessage    `json:"values"`
	} `json:"result"`
}

// LogEntry represents the desired output format
type LogEntry struct {
	Timestamp  string            `json:"timestamp"`
	Message    string            `json:"message"`
	StreamTags map[string]string `json:"streams_tags"`
	Severity   string            `json:"severity"`
}

// QueryLogGroup implements LogGroupSource for Loki.
// Uses LogQL metric queries (count_over_time + sum by) to aggregate error/critical logs
// grouped by namespace, pod, and level.
func (s *LokiSource) QueryLogGroup(ctx *security.RequestContext, req FetchLogGroupRequest) (LogGroupOutput, error) {
	// Fetch raw error log lines from Loki using a stream query, then group by message pattern in-memory.
	logql := s.buildLogGroupStreamQuery(req)

	logRequest := FetchLogRequest{
		AccountId: req.AccountId,
		Query:     logql,
		StartTime: req.StartTime,
		EndTime:   req.EndTime,
		Limit:     1000,
	}

	logs, err := s.QueryLogs(ctx, logRequest)
	if err != nil {
		return LogGroupOutput{}, fmt.Errorf("loki.QueryLogGroup: failed to fetch logs: %w", err)
	}

	return s.groupLogsByPattern(logs, req.EndTime), nil
}

// buildLogGroupStreamQuery builds a LogQL stream query that fetches candidate
// error/critical logs.
//
// The line filter is deliberately over-inclusive: it only narrows what crosses
// the wire, and groupLogsByPattern decides the actual level with
// logparser.GuessLevel. Anything this filter misses can never be grouped, so it
// errs towards recall — `err` also covers Err/ERROR/errors, `crit` covers
// critical, and `^E[0-9]{4}` covers glog (`E0301 12:00:00.000000 ...`), which
// spells errors without ever using the word.
func (s *LokiSource) buildLogGroupStreamQuery(req FetchLogGroupRequest) string {
	selector := `namespace=~".+"`

	selectedNamespace := common.GetString(req.Request, "selectedNamespace")
	selectedWorkload := common.GetString(req.Request, "selectedWorkload")

	if selectedNamespace != "" {
		selector = fmt.Sprintf(`namespace="%s"`, escapeLokiLabelValue(selectedNamespace))
	}
	if selectedWorkload != "" {
		selector += fmt.Sprintf(`, pod=~"%s-.*"`, escapeLokiLabelValue(selectedWorkload))
	}

	return fmt.Sprintf(`{%s} |~ "(?i)(err|crit|fatal|panic)|^E[0-9]{4}"`, selector)
}

// groupLogsByPattern groups raw log entries by message pattern hash and returns LogGroupOutput.
func (s *LokiSource) groupLogsByPattern(logs []OutputLog, endTime int64) LogGroupOutput {
	type groupEntry struct {
		hash      string
		sample    string
		namespace string
		workload  string
		container string
		level     string
		count     int64
		lastSeen  int64 // unix seconds of the newest line in the group
	}

	grouped := make(map[string]*groupEntry) // keyed by hash|namespace|workload|level

	for _, log := range logs {
		if log.Message == "" {
			continue
		}

		// The LogQL line filter matches on text, so it also returns lines that
		// merely mention an error (`level=info msg="error count: 0"`). Keep only
		// lines whose own level says they are errors.
		level := log.Severity
		if level != "error" && level != "critical" {
			continue
		}

		hash := generatePatternHash(log.Message)
		namespace, _ := log.Labels["namespace"].(string)
		pod, _ := log.Labels["pod"].(string)
		container, _ := log.Labels["container"].(string)
		workload := extractWorkloadFromPodName(pod)

		compositeKey := hash + "|" + namespace + "|" + workload + "|" + level

		entry, exists := grouped[compositeKey]
		if !exists {
			// Truncate sample for display
			sample := log.Message
			if runes := []rune(sample); len(runes) > 500 {
				sample = string(runes[:500])
			}

			entry = &groupEntry{
				hash:      hash,
				sample:    sample,
				namespace: namespace,
				workload:  workload,
				container: container,
				level:     level,
			}
			grouped[compositeKey] = entry
		}
		entry.count++

		if ts := logLastSeenUnix(log.Timestamp); ts > entry.lastSeen {
			entry.lastSeen = ts
		}
	}

	// Only used when a group's own lines carry no parseable timestamp.
	endTimeSec := logGroupWindowEndUnix(endTime)

	groups := make([]LogGroup, 0, len(grouped))
	for _, entry := range grouped {
		containerID := ""
		if entry.namespace != "" && entry.workload != "" {
			containerID = fmt.Sprintf("/k8s/%s/%s", entry.namespace, entry.workload)
		}

		lastSeen := entry.lastSeen
		if lastSeen <= 0 {
			lastSeen = endTimeSec
		}

		groups = append(groups, LogGroup{
			Sample:      entry.sample,
			Namespace:   entry.namespace,
			Workload:    entry.workload,
			Container:   entry.container,
			ContainerID: containerID,
			// entry.hash, not a re-hash of entry.sample: the sample is truncated
			// for display, so re-hashing it would emit a pattern_hash that isn't
			// the key this group was built on.
			PatternHash: entry.hash,
			Level:       entry.level,
			Count:       entry.count,
			Timestamps:  []int64{lastSeen},
			Values:      []float64{float64(entry.count)},
		})
	}

	// Sort by count descending
	sort.Slice(groups, func(i, j int) bool {
		return groups[i].Count > groups[j].Count
	})

	// Limit to top 100 groups
	if len(groups) > 100 {
		groups = groups[:100]
	}

	return LogGroupOutput{Groups: groups}
}

func (s *LokiSource) LabelValuesApplyCurrentFilters() {}
