package recommendation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/url"
	"os"
	"regexp"
	"testing"
	"time"

	"nudgebee/services/internal/database"
	"nudgebee/services/internal/database/models"
	"nudgebee/services/observability"
	"nudgebee/services/security"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A producer may archive its rows only after its reads have succeeded. A failed or
// unknown read leaves them alone, and an empty answer from a healthy read clears them.

const (
	refreshTenant  = "00000000-0000-0000-0000-00000000aaaa"
	refreshAccount = "00000000-0000-0000-0000-00000000bbbb"

	busyID      = "00000000-0000-0000-0000-000000000001"
	idleID      = "00000000-0000-0000-0000-000000000002"
	downID      = "00000000-0000-0000-0000-000000000003"
	noSeriesID  = "00000000-0000-0000-0000-000000000004"
	dismissedID = "00000000-0000-0000-0000-000000000005"

	abandonedCategory = "RightSizing"
	abandonedRule     = "abandoned_resource"
	spotCategory      = "K8sSpotRecommendation"
	spotRule          = "Spot instance recommendation"
	healthCategory    = "Configuration"
	healthRule        = "health_check"

	busyRate = 9000.0
	idleRate = 10.0
)

var (
	errRead = errors.New("read failed")

	spotWorkloadsRe = regexp.QuoteMeta("select cr2.cloud_account_id::varchar")
	spotCronJobsRe  = regexp.QuoteMeta("WITH pod_info AS MATERIALIZED")
	healthQueryRe   = regexp.QuoteMeta("FROM k8s_workloads ksw")
	accountQueryRe  = "FROM cloud_accounts WHERE id = \\$1"

	healthColumns = []string{"tenant_id", "cloud_resource_id", "cloud_account_id", "name", "namespace", "kind", "meta", "labels", "unhealthy_events"}
)

func refreshCtx(t *testing.T) *security.RequestContext {
	t.Helper()
	var sc security.SecurityContext
	require.NoError(t, json.Unmarshal([]byte(`{"TenantId":"`+refreshTenant+`","AccountIds":["`+refreshAccount+`"],"Roles":["tenant_admin"]}`), &sc))
	return security.NewRequestContext(context.Background(), &sc, slog.Default(), nil, nil)
}

// stubNetworkAnswers answers by workload name. A name with no answer fails its fetch.
func stubNetworkAnswers(t *testing.T, answers map[string]observability.OutputMetricQuery) {
	t.Helper()
	previous := fetchNetworkUtilisation
	fetchNetworkUtilisation = func(_ *security.RequestContext, req observability.GetUtilisationTrendRequest) (observability.OutputMetricQuery, error) {
		out, ok := answers[req.Request["workload_name"].(string)]
		if !ok {
			return observability.OutputMetricQuery{}, errRead
		}
		return out, nil
	}
	t.Cleanup(func() { fetchNetworkUtilisation = previous })
}

func networkKeys(key observability.QueryResult) observability.OutputMetricQuery {
	receive, transmit := key, key
	receive.QueryKey, transmit.QueryKey = "network_receive_packet", "network_transmit_packets"
	return observability.OutputMetricQuery{Results: []observability.QueryResult{receive, transmit}}
}

func trafficAnswer(rate float64) observability.OutputMetricQuery {
	now := time.Now().Unix()
	return networkKeys(observability.QueryResult{Payload: []observability.Result{
		{Values: []float64{rate, rate}, Timestamps: []int64{now - 7*86400, now}},
	}})
}

// silentAnswer is what a source that drops a backend error returns, and what a workload
// with no series returns: every key empty, with no Error and no Note.
func silentAnswer() observability.OutputMetricQuery {
	return networkKeys(observability.QueryResult{Payload: []observability.Result{}})
}

func notedAnswer() observability.OutputMetricQuery {
	return networkKeys(observability.QueryResult{Payload: []observability.Result{}, Note: "no metrics provider resolved for this account"})
}

func failedAnswer() observability.OutputMetricQuery {
	return networkKeys(observability.QueryResult{Payload: []observability.Result{}, Error: errp("backend returned 503")})
}

func mockedDbms(t *testing.T) (*database.DatabaseManager, sqlmock.Sqlmock) {
	t.Helper()
	mock := mockMetastore(t)
	dbms, err := database.GetDatabaseManager(database.Metastore)
	require.NoError(t, err)
	return dbms, mock
}

func expectEligibleWorkloads(mock sqlmock.Sqlmock, ids map[string]string) {
	mock.ExpectQuery("SELECT value FROM cloud_account_attrs").WillReturnRows(sqlmock.NewRows([]string{"value"}))
	rows := sqlmock.NewRows([]string{"tenant_id", "cloud_resource_id", "cloud_account_id", "name", "namespace", "kind", "amount"})
	for name, id := range ids {
		rows.AddRow(refreshTenant, id, refreshAccount, name, "shop", "Deployment", 1.5)
	}
	mock.ExpectQuery("FROM k8s_workloads ksw").WillReturnRows(rows)
}

func expectArchive(mock sqlmock.Sqlmock, category, rule string, keep any) {
	mock.ExpectBegin()
	mock.ExpectExec("update recommendation").
		WithArgs(models.RecommendationStatusArchive, refreshAccount, category, rule, models.RecommendationStatusOpen, keep).
		WillReturnResult(sqlmock.NewResult(0, 1))
}

func expectSpotReads(mock sqlmock.Sqlmock) {
	mock.ExpectQuery(spotWorkloadsRe).WithArgs(refreshAccount).WillReturnRows(sqlmock.NewRows([]string{"cloud_resource_id"}))
	mock.ExpectQuery(spotCronJobsRe).WithArgs(refreshAccount).WillReturnRows(sqlmock.NewRows([]string{"resource_id"}))
}

func healthRow(rows *sqlmock.Rows, id, name, meta string) *sqlmock.Rows {
	return rows.AddRow(refreshTenant, id, refreshAccount, name, "shop", "Deployment", []byte(meta), []byte(`{}`), nil)
}

// sqlmock refuses a Begin nothing expected, and that error is not the one each case
// names, so ErrorContains also proves no write was attempted.
func TestFailedReadWritesNothing(t *testing.T) {
	workloads := map[string]string{"web": busyID, "api": idleID}
	silent := map[string]observability.OutputMetricQuery{"web": silentAnswer(), "api": silentAnswer()}
	noData := "no workload returned network data"

	abandoned := func(answers map[string]observability.OutputMetricQuery) func(*testing.T, sqlmock.Sqlmock) {
		return func(t *testing.T, mock sqlmock.Sqlmock) {
			stubNetworkAnswers(t, answers)
			expectEligibleWorkloads(mock, workloads)
		}
	}

	tests := []struct {
		name    string
		process func(*security.RequestContext, string, *database.DatabaseManager) error
		setup   func(*testing.T, sqlmock.Sqlmock)
		wantErr string
	}{
		{"abandoned: every fetch fails", processAbandonedRecommendations, abandoned(nil), noData},
		{"abandoned: every key fails", processAbandonedRecommendations,
			abandoned(map[string]observability.OutputMetricQuery{"web": failedAnswer(), "api": failedAnswer()}), noData},
		{"abandoned: no provider resolves", processAbandonedRecommendations,
			abandoned(map[string]observability.OutputMetricQuery{"web": notedAnswer(), "api": notedAnswer()}), noData},
		{"abandoned: backend failure reported as an empty answer", processAbandonedRecommendations, abandoned(silent), noData},
		{"abandoned: no results at all", processAbandonedRecommendations,
			abandoned(map[string]observability.OutputMetricQuery{"web": {}, "api": {}}), noData},
		{"abandoned: workload list fails", processAbandonedRecommendations, func(_ *testing.T, mock sqlmock.Sqlmock) {
			mock.ExpectQuery("SELECT value FROM cloud_account_attrs").WillReturnRows(sqlmock.NewRows([]string{"value"}))
			mock.ExpectQuery("FROM k8s_workloads ksw").WillReturnError(errRead)
		}, errRead.Error()},

		{"spot: workload query fails", processSpotInstanceRecommendations, func(_ *testing.T, mock sqlmock.Sqlmock) {
			mock.ExpectQuery(spotWorkloadsRe).WillReturnError(errRead)
		}, errRead.Error()},
		{"spot: workload rows break off", processSpotInstanceRecommendations, func(_ *testing.T, mock sqlmock.Sqlmock) {
			mock.ExpectQuery(spotWorkloadsRe).WillReturnRows(
				sqlmock.NewRows([]string{"cloud_resource_id"}).AddRow(busyID).AddRow(idleID).RowError(1, errRead))
		}, errRead.Error()},
		{"spot: cronjob query fails", processSpotInstanceRecommendations, func(_ *testing.T, mock sqlmock.Sqlmock) {
			mock.ExpectQuery(spotWorkloadsRe).WillReturnRows(sqlmock.NewRows([]string{"cloud_resource_id"}))
			mock.ExpectQuery(spotCronJobsRe).WillReturnError(errRead)
		}, errRead.Error()},
		{"spot: account read fails", processSpotInstanceRecommendations, func(_ *testing.T, mock sqlmock.Sqlmock) {
			expectSpotReads(mock)
			mock.ExpectQuery(accountQueryRe).WillReturnError(errRead)
		}, errRead.Error()},

		{"health check: query fails", processHealthCheckRecommendations, func(_ *testing.T, mock sqlmock.Sqlmock) {
			mock.ExpectQuery(healthQueryRe).WillReturnError(errRead)
		}, errRead.Error()},
		{"health check: rows break off", processHealthCheckRecommendations, func(_ *testing.T, mock sqlmock.Sqlmock) {
			rows := healthRow(sqlmock.NewRows(healthColumns), busyID, "web", `{}`)
			mock.ExpectQuery(healthQueryRe).WillReturnRows(healthRow(rows, idleID, "api", `{}`).RowError(1, errRead))
		}, errRead.Error()},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dbms, mock := mockedDbms(t)
			tt.setup(t, mock)

			err := tt.process(refreshCtx(t), refreshAccount, dbms)

			require.ErrorContains(t, err, tt.wantErr)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

// A run stopped before its first read has learned nothing, so it must not clear.
func TestAbandonedScanStoppedBeforeItsFirstReadWritesNothing(t *testing.T) {
	dbms, mock := mockedDbms(t)
	expectEligibleWorkloads(mock, map[string]string{"web": busyID})
	stubNetworkAnswers(t, map[string]observability.OutputMetricQuery{"web": trafficAnswer(busyRate)})
	stopped, cancel := context.WithCancel(context.Background())
	cancel()
	base := refreshCtx(t)
	ctx := security.NewRequestContext(stopped, base.GetSecurityContext(), slog.Default(), nil, nil)

	err := processAbandonedRecommendations(ctx, refreshAccount, dbms)

	require.ErrorContains(t, err, "eligible=1 unread=1 empty=0")
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestHealthyEmptyReadClearsRows(t *testing.T) {
	tests := []struct {
		name    string
		process func(*security.RequestContext, string, *database.DatabaseManager) error
		setup   func(*testing.T, sqlmock.Sqlmock)
	}{
		{"abandoned: no eligible workloads", processAbandonedRecommendations, func(_ *testing.T, mock sqlmock.Sqlmock) {
			expectEligibleWorkloads(mock, nil)
			expectArchive(mock, abandonedCategory, abandonedRule, nil)
		}},
		{"abandoned: every workload has traffic", processAbandonedRecommendations, func(t *testing.T, mock sqlmock.Sqlmock) {
			stubNetworkAnswers(t, map[string]observability.OutputMetricQuery{"web": trafficAnswer(busyRate)})
			expectEligibleWorkloads(mock, map[string]string{"web": busyID})
			expectArchive(mock, abandonedCategory, abandonedRule, nil)
		}},
		{"spot: nothing eligible", processSpotInstanceRecommendations, func(_ *testing.T, mock sqlmock.Sqlmock) {
			expectSpotReads(mock)
			mock.ExpectQuery(accountQueryRe).WillReturnRows(sqlmock.NewRows([]string{"id", "tenant"}).AddRow(refreshAccount, refreshTenant))
			expectArchive(mock, spotCategory, spotRule, nil)
		}},
		{"health check: no workloads", processHealthCheckRecommendations, func(_ *testing.T, mock sqlmock.Sqlmock) {
			mock.ExpectQuery(healthQueryRe).WillReturnRows(sqlmock.NewRows(healthColumns))
			expectArchive(mock, healthCategory, healthRule, "{}")
		}},
		{"health check: every workload has its probes", processHealthCheckRecommendations, func(_ *testing.T, mock sqlmock.Sqlmock) {
			meta := `{"config":{"containers":[{"liveness_probe":{},"readiness_probe":{}}]}}`
			mock.ExpectQuery(healthQueryRe).WillReturnRows(healthRow(sqlmock.NewRows(healthColumns), busyID, "web", meta))
			expectArchive(mock, healthCategory, healthRule, "{}")
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dbms, mock := mockedDbms(t)
			tt.setup(t, mock)
			mock.ExpectCommit()

			require.NoError(t, tt.process(refreshCtx(t), refreshAccount, dbms))
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestPartialAbandonedScanKeepsOnlyWhatItCouldNotRead(t *testing.T) {
	tests := []struct {
		name string
		down map[string]observability.OutputMetricQuery
	}{
		{"its fetch failed", nil},
		{"a key failed", map[string]observability.OutputMetricQuery{"down": failedAnswer()}},
		{"no key was answered", map[string]observability.OutputMetricQuery{"down": notedAnswer()}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dbms, mock := mockedDbms(t)
			answers := map[string]observability.OutputMetricQuery{
				"busy":      trafficAnswer(busyRate),
				"idle":      trafficAnswer(idleRate),
				"no-series": silentAnswer(),
			}
			maps.Copy(answers, tt.down)
			stubNetworkAnswers(t, answers)
			expectEligibleWorkloads(mock, map[string]string{"busy": busyID, "idle": idleID, "down": downID, "no-series": noSeriesID})
			expectArchive(mock, abandonedCategory, abandonedRule, `{"`+downID+`"}`)
			mock.ExpectExec("INSERT INTO recommendation").WillReturnResult(sqlmock.NewResult(0, 1))
			mock.ExpectCommit()

			require.NoError(t, processAbandonedRecommendations(refreshCtx(t), refreshAccount, dbms))
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestHealthCheckKeepsAWorkloadItCouldNotParse(t *testing.T) {
	dbms, mock := mockedDbms(t)
	rows := healthRow(sqlmock.NewRows(healthColumns), downID, "broken", `[]`)
	mock.ExpectQuery(healthQueryRe).WillReturnRows(healthRow(rows, idleID, "no-probes", `{}`))
	expectArchive(mock, healthCategory, healthRule, `{"`+downID+`"}`)
	mock.ExpectExec("INSERT INTO recommendation").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	require.NoError(t, processHealthCheckRecommendations(refreshCtx(t), refreshAccount, dbms))
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestFailedWriteRollsTheClearBack(t *testing.T) {
	dbms, mock := mockedDbms(t)
	expectArchive(mock, healthCategory, healthRule, nil)
	mock.ExpectExec("INSERT INTO recommendation").WillReturnError(errRead)
	mock.ExpectRollback()

	err := replaceRecommendationData(refreshCtx(t), dbms, refreshAccount, healthCategory, healthRule,
		[]map[string]any{refreshRow(busyID)}, nil)

	require.ErrorIs(t, err, errRead)
	require.NoError(t, mock.ExpectationsWereMet())
}

func refreshRow(objectID string) map[string]any {
	return map[string]any{
		"tenant_id":             refreshTenant,
		"recommendation":        `{}`,
		"cloud_account_id":      refreshAccount,
		"resource_id":           objectID,
		"category":              healthCategory,
		"rule_name":             healthRule,
		"severity":              "Medium",
		"estimated_savings":     0,
		"account_object_id":     objectID,
		"status":                models.RecommendationStatusOpen,
		"recommendation_action": "Modify",
		"updated_at":            time.Now().UTC(),
	}
}

// refreshDB gives each case its own schema holding only what the three producers read
// and write, so a case can make a read fail by dropping a table.
func refreshDB(t *testing.T) *database.DatabaseManager {
	t.Helper()
	dsn := os.Getenv("APP_DATABASE_URL")
	if dsn == "" {
		if os.Getenv("REQUIRE_DB_TESTS") == "true" {
			t.Fatal("REQUIRE_DB_TESTS is set but APP_DATABASE_URL is empty")
		}
		t.Skip("skipping: APP_DATABASE_URL is not set")
	}
	admin, err := sqlx.Connect("postgres", dsn)
	if err != nil {
		if os.Getenv("REQUIRE_DB_TESTS") == "true" {
			t.Fatalf("REQUIRE_DB_TESTS is set but the database is not accessible: %v", err)
		}
		t.Skipf("skipping: database not accessible: %v", err)
	}
	schema := fmt.Sprintf("recommendation_refresh_test_%d_%d", os.Getpid(), time.Now().UnixNano())
	_, err = admin.Exec(fmt.Sprintf(`CREATE SCHEMA %s`, schema))
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = admin.Exec(fmt.Sprintf(`DROP SCHEMA IF EXISTS %s CASCADE`, schema))
		_ = admin.Close()
	})

	parsed, err := url.Parse(dsn)
	require.NoError(t, err)
	query := parsed.Query()
	query.Set("search_path", schema)
	parsed.RawQuery = query.Encode()
	db, err := sqlx.Connect("postgres", parsed.String())
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	for _, ddl := range []string{
		`CREATE TABLE recommendation (
			id uuid PRIMARY KEY DEFAULT gen_random_uuid(), created_at timestamp DEFAULT now(), updated_at timestamp DEFAULT now(),
			tenant_id uuid, cloud_account_id uuid, resource_id uuid, recommendation jsonb, severity text, category text,
			rule_name text, estimated_savings float8, recommendation_action text, account_object_id text, status text,
			finops_score int, finops_band text, finops_score_breakdown jsonb,
			UNIQUE (rule_name, cloud_account_id, resource_id, category, account_object_id))`,
		`CREATE TABLE cloud_account_attrs (cloud_account_id uuid, name text, value text)`,
		`CREATE TABLE k8s_workloads (tenant_id uuid, cloud_resource_id uuid, cloud_account_id uuid, is_active boolean,
			name text, namespace text, kind text, meta jsonb, labels jsonb)`,
		`CREATE TABLE k8s_pods (tenant_id uuid, cloud_account_id uuid, cloud_resource_id uuid, is_active boolean,
			status text, meta jsonb, last_seen timestamptz)`,
		`CREATE TABLE k8s_nodes (tenant_id uuid, cloud_account_id uuid, name text, node_type text, meta jsonb)`,
		`CREATE TABLE spends (cloud_account uuid, cloud_resource_id uuid, amount float8, tags jsonb, date timestamp)`,
		`CREATE TABLE cloud_resource_details (resource_type text, resource_region text, resource_cost float8)`,
		`CREATE TABLE events (cloud_account_id uuid, subject_name text, subject_namespace text, finding_type text, starts_at timestamptz)`,
	} {
		_, err := db.Exec(ddl)
		require.NoError(t, err)
	}
	return &database.DatabaseManager{Db: db}
}

func seedRecommendation(t *testing.T, dbms *database.DatabaseManager, category, rule, objectID, status string) {
	t.Helper()
	var id any
	if objectID != "" {
		id = objectID
	}
	_, err := dbms.Db.Exec(`INSERT INTO recommendation
		(tenant_id, cloud_account_id, resource_id, recommendation, severity, category, rule_name, estimated_savings,
		 recommendation_action, account_object_id, status)
		VALUES ($1, $2, $3, '{}', 'Medium', $4, $5, 100, 'Modify', $6, $7)`,
		refreshTenant, refreshAccount, id, category, rule, id, status)
	require.NoError(t, err)
}

func seedEligibleWorkload(t *testing.T, dbms *database.DatabaseManager, id, name string) {
	t.Helper()
	_, err := dbms.Db.Exec(`INSERT INTO k8s_workloads VALUES ($1, $2, $3, true, $4, 'shop', 'Deployment', '{}', '{}')`,
		refreshTenant, id, refreshAccount, name)
	require.NoError(t, err)
	_, err = dbms.Db.Exec(`INSERT INTO spends VALUES ($1, $2, 2.5, $3::jsonb)`, refreshAccount, id,
		fmt.Sprintf(`{"controllerKind":"Deployment","controller":%q,"namespace":"shop"}`, name))
	require.NoError(t, err)
}

// statuses reads each row's status by account_object_id. A row with none is "".
func statuses(t *testing.T, dbms *database.DatabaseManager) map[string]string {
	t.Helper()
	rows := []struct {
		ObjectID string `db:"object_id"`
		Status   string `db:"status"`
	}{}
	require.NoError(t, dbms.Db.Select(&rows, `SELECT coalesce(account_object_id, '') AS object_id, status FROM recommendation`))
	got := make(map[string]string, len(rows))
	for _, r := range rows {
		got[r.ObjectID] = r.Status
	}
	return got
}

func TestAbandonedRefreshOnRealRows_DB(t *testing.T) {
	const open, archived, dismissed = "Open", "Archive", "Dismissed"

	seed := func(t *testing.T) *database.DatabaseManager {
		dbms := refreshDB(t)
		for _, id := range []string{busyID, idleID, downID, noSeriesID, ""} {
			seedRecommendation(t, dbms, abandonedCategory, abandonedRule, id, open)
		}
		seedRecommendation(t, dbms, abandonedCategory, abandonedRule, dismissedID, dismissed)
		seedRecommendation(t, dbms, healthCategory, healthRule, busyID, open)
		seedEligibleWorkload(t, dbms, busyID, "busy")
		seedEligibleWorkload(t, dbms, idleID, "idle")
		seedEligibleWorkload(t, dbms, downID, "down")
		seedEligibleWorkload(t, dbms, noSeriesID, "no-series")
		return dbms
	}
	untouched := map[string]string{busyID: open, idleID: open, downID: open, noSeriesID: open, "": open, dismissedID: dismissed}

	t.Run("provider down", func(t *testing.T) {
		dbms := seed(t)
		stubNetworkAnswers(t, nil)
		require.Error(t, processAbandonedRecommendations(refreshCtx(t), refreshAccount, dbms))
		assert.Equal(t, untouched, statuses(t, dbms))
	})

	t.Run("backend failure reported as an empty answer", func(t *testing.T) {
		dbms := seed(t)
		stubNetworkAnswers(t, map[string]observability.OutputMetricQuery{
			"busy": silentAnswer(), "idle": silentAnswer(), "down": silentAnswer(), "no-series": silentAnswer(),
		})
		require.Error(t, processAbandonedRecommendations(refreshCtx(t), refreshAccount, dbms))
		assert.Equal(t, untouched, statuses(t, dbms))
	})

	t.Run("partial outage", func(t *testing.T) {
		dbms := seed(t)
		stubNetworkAnswers(t, map[string]observability.OutputMetricQuery{
			"busy": trafficAnswer(busyRate), "idle": trafficAnswer(idleRate), "no-series": silentAnswer(),
		})
		require.NoError(t, processAbandonedRecommendations(refreshCtx(t), refreshAccount, dbms))
		assert.Equal(t, map[string]string{
			busyID: archived, idleID: open, downID: open, noSeriesID: archived, "": archived, dismissedID: dismissed,
		}, statuses(t, dbms))

		var refreshed, kept float64
		require.NoError(t, dbms.Db.Get(&refreshed, `SELECT estimated_savings FROM recommendation WHERE account_object_id = $1 AND category = $2`, idleID, abandonedCategory))
		require.NoError(t, dbms.Db.Get(&kept, `SELECT estimated_savings FROM recommendation WHERE account_object_id = $1 AND category = $2`, downID, abandonedCategory))
		assert.Equal(t, 75.0, refreshed, "a row the scan read again carries the fresh savings")
		assert.Equal(t, 100.0, kept, "a row the scan could not read keeps its savings")
	})

	t.Run("healthy read with nothing abandoned", func(t *testing.T) {
		dbms := seed(t)
		stubNetworkAnswers(t, map[string]observability.OutputMetricQuery{
			"busy": trafficAnswer(busyRate), "idle": trafficAnswer(busyRate), "down": trafficAnswer(busyRate), "no-series": trafficAnswer(busyRate),
		})
		require.NoError(t, processAbandonedRecommendations(refreshCtx(t), refreshAccount, dbms))
		assert.Equal(t, map[string]string{
			busyID: archived, idleID: archived, downID: archived, noSeriesID: archived, "": archived, dismissedID: dismissed,
		}, statuses(t, dbms))
	})

	t.Run("no eligible workloads", func(t *testing.T) {
		dbms := seed(t)
		_, err := dbms.Db.Exec(`DELETE FROM k8s_workloads`)
		require.NoError(t, err)
		stubNetworkAnswers(t, nil)
		require.NoError(t, processAbandonedRecommendations(refreshCtx(t), refreshAccount, dbms))
		assert.Equal(t, map[string]string{
			busyID: archived, idleID: archived, downID: archived, noSeriesID: archived, "": archived, dismissedID: dismissed,
		}, statuses(t, dbms))
	})
}

func TestSpotRefreshOnRealRows_DB(t *testing.T) {
	seed := func(t *testing.T) *database.DatabaseManager {
		dbms := refreshDB(t)
		seedRecommendation(t, dbms, spotCategory, spotRule, busyID, "Open")
		seedRecommendation(t, dbms, spotCategory, spotRule, "", "Open")
		seedRecommendation(t, dbms, spotCategory, spotRule, dismissedID, "Dismissed")
		return dbms
	}

	t.Run("failed read", func(t *testing.T) {
		dbms := seed(t)
		_, err := dbms.Db.Exec(`DROP TABLE k8s_pods`)
		require.NoError(t, err)
		require.ErrorContains(t, processSpotInstanceRecommendations(refreshCtx(t), refreshAccount, dbms), "k8s_pods")
		assert.Equal(t, map[string]string{busyID: "Open", "": "Open", dismissedID: "Dismissed"}, statuses(t, dbms))
	})

	t.Run("healthy empty read", func(t *testing.T) {
		dbms := seed(t)
		mock := mockMetastore(t)
		mock.ExpectQuery(accountQueryRe).WillReturnRows(sqlmock.NewRows([]string{"id", "tenant"}).AddRow(refreshAccount, refreshTenant))
		require.NoError(t, processSpotInstanceRecommendations(refreshCtx(t), refreshAccount, dbms))
		assert.Equal(t, map[string]string{busyID: "Archive", "": "Archive", dismissedID: "Dismissed"}, statuses(t, dbms))
	})
}

func TestHealthCheckRefreshOnRealRows_DB(t *testing.T) {
	seed := func(t *testing.T) *database.DatabaseManager {
		dbms := refreshDB(t)
		seedRecommendation(t, dbms, healthCategory, healthRule, busyID, "Open")
		seedRecommendation(t, dbms, healthCategory, healthRule, "", "Open")
		seedRecommendation(t, dbms, healthCategory, healthRule, dismissedID, "Dismissed")
		return dbms
	}

	t.Run("failed read", func(t *testing.T) {
		dbms := seed(t)
		_, err := dbms.Db.Exec(`DROP TABLE events`)
		require.NoError(t, err)
		require.ErrorContains(t, processHealthCheckRecommendations(refreshCtx(t), refreshAccount, dbms), "events")
		assert.Equal(t, map[string]string{busyID: "Open", "": "Open", dismissedID: "Dismissed"}, statuses(t, dbms))
	})

	t.Run("healthy empty read", func(t *testing.T) {
		dbms := seed(t)
		require.NoError(t, processHealthCheckRecommendations(refreshCtx(t), refreshAccount, dbms))
		assert.Equal(t, map[string]string{busyID: "Archive", "": "Archive", dismissedID: "Dismissed"}, statuses(t, dbms))
	})

	t.Run("a workload it could not parse keeps its row", func(t *testing.T) {
		dbms := seed(t)
		_, err := dbms.Db.Exec(`INSERT INTO k8s_workloads VALUES ($1, $2, $3, true, 'broken', 'shop', 'Deployment', '[]', '{}')`,
			refreshTenant, busyID, refreshAccount)
		require.NoError(t, err)
		require.NoError(t, processHealthCheckRecommendations(refreshCtx(t), refreshAccount, dbms))
		assert.Equal(t, map[string]string{busyID: "Open", "": "Archive", dismissedID: "Dismissed"}, statuses(t, dbms))
	})

	t.Run("a failed write leaves the rows open", func(t *testing.T) {
		dbms := seed(t)
		bad := refreshRow("not-a-uuid")
		require.Error(t, replaceRecommendationData(refreshCtx(t), dbms, refreshAccount, healthCategory, healthRule, []map[string]any{bad}, nil))
		assert.Equal(t, map[string]string{busyID: "Open", "": "Open", dismissedID: "Dismissed"}, statuses(t, dbms))
	})
}
