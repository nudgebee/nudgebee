package event

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"nudgebee/services/eventrule"
	"nudgebee/services/eventrule/playbooks"
	"nudgebee/services/security"

	"github.com/stretchr/testify/assert"
)

// stubExecutePlaybook replaces the playbook runner and records each call.
func stubExecutePlaybook(t *testing.T) *int {
	t.Helper()
	calls := 0
	orig := executePlaybook
	executePlaybook = func(*security.RequestContext, string, playbooks.PlaybookEvent) ([]eventrule.PlaybookActionExecutionResponse, error) {
		calls++
		return nil, nil
	}
	t.Cleanup(func() { executePlaybook = orig })
	return &calls
}

func enrichTestCtx() *security.RequestContext {
	return security.NewRequestContext(context.Background(),
		security.NewSecurityContextForAuditRelay("t1", ""), slog.Default(), nil, nil)
}

// A record-only event is not acted on, so its playbook — which reads the
// customer's logs and metrics — does not run either.
func TestRunPlaybookEnrichment_SkipsRecordOnly(t *testing.T) {
	calls := stubExecutePlaybook(t)
	ev := &Event{Source: "AWS_CloudWatch_Alarm", AggregationKey: "web-scale-in", Labels: map[string]string{recordOnlyLabel: "true"}}

	added, _ := runPlaybookEnrichment(enrichTestCtx(), ev, "e1", time.Time{})

	assert.Zero(t, *calls)
	assert.Empty(t, added)
}

func TestRunPlaybookEnrichment_RunsForOtherEvents(t *testing.T) {
	cases := map[string]*Event{
		"cloud alarm without the label": {Source: "AWS_CloudWatch_Alarm", AggregationKey: "web-cpu-high", Labels: map[string]string{}},
		// The customer's own rule can set any label; it must not switch off enrichment.
		"label from a customer-controlled source": {Source: "prometheus", AggregationKey: "HighCPU", Labels: map[string]string{recordOnlyLabel: "true"}},
		"label set to something other than true":  {Source: "AWS_CloudWatch_Alarm", AggregationKey: "web-cpu-high", Labels: map[string]string{recordOnlyLabel: "false"}},
	}
	for name, ev := range cases {
		t.Run(name, func(t *testing.T) {
			calls := stubExecutePlaybook(t)
			runPlaybookEnrichment(enrichTestCtx(), ev, "e1", time.Time{})
			assert.Equal(t, 1, *calls)
		})
	}
}
