package tools

import (
	"testing"

	"github.com/stretchr/testify/assert"

	toolcore "nudgebee/llm/tools/core"
)

// unconfirmedTools are registered tools whose reach could not be confirmed from source.
// They are deliberately left out of the scope table (they resolve to unclassified, i.e.
// treated as a gap) and are listed here so that a NEW registered tool without a scope
// fails this test instead of silently taking the default.
var unconfirmedTools = map[string]bool{
	"recommendation_apply":       true,
	"ticket_master_v2":           true,
	"workflow_config_save":       true,
	"workflow_make_version_live": true,
	"workflow_publish":           true,
	"workflow_restore_version":   true,
	"workflow_validate":          true,
}

func TestEveryRegisteredToolHasAScopeOrIsKnownUnconfirmed(t *testing.T) {
	for _, name := range toolcore.ListRegisteredSystemToolNames() {
		_, classified := toolcore.ClassifyCapability(name)
		switch {
		case classified && unconfirmedTools[name]:
			t.Errorf("%q is now classified; remove it from unconfirmedTools", name)
		case !classified && !unconfirmedTools[name]:
			t.Errorf("registered tool %q has no entry in capabilityScopeTable: read its InputSchema and classify it "+
				"(or, if its reach cannot be confirmed, add it to unconfirmedTools)", name)
		}
	}
}

func TestUnconfirmedToolsAreStillRegistered(t *testing.T) {
	registered := map[string]bool{}
	for _, name := range toolcore.ListRegisteredSystemToolNames() {
		registered[name] = true
	}
	for name := range unconfirmedTools {
		if !registered[name] {
			t.Errorf("%q is in unconfirmedTools but no longer registered; remove it", name)
		}
	}
}

// A review labels a step from the command the SOP gives, as plain text, through
// the classifier tool approval uses: the same command always gets the same
// label, and a workflow task that runs a command is labelled like the agent
// tool that runs the same kind of command.
func TestCapabilityOperation_PassThroughUsesApprovalClassifiers(t *testing.T) {
	ctx := testRequestContext()
	for _, tc := range []struct {
		capability, input string
		want              toolcore.ToolRequestType
	}{
		{"kubectl_execute", "kubectl delete pod checkout-7d9 -n shop", toolcore.ToolRequestTypeDelete},
		{"kubectl_execute", "kubectl get pods -n shop", toolcore.ToolRequestTypeRead},
		{"kubectl_execute", "kubectl apply -f deploy.yaml", toolcore.ToolRequestTypeUpdate},
		{"kubectl_execute", "kubectl create namespace shop", toolcore.ToolRequestTypeCreate},
		{"kubectl_execute", `{"command": "kubectl delete pod checkout-7d9"}`, toolcore.ToolRequestTypeDelete},
		{"k8s.cli", "kubectl delete pod checkout-7d9", toolcore.ToolRequestTypeDelete},
		{"aws_execute", "aws ec2 terminate-instances --instance-ids i-1", toolcore.ToolRequestTypeDelete},
		{"cloud.aws.cli", "aws ec2 describe-instances", toolcore.ToolRequestTypeRead},
		{"postgres_query_execute", "SELECT count(*) FROM pg_stat_activity", toolcore.ToolRequestTypeRead},
		// The SQL classifier tells reads from changes only, so every SQL change is an update.
		{"dbms.query", "DELETE FROM sessions WHERE expired", toolcore.ToolRequestTypeUpdate},
		{"datadog_metrics_execute", "avg:trace.http.request.errors{service:checkout}", toolcore.ToolRequestTypeRead},
		{"metrics", "error rate of checkout", toolcore.ToolRequestTypeRead},
		{"kubectl_execute", "connections in use for the checkout pool", toolcore.ToolRequestTypeUpdate},
		// SOPs write placeholders for values to fill in; they are not redirects.
		{"kubectl_execute", "kubectl delete pod <pod> -n shop", toolcore.ToolRequestTypeDelete},
		{"aws_execute", "aws rds delete-db-instance --db-instance-identifier <id>", toolcore.ToolRequestTypeDelete},
		{"kubectl_execute", "kubectl get pods -n <ns>", toolcore.ToolRequestTypeRead},
		{"kubectl_execute", "kubectl get pods > out.txt", toolcore.ToolRequestTypeUpdate}, // a real redirect writes a file
	} {
		got := toolcore.CapabilityOperation(ctx, "", tc.capability, tc.input)
		assert.Equal(t, tc.want, got, "%s %q", tc.capability, tc.input)
		assert.Equal(t, got, toolcore.CapabilityOperation(ctx, "", tc.capability, tc.input), "same input, same label")
	}
}

// The plan flags a step only when the account cannot run it: the same gate as
// chat for the capability's own tool, on this account's own integrations.
func TestCapabilityIntegrationGap(t *testing.T) {
	ctx := testRequestContext()
	empty := toolcore.AccountConfigSummary{IntegrationTypes: map[string]bool{}, TenantIntegrationTypes: map[string]bool{}, CloudProviders: map[string]bool{}}

	// A cluster account, as the review reads it (its agent counts, online or
	// not), in a tenant whose AWS is on another account: this account's summary
	// has no AWS, so an AWS step cannot run here and is flagged.
	cluster := toolcore.AccountConfigSummary{IntegrationTypes: map[string]bool{}, TenantIntegrationTypes: map[string]bool{"jira": true}, UnlinkedIntegrationTypes: map[string]bool{"jira": true}, CloudProviders: map[string]bool{"k8s": true}, HasAgent: true}
	for _, capability := range []string{"kubectl_execute", "k8s.cli", "k8s.workload_restart", "resource_search_execute", "tickets.create"} {
		assert.Empty(t, toolcore.CapabilityIntegrationGap(ctx, "", capability, cluster), capability)
	}
	for _, capability := range []string{"aws_execute", "aws.cli", "cloud.aws.cli"} {
		assert.Equal(t, "AWS", toolcore.CapabilityIntegrationGap(ctx, "", capability, cluster), "%s: AWS on another account does not count", capability)
	}

	assert.Equal(t, "Datadog", toolcore.CapabilityIntegrationGap(ctx, "", "datadog_metrics_execute", cluster))
	withDatadog := cluster
	withDatadog.IntegrationTypes = map[string]bool{"datadog": true}
	assert.Empty(t, toolcore.CapabilityIntegrationGap(ctx, "", "datadog_metrics_execute", withDatadog))
	assert.Empty(t, toolcore.CapabilityIntegrationGap(ctx, "", "datadog_metrics", withDatadog))

	assert.Equal(t, "PagerDuty or Zenduty", toolcore.CapabilityIntegrationGap(ctx, "", "tickets.escalate", cluster), "Jira does not page anyone")
	withPagerDuty := cluster
	withPagerDuty.TenantIntegrationTypes = map[string]bool{"pagerduty": true}
	assert.Empty(t, toolcore.CapabilityIntegrationGap(ctx, "", "tickets.escalate", withPagerDuty))

	withMySQL := empty
	withMySQL.IntegrationTypes = map[string]bool{"mysql": true}
	assert.Equal(t, "a database", toolcore.CapabilityIntegrationGap(ctx, "", "dbms.query", empty))
	assert.Empty(t, toolcore.CapabilityIntegrationGap(ctx, "", "dbms.query", withMySQL))

	for _, capability := range []string{"metrics_list", "observability.metrics", "think", "not_a_capability"} {
		assert.Empty(t, toolcore.CapabilityIntegrationGap(ctx, "", capability, empty), "%s needs no integration it can name", capability)
	}
}

// Every workflow task and agent exposed as a tool that the review checks
// through other tools names tools that are registered and need an integration:
// on an account with nothing connected, each is flagged.
func TestCapabilityIntegrationGap_HandMappedCapabilitiesResolve(t *testing.T) {
	ctx := testRequestContext()
	empty := toolcore.AccountConfigSummary{IntegrationTypes: map[string]bool{}, TenantIntegrationTypes: map[string]bool{}, CloudProviders: map[string]bool{}}
	for _, capability := range []string{
		"k8s.cli", "cloud.k8s.cli", "aws.cli", "cloud.aws.cli", "gcp.cli", "cloud.gcp.cli", "azure.cli", "cloud.azure.cli",
		"dbms.query", "dbms.redis.cli", "mq.rabbitmqadmin.cli", "scm.github.cli", "scm.gitlab.cli", "cicd.argocd.cli",
		"k8s.continuous_rightsize", "k8s.horizontal_rightsize", "k8s.node_graceful_shutdown", "k8s.pod_delete", "k8s.profile",
		"k8s.pv_rightsize", "k8s.vertical_rightsize", "k8s.workload_restart", "security.scan_image_candidate",
		"security.get_image_candidate_scan", "integrations.ssh",
		"tickets.add_comment", "tickets.assign", "tickets.create", "tickets.get", "tickets.get_comments", "tickets.transition",
		"tickets.update", "tickets.acknowledge", "tickets.escalate", "tickets.resolve",
		"datadog_containers", "datadog_events", "datadog_hosts", "datadog_incident", "datadog_metrics", "datadog_metrics_query",
		"datadog_orchestrator", "datadog_service", "datadog_software_catalog", "datadog_traces",
		"postgres", "mysql", "mssql", "oracle", "clickhouse", "github", "gitlab",
	} {
		assert.NotEmpty(t, toolcore.CapabilityIntegrationGap(ctx, "", capability, empty), capability)
	}
}
