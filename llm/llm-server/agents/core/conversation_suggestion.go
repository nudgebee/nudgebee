package core

import (
	"context"
	"fmt"
	"math"
	"nudgebee/llm/common"
	llmruntime "nudgebee/llm/llms/runtime"
	"nudgebee/llm/prompts"
	"nudgebee/llm/security"
	toolcore "nudgebee/llm/tools/core"
	"sort"
	"strings"
	"time"

	"github.com/tmc/langchaingo/llms"
)

type ConversationSuggestionRequest struct {
	ConversationId string `json:"conversation_id" validate:"required"`
	AccountId      string `json:"account_id" mapstructure:"required" validate:"required"`
	UserId         string `json:"user_id" mapstructure:"required"`
	MessageId      string `json:"message_id" validate:"required"`
}

type ConversationSuggestionMessageResponse struct {
	Message string `json:"message" validate:"required"`
}

type ConversationSuggestionResponse struct {
	ConversationId string                                  `json:"conversation_id" validate:"required"`
	AccountId      string                                  `json:"account_id" mapstructure:"required" validate:"required"`
	MessageId      string                                  `json:"message_id" validate:"required"`
	Suggestions    []ConversationSuggestionMessageResponse `json:"suggestions" validate:"required"`
}

// StoredConversationSuggestions returns the suggestions already saved on a message,
// if it has any. Serving them costs no LLM call, so the API returns them before its
// budget check rather than after it.
func StoredConversationSuggestions(ctx *security.RequestContext, request ConversationSuggestionRequest, message ConversationMessage) (ConversationSuggestionResponse, bool) {
	if message.Suggestions == nil {
		return ConversationSuggestionResponse{}, false
	}
	var suggestions []ConversationSuggestionMessageResponse
	if err := common.UnmarshalJson([]byte(*message.Suggestions), &suggestions); err != nil {
		ctx.GetLogger().Error("suggestions: unable to parse suggestions", "error", err, "suggestions", *message.Suggestions)
		return ConversationSuggestionResponse{}, false
	}
	if len(suggestions) == 0 {
		return ConversationSuggestionResponse{}, false
	}
	return ConversationSuggestionResponse{
		ConversationId: request.ConversationId,
		AccountId:      request.AccountId,
		MessageId:      request.MessageId,
		Suggestions:    suggestions,
	}, true
}

// conversationSuggestionCallOptions are the LLM options for generating follow-up
// questions. A short list of suggested questions needs no deep reasoning: without
// an explicit level the call spent 520-608 thinking tokens on 66 output tokens.
func conversationSuggestionCallOptions() []llms.CallOption {
	return []llms.CallOption{llms.WithTemperature(0.7), llms.WithJSONMode(), llmruntime.WithThinkingLevel(llmruntime.ThinkingLevelFastTask)}
}

// suggestionHumanMessage is the question and answer, followed by the outline of the procedure
// the answer used when there is one.
func suggestionHumanMessage(question, answer, procedure string) string {
	message := fmt.Sprintf("question: %s\nanswer: %s", question, answer)
	if procedure != "" {
		message += "\n" + procedure
	}
	return message
}

func HandleConversationSuggestionRequest(ctx *security.RequestContext, request ConversationSuggestionRequest) (ConversationSuggestionResponse, error) {
	mesasge, err := GetConversationDao().GetConversationMessage(request.MessageId, request.AccountId, request.ConversationId)
	if err != nil {
		return ConversationSuggestionResponse{}, err
	}

	if stored, ok := StoredConversationSuggestions(ctx, request, mesasge); ok {
		return stored, nil
	}

	// Build the per-account tools list. Sort by agent name so the byte
	// sequence is deterministic across calls — ListAgents iterates a
	// map internally and Go map iteration is intentionally randomized,
	// so without this sort the cache blob would differ every call and
	// hit rate would collapse to ~0%.
	agentDtos := ListAgents(ctx, request.AccountId, true)
	sort.SliceStable(agentDtos, func(i, j int) bool { return agentDtos[i].Name < agentDtos[j].Name })
	agents := make([]string, 0, len(agentDtos))
	for _, a := range agentDtos {
		agents = append(agents, fmt.Sprintf("%s:  %s", a.Name, a.Description))
	}

	// Put the tools list in a second system message so it's captured by
	// the Account-scope cache below (stable per account, changes only
	// when agents are enabled/disabled). Previously this was inlined into
	// the human message, which meant ~500-800 tokens of per-account-static
	// content shipped fresh on every call.
	suggestionPrompt, err := prompts.GetPromptStrict(ctx.GetContext(), prompts.PromptConversationSuggestion, request.AccountId)
	if err != nil {
		return ConversationSuggestionResponse{}, fmt.Errorf("conversation suggestion: loading prompt: %w", err)
	}
	llmMessages := []llms.MessageContent{
		llms.TextParts(llms.ChatMessageTypeSystem, suggestionPrompt),
		llms.TextParts(llms.ChatMessageTypeSystem, "available_tools:\n"+strings.Join(agents, "\n")),
		llms.TextParts(
			llms.ChatMessageTypeHuman,
			suggestionHumanMessage(
				mesasge.Message,
				toolcore.StripChartData(mesasge.Response),
				procedureContextForSuggestion(ctx, request),
			),
		),
	}

	maxAttempts := 3
	var response *llms.ContentResponse
	var lastErr error

	// Account cache scope: the second system message above contains the
	// per-account available_tools list, so different accounts must land in
	// different cache slots. Global scope keys on agent+model only (see
	// generateCacheKey), which would cause every account to thrash a single
	// shared slot each time the tools-list bytes differ.
	suggestionCtx := security.NewRequestContext(
		context.WithValue(
			context.WithValue(ctx.GetContext(), llmruntime.ContextKeyCacheScope, llmruntime.CacheScopeAccount),
			llmruntime.ContextKeyModelTier, llmruntime.ModelTierSummary,
		),
		ctx.GetSecurityContext(),
		ctx.GetLogger(),
		ctx.GetTracer(),
		ctx.GetMeter(),
	)

	// Create a slice of integers to iterate over
	for attempt := range make([]int, maxAttempts) {
		if attempt > 0 {
			// Add exponential backoff
			backoffDuration := time.Duration(math.Pow(2, float64(attempt-1))) * time.Second
			ctx.GetLogger().Info("llm: retrying content generation",
				"attempt", attempt+1,
				"maxAttempts", maxAttempts,
				"backoff", backoffDuration.String(),
				"error", lastErr)
			time.Sleep(backoffDuration)
		}

		response, err = llmruntime.GenerateAndTrackLLMContent(suggestionCtx, request.UserId, request.AccountId, request.ConversationId, request.MessageId, "conversation_suggestion", true, llmMessages, true, conversationSuggestionCallOptions()...)
		if err == nil {
			break // Success, exit the retry loop
		}

		lastErr = err
		errMsg := err.Error()

		// Check if error is retryable
		isRetryableErr := strings.Contains(errMsg, "Model has timed out") ||
			strings.Contains(errMsg, "StatusCode: 408") ||
			strings.Contains(errMsg, "googleapi: Error 500:") ||
			strings.Contains(errMsg, "googleapi: Error 503:")

		if isRetryableErr && attempt < maxAttempts-1 {
			continue // Retryable error and we have attempts left
		}

		// Non-retryable error or last attempt failed
		ctx.GetLogger().Error("llm: unable to generate content",
			"error", err,
			"attempt", attempt+1,
			"maxAttempts", maxAttempts)
		return ConversationSuggestionResponse{}, fmt.Errorf("failed to generate content after %d attempts: %w", attempt+1, err)
	}
	responseData := response.Choices[0].Content
	//somedata cleanup because llms are adding these json quotes
	responseData = strings.TrimPrefix(responseData, "```json")
	responseData = strings.TrimSuffix(responseData, "```")
	responseData = strings.TrimPrefix(responseData, "`")
	responseData = strings.TrimSuffix(responseData, "`")

	responseMap := map[string][]string{}
	err = common.UnmarshalJson([]byte(responseData), &responseMap)
	if err != nil {
		ctx.GetLogger().Error("suggestions: unable to parse response", "error", err, "response", responseData)
		return ConversationSuggestionResponse{}, err
	}

	suggestions := responseMap["suggested_questions"]
	messages := []ConversationSuggestionMessageResponse{}
	for _, suggestion := range suggestions {
		messages = append(messages, ConversationSuggestionMessageResponse{
			Message: suggestion,
		})
	}

	if len(messages) > 0 {
		err = GetConversationDao().SaveConversationMessageSuggestion(request.MessageId, request.AccountId, request.ConversationId, messages)
		if err != nil {
			ctx.GetLogger().Error("suggestions: unable to save suggestions", "error", err)
		}
	}

	return ConversationSuggestionResponse{
		ConversationId: request.ConversationId,
		AccountId:      request.AccountId,
		MessageId:      request.MessageId,
		Suggestions:    messages,
	}, nil
}
