package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"nudgebee/llm/common"
	"nudgebee/llm/config"
	"strings"
	"time"
)

// errMsgAgentNotConnected matches the message api-server's relay client and the
// relay server itself use for this condition, so downstream string matching on
// either side keeps working regardless of which client short-circuited.
const errMsgAgentNotConnected = "agent not connected"

// ErrAgentNotConnected is Execute's refusal, before any request is sent, when the account's k8s agent is
// not registered.
var ErrAgentNotConnected = errors.New(errMsgAgentNotConnected)

// ErrResponseTooLarge is Execute's error for a reply longer than
// MaxResponseBytes. The body is not read past the limit, so a command that
// printed hundreds of MB can no longer OOM-kill this server (#42521).
var ErrResponseTooLarge = errors.New("relay: reply too large")

// MaxResponseBytes is the longest relay reply Execute reads, or 0 for no
// limit. It is four times the output cap because the agent's stdout reaches
// here JSON-escaped three levels deep, which for quote-heavy output such as a
// Prometheus API response roughly doubles or triples it. Callers check the
// output itself against llm_server_relay_max_output_bytes.
func MaxResponseBytes() int64 {
	return 4 * config.Config.LlmServerRelayMaxOutputBytes
}

// Execute sends one action to the account's agent through the relay. scope
// says on whose behalf (see Scope); a zero scope is refused before anything
// is sent.
func Execute(ctx context.Context, scope Scope, body ActionExecuteBody) (map[string]any, error) {
	headers := map[string]string{
		"Content-Type": "application/json",
		"Accept":       "application/json",
		"X-SECRET-KEY": config.Config.RelayServerSecretKey,
	}
	if err := scope.apply(headers); err != nil {
		slog.Error("relay: refusing unscoped request", "account_id", body.AccountID, "action", body.ActionName)
		return map[string]any{}, err
	}

	relayRequest := RelayExecuteRequest{
		Body:    body,
		NoSinks: true,
		Cache:   false,
	}
	relayRequest.Body.Origin = "llm-server"

	data := make(map[string]any)

	// Skip the round-trip when the account's k8s agent is not registered: the
	// relay would answer 503 "agent not connected" anyway. Gating here rather
	// than at the event or account level is deliberate — the account is not
	// disabled, only its agent is unreachable, so everything that does NOT
	// route through the agent (user-configured metric/log integrations, event
	// storage, the investigation itself) must keep working.
	//
	// Only the k8s agent is gated. An empty AgentType means k8s (the relay
	// defaults the missing X-NB-Agent-Type header); other agent types are
	// separate registrations this lookup says nothing about.
	//
	// NoAgent actions (direct-mode MCP) are never gated: the relay serves them
	// itself before it checks for any agent.
	//
	// EqualFold because AgentType is not a constant here — callers read it from
	// tool config (`getConfigValue(..., "agent_type")` in tools/common_relay.go
	// and tool_mongodb.go), so a config written "K8s" must still gate. Note the
	// value is deliberately NOT trimmed: line ~60 sends it as the
	// X-NB-Agent-Type header verbatim, and trimming only here would let the
	// guard classify a padded value as k8s while the relay routed it as a
	// different agent type.
	if !body.NoAgent && (body.AgentType == "" || strings.EqualFold(body.AgentType, k8sAgentType)) {
		if !AgentConnected(body.AccountID) {
			slog.Debug("relay: skipping request, k8s agent not connected",
				"account_id", body.AccountID, "action", body.ActionName)
			return data, ErrAgentNotConnected
		}
	}

	timeout := time.Duration(config.Config.LlmServerRelayCommandExecutionTimeoutSeconds) * time.Second
	if body.Timeout > 0 {
		timeout = body.Timeout
	}
	// Tell the relay (and through it the agent) when we stop waiting: the
	// HTTP timeout, or ctx's deadline when that comes first.
	wait := timeout
	if dl, ok := ctx.Deadline(); ok && time.Until(dl) < wait {
		wait = time.Until(dl)
	}
	// At least 1: 0 would read as "no timeout" at the relay.
	relayRequest.TimeoutSeconds = max(1, int(math.Ceil(wait.Seconds())))

	if body.AgentType != "" {
		headers["X-NB-Agent-Type"] = body.AgentType
	}

	resp, err := common.HttpPost(fmt.Sprintf("%s/request", config.Config.RelayServerEndpoint), common.HttpWithContext(ctx), common.HttpWithHeaders(headers), common.HttpWithJsonBody(relayRequest), common.HttpWithTimeout(timeout))

	logFailure := slog.Error
	if body.Quiet {
		logFailure = slog.Debug
	}

	if err != nil {
		logFailure("unable to access relay server", "error", err)
		// %w keeps the transport error (timeout, dial failure, cancellation)
		// matchable with errors.Is / errors.As.
		return data, fmt.Errorf("unable to access relay server %w", err)
	}

	defer func() {
		if err := resp.Body.Close(); err != nil {
			slog.Error("relay: failed to close response body", "error", err)
		}
	}()
	var reader io.Reader = resp.Body
	limit := MaxResponseBytes()
	if limit > 0 {
		reader = io.LimitReader(resp.Body, limit+1)
	}
	jsonBody, err := io.ReadAll(reader)
	if err != nil {
		return data, err
	}
	if limit > 0 && int64(len(jsonBody)) > limit {
		logFailure("relay: reply over the size limit, discarded", "action", body.ActionName, "limit_bytes", limit)
		return data, fmt.Errorf("%w: over %.1f MB, so it was discarded; ask for less data (a narrower query, a filter or a limit)", ErrResponseTooLarge, float64(limit)/(1<<20))
	}

	if resp.StatusCode != 200 {
		logFailure("failed to fetch data from relay", "status", resp.StatusCode, "data", string(jsonBody))
		return data, &StatusError{Code: resp.StatusCode, Message: extractRelayErrorMessage(jsonBody, resp.Status)}
	}

	responseData := map[string]any{}
	err = common.UnmarshalJson(jsonBody, &responseData)
	if err != nil {
		return data, err
	}

	if data, ok := responseData["data"].(map[string]any); ok {
		if errorMsg, ok := data["error_msg"].(string); ok {
			return responseData, common.ErrorBadRequest(errorMsg)
		}
	}
	if resp.StatusCode != 200 {
		slog.Error("failed to fetch data from relay", "status", resp)
		return nil, err
	}

	return responseData, err
}

// StatusError is a non-200 reply from the relay. Its text is the one Execute
// has always returned ("relay error: <message>"), so callers matching on it are
// unaffected; Code lets a caller tell 502 (upstream unreachable), 503 (agent not
// connected) and 504 (timeout waiting for the agent) apart without parsing it.
type StatusError struct {
	Code    int
	Message string
}

func (e *StatusError) Error() string {
	return "relay error: " + e.Message
}

// extractRelayErrorMessage parses the relay's JSON error body to get the human-readable
// message. The relay uses two formats:
//
//	{"errors": [{"code": 400, "message": "agent not connected"}]}
//	{"error": "some message"}
//
// Falls back to the HTTP status string if the body can't be parsed.
func extractRelayErrorMessage(body []byte, fallback string) string {
	var envelope struct {
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal(body, &envelope); err == nil {
		if len(envelope.Errors) > 0 && envelope.Errors[0].Message != "" {
			return envelope.Errors[0].Message
		}
		if envelope.Error != "" {
			return envelope.Error
		}
	}
	return fallback
}
