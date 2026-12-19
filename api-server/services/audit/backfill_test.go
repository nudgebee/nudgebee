package audit

import (
	"strings"
	"testing"
)

// What fn_audit_trigger stored for a jira_configurations UPDATE between V700
// (2026-05-16) and V895 (2026-08-25): the whole row as Postgres JSON text,
// password included.
const jiraTriggerRow = `{"id": "8a1c2f00-0000-4000-8000-000000000001", "url": "https://acme.atlassian.net", "password": "jira-pass-1", "username": "ops@acme.example", "tenant_id": "t-1", "created_at": "2026-06-01T10:00:00"}`

func TestRedactStoredJSON_JiraTriggerRowFromTheV700Window(t *testing.T) {
	got := redactStoredJSON(jiraTriggerRow)
	if strings.Contains(got, "jira-pass-1") {
		t.Fatalf("password survived: %s", got)
	}
	for _, keep := range []string{"https://acme.atlassian.net", "ops@acme.example", "8a1c2f00-0000-4000-8000-000000000001"} {
		if !strings.Contains(got, keep) {
			t.Errorf("lost %q: %s", keep, got)
		}
	}
}

// A clean row stored by the trigger has Postgres's JSON spacing; re-encoding it
// would change the text without changing anything in it, and the backfill would
// rewrite every such row.
func TestRedactStoredJSON_LeavesCleanRowsByteForByte(t *testing.T) {
	for _, v := range []string{
		`{"id": "x", "title": "Disk full", "priority": 2, "labels": ["a", "b"]}`,
		`null`,
		``,
		`"plain string"`,
		`{"password":"[REDACTED]","user":"ops"}`,
		`not json at all`,
	} {
		if got := redactStoredJSON(v); got != v {
			t.Errorf("redactStoredJSON(%q) = %q; want unchanged", v, got)
		}
	}
}

func TestRedactStoredJSON_TextAndNestedValues(t *testing.T) {
	cases := map[string]string{
		"text":           "connect postgres://app:Hunter2@db/app failed",
		"nested in json": `{"commands": [{"command": "aws rds modify-db-instance --master-user-password Hunter2"}]}`,
		"json in string": `{"data": "{\"client_secret\":\"Hunter2\"}"}`,
	}
	for name, v := range cases {
		if got := redactStoredJSON(v); strings.Contains(got, "Hunter2") {
			t.Errorf("%s: secret survived: %s", name, got)
		}
	}
}

func TestRedactAudit_RedactsEventTarget(t *testing.T) {
	got := redactAudit(Audit{EventTarget: "https://admin:Hunter2@hooks.example.com/x"})
	if strings.Contains(got.EventTarget, "Hunter2") || !strings.Contains(got.EventTarget, "hooks.example.com") {
		t.Errorf("EventTarget = %q", got.EventTarget)
	}
}
