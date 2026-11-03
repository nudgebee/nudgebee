package eventrule

import (
	"log/slog"
	"testing"

	"nudgebee/services/internal/database"
	"nudgebee/services/security"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An account another pod is syncing is left to that pod: no provider call, no
// write. sqlmock fails the test on any statement it was not told to expect.
func TestSyncProviderRulesLockedSkipsAnAccountAnotherPodHolds(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	mock.ExpectQuery(`SELECT pg_try_advisory_lock`).
		WithArgs("eventrule_provider_sync:a2a30b02-0f67-42e5-a2ab-c658230fd798:signoz").
		WillReturnRows(sqlmock.NewRows([]string{"locked"}).AddRow(false))

	err = syncProviderRulesLocked(security.NewRequestContextForSuperAdmin(slog.Default(), nil, nil), sqlx.NewDb(db, "postgres"),
		providerSyncTarget{AccountId: "a2a30b02-0f67-42e5-a2ab-c658230fd798", TenantId: "890cad87-c452-4aa7-b84a-742cee0454a1", IntegrationType: "signoz"},
		"signoz")
	require.NoError(t, err)
	assert.NoError(t, mock.ExpectationsWereMet())
}

// The schedule lists accounts by the integration type of each auto-synced
// source, which must be a real syncable provider.
func TestAutoSyncedSourcesAreSyncable(t *testing.T) {
	for _, source := range autoSyncedSources {
		entry, ok := syncableProviders[source]
		require.True(t, ok, "%s is not in syncableProviders", source)
		assert.NotEmpty(t, entry.provider)
	}

	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	mock.ExpectQuery(`FROM integrations i`).
		WithArgs(pq.Array([]string{"signoz"})).
		WillReturnRows(sqlmock.NewRows([]string{"account_id", "tenant_id", "integration_type"}))

	require.NoError(t, syncAllProviderRules(security.NewRequestContextForSuperAdmin(slog.Default(), nil, nil), sqlx.NewDb(db, "postgres")))
	assert.NoError(t, mock.ExpectationsWereMet())
}

// A row whose rule id the provider still lists is not disabled, whatever its
// name: a firing may name its row after labels that differ from the rule's name.
func TestDisableMissingProviderRulesSparesListedIds(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	mock.ExpectExec(`AND NOT \(alert = ANY\(\$4::text\[\]\)\)\s+AND NOT \(external_rule_id = ANY\(\$5::text\[\]\)\)`).
		WithArgs("a2a30b02-0f67-42e5-a2ab-c658230fd798", "890cad87-c452-4aa7-b84a-742cee0454a1", "signoz_webhook",
			pq.Array([]string{"NB PodRestarts"}), pq.Array([]string{"01a1a212-f2e4"})).
		WillReturnResult(sqlmock.NewResult(0, 0))

	n, err := disableMissingProviderRules(&database.DatabaseManager{Db: sqlx.NewDb(db, "postgres")},
		"a2a30b02-0f67-42e5-a2ab-c658230fd798", "890cad87-c452-4aa7-b84a-742cee0454a1", "signoz_webhook",
		[]string{"NB PodRestarts"}, []string{"01a1a212-f2e4"})
	require.NoError(t, err)
	assert.Equal(t, 0, n)
	assert.NoError(t, mock.ExpectationsWereMet())
}
