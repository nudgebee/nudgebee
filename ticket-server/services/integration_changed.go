package services

import (
	"context"
	"log/slog"

	"nudgebee/tickets-server/database"
	"nudgebee/tickets-server/services/cache"
)

// Swapped in tests.
var (
	tenantActiveAccountIDs    = loadTenantActiveAccountIDs
	publishIntegrationChanged = func(ctx context.Context, accountIDs ...string) {
		cache.PublishReplicaBroadcast(ctx, cache.ChangeIntegration, accountIDs...)
	}
)

// NotifyIntegrationChanged tells other services (llm-server caches tool
// configs per account) that a ticketing integration of this tenant changed.
// Ticketing integrations are linked to no account, so every active account of
// the tenant is sent, as services-server does (#44033). Call it after the
// write; it never fails the caller.
func NotifyIntegrationChanged(ctx context.Context, tenantID string) {
	if tenantID == "" {
		return
	}
	accountIDs, err := tenantActiveAccountIDs(tenantID)
	if err != nil {
		slog.WarnContext(ctx, "integration changed: failed to load tenant accounts; other services see the change at cache expiry", "tenant", tenantID, "error", err)
		return
	}
	if len(accountIDs) == 0 {
		return
	}
	publishIntegrationChanged(ctx, accountIDs...)
}

func loadTenantActiveAccountIDs(tenantID string) ([]string, error) {
	dbManager, err := database.GetDatabaseManager()
	if err != nil {
		return nil, err
	}
	var ids []string
	err = dbManager.Select(&ids, `SELECT id FROM cloud_accounts WHERE tenant = $1 AND status = 'active'`, tenantID)
	return ids, err
}
