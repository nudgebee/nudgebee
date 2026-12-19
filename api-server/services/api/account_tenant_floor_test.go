package api

import (
	"encoding/json"
	"io"
	"os"

	"nudgebee/services/common"

	"github.com/DATA-DOG/go-sqlmock"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	floorTenant         = "d0bee719-4b27-4335-b39f-7e51e1deff6d"
	floorOwnAccount     = "87365cf1-bdf5-51d2-a3c6-87a37fb841ef"
	floorForeignAccount = "0a921890-c3c9-50ed-83ef-eb911d263724"
)

// The floor refuses a request naming another tenant's account before any
// handler runs, wherever in the body the id sits, and lets everything else
// through with the body intact.
func TestAccountTenantFloor(t *testing.T) {
	gin.SetMode(gin.TestMode)
	prevLookup := isTenantAccount
	t.Cleanup(func() { isTenantAccount = prevLookup })
	isTenantAccount = func(tenantId, accountId string) (bool, error) {
		return tenantId == floorTenant && (accountId == floorOwnAccount || accountId == floorTenant), nil
	}

	r := gin.New()
	r.Use(AccountTenantFloor())
	r.POST("/rpc/x", func(c *gin.Context) {
		body, _ := io.ReadAll(c.Request.Body)
		c.String(http.StatusOK, string(body))
	})
	call := func(body string, header map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/rpc/x", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		for k, v := range header {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}
	tenant := map[string]string{"x-tenant-id": floorTenant}

	// The decision table shared with the llm-server, runbook-server and
	// ticket-server copies of the floor (#41770).
	raw, err := os.ReadFile("../../../testdata/account_tenant_floor_vectors.json")
	require.NoError(t, err)
	var vectors struct {
		Tenant         string `json:"tenant"`
		OwnAccount     string `json:"own_account"`
		ForeignAccount string `json:"foreign_account"`
		Cases          []struct {
			Name         string `json:"name"`
			Body         string `json:"body"`
			TenantHeader bool   `json:"tenant_header"`
			Want         int    `json:"want"`
		} `json:"cases"`
	}
	require.NoError(t, json.Unmarshal(raw, &vectors))
	require.Equal(t, []string{floorTenant, floorOwnAccount, floorForeignAccount},
		[]string{vectors.Tenant, vectors.OwnAccount, vectors.ForeignAccount}, "the stub above owns these ids")
	fill := strings.NewReplacer("{{TENANT}}", floorTenant, "{{OWN}}", floorOwnAccount, "{{FOREIGN}}", floorForeignAccount)
	for _, tc := range vectors.Cases {
		t.Run(tc.Name, func(t *testing.T) {
			body, header := fill.Replace(tc.Body), map[string]string(nil)
			if tc.TenantHeader {
				header = tenant
			}
			rec := call(body, header)
			require.Equal(t, tc.Want, rec.Code, rec.Body.String())
			if tc.Want == 200 {
				assert.Equal(t, body, rec.Body.String(), "the handler reads the body unchanged")
			} else {
				assert.Contains(t, rec.Body.String(), "access denied for account")
			}
		})
	}

	t.Run("exempt action bypasses the floor", func(t *testing.T) {
		body := `{"action":{"name":"accounts_check_tenant_access"},"input":{"account_id":"` + floorForeignAccount + `"}}`
		rec := call(body, tenant)
		require.Equal(t, 200, rec.Code, rec.Body.String())
		assert.Equal(t, body, rec.Body.String())
	})

	t.Run("a malformed tenant id is refused, not a database error", func(t *testing.T) {
		isTenantAccount = prevLookup
		t.Cleanup(func() {
			isTenantAccount = func(tenantId, accountId string) (bool, error) {
				return tenantId == floorTenant && accountId == floorOwnAccount, nil
			}
		})
		assert.Equal(t, 403, call(`{"input":{"account_id":"`+floorOwnAccount+`"}}`, map[string]string{"x-tenant-id": "not-a-tenant"}).Code)
	})
	t.Run("a body over the limit reaches the handler whole", func(t *testing.T) {
		big := `{"input":{"blob":"` + strings.Repeat("a", maxFloorBodyBytes+10) + `"}}`
		rec := call(big, tenant)
		require.Equal(t, 200, rec.Code)
		assert.Equal(t, len(big), rec.Body.Len())
	})
}

// A miss in the tenant's cached list is settled by the account's own row: an
// account onboarded a moment ago is accepted, another tenant's is not.
func TestIsTenantAccountConfirmsAMissByPrimaryKey(t *testing.T) {
	mock := mockMetastore(t)
	common.CacheCreateNamespace(tenantAccountIdsNS)
	_ = common.CacheDelete(tenantAccountIdsNS, floorTenant)

	mock.ExpectQuery(`SELECT id::text FROM cloud_accounts WHERE tenant = \$1::uuid`).WithArgs(floorTenant).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(floorOwnAccount))
	ok, err := isTenantAccount(floorTenant, floorOwnAccount)
	require.NoError(t, err)
	assert.True(t, ok, "listed")

	const fresh = "aaaaaaaa-0000-0000-0000-000000000001"
	mock.ExpectQuery(`SELECT tenant::text FROM cloud_accounts WHERE id = \$1::uuid`).WithArgs(fresh).
		WillReturnRows(sqlmock.NewRows([]string{"tenant"}).AddRow(floorTenant))
	ok, err = isTenantAccount(floorTenant, fresh)
	require.NoError(t, err)
	assert.True(t, ok, "onboarded since the list was cached")

	mock.ExpectQuery(`SELECT id::text FROM cloud_accounts WHERE tenant = \$1::uuid`).WithArgs(floorTenant).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(floorOwnAccount).AddRow(fresh))
	mock.ExpectQuery(`SELECT tenant::text FROM cloud_accounts WHERE id = \$1::uuid`).WithArgs(floorForeignAccount).
		WillReturnRows(sqlmock.NewRows([]string{"tenant"}).AddRow("99999999-0000-0000-0000-000000000001"))
	// The list is reloaded after a fresh account was accepted, and answers the first time.
	ok, err = isTenantAccount(floorTenant, floorForeignAccount)
	require.NoError(t, err)
	assert.False(t, ok, "another tenant's, from the list")
	// Cached now: the miss is settled by the account's row.
	ok, err = isTenantAccount(floorTenant, floorForeignAccount)
	require.NoError(t, err)
	assert.False(t, ok, "another tenant's, from its row")
	require.NoError(t, mock.ExpectationsWereMet())
}

// An id that belongs to an integration (PagerDuty, Slack, Jira, ...) rather
// than a cloud account passes the floor the same way a cloud account does,
// both from the cached list and from a fresh row.
func TestIsTenantAccountAcceptsAnIntegrationId(t *testing.T) {
	mock := mockMetastore(t)
	common.CacheCreateNamespace(tenantAccountIdsNS)
	_ = common.CacheDelete(tenantAccountIdsNS, floorTenant)

	// Each lookup is a single UNION query; sqlmock sees the one statement and
	// hands back the row the database would have produced after combining
	// both halves, regardless of which subquery sourced it.
	const integrationId = "bbbbbbbb-0000-0000-0000-000000000001"
	mock.ExpectQuery(`SELECT id::text FROM cloud_accounts WHERE tenant = \$1::uuid`).WithArgs(floorTenant).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(integrationId))
	ok, err := isTenantAccount(floorTenant, integrationId)
	require.NoError(t, err)
	assert.True(t, ok, "listed via the integrations union")

	const freshIntegration = "cccccccc-0000-0000-0000-000000000001"
	mock.ExpectQuery(`SELECT tenant::text FROM cloud_accounts WHERE id = \$1::uuid`).WithArgs(freshIntegration).
		WillReturnRows(sqlmock.NewRows([]string{"tenant"}).AddRow(floorTenant))
	ok, err = isTenantAccount(floorTenant, freshIntegration)
	require.NoError(t, err)
	assert.True(t, ok, "integration onboarded since the list was cached")
	require.NoError(t, mock.ExpectationsWereMet())
}

// The tenant id itself is accepted as an account id because Knowledge Graph
// canvas and entity pickers use the tenant id to represent nodes/assets that
// are "Not in a connected account" (#43877).
func TestIsTenantAccountAcceptsTenantIdAsAccountId(t *testing.T) {
	ok, err := isTenantAccount(floorTenant, floorTenant)
	require.NoError(t, err)
	assert.True(t, ok, "tenant id itself is accepted as account id")
}
