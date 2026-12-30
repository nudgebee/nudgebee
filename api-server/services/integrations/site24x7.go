package integrations

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"nudgebee/services/common"
	"nudgebee/services/integrations/core"
	"nudgebee/services/integrations/site24x7client"
	"nudgebee/services/internal/database"
	"nudgebee/services/security"
)

func init() {
	core.RegisterIntegration(Site24x7{})
}

// Site24x7 is the connection that reads a Site24x7 account's monitor data, with a
// Zoho Self Client's client_credentials grant. It is linked to the accounts its
// webhook routes alerts to; see docs/site24x7-integration-spec.md (PR 2).
type Site24x7 struct{}

const (
	IntegrationSite24x7 = "site24x7"

	Site24x7DataCenterKey   = "data_center"
	Site24x7ClientIDKey     = "client_id"
	Site24x7ClientSecretKey = "client_secret"

	site24x7TestTimeout = 25 * time.Second
)

// ErrNoSite24x7Integration means the tenant has no site24x7 connection at all.
var ErrNoSite24x7Integration = errors.New("no Site24x7 integration is configured")

// ErrSite24x7NotLinked means the tenant has one, but not for this account.
var ErrSite24x7NotLinked = errors.New("a Site24x7 connection exists but is not linked to this account; link it to read monitor data")

func (Site24x7) Name() string { return IntegrationSite24x7 }

func (Site24x7) Category() core.IntegrationCategory {
	return core.IntegrationCategoryObservabilityPlatform
}

func (Site24x7) ConfigSchema() core.IntegrationSchema {
	codes := site24x7client.DataCenterCodes()
	enum := make([]any, len(codes))
	for i, c := range codes {
		enum[i] = c
	}
	return core.IntegrationSchema{
		Type:     core.ToolSchemaTypeObject,
		Testable: true,
		Required: []string{Site24x7DataCenterKey, Site24x7ClientIDKey, Site24x7ClientSecretKey},
		Properties: map[string]core.IntegrationSchemaProperty{
			core.IntegrationConfigName: {
				Type:        core.ToolSchemaTypeString,
				Description: "Name of the Site24x7 connection",
				Priority:    100,
			},
			core.AccountId: {
				Type:             core.ToolSchemaTypeArray,
				Description:      "Link the accounts the Site24x7 webhook sends alerts to",
				AutoGenerateFunc: "listAccounts",
				Priority:         95,
			},
			Site24x7DataCenterKey: {
				Type:        core.ToolSchemaTypeString,
				DisplayName: "Data centre",
				Description: "Where the Site24x7 account lives: us (site24x7.com), eu, in, au (net.au), cn, jp, ca, uk, ae, sa",
				Enum:        enum,
				Default:     "us",
				Priority:    90,
				IsTestable:  true,
			},
			Site24x7ClientIDKey: {
				Type:        core.ToolSchemaTypeString,
				DisplayName: "Client ID",
				Description: "The Client ID of a Self Client made in the Zoho API console of the same data centre (starts with 1000.). Use a Self Client for this connection alone.",
				Priority:    85,
				IsTestable:  true,
			},
			Site24x7ClientSecretKey: {
				Type:        core.ToolSchemaTypeString,
				DisplayName: "Client secret",
				Description: "The Self Client's Client Secret. Nudgebee asks only for read scopes: Site24x7.Admin.Read and Site24x7.Reports.Read, plus Site24x7.Operations.Read when Site24x7 is the default log provider (AppLogs).",
				IsEncrypted: true,
				Priority:    80,
				IsTestable:  true,
			},
			// Written for VM accounts only (core.defaultAccountTypes): Site24x7 has no
			// Kubernetes data, and a linked cluster keeps its own provider.
			core.DefaultMetricsProvider: {
				Type:        core.ToolSchemaTypeBoolean,
				Description: "Make Site24x7 the default metrics provider of the selected VM accounts (Kubernetes accounts keep their own)",
				Default:     false,
			},
			// Also VM accounts only (core.defaultAccountTypes).
			core.DefaultLogProvider: {
				Type:        core.ToolSchemaTypeBoolean,
				Description: "Make Site24x7 AppLogs the default log provider of the selected VM accounts. Each log profile's time zone must match the server's, or its lines are filed hours off",
				Default:     false,
			},
		},
	}
}

func site24x7Values(config []core.IntegrationConfigValue) map[string]string {
	v := make(map[string]string, len(config))
	for _, c := range config {
		v[c.Name] = strings.TrimSpace(c.Value)
	}
	return v
}

// ValidateConfig checks shape only and reports every problem at once.
func (Site24x7) ValidateConfig(_ *security.SecurityContext, config []core.IntegrationConfigValue, _ string) []error {
	v := site24x7Values(config)
	var errs []error
	if _, ok := site24x7client.DataCenterFor(v[Site24x7DataCenterKey]); !ok {
		errs = append(errs, fmt.Errorf("%s must be one of %s (got %q)", Site24x7DataCenterKey,
			strings.Join(site24x7client.DataCenterCodes(), ", "), v[Site24x7DataCenterKey]))
	}
	switch id := v[Site24x7ClientIDKey]; {
	case id == "":
		errs = append(errs, fmt.Errorf("%s is required", Site24x7ClientIDKey))
	case !strings.HasPrefix(id, "1000."):
		errs = append(errs, fmt.Errorf("%s must be a Zoho Self Client's Client ID (it starts with \"1000.\")", Site24x7ClientIDKey))
	}
	if v[Site24x7ClientSecretKey] == "" {
		errs = append(errs, fmt.Errorf("%s is required", Site24x7ClientSecretKey))
	}
	return errs
}

// site24x7ClientFor is indirected for tests.
var site24x7ClientFor = func(cfg site24x7client.Config) (site24x7Probe, error) {
	return site24x7client.New(cfg)
}

type site24x7Probe interface {
	ListMonitors(ctx context.Context) (int, error)
	CurrentStatus(ctx context.Context) error
	LogTypes(ctx context.Context) ([]site24x7client.LogType, error)
}

// TestConnection mints a token, then reads one Admin.Read and one Reports.Read
// endpoint, stopping at the first failure with advice for it.
func (s Site24x7) TestConnection(_ *security.RequestContext, config []core.IntegrationConfigValue, _ string) error {
	v := site24x7Values(config)
	cfg := site24x7client.Config{
		IntegrationID: "test",
		DataCenter:    v[Site24x7DataCenterKey],
		ClientID:      v[Site24x7ClientIDKey],
		ClientSecret:  v[Site24x7ClientSecretKey],
	}
	client, err := site24x7ClientFor(cfg)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), site24x7TestTimeout)
	defer cancel()
	if _, err := client.ListMonitors(ctx); err != nil {
		return fmt.Errorf("reading monitors failed: %w", err)
	}
	if err := client.CurrentStatus(ctx); err != nil {
		if errors.Is(err, site24x7client.ErrNotReadable) || errors.Is(err, site24x7client.ErrCredentials) {
			return fmt.Errorf("monitors are readable but reports are not (%v): the client needs the Site24x7.Reports.Read scope, and free Site24x7 plans have no API access", err)
		}
		return fmt.Errorf("reading reports failed: %w", err)
	}
	// AppLogs need Operations.Read on a token of their own; checked only when the
	// connection is to serve logs, so a client without it still saves for metrics.
	if strings.EqualFold(v[core.DefaultLogProvider], "true") {
		logsCfg := cfg
		logsCfg.Scopes = site24x7client.LogsScopes
		logsClient, err := site24x7ClientFor(logsCfg)
		if err != nil {
			return err
		}
		if _, err := logsClient.LogTypes(ctx); err != nil {
			if errors.Is(err, site24x7client.ErrCredentials) || errors.Is(err, site24x7client.ErrNotReadable) {
				return fmt.Errorf("monitors and reports are readable but AppLogs are not (%v): to use Site24x7 as the log provider, the Self Client needs the Site24x7.Operations.Read scope, and the plan needs AppLogs", err)
			}
			return fmt.Errorf("reading AppLogs failed: %w", err)
		}
	}
	return nil
}

// GetSite24x7ConfigForAccount returns the connection linked to accountID. None in
// the tenant is ErrNoSite24x7Integration (no card, no notice); some in the tenant
// but none linked here is ErrSite24x7NotLinked; two linked here is an error.
func GetSite24x7ConfigForAccount(sc *security.RequestContext, accountID string) (site24x7client.Config, error) {
	if accountID == "" {
		return site24x7client.Config{}, errors.New("site24x7: account id is required")
	}
	dtos, err := site24x7TenantIntegrations(sc, IntegrationSite24x7)
	if err != nil {
		return site24x7client.Config{}, fmt.Errorf("failed to list Site24x7 integrations: %w", err)
	}
	if len(dtos) == 0 {
		return site24x7client.Config{}, ErrNoSite24x7Integration
	}
	var matched []core.IntegrationDto
	for _, dto := range dtos {
		linked, err := site24x7LinkedAccounts(dto.Id)
		if err != nil {
			return site24x7client.Config{}, err
		}
		for _, id := range linked {
			if strings.EqualFold(id, accountID) {
				matched = append(matched, dto)
				break
			}
		}
	}
	switch len(matched) {
	case 0:
		return site24x7client.Config{}, ErrSite24x7NotLinked
	case 1:
	default:
		return site24x7client.Config{}, fmt.Errorf("%d Site24x7 connections are linked to this account; link one", len(matched))
	}
	return site24x7ConfigFromDTO(matched[0])
}

// GetSite24x7MetricsConfig returns the connection that serves accountID's metrics:
// with several linked, the one marked default for metrics wins (as Orion's
// GetOrionConfigFor). The evidence cards keep GetSite24x7ConfigForAccount.
func GetSite24x7MetricsConfig(sc *security.RequestContext, accountID string) (site24x7client.Config, error) {
	return GetSite24x7ConfigFor(sc, accountID, core.DefaultMetricsProvider)
}

// GetSite24x7ConfigFor returns the connection that serves one signal for
// accountID: defaultFor is core.DefaultMetricsProvider or core.DefaultLogProvider,
// and with several linked, the one marked default for that signal wins.
func GetSite24x7ConfigFor(sc *security.RequestContext, accountID, defaultFor string) (site24x7client.Config, error) {
	dtos, err := site24x7AccountIntegrations(sc, accountID, IntegrationSite24x7)
	if err != nil {
		return site24x7client.Config{}, fmt.Errorf("failed to list Site24x7 integrations: %w", err)
	}
	dto, found, err := site24x7Pick(sc, accountID, defaultFor, dtos)
	if err != nil {
		return site24x7client.Config{}, fmt.Errorf("failed to pick the Site24x7 integration: %w", err)
	}
	if !found {
		return site24x7client.Config{}, ErrSite24x7NotLinked
	}
	return site24x7ConfigFromDTO(dto)
}

// site24x7AccountIntegrations and site24x7Pick are indirected for tests.
var (
	site24x7AccountIntegrations = core.ListIntegrationConfigs
	site24x7Pick                = core.PickServerReachableIntegration
)

func site24x7ConfigFromDTO(dto core.IntegrationDto) (site24x7client.Config, error) {
	values := map[string]string{}
	for _, c := range dto.Configs {
		value := c.Value
		if c.IsEncrypted && value != "" {
			decrypted, err := common.Decrypt(value)
			if err != nil {
				return site24x7client.Config{}, fmt.Errorf("failed to decrypt Site24x7 config %s: %w", c.Name, err)
			}
			value = decrypted
		}
		values[c.Name] = strings.TrimSpace(value)
	}
	return site24x7client.Config{
		IntegrationID: dto.Id,
		DataCenter:    values[Site24x7DataCenterKey],
		ClientID:      values[Site24x7ClientIDKey],
		ClientSecret:  values[Site24x7ClientSecretKey],
	}, nil
}

// site24x7TenantIntegrations and site24x7LinkedAccounts are indirected for tests.
var site24x7TenantIntegrations = core.ListIntegrationConfigsByTenant

// site24x7LinkedAccounts is indirected for tests.
var site24x7LinkedAccounts = func(integrationID string) ([]string, error) {
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return nil, err
	}
	var ids []string
	if err := dbms.Db.Select(&ids, `SELECT cloud_account_id::text FROM integrations_cloud_accounts WHERE integration_id = $1`, integrationID); err != nil {
		return nil, fmt.Errorf("failed to read Site24x7 integration accounts: %w", err)
	}
	return ids, nil
}
