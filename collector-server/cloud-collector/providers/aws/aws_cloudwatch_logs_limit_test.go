package aws

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// StartQueryInput.Limit supersedes a limit command inside the query string, so a query
// that caps itself must be sent without that parameter. These cases fix which queries
// count as self-capping.
func TestHasLimitCommand(t *testing.T) {
	tests := []struct {
		name  string
		query string
		want  bool
	}{
		{
			name:  "the reported query: a trailing limit the dropdown used to override",
			query: "fields @timestamp, @message | sort @timestamp desc | limit 5",
			want:  true,
		},
		{
			name:  "Insights commands are case-insensitive",
			query: "fields @timestamp, @message | LIMIT 5",
			want:  true,
		},
		{
			name:  "limit after a stats aggregation, as the in-app help suggests",
			query: "stats count(*) as cnt by @logStream | sort cnt desc | limit 10",
			want:  true,
		},
		{
			name:  "survives the stream filter scopeQueryToStreamPrefix prepends",
			query: scopeQueryToStreamPrefix("fields @timestamp, @message | limit 5", "i-0abc"),
			want:  true,
		},
		{
			name:  "newline-separated pipeline, the format StartQuery accepts",
			query: "fields @timestamp, @message\n| limit 20\n",
			want:  true,
		},
		{
			name:  "no limit command: the caller's row cap must still apply",
			query: "fields @timestamp, @message",
			want:  false,
		},
		{
			name:  "limit inside a regex literal is not a command",
			query: "fields @timestamp, @message | filter @message like /error|limit 5/",
			want:  false,
		},
		{
			name:  "limit inside a quoted string is not a command",
			query: `fields @timestamp, @message | filter @message = "rate|limit 5"`,
			want:  false,
		},
		{
			name:  "a field named limit is not a limit command",
			query: "fields @timestamp, limit",
			want:  false,
		},
		{
			name:  "limit without a row count is not a usable cap",
			query: "fields @timestamp, @message | limit",
			want:  false,
		},
		{
			name:  "empty query",
			query: "",
			want:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, hasLimitCommand(tt.query))
		})
	}
}
