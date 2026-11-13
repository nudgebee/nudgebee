package core

import (
	"encoding/json"
	"strings"

	"nudgebee/llm/knowledge"
	"nudgebee/llm/security"
)

// EventTriageAgent is the agent alert triage runs as (#44040). Both triage AI
// calls go through the normal chat path as this one agent, so they are
// budget-gated, attributed to the tenant and the agent like any chat call, and
// use the model set for event_triage:
//   - triage_classification: the per-alert-type verdict, answered exactly as the
//     generic LLM agent answers it;
//   - triage_policy_check: whether the account's severity policy (the knowledge
//     bases mapped to this agent) sets the level of one new alert.
//
// Only the platform runs it. ListAgents leaves it out, and a turn from any other
// source is refused.
type EventTriageAgent struct {
	LLMAgent
}

func init() {
	RegisterNBAgentFactory(knowledge.TriageAgentName, func(accountId string) (NBAgent, error) {
		return EventTriageAgent{}, nil
	})
}

// eventTriageChatRefusal answers a turn that did not come from alert triage.
const eventTriageChatRefusal = "event_triage runs automatically during event triage; it does not answer chat."

func (EventTriageAgent) GetName() string { return knowledge.TriageAgentName }

// GetNameAliases is empty, never the generic agent's "LLM": knowledge and
// settings attached to that agent are not this one's.
func (EventTriageAgent) GetNameAliases() []string { return nil }

func (EventTriageAgent) GetDescription() string {
	return "Event and alert triage. Decides the severity of each alert type, and applies the customer's own severity policy (knowledge bases mapped here) to each new event."
}

func (EventTriageAgent) InternalAgent() bool { return true }

// SingleShot: every call is one answer in a throwaway conversation, so the
// conversational enrichment (titles, acknowledgments, context and memory
// extraction, grading, skill commands) is skipped.
func (EventTriageAgent) SingleShot() bool { return true }

func (EventTriageAgent) GetMemoryEnabled() bool { return false }

func (a EventTriageAgent) Execute(ctx *security.RequestContext, request NBAgentRequest) (NBAgentResponse, error) {
	switch request.ConversationSource {
	case ConversationSourceTriageClassification:
		return a.LLMAgent.Execute(ctx, request)
	case ConversationSourceTriagePolicyCheck:
		return eventTriagePolicyCheck(ctx, request), nil
	default:
		return NBAgentResponse{Response: []string{eventTriageChatRefusal}, Status: ConversationStatusFailed}, nil
	}
}

// eventTriagePolicyCheck reads the alert's facts from the query and answers with
// the decision as one JSON line. It never returns an error: a model or policy
// problem is a "failed" decision with a reason, which alert triage records on
// the alert, so a server error means only a fault outside this agent.
func eventTriagePolicyCheck(ctx *security.RequestContext, request NBAgentRequest) NBAgentResponse {
	var facts knowledge.TriageAlertFacts
	result := knowledge.TriagePolicyResult{Status: knowledge.TriagePolicyStatusFailed, Reason: "unreadable_alert_facts"}
	if err := json.Unmarshal([]byte(strings.TrimSpace(request.Query)), &facts); err != nil {
		ctx.GetLogger().Warn("event_triage: unreadable alert facts", "error", err, "account_id", request.AccountId)
	} else {
		result = knowledge.CheckTriagePolicy(ctx, request.AccountId, knowledge.TriagePolicyCall{
			UserId:         request.UserId,
			ConversationId: request.ConversationId,
			MessageId:      request.MessageId,
			AgentId:        request.AgentId,
		}, facts)
	}
	line, err := json.Marshal(result)
	if err != nil {
		line = []byte(`{"status":"failed","reason":"unencodable_result"}`)
	}
	return NBAgentResponse{Response: []string{string(line)}, Status: ConversationStatusCompleted}
}
