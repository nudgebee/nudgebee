package query

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/jmoiron/sqlx"
	_ "github.com/lib/pq"
	"github.com/stretchr/testify/require"
)

// TestUsersByTenantAccountRoles_DB runs the users_list_by_tenant def against a
// real Postgres with one user who belongs to two tenants and holds an account
// role in each. Each tenant's row must list only that tenant's account role
// (#43753) — and not a pre-V325 row with a NULL tenant_id, which grants nothing.
//
// Builds its own tables in a throwaway schema (the convention
// TestNotificationRuleScope_DB set). DB-gated: skips when no database is
// reachable.
func TestUsersByTenantAccountRoles_DB(t *testing.T) {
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

	const schema = "zz_users_by_tenant_account_roles_test"
	mustExec := func(q string, args ...any) {
		_, e := db.Exec(q, args...)
		require.NoError(t, e, q)
	}
	drop := func() { _, _ = db.Exec(`DROP SCHEMA IF EXISTS ` + schema + ` CASCADE`) }
	drop()
	t.Cleanup(drop)
	mustExec(`CREATE SCHEMA ` + schema)
	mustExec(`SET search_path TO ` + schema)
	mustExec(`CREATE TABLE users (
		id uuid PRIMARY KEY, display_name text, status text, kind text,
		username text, created_at timestamp)`)
	mustExec(`CREATE TABLE tenant_users (tenant uuid NOT NULL, "user" uuid NOT NULL)`)
	mustExec(`CREATE TABLE roles (value text PRIMARY KEY, display_name text)`)
	mustExec(`CREATE TABLE user_roles (
		id uuid PRIMARY KEY, role text NOT NULL, user_id uuid NOT NULL,
		entity_type text NOT NULL, entity_id text NOT NULL, tenant_id uuid)`)
	mustExec(`CREATE TABLE user_groups (id uuid PRIMARY KEY, name text, tenant uuid)`)
	mustExec(`CREATE TABLE usergroup_users ("group" uuid, "user" uuid)`)
	mustExec(`CREATE TABLE group_roles (group_id uuid, role text, entity_type text, entity_id text)`)
	mustExec(`CREATE TABLE user_auths ("user" uuid, tenant_id uuid, accessed_at timestamp)`)

	const (
		tenantA  = "00000000-0000-0000-0000-0000000000aa"
		tenantB  = "00000000-0000-0000-0000-0000000000bb"
		accountA = "00000000-0000-0000-0000-0000000000a1"
		accountB = "00000000-0000-0000-0000-0000000000b1"
		legacyAc = "00000000-0000-0000-0000-0000000000c1"
		user     = "00000000-0000-0000-0000-000000000001"
	)
	mustExec(`INSERT INTO users VALUES ($1, 'U', 'active', 'person', 'u@example.com', now())`, user)
	mustExec(`INSERT INTO tenant_users VALUES ($1, $3), ($2, $3)`, tenantA, tenantB, user)
	mustExec(`INSERT INTO user_roles VALUES
		('00000000-0000-0000-0000-00000000f0a1', 'account_admin', $1, 'account', $2, $3),
		('00000000-0000-0000-0000-00000000f0b1', 'account_viewer', $1, 'account', $4, $5),
		('00000000-0000-0000-0000-00000000f0c1', 'account_admin', $1, 'account', $6, NULL)`,
		user, accountA, tenantA, accountB, tenantB, legacyAc)

	type accountRole struct {
		EntityID string `json:"entity_id"`
		Role     string `json:"role"`
	}
	def := usersByTenantTable("users_list_by_tenant", false).Def
	accountRolesIn := func(tenant string) []accountRole {
		var raw []byte
		require.NoError(t, db.Get(&raw,
			`SELECT user_account_roles FROM `+def+` WHERE tenant_id = $1 AND id = $2`, tenant, user))
		var roles []accountRole
		require.NoError(t, json.Unmarshal(raw, &roles))
		return roles
	}

	require.Equal(t, []accountRole{{EntityID: accountA, Role: "account_admin"}}, accountRolesIn(tenantA))
	require.Equal(t, []accountRole{{EntityID: accountB, Role: "account_viewer"}}, accountRolesIn(tenantB))
}
