package integrations

import (
	"errors"
	"fmt"

	"nudgebee/services/common"
	"nudgebee/services/integrations/core"
	"nudgebee/services/integrations/promforager"
	"nudgebee/services/integrations/sl1client"
	"nudgebee/services/internal/database"
	"nudgebee/services/security"
)

// ErrNoSL1Integration means the tenant has no enabled ScienceLogic integration.
var ErrNoSL1Integration = errors.New("no ScienceLogic SL1 integration is configured")

// GetSL1ConfigForTenant resolves the tenant's ScienceLogic integration for the
// alert-time metrics auto-action and decrypts its secrets.
//
// It is tenant-wide on purpose, and used only there: one SL1 serves a service
// provider's many customers, each routed to its own account, and the action only
// reads the device of an alert that is already in the account. Exactly one
// enabled integration is supported; two would make the choice arbitrary.
//
// Through a forager, requests go through the forager of the account the
// integration is linked to (the service provider's own account), whichever
// account the alert landed in, so the SL1 URL is never handed to a customer's
// forager.
func GetSL1ConfigForTenant(sc *security.RequestContext) (sl1client.Config, error) {
	dtos, err := core.ListIntegrationConfigsByTenant(sc, IntegrationScienceLogic)
	if err != nil {
		return sl1client.Config{}, fmt.Errorf("failed to list ScienceLogic integrations: %w", err)
	}
	switch len(dtos) {
	case 0:
		return sl1client.Config{}, ErrNoSL1Integration
	case 1:
	default:
		return sl1client.Config{}, fmt.Errorf("%d ScienceLogic SL1 integrations are configured; only one per tenant is supported", len(dtos))
	}
	dto := dtos[0]

	values := make(map[string]string, len(dto.Configs))
	for _, c := range dto.Configs {
		value := c.Value
		if c.IsEncrypted && value != "" {
			decrypted, derr := common.Decrypt(value)
			if derr != nil {
				return sl1client.Config{}, fmt.Errorf("failed to decrypt ScienceLogic config %s: %w", c.Name, derr)
			}
			value = decrypted
		}
		values[c.Name] = value
	}

	cfg := NewSL1Config(dto.Id, values)
	if cfg.BaseURL == "" && !cfg.ViaForager {
		return cfg, fmt.Errorf("ScienceLogic integration has no %s configured", SL1URLKey)
	}
	if cfg.ViaForager {
		owners, err := sl1LinkedAccounts(dto.Id)
		if err != nil {
			return cfg, err
		}
		if len(owners) != 1 {
			return cfg, fmt.Errorf("ScienceLogic integration in vm_agent mode must be linked to exactly one account (the one whose forager reaches SL1); it is linked to %d", len(owners))
		}
		datasourceKey := values[SL1DatasourceKey]
		if datasourceKey == "" {
			datasourceKey = dto.Id
		}
		cfg.ProxyTransport = sl1client.ProxyTransport(promforager.NewTransport(owners[0], datasourceKey, values["agent_type"]))
	}
	return cfg, nil
}

// sl1LinkedAccounts lists the accounts an integration is linked to. Indirected
// for tests.
var sl1LinkedAccounts = func(integrationID string) ([]string, error) {
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return nil, err
	}
	var ids []string
	if err := dbms.Db.Select(&ids, `SELECT cloud_account_id::text FROM integrations_cloud_accounts WHERE integration_id = $1 ORDER BY cloud_account_id`, integrationID); err != nil {
		return nil, fmt.Errorf("failed to read ScienceLogic integration accounts: %w", err)
	}
	return ids, nil
}
