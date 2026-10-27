package alertrule

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"nudgebee/services/common"
	"nudgebee/services/internal/database"
	"nudgebee/services/security"
)

// GrafanaRuleQuery is what charting a Grafana alert rule takes: the PromQL of
// the rule's data query, and where that query runs.
//
// It runs through Grafana's datasource proxy, not the account's own Prometheus
// connection: one Grafana commonly fronts a Prometheus per cluster or region,
// all with the same metric names, so running a rule against any other
// datasource than its own draws a believable but wrong chart.
type GrafanaRuleQuery struct {
	RuleUID        string
	Expr           string
	DatasourceUID  string
	DatasourceType string
	// ProxyURL is <grafana>/api/datasources/proxy/uid/<datasource>, which serves
	// the datasource's Prometheus HTTP API (/api/v1/query_range, …).
	ProxyURL string
	Token    string
}

// ErrGrafanaRuleNoMetricQuery means the rule exists but has no query that can
// be charted as PromQL: a Loki, SQL or CloudWatch rule, or one built only from
// server-side expressions.
var ErrGrafanaRuleNoMetricQuery = errors.New("grafana rule has no Prometheus query")

// grafanaRuleQueryTimeout is short because the read sits on the enrichment
// path of every Grafana alert; a slow Grafana must cost a chart, not the event.
const grafanaRuleQueryTimeout = 5 * time.Second

// grafanaIntervalVariables are the Grafana template variables a rule query may
// use. They are not PromQL, so a query carrying one is expanded to a fixed
// window before it can be parsed or run outside Grafana.
var grafanaIntervalVariables = strings.NewReplacer(
	"$__rate_interval", "5m",
	"${__rate_interval}", "5m",
	"$__interval", "1m",
	"${__interval}", "1m",
)

// grafanaExpressionDatasourceUIDs are the pseudo-datasources a rule's math,
// reduce and threshold steps run on. "-100" is the uid older Grafana versions used.
var grafanaExpressionDatasourceUIDs = map[string]bool{"__expr__": true, "-100": true}

// grafanaRuleUIDPattern matches the rule link Grafana puts in a notification's
// generatorURL: <root>/alerting/grafana/<uid>/view.
var grafanaRuleUIDPattern = regexp.MustCompile(`/alerting/grafana/([^/?#]+)/view`)

// GrafanaRuleUIDFromURL returns the alert rule uid in a Grafana generatorURL,
// or "" when the URL is not a Grafana-managed rule link (a Prometheus
// Alertmanager generatorURL points at /graph instead).
func GrafanaRuleUIDFromURL(generatorURL string) string {
	m := grafanaRuleUIDPattern.FindStringSubmatch(generatorURL)
	if m == nil {
		return ""
	}
	uid, err := url.PathUnescape(m[1])
	if err != nil {
		return ""
	}
	return uid
}

// GetGrafanaRuleQuery reads one alert rule from the Grafana API configured on
// the account's grafana_webhook integration.
func GetGrafanaRuleQuery(ctx *security.RequestContext, accountId, ruleUID string) (*GrafanaRuleQuery, error) {
	grafanaURL, token, err := getGrafanaWebhookConnection(ctx, accountId)
	if err != nil {
		return nil, err
	}
	return fetchGrafanaRuleQuery(grafanaURL, token, ruleUID)
}

// getGrafanaWebhookConnection returns the Grafana API URL and token from an
// enabled grafana_webhook integration on the account that has both set. The
// fields are optional, so an account may have several webhook integrations of
// which only one can reach Grafana.
func getGrafanaWebhookConnection(sc *security.RequestContext, accountId string) (string, string, error) {
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return "", "", fmt.Errorf("failed to get database manager: %w", err)
	}
	var row struct {
		URL            string `db:"url"`
		Token          string `db:"token"`
		TokenEncrypted bool   `db:"token_encrypted"`
	}
	err = dbms.Db.Get(&row, `
		SELECT u.value::text AS url, t.value::text AS token, t.is_encrypted AS token_encrypted
		FROM integrations i
		JOIN integrations_cloud_accounts ica ON ica.integration_id = i.id
		JOIN integration_config_values u ON u.integration_id = i.id AND u.name = 'grafana_url'
		JOIN integration_config_values t ON t.integration_id = i.id AND t.name = 'grafana_api_token'
		WHERE i.type = 'grafana_webhook' AND i.status = 'enabled'
		  AND i.tenant_id = $1 AND ica.cloud_account_id = $2
		  AND u.value <> '' AND t.value <> ''
		ORDER BY i.updated_at DESC
		LIMIT 1`,
		sc.GetSecurityContext().GetTenantId(), accountId)
	if err != nil {
		return "", "", fmt.Errorf("no grafana_webhook integration with a Grafana API URL and token for account %s: %w", accountId, err)
	}
	token, err := decryptConfigValue(integrationConfigValue{Name: "grafana_api_token", Value: row.Token, IsEncrypted: row.TokenEncrypted})
	if err != nil {
		return "", "", fmt.Errorf("failed to decrypt grafana_api_token: %w", err)
	}
	return strings.TrimRight(strings.TrimSpace(row.URL), "/"), token, nil
}

type grafanaProvisionedRule struct {
	UID  string `json:"uid"`
	Data []struct {
		RefID         string `json:"refId"`
		DatasourceUID string `json:"datasourceUid"`
		Model         struct {
			Expr       string `json:"expr"`
			Datasource struct {
				Type string `json:"type"`
			} `json:"datasource"`
		} `json:"model"`
	} `json:"data"`
}

// fetchGrafanaRuleQuery reads the rule and picks its first datasource query
// with an expression. The datasource type comes from the query model when
// Grafana stored it there, else from the datasource itself.
func fetchGrafanaRuleQuery(grafanaURL, token, ruleUID string) (*GrafanaRuleQuery, error) {
	if strings.TrimSpace(ruleUID) == "" {
		return nil, fmt.Errorf("grafana: a rule uid is required")
	}
	var rule grafanaProvisionedRule
	if err := grafanaGetJSON(grafanaURL+"/api/v1/provisioning/alert-rules/"+url.PathEscape(ruleUID), token, &rule); err != nil {
		return nil, fmt.Errorf("grafana: failed to read alert rule %s: %w", ruleUID, err)
	}

	for _, q := range rule.Data {
		if grafanaExpressionDatasourceUIDs[q.DatasourceUID] || q.DatasourceUID == "" || strings.TrimSpace(q.Model.Expr) == "" {
			continue
		}
		dsType := q.Model.Datasource.Type
		if dsType == "" {
			var ds struct {
				Type string `json:"type"`
			}
			if err := grafanaGetJSON(grafanaURL+"/api/datasources/uid/"+url.PathEscape(q.DatasourceUID), token, &ds); err != nil {
				return nil, fmt.Errorf("grafana: failed to read datasource %s of rule %s: %w", q.DatasourceUID, ruleUID, err)
			}
			dsType = ds.Type
		}
		// A rule's first query names the datasource the rule is about; a later
		// query on another type is a side input, not a reason to chart it.
		if !isGrafanaPrometheusDatasource(dsType) {
			return nil, fmt.Errorf("%w: rule %s queries a %q datasource", ErrGrafanaRuleNoMetricQuery, ruleUID, dsType)
		}
		return &GrafanaRuleQuery{
			RuleUID:        ruleUID,
			Expr:           grafanaIntervalVariables.Replace(q.Model.Expr),
			DatasourceUID:  q.DatasourceUID,
			DatasourceType: dsType,
			ProxyURL:       grafanaURL + "/api/datasources/proxy/uid/" + url.PathEscape(q.DatasourceUID),
			Token:          token,
		}, nil
	}
	return nil, fmt.Errorf("%w: rule %s", ErrGrafanaRuleNoMetricQuery, ruleUID)
}

// isGrafanaPrometheusDatasource reports whether a Grafana datasource type serves
// the Prometheus HTTP API through the datasource proxy: core Prometheus, the
// Amazon and Azure managed-Prometheus plugins, and VictoriaMetrics.
func isGrafanaPrometheusDatasource(dsType string) bool {
	t := strings.ToLower(dsType)
	return strings.Contains(t, "prometheus") || t == "victoriametrics-metrics-datasource"
}

func grafanaGetJSON(rawURL, token string, out any) error {
	resp, err := common.HttpGet(rawURL, common.HttpWithHeaders(grafanaHeaders(token)), common.HttpWithTimeout(grafanaRuleQueryTimeout))
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("failed to read response: %w", err)
	}
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return fmt.Errorf("HTTP %d: the grafana_api_token cannot read this (it needs alert rule read and datasource query access): %s", resp.StatusCode, string(body))
	case resp.StatusCode != http.StatusOK:
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, string(body))
	}
	return json.Unmarshal(body, out)
}
