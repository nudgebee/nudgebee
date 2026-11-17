package event

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"
	"github.com/stretchr/testify/require"
)

// The label/tag picker offers the keys of the events in view. Alphabetically the
// limit cut off every "tag.*" key once a window held enough alert labels (#44457),
// so keys come most-common first, and the internal nb_* labels never appear.
func TestLabelKeysFilter_DB(t *testing.T) {
	dbURL, account := os.Getenv("APP_DATABASE_URL"), os.Getenv("TEST_ACCOUNT_ID")
	if os.Getenv("TEST_LIVE_CORRELATION") != "1" || dbURL == "" || account == "" {
		t.Skip("set TEST_LIVE_CORRELATION=1, APP_DATABASE_URL and TEST_ACCOUNT_ID to run")
	}
	db, err := sqlx.Connect("postgres", dbURL)
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	ctx := context.Background()
	tx, err := db.BeginTxx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()

	var tenant string
	require.NoError(t, tx.GetContext(ctx, &tenant, `SELECT tenant::text FROM cloud_accounts WHERE id = $1`, account))

	// Events far in the future keep this window clear of whatever the account holds.
	base := time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC)
	event := func(labels string) {
		id := uuid.NewString()
		_, err := tx.ExecContext(ctx, `
			INSERT INTO events (id, tenant, cloud_account_id, aggregation_key, subject_type, subject_namespace, subject_name,
				service_key, fingerprint, finding_id, finding_type, priority, cluster, starts_at, created_at, status, source,
				title, evidences, labels)
			VALUES ($1, $2, $3, 'keytest-alarm', 'pod', 'keytest', 'keytest-host', 'keytest', $5, $5,
				'issue', 'HIGH', 'keytest', $4, $4, 'FIRING', 'prometheus', 'keytest', '[]'::jsonb, $6::jsonb)`,
			id, tenant, account, base.Add(time.Minute), "keytest-"+id, labels)
		require.NoError(t, err)
	}

	for range 3 {
		event(`{"zz_common": "a", "tag.owner": "team-a", "nb_tags_resource": "r1"}`)
	}
	event(`{"zz_common": "b", "aa_rare": "x"}`)
	event(`"not an object"`)
	event(`{}`)

	query := func(limit int) []FilterValueItem {
		rows, err := tx.QueryxContext(ctx, queryLabelKeysFilter, tenant, pq.Array([]string{account}), base, base.Add(time.Hour), limit)
		require.NoError(t, err)
		defer func() { _ = rows.Close() }()
		var out []FilterValueItem
		for rows.Next() {
			var item FilterValueItem
			require.NoError(t, rows.Scan(&item.Value, &item.Count))
			out = append(out, item)
		}
		require.NoError(t, rows.Err())
		return out
	}

	require.Equal(t, []FilterValueItem{
		{Value: "zz_common", Count: 4},
		{Value: "tag.owner", Count: 3},
		{Value: "aa_rare", Count: 1},
	}, query(10), "most common first, nb_* excluded, non-object labels skipped")

	// Alphabetically a limit of 2 would keep aa_rare and tag.owner; by count it keeps the common keys.
	require.Equal(t, []string{"zz_common", "tag.owner"}, func() []string {
		var keys []string
		for _, item := range query(2) {
			keys = append(keys, item.Value)
		}
		return keys
	}())
}
