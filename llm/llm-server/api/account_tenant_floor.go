package api

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"sort"
	"strings"

	"nudgebee/llm/common"
	"nudgebee/llm/security"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"
)

// AccountTenantFloor refuses, before any handler runs, a request whose body
// names a cloud account or integration of another tenant: an id under
// account_id, cloud_account_id, account_ids or cloud_account_ids, anywhere in
// the body but session_variables, must belong to the request's tenant.
//
// It is llm-server's copy of api-server's floor
// (api-server/services/api/account_tenant_floor.go), for the requests that
// never reach api-server: the gateway's llm-server actions and the calls other
// services make here as a user (#41770). There is no shared Go module, so the
// copies agree through testdata/account_tenant_floor_vectors.json, which every
// copy's tests run.
//
// It checks tenancy only, not the caller's role on the account: that varies per
// action and stays with the handler. It skips requests with no tenant
// (server-internal callers) and super admins. Unlike api-server it does not skip
// isPublic routes: here those are the workspace endpoints, which authenticate
// themselves, carry no provider payloads, and include gateway actions that name
// an account (ai_get_workspace_file and others). A value that is not a uuid
// is not an account id and is left alone. ACCOUNT_TENANT_FLOOR=log only logs
// what it would refuse; =off disables it.
const (
	maxFloorBodyBytes    = 32 << 20
	accountFloorRefusal  = "access denied for account"
	accountFloorFailNote = "unable to verify account"
	accountFloorModeEnv  = "ACCOUNT_TENANT_FLOOR"
)

// accountIdKeys are matched with '_' removed and under Unicode case folding
// (strings.EqualFold), the folding encoding/json and mapstructure use to bind a
// key to a field: ACCOUNT_ID, accountId and account_idſ (ſ folds to s) all
// reach an account_id field, so all must be checked.
var accountIdKeys = []string{"accountid", "cloudaccountid", "accountids", "cloudaccountids"}

func isAccountIdKey(key string) bool {
	k := strings.ReplaceAll(key, "_", "")
	return slices.ContainsFunc(accountIdKeys, func(want string) bool { return strings.EqualFold(k, want) })
}

var floorMethods = map[string]bool{http.MethodPost: true, http.MethodPut: true, http.MethodPatch: true}

func AccountTenantFloor() gin.HandlerFunc {
	mode := strings.ToLower(strings.TrimSpace(os.Getenv(accountFloorModeEnv)))
	return func(c *gin.Context) {
		if mode == "off" || !floorMethods[c.Request.Method] || c.Request.Body == nil ||
			!strings.Contains(c.GetHeader("Content-Type"), "json") {
			c.Next()
			return
		}
		original := c.Request.Body
		body, err := io.ReadAll(io.LimitReader(original, maxFloorBodyBytes+1))
		// The handler reads what was consumed here followed by anything not read.
		c.Request.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(body), original), original}
		if err != nil || len(body) > maxFloorBodyBytes {
			c.Next()
			return
		}

		var payload map[string]any
		dec := json.NewDecoder(bytes.NewReader(body))
		dec.UseNumber()
		if dec.Decode(&payload) != nil {
			c.Next()
			return
		}
		sessionVars, _ := payload["session_variables"].(map[string]any)
		tenantId := c.GetHeader("x-tenant-id")
		if tenantId == "" {
			tenantId = sessionString(sessionVars, "tenant_id")
		}
		if tenantId == "" || slices.ContainsFunc(sessionAllowedRoles(sessionVars), func(r string) bool {
			return r == security.AUTH_SUPER_ADMIN_FULL_ROLE || r == security.AUTH_SUPER_ADMIN_READONLY_ROLE
		}) {
			c.Next()
			return
		}

		ids := map[string]bool{}
		for k, v := range payload {
			if !strings.EqualFold(k, "session_variables") {
				collectAccountIds(k, v, ids)
			}
		}
		if len(ids) == 0 {
			c.Next()
			return
		}
		foreign, err := foreignAccountId(tenantId, ids)
		if err != nil {
			slog.Error("account floor: account lookup failed", "error", err, "tenant_id", tenantId)
			if mode != "log" {
				c.AbortWithStatusJSON(http.StatusServiceUnavailable, common.ErrorAction{Message: accountFloorFailNote})
				return
			}
		} else if foreign != "" {
			slog.Warn("account floor: request names another tenant's account", "path", c.Request.URL.Path, "tenant_id", tenantId, "account_id", foreign, "mode", mode)
			if mode != "log" {
				c.AbortWithStatusJSON(http.StatusForbidden, common.ErrorAction{Message: accountFloorRefusal})
				return
			}
		}
		c.Next()
	}
}

// collectAccountIds gathers the uuid values under an account id key, at any depth.
func collectAccountIds(key string, v any, into map[string]bool) {
	switch t := v.(type) {
	case map[string]any:
		for k, child := range t {
			collectAccountIds(k, child, into)
		}
	case []any:
		for _, child := range t {
			collectAccountIds(key, child, into)
		}
	case string:
		if isAccountIdKey(key) {
			if id, err := uuid.Parse(t); err == nil {
				into[id.String()] = true
			}
		}
	}
}

// foreignAccountId returns one of ids that does not belong to tenantId, or ""
// when all do. The tenant id itself counts as the tenant's: the Knowledge Graph
// names "not in a connected account" with it (#43877).
func foreignAccountId(tenantId string, ids map[string]bool) (string, error) {
	sorted := make([]string, 0, len(ids))
	for id := range ids {
		sorted = append(sorted, id)
	}
	sort.Strings(sorted)
	tenant, err := uuid.Parse(tenantId)
	if err != nil {
		return sorted[0], nil // not a tenant id: nothing it names can be its account
	}
	ask := slices.DeleteFunc(sorted, func(id string) bool { return id == tenant.String() })
	if len(ask) == 0 {
		return "", nil
	}
	owned, err := tenantOwnedIds(tenant.String(), ask)
	if err != nil {
		return "", err
	}
	for _, id := range ask {
		if !owned[id] {
			return id, nil
		}
	}
	return "", nil
}

// floorDB is the metastore handle the floor queries; a variable so tests can
// substitute one.
var floorDB = func() (*sqlx.DB, error) {
	dbms, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		return nil, err
	}
	return dbms.Db, nil
}

// tenantOwnedIds returns which of ids are the tenant's cloud accounts or
// integrations, in one primary-key query, so an account onboarded a moment ago
// is accepted. Integrations count because the UI's account pickers offer
// PagerDuty, Slack, Jira, GitHub and GitLab integrations as accounts (#43014).
var tenantOwnedIds = func(tenantId string, ids []string) (map[string]bool, error) {
	db, err := floorDB()
	if err != nil {
		return nil, err
	}
	var rows []string
	if err := db.Select(&rows, `
		SELECT id::text FROM cloud_accounts WHERE tenant = $1::uuid AND id = ANY($2::uuid[])
		UNION
		SELECT id::text FROM integrations WHERE tenant_id = $1::uuid AND id = ANY($2::uuid[])
	`, tenantId, pq.Array(ids)); err != nil {
		return nil, err
	}
	owned := make(map[string]bool, len(rows))
	for _, id := range rows {
		owned[id] = true
	}
	return owned, nil
}
