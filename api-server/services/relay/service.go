package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"net"
	"net/http"
	"nudgebee/services/common"
	"nudgebee/services/config"
	"nudgebee/services/internal/database"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
)

const errMsgAgentNotConnected = "agent not connected"

// ErrAgentNotConnected is returned when the relay answers that the account's agent
// is not connected. Its message stays "agent not connected", since callers also
// match on the string.
//
// It is a different value from account.ErrAgentNotConnected, which the account
// package returns from its own status lookup before any relay call.
var ErrAgentNotConnected = errors.New(errMsgAgentNotConnected)

// ErrResponseTooLarge is returned when a relay response exceeds
// config.RelayMaxResponseBytes. Callers get it instead of the data; it is not retried.
var ErrResponseTooLarge = errors.New("relay: response too large")

// AgentError is a failure the agent reported in a reply the relay delivered with
// HTTP 200. The relay passes the agent's envelope through unchanged, so the agent's
// own status sits in the body: 500 for a handler error, 504 for a task timeout,
// 413 when the reply was too large to deliver. Execute returns it together with the
// body, so a caller that reads the agent's failure envelope still can.
type AgentError struct {
	StatusCode int
	Message    string
}

func (e *AgentError) Error() string {
	return fmt.Sprintf("agent answered %d: %s", e.StatusCode, e.Message)
}

// TooLarge reports whether the agent's reply was too large to deliver; the caller
// has to ask for less data.
func (e *AgentError) TooLarge() bool {
	return e.StatusCode == http.StatusRequestEntityTooLarge
}

// agentReplyError returns the agent's failure carried in a 200 reply, or nil. The
// Go agent puts the message in data.error, the relay's own "too large" reply puts
// it in data as a string.
func agentReplyError(reply map[string]any) *AgentError {
	status, ok := reply["status_code"].(float64)
	if !ok || status < 400 {
		return nil
	}
	message := agentErrorMessage(reply["data"])
	// A failure's data can be a whole payload rather than a message; keep logs and
	// error text readable.
	if len(message) > maxAgentErrorMessage {
		message = message[:maxAgentErrorMessage] + "…"
	}
	if message == "" {
		message = "no message"
	}
	return &AgentError{StatusCode: int(status), Message: message}
}

const maxAgentErrorMessage = 1024

// agentErrorMessage finds the message in a failure's data: a plain string (the
// relay's "too large" reply), a JSON-encoded {"error": ...} string (the proxy
// agent), or a map with error / msg, possibly one data level down.
func agentErrorMessage(data any) string {
	switch d := data.(type) {
	case string:
		var decoded map[string]any
		if json.Unmarshal([]byte(d), &decoded) == nil {
			if message := agentErrorMessage(decoded); message != "" {
				return message
			}
		}
		return d
	case map[string]any:
		for _, key := range []string{"error", "msg"} {
			if message, _ := d[key].(string); message != "" {
				return message
			}
		}
		return agentErrorMessage(d["data"])
	}
	return ""
}

// readRelayBody reads a relay response body up to the configured cap. The body is
// decoded into generic maps, which costs several times its size in memory: an
// uncapped 147 MB metrics response OOM-killed the API pod, taking every user's
// requests with it. One caller's oversized answer now fails on its own.
func readRelayBody(body io.Reader) ([]byte, error) {
	limit := config.Config.RelayMaxResponseBytes
	// limit+1 below would overflow at the maximum and make the reader return nothing.
	if limit <= 0 || limit == math.MaxInt64 {
		return io.ReadAll(body)
	}
	data, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%w: over the %d-byte limit", ErrResponseTooLarge, limit)
	}
	return data, nil
}

var relayHttpClient *http.Client

func init() {
	transport := &http.Transport{
		DialContext: (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		MaxIdleConns:        50,
		MaxIdleConnsPerHost: 50,
		IdleConnTimeout:     90 * time.Second,
		TLSHandshakeTimeout: 10 * time.Second,
		ForceAttemptHTTP2:   true,
	}
	relayHttpClient = &http.Client{
		Transport: otelhttp.NewTransport(transport),
	}
}

func isRetryableError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
		return true
	}
	if errors.Is(err, syscall.ECONNRESET) {
		return true
	}
	var netErr *net.OpError
	return errors.As(err, &netErr)
}

const metricsProviderCacheTTL = 10 * time.Minute

type metricsProviderCacheEntry struct {
	value     string
	expiresAt time.Time
}

// metricsProviderCache memoizes nonAgentMetricsProvider per account.
// ExecutePrometheus is invoked per node inside knowledge-graph / discovery
// loops, so an uncached lookup would be one extra Metastore round-trip per
// call. An integration change drops the account's entry on every replica.
var metricsProviderCache = struct {
	sync.RWMutex
	entries map[string]metricsProviderCacheEntry
}{entries: make(map[string]metricsProviderCacheEntry)}

func init() {
	common.OnReplicaBroadcast(common.ChangeIntegration, common.ReplicaHandler{
		OnKeys: func(accountIds []string) {
			metricsProviderCache.Lock()
			defer metricsProviderCache.Unlock()
			for _, accountId := range accountIds {
				delete(metricsProviderCache.entries, accountId)
			}
		},
		OnAll: func() {
			metricsProviderCache.Lock()
			defer metricsProviderCache.Unlock()
			metricsProviderCache.entries = make(map[string]metricsProviderCacheEntry)
		},
	})
}

// nonAgentMetricsProvider returns the account's configured default metrics
// provider when it is a user-integrated backend (Datadog, Dynatrace, Splunk,
// OpenObserve, Elasticsearch, ...) rather than the agent's Prometheus AND the
// agent has no Prometheus connection of its own. ExecutePrometheus can only
// reach the agent's prometheus_queries_enricher action, so for those accounts
// the call can only fail ("not in light-action allowlist"). When the agent does
// report a Prometheus connection it can still answer these internal enrichers,
// so the agent path is kept even though a user provider is the default.
// Empty string means "use the agent path".
func nonAgentMetricsProvider(accountId string) string {
	metricsProviderCache.RLock()
	if entry, ok := metricsProviderCache.entries[accountId]; ok && time.Now().Before(entry.expiresAt) {
		metricsProviderCache.RUnlock()
		return entry.value
	}
	metricsProviderCache.RUnlock()

	providerType := queryNonAgentMetricsProvider(accountId)

	metricsProviderCache.Lock()
	metricsProviderCache.entries[accountId] = metricsProviderCacheEntry{
		value:     providerType,
		expiresAt: time.Now().Add(metricsProviderCacheTTL),
	}
	metricsProviderCache.Unlock()
	return providerType
}

func queryNonAgentMetricsProvider(accountId string) string {
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		slog.Error("relay: metrics provider lookup: no database manager", "account_id", accountId, "error", err)
		return ""
	}
	var providerType string
	err = dbms.QueryRowAndScan(&providerType, `
		SELECT i.type
		FROM integrations_cloud_accounts ica
		JOIN integrations i ON i.id = ica.integration_id
		WHERE ica.cloud_account_id = $1
			AND ica.default_metrics_provider = true
			AND i.source = 'user'
			AND i.type <> 'prometheus'
			AND NOT EXISTS (
				SELECT 1 FROM agent a
				WHERE a.cloud_account_id = ica.cloud_account_id
					AND a.type <> 'proxy'
					AND a.connection_status->>'prometheusConnection' = 'true'
			)
		LIMIT 1`, accountId)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			slog.Error("relay: metrics provider lookup failed", "account_id", accountId, "error", err)
		}
		return ""
	}
	return providerType
}

func ExecutePrometheus(accountId string, startTime time.Time, endTime time.Time, queriesMap map[string]string, instant bool) (map[string]any, error) {
	return ExecutePrometheusWithStep(accountId, startTime, endTime, queriesMap, instant, 0)
}

// ExecutePrometheusWithStep is ExecutePrometheus with the range query's step, in
// seconds. Zero leaves the agent on its own default (60s), which is what every
// existing caller gets through ExecutePrometheus. A caller that knows how many
// points it can use — a dashboard panel a few hundred pixels wide — sends one so
// a 7-day range is ~200 points per series rather than 10k.
func ExecutePrometheusWithStep(accountId string, startTime time.Time, endTime time.Time, queriesMap map[string]string, instant bool, stepSeconds int) (map[string]any, error) {

	if provider := nonAgentMetricsProvider(accountId); provider != "" {
		slog.Warn("relay: skipping prometheus_queries_enricher; account uses a non-agent metrics provider",
			"account_id", accountId, "metrics_provider", provider)
		return map[string]any{}, fmt.Errorf("relay: metrics provider %q is not the agent Prometheus; prometheus_queries_enricher not applicable", provider)
	}

	relayResponse, err := Execute(RelayExecuteRequest{
		Body: ActionExecuteBody{
			AccountID:    accountId,
			ActionName:   "prometheus_queries_enricher",
			ActionParams: prometheusActionParams(startTime, endTime, queriesMap, instant, stepSeconds),
			Origin:       "services-server",
		},
		NoSinks: true,
		Cache:   false,
	})

	if err != nil {
		if err.Error() == errMsgAgentNotConnected {
			slog.Warn("relay: agent not connected", "account_id", accountId, "error", err)
		} else {
			slog.Error("relay: unable to process request", "error", err)
		}
		return map[string]any{}, err
	}

	relayDataAny := relayResponse["data"]
	if relayDataAny == nil {
		slog.Error("relay: unable to process request", "response", slog.AnyValue(relayResponse))
		return map[string]any{}, errors.New("relay: unable to execute relay query")
	}

	relayData, ok := relayDataAny.(map[string]any)
	if !ok {
		slog.Error("relay: unable to process request", "response", slog.AnyValue(relayResponse))
		return map[string]any{}, errors.New("relay: unable to execute relay query")
	}

	if relayData["success"] != nil {
		if success, ok := relayData["success"].(bool); !ok || !success {
			slog.Error("relay: relay query success is false",
				"relay_error_code", relayData["error_code"],
				"relay_msg", relayData["msg"],
				"response", slog.AnyValue(relayData))
			return map[string]any{}, errors.New("relay: unable to execute relay query")
		}
	}

	findingsAny, ok := relayData["findings"]
	if !ok {
		slog.Error("relay: relay findings not found", "response", slog.AnyValue(relayData))
		return map[string]any{}, errors.New("relay: unable to execute relay query")
	}

	findingsArray, ok := findingsAny.([]any)
	if !ok {
		slog.Error("relay: relay findings not an array", "response", slog.AnyValue(relayData))
		return map[string]any{}, errors.New("relay: unable to execute relay query")
	}

	if len(findingsArray) == 0 {
		slog.Warn("relay: relay findings is empty", "response", slog.AnyValue(relayData))
		return map[string]any{}, errors.New("relay: unable to execute relay query")
	}

	findingMap, ok := findingsArray[0].(map[string]any)
	if !ok {
		slog.Error("relay: relay findings not an object", "response", slog.AnyValue(findingsArray[0]))
		return map[string]any{}, errors.New("relay: unable to execute relay query")
	}

	evidenceAny := findingMap["evidence"]
	if evidenceAny == nil {
		slog.Error("relay: relay findings evidence not found", "response", slog.AnyValue(findingMap))
		return map[string]any{}, errors.New("relay: unable to execute relay query")
	}

	evidenceArray, ok := evidenceAny.([]any)
	if !ok {
		slog.Error("relay: relay findings evidence not an array", "response", slog.AnyValue(evidenceAny))
		return map[string]any{}, errors.New("relay: unable to execute relay query")
	}

	if len(evidenceArray) == 0 {
		slog.Error("relay: evidence is empty", "response", slog.AnyValue(evidenceArray))
		return map[string]any{}, errors.New("relay: unable to execute relay query")
	}

	evidenceMap, ok := evidenceArray[0].(map[string]any)
	if !ok {
		slog.Error("relay: relay findings evidence not an object", "response", slog.AnyValue(evidenceArray[0]))
		return map[string]any{}, errors.New("relay: unable to execute relay query")
	}

	evidenceData := evidenceMap["data"]
	if evidenceData == nil {
		slog.Error("relay: relay findings evidence data not found", "response", slog.AnyValue(evidenceMap))
		return map[string]any{}, errors.New("relay: unable to execute relay query")
	}

	dataMapArray := []map[string]any{}
	evidenceDataStr, ok := evidenceData.(string)
	if !ok {
		slog.Error("relay: relay findings evidence data not a string", "response", slog.AnyValue(evidenceData))
		return map[string]any{}, errors.New("relay: unable to execute relay query")
	}
	err = common.UnmarshalJson([]byte(evidenceDataStr), &dataMapArray)
	if err != nil {
		slog.Error("relay: relay findings evidence data not an array", "response", slog.AnyValue(evidenceData))
		return map[string]any{}, errors.New("relay: unable to execute relay query")
	}

	if len(dataMapArray) == 0 {
		slog.Error("relay: no data in findings", "response", slog.AnyValue(evidenceData))
		return map[string]any{}, errors.New("relay: unable to execute relay query")
	}

	dataResponse := dataMapArray[0]

	dataStr := dataResponse["data"]
	if dataStr == nil {
		slog.Error("relay: no data in evidence", "response", slog.AnyValue(dataResponse))
		return map[string]any{}, errors.New("relay: unable to execute relay query")
	}

	dataMap := map[string]any{}
	dataStrVal, ok := dataStr.(string)
	if !ok {
		return map[string]any{}, errors.New("relay: data is not a string")
	}
	err = common.UnmarshalJson([]byte(dataStrVal), &dataMap)
	if err != nil {
		return map[string]any{}, err
	}

	return dataMap, nil
}

// prometheusActionParams is the body of a prometheus_queries_enricher call.
//
// The relay/agent interpret these timestamps as actual UTC. time.Now()
// returns local time, and Format("...UTC") only appends a literal "UTC"
// label — it doesn't convert the value. Without the explicit .UTC()
// conversion, a host in IST sends "18:17 UTC" when it means "12:47 UTC",
// putting the query 5.5h in the future and causing Prometheus to return
// an empty result set. Reproduces locally when api-server runs outside a
// UTC container (every flow-source resolver that calls ExecutePrometheus
// silently degrades to no resolution).
//
// Both `step` and `steps`: prometheus_queries_enricher historically reads
// `steps`, but relay-server only recognises `step` — when it is missing the
// relay fills in a window-derived default under `step`, and the agent reads
// `step` before `steps`, so a caller's `steps` alone is silently overridden.
// Omitted at zero so the relay/agent default applies rather than a literal "0".
func prometheusActionParams(startTime, endTime time.Time, queriesMap map[string]string, instant bool, stepSeconds int) map[string]any {
	promsqlQueries := make([]map[string]any, 0, len(queriesMap))
	for key, query := range queriesMap {
		promsqlQueries = append(promsqlQueries, map[string]any{
			"key":   key,
			"query": query,
		})
	}
	params := map[string]any{
		"duration": map[string]any{
			"ends_at":   endTime.UTC().Format("2006-01-02 15:04:05 UTC"),   // nosemgrep: nb-time-utc-layout -- relay-server parses it (pkg/utils/prometheus_step.go parseTimestamp backendFormat)
			"starts_at": startTime.UTC().Format("2006-01-02 15:04:05 UTC"), // nosemgrep: nb-time-utc-layout -- relay-server parses it (pkg/utils/prometheus_step.go parseTimestamp backendFormat)
		},
		"promql_query":   "",
		"promql_queries": promsqlQueries,
		"instant":        instant,
	}
	if stepSeconds > 0 {
		step := strconv.Itoa(stepSeconds)
		params["step"] = step
		params["steps"] = step
	}
	return params
}

func ExecuteAndExtractResponse(relayRequest RelayExecuteRequest) (map[string]any, map[string]any, error) {
	return ExecuteAndExtractResponseContext(context.Background(), relayRequest)
}

// ExecuteAndExtractResponseContext is ExecuteAndExtractResponse that stops when ctx is done.
func ExecuteAndExtractResponseContext(ctx context.Context, relayRequest RelayExecuteRequest) (map[string]any, map[string]any, error) {
	relayResponse, err := ExecuteContext(ctx, relayRequest)

	if err != nil {
		return nil, nil, err
	}

	relayDataAny := relayResponse["data"]
	if relayDataAny == nil {
		slog.Error("relay: unable to process request", "response", slog.AnyValue(relayResponse))
		return nil, nil, errors.New("relay: unable to execute relay query")
	}

	relayData, ok := relayDataAny.(map[string]any)
	if !ok {
		slog.Error("relay: unable to process request", "response", slog.AnyValue(relayResponse))
		return nil, nil, errors.New("relay: unable to execute relay query")
	}

	if relayData["success"] != nil {
		if success, ok := relayData["success"].(bool); !ok || !success {
			slog.Error("relay: relay query success is false",
				"relay_error_code", relayData["error_code"],
				"relay_msg", relayData["msg"],
				"response", slog.AnyValue(relayData))
			return nil, nil, fmt.Errorf("relay: unable to execute relay query -  %v", relayData["msg"])
		}
	}

	findingsAny, ok := relayData["findings"]
	if !ok {
		slog.Error("relay: relay findings not found", "response", slog.AnyValue(relayData))
		return nil, nil, errors.New("relay: unable to execute relay query")
	}

	findingsArray, ok := findingsAny.([]any)
	if !ok {
		slog.Error("relay: relay findings not an array", "response", slog.AnyValue(relayData))
		return nil, nil, errors.New("relay: unable to execute relay query")
	}

	if len(findingsArray) == 0 {
		slog.Warn("relay: relay findings is empty", "response", slog.AnyValue(relayData))
		return nil, nil, errors.New("relay: unable to execute relay query")
	}

	findingMap, ok := findingsArray[0].(map[string]any)
	if !ok {
		slog.Error("relay: relay findings not an object", "response", slog.AnyValue(findingsArray[0]))
		return nil, nil, errors.New("relay: unable to execute relay query")
	}

	evidenceAny := findingMap["evidence"]
	if evidenceAny == nil {
		slog.Error("relay: relay findings evidence not found", "response", slog.AnyValue(findingMap))
		return nil, nil, errors.New("relay: unable to execute relay query")
	}

	evidenceArray, ok := evidenceAny.([]any)
	if !ok {
		slog.Error("relay: relay findings evidence not an array", "response", slog.AnyValue(evidenceAny))
		return nil, nil, errors.New("relay: unable to execute relay query")
	}

	if len(evidenceArray) == 0 {
		slog.Error("relay: evidence is empty", "response", slog.AnyValue(evidenceArray))
		return nil, nil, errors.New("relay: unable to execute relay query")
	}

	evidenceMap, ok := evidenceArray[0].(map[string]any)
	if !ok {
		slog.Error("relay: relay findings evidence not an object", "response", slog.AnyValue(evidenceArray[0]))
		return nil, nil, errors.New("relay: unable to execute relay query")
	}

	evidenceData := evidenceMap["data"]
	if evidenceData == nil {
		slog.Error("relay: relay findings evidence data not found", "response", slog.AnyValue(evidenceMap))
		return nil, nil, errors.New("relay: unable to execute relay query")
	}

	evidenceDataString, ok := evidenceData.(string)
	if !ok {
		slog.Error("relay: relay findings evidence data not a string", "response", slog.AnyValue(evidenceData))
		return nil, nil, errors.New("relay: unable to execute relay query")
	}
	responseArr := []map[string]any{}
	err = json.Unmarshal([]byte(evidenceDataString), &responseArr)
	if err != nil {
		slog.Error("relay: relay findings evidence data not an array", "response", slog.AnyValue(evidenceData))
	}
	if len(responseArr) == 0 {
		return nil, nil, errors.New("relay: unable to execute relay query")
	}
	agentActionResponse := responseArr[0]
	additionalInfo, ok := agentActionResponse["additional_info"].(map[string]any)
	if !ok {
		additionalInfo = map[string]any{}
	}
	return agentActionResponse, additionalInfo, nil
}

//go:noinline
func Execute(relayRequest RelayExecuteRequest) (map[string]any, error) {
	return ExecuteContext(context.Background(), relayRequest)
}

// ExecuteContext is Execute that stops when ctx is done: the in-flight HTTP
// call is canceled and no further retry is attempted.
func ExecuteContext(ctx context.Context, relayRequest RelayExecuteRequest) (map[string]any, error) {
	data := make(map[string]any)

	maxRetries := 3
	if relayRequest.MaxAttempts > 0 {
		maxRetries = relayRequest.MaxAttempts
	}
	baseRetryInterval := 2 * time.Second

	// Extract Account ID for better logging
	accountID := relayRequest.Body.AccountID // Adjust this based on actual struct field

	// Requests routed to the in-cluster k8s agent are pointless when that agent
	// is not registered — the relay answers every one of them with a 503
	// "agent not connected". Most accounts on this path have no live agent
	// (their clusters were decommissioned, or were only ever POCs), and each
	// caller fans out over a dozen actions per event / graph build, so the
	// round-trips dominated relay traffic. Skipping them here covers every
	// caller at once, including one that disconnects mid-run.
	//
	// Only the k8s path is gated: proxy-targeted requests (AgentType "proxy")
	// have their own registration and are left alone.
	if relayRequest.AgentType == "" || relayRequest.AgentType == k8sAgentType {
		if !AgentConnected(accountID) {
			slog.Debug("relay: skipping request, k8s agent not connected",
				"account_id", accountID, "action", relayRequest.Body.ActionName)
			return data, ErrAgentNotConnected
		}
	}

	timeout := time.Duration(relayRequest.TimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 180 * time.Second
	}

	for attempt := 0; attempt < maxRetries; attempt++ {
		// Tell the relay (and through it the agent) when this attempt stops
		// waiting: the HTTP timeout, or ctx's deadline when that comes first.
		wait := timeout
		if dl, ok := ctx.Deadline(); ok && time.Until(dl) < wait {
			wait = time.Until(dl)
		}
		// At least 1: 0 would read as "no timeout" at the relay.
		relayRequest.TimeoutSeconds = max(1, int(math.Ceil(wait.Seconds())))

		// Create body fresh each attempt — bytes.Reader is consumed after first read
		reqBody := common.HttpWithJsonBody(relayRequest)
		headers := map[string]string{
			"Content-Type": "application/json",
			"Accept":       "application/json",
			"X-SECRET-KEY": config.Config.RelayServerSecretKey,
		}
		if relayRequest.AgentType != "" {
			headers["X-NB-Agent-Type"] = relayRequest.AgentType
		}
		resp, err := common.HttpPost(fmt.Sprintf("%s/request", config.Config.RelayServerEndpoint), common.HttpWithClient(relayHttpClient), common.HttpWithHeaders(headers), reqBody, common.HttpWithTimeout(timeout), common.HttpWithContext(ctx))

		retryDelay := baseRetryInterval * time.Duration(1<<uint(attempt))

		if err != nil {
			if ctx.Err() != nil {
				return data, ctx.Err()
			}
			if isRetryableError(err) && attempt < maxRetries-1 {
				slog.Warn("relay: Transient error sending request, retrying..", "account_id", accountID, "attempt", attempt+1, "max_retries", maxRetries, "error", err)
				if !sleepContext(ctx, retryDelay) {
					return data, ctx.Err()
				}
				continue
			}
			slog.Error("relay: Failed to send request to relay server", "account_id", accountID, "error", err)
			return data, errors.New("unable to consume relay API")
		}

		if resp.StatusCode == 401 {
			if closeErr := resp.Body.Close(); closeErr != nil {
				slog.Warn("relay: error closing response body", "error", closeErr)
			}
			slog.Warn("relay: Unauthorized access", "account_id", accountID, "status", resp.StatusCode)
			return data, errors.New("relay: unauthorized")
		}
		if resp.StatusCode == 504 {
			if closeErr := resp.Body.Close(); closeErr != nil {
				slog.Warn("relay: error closing response body", "error", closeErr)
			}
			slog.Warn("relay: Relay server request timeout", "account_id", accountID, "status", resp.StatusCode)
			return data, errors.New("relay: request timeout")
		}

		jsonBody, readErr := readRelayBody(resp.Body)
		if closeErr := resp.Body.Close(); closeErr != nil {
			slog.Warn("relay: error closing response body", "error", closeErr)
		}

		if readErr != nil {
			if errors.Is(readErr, ErrResponseTooLarge) {
				slog.Error("relay: response rejected", "account_id", accountID, "action", relayRequest.Body.ActionName, "error", readErr)
				return data, readErr
			}
			if ctx.Err() != nil {
				return data, ctx.Err()
			}
			if isRetryableError(readErr) && attempt < maxRetries-1 {
				slog.Warn("relay: Transient error reading response body, retrying..", "account_id", accountID, "attempt", attempt+1, "max_retries", maxRetries, "error", readErr)
				if !sleepContext(ctx, retryDelay) {
					return data, ctx.Err()
				}
				continue
			}
			slog.Error("relay: Failed to read response body", "account_id", accountID, "error", readErr)
			return data, errors.New("relay: failed to read response body")
		}

		switch resp.StatusCode {
		case 400, 503:
			// Check if error matches "Agent not found/connected"
			var errorResponse struct {
				Errors []struct {
					Code    int    `json:"code"`
					Message string `json:"message"`
				} `json:"errors"`
			}

			if err := common.UnmarshalJson(jsonBody, &errorResponse); err == nil {
				for _, e := range errorResponse.Errors {
					if (e.Code == 400 || e.Code == 503) && e.Message == errMsgAgentNotConnected {
						slog.Warn("relay: Agent not found/connected", "account_id", accountID)
						return data, ErrAgentNotConnected
					} else {
						slog.Error("relay: Bad Request", "account_id", accountID, "error_code", e.Code, "error_message", e.Message)
						return data, errors.New("relay: request failed")
					}
				}
			} else {
				return data, errors.New("relay: request failed")
			}
		case 200:
			// Successful response
			responseData := map[string]any{}
			err = common.UnmarshalJson(jsonBody, &responseData)
			if err != nil {
				slog.Error("relay: Failed to parse response JSON", "account_id", accountID, "error", err)
				return data, errors.New("relay: failed to parse response")
			}

			if agentErr := agentReplyError(responseData); agentErr != nil {
				slog.Warn("relay: agent answered with an error", "account_id", accountID,
					"action", relayRequest.Body.ActionName, "agent_status", agentErr.StatusCode, "error", agentErr.Message)
				return responseData, agentErr
			}

			if responseDataMap, ok := responseData["data"].(map[string]interface{}); ok {
				if errorMsg, ok := responseDataMap["error_msg"].(string); ok {
					slog.Warn("relay: Received error message from relay", "account_id", accountID, "error_msg", errorMsg)
					return responseData, common.ErrorBadRequest("relay: operation failed")
				}
			}

			slog.Info("relay: Successfully fetched data from relay", "account_id", accountID, "status", resp.StatusCode)
			return responseData, nil
		default:
			slog.Error("relay: Unexpected error while fetching data from relay", "account_id", accountID, "status", resp.StatusCode)
			return nil, errors.New("relay: unexpected error")
		}
	}

	slog.Error("relay: Max retries reached, aborting", "account_id", accountID)
	return data, errors.New("agent not found/connected after max retries")
}

// sleepContext waits d, returning false if ctx ends first.
func sleepContext(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

func ExecuteRelayProxyApi(accountID string, params map[string]any, apiPath string) (map[string]any, error) {
	data := make(map[string]any)

	// Same gate as Execute: this path carries no agent type, so the relay routes
	// it to the account's k8s agent and rejects it outright when that agent is
	// gone. See AgentConnected.
	if !AgentConnected(accountID) {
		slog.Debug("relay: skipping proxy api request, k8s agent not connected",
			"account_id", accountID, "api_path", apiPath)
		return data, ErrAgentNotConnected
	}

	maxRetries := 3
	baseRetryInterval := 2 * time.Second

	for attempt := 0; attempt < maxRetries; attempt++ {
		resp, err := common.HttpGet(fmt.Sprintf("%s/%s", config.Config.RelayServerEndpoint, apiPath), common.HttpWithClient(relayHttpClient), common.HttpWithHeaders(map[string]string{
			"Content-Type":    "application/json",
			"Accept":          "application/json",
			"X-SECRET-KEY":    config.Config.RelayServerSecretKey,
			"X-NB-ACCOUNT-ID": accountID,
		}), common.HttpWithTimeout(time.Second*time.Duration(120)))

		retryDelay := baseRetryInterval * time.Duration(1<<uint(attempt))

		if err != nil {
			if isRetryableError(err) && attempt < maxRetries-1 {
				slog.Warn("relay: Transient error sending request, retrying..", "account_id", accountID, "attempt", attempt+1, "max_retries", maxRetries, "error", err)
				time.Sleep(retryDelay)
				continue
			}
			slog.Error("relay: Failed to send request to relay server", "account_id", accountID, "error", err)
			return data, errors.New("unable to consume relay API")
		}

		if resp.StatusCode == 401 {
			if closeErr := resp.Body.Close(); closeErr != nil {
				slog.Warn("relay: error closing response body", "error", closeErr)
			}
			slog.Warn("relay: Unauthorized access", "account_id", accountID, "status", resp.StatusCode)
			return data, errors.New("relay: unauthorized")
		}
		if resp.StatusCode == 504 {
			if closeErr := resp.Body.Close(); closeErr != nil {
				slog.Warn("relay: error closing response body", "error", closeErr)
			}
			slog.Warn("relay: Relay server request timeout", "account_id", accountID, "status", resp.StatusCode)
			return data, errors.New("relay: request timeout")
		}

		jsonBody, readErr := readRelayBody(resp.Body)
		if closeErr := resp.Body.Close(); closeErr != nil {
			slog.Warn("relay: error closing response body", "error", closeErr)
		}

		if readErr != nil {
			if errors.Is(readErr, ErrResponseTooLarge) {
				slog.Error("relay: response rejected", "account_id", accountID, "api_path", apiPath, "error", readErr)
				return data, readErr
			}
			if isRetryableError(readErr) && attempt < maxRetries-1 {
				slog.Warn("relay: Transient error reading response body, retrying..", "account_id", accountID, "attempt", attempt+1, "max_retries", maxRetries, "error", readErr)
				time.Sleep(retryDelay)
				continue
			}
			slog.Error("relay: Failed to read response body", "account_id", accountID, "error", readErr)
			return data, errors.New("relay: failed to read response body")
		}

		switch resp.StatusCode {
		case 400, 503:
			// Check if error matches "Agent not found/connected"
			var errorResponse struct {
				Errors []struct {
					Code    int    `json:"code"`
					Message string `json:"message"`
				} `json:"errors"`
			}

			if err := common.UnmarshalJson(jsonBody, &errorResponse); err == nil {
				for _, e := range errorResponse.Errors {
					if (e.Code == 400 || e.Code == 503) && e.Message == errMsgAgentNotConnected {
						slog.Warn("relay: Agent not found/connected", "account_id", accountID)
						return data, ErrAgentNotConnected
					} else {
						slog.Error("relay: Bad Request", "account_id", accountID, "error_code", e.Code, "error_message", e.Message)
						return data, errors.New("relay: request failed")
					}
				}
			} else {
				return data, errors.New("relay: request failed")
			}
		case 200:
			// Successful response
			responseData := map[string]any{}
			err = common.UnmarshalJson(jsonBody, &responseData)
			if err != nil {
				slog.Error("relay: Failed to parse response JSON", "account_id", accountID, "error", err)
				return data, errors.New("relay: failed to parse response")
			}

			if responseDataMap, ok := responseData["data"].(map[string]interface{}); ok {
				if errorMsg, ok := responseDataMap["error_msg"].(string); ok {
					slog.Warn("relay: Received error message from relay", "account_id", accountID, "error_msg", errorMsg)
					return responseData, common.ErrorBadRequest("relay: operation failed")
				}
			}

			slog.Info("relay: Successfully fetched data from relay", "account_id", accountID, "status", resp.StatusCode)
			return responseData, nil
		default:
			slog.Error("relay: Unexpected error while fetching data from relay", "account_id", accountID, "status", resp.StatusCode)
			return nil, errors.New("relay: unexpected error")
		}
	}

	slog.Error("relay: Max retries reached, aborting", "account_id", accountID)
	return data, errors.New("agent not found/connected after max retries")
}

func PodActionExecutor(accountId string, podName string, namespace string, action string, params map[string]any) (map[string]any, error) {
	actionParams := map[string]any{
		"name":      podName,
		"namespace": namespace,
	}
	// append params to actionParams
	maps.Copy(actionParams, params)

	relayRequest := RelayExecuteRequest{
		Body: ActionExecuteBody{
			AccountID:    accountId,
			ActionName:   action,
			ActionParams: actionParams,
		},
	}
	evidence, err := Execute(relayRequest)

	if err != nil {
		return map[string]any{}, err
	}
	return evidence, nil
}

func CommandExecutor(accountId string, command string, secretName string, envFromSecret map[string]string) (map[string]any, error) {

	if accountId == "" {
		return map[string]any{}, errors.New("account_id is required")
	}

	if command == "" {
		return map[string]any{}, errors.New("command is required")
	}

	actionName := "pod_script_run_enricher"
	actionParams := map[string]any{
		"image":    config.Config.LlmServerShellImage,
		"command":  command,
		"pod_name": "nb-services-" + uuid.NewString(),
	}

	if secretName != "" {
		if strings.Contains(secretName, "/") {
			namespaceAndSecret := strings.Split(secretName, "/")
			actionParams["namespace"] = namespaceAndSecret[0]
			actionParams["secret"] = namespaceAndSecret[1]
		} else {
			actionParams["secret"] = secretName
		}
	}

	actionParams["env_from_secret_keys"] = envFromSecret

	relayRequest := RelayExecuteRequest{
		Body: ActionExecuteBody{
			AccountID:    accountId,
			ActionName:   actionName,
			ActionParams: actionParams,
		},
		TimeoutSeconds: config.Config.ServicesServerRelayCommandExecutionTimeoutSeconds,
	}
	evidence, _, err := ExecuteAndExtractResponse(relayRequest)

	if err != nil {
		return map[string]any{}, err
	}

	if evidenceData, ok := evidence["data"].(string); ok {
		evidenceMap := map[string]any{}
		err = common.UnmarshalJson([]byte(evidenceData), &evidenceMap)
		if err != nil {
			return map[string]any{}, err
		}
		return evidenceMap, nil
	}

	return map[string]any{}, errors.New("unable to execute command")
}

func FormatEvidenceResponseFromAgent(title string, data map[string]any) (map[string]any, error) {
	// Check if "data" exists in response
	findingsData, ok := data["data"].(map[string]any)
	if !ok {
		return map[string]any{}, fmt.Errorf("event: failed to fetch metrics from server: response data is empty")
	}

	// Check if "findings" exists and has elements
	findings, ok := findingsData["findings"].([]any)
	if !ok || len(findings) == 0 {
		return findingsData, nil
	}

	// Get first finding
	firstFinding, ok := findings[0].(map[string]any)
	if !ok {
		return map[string]any{}, fmt.Errorf("event: failed to fetch metrics from server: invalid findings structure")
	}

	// Check if "evidence" exists and has elements
	evidence, ok := firstFinding["evidence"].([]any)
	if !ok || len(evidence) == 0 {
		return map[string]any{}, fmt.Errorf("event: failed to fetch metrics from server: response data evidence is empty")
	}

	// Get first evidence
	firstEvidence, ok := evidence[0].(map[string]any)
	if !ok {
		return map[string]any{}, fmt.Errorf("event: failed to fetch metrics from server: invalid evidence structure")
	}

	// Check if "data" exists in firstEvidence
	rawData, ok := firstEvidence["data"].(string)
	if !ok {
		return map[string]any{}, fmt.Errorf("event: failed to fetch metrics from server: response data evidence is empty")
	}

	// Parse JSON data
	var result []map[string]any
	if err := common.UnmarshalJson([]byte(rawData), &result); err != nil {
		return map[string]any{}, fmt.Errorf("event: failed to parse metrics data: %v", err)
	}

	if len(result) == 0 {
		return map[string]any{}, fmt.Errorf("event: failed to fetch metrics from server: parsed data is empty")
	}
	finalResult := result[0]
	finalResult["insight"] = make([]map[string]any, 0)

	// check if result has additional_info and ensure it's the correct type
	additionalInfo, ok := finalResult["additional_info"].(map[string]any)
	if !ok {
		additionalInfo = map[string]any{}
		finalResult["additional_info"] = additionalInfo
	}
	additionalInfo["title"] = title

	return finalResult, nil
}

// ProxyDatasourceConfig mirrors the relay server's DatasourceConfig model.
type ProxyDatasourceConfig struct {
	ID               string            `json:"id"`
	Type             string            `json:"type"`
	ProxyType        string            `json:"proxy_type"`
	Name             string            `json:"name,omitempty"`
	Config           map[string]any    `json:"config"`
	Credentials      map[string]string `json:"credentials,omitempty"`
	CredentialSource string            `json:"credential_source"`
	CredentialRef    string            `json:"credential_ref,omitempty"`

	// CredentialsEnc carries credentials sealed to the forager's own key at
	// save time (the `credentials_enc` config value); EncKeyID names that
	// key. Set instead of Credentials for integrations whose credentials
	// must never be readable by the relay or the broker.
	CredentialsEnc string `json:"credentials_enc,omitempty"`
	EncKeyID       string `json:"enc_key_id,omitempty"`
}

// PushProxyConfig sends the full datasource config list for an account to the relay server,
// which forwards it to the connected proxy agent over WebSocket.
// If the agent is offline, the relay returns 202 and the config syncs on reconnect.
func PushProxyConfig(accountID string, datasources []ProxyDatasourceConfig) {
	go pushProxyConfigAsync(accountID, datasources)
}

// TestProxyDatasourceConfig sends a single datasource config to the relay for
// the proxy agent to validate connectivity. Returns nil on success, error on failure.
func TestProxyDatasourceConfig(accountID string, datasource ProxyDatasourceConfig) error {
	payload := map[string]any{
		"account_id": accountID,
		"datasource": datasource,
	}

	resp, err := common.HttpPost(
		fmt.Sprintf("%s/proxy/config/test", config.Config.RelayServerEndpoint),
		common.HttpWithClient(relayHttpClient),
		common.HttpWithHeaders(map[string]string{
			"Content-Type": "application/json",
			"Accept":       "application/json",
			"X-SECRET-KEY": config.Config.RelayServerSecretKey,
		}),
		common.HttpWithJsonBody(payload),
		common.HttpWithTimeout(25*time.Second),
	)
	if err != nil {
		return fmt.Errorf("failed to reach relay server for config test: %w", err)
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil {
			slog.Warn("relay: error closing response body", "error", closeErr)
		}
	}()

	body, readErr := io.ReadAll(resp.Body)
	if readErr != nil {
		return fmt.Errorf("failed to read relay test response: %w", readErr)
	}

	if resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusServiceUnavailable {
		var errResp struct {
			Errors []struct {
				Message string `json:"message"`
			} `json:"errors"`
		}
		if json.Unmarshal(body, &errResp) == nil && len(errResp.Errors) > 0 {
			return fmt.Errorf("%s", errResp.Errors[0].Message)
		}
		return fmt.Errorf("proxy agent not connected")
	}

	if resp.StatusCode == http.StatusGatewayTimeout {
		return fmt.Errorf("connection test timed out — agent may be unreachable or the target is not responding")
	}

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected relay response: %d", resp.StatusCode)
	}

	var result struct {
		Success bool   `json:"success"`
		Error   string `json:"error"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return fmt.Errorf("invalid relay test response: %w", err)
	}

	if !result.Success {
		return fmt.Errorf("%s", result.Error)
	}
	return nil
}

func pushProxyConfigAsync(accountID string, datasources []ProxyDatasourceConfig) {
	failed, queued, err := pushProxyConfig(accountID, datasources)
	switch {
	case err != nil:
		slog.Error("relay: proxy config push failed", "account_id", accountID, "error", err)
	case queued:
		slog.Info("relay: proxy config push queued; the agent is offline and syncs on reconnect", "account_id", accountID)
	default:
		for _, f := range failed {
			slog.Error("relay: forager did not apply a datasource",
				"account_id", accountID, "datasource_id", f.ID, "error_code", f.ErrorCode, "error", f.Error)
		}
		slog.Info("relay: proxy config push successful", "account_id", accountID, "failed_datasources", len(failed))
	}
}

// PushProxyConfigSync pushes like PushProxyConfig but waits for the
// forager's per-datasource ack, so a save can fail when the forager could
// not apply its datasource. queued means the agent was offline and the
// config syncs on reconnect (no ack yet).
func PushProxyConfigSync(accountID string, datasources []ProxyDatasourceConfig) (failed []ProxyDatasourceResult, queued bool, err error) {
	return pushProxyConfig(accountID, datasources)
}

// ProxyDatasourceResult is one datasource a forager reported as not applied.
type ProxyDatasourceResult = configSyncDatasourceResult

func pushProxyConfig(accountID string, datasources []ProxyDatasourceConfig) ([]configSyncDatasourceResult, bool, error) {
	payload := map[string]any{
		"account_id":  accountID,
		"datasources": datasources,
	}

	resp, err := common.HttpPost(
		fmt.Sprintf("%s/proxy/config/push", config.Config.RelayServerEndpoint),
		common.HttpWithClient(relayHttpClient),
		common.HttpWithHeaders(map[string]string{
			"Content-Type": "application/json",
			"Accept":       "application/json",
			"X-SECRET-KEY": config.Config.RelayServerSecretKey,
		}),
		common.HttpWithJsonBody(payload),
		common.HttpWithTimeout(30*time.Second),
	)
	if err != nil {
		return nil, false, err
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil {
			slog.Warn("relay: error closing response body", "error", closeErr)
		}
	}()

	switch resp.StatusCode {
	case http.StatusOK:
		// 200 carries the forager's ack; it lists each datasource's outcome
		// (foragers before per-datasource acks send none).
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		// The relay answers 200 with an error envelope when the agent's session
		// ended before it acked ("agent connection lost"); that is no ack.
		if reason, isErr := relayErrorReply(body); isErr {
			return nil, false, fmt.Errorf("the proxy agent did not confirm the config: %s", reason)
		}
		failed, sealRejected := parseConfigSyncAck(body)
		if sealRejected && OnForagerSealRejected != nil {
			OnForagerSealRejected(accountID)
		}
		return failed, false, nil
	case http.StatusAccepted:
		return nil, true, nil
	default:
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		return nil, false, fmt.Errorf("relay returned %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
}

// OnForagerSealRejected, when set, is told the account whose forager refused
// sealed credentials because they were sealed to another key, so they can be
// sealed again to the key it holds now (see core.RequestForagerReseal).
var OnForagerSealRejected func(accountID string)

// configSyncDatasourceResult is one datasource's outcome in a forager's
// config sync ack.
type configSyncDatasourceResult struct {
	ID        string `json:"id"`
	Status    string `json:"status"`
	ErrorCode string `json:"error_code"`
	Error     string `json:"error"`
}

// relayErrorReply reports whether a reply is the relay's error envelope
// ({"action":"error","status_code":502,"data":"…"}) rather than an agent ack.
func relayErrorReply(body []byte) (string, bool) {
	var env struct {
		Action     string `json:"action"`
		StatusCode int    `json:"status_code"`
		Data       any    `json:"data"`
	}
	if json.Unmarshal(body, &env) != nil {
		return "", false
	}
	if env.Action == "error" || env.StatusCode >= 400 {
		return fmt.Sprint(env.Data), true
	}
	return "", false
}

// parseConfigSyncAck returns the datasources a forager's ack reports as not
// applied, and whether any was refused for being sealed to another key.
func parseConfigSyncAck(body []byte) (failed []configSyncDatasourceResult, sealRejected bool) {
	var ack struct {
		Datasources []configSyncDatasourceResult `json:"datasources"`
	}
	if json.Unmarshal(body, &ack) != nil {
		return nil, false
	}
	for _, d := range ack.Datasources {
		if d.Status == "ok" {
			continue
		}
		failed = append(failed, d)
		switch d.ErrorCode {
		case "key_mismatch", "sealed_for_other_datasource", "no_encryption_key":
			sealRejected = true
		}
	}
	return failed, sealRejected
}

// ExecuteProxy sends a request to the proxy agent (forager) via the relay server.
// The proxy agent returns a flat {data: "<json-string>"} response, unlike the k8s
// agent's nested findings/evidence envelope.
func ExecuteProxy(accountID string, action string, datasourceID string, params map[string]any, timeoutSeconds int) (map[string]any, error) {
	return ExecuteProxyWithAgentType(accountID, action, datasourceID, params, timeoutSeconds, "")
}

// ExecuteProxyWithAgentType is ExecuteProxy routed to a specific relay agent
// type (the integration's agent_type config value). Empty means "proxy".
func ExecuteProxyWithAgentType(accountID string, action string, datasourceID string, params map[string]any, timeoutSeconds int, agentType string) (map[string]any, error) {
	return ExecuteProxyWithAgentTypeContext(context.Background(), accountID, action, datasourceID, params, timeoutSeconds, agentType)
}

// ExecuteProxyWithAgentTypeContext is ExecuteProxyWithAgentType that stops when
// ctx is done, so an abandoned query does not hold the relay call open.
func ExecuteProxyWithAgentTypeContext(ctx context.Context, accountID string, action string, datasourceID string, params map[string]any, timeoutSeconds int, agentType string) (map[string]any, error) {
	return executeProxy(ctx, accountID, action, datasourceID, params, timeoutSeconds, agentType, 0)
}

// ExecuteProxySingleAttempt is ExecuteProxyWithAgentTypeContext that sends the
// request once. For callers working to a deadline: a retry after a timeout only
// makes the answer later, and repeats the command on the target.
func ExecuteProxySingleAttempt(ctx context.Context, accountID string, action string, datasourceID string, params map[string]any, timeoutSeconds int, agentType string) (map[string]any, error) {
	return executeProxy(ctx, accountID, action, datasourceID, params, timeoutSeconds, agentType, 1)
}

func executeProxy(ctx context.Context, accountID string, action string, datasourceID string, params map[string]any, timeoutSeconds int, agentType string, maxAttempts int) (map[string]any, error) {
	if agentType == "" {
		agentType = "proxy"
	}
	proxyParams := make(map[string]any, len(params)+1)
	for k, v := range params {
		proxyParams[k] = v
	}
	proxyParams["datasource_id"] = datasourceID

	relayRequest := RelayExecuteRequest{
		Body: ActionExecuteBody{
			AccountID:    accountID,
			ActionName:   action,
			ActionParams: proxyParams,
			Origin:       "services-server",
		},
		NoSinks:        true,
		Cache:          false,
		AgentType:      agentType,
		TimeoutSeconds: timeoutSeconds,
		MaxAttempts:    maxAttempts,
	}

	response, err := ExecuteContext(ctx, relayRequest)
	if err != nil {
		// The proxy agent answered and the action failed on its side.
		var agentErr *AgentError
		if errors.As(err, &agentErr) {
			return nil, fmt.Errorf("%w: %s", ErrProxyAgent, agentErr.Message)
		}
		return nil, err
	}

	var result map[string]any
	if dataStr, ok := response["data"].(string); ok {
		if err := json.Unmarshal([]byte(dataStr), &result); err != nil {
			return nil, fmt.Errorf("failed to parse proxy response data: %w", err)
		}
	} else if _, hasResult := response["result"]; hasResult {
		// Some proxy actions (e.g. forager's discovery_sweep/discovery_inventory)
		// return their {action, request_id, result, status_code} envelope
		// directly at the top level rather than wrapping it in
		// {"data": "<json-string>"} the way ssh_command/http_request/db_query
		// proxies do — accept both shapes instead of erroring.
		result = response
	} else {
		return nil, errors.New("proxy response missing 'data' field")
	}

	if errMsg, ok := result["error"].(string); ok && errMsg != "" {
		return nil, fmt.Errorf("%w: %s", ErrProxyAgent, errMsg)
	}

	return result, nil
}

// ErrProxyAgent marks an error the proxy agent reported itself: the agent
// answered, and the action failed on its side (for ssh_command: the host
// refused, timed out or rejected the key).
var ErrProxyAgent = errors.New("proxy agent error")

// ActionSucceeded returns an error when an Execute response reports that the
// agent ran the action and it failed (data.success == false). Execute itself only
// fails on transport errors, so a write action that the agent rejected otherwise
// looks like a success to the caller.
func ActionSucceeded(response map[string]any) error {
	data, ok := response["data"].(map[string]any)
	if !ok {
		return nil
	}
	success, present := data["success"]
	if !present || success == nil {
		return nil
	}
	if ok, isBool := success.(bool); isBool && ok {
		return nil
	}
	msg := data["msg"]
	if msg == nil || msg == "" {
		msg = data["error_code"]
	}
	return fmt.Errorf("agent reported failure: %v", msg)
}
