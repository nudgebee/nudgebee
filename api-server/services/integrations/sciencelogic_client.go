package integrations

import (
	"errors"
	"fmt"
	"strings"

	"nudgebee/services/common"
	"nudgebee/services/integrations/core"
	"nudgebee/services/integrations/promforager"
	"nudgebee/services/integrations/sl1client"
	"nudgebee/services/internal/database"
	"nudgebee/services/security"
)

var (
	// ErrNoSL1Integration means the tenant has no enabled ScienceLogic integration.
	ErrNoSL1Integration = errors.New("no ScienceLogic SL1 integration is configured")
	// ErrSL1NotLinked means the account is not linked to the tenant's SL1
	// integration, so it reads nothing from SL1.
	ErrSL1NotLinked = errors.New("this account is not linked to the ScienceLogic SL1 integration")
	// ErrSL1NoOrganizations means the account is linked but its organization access
	// list has no entry for it, so it reads nothing from SL1.
	ErrSL1NoOrganizations = errors.New("this account is linked to ScienceLogic SL1 but has no SL1 organizations assigned in the integration's Organization access list")
)

// SL1Scope is what one account may read from SL1: every organization (the
// service provider's own account) or the listed ones. ClusterDeviceID is the SL1
// cluster a Kubernetes account's pages read, if one is set.
type SL1Scope struct {
	IntegrationID   string
	All             bool
	OrgIDs          []string
	ClusterDeviceID string
}

// Allows reports whether a device of organization orgID is visible. An empty or
// unknown organization is never visible to a scoped account.
func (s SL1Scope) Allows(orgID string) bool {
	if s.All {
		return true
	}
	if orgID == "" {
		return false
	}
	for _, id := range s.OrgIDs {
		if id == orgID {
			return true
		}
	}
	return false
}

// GetSL1ConfigForTenant resolves the tenant's ScienceLogic integration for the
// alert-time metrics auto-action and decrypts its secrets.
//
// It is tenant-wide on purpose, and used only there: one SL1 serves a service
// provider's many customers, each routed to its own account, and the action only
// reads the device of an alert that is already in the account.
func GetSL1ConfigForTenant(sc *security.RequestContext) (sl1client.Config, error) {
	dto, values, err := sl1TenantIntegration(sc)
	if err != nil {
		return sl1client.Config{}, err
	}
	var linked []string
	if values[SL1ConnectionModeKey] == SL1ConnectionModeVMAgent {
		if linked, err = sl1LinkedAccounts(dto.Id); err != nil {
			return sl1client.Config{}, err
		}
	}
	return sl1ConfigFromValues(dto.Id, values, linked)
}

// GetSL1ConfigForAccount resolves the SL1 integration for one account's metrics
// queries, with what that account may see. It is the only path the metrics
// provider uses: an account not linked to the integration, or linked with no
// organizations assigned, is refused here, before any SL1 call.
func GetSL1ConfigForAccount(sc *security.RequestContext, accountID string) (sl1client.Config, SL1Scope, error) {
	dto, values, err := sl1TenantIntegration(sc)
	if err != nil {
		return sl1client.Config{}, SL1Scope{}, err
	}
	linked, err := sl1LinkedAccounts(dto.Id)
	if err != nil {
		return sl1client.Config{}, SL1Scope{}, err
	}
	if !sl1ContainsAccount(linked, accountID) {
		return sl1client.Config{}, SL1Scope{}, ErrSL1NotLinked
	}

	owner := strings.EqualFold(strings.TrimSpace(values[SL1OwnerAccountKey]), accountID)
	entries, err := ParseSL1OrgMapping(values[SL1OrgMappingKey])
	if err != nil {
		return sl1client.Config{}, SL1Scope{}, err
	}
	scope := SL1Scope{IntegrationID: dto.Id}
	for _, e := range entries {
		if strings.EqualFold(e.AccountID, accountID) {
			scope.OrgIDs, scope.ClusterDeviceID = e.OrganizationIDs, e.ClusterDeviceID
		}
	}
	if owner {
		scope.All, scope.OrgIDs = true, nil
	} else if len(scope.OrgIDs) == 0 {
		return sl1client.Config{}, SL1Scope{}, ErrSL1NoOrganizations
	}

	cfg, err := sl1ConfigFromValues(dto.Id, values, linked)
	return cfg, scope, err
}

// sl1TenantIntegration reads the tenant's one enabled ScienceLogic row and
// decrypts it. Two rows would make every choice between them arbitrary, so both
// resolvers refuse that the same way. Indirected for tests.
var sl1TenantIntegration = func(sc *security.RequestContext) (core.IntegrationDto, map[string]string, error) {
	dtos, err := core.ListIntegrationConfigsByTenant(sc, IntegrationScienceLogic)
	if err != nil {
		return core.IntegrationDto{}, nil, fmt.Errorf("failed to list ScienceLogic integrations: %w", err)
	}
	switch len(dtos) {
	case 0:
		return core.IntegrationDto{}, nil, ErrNoSL1Integration
	case 1:
	default:
		return core.IntegrationDto{}, nil, fmt.Errorf("%d ScienceLogic SL1 integrations are enabled; only one per tenant is supported", len(dtos))
	}
	dto := dtos[0]
	values := make(map[string]string, len(dto.Configs))
	for _, c := range dto.Configs {
		value := c.Value
		if c.IsEncrypted && value != "" {
			decrypted, derr := common.Decrypt(value)
			if derr != nil {
				return core.IntegrationDto{}, nil, fmt.Errorf("failed to decrypt ScienceLogic config %s: %w", c.Name, derr)
			}
			value = decrypted
		}
		values[c.Name] = value
	}
	return dto, values, nil
}

// sl1ConfigFromValues builds the client config. Through a forager, requests go
// through the service provider account's forager, whichever account asks, so the
// SL1 URL is never handed to a customer's forager.
func sl1ConfigFromValues(integrationID string, values map[string]string, linked []string) (sl1client.Config, error) {
	cfg := NewSL1Config(integrationID, values)
	if cfg.BaseURL == "" && !cfg.ViaForager {
		return cfg, fmt.Errorf("ScienceLogic integration has no %s configured", SL1URLKey)
	}
	if !cfg.ViaForager {
		return cfg, nil
	}
	forager := strings.TrimSpace(values[SL1OwnerAccountKey])
	switch {
	case forager != "":
		if !sl1ContainsAccount(linked, forager) {
			return cfg, fmt.Errorf("the ScienceLogic integration's service provider account is not linked to it, so there is no forager to reach SL1 through")
		}
	case len(linked) == 1:
		// Saved before the service provider account existed: its one linked
		// account is the owner.
		forager = linked[0]
	default:
		return cfg, fmt.Errorf("ScienceLogic integration through a forager needs its service provider account set")
	}
	datasourceKey := values[SL1DatasourceKey]
	if datasourceKey == "" {
		datasourceKey = integrationID
	}
	cfg.ProxyTransport = sl1client.ProxyTransport(promforager.NewTransport(forager, datasourceKey, values["agent_type"]))
	return cfg, nil
}

func sl1ContainsAccount(accounts []string, id string) bool {
	for _, a := range accounts {
		if strings.EqualFold(a, id) {
			return true
		}
	}
	return false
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
