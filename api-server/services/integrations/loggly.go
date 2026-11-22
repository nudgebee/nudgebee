package integrations

import (
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"nudgebee/services/common"
	"nudgebee/services/integrations/core"
	"nudgebee/services/security"
)

var logglySubdomainRegex = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9-]*[a-zA-Z0-9])?$`)

const (
	LogglySubdomain = "subdomain"
	LogglyApiToken  = "api_token"
)

func init() {
	core.RegisterIntegration(Loggly{})
	// Loggly has no URL field: the base is https://{subdomain}.loggly.com.
	core.RegisterForagerAuthType(IntegrationLoggly, core.ForagerAuthEntry{
		BaseURL:     logglyForagerBaseURL,
		BaseURLKeys: []string{LogglySubdomain},
		AuthTypes:   map[string]core.ForagerAuth{"": {Type: "bearer", TokenKey: LogglyApiToken}},
		Probe:       &core.ForagerProbe{Path: "/apiv2/fields"},
	})
}

const IntegrationLoggly = "loggly"

// logglyForagerBaseURL is the proxy agent's datasource base URL: the
// Loggly.BaseURL every request is built against.
func logglyForagerBaseURL(values map[string]string) (string, error) {
	subdomain := values[LogglySubdomain]
	if !logglySubdomainRegex.MatchString(subdomain) {
		return "", fmt.Errorf("subdomain must be the Loggly subdomain prefix only (e.g. 'mycompany')")
	}
	return Loggly{}.BaseURL(LogglyConfig{Subdomain: subdomain}), nil
}

type LogglyConfig struct {
	Subdomain string `json:"subdomain"`
	ApiToken  string `json:"api_token"`

	// ViaForager records connection_mode=vm_agent: Loggly is reached through
	// the account's proxy agent, which applies the token. Transport is that
	// path; without one the config refuses to connect.
	ViaForager bool              `json:"-"`
	Transport  http.RoundTripper `json:"-"`
}

// HTTPOptions are the client options every Loggly request uses.
func (c LogglyConfig) HTTPOptions() ([]common.HttpOption, error) {
	return foragerHTTPOptions(c.ViaForager, c.Transport, false)
}

// Headers are the headers every Loggly API request sends. Through the proxy
// agent no token is added: the agent applies its own.
func (c LogglyConfig) Headers() map[string]string {
	h := map[string]string{"Content-Type": "application/json", "Accept": "application/json"}
	if !c.ViaForager {
		h["Authorization"] = fmt.Sprintf("Bearer %s", c.ApiToken)
	}
	return h
}

type Loggly struct {
}

func (m Loggly) Name() string {
	return IntegrationLoggly
}

func (m Loggly) Category() core.IntegrationCategory {
	return core.IntegrationCategoryObservabilityPlatform
}

func (m Loggly) BaseURL(config LogglyConfig) string {
	return fmt.Sprintf("https://%s.loggly.com", config.Subdomain)

}

type LogglyLogRequestBody struct {
}

type LogglyLogRequestParam struct {
	Query string `json:"q"`
	From  string `json:"from"`
	Until string `json:"until"`
	Size  int    `json:"size"`
}

func (m Loggly) ConfigSchema() core.IntegrationSchema {
	return core.IntegrationSchema{
		Type:     core.ToolSchemaTypeObject,
		Testable: true,
		Required: []string{LogglySubdomain, LogglyApiToken},
		Properties: map[string]core.IntegrationSchemaProperty{
			core.IntegrationConfigName: {
				Type:        core.ToolSchemaTypeString,
				Description: "Name for this Loggly integration (e.g. 'Loggly — Production').",
				Default:     "",
				Priority:    100,
			},
			LogglySubdomain: {
				Type:        core.ToolSchemaTypeString,
				Description: "Your Loggly subdomain — the prefix in https://{subdomain}.loggly.com. Find it in the URL when you log in to Loggly.",
				Priority:    90,
			},
			LogglyApiToken: {
				Type:        core.ToolSchemaTypeString,
				Description: "Loggly API token with read access to events. Create one in Loggly under Account Settings → API Tokens. Customer tokens from Source Setup only send logs and will not work here.",
				IsEncrypted: true,
				Priority:    80,
			},
			core.AccountId: {
				Type:             core.ToolSchemaTypeArray,
				Description:      "Nudgebee accounts that should use this Loggly connection for log queries.",
				Default:          nil,
				AutoGenerateFunc: "listAccounts",
				Priority:         70,
			},
			core.DefaultLogProvider: {
				Type:        core.ToolSchemaTypeBoolean,
				Description: "Make Loggly the default log provider for the selected accounts.",
				Default:     false,
				Priority:    60,
			},
			ConnectionModeKey: connectionModeProperty("Loggly"),
		},
	}
}

func (m *Loggly) ValidateLogglyConfig(cfg LogglyConfig) error {
	if cfg.Subdomain == "" {
		return fmt.Errorf("subdomain must not be empty")
	}
	if !logglySubdomainRegex.MatchString(cfg.Subdomain) {
		return fmt.Errorf("subdomain must be the prefix only (e.g. 'mycompany'), not a URL or domain")
	}
	if cfg.ApiToken == "" {
		return fmt.Errorf("api token must not be empty")
	}
	if cfg.ViaForager {
		// Through the proxy agent the save path's agent-side test probes
		// Loggly; this process must not dial it.
		return nil
	}

	resp, err := common.HttpGet(
		fmt.Sprintf("%s/apiv2/events/iterate", m.BaseURL(cfg)),
		common.HttpWithHeaders(map[string]string{
			"Authorization": fmt.Sprintf("Bearer %s", cfg.ApiToken),
			"Accept":        "application/json",
		}),
		common.HttpWithQueryParams(map[string]string{"q": "*", "from": "-1h", "until": "now", "size": "1"}),
	)
	if err != nil {
		return fmt.Errorf("failed to connect to Loggly API: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	switch resp.StatusCode {
	case http.StatusOK:
		if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "application/json") {
			return fmt.Errorf("Loggly API returned non-JSON response — verify subdomain and token")
		}
		return nil
	case http.StatusUnauthorized:
		return fmt.Errorf("invalid Loggly API token (HTTP 401)")
	case http.StatusForbidden:
		return fmt.Errorf("insufficient permissions for Loggly API (HTTP 403)")
	default:
		return fmt.Errorf("Loggly API returned unexpected status: HTTP %d", resp.StatusCode)
	}
}

func GetLogglyConfigs(sc *security.RequestContext, accountId string) (LogglyConfig, error) {
	subdomain := ""
	apiToken := ""

	logglyIntegrations, err := core.ListIntegrationConfigs(sc, accountId, IntegrationLoggly)
	if err != nil {
		return LogglyConfig{}, fmt.Errorf("failed to list loggly integration configs: %w", err)
	}
	if len(logglyIntegrations) == 0 {
		return LogglyConfig{}, fmt.Errorf("loggly integration not found for account: %s", accountId)
	}
	logglyIntegration := logglyIntegrations[0]
	for _, config := range logglyIntegration.Configs {
		switch config.Name {
		case LogglySubdomain:
			subdomain = config.Value
		case LogglyApiToken:
			apiToken = config.Value
			if config.IsEncrypted {
				var decErr error
				apiToken, decErr = common.Decrypt(config.Value)
				if decErr != nil {
					return LogglyConfig{}, fmt.Errorf("failed to decrypt loggly api token: %w", decErr)
				}
			}
		}

	}
	logglyConfig := LogglyConfig{
		Subdomain:  subdomain,
		ApiToken:   apiToken,
		ViaForager: IsViaForager(logglyIntegration.Configs),
	}
	if logglyConfig.ViaForager {
		if logglyConfig.Transport, err = ForagerTransportFor("loggly", logglyIntegration.Id, logglyIntegration.Configs, accountId, Loggly{}.BaseURL(logglyConfig)); err != nil {
			return LogglyConfig{}, err
		}
	}

	return logglyConfig, nil
}

func (m Loggly) ValidateConfig(sc *security.SecurityContext, config []core.IntegrationConfigValue, accountId string) []error {
	var errors []error
	cfg := LogglyConfig{ViaForager: IsViaForager(config)}
	for _, c := range config {
		switch c.Name {
		case LogglySubdomain:
			cfg.Subdomain = c.Value
		case LogglyApiToken:
			cfg.ApiToken = c.Value
		}
	}

	if err := m.ValidateLogglyConfig(cfg); err != nil {
		errors = append(errors, fmt.Errorf("loggly config validation failed: %w", err))
	}
	return errors
}
