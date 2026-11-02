package anomoly

import (
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	"nudgebee/services/internal/database"
	"nudgebee/services/ownership"
	"nudgebee/services/security"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	_ "github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// spendLifecycleDB is a throwaway schema with the columns spend anomaly
// detection reads and writes. events is cut down to what the quiet close and
// the context facts touch, so InsertEvent fails there and nothing is published.
func spendLifecycleDB(t *testing.T) *sqlx.DB {
	t.Helper()
	dsn := os.Getenv("APP_DATABASE_URL")
	if dsn == "" {
		dsn = os.Getenv("TEST_POSTGRES_DSN")
	}
	if dsn == "" {
		if os.Getenv("REQUIRE_DB_TESTS") == "true" {
			t.Fatal("REQUIRE_DB_TESTS is set but neither APP_DATABASE_URL nor TEST_POSTGRES_DSN is")
		}
		t.Skip("no database configured; export APP_DATABASE_URL to run this suite")
	}
	db, err := sqlx.Open("postgres", dsn)
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	schema := fmt.Sprintf("spend_lifecycle_%d_%d", os.Getpid(), time.Now().UnixNano())
	_, err = db.Exec(fmt.Sprintf(`CREATE SCHEMA %s; SET search_path TO %s;
		CREATE TABLE anomaly (
			id uuid PRIMARY KEY, created_at timestamp NOT NULL DEFAULT now(), account_id uuid NOT NULL,
			tenant uuid NOT NULL, name text NOT NULL, namespace text, reference_value jsonb NOT NULL,
			current_value numeric NOT NULL, anomaly_type text NOT NULL, is_anomaly boolean NOT NULL,
			evaluated_at timestamp NOT NULL, pod_name text, training_end_time timestamp, anomaly_status text);
		CREATE TABLE cloud_accounts (id uuid PRIMARY KEY, tenant uuid, account_name text, cloud_provider text, status text, account_number text, assume_role text);
		CREATE TABLE cloud_resourses (id uuid PRIMARY KEY, service_name text, name text, resourse_id text, region text, first_seen timestamp, account uuid, tags jsonb);
		CREATE TABLE cloud_account_attrs (id uuid PRIMARY KEY DEFAULT gen_random_uuid(), name varchar(255) NOT NULL, value text, cloud_account_id uuid NOT NULL);
		CREATE TABLE recommendation (id uuid PRIMARY KEY, cloud_account_id uuid, resource_id uuid, estimated_savings double precision, rule_name text);
		CREATE TABLE recommendation_resolution (
			id uuid PRIMARY KEY DEFAULT gen_random_uuid(), recommendation_id uuid NOT NULL, status text NOT NULL,
			created_at timestamp without time zone);
		CREATE TABLE spends (
			id serial PRIMARY KEY, date timestamp, amount double precision, unit text, tenant uuid,
			cloud_account uuid, cloud_resource_id uuid, exclude_aggregate boolean NOT NULL DEFAULT false);
		CREATE TABLE events (
			id uuid PRIMARY KEY DEFAULT gen_random_uuid(), tenant uuid, cloud_account_id uuid, finding_id text,
			status text, starts_at timestamp, ends_at timestamp, aggregation_key text, subject_type text,
			subject_name text, subject_namespace text, created_at timestamp without time zone DEFAULT now(), evidences jsonb)`, schema, schema))
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = db.Exec(fmt.Sprintf(`DROP SCHEMA IF EXISTS %s CASCADE`, schema))
		_ = db.Close()
	})
	database.RegisterDatabaseManagerHook(database.Metastore, func() (*database.DatabaseManager, error) {
		return &database.DatabaseManager{Db: db}, nil
	})
	t.Cleanup(func() { database.RegisterDatabaseManagerHook(database.Metastore, nil) })
	t.Cleanup(func() { SpendAnomalyTargetDate = nil })
	// The ownership tables are not in this schema; tests that need an owner set one.
	prevResolve := resolveOwner
	resolveOwner = func(string, string, string) (ownership.OwnerResult, error) { return ownership.OwnerResult{}, nil }
	t.Cleanup(func() { resolveOwner = prevResolve })
	return db
}

type spendFixture struct {
	t       *testing.T
	db      *sqlx.DB
	tenant  string
	account string
	target  time.Time
}

func newSpendFixture(t *testing.T, db *sqlx.DB, status string) *spendFixture {
	f := &spendFixture{t: t, db: db, tenant: uuid.NewString(), account: uuid.NewString(),
		target: time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC)}
	_, err := db.Exec(`INSERT INTO cloud_accounts VALUES ($1, $2, 'acct', 'GCP', $3)`, f.account, f.tenant, status)
	require.NoError(t, err)
	return f
}

func (f *spendFixture) service(name string) string {
	return f.resource(name, name+"-resource", f.target.AddDate(0, 0, -200))
}

// resource writes a resource of a service, first seen on the given day.
func (f *spendFixture) resource(service, name string, firstSeen time.Time) string {
	id := uuid.NewString()
	_, err := f.db.Exec(`INSERT INTO cloud_resourses (id, service_name, name, resourse_id, region, first_seen, account)
		VALUES ($1, $2, $3, $3, 'us-central1', $4, $5)`, id, service, name, firstSeen, f.account)
	require.NoError(f.t, err)
	return id
}

// spend writes one day's amount for a resource, daysBack days before the target.
func (f *spendFixture) spend(resource string, daysBack int, amount float64) {
	_, err := f.db.Exec(`INSERT INTO spends (date, amount, unit, tenant, cloud_account, cloud_resource_id)
		VALUES ($1, $2, 'USD', $3, $4, $5)`, f.target.AddDate(0, 0, -daysBack), amount, f.tenant, f.account, resource)
	require.NoError(f.t, err)
}

// anomaly writes a spend anomaly row and its firing event.
func (f *spendFixture) anomaly(anomalyType AnomalyType, name, status string, ref map[string]any) string {
	id := uuid.NewString()
	raw, err := json.Marshal(ref)
	require.NoError(f.t, err)
	_, err = f.db.Exec(`INSERT INTO anomaly (id, account_id, tenant, name, reference_value, current_value, anomaly_type, is_anomaly, evaluated_at, anomaly_status)
		VALUES ($1, $2, $3, $4, $5, 0, $6, true, now(), $7)`, id, f.account, f.tenant, name, string(raw), string(anomalyType), status)
	require.NoError(f.t, err)
	_, err = f.db.Exec(`INSERT INTO events (tenant, cloud_account_id, finding_id, status, starts_at) VALUES ($1, $2, $3, 'FIRING', $4)`,
		f.tenant, f.account, id, f.target.AddDate(0, 0, -40))
	require.NoError(f.t, err)
	return id
}

func (f *spendFixture) run() {
	target := f.target
	SpendAnomalyTargetDate = &target
	ctx := security.NewRequestContextForTenantAdmin(f.tenant, nil, nil, nil)
	require.NoError(f.t, executeSpendAnomalyForAccount(ctx, cloudAccountInfo{
		AccountID: f.account, TenantID: f.tenant, AccountName: "acct", CloudProvider: "GCP"}))
}

type spendRow struct {
	ID     string          `db:"id"`
	Type   string          `db:"anomaly_type"`
	Name   string          `db:"name"`
	Status string          `db:"anomaly_status"`
	Ref    json.RawMessage `db:"reference_value"`
}

func (r spendRow) ref(t *testing.T) map[string]any {
	var m map[string]any
	require.NoError(t, json.Unmarshal(r.Ref, &m))
	return m
}

func (f *spendFixture) rows() []spendRow {
	var rows []spendRow
	require.NoError(f.t, f.db.Select(&rows, `SELECT id::text, anomaly_type, name, anomaly_status, reference_value FROM anomaly WHERE account_id = $1 ORDER BY created_at, anomaly_type`, f.account))
	return rows
}

func (f *spendFixture) row(id string) spendRow {
	var r spendRow
	require.NoError(f.t, f.db.Get(&r, `SELECT id::text, anomaly_type, name, anomaly_status, reference_value FROM anomaly WHERE id = $1`, id))
	return r
}

func (f *spendFixture) eventStatus(anomalyId string) string {
	var s string
	require.NoError(f.t, f.db.Get(&s, `SELECT status FROM events WHERE finding_id = $1`, anomalyId))
	return s
}

func openRef(start time.Time, mean float64) map[string]any {
	return map[string]any{"start_date": start.Format("2006-01-02"), "mean": mean, "frozen_mean": mean, "frozen_stddev": 5.0,
		"anomaly_days": 10, "consecutive_normal_days": 0, "total_impact": 1000.0}
}

// An open anomaly on one service used to leave its dates out of every
// service's baseline in the account. Open long enough, it emptied them all, and
// nothing else in the account could fire.
func TestSpendDetection_OtherServiceStillFiresWhileOneIsOpen_DB(t *testing.T) {
	db := spendLifecycleDB(t)
	f := newSpendFixture(t, db, "ACTIVE")
	networking, compute := f.service("Networking"), f.service("Compute Engine")
	for d := 0; d <= 45; d++ {
		f.spend(networking, d, 6000+float64(d%5)*10)
	}
	for d := 1; d <= 45; d++ {
		f.spend(compute, d, 100+float64(d%5)*2)
	}
	f.spend(compute, 0, 1000)
	f.anomaly(MetricAnomolyTypeCloudSpendService, "Networking", "OPEN", openRef(f.target.AddDate(0, 0, -40), 240))

	f.run()

	var computeAnomaly *spendRow
	for _, r := range f.rows() {
		if r.Type == "CloudSpendService" && r.Name == "Compute Engine" {
			computeAnomaly = &r
		}
	}
	require.NotNil(t, computeAnomaly, "the Compute Engine jump must raise its own anomaly")
	assert.Equal(t, "OPEN", computeAnomaly.Status)
}

// When the services that jumped carry the account's jump, only they raise
// events; the account anomaly is written, links to them, and raises none.
func TestSpendDetection_AccountJumpExplainedByAServiceRaisesNoAccountEvent_DB(t *testing.T) {
	db := spendLifecycleDB(t)
	f := newSpendFixture(t, db, "ACTIVE")
	compute, storage := f.service("Compute Engine"), f.service("Cloud Storage")
	for d := 1; d <= 45; d++ {
		f.spend(compute, d, 100+float64(d%5)*2)
		f.spend(storage, d, 50+float64(d%3))
	}
	f.spend(compute, 0, 1000)
	f.spend(storage, 0, 51)

	f.run()

	var serviceId string
	var account *spendRow
	for _, r := range f.rows() {
		switch r.Type {
		case "CloudSpendService":
			serviceId = r.ID
		case "CloudSpendAccount":
			account = &r
		}
	}
	require.NotEmpty(t, serviceId, "the Compute Engine jump must raise a service anomaly")
	require.NotNil(t, account, "the account anomaly row is still written")
	ref := account.ref(t)
	assert.Equal(t, true, ref["event_suppressed"])
	assert.Equal(t, []any{serviceId}, ref["explained_by"])
}

// On a ramp the service usually crosses a day before its account, whose noise
// is wider. The account's jump the next day is still the service's, and must
// not raise a second alert.
func TestSpendDetection_AccountCrossingADayAfterItsServiceRaisesNoAccountEvent_DB(t *testing.T) {
	db := spendLifecycleDB(t)
	f := newSpendFixture(t, db, "ACTIVE")
	compute, storage := f.service("Compute Engine"), f.service("Cloud Storage")
	for d := 2; d <= 45; d++ {
		f.spend(compute, d, 100+float64(d%5)*2)
		f.spend(storage, d, 50+float64(d%3))
	}
	f.spend(compute, 1, 1000)
	f.spend(storage, 1, 51)
	f.spend(compute, 0, 1100)
	f.spend(storage, 0, 50)
	// Yesterday's run opened the service anomaly; the account had not crossed.
	serviceId := f.anomaly(MetricAnomolyTypeCloudSpendService, "Compute Engine", "OPEN", openRef(f.target.AddDate(0, 0, -1), 104))

	f.run()

	var account *spendRow
	for _, r := range f.rows() {
		if r.Type == "CloudSpendAccount" {
			account = &r
		}
	}
	require.NotNil(t, account, "the account crosses today, so its row is written")
	ref := account.ref(t)
	assert.Equal(t, true, ref["event_suppressed"])
	assert.Equal(t, []any{serviceId}, ref["explained_by"])
}

// A tenant that turns detection off is skipped by the daily run, so its open
// anomalies would never close; they resolve quietly instead.
func TestSpendLifecycle_DetectionOffResolvesQuietly_DB(t *testing.T) {
	db := spendLifecycleDB(t)
	f := newSpendFixture(t, db, "ACTIVE")
	open := f.anomaly(MetricAnomolyTypeCloudSpendService, "Networking", "OPEN", openRef(f.target.AddDate(0, 0, -30), 240))
	staleRef := openRef(f.target.AddDate(0, 0, -30), 240)
	staleRef["stale_since"] = f.target.AddDate(0, 0, -2).Format("2006-01-02")
	stale := f.anomaly(MetricAnomolyTypeCloudSpendService, "Cloud SQL", "STALE", staleRef)

	dbms, err := database.GetDatabaseManager(database.Metastore)
	require.NoError(t, err)
	resolveAnomaliesWithDetectionOff(dbms, f.account, "acct")

	for _, id := range []string{open, stale} {
		row := f.row(id)
		assert.Equal(t, "RESOLVED", row.Status)
		assert.Equal(t, spendResolutionDetectionOff, row.ref(t)["resolution"])
		assert.Equal(t, "RESOLVED", row.ref(t)["anomaly_status"])
		assert.Equal(t, "RESOLVED", f.eventStatus(id))
	}
}

// An account that stops sending spend is not a recovery: its open anomaly goes
// STALE, its event stays as it was, and it carries on when data returns.
func TestSpendLifecycle_NoDataMarksStaleAndDataReturningReopens_DB(t *testing.T) {
	db := spendLifecycleDB(t)
	f := newSpendFixture(t, db, "ACTIVE")
	networking := f.service("Networking")
	for d := 10; d <= 40; d++ {
		f.spend(networking, d, 6000)
	}
	id := f.anomaly(MetricAnomolyTypeCloudSpendService, "Networking", "OPEN", openRef(f.target.AddDate(0, 0, -30), 240))

	f.run()

	stale := f.row(id)
	assert.Equal(t, "STALE", stale.Status)
	assert.Equal(t, "STALE", stale.ref(t)["anomaly_status"], "the status copy in reference_value follows the column")
	assert.Equal(t, f.target.Format("2006-01-02"), stale.ref(t)["stale_since"])
	assert.Equal(t, f.target.AddDate(0, 0, -10).Format("2006-01-02"), stale.ref(t)["last_spend_date"])
	assert.Equal(t, "FIRING", f.eventStatus(id), "a stale anomaly sends no resolved event")

	f.target = f.target.AddDate(0, 0, 3)
	f.spend(networking, 0, 6000)
	f.run()

	reopened := f.row(id)
	assert.Equal(t, "OPEN", reopened.Status)
	assert.Equal(t, "OPEN", reopened.ref(t)["anomaly_status"])
	assert.NotContains(t, reopened.ref(t), "stale_since")
	assert.Len(t, f.rows(), 1, "the same anomaly carries on; no second one opens")
}

// A short gap is not stale.
func TestSpendLifecycle_ShortGapStaysOpen_DB(t *testing.T) {
	db := spendLifecycleDB(t)
	f := newSpendFixture(t, db, "ACTIVE")
	networking := f.service("Networking")
	f.spend(networking, 3, 6000)
	id := f.anomaly(MetricAnomolyTypeCloudSpendService, "Networking", "OPEN", openRef(f.target.AddDate(0, 0, -30), 240))

	f.run()

	assert.Equal(t, "OPEN", f.row(id).Status)
}

// A stale anomaly that waits staleResolveAfterDays without data resolves, and
// its event closes without a resolved message.
func TestSpendLifecycle_LongStaleResolvesQuietly_DB(t *testing.T) {
	db := spendLifecycleDB(t)
	f := newSpendFixture(t, db, "ACTIVE")
	ref := openRef(f.target.AddDate(0, 0, -80), 240)
	ref["stale_since"] = f.target.AddDate(0, 0, -31).Format("2006-01-02")
	ref["last_spend_date"] = f.target.AddDate(0, 0, -38).Format("2006-01-02")
	id := f.anomaly(MetricAnomolyTypeCloudSpendService, "Networking", "STALE", ref)

	f.run()

	resolved := f.row(id)
	assert.Equal(t, "RESOLVED", resolved.Status)
	assert.Equal(t, spendResolutionNoData, resolved.ref(t)["resolution"])
	assert.Equal(t, "RESOLVED", resolved.ref(t)["anomaly_status"])
	assert.Equal(t, ref["last_spend_date"], resolved.ref(t)["end_date"])
	assert.Equal(t, "RESOLVED", f.eventStatus(id))
}

func TestSpendLifecycle_DeletedAccountResolves_DB(t *testing.T) {
	db := spendLifecycleDB(t)
	f := newSpendFixture(t, db, "DELETED")
	id := f.anomaly(MetricAnomolyTypeCloudSpendService, "Networking", "OPEN", openRef(f.target.AddDate(0, 0, -30), 240))
	live := newSpendFixture(t, db, "ACTIVE")
	liveId := live.anomaly(MetricAnomolyTypeCloudSpendService, "Networking", "OPEN", openRef(live.target.AddDate(0, 0, -30), 240))

	dbms, err := database.GetDatabaseManager(database.Metastore)
	require.NoError(t, err)
	resolveAnomaliesOfDeletedAccounts(dbms)

	assert.Equal(t, "RESOLVED", f.row(id).Status)
	assert.Equal(t, spendResolutionAccountDeleted, f.row(id).ref(t)["resolution"])
	assert.Equal(t, "RESOLVED", f.eventStatus(id))
	assert.Equal(t, "OPEN", live.row(liveId).Status, "a live account's anomaly is untouched")
}

// Expected resolves the anomaly with who and why, resolves the account anomaly
// it explained, and restarts the service's baseline from the day it began: a
// further rise from the accepted level still fires.
func TestSpendLifecycle_ExpectedResolvesAndRestartsTheBaseline_DB(t *testing.T) {
	db := spendLifecycleDB(t)
	f := newSpendFixture(t, db, "ACTIVE")
	compute := f.service("Compute Engine")
	start := f.target.AddDate(0, 0, -15)
	for d := 16; d <= 45; d++ {
		f.spend(compute, d, 100+float64(d%5)*2)
	}
	for d := 1; d <= 15; d++ {
		f.spend(compute, d, 1000+float64(d%5)*10)
	}
	f.spend(compute, 0, 1400)
	serviceId := f.anomaly(MetricAnomolyTypeCloudSpendService, "Compute Engine", "OPEN", openRef(start, 100))
	accountRef := openRef(start, 3000)
	accountRef["explained_by"] = []string{serviceId}
	accountRef["event_suppressed"] = true
	accountId := f.anomaly(MetricAnomolyTypeCloudSpendAccount, "acct", "OPEN", accountRef)

	user := uuid.NewString()
	ctx := security.NewRequestContextForUserTenant(user, f.tenant, nil, nil, nil)
	resp, err := UpdateSpendAnomalyStatus(ctx, UpdateSpendAnomalyStatusRequest{
		AnomalyId: serviceId, Status: "accepted", Reason: "new traffic from the rollout"})
	require.NoError(t, err)
	assert.Equal(t, []string{accountId}, resp.AlsoClosed)

	accepted := f.row(serviceId)
	assert.Equal(t, "RESOLVED", accepted.Status)
	ref := accepted.ref(t)
	assert.Equal(t, spendResolutionAccepted, ref["resolution"])
	assert.Equal(t, "RESOLVED", ref["anomaly_status"])
	assert.Equal(t, user, ref["accepted_by"])
	assert.Equal(t, "new traffic from the rollout", ref["accept_reason"])
	linked := f.row(accountId)
	assert.Equal(t, "RESOLVED", linked.Status)
	assert.Equal(t, serviceId, linked.ref(t)["accepted_with"])

	_, err = UpdateSpendAnomalyStatus(ctx, UpdateSpendAnomalyStatusRequest{
		AnomalyId: serviceId, Status: "accepted", Reason: "again"})
	assert.ErrorIs(t, err, ErrSpendAnomalyNotOpen)

	f.run()

	var rose bool
	for _, r := range f.rows() {
		if r.Type == "CloudSpendService" && r.Status == "OPEN" {
			rose = true
		}
	}
	assert.True(t, rose, "a rise from the accepted level must still fire; the old level is not in the baseline")
}

// An account anomaly explained by two services closes with the second accept,
// not the first: until then part of its jump is still unexplained.
func TestSpendLifecycle_AccountClosesWithTheLastExplainingService_DB(t *testing.T) {
	db := spendLifecycleDB(t)
	f := newSpendFixture(t, db, "ACTIVE")
	start := f.target.AddDate(0, 0, -5)
	first := f.anomaly(MetricAnomolyTypeCloudSpendService, "Compute Engine", "OPEN", openRef(start, 100))
	second := f.anomaly(MetricAnomolyTypeCloudSpendService, "Cloud Storage", "OPEN", openRef(start, 50))
	accountRef := openRef(start, 3000)
	accountRef["explained_by"] = []string{first, second}
	accountRef["event_suppressed"] = true
	account := f.anomaly(MetricAnomolyTypeCloudSpendAccount, "acct", "OPEN", accountRef)
	ctx := security.NewRequestContextForUserTenant(uuid.NewString(), f.tenant, nil, nil, nil)

	resp, err := UpdateSpendAnomalyStatus(ctx, UpdateSpendAnomalyStatusRequest{AnomalyId: first, Status: "accepted", Reason: "rollout"})
	require.NoError(t, err)
	assert.Empty(t, resp.AlsoClosed)
	assert.Equal(t, "OPEN", f.row(account).Status)

	resp, err = UpdateSpendAnomalyStatus(ctx, UpdateSpendAnomalyStatusRequest{AnomalyId: second, Status: "accepted", Reason: "backups"})
	require.NoError(t, err)
	assert.Equal(t, []string{account}, resp.AlsoClosed)
	assert.Equal(t, "RESOLVED", f.row(account).Status)
}

// The daily run reads an anomaly, a person marks it expected, then the run
// writes its tracking: the write must not undo the decision.
func TestSpendLifecycle_DailyTrackingDoesNotUndoAnExpected_DB(t *testing.T) {
	db := spendLifecycleDB(t)
	f := newSpendFixture(t, db, "ACTIVE")
	id := f.anomaly(MetricAnomolyTypeCloudSpendService, "Networking", "OPEN", openRef(f.target.AddDate(0, 0, -20), 240))
	dbms, err := database.GetDatabaseManager(database.Metastore)
	require.NoError(t, err)
	open, err := getOpenSpendAnomalies(dbms, f.account)
	require.NoError(t, err)
	require.Len(t, open, 1)

	ctx := security.NewRequestContextForUserTenant(uuid.NewString(), f.tenant, nil, nil, nil)
	_, err = UpdateSpendAnomalyStatus(ctx, UpdateSpendAnomalyStatusRequest{AnomalyId: id, Status: "accepted", Reason: "expected"})
	require.NoError(t, err)

	stillOpen, err := updateOpenAnomalyTracking(dbms, open[0], 6000)
	require.NoError(t, err)
	assert.False(t, stillOpen)
	row := f.row(id)
	assert.Equal(t, "RESOLVED", row.Status)
	assert.Equal(t, spendResolutionAccepted, row.ref(t)["resolution"])
}

func TestUpdateSpendAnomalyStatus_RefusesBadRequests_DB(t *testing.T) {
	db := spendLifecycleDB(t)
	f := newSpendFixture(t, db, "ACTIVE")
	id := f.anomaly(MetricAnomolyTypeCloudSpendService, "Networking", "OPEN", openRef(f.target.AddDate(0, 0, -30), 240))
	ctx := security.NewRequestContextForUserTenant(uuid.NewString(), f.tenant, nil, nil, nil)
	other := security.NewRequestContextForUserTenant(uuid.NewString(), uuid.NewString(), nil, nil, nil)

	for name, tc := range map[string]struct {
		ctx  *security.RequestContext
		req  UpdateSpendAnomalyStatusRequest
		want error
	}{
		"no reason":       {ctx, UpdateSpendAnomalyStatusRequest{AnomalyId: id, Status: "accepted", Reason: "  "}, ErrInvalidSpendAnomalyRequest},
		"unknown status":  {ctx, UpdateSpendAnomalyStatusRequest{AnomalyId: id, Status: "dismissed", Reason: "x"}, ErrInvalidSpendAnomalyRequest},
		"bad id":          {ctx, UpdateSpendAnomalyStatusRequest{AnomalyId: "nope", Status: "accepted", Reason: "x"}, ErrInvalidSpendAnomalyRequest},
		"another tenant":  {other, UpdateSpendAnomalyStatusRequest{AnomalyId: id, Status: "accepted", Reason: "x"}, ErrSpendAnomalyNotFound},
		"missing anomaly": {ctx, UpdateSpendAnomalyStatusRequest{AnomalyId: uuid.NewString(), Status: "accepted", Reason: "x"}, ErrSpendAnomalyNotFound},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := UpdateSpendAnomalyStatus(tc.ctx, tc.req)
			assert.ErrorIs(t, err, tc.want)
		})
	}
	assert.Equal(t, "OPEN", f.row(id).Status)
}
