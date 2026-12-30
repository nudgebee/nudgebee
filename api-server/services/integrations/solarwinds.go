package integrations

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"nudgebee/services/common"
	"nudgebee/services/integrations/core"
	"nudgebee/services/security"
	"time"
)

// solarWindsDefaultGETTimeout bounds context-less SolarWinds GETs so a
// non-responsive API can't hang the caller indefinitely.
const solarWindsDefaultGETTimeout = 30 * time.Second

const (
	SolarWindsConfigAPIToken   = "api_token"
	SolarWindsConfigDataCenter = "data_center"
	SolarWindsDataCenterNA01   = "na-01"
	SolarWindsDataCenterNA02   = "na-02"
	SolarWindsDataCenterEU01   = "eu-01"
	SolarWindsDataCenterAP01   = "ap-01"
	IntegrationSolarWinds      = "solarwinds"
)

func init() {
	core.RegisterIntegration(SolarWinds{})
	// SolarWinds has no URL field: the base is the data center's REST API.
	core.RegisterForagerAuthType(IntegrationSolarWinds, core.ForagerAuthEntry{
		BaseURL:     solarWindsForagerBaseURL,
		BaseURLKeys: []string{SolarWindsConfigDataCenter},
		AuthTypes:   map[string]core.ForagerAuth{"": {Type: "bearer", TokenKey: SolarWindsConfigAPIToken}},
		// What the direct-mode validation checks, so an Ingestion token is refused too.
		Probe: &core.ForagerProbe{Path: "/v1/metrics?pageSize=1"},
	})
}

type SolarWinds struct{}

// solarWindsForagerBaseURL is the proxy agent's datasource base URL: the data
// center's REST API that every request is built against.
func solarWindsForagerBaseURL(values map[string]string) (string, error) {
	dataCenter := values[SolarWindsConfigDataCenter]
	if dataCenter == "" {
		dataCenter = SolarWindsDataCenterNA01 // as GetSolarWindsConfigs defaults it
	}
	if !isValidSolarWindsDataCenter(dataCenter) {
		return "", fmt.Errorf("invalid data center %q, must be one of: na-01, na-02, eu-01, ap-01", dataCenter)
	}
	return SolarWindsAPIBaseURL(dataCenter), nil
}

func (m SolarWinds) Name() string {
	return IntegrationSolarWinds
}

func (m SolarWinds) Category() core.IntegrationCategory {
	return core.IntegrationCategoryObservabilityPlatform
}

func (m SolarWinds) ConfigSchema() core.IntegrationSchema {
	return core.IntegrationSchema{
		Type:     core.ToolSchemaTypeObject,
		Testable: true,
		Required: []string{SolarWindsConfigAPIToken, SolarWindsConfigDataCenter},
		Properties: map[string]core.IntegrationSchemaProperty{
			core.IntegrationConfigName: {
				Type:             core.ToolSchemaTypeString,
				Description:      "Name for SolarWinds Integration",
				Default:          "",
				AutoGenerateFunc: "",
				Priority:         100,
			},
			core.AccountId: {
				Type:             core.ToolSchemaTypeArray,
				Description:      "Select Accounts",
				Default:          nil,
				AutoGenerateFunc: "listAccounts",
				Priority:         95,
			},
			SolarWindsConfigAPIToken: {
				Type:        core.ToolSchemaTypeString,
				Description: "SolarWinds API Access Token (from Settings > API Tokens)",
				IsEncrypted: true,
				Priority:    90,
				IsTestable:  true,
			},
			SolarWindsConfigDataCenter: {
				Type:        core.ToolSchemaTypeString,
				Description: "SolarWinds Data Center Region",
				Enum:        []any{SolarWindsDataCenterNA01, SolarWindsDataCenterNA02, SolarWindsDataCenterEU01, SolarWindsDataCenterAP01},
				Default:     SolarWindsDataCenterNA01,
				Priority:    85,
				IsTestable:  true,
			},
			core.DefaultLogProvider: {
				Type:             core.ToolSchemaTypeBoolean,
				Description:      "Make SolarWinds default Log Provider",
				Default:          false,
				AutoGenerateFunc: "",
				Priority:         30,
			},
			// No DefaultTraceProvider: SolarWinds exposes only per-operation trace
			// aggregates, not individual spans, so the Traces tab cannot list
			// anything for it. Re-add once the Traces view can handle that.
			core.DefaultMetricsProvider: {
				Type:             core.ToolSchemaTypeBoolean,
				Description:      "Make SolarWinds default Metric Provider",
				Default:          false,
				AutoGenerateFunc: "",
				Priority:         24,
			},
			ConnectionModeKey: connectionModeProperty("SolarWinds"),
		},
	}
}

func (m SolarWinds) ValidateConfig(secCtx *security.SecurityContext, integrationConfig []core.IntegrationConfigValue, accountId string) []error {
	apiToken := ""
	dataCenter := SolarWindsDataCenterNA01

	for _, config := range integrationConfig {
		switch config.Name {
		case SolarWindsConfigAPIToken:
			apiToken = config.Value
			if config.IsEncrypted {
				var err error
				apiToken, err = common.Decrypt(config.Value)
				if err != nil {
					return []error{fmt.Errorf("solarwinds config validation failed: %w", err)}
				}
			}
		case SolarWindsConfigDataCenter:
			dataCenter = config.Value
		}
	}

	if IsViaForager(integrationConfig) {
		// Through the proxy agent the save path's agent-side test probes
		// SolarWinds; this process must not dial it.
		if err := checkSolarWindsConfig(apiToken, dataCenter); err != nil {
			return []error{fmt.Errorf("solarwinds config validation failed: %w", err)}
		}
		return nil
	}
	if err := ValidateSolarWindsConfig(apiToken, dataCenter); err != nil {
		return []error{fmt.Errorf("solarwinds config validation failed: %w", err)}
	}
	return nil
}

// checkSolarWindsConfig checks the config's shape without calling SolarWinds.
func checkSolarWindsConfig(apiToken, dataCenter string) error {
	if apiToken == "" {
		return errors.New("api token must not be empty")
	}
	if !isValidSolarWindsDataCenter(dataCenter) {
		return fmt.Errorf("invalid data center %q, must be one of: na-01, na-02, eu-01, ap-01", dataCenter)
	}
	return nil
}

// ValidateSolarWindsConfig tests the API token against the metrics list endpoint.
// A 200 response confirms the token is valid and has API Access (not just Ingestion) permissions.
func ValidateSolarWindsConfig(apiToken, dataCenter string) error {
	if err := checkSolarWindsConfig(apiToken, dataCenter); err != nil {
		return err
	}

	baseURL := SolarWindsAPIBaseURL(dataCenter)
	_, statusCode, err := DoSolarWindsGET(SolarWindsAuth{Token: apiToken}, baseURL, "/v1/metrics", map[string]string{"pageSize": "1"})
	if err != nil {
		return fmt.Errorf("failed to connect to SolarWinds API: %w", err)
	}
	switch statusCode {
	case http.StatusOK:
		return nil
	case http.StatusUnauthorized:
		return errors.New("invalid credentials: unauthorized (401)")
	case http.StatusForbidden:
		return errors.New("insufficient permissions (403): use an API Access token, not an Ingestion token")
	default:
		return fmt.Errorf("unexpected response from SolarWinds API: HTTP %d", statusCode)
	}
}

// SolarWindsAuth authenticates one integration's SolarWinds REST calls: its
// API token, sent as a bearer, or — through the proxy agent — the agent's
// transport, which applies the token itself, so none is sent from here.
type SolarWindsAuth struct {
	Token string

	// ViaForager records connection_mode=vm_agent. Transport is that path;
	// without one a request is refused, never dialled directly.
	ViaForager bool
	Transport  http.RoundTripper
	// integrationID scopes OrgKey when there is no token to scope it by.
	integrationID string
}

// OrgKey identifies the SolarWinds organisation this auth reaches, for
// per-organisation caches: the token, or through the proxy agent the
// integration. Callers hash it rather than keep it.
func (a SolarWindsAuth) OrgKey() string {
	if a.ViaForager {
		return "forager:" + a.integrationID
	}
	return a.Token
}

// GetSolarWindsConfigs retrieves and decrypts the SolarWinds configuration for an account.
// Returns (auth, dataCenter, error).
func GetSolarWindsConfigs(sc *security.RequestContext, accountId string) (SolarWindsAuth, string, error) {
	apiToken := ""
	dataCenter := SolarWindsDataCenterNA01

	swIntegrations, err := core.ListIntegrationConfigs(sc, accountId, IntegrationSolarWinds)
	if err != nil {
		return SolarWindsAuth{}, dataCenter, fmt.Errorf("failed to list SolarWinds integration configs: %w", err)
	}
	if len(swIntegrations) == 0 {
		return SolarWindsAuth{}, dataCenter, fmt.Errorf("solarWinds integration not found for account: %s", accountId)
	}

	// Use the first configured integration, consistent with other provider GetXxxConfigs functions
	// (e.g. GetNewRelicConfigs, GetDatadogConfigs). Accounts typically configure one instance.
	swIntegration := swIntegrations[0]
	for _, config := range swIntegration.Configs {
		switch config.Name {
		case SolarWindsConfigAPIToken:
			apiToken = config.Value
			if config.IsEncrypted {
				var err error
				apiToken, err = common.Decrypt(config.Value)
				if err != nil {
					return SolarWindsAuth{}, dataCenter, fmt.Errorf("failed to decrypt SolarWinds API token: %w", err)
				}
			}
		case SolarWindsConfigDataCenter:
			dataCenter = config.Value
		}
	}

	auth := SolarWindsAuth{Token: apiToken, ViaForager: IsViaForager(swIntegration.Configs), integrationID: swIntegration.Id}
	if auth.ViaForager {
		if auth.Transport, err = ForagerTransportFor("solarwinds", swIntegration.Id, swIntegration.Configs, accountId, SolarWindsAPIBaseURL(dataCenter)); err != nil {
			return SolarWindsAuth{}, dataCenter, err
		}
	}
	return auth, dataCenter, nil
}

// SolarWindsAPIBaseURL returns the base REST API URL for the given data center.
// e.g. "https://api.ap-01.cloud.solarwinds.com"
func SolarWindsAPIBaseURL(dataCenter string) string {
	return fmt.Sprintf("https://api.%s.cloud.solarwinds.com", dataCenter)
}

// DoSolarWindsGET performs an authenticated GET request to the SolarWinds REST API.
// Returns (body, httpStatusCode, error).
func DoSolarWindsGET(auth SolarWindsAuth, baseURL, path string, params map[string]string) ([]byte, int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), solarWindsDefaultGETTimeout)
	defer cancel()
	return DoSolarWindsGETWithContext(ctx, auth, baseURL, path, params)
}

// DoSolarWindsGETWithContext is DoSolarWindsGET with caller-supplied context, so
// a cancelled/timed-out request aborts the in-flight HTTP call instead of running
// to completion. DoSolarWindsGET remains as a context.Background() wrapper for
// callers without a request context.
func DoSolarWindsGETWithContext(ctx context.Context, auth SolarWindsAuth, baseURL, path string, params map[string]string) ([]byte, int, error) {
	url := baseURL + path
	headers := map[string]string{"Accept": "application/json"}
	if !auth.ViaForager {
		// Through the proxy agent the agent applies its own token.
		headers["Authorization"] = "Bearer " + auth.Token
	}
	clientOpts, err := foragerHTTPOptions(auth.ViaForager, auth.Transport, false)
	if err != nil {
		return nil, 0, err
	}
	resp, err := common.HttpGet(url, append([]common.HttpOption{common.HttpWithHeaders(headers), common.HttpWithQueryParams(params),
		common.HttpWithContext(ctx)}, clientOpts...)...)
	if err != nil {
		return nil, 0, fmt.Errorf("request to SolarWinds API failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, resp.StatusCode, fmt.Errorf("failed to read SolarWinds response body: %w", err)
	}
	return body, resp.StatusCode, nil
}

func isValidSolarWindsDataCenter(dc string) bool {
	switch dc {
	case SolarWindsDataCenterNA01, SolarWindsDataCenterNA02, SolarWindsDataCenterEU01, SolarWindsDataCenterAP01:
		return true
	}
	return false
}
