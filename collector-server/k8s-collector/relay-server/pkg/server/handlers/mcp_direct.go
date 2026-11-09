package handlers

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"nudgebee/relay-server/pkg/config"
	"nudgebee/relay-server/pkg/safehttp"
	"nudgebee/relay-server/pkg/server/metrics"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"go.opentelemetry.io/otel/attribute"
)

var mcpHTTPClient = &http.Client{
	Timeout:       120 * time.Second,
	Transport:     safehttp.NewSafeTransport(30 * time.Second),
	CheckRedirect: safehttp.SafeCheckRedirect,
}

// mcpAuthSnapshot extracts only the auth fields from a relay request body, in
// the same shape injectMCPAuth reads, so they can be reused for a later DELETE
// without retaining the rest of the request.
func mcpAuthSnapshot(rawBody []byte) []byte {
	actionParams := map[string]any{
		"auth_type": gjson.GetBytes(rawBody, "body.action_params.auth_type").String(),
	}
	if creds := gjson.GetBytes(rawBody, "body.action_params.auth_credentials"); creds.Exists() {
		actionParams["auth_credentials"] = json.RawMessage(creds.Raw)
	}
	b, _ := json.Marshal(map[string]any{"body": map[string]any{"action_params": actionParams}})
	return b
}

// handleDirectMCP handles MCP requests in direct mode (no agent needed).
// Returns true if the request was handled, false if it should proceed to normal RPC flow.
func handleDirectMCP(c *gin.Context, rawBody []byte, logger *slog.Logger, start time.Time, accountID string) bool {
	actionName := gjson.GetBytes(rawBody, "body.action_name").String()
	if actionName == "" {
		actionName = gjson.GetBytes(rawBody, "action").String()
	}
	if actionName != "mcp_request" {
		return false
	}

	connectionMode := gjson.GetBytes(rawBody, "body.action_params.connection_mode").String()
	if connectionMode != "direct" {
		return false
	}

	// Record metrics for direct MCP requests (same as normal RPC path)
	if metrics.AsyncMetricsInstance != nil {
		metrics.AsyncMetricsInstance.IncInFlight(metrics.AttrAccount(accountID))
		defer metrics.AsyncMetricsInstance.DecInFlight(metrics.AttrAccount(accountID))
		defer func() {
			metrics.AsyncMetricsInstance.RecordAgentRTT(time.Since(start).Seconds(), metrics.AttrAccount(accountID))
			metrics.AsyncMetricsInstance.RecordRequestLatency(time.Since(start).Seconds(),
				metrics.AttrAccount(accountID), attribute.String("handler", "request"), attribute.String("action", "mcp_request"))
		}()
	}

	mcpURL := gjson.GetBytes(rawBody, "body.action_params.url").String()
	if mcpURL == "" {
		c.JSON(400, gin.H{"error": "url is required for direct MCP request"})
		return true
	}
	if err := safehttp.ValidateURL(c.Request.Context(), mcpURL); err != nil {
		logger.Warn("MCP URL rejected by SSRF check", "url", mcpURL, "error", err)
		c.JSON(400, gin.H{"error": fmt.Sprintf("url failed safety validation: %v", err)})
		return true
	}

	// Build MCP JSON-RPC request body from action_params (validate before session init
	// to avoid creating upstream sessions for invalid requests)
	mcpBody, err := buildMCPRequestBody(rawBody)
	if err != nil {
		logger.Error("failed to build MCP request body", "error", err)
		c.JSON(400, gin.H{"error": fmt.Sprintf("invalid MCP request: %v", err)})
		return true
	}

	key, integrationID := mcpSessionKeyFromRequest(rawBody, accountID, mcpURL)

	// Ensure we have a session for Streamable HTTP servers
	sessionID, err := ensureMCPSession(c.Request.Context(), key, integrationID, rawBody, logger)
	// Both failures below log at Debug: llm-server records them as the
	// integration's health and logs once when that health changes (#40994).
	// At Warn/Error they repeated on every retry of a server that stays down.
	if err != nil {
		logger.Debug("MCP session init failed, proceeding without session", "url", mcpURL, "error", err)
	}

	// Execute the actual MCP request
	responseData, statusCode, err := doMCPRequest(c.Request.Context(), key, integrationID, mcpBody, sessionID, rawBody, logger)
	if errors.Is(err, errMCPResponseTooLarge) {
		logger.Warn("direct MCP response over the size limit", "url", mcpURL, "limit_bytes", mcpMaxResponseBytes)
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": err.Error()})
		return true
	}
	if err != nil {
		logger.Debug("direct MCP request failed", "url", mcpURL, "error", err)
		c.JSON(502, gin.H{"error": fmt.Sprintf("MCP server request failed: %v", err)})
		return true
	}

	// Return in the same format as forager would: {"status_code": N, "data": "..."}
	result := map[string]any{
		"status_code": statusCode,
		"data":        responseData,
	}
	c.JSON(200, result)
	return true
}

// mcpSessionKeyFromRequest builds the session key for a direct MCP request. The
// key always includes accountID to prevent cross-tenant session sharing;
// session_id (the caller's chat or run) gives each one its own session; the
// returned integration_id lets any relay pod reload credentials to end it.
func mcpSessionKeyFromRequest(rawBody []byte, accountID, mcpURL string) (mcpSessionKey, string) {
	params := gjson.GetBytes(rawBody, "body.action_params")
	return mcpSessionKey{
		Account: accountID,
		Session: params.Get("session_id").String(),
		URL:     mcpURL,
	}, params.Get("integration_id").String()
}

// performMCPInitialize sends the MCP initialize handshake and returns the session ID.
func performMCPInitialize(ctx context.Context, mcpURL string, rawBody []byte) (string, error) {
	initBody, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      0,
		"method":  "initialize",
		"params": map[string]any{
			"protocolVersion": "2025-03-26",
			"capabilities":    map[string]any{},
			"clientInfo": map[string]any{
				"name":    "nudgebee-relay",
				"version": "1.0.0",
			},
		},
	})

	req, err := http.NewRequestWithContext(ctx, "POST", mcpURL, bytes.NewReader(initBody))
	if err != nil {
		return "", fmt.Errorf("creating init request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream, application/json")
	if err := injectMCPAuth(req, rawBody); err != nil {
		return "", fmt.Errorf("auth setup failed: %w", err)
	}

	resp, err := mcpHTTPClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("init request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(resp.Body)
		return "", fmt.Errorf("init returned HTTP %d: %s", resp.StatusCode, truncateBytes(body, 256))
	}
	_, _ = io.Copy(io.Discard, resp.Body) // drain remaining body

	return resp.Header.Get("Mcp-Session-Id"), nil
}

// isMCPSessionGone reports whether a response means the upstream server has
// dropped the session we sent. Only 404, as the MCP spec prescribes: guessing
// from a 400's text would drop a live session and replay a tool call on an
// ordinary tool error.
func isMCPSessionGone(statusCode int, sessionID string) bool {
	return sessionID != "" && statusCode == http.StatusNotFound
}

// doMCPRequest sends the actual MCP JSON-RPC request with session and SSE handling.
// If the server reports the session is gone, it retries once with a fresh session.
func doMCPRequest(ctx context.Context, key mcpSessionKey, integrationID string, mcpBody []byte, sessionID string, rawBody []byte, logger *slog.Logger) (string, int, error) {
	mcpURL := key.URL
	responseData, statusCode, err := executeMCPHTTP(ctx, mcpURL, mcpBody, sessionID, rawBody)
	if err != nil {
		return "", 0, err
	}

	// A key cached as sessionless whose server now rejects the call may have
	// started requiring sessions: forget it so the next call re-initializes.
	if sessionID == "" && (statusCode == http.StatusBadRequest || statusCode == http.StatusNotFound) {
		dropMCPSession(ctx, key, "")
	}

	// The server no longer knows our session (404): re-initialize and retry once.
	if isMCPSessionGone(statusCode, sessionID) {
		logger.Info("MCP session expired, re-initializing", "url", mcpURL, "status", statusCode)
		dropMCPSession(ctx, key, sessionID)

		newSessionID, err := ensureMCPSession(ctx, key, integrationID, rawBody, logger)
		if err != nil {
			return "", 0, fmt.Errorf("session re-init failed: %w", err)
		}
		return executeMCPHTTP(ctx, mcpURL, mcpBody, newSessionID, rawBody)
	}

	return responseData, statusCode, nil
}

// mcpMaxResponseBytes caps an MCP server's response, read whole into the
// relay. It is the same cap agent replies get: the caller (llm-server) refuses
// a relay reply larger than that anyway.
const mcpMaxResponseBytes = config.DefaultWSMaxMessageBytes

var errMCPResponseTooLarge = fmt.Errorf("MCP server response over the relay's %d MiB limit; ask the tool for less data", mcpMaxResponseBytes>>20)

// executeMCPHTTP performs a single MCP HTTP POST with optional session ID and SSE parsing.
func executeMCPHTTP(ctx context.Context, mcpURL string, mcpBody []byte, sessionID string, rawBody []byte) (string, int, error) {
	req, err := http.NewRequestWithContext(ctx, "POST", mcpURL, bytes.NewReader(mcpBody))
	if err != nil {
		return "", 0, fmt.Errorf("creating request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream, application/json")
	if sessionID != "" {
		req.Header.Set("Mcp-Session-Id", sessionID)
	}
	if err := injectMCPAuth(req, rawBody); err != nil {
		return "", 0, fmt.Errorf("auth setup failed: %w", err)
	}

	resp, err := mcpHTTPClient.Do(req)
	if err != nil {
		return "", 0, fmt.Errorf("request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	// An error status says more than a failed or oversized read would: keep
	// it, with as much of the body as was read up to the cap.
	var respBody []byte
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		respBody, _ = io.ReadAll(io.LimitReader(resp.Body, mcpMaxResponseBytes))
	} else {
		respBody, err = io.ReadAll(io.LimitReader(resp.Body, mcpMaxResponseBytes+1))
		if err != nil {
			return "", 0, fmt.Errorf("reading response: %w", err)
		}
		if int64(len(respBody)) > mcpMaxResponseBytes {
			return "", 0, errMCPResponseTooLarge
		}
	}

	// Auto-detect SSE: if the server returned text/event-stream, parse data lines
	responseData := string(respBody)
	if strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
		responseData = parseSSEResponse(respBody)
	}

	return responseData, resp.StatusCode, nil
}

// parseSSEResponse extracts JSON data from an SSE response body.
// Collects all "data: " lines and concatenates them, stopping at "[DONE]".
// Falls back to the raw body if no SSE data lines are found or on scan error.
func parseSSEResponse(body []byte) string {
	var result strings.Builder
	scanner := bufio.NewScanner(bytes.NewReader(body))
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "data: ") {
			data := strings.TrimPrefix(line, "data: ")
			if data == "[DONE]" {
				break
			}
			result.WriteString(data)
		}
	}
	if scanner.Err() != nil || result.Len() == 0 {
		return string(body)
	}
	return result.String()
}

// buildMCPRequestBody constructs the JSON-RPC body for the MCP server.
// Looks for action_params.body (raw string) or action_params.params (JSON object).
func buildMCPRequestBody(rawBody []byte) ([]byte, error) {
	// If a raw body string is provided, use it directly
	bodyStr := gjson.GetBytes(rawBody, "body.action_params.body").String()
	if bodyStr != "" {
		return []byte(bodyStr), nil
	}

	// Otherwise build from method + params (JSON-RPC format)
	method := gjson.GetBytes(rawBody, "body.action_params.method").String()
	params := gjson.GetBytes(rawBody, "body.action_params.params")

	if method == "" {
		return nil, fmt.Errorf("method is required in action_params")
	}

	rpcReq := map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  method,
	}
	if params.Exists() && params.Type != gjson.Null {
		var p any
		if err := json.Unmarshal([]byte(params.Raw), &p); err != nil {
			return nil, fmt.Errorf("invalid params: %w", err)
		}
		rpcReq["params"] = p
	}

	return json.Marshal(rpcReq)
}

func truncateBytes(b []byte, n int) string {
	if len(b) <= n {
		return string(b)
	}
	return string(b[:n]) + "..."
}

// injectMCPAuth adds authentication headers to the MCP HTTP request.
// Returns an error if authentication setup fails (e.g. OAuth token exchange).
func injectMCPAuth(req *http.Request, rawBody []byte) error {
	authType := gjson.GetBytes(rawBody, "body.action_params.auth_type").String()
	creds := gjson.GetBytes(rawBody, "body.action_params.auth_credentials")

	switch authType {
	case "basic":
		username := creds.Get("username").String()
		password := creds.Get("password").String()
		req.SetBasicAuth(username, password)
	case "bearer":
		token := creds.Get("bearer_token").String()
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
	case "custom_header", "api_key":
		name := creds.Get("custom_header_name").String()
		value := creds.Get("custom_header_value").String()
		if authType == "api_key" && name == "" {
			name = "X-API-Key"
		}
		if name != "" {
			req.Header.Set(name, value)
		}
	case "oauth2":
		token, err := fetchOAuthToken(
			req.Context(),
			creds.Get("oauth_token_url").String(),
			creds.Get("oauth_client_id").String(),
			creds.Get("oauth_client_secret").String(),
			creds.Get("oauth_scope").String(),
			creds.Get("oauth_audience").String(),
		)
		if err != nil {
			return fmt.Errorf("OAuth token exchange failed: %w", err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return nil
}

// fetchOAuthToken performs an OAuth 2.0 client_credentials grant and returns the access token.
func fetchOAuthToken(ctx context.Context, tokenURL, clientID, clientSecret, scope, audience string) (string, error) {
	if tokenURL == "" || clientID == "" || clientSecret == "" {
		return "", fmt.Errorf("oauth2: token_url, client_id, and client_secret are required")
	}
	if err := safehttp.ValidateURL(ctx, tokenURL); err != nil {
		return "", fmt.Errorf("oauth2: token URL failed safety validation: %w", err)
	}

	form := url.Values{}
	form.Set("grant_type", "client_credentials")
	if scope != "" {
		form.Set("scope", scope)
	}
	if audience != "" {
		form.Set("audience", audience)
	}

	req, err := http.NewRequestWithContext(ctx, "POST", tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", fmt.Errorf("oauth2: failed to create token request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.SetBasicAuth(clientID, clientSecret)

	resp, err := mcpHTTPClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("oauth2: token request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("oauth2: failed to read response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("oauth2: token endpoint returned %d: %s", resp.StatusCode, truncateBytes(body, 256))
	}

	var tokenResp struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(body, &tokenResp); err != nil {
		return "", fmt.Errorf("oauth2: failed to parse response: %w", err)
	}
	if tokenResp.AccessToken == "" {
		return "", fmt.Errorf("oauth2: empty access token in response")
	}

	return tokenResp.AccessToken, nil
}
