package common

import (
	"errors"
	"fmt"
	"sync"
	"time"
)

// FeatureCrossAccountAccess lets work started on one account reach the tenant's
// other accounts. On unless the tenant-wide row says 'disabled'.
const FeatureCrossAccountAccess = "CROSS_ACCOUNT_ACCESS"

// ErrCrossAccountDisabled is the refusal every cross-account check returns.
var ErrCrossAccountDisabled = errors.New("cross-account access is turned off for this tenant; only this conversation's own account can be used")

const crossAccountCacheTTL = time.Minute

type crossAccountEntry struct {
	allowed bool
	fetched time.Time
}

var (
	crossAccountCache  sync.Map // tenant id -> crossAccountEntry
	accountTenantCache sync.Map // account id -> tenant id; an account never changes tenant
	crossAccountReader = func(tenantID string) (bool, error) {
		return IsFeatureEnabledByDefault(FeatureCrossAccountAccess, tenantID)
	}
	accountTenantReader = func(accountID string) (string, error) {
		dbManager, err := GetDatabaseManager(Metastore)
		if err != nil {
			return "", err
		}
		var tenantID string
		err = dbManager.Db.Get(&tenantID, "SELECT tenant::text FROM cloud_accounts WHERE id = $1::uuid", accountID)
		return tenantID, err
	}
	crossAccountNow = time.Now
)

// CrossAccountAllowed reports whether tenantID may reach accounts other than
// the one a piece of work started on. Values are cached for a minute; when a
// lookup fails the last value read is used, and with none it refuses.
func CrossAccountAllowed(tenantID string) (bool, error) {
	return CrossAccountAllowedFor(tenantID, "")
}

// CrossAccountAllowedFor is CrossAccountAllowed for work on accountID; with
// no tenantID the tenant is resolved from the account.
func CrossAccountAllowedFor(tenantID, accountID string) (bool, error) {
	if tenantID == "" && accountID != "" {
		if cached, ok := accountTenantCache.Load(accountID); ok {
			tenantID = cached.(string)
		} else {
			resolved, err := accountTenantReader(accountID)
			if err != nil {
				return false, fmt.Errorf("cross-account access: resolve tenant of account %s: %w", accountID, err)
			}
			if resolved != "" {
				accountTenantCache.Store(accountID, resolved)
				tenantID = resolved
			}
		}
	}
	if tenantID == "" {
		return false, fmt.Errorf("cross-account access: no tenant")
	}
	cached, known := crossAccountCache.Load(tenantID)
	if known && crossAccountNow().Sub(cached.(crossAccountEntry).fetched) < crossAccountCacheTTL {
		return cached.(crossAccountEntry).allowed, nil
	}
	allowed, err := crossAccountReader(tenantID)
	if err != nil {
		if known {
			return cached.(crossAccountEntry).allowed, nil
		}
		return false, fmt.Errorf("cross-account access: %w", err)
	}
	crossAccountCache.Store(tenantID, crossAccountEntry{allowed: allowed, fetched: crossAccountNow()})
	return allowed, nil
}

// MayCross reports whether work on fromAccountID may use something on
// toAccountID: always for the same account, without reading the flag;
// otherwise only while the tenant allows cross-account access. Every
// account-to-account decision goes through here.
func MayCross(tenantID, fromAccountID, toAccountID string) (bool, error) {
	if fromAccountID == toAccountID {
		return true, nil
	}
	return CrossAccountAllowedFor(tenantID, fromAccountID)
}

// CheckCrossAccount is MayCross as an error: nil when origin may use
// candidate, and why not otherwise.
func CheckCrossAccount(tenantID, origin, candidate string) error {
	allowed, err := MayCross(tenantID, origin, candidate)
	if err != nil {
		return err
	}
	if !allowed {
		return ErrCrossAccountDisabled
	}
	return nil
}

// StubCrossAccountReader replaces the flag lookup and clears the cache until
// the returned restore runs. For tests in other packages.
func StubCrossAccountReader(read func(tenantID string) (bool, error)) (restore func()) {
	previous := crossAccountReader
	crossAccountReader = read
	crossAccountCache.Clear()
	return func() {
		crossAccountReader = previous
		crossAccountCache.Clear()
	}
}

// StubAccountTenant replaces the account-to-tenant lookup and clears its cache
// until the returned restore runs. For tests in other packages.
func StubAccountTenant(read func(accountID string) (string, error)) (restore func()) {
	previous := accountTenantReader
	accountTenantReader = read
	accountTenantCache.Clear()
	return func() {
		accountTenantReader = previous
		accountTenantCache.Clear()
	}
}
