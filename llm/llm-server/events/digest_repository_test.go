package events

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nudgebee/llm/common"
	"nudgebee/llm/security"
)

// TestDigestMarshalsJsonbAsObjects guards the jsonb columns against being typed
// as []byte. encoding/json base64-encodes a []byte field, which shipped metrics
// and class_summaries to the UI as opaque strings — the stat tiles read
// undefined and rendered zeros, and the findings list stayed empty.
func TestDigestMarshalsJsonbAsObjects(t *testing.T) {
	d := Digest{
		Metrics:        json.RawMessage(`{"analyses":598,"p1_pct":76}`),
		TopClasses:     json.RawMessage(`[{"aggregation_key":"image_pull_backoff"}]`),
		ClassSummaries: json.RawMessage(`[{"aggregation_key":"image_pull_backoff","finding":"x"}]`),
		Status:         DigestStatusGenerated,
	}

	raw, err := json.Marshal(d)
	require.NoError(t, err)

	var out map[string]any
	require.NoError(t, json.Unmarshal(raw, &out))

	metrics, ok := out["metrics"].(map[string]any)
	require.True(t, ok, "metrics must marshal as an object, got %T", out["metrics"])
	assert.EqualValues(t, 598, metrics["analyses"])

	summaries, ok := out["class_summaries"].([]any)
	require.True(t, ok, "class_summaries must marshal as an array, got %T", out["class_summaries"])
	assert.Len(t, summaries, 1)

	_, ok = out["top_classes"].([]any)
	assert.True(t, ok, "top_classes must marshal as an array, got %T", out["top_classes"])
}

// mockDigestMetastore serves the digest queries from sqlmock.
func mockDigestMetastore(t *testing.T) sqlmock.Sqlmock {
	t.Helper()
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	common.RegisterDatabaseManagerHook(common.Metastore, func() (*common.DatabaseManager, error) {
		return &common.DatabaseManager{Db: sqlx.NewDb(db, "postgres")}, nil
	})
	t.Cleanup(func() {
		common.RegisterDatabaseManagerHook(common.Metastore, nil)
		_ = db.Close()
	})
	return mock
}

// A playbook update or a remediation planning request is a COMPLETED
// event_log_analysis row written whenever the work runs, often weeks after the
// event. The digest counts analyses, so both the week scan and the event set
// every counter starts from must leave those rows out, or a quiet week with
// only bookkeeping in it would be digested and its events counted.
func TestDigestLeavesOutBookkeepingAnalysisRows(t *testing.T) {
	ctx := security.NewRequestContextForSuperAdmin()
	stop := errors.New("stop")
	const excluded = `ela.analysis_type NOT IN \('playbook_fold', 'remediation_planning'\)`

	t.Run("pending weeks", func(t *testing.T) {
		mock := mockDigestMetastore(t)
		mock.ExpectQuery(`active AS \(.*JOIN event_log_analysis ela ON ela.recorded_at >= w.period_start AND ela.recorded_at < w.period_start \+ 7 AND ` + excluded).
			WillReturnError(stop)
		_, err := FindPendingDigestPeriods(ctx)
		require.ErrorIs(t, err, stop)
		require.NoError(t, mock.ExpectationsWereMet())
	})
	t.Run("events of the week", func(t *testing.T) {
		mock := mockDigestMetastore(t)
		mock.ExpectQuery(`ana AS \(.*WHERE ca.tenant = \$1::uuid AND ela.recorded_at >= \$2 AND ela.recorded_at < \$3 AND ` + excluded + ` \)`).
			WillReturnError(stop)
		_, err := GetDigestMetrics(ctx, DigestPeriod{TenantID: "tenant-1"})
		require.ErrorIs(t, err, stop)
		require.NoError(t, mock.ExpectationsWereMet())
	})
}
