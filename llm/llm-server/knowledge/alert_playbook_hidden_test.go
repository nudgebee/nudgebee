package knowledge

import (
	"context"
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nudgebee/llm/common"
	"nudgebee/llm/security"
)

// An alert playbook is a knowledge-base row of its own type that event analysis
// keeps for itself. The knowledge-base APIs must neither show it nor change it:
// every by-id path answers "not found", exactly as for an id that does not exist.

// playbookOwnerQuery is resolveKBForWrite's owner read, the gate of update,
// enable, delete and retrigger.
const playbookOwnerQuery = `SELECT COALESCE\(account_id::text, ''\) AS account_id, tenant_id::text AS tenant_id FROM llm_knowledgebases WHERE id = \$1 AND kb_type <> 'alert_playbook'`

func TestKBWritesDoNotFindAnAlertPlaybook(t *testing.T) {
	sc := security.NewRequestContextForSuperAdmin()
	writes := map[string]func() error{
		"resolveKBForWrite": func() error {
			dbms, err := common.GetDatabaseManager(common.Metastore)
			require.NoError(t, err)
			_, err = resolveKBForWrite(sc, dbms, orgTestAccount, "playbook-1", security.SecurityAccessTypeUpdate, "Write")
			return err
		},
		"UpdateKnowledgebase": func() error {
			return UpdateKnowledgebase(sc, orgTestAccount, "playbook-1", Knowledgebase{Name: "renamed"})
		},
		"SetKnowledgebaseEnabled": func() error { return SetKnowledgebaseEnabled(sc, orgTestAccount, "playbook-1", true) },
		"DeleteKnowledgebase":     func() error { return DeleteKnowledgebase(sc, orgTestAccount, "playbook-1") },
		"RetriggerKnowledgebase":  func() error { return RetriggerKnowledgebase(sc, orgTestAccount, "playbook-1") },
	}
	for name, write := range writes {
		t.Run(name, func(t *testing.T) {
			mock := registerMockMetastore(t)
			common.ResetDatabaseManager(common.Metastore)
			// The row exists, but the owner read leaves its type out.
			mock.ExpectQuery(playbookOwnerQuery).WithArgs("playbook-1").WillReturnRows(sqlmock.NewRows(ownerColumns))

			require.EqualError(t, write(), errKBNotFound)
			require.NoError(t, mock.ExpectationsWereMet(), "nothing after the owner read may run")
		})
	}
}

func TestSetKnowledgebaseVisibilityDoesNotFindAnAlertPlaybook(t *testing.T) {
	mock := registerMockMetastore(t)
	common.ResetDatabaseManager(common.Metastore)
	mock.ExpectQuery(`FROM llm_knowledgebases\s+WHERE id = \$1 AND kb_type <> 'alert_playbook'`).
		WithArgs("playbook-1").
		WillReturnRows(sqlmock.NewRows([]string{"name", "account_id", "tenant_id", "visibility", "kb_type", "status", "synced"}))

	_, err := SetKnowledgebaseVisibility(tenantAdmin(orgTestTenant), "playbook-1", KBVisibilityOrganisation, nil, "")

	require.EqualError(t, err, errKBNotFound)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestGetKBForOwnerDoesNotFindAnAlertPlaybook(t *testing.T) {
	mock := registerMockMetastore(t)
	common.ResetDatabaseManager(common.Metastore)
	mock.ExpectQuery(`FROM llm_knowledgebases kb WHERE kb.id = \$1 AND kb.kb_type <> 'alert_playbook'`).
		WithArgs("playbook-1").
		WillReturnRows(sqlmock.NewRows([]string{"id"}))
	dbms, err := common.GetDatabaseManager(common.Metastore)
	require.NoError(t, err)

	_, err = getKBForOwner(dbms, "playbook-1")

	require.EqualError(t, err, errKBNotFound)
	require.NoError(t, mock.ExpectationsWereMet())
}

// The by-id readers not pinned elsewhere scope through KBAccountScope, which
// leaves alert playbooks out even when the account sees no organisation KB.
func TestByIDReadersLeaveOutAlertPlaybooks(t *testing.T) {
	raw, mock, err := sqlmock.New()
	require.NoError(t, err)
	db := sqlx.NewDb(raw, "postgresql")
	common.RegisterDatabaseManagerHook(common.Metastore, func() (*common.DatabaseManager, error) { return &common.DatabaseManager{Db: db}, nil })
	common.ResetDatabaseManager(common.Metastore)
	oldKnowledge, oldVisible := knowledgeDatabase, VisibleOrgKnowledgebaseIDs
	knowledgeDatabase = func(common.DatabaseManagerType) (*common.DatabaseManager, error) {
		return &common.DatabaseManager{Db: db}, nil
	}
	VisibleOrgKnowledgebaseIDs = func(context.Context, string) []string { return nil }
	t.Cleanup(func() {
		knowledgeDatabase, VisibleOrgKnowledgebaseIDs = oldKnowledge, oldVisible
		common.RegisterDatabaseManagerHook(common.Metastore, nil)
		_ = raw.Close()
	})
	sc := security.NewRequestContextForSuperAdmin()
	stop := errors.New("stop")

	t.Run("MapKBToAgent", func(t *testing.T) {
		mock.ExpectQuery(`SELECT EXISTS\(SELECT 1 FROM llm_knowledgebases WHERE id = \$1 AND \(account_id = \$2 AND kb_type <> 'alert_playbook'\)\)`).
			WithArgs("playbook-1", "account-a").
			WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(false))
		_, err := MapKBToAgent(sc, "account-a", "playbook-1", "agent-1", nil)
		require.Error(t, err)
		require.NoError(t, mock.ExpectationsWereMet())
	})
	t.Run("kbDocumentsCollection", func(t *testing.T) {
		mock.ExpectQuery(`FROM llm_knowledgebases WHERE id = \$1 AND \(account_id = \$2 AND kb_type <> 'alert_playbook'\)`).
			WithArgs("playbook-1", "account-a").
			WillReturnError(stop)
		_, _, err := kbDocumentsCollection(sc, "account-a", "playbook-1")
		require.ErrorIs(t, err, stop)
		require.NoError(t, mock.ExpectationsWereMet())
	})
	t.Run("uploadedKBSource", func(t *testing.T) {
		mock.ExpectQuery(`FROM llm_knowledgebases\s+WHERE id = \$1 AND \(account_id = \$2 AND kb_type <> 'alert_playbook'\) AND enabled`).
			WithArgs("playbook-1", "account-a").
			WillReturnError(stop)
		_, err := uploadedKBSource(sc, "account-a", "playbook-1")
		require.ErrorIs(t, err, stop)
		require.NoError(t, mock.ExpectationsWereMet())
	})
	t.Run("ResolveKnowledgeSelection", func(t *testing.T) {
		mock.ExpectQuery(`FROM llm_knowledgebases WHERE \(account_id = \$1 AND kb_type <> 'alert_playbook'\) AND status='active'`).
			WithArgs("account-a", "playbook-1", "").
			WillReturnError(stop)
		_, _, err := ResolveKnowledgeSelection(sc, "account-a", "", "playbook-1")
		require.ErrorIs(t, err, stop)
		require.NoError(t, mock.ExpectationsWereMet())
	})
	t.Run("ListKBAgentMappings", func(t *testing.T) {
		mock.ExpectQuery(`INNER JOIN llm_knowledgebases kb ON m.kb_id = kb.id AND kb.kb_type <> 'alert_playbook'`).
			WithArgs("account-a").
			WillReturnError(stop)
		_, err := ListKBAgentMappings(sc, "account-a", kbModule)
		require.ErrorIs(t, err, stop)
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

// The same against a real, migrated database: an alert playbook row written
// the way event analysis writes it is invisible to every knowledge-base read
// and refused by every knowledge-base write.
func TestAlertPlaybookRowIsHiddenFromKnowledgeBaseAPIs_DB(t *testing.T) {
	db := kbTestDB(t)
	s := seedKBTenantCommitted(t, db)
	visible := seedKB(t, db, s.tenant, kbSeedRow{account: s.a, name: "Runbook", enabled: true, visibility: "account"})
	var playbook string
	require.NoError(t, db.Get(&playbook, `INSERT INTO llm_knowledgebases
		  (tenant_id, account_id, name, description, data, data_format, data_filename, status, kb_type, enabled, visibility)
		VALUES ($1, $2, '_alert_playbook/podcrashlooping', 'internal', '{"version":1}', 'json', '', 'active', 'alert_playbook', FALSE, 'account')
		RETURNING id::text`, s.tenant, s.a))

	sc := security.NewRequestContextForSuperAdmin()
	ids := func(kbs []Knowledgebase) []string {
		var out []string
		for _, kb := range kbs {
			out = append(out, kb.Id)
		}
		return out
	}

	listed, err := ListKnowledgebases(sc, s.a)
	require.NoError(t, err)
	assert.Equal(t, []string{visible}, ids(listed))

	tenantListed, err := ListKnowledgebasesForTenant(tenantAdmin(s.tenant))
	require.NoError(t, err)
	assert.Equal(t, []string{visible}, ids(tenantListed))

	_, err = GetKnowledgebase(sc, s.a, playbook)
	assert.EqualError(t, err, errKBNotFound)
	_, err = GetKBLoadHistory(sc, s.a, playbook)
	assert.EqualError(t, err, errKBNotFound)
	_, err = ListKBAgents(sc, s.a, playbook)
	assert.Error(t, err)
	_, err = MapKBToAgent(sc, s.a, playbook, "agent-x", nil)
	assert.Error(t, err)
	_, _, err = ResolveKnowledgeSelection(sc, s.a, "", playbook)
	assert.Error(t, err)
	_, _, err = ResolveKnowledgeSelection(sc, s.a, "_alert_playbook/podcrashlooping", "")
	assert.Error(t, err)

	assert.EqualError(t, UpdateKnowledgebase(sc, s.a, playbook, Knowledgebase{Description: "changed"}), errKBNotFound)
	assert.EqualError(t, SetKnowledgebaseEnabled(sc, s.a, playbook, true), errKBNotFound)
	assert.EqualError(t, RetriggerKnowledgebase(sc, s.a, playbook), errKBNotFound)
	assert.EqualError(t, DeleteKnowledgebase(sc, s.a, playbook), errKBNotFound)
	_, err = SetKnowledgebaseVisibility(tenantAdmin(s.tenant), playbook, KBVisibilityOrganisation, nil, "")
	assert.EqualError(t, err, errKBNotFound)

	for _, r := range loadOrgKBVisibilityRows(context.Background(), s.a) {
		assert.NotEqual(t, playbook, r.Id, "a playbook row must not reach the visibility rule")
	}

	var row struct {
		Data       string `db:"data"`
		Enabled    bool   `db:"enabled"`
		Visibility string `db:"visibility"`
	}
	require.NoError(t, db.Get(&row, `SELECT data, enabled, visibility FROM llm_knowledgebases WHERE id = $1`, playbook))
	assert.Equal(t, `{"version":1}`, row.Data, "the playbook is unchanged")
	assert.False(t, row.Enabled)
	assert.Equal(t, "account", row.Visibility)
}
