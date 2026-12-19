package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/gin-gonic/gin"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// floorVectors is testdata/account_tenant_floor_vectors.json, the decision
// table every copy of the floor runs (see AccountTenantFloor).
type floorVectors struct {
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

func loadFloorVectors(t *testing.T) floorVectors {
	t.Helper()
	raw, err := os.ReadFile("../../testdata/account_tenant_floor_vectors.json")
	require.NoError(t, err)
	var v floorVectors
	require.NoError(t, json.Unmarshal(raw, &v))
	require.NotEmpty(t, v.Cases)
	return v
}

// stubTenantOwnedIds makes the tenant own exactly ownAccount.
func stubTenantOwnedIds(t *testing.T, tenant, ownAccount string) {
	t.Helper()
	prev := tenantOwnedIds
	t.Cleanup(func() { tenantOwnedIds = prev })
	tenantOwnedIds = func(tenantId string, ids []string) (map[string]bool, error) {
		owned := map[string]bool{}
		for _, id := range ids {
			if tenantId == tenant && id == ownAccount {
				owned[id] = true
			}
		}
		return owned, nil
	}
}

func floorRouter(public bool) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	if public {
		// The floor decides by path, as serviceTokenMiddleware does. The route
		// is already matched here, so only the floor sees the webhook path.
		r.Use(func(c *gin.Context) { c.Request.URL.Path = "/webhook/by-integration/x"; c.Next() })
	}
	r.Use(AccountTenantFloor())
	echo := func(c *gin.Context) {
		body, _ := io.ReadAll(c.Request.Body)
		c.String(http.StatusOK, string(body))
	}
	r.POST("/x", echo)
	r.PUT("/x", echo)
	return r
}

func floorCall(r *gin.Engine, method, body, tenant string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "/x", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if tenant != "" {
		req.Header.Set("x-tenant-id", tenant)
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

func TestAccountTenantFloorSharedVectors(t *testing.T) {
	v := loadFloorVectors(t)
	stubTenantOwnedIds(t, v.Tenant, v.OwnAccount)
	r := floorRouter(false)
	fill := strings.NewReplacer("{{TENANT}}", v.Tenant, "{{OWN}}", v.OwnAccount, "{{FOREIGN}}", v.ForeignAccount)
	for _, tc := range v.Cases {
		t.Run(tc.Name, func(t *testing.T) {
			body, tenant := fill.Replace(tc.Body), ""
			if tc.TenantHeader {
				tenant = v.Tenant
			}
			rec := floorCall(r, http.MethodPost, body, tenant)
			require.Equal(t, tc.Want, rec.Code, rec.Body.String())
			if tc.Want == http.StatusOK {
				assert.Equal(t, body, rec.Body.String(), "the handler reads the body unchanged")
			} else {
				assert.Contains(t, rec.Body.String(), accountFloorRefusal)
			}
		})
	}
}

func TestAccountTenantFloorRoutesAndModes(t *testing.T) {
	v := loadFloorVectors(t)
	stubTenantOwnedIds(t, v.Tenant, v.OwnAccount)
	foreign := `{"input":{"account_id":"` + v.ForeignAccount + `"}}`

	t.Run("PUT bodies are checked too", func(t *testing.T) {
		assert.Equal(t, http.StatusForbidden, floorCall(floorRouter(false), http.MethodPut, foreign, v.Tenant).Code)
	})
	t.Run("public routes carry their own credential and are skipped", func(t *testing.T) {
		assert.Equal(t, http.StatusOK, floorCall(floorRouter(true), http.MethodPost, foreign, v.Tenant).Code)
	})
	t.Run("log mode forwards what it would refuse", func(t *testing.T) {
		t.Setenv(accountFloorModeEnv, "log")
		assert.Equal(t, http.StatusOK, floorCall(floorRouter(false), http.MethodPost, foreign, v.Tenant).Code)
	})
	t.Run("off disables it", func(t *testing.T) {
		t.Setenv(accountFloorModeEnv, "off")
		assert.Equal(t, http.StatusOK, floorCall(floorRouter(false), http.MethodPost, foreign, v.Tenant).Code)
	})
	t.Run("a lookup failure is refused as unavailable, not admitted", func(t *testing.T) {
		tenantOwnedIds = func(string, []string) (map[string]bool, error) { return nil, errors.New("db down") }
		rec := floorCall(floorRouter(false), http.MethodPost, foreign, v.Tenant)
		assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
		assert.Contains(t, rec.Body.String(), accountFloorFailNote)
	})
	t.Run("a malformed tenant id owns nothing", func(t *testing.T) {
		own := `{"input":{"account_id":"` + v.OwnAccount + `"}}`
		assert.Equal(t, http.StatusForbidden, floorCall(floorRouter(false), http.MethodPost, own, "not-a-tenant").Code)
	})
}

// The lookup asks for every named id in one query over cloud accounts and
// integrations of the tenant; the tenant id itself is never asked for.
func TestTenantOwnedIdsQuery(t *testing.T) {
	v := loadFloorVectors(t)
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	prev := floorDB
	t.Cleanup(func() { floorDB = prev })
	floorDB = func() (*sqlx.DB, error) { return sqlx.NewDb(db, "postgres"), nil }

	mock.ExpectQuery(`FROM cloud_accounts WHERE tenant = \$1::uuid AND id = ANY\(\$2::uuid\[\]\)\s+UNION\s+SELECT id::text FROM integrations WHERE tenant_id = \$1::uuid AND id = ANY\(\$2::uuid\[\]\)`).
		WithArgs(v.Tenant, sqlmock.AnyArg()).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(v.OwnAccount))

	foreign, err := foreignAccountId(v.Tenant, map[string]bool{v.OwnAccount: true, v.ForeignAccount: true, v.Tenant: true})
	require.NoError(t, err)
	assert.Equal(t, v.ForeignAccount, foreign)

	foreign, err = foreignAccountId(v.Tenant, map[string]bool{v.Tenant: true})
	require.NoError(t, err)
	assert.Empty(t, foreign, "the tenant id alone needs no query")
	require.NoError(t, mock.ExpectationsWereMet())
}
