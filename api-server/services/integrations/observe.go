package integrations

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"nudgebee/services/common"
	"nudgebee/services/integrations/core"
	"nudgebee/services/security"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	ObserveConfigUserEmail    = "user_email"
	ObserveConfigUserPassword = "user_password"
	ObserveApiToken           = "api_token"
	ObserveConfigCustomerID   = "customer_id"
	ObserveConfigLogDatasetID = "log_dataset_id"
	ObserveConfigDomain       = "domain"
)

// Observe auth_type values.
const (
	observeAuthAPIToken      = "api_token"
	observeAuthEmailPassword = "email_password"
)

func init() {
	core.RegisterIntegration(Observe{})
	// The forager applies an API token as Observe's two-part bearer. A login
	// (email/password) is a step it cannot run: that datasource holds no
	// credentials, and the server logs in through it and sends the
	// short-lived access key on each request (the login-flow hybrid).
	tokenAuth := core.ForagerAuth{Type: "custom_header", Header: "Authorization",
		Prefix: "Bearer {" + ObserveConfigCustomerID + "} ", TokenKey: ObserveApiToken}
	probed := tokenAuth
	// :first — log_dataset_id may be a comma-separated list; any one proves the token.
	probed.Probe = &core.ForagerProbe{Path: "/v1/dataset/{" + ObserveConfigLogDatasetID + ":first}"}
	// No auth_type saved: the API token when one is set, else a login — what
	// the runtime does. No probe: with no token there is nothing to prove.
	optional := tokenAuth
	optional.Optional = true
	core.RegisterForagerAuthType(IntegrationObserve, core.ForagerAuthEntry{
		BaseURL:     observeForagerBaseURL,
		BaseURLKeys: []string{ObserveConfigCustomerID, ObserveConfigDomain},
		AuthTypeKey: core.AuthType,
		AuthTypes: map[string]core.ForagerAuth{
			"":                       optional,
			observeAuthAPIToken:      probed,
			observeAuthEmailPassword: {ClientAuth: true},
		},
	})
}

const IntegrationObserve = "observe"

var (
	observeCustomerIDPattern = regexp.MustCompile(`^[A-Za-z0-9-]+$`)
	observeDomainPattern     = regexp.MustCompile(`^[A-Za-z0-9-]+(\.[A-Za-z0-9-]+)*$`)
)

// observeForagerBaseURL is the proxy agent datasource's base URL, the one
// BaseURL builds runtime URLs from. Both parts must be plain host labels so
// the URL's host is the Observe tenant's and nothing else.
func observeForagerBaseURL(values map[string]string) (string, error) {
	customerID, domain := values[ObserveConfigCustomerID], values[ObserveConfigDomain]
	if customerID == "" || domain == "" {
		return "", fmt.Errorf("%s and %s are required", ObserveConfigCustomerID, ObserveConfigDomain)
	}
	if !observeCustomerIDPattern.MatchString(customerID) {
		return "", fmt.Errorf("%s may only hold letters, digits and hyphens", ObserveConfigCustomerID)
	}
	if !observeDomainPattern.MatchString(domain) {
		return "", fmt.Errorf("%s is not a valid Observe domain", ObserveConfigDomain)
	}
	return Observe{}.BaseURL(ObserveConfig{CustomerID: customerID, Domain: domain}), nil
}

type ObserveConfig struct {
	UserEmail    string `json:"user_email"`
	UserPassword string `json:"user_password"`
	CustomerID   string `json:"customer_id"`
	LogDatasetID string `json:"log_dataset_id"`
	ApiToken     string `json:"api_token"`
	Domain       string `json:"domain"`
	// AuthType is the saved auth_type. Only the proxy agent mode honours it
	// (usesAPIToken); directly, a set API token wins as it always has.
	AuthType string `json:"auth_type"`

	// ViaForager records connection_mode=vm_agent: Observe is reached through
	// the account's proxy agent. Transport is that path; without one the
	// config refuses to connect.
	ViaForager bool              `json:"-"`
	Transport  http.RoundTripper `json:"-"`
	// TokenCacheScope keys the login access-key cache by account and
	// datasource; empty disables the cache.
	TokenCacheScope string `json:"-"`
}

// usesAPIToken reports whether requests authenticate with the API token
// rather than a login. Through the proxy agent the saved auth_type decides
// (the agent's datasource is built from it); an empty one, and direct mode,
// keep the old rule: the API token when one is set.
func (c ObserveConfig) usesAPIToken() bool {
	if c.ViaForager {
		switch strings.ToLower(strings.TrimSpace(c.AuthType)) {
		case observeAuthAPIToken:
			return true
		case observeAuthEmailPassword:
			return false
		}
	}
	return c.ApiToken != ""
}

// HTTPOptions are the client options every Observe request uses.
func (c ObserveConfig) HTTPOptions() ([]common.HttpOption, error) {
	return foragerHTTPOptions(c.ViaForager, c.Transport, false)
}

func observeBearer(cfg ObserveConfig, token string) string {
	return fmt.Sprintf("Bearer %s %s", cfg.CustomerID, token)
}

type Observe struct {
}

func (m Observe) Name() string {
	return IntegrationObserve
}

func (m Observe) Category() core.IntegrationCategory {
	return core.IntegrationCategoryObservabilityPlatform
}

func (m Observe) BaseURL(config ObserveConfig) string {
	return fmt.Sprintf("https://%s.%s.com", config.CustomerID, config.Domain)
}

type TokenResponse struct {
	Token string `json:"access_key"`
	OK    bool   `json:"ok"`
}

type ObserveInput struct {
	InputName string `json:"inputName"`
	DatasetId string `json:"datasetId"`
}

type ObserveStage struct {
	Input    []ObserveInput `json:"input"`
	StageID  string         `json:"stageID"`
	Pipeline string         `json:"pipeline"`
}

type ObserveQuery struct {
	OutputStage string         `json:"outputStage"`
	Stages      []ObserveStage `json:"stages"`
}

type ObserveLogApiRequest struct {
	Query    ObserveQuery `json:"query"`
	RowCount string       `json:"rowCount"`
}

type ObserveLoginRequest struct {
	UserEmail    string `json:"user_email"`
	UserPassword string `json:"user_password"`
	TokenName    string `json:"tokenName"`
}

func (m Observe) ConfigSchema() core.IntegrationSchema {
	return core.IntegrationSchema{
		Type:     core.ToolSchemaTypeObject,
		Testable: true,
		Required: []string{ObserveConfigCustomerID, ObserveConfigLogDatasetID},
		Properties: map[string]core.IntegrationSchemaProperty{
			ObserveApiToken: {
				Type:        core.ToolSchemaTypeString,
				Description: "Observe Api Token",
				IsEncrypted: true,
				IsTestable:  true,
				RequiredWhen: map[string]any{
					core.AuthType: []string{ObserveApiToken},
				},
				Priority: 72,
			},
			ObserveConfigUserEmail: {
				Type:        core.ToolSchemaTypeString,
				Description: "Observe User Email",
				IsTestable:  true,
				RequiredWhen: map[string]any{
					core.AuthType: []string{"email_password"},
				},
				Priority: 70,
			},
			ObserveConfigUserPassword: {
				Type:        core.ToolSchemaTypeString,
				Description: "Observe User Password",
				IsEncrypted: true,
				IsTestable:  true,
				RequiredWhen: map[string]any{
					core.AuthType: []string{"email_password"},
				},
				Priority: 69,
			},
			ObserveConfigCustomerID: {
				Type:        core.ToolSchemaTypeString,
				Description: "Observe Customer ID",
				Priority:    85,
				IsTestable:  true,
			},
			ObserveConfigLogDatasetID: {
				Type:        core.ToolSchemaTypeString,
				Description: "Observe Log Dataset ID",
				Priority:    50,
			},
			core.AccountId: {
				Type:             core.ToolSchemaTypeArray,
				Description:      "Select Account",
				Default:          "",
				AutoGenerateFunc: "listAccounts",
				Priority:         95,
			},
			core.DefaultLogProvider: {
				Type:             core.ToolSchemaTypeBoolean,
				Description:      "Make Observe Default Log Provider",
				Default:          false,
				AutoGenerateFunc: "",
				Priority:         15,
			},
			core.IntegrationConfigName: {
				Type:             core.ToolSchemaTypeString,
				Description:      "Name To Observe Integration",
				Default:          "",
				AutoGenerateFunc: "",
				Priority:         100,
			},
			core.AuthType: {
				Type:        core.ToolSchemaTypeString,
				Description: "Select Authentication Type",
				Enum:        []any{"api_token", "email_password"},
				Priority:    90,
				IsTestable:  true,
			},
			ConnectionModeKey: connectionModeProperty("Observe"),
			ObserveConfigDomain: {
				Type:        core.ToolSchemaTypeString,
				Description: "Observe Domain (e.g. observeinc)",
				Enum:        []any{"ap-1.observeinc", "au-1.observeinc", "ca-1.observeinc", "eu-1.observeinc", "observeinc"},
				Priority:    84,
				Default:     "observeinc",
				IsTestable:  true,
			},
		},
	}
}

func (m *Observe) TestAuthToken(cfg ObserveConfig) error {
	executeQueryURL := fmt.Sprintf("%s/v1/meta/export/query", m.BaseURL(cfg))
	logApiRequest := ObserveLogApiRequest{
		Query: ObserveQuery{
			OutputStage: "output_stage",
			Stages: []ObserveStage{
				{
					Input: []ObserveInput{
						{
							InputName: "main",
							DatasetId: cfg.LogDatasetID,
						},
					},
					StageID:  "output_stage",
					Pipeline: "",
				},
			},
		},
		RowCount: "10",
	}
	params := map[string]string{
		"startTime": time.Now().UTC().Add(-time.Hour).Format(time.RFC3339),
		"endTime":   time.Now().UTC().Format(time.RFC3339)}
	headers := map[string]string{
		"Content-Type": "application/json",
		"Accept":       "application/x-ndjson",
	}
	res, err := m.Do(cfg, http.MethodPost, executeQueryURL, headers, params, logApiRequest)
	if err != nil {
		return fmt.Errorf("failed to create execute query request: %w", err)
	}
	defer func() {
		if res != nil && res.Body != nil {
			if err := res.Body.Close(); err != nil {
				fmt.Printf("error closing response body: %v\n", err)
			}
		}
	}()

	body, err := io.ReadAll(res.Body)
	if err != nil {
		return fmt.Errorf("failed to read response body: %w", err)
	}

	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("execute query failed: status=%d body=%s", res.StatusCode, string(body))
	}
	return nil
}

func (m *Observe) ValidateObserveConfig(cfg ObserveConfig) error {
	if (cfg.UserEmail == "" || cfg.UserPassword == "") && cfg.ApiToken == "" {
		return errors.New("(email and password) or API token must not be empty")
	}
	if cfg.ViaForager {
		return validateObserveViaForager(cfg)
	}
	if cfg.ApiToken != "" {
		return m.TestAuthToken(cfg)
	}

	loginURL := fmt.Sprintf("%s/auth/local/login", m.BaseURL(cfg))

	form := url.Values{}
	form.Set("email", cfg.UserEmail)
	form.Set("password", cfg.UserPassword)

	params := map[string]string{
		"email":    cfg.UserEmail,
		"password": cfg.UserPassword,
	}

	headers := map[string]string{
		"Content-Type": "application/json",
		"Accept":       "application/json",
	}

	res, err := common.HttpPost(loginURL, common.HttpWithHeaders(headers), common.HttpWithQueryParams(params))
	defer func() {
		if err := res.Body.Close(); err != nil {
			fmt.Printf("error closing response body: %v\n", err)
		}
	}()

	if err != nil {
		return fmt.Errorf("failed to create login request: %w", err)
	}
	body, err := io.ReadAll(res.Body)
	if err != nil {
		return fmt.Errorf("failed to read response body: %w", err)
	}
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("login failed: status=%d body=%s", res.StatusCode, string(body))
	}
	return nil
}

// validateObserveViaForager checks a proxy agent config's shape. Nothing is
// dialled: the save path's agent-side probe checks an API token, and a login
// can only run once the agent's datasource exists.
func validateObserveViaForager(cfg ObserveConfig) error {
	if _, err := observeForagerBaseURL(map[string]string{
		ObserveConfigCustomerID: cfg.CustomerID, ObserveConfigDomain: cfg.Domain,
	}); err != nil {
		return err
	}
	if cfg.usesAPIToken() {
		if cfg.ApiToken == "" {
			return fmt.Errorf("%s is required", ObserveApiToken)
		}
		return nil
	}
	if cfg.UserEmail == "" || cfg.UserPassword == "" {
		return fmt.Errorf("%s and %s are required", ObserveConfigUserEmail, ObserveConfigUserPassword)
	}
	return nil
}

// errObserveTokenAppliedByAgent: through the proxy agent the API token is
// sealed to the agent, which applies it; it never travels with a request.
var errObserveTokenAppliedByAgent = errors.New("observe: the proxy agent applies the API token; it is not sent with requests")

// GetToken returns the token requests authenticate with: the API token, or
// the access key of a (cached) login.
func (m *Observe) GetToken(cfg ObserveConfig) (string, error) {
	if (cfg.UserEmail == "" || cfg.UserPassword == "") && cfg.ApiToken == "" {
		return "", errors.New("email and password or api token must not be empty")
	}
	if cfg.usesAPIToken() {
		if cfg.ViaForager {
			return "", errObserveTokenAppliedByAgent
		}
		return cfg.ApiToken, nil
	}
	key := observeAccessKeyCacheKey(cfg)
	if tok, ok := cachedObserveAccessKey(key); ok {
		return tok, nil
	}
	tok, err := m.login(cfg)
	if err != nil {
		return "", err
	}
	storeObserveAccessKey(key, tok)
	return tok, nil
}

// login exchanges the email and password for an access key. Through the
// proxy agent the login request goes through it as well.
func (m *Observe) login(cfg ObserveConfig) (string, error) {
	if cfg.UserEmail == "" || cfg.UserPassword == "" {
		return "", fmt.Errorf("%s and %s are required to log in", ObserveConfigUserEmail, ObserveConfigUserPassword)
	}
	opts, err := cfg.HTTPOptions()
	if err != nil {
		return "", err
	}
	loginURL := fmt.Sprintf("%s/v1/login", m.BaseURL(cfg))

	LoginReq := ObserveLoginRequest{
		UserEmail:    cfg.UserEmail,
		UserPassword: cfg.UserPassword,
		TokenName:    "token_name",
	}

	res, err := common.HttpPost(loginURL, append(opts, common.HttpWithHeaders(map[string]string{
		"Content-Type": "application/json",
	}), common.HttpWithJsonBody(LoginReq))...)
	if err != nil {
		return "", fmt.Errorf("failed to execute login request: %w", err)
	}
	defer func() { _ = res.Body.Close() }()

	body, err := io.ReadAll(res.Body)
	if err != nil {
		return "", fmt.Errorf("failed to read response body: %w", err)
	}

	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("login failed: status=%d body=%s", res.StatusCode, string(body))
	}

	var tokenResp TokenResponse
	if err := json.Unmarshal(body, &tokenResp); err != nil {
		return "", fmt.Errorf("failed to parse token response: %w", err)
	}
	if tokenResp.Token == "" {
		return "", errors.New("empty token received from server")
	}

	return tokenResp.Token, nil
}

// Do sends one authenticated Observe API request (GET or POST; body is sent
// as JSON when non-nil). With an API token: directly, the token goes on the
// request; through the proxy agent nothing does — the agent applies it. With
// a login, the cached access key goes on the request (through the proxy agent
// too: that datasource holds no credentials); on a 401 the key is dropped and
// the request retried once after a fresh login.
func (m Observe) Do(cfg ObserveConfig, method, rawURL string, headers, params map[string]string, body any) (*http.Response, error) {
	opts, err := cfg.HTTPOptions()
	if err != nil {
		return nil, err
	}
	send := func(authorization string) (*http.Response, error) {
		h := make(map[string]string, len(headers)+1)
		maps.Copy(h, headers)
		if authorization != "" {
			h["Authorization"] = authorization
		}
		o := append(slices.Clone(opts), common.HttpWithHeaders(h))
		if params != nil {
			o = append(o, common.HttpWithQueryParams(params))
		}
		if body != nil {
			o = append(o, common.HttpWithJsonBody(body))
		}
		switch method {
		case http.MethodGet:
			return common.HttpGet(rawURL, o...)
		case http.MethodPost:
			return common.HttpPost(rawURL, o...)
		default:
			return nil, fmt.Errorf("observe: unsupported method %s", method)
		}
	}

	if cfg.usesAPIToken() {
		if cfg.ViaForager {
			return send("")
		}
		return send(observeBearer(cfg, cfg.ApiToken))
	}
	tok, err := m.GetToken(cfg)
	if err != nil {
		return nil, fmt.Errorf("observe login: %w", err)
	}
	resp, err := send(observeBearer(cfg, tok))
	if err != nil || resp.StatusCode != http.StatusUnauthorized {
		return resp, err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	invalidateObserveAccessKey(observeAccessKeyCacheKey(cfg), tok)
	if tok, err = m.GetToken(cfg); err != nil {
		return nil, fmt.Errorf("observe login: %w", err)
	}
	return send(observeBearer(cfg, tok))
}

// observeAccessKeyTTL bounds how long a login access key is reused: Observe's
// login reports no expiry. A key revoked sooner is dropped on its first 401.
const observeAccessKeyTTL = 30 * time.Minute

// observeAccessKeyRefreshSkew is how long before its expiry a cached key
// stops being reused, so it cannot lapse mid-request.
const observeAccessKeyRefreshSkew = 60 * time.Second

type observeAccessKey struct {
	value  string
	expiry time.Time
}

var (
	observeAccessKeyMu    sync.Mutex
	observeAccessKeyCache = map[string]observeAccessKey{}
)

// observeAccessKeyCacheKey is the cache key of cfg's login, or "" (no
// caching) without a scope. The scope is account and datasource, so two
// integrations never share a key; the password is hashed so a rotated one
// is never served a key minted from the old.
func observeAccessKeyCacheKey(cfg ObserveConfig) string {
	if cfg.TokenCacheScope == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(cfg.UserPassword))
	return strings.Join([]string{cfg.TokenCacheScope, Observe{}.BaseURL(cfg), cfg.UserEmail, hex.EncodeToString(sum[:])}, "|")
}

func cachedObserveAccessKey(key string) (string, bool) {
	if key == "" {
		return "", false
	}
	observeAccessKeyMu.Lock()
	defer observeAccessKeyMu.Unlock()
	k, ok := observeAccessKeyCache[key]
	if !ok || !time.Now().Add(observeAccessKeyRefreshSkew).Before(k.expiry) {
		return "", false
	}
	return k.value, true
}

func storeObserveAccessKey(key, value string) {
	if key == "" {
		return
	}
	observeAccessKeyMu.Lock()
	defer observeAccessKeyMu.Unlock()
	now := time.Now()
	// Keys of superseded credentials are never asked for again: drop what
	// has expired so the cache stays bounded by live integrations.
	for k, v := range observeAccessKeyCache {
		if !now.Before(v.expiry) {
			delete(observeAccessKeyCache, k)
		}
	}
	observeAccessKeyCache[key] = observeAccessKey{value: value, expiry: now.Add(observeAccessKeyTTL)}
}

// invalidateObserveAccessKey drops a rejected key, unless another request
// has already replaced it with a fresh one.
func invalidateObserveAccessKey(key, rejected string) {
	if key == "" {
		return
	}
	observeAccessKeyMu.Lock()
	defer observeAccessKeyMu.Unlock()
	if k, ok := observeAccessKeyCache[key]; ok && k.value == rejected {
		delete(observeAccessKeyCache, key)
	}
}

func GetObserveConfigs(sc *security.RequestContext, accountId string) (ObserveConfig, error) {
	userEmail := ""
	userPassword := ""
	customerID := ""
	apiToken := ""
	logDatasetID := ""
	domain := ""
	authType := ""

	observeIntegrations, err := core.ListIntegrationConfigs(sc, accountId, IntegrationObserve)
	if err != nil {
		return ObserveConfig{}, fmt.Errorf("failed to list observe integration configs: %w", err)
	}
	if len(observeIntegrations) == 0 {
		return ObserveConfig{}, fmt.Errorf("observe integration not found for account: %s", accountId)
	}
	observeIntegration := observeIntegrations[0]
	for _, config := range observeIntegration.Configs {
		switch config.Name {
		case ObserveConfigUserEmail:
			userEmail = config.Value
		case ObserveConfigUserPassword:
			userPassword = config.Value
			if userPassword != "" && config.IsEncrypted {
				var err error
				userPassword, err = common.Decrypt(config.Value)
				if err != nil {
					return ObserveConfig{}, fmt.Errorf("failed to decrypt observe app key: %w", err)
				}
			}
		case ObserveApiToken:
			apiToken = config.Value
			if apiToken != "" && config.IsEncrypted {
				var err error
				apiToken, err = common.Decrypt(config.Value)
				if err != nil {
					return ObserveConfig{}, fmt.Errorf("failed to decrypt observe app key: %w", err)
				}
			}
		case ObserveConfigCustomerID:
			customerID = config.Value
		case ObserveConfigLogDatasetID:
			logDatasetID = config.Value
		case ObserveConfigDomain:
			domain = config.Value
		case core.AuthType:
			authType = config.Value
		}
	}
	observeConfig := ObserveConfig{
		UserEmail:    userEmail,
		UserPassword: userPassword,
		CustomerID:   customerID,
		LogDatasetID: logDatasetID,
		ApiToken:     apiToken,
		Domain:       domain,
		AuthType:     authType,
		ViaForager:   IsViaForager(observeIntegration.Configs),
	}
	datasourceKey := observeIntegration.Id
	for _, v := range observeIntegration.Configs {
		if v.Name == "datasource_key" && strings.TrimSpace(v.Value) != "" {
			datasourceKey = strings.TrimSpace(v.Value)
		}
	}
	observeConfig.TokenCacheScope = accountId + "|" + datasourceKey
	if observeConfig.ViaForager {
		// The table's header rules follow the auth type in use: an API token
		// is applied by the agent (Authorization dropped on the way); a
		// login's short-lived access key travels with each request
		// (ClientAuth). With no auth type saved, the runtime's choice decides.
		effective := observeAuthEmailPassword
		if observeConfig.usesAPIToken() {
			effective = observeAuthAPIToken
		}
		values := append([]core.IntegrationConfigValue{{Name: core.AuthType, Value: effective}}, observeIntegration.Configs...)
		values = dedupeFirst(values)
		observeConfig.Transport, err = ForagerTransportFor(IntegrationObserve, observeIntegration.Id, values, accountId, Observe{}.BaseURL(observeConfig))
		if err != nil {
			return ObserveConfig{}, err
		}
	}

	return observeConfig, nil
}

func (m Observe) ValidateConfig(sc *security.SecurityContext, config []core.IntegrationConfigValue, accountId string) []error {
	var errors []error
	var err error
	cfg := ObserveConfig{ViaForager: IsViaForager(config)}
	for _, c := range config {
		switch c.Name {
		case ObserveConfigUserEmail:
			cfg.UserEmail = c.Value
		case ObserveConfigUserPassword:
			if c.Value != "" && c.IsEncrypted {
				cfg.UserPassword, err = common.Decrypt(c.Value)
				if err != nil {
					errors = append(errors, fmt.Errorf("failed to decrypt observe user password: %w", err))
				}

			} else {
				cfg.UserPassword = c.Value
			}
		case ObserveApiToken:
			if c.Value != "" && c.IsEncrypted {
				cfg.ApiToken, err = common.Decrypt(c.Value)
				if err != nil {
					errors = append(errors, fmt.Errorf("failed to decrypt observe api token: %w", err))
				}
			} else {
				cfg.ApiToken = c.Value
			}
		case ObserveConfigCustomerID:
			cfg.CustomerID = c.Value
		case ObserveConfigLogDatasetID:
			cfg.LogDatasetID = c.Value
		case ObserveConfigDomain:
			cfg.Domain = c.Value
		case core.AuthType:
			cfg.AuthType = c.Value
		}
	}

	if err := m.ValidateObserveConfig(cfg); err != nil {
		errors = append(errors, fmt.Errorf("observe config validation failed: %w", err))
	}
	return errors
}

func (m Observe) GetObservDataSetInfo(accountId string, dataSetId string) (map[string]any, error) {
	observe := Observe{}
	config, err := GetObserveConfigs(nil, accountId)
	if err != nil {
		return nil, fmt.Errorf("failed to get observe config: %w", err)
	}
	// curl https://OBSERVE_CUSTOMERID.observeinc.com/v1/dataset/40000068 \
	//--header 'Authorization: Bearer YOUR_SECRET_TOKEN'

	datasetURL := fmt.Sprintf("%s/v1/dataset/%s", observe.BaseURL(config), dataSetId)
	headers := map[string]string{
		"Content-Type": "application/json",
		"Accept":       "application/json",
	}
	res, err := observe.Do(config, http.MethodGet, datasetURL, headers, nil, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create dataset info request: %w", err)
	}
	defer func() { _ = res.Body.Close() }()

	body, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}

	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("dataset info request failed: status=%d body=%s", res.StatusCode, string(body))
	}
	var datasetInfo map[string]any
	if err := json.Unmarshal(body, &datasetInfo); err != nil {
		return nil, fmt.Errorf("failed to parse dataset info response: %w", err)
	}
	return datasetInfo, nil
}

// dedupeFirst keeps the first value of each name.
func dedupeFirst(values []core.IntegrationConfigValue) []core.IntegrationConfigValue {
	seen := map[string]bool{}
	out := values[:0:0]
	for _, v := range values {
		if !seen[v.Name] {
			seen[v.Name] = true
			out = append(out, v)
		}
	}
	return out
}
