package tools

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"nudgebee/llm/common"
	"nudgebee/llm/tools/core"
	"regexp"
	"strings"
	"time"
)

// cliTimeFlagRE matches CLI-style time flags the LLM sometimes appends to Datadog queries
// (e.g. `--start-time 2026-04-28T03:44:44Z`, `--from=now-1h`). Datadog's metric/log query
// parsers reject unknown tokens with `Rule 'scope_expr' didn't match`, so the values must
// be hoisted into Arguments and stripped from the query string.
var cliTimeFlagRE = regexp.MustCompile(`\s*--(start[-_]time|end[-_]time|from|to)[=\s]+("[^"]*"|'[^']*'|\S+)`)

// stripCLITimeFlags removes CLI-style time flags from a Datadog query string and hoists
// their values into args (preserving any pre-existing keys). Returns the cleaned query.
// Shared across DatadogLogExecuteTool and DatadogMetricsExecuteTool.
func stripCLITimeFlags(query string, args map[string]any) string {
	matches := cliTimeFlagRE.FindAllStringSubmatch(query, -1)
	if len(matches) == 0 {
		return query
	}
	if args != nil {
		for _, m := range matches {
			flag := strings.ReplaceAll(m[1], "-", "_")
			val := strings.Trim(m[2], `"'`)
			switch flag {
			case "from":
				flag = "start_time"
			case "to":
				flag = "end_time"
			}
			if _, exists := args[flag]; !exists {
				args[flag] = val
			}
		}
	}
	return strings.TrimSpace(cliTimeFlagRE.ReplaceAllString(query, ""))
}

// ddFacetTimeRE matches Datadog facet-style time tokens (`from:<t>` / `to:<t>`) that the log
// prompt emits inline in the query string (e.g. `service:api status:error from:now-24h to:now`).
// Unlike CLI flags these have no `--` prefix and use a `:` separator, so cliTimeFlagRE never
// matches them — left unhandled they (a) pollute the query Datadog receives and (b) let the time
// window silently fall back to the default 1h. The leading (^|\s) anchor avoids matching
// attribute facets like `@from:...`; only values that parse as a Datadog time are treated as one.
var ddFacetTimeRE = regexp.MustCompile(`(?i)(^|\s)(from|to):("[^"]*"|'[^']*'|\S+)`)

// parseDatadogRelativeTime resolves a Datadog time token to an absolute time. Supports `now`,
// `now-<dur>` / `now+<dur>` (Datadog units via ParseDuration: s/m/h/d/w/mo/y), and absolute
// epoch/RFC3339 values (via parseTimeValue). `now` is supplied so every token in one query
// shares a single reference. Returns ok=false for tokens that are not time values (e.g. a real
// facet such as `to:someuser`), so the caller can leave them untouched.
func parseDatadogRelativeTime(token string, now time.Time) (time.Time, bool) {
	token = strings.Trim(strings.TrimSpace(token), `"'`)
	if token == "" {
		return time.Time{}, false
	}
	lower := strings.ToLower(token)
	switch {
	case lower == "now":
		return now, true
	case strings.HasPrefix(lower, "now-"), strings.HasPrefix(lower, "now+"):
		d, err := ParseDuration(lower[4:])
		if err != nil {
			return time.Time{}, false
		}
		if lower[3] == '-' {
			return now.Add(-d), true
		}
		return now.Add(d), true
	default:
		if t, err := parseTimeValue(token); err == nil {
			return t, true
		}
		return time.Time{}, false
	}
}

// extractDatadogFacetTime hoists Datadog facet-style time tokens (from:/to:) out of a query
// string into args as epoch-millis start_time/end_time and strips them from the query, so the
// requested window is honored and the cleaned query is valid Datadog facet syntax. Sibling to
// stripCLITimeFlags (which handles `--`-prefixed flags). Pre-existing args keys win (explicit
// Arguments override); a lone `from:` defaults the end to now. Tokens whose value is not a
// Datadog time are left in place. Returns the cleaned query.
func extractDatadogFacetTime(query string, args map[string]any, now time.Time) string {
	matches := ddFacetTimeRE.FindAllStringSubmatch(query, -1)
	if len(matches) == 0 {
		return query
	}
	var startT, endT time.Time
	var hasFrom, hasTo bool
	for _, m := range matches {
		t, ok := parseDatadogRelativeTime(m[3], now)
		if !ok {
			continue
		}
		switch strings.ToLower(m[2]) {
		case "from":
			startT, hasFrom = t, true
		case "to":
			endT, hasTo = t, true
		}
	}
	if !hasFrom && !hasTo {
		return query
	}
	if hasFrom && !hasTo {
		endT, hasTo = now, true
	}
	if args != nil {
		if hasFrom {
			if _, exists := args["start_time"]; !exists {
				args["start_time"] = startT.UnixMilli()
			}
		}
		if hasTo {
			if _, exists := args["end_time"]; !exists {
				args["end_time"] = endT.UnixMilli()
			}
		}
	}
	// Strip only the tokens we actually consumed as time; preserve real from:/to: facets.
	cleaned := ddFacetTimeRE.ReplaceAllStringFunc(query, func(tok string) string {
		if sub := ddFacetTimeRE.FindStringSubmatch(tok); sub != nil {
			if _, ok := parseDatadogRelativeTime(sub[3], now); ok {
				return ""
			}
		}
		return tok
	})
	return strings.TrimSpace(cleaned)
}

// normalizeDatadogSite cleans up common site URL formatting issues coming from integration
// configuration. Strips protocol prefixes, trailing slashes, and auto-corrects bare Datadog
// domains (e.g. "datadoghq.com") to their app-prefixed API-serving equivalents — bare
// marketing domains return HTML and break the JSON unmarshal in doDatadogRequest.
// Mirrors api-server/services/integrations/datadog.go:NormalizeDatadogSite so the same
// site value works whether routed through api-server or directly from llm-server tools.
func normalizeDatadogSite(site string) string {
	site = strings.TrimSpace(site)
	site = strings.TrimPrefix(site, "https://")
	site = strings.TrimPrefix(site, "http://")
	site = strings.TrimRight(site, "/")
	site = strings.TrimPrefix(site, "www.")

	switch site {
	case "datadoghq.com":
		return "app.datadoghq.com"
	case "datadoghq.eu":
		return "app.datadoghq.eu"
	case "ddog-gov.com":
		return "app.ddog-gov.com"
	}
	return site
}

// unwrapJSONQuery handles the case where the LLM packs the query into a JSON blob like
// `{"query":"...","start_time":"..."}`. Returns the extracted query string if parseable,
// otherwise the original. Looks for `query`, `command`, or `q` keys.
func unwrapJSONQuery(query string) string {
	if !strings.HasPrefix(query, "{") {
		return query
	}
	var parsed map[string]string
	if err := common.UnmarshalJson([]byte(query), &parsed); err != nil {
		return query
	}
	for _, key := range []string{"command", "query", "q"} {
		if v, ok := parsed[key]; ok && v != "" {
			return strings.TrimSpace(v)
		}
	}
	return query
}

// errDatadogViaProxyAgent refuses a Datadog tool whose integration is reached
// through the proxy agent (connection_mode=vm_agent). Only the logs and traces
// tools go through api-server, which reaches the agent; every tool that calls
// Datadog itself — metrics included — is refused, so the message must not
// send the model to any of them.
var errDatadogViaProxyAgent = errors.New("datadog: this integration is reached through the proxy agent, which this tool cannot use yet; " +
	"use the Datadog logs or traces tools instead")

func getDataDogConfigs(ctx core.NbToolContext) (string, string, string, error) {
	var err error
	apiKey := ""
	appKey := ""
	site := "api.datadoghq.com"

	for _, cfgValue := range ctx.ToolConfig.Values {
		if strings.EqualFold(cfgValue.Name, "connection_mode") && strings.TrimSpace(cfgValue.Value) == "vm_agent" {
			// The integration is reached through the customer's proxy agent,
			// which llm-server has no route to; never dial Datadog directly.
			return "", "", "", errDatadogViaProxyAgent
		}
	}
	for _, cfgValue := range ctx.ToolConfig.Values {
		if strings.EqualFold(cfgValue.Name, "site") && cfgValue.Value != "" {
			site = cfgValue.Value
		} else if strings.EqualFold(cfgValue.Name, "api_key") && cfgValue.Value != "" {
			apiKey = cfgValue.Value
			if cfgValue.IsEncrypted {
				apiKey, err = common.Decrypt(cfgValue.Value)
				if err != nil {
					ctx.Ctx.GetLogger().Error("datadog: unable to decrypt api_key", "error", err)
					return "", "", "", err
				}
			}
		} else if strings.EqualFold(cfgValue.Name, "app_key") && cfgValue.Value != "" {
			appKey = cfgValue.Value
			if cfgValue.IsEncrypted {
				appKey, err = common.Decrypt(cfgValue.Value)
				if err != nil {
					ctx.Ctx.GetLogger().Error("datadog: unable to decrypt app_key", "error", err)
					return "", "", "", err
				}
			}
		}
	}
	if apiKey == "" || appKey == "" { // Check after potential overrides
		return "", "", "", errors.New("datadog: api_key and app_key are required. Please check environment variables (DD_API_KEY, DD_APP_KEY) or tool configuration")
	}
	return apiKey, appKey, normalizeDatadogSite(site), nil
}

// doDatadogRequest is a helper function to perform HTTP requests to Datadog APIs
// and parse the JSON response.
func doDatadogRequest(req *http.Request, apiKey, appKey string) (map[string]any, error) {
	client := &http.Client{Timeout: 30 * time.Second}

	req.Header.Set("DD-API-KEY", apiKey)
	req.Header.Set("DD-APPLICATION-KEY", appKey)
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			fmt.Printf("Error closing response body: %v\n", err)
		}
	}()

	body, bodyReadErr := io.ReadAll(resp.Body)
	if bodyReadErr != nil {
		return nil, fmt.Errorf("failed to read datadog response body: %w", bodyReadErr)
	}

	if resp.StatusCode != http.StatusOK {
		// Try to unmarshal into DatadogErrorResponse for better error messages
		var ddError struct {
			Errors []string `json:"errors"`
		}
		if common.UnmarshalJson(body, &ddError) == nil && len(ddError.Errors) > 0 {
			return nil, fmt.Errorf("datadog api error: %s", strings.Join(ddError.Errors, "; "))
		}
		return nil, fmt.Errorf("datadog api error (status %d): %s", resp.StatusCode, string(body))
	}

	var result map[string]any
	if unmarshalErr := common.UnmarshalJson(body, &result); unmarshalErr != nil {
		return nil, fmt.Errorf("failed to unmarshal datadog response JSON: %w. Response body: %s", unmarshalErr, string(body))
	}
	return result, nil
}

// datadogQueriedWindow echoes the time window a Datadog read actually used, so
// the model knows which period its answer covers. defaultSpan names the window
// applied when the request carried no time range.
func datadogQueriedWindow(start, end time.Time, defaulted bool, defaultSpan string) map[string]any {
	window := map[string]any{
		"start": start.UTC().Format(time.RFC3339),
		"end":   end.UTC().Format(time.RFC3339),
	}
	if defaulted {
		window["note"] = fmt.Sprintf("no time range was given, so the default (last %s) was used", defaultSpan)
	}
	return window
}
