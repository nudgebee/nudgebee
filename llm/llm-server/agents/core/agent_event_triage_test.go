package core

import (
	"encoding/json"
	"regexp"
	"testing"

	"nudgebee/llm/knowledge"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tmc/langchaingo/llms"
)

func TestEventTriageAgent_IsAnInternalSingleShotAgent(t *testing.T) {
	agent, err := getSystemAgent(knowledge.TriageAgentName, "acct")
	require.NoError(t, err, "event_triage is registered")

	assert.True(t, IsInternalAgent(agent), "chat surfaces never offer it")
	assert.True(t, isSingleShotClassifier(agent), "conversational enrichment is skipped")
	assert.False(t, ResolveAgentMemoryEnabled(agent))
	assert.Equal(t, knowledge.TriageAgentName, agent.GetName())
	assert.Empty(t, agent.GetNameAliases(), "never answers to the generic agent's names")

	assert.False(t, IsInternalAgent(LLMAgent{}))
	assert.False(t, isSingleShotClassifier(LLMAgent{}))
	assert.True(t, isInternalAgentName("Event_Triage"))
	assert.False(t, isInternalAgentName(llmToolName()))
}

func llmToolName() string { return LLMAgent{}.GetName() }

// rfc3339 matches the "now" timestamp the LLM agent's system prompt carries.
var rfc3339 = regexp.MustCompile(`\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}Z`)

func messageTexts(t *testing.T, messages []llms.MessageContent) []string {
	t.Helper()
	out := make([]string, 0, len(messages))
	for _, m := range messages {
		require.Len(t, m.Parts, 1)
		out = append(out, string(m.Role)+": "+rfc3339.ReplaceAllString(m.Parts[0].(llms.TextContent).Text, "<now>"))
	}
	return out
}

// The per-alert-type verdict is answered exactly as the generic LLM agent
// answers it, so tenants without a policy see the same verdicts.
func TestEventTriageAgent_MintSendsWhatTheLLMAgentSends(t *testing.T) {
	fake := &fakeLLMModel{response: `{"category":"Network","intrinsic":"high"}`}
	withFakeLLMModel(t, fake)
	ctx := llmOverrideContext()
	request := NBAgentRequest{
		Query:              "You are a Kubernetes/cloud alert TRIAGE CLASSIFIER. ## Alert\n- title: host unreachable",
		AccountId:          "acct",
		ConversationSource: ConversationSourceTriageClassification,
		AccountPrompt:      "Production clusters are named prod-*.",
	}

	want, err := LLMAgent{}.Execute(ctx, request)
	require.NoError(t, err)
	wantMessages := messageTexts(t, fake.lastSent())

	got, err := EventTriageAgent{}.Execute(ctx, request)
	require.NoError(t, err)
	assert.Equal(t, wantMessages, messageTexts(t, fake.lastSent()))
	assert.Equal(t, want, got)
	assert.Equal(t, 2, fake.callCount())
}

func TestEventTriageAgent_RefusesChat(t *testing.T) {
	fake := &fakeLLMModel{response: "should not be asked"}
	withFakeLLMModel(t, fake)
	for _, source := range []ConversationSource{"", ConversationSourceUserInvestigation, ConversationSourceInvestigation, ConversationSourceInstantNotification} {
		resp, err := EventTriageAgent{}.Execute(llmOverrideContext(), NBAgentRequest{Query: "what is P0?", AccountId: "acct", ConversationSource: source})
		require.NoError(t, err, source)
		assert.Equal(t, []string{eventTriageChatRefusal}, resp.Response, source)
		assert.Equal(t, ConversationStatusFailed, resp.Status, source)
	}
	assert.Zero(t, fake.callCount())
}

// The policy check answers 200 with a JSON line whatever goes wrong, so alert
// triage records "policy not checked" instead of seeing a server error.
func TestEventTriageAgent_PolicyCheckAnswersAFailedLineNotAnError(t *testing.T) {
	fake := &fakeLLMModel{response: "should not be asked"}
	withFakeLLMModel(t, fake)
	for name, query := range map[string]string{
		"facts that are not JSON": "db-02 is down",
		// No database in unit tests: the policy cannot be read.
		"policy that cannot be read": `{"title":"Host unreachable","subject_name":"db-02"}`,
	} {
		resp, err := EventTriageAgent{}.Execute(llmOverrideContext(), NBAgentRequest{
			Query: query, AccountId: "acct", ConversationSource: ConversationSourceTriagePolicyCheck,
		})
		require.NoError(t, err, name)
		assert.Equal(t, ConversationStatusCompleted, resp.Status, name)
		require.Len(t, resp.Response, 1, name)
		var result knowledge.TriagePolicyResult
		require.NoError(t, json.Unmarshal([]byte(resp.Response[0]), &result), name)
		assert.Equal(t, knowledge.TriagePolicyStatusFailed, result.Status, name)
		assert.NotEmpty(t, result.Reason, name)
	}
	assert.Zero(t, fake.callCount())
}

// "/name" in an alert's text is data: no skill is looked up or put in front of
// the facts for a single-shot agent, as it is for a chat agent.
func TestApplySkillCommands_LeavesSingleShotQueriesAlone(t *testing.T) {
	looked := stubSkillsForCommand(t, map[string]knowledge.SkillCommand{
		"runbook": {ID: "kb-1", Name: "Runbook", Data: "Restart everything."},
	}, nil)
	request := NBAgentRequest{Query: `{"title":"disk full","description":"see /runbook for steps"}`, AccountId: "acct"}

	got := applySkillCommands(llmOverrideContext(), EventTriageAgent{}, request, "")
	assert.Equal(t, request.Query, got.Query)
	assert.Empty(t, *looked)

	got = applySkillCommands(llmOverrideContext(), LLMAgent{}, request, "")
	assert.Contains(t, got.Query, "Restart everything.", "a chat agent still gets the skill")
}

// GetNBAgent prefers a custom agent to a system agent of the same name, so a
// custom event_triage would take over alert triage.
func TestCreateCustomAgent_RefusesAnInternalAgentName(t *testing.T) {
	for _, name := range []string{"event_triage", " Event_Triage "} {
		_, err := CreateCustomAgent(llmOverrideContext(), "acct", AgentDto{Name: name, Description: "d", SystemPrompt: "p"}, nil, true)
		require.Error(t, err, name)
		assert.Contains(t, err.Error(), "reserved for the platform", name)
	}
}
