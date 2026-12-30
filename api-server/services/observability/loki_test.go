package observability

import (
	"errors"
	"fmt"
	"net/url"
	"nudgebee/services/internal/testenv"
	"nudgebee/services/query"
	"nudgebee/services/relay"
	"strconv"
	"strings"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestExtractLabelSelectors(t *testing.T) {
	testCases := []struct {
		name     string
		where    query.QueryWhereClause
		expected string
		wantErr  bool
	}{
		{
			name: "Simple Eq operator",
			where: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"app": {query.Eq: "accounting"},
				},
			},
			expected: `app="accounting"`,
			wantErr:  false,
		},
		{
			name: "Simple Nq operator",
			where: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"env": {query.Nq: "dev"},
				},
			},
			expected: `env!="dev", env=~".+"`,
			wantErr:  false,
		},
		{
			name: "In operator",
			where: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"app": {query.In: []string{"accounting", "billing"}},
				},
			},
			expected: `app=~"accounting|billing"`,
			wantErr:  false,
		},
		{
			name: "NotIn operator",
			where: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"env": {query.NotIn: []string{"dev", "test"}},
				},
			},
			expected: `env!~"dev|test", env=~".+"`,
			wantErr:  false,
		},
		{
			name: "Multiple binary conditions (AND)",
			where: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"app": {query.Eq: "accounting"},
					"env": {query.Eq: "prod"},
				},
			},
			expected: `app="accounting", env="prod"`,
			wantErr:  false,
		},
		{
			name: "AND clause",
			where: query.QueryWhereClause{
				And: []query.QueryWhereClause{
					{
						Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
							"app": {query.Eq: "accounting"},
						},
					},
					{
						Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
							"env": {query.Eq: "prod"},
						},
					},
				},
			},
			expected: `app="accounting", env="prod"`,
			wantErr:  false,
		},
		{
			name: "OR clause - same field merges to regex",
			where: query.QueryWhereClause{
				Or: []query.QueryWhereClause{
					{
						Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
							"app": {query.Eq: "accounting"},
						},
					},
					{
						Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
							"app": {query.Eq: "billing"},
						},
					},
				},
			},
			expected: `app=~"accounting|billing"`,
			wantErr:  false,
		},
		{
			name: "OR clause - different fields (best effort)",
			where: query.QueryWhereClause{
				Or: []query.QueryWhereClause{
					{
						Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
							"app": {query.Eq: "accounting"},
						},
					},
					{
						Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
							"env": {query.Eq: "prod"},
						},
					},
				},
			},
			expected: `app="accounting", env="prod"`,
			wantErr:  false,
		},
		{
			name: "NOT clause",
			where: query.QueryWhereClause{
				Not: &query.QueryWhereClause{
					Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
						"app": {query.Eq: "accounting"},
					},
				},
			},
			expected: `app!="accounting", app=~".+"`,
			wantErr:  false,
		},
		{
			name: "NOT with regex operator",
			where: query.QueryWhereClause{
				Not: &query.QueryWhereClause{
					Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
						"app": {query.In: []string{"accounting", "billing"}},
					},
				},
			},
			expected: `app!~"accounting|billing", app=~".+"`,
			wantErr:  false,
		},
		{
			name: "Escape quotes in value",
			where: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"message": {query.Eq: `value with "quotes"`},
				},
			},
			expected: `message="value with \"quotes\""`,
			wantErr:  false,
		},
		{
			name: "Escape regex metacharacters in OR",
			where: query.QueryWhereClause{
				Or: []query.QueryWhereClause{
					{
						Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
							"app": {query.Eq: "test.prod"},
						},
					},
					{
						Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
							"app": {query.Eq: "test*dev"},
						},
					},
				},
			},
			expected: `app=~"test\\.prod|test\\*dev"`,
			wantErr:  false,
		},
		{
			name: "Complex nested AND and OR",
			where: query.QueryWhereClause{
				And: []query.QueryWhereClause{
					{
						Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
							"namespace": {query.Eq: "production"},
						},
					},
					{
						Or: []query.QueryWhereClause{
							{
								Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
									"app": {query.Eq: "accounting"},
								},
							},
							{
								Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
									"app": {query.Eq: "billing"},
								},
							},
						},
					},
				},
			},
			expected: `app=~"accounting|billing", namespace="production"`,
			wantErr:  false,
		},
		{
			name: "In operator with []interface{} type",
			where: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"app": {query.In: []interface{}{"accounting", "billing"}},
				},
			},
			expected: `app=~"accounting|billing"`,
			wantErr:  false,
		},
		{
			name: "Multiple values for same field with != operator",
			where: query.QueryWhereClause{
				Or: []query.QueryWhereClause{
					{
						Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
							"env": {query.Nq: "dev"},
						},
					},
					{
						Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
							"env": {query.Nq: "test"},
						},
					},
				},
			},
			expected: `env!~"dev|test", env=~".+"`,
			wantErr:  false,
		},
		{
			name: "Regex special chars in In operator",
			where: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"app": {query.In: []string{"api.v1", "api.v2"}},
				},
			},
			expected: `app=~"api\\.v1|api\\.v2"`,
			wantErr:  false,
		},
		// === CONTAINS Tests ===
		{
			name: "Contains operator on label (substring match)",
			where: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"pod": {query.Contains: "api"},
				},
			},
			expected: `pod=~".*api.*"`, // No anchors - matches substring
			wantErr:  false,
		},
		{
			name: "Contains with regex special chars",
			where: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"host": {query.Contains: "test.com"},
				},
			},
			expected: `host=~".*test\\.com.*"`, // Dot is escaped
			wantErr:  false,
		},
		{
			name: "Contains with empty string",
			where: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"pod": {query.Contains: ""},
				},
			},
			expected: `pod=~".*.*"`, // Matches anything (including empty)
			wantErr:  false,
		},
		// === LIKE Tests ===
		{
			name: "Like operator with trailing wildcard",
			where: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"pod": {query.Like: "api-%"},
				},
			},
			expected: `pod=~"^api-.*$"`, // Anchored - matches full string
			wantErr:  false,
		},
		{
			name: "Like with leading and trailing wildcards",
			where: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"pod": {query.Like: "%api%"},
				},
			},
			expected: `pod=~"^.*api.*$"`, // Anchored substring
			wantErr:  false,
		},
		{
			name: "Like with underscore wildcard (single char)",
			where: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"pod": {query.Like: "test_pod"},
				},
			},
			expected: `pod=~"^test.pod$"`, // _ becomes .
			wantErr:  false,
		},
		{
			name: "Like with only wildcard %",
			where: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"pod": {query.Like: "%"},
				},
			},
			expected: `pod=~"^.*$"`, // Matches anything
			wantErr:  false,
		},
		{
			name: "Like with only wildcard _",
			where: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"pod": {query.Like: "_"},
				},
			},
			expected: `pod=~"^.$"`, // Matches exactly one char
			wantErr:  false,
		},
		{
			name: "Like with empty string",
			where: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"pod": {query.Like: ""},
				},
			},
			expected: `pod=~"^$"`, // Matches only empty labels
			wantErr:  false,
		},
		{
			name: "Like with escaped percent (literal %)",
			where: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"value": {query.Like: `test\%value`},
				},
			},
			expected: `value=~"^test%value$"`, // Literal %
			wantErr:  false,
		},
		{
			name: "Like with escaped underscore (literal _)",
			where: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"value": {query.Like: `test\_value`},
				},
			},
			expected: `value=~"^test_value$"`, // Literal _
			wantErr:  false,
		},
		{
			name: "Like with escaped backslash",
			where: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"path": {query.Like: `path\\file%`},
				},
			},
			expected: `path=~"^path\\\\file.*$"`, // Literal \ followed by wildcard
			wantErr:  false,
		},
		{
			name: "Like with regex special chars (should be escaped)",
			where: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"value": {query.Like: `test.log`},
				},
			},
			expected: `value=~"^test\\.log$"`, // Dot is escaped (literal .)
			wantErr:  false,
		},
		// === ILIKE Tests ===
		{
			name: "ILike operator case-insensitive",
			where: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"pod": {query.ILike: "API-%"},
				},
			},
			expected: `pod=~"^(?i)API-.*$"`, // Case-insensitive with anchors
			wantErr:  false,
		},
		{
			name: "ILike with leading/trailing wildcards",
			where: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"pod": {query.ILike: "%API%"},
				},
			},
			expected: `pod=~"^(?i).*API.*$"`, // Case-insensitive contains
			wantErr:  false,
		},
		// === NLIKE Tests ===
		{
			name: "NLike operator (negative)",
			where: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"pod": {query.NLike: "test-%"},
				},
			},
			expected: `pod!~"^test-.*$", pod=~".+"`, // Negative match with anchors + positive existence
			wantErr:  false,
		},
		// === Combined Operations ===
		{
			name: "OR with Contains operators (should merge)",
			where: query.QueryWhereClause{
				Or: []query.QueryWhereClause{
					{Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
						"pod": {query.Contains: "api"},
					}},
					{Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
						"pod": {query.Contains: "web"},
					}},
				},
			},
			expected: `pod=~".*api.*|.*web.*"`, // Merged into alternation
			wantErr:  false,
		},
		{
			name: "NOT with Contains",
			where: query.QueryWhereClause{
				Not: &query.QueryWhereClause{
					Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
						"pod": {query.Contains: "test"},
					},
				},
			},
			expected: `pod!~".*test.*", pod=~".+"`, // Negated + positive existence
			wantErr:  false,
		},
		{
			name: "AND with Contains and Like",
			where: query.QueryWhereClause{
				And: []query.QueryWhereClause{
					{Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
						"namespace": {query.Contains: "prod"},
					}},
					{Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
						"pod": {query.Like: "api-%"},
					}},
				},
			},
			expected: `namespace=~".*prod.*", pod=~"^api-.*$"`, // Both conditions
			wantErr:  false,
		},

		// === SECURITY TESTS - Quote Escaping to Prevent LogQL Injection ===
		{
			name: "Contains with double quotes (LogQL injection prevention)",
			where: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"pod": {query.Contains: `test"injected`},
				},
			},
			expected: `pod=~".*test\"injected.*"`, // Quote is escaped
			wantErr:  false,
		},
		{
			name: "Like with double quotes (LogQL injection prevention)",
			where: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"pod": {query.Like: `api-"attack%`},
				},
			},
			expected: `pod=~"^api-\"attack.*$"`, // Quote is escaped
			wantErr:  false,
		},
		{
			name: "ILike with double quotes (LogQL injection prevention)",
			where: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"pod": {query.ILike: `API-"ATTACK%`},
				},
			},
			expected: `pod=~"^(?i)API-\"ATTACK.*$"`, // Quote is escaped
			wantErr:  false,
		},
		{
			name: "NLike with double quotes (LogQL injection prevention)",
			where: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"pod": {query.NLike: `test-"bad%`},
				},
			},
			expected: `pod!~"^test-\"bad.*$", pod=~".+"`, // Quote is escaped + positive existence
			wantErr:  false,
		},
		// === ICONTAINS Tests ===
		{
			name: "IContains operator on label (case-insensitive substring)",
			where: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"pod": {query.IContains: "api"},
				},
			},
			expected: `pod=~"(?i).*api.*"`,
			wantErr:  false,
		},
		{
			name: "IContains with mixed case input",
			where: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"pod": {query.IContains: "ErRoR"},
				},
			},
			expected: `pod=~"(?i).*ErRoR.*"`,
			wantErr:  false,
		},
		{
			name: "IContains with regex special chars (escaped)",
			where: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"host": {query.IContains: "test.com"},
				},
			},
			expected: `host=~"(?i).*test\\.com.*"`, // Dot is escaped
			wantErr:  false,
		},
		{
			name: "IContains with empty string (skipped)",
			where: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"pod": {query.IContains: ""},
				},
			},
			expected: ``, // Empty selector, filter skipped
			wantErr:  false,
		},
		{
			name: "IContains with double quotes (LogQL injection prevention)",
			where: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"pod": {query.IContains: `test"injected`},
				},
			},
			expected: `pod=~"(?i).*test\"injected.*"`, // Quote is escaped
			wantErr:  false,
		},
		// === NICONTAINS Tests ===
		{
			name: "NIContains operator",
			where: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"pod": {query.NIContains: "debug"},
				},
			},
			expected: `pod!~"(?i).*debug.*", pod=~".+"`,
			wantErr:  false,
		},
		{
			name: "NIContains with empty string (skipped)",
			where: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"pod": {query.NIContains: ""},
				},
			},
			expected: ``,
			wantErr:  false,
		},
		// === REGEX Tests ===
		{
			name: "Regex operator with valid pattern",
			where: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"pod": {query.Regex: "api-[0-9]+"},
				},
			},
			expected: `pod=~"api-[0-9]+"`,
			wantErr:  false,
		},
		{
			name: "Regex with alternation",
			where: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"pod": {query.Regex: "error|warning|fatal"},
				},
			},
			expected: `pod=~"error|warning|fatal"`,
			wantErr:  false,
		},
		{
			name: "Regex with quotes (escaped)",
			where: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"message": {query.Regex: `status="error"`},
				},
			},
			expected: `message=~"status=\"error\""`, // Quote is escaped
			wantErr:  false,
		},
		{
			name: "Regex with empty string (error)",
			where: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"pod": {query.Regex: ""},
				},
			},
			expected: "",
			wantErr:  true, // Should return validation error
		},
		{
			name: "Regex with invalid syntax (error)",
			where: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"pod": {query.Regex: "[unclosed"},
				},
			},
			expected: "",
			wantErr:  true, // Should detect invalid regex
		},
		// === NREGEX Tests ===
		{
			name: "NRegex operator",
			where: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"pod": {query.NRegex: "test-.*"},
				},
			},
			expected: `pod!~"test-.*", pod=~".+"`,
			wantErr:  false,
		},
		{
			name: "NRegex with empty string (error)",
			where: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"pod": {query.NRegex: ""},
				},
			},
			expected: "",
			wantErr:  true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			result, err := extractLabelSelectors(tc.where)
			if tc.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tc.expected, result)
			}
		})
	}
}

func TestEscapeLabelValue(t *testing.T) {
	testCases := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "No special characters",
			input:    "simple",
			expected: "simple",
		},
		{
			name:     "With quotes",
			input:    `value with "quotes"`,
			expected: `value with \"quotes\"`,
		},
		{
			name:     "Multiple quotes",
			input:    `"start" and "end"`,
			expected: `\"start\" and \"end\"`,
		},
		{
			name:     "Empty string",
			input:    "",
			expected: "",
		},
		{
			name:     "Trailing backslash",
			input:    `a\`,
			expected: `a\\`,
		},
		{
			name:     "Backslash before quote",
			input:    `a\"} or {x="`,
			expected: `a\\\"} or {x=\"`,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			result := escapeLabelValue(tc.input)
			assert.Equal(t, tc.expected, result)
		})
	}
}

func TestEscapeRegexValue(t *testing.T) {
	testCases := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "No special characters",
			input:    "simple",
			expected: "simple",
		},
		{
			name:     "Dot character",
			input:    "test.prod",
			expected: `test\.prod`,
		},
		{
			name:     "Asterisk character",
			input:    "test*dev",
			expected: `test\*dev`,
		},
		{
			name:     "Plus character",
			input:    "value+extra",
			expected: `value\+extra`,
		},
		{
			name:     "Question mark",
			input:    "what?",
			expected: `what\?`,
		},
		{
			name:     "Brackets and braces",
			input:    "test[0]{1}",
			expected: `test\[0\]\{1\}`,
		},
		{
			name:     "Pipe character",
			input:    "a|b",
			expected: `a\|b`,
		},
		{
			name:     "Parentheses",
			input:    "(test)",
			expected: `\(test\)`,
		},
		{
			name:     "Caret and dollar",
			input:    "^start$",
			expected: `\^start\$`,
		},
		{
			name:     "Backslash",
			input:    `path\to\file`,
			expected: `path\\to\\file`,
		},
		{
			name:     "Multiple special chars",
			input:    "a.b*c+d?e",
			expected: `a\.b\*c\+d\?e`,
		},
		{
			name:     "Empty string",
			input:    "",
			expected: "",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			result := escapeRegexValue(tc.input)
			assert.Equal(t, tc.expected, result)
		})
	}
}

func TestToStringArray(t *testing.T) {
	testCases := []struct {
		name     string
		input    interface{}
		expected []string
		wantErr  bool
	}{
		{
			name:     "String array",
			input:    []string{"a", "b", "c"},
			expected: []string{"a", "b", "c"},
			wantErr:  false,
		},
		{
			name:     "Interface array with strings",
			input:    []interface{}{"a", "b", "c"},
			expected: []string{"a", "b", "c"},
			wantErr:  false,
		},
		{
			name:     "Interface array with mixed types",
			input:    []interface{}{"string", 123, true},
			expected: []string{"string", "123", "true"},
			wantErr:  false,
		},
		{
			name:     "Empty string array",
			input:    []string{},
			expected: []string{},
			wantErr:  false,
		},
		{
			name:     "Empty interface array",
			input:    []interface{}{},
			expected: []string{},
			wantErr:  false,
		},
		{
			name:     "Invalid type - string",
			input:    "not an array",
			expected: nil,
			wantErr:  true,
		},
		{
			name:     "Invalid type - int",
			input:    123,
			expected: nil,
			wantErr:  true,
		},
		{
			name:     "Invalid type - map",
			input:    map[string]string{"key": "value"},
			expected: nil,
			wantErr:  true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			result, err := toStringArray(tc.input)
			if tc.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tc.expected, result)
			}
		})
	}
}

func TestNegateLabelSelector(t *testing.T) {
	testCases := []struct {
		name     string
		input    labelSelector
		expected labelSelector
	}{
		{
			name:     "Negate = to !=",
			input:    labelSelector{field: "app", operator: "=", value: "test"},
			expected: labelSelector{field: "app", operator: "!=", value: "test"},
		},
		{
			name:     "Negate != to =",
			input:    labelSelector{field: "app", operator: "!=", value: "test"},
			expected: labelSelector{field: "app", operator: "=", value: "test"},
		},
		{
			name:     "Negate =~ to !~",
			input:    labelSelector{field: "app", operator: "=~", value: "test.*"},
			expected: labelSelector{field: "app", operator: "!~", value: "test.*"},
		},
		{
			name:     "Negate !~ to =~",
			input:    labelSelector{field: "app", operator: "!~", value: "test.*"},
			expected: labelSelector{field: "app", operator: "=~", value: "test.*"},
		},
		{
			name:     "Unknown operator unchanged",
			input:    labelSelector{field: "app", operator: "unknown", value: "test"},
			expected: labelSelector{field: "app", operator: "unknown", value: "test"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			result := negateLabelSelector(tc.input)
			assert.Equal(t, tc.expected, result)
		})
	}
}

func TestBuildWhere(t *testing.T) {
	testCases := []struct {
		name     string
		where    query.QueryWhereClause
		expected string
	}{
		{
			name: "Contains operator on log message",
			where: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"log": {query.Contains: "error"},
				},
			},
			expected: `|= "error"`,
		},
		{
			name: "Contains with double quotes (LogQL injection prevention)",
			where: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"log": {query.Contains: `test"injected`},
				},
			},
			expected: `|= "test\"injected"`,
		},
		{
			name: "Eq operator on log message (same as Contains)",
			where: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"log": {query.Eq: "warning"},
				},
			},
			expected: `|= "warning"`,
		},
		{
			name: "Nq operator on log message",
			where: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"log": {query.Nq: "debug"},
				},
			},
			expected: `!= "debug"`,
		},
		{
			name: "Nq with double quotes (LogQL injection prevention)",
			where: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"log": {query.Nq: `test"attack`},
				},
			},
			expected: `!= "test\"attack"`,
		},
		{
			name: "Like operator with SQL pattern",
			where: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"log": {query.Like: "Error:%"},
				},
			},
			expected: `|~ "^Error:.*$"`,
		},
		{
			name: "Like with escaped percent (literal %)",
			where: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"log": {query.Like: `100\% complete`},
				},
			},
			expected: `|~ "^100% complete$"`,
		},
		{
			name: "Like with double quotes (LogQL injection prevention)",
			where: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"log": {query.Like: `Error: "bad%`},
				},
			},
			expected: `|~ "^Error: \"bad.*$"`,
		},
		{
			name: "ILike operator case-insensitive",
			where: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"log": {query.ILike: "ERROR:%"},
				},
			},
			expected: `|~ "^(?i)ERROR:.*$"`,
		},
		{
			name: "ILike with double quotes (LogQL injection prevention)",
			where: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"log": {query.ILike: `WARNING: "test%`},
				},
			},
			expected: `|~ "^(?i)WARNING: \"test.*$"`,
		},
		{
			name: "NLike operator (negative pattern)",
			where: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"log": {query.NLike: "debug:%"},
				},
			},
			expected: `!~ "^debug:.*$"`,
		},
		{
			name: "NLike with double quotes (LogQL injection prevention)",
			where: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"log": {query.NLike: `test"bad%`},
				},
			},
			expected: `!~ "^test\"bad.*$"`,
		},
		{
			name: "Multiple log filters with AND",
			where: query.QueryWhereClause{
				And: []query.QueryWhereClause{
					{Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
						"log": {query.Contains: "error"},
					}},
					{Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
						"log": {query.Nq: "debug"},
					}},
				},
			},
			expected: `|= "error" != "debug"`,
		},
		{
			name: "Empty where clause",
			where: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{},
			},
			expected: "",
		},
		// === ICONTAINS on log field ===
		{
			name: "IContains on log message",
			where: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"log": {query.IContains: "error"},
				},
			},
			expected: `|~ "(?i).*error.*"`,
		},
		{
			name: "IContains with special chars (escaped)",
			where: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"log": {query.IContains: "test.com"},
				},
			},
			expected: `|~ "(?i).*test\\.com.*"`,
		},
		{
			name: "IContains with quotes (escaped)",
			where: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"log": {query.IContains: `test"value`},
				},
			},
			expected: `|~ "(?i).*test\"value.*"`,
		},
		{
			name: "IContains with empty string (skipped)",
			where: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"log": {query.IContains: ""},
				},
			},
			expected: ``, // Empty string skipped
		},
		// === NICONTAINS on log field ===
		{
			name: "NIContains on log message",
			where: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"log": {query.NIContains: "debug"},
				},
			},
			expected: `!~ "(?i).*debug.*"`,
		},
		{
			name: "NIContains with empty string (skipped)",
			where: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"log": {query.NIContains: ""},
				},
			},
			expected: ``,
		},
		// === REGEX on log field ===
		{
			name: "Regex on log message",
			where: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"log": {query.Regex: "error|warning"},
				},
			},
			expected: `|~ "error|warning"`,
		},
		{
			name: "Regex with character class",
			where: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"log": {query.Regex: "[Ee]rror [0-9]+"},
				},
			},
			expected: `|~ "[Ee]rror [0-9]+"`,
		},
		{
			name: "Regex with quotes (escaped)",
			where: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"log": {query.Regex: `status="error"`},
				},
			},
			expected: `|~ "status=\"error\""`,
		},
		// === NREGEX on log field ===
		{
			name: "NRegex on log message",
			where: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"log": {query.NRegex: "test-.*"},
				},
			},
			expected: `!~ "test-.*"`,
		},
		// === OR over log content → single regex alternation (NOT `(|~ a or |~ b)`) ===
		{
			// "ERROR or FATAL" — the canonical agent emits two Contains branches.
			name: "OR of two Contains becomes one regex alternation",
			where: query.QueryWhereClause{
				Or: []query.QueryWhereClause{
					{Binary: map[string]map[query.BinaryWhereClauseType]interface{}{"log": {query.Contains: "ERROR"}}},
					{Binary: map[string]map[query.BinaryWhereClauseType]interface{}{"log": {query.Contains: "FATAL"}}},
				},
			},
			expected: `|~ "ERROR|FATAL"`,
		},
		{
			// "warning or error" via case-insensitive LIKE branches.
			name: "OR of two ILike branches scopes (?i) per branch",
			where: query.QueryWhereClause{
				Or: []query.QueryWhereClause{
					{Binary: map[string]map[query.BinaryWhereClauseType]interface{}{"log": {query.ILike: "%warning%"}}},
					{Binary: map[string]map[query.BinaryWhereClauseType]interface{}{"log": {query.ILike: "%error%"}}},
				},
			},
			expected: `|~ "(?i:.*warning.*)|(?i:.*error.*)"`,
		},
		{
			name: "OR of IContains branches escapes regex metacharacters",
			where: query.QueryWhereClause{
				Or: []query.QueryWhereClause{
					{Binary: map[string]map[query.BinaryWhereClauseType]interface{}{"log": {query.IContains: "time.out"}}},
					{Binary: map[string]map[query.BinaryWhereClauseType]interface{}{"log": {query.IContains: "conn"}}},
				},
			},
			expected: `|~ "(?i:.*time\\.out.*)|(?i:.*conn.*)"`,
		},
		{
			// Three branches, exercising > 2 alternation.
			name: "OR of three Contains branches",
			where: query.QueryWhereClause{
				Or: []query.QueryWhereClause{
					{Binary: map[string]map[query.BinaryWhereClauseType]interface{}{"log": {query.Contains: "error"}}},
					{Binary: map[string]map[query.BinaryWhereClauseType]interface{}{"log": {query.Contains: "fatal"}}},
					{Binary: map[string]map[query.BinaryWhereClauseType]interface{}{"log": {query.Contains: "panic"}}},
				},
			},
			expected: `|~ "error|fatal|panic"`,
		},
		{
			name: "OR of Regex branches preserves validated patterns",
			where: query.QueryWhereClause{
				Or: []query.QueryWhereClause{
					{Binary: map[string]map[query.BinaryWhereClauseType]interface{}{"log": {query.Regex: "5\\d\\d"}}},
					{Binary: map[string]map[query.BinaryWhereClauseType]interface{}{"log": {query.Regex: "4\\d\\d"}}},
				},
			},
			expected: `|~ "5\\d\\d|4\\d\\d"`,
		},
		{
			// OR mixing operators: a literal Contains branch with a case-insensitive
			// ILike branch — each fragment keeps its own case semantics.
			name: "OR mixing Contains and ILike branches",
			where: query.QueryWhereClause{
				Or: []query.QueryWhereClause{
					{Binary: map[string]map[query.BinaryWhereClauseType]interface{}{"log": {query.Contains: "ERROR"}}},
					{Binary: map[string]map[query.BinaryWhereClauseType]interface{}{"log": {query.ILike: "%warn%"}}},
				},
			},
			expected: `|~ "ERROR|(?i:.*warn.*)"`,
		},
		{
			// OR mixing a raw Regex branch with a case-insensitive IContains branch.
			name: "OR mixing Regex and IContains branches",
			where: query.QueryWhereClause{
				Or: []query.QueryWhereClause{
					{Binary: map[string]map[query.BinaryWhereClauseType]interface{}{"log": {query.Regex: `5\d\d`}}},
					{Binary: map[string]map[query.BinaryWhereClauseType]interface{}{"log": {query.IContains: "timeout"}}},
				},
			},
			expected: `|~ "5\\d\\d|(?i:.*timeout.*)"`,
		},
		{
			// OR mixing a literal Contains branch with a raw Regex branch.
			name: "OR mixing Contains and Regex branches",
			where: query.QueryWhereClause{
				Or: []query.QueryWhereClause{
					{Binary: map[string]map[query.BinaryWhereClauseType]interface{}{"log": {query.Contains: "OOMKilled"}}},
					{Binary: map[string]map[query.BinaryWhereClauseType]interface{}{"log": {query.Regex: `4\d\d`}}},
				},
			},
			expected: `|~ "OOMKilled|4\\d\\d"`,
		},
		{
			// Pure label-level OR (app=A OR app=B) is handled by the label-selector
			// extractor (merged into `app=~"A|B"`), so buildWhere emits no line filter.
			name: "OR of pure label conditions produces no line filter",
			where: query.QueryWhereClause{
				Or: []query.QueryWhereClause{
					{Binary: map[string]map[query.BinaryWhereClauseType]interface{}{"app": {query.Eq: "accounting"}}},
					{Binary: map[string]map[query.BinaryWhereClauseType]interface{}{"app": {query.Eq: "billing"}}},
				},
			},
			expected: ``,
		},
		{
			// OR mixing a content branch with a label branch: only the content
			// branch becomes a line filter; the label branch is left to the
			// selector extractor (skipped here).
			name: "OR with a content branch and a label branch keeps only the content filter",
			where: query.QueryWhereClause{
				Or: []query.QueryWhereClause{
					{Binary: map[string]map[query.BinaryWhereClauseType]interface{}{"log": {query.Contains: "error"}}},
					{Binary: map[string]map[query.BinaryWhereClauseType]interface{}{"app": {query.Eq: "payment"}}},
				},
			},
			expected: `|~ "error"`,
		},
		{
			// AND of a label-less content filter with an OR alternation — the OR
			// contributes one line filter, space-joined (implicit AND) with the rest.
			name: "AND of Contains with an OR alternation",
			where: query.QueryWhereClause{
				And: []query.QueryWhereClause{
					{Binary: map[string]map[query.BinaryWhereClauseType]interface{}{"log": {query.IContains: "timeout"}}},
					{Or: []query.QueryWhereClause{
						{Binary: map[string]map[query.BinaryWhereClauseType]interface{}{"log": {query.Contains: "warning"}}},
						{Binary: map[string]map[query.BinaryWhereClauseType]interface{}{"log": {query.Contains: "error"}}},
					}},
				},
			},
			expected: `|~ "(?i).*timeout.*" |~ "warning|error"`,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			result, err := buildWhere(tc.where)
			assert.NoError(t, err)
			assert.Equal(t, tc.expected, result)
		})
	}
}

// TestBuildWhereValidationErrors tests error cases for buildWhere
func TestBuildWhereValidationErrors(t *testing.T) {
	testCases := []struct {
		name          string
		where         query.QueryWhereClause
		expectedError string
	}{
		{
			name: "Regex with empty string",
			where: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"log": {query.Regex: ""},
				},
			},
			expectedError: "regex pattern cannot be empty",
		},
		{
			name: "Regex with invalid syntax",
			where: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"log": {query.Regex: "[unclosed"},
				},
			},
			expectedError: "invalid regex syntax",
		},
		{
			name: "NRegex with empty string",
			where: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"log": {query.NRegex: ""},
				},
			},
			expectedError: "regex pattern cannot be empty",
		},
		// === OR branches that cannot be expressed as a line-filter alternation ===
		{
			name: "OR branch with a negation operator is rejected",
			where: query.QueryWhereClause{
				Or: []query.QueryWhereClause{
					{Binary: map[string]map[query.BinaryWhereClauseType]interface{}{"log": {query.Contains: "error"}}},
					{Binary: map[string]map[query.BinaryWhereClauseType]interface{}{"log": {query.NIContains: "debug"}}},
				},
			},
			expectedError: "cannot be used inside an _or content filter",
		},
		{
			name: "OR branch combining a log filter with a label condition is rejected",
			where: query.QueryWhereClause{
				Or: []query.QueryWhereClause{
					{Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
						"log": {query.Contains: "error"},
						"app": {query.Eq: "payment"},
					}},
				},
			},
			expectedError: "may not combine a log content filter with a label condition",
		},
		{
			name: "OR branch with nested boolean clause is rejected",
			where: query.QueryWhereClause{
				Or: []query.QueryWhereClause{
					{Binary: map[string]map[query.BinaryWhereClauseType]interface{}{"log": {query.Contains: "error"}}},
					{And: []query.QueryWhereClause{
						{Binary: map[string]map[query.BinaryWhereClauseType]interface{}{"log": {query.Contains: "fatal"}}},
					}},
				},
			},
			expectedError: "nested boolean clauses are not supported",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := buildWhere(tc.where)
			assert.Error(t, err)
			assert.Contains(t, err.Error(), tc.expectedError)
		})
	}
}

func TestBuildLokiQuery(t *testing.T) {
	s := &LokiSource{}

	testCases := []struct {
		name     string
		request  LogsQueryBuilderRequest
		expected string
		wantErr  bool
	}{
		{
			name: "Simple label selector",
			request: LogsQueryBuilderRequest{
				Where: query.QueryWhereClause{
					Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
						"app": {query.Eq: "accounting"},
					},
				},
			},
			expected: `{app="accounting"}`,
			wantErr:  false,
		},
		{
			name: "Label selector with AND",
			request: LogsQueryBuilderRequest{
				Where: query.QueryWhereClause{
					And: []query.QueryWhereClause{
						{
							Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
								"app": {query.Eq: "accounting"},
							},
						},
						{
							Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
								"env": {query.Eq: "prod"},
							},
						},
					},
				},
			},
			expected: `{app="accounting", env="prod"}  `, // buildWhere adds trailing spaces
			wantErr:  false,
		},
		{
			name: "Empty where clause",
			request: LogsQueryBuilderRequest{
				Where: query.QueryWhereClause{},
			},
			expected: `{}`,
			wantErr:  false,
		},
		{
			name: "Contains operator on namespace label",
			request: LogsQueryBuilderRequest{
				Where: query.QueryWhereClause{
					And: []query.QueryWhereClause{
						{
							Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
								"namespace": {query.Contains: "nudgebee"},
							},
						},
					},
				},
			},
			expected: `{namespace=~".*nudgebee.*"}`,
			wantErr:  false,
		},
		{
			name: "Like operator on pod label",
			request: LogsQueryBuilderRequest{
				Where: query.QueryWhereClause{
					Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
						"pod": {query.Like: "api-%"},
					},
				},
			},
			expected: `{pod=~"^api-.*$"}`,
			wantErr:  false,
		},
		{
			name: "Combined namespace label and log message filters",
			request: LogsQueryBuilderRequest{
				Where: query.QueryWhereClause{
					And: []query.QueryWhereClause{
						{
							Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
								"namespace": {query.Contains: "nudgebee"},
								"log":       {query.Contains: "INFO"},
							},
						},
					},
				},
			},
			expected: `{namespace=~".*nudgebee.*"} |= "INFO"`,
			wantErr:  false,
		},
		{
			// End-to-end real shape: label selectors (app + namespace) plus an OR
			// over log content → `{app=...,namespace=...} |~ "a|b"`. This is exactly
			// the "ERROR or FATAL for app services-server in namespace nudgebee"
			// query that previously emitted invalid `(|~ a or |~ b)` LogQL.
			name: "Label selectors with OR content alternation",
			request: LogsQueryBuilderRequest{
				Where: query.QueryWhereClause{
					Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
						"app":       {query.Eq: "services-server"},
						"namespace": {query.Eq: "nudgebee"},
					},
					Or: []query.QueryWhereClause{
						{Binary: map[string]map[query.BinaryWhereClauseType]interface{}{"log": {query.ILike: "%error%"}}},
						{Binary: map[string]map[query.BinaryWhereClauseType]interface{}{"log": {query.ILike: "%fatal%"}}},
					},
				},
			},
			expected: `{app="services-server", namespace="nudgebee"} |~ "(?i:.*error.*)|(?i:.*fatal.*)"`,
			wantErr:  false,
		},
		{
			// trace_id is not an indexed stream label — it must render as a line
			// filter, with a catch-all selector since trace correlation is not
			// scoped to a namespace (traces cross namespaces).
			name: "Trace id alone becomes line filter with catch-all selector",
			request: LogsQueryBuilderRequest{
				Where: query.QueryWhereClause{
					Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
						"trace_id": {query.Eq: "bf2edd20410b130854122b3cbe75e002"},
					},
				},
			},
			expected: `{namespace=~".+"} |= "bf2edd20410b130854122b3cbe75e002"`,
			wantErr:  false,
		},
		{
			name: "Trace id with label selector keeps the label and adds line filter",
			request: LogsQueryBuilderRequest{
				Where: query.QueryWhereClause{
					And: []query.QueryWhereClause{
						{
							Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
								"namespace": {query.Eq: "demo"},
							},
						},
						{
							Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
								"trace_id": {query.Eq: "bf2edd20410b130854122b3cbe75e002"},
							},
						},
					},
				},
			},
			expected: `{namespace="demo"}  |= "bf2edd20410b130854122b3cbe75e002"`,
			wantErr:  false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			result, err := s.BuildLokiQuery(tc.request)
			if tc.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tc.expected, result)
			}
		})
	}
}

// TestCanonicalToLokiQuery exercises the FULL canonical→provider→LogQL pipeline
// the services-server runs for a Loki account: the agent emits a provider-
// independent canonical `where` (fields like `content`), which is field-renamed
// via the source's label mapping (`convertWhereClauseWithMApping` +
// LokiSource.GetLabelMapping → content→log) and then turned into LogQL by
// BuildLokiQuery. The `where` shapes below are exactly what the LOG_AGENT_V2
// canonical agent generates for the corresponding questions (verified live in
// TestCanonicalLogQueryGeneration_Live), so this pins that each correct canonical
// query yields the correct — and Loki-parseable — LogQL.
func TestCanonicalToLokiQuery(t *testing.T) {
	s := &LokiSource{}
	mapping := s.GetLabelMapping() // canonical → loki: {"content"|"_body"|"message" → "log"}

	bin := func(m map[string]map[query.BinaryWhereClauseType]interface{}) query.QueryWhereClause {
		return query.QueryWhereClause{Binary: m}
	}

	testCases := []struct {
		name      string
		question  string                 // the NL question the agent answered
		canonical query.QueryWhereClause // canonical `where` the agent emitted (pre-resolution)
		expected  string                 // LogQL after resolution + BuildLokiQuery
	}{
		{
			name:     "app + namespace + content ilike",
			question: "errors in app relay-server in namespace nudgebee",
			canonical: bin(map[string]map[query.BinaryWhereClauseType]interface{}{
				"app":       {query.Eq: "relay-server"},
				"namespace": {query.Eq: "nudgebee"},
				"content":   {query.ILike: "%error%"},
			}),
			expected: `{app="relay-server", namespace="nudgebee"} |~ "^(?i).*error.*$"`,
		},
		{
			// `_body` is llm-server's canonical log-text token, advertised on every
			// provider (tool_logs.go QueryLabels) and emitted far more often than
			// `content` — it MUST resolve to the same line filter. Unmapped it renders
			// as `{_body=~"..."}`, a stream-label matcher that silently returns nothing.
			// Verbatim shape of a real logs_execute_v2 call captured on dev.
			name:     "pod + namespace + _body like (llm-server's canonical body token)",
			question: "stderr lines from pod app-dev-c6b96cd79-2fwpv in namespace nudgebee",
			canonical: bin(map[string]map[query.BinaryWhereClauseType]interface{}{
				"pod":       {query.Eq: "app-dev-c6b96cd79-2fwpv"},
				"namespace": {query.Eq: "nudgebee"},
				"_body":     {query.Like: "%stderr%"},
			}),
			expected: `{namespace="nudgebee", pod="app-dev-c6b96cd79-2fwpv"} |~ "^.*stderr.*$"`,
		},
		{
			// Same question, same expected LogQL, via the other spelling — pins that the
			// two tokens are interchangeable rather than two independent code paths.
			name:     "_body and content are interchangeable",
			question: "stderr lines from pod app-dev-c6b96cd79-2fwpv in namespace nudgebee",
			canonical: bin(map[string]map[query.BinaryWhereClauseType]interface{}{
				"pod":       {query.Eq: "app-dev-c6b96cd79-2fwpv"},
				"namespace": {query.Eq: "nudgebee"},
				"content":   {query.Like: "%stderr%"},
			}),
			expected: `{namespace="nudgebee", pod="app-dev-c6b96cd79-2fwpv"} |~ "^.*stderr.*$"`,
		},
		{
			// `message` is the canonical spelling every producer converges on (#39573).
			// Unmapped it renders as `{message=~"..."}` — a stream-label matcher that
			// matches nothing and returns HTTP 200, the same silent-empty failure
			// `_body` had. It must produce the identical line filter.
			name:     "message resolves to the same line filter as content",
			question: "errors in app relay-server in namespace nudgebee",
			canonical: bin(map[string]map[query.BinaryWhereClauseType]interface{}{
				"app":       {query.Eq: "relay-server"},
				"namespace": {query.Eq: "nudgebee"},
				"message":   {query.ILike: "%error%"},
			}),
			expected: `{app="relay-server", namespace="nudgebee"} |~ "^(?i).*error.*$"`,
		},
		{
			name:     "OR over two error levels (ERROR or FATAL)",
			question: "ERROR or FATAL logs for app services-server in namespace nudgebee",
			canonical: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"app":       {query.Eq: "services-server"},
					"namespace": {query.Eq: "nudgebee"},
				},
				Or: []query.QueryWhereClause{
					bin(map[string]map[query.BinaryWhereClauseType]interface{}{"content": {query.ILike: "%ERROR%"}}),
					bin(map[string]map[query.BinaryWhereClauseType]interface{}{"content": {query.ILike: "%FATAL%"}}),
				},
			},
			expected: `{app="services-server", namespace="nudgebee"} |~ "(?i:.*ERROR.*)|(?i:.*FATAL.*)"`,
		},
		{
			name:     "namespace-only OR over status codes (401 or 403)",
			question: "401 or 403 errors in namespace nudgebee",
			canonical: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"namespace": {query.Eq: "nudgebee"},
				},
				Or: []query.QueryWhereClause{
					bin(map[string]map[query.BinaryWhereClauseType]interface{}{"content": {query.ILike: "%401%"}}),
					bin(map[string]map[query.BinaryWhereClauseType]interface{}{"content": {query.ILike: "%403%"}}),
				},
			},
			expected: `{namespace="nudgebee"} |~ "(?i:.*401.*)|(?i:.*403.*)"`,
		},
		{
			name:     "content filter AND an OR over severities",
			question: "ERROR or WARN logs mentioning database for app llm-server in namespace nudgebee",
			canonical: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"app":       {query.Eq: "llm-server"},
					"namespace": {query.Eq: "nudgebee"},
					"content":   {query.ILike: "%database%"},
				},
				Or: []query.QueryWhereClause{
					bin(map[string]map[query.BinaryWhereClauseType]interface{}{"content": {query.ILike: "%ERROR%"}}),
					bin(map[string]map[query.BinaryWhereClauseType]interface{}{"content": {query.ILike: "%WARN%"}}),
				},
			},
			expected: `{app="llm-server", namespace="nudgebee"} |~ "^(?i).*database.*$" |~ "(?i:.*ERROR.*)|(?i:.*WARN.*)"`,
		},
		{
			name:     "exclusion via _and + _nlike (error but not healthz)",
			question: "error logs for app services-server in namespace nudgebee excluding any line containing healthz",
			canonical: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"app":       {query.Eq: "services-server"},
					"namespace": {query.Eq: "nudgebee"},
				},
				And: []query.QueryWhereClause{
					bin(map[string]map[query.BinaryWhereClauseType]interface{}{"content": {query.ILike: "%error%"}}),
					bin(map[string]map[query.BinaryWhereClauseType]interface{}{"content": {query.NLike: "%healthz%"}}),
				},
			},
			expected: `{app="services-server", namespace="nudgebee"} |~ "^(?i).*error.*$" !~ "^.*healthz.*$"`,
		},
		{
			name:     "pure label OR (app A or app B) merges into a selector alternation",
			question: "logs for app accounting or billing in namespace production",
			canonical: query.QueryWhereClause{
				Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
					"namespace": {query.Eq: "production"},
				},
				Or: []query.QueryWhereClause{
					bin(map[string]map[query.BinaryWhereClauseType]interface{}{"app": {query.Eq: "accounting"}}),
					bin(map[string]map[query.BinaryWhereClauseType]interface{}{"app": {query.Eq: "billing"}}),
				},
			},
			expected: `{app=~"accounting|billing", namespace="production"}`,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			resolved := convertWhereClauseWithMApping(tc.canonical, mapping)
			logql, err := s.BuildLokiQuery(LogsQueryBuilderRequest{Where: resolved})
			assert.NoError(t, err, "question: %s", tc.question)
			assert.Equal(t, tc.expected, logql, "question: %s", tc.question)
		})
	}
}

func TestEnsureCompleteLokiQuery(t *testing.T) {
	s := &LokiSource{}
	startTime := int64(1672531200000) // 2023-01-01 00:00:00 UTC in milliseconds
	endTime := int64(1672534800000)   // 2023-01-01 01:00:00 UTC in milliseconds

	testCases := []struct {
		name          string
		inputRequest  FetchLogRequest
		expectedQuery string
		expectError   bool
	}{
		{
			name: "Empty query string",
			inputRequest: FetchLogRequest{
				StartTime: startTime,
				EndTime:   endTime,
				Limit:     100,
				QueryRequest: LogsQueryBuilderRequest{
					Where: query.QueryWhereClause{
						Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
							"app": {query.Eq: "nudgebee"},
						},
					},
				},
			},
			expectedQuery: "direction=backward&end=" + strconv.FormatInt(endTime*1000000, 10) + "&limit=100&query=%7Bapp%3D%22nudgebee%22%7D&start=" + strconv.FormatInt(startTime*1000000, 10),
			expectError:   false,
		},
		{
			name: "Raw LogQL query",
			inputRequest: FetchLogRequest{
				Query:     `{job="api"}`,
				StartTime: startTime,
				EndTime:   endTime,
				Limit:     200,
			},
			expectedQuery: "direction=backward&end=" + strconv.FormatInt(endTime*1000000, 10) + "&limit=200&query=%7Bjob%3D%22api%22%7D&start=" + strconv.FormatInt(startTime*1000000, 10),
			expectError:   false,
		},
		{
			name: "Partial URL query with limit",
			inputRequest: FetchLogRequest{
				Query:     `query={job="api"}&limit=50`,
				StartTime: startTime,
				EndTime:   endTime,
				Limit:     200, // This should be ignored
			},
			expectedQuery: "direction=backward&end=" + strconv.FormatInt(endTime*1000000, 10) + "&limit=50&query=%7Bjob%3D%22api%22%7D&start=" + strconv.FormatInt(startTime*1000000, 10),
			expectError:   false,
		},
		{
			name: "Full URL query",
			inputRequest: FetchLogRequest{
				Query:     `query={job="api"}&start=1672531000000000&end=1672534000000000&limit=25&direction=forward`,
				StartTime: startTime, // Should be ignored
				EndTime:   endTime,   // Should be ignored
				Limit:     200,       // Should be ignored
			},
			expectedQuery: "direction=forward&end=1672534000000000&limit=25&query=%7Bjob%3D%22api%22%7D&start=1672531000000000",
			expectError:   false,
		},
		{
			name: "Query with no 'query' parameter, should treat whole string as logql",
			inputRequest: FetchLogRequest{
				Query:     `{app="test"}`,
				StartTime: startTime,
				EndTime:   endTime,
			},
			expectedQuery: "direction=backward&end=" + strconv.FormatInt(endTime*1000000, 10) + "&query=%7Bapp%3D%22test%22%7D&start=" + strconv.FormatInt(startTime*1000000, 10),
			expectError:   false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			req := tc.inputRequest // Make a copy to avoid modification issues
			actualQuery, err := s.ensureCompleteLokiQuery(&req)

			if tc.expectError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
				// Parse both actual and expected queries to compare them regardless of parameter order.
				parsedActual, _ := url.ParseQuery(actualQuery)
				parsedExpected, _ := url.ParseQuery(tc.expectedQuery)
				assert.Equal(t, parsedExpected, parsedActual)
			}
		})
	}
}

// ==================== End-to-End Tests ====================
// The following tests use gomonkey to mock relay.Execute and test the full flow
// Note: mockRequestContext is defined in loggly_test.go and shared across test files

const (
	testAccountID = testenv.FakeAccountID
	testStartTime = int64(1770967207187)
	testEndTime   = int64(1771572007187)
)

// createMockLogsResponse creates a realistic mock relay response for QueryLogs
func createMockLogsResponse(numLogs int) map[string]any {
	values := make([][]string, numLogs)
	for i := 0; i < numLogs; i++ {
		timestamp := fmt.Sprintf("167253120%d000000000", i)
		message := fmt.Sprintf("Log message %d", i)
		if i%2 == 0 {
			message = "Error: " + message
		} else {
			message = "Info: " + message
		}
		values[i] = []string{timestamp, message}
	}

	return map[string]any{
		"data": map[string]any{
			"data": map[string]any{
				"data": map[string]any{
					"result": []map[string]any{
						{
							"stream": map[string]any{
								"app": "accounting",
								"env": "prod",
							},
							"values": values,
						},
					},
				},
			},
		},
	}
}

// createMockLabelsResponse creates a realistic mock relay response for QueryLabels
func createMockLabelsResponse(labels []string) map[string]any {
	labelInterfaces := make([]interface{}, len(labels))
	for i, l := range labels {
		labelInterfaces[i] = l
	}

	return map[string]any{
		"data": map[string]any{
			"data": map[string]any{
				"data": labelInterfaces,
			},
		},
	}
}

// createMockLabelValuesResponse creates a realistic mock relay response for QueryLabelValues
func createMockLabelValuesResponse(values []string) map[string]any {
	valueInterfaces := make([]interface{}, len(values))
	for i, v := range values {
		valueInterfaces[i] = v
	}

	return map[string]any{
		"data": map[string]any{
			"data": map[string]any{
				"data": valueInterfaces,
			},
		},
	}
}

// TestLokiSource_QueryLogs_E2E tests the complete QueryLogs flow with various request bodies
func TestLokiSource_QueryLogs_E2E(t *testing.T) {
	patches := gomonkey.NewPatches()
	defer patches.Reset()

	testCases := []struct {
		name          string
		request       FetchLogRequest
		mockResponse  map[string]any
		mockError     error
		expectedLogs  int
		expectedError string
		validateRelay func(t *testing.T, relayReq relay.RelayExecuteRequest)
	}{
		{
			name: "Simple equality query",
			request: FetchLogRequest{
				AccountId: testAccountID,
				QueryRequest: LogsQueryBuilderRequest{
					Where: query.QueryWhereClause{
						Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
							"app": {query.Eq: "accounting"},
						},
					},
				},
				StartTime: testStartTime,
				EndTime:   testEndTime,
				Limit:     100,
			},
			mockResponse: createMockLogsResponse(2),
			expectedLogs: 2,
			validateRelay: func(t *testing.T, relayReq relay.RelayExecuteRequest) {
				assert.Equal(t, testAccountID, relayReq.Body.AccountID)
				assert.Equal(t, "query_loki", relayReq.Body.ActionName)
				queryParam := relayReq.Body.ActionParams["query"].(string)
				assert.Contains(t, queryParam, "app%3D%22accounting%22") // URL-encoded {app="accounting"}
			},
		},
		{
			name: "Multiple labels AND",
			request: FetchLogRequest{
				AccountId: testAccountID,
				QueryRequest: LogsQueryBuilderRequest{
					Where: query.QueryWhereClause{
						Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
							"app": {query.Eq: "accounting"},
							"env": {query.Eq: "prod"},
						},
					},
				},
				StartTime: testStartTime,
				EndTime:   testEndTime,
				Limit:     100,
			},
			mockResponse: createMockLogsResponse(3),
			expectedLogs: 3,
			validateRelay: func(t *testing.T, relayReq relay.RelayExecuteRequest) {
				queryParam := relayReq.Body.ActionParams["query"].(string)
				assert.Contains(t, queryParam, "app")
				assert.Contains(t, queryParam, "env")
			},
		},
		{
			name: "IN operator regex",
			request: FetchLogRequest{
				AccountId: testAccountID,
				QueryRequest: LogsQueryBuilderRequest{
					Where: query.QueryWhereClause{
						Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
							"app": {query.In: []string{"accounting", "billing"}},
						},
					},
				},
				StartTime: testStartTime,
				EndTime:   testEndTime,
				Limit:     100,
			},
			mockResponse: createMockLogsResponse(2),
			expectedLogs: 2,
			validateRelay: func(t *testing.T, relayReq relay.RelayExecuteRequest) {
				queryParam := relayReq.Body.ActionParams["query"].(string)
				assert.Contains(t, queryParam, "app")
			},
		},
		{
			name: "NOT IN operator",
			request: FetchLogRequest{
				AccountId: testAccountID,
				QueryRequest: LogsQueryBuilderRequest{
					Where: query.QueryWhereClause{
						Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
							"env": {query.NotIn: []string{"dev", "test"}},
						},
					},
				},
				StartTime: testStartTime,
				EndTime:   testEndTime,
				Limit:     100,
			},
			mockResponse: createMockLogsResponse(1),
			expectedLogs: 1,
		},
		{
			name: "Contains operator",
			request: FetchLogRequest{
				AccountId: testAccountID,
				QueryRequest: LogsQueryBuilderRequest{
					Where: query.QueryWhereClause{
						Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
							"pod": {query.Contains: "api"},
						},
					},
				},
				StartTime: testStartTime,
				EndTime:   testEndTime,
				Limit:     100,
			},
			mockResponse: createMockLogsResponse(2),
			expectedLogs: 2,
		},
		{
			name: "Like operator",
			request: FetchLogRequest{
				AccountId: testAccountID,
				QueryRequest: LogsQueryBuilderRequest{
					Where: query.QueryWhereClause{
						Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
							"pod": {query.Like: "api-%"},
						},
					},
				},
				StartTime: testStartTime,
				EndTime:   testEndTime,
				Limit:     100,
			},
			mockResponse: createMockLogsResponse(1),
			expectedLogs: 1,
		},
		{
			name: "ILike operator case insensitive",
			request: FetchLogRequest{
				AccountId: testAccountID,
				QueryRequest: LogsQueryBuilderRequest{
					Where: query.QueryWhereClause{
						Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
							"pod": {query.ILike: "API-%"},
						},
					},
				},
				StartTime: testStartTime,
				EndTime:   testEndTime,
				Limit:     100,
			},
			mockResponse: createMockLogsResponse(2),
			expectedLogs: 2,
		},
		{
			name: "Complex nested AND OR",
			request: FetchLogRequest{
				AccountId: testAccountID,
				QueryRequest: LogsQueryBuilderRequest{
					Where: query.QueryWhereClause{
						And: []query.QueryWhereClause{
							{
								Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
									"namespace": {query.Eq: "production"},
								},
							},
							{
								Or: []query.QueryWhereClause{
									{
										Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
											"app": {query.Eq: "accounting"},
										},
									},
									{
										Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
											"app": {query.Eq: "billing"},
										},
									},
								},
							},
						},
					},
				},
				StartTime: testStartTime,
				EndTime:   testEndTime,
				Limit:     100,
			},
			mockResponse: createMockLogsResponse(3),
			expectedLogs: 3,
		},
		{
			name: "NOT clause",
			request: FetchLogRequest{
				AccountId: testAccountID,
				QueryRequest: LogsQueryBuilderRequest{
					Where: query.QueryWhereClause{
						Not: &query.QueryWhereClause{
							Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
								"app": {query.Eq: "accounting"},
							},
						},
					},
				},
				StartTime: testStartTime,
				EndTime:   testEndTime,
				Limit:     100,
			},
			mockResponse: createMockLogsResponse(2),
			expectedLogs: 2,
		},
		{
			name: "Raw LogQL query",
			request: FetchLogRequest{
				AccountId: testAccountID,
				Query:     `{job="api"}`,
				StartTime: testStartTime,
				EndTime:   testEndTime,
				Limit:     200,
			},
			mockResponse: createMockLogsResponse(5),
			expectedLogs: 5,
			validateRelay: func(t *testing.T, relayReq relay.RelayExecuteRequest) {
				queryParam := relayReq.Body.ActionParams["query"].(string)
				assert.Contains(t, queryParam, "job")
			},
		},
		{
			name: "Partial URL query",
			request: FetchLogRequest{
				AccountId: testAccountID,
				Query:     `query={job="api"}&limit=50`,
				StartTime: testStartTime,
				EndTime:   testEndTime,
				Limit:     200, // This will be ignored
			},
			mockResponse: createMockLogsResponse(4),
			expectedLogs: 4,
		},
		{
			name: "Default limit becomes 5000",
			request: FetchLogRequest{
				AccountId: testAccountID,
				QueryRequest: LogsQueryBuilderRequest{
					Where: query.QueryWhereClause{
						Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
							"app": {query.Eq: "test"},
						},
					},
				},
				StartTime: testStartTime,
				EndTime:   testEndTime,
				Limit:     0, // Should become 5000
			},
			mockResponse: createMockLogsResponse(1),
			expectedLogs: 1,
		},
		{
			name: "Limit exceeds maximum",
			request: FetchLogRequest{
				AccountId: testAccountID,
				QueryRequest: LogsQueryBuilderRequest{
					Where: query.QueryWhereClause{
						Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
							"app": {query.Eq: "test"},
						},
					},
				},
				StartTime: testStartTime,
				EndTime:   testEndTime,
				Limit:     5001,
			},
			expectedError: "limit exceeds maximum of 5000",
		},
		{
			name: "With StepInterval",
			request: FetchLogRequest{
				AccountId: testAccountID,
				QueryRequest: LogsQueryBuilderRequest{
					Where: query.QueryWhereClause{
						Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
							"app": {query.Eq: "test"},
						},
					},
				},
				StartTime:    1672531200000,
				EndTime:      1672534800000,
				Limit:        100,
				StepInterval: 60,
			},
			mockResponse: createMockLogsResponse(2),
			expectedLogs: 2,
		},
		{
			name: "Empty results",
			request: FetchLogRequest{
				AccountId: testAccountID,
				QueryRequest: LogsQueryBuilderRequest{
					Where: query.QueryWhereClause{
						Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
							"app": {query.Eq: "nonexistent"},
						},
					},
				},
				StartTime: testStartTime,
				EndTime:   testEndTime,
				Limit:     100,
			},
			mockResponse: createMockLogsResponse(0),
			expectedLogs: 0,
		},
		{
			name: "Relay error",
			request: FetchLogRequest{
				AccountId: testAccountID,
				QueryRequest: LogsQueryBuilderRequest{
					Where: query.QueryWhereClause{
						Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
							"app": {query.Eq: "test"},
						},
					},
				},
				StartTime: testStartTime,
				EndTime:   testEndTime,
				Limit:     100,
			},
			mockError:     errors.New("relay connection failed"),
			expectedError: "failed to execute loki query",
		},
		{
			name: "Empty account ID - rejected before relay",
			request: FetchLogRequest{
				StartTime: testStartTime,
				EndTime:   testEndTime,
				Limit:     100,
			},
			expectedError: "account ID is required",
		},
		{
			name: "Empty query and empty where clause - rejected before relay (issue #30998)",
			request: FetchLogRequest{
				AccountId: testAccountID,
				StartTime: testStartTime,
				EndTime:   testEndTime,
				Limit:     100,
			},
			expectedError: "query must contain at least one label selector",
		},
		{
			name: "Whitespace-only query and empty where clause - rejected before relay (issue #30998)",
			request: FetchLogRequest{
				AccountId: testAccountID,
				Query:     "   \t\n",
				StartTime: testStartTime,
				EndTime:   testEndTime,
				Limit:     100,
			},
			expectedError: "query must contain at least one label selector",
		},
		{
			name: "Malformed response - string error",
			request: FetchLogRequest{
				AccountId: testAccountID,
				QueryRequest: LogsQueryBuilderRequest{
					Where: query.QueryWhereClause{
						Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
							"app": {query.Eq: "test"},
						},
					},
				},
				StartTime: testStartTime,
				EndTime:   testEndTime,
				Limit:     100,
			},
			mockResponse: map[string]any{
				"data": "error: invalid query",
			},
			expectedError: "received an error response from the service",
		},
		{
			name: "Malformed response - missing nested data",
			request: FetchLogRequest{
				AccountId: testAccountID,
				QueryRequest: LogsQueryBuilderRequest{
					Where: query.QueryWhereClause{
						Binary: map[string]map[query.BinaryWhereClauseType]interface{}{
							"app": {query.Eq: "test"},
						},
					},
				},
				StartTime: testStartTime,
				EndTime:   testEndTime,
				Limit:     100,
			},
			mockResponse: map[string]any{
				"data": map[string]any{},
			},
			expectedError: "data2 field not found or is nil",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			patches.Reset()
			patches.ApplyFunc(relay.Execute,
				func(relayReq relay.RelayExecuteRequest) (map[string]any, error) {
					if tc.validateRelay != nil {
						tc.validateRelay(t, relayReq)
					}
					if tc.mockError != nil {
						return nil, tc.mockError
					}
					return tc.mockResponse, nil
				})

			ctx := mockRequestContext()
			source := &LokiSource{}

			logs, err := source.QueryLogs(ctx, tc.request)

			if tc.expectedError != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.expectedError)
			} else {
				require.NoError(t, err)
				assert.Len(t, logs, tc.expectedLogs)
				// Validate log structure for non-empty results
				if tc.expectedLogs > 0 {
					assert.NotEmpty(t, logs[0].Timestamp)
					assert.NotEmpty(t, logs[0].Message)
					assert.NotNil(t, logs[0].Labels)
				}
			}
		})
	}
}

// TestLokiSource_QueryLabels_E2E tests the complete QueryLabels flow
func TestLokiSource_QueryLabels_E2E(t *testing.T) {
	patches := gomonkey.NewPatches()
	defer patches.Reset()

	testCases := []struct {
		name           string
		request        FetchLogLabelRequest
		mockResponse   map[string]any
		mockError      error
		expectedLabels []string
		expectedError  string
	}{
		{
			name: "Success with query parameter",
			request: FetchLogLabelRequest{
				AccountId:         testAccountID,
				LogProvider:       "loki",
				LogProviderSource: "grafana",
				Request: map[string]any{
					"query": "{app=\"test\"}",
				},
				StartTime: testStartTime,
				EndTime:   testEndTime,
			},
			mockResponse:   createMockLabelsResponse([]string{"app", "env", "pod", "namespace"}),
			expectedLabels: []string{"app", "env", "pod", "namespace"},
		},
		{
			name: "Success without query parameter",
			request: FetchLogLabelRequest{
				AccountId:         testAccountID,
				LogProvider:       "loki",
				LogProviderSource: "grafana",
				Request:           map[string]any{},
				StartTime:         testStartTime,
				EndTime:           testEndTime,
			},
			mockResponse:   createMockLabelsResponse([]string{"app", "env"}),
			expectedLabels: []string{"app", "env"},
		},
		{
			name: "Success with nil request",
			request: FetchLogLabelRequest{
				AccountId:         testAccountID,
				LogProvider:       "loki",
				LogProviderSource: "grafana",
				Request:           nil,
				StartTime:         testStartTime,
				EndTime:           testEndTime,
			},
			mockResponse:   createMockLabelsResponse([]string{"pod"}),
			expectedLabels: []string{"pod"},
		},
		{
			name: "Empty label list",
			request: FetchLogLabelRequest{
				AccountId:         testAccountID,
				LogProvider:       "loki",
				LogProviderSource: "grafana",
				Request:           map[string]any{},
				StartTime:         testStartTime,
				EndTime:           testEndTime,
			},
			mockResponse:   createMockLabelsResponse([]string{}),
			expectedLabels: []string{},
		},
		{
			name: "Single label",
			request: FetchLogLabelRequest{
				AccountId:         testAccountID,
				LogProvider:       "loki",
				LogProviderSource: "grafana",
				Request:           map[string]any{},
				StartTime:         testStartTime,
				EndTime:           testEndTime,
			},
			mockResponse:   createMockLabelsResponse([]string{"container"}),
			expectedLabels: []string{"container"},
		},
		{
			name: "Labels with special characters",
			request: FetchLogLabelRequest{
				AccountId:         testAccountID,
				LogProvider:       "loki",
				LogProviderSource: "grafana",
				Request:           map[string]any{},
				StartTime:         testStartTime,
				EndTime:           testEndTime,
			},
			mockResponse:   createMockLabelsResponse([]string{"workload_namespace", "service_name"}),
			expectedLabels: []string{"workload_namespace", "service_name"},
		},
		{
			// Loki returns {"status":"success"} with no data array when the
			// query is valid but the time range holds no logs (e.g. past
			// retention). This must be an empty result, not an error.
			name: "Success with no data (past retention)",
			request: FetchLogLabelRequest{
				AccountId:         testAccountID,
				LogProvider:       "loki",
				LogProviderSource: "grafana",
				Request:           map[string]any{},
				StartTime:         testStartTime,
				EndTime:           testEndTime,
			},
			mockResponse: map[string]any{
				"data": map[string]any{
					"data": map[string]any{
						"status": "success",
					},
				},
			},
			expectedLabels: []string{},
		},
		{
			name: "Relay error",
			request: FetchLogLabelRequest{
				AccountId:         testAccountID,
				LogProvider:       "loki",
				LogProviderSource: "grafana",
				Request:           map[string]any{},
				StartTime:         testStartTime,
				EndTime:           testEndTime,
			},
			mockError:     errors.New("relay connection failed"),
			expectedError: "failed to execute loki query",
		},
		{
			name: "Malformed response - missing data field",
			request: FetchLogLabelRequest{
				AccountId:         testAccountID,
				LogProvider:       "loki",
				LogProviderSource: "grafana",
				Request:           map[string]any{},
				StartTime:         testStartTime,
				EndTime:           testEndTime,
			},
			mockResponse: map[string]any{
				"data": map[string]any{},
			},
			expectedError: "nested 'data' field not found",
		},
		{
			name: "Malformed response - data not array",
			request: FetchLogLabelRequest{
				AccountId:         testAccountID,
				LogProvider:       "loki",
				LogProviderSource: "grafana",
				Request:           map[string]any{},
				StartTime:         testStartTime,
				EndTime:           testEndTime,
			},
			mockResponse: map[string]any{
				"data": map[string]any{
					"data": map[string]any{
						"data": "not an array",
					},
				},
			},
			expectedError: "expected 'data' to be a slice",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			patches.Reset()
			patches.ApplyFunc(relay.Execute,
				func(relayReq relay.RelayExecuteRequest) (map[string]any, error) {
					assert.Equal(t, testAccountID, relayReq.Body.AccountID)
					assert.Equal(t, "query_loki_labels", relayReq.Body.ActionName)
					if tc.mockError != nil {
						return nil, tc.mockError
					}
					return tc.mockResponse, nil
				})

			ctx := mockRequestContext()
			source := &LokiSource{}

			labels, err := source.QueryLabels(ctx, tc.request)

			if tc.expectedError != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.expectedError)
			} else {
				require.NoError(t, err)
				assert.Len(t, labels, len(tc.expectedLabels))
				for i, expectedLabel := range tc.expectedLabels {
					assert.Equal(t, expectedLabel, labels[i].Label)
					assert.NotNil(t, labels[i].Attributes)
				}
			}
		})
	}
}

// TestLokiSource_QueryLabelValues_E2E tests the complete QueryLabelValues flow
func TestLokiSource_QueryLabelValues_E2E(t *testing.T) {
	patches := gomonkey.NewPatches()
	defer patches.Reset()

	testCases := []struct {
		name           string
		request        FetchLogLabelValuesRequest
		mockResponse   map[string]any
		mockError      error
		expectedValues []string
		expectedError  string
	}{
		{
			name: "Success - app label values",
			request: FetchLogLabelValuesRequest{
				LabelName:         "app",
				AccountId:         testAccountID,
				LogProvider:       "loki",
				LogProviderSource: "grafana",
				Request: map[string]any{
					"query": "{namespace=\"production\"}",
				},
				StartTime: testStartTime,
				EndTime:   testEndTime,
				CurrentFilters: map[string]string{
					"env": "prod",
				},
			},
			mockResponse:   createMockLabelValuesResponse([]string{"accounting", "billing", "api"}),
			expectedValues: []string{"accounting", "billing", "api"},
		},
		{
			name: "Success - env label values",
			request: FetchLogLabelValuesRequest{
				LabelName:         "env",
				AccountId:         testAccountID,
				LogProvider:       "loki",
				LogProviderSource: "grafana",
				Request: map[string]any{
					"query": "{app=\"test\"}",
				},
				StartTime:      testStartTime,
				EndTime:        testEndTime,
				CurrentFilters: map[string]string{},
			},
			mockResponse:   createMockLabelValuesResponse([]string{"dev", "test", "prod"}),
			expectedValues: []string{"dev", "test", "prod"},
		},
		{
			name: "Success - pod label values",
			request: FetchLogLabelValuesRequest{
				LabelName:         "pod",
				AccountId:         testAccountID,
				LogProvider:       "loki",
				LogProviderSource: "grafana",
				Request:           map[string]any{},
				StartTime:         testStartTime,
				EndTime:           testEndTime,
			},
			mockResponse:   createMockLabelValuesResponse([]string{"api-pod-123", "api-pod-456"}),
			expectedValues: []string{"api-pod-123", "api-pod-456"},
		},
		{
			name: "Success - namespace label values",
			request: FetchLogLabelValuesRequest{
				LabelName:         "namespace",
				AccountId:         testAccountID,
				LogProvider:       "loki",
				LogProviderSource: "grafana",
				Request:           map[string]any{},
				StartTime:         testStartTime,
				EndTime:           testEndTime,
			},
			mockResponse:   createMockLabelValuesResponse([]string{"production", "staging"}),
			expectedValues: []string{"production", "staging"},
		},
		{
			name: "Success - workload_namespace with underscore",
			request: FetchLogLabelValuesRequest{
				LabelName:         "workload_namespace",
				AccountId:         testAccountID,
				LogProvider:       "loki",
				LogProviderSource: "grafana",
				Request:           map[string]any{},
				StartTime:         testStartTime,
				EndTime:           testEndTime,
			},
			mockResponse:   createMockLabelValuesResponse([]string{"kube-system", "default"}),
			expectedValues: []string{"kube-system", "default"},
		},
		{
			name: "Single value",
			request: FetchLogLabelValuesRequest{
				LabelName:         "container",
				AccountId:         testAccountID,
				LogProvider:       "loki",
				LogProviderSource: "grafana",
				Request:           map[string]any{},
				StartTime:         testStartTime,
				EndTime:           testEndTime,
			},
			mockResponse:   createMockLabelValuesResponse([]string{"main"}),
			expectedValues: []string{"main"},
		},
		{
			name: "Empty value list",
			request: FetchLogLabelValuesRequest{
				LabelName:         "nonexistent",
				AccountId:         testAccountID,
				LogProvider:       "loki",
				LogProviderSource: "grafana",
				Request:           map[string]any{},
				StartTime:         testStartTime,
				EndTime:           testEndTime,
			},
			mockResponse:   createMockLabelValuesResponse([]string{}),
			expectedValues: []string{},
		},
		{
			name: "Values with special characters",
			request: FetchLogLabelValuesRequest{
				LabelName:         "service_name",
				AccountId:         testAccountID,
				LogProvider:       "loki",
				LogProviderSource: "grafana",
				Request:           map[string]any{},
				StartTime:         testStartTime,
				EndTime:           testEndTime,
			},
			mockResponse:   createMockLabelValuesResponse([]string{"api-v1.0", "api-v2.0"}),
			expectedValues: []string{"api-v1.0", "api-v2.0"},
		},
		{
			name: "Relay error",
			request: FetchLogLabelValuesRequest{
				LabelName:         "app",
				AccountId:         testAccountID,
				LogProvider:       "loki",
				LogProviderSource: "grafana",
				Request:           map[string]any{},
				StartTime:         testStartTime,
				EndTime:           testEndTime,
			},
			mockError:     errors.New("relay connection failed"),
			expectedError: "failed to execute loki query",
		},
		{
			name: "Malformed response - missing data field",
			request: FetchLogLabelValuesRequest{
				LabelName:         "app",
				AccountId:         testAccountID,
				LogProvider:       "loki",
				LogProviderSource: "grafana",
				Request:           map[string]any{},
				StartTime:         testStartTime,
				EndTime:           testEndTime,
			},
			mockResponse: map[string]any{
				"data": map[string]any{},
			},
			expectedError: "nested 'data' field not found",
		},
		{
			name: "Malformed response - data not array",
			request: FetchLogLabelValuesRequest{
				LabelName:         "app",
				AccountId:         testAccountID,
				LogProvider:       "loki",
				LogProviderSource: "grafana",
				Request:           map[string]any{},
				StartTime:         testStartTime,
				EndTime:           testEndTime,
			},
			mockResponse: map[string]any{
				"data": map[string]any{
					"data": map[string]any{
						"data": "not an array",
					},
				},
			},
			expectedError: "expected 'data' to be a slice",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			patches.Reset()
			patches.ApplyFunc(relay.Execute,
				func(relayReq relay.RelayExecuteRequest) (map[string]any, error) {
					assert.Equal(t, testAccountID, relayReq.Body.AccountID)
					assert.Equal(t, "query_grafana_loki_label_values", relayReq.Body.ActionName)
					// Validate label parameter is passed
					labelParam, ok := relayReq.Body.ActionParams["label"]
					if ok {
						assert.Equal(t, tc.request.LabelName, labelParam)
					}
					if tc.mockError != nil {
						return nil, tc.mockError
					}
					return tc.mockResponse, nil
				})

			ctx := mockRequestContext()
			source := &LokiSource{}

			values, err := source.QueryLabelValues(ctx, tc.request)

			if tc.expectedError != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.expectedError)
			} else {
				require.NoError(t, err)
				assert.Len(t, values, len(tc.expectedValues))
				for i, expectedValue := range tc.expectedValues {
					assert.Equal(t, expectedValue, values[i].Value)
					assert.NotNil(t, values[i].Attributes)
				}
			}
		})
	}
}

func TestLokiExtractSeverity(t *testing.T) {
	s := &LokiSource{}

	tests := []struct {
		name    string
		message string
		want    string
	}{
		{"logfmt error", `level=error msg="connection refused"`, "error"},
		{"logfmt info", `level=info msg="listening on :8080"`, "info"},
		{"logfmt warn", `level=warn msg="retrying"`, "warning"},
		{"logfmt debug", `level=debug msg="cache hit"`, "debug"},
		{"bracketed error", `[ERROR] failed to start`, "error"},
		{"glog error", `E0301 12:00:00.000000       1 reflector.go:1 watch failed`, "error"},
		{"glog info", `I0301 12:00:00.000000       1 server.go:1 serving`, "info"},
		{"json error", `{"level":"error","msg":"db down"}`, "error"},

		// The reason the UI showed a wall of info-level rows: matching the word
		// "error" anywhere in the line reads the level off the message text.
		{"info log that mentions an error is not an error", `level=info msg="error count: 0"`, "info"},
		{"info log about error handling is not an error", `level=info msg="error handler registered"`, "info"},

		// "critical" was absent from the old chain, so critical lines fell
		// through to the default and were reported as info.
		{"critical is not info", `level=critical msg="disk full"`, "critical"},
		{"fatal maps to critical", `level=fatal msg="cannot bind port"`, "critical"},

		{"unparseable line", `>>>>`, "unknown"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, s.extractSeverity(tt.message))
		})
	}
}

func TestLokiGroupLogsByPattern(t *testing.T) {
	s := &LokiSource{}
	labels := map[string]any{"namespace": "prod", "pod": "api-7d9f4b6c5d-x2k9p", "container": "api"}

	logLine := func(msg string) OutputLog {
		return OutputLog{Message: msg, Labels: labels, Severity: s.extractSeverity(msg)}
	}

	t.Run("Lines differing only in variable data collapse into one group", func(t *testing.T) {
		out := s.groupLogsByPattern([]OutputLog{
			logLine(`level=error msg="failed to connect to db: timeout after 30.1ms"`),
			logLine(`level=error msg="failed to connect to db: timeout after 29.7ms"`),
			logLine(`level=error msg="failed to connect to db: timeout after 31.2ms"`),
		}, 1784210110)

		require.Len(t, out.Groups, 1, "one error reported three times is one group")
		assert.Equal(t, int64(3), out.Groups[0].Count)
		assert.Equal(t, "error", out.Groups[0].Level)
		assert.Equal(t, "prod", out.Groups[0].Namespace)
		assert.Equal(t, "api", out.Groups[0].Workload)
	})

	t.Run("Non-error lines are dropped", func(t *testing.T) {
		out := s.groupLogsByPattern([]OutputLog{
			logLine(`level=info msg="error count: 0"`),
			logLine(`level=info msg="listening on :8080"`),
			logLine(`level=debug msg="cache hit"`),
		}, 1784210110)

		assert.Empty(t, out.Groups, "the line filter matches text; only real errors survive")
	})

	t.Run("Distinct errors stay in distinct groups", func(t *testing.T) {
		out := s.groupLogsByPattern([]OutputLog{
			logLine(`level=error msg="failed to connect to db"`),
			logLine(`level=error msg="user authentication rejected"`),
		}, 1784210110)

		assert.Len(t, out.Groups, 2)
	})

	t.Run("Critical lines are kept and labelled critical", func(t *testing.T) {
		out := s.groupLogsByPattern([]OutputLog{
			logLine(`level=critical msg="disk full"`),
		}, 1784210110)

		require.Len(t, out.Groups, 1)
		assert.Equal(t, "critical", out.Groups[0].Level)
	})

	t.Run("pattern_hash is the key the group was built on", func(t *testing.T) {
		long := `level=error msg="` + strings.Repeat("payload ", 200) + `failed"`
		out := s.groupLogsByPattern([]OutputLog{logLine(long)}, 1784210110)

		require.Len(t, out.Groups, 1)
		// Sample is truncated for display; the hash must not be derived from it.
		assert.Equal(t, generatePatternHash(long), out.Groups[0].PatternHash)
	})
}

func TestLokiGroupLogsByPatternLastSeen(t *testing.T) {
	s := &LokiSource{}
	labels := map[string]any{"namespace": "prod", "pod": "api-7d9f4b6c5d-x2k9p", "container": "api"}

	// Well inside any plausible query window, so a group reporting the window end
	// instead of its own last line is unmistakable.
	const (
		windowEndMs = int64(1784210110000) // 2026-07-17T02:55:10Z
		oldTs       = "2026-07-17T00:00:00Z"
		newTs       = "2026-07-17T02:00:00Z"
	)

	logLine := func(ts, msg string) OutputLog {
		return OutputLog{Timestamp: ts, Message: msg, Labels: labels, Severity: s.extractSeverity(msg)}
	}

	t.Run("A group reports its own newest line, not the query window end", func(t *testing.T) {
		out := s.groupLogsByPattern([]OutputLog{
			logLine(oldTs, `level=error msg="db timeout"`),
			logLine(newTs, `level=error msg="db timeout"`),
		}, windowEndMs)

		require.Len(t, out.Groups, 1)
		wantSec, err := ParseDateToMillis(newTs)
		require.NoError(t, err)
		assert.Equal(t, []int64{wantSec / 1000}, out.Groups[0].Timestamps)
	})

	t.Run("Groups report different times from each other", func(t *testing.T) {
		// The bug this replaces: every row rendered the same "Last Time", because
		// the window end was stamped onto every group.
		out := s.groupLogsByPattern([]OutputLog{
			logLine(oldTs, `level=error msg="db timeout"`),
			logLine(newTs, `level=error msg="auth rejected"`),
		}, windowEndMs)

		require.Len(t, out.Groups, 2)
		assert.NotEqual(t, out.Groups[0].Timestamps[0], out.Groups[1].Timestamps[0])
		for _, g := range out.Groups {
			assert.NotEqual(t, windowEndMs/1000, g.Timestamps[0], "group fell back to the window end")
		}
	})

	t.Run("Unparseable timestamps fall back to the window end", func(t *testing.T) {
		out := s.groupLogsByPattern([]OutputLog{
			logLine("not-a-timestamp", `level=error msg="db timeout"`),
		}, windowEndMs)

		require.Len(t, out.Groups, 1)
		assert.Equal(t, []int64{windowEndMs / 1000}, out.Groups[0].Timestamps)
	})
}

func TestLokiScopedLabelValuesQuery(t *testing.T) {
	got, err := lokiScopedLabelValuesQuery("start=1000&end=2000", map[string]string{"namespace": "demo", "app": "we\"ird\n"})
	require.NoError(t, err)
	params, err := url.ParseQuery(got)
	require.NoError(t, err)
	assert.Equal(t, `{app="we\"ird\n",namespace="demo"}`, params.Get("query"))
	assert.Equal(t, "1000", params.Get("start"), "the caller's window is kept")
	assert.Equal(t, "2000", params.Get("end"))

	_, err = lokiScopedLabelValuesQuery("", map[string]string{`namespace="x"} or {a`: "b"})
	assert.Error(t, err, "a label name cannot carry selector syntax")
}

// Sources that apply CurrentFilters / label_matchers say so; FetchLogLabelValues and
// FetchMetricLabelValues refuse the filters for every other source.
func TestScopedLabelValuesSources(t *testing.T) {
	for _, src := range []LogSource{&LokiSource{}, &LokiSaasSource{}, &OtelClickhouseLogSource{}, &SolarWindsLogSource{}, &SplunkEnterpriseLogSource{}} {
		_, ok := src.(ScopedLogLabelValuesSource)
		assert.Truef(t, ok, "%T", src)
	}
	for _, src := range []MetricSource{&PrometheusMetricSource{}, &PrometheusSaasMetricSource{}, &SL1MetricSource{}} {
		_, ok := src.(ScopedMetricLabelValuesSource)
		assert.Truef(t, ok, "%T", src)
	}
	_, ok := LogSource(&ElasticSaasSource{}).(ScopedLogLabelValuesSource)
	assert.False(t, ok)
	_, ok = MetricSource(&DatadogMetricSource{}).(ScopedMetricLabelValuesSource)
	assert.False(t, ok)
}

// Every value written into a quoted LogQL matcher stays inside it, and label
// names, which are written bare, must be valid.
func TestExtractLabelSelectors_EscapesValuesAndNames(t *testing.T) {
	binary := func(field string, op query.BinaryWhereClauseType, val any) query.QueryWhereClause {
		return query.QueryWhereClause{Binary: map[string]map[query.BinaryWhereClauseType]interface{}{field: {op: val}}}
	}
	testCases := []struct {
		name     string
		where    query.QueryWhereClause
		expected string
		wantErr  bool
	}{
		{"Eq with backslash", binary("app", query.Eq, `a\`), `app="a\\"`, false},
		{"In with quote", binary("app", query.In, []any{`a"b`, "c"}), `app=~"a\"b|c"`, false},
		{"NotIn with quote and backslash", binary("app", query.NotIn, []any{`a\"`}), `app!~"a\\\\\"", app=~".+"`, false},
		{
			name: "Eq values merged by OR keep their quotes escaped",
			where: query.QueryWhereClause{Or: []query.QueryWhereClause{
				binary("app", query.Eq, `a"b`),
				binary("app", query.Eq, "c.d"),
			}},
			expected: `app=~"a\"b|c\\.d"`,
		},
		{"Label name with a brace", binary(`app"} or {x`, query.Eq, "a"), "", true},
		{"Label name with a comment", binary("app #", query.Eq, "a"), "", true},
		{"Label name starting with a digit", binary("1app", query.Eq, "a"), "", true},
		{"Label name with a colon", binary("a:b", query.Eq, "a"), "", true},
		{"Valid label name", binary("_app_1", query.Eq, "a"), `_app_1="a"`, false},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			result, err := extractLabelSelectors(tc.where)
			if tc.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.expected, result)
		})
	}
}
