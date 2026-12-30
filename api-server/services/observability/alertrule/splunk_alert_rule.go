package alertrule

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	neturl "net/url"
	"slices"

	"nudgebee/services/common"
	"nudgebee/services/security"
)

type SplunkAlertRuleSource struct{}

func (s *SplunkAlertRuleSource) CreateAlertRule(ctx *security.RequestContext, config AlertRuleConfig) (*AlertRuleResult, error) {
	splunkCfg, err := getSplunkO11yConfigs(ctx, config.AccountId)
	if err != nil {
		return nil, fmt.Errorf("failed to get Splunk configs: %w", err)
	}

	notifications, err := splunkWebhookNotifications(ctx, splunkCfg, config.AccountId)
	if err != nil {
		ctx.GetLogger().Warn("splunk detector: cannot look up the Nudgebee webhook; detector will not notify Nudgebee", "error", err, "account_id", config.AccountId)
	}
	detector := buildSplunkDetector(config, notifications)
	url := fmt.Sprintf("https://api.%s.signalfx.com/v2/detector", splunkCfg.Realm)
	headers := splunkHeaders(splunkCfg.AccessToken)

	resp, err := common.HttpPost(url, common.HttpWithHeaders(headers), common.HttpWithJsonBody(detector))
	if err != nil {
		return nil, fmt.Errorf("failed to create Splunk detector: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read Splunk response: %w", err)
	}

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return nil, fmt.Errorf("splunk API error (status %d): %s", resp.StatusCode, string(respBody))
	}

	var result map[string]interface{}
	if err := json.Unmarshal(respBody, &result); err != nil {
		return nil, fmt.Errorf("failed to parse Splunk response: %w", err)
	}

	detectorId := fmt.Sprintf("%v", result["id"])
	return &AlertRuleResult{
		ExternalRuleId: detectorId,
		Name:           config.Name,
		Status:         "created",
	}, nil
}

func (s *SplunkAlertRuleSource) UpdateAlertRule(ctx *security.RequestContext, externalRuleId string, config AlertRuleConfig) (*AlertRuleResult, error) {
	splunkCfg, err := getSplunkO11yConfigs(ctx, config.AccountId)
	if err != nil {
		return nil, fmt.Errorf("failed to get Splunk configs: %w", err)
	}

	url := fmt.Sprintf("https://api.%s.signalfx.com/v2/detector/%s", splunkCfg.Realm, externalRuleId)
	headers := splunkHeaders(splunkCfg.AccessToken)

	// The PUT replaces the detector's rules, notifications included, so it is
	// sent with the notifications the detector has now: email, Slack or other
	// recipients a customer added in Splunk survive an edit in Nudgebee. If those
	// cannot be read, the update fails rather than deleting them. This account's
	// webhook is added when the detector lacks it; a failed webhook lookup keeps
	// the detector's notifications as they are.
	current, err := getSplunkDetectorNotifications(url, headers)
	if err != nil {
		return nil, fmt.Errorf("failed to read the Splunk detector's notifications: %w", err)
	}
	ours, err := splunkWebhookNotifications(ctx, splunkCfg, config.AccountId)
	if err != nil {
		ctx.GetLogger().Warn("splunk detector: cannot look up the Nudgebee webhook; keeping the detector's notifications", "error", err, "account_id", config.AccountId)
	}
	detector := buildSplunkDetector(config, mergeSplunkNotifications(current, ours))

	resp, err := common.HttpPut(url, common.HttpWithHeaders(headers), common.HttpWithJsonBody(detector))
	if err != nil {
		return nil, fmt.Errorf("failed to update Splunk detector: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("splunk API error (status %d): %s", resp.StatusCode, string(respBody))
	}

	return &AlertRuleResult{
		ExternalRuleId: externalRuleId,
		Name:           config.Name,
		Status:         "updated",
	}, nil
}

func (s *SplunkAlertRuleSource) DeleteAlertRule(ctx *security.RequestContext, accountId string, externalRuleId string) error {
	splunkCfg, err := getSplunkO11yConfigs(ctx, accountId)
	if err != nil {
		return fmt.Errorf("failed to get Splunk configs: %w", err)
	}

	url := fmt.Sprintf("https://api.%s.signalfx.com/v2/detector/%s", splunkCfg.Realm, externalRuleId)
	headers := splunkHeaders(splunkCfg.AccessToken)

	resp, err := common.HttpDelete(url, common.HttpWithHeaders(headers))
	if err != nil {
		return fmt.Errorf("failed to delete Splunk detector: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		respBody, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("splunk API error (status %d): %s", resp.StatusCode, string(respBody))
	}

	return nil
}

func splunkHeaders(accessToken string) map[string]string {
	return map[string]string{
		"Content-Type": "application/json",
		"X-SF-TOKEN":   accessToken,
	}
}

func buildSplunkDetector(config AlertRuleConfig, notifications []map[string]any) map[string]interface{} {
	programText := config.Query
	if config.ProviderConfig != nil {
		if pt, ok := config.ProviderConfig["program_text"].(string); ok && pt != "" {
			programText = pt
		}
	}

	detectLabel := "Nudgebee Alert"
	if config.ProviderConfig != nil {
		if dl, ok := config.ProviderConfig["detect_label"].(string); ok && dl != "" {
			detectLabel = dl
		}
	}

	severity := "Critical"
	switch config.Severity {
	case "critical":
		severity = "Critical"
	case "warning":
		severity = "Warning"
	case "info":
		severity = "Info"
	}
	if config.ProviderConfig != nil {
		if s, ok := config.ProviderConfig["severity"].(string); ok && s != "" {
			severity = s
		}
	}

	description := ""
	if config.Annotations != nil {
		description = config.Annotations["description"]
	}

	rules := []map[string]interface{}{
		{
			"detectLabel":   detectLabel,
			"severity":      severity,
			"disabled":      !config.Enabled,
			"description":   description,
			"notifications": notifications,
		},
	}

	detector := map[string]interface{}{
		"name":        config.Name,
		"description": description,
		"programText": programText,
		"rules":       rules,
		"tags":        labelsToSplunkTags(config.Labels),
	}

	return detector
}

func labelsToSplunkTags(labels map[string]string) []string {
	tags := make([]string, 0, len(labels))
	for k, v := range labels {
		tags = append(tags, fmt.Sprintf("%s:%s", k, v))
	}
	return tags
}

// splunkWebhookIntegrationPageSize is the page size for listing the Splunk org's
// Webhook integrations.
const splunkWebhookIntegrationPageSize = 100

// splunkWebhookNotifications returns the rule notifications that send a
// detector's alerts back to this account in Nudgebee: one per Webhook integration
// in the Splunk org whose URL carries one of the account's
// splunk_observability_webhook tokens. The token, not the path, is what the
// receiver resolves the account from, so matching on it keeps one account's
// detector from firing into another account or environment that shares the
// Splunk org. Referencing the integration by credentialId keeps the token out of
// the detector, which more people can read than the integration.
//
// Best effort: a detector needs no notification, and creating one worked before
// it had any, so finding none (no webhook integration in Nudgebee or in Splunk)
// is logged and returns an empty list. An error means the lookup itself failed
// (for example an access token that cannot list Splunk integrations); the
// returned list is then empty and the caller decides.
func splunkWebhookNotifications(ctx *security.RequestContext, cfg splunkO11yConfig, accountId string) ([]map[string]any, error) {
	notifications := []map[string]any{}
	tokens, err := listWebhookTokens(ctx, accountId, "splunk_observability_webhook")
	if err != nil {
		return notifications, err
	}
	if len(tokens) == 0 {
		ctx.GetLogger().Info("splunk detector: no Splunk Observability webhook integration on this account; detector will not notify Nudgebee", "account_id", accountId)
		return notifications, nil
	}
	ids, err := listSplunkWebhookCredentialIDs(cfg, tokens)
	if err != nil {
		return notifications, err
	}
	if len(ids) == 0 {
		ctx.GetLogger().Info("splunk detector: no Splunk Webhook integration posts to this account's Nudgebee webhook; detector will not notify Nudgebee", "account_id", accountId)
	}
	for _, id := range ids {
		notifications = append(notifications, map[string]any{"type": "Webhook", "credentialId": id})
	}
	return notifications, nil
}

// getSplunkDetectorNotifications reads the notifications the detector at
// detectorURL has now.
func getSplunkDetectorNotifications(detectorURL string, headers map[string]string) ([]map[string]any, error) {
	resp, err := common.HttpGet(detectorURL, common.HttpWithHeaders(headers))
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("splunk API error (status %d): %s", resp.StatusCode, string(body))
	}
	return parseSplunkDetectorNotifications(body)
}

// mergeSplunkNotifications returns ours (this account's webhook notifications)
// followed by every notification in current that is not one of them, in
// current's order. A notification is ours when it is a Webhook with one of ours'
// credentialIds; anything else, including a webhook the customer added, is kept.
func mergeSplunkNotifications(current, ours []map[string]any) []map[string]any {
	merged := make([]map[string]any, 0, len(ours)+len(current))
	merged = append(merged, ours...)
	mine := map[string]bool{}
	for _, n := range ours {
		if id, ok := n["credentialId"].(string); ok {
			mine[id] = true
		}
	}
	for _, n := range current {
		if id, ok := n["credentialId"].(string); ok && n["type"] == "Webhook" && mine[id] {
			continue
		}
		merged = append(merged, n)
	}
	return merged
}

// parseSplunkDetectorNotifications returns the notifications of a detector's
// first rule: the only one a detector Nudgebee builds has.
func parseSplunkDetectorNotifications(body []byte) ([]map[string]any, error) {
	var d struct {
		Rules []struct {
			Notifications []map[string]any `json:"notifications"`
		} `json:"rules"`
	}
	if err := json.Unmarshal(body, &d); err != nil {
		return nil, fmt.Errorf("failed to parse Splunk detector: %w", err)
	}
	notifications := []map[string]any{}
	if len(d.Rules) > 0 && d.Rules[0].Notifications != nil {
		notifications = d.Rules[0].Notifications
	}
	return notifications, nil
}

// listSplunkWebhookCredentialIDs pages through the org's Webhook integrations and
// returns the ids of those whose URL carries one of tokens.
func listSplunkWebhookCredentialIDs(cfg splunkO11yConfig, tokens []string) ([]string, error) {
	var ids []string
	for offset := 0; ; offset += splunkWebhookIntegrationPageSize {
		reqURL := fmt.Sprintf("https://api.%s.signalfx.com/v2/integration?type=Webhook&limit=%d&offset=%d",
			cfg.Realm, splunkWebhookIntegrationPageSize, offset)
		resp, err := common.HttpGet(reqURL, common.HttpWithHeaders(splunkHeaders(cfg.AccessToken)))
		if err != nil {
			return nil, fmt.Errorf("failed to list Splunk integrations: %w", err)
		}
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("failed to read Splunk integrations: %w", err)
		}
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("splunk API error listing integrations (status %d): %s", resp.StatusCode, string(body))
		}
		page, err := parseSplunkWebhookIntegrations(body, tokens)
		if err != nil {
			return nil, err
		}
		ids = append(ids, page.ids...)
		if page.returned == 0 || offset+page.returned >= page.count {
			return ids, nil
		}
	}
}

type splunkWebhookIntegrationPage struct {
	ids      []string // enabled Webhook integrations whose URL carries a token
	returned int      // integrations on this page
	count    int      // integrations in the whole listing
}

// parseSplunkWebhookIntegrations reads one page of GET /v2/integration.
func parseSplunkWebhookIntegrations(body []byte, tokens []string) (splunkWebhookIntegrationPage, error) {
	var env struct {
		Count   int `json:"count"`
		Results []struct {
			ID      string `json:"id"`
			Type    string `json:"type"`
			Enabled bool   `json:"enabled"`
			URL     string `json:"url"`
		} `json:"results"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return splunkWebhookIntegrationPage{}, fmt.Errorf("failed to parse Splunk integrations: %w", err)
	}
	page := splunkWebhookIntegrationPage{returned: len(env.Results), count: env.Count}
	for _, in := range env.Results {
		if in.Type != "Webhook" || !in.Enabled || in.ID == "" {
			continue
		}
		u, err := neturl.Parse(in.URL)
		if err != nil {
			continue
		}
		if tok := u.Query().Get("token"); tok != "" && slices.Contains(tokens, tok) {
			page.ids = append(page.ids, in.ID)
		}
	}
	return page, nil
}
