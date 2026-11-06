package integrations

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"
	"time"

	"nudgebee/services/integrations/core"
	"nudgebee/services/integrations/sl1client"
	"nudgebee/services/security"
)

func init() {
	core.RegisterIntegration(ScienceLogic{})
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

	SL1ConnectionModeDirect  = "direct"
	SL1ConnectionModeVMAgent = "vm_agent"
)

// ScienceLogic holds the credentials Nudgebee uses to read ScienceLogic SL1
// (Skylar One) performance data. Alerts arrive separately, through the
// sciencelogic_webhook integration.
//
// It is in the metrics category but is not yet a selectable metrics provider: it
// declares no DefaultMetricsProvider and observability has no metrics source for
// it, so provider resolution never picks it. Today it feeds the sl1_device_metrics
// auto-action, which attaches the alerting device's recent metrics to an SL1 alert.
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
			SL1ConnectionModeKey: {
				Type: core.ToolSchemaTypeString,
				Description: "How Nudgebee reaches SL1: directly, or (beta) through a forager in your network. " +
					"Through a forager the request goes through the forager of the account this integration is linked to.",
				Default:    SL1ConnectionModeDirect,
				Enum:       []any{SL1ConnectionModeDirect, SL1ConnectionModeVMAgent},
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
				Description: "A user and password, or an SL1 API key (SL1 12.x and later)",
				Default:     sl1client.AuthBasic,
				Enum:        []any{sl1client.AuthBasic, sl1client.AuthAPIKey},
				Priority:    82,
				IsTestable:  true,
			},
			SL1UsernameKey: {
				Type:        core.ToolSchemaTypeString,
				Description: "SL1 user. It needs read access to devices and their performance data in every organization whose alerts reach Nudgebee.",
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
				Description: "SL1 API key, sent as a Bearer token",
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

// ValidateConfig runs on save and on Test, with decrypted values. The save path
// calls it once per linked account, so a successful probe is remembered briefly.
func (m ScienceLogic) ValidateConfig(_ *security.SecurityContext, config []core.IntegrationConfigValue, _ string) []error {
	values := make(map[string]string, len(config))
	for _, c := range config {
		values[c.Name] = c.Value
	}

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
		if strings.TrimSpace(values[SL1APIKeyKey]) == "" {
			errs = append(errs, fmt.Errorf("%s is required", SL1APIKeyKey))
		}
	default:
		errs = append(errs, fmt.Errorf("%s must be %s or %s", SL1AuthTypeKey, sl1client.AuthBasic, sl1client.AuthAPIKey))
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
	if len(errs) > 0 {
		return errs
	}
	if err := probeSL1Cached(NewSL1Config("validate", values)); err != nil {
		return []error{err}
	}
	return nil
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
		APIKey:        strings.TrimSpace(values[SL1APIKeyKey]),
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
