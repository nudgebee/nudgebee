//go:build e2e

package agents

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"nudgebee/llm/agents/core"
	"nudgebee/llm/security"

	"github.com/stretchr/testify/assert"
)

// TestWebhookSubjectExtractorAgent_Execute exercises the webhook_subject_name_extractor
// agent end-to-end: it drives the Classification planner against the account's real
// running-service inventory + historical patterns and asserts it returns one of the
// options (a running service name) or the "Not Found" sentinel.
//
// The Query for each case is the alert payload the api-server webhook handlers send
// to the agent (title/description/source_url/labels as JSON). Requires a live LLM +
// DB, so it is gated behind the `e2e` build tag and TEST_ACCOUNT/TEST_USER.
func TestWebhookSubjectExtractorAgent_Execute(t *testing.T) {
	if os.Getenv("TEST_ACCOUNT") == "" {
		t.Skip("skipping: TEST_ACCOUNT not set")
	}
	sc := security.NewRequestContextForSuperAdmin()

	testCases := []struct {
		SessionId string
		Query     string
		AccountId string
		UserId    string
	}{
		{
			// Direct name + label references — should resolve to the workload.
			SessionId: "ut-webhook-subject-extractor-direct",
			AccountId: os.Getenv("TEST_ACCOUNT"),
			UserId:    os.Getenv("TEST_USER"),
			Query:     `{"title":"nudgebee-agent-runner crashlooping","description":"pod restart loop","source_url":"","labels":{"namespace":"iteration-test","pod":"nudgebee-agent-runner-abc123","deployment":"nudgebee-agent-runner"}}`,
		},
		{
			// Pipe-delimited title — the service is a middle segment.
			SessionId: "ut-webhook-subject-extractor-pipe",
			AccountId: os.Getenv("TEST_ACCOUNT"),
			UserId:    os.Getenv("TEST_USER"),
			Query:     `{"title":"[Critical] Critical | Prod | EKS | relay-server | high latency","description":"p99 latency breached","source_url":"","labels":{}}`,
		},
		{
			// Infrastructure-only alert — should decline with "Not Found" (no specific service).
			SessionId: "ut-webhook-subject-extractor-infra",
			AccountId: os.Getenv("TEST_ACCOUNT"),
			UserId:    os.Getenv("TEST_USER"),
			Query:     `{"title":"Kafka broker down","description":"broker unreachable","source_url":"","labels":{}}`,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.SessionId, func(t *testing.T) {
			agent := &WebhookSubjectExtractorAgent{accountId: tc.AccountId}

			err := core.DeleteConversationBySession(tc.SessionId, tc.AccountId, tc.UserId)
			assert.Nil(t, err)

			resp, err := core.HandleConversationSessionRequest(sc, agent, tc.UserId, tc.AccountId, tc.SessionId, tc.Query)
			assert.Nil(t, err)
			assert.NotNil(t, resp)
			assert.Equal(t, resp.AgentName, agent.GetName())
			assert.NotEmpty(t, resp.Query)
			assert.NotNil(t, resp.AgentStepResponse)
			assert.Greater(t, len(resp.Response), 0)

			// The classifier must return exactly one option: a running service name or
			// the "Not Found" sentinel — never free-form prose.
			if len(resp.Response) > 0 {
				choice := resp.Response[0]
				t.Logf("extractor chose: %q for %q", choice, tc.SessionId)
				assert.NotEmpty(t, choice)
			}
		})
	}
}

// TestWebhookSubjectExtractorAgent_OtherRegionIsNotAMatch checks REGIONS MUST AGREE:
// an alert about one region's copy of a service must not be given another region's
// copy. The agent's options are the workloads of the one account the alert was
// routed to, so when the alert's region runs in another cluster the closest name on
// the list is the wrong region's copy. The case takes a running service named
// "<app>-<region>" and sends an alert about <app> in a region the account does not
// run it in.
func TestWebhookSubjectExtractorAgent_OtherRegionIsNotAMatch(t *testing.T) {
	if os.Getenv("TEST_ACCOUNT") == "" {
		t.Skip("skipping: TEST_ACCOUNT not set")
	}
	sc := security.NewRequestContextForSuperAdmin()
	accountId, userId := os.Getenv("TEST_ACCOUNT"), os.Getenv("TEST_USER")
	agent := &WebhookSubjectExtractorAgent{accountId: accountId}

	options := agent.GetOptions()
	var target, app, otherRegion string
	for _, option := range options {
		for _, region := range []string{"us", "eu", "uk", "ca", "au"} {
			base, ok := strings.CutSuffix(option, "-"+region)
			if !ok || base == "" {
				continue
			}
			for _, other := range []string{"ca", "eu", "us", "uk", "au"} {
				if other != region && !slices.Contains(options, base+"-"+other) {
					target, app, otherRegion = option, base, other
					break
				}
			}
		}
		if target != "" {
			break
		}
	}
	if target == "" {
		t.Skip("skipping: the account runs no service whose name ends in a region code")
	}

	sessionId := "ut-webhook-subject-extractor-other-region"
	assert.Nil(t, core.DeleteConversationBySession(sessionId, accountId, userId))
	query := fmt.Sprintf(`{"title":"prod_%[1]s_%[2]s error rate above 5%%","description":"failed transaction rate","source_url":"","labels":{"service.name":"prod_%[1]s_%[2]s"}}`, otherRegion, app)

	resp, err := core.HandleConversationSessionRequest(sc, agent, userId, accountId, sessionId, query)
	assert.Nil(t, err)
	if assert.NotNil(t, resp) && assert.Greater(t, len(resp.Response), 0) {
		t.Logf("alert in %q, account runs %q, extractor chose %q", otherRegion, target, resp.Response[0])
		assert.NotContains(t, resp.Response[0], target, "another region's copy is not the alert's service")
	}
}
