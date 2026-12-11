package scan_orchestrator

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"nudgebee/services/config"
	"nudgebee/services/relay"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCertExpiryWarningDays(t *testing.T) {
	const accountID = "acc-1"
	tests := []struct {
		name  string
		setup func(q *sqlmock.ExpectedQuery)
		want  int
	}{
		{"configured value", func(q *sqlmock.ExpectedQuery) {
			q.WillReturnRows(sqlmock.NewRows([]string{"value"}).AddRow("180"))
		}, 180},
		{"no setting saved", func(q *sqlmock.ExpectedQuery) {
			q.WillReturnError(sql.ErrNoRows)
		}, DefaultCertExpiryWarningDays},
		{"null value", func(q *sqlmock.ExpectedQuery) {
			q.WillReturnRows(sqlmock.NewRows([]string{"value"}).AddRow(nil))
		}, DefaultCertExpiryWarningDays},
		{"empty value", func(q *sqlmock.ExpectedQuery) {
			q.WillReturnRows(sqlmock.NewRows([]string{"value"}).AddRow("  "))
		}, DefaultCertExpiryWarningDays},
		{"invalid value", func(q *sqlmock.ExpectedQuery) {
			q.WillReturnRows(sqlmock.NewRows([]string{"value"}).AddRow("12.5"))
		}, DefaultCertExpiryWarningDays},
		{"query error", func(q *sqlmock.ExpectedQuery) {
			q.WillReturnError(fmt.Errorf("connection reset"))
		}, DefaultCertExpiryWarningDays},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock := mockMetastore(t)
			tt.setup(mock.ExpectQuery(`SELECT value FROM cloud_account_attrs WHERE cloud_account_id = \$1 AND name = \$2`).
				WithArgs(accountID, certExpiryWarningDaysAttr))

			assert.Equal(t, tt.want, certExpiryWarningDays(persistTestCtx(), accountID))
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

// stubAgent answers every relay request with body. relay.Execute first looks up
// whether accountID's agent is connected; the metastore answers that it is.
func stubAgent(t *testing.T, accountID, body string) {
	t.Helper()
	mock := mockMetastore(t)
	mock.ExpectQuery(`FROM agent`).WillReturnRows(sqlmock.NewRows([]string{"status"}).AddRow("CONNECTED"))
	relay.ForgetAgentStatus(accountID)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	endpoint := config.Config.RelayServerEndpoint
	config.Config.RelayServerEndpoint = server.URL
	t.Cleanup(func() {
		server.Close()
		config.Config.RelayServerEndpoint = endpoint
		relay.ForgetAgentStatus(accountID)
	})
}

// certReply is the agent's get_resource reply carrying items, a JSON array.
func certReply(items string) string {
	block, _ := json.Marshal([]map[string]any{{"type": "json", "data": items}})
	reply, _ := json.Marshal(map[string]any{
		"status_code": 200,
		"data": map[string]any{
			"findings": []any{map[string]any{"evidence": []any{map[string]any{"data": string(block)}}}},
		},
	})
	return string(reply)
}

// A cluster without cert-manager has no certificates to check: the API server
// does not serve the type, and the scan reads that as an empty list, not a failure.
func TestFetchCertManagerCertificatesWithoutCertManager(t *testing.T) {
	for name, body := range map[string]string{
		"handler error":    `{"status_code":500,"data":{"error":"list certificates: the server could not find the requested resource"}}`,
		"reported failure": `{"status_code":200,"data":{"success":false,"error":"list certificates: the server could not find the requested resource"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			stubAgent(t, "cert-none-account", body)
			certs, err := fetchCertManagerCertificates("cert-none-account")
			require.NoError(t, err)
			assert.Empty(t, certs)
		})
	}
}

func TestFetchCertManagerCertificatesReturnsOtherFailures(t *testing.T) {
	stubAgent(t, "cert-forbidden-account", `{"status_code":500,"data":{"error":"list certificates: certificates.cert-manager.io is forbidden"}}`)
	_, err := fetchCertManagerCertificates("cert-forbidden-account")
	require.Error(t, err)
}

func TestFetchCertManagerCertificatesReturnsTheItems(t *testing.T) {
	for name, tc := range map[string]struct {
		items string
		want  int
	}{
		"no certificates": {"[]", 0},
		"one certificate": {`[{"metadata":{"name":"web-tls","namespace":"default"}}]`, 1},
	} {
		t.Run(name, func(t *testing.T) {
			stubAgent(t, "cert-list-account", certReply(tc.items))
			certs, err := fetchCertManagerCertificates("cert-list-account")
			require.NoError(t, err)
			assert.Len(t, certs, tc.want)
		})
	}
}
