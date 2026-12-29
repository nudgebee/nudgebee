package integrations

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	neturl "net/url"
	"nudgebee/services/common"
	"nudgebee/services/integrations/core"
	"nudgebee/services/security"
	"slices"
	"strings"
	"time"
)

// Accepted values of the "trace_schema" config property: which of the three
// mutually incompatible trace layouts an ES cluster stores. They share no field
// names, so the reader is declared here rather than guessed from the index name.
//
// observability.ESTraceSchema is the typed form these map onto and holds the
// per-layout documentation; it cannot be referenced from this package because
// observability imports integrations, not the other way round.
// TestIntegrationSchemaMatchesESTraceSchemas guards the two against drift.
const (
	ESTraceSchemaDataPrepper = "data_prepper"
	ESTraceSchemaOtelNative  = "otel_native"
	ESTraceSchemaElasticAPM  = "elastic_apm"

	// ESTraceSchemaDefault is the layout assumed for an integration saved before
	// the property existed. Data Prepper was the only layout the reader defaulted
	// to, so this preserves that behaviour.
	ESTraceSchemaDefault = ESTraceSchemaDataPrepper
)

// ESTraceSchemas is the accepted set, for the schema enum and ValidateConfig.
var ESTraceSchemas = []string{ESTraceSchemaDataPrepper, ESTraceSchemaOtelNative, ESTraceSchemaElasticAPM}

func init() {
	// Register under "es:user" so that when the UI creates an ES integration
	// with source="user", it resolves to this full schema (with URL, auth, etc.)
	// instead of the minimal ElasticsearchAgent schema.
	// No plain RegisterIntegration call — that key ("es") belongs to ElasticsearchAgent.
	core.RegisterIntegrationWithSource("ES", "user", Elasticsearch{})
}

type Elasticsearch struct {
}

func (m Elasticsearch) Name() string {
	return "ES"
}

func (m Elasticsearch) Category() core.IntegrationCategory {
	return core.IntegrationCategoryLog
}

func (m Elasticsearch) ConfigSchema() core.IntegrationSchema {
	return core.IntegrationSchema{
		Type:     core.ToolSchemaTypeObject,
		Required: []string{"url", "auth_type"},
		Testable: true,
		Properties: map[string]core.IntegrationSchemaProperty{
			"url": {
				Type:        core.ToolSchemaTypeString,
				Description: "Base URL of the Elasticsearch/OpenSearch endpoint (e.g., https://my-domain.us-east-1.es.amazonaws.com)",
				Priority:    85,
				IsTestable:  true,
			},
			"kibana_url": {
				Type: core.ToolSchemaTypeString,
				// Rendered as a caption under the field (DynamicForm renders
				// `description` below the input), so it explains why the field
				// exists rather than just restating its name.
				Description: "Base URL of Kibana, e.g. https://my-kibana:5601. " +
					"Needed only to import Kibana alerting rules as event rules — Kibana runs on its own host and port, " +
					"so it cannot be derived from the Elasticsearch URL above. " +
					"The same credentials are reused (Kibana authenticates through Elasticsearch), but the role must also grant " +
					"Kibana privileges — e.g. feature_stackAlerts.read on kibana-.kibana — or rule import fails with 403. " +
					"Leave blank to skip rule import; logs, metrics and traces are unaffected.",
				Default:  "",
				Priority: 84,
			},
			"auth_type": {
				Type:        core.ToolSchemaTypeString,
				Description: "Authentication method",
				Default:     "basic",
				Enum:        []any{"basic", "cognito", "api_key", "bearer_token"},
				Priority:    90,
				IsTestable:  true,
			},
			"username": {
				Type:         core.ToolSchemaTypeString,
				Description:  "Username for basic auth or Cognito User Pool",
				ShowWhen:     map[string]any{"auth_type": []any{"basic", "cognito"}},
				RequiredWhen: map[string]any{"auth_type": []any{"basic", "cognito"}},
				Priority:     80,
				IsTestable:   true,
			},
			"password": {
				Type:         core.ToolSchemaTypeString,
				Description:  "Password for basic auth or Cognito User Pool",
				IsEncrypted:  true,
				ShowWhen:     map[string]any{"auth_type": []any{"basic", "cognito"}},
				RequiredWhen: map[string]any{"auth_type": []any{"basic", "cognito"}},
				Priority:     78,
				IsTestable:   true,
			},
			"api_key": {
				Type:         core.ToolSchemaTypeString,
				Description:  "Elasticsearch API key (Base64-encoded id:api_key)",
				IsEncrypted:  true,
				ShowWhen:     map[string]any{"auth_type": "api_key"},
				RequiredWhen: map[string]any{"auth_type": "api_key"},
				Priority:     76,
				IsTestable:   true,
			},
			"bearer_token": {
				Type:         core.ToolSchemaTypeString,
				Description:  "OAuth2 or service-account bearer token",
				IsEncrypted:  true,
				ShowWhen:     map[string]any{"auth_type": "bearer_token"},
				RequiredWhen: map[string]any{"auth_type": "bearer_token"},
				Priority:     74,
				IsTestable:   true,
			},
			"region": {
				Type:        core.ToolSchemaTypeString,
				Description: "AWS region (e.g., us-east-1)",
				ShowWhen:    map[string]any{"auth_type": "cognito"},
				Priority:    72,
				IsTestable:  true,
			},
			"user_pool_id": {
				Type:        core.ToolSchemaTypeString,
				Description: "Cognito User Pool ID (e.g., us-east-1_xxxxxx)",
				ShowWhen:    map[string]any{"auth_type": "cognito"},
				Priority:    68,
				IsTestable:  true,
			},
			"identity_pool_id": {
				Type:        core.ToolSchemaTypeString,
				Description: "Cognito Identity Pool ID (e.g., us-east-1:xxxxx-xxxx-xxx)",
				ShowWhen:    map[string]any{"auth_type": "cognito"},
				Priority:    66,
				IsTestable:  true,
			},
			"app_client_id": {
				Type:        core.ToolSchemaTypeString,
				Description: "Cognito App Client ID",
				ShowWhen:    map[string]any{"auth_type": "cognito"},
				Priority:    64,
				IsTestable:  true,
			},
			core.IntegrationConfigName: {
				Type:             core.ToolSchemaTypeString,
				Description:      "Name of Elasticsearch integration",
				Default:          "",
				AutoGenerateFunc: "",
				Priority:         100,
			},
			ConnectionModeKey: connectionModeProperty("Elasticsearch"),
			core.AccountId: {
				Type:             core.ToolSchemaTypeArray,
				Description:      "Select Account",
				Default:          "",
				AutoGenerateFunc: "listAccounts",
				Priority:         95,
			},
			core.DefaultLogProvider: {
				Type:             core.ToolSchemaTypeBoolean,
				Description:      "Make Elasticsearch default Logs Provider",
				Default:          false,
				AutoGenerateFunc: "",
				Priority:         30,
			},
			"log_index": {
				Type:        core.ToolSchemaTypeString,
				Description: "Index pattern or exact name, e.g. logs-* or logs-generic.otel-default.",
				ShowWhen:    map[string]any{core.DefaultLogProvider: true},
				Priority:    29,
			},
			core.DefaultMetricsProvider: {
				Type:             core.ToolSchemaTypeBoolean,
				Description:      "Make Elasticsearch default Metrics Provider",
				Default:          false,
				AutoGenerateFunc: "",
				Priority:         25,
			},
			"metrics_index": {
				Type:        core.ToolSchemaTypeString,
				Description: "Index pattern or exact name, e.g. metrics-* or metrics-kubeletstatsreceiver.otel-default. Leave blank to use metrics-*.",
				ShowWhen:    map[string]any{core.DefaultMetricsProvider: true},
				Priority:    24,
			},
			core.DefaultTraceProvider: {
				Type:             core.ToolSchemaTypeBoolean,
				Description:      "Make Elasticsearch default Traces Provider",
				Default:          false,
				AutoGenerateFunc: "",
				Priority:         20,
			},
			"trace_index": {
				Type: core.ToolSchemaTypeString,
				Description: "Index pattern or exact name holding the spans, e.g. traces-apm* (Elastic APM), " +
					"traces-generic.otel-default (OTel native) or otel-v1-apm-span-* (Data Prepper). " +
					"Must match the Trace Schema below. Leave blank to use that schema's default.",
				ShowWhen: map[string]any{core.DefaultTraceProvider: true},
				Priority: 19,
			},
			// The three trace layouts share no field names, so the reader cannot be
			// inferred from the index name — traces-apm* in particular used to be
			// misread as OTel-native. Declared rather than detected; see
			// observability/es_trace_schema.go.
			"trace_schema": {
				Type: core.ToolSchemaTypeString,
				Description: "Which trace layout this cluster stores. Elastic APM = traces-apm* written by APM Server. " +
					"OTel native = traces-*.otel data streams written by the OpenTelemetry Collector. " +
					"Data Prepper = otel-v1-apm-span-*.",
				Default:  ESTraceSchemaDefault,
				Enum:     []any{ESTraceSchemaDataPrepper, ESTraceSchemaOtelNative, ESTraceSchemaElasticAPM},
				ShowWhen: map[string]any{core.DefaultTraceProvider: true},
				Priority: 18,
			},
			"es_tls_skip_verify": {
				Type:        core.ToolSchemaTypeBoolean,
				Description: "Skip TLS certificate verification (only for self-signed Elasticsearch/OpenSearch deployments — leaves credentials vulnerable to MITM)",
				Default:     false,
				Priority:    15,
			},
			// Advanced Settings: per-account log/metrics/trace index overrides for one
			// shared ES endpoint. Stored as a JSON array of {account_id, log_index,
			// metrics_index, trace_index}; shape-validated in ValidateConfig. Hidden
			// because the UI renders it via dedicated Per-Account Index cards, not the
			// generic dynamic form.
			"index_account_mapping": {
				Type:        core.ToolSchemaTypeString,
				Description: "JSON array of per-account index overrides",
				Default:     "",
				Hidden:      true,
			},
		},
	}
}

func (m Elasticsearch) ValidateConfig(sc *security.SecurityContext, config []core.IntegrationConfigValue, accountId string) []error {
	configMap := make(map[string]string)
	for _, c := range config {
		configMap[c.Name] = c.Value
	}

	rawURL := strings.TrimSpace(configMap["url"])
	esURL := normalizeElasticsearchURL(rawURL)

	authType := strings.TrimSpace(configMap["auth_type"])
	if authType == "" {
		authType = "basic"
	}

	var errs []error
	if esURL == "" {
		errs = append(errs, fmt.Errorf("url is required"))
	} else if !strings.HasPrefix(esURL, "http://") && !strings.HasPrefix(esURL, "https://") {
		errs = append(errs, fmt.Errorf("url must start with http:// or https:// (got %q)", esURL))
	} else if hasURLPath(rawURL) {
		errs = append(errs, fmt.Errorf("url must be the base URL only — remove the path after the host (use %q, not %q)", esURL, rawURL))
	}

	switch authType {
	case "basic":
		if configMap["username"] == "" {
			errs = append(errs, fmt.Errorf("username is required for basic auth"))
		}
		if configMap["password"] == "" {
			errs = append(errs, fmt.Errorf("password is required for basic auth"))
		}
	case "cognito":
		if configMap["username"] == "" {
			errs = append(errs, fmt.Errorf("username is required for cognito auth"))
		}
		if configMap["password"] == "" {
			errs = append(errs, fmt.Errorf("password is required for cognito auth"))
		}
		if configMap["region"] == "" {
			errs = append(errs, fmt.Errorf("region is required for cognito auth"))
		}
		if configMap["user_pool_id"] == "" {
			errs = append(errs, fmt.Errorf("user_pool_id is required for cognito auth"))
		}
		if configMap["identity_pool_id"] == "" {
			errs = append(errs, fmt.Errorf("identity_pool_id is required for cognito auth"))
		}
		if configMap["app_client_id"] == "" {
			errs = append(errs, fmt.Errorf("app_client_id is required for cognito auth"))
		}
	case "api_key":
		if configMap["api_key"] == "" {
			errs = append(errs, fmt.Errorf("api_key is required for api_key auth"))
		}
	case "bearer_token":
		if configMap["bearer_token"] == "" {
			errs = append(errs, fmt.Errorf("bearer_token is required for bearer_token auth"))
		}
	default:
		errs = append(errs, fmt.Errorf("auth_type must be one of basic, cognito, api_key, bearer_token (got %q)", authType))
	}

	// There is no generic server-side enum validator, so membership is checked by
	// hand as auth_type is above. Blank is accepted: an integration saved before
	// this property existed carries no value and resolves to ESTraceSchemaDefault.
	// An unrecognised value must be rejected here rather than reaching dispatch,
	// which would otherwise fall back to a layout the operator did not choose and
	// return zero hits with no explanation.
	if schema := strings.TrimSpace(configMap["trace_schema"]); schema != "" && !slices.Contains(ESTraceSchemas, schema) {
		errs = append(errs, fmt.Errorf("trace_schema must be one of %s (got %q)",
			strings.Join(ESTraceSchemas, ", "), schema))
	}

	// Advanced Settings: per-account index mapping (optional). Validate only the
	// shape — a JSON array whose entries each carry an account_id. Blank index
	// strings and unknown account ids are tolerated (resolution falls back to the
	// top-level index), mirroring the lenient webhook account_mapping contract.
	// trace_schema rides in the same blob and gets the same treatment as above:
	// blank falls back, but a value present and wrong is an error.
	if raw := strings.TrimSpace(configMap["index_account_mapping"]); raw != "" {
		var rows []struct {
			AccountId   string `json:"account_id"`
			TraceSchema string `json:"trace_schema"`
		}
		if err := json.Unmarshal([]byte(raw), &rows); err != nil {
			errs = append(errs, fmt.Errorf("index_account_mapping must be a JSON array: %w", err))
		} else {
			for i, r := range rows {
				if strings.TrimSpace(r.AccountId) == "" {
					errs = append(errs, fmt.Errorf("index_account_mapping[%d] is missing account_id", i))
				}
				if s := strings.TrimSpace(r.TraceSchema); s != "" && !slices.Contains(ESTraceSchemas, s) {
					errs = append(errs, fmt.Errorf("index_account_mapping[%d] trace_schema must be one of %s (got %q)",
						i, strings.Join(ESTraceSchemas, ", "), s))
				}
			}
		}
	}

	if len(errs) > 0 {
		return errs
	}

	if IsViaForager(config) {
		// Through the proxy agent the save path's agent-side test probes the
		// cluster; this process must not dial it. Cognito signs each request
		// on our side, which the agent cannot do.
		if authType == "cognito" {
			return []error{fmt.Errorf("cognito auth cannot be used through the proxy agent; use basic, api_key or bearer_token")}
		}
		return nil
	}

	// Cognito auth requires AWS SDK flow; skip connection test here
	if authType == "cognito" {
		return nil
	}

	// Build auth header based on auth type (values are already decrypted by the framework)
	var authHeader string
	switch authType {
	case "basic":
		authHeader = "Basic " + base64.StdEncoding.EncodeToString([]byte(configMap["username"]+":"+configMap["password"]))
	case "api_key":
		authHeader = "ApiKey " + configMap["api_key"]
	case "bearer_token":
		authHeader = "Bearer " + configMap["bearer_token"]
	}

	httpOpts := []common.HttpOption{
		common.HttpWithHeaders(map[string]string{
			"Authorization": authHeader,
			"Accept":        "application/json",
		}),
		common.HttpWithTimeout(15 * time.Second),
	}
	if strings.EqualFold(strings.TrimSpace(configMap["es_tls_skip_verify"]), "true") {
		httpOpts = append(httpOpts, common.HttpWithInsecureSkipVerify())
	}
	resp, err := common.HttpGet(fmt.Sprintf("%s/_cluster/health", esURL), httpOpts...)
	if err != nil {
		return []error{fmt.Errorf("failed to connect to Elasticsearch at %s: %w", esURL, err)}
	}
	defer func() { _ = resp.Body.Close() }()

	switch resp.StatusCode {
	case http.StatusOK:
		return nil
	case http.StatusUnauthorized:
		return []error{fmt.Errorf("invalid Elasticsearch credentials (HTTP 401)")}
	case http.StatusForbidden:
		return []error{fmt.Errorf("insufficient permissions for Elasticsearch (HTTP 403)")}
	case http.StatusNotFound:
		return []error{fmt.Errorf("Elasticsearch /_cluster/health not found at %s — check url", esURL)}
	default:
		return []error{fmt.Errorf("Elasticsearch returned unexpected status: HTTP %d", resp.StatusCode)}
	}
}

// normalizeElasticsearchURL trims whitespace and strips any path/query/fragment
// so users can paste the URL they have open in the browser (e.g.
// https://my-domain.us-east-1.es.amazonaws.com/_dashboards/app/home).
func normalizeElasticsearchURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	parsed, err := neturl.Parse(raw)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return strings.TrimRight(raw, "/")
	}
	return parsed.Scheme + "://" + parsed.Host
}
