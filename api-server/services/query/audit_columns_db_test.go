package query

import (
	"database/sql"
	"os"
	"testing"

	"github.com/jmoiron/sqlx"
	_ "github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestAuditsV2HidesTenantIds_DB runs the generated audits_v2 and
// audit_groupings_v2 SQL against a real Postgres audit table (the V303 column
// types). Tenant ids come back as a placeholder and sign-in / tenant-switch
// state as null, while tenant scoping and target filters still match the
// stored values and the stored rows are unchanged (#43412).
// DB-gated: skips when no database is reachable.
func TestAuditsV2HidesTenantIds_DB(t *testing.T) {
	url := os.Getenv("APP_DATABASE_URL")
	if url == "" {
		if os.Getenv("REQUIRE_DB_TESTS") == "true" {
			t.Fatal("REQUIRE_DB_TESTS is set but APP_DATABASE_URL is empty")
		}
		t.Skip("skipping: APP_DATABASE_URL is not set")
	}
	db, err := sqlx.Connect("postgres", url)
	if err != nil {
		if os.Getenv("REQUIRE_DB_TESTS") == "true" {
			t.Fatalf("REQUIRE_DB_TESTS is set but the database is not accessible: %v", err)
		}
		t.Skipf("skipping: database not accessible: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	db.SetMaxOpenConns(1)

	const schema = "zz_audits_v2_tenant_ids_test"
	mustExec := func(q string, args ...any) {
		_, e := db.Exec(q, args...)
		require.NoError(t, e, q)
	}
	drop := func() { _, _ = db.Exec(`DROP SCHEMA IF EXISTS ` + schema + ` CASCADE`) }
	drop()
	t.Cleanup(drop)
	mustExec(`CREATE SCHEMA ` + schema)
	mustExec(`SET search_path TO ` + schema)
	mustExec(`CREATE TABLE audit (id uuid PRIMARY KEY, user_id uuid, tenant_id text NOT NULL DEFAULT '', account_id text NOT NULL DEFAULT '',
		event_time timestamp NOT NULL DEFAULT now(), event_category text NOT NULL DEFAULT 'USERS', event_type text NOT NULL,
		event_prev_state text NOT NULL DEFAULT '', event_state text NOT NULL DEFAULT '', event_actor text NOT NULL DEFAULT 'UI_SERVICE',
		event_target text NOT NULL DEFAULT '', event_action text NOT NULL DEFAULT 'READ', event_status text NOT NULL DEFAULT 'SUCCESS',
		transaction_id text NOT NULL DEFAULT '', event_attr text NOT NULL DEFAULT '')`)

	const (
		tenantA = "11111111-1111-4111-8111-111111111111"
		tenantB = "22222222-2222-4222-8222-222222222222"
	)
	switchState := `{"from_tenant_id":"` + tenantB + `","from_tenant_name":"Globex","to_tenant_id":"` + tenantA + `","to_tenant_name":"Acme","username":"ada@example.com"}`
	type seed struct{ id, tenant, eventType, prev, state, target, attr string }
	seeds := []seed{
		{"00000000-0000-4000-8000-000000000001", tenantA, "TENANT_SWITCH", "null", switchState, "ada@example.com", `{"ip":"203.0.113.7"}`},
		{"00000000-0000-4000-8000-000000000002", tenantA, "USER_AUTH_LOGIN", "null", `{"username":"ada@example.com","tenant_id":"` + tenantA + `"}`, "ada@example.com", `{"provider":"saml"}`},
		{"00000000-0000-4000-8000-000000000003", tenantA, "TENANT_USER_UPDATE", `{"tenant":"` + tenantA + `","is_default":false}`, `{"tenant":"` + tenantA + `","is_default":true}`, "ada@example.com", ""},
		{"00000000-0000-4000-8000-000000000004", tenantA, "TENANT_FEATURE", "null", `{"features":[{"feature_id":"x"}]}`, tenantA, ""},
		{"00000000-0000-4000-8000-000000000005", tenantA, "K8SRELAY_TASK_CREATE", "null", `{"command":"get pods"}`, "kubectl", `{"tenant_id":"` + tenantA + `"}`},
		{"00000000-0000-4000-8000-000000000006", tenantA, "USER_UPDATE", `{"name":"a"}`, `{"name":"b"}`, "ada@example.com", ""},
		{"00000000-0000-4000-8000-000000000007", tenantB, "TENANT_FEATURE", "null", `{}`, tenantB, ""},
	}
	for _, r := range seeds {
		mustExec(`INSERT INTO audit (id, tenant_id, event_type, event_prev_state, event_state, event_target, event_attr) VALUES ($1,$2,$3,$4,$5,$6,$7)`,
			r.id, r.tenant, r.eventType, r.prev, r.state, r.target, r.attr)
	}

	td, ok := GetTableMetadata("audits_v2")
	require.True(t, ok)
	cols := func(names ...string) []QueryColumn {
		out := make([]QueryColumn, 0, len(names))
		for _, n := range names {
			out = append(out, QueryColumn{Name: n})
		}
		return out
	}
	type row struct {
		Id     string         `db:"id"`
		Tenant sql.NullString `db:"tenant_id"`
		Type   string         `db:"event_type"`
		Prev   sql.NullString `db:"event_prev_state"`
		State  sql.NullString `db:"event_state"`
		Target sql.NullString `db:"event_target"`
		Attr   sql.NullString `db:"event_attr"`
	}
	// The tenant filter is the one the query service adds for every caller.
	list := func(where BinaryWhereClause) map[string]row {
		where["tenant_id"] = map[BinaryWhereClauseType]any{Eq: tenantA}
		generated, genErr := GenerateSqlQuery(superAdminCtx(), "", QueryRequest{
			Table:   "audits_v2",
			Columns: cols("id", "tenant_id", "event_type", "event_prev_state", "event_state", "event_target", "event_attr"),
			Where:   QueryWhereClause{Binary: where},
		}, td)
		require.NoError(t, genErr)
		var rows []row
		require.NoError(t, db.Select(&rows, generated), generated)
		byType := map[string]row{}
		for _, r := range rows {
			byType[r.Type] = r
		}
		return byType
	}

	t.Run("tenant ids are replaced and tenant scoping still applies", func(t *testing.T) {
		got := list(BinaryWhereClause{})
		require.Len(t, got, 6, "only tenant A's rows")
		for typ, r := range got {
			assert.Equal(t, "hidden", r.Tenant.String, typ)
			for _, v := range []string{r.Prev.String, r.State.String, r.Target.String, r.Attr.String} {
				assert.NotContains(t, v, tenantA, typ)
				assert.NotContains(t, v, tenantB, typ)
			}
		}
		assert.Equal(t, "null", got["TENANT_SWITCH"].State.String)
		assert.Equal(t, "null", got["USER_AUTH_LOGIN"].State.String)
		assert.Equal(t, `{"ip":"203.0.113.7"}`, got["TENANT_SWITCH"].Attr.String)
		assert.Equal(t, `{"tenant":"hidden","is_default":true}`, got["TENANT_USER_UPDATE"].State.String)
		assert.Equal(t, `{"tenant":"hidden","is_default":false}`, got["TENANT_USER_UPDATE"].Prev.String)
		assert.Equal(t, "hidden", got["TENANT_FEATURE"].Target.String)
		assert.Equal(t, `{"tenant_id":"hidden"}`, got["K8SRELAY_TASK_CREATE"].Attr.String)
		assert.Equal(t, "ada@example.com", got["TENANT_USER_UPDATE"].Target.String)
		assert.Equal(t, `{"name":"a"}`, got["USER_UPDATE"].Prev.String)
		assert.Equal(t, `{"name":"b"}`, got["USER_UPDATE"].State.String)
	})

	t.Run("a target filter matches the stored value", func(t *testing.T) {
		got := list(BinaryWhereClause{"event_target": {Eq: tenantA}})
		require.Len(t, got, 1)
		assert.Equal(t, "hidden", got["TENANT_FEATURE"].Target.String)
	})

	t.Run("groupings return no tenant ids", func(t *testing.T) {
		gtd, ok := GetTableMetadata("audit_groupings_v2")
		require.True(t, ok)
		generated, genErr := GenerateSqlQuery(superAdminCtx(), "", QueryRequest{
			Table:   "audit_groupings_v2",
			Columns: cols("tenant_id", "event_target", "count"),
			GroupBy: []string{"tenant_id", "event_target"},
			Where:   QueryWhereClause{Binary: BinaryWhereClause{"tenant_id": {Eq: tenantA}}},
		}, gtd)
		require.NoError(t, genErr)
		var rows []struct {
			Tenant string `db:"tenant_id"`
			Target string `db:"event_target"`
			Count  int    `db:"count"`
		}
		require.NoError(t, db.Select(&rows, generated), generated)
		total := 0
		for _, r := range rows {
			assert.Equal(t, "hidden", r.Tenant)
			assert.NotEqual(t, tenantA, r.Target)
			total += r.Count
		}
		assert.Equal(t, 6, total)
	})

	t.Run("stored rows are unchanged", func(t *testing.T) {
		var stored string
		require.NoError(t, db.Get(&stored, `SELECT event_state FROM audit WHERE event_type = 'TENANT_SWITCH'`))
		assert.Equal(t, switchState, stored)
		require.NoError(t, db.Get(&stored, `SELECT event_target FROM audit WHERE event_type = 'TENANT_FEATURE' AND tenant_id = $1`, tenantA))
		assert.Equal(t, tenantA, stored)
	})
}
