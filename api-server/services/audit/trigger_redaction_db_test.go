package audit

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/require"
)

const (
	keyOnlyTriggerMigration = "../../migrations/migrations/app/1787638552426_V895_fix_audit_trigger_null_prev_state.up.sql"
	valueTriggerMigration   = "../../migrations/migrations/app/1794391673347_V1121_audit_trigger_value_redaction.up.sql"
)

// The audit trigger's SQL redactor must pass the same corpus as the Go one:
// strings through fn_audit_redact_text, JSON values through fn_audit_redact_jsonb.
// Under V895 alone it matched key names only.
func triggerRedactionDB(t *testing.T) *sqlx.DB {
	t.Helper()
	db := scopedTestDB(t)
	for _, f := range []string{keyOnlyTriggerMigration, valueTriggerMigration} {
		sqlText, err := os.ReadFile(f)
		require.NoError(t, err)
		_, err = db.Exec(string(sqlText))
		require.NoError(t, err, f)
	}
	return db
}

func TestAuditTriggerRedaction_SharedCorpus_DB(t *testing.T) {
	db := triggerRedactionDB(t)
	for _, c := range loadCorpus(t) {
		t.Run(c.Name, func(t *testing.T) {
			var input any
			require.NoError(t, json.Unmarshal(c.Input, &input))
			var out, again string
			if s, ok := input.(string); ok {
				require.NoError(t, db.Get(&out, `SELECT fn_audit_redact_text($1)`, s))
				require.NoError(t, db.Get(&again, `SELECT fn_audit_redact_text($1)`, out))
			} else {
				require.NoError(t, db.Get(&out, `SELECT fn_audit_redact_jsonb($1::jsonb)::text`, string(c.Input)))
				require.NoError(t, db.Get(&again, `SELECT fn_audit_redact_jsonb($1::jsonb)::text`, out))
			}
			for _, secret := range c.MustNotContain {
				require.NotContains(t, out, secret)
			}
			for _, keep := range c.MustContain {
				if !strings.Contains(out, keep) && !strings.Contains(out, strings.ReplaceAll(keep, `"`, `\"`)) {
					t.Errorf("lost %q: %s", keep, out)
				}
			}
			require.Equal(t, out, again, "not idempotent")
		})
	}
}

// The SQL redactor runs inside every write to the audited tables. A rule that
// replaced per match made it quadratic: 400 KB of "--token x " took 15.5 s.
// Every rule is now one pass, and a string over 64 KB is stored as a marker
// without being scanned.
func TestAuditTriggerRedaction_LargeInputsStayFast_DB(t *testing.T) {
	db := triggerRedactionDB(t)
	run := func(input string) (string, time.Duration) {
		t.Helper()
		var out string
		start := time.Now()
		require.NoError(t, db.Get(&out, `SELECT fn_audit_redact_text($1)`, input))
		return out, time.Since(start)
	}

	for name, input := range map[string]string{
		"flags":       strings.Repeat("--token x ", 40000),
		"assignments": strings.Repeat("token=x ", 50000),
	} {
		out, took := run(input)
		require.Equal(t, "[REDACTED: value too large to scan]", out, name)
		require.Less(t, took, time.Second, "400 KB %s", name)
	}

	// Just under the cap every rule still runs; each case is one rule's worst
	// shape. About 0.1 s each on a laptop; the bound leaves room for CI.
	for name, input := range map[string]string{
		"flags":       strings.Repeat("--token x ", 6553),
		"assignments": strings.Repeat("token=x ", 8192),
		"names":       strings.Repeat("a=1 ", 16384),
		"json":        strings.Repeat(`"password":"x",`, 4096),
		"yaml env":    strings.Repeat("- name: A\n  value: b\n", 2900),
		"-p":          "mysql " + strings.Repeat("-p x ", 13000),
		"segments":    strings.Repeat("mysql -pX; ", 5900),
	} {
		out, took := run(input)
		require.NotEqual(t, "[REDACTED: value too large to scan]", out, name)
		require.Less(t, took, 2*time.Second, "64 KB %s", name)
	}
}
