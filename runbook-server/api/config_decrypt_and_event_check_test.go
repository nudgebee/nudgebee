package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"nudgebee/runbook/internal/model"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

const (
	decTenant = "11111111-1111-1111-1111-111111111111"
	decEvent  = "44444444-4444-4444-4444-444444444444"
)

func decWire(extra string) string {
	return `{"TenantId":"` + decTenant + `","UserId":"u1","AccountIds":["` + gateAcctA + `"],` + extra + `}`
}

// serveRPC posts one RPC action as the given principal and returns the response.
func serveRPC(t *testing.T, wire string, ws *MockWorkflowService, cs *MockConfigService, action string, input map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	server := NewServer(ws, cs)
	server.SetWorkflowService(ws)
	server.securityContextBuilder = &wireContextBuilder{sc: gateContext(t, wire)}
	raw, err := json.Marshal(map[string]any{"action": map[string]any{"name": action}, "input": input})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/rpc", bytes.NewReader(raw))
	req.Header.Set(serviceTokenHeader, testServiceToken)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	server.router.ServeHTTP(rec, req)
	return rec
}

// decrypt: true is honoured only for callers who may edit configs at the
// requested scope; read-only roles are refused before the service is called.
func TestConfigDecryptRequiresWriteAccess(t *testing.T) {
	var (
		tenantAdmin    = decWire(`"Roles":["tenant_admin"]`)
		tenantReader   = decWire(`"Roles":["tenant_admin_readonly"]`)
		accountAdmin   = decWire(`"Roles":["account_admin"],"ScopedEntityIds":{"account_admin":["` + gateAcctA + `"]}`)
		accountReader  = decWire(`"Roles":["account_admin_readonly"],"ScopedEntityIds":{"account_admin_readonly":["` + gateAcctA + `"]}`)
		configReadOnly = decWire(`"Roles":[],"CustomPermissions":{"config:Read":true}`)
	)
	cases := []struct {
		name, wire, account string
		allowed             bool
	}{
		{"tenant admin, tenant scope", tenantAdmin, "", true},
		{"tenant reader, tenant scope", tenantReader, "", false},
		{"config:Read grant, tenant scope", configReadOnly, "", false},
		{"account admin, account scope", accountAdmin, gateAcctA, true},
		{"account reader, account scope", accountReader, gateAcctA, false},
		{"tenant reader, account scope", tenantReader, gateAcctA, false},
	}
	for _, tc := range cases {
		for _, action := range []string{"config_get", "config_list"} {
			t.Run(action+"/"+tc.name, func(t *testing.T) {
				cs := new(MockConfigService)
				cs.On("GetConfig", mock.Anything, mock.Anything, mock.Anything, "k", true).
					Return(&model.Config{Key: "k", Type: model.ConfigTypeSecret, Value: "plain", AccountID: strPtrOrNil(tc.account)}, nil).Maybe()
				cs.On("ListConfigsDecrypted", mock.Anything, mock.Anything, mock.Anything, mock.Anything).
					Return([]model.Config{{Key: "k", Type: model.ConfigTypeSecret, Value: "plain", AccountID: strPtrOrNil(tc.account)}}, nil).Maybe()
				input := map[string]any{"key": "k", "decrypt": true}
				if tc.account != "" {
					input["account_id"] = tc.account
				}
				rec := serveRPC(t, tc.wire, new(MockWorkflowService), cs, action, input)
				if tc.allowed {
					assert.Equal(t, http.StatusOK, rec.Code)
					assert.Contains(t, rec.Body.String(), "plain")
					return
				}
				assert.Equal(t, http.StatusUnauthorized, rec.Code)
				assert.NotContains(t, rec.Body.String(), "plain")
				assert.Empty(t, cs.Calls, "refused before the service is called")
			})
		}
	}
}

// A read-only caller without decrypt still gets the masked listing.
func TestConfigListWithoutDecryptStillServesReaders(t *testing.T) {
	cs := new(MockConfigService)
	cs.On("ListConfigs", mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Return([]model.Config{{Key: "k", Type: model.ConfigTypeSecret, Value: "*****"}}, nil)
	rec := serveRPC(t, decWire(`"Roles":["tenant_admin_readonly"]`), new(MockWorkflowService), cs, "config_list", map[string]any{})
	assert.Equal(t, http.StatusOK, rec.Code)
	cs.AssertNotCalled(t, "ListConfigsDecrypted", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
}

// An account writer who only reads the tenant gets tenant-scoped secrets
// (merged into the account lookup) masked, while account secrets decrypt.
func TestConfigDecryptMasksTenantSecretsForAccountWriter(t *testing.T) {
	acct := gateAcctA
	wire := decWire(`"Roles":["account_admin"],"ScopedEntityIds":{"account_admin":["` + gateAcctA + `"]},"CustomPermissions":{"config:Read":true}`)
	cs := new(MockConfigService)
	cs.On("ListConfigsDecrypted", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return([]model.Config{
		{Key: "tenant-secret", Type: model.ConfigTypeSecret, Value: "tenant-plain"},
		{Key: "acct-secret", Type: model.ConfigTypeSecret, Value: "acct-plain", AccountID: &acct},
	}, nil)
	rec := serveRPC(t, wire, new(MockWorkflowService), cs, "config_list", map[string]any{"account_id": gateAcctA, "decrypt": true})
	require.Equal(t, http.StatusOK, rec.Code)
	assert.NotContains(t, rec.Body.String(), "tenant-plain")
	assert.Contains(t, rec.Body.String(), "acct-plain")
}

func strPtrOrNil(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// workflow_execute with an event_id outside the caller's tenant, or in another
// account than the run's, is refused before the workflow runs, so the run is
// neither tagged with that event nor handed it, and no event_resolution row is
// written.
func TestTriggerWorkflowRefusesEventOutsideTheRunsAccount(t *testing.T) {
	orig := eventInRunAccount
	t.Cleanup(func() { eventInRunAccount = orig })
	wire := decWire(`"Roles":["tenant_admin"]`)
	input := map[string]any{"account_id": gateAcctA, "id": "wf-1", "event_id": decEvent}

	t.Run("not in the tenant or the run's account is 404", func(t *testing.T) {
		var gotTenant, gotAccount string
		eventInRunAccount = func(tenantID, accountID, _ string) (bool, error) {
			gotTenant, gotAccount = tenantID, accountID
			return false, nil
		}
		ws := new(MockWorkflowService)
		rec := serveRPC(t, wire, ws, new(MockConfigService), "workflow_execute", input)
		assert.Equal(t, http.StatusNotFound, rec.Code)
		assert.Equal(t, decTenant, gotTenant)
		assert.Equal(t, gateAcctA, gotAccount)
		ws.AssertNotCalled(t, "ExecuteWorkflow", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything)
	})

	t.Run("lookup error is refused", func(t *testing.T) {
		eventInRunAccount = func(string, string, string) (bool, error) { return false, errors.New("db down") }
		ws := new(MockWorkflowService)
		rec := serveRPC(t, wire, ws, new(MockConfigService), "workflow_execute", input)
		assert.Equal(t, http.StatusBadRequest, rec.Code)
		ws.AssertNotCalled(t, "ExecuteWorkflow", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything)
	})

	t.Run("without event_id no lookup", func(t *testing.T) {
		eventInRunAccount = func(string, string, string) (bool, error) { t.Fatal("unexpected event lookup"); return false, nil }
		ws := new(MockWorkflowService)
		ws.On("ExecuteWorkflow", mock.Anything, gateAcctA, "wf-1", model.WorkflowTrigger("manual"), mock.Anything).Return("run-1", nil)
		rec := serveRPC(t, wire, ws, new(MockConfigService), "workflow_execute", map[string]any{"account_id": gateAcctA, "id": "wf-1"})
		assert.Equal(t, http.StatusOK, rec.Code)
	})
}

func TestEventExistsInAccount(t *testing.T) {
	db, m, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = db.Close() }()

	m.ExpectQuery(`SELECT EXISTS \(SELECT 1 FROM events WHERE id = \$1::uuid AND tenant = \$2::uuid\s+AND \(cloud_account_id = \$3::uuid OR cloud_account_id IS NULL\)\)`).
		WithArgs(decEvent, decTenant, gateAcctA).
		WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(true))
	ok, err := eventExistsInAccount(db, decTenant, gateAcctA, decEvent)
	require.NoError(t, err)
	assert.True(t, ok)

	m.ExpectQuery(`SELECT EXISTS`).WithArgs(decEvent, decTenant, gateAcctA).
		WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(false))
	ok, err = eventExistsInAccount(db, decTenant, gateAcctA, decEvent)
	require.NoError(t, err)
	assert.False(t, ok)

	// A malformed id never reaches the database.
	ok, err = eventExistsInAccount(db, decTenant, gateAcctA, "not-a-uuid' OR 1=1")
	require.NoError(t, err)
	assert.False(t, ok)
	ok, err = eventExistsInAccount(db, decTenant, "not-a-uuid", decEvent)
	require.NoError(t, err)
	assert.False(t, ok)
	assert.NoError(t, m.ExpectationsWereMet())
}
