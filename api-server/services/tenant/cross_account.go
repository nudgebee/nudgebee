package tenant

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"nudgebee/services/internal/database"
	"nudgebee/services/security"
	"strconv"
	"sync"
)

// FEATURE_CROSS_ACCOUNT_ACCESS lets work on one account reach the tenant's other accounts.
// On unless the tenant-wide row says 'disabled'; registered by the V1170 migration.
const FEATURE_CROSS_ACCOUNT_ACCESS = "CROSS_ACCOUNT_ACCESS"

// crossAccountLastKnown holds the last value read per tenant, used only while the lookup fails.
var crossAccountLastKnown sync.Map

// crossAccountStatusLookup returns the tenant-wide status, or sql.ErrNoRows when there is no row.
var crossAccountStatusLookup = func(tenantID string) (string, error) {
	dbm, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return "", err
	}
	var status string
	err = dbm.Db.Get(&status, "SELECT status FROM feature_flag WHERE feature_id = $1 AND tenant_id = $2::uuid AND account_id IS NULL", FEATURE_CROSS_ACCOUNT_ACCESS, tenantID)
	return status, err
}

// CrossAccountAllowed reports whether the tenant lets work reach accounts other than its own.
// A failed lookup falls back to the last value read; with none, it returns (false, err).
func CrossAccountAllowed(tenantID string) (bool, error) {
	if tenantID == "" {
		return false, errors.New("cross-account check: no tenant")
	}
	key := FEATURE_CROSS_ACCOUNT_ACCESS + ":cross:" + tenantID
	if cached, _ := featureFlagCache.Get(context.Background(), key); cached != nil {
		return string(cached) == "true", nil
	}
	status, err := crossAccountStatusLookup(tenantID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		if last, ok := crossAccountLastKnown.Load(tenantID); ok {
			slog.Warn("cross-account check: flag lookup failed, using the last value read", "tenant_id", tenantID, "error", err)
			return last.(bool), nil
		}
		return false, fmt.Errorf("cross-account check: %w", err)
	}
	allowed := status != "disabled"
	crossAccountLastKnown.Store(tenantID, allowed)
	_ = featureFlagCache.Set(context.Background(), key, []byte(strconv.FormatBool(allowed)))
	return allowed, nil
}

// CrossAccountAllowedOrLog is CrossAccountAllowed for callers that only need the answer:
// a lookup error is logged and treated as not allowed.
func CrossAccountAllowedOrLog(ctx *security.RequestContext, tenantID string) bool {
	allowed, err := CrossAccountAllowed(tenantID)
	logCrossAccountLookupError(ctx, tenantID, err)
	return allowed
}

// MayCross reports whether work on fromAccountID may reach toAccountID: always for the same
// account (the flag is not read), otherwise CrossAccountAllowed.
func MayCross(tenantID, fromAccountID, toAccountID string) (bool, error) {
	if fromAccountID == toAccountID {
		return true, nil
	}
	return CrossAccountAllowed(tenantID)
}

// MayCrossOrLog is MayCross for callers that only need the answer: a lookup error is logged and
// treated as not allowed.
func MayCrossOrLog(ctx *security.RequestContext, tenantID, fromAccountID, toAccountID string) bool {
	allowed, err := MayCross(tenantID, fromAccountID, toAccountID)
	logCrossAccountLookupError(ctx, tenantID, err)
	return allowed
}

func logCrossAccountLookupError(ctx *security.RequestContext, tenantID string, err error) {
	if err == nil {
		return
	}
	logger := slog.Default()
	if ctx != nil {
		logger = ctx.GetLogger()
	}
	logger.Error("cross-account access treated as off: flag lookup failed", "tenant_id", tenantID, "error", err)
}

func clearCrossAccountLastKnown() {
	crossAccountLastKnown.Clear()
}
