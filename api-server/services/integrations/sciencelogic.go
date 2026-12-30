package integrations

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"nudgebee/services/common"
	"nudgebee/services/integrations/core"
	"nudgebee/services/integrations/sl1client"
	"nudgebee/services/security"
)

func init() {
	core.RegisterIntegration(ScienceLogic{})
	core.RegisterAutoGenHandler(SL1OrganizationsAutogenFunc, listSL1Organizations)
	core.RegisterAutoGenHandler(SL1ClustersAutogenFunc, listSL1Clusters)
}

const (
	IntegrationScienceLogic = "sciencelogic"

	SL1URLKey            = "sl1_url"
	SL1AuthTypeKey       = "auth_type"
	SL1UsernameKey       = "username"
	SL1PasswordKey       = "password"
	SL1APIKeyKey         = "api_key"
	SL1TLSSkipVerifyKey  = "tls_skip_verify"
	SL1ConnectionModeKey = "connection_mode"
	SL1DatasourceKey     = "datasource_key"
	SL1OwnerAccountKey   = "owner_account_id"
	SL1OrgMappingKey     = "organization_account_mapping"

	SL1ConnectionModeDirect  = "direct"
	SL1ConnectionModeVMAgent = "vm_agent"
)

// ScienceLogic holds the credentials Nudgebee uses to read ScienceLogic SL1
// (Skylar One) performance data. Alerts arrive separately, through the
// sciencelogic_webhook integration.
//
// One SL1 serves a service provider's many customers (SL1 organizations), so one
// row is linked to the provider's own account (owner_account_id, which sees every
// organization) and to each customer account that opts in. A customer account
// sees only the organizations organization_account_mapping lists for it.
//
// It feeds the sl1_device_metrics auto-action and is a metrics provider. It is
// never chosen as an account's default on its own (explicitDefaultOnly in
// observability): an admin ticks its default flag, which, as for every
// integration, applies to every account selected in the form.
type ScienceLogic struct{}

func (m ScienceLogic) Name() string { return IntegrationScienceLogic }

func (m ScienceLogic) Category() core.IntegrationCategory {
	return core.IntegrationCategoryMetrics
}

func (m ScienceLogic) ConfigSchema() core.IntegrationSchema {
	return core.IntegrationSchema{
		Type:     core.ToolSchemaTypeObject,
		Required: []string{SL1URLKey},
		Testable: true,
		Properties: map[string]core.IntegrationSchemaProperty{
			core.IntegrationConfigName: {
				Type:        core.ToolSchemaTypeString,
				Description: "Name of ScienceLogic SL1 integration",
				Priority:    100,
			},
			core.AccountId: {
				Type:             core.ToolSchemaTypeArray,
				Description:      "Select Account",
				Default:          "",
				AutoGenerateFunc: "listAccounts",
				Priority:         95,
			},
			SL1OwnerAccountKey: {
				Type:             core.ToolSchemaTypeArray,
				DisplayName:      "Service provider account",
				Description:      "Your own account. It sees every SL1 organization. It must also be selected above.",
				Default:          "",
				AutoGenerateFunc: "listAccounts",
				SingleSelect:     true,
				Priority:         94,
			},
			SL1OrgMappingKey: {
				Type:        core.ToolSchemaTypeString,
				DisplayName: "Organization access",
				Description: "Which SL1 organizations each customer account may read, as JSON: " +
					`[{"account_id":"<account id>","organization_ids":["4"]}]. ` +
					"A linked account without an entry reads nothing. The service provider account reads every organization. " +
					`For a Kubernetes account, add "cluster_device_id" (the SL1 device id of its cluster) so its Kubernetes pages read SL1; ` +
					"the service provider account may have an entry with only that.",
				Default:  "",
				Priority: 93,
				// The form edits it as one card per selected account, with SL1's
				// organizations and clusters to pick from (sciencelogic_options.go).
				Widget:   "sl1_org_access",
				Advanced: true,
			},
			core.DefaultMetricsProvider: {
				Type:        core.ToolSchemaTypeBoolean,
				Description: "Make ScienceLogic SL1 the default metrics provider of the selected accounts",
				Default:     false,
			},
			SL1ConnectionModeKey: {
				Type:        core.ToolSchemaTypeString,
				Description: "How Nudgebee reaches SL1. Nudgebee calls the SL1 URL directly.",
				Default:     SL1ConnectionModeDirect,
				// The forager mode (SL1ConnectionModeVMAgent) is kept in code but not offered
				// until it has been tested end to end; add it back here to enable it.
				Enum:       []any{SL1ConnectionModeDirect},
				Priority:   92,
				IsTestable: true,
			},
			SL1URLKey: {
				Type:        core.ToolSchemaTypeString,
				DisplayName: "SL1 URL",
				Description: "Base URL of the SL1 system (e.g. https://sl1.example.com). Its REST API is served under /api.",
				Priority:    85,
				IsTestable:  true,
			},
			SL1AuthTypeKey: {
				Type:        core.ToolSchemaTypeString,
				DisplayName: "Authentication",
				Description: "A user and password, or an SL1 API key (Skylar One 12.5.20 and later, once an SL1 administrator enables API keys)",
				Default:     sl1client.AuthBasic,
				Enum:        []any{sl1client.AuthBasic, sl1client.AuthAPIKey},
				Priority:    82,
				IsTestable:  true,
			},
			SL1UsernameKey: {
				Type:        core.ToolSchemaTypeString,
				Description: "SL1 user. It needs read access to devices and their performance data in every organization whose alerts reach Nudgebee. A user that signs in only through SAML cannot use the SL1 API.",
				Priority:    80,
				IsTestable:  true,
				ShowWhen:    map[string]any{SL1AuthTypeKey: sl1client.AuthBasic},
			},
			SL1PasswordKey: {
				Type:        core.ToolSchemaTypeString,
				Description: "Password for that SL1 user",
				IsEncrypted: true,
				Priority:    78,
				IsTestable:  true,
				ShowWhen:    map[string]any{SL1AuthTypeKey: sl1client.AuthBasic},
			},
			SL1APIKeyKey: {
				Type:        core.ToolSchemaTypeString,
				DisplayName: "API key",
				Description: "The JWT token SL1 shows once when the API key is created (it starts with eyJ), not the Key ID. Give the key the API Read-Only User policy and an expiration that suits: SL1 deletes a key when it expires.",
				IsEncrypted: true,
				Priority:    76,
				IsTestable:  true,
				ShowWhen:    map[string]any{SL1AuthTypeKey: sl1client.AuthAPIKey},
			},
			SL1TLSSkipVerifyKey: {
				Type:        core.ToolSchemaTypeBoolean,
				Description: "Skip TLS certificate verification (for an SL1 on a self-signed certificate)",
				Default:     false,
				Priority:    30,
				IsTestable:  true,
			},
			SL1DatasourceKey: {
				Type:        core.ToolSchemaTypeString,
				Description: "Forager datasource id",
				Hidden:      true,
				Priority:    10,
			},
		},
	}
}

// ValidateConfig runs on save and on Test, with decrypted values. It checks the
// configuration's shape and never calls SL1, so Save does not wait on a slow SL1;
// TestConnection is the live probe.
func (m ScienceLogic) ValidateConfig(_ *security.SecurityContext, config []core.IntegrationConfigValue, _ string) []error {
	values := sl1ValueMap(config)

	var errs []error
	switch values[SL1AuthTypeKey] {
	case "", sl1client.AuthBasic:
		if strings.TrimSpace(values[SL1UsernameKey]) == "" {
			errs = append(errs, fmt.Errorf("%s is required", SL1UsernameKey))
		}
		if values[SL1PasswordKey] == "" {
			errs = append(errs, fmt.Errorf("%s is required", SL1PasswordKey))
		}
	case sl1client.AuthAPIKey:
		if err := checkSL1APIKey(sl1APIKey(values), sl1Now()); err != nil {
			errs = append(errs, err)
		}
	default:
		errs = append(errs, fmt.Errorf("%s must be %s or %s", SL1AuthTypeKey, sl1client.AuthBasic, sl1client.AuthAPIKey))
	}

	owner := strings.TrimSpace(values[SL1OwnerAccountKey])
	if owner != "" && !sl1UUID.MatchString(owner) {
		errs = append(errs, fmt.Errorf("%s must be an account id", SL1OwnerAccountKey))
	}
	if owner == "" && values[SL1ConnectionModeKey] == SL1ConnectionModeVMAgent {
		errs = append(errs, fmt.Errorf("%s is required through a forager: requests go through that account's forager", SL1OwnerAccountKey))
	}
	entries, err := ParseSL1OrgMapping(values[SL1OrgMappingKey])
	if err != nil {
		errs = append(errs, err)
	}
	for i, e := range entries {
		if len(e.OrganizationIDs) == 0 && !strings.EqualFold(e.AccountID, owner) {
			errs = append(errs, fmt.Errorf("%s entry %d: organization_ids is empty; only the service provider account may name just a cluster", SL1OrgMappingKey, i+1))
		}
	}

	rawURL := strings.TrimSpace(values[SL1URLKey])
	if _, err := sl1client.ParseBaseURL(rawURL); err != nil {
		errs = append(errs, fmt.Errorf("%s %w", SL1URLKey, err))
		return errs
	}
	// A forager-reached SL1 sits on a private address, so neither the egress check
	// nor a probe from here can run; the forager reaches it (as for Orion).
	if values[SL1ConnectionModeKey] == SL1ConnectionModeVMAgent {
		return errs
	}
	if err := validateEgressURL(rawURL); err != nil {
		errs = append(errs, fmt.Errorf("%s %w", SL1URLKey, err))
	}
	return errs
}

// TestConnection probes SL1 with the saved credentials. The Test button, the
// integration diagnosis and the provider-status check run it after ValidateConfig
// passes; without it the diagnosis reports that SL1 has no connection test.
func (m ScienceLogic) TestConnection(_ *security.RequestContext, config []core.IntegrationConfigValue, _ string) error {
	values := sl1ValueMap(config)
	// A forager-reached SL1 sits on a private address this server cannot reach.
	if values[SL1ConnectionModeKey] == SL1ConnectionModeVMAgent {
		return nil
	}
	return probeSL1Cached(NewSL1Config("validate", values))
}

// ConnectionNotes warns before an API key expires: SL1 deletes it then, and every
// query and alert card fails with 401 until a new key is saved.
func (m ScienceLogic) ConnectionNotes(_ *security.RequestContext, config []core.IntegrationConfigValue, _ string) []string {
	values := sl1ValueMap(config)
	if values[SL1AuthTypeKey] != sl1client.AuthAPIKey {
		return nil
	}
	exp, ok := sl1KeyExpiry(sl1APIKey(values))
	now := sl1Now()
	if !ok || exp.Sub(now) > sl1KeyExpiryNotice {
		return nil
	}
	when := common.PresentationTime(exp)
	if !now.Before(exp) {
		return []string{fmt.Sprintf("The SL1 API key expired on %s. Create a new key in SL1 and save it here.", when)}
	}
	return []string{fmt.Sprintf("The SL1 API key expires on %s. Create a new key in SL1 and save it here before then.", when)}
}

const sl1KeyExpiryNotice = 7 * 24 * time.Hour

var sl1Now = time.Now

// sl1APIKey is the key as sent: a pasted "Bearer " prefix is dropped, since the
// client adds its own.
func sl1APIKey(values map[string]string) string {
	key := strings.TrimSpace(values[SL1APIKeyKey])
	if len(key) > 7 && strings.EqualFold(key[:7], "bearer ") {
		key = strings.TrimSpace(key[7:])
	}
	return key
}

// checkSL1APIKey catches the two pastes that can only fail: SL1's numeric Key ID
// instead of the JWT, and a JWT whose expiry has passed. Anything else is left to
// the live probe, which is the only judge of whether SL1 accepts it.
func checkSL1APIKey(key string, now time.Time) error {
	switch {
	case key == "":
		return fmt.Errorf("%s is required", SL1APIKeyKey)
	case sl1Digits.MatchString(key):
		return fmt.Errorf("%s looks like the key's numeric Key ID; paste the JWT token SL1 showed when the key was created (it starts with eyJ)", SL1APIKeyKey)
	}
	if exp, ok := sl1KeyExpiry(key); ok && !now.Before(exp) {
		return fmt.Errorf("%s expired on %s; SL1 deletes expired keys, so create a new one", SL1APIKeyKey, common.PresentationTime(exp))
	}
	return nil
}

// sl1KeyExpiry reads the exp claim of a JWT-shaped key without verifying it: it
// only decides what to tell the admin, never whether a request is allowed.
func sl1KeyExpiry(key string) (time.Time, bool) {
	parts := strings.Split(key, ".")
	if len(parts) != 3 {
		return time.Time{}, false
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return time.Time{}, false
	}
	var claims struct {
		Exp *float64 `json:"exp"`
	}
	// Past 9999-12-31 it is no expiry a person set, and int64 would overflow.
	if json.Unmarshal(payload, &claims) != nil || claims.Exp == nil || *claims.Exp <= 0 || *claims.Exp > 253402300799 {
		return time.Time{}, false
	}
	return time.Unix(int64(*claims.Exp), 0), true
}

func sl1ValueMap(config []core.IntegrationConfigValue) map[string]string {
	values := make(map[string]string, len(config))
	for _, c := range config {
		values[c.Name] = c.Value
	}
	return values
}

// SL1OrgEntry lists the SL1 organizations one linked account may read and, for a
// Kubernetes account, the SL1 device of its cluster.
type SL1OrgEntry struct {
	AccountID       string   `json:"account_id"`
	OrganizationIDs []string `json:"organization_ids"`
	ClusterDeviceID string   `json:"cluster_device_id,omitempty"`
}

const sl1MaxOrgsPerAccount = 50

var (
	sl1UUID   = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	sl1Digits = regexp.MustCompile(`^[0-9]+$`)
)

// ParseSL1OrgMapping reads organization_account_mapping. It checks shape only:
// whether an account is linked is decided when a query runs, so an entry for an
// account that is later unlinked simply stops applying.
func ParseSL1OrgMapping(raw string) ([]SL1OrgEntry, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	var entries []SL1OrgEntry
	if err := json.Unmarshal([]byte(raw), &entries); err != nil {
		return nil, fmt.Errorf(`%s must be a JSON list like [{"account_id":"<account id>","organization_ids":["4"]}]`, SL1OrgMappingKey)
	}
	seen := map[string]bool{}
	for i, e := range entries {
		e.AccountID = strings.TrimSpace(e.AccountID)
		if !sl1UUID.MatchString(e.AccountID) {
			return nil, fmt.Errorf("%s entry %d: account_id must be an account id", SL1OrgMappingKey, i+1)
		}
		if seen[strings.ToLower(e.AccountID)] {
			return nil, fmt.Errorf("%s lists account %s twice", SL1OrgMappingKey, e.AccountID)
		}
		seen[strings.ToLower(e.AccountID)] = true
		e.ClusterDeviceID = strings.TrimSpace(e.ClusterDeviceID)
		if e.ClusterDeviceID != "" && !sl1Digits.MatchString(e.ClusterDeviceID) {
			return nil, fmt.Errorf("%s entry %d: cluster_device_id %q is not an SL1 device number", SL1OrgMappingKey, i+1, e.ClusterDeviceID)
		}
		// An entry that only names a cluster is the service provider account's,
		// which reads every organization; any other account without organizations
		// is refused when it queries.
		if len(e.OrganizationIDs) == 0 && e.ClusterDeviceID == "" {
			return nil, fmt.Errorf("%s entry %d: organization_ids is empty", SL1OrgMappingKey, i+1)
		}
		if len(e.OrganizationIDs) > sl1MaxOrgsPerAccount {
			return nil, fmt.Errorf("%s entry %d: at most %d organizations per account", SL1OrgMappingKey, i+1, sl1MaxOrgsPerAccount)
		}
		for j, id := range e.OrganizationIDs {
			id = strings.TrimSpace(id)
			if !sl1Digits.MatchString(id) {
				return nil, fmt.Errorf("%s entry %d: organization id %q is not an SL1 organization number", SL1OrgMappingKey, i+1, id)
			}
			e.OrganizationIDs[j] = id
		}
		entries[i] = e
	}
	return entries, nil
}

// NewSL1Config builds a client config from stored (decrypted) values. The forager
// transport is attached by the caller, which knows the owner account.
func NewSL1Config(key string, values map[string]string) sl1client.Config {
	auth := values[SL1AuthTypeKey]
	if auth == "" {
		auth = sl1client.AuthBasic
	}
	return sl1client.Config{
		Key:           key,
		BaseURL:       strings.TrimSpace(values[SL1URLKey]),
		AuthType:      auth,
		Username:      strings.TrimSpace(values[SL1UsernameKey]),
		Password:      values[SL1PasswordKey],
		APIKey:        sl1APIKey(values),
		TLSSkipVerify: values[SL1TLSSkipVerifyKey] == "true",
		ViaForager:    values[SL1ConnectionModeKey] == SL1ConnectionModeVMAgent,
	}
}

const sl1ProbeCacheTTL = 60 * time.Second

var (
	sl1ProbeMu    sync.Mutex
	sl1ProbeOK    = map[string]time.Time{}
	sl1ProbeTimer = time.Now
)

// probeSL1Cached probes once per distinct config per minute. Only successes are
// cached: a fix to the URL or credentials is a different config anyway.
func probeSL1Cached(cfg sl1client.Config) error {
	key := sl1ConfigFingerprint(cfg)
	now := sl1ProbeTimer()
	sl1ProbeMu.Lock()
	if at, ok := sl1ProbeOK[key]; ok && now.Sub(at) < sl1ProbeCacheTTL {
		sl1ProbeMu.Unlock()
		return nil
	}
	sl1ProbeMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := probeSL1(ctx, cfg); err != nil {
		return err
	}
	sl1ProbeMu.Lock()
	sl1ProbeOK[key] = now
	for k, at := range sl1ProbeOK {
		if now.Sub(at) >= sl1ProbeCacheTTL {
			delete(sl1ProbeOK, k)
		}
	}
	sl1ProbeMu.Unlock()
	return nil
}

// probeSL1 is indirected for tests.
var probeSL1 = func(ctx context.Context, cfg sl1client.Config) error { return cfg.Probe(ctx) }

// sl1ConfigFingerprint hashes everything that decides the probe's outcome, so the
// cache never holds a secret in clear.
func sl1ConfigFingerprint(cfg sl1client.Config) string {
	parts := []string{cfg.BaseURL, cfg.AuthType, cfg.Username, cfg.Password, cfg.APIKey, fmt.Sprint(cfg.TLSSkipVerify)}
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:])
}
