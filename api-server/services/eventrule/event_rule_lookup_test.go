package eventrule

import (
	"context"
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRuleSourcesForEvent(t *testing.T) {
	// A PagerDuty-delivered firing can be a Prometheus rule's.
	assert.Equal(t, []string{"pagerduty_webhook", legacyUISourceName, agentEventSourceName, "prometheus_alertmanager_webhook"},
		RuleSourcesForEvent("pagerduty_webhook"))
	// EventBridge carries CloudWatch alarm state changes.
	assert.Equal(t, []string{"AWS_EventBridge", "AWS_CloudWatch_Alarm"}, RuleSourcesForEvent("AWS_EventBridge"))
	// A pushed alarm stored as an alarm still belongs to a rule written while
	// it was stored as an EventBridge event.
	assert.Equal(t, []string{"AWS_CloudWatch_Alarm", "AWS_EventBridge"}, RuleSourcesForEvent("AWS_CloudWatch_Alarm"))
	// Sources nothing else is delivered on only look up themselves.
	// A Splunk Observability event can belong to a detector Nudgebee authored.
	assert.Equal(t, []string{"splunk_observability_webhook", "splunk"}, RuleSourcesForEvent("splunk_observability_webhook"))
	assert.Equal(t, []string{"datadog_webhook"}, RuleSourcesForEvent("datadog_webhook"))
	assert.Equal(t, []string{"kubernetes_api_server"}, RuleSourcesForEvent("kubernetes_api_server"))
}

func TestPickEventRule(t *testing.T) {
	tests := []struct {
		name  string
		cands []eventRuleCandidate
		want  string
	}{
		{"single definition", []eventRuleCandidate{{"p", agentEventSourceName}}, "p"},
		// A Prometheus alert routed through Alertmanager also has a webhook copy.
		{"definition beats webhook copy", []eventRuleCandidate{{"copy", "prometheus_alertmanager_webhook"}, {"p", agentEventSourceName}}, "p"},
		{"CloudWatch alarm beats its EventBridge copy", []eventRuleCandidate{{"eb", "AWS_EventBridge"}, {"cw", "AWS_CloudWatch_Alarm"}}, "cw"},
		// A detector authored from Nudgebee written before the webhook skipped its copy.
		{"authored Splunk detector beats its webhook copy", []eventRuleCandidate{{"copy", "splunk_observability_webhook"}, {"d", "splunk"}}, "d"},
		{"only a copy", []eventRuleCandidate{{"dd", "datadog_webhook"}}, "dd"},
		{"two definitions are ambiguous", []eventRuleCandidate{{"p", agentEventSourceName}, {"u", prometheusUserSourceName}}, ""},
		{"two copies are ambiguous", []eventRuleCandidate{{"a", "pagerduty_webhook"}, {"b", "prometheus_alertmanager_webhook"}}, ""},
		{"none", nil, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := pickEventRule(tc.cands)
			assert.Equal(t, tc.want, got)
			assert.Equal(t, tc.want != "", ok)
		})
	}
}

func TestHasRuleWithExternalID(t *testing.T) {
	dbms, mock := mockDB(t)
	mock.ExpectQuery(regexp.QuoteMeta(`WHERE tenant_id = $1 AND account_id = $2 AND source = $3 AND external_rule_id = $4`)).
		WithArgs("tenant-a", "acct-1", "splunk", "det-1").
		WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(true))

	got, err := HasRuleWithExternalID(context.Background(), dbms.Db, "tenant-a", "acct-1", "splunk", "det-1")
	require.NoError(t, err)
	assert.True(t, got)

	// No id, no query: a nameless upstream rule never matches.
	got, err = HasRuleWithExternalID(context.Background(), dbms.Db, "tenant-a", "acct-1", "splunk", "")
	require.NoError(t, err)
	assert.False(t, got)
	require.NoError(t, mock.ExpectationsWereMet())
}
