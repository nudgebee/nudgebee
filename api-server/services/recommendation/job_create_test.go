package recommendation

import (
	"context"
	"testing"
	"time"

	"nudgebee/services/scan_orchestrator"
	"nudgebee/services/security"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func expectK8sAccount(mock sqlmock.Sqlmock) {
	mock.ExpectQuery("FROM cloud_accounts WHERE id = \\$1").
		WithArgs("account-1").
		WillReturnRows(sqlmock.NewRows([]string{"id", "tenant", "status", "account_type"}).
			AddRow("account-1", "tenant-1", "active", "kubernetes"))
}

func stubDirectAPIScan(t *testing.T, fn func(*security.RequestContext, scan_orchestrator.ScanAccount, string, map[string]any) error) {
	t.Helper()
	previous := runDirectAPIScan
	runDirectAPIScan = fn
	t.Cleanup(func() { runDirectAPIScan = previous })
}

// Direct-API scanners must run server-side, not enqueue an agent_task row that
// nothing consumes. sqlmock fails on any query not expected below.
func TestCreateRecommendationJob_DirectAPIScannersRunServerSide(t *testing.T) {
	for _, job := range []string{"certificate_scanner", "k8s_version_upgrade", "unused_pv"} {
		t.Run(job, func(t *testing.T) {
			mock := mockMetastore(t)
			expectK8sAccount(mock)

			type call struct {
				account     scan_orchestrator.ScanAccount
				name        string
				ctxErr      error
				hasDeadline bool
			}
			ran := make(chan call, 1)
			stubDirectAPIScan(t, func(taskCtx *security.RequestContext, account scan_orchestrator.ScanAccount, name string, _ map[string]any) error {
				_, hasDeadline := taskCtx.GetContext().Deadline()
				ran <- call{account, name, taskCtx.GetContext().Err(), hasDeadline}
				return nil
			})

			// The scan outlives the request, so a finished request must not cancel it.
			requestCtx, cancel := context.WithCancel(context.Background())
			cancel()
			resp, err := CreateRecommendationJob(
				security.NewRequestContext(requestCtx, security.NewSecurityContextForSuperAdmin(), nil, nil, nil),
				RecommendationJobCreateRequest{AccountId: "account-1", JobName: job})

			require.NoError(t, err)
			require.Empty(t, resp.Data)
			select {
			case c := <-ran:
				require.Equal(t, job, c.name)
				require.Equal(t, scan_orchestrator.ScanAccount{AccountID: "account-1", TenantID: "tenant-1"}, c.account)
				require.NoError(t, c.ctxErr)
				require.True(t, c.hasDeadline)
			case <-time.After(5 * time.Second):
				t.Fatal("scan was not started")
			}
			require.NoError(t, mock.ExpectationsWereMet())
			require.Eventually(t, func() bool {
				if !tryStartAccountJob(job+":account-1", job) {
					return false
				}
				finishAccountJob(job + ":account-1")
				return true
			}, 5*time.Second, 10*time.Millisecond, "in-flight guard not released")
		})
	}
}

// A click while the same scan is running for the account starts nothing.
func TestCreateRecommendationJob_DirectAPIScanAlreadyRunning(t *testing.T) {
	mock := mockMetastore(t)
	expectK8sAccount(mock)

	key := "certificate_scanner:account-1"
	require.True(t, tryStartAccountJob(key, "certificate_scanner"))
	t.Cleanup(func() { finishAccountJob(key) })
	stubDirectAPIScan(t, func(*security.RequestContext, scan_orchestrator.ScanAccount, string, map[string]any) error {
		t.Error("scan started while one was already running")
		return nil
	})

	_, err := CreateRecommendationJob(security.NewRequestContextForSuperAdmin(nil, nil, nil),
		RecommendationJobCreateRequest{AccountId: "account-1", JobName: "certificate_scanner"})

	require.NoError(t, err)
	require.NoError(t, mock.ExpectationsWereMet())
}
