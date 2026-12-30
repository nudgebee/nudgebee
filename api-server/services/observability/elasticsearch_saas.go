package observability

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"nudgebee/services/common"
	"nudgebee/services/integrations"
	"nudgebee/services/integrations/core"
	"nudgebee/services/security"
	"sort"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/cognitoidentity"
	"github.com/aws/aws-sdk-go-v2/service/cognitoidentityprovider"
	cidp "github.com/aws/aws-sdk-go-v2/service/cognitoidentityprovider/types"
)

type ElasticSaasSource struct{}

const (
	ElasticsearchUrl            = "url"
	ElasticsearchUsername       = "username"
	ElasticsearchPassword       = "password"
	ElasticsearchAuthType       = "auth_type"
	ElasticsearchRegion         = "region"
	ElasticsearchUserPoolId     = "user_pool_id"
	ElasticsearchIdentityPoolId = "identity_pool_id"
	ElasticsearchAppClientId    = "app_client_id"
	ElasticsearchApiKey         = "api_key"
	ElasticsearchBearerToken    = "bearer_token"
	ElasticsearchLogIndex       = "log_index"
	ElasticsearchMetricsIndex   = "metrics_index"
	ElasticsearchTraceIndex     = "trace_index"
	ElasticsearchTLSSkipVerify  = "es_tls_skip_verify"
	// ElasticsearchTraceSchema declares which of the three mutually incompatible
	// trace layouts the cluster stores, so the reader is chosen from config rather
	// than guessed from the index name. See es_trace_schema.go.
	ElasticsearchTraceSchema = "trace_schema"
	// ElasticsearchIndexAccountMapping is the "Advanced Settings" config value: a
	// JSON array of per-account index overrides. When a bound account has an entry,
	// its index wins over the top-level log_index / metrics_index / trace_index.
	ElasticsearchIndexAccountMapping = "index_account_mapping"
)

// esIndexOverride is one per-account row of the index_account_mapping blob.
// Empty fields fall back to the integration's top-level index.
type esIndexOverride struct {
	AccountId string `json:"account_id"`
	LogIndex  string `json:"log_index"`
	// TraceSchema is the declared trace layout for this account's trace index. It
	// travels with TraceIndex because the layout is a property of what that index
	// holds, so overriding one without the other would read the wrong schema.
	TraceSchema  string `json:"trace_schema"`
	MetricsIndex string `json:"metrics_index"`
	TraceIndex   string `json:"trace_index"`
}

// resolveESIndexOverride returns the per-account value for the given field
// ("logs" | "metrics" | "traces" | "trace_schema") from the index_account_mapping
// JSON blob, or "" when the blob is empty/malformed or has no (matching, non-empty)
// entry for the account. Tolerant by design: a bad blob must never break query
// resolution — the caller falls back to the top-level value on "".
//
// "trace_schema" is not an index; it rides in the same blob because the layout is a
// property of the account's trace index and the two must be overridden together.
func resolveESIndexOverride(mappingJSON, accountId, indexType string) string {
	mappingJSON = strings.TrimSpace(mappingJSON)
	if mappingJSON == "" || accountId == "" {
		return ""
	}
	var rows []esIndexOverride
	if err := json.Unmarshal([]byte(mappingJSON), &rows); err != nil {
		return ""
	}
	for _, r := range rows {
		if r.AccountId != accountId {
			continue
		}
		switch indexType {
		case "logs":
			return strings.TrimSpace(r.LogIndex)
		case "metrics":
			return strings.TrimSpace(r.MetricsIndex)
		case "traces":
			return strings.TrimSpace(r.TraceIndex)
		case "trace_schema":
			return strings.TrimSpace(r.TraceSchema)
		}
	}
	return ""
}

type ElasticsearchConfig struct {
	Url            string
	Username       string
	Password       string
	AuthType       string // "basic", "cognito", "api_key", or "bearer_token"
	Region         string
	UserPoolId     string
	IdentityPoolId string
	AppClientId    string
	ApiKey         string // Base64-encoded id:api_key for ES API Key auth
	BearerToken    string // OAuth2 / service-account bearer token
	LogIndex       string // index pattern for log queries; empty means the caller must supply one
	MetricsIndex   string // index pattern for utilisation queries; defaults to "*"
	TraceIndex     string // index pattern for trace queries; defaults to esTraceIndex
	// TraceSchema is the declared trace layout for this cluster. Empty means the
	// integration predates the property; resolveESTraceSchema then falls back to
	// ESTraceSchemaDataPrepper, the historical default. Never inferred from the
	// index name — that guess is what this property replaced.
	TraceSchema   ESTraceSchema
	TLSSkipVerify bool   // user-configured opt-in for self-signed certs
	IntegrationID string // the integration this config was read from; empty when built from raw values

	// ViaForager records connection_mode=vm_agent: the cluster is reached
	// through the account's proxy agent, which applies the credentials.
	// Transport is that path; without one esRequestCtx refuses to connect.
	ViaForager bool
	Transport  http.RoundTripper
}

// BuildElasticsearchConfigFromValues maps already-decrypted config values into an
// ElasticsearchConfig. Used both by GetElasticsearchConfig (saved integration) and by
// the "list indices from config values" endpoint (add flow, before the integration is
// saved). It does not apply the per-account index override — that needs an accountId.
func BuildElasticsearchConfigFromValues(values []core.IntegrationConfigValue) *ElasticsearchConfig {
	cfg := &ElasticsearchConfig{AuthType: "basic"}
	for _, c := range values {
		switch c.Name {
		case ElasticsearchUrl:
			cfg.Url = c.Value
		case ElasticsearchUsername:
			cfg.Username = c.Value
		case ElasticsearchPassword:
			cfg.Password = c.Value
		case ElasticsearchAuthType:
			cfg.AuthType = c.Value
		case ElasticsearchRegion:
			cfg.Region = c.Value
		case ElasticsearchUserPoolId:
			cfg.UserPoolId = c.Value
		case ElasticsearchIdentityPoolId:
			cfg.IdentityPoolId = c.Value
		case ElasticsearchAppClientId:
			cfg.AppClientId = c.Value
		case ElasticsearchApiKey:
			cfg.ApiKey = c.Value
		case ElasticsearchBearerToken:
			cfg.BearerToken = c.Value
		case ElasticsearchLogIndex:
			cfg.LogIndex = c.Value
		case ElasticsearchMetricsIndex:
			cfg.MetricsIndex = c.Value
		case ElasticsearchTraceIndex:
			cfg.TraceIndex = c.Value
		case ElasticsearchTraceSchema:
			cfg.TraceSchema = ESTraceSchema(strings.TrimSpace(c.Value))
		case ElasticsearchTLSSkipVerify:
			cfg.TLSSkipVerify = strings.EqualFold(strings.TrimSpace(c.Value), "true")
		}
	}
	cfg.Url = strings.TrimRight(strings.TrimSpace(cfg.Url), "/")
	if cfg.AuthType == "" {
		cfg.AuthType = "basic"
	}
	cfg.ViaForager = integrations.IsViaForager(values)
	return cfg
}

// validateESConfig checks that a resolved config carries the fields its auth
// method requires. Split out from GetElasticsearchConfig so the per-auth-type
// requirements are unit-testable without a live integration record.
func validateESConfig(cfg *ElasticsearchConfig) error {
	if cfg.Url == "" {
		return fmt.Errorf("missing required elasticsearch URL")
	}
	switch cfg.AuthType {
	case "api_key":
		if cfg.ApiKey == "" {
			return fmt.Errorf("missing api_key for auth_type 'api_key'")
		}
	case "bearer_token":
		if cfg.BearerToken == "" {
			return fmt.Errorf("missing bearer_token for auth_type 'bearer_token'")
		}
	default: // "basic", "cognito"
		if cfg.Username == "" || cfg.Password == "" {
			return fmt.Errorf("missing required elasticsearch username/password")
		}
	}
	return nil
}

// ErrNoElasticsearchIntegration means the account has no user-configured
// Elasticsearch integration — a normal state for callers that probe every account.
var ErrNoElasticsearchIntegration = errors.New("no elasticsearch integrations found")

func GetElasticsearchConfig(ctx *security.RequestContext, accountId string) (*ElasticsearchConfig, error) {
	integrationDto, err := core.ListIntegrationConfigs(ctx, accountId, "ES")
	if err != nil {
		return nil, fmt.Errorf("failed to get elasticsearch integration: %w", err)
	}

	// Filter for source="user" since both agent and user ES integrations share type "ES".
	// Only user-sourced integrations have URL/auth config needed here.
	var userIntegrations []core.IntegrationDto
	for _, dto := range integrationDto {
		if dto.Source == "user" {
			userIntegrations = append(userIntegrations, dto)
		}
	}
	if len(userIntegrations) == 0 {
		return nil, ErrNoElasticsearchIntegration
	}

	integration := userIntegrations[0]

	// Decrypt config values (secrets round-trip as ciphertext), capturing the
	// per-account index override blob for the accountId-specific resolution below.
	values := make([]core.IntegrationConfigValue, 0, len(integration.Configs))
	var indexAccountMapping string
	for _, c := range integration.Configs {
		value := c.Value
		if c.IsEncrypted && value != "" {
			decrypted, err := common.Decrypt(value)
			if err != nil {
				return nil, fmt.Errorf("failed to decrypt config %s: %w", c.Name, err)
			}
			value = decrypted
		}
		if c.Name == ElasticsearchIndexAccountMapping {
			indexAccountMapping = value
		}
		values = append(values, core.IntegrationConfigValue{Name: c.Name, Value: value})
	}

	cfg := BuildElasticsearchConfigFromValues(values)
	cfg.IntegrationID = integration.Id

	// Advanced Settings: a per-account index override wins over the top-level
	// log_index / metrics_index / trace_index for this account. These become the
	// query-time defaults when the request doesn't carry an explicit index.
	if override := resolveESIndexOverride(indexAccountMapping, accountId, "logs"); override != "" {
		cfg.LogIndex = override
	}
	if override := resolveESIndexOverride(indexAccountMapping, accountId, "metrics"); override != "" {
		cfg.MetricsIndex = override
	}
	if override := resolveESIndexOverride(indexAccountMapping, accountId, "traces"); override != "" {
		cfg.TraceIndex = override
	}
	// The trace schema overrides independently of the index: an account may share the
	// integration's index pattern but be the only one whose cluster writes a different
	// layout. An unrecognised value is ignored rather than trusted — same fail-open
	// contract as the index fields above.
	if override := ESTraceSchema(resolveESIndexOverride(indexAccountMapping, accountId, "trace_schema")); override.Valid() {
		cfg.TraceSchema = override
	}

	if err := validateESConfig(cfg); err != nil {
		return nil, err
	}
	cfg.Url = strings.TrimRight(cfg.Url, "/")

	if cfg.AuthType == "" {
		cfg.AuthType = "basic"
	}

	if cfg.ViaForager {
		if cfg.AuthType == "cognito" {
			// Cognito signs each request on our side; the proxy agent cannot.
			return nil, fmt.Errorf("elasticsearch: cognito auth cannot be used through the proxy agent")
		}
		if cfg.Transport, err = integrations.ForagerTransportFor(integrations.Elasticsearch{}.Name(), integration.Id, integration.Configs, accountId, cfg.Url); err != nil {
			return nil, err
		}
	}
	return cfg, nil
}

// getCognitoAWSCredentials authenticates via Cognito USER_PASSWORD_AUTH and returns temporary AWS credentials.
func getCognitoAWSCredentials(cfg *ElasticsearchConfig) (aws.Credentials, error) {
	ctx := context.Background()

	awsCfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(cfg.Region))
	if err != nil {
		return aws.Credentials{}, fmt.Errorf("failed to load AWS config: %w", err)
	}

	// Step 1: Authenticate with Cognito User Pool
	idpClient := cognitoidentityprovider.NewFromConfig(awsCfg)
	authOutput, err := idpClient.InitiateAuth(ctx, &cognitoidentityprovider.InitiateAuthInput{
		AuthFlow: cidp.AuthFlowTypeUserPasswordAuth,
		ClientId: aws.String(cfg.AppClientId),
		AuthParameters: map[string]string{
			"USERNAME": cfg.Username,
			"PASSWORD": cfg.Password,
		},
	})
	if err != nil {
		return aws.Credentials{}, fmt.Errorf("cognito InitiateAuth failed: %w", err)
	}
	if authOutput.AuthenticationResult == nil || authOutput.AuthenticationResult.IdToken == nil {
		return aws.Credentials{}, fmt.Errorf("cognito InitiateAuth returned no ID token")
	}
	idToken := *authOutput.AuthenticationResult.IdToken

	// Step 2: Get Identity ID from Identity Pool
	idClient := cognitoidentity.NewFromConfig(awsCfg)
	loginKey := fmt.Sprintf("cognito-idp.%s.amazonaws.com/%s", cfg.Region, cfg.UserPoolId)

	getIdOutput, err := idClient.GetId(ctx, &cognitoidentity.GetIdInput{
		IdentityPoolId: aws.String(cfg.IdentityPoolId),
		Logins:         map[string]string{loginKey: idToken},
	})
	if err != nil {
		return aws.Credentials{}, fmt.Errorf("cognito GetId failed: %w", err)
	}

	// Step 3: Get temporary AWS credentials
	credsOutput, err := idClient.GetCredentialsForIdentity(ctx, &cognitoidentity.GetCredentialsForIdentityInput{
		IdentityId: getIdOutput.IdentityId,
		Logins:     map[string]string{loginKey: idToken},
	})
	if err != nil {
		return aws.Credentials{}, fmt.Errorf("cognito GetCredentialsForIdentity failed: %w", err)
	}
	if credsOutput.Credentials == nil {
		return aws.Credentials{}, fmt.Errorf("cognito returned no credentials")
	}

	c := credsOutput.Credentials
	return aws.Credentials{
		AccessKeyID:     aws.ToString(c.AccessKeyId),
		SecretAccessKey: aws.ToString(c.SecretKey),
		SessionToken:    aws.ToString(c.SessionToken),
		CanExpire:       true,
		Expires:         aws.ToTime(c.Expiration),
	}, nil
}

func basicAuthHeader(username, password string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(username+":"+password))
}

// esVerifyClient is the default HTTP client for ES/OpenSearch — TLS verified.
var esVerifyClient = &http.Client{Timeout: 30 * time.Second}

// esSkipVerifyClient is used only when the user has explicitly set es_tls_skip_verify=true.
var esSkipVerifyClient = func() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // explicit user opt-in, default false
	return &http.Client{
		Transport: transport,
		Timeout:   30 * time.Second,
	}
}()

// esIndexURL builds `<base>/<index>/<endpoint>` with each comma-separated index
// path-escaped. The index comes from requests (the agent's tool input, page filters),
// and pasted in raw it could leave its path segment: `/`, `?` or `#` in it reached a
// different Elasticsearch API. Escaped, they stay inside an index name, which
// Elasticsearch rejects as invalid; wildcards, `cluster:` prefixes and `<date-math>`
// names still work because Elasticsearch decodes the path. Dots are escaped only in an
// element containing `..`: a proxy in front of the cluster that decodes `%2F` and then
// normalizes the path would otherwise resolve it as a path step, and ordinary names
// (dated and `.ds-` indices) keep their dots.
func esIndexURL(base, index, endpoint string) string {
	parts := strings.Split(index, ",")
	for i, p := range parts {
		p = strings.TrimSpace(p) // configured lists are often written "a, b"
		// PathEscape leaves `+`, which servers may decode as a space (date math `now/d+1d`).
		e := strings.ReplaceAll(url.PathEscape(p), "+", "%2B")
		if strings.Contains(p, "..") {
			e = strings.ReplaceAll(e, ".", "%2E")
		}
		parts[i] = e
	}
	return base + "/" + strings.Join(parts, ",") + "/" + endpoint
}

// esRequest executes an HTTP request to OpenSearch with the configured auth method.
func esRequest(method, rawURL, body string, cfg *ElasticsearchConfig) (*http.Response, error) {
	return esRequestCtx(context.Background(), method, rawURL, body, cfg)
}

// esRequestCtx is esRequest bound to ctx, so a caller that is itself cancellable (a
// knowledge-graph build) stops waiting on Elasticsearch when it is cancelled.
func esRequestCtx(ctx context.Context, method, rawURL, body string, cfg *ElasticsearchConfig) (*http.Response, error) {
	var bodyReader io.Reader
	if body != "" {
		bodyReader = strings.NewReader(body)
	}

	req, err := http.NewRequestWithContext(ctx, method, rawURL, bodyReader)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	if cfg.ViaForager {
		// The proxy agent applies its own credentials.
		if cfg.Transport == nil {
			return nil, integrations.ErrForagerTransportMissing
		}
		return (&http.Client{Transport: cfg.Transport, Timeout: esVerifyClient.Timeout}).Do(req)
	}

	switch cfg.AuthType {
	case "cognito":
		creds, err := getCognitoAWSCredentials(cfg)
		if err != nil {
			return nil, err
		}

		signer := v4.NewSigner()
		payloadHash := hashPayload(body)
		err = signer.SignHTTP(context.Background(), creds, req, payloadHash, "es", cfg.Region, time.Now())
		if err != nil {
			return nil, fmt.Errorf("failed to sign request with SigV4: %w", err)
		}

	case "api_key":
		req.Header.Set("Authorization", "ApiKey "+cfg.ApiKey)
	case "bearer_token":
		req.Header.Set("Authorization", "Bearer "+cfg.BearerToken)
	default: // "basic"
		req.Header.Set("Authorization", basicAuthHeader(cfg.Username, cfg.Password))
	}

	client := esVerifyClient
	if cfg.TLSSkipVerify {
		client = esSkipVerifyClient
	}
	return client.Do(req)
}

// esRequestJSON executes an HTTP request with a JSON body to OpenSearch.
func esRequestJSON(method, url string, jsonBody any, cfg *ElasticsearchConfig) (*http.Response, error) {
	data, err := json.Marshal(jsonBody)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request body: %w", err)
	}
	return esRequest(method, url, string(data), cfg)
}

func hashPayload(payload string) string {
	h := sha256.New()
	h.Write([]byte(payload))
	return hex.EncodeToString(h.Sum(nil))
}

// esStatusError is a non-200 Elasticsearch response. The message is the one callers
// have always seen; the body is kept so a caller can read the error type out of it
// rather than matching on the message text.
type esStatusError struct {
	operation string
	status    int
	body      []byte
}

func (e *esStatusError) Error() string {
	return fmt.Sprintf("%s failed with status %d: %s", e.operation, e.status, string(e.body))
}

// readResponse reads and validates the HTTP response body.
func readResponse(resp *http.Response, operation string) ([]byte, error) {
	defer func() { _ = resp.Body.Close() }()

	bodyBytes, err := readProviderBody(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read %s response body: %w", operation, err)
	}

	if resp.StatusCode != 200 {
		return nil, &esStatusError{operation: operation, status: resp.StatusCode, body: bodyBytes}
	}

	if err := esRemoteClusterFailure(bodyBytes); err != nil {
		return nil, fmt.Errorf("%s: %w", operation, err)
	}

	return bodyBytes, nil
}

// esRemoteClusterFailure returns an error when a search against a remote-cluster index
// (`cluster:index`) matched nothing because the remote side failed.
//
// Elasticsearch does not fail such a search. A remote defaults to skip_unavailable, so
// when every shard on it rejects the query — a malformed date, an unknown field type —
// the response is HTTP 200 with the cluster marked skipped and zero hits. Measured on
// 8.19 with a self-registered remote: the same bad-date query is a 400 against the local
// index and a 200 with 0 hits against `remote:index`. Read as data, that is "no
// documents", which is how an agent concluded an index held no RDS metrics.
//
// Only the zero-hit case is an error: with hits present some clusters answered, and the
// caller has real (partial) data. Non-search responses (no `hits` block) are left alone. Responses without a `_clusters` block — every
// non-cross-cluster request — are skipped without a full decode.
func esRemoteClusterFailure(body []byte) error {
	return esRemoteClustersDidNotAnswer(body, esHitsTotal(string(body)) == 0)
}

// esRemoteClustersDidNotAnswer is esRemoteClusterFailure with the "nothing came back"
// judgement made by the caller: a search sent with track_total_hits:false has no hit
// count, so only the caller knows its result was empty.
func esRemoteClustersDidNotAnswer(body []byte, empty bool) error {
	if !bytes.Contains(body, []byte(`"_clusters"`)) {
		return nil
	}
	var r struct {
		Clusters struct {
			Skipped int `json:"skipped"`
			Failed  int `json:"failed"`
			Details map[string]struct {
				Status   string `json:"status"`
				Failures []struct {
					Reason json.RawMessage `json:"reason"`
				} `json:"failures"`
			} `json:"details"`
		} `json:"_clusters"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return nil
	}
	// Only a search result that reports exactly zero hits is judged. Responses with no
	// hit count at all (field capabilities, listings) carry their data elsewhere, and a
	// partial skip there still returned real content from the clusters that answered.
	if r.Clusters.Skipped+r.Clusters.Failed == 0 || !empty {
		return nil
	}

	names := make([]string, 0, len(r.Clusters.Details))
	for name := range r.Clusters.Details {
		names = append(names, name)
	}
	sort.Strings(names)
	var reasons []string
	for _, name := range names {
		d := r.Clusters.Details[name]
		if d.Status != "skipped" && d.Status != "failed" {
			continue
		}
		reason := "no reason given"
		if len(d.Failures) > 0 {
			reason = esFailureReason(d.Failures[0].Reason)
		}
		reasons = append(reasons, fmt.Sprintf("%s (%s): %s", name, d.Status, reason))
	}
	if len(reasons) == 0 {
		return fmt.Errorf("remote cluster search did not run, so 0 hits is not an answer (skipped: %d, failed: %d)", r.Clusters.Skipped, r.Clusters.Failed)
	}
	return fmt.Errorf("remote cluster search did not run, so 0 hits is not an answer — %s", strings.Join(reasons, "; "))
}

// esFailureReason digs the innermost human-readable reason out of an Elasticsearch
// failure object, which nests the real cause (the parse error) under generic wrappers
// ("all shards failed").
func esFailureReason(raw json.RawMessage) string {
	var reason struct {
		Type         string `json:"type"`
		Reason       string `json:"reason"`
		FailedShards []struct {
			Reason json.RawMessage `json:"reason"`
		} `json:"failed_shards"`
	}
	if err := json.Unmarshal(raw, &reason); err != nil {
		return string(raw)
	}
	if len(reason.FailedShards) > 0 {
		return esFailureReason(reason.FailedShards[0].Reason)
	}
	if reason.Reason == "" {
		return string(raw)
	}
	return reason.Reason
}

func (e *ElasticSaasSource) GetLabelMapping() map[string]string {
	return map[string]string{}
}

func (e *ElasticSaasSource) GetSupportedOperators() []string {
	return []string{"_eq", "_neq", "_contains", "_like", "_ilike", "_nlike", "_gt", "_lt", "_is_null"}
}

func (e *ElasticSaasSource) GetQuery(ctx *security.RequestContext, fetchLogRequest FetchLogRequest) (string, error) {
	return buildESQueryFromWhere(fetchLogRequest.QueryRequest.Where)
}

// defaultESLogQuerySize bounds a log search when the request carries no limit,
// so we never fall through to Elasticsearch's default of 10 hits.
const defaultESLogQuerySize = 1000

// esLogTimeRangeClause bounds a log search on @timestamp. Each boundary is added
// only when supplied (> 0), so a one-sided window (e.g. "from start to now")
// still bounds the scan instead of pinning the missing edge to epoch 0.
func esLogTimeRangeClause(startMillis, endMillis int64) map[string]any {
	ts := map[string]any{"format": "epoch_millis"}
	if startMillis > 0 {
		ts["gte"] = startMillis
	}
	if endMillis > 0 {
		ts["lte"] = endMillis
	}
	return map[string]any{"range": map[string]any{"@timestamp": ts}}
}

// buildESLogSort renders sort_fields into an ES sort clause, defaulting to newest
// first (@timestamp desc) when none are supplied or all are blank.
func buildESLogSort(sortFields []SortField) []any {
	sort := make([]any, 0, len(sortFields))
	for _, sf := range sortFields {
		if sf.ColumnName == "" {
			continue
		}
		order := strings.ToLower(sf.Order)
		if order != "asc" && order != "desc" {
			order = "desc"
		}
		sort = append(sort, map[string]any{sf.ColumnName: map[string]any{"order": order}})
	}
	if len(sort) == 0 {
		return []any{map[string]any{"@timestamp": map[string]any{"order": "desc"}}}
	}
	return sort
}

// finalizeESLogQueryBody parses the rendered log query (the WHERE-built
// {"query": ...} or a raw DSL body) and applies the request's time window,
// limit, offset and sort. Without this the builder path produced only the
// query clause, leaving Elasticsearch to default to size 10, no time bound and
// index order — so the start/end/limit on the request were silently ignored.
// A size/from/sort already present in a raw DSL body is respected; whenever a
// start or end is supplied the @timestamp range is AND-merged so scans stay bounded.
func finalizeESLogQueryBody(queryJSON string, startMillis, endMillis int64, limit, offset int, sortFields []SortField) (map[string]any, error) {
	body := map[string]any{}
	if strings.TrimSpace(queryJSON) != "" {
		if err := json.Unmarshal([]byte(queryJSON), &body); err != nil {
			return nil, fmt.Errorf("failed to parse log query body: %w", err)
		}
		if body == nil {
			body = map[string]any{}
		}
	}

	if startMillis > 0 || endMillis > 0 {
		userQuery, ok := body["query"].(map[string]any)
		if !ok {
			userQuery = map[string]any{"match_all": map[string]any{}}
		}
		body["query"] = map[string]any{
			"bool": map[string]any{
				"filter": []any{userQuery, esLogTimeRangeClause(startMillis, endMillis)},
			},
		}
	}

	if _, ok := body["size"]; !ok {
		if limit > 0 {
			body["size"] = limit
		} else {
			body["size"] = defaultESLogQuerySize
		}
	}
	if _, ok := body["from"]; !ok && offset > 0 {
		body["from"] = offset
	}
	if _, ok := body["sort"]; !ok {
		body["sort"] = buildESLogSort(sortFields)
	}
	// Without it the cluster keeps running a slow log search after our client
	// gives up at 30s (a wildcard over hours of text). With it, Elasticsearch
	// stops the search; QueryLogsDetailed turns a timed-out answer into an error.
	if _, ok := body["timeout"]; !ok {
		body["timeout"] = esSearchTimeout
	}
	return body, nil
}

// parseESSearchLogs decodes a standard ES _search response into OutputLogs,
// dropping hits ParseSourceMap can't interpret. Shared by the dsl and kql
// query paths, which differ only in how the request body is built.
func parseESSearchLogs(rawJSON string) ([]OutputLog, error) {
	var searchResp SearchResponse
	if err := json.Unmarshal([]byte(rawJSON), &searchResp); err != nil {
		return nil, fmt.Errorf("failed to unmarshal DSL response: %w", err)
	}
	output := make([]OutputLog, 0, len(searchResp.Hits.Hits))
	for _, hit := range searchResp.Hits.Hits {
		if log, ok := ParseSourceMap(hit.Source); ok {
			output = append(output, log)
		}
	}

	// An empty log result carries no error, so the two very different causes —
	// "the query matched nothing" and "the query matched but every hit was an
	// unrecognised shape" — look identical at the UI. Separate them here:
	// matched is the cluster's own hit count, returned is what came back under
	// `size`, and parsed is what survived ParseSourceMap.
	matched := esHitsTotal(rawJSON)
	returned := len(searchResp.Hits.Hits)
	switch {
	case returned == 0:
		slog.Info("ES log query: matched no documents",
			"matched", matched, "returned", 0,
			"hint", "index pattern or @timestamp window excludes everything; labels/label-values do not apply a time bound, which is why they still return data")
	case len(output) == 0:
		slog.Warn("ES log query: all hits dropped as unparseable",
			"matched", matched, "returned", returned, "parsed", 0,
			"sample_source_fields", esSourceFieldNames(searchResp.Hits.Hits[0].Source),
			"hint", "ParseSourceMap needs a message at log|body|body.text|message and an @timestamp")
	default:
		slog.Info("ES log query: parsed hits",
			"matched", matched, "returned", returned, "parsed", len(output),
			"dropped", returned-len(output))
	}

	return output, nil
}

// parseESPPLLogs decodes an OpenSearch PPL response (schema + datarows) into
// OutputLogs by zipping each row against the column names before ParseSourceMap.
func parseESPPLLogs(rawJSON string) ([]OutputLog, error) {
	var pplResp PPLResponse
	if err := json.Unmarshal([]byte(rawJSON), &pplResp); err != nil {
		return nil, fmt.Errorf("failed to unmarshal PPL response: %w", err)
	}
	output := make([]OutputLog, 0, len(pplResp.DataRows))
	colNames := make([]string, len(pplResp.Schema))
	for i, col := range pplResp.Schema {
		colNames[i] = col.Name
	}
	for _, row := range pplResp.DataRows {
		src := make(map[string]any)
		for i, val := range row {
			if i < len(colNames) {
				src[colNames[i]] = val
			}
		}
		if log, ok := ParseSourceMap(src); ok {
			output = append(output, log)
		}
	}
	return output, nil
}

func (e *ElasticSaasSource) QueryLogs(ctx *security.RequestContext, fetchLogRequest FetchLogRequest) ([]OutputLog, error) {
	logs, _, err := e.QueryLogsDetailed(ctx, fetchLogRequest)
	return logs, err
}

// LabelAliasTargets implements labelAliasTargetsSource: the shipper spellings a
// Nudgebee label is expanded into (esCanonicalK8sFields).
func (e *ElasticSaasSource) LabelAliasTargets(name string) []string {
	return esCandidateFields(name)
}

// QueryLogsDetailed implements [DetailedLogSource]: the dsl and kql paths also report
// hits.total and the aggregations the body asked for. PPL reports neither.
func (e *ElasticSaasSource) QueryLogsDetailed(ctx *security.RequestContext, fetchLogRequest FetchLogRequest) ([]OutputLog, LogQueryDetails, error) {
	// A where clause that failed to render must never reach the cluster as an
	// unfiltered search. FetchLogs treats a GetQuery error as non-fatal — some
	// providers (Signoz, Datadog) apply the where clause natively inside
	// QueryLogs — and leaves Query empty; Elasticsearch has no such path, the
	// rendered body is the only place a filter can live, and
	// finalizeESLogQueryBody turns an empty body into match_all. The caller
	// would then get every document in the time window back as though the
	// filter had applied. Re-run the render here so the reason it failed (e.g.
	// "_is_null operator requires boolean value") reaches the UI instead of
	// wrong rows.
	if strings.TrimSpace(fetchLogRequest.Query) == "" && hasWhereData(fetchLogRequest.QueryRequest.Where) {
		_, qErr := e.GetQuery(ctx, fetchLogRequest)
		if qErr == nil {
			qErr = errors.New("filter rendered to an empty query")
		}
		return nil, LogQueryDetails{}, fmt.Errorf("elasticsearch: refusing to run an unfiltered search: %w", qErr)
	}

	cfg, err := GetElasticsearchConfig(ctx, fetchLogRequest.AccountId)
	if err != nil {
		return nil, LogQueryDetails{}, err
	}

	var queryType string
	if fetchLogRequest.Request != nil {
		queryType, _ = fetchLogRequest.Request["query_type"].(string)
	}
	if queryType == "" {
		queryType = "dsl"
	}

	switch queryType {
	case "dsl", "kql":
		index, _ := fetchLogRequest.Request["index"].(string)
		if index == "" {
			// No explicit index in the request — fall back to the account's default:
			// per-account index_account_mapping override → top-level log_index
			// (both resolved into cfg.LogIndex by GetElasticsearchConfig).
			index = cfg.LogIndex
		}
		if index == "" {
			return nil, LogQueryDetails{}, fmt.Errorf("index is required for %s query", queryType)
		}

		// dsl passes a raw DSL body straight through; kql translates the typed
		// KQL expression into standard DSL (see elasticsearch_kql.go). Both then
		// share the identical time-window / size / offset / sort merge and _search
		// response parsing, so kql works on every ES version + OpenSearch.
		var body map[string]any
		var berr error
		if queryType == "kql" {
			body, berr = buildESKQLQueryBody(fetchLogRequest.Query, fetchLogRequest.StartTime, fetchLogRequest.EndTime, fetchLogRequest.Limit, fetchLogRequest.Offset, fetchLogRequest.SortFields)
		} else {
			body, berr = finalizeESLogQueryBody(fetchLogRequest.Query, fetchLogRequest.StartTime, fetchLogRequest.EndTime, fetchLogRequest.Limit, fetchLogRequest.Offset, fetchLogRequest.SortFields)
		}
		if berr != nil {
			return nil, LogQueryDetails{}, berr
		}

		// Log the exact index and body sent upstream. Labels/label-values hit the
		// same cluster over aggregations with no time bound, so when they return
		// data and this does not, the difference is in the resolved index or in
		// this body — both need to be replayable by hand against the cluster.
		renderedJSON, _ := json.Marshal(body)
		searchURL := esIndexURL(cfg.Url, index, "_search")
		slog.Info("ES log query", "index", index,
			"url", searchURL,
			"start_ms", fetchLogRequest.StartTime, "end_ms", fetchLogRequest.EndTime,
			"body", string(renderedJSON))

		resp, err := esRequestJSON("POST", searchURL, body, cfg)
		if err != nil {
			return nil, LogQueryDetails{}, fmt.Errorf("failed to execute elasticsearch %s query: %w", queryType, err)
		}
		defer func() { _ = resp.Body.Close() }()

		bodyBytes, err := readResponse(resp, "elasticsearch "+queryType+" query")
		if err != nil {
			return nil, LogQueryDetails{}, err
		}
		details := esLogQueryDetails(bodyBytes, esAggsDefinition(body), body["size"], fetchLogRequest.EndTime, fetchLogRequest.IncludeRaw)
		// A timed-out search returns whatever each shard found before it stopped,
		// with totals and counts that look exact. Metric searches keep the partial
		// result because each query carries a Note (esTimedOutNote) that every
		// metrics caller shows; a log result has no such field that the UI viewer,
		// event cards or the empty-result check read, so a log search fails
		// instead, as a slow one did before the timeout existed.
		if details.TimedOut {
			ctx.GetLogger().Warn("ES log query: timed out", "index", index, "timeout", body["timeout"])
			return nil, LogQueryDetails{}, fmt.Errorf("elasticsearch stopped the log search at its %v time budget; narrow the time range or the query (wildcard and full-text matches over long windows are slow)", body["timeout"])
		}
		logs, err := parseESSearchLogs(string(bodyBytes))
		if err != nil {
			return nil, LogQueryDetails{}, err
		}
		return logs, details, nil

	case "ppl":
		pplBody := map[string]any{"query": fetchLogRequest.Query}
		if fetchLogRequest.Limit > 0 {
			pplBody["fetch_size"] = fetchLogRequest.Limit
		} else {
			pplBody["fetch_size"] = 100
		}

		resp, err := esRequestJSON("POST", fmt.Sprintf("%s/_plugins/_ppl", cfg.Url), pplBody, cfg) //nolint:bodyclose
		if err != nil {
			return nil, LogQueryDetails{}, fmt.Errorf("failed to execute elasticsearch PPL query: %w", err)
		}

		bodyBytes, err := readResponse(resp, "elasticsearch PPL query")
		if err != nil {
			return nil, LogQueryDetails{}, err
		}
		logs, err := parseESPPLLogs(string(bodyBytes))
		return logs, LogQueryDetails{}, err

	default:
		return nil, LogQueryDetails{}, fmt.Errorf("unsupported query_type: %v", queryType)
	}
}

// esHitsTotal best-effort reads hits.total from a raw _search response for
// logging. ES 7+/OpenSearch return an object ({value, relation}); ES 6 returned a
// bare number. Decoded separately from SearchResponse and tolerant of both so a
// shape it does not know can never break query parsing. Returns -1 when unknown.
func esHitsTotal(rawJSON string) int64 {
	var probe struct {
		Hits struct {
			Total json.RawMessage `json:"total"`
		} `json:"hits"`
	}
	if err := json.Unmarshal([]byte(rawJSON), &probe); err != nil || len(probe.Hits.Total) == 0 {
		return -1
	}
	var asObject struct {
		Value int64 `json:"value"`
	}
	if err := json.Unmarshal(probe.Hits.Total, &asObject); err == nil {
		return asObject.Value
	}
	var asNumber int64
	if err := json.Unmarshal(probe.Hits.Total, &asNumber); err == nil {
		return asNumber
	}
	return -1
}

// esSourceFieldNames returns the sorted top-level _source field names of one hit,
// so a schema mismatch can be identified from the log without dumping document
// contents (which may hold customer data).
func esSourceFieldNames(src map[string]any) []string {
	keys := make([]string, 0, len(src))
	for k := range src {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// QueryLabels returns the queryable FIELDS of the resolved index — see the note on
// ElasticSource.QueryLabels. Index TARGETS are listed by queryIndexTargets.
func (e *ElasticSaasSource) QueryLabels(ctx *security.RequestContext, fetchLogRequest FetchLogLabelRequest) ([]OutputLogLabel, error) {
	fields, err := e.QueryIndexFields(ctx, fetchLogRequest)
	if err != nil {
		return nil, err
	}
	return LabelsFromIndexFields(fields), nil
}

// queryIndexTargets lists the index / data-stream names this account can query, for the
// logs_list_labels fetch_index branch that feeds the UI index pickers.
func (e *ElasticSaasSource) queryIndexTargets(ctx *security.RequestContext, fetchLogRequest FetchLogLabelRequest) ([]string, error) {
	cfg, err := GetElasticsearchConfig(ctx, fetchLogRequest.AccountId)
	if err != nil {
		return nil, err
	}

	// List stable data-stream names, not the rolled-over ".ds-*" backing indices
	// that _cat/indices exposes. No type-prefix filter: client clusters don't
	// necessarily name log streams "logs-*", so every queryable target is offered.
	// See ListAllESIndexTargets.
	return ListAllESIndexTargets(cfg)
}

// esLabelValuesTermsSize caps the terms aggregation a label-value listing runs. A field
// with more values than this returns a TRUNCATED page, and a caller that mistakes a
// truncated page for the complete value set would report a real value as unknown — so it
// is pinned to the shared labelValuesPageSize every provider's listing pages at, which
// service.go's maxLabelValuesToScan is derived from.
const esLabelValuesTermsSize = labelValuesPageSize

// resolveESLabelValuesIndex picks the index a value listing aggregates over: the caller's
// index, else the account default (cfg.LogIndex — the same fallback QueryLogs uses).
// Deliberately NOT esAllIndicesWildcard: a terms aggregation across every index in the
// cluster is expensive and mixes unrelated mappings, so an unresolved index stays an error
// here even though a field LISTING widens (QueryIndexFields reads _mapping, which is cheap).
func resolveESLabelValuesIndex(requestIndex, defaultIndex string) string {
	if requestIndex != "" {
		return requestIndex
	}
	return defaultIndex
}

func (e *ElasticSaasSource) QueryLabelValues(ctx *security.RequestContext, fetchLogRequest FetchLogLabelValuesRequest) ([]OutputLogLabelValue, error) {
	cfg, err := GetElasticsearchConfig(ctx, fetchLogRequest.AccountId)
	if err != nil {
		return nil, err
	}

	index := resolveESLabelValuesIndex(common.GetString(fetchLogRequest.Request, "index"), cfg.LogIndex)
	if index == "" {
		return nil, fmt.Errorf("index is required for querying label values")
	}

	fieldsToTry := []string{fetchLogRequest.LabelName}

	searchURL := esIndexURL(cfg.Url, index, "_search")
	var bodyBytes []byte
	for _, field := range fieldsToTry {
		aggsQuery := map[string]any{
			"size": 0,
			"aggs": map[string]any{
				"values": map[string]any{
					"terms": map[string]any{
						"field": field,
						"size":  esLabelValuesTermsSize,
					},
				},
			},
		}
		resp, err := esRequestJSON("POST", searchURL, aggsQuery, cfg) //nolint:bodyclose
		if err != nil {
			return nil, fmt.Errorf("failed to query elasticsearch field values: %w", err)
		}
		bodyBytes, err = readResponse(resp, "elasticsearch field values query")
		if err == nil {
			break
		}
		// If this was the last field to try, return the error
		if field == fieldsToTry[len(fieldsToTry)-1] {
			return nil, err
		}
	}

	return parseESLabelValuesResponse(bodyBytes)
}

// parseESLabelValuesResponse pulls the terms-aggregation bucket keys out of an ES
// aggregation response into label values, skipping empty keys. Split out from
// QueryLabelValues so the response-shape handling is unit-testable.
func parseESLabelValuesResponse(bodyBytes []byte) ([]OutputLogLabelValue, error) {
	var result map[string]any
	if err := json.Unmarshal(bodyBytes, &result); err != nil {
		return nil, fmt.Errorf("failed to unmarshal aggregation response: %w", err)
	}

	aggs, ok := result["aggregations"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("missing 'aggregations' in response")
	}
	values, ok := aggs["values"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("missing 'values' aggregation in response")
	}
	buckets, ok := values["buckets"].([]any)
	if !ok {
		return nil, fmt.Errorf("missing 'buckets' in aggregation response")
	}

	var output []OutputLogLabelValue
	for _, b := range buckets {
		bucket, ok := b.(map[string]any)
		if !ok {
			continue
		}
		key := fmt.Sprintf("%v", bucket["key"])
		if key != "" {
			output = append(output, OutputLogLabelValue{
				Value:      key,
				Attributes: map[string]any{},
			})
		}
	}

	return output, nil
}

func (e *ElasticSaasSource) QueryIndexFields(ctx *security.RequestContext, fetchLogRequest FetchLogLabelRequest) ([]OutputLogLabelFields, error) {
	cfg, err := GetElasticsearchConfig(ctx, fetchLogRequest.AccountId)
	if err != nil {
		return nil, err
	}

	index, _ := fetchLogRequest.Request["index"].(string)
	if index == "" {
		// FetchLogLabelsOrIndexFields settles this when it can, but the integration
		// it reads the default from is nil whenever the caller supplied both
		// log_provider and log_provider_source (llm-server does). cfg.LogIndex is
		// read off the integration record itself, so it still resolves here.
		index = cfg.LogIndex
	}
	if index == "" {
		// Nothing configured anywhere. A union across every index beats no field
		// list, but parseESMappingFields merges them all, so the caller gets fields
		// that need not coexist in whichever index its query runs against — worth a
		// warning rather than a silent widening.
		index = esAllIndicesWildcard
		ctx.GetLogger().Warn("ES index fields: no index requested and none configured, listing across every index",
			"account_id", fetchLogRequest.AccountId,
			"hint", "set log_index on the ES integration (or a per-account entry under Advanced Settings → index mapping)")
	}

	if esIndexIsRemote(index) {
		return esFetchFieldCaps(cfg, index)
	}

	resp, err := esRequest("GET", esIndexURL(cfg.Url, index, "_mapping"), "", cfg) //nolint:bodyclose
	if err != nil {
		return nil, fmt.Errorf("failed to query elasticsearch mapping: %w", err)
	}

	bodyBytes, err := readResponse(resp, "elasticsearch mapping query")
	if err != nil {
		return nil, err
	}

	return parseESMappingFields(bodyBytes)
}

// esIndexIsRemote reports whether an index expression names a remote cluster
// (`cluster:index`, or any comma-separated part of one).
//
// `_mapping` does not do cross-cluster calls. Measured on 8.19: a concrete
// `remote:index` is a 400 ("Cross-cluster calls are not supported in this context"), and
// a wildcard `remote:index-*` is `{}` with HTTP 200 — an empty field list that looks
// like success. `_field_caps` is the field-listing API that does cross clusters, so
// remote expressions go there. Local ones stay on `_mapping`: its output is what every
// caller and test was built against, and OpenSearch shares this path.
func esIndexIsRemote(index string) bool {
	for _, part := range strings.Split(index, ",") {
		if strings.Contains(strings.TrimPrefix(strings.TrimSpace(part), "-"), ":") {
			return true
		}
	}
	return false
}

// esFetchFieldCaps lists an index expression's fields through `_field_caps`, in the same
// shape parseESMappingFields produces: one entry per leaf field, including multi-fields
// such as `<field>.keyword`, with a flat {"type": "<es type>"} attribute.
//
// Object/nested containers and metadata fields (`_id`, `_index`, …) are dropped, as
// they are from a `_mapping` walk. A field mapped with different types across indices
// takes the first type in sorted order, so repeated calls agree.
func esFetchFieldCaps(cfg *ElasticsearchConfig, index string) ([]OutputLogLabelFields, error) {
	resp, err := esRequest("GET", esIndexURL(cfg.Url, index, "_field_caps?fields=*"), "", cfg) //nolint:bodyclose
	if err != nil {
		return nil, fmt.Errorf("failed to query elasticsearch field capabilities: %w", err)
	}
	bodyBytes, err := readResponse(resp, "elasticsearch field capabilities query")
	if err != nil {
		return nil, err
	}
	return parseESFieldCaps(bodyBytes)
}

// parseESFieldCaps is the network-free half of esFetchFieldCaps.
func parseESFieldCaps(bodyBytes []byte) ([]OutputLogLabelFields, error) {
	var caps struct {
		Fields map[string]map[string]struct {
			Type          string `json:"type"`
			MetadataField bool   `json:"metadata_field"`
		} `json:"fields"`
	}
	if err := json.Unmarshal(bodyBytes, &caps); err != nil {
		return nil, fmt.Errorf("failed to unmarshal field capabilities response: %w", err)
	}

	output := make([]OutputLogLabelFields, 0, len(caps.Fields))
	for name, byType := range caps.Fields {
		types := make([]string, 0, len(byType))
		metadata := false
		for t, detail := range byType {
			if detail.MetadataField {
				metadata = true
			}
			// Metadata fields report their own name as the type (`_id`, `_index`), which
			// also covers clusters that omit the metadata_field flag.
			if t == "object" || t == "nested" || t == "unmapped" || strings.HasPrefix(t, "_") {
				continue
			}
			types = append(types, t)
		}
		if metadata || len(types) == 0 {
			continue
		}
		sort.Strings(types)
		output = append(output, OutputLogLabelFields{
			Field:      name,
			Attributes: map[string]any{"type": types[0]},
		})
	}
	if len(output) == 0 {
		return nil, nil
	}

	sort.Slice(output, func(i, j int) bool { return output[i].Field < output[j].Field })
	return output, nil
}

// parseESMappingFields flattens an ES _mapping response into the field list
// (including multi-fields) via extractFieldsFromProperties. Split out from
// QueryIndexFields so the nested unwrap is unit-testable. Returns nil when the
// response carries no recognizable {index: {mappings: {properties}}} shape.
func parseESMappingFields(bodyBytes []byte) ([]OutputLogLabelFields, error) {
	var mappingResp map[string]any
	if err := json.Unmarshal(bodyBytes, &mappingResp); err != nil {
		return nil, fmt.Errorf("failed to unmarshal mapping response: %w", err)
	}

	// Merge every index the pattern matched.
	//
	// This used to return after the FIRST index in the response. A log index pattern
	// fans out over one backing index per data stream — commonly one per namespace,
	// plus rollovers — and those mappings genuinely differ, because a field only
	// appears where a document carried it. Measured on the dev cluster, the pattern
	// `logs-kubernetes.container_logs-*` matches 5 indices holding 77-84 fields each:
	// 86 distinct fields in the union, but only 70 common to all. So 16 fields —
	// `kubernetes.labels.component`, `kubernetes.job.name`, `kubernetes.statefulset.name`
	// and similar — were visible or invisible depending on which index was picked.
	//
	// And the pick was a coin flip: this ranges over a Go map, whose iteration order is
	// deliberately randomized, so the same account could get a different field list on
	// consecutive calls. The result feeds applyLabelDataTypes, which skips any field it
	// cannot type (`if !known { continue }`) — so a missing field silently disables the
	// operator guard and the value coercion for it, and a query the type check would
	// have rejected reaches Elasticsearch to fail there as a raw error or an empty
	// result. That is "we asked wrongly" arriving disguised as "there is no data".
	//
	// Indices are visited in sorted order so that a field mapped with conflicting types
	// across indices resolves the same way every time.
	indices := make([]string, 0, len(mappingResp))
	for index := range mappingResp {
		indices = append(indices, index)
	}
	sort.Strings(indices)

	seen := make(map[string]bool)
	output := make([]OutputLogLabelFields, 0)
	for _, index := range indices {
		indexMap, ok := mappingResp[index].(map[string]any)
		if !ok {
			continue
		}
		mappings, ok := indexMap["mappings"].(map[string]any)
		if !ok {
			continue
		}
		properties, ok := mappings["properties"].(map[string]any)
		if !ok {
			continue
		}
		for _, f := range extractFieldsFromProperties(properties, "") {
			if seen[f.Field] {
				continue
			}
			seen[f.Field] = true
			output = append(output, f)
		}
	}

	if len(output) == 0 {
		return nil, nil
	}

	// Stable order, so the same estate always yields the same field list.
	sort.Slice(output, func(i, j int) bool { return output[i].Field < output[j].Field })

	return output, nil
}

func extractFieldsFromProperties(properties map[string]any, prefix string) []OutputLogLabelFields {
	var result []OutputLogLabelFields
	for fieldName, fieldData := range properties {
		fullName := fieldName
		if prefix != "" {
			fullName = prefix + "." + fieldName
		}

		fieldMap, ok := fieldData.(map[string]any)
		if !ok {
			continue
		}

		// If this field has nested properties (object type), recurse
		if nestedProps, ok := fieldMap["properties"].(map[string]any); ok {
			result = append(result, extractFieldsFromProperties(nestedProps, fullName)...)
			continue
		}

		attrs := make(map[string]any)
		if fieldType, ok := fieldMap["type"]; ok {
			attrs["type"] = fieldType
		}

		result = append(result, OutputLogLabelFields{
			Field:      fullName,
			Attributes: attrs,
		})

		// Also emit multi-fields (e.g. <field>.keyword) so callers that need
		// an aggregatable variant of a text field can find it in this list.
		if multiFields, ok := fieldMap["fields"].(map[string]any); ok {
			for subName, subData := range multiFields {
				subMap, ok := subData.(map[string]any)
				if !ok {
					continue
				}
				subAttrs := make(map[string]any)
				if subType, ok := subMap["type"]; ok {
					subAttrs["type"] = subType
				}
				result = append(result, OutputLogLabelFields{
					Field:      fullName + "." + subName,
					Attributes: subAttrs,
				})
			}
		}
	}
	return result
}

// QueryLogGroup implements LogGroupSource for Elasticsearch SaaS.
// Uses ES terms aggregation to group error/critical logs by message, namespace, and workload.
// QueryLogGroup implements LogGroupSource for Elasticsearch SaaS (Loki-style).
//
// Like the agent ElasticSource variant, it fetches raw error/critical/fatal log
// documents from the selected index via QueryLogs (which parses both Fluent-Bit
// and OTel-native doc shapes through ParseSourceMap) and groups them in-memory
// via the shared groupESLogsByPattern, instead of a terms aggregation on
// hardcoded Fluent-Bit keyword fields that returned nothing for OTel indices.
// The time range is injected by finalizeESLogQueryBody inside QueryLogs.
func (e *ElasticSaasSource) QueryLogGroup(ctx *security.RequestContext, req FetchLogGroupRequest) (LogGroupOutput, error) {
	// When the caller doesn't pick an index, prefer the account's configured log
	// index (per-account index_account_mapping → top-level log_index, both resolved
	// into cfg.LogIndex) over scanning every index on the cluster. Fall back to "*"
	// only when nothing is configured, matching the prior behaviour.
	index := common.GetString(req.Request, "index")
	if index == "" {
		if cfg, cfgErr := GetElasticsearchConfig(ctx, req.AccountId); cfgErr == nil && cfg.LogIndex != "" {
			index = cfg.LogIndex
		} else {
			index = "*"
		}
	}
	selectedNamespace := common.GetString(req.Request, "selectedNamespace")
	selectedWorkload := common.GetString(req.Request, "selectedWorkload")

	body, err := json.Marshal(map[string]any{
		"query": esLogGroupErrorQuery(),
		"sort":  esLogGroupSort(),
	})
	if err != nil {
		return LogGroupOutput{}, fmt.Errorf("es_saas.QueryLogGroup: failed to marshal query: %w", err)
	}

	logs, err := e.QueryLogs(ctx, FetchLogRequest{
		AccountId: req.AccountId,
		Query:     string(body),
		Request:   map[string]any{"index": index, "query_type": "dsl"},
		StartTime: req.StartTime,
		EndTime:   req.EndTime,
		Limit:     esLogGroupFetchLimit,
	})
	if err != nil {
		return LogGroupOutput{}, fmt.Errorf("es_saas.QueryLogGroup: failed to fetch logs: %w", err)
	}

	return groupESLogsByPattern(logs, selectedNamespace, selectedWorkload, req.EndTime), nil
}
