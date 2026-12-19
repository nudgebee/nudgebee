package account

import (
	"log/slog"
	"os"
	"slices"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	_ "github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nudgebee/services/internal/database"
	"nudgebee/services/internal/testenv"
	"nudgebee/services/security"
)

// An alert playbook is per-alert state event analysis keeps in
// llm_knowledgebases (kb_type alert_playbook). Nobody can delete one through the
// knowledge-base screens, so it must not block removing its account (or its
// tenant, whose delete checks every account first), and the account's delete
// and clean both remove it.

func TestKnowledgeBaseBlockerDoesNotCountAlertPlaybooks(t *testing.T) {
	i := slices.IndexFunc(accountDeleteBlockers, func(b accountDeleteBlocker) bool { return b.table == "llm_knowledgebases" })
	require.GreaterOrEqual(t, i, 0)
	assert.Equal(t, "SELECT count(*) FROM llm_knowledgebases WHERE account_id = $1 AND kb_type <> 'alert_playbook'",
		accountDeleteBlockers[i].countQuery())

	j := slices.IndexFunc(accountDeleteBlockers, func(b accountDeleteBlocker) bool { return b.table == "workflows" })
	require.GreaterOrEqual(t, j, 0)
	assert.Equal(t, "SELECT count(*) FROM workflows WHERE account_id = $1", accountDeleteBlockers[j].countQuery())
}

func TestCheckAccountDeletableIgnoresAlertPlaybooks(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	database.RegisterDatabaseManagerHook(database.Metastore, func() (*database.DatabaseManager, error) {
		return &database.DatabaseManager{Db: sqlx.NewDb(db, "postgres")}, nil
	})
	t.Cleanup(func() { database.RegisterDatabaseManagerHook(database.Metastore, nil) })

	mock.ExpectQuery(`SELECT count\(\*\) FROM workflows WHERE account_id = \$1$`).
		WithArgs(testenv.FakeAccountID).WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
	mock.ExpectQuery(`SELECT count\(\*\) FROM llm_knowledgebases WHERE account_id = \$1 AND kb_type <> 'alert_playbook'$`).
		WithArgs(testenv.FakeAccountID).WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))

	require.NoError(t, CheckAccountDeletable(testenv.FakeAccountID))
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestAccountDeleteAndCleanRemoveAlertPlaybooks(t *testing.T) {
	isPlaybookStep := func(s plannedDelete) bool {
		return s.table == "llm_knowledgebases" && s.where == "account_id = $1 AND kb_type = 'alert_playbook'"
	}
	// A clean runs the data plan alone; a delete runs it and then the row plan.
	clean := flattenDeletePlan(accountDataDeletePlan)
	require.True(t, slices.ContainsFunc(clean, isPlaybookStep), "a clean removes the account's alert playbooks")

	full := flattenDeletePlan(accountDataDeletePlan, accountRowDeletePlan)
	playbooks := slices.IndexFunc(full, isPlaybookStep)
	accounts := slices.IndexFunc(full, func(s plannedDelete) bool { return s.table == "cloud_accounts" })
	require.GreaterOrEqual(t, playbooks, 0)
	require.Greater(t, accounts, playbooks, "alert playbooks go before the account row")

	// No other step touches llm_knowledgebases: the account's real knowledge
	// bases keep blocking the delete.
	for _, s := range full {
		if s.table == "llm_knowledgebases" {
			assert.True(t, isPlaybookStep(s), "unexpected llm_knowledgebases step %+v", s)
		}
	}
}

// TestAccountWithAlertPlaybooksIsDeleted_DB runs the precondition, a clean and
// a delete against a migrated database. It seeds and deletes its own tenant and
// account, so it takes its own variable rather than APP_DATABASE_URL, which
// often points at a live database:
//
//	cd api-server/services && ACCOUNT_TEST_DATABASE_URL='postgres://...' REQUIRE_DB_TESTS=true \
//	  go test ./account/ -run 'TestAccountWithAlertPlaybooksIsDeleted_DB' -v
func TestAccountWithAlertPlaybooksIsDeleted_DB(t *testing.T) {
	dsn := os.Getenv("ACCOUNT_TEST_DATABASE_URL")
	if dsn == "" {
		if os.Getenv("REQUIRE_DB_TESTS") == "true" {
			t.Fatal("REQUIRE_DB_TESTS is set but ACCOUNT_TEST_DATABASE_URL is not")
		}
		t.Skip("set ACCOUNT_TEST_DATABASE_URL to a migrated database to run the account delete SQL test")
	}
	db, err := sqlx.Connect("postgres", dsn)
	require.NoError(t, err)
	database.RegisterDatabaseManagerHook(database.Metastore, func() (*database.DatabaseManager, error) {
		return &database.DatabaseManager{Db: db}, nil
	})
	t.Cleanup(func() {
		database.RegisterDatabaseManagerHook(database.Metastore, nil)
		_ = db.Close()
	})
	var hasType bool
	require.NoError(t, db.Get(&hasType, `SELECT EXISTS (SELECT 1 FROM pg_constraint
		WHERE conname = 'kb_type_check' AND pg_get_constraintdef(oid) LIKE '%alert_playbook%')`))
	if !hasType {
		t.Skip("the database predates alert playbooks")
	}

	user, tenant, account := uuid.NewString(), uuid.NewString(), uuid.NewString()
	t.Cleanup(func() {
		for _, q := range []string{
			`DELETE FROM llm_knowledgebases WHERE tenant_id = $1`,
			`DELETE FROM cloud_accounts WHERE tenant = $1`,
			`DELETE FROM tenant WHERE id = $1`,
		} {
			if _, err := db.Exec(q, tenant); err != nil {
				t.Errorf("cleanup %q: %v", q, err)
			}
		}
		if _, err := db.Exec(`DELETE FROM users WHERE id = $1`, user); err != nil {
			t.Errorf("cleanup user: %v", err)
		}
	})
	mustExec := func(q string, args ...any) {
		t.Helper()
		_, err := db.Exec(q, args...)
		require.NoError(t, err, q)
	}
	mustExec(`INSERT INTO users (id, username, display_name) VALUES ($1, $2, 'delete test user')`, user, "delete-test-"+user)
	mustExec(`INSERT INTO tenant (id, name, created_by, updated_by) VALUES ($1, $2, $3, $3)`, tenant, "delete-test-"+tenant, user)
	mustExec(`INSERT INTO cloud_accounts (id, account_name, account_type, tenant, created_by, updated_by)
		VALUES ($1, $2, 'K8s', $3, $4, $4)`, account, "delete-test-"+account, tenant, user)
	addPlaybook := func() {
		mustExec(`INSERT INTO llm_knowledgebases
			  (tenant_id, account_id, name, description, data, data_format, data_filename, status, kb_type, enabled, visibility)
			VALUES ($1, $2, '_alert_playbook/podcrashlooping', 'internal', '{"version":1}', 'json', '', 'active', 'alert_playbook', FALSE, 'account')`,
			tenant, account)
	}
	count := func(q string) int {
		t.Helper()
		var n int
		require.NoError(t, db.Get(&n, q, account))
		return n
	}
	playbooks := func() int {
		return count(`SELECT count(*) FROM llm_knowledgebases WHERE account_id = $1 AND kb_type = 'alert_playbook'`)
	}
	ctx := security.NewRequestContextForSuperAdmin(slog.Default(), nil, nil)

	addPlaybook()
	require.NoError(t, CheckAccountDeletable(account), "an alert playbook does not block the delete")

	var manual string
	require.NoError(t, db.Get(&manual, `INSERT INTO llm_knowledgebases
		  (tenant_id, account_id, name, data, data_format, data_filename, status, kb_type, visibility)
		VALUES ($1, $2, 'Runbook', 'steps', 'text', 'kb.txt', 'active', 'manual', 'account') RETURNING id::text`, tenant, account))
	err = CheckAccountDeletable(account)
	require.Error(t, err, "a knowledge base a person made still blocks it")
	assert.Contains(t, err.Error(), "knowledge bases (1)")
	mustExec(`DELETE FROM llm_knowledgebases WHERE id = $1`, manual)

	_, err = DeleteAccount(ctx, AccountDeleteRequest{Id: account, OnlyClean: true})
	require.NoError(t, err)
	assert.Zero(t, playbooks(), "a clean removes the playbooks")
	assert.Equal(t, 1, count(`SELECT count(*) FROM cloud_accounts WHERE id = $1`), "a clean keeps the account")

	addPlaybook()
	_, err = DeleteAccount(ctx, AccountDeleteRequest{Id: account})
	require.NoError(t, err)
	assert.Zero(t, playbooks())
	assert.Zero(t, count(`SELECT count(*) FROM cloud_accounts WHERE id = $1`))
}
