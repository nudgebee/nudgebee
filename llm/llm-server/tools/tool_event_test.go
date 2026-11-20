package tools

import (
	"regexp"
	"strings"
	"testing"
)

func TestCastIsoTimestampLiterals(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "timestamp minus interval gets cast (the 22007 bug)",
			in:   "SELECT * FROM events WHERE starts_at >= '2026-06-23T08:31:42.807795Z' - INTERVAL '1 hour'",
			want: "SELECT * FROM events WHERE starts_at >= '2026-06-23T08:31:42.807795Z'::timestamp - INTERVAL '1 hour'",
		},
		{
			name: "both bounds of a window are cast",
			in:   "WHERE starts_at >= '2026-06-23T08:31:42Z' - INTERVAL '1 hour' AND starts_at <= '2026-06-23T08:31:42Z' + INTERVAL '1 hour'",
			want: "WHERE starts_at >= '2026-06-23T08:31:42Z'::timestamp - INTERVAL '1 hour' AND starts_at <= '2026-06-23T08:31:42Z'::timestamp + INTERVAL '1 hour'",
		},
		{
			name: "plain comparison literal still cast (harmless, valid)",
			in:   "WHERE starts_at = '2025-01-25 13:00:00'",
			want: "WHERE starts_at = '2025-01-25 13:00:00'::timestamp",
		},
		{
			name: "already-cast literal is not double-cast",
			in:   "WHERE starts_at >= '2026-06-23T08:31:42Z'::timestamp - INTERVAL '1 hour'",
			want: "WHERE starts_at >= '2026-06-23T08:31:42Z'::timestamp - INTERVAL '1 hour'",
		},
		{
			name: "interval duration literal is untouched",
			in:   "WHERE starts_at >= NOW() - INTERVAL '24 hours'",
			want: "WHERE starts_at >= NOW() - INTERVAL '24 hours'",
		},
		{
			name: "timestamp-shaped value right after INTERVAL keyword is left alone",
			in:   "WHERE starts_at >= NOW() - INTERVAL '2026-06-23 01:00:00'",
			want: "WHERE starts_at >= NOW() - INTERVAL '2026-06-23 01:00:00'",
		},
		{
			name: "2-digit timezone offset is matched and cast",
			in:   "WHERE starts_at >= '2026-06-23T08:31:42+02' - INTERVAL '1 hour'",
			want: "WHERE starts_at >= '2026-06-23T08:31:42+02'::timestamp - INTERVAL '1 hour'",
		},
		{
			name: "identifier ending in interval is not mistaken for the keyword",
			in:   "WHERE custom_interval '2026-06-23T08:31:42Z'",
			want: "WHERE custom_interval '2026-06-23T08:31:42Z'::timestamp",
		},
		{
			name: "date-only literal is untouched (no time component)",
			in:   "WHERE starts_at >= '2026-06-23'",
			want: "WHERE starts_at >= '2026-06-23'",
		},
		{
			name: "no timestamp literal is a no-op",
			in:   "SELECT * FROM events WHERE priority = 'high' LIMIT 5",
			want: "SELECT * FROM events WHERE priority = 'high' LIMIT 5",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := castIsoTimestampLiterals(tc.in); got != tc.want {
				t.Errorf("castIsoTimestampLiterals()\n  in:   %s\n  got:  %s\n  want: %s", tc.in, got, tc.want)
			}
		})
	}
}

func TestInjectIdPredicate(t *testing.T) {
	const view = `select * from (SELECT id::text FROM events WHERE cloud_account_id = 'acct-1'::uuid) as e`
	cases := []struct {
		name    string
		command string
		want    string
	}{
		{
			name:    "single id equality, spaced, gets pushed down typed",
			command: "select * from events where id = '812b3bb6-67ef-45de-a310-783c538cdb7e'",
			want:    `select * from (SELECT id::text FROM events WHERE id = '812b3bb6-67ef-45de-a310-783c538cdb7e'::uuid AND cloud_account_id = 'acct-1'::uuid) as e`,
		},
		{
			name:    "single id equality, no spaces, still matches",
			command: "select * from events where id='812b3bb6-67ef-45de-a310-783c538cdb7e'",
			want:    `select * from (SELECT id::text FROM events WHERE id = '812b3bb6-67ef-45de-a310-783c538cdb7e'::uuid AND cloud_account_id = 'acct-1'::uuid) as e`,
		},
		{
			name:    "case-insensitive ID keyword",
			command: "select * from events where ID = '812b3bb6-67ef-45de-a310-783c538cdb7e'",
			want:    `select * from (SELECT id::text FROM events WHERE id = '812b3bb6-67ef-45de-a310-783c538cdb7e'::uuid AND cloud_account_id = 'acct-1'::uuid) as e`,
		},
		{
			name:    "event_id column is not mistaken for id",
			command: "select * from events where event_id = '812b3bb6-67ef-45de-a310-783c538cdb7e'",
			want:    view,
		},
		{
			name:    "multiple ids (IN-list shaped) falls back unchanged, no unsafe single-id guess",
			command: "select * from events where id = '812b3bb6-67ef-45de-a310-783c538cdb7e' or id = '923c4cc7-78f0-56ef-b421-894649dee8f8'",
			want:    view,
		},
		{
			name:    "no id predicate at all is a no-op",
			command: "select * from events where priority = 'high' limit 5",
			want:    view,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := injectIdPredicate(view, tc.command); got != tc.want {
				t.Errorf("injectIdPredicate()\n  command: %s\n  got:     %s\n  want:    %s", tc.command, got, tc.want)
			}
		})
	}
}

// viewColumnListRe captures the column list of the first select that is not
// "select *", case-insensitively, up to its from.
var viewColumnListRe = regexp.MustCompile(`(?is)\bselect\s+([^*\s].*?)\s+from\b`)

// viewColumnAliasRe takes the alias from a "<expr> as <alias>" column line.
var viewColumnAliasRe = regexp.MustCompile(`(?i)\s+as\s+(\w+)$`)

// The description is the only schema agents other than "events" see, so its
// column list must match what both views return, and the queries it suggests
// must pass the validator.
func TestEventsExecuteDescriptionMatchesView(t *testing.T) {
	desc := EventsExecuteTool{}.Description()
	const marker = "Columns (no others exist): "
	i := strings.Index(desc, marker)
	if i == -1 {
		t.Fatalf("description has no %q list", marker)
	}
	list, _, ok := strings.Cut(desc[i+len(marker):], ".")
	if !ok {
		t.Fatalf("description column list has no terminating period")
	}
	listed := map[string]bool{}
	for _, c := range strings.Split(list, ",") {
		listed[strings.TrimSpace(c)] = true
	}

	for name, view := range map[string]string{"eventsViewWithRanking": eventsViewWithRanking, "eventsViewWithId": eventsViewWithId} {
		m := viewColumnListRe.FindStringSubmatch(view)
		if m == nil {
			t.Fatalf("%s: no column list (a select that is not select *)", name)
		}
		body := m[1]
		cols := map[string]bool{}
		for _, line := range strings.Split(body, "\n") {
			line, _, _ = strings.Cut(line, "--")
			col := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(line), ","))
			if col == "" {
				continue
			}
			if a := viewColumnAliasRe.FindStringSubmatch(col); a != nil {
				col = a[1]
			}
			col, _, _ = strings.Cut(col, "::")
			if j := strings.LastIndex(col, "."); j != -1 {
				col = col[j+1:]
			}
			cols[col] = true
		}
		for c := range cols {
			if !listed[c] {
				t.Errorf("%s returns %q but the description does not list it", name, c)
			}
		}
		for c := range listed {
			if !cols[c] {
				t.Errorf("description lists %q but %s does not return it", c, name)
			}
		}
	}

	for _, q := range []string{
		"SELECT evidences FROM events WHERE id = '8ff003dd-7d9c-4ec6-bee6-cacd13dc7956'",
		"SELECT jsonb_array_elements(evidences::jsonb)->>'type' FROM events WHERE id = '8ff003dd-7d9c-4ec6-bee6-cacd13dc7956'",
		"SELECT labels::jsonb->>'alertname' FROM events WHERE id = '8ff003dd-7d9c-4ec6-bee6-cacd13dc7956'",
	} {
		if err := sqlCheckSingleTable(q, "events"); err != nil {
			t.Errorf("suggested query %q is rejected: %v", q, err)
		}
		if !idLookupPredicateRe.MatchString(q) {
			t.Errorf("suggested query %q does not take the id-lookup path", q)
		}
	}
}
