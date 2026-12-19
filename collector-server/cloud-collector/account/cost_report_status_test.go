package account

import (
	"errors"
	"testing"
	"time"

	"nudgebee/collector/cloud/security"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAsInt(t *testing.T) {
	for _, v := range []any{int64(7), int32(7), 7, float64(7)} {
		if got, ok := asInt(v); !ok || got != 7 {
			t.Fatalf("asInt(%T) = %d, %v", v, got, ok)
		}
	}
	if _, ok := asInt("7"); ok {
		t.Fatal("asInt(string) must fail")
	}
}

func TestCostReportStatusLifecycle(t *testing.T) {
	dbms := deriveTestDatabase(t)
	ctx := security.NewRequestContextForSuperAdmin()

	tenant := uuid.NewString()
	active, inactive := uuid.NewString(), uuid.NewString()
	_, err := dbms.Exec(`INSERT INTO cloud_accounts (id, tenant, status, cloud_provider) VALUES ($1, $3, 'active', 'aws'), ($2, $3, 'inactive', 'aws')`, active, inactive, tenant)
	require.NoError(t, err)

	failedFor := func(account string) []costReportMonth {
		t.Helper()
		months, err := failedCostReportMonths(dbms)
		require.NoError(t, err)
		var mine []costReportMonth
		for _, m := range months {
			if m.AccountId == account {
				mine = append(mine, m)
			}
		}
		return mine
	}
	attempts := func(account string, month time.Month) (string, int) {
		t.Helper()
		rows := []map[string]any{}
		require.NoError(t, dbms.QueryAndScan(&rows, `SELECT status, attempts FROM cloud_account_cost_report_status WHERE account_id = $1 AND year = 2025 AND month = $2`, account, int(month)))
		require.Len(t, rows, 1)
		n, _ := asInt(rows[0]["attempts"])
		return rows[0]["status"].(string), n
	}

	// A failed month is listed for re-send, with its attempts counted.
	recordCostReportStatus(ctx, active, tenant, time.June, 2025, errors.New("s3: access denied"))
	recordCostReportStatus(ctx, active, tenant, time.June, 2025, errors.New("s3: access denied"))
	status, n := attempts(active, time.June)
	assert.Equal(t, "failed", status)
	assert.Equal(t, 2, n)
	assert.Equal(t, []costReportMonth{{AccountId: active, TenantId: tenant, Month: time.June, Year: 2025}}, failedFor(active))

	// A success clears it.
	recordCostReportStatus(ctx, active, tenant, time.June, 2025, nil)
	status, n = attempts(active, time.June)
	assert.Equal(t, "ok", status)
	assert.Equal(t, 0, n)
	assert.Empty(t, failedFor(active))

	// Out of attempts: stays failed, no longer re-sent.
	for i := 0; i < costReportMaxAttempts; i++ {
		recordCostReportStatus(ctx, active, tenant, time.July, 2025, errors.New("still broken"))
	}
	status, n = attempts(active, time.July)
	assert.Equal(t, "failed", status)
	assert.Equal(t, costReportMaxAttempts, n)
	assert.Empty(t, failedFor(active))

	// An inactive account's failures are not re-sent.
	recordCostReportStatus(ctx, inactive, tenant, time.June, 2025, errors.New("boom"))
	assert.Empty(t, failedFor(inactive))
}
