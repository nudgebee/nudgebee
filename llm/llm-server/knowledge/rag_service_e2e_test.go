//go:build e2e

package knowledge

import (
	"os"
	"testing"

	"nudgebee/llm/config"
	"nudgebee/llm/security"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAgentRag(t *testing.T) {
	if os.Getenv("TEST_ACCOUNT") == "" {
		t.Skip("requires a live RAG server and DB; set TEST_ACCOUNT to run")
	}

	testAgentName := "nb-test-rag"
	testAccountId := os.Getenv("TEST_ACCOUNT")
	testTenantId := os.Getenv("TEST_TENANT")
	testUserId := os.Getenv("TEST_USER")
	sc := security.NewRequestContextForTenantAccountAdmin(testTenantId, testUserId, []string{testAccountId})

	testRagData := `
		question: How do you list all Compute Engine instances in a specific project and zone using the gcloud CLI?
		answer: gcloud compute instances list --project=[YOUR_PROJECT_ID] --zone=[YOUR_ZONE]
		question: Get All projects
		answer: gcloud compute instances list --project=my-awesome-project --zone=us-central1-a
	`

	err := DeleteAgentRags(sc, testAccountId, testAgentName)
	assert.Nil(t, err)

	rags, err := ListAgentRags(sc, testAccountId, testAgentName)
	assert.Nil(t, err)
	assert.Empty(t, rags)

	agentRag, err := CreateAgentRag(sc, testAccountId, testAgentName, testRagData, "", "sample.txt")
	assert.Nil(t, err)
	assert.NotEmpty(t, agentRag.AgentId)

	rags, err = ListAgentRags(sc, testAccountId, testAgentName)
	assert.Nil(t, err)
	assert.NotEmpty(t, rags)
}

func TestQueryRAG(t *testing.T) {
	if os.Getenv("TEST_ACCOUNT") == "" {
		t.Skip("requires a live RAG server and DB; set TEST_ACCOUNT to run")
	}

	testAgentName := "k8s_debug_react"
	testAccountId := os.Getenv("TEST_ACCOUNT")
	testTenantId := os.Getenv("TEST_TENANT")
	testUserId := os.Getenv("TEST_USER")
	sc := security.NewRequestContextForTenantAccountAdmin(testTenantId, testUserId, []string{testAccountId})

	testRagData := `
	question: How do you list all Compute Engine instances in a specific project and zone using the gcloud CLI?
	answer: gcloud compute instances list --project=[YOUR_PROJECT_ID] --zone=[YOUR_ZONE]
	question: Get All projects
	answer: gcloud compute instances list --project=my-awesome-project --zone=us-central1-a
	`

	agentRag, err := CreateAgentRag(sc, testAccountId, testAgentName, testRagData, "", "sample.txt")
	assert.Nil(t, err)
	assert.NotEmpty(t, agentRag.AgentId)

	// Test query with all parameters
	result := QueryRAG(testUserId, testAccountId, "Get All projects", testAgentName, 5, "conv-123", "msg-456", agentRag.AgentId, false)
	assert.NotNil(t, result, "QueryRAG should return an initialized (non-nil) slice, even if empty")
	assert.Empty(t, result)
}

// TestKBJudge_KeepsEveryRunbookForOneAlert runs the real judge model on the case
// from #42824: an old runbook and a newer SOP for the same alert, with different
// steps. Both answer the question, so both must reach the agent; a lone match
// must still come back alone, and a live-data question must still get nothing.
func TestKBJudge_KeepsEveryRunbookForOneAlert(t *testing.T) {
	accountID, tenantID, userID := os.Getenv("TEST_ACCOUNT"), os.Getenv("TEST_TENANT"), os.Getenv("TEST_USER")
	if accountID == "" || tenantID == "" || userID == "" {
		t.Skip("requires the LLM gateway; set TEST_ACCOUNT, TEST_TENANT and TEST_USER to run")
	}
	config.Config.KBRerankEnabled = true
	sc := security.NewRequestContextForTenantAccountAdmin(tenantID, userID, []string{accountID})

	cpu := "Title: High CPU on checkout pods\n\nWhen checkout-api CPU stays above 90% for 10 minutes, check for a hot loop in the cart service, then scale the deployment to 6 replicas."
	runbook := "Title: NodeDiskPressure runbook (2023)\n\nThis runbook covers the NodeDiskPressure alert on any production node. " +
		"1. SSH to the node. 2. Run `du -sh /var/log/*` and delete rotated logs older than 7 days. 3. Run `crictl rmi --prune` to remove unused images. " +
		"4. If usage is still above 85%, cordon and drain the node and open a ticket with the platform team. " +
		"Background: disk pressure on our nodes has historically come from verbose application logging and stale container images, both of which grow without bound when log rotation is misconfigured."
	sop := "Title: SOP - NodeDiskPressure\n\nFor the NodeDiskPressure alert: do not delete logs by hand. Expand the node's root volume to the next size tier in the cloud console and restart kubelet."
	docs := "Title: Nudgebee docs - connecting Slack\n\nTo connect Slack, open Integrations, choose Slack and approve the requested scopes."

	question := "Alert NodeDiskPressure fired on node ip-10-0-3-17. How should we handle it?"
	v, ok := llmJudgeKBChunks(sc, accountID, userID, "", "", question, []string{cpu, runbook, sop, docs})
	require.True(t, ok, "the judge must reach a verdict")
	kept := map[int]bool{}
	for _, p := range v.Keep {
		kept[p.Index] = true
		t.Logf("kept candidate %d score %.2f", p.Index+1, p.Score)
	}
	assert.True(t, kept[1] && kept[2], "both the runbook and the SOP answer the alert; got %+v", v.Keep)
	assert.False(t, kept[0] || kept[3], "unrelated passages must not be kept; got %+v", v.Keep)

	v, ok = llmJudgeKBChunks(sc, accountID, userID, "", "", question, []string{cpu, sop, docs})
	require.True(t, ok)
	require.Len(t, v.Keep, 1, "a single matching document comes back alone; got %+v", v.Keep)
	assert.Equal(t, 1, v.Keep[0].Index)

	v, ok = llmJudgeKBChunks(sc, accountID, userID, "", "", "How much did we spend on EC2 today?", []string{cpu, runbook, sop, docs})
	require.True(t, ok)
	assert.Empty(t, v.Keep, "no stored passage answers a live-data question; got %+v", v.Keep)
}
