package storage

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	_ "github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Real-Postgres coverage for GetRecommendationsSettledInPlace. A wrong answer
// here hides itself: a recommendation wrongly called settled is never planned
// again, so most of these cases are the ones that must stay unsettled.

const settledPlan = "plan-a"

var resizedAt = time.Date(2026, 11, 6, 10, 0, 0, 0, time.UTC)

type settledFixture struct {
	t       *testing.T
	db      *sqlx.DB
	dao     *OptimizerDao
	rule    uuid.UUID
	tenant  uuid.UUID
	account uuid.UUID
}

func newSettledFixture(t *testing.T) *settledFixture {
	t.Helper()
	db, err := sqlx.Connect("postgres", requireTestDSN(t))
	require.NoError(t, err, "connect to TEST_POSTGRES_DSN")
	db.SetMaxOpenConns(1)

	schema := fmt.Sprintf("settled_test_%d", os.Getpid())
	_, err = db.Exec(fmt.Sprintf(`DROP SCHEMA IF EXISTS %s CASCADE; CREATE SCHEMA %s; SET search_path TO %s`, schema, schema, schema))
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = db.Exec(fmt.Sprintf(`DROP SCHEMA IF EXISTS %s CASCADE`, schema))
		_ = db.Close()
	})

	// Only the columns the query reads.
	_, err = db.Exec(`
		CREATE TABLE auto_pilot_task (
			id uuid PRIMARY KEY,
			auto_pilot_id uuid NOT NULL,
			recommendation_id uuid,
			tenant_id uuid NOT NULL,
			account_id uuid NOT NULL,
			updated_at timestamp NOT NULL,
			meta jsonb NOT NULL,
			attributes jsonb NOT NULL
		);
		CREATE TABLE k8s_pods (
			cloud_resource_id uuid PRIMARY KEY,
			tenant_id uuid NOT NULL,
			cloud_account_id uuid NOT NULL,
			namespace text NOT NULL,
			name text NOT NULL,
			workload_name text NOT NULL,
			is_active boolean NOT NULL,
			creation_time timestamp
		);`)
	require.NoError(t, err)

	return &settledFixture{t: t, db: db, dao: &OptimizerDao{db: db}, rule: uuid.New(), tenant: uuid.New(), account: uuid.New()}
}

func (f *settledFixture) task(rule, rec uuid.UUID, plan string, updated time.Time, newestPod string) {
	f.t.Helper()
	_, err := f.db.Exec(`
		INSERT INTO auto_pilot_task (id, auto_pilot_id, recommendation_id, tenant_id, account_id, updated_at, meta, attributes)
		VALUES ($1, $2, $3, $4, $5, $6, '{"namespace":"shop","name":"api"}',
			jsonb_build_object('plan_fingerprint', $7::text, 'in_place_newest_pod_at', NULLIF($8::text, '')))`,
		uuid.New(), rule, rec, f.tenant, f.account, updated, plan, newestPod)
	require.NoError(f.t, err)
}

func (f *settledFixture) pod(account uuid.UUID, name, workload string, active bool, created any) {
	f.t.Helper()
	_, err := f.db.Exec(`
		INSERT INTO k8s_pods (cloud_resource_id, tenant_id, cloud_account_id, namespace, name, workload_name, is_active, creation_time)
		VALUES ($1, $2, $3, 'shop', $4, $5, $6, $7)`,
		uuid.New(), f.tenant, account, name, workload, active, created)
	require.NoError(f.t, err)
}

func (f *settledFixture) isSettled(rec uuid.UUID) bool {
	f.t.Helper()
	settled, err := f.dao.GetRecommendationsSettledInPlace(context.Background(), f.rule, settledPlan, []uuid.UUID{rec})
	require.NoError(f.t, err)
	_, ok := settled[rec]
	return ok
}

func TestSettledInPlace_NoNewerPodIsSettled(t *testing.T) {
	f := newSettledFixture(t)
	rec := uuid.New()
	f.task(f.rule, rec, settledPlan, resizedAt, resizedAt.Format(time.RFC3339))
	f.pod(f.account, "api-1", "api", true, resizedAt)
	f.pod(f.account, "api-2", "api", true, resizedAt.Add(-time.Hour))
	assert.True(t, f.isSettled(rec))
}

func TestSettledInPlace_NewerPodReArmsTheRule(t *testing.T) {
	f := newSettledFixture(t)
	rec := uuid.New()
	f.task(f.rule, rec, settledPlan, resizedAt, resizedAt.Format(time.RFC3339))
	f.pod(f.account, "api-1", "api", true, resizedAt)
	f.pod(f.account, "api-2", "api", true, resizedAt.Add(time.Minute))
	assert.False(t, f.isSettled(rec))
}

// A recreated StatefulSet pod keeps its name, so only its creation time shows
// that it came back at the template's size.
func TestSettledInPlace_RecreatedPodWithTheSameNameReArmsTheRule(t *testing.T) {
	f := newSettledFixture(t)
	rec := uuid.New()
	f.task(f.rule, rec, settledPlan, resizedAt, resizedAt.Format(time.RFC3339))
	f.pod(f.account, "api-0", "api", true, resizedAt.Add(time.Hour))
	assert.False(t, f.isSettled(rec))
}

func TestSettledInPlace_TimestampOffsetIsNormalisedToUTC(t *testing.T) {
	f := newSettledFixture(t)
	rec := uuid.New()
	f.task(f.rule, rec, settledPlan, resizedAt, resizedAt.In(time.FixedZone("", 5*60*60)).Format(time.RFC3339))
	f.pod(f.account, "api-1", "api", true, resizedAt)
	assert.True(t, f.isSettled(rec))
}

// creation_time holds UTC in a column without a time zone, so the comparison has
// to stay in that form: read as timestamptz it would shift with the session.
func TestSettledInPlace_ComparisonIgnoresTheSessionTimeZone(t *testing.T) {
	for _, zone := range []string{"UTC", "Asia/Kolkata", "America/Los_Angeles"} {
		t.Run(zone, func(t *testing.T) {
			f := newSettledFixture(t)
			_, err := f.db.Exec(fmt.Sprintf(`SET TIME ZONE '%s'`, zone))
			require.NoError(t, err)

			settled, rearmed := uuid.New(), uuid.New()
			f.task(f.rule, settled, settledPlan, resizedAt, resizedAt.Format(time.RFC3339))
			f.pod(f.account, "api-1", "api", true, resizedAt)
			assert.True(t, f.isSettled(settled))

			f.task(f.rule, rearmed, settledPlan, resizedAt, resizedAt.Format(time.RFC3339))
			f.pod(f.account, "api-2", "api", true, resizedAt.Add(time.Minute))
			assert.False(t, f.isSettled(rearmed))
		})
	}
}

func TestSettledInPlace_DeletedNewerPodIsIgnored(t *testing.T) {
	f := newSettledFixture(t)
	rec := uuid.New()
	f.task(f.rule, rec, settledPlan, resizedAt, resizedAt.Format(time.RFC3339))
	f.pod(f.account, "api-1", "api", true, resizedAt)
	f.pod(f.account, "api-2", "api", false, resizedAt.Add(time.Minute))
	assert.True(t, f.isSettled(rec))
}

func TestSettledInPlace_BarePodMatchesByName(t *testing.T) {
	f := newSettledFixture(t)
	rec := uuid.New()
	f.task(f.rule, rec, settledPlan, resizedAt, resizedAt.Format(time.RFC3339))
	f.pod(f.account, "api", "", true, resizedAt)
	assert.True(t, f.isSettled(rec))
}

// No pod rows means we can't tell, and that must not read as done.
func TestSettledInPlace_NoPodRowsIsNotSettled(t *testing.T) {
	f := newSettledFixture(t)
	rec := uuid.New()
	f.task(f.rule, rec, settledPlan, resizedAt, resizedAt.Format(time.RFC3339))
	f.pod(uuid.New(), "api-1", "api", true, resizedAt)
	assert.False(t, f.isSettled(rec))
}

func TestSettledInPlace_PodWithoutACreationTimeIsNotSettled(t *testing.T) {
	f := newSettledFixture(t)
	rec := uuid.New()
	f.task(f.rule, rec, settledPlan, resizedAt, resizedAt.Format(time.RFC3339))
	f.pod(f.account, "api-1", "api", true, resizedAt)
	f.pod(f.account, "api-2", "api", true, nil)
	assert.False(t, f.isSettled(rec))
}

func TestSettledInPlace_ChangedRuleIsNotSettled(t *testing.T) {
	f := newSettledFixture(t)
	rec := uuid.New()
	f.task(f.rule, rec, "plan-before-the-edit", resizedAt, resizedAt.Format(time.RFC3339))
	f.pod(f.account, "api-1", "api", true, resizedAt)
	assert.False(t, f.isSettled(rec))
}

// Editing a rule and back must not revive the first resize: the second plan's
// values are the ones the pods are running.
func TestSettledInPlace_OnlyTheLatestResizeCounts(t *testing.T) {
	f := newSettledFixture(t)
	rec := uuid.New()
	f.task(f.rule, rec, settledPlan, resizedAt, resizedAt.Format(time.RFC3339))
	f.task(f.rule, rec, "plan-b", resizedAt.Add(time.Hour), resizedAt.Format(time.RFC3339))
	f.pod(f.account, "api-1", "api", true, resizedAt)
	assert.False(t, f.isSettled(rec))
}

func TestSettledInPlace_AnotherRulesResizeDoesNotCount(t *testing.T) {
	f := newSettledFixture(t)
	rec := uuid.New()
	f.task(uuid.New(), rec, settledPlan, resizedAt, resizedAt.Format(time.RFC3339))
	f.pod(f.account, "api-1", "api", true, resizedAt)
	assert.False(t, f.isSettled(rec))
}

func TestSettledInPlace_TaskWithoutAResizeDoesNotCount(t *testing.T) {
	f := newSettledFixture(t)
	rec := uuid.New()
	f.task(f.rule, rec, settledPlan, resizedAt, "")
	f.pod(f.account, "api-1", "api", true, resizedAt)
	assert.False(t, f.isSettled(rec))
}
