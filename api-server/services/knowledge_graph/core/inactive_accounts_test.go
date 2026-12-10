package core

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"

	"nudgebee/services/internal/database"
	"nudgebee/services/security"
)

// A build that finds no active account used to return before the save, and the
// sweep of disabled accounts only ran after a save. So a tenant whose accounts
// were all disabled — or whose filter covers only disabled ones — kept their last
// graph forever (#42854: 16,535 such nodes on test). The early return must retire
// them too, edges included.
func TestBuildGraphs_NoActiveAccountsRetiresDisabledAccounts(t *testing.T) {
	const tenantID = "3f0b6a8e-1d2c-4b5a-9e8f-7a6b5c4d3e2f"

	for name, tc := range map[string]struct {
		saveToDB      bool
		disabled      []string
		wantRetire    bool
		wantAccountID string // pq.Array of disabled, as the driver sees it
	}{
		"disabled accounts are retired":             {saveToDB: true, disabled: []string{"acct-a", "acct-b"}, wantRetire: true, wantAccountID: `{"acct-a","acct-b"}`},
		"nothing disabled writes nothing":           {saveToDB: true},
		"a build that saves nothing writes nothing": {saveToDB: false, disabled: []string{"acct-a"}},
	} {
		t.Run(name, func(t *testing.T) {
			rawDB, mock, err := sqlmock.New()
			if err != nil {
				t.Fatalf("sqlmock: %v", err)
			}
			t.Cleanup(func() { _ = rawDB.Close() })
			dbm := &database.DatabaseManager{Db: sqlx.NewDb(rawDB, "postgresql")}

			// getActiveAccountsForTenant — none.
			mock.ExpectQuery(`FROM cloud_accounts`).WillReturnRows(sqlmock.NewRows([]string{"id"}))
			if tc.saveToDB {
				rows := sqlmock.NewRows([]string{"id"})
				for _, id := range tc.disabled {
					rows.AddRow(id)
				}
				mock.ExpectQuery(`FROM cloud_accounts\s+WHERE tenant = \$1 AND status != 'active'`).
					WithArgs(tenantID).WillReturnRows(rows)
			}
			if tc.wantRetire {
				mock.ExpectExec(`UPDATE knowledge_graph_node`).
					WithArgs(tenantID, tc.wantAccountID).WillReturnResult(sqlmock.NewResult(0, 7))
				mock.ExpectExec(`UPDATE knowledge_graph_edge`).
					WithArgs(tenantID, tc.wantAccountID).WillReturnResult(sqlmock.NewResult(0, 3))
			}

			var logs bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&logs, nil))
			reqCtx := security.NewRequestContextForTenantAdmin(tenantID, logger, nil, nil)
			service := NewService(reqCtx, logger, dbm)

			resp, err := service.BuildGraphs(reqCtx, &BuildRequest{TenantID: tenantID, SaveToDB: tc.saveToDB})
			if err != nil {
				t.Fatalf("BuildGraphs error = %v", err)
			}
			if resp.Success || resp.Error != "no active accounts found for tenant" {
				t.Fatalf("response = %+v, want the no-active-accounts result", resp)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("sweep did not run as expected: %v", err)
			}
			// sqlmock rejects a statement nobody expected, and the sweep only logs
			// its failures — so the log is where an extra write would show up.
			out := logs.String()
			if strings.Contains(out, "failed to retire inactive accounts") {
				t.Fatalf("sweep issued a statement it should not have:\n%s", out)
			}
			if tc.wantRetire && !strings.Contains(out, "inactive_account_node_count=7 inactive_account_edge_count=3") {
				t.Errorf("retired counts not logged:\n%s", out)
			}
			// The filter options fed by the retired nodes are recomputed only when
			// something was retired.
			if got := strings.Contains(out, "computing filter options"); got != tc.wantRetire {
				t.Errorf("filter options refreshed = %v, want %v", got, tc.wantRetire)
			}
		})
	}
}
