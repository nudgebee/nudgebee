package integrations

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"nudgebee/services/common"
	"nudgebee/services/integrations/core"
	"nudgebee/services/security"
	"strings"
)

const (
	DynatraceConfigApiToken = "api_token"
	DynatraceConfigBaseUrl  = "base_url"
)

func init() {
	core.RegisterIntegration(Dynatrace{})
	// Through the proxy agent every request goes to the Grail platform host
	// (a classic .live. URL is rewritten to .apps., as the DQL calls already
	// do). No probe: the Grail query API the token is scoped for is POST-only
	// (query:execute, query:verify, query:autocomplete), query:poll needs a
	// request token from an execute, and the GET APIs need scopes this
	// integration does not ask for, so the agent's generic check is used.
	core.RegisterForagerAuthType(IntegrationDynatrace, core.ForagerAuthEntry{
		BaseURL: func(values map[string]string) (string, error) {
			return dynatraceForagerBaseURL(values[DynatraceConfigBaseUrl]), nil
		},
		BaseURLKeys: []string{DynatraceConfigBaseUrl},
		AuthTypes:   map[string]core.ForagerAuth{"": {Type: "bearer", TokenKey: DynatraceConfigApiToken}},
	})
}

// dynatraceForagerBaseURL is the one host the proxy agent reaches: the Grail
// platform URL of the configured environment.
func dynatraceForagerBaseURL(baseURL string) string {
	return strings.TrimRight(grailBaseURL(baseURL), "/")
}

// DynatraceConfig is an account's Dynatrace connection.
type DynatraceConfig struct {
	APIToken string
	// BaseURL is the environment URL as configured (UI links use it).
	BaseURL string

	// ViaForager records connection_mode=vm_agent: Dynatrace is reached
	// through the account's proxy agent, which applies the token, and only at
	// the Grail platform host. Transport is that path; without one the config
	// refuses to connect.
	ViaForager bool
	Transport  http.RoundTripper
}

// HTTPOptions are the client options every Dynatrace request uses.
func (c DynatraceConfig) HTTPOptions() ([]common.HttpOption, error) {
	return foragerHTTPOptions(c.ViaForager, c.Transport, false)
}

// Headers are headers plus the bearer token. Through the proxy agent no token
// is added: the agent applies its own.
func (c DynatraceConfig) Headers(headers map[string]string) map[string]string {
	h := make(map[string]string, len(headers)+1)
	for k, v := range headers {
		h[k] = v
	}
	if !c.ViaForager {
		h["Authorization"] = "Bearer " + c.APIToken
	}
	return h
}

// PlatformBaseURL is the base of the platform API calls that do not rewrite
// the host themselves (autocomplete, problems): the configured URL directly,
// the proxy agent's one host through it.
func (c DynatraceConfig) PlatformBaseURL() string {
	if c.ViaForager {
		return dynatraceForagerBaseURL(c.BaseURL)
	}
	return strings.TrimRight(c.BaseURL, "/")
}

const IntegrationDynatrace = "dynatrace"

type Dynatrace struct{}

func (m Dynatrace) Name() string {
	return IntegrationDynatrace
}

func (m Dynatrace) Category() core.IntegrationCategory {
	return core.IntegrationCategoryObservabilityPlatform
}

func (m Dynatrace) ConfigSchema() core.IntegrationSchema {
	return core.IntegrationSchema{
		Type:     core.ToolSchemaTypeObject,
		Testable: true,
		Required: []string{DynatraceConfigApiToken, DynatraceConfigBaseUrl},
		Properties: map[string]core.IntegrationSchemaProperty{
			DynatraceConfigApiToken: {
				Type:        core.ToolSchemaTypeString,
				Description: "Dynatrace Platform Bearer Token (requires storage:logs:read, storage:spans:read, storage:metrics:read scopes)",
				IsEncrypted: true,
				IsTestable:  true,
				Priority:    70,
			},
			DynatraceConfigBaseUrl: {
				Type:        core.ToolSchemaTypeString,
				Description: "Dynatrace Environment URL (e.g. https://{env-id}.apps.dynatrace.com)",
				IsTestable:  true,
				Priority:    80,
			},
			ConnectionModeKey: connectionModeProperty("Dynatrace"),
			core.AccountId: {
				Type:             core.ToolSchemaTypeArray,
				Description:      "Select Accounts",
				Default:          nil,
				AutoGenerateFunc: "listAccounts",
				Priority:         95,
			},
			core.IntegrationConfigName: {
				Type:             core.ToolSchemaTypeString,
				Description:      "Name for Dynatrace Integration",
				Default:          "",
				AutoGenerateFunc: "",
				Priority:         100,
			},
			core.DefaultLogProvider: {
				Type:             core.ToolSchemaTypeBoolean,
				Description:      "Make Dynatrace default Log Provider",
				Default:          false,
				AutoGenerateFunc: "",
				Priority:         15,
			},
			core.DefaultTraceProvider: {
				Type:             core.ToolSchemaTypeBoolean,
				Description:      "Make Dynatrace default Trace Provider",
				Default:          false,
				AutoGenerateFunc: "",
				Priority:         13,
			},
			core.DefaultMetricsProvider: {
				Type:             core.ToolSchemaTypeBoolean,
				Description:      "Make Dynatrace default Metrics Provider",
				Default:          false,
				AutoGenerateFunc: "",
				Priority:         11,
			},
		},
	}
}

// ValidateDynatraceConfig verifies connectivity and Bearer token validity by submitting
// a minimal DQL query to the Dynatrace Grail API. Returns nil on success.
func (m *Dynatrace) ValidateDynatraceConfig(apiToken, baseURL string) error {
	if apiToken == "" {
		return errors.New("api_token must not be empty")
	}
	if baseURL == "" {
		return errors.New("base_url must not be empty")
	}

	// POST a minimal DQL query to the Grail execute endpoint.
	// A 200/202 response means the Bearer token is valid and has storage access.
	// 401 = invalid/expired token, 403 = valid token but missing required scopes.
	executeURL := strings.TrimRight(baseURL, "/") + "/platform/storage/query/v1/query:execute"
	headers := map[string]string{
		"Authorization": "Bearer " + apiToken,
		"Content-Type":  "application/json",
		"Accept":        "application/json",
	}

	res, err := common.HttpPost(executeURL,
		common.HttpWithHeaders(headers),
		common.HttpWithJsonBody(map[string]string{"query": "fetch logs | limit 1"}),
	)
	if err != nil {
		return fmt.Errorf("failed to connect to Dynatrace at %s: %w", baseURL, err)
	}
	body, err := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if err != nil {
		return fmt.Errorf("failed to read validate response body: %w", err)
	}

	switch res.StatusCode {
	case http.StatusOK, http.StatusAccepted:
		return nil
	case http.StatusUnauthorized:
		return fmt.Errorf("invalid or expired Bearer token (HTTP 401)")
	case http.StatusForbidden:
		return fmt.Errorf("token lacks required scopes — ensure storage:logs:read, storage:spans:read, storage:metrics:read are granted (HTTP 403): %s", string(body))
	default:
		return fmt.Errorf("Dynatrace API returned unexpected status %d: %s", res.StatusCode, string(body))
	}
}

// ValidateConfig implements the core.Integration interface. Called automatically
// by core.CreateIntegrationConfig() before saving credentials.
func (m Dynatrace) ValidateConfig(securityContext *security.SecurityContext, integrationConfig []core.IntegrationConfigValue, accountId string) []error {
	apiToken := ""
	baseURL := ""

	for _, config := range integrationConfig {
		switch config.Name {
		case DynatraceConfigApiToken:
			apiToken = config.Value
			if config.IsEncrypted {
				var err error
				apiToken, err = common.Decrypt(config.Value)
				if err != nil {
					return []error{fmt.Errorf("dynatrace config validation failed: %w", err)}
				}
			}
		case DynatraceConfigBaseUrl:
			baseURL = config.Value
		}
	}

	if IsViaForager(integrationConfig) {
		// Through the proxy agent the save path's agent-side test checks
		// Dynatrace; this process must not dial it. Shape checks only.
		if apiToken == "" {
			return []error{errors.New("dynatrace config validation failed: api_token must not be empty")}
		}
		if u, err := url.Parse(dynatraceForagerBaseURL(baseURL)); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return []error{errors.New("dynatrace config validation failed: base_url must be an http(s) URL with a host")}
		}
		return nil
	}

	if err := m.ValidateDynatraceConfig(apiToken, baseURL); err != nil {
		return []error{fmt.Errorf("dynatrace config validation failed: %w", err)}
	}
	return nil
}

// GetDynatraceConfigs retrieves and decrypts the stored Dynatrace credentials
// for an account. Through the proxy agent the config carries its transport.
func GetDynatraceConfigs(sc *security.RequestContext, accountId string) (DynatraceConfig, error) {
	dynatraceIntegrations, err := core.ListIntegrationConfigs(sc, accountId, IntegrationDynatrace)
	if err != nil {
		return DynatraceConfig{}, fmt.Errorf("failed to list dynatrace integration configs: %w", err)
	}
	if len(dynatraceIntegrations) == 0 {
		return DynatraceConfig{}, fmt.Errorf("dynatrace integration not found for account: %s", accountId)
	}

	dynatraceIntegration := dynatraceIntegrations[0]
	cfg, err := dynatraceConfigFromValues(dynatraceIntegration.Configs)
	if err != nil || !cfg.ViaForager {
		return cfg, err
	}
	if cfg.Transport, err = ForagerTransportFor("dynatrace", dynatraceIntegration.Id, dynatraceIntegration.Configs, accountId, dynatraceForagerBaseURL(cfg.BaseURL)); err != nil {
		return DynatraceConfig{}, err
	}
	return cfg, nil
}

func dynatraceConfigFromValues(values []core.IntegrationConfigValue) (DynatraceConfig, error) {
	cfg := DynatraceConfig{ViaForager: IsViaForager(values)}
	for _, config := range values {
		switch config.Name {
		case DynatraceConfigApiToken:
			cfg.APIToken = config.Value
			if config.IsEncrypted {
				var decErr error
				cfg.APIToken, decErr = common.Decrypt(config.Value)
				if decErr != nil {
					return DynatraceConfig{}, fmt.Errorf("failed to decrypt dynatrace api token: %w", decErr)
				}
			}
		case DynatraceConfigBaseUrl:
			cfg.BaseURL = config.Value
		}
	}
	return cfg, nil
}
