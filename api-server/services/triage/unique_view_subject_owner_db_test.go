package triage

import (
	"testing"
	"time"

	"nudgebee/services/query"
	"nudgebee/services/security"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The Events tab's Unique view groups by fingerprint. A pod alert names the pod in
// subject_name, so one workload's replicas must come back as one owner (#44470);
// an event with no owner is named by its subject.
func TestUniqueView_DistinctSubjectOwner(t *testing.T) {
	f := newIncidentFixture(t)
	start := time.Now().UTC().Truncate(time.Second)
	insert := func(fp, name, owner string) {
		_, err := f.db.Exec(`INSERT INTO events (id, aggregation_key, subject_name, subject_owner, subject_namespace, fingerprint, starts_at, created_at, tenant, cloud_account_id)
			VALUES ($1, 'ImagePullBackOff', $2, $3, 'prod', $4, $5, $5, $6, $7)`, uuid.NewString(), name, owner, fp, start, f.tenant, f.account)
		require.NoError(t, err)
	}
	pods, cloud := uuid.NewString(), uuid.NewString()
	insert(pods, "orders-api-5ccff67fbb-zqxg6", "orders-api")
	insert(pods, "orders-api-75b7488897-ggx56", "orders-api")
	insert(pods, "orders-api-75b7488897-qv9wj", "orders-api")
	insert(cloud, "orders-db", "")

	td, ok := query.GetTableMetadata("event_groupings_v2")
	require.True(t, ok)
	req := query.QueryRequest{
		Table:   "event_groupings_v2",
		Columns: []query.QueryColumn{{Name: "fingerprint"}, {Name: "distinct_subject_owner"}, {Name: "count_subject_name"}},
		GroupBy: []string{"tenant_id", "account_id", "fingerprint"},
		Where:   query.QueryWhereClause{Binary: query.BinaryWhereClause{"tenant_id": {query.Eq: f.tenant}}},
	}
	sql, err := query.GenerateSqlQuery(security.NewRequestContextForSuperAdmin(nil, nil, nil), "", req, td)
	require.NoError(t, err)
	var rows []struct {
		Fingerprint string `db:"fingerprint"`
		Owners      string `db:"distinct_subject_owner"`
		Subjects    int    `db:"count_subject_name"`
	}
	require.NoError(t, f.db.Select(&rows, sql), sql)

	got := map[string][2]any{}
	for _, r := range rows {
		got[r.Fingerprint] = [2]any{r.Owners, r.Subjects}
	}
	assert.Equal(t, [2]any{`["orders-api"]`, 3}, got[pods])
	assert.Equal(t, [2]any{`["orders-db"]`, 1}, got[cloud])
}
