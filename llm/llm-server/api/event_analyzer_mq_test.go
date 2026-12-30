package api

import (
	"context"
	"encoding/json"
	"errors"
	"nudgebee/llm/common"
	"nudgebee/llm/config"
	"nudgebee/llm/events"
	"nudgebee/llm/security"
	"nudgebee/llm/workqueue"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEventMQRequeuesDatabaseSetupFailure(t *testing.T) {
	common.RegisterDatabaseManagerHook(common.Metastore, func() (*common.DatabaseManager, error) {
		return nil, assert.AnError
	})
	t.Cleanup(func() { common.RegisterDatabaseManagerHook(common.Metastore, nil) })

	data, err := json.Marshal(EventAnalysisRequest{EventId: "event", AccountId: "account", TaskToken: "token"})
	require.NoError(t, err)
	require.ErrorIs(t, processTroubleshootingEventFromMq(context.Background(), data), assert.AnError)
}

func TestEventMQRequeuesAnalysisStatusReadFailure(t *testing.T) {
	rawDB, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = rawDB.Close() })
	common.RegisterDatabaseManagerHook(common.Metastore, func() (*common.DatabaseManager, error) {
		return &common.DatabaseManager{Db: sqlx.NewDb(rawDB, "postgres")}, nil
	})
	t.Cleanup(func() { common.RegisterDatabaseManagerHook(common.Metastore, nil) })

	const eventID, accountID, tenantID = "event-status-read-failure", "account-status-read-failure", "tenant-status-read-failure"
	mock.ExpectQuery("SELECT tenant FROM cloud_accounts WHERE id =").WithArgs(accountID).
		WillReturnRows(sqlmock.NewRows([]string{"tenant"}).AddRow(tenantID))
	mock.ExpectQuery("SELECT id::text FROM cloud_accounts WHERE tenant =").WithArgs(tenantID).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(accountID))
	mock.ExpectQuery("SELECT id, fingerprint, aggregation_key, created_at FROM events WHERE id =").WithArgs(eventID, accountID).
		WillReturnError(assert.AnError)

	data, err := json.Marshal(EventAnalysisRequest{EventId: eventID, AccountId: accountID, TaskToken: "token"})
	require.NoError(t, err)
	require.ErrorIs(t, processTroubleshootingEventFromMq(context.Background(), data), assert.AnError)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestEventMQDoesNotRequeueMissingEvent(t *testing.T) {
	rawDB, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = rawDB.Close() })
	common.RegisterDatabaseManagerHook(common.Metastore, func() (*common.DatabaseManager, error) {
		return &common.DatabaseManager{Db: sqlx.NewDb(rawDB, "postgres")}, nil
	})
	t.Cleanup(func() { common.RegisterDatabaseManagerHook(common.Metastore, nil) })
	oldExchange, oldRoutingKey := config.Config.RabbitMqEventInvestigateCompletedExchange, config.Config.RabbitMqEventInvestigateCompletedRoutingKey
	config.Config.RabbitMqEventInvestigateCompletedExchange = ""
	config.Config.RabbitMqEventInvestigateCompletedRoutingKey = ""
	t.Cleanup(func() {
		config.Config.RabbitMqEventInvestigateCompletedExchange = oldExchange
		config.Config.RabbitMqEventInvestigateCompletedRoutingKey = oldRoutingKey
	})

	const eventID, accountID, tenantID = "event-not-found", "account-not-found", "tenant-not-found"
	mock.ExpectQuery("SELECT tenant FROM cloud_accounts WHERE id =").WithArgs(accountID).
		WillReturnRows(sqlmock.NewRows([]string{"tenant"}).AddRow(tenantID))
	mock.ExpectQuery("SELECT id::text FROM cloud_accounts WHERE tenant =").WithArgs(tenantID).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(accountID))
	mock.ExpectQuery("SELECT id, fingerprint, aggregation_key, created_at FROM events WHERE id =").WithArgs(eventID, accountID).
		WillReturnRows(sqlmock.NewRows([]string{"id", "fingerprint", "aggregation_key", "created_at"}))

	data, err := json.Marshal(EventAnalysisRequest{EventId: eventID, AccountId: accountID, TaskToken: "token"})
	require.NoError(t, err)
	require.NoError(t, processTroubleshootingEventFromMq(context.Background(), data))
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestEventMQRequeuesWhenPendingTokenCannotBeStored(t *testing.T) {
	rawDB, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = rawDB.Close() })
	common.RegisterDatabaseManagerHook(common.Metastore, func() (*common.DatabaseManager, error) {
		return &common.DatabaseManager{Db: sqlx.NewDb(rawDB, "postgres")}, nil
	})
	t.Cleanup(func() { common.RegisterDatabaseManagerHook(common.Metastore, nil) })

	const eventID, accountID, tenantID = "event-pending-token-failure", "account-pending-token-failure", "tenant-pending-token-failure"
	mock.ExpectQuery("SELECT tenant FROM cloud_accounts WHERE id =").WithArgs(accountID).
		WillReturnRows(sqlmock.NewRows([]string{"tenant"}).AddRow(tenantID))
	mock.ExpectQuery("SELECT id::text FROM cloud_accounts WHERE tenant =").WithArgs(tenantID).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(accountID))
	mock.ExpectQuery("SELECT id, fingerprint, aggregation_key, created_at FROM events WHERE id =").WithArgs(eventID, accountID).
		WillReturnRows(sqlmock.NewRows([]string{"id", "fingerprint", "aggregation_key", "created_at"}).AddRow(eventID, "fingerprint", "alert", time.Now()))
	mock.ExpectQuery("SELECT analysis_id FROM event_analysis_mapping WHERE event_id=").WithArgs(eventID, events.AnalysisTypeLog).
		WillReturnRows(sqlmock.NewRows([]string{"analysis_id"}).AddRow("analysis-running"))
	mock.ExpectQuery("SELECT id, analysis, status.* FROM event_log_analysis WHERE id =").WithArgs("analysis-running", accountID).
		WillReturnRows(sqlmock.NewRows([]string{"id", "analysis", "status", "event_id", "summary", "status_reason", "updated_at"}).
			AddRow("analysis-running", "", string(events.AnalysisStatusInProgress), eventID, "", "", time.Now()))

	data, err := json.Marshal(EventAnalysisRequest{EventId: eventID, AccountId: accountID, TaskToken: "token"})
	require.NoError(t, err)
	err = processTroubleshootingEventFromMqWithRegister(context.Background(), data, func(context.Context, string, string) error {
		return assert.AnError
	})
	require.ErrorIs(t, err, assert.AnError)
	require.NoError(t, mock.ExpectationsWereMet())
}

// The EVENT_AUTO_AI_SUMMARY kill switch must never reach a workflow-initiated
// investigation. When it did, processTroubleshootingEventFromMq set
// skipPublish and emitted a token-less envelope, runbook-server logged
// "investigation completion: empty task_token, dropping", and every
// llm.event_investigate node on an account with the flag off timed out on its
// StartToCloseTimeout.
func TestAutoAnalysisGateApplies(t *testing.T) {
	tests := []struct {
		name      string
		taskToken string
		want      bool
	}{
		{
			name:      "auto path (no token) is gated by the kill switch",
			taskToken: "",
			want:      true,
		},
		{
			name:      "workflow-initiated request bypasses the kill switch",
			taskToken: "dGFzay10b2tlbi1ieXRlcw==",
			want:      false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, autoAnalysisGateApplies(tt.taskToken))
		})
	}
}

func TestPublishAutoCompletion(t *testing.T) {
	cases := []struct {
		name        string
		taskToken   string
		ranAnalysis bool
		want        bool
	}{
		{"api-server request, ran here", "", true, true},
		{"api-server request, another worker's result", "", false, true},
		{"workflow request, ran here", "token", true, true},
		{"workflow request, another worker's result", "token", false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, publishAutoCompletion(tc.taskToken, tc.ranAnalysis))
		})
	}
}

// A worker that registered its token for a running analysis and then finds it finished must reply for its own token
// whatever the removal reports: "0 removed" can mean Redis removed it but the reply was lost (#43460).
func TestFinishedAfterRegisterRepliesWhateverRemovalReports(t *testing.T) {
	const eventID, accountID = "event-finished-after-register", "account-finished-after-register"
	for _, tc := range []struct {
		name    string
		removed bool
		err     error
	}{
		{"redis error", false, assert.AnError},
		{"nothing removed", false, nil},
		{"removed", true, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := removePendingToken
			t.Cleanup(func() { removePendingToken = original })
			removeCalls := 0
			removePendingToken = func(_ context.Context, event, token string) (bool, error) {
				removeCalls++
				assert.Equal(t, eventID, event)
				assert.Equal(t, "token", token)
				return tc.removed, tc.err
			}

			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			t.Cleanup(func() { _ = db.Close() })
			mock.ExpectQuery("SELECT id, fingerprint, aggregation_key, created_at FROM events").WithArgs(eventID, accountID).
				WillReturnRows(sqlmock.NewRows([]string{"id", "fingerprint", "aggregation_key", "created_at"}).AddRow(eventID, "fingerprint", "group", time.Now()))
			for _, kind := range []events.EventAnalysisType{
				events.AnalysisTypeSummary, events.AnalysisTypeInvestigation, events.AnalysisTypeLog, events.AnalysisTypeDetailedResponse,
				events.AnalysisTypeLog, events.AnalysisTypeSummary, events.AnalysisTypeInvestigation, events.AnalysisTypeDetailedResponse,
			} {
				mock.ExpectQuery("SELECT analysis_id FROM event_analysis_mapping").WithArgs(eventID, kind).
					WillReturnRows(sqlmock.NewRows([]string{"analysis_id"}))
				mock.ExpectQuery("SELECT id, analysis, status.*FROM event_log_analysis WHERE event_fingerprint").WithArgs("fingerprint", accountID, "group", kind).
					WillReturnRows(sqlmock.NewRows([]string{"id", "analysis", "status", "event_id", "summary", "status_reason", "updated_at"}).
						AddRow("row", "{}", string(events.AnalysisStatusCompleted), eventID, "consolidated findings", "", time.Now()))
			}

			var state investigationCompletedEnvelope
			replied := finishedAfterRegister(security.NewRequestContextForSuperAdmin(),
				EventAnalysisRequest{EventId: eventID, AccountId: accountID},
				&common.DatabaseManager{Db: sqlx.NewDb(db, "postgres")}, "token", &state)
			assert.True(t, replied, "a finished analysis must be replied to")
			assert.Equal(t, string(events.AnalysisStatusCompleted), state.Status)
			assert.Equal(t, 1, removeCalls)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

// With the work queue on (#37948), a message the queue can't route keeps today's
// inline path, which fails it the same way it always has.
func TestEnqueueInvestigationFromMqLeavesUnroutableMessagesInline(t *testing.T) {
	for name, body := range map[string]string{
		"not json":      `{`,
		"no event id":   `{"account_id": "a"}`,
		"no account id": `{"event_id": "e"}`,
	} {
		queued, err := enqueueInvestigationFromMq(context.Background(), []byte(body))
		assert.NoError(t, err, name)
		assert.False(t, queued, name)
	}
}

// A queued investigation that ends without a finished run tells a waiting workflow step
// FAILED, so it is released, and sends nothing else for it (#39009). Without a token it
// tells api-server too_late or gave_up, which it drops until it handles them: no
// investigation.failed workflows start for an alert nobody investigated.
func TestQueuedInvestigationEndPublishes(t *testing.T) {
	var got []investigationCompletedEnvelope
	saved := publishCompletionEnvelope
	publishCompletionEnvelope = func(_ context.Context, env investigationCompletedEnvelope) error {
		got = append(got, env)
		return nil
	}
	t.Cleanup(func() { publishCompletionEnvelope = saved })

	withToken := workqueue.Item{RefID: "event-1", AccountID: "acct-1", TenantID: "t1",
		Request: []byte(`{"account_id":"acct-1","event_id":"event-1","task_token":"tok"}`)}
	require.NoError(t, expireQueuedInvestigation(context.Background(), withToken, 34*time.Minute))
	require.Len(t, got, 1)
	assert.Equal(t, "tok", got[0].TaskToken)
	assert.Equal(t, "FAILED", got[0].Status)
	assert.Contains(t, got[0].StatusReason, "waited 34 min")

	got = nil
	noToken := workqueue.Item{RefID: "event-2", AccountID: "acct-1", TenantID: "t1",
		Request: []byte(`{"account_id":"acct-1","event_id":"event-2"}`)}
	require.NoError(t, expireQueuedInvestigation(context.Background(), noToken, 34*time.Minute))
	require.NoError(t, giveUpQueuedInvestigation(context.Background(), noToken))
	require.Len(t, got, 2)
	assert.Equal(t, "", got[0].TaskToken)
	assert.Equal(t, investigationStatusTooLate, got[0].Status)
	assert.Equal(t, investigationStatusGaveUp, got[1].Status)

	// A failed publish is returned, so the row is kept and tried again.
	publishCompletionEnvelope = func(context.Context, investigationCompletedEnvelope) error { return errors.New("broker down") }
	assert.Error(t, expireQueuedInvestigation(context.Background(), noToken, time.Hour))
}
