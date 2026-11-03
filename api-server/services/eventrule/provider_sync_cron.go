package eventrule

import (
	"context"
	"fmt"

	"nudgebee/services/internal/database"
	"nudgebee/services/security"

	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"
)

// autoSyncedSources are the syncableProviders keys the "Provider Alert Rule
// Sync" cron syncs. Before it nothing called SyncProviderRules, so their rows
// held only what firings carry: a name and labels, no query and no threshold.
// Each provider joins once its sync is checked against real rows, because a
// sync also disables rows missing from the provider's listing.
var autoSyncedSources = []string{"signoz"}

// SyncAutoSyncedProviderRules syncs the provider rules of every account with an
// enabled integration of an auto-synced provider. One account failing is logged
// and does not stop the rest. An account is synced under a transaction-scoped
// advisory lock, so a tick that overlaps a slow previous one skips it.
func SyncAutoSyncedProviderRules(ctx *security.RequestContext) error {
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return fmt.Errorf("provider rule sync: %w", err)
	}
	return syncAllProviderRules(ctx, dbms.Db)
}

// providerSyncTarget is one account's integration of an auto-synced provider.
type providerSyncTarget struct {
	AccountId       string `db:"account_id"`
	TenantId        string `db:"tenant_id"`
	IntegrationType string `db:"integration_type"`
}

func syncAllProviderRules(ctx *security.RequestContext, db *sqlx.DB) error {
	sourceByType := map[string]string{}
	types := make([]string, 0, len(autoSyncedSources))
	for _, source := range autoSyncedSources {
		provider := syncableProviders[source].provider
		sourceByType[provider] = source
		types = append(types, provider)
	}
	var targets []providerSyncTarget
	if err := db.SelectContext(ctx.GetContext(), &targets, `
		SELECT DISTINCT ica.cloud_account_id::text AS account_id, i.tenant_id::text AS tenant_id, i.type AS integration_type
		FROM integrations i
		JOIN integrations_cloud_accounts ica ON ica.integration_id = i.id
		WHERE i.status = 'enabled' AND i.type = ANY($1)`, pq.Array(types)); err != nil {
		return fmt.Errorf("provider rule sync: list accounts: %w", err)
	}
	for _, t := range targets {
		if ctx.GetContext().Err() != nil {
			return ctx.GetContext().Err()
		}
		source := sourceByType[t.IntegrationType]
		if err := syncProviderRulesLocked(ctx, db, t, source); err != nil {
			ctx.GetLogger().Warn("provider rule sync: account failed",
				"account_id", t.AccountId, "source", source, "error", err)
		}
	}
	return nil
}

// syncProviderRulesLocked syncs one account's rules from one provider unless
// another run holds the account's lock, in which case it leaves it to that run.
// The lock is session-level on a connection of its own, so no transaction sits
// idle while the provider is called.
func syncProviderRulesLocked(ctx *security.RequestContext, db *sqlx.DB, t providerSyncTarget, source string) error {
	conn, err := db.Connx(ctx.GetContext())
	if err != nil {
		return fmt.Errorf("conn: %w", err)
	}
	defer func() { _ = conn.Close() }()
	key := "eventrule_provider_sync:" + t.AccountId + ":" + source
	var locked bool
	if err := conn.GetContext(ctx.GetContext(), &locked, `SELECT pg_try_advisory_lock(hashtext($1))`, key); err != nil {
		return fmt.Errorf("lock: %w", err)
	}
	if !locked {
		return nil
	}
	defer func() {
		// Released on this connection before it goes back to the pool; a context
		// already done must not keep the unlock from running.
		_, _ = conn.ExecContext(context.WithoutCancel(ctx.GetContext()), `SELECT pg_advisory_unlock(hashtext($1))`, key)
	}()
	// The cron runs as super admin; the sync reads the tenant's own integration
	// and writes its rows, so it runs as that tenant.
	sc := security.NewSecurityContextForTenantAdmin(t.TenantId)
	if sc == nil {
		return fmt.Errorf("no security context for tenant %s", t.TenantId)
	}
	rc := security.NewRequestContext(ctx.GetContext(), sc, ctx.GetLogger(), ctx.GetTracer(), ctx.GetMeter())
	_, err = SyncProviderRules(rc, t.AccountId, source)
	return err
}
