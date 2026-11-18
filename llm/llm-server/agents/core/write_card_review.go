package core

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"nudgebee/llm/common"
	"nudgebee/llm/config"
	llmruntime "nudgebee/llm/llms/runtime"
	"nudgebee/llm/prompts"
	"nudgebee/llm/security"

	"github.com/google/uuid"
	"github.com/tmc/langchaingo/llms"
)

// WriteCardReview is the assistant's assessment of a write, shown on its approval card under the
// question: what the change affects and how to undo it. It is model-written, so every surface
// labels it as the assistant's and as possibly wrong.
type WriteCardReview struct {
	Impact string `json:"impact,omitempty"`
	Undo   string `json:"undo,omitempty"`
	// Reversible is "yes", "no" (Undo then says why not) or "unknown".
	Reversible string `json:"reversible"`
	// PriorStateSeen is true only when the steps the review read show the state the undo
	// restores; false makes every surface warn the approver to check it.
	PriorStateSeen bool `json:"prior_state_seen"`
}

// Values of WriteCardReview.Reversible.
const (
	ReviewReversibleYes     = "yes"
	ReviewReversibleNo      = "no"
	ReviewReversibleUnknown = "unknown"
)

// writeCardReviewAgent is the pseudo-agent the review's LLM call is booked against, so its cost
// is separable in usage reports.
const writeCardReviewAgent = "write_card_review"

const (
	// writeCardReviewDefaultTimeoutSeconds bounds the review when the config is unset or <= 0.
	// The card waits on it, so it is kept short; past it the card is raised without a review.
	writeCardReviewDefaultTimeoutSeconds = 20
	// The review reads the agent's own steps: each output cut in the middle to this many bytes
	// (a manifest's spec sits mid-output, so the cut is wide), and the whole trace to the total
	// cap, oldest steps dropped first.
	maxReviewStepOutputChars = 6000
	maxReviewStepsChars      = 40000
	maxReviewRequestChars    = 4000
	maxReviewTextChars       = 400
)

// generateWriteCardReviewFn is a test seam for the LLM call; tests that swap it stay
// non-parallel.
var generateWriteCardReviewFn = generateWriteCardReview

// writeCardReview is the assessment for a write's approval card, or nil: the flag is off, the
// call failed or timed out, or it returned nothing usable. The card is raised either way. The
// same card raised again while still pending (the same agent, the same confirmation key) keeps
// the review it already shows, so it does not change under the person reading it.
func (e *plannerExecutor) writeCardReview(action NBAgentPlannerToolAction, card FollowupRequest, confirmationKey string) *WriteCardReview {
	if !config.Config.WriteCardReviewEnabled {
		return nil
	}
	if r := pendingCardReview(e.agentRequest, card, confirmationKey); r != nil {
		return r
	}
	timeout := time.Duration(config.Config.WriteCardReviewTimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = writeCardReviewDefaultTimeoutSeconds * time.Second
	}
	callCtx, cancel := context.WithTimeout(e.ctx.GetContext(), timeout)
	defer cancel()
	ctx := e.ctx.WithContext(callCtx)

	steps := make([]NBAgentPlannerToolActionStep, len(e.steps))
	copy(steps, e.steps)
	start := time.Now()
	review, err := generateWriteCardReviewFn(ctx, e.agentRequest, card, steps)
	if err != nil {
		e.ctx.GetLogger().Warn("writecardreview: card raised without a review", "tool", action.Tool, "toolId", action.ToolID, "elapsed", time.Since(start), "error", err)
		return nil
	}
	if review == nil {
		e.ctx.GetLogger().Info("writecardreview: review had nothing usable, card raised without it", "tool", action.Tool, "toolId", action.ToolID)
		return nil
	}
	e.ctx.GetLogger().Info("writecardreview: reviewed", "tool", action.Tool, "toolId", action.ToolID, "elapsed", time.Since(start), "reversible", review.Reversible, "prior_state_seen", review.PriorStateSeen)
	return review
}

// pendingCardReview is the review the agent's pending card for the same write already shows, or
// nil. A key that is only the tool's name does not identify one write, so it never matches.
func pendingCardReview(request NBAgentRequest, card FollowupRequest, confirmationKey string) *WriteCardReview {
	if confirmationKey == "" || confirmationKey == card.ToolName || card.AgentId == uuid.Nil {
		return nil
	}
	dao := GetConversationDao()
	agents, err := dao.ListConversationAgents("", card.AgentId.String())
	if err != nil || len(agents) == 0 || agents[0].FollowupMessageID == uuid.Nil {
		return nil
	}
	msg, err := dao.GetConversationMessage(agents[0].FollowupMessageID.String(), request.AccountId, request.ConversationId)
	if err != nil || IsTerminalConversationStatus(msg.Status) || msg.MessageConfig == nil {
		return nil
	}
	var pending FollowupRequest
	if err := common.UnmarshalJson([]byte(*msg.MessageConfig), &pending); err != nil {
		return nil
	}
	if pending.ConfirmationKey != confirmationKey {
		return nil
	}
	return pending.Review
}

// generateWriteCardReview makes the review's LLM call.
func generateWriteCardReview(ctx *security.RequestContext, request NBAgentRequest, card FollowupRequest, steps []NBAgentPlannerToolActionStep) (*WriteCardReview, error) {
	systemPrompt, err := prompts.GetPromptStrict(ctx.GetContext(), prompts.PromptWriteCardReview, request.AccountId)
	if err != nil {
		return nil, fmt.Errorf("writecardreview: load prompt: %w", err)
	}
	mcList := []llms.MessageContent{
		{Role: llms.ChatMessageTypeSystem, Parts: []llms.ContentPart{llms.TextContent{Text: systemPrompt}}},
		{Role: llms.ChatMessageTypeHuman, Parts: []llms.ContentPart{llms.TextContent{Text: writeCardReviewInput(request, card, steps)}}},
	}
	// Same tier and cache scope as answer_confidence: a reading task over a bounded trace, with a
	// static system prompt shared by every conversation of the account.
	cacheCtx := security.NewRequestContext(
		context.WithValue(
			context.WithValue(ctx.GetContext(), llmruntime.ContextKeyModelTier, llmruntime.ModelTierSummary),
			llmruntime.ContextKeyCacheScope, llmruntime.CacheScopeAccount,
		),
		ctx.GetSecurityContext(),
		ctx.GetLogger(),
		ctx.GetTracer(),
		ctx.GetMeter(),
	)
	result, err := llmruntime.GenerateAndTrackLLMContent(
		cacheCtx, request.UserId, request.AccountId, request.ConversationId, request.MessageId, writeCardReviewAgent, true, mcList, true,
		llms.WithTemperature(0.0), llmruntime.WithThinkingLevel(llmruntime.ThinkingLevelFastTask),
	)
	if err != nil {
		return nil, fmt.Errorf("writecardreview: llm call: %w", err)
	}
	if len(result.Choices) == 0 {
		return nil, fmt.Errorf("writecardreview: empty response")
	}
	return parseWriteCardReview(result.Choices[0].Content), nil
}

// agentStepsFence matches the steps fence tag inside the rendered steps, so tool output cannot
// close the fence the input wraps it in.
var agentStepsFence = regexp.MustCompile(`(?i)</?\s*agent_steps\s*>`)

// writeCardReviewInput is the review's user message: the write, what the agent was asked, and its
// own steps so far.
func writeCardReviewInput(request NBAgentRequest, card FollowupRequest, steps []NBAgentPlannerToolActionStep) string {
	var b strings.Builder
	b.WriteString("## The change waiting for approval\n")
	fmt.Fprintf(&b, "Tool: %s\n", card.ToolName)
	if card.Target != nil {
		fmt.Fprintf(&b, "Lands on: %s %s\n", card.Target.Kind, card.Target.Name)
	}
	fmt.Fprintf(&b, "Card:\n%s\n\n", strings.TrimSpace(card.Question))
	fmt.Fprintf(&b, "## What the assistant was asked\n%s\n\n", TruncateHead(strings.TrimSpace(request.Query), maxReviewRequestChars))
	b.WriteString("## The assistant's steps so far\n<agent_steps>\n")
	b.WriteString(agentStepsFence.ReplaceAllString(formatReviewSteps(steps), "[tag]"))
	b.WriteString("\n</agent_steps>\n")
	return b.String()
}

// formatReviewSteps renders the completed steps, oldest first, keeping the most recent ones when
// they do not all fit. Steps still waiting on a person have no output and are left out.
func formatReviewSteps(steps []NBAgentPlannerToolActionStep) string {
	rendered := make([]string, 0, len(steps))
	for i, s := range steps {
		if s.Status == ToolStatusWaiting {
			continue
		}
		output := strings.TrimSpace(s.Observation)
		if output == "" {
			output = "(empty)"
		} else if len(output) > maxReviewStepOutputChars {
			output = TruncateMiddle(output, maxReviewStepOutputChars/2, maxReviewStepOutputChars/2)
		}
		rendered = append(rendered, fmt.Sprintf("%d. %s [%s]\n   input: %s\n   output: %s\n",
			i+1, s.Action.Tool, strings.ToLower(string(s.Status)), TruncateHead(strings.TrimSpace(s.Action.ToolInput), maxReviewRequestChars), output))
	}
	if len(rendered) == 0 {
		return "(no steps yet)"
	}
	total, first := 0, len(rendered)
	for first > 0 && total+len(rendered[first-1]) <= maxReviewStepsChars {
		first--
		total += len(rendered[first])
	}
	out := strings.Join(rendered[first:], "")
	if first > 0 {
		out = fmt.Sprintf("(the %d oldest steps are left out)\n", first) + out
	}
	return out
}

// parseWriteCardReview normalises the review's JSON. Nil when it is unparseable or says nothing.
func parseWriteCardReview(raw string) *WriteCardReview {
	var parsed struct {
		Impact         string `json:"impact"`
		Undo           string `json:"undo"`
		Reversible     string `json:"reversible"`
		PriorStateSeen bool   `json:"prior_state_seen"`
	}
	if err := common.ExtractAndUnmarshalJSON([]byte(raw), &parsed); err != nil {
		return nil
	}
	review := &WriteCardReview{
		Impact:         reviewText(parsed.Impact),
		Undo:           reviewText(parsed.Undo),
		Reversible:     ReviewReversibleUnknown,
		PriorStateSeen: parsed.PriorStateSeen,
	}
	switch strings.ToLower(strings.TrimSpace(parsed.Reversible)) {
	case ReviewReversibleYes:
		review.Reversible = ReviewReversibleYes
	case ReviewReversibleNo:
		review.Reversible = ReviewReversibleNo
	}
	if review.Impact == "" && review.Undo == "" {
		return nil
	}
	return review
}

var (
	// reviewMarkdownLink, reviewURL and reviewBroadcast find what a chat surface would turn into a
	// link or a notification. The review's text can be steered by tool output, and on Slack it sits
	// next to the Approve button.
	reviewMarkdownLink = regexp.MustCompile(`\[([^\]]*)\]\([^)]*\)`)
	reviewURL          = regexp.MustCompile(`(?i)\b(?:[a-z][a-z0-9+.-]*://|www\.)\S+`)
	reviewBroadcast    = regexp.MustCompile(`(?i)@(channel|here|everyone)\b`)
	// reviewAngles turns < and > into look-alikes: Slack reads <…> as a link or a mention
	// (<!channel>, <@U123>, <https://…|text>); a placeholder such as <previous value> stays readable.
	reviewAngles = strings.NewReplacer("<", "‹", ">", "›")
)

// reviewText trims, neutralises and caps a review field. Links and mentions are removed, so the
// model's text cannot put a link or a channel-wide ping beside an approval. A "Command - " inside
// it is neutralised too: on a card the last "Command - " line is the command, and the audit reads
// it from there.
func reviewText(s string) string {
	s = reviewMarkdownLink.ReplaceAllString(strings.TrimSpace(s), "$1")
	s = reviewURL.ReplaceAllString(s, "[link removed]")
	s = reviewAngles.Replace(s)
	s = reviewBroadcast.ReplaceAllString(s, "(at) $1")
	s = strings.ReplaceAll(s, "Command - ", "Command: ")
	if len(s) > maxReviewTextChars {
		s = TruncateHead(s, maxReviewTextChars) + "…"
	}
	return s
}

// ReviewLines renders a review as plain lines for surfaces that show only text (Slack, Teams,
// Google Chat): labelled as the assistant's, with the same warning the web card shows.
func ReviewLines(r *WriteCardReview) string {
	if r == nil {
		return ""
	}
	lines := []string{"_Assistant's assessment — may be wrong_"}
	if r.Impact != "" {
		lines = append(lines, "Affects: "+r.Impact)
	}
	switch {
	case r.Reversible == ReviewReversibleNo:
		lines = append(lines, strings.TrimSpace("Can't be undone: "+r.Undo))
	case r.Undo != "":
		lines = append(lines, "Undo: "+r.Undo)
	}
	if !r.PriorStateSeen {
		lines = append(lines, "The previous value was not checked — confirm it before approving.")
	}
	return strings.Join(lines, "\n")
}
