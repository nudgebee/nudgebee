//nolint:all
package googleai

import (
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"log/slog"
	"strings"
	"time"

	"nudgebee/llm/common"

	"github.com/tmc/langchaingo/llms"
	"google.golang.org/genai"
)

var (
	ErrNoContentInResponse   = errors.New("no content in generation response")
	ErrUnknownPartInResponse = errors.New("unknown part type in generation response")
	ErrInvalidMimeType       = errors.New("invalid mime type on content")
	ErrorNilIterator         = errors.New("iterator is nil")
	// ErrStreamIncomplete marks a stream that ended before the model said it was
	// done. Gemini sets a finish reason on its last chunk, so a stream that
	// closes without one was cut off (seen during provider 503s), and its text
	// is a fragment, not an answer. The message contains "streaming error" so
	// the caller's transient-error check retries it and then falls back.
	ErrStreamIncomplete = errors.New("streaming error: stream ended without a finish reason (response incomplete)")
)

const (
	CITATIONS            = "citations"
	SAFETY               = "safety"
	RoleSystem           = "system"
	RoleModel            = "model"
	RoleUser             = "user"
	RoleTool             = "tool"
	ResponseMIMETypeJson = "application/json"
)

// Call implements the [llms.Model] interface.
func (g *GoogleAI) Call(ctx context.Context, prompt string, options ...llms.CallOption) (string, error) {
	return llms.GenerateFromSinglePrompt(ctx, g, prompt, options...)
}

// GenerateContent implements the [llms.Model] interface.
func (g *GoogleAI) GenerateContent(
	ctx context.Context,
	messages []llms.MessageContent,
	options ...llms.CallOption,
) (*llms.ContentResponse, error) {
	if g.CallbacksHandler != nil {
		g.CallbacksHandler.HandleLLMGenerateContentStart(ctx, messages)
	}

	opts := llms.CallOptions{
		Model:          g.opts.DefaultModel,
		CandidateCount: g.opts.DefaultCandidateCount,
		MaxTokens:      g.opts.DefaultMaxTokens,
		Temperature:    g.opts.DefaultTemperature,
		TopP:           g.opts.DefaultTopP,
		TopK:           g.opts.DefaultTopK,
	}
	for _, opt := range options {
		opt(&opts)
	}

	// Update the tracked model if it was overridden
	effectiveModel := opts.Model
	if effectiveModel != "" && effectiveModel != g.model {
		g.model = effectiveModel
	}

	// Build the GenerateContentConfig
	temp := float32(opts.Temperature)
	topP := float32(opts.TopP)
	topK := float32(opts.TopK)

	cfg := &genai.GenerateContentConfig{
		CandidateCount:  int32(opts.CandidateCount),
		MaxOutputTokens: int32(opts.MaxTokens),
		Temperature:     &temp,
		TopP:            &topP,
		TopK:            &topK,
		StopSequences:   opts.StopWords,
		SafetySettings: []*genai.SafetySetting{
			{
				Category:  genai.HarmCategoryDangerousContent,
				Threshold: genai.HarmBlockThreshold(g.opts.HarmThreshold),
			},
			{
				Category:  genai.HarmCategoryHarassment,
				Threshold: genai.HarmBlockThreshold(g.opts.HarmThreshold),
			},
			{
				Category:  genai.HarmCategoryHateSpeech,
				Threshold: genai.HarmBlockThreshold(g.opts.HarmThreshold),
			},
			{
				Category:  genai.HarmCategorySexuallyExplicit,
				Threshold: genai.HarmBlockThreshold(g.opts.HarmThreshold),
			},
		},
	}

	// Apply cached content name so Gemini prepends the cached system instruction.
	// Without this, the caching layer strips the system message from the request but
	// never tells Gemini which cached content to use, resulting in a bare human message
	// that triggers MALFORMED_FUNCTION_CALL on XML-heavy ReAct prompts.
	if val, ok := opts.Metadata["CachedContentName"]; ok {
		if name, ok := val.(string); ok && name != "" {
			cfg.CachedContent = name
		}
	}

	// Gemini rejects setting both at once: 400 INVALID_ARGUMENT "You can only set
	// only one of thinking budget and thinking level" (confirmed live against the
	// real API — the SDK struct allows both but server-side validation doesn't).
	_, hasThinkingBudget := opts.Metadata["ThinkingBudget"]

	// ThinkingConfig with the string-based ThinkingLevel API is only accepted
	// by a subset of Gemini models (currently gemini-3.x families). Older
	// thinking-capable models like gemini-2.5-flash reject ThinkingLevel with
	// HTTP 400 "Thinking level is not supported for this model". Gate the
	// application so callers can safely pass WithThinkingLevel without knowing
	// the model — unsupported models just resolve as a normal call.
	if val, ok := opts.Metadata["ThinkingLevel"]; ok && !hasThinkingBudget && supportsThinkingLevelOption(opts.Model) {
		if level, ok := val.(string); ok && level != "" {
			if cfg.ThinkingConfig == nil {
				cfg.ThinkingConfig = &genai.ThinkingConfig{}
			}
			cfg.ThinkingConfig.ThinkingLevel = genai.ThinkingLevel(strings.ToUpper(level))
		}
	}

	// budget >= 0, not > 0: Gemini treats ThinkingBudget=0 as "disable thinking", a real value.
	if val, ok := opts.Metadata["ThinkingBudget"]; ok && isThinkingModel(opts.Model) {
		if budget, ok := val.(int); ok && budget >= 0 {
			if cfg.ThinkingConfig == nil {
				cfg.ThinkingConfig = &genai.ThinkingConfig{}
			}
			b := int32(budget)
			cfg.ThinkingConfig.ThinkingBudget = &b
		}
	}

	// set ResponseMIMEType from either opts.JSONMode or opts.ResponseMIMEType
	switch {
	case opts.ResponseMIMEType != "" && opts.JSONMode:
		return nil, fmt.Errorf("conflicting options, can't use JSONMode and ResponseMIMEType together")
	case opts.ResponseMIMEType != "" && !opts.JSONMode:
		cfg.ResponseMIMEType = opts.ResponseMIMEType
	case opts.ResponseMIMEType == "" && opts.JSONMode:
		cfg.ResponseMIMEType = ResponseMIMETypeJson
	}

	var err error
	// Tools and CachedContent are mutually exclusive on the live request: Gemini
	// returns 400 "CachedContent can not be used with GenerateContent request
	// setting system_instruction, tools or tool_config". When cached content is in
	// play the tools were baked into it at creation time (CreateCachedContent), so
	// sending them again here is both redundant and fatal. Leaving cfg.Tools nil is
	// correct — the cache supplies the declarations.
	if cfg.CachedContent == "" {
		if cfg.Tools, err = convertTools(opts.Tools); err != nil {
			return nil, err
		}
	}

	// When no tools are provided, explicitly disable function calling.
	// Gemini 3 Flash models may attempt function calls when prompts contain XML-like
	// tags (e.g. <final_answer>, <missing_information>), returning MALFORMED_FUNCTION_CALL
	// with empty content. Setting ToolConfig to NONE prevents this behavior.
	// EXCEPTION: When CachedContent is set, Gemini rejects any combination of
	// CachedContent with tools, tool_config, or system_instruction in the live request —
	// all must have been baked into the cached content at creation time.
	// NOTE: cfg.Tools must be set to a non-nil empty slice for the API to respect ToolConfig;
	// when Tools is nil, the API ignores ToolConfig entirely.
	if len(cfg.Tools) == 0 && cfg.CachedContent == "" {
		cfg.Tools = []*genai.Tool{}
		cfg.ToolConfig = &genai.ToolConfig{
			FunctionCallingConfig: &genai.FunctionCallingConfig{
				Mode: genai.FunctionCallingConfigModeNone,
			},
		}
	}

	// dispatch is a closure so we can re-invoke after stripping ThinkingConfig
	// on a thinking-level-unsupported 400 (defensive backstop for the gate
	// above: if the allowlist falls behind a newly-restricted model, the gate
	// misses and the API surfaces the 400 — we recover by stripping the option
	// and retrying once rather than failing the user-facing call).
	var response *llms.ContentResponse
	dispatch := func() (*llms.ContentResponse, error) {
		if len(messages) == 1 {
			theMessage := messages[0]
			if theMessage.Role != llms.ChatMessageTypeHuman {
				return nil, fmt.Errorf("got %v message role, want human", theMessage.Role)
			}
			return generateFromSingleMessage(ctx, g.client, opts.Model, theMessage.Parts, cfg, &opts)
		}
		return generateFromMessages(ctx, g.client, opts.Model, messages, cfg, &opts)
	}

	response, err = dispatch()
	if err != nil && cfg.ThinkingConfig != nil && isThinkingLevelUnsupportedError(err) {
		slog.Warn("googleai: model rejected ThinkingLevel; retrying without it",
			"model", opts.Model, "error", err.Error())
		cfg.ThinkingConfig = nil
		response, err = dispatch()
	}
	if err != nil {
		return nil, err
	}

	if g.CallbacksHandler != nil {
		g.CallbacksHandler.HandleLLMGenerateContentEnd(ctx, response)
	}

	return response, nil
}

// convertCandidates converts a sequence of genai.Candidate to a response.
// isThinkingModel returns true for Gemini families that support thoughts
// (2.5 and 3.x). Used as the gate for the schema-drift warning below — if
// one of these returns ThoughtsTokenCount=0 alongside non-zero output, the
// SDK has likely renamed the field and we're silently undercounting cost.
func isThinkingModel(modelName string) bool {
	if modelName == "" {
		return false
	}
	m := strings.ToLower(modelName)
	return strings.HasPrefix(m, "gemini-2.5") || strings.HasPrefix(m, "gemini-3") || strings.HasPrefix(m, "gemini-4")
}

// supportsThinkingLevelOption returns true only for models that accept the
// string-based ThinkingLevel API (gemini-3.x and gemini-4). Gemini 2.5 thinking models
// (e.g. gemini-2.5-flash, gemini-2.5-pro) reason via the older numeric
// ThinkingBudget field — passing them ThinkingLevel returns HTTP 400
// "Thinking level is not supported for this model" and aborts the call.
// Narrower than isThinkingModel by design: that helper gates cost-accounting
// (must include 2.5), this one gates the request-config option (must not).
func supportsThinkingLevelOption(modelName string) bool {
	if modelName == "" {
		return false
	}
	m := strings.ToLower(modelName)
	return strings.HasPrefix(m, "gemini-3") || strings.HasPrefix(m, "gemini-4")
}

// isThinkingLevelUnsupportedError matches the specific Gemini API rejection
// for ThinkingLevel on a model that doesn't accept it, or doesn't accept the
// requested value: "Thinking level is not supported for this model." or
// "Thinking level MINIMAL is not supported for this model." (Gemini 3.1 Pro,
// Gemini 4), surfaced inside a 400 INVALID_ARGUMENT — either as the raw error or wrapped through the
// streaming path ("error in stream mode: Error 400, Message: ...").
func isThinkingLevelUnsupportedError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "thinking level") && strings.Contains(msg, "is not supported")
}

// Thought signatures are Gemini's opaque record of the reasoning that produced a
// function call. A 2.5/3.x thinking model returns one on the part carrying the
// call, and expects it back verbatim whenever that call is replayed in history —
// on 3.x this is enforced, not advisory, and a replay without it fails the whole
// request with HTTP 400.
//
// langchaingo's llms.ToolCall has no field for it (ID / Type / FunctionCall
// only) and llms.ContentPart cannot be implemented outside that package (the
// isPart() marker is unexported), so the signature travels through the two
// generic side channels the interface already provides: out on
// ContentChoice.GenerationInfo, back in on CallOptions.Metadata.
//
// The two directions are keyed differently ON PURPOSE. Coming out, no id exists
// yet (Gemini does not return one), so the only correlation available is
// position. Going back in, the caller has assigned its own ids, so the map is
// keyed by llms.ToolCall.ID.
const (
	// GenerationInfoThoughtSignatures holds [][]byte, positionally aligned with
	// ContentChoice.ToolCalls. Entry i may be nil when the model returned none.
	GenerationInfoThoughtSignatures = "thought_signatures"

	// MetadataThoughtSignatures holds map[string][]byte keyed by
	// llms.ToolCall.ID, supplying signatures for tool calls being replayed.
	MetadataThoughtSignatures = "thought_signatures_by_tool_call_id"
)

func hasAnyThoughtSignature(signatures [][]byte) bool {
	for _, s := range signatures {
		if len(s) > 0 {
			return true
		}
	}
	return false
}

// thoughtSignaturesFromOptions extracts the replay map, tolerating absence and
// a wrong-typed value rather than failing the request: a missing signature
// degrades model reasoning, but a panic here would take down every call.
func thoughtSignaturesFromOptions(opts *llms.CallOptions) map[string][]byte {
	if opts == nil || len(opts.Metadata) == 0 {
		return nil
	}
	signatures, ok := opts.Metadata[MetadataThoughtSignatures].(map[string][]byte)
	if !ok {
		return nil
	}
	return signatures
}

func convertCandidates(modelName string, candidates []*genai.Candidate, usage *genai.GenerateContentResponseUsageMetadata) (*llms.ContentResponse, error) {
	var contentResponse llms.ContentResponse
	var toolCalls []llms.ToolCall
	// thoughtSignatures is POSITIONALLY aligned with toolCalls: entry i belongs
	// to toolCalls[i]. Position is the only usable key here — Gemini returns no
	// id for a function call (the ToolCall built below has an empty ID; callers
	// synthesize one), so there is nothing else to correlate on at this point.
	var thoughtSignatures [][]byte

	for _, candidate := range candidates {
		buf := strings.Builder{}

		if candidate.Content != nil {
			for _, part := range candidate.Content.Parts {
				if part.Thought {
					// Skip thinking/reasoning tokens (Gemini 2.5+)
					continue
				}
				if part.Text != "" {
					_, err := buf.WriteString(part.Text)
					if err != nil {
						return nil, err
					}
				}
				if part.FunctionCall != nil {
					fc := part.FunctionCall
					b, err := common.MarshalJson(fc.Args)
					if err != nil {
						return nil, err
					}
					toolCall := llms.ToolCall{
						FunctionCall: &llms.FunctionCall{
							Name:      fc.Name,
							Arguments: string(b),
						},
					}
					toolCalls = append(toolCalls, toolCall)
					// Gemini 2.5/3.x thinking models attach an opaque signature of
					// the reasoning that produced this call. It MUST be replayed
					// verbatim alongside the same functionCall in history, or 3.x
					// rejects the request outright ("Function call is missing a
					// thought_signature in functionCall parts"). llms.ToolCall has
					// nowhere to carry it, so it is surfaced positionally via
					// GenerationInfo and re-supplied on the next request through
					// CallOptions.Metadata. Append unconditionally — including nil
					// — to keep index alignment with toolCalls exact.
					thoughtSignatures = append(thoughtSignatures, part.ThoughtSignature)
				}
				if part.InlineData != nil {
					// Silently skip inline data parts (e.g. generated images)
					slog.Warn("googleai: skipping InlineData part in response")
				}
			}
		}

		metadata := make(map[string]any)
		metadata[CITATIONS] = candidate.CitationMetadata
		metadata[SAFETY] = candidate.SafetyRatings

		if usage != nil {
			metadata["input_tokens"] = usage.PromptTokenCount
			metadata["output_tokens"] = usage.CandidatesTokenCount
			metadata["total_tokens"] = usage.TotalTokenCount
			// Standardized field names for cross-provider compatibility
			metadata["PromptTokens"] = usage.PromptTokenCount
			metadata["CompletionTokens"] = usage.CandidatesTokenCount
			metadata["TotalTokens"] = usage.TotalTokenCount

			// Cache-related token information (if available)
			if usage.CachedContentTokenCount > 0 {
				metadata["CachedTokens"] = usage.CachedContentTokenCount
				metadata["CacheReadInputTokens"] = usage.CachedContentTokenCount // Anthropic compatibility
				// Google AI includes cached tokens in the prompt count, calculate non-cached
				metadata["NonCachedInputTokens"] = usage.PromptTokenCount - usage.CachedContentTokenCount
			}
		}

		// Google AI doesn't surface thinking content as a separate Part — we keep an
		// empty placeholder for cross-provider symmetry with OpenAI o1.
		metadata["ThinkingContent"] = ""
		// ThoughtsTokenCount is reported by Gemini 2.5+ thinking models in
		// usage_metadata. Pre-2.5 models return 0. Captured here so the
		// cost formula can charge thinking tokens at the output rate.
		if usage != nil {
			thoughts := int(usage.ThoughtsTokenCount)
			metadata["ThinkingTokens"] = thoughts
			// Defensive: thinking-class models with non-zero prompt+output but
			// zero thoughts are suspicious. Catches SDK schema drift (e.g.
			// genai v2 renaming the field) — without this, cost would silently
			// undercount by output_rate × thinking_tokens for every call.
			if thoughts == 0 && usage.PromptTokenCount > 0 && usage.CandidatesTokenCount > 0 && isThinkingModel(modelName) {
				slog.Warn("googleai: thinking-class model returned 0 thoughts; SDK schema may have changed",
					"model", modelName,
					"prompt_tokens", usage.PromptTokenCount,
					"output_tokens", usage.CandidatesTokenCount)
			}
		} else {
			metadata["ThinkingTokens"] = 0
		}

		// Note: Google AI's CachedContent requires pre-created cached content via API,
		// not inline cache control like Anthropic. Use Client.CreateCachedContent() for caching.

		// Surface the signatures only when at least one is non-empty, so
		// non-thinking models and tool-less turns keep GenerationInfo unchanged.
		if hasAnyThoughtSignature(thoughtSignatures) {
			metadata[GenerationInfoThoughtSignatures] = thoughtSignatures
		}

		contentResponse.Choices = append(contentResponse.Choices,
			&llms.ContentChoice{
				Content:        buf.String(),
				StopReason:     string(candidate.FinishReason),
				GenerationInfo: metadata,
				ToolCalls:      toolCalls,
			})
	}
	return &contentResponse, nil
}

// convertParts converts between a sequence of langchain parts and genai parts.
// convertParts converts langchaingo parts to genai parts. thoughtSignatures
// (keyed by llms.ToolCall.ID, may be nil) re-attaches Gemini's opaque reasoning
// signature to each replayed function call — see MetadataThoughtSignatures.
func convertParts(ctx context.Context, parts []llms.ContentPart, thoughtSignatures map[string][]byte) ([]*genai.Part, error) {
	convertedParts := make([]*genai.Part, 0, len(parts))
	for _, part := range parts {
		var out *genai.Part

		switch p := part.(type) {
		case llms.TextContent:
			if p.Text == "" {
				continue // Skip empty text parts — Google AI rejects them with INVALID_ARGUMENT
			}
			out = &genai.Part{Text: p.Text}
		case llms.BinaryContent:
			out = &genai.Part{InlineData: &genai.Blob{MIMEType: p.MIMEType, Data: p.Data}}
		case llms.ImageURLContent:
			mimeType, data, err := common.FetchImageSafely(ctx, p.URL, common.SafeFetchOptions{
				MaxSizeBytes: 20 * 1024 * 1024,
				Timeout:      30 * time.Second,
			})
			if err != nil {
				return nil, err
			}
			out = &genai.Part{InlineData: &genai.Blob{MIMEType: mimeType, Data: data}}
		case llms.ToolCall:
			fc := p.FunctionCall
			var argsMap map[string]any
			if err := common.UnmarshalJson([]byte(fc.Arguments), &argsMap); err != nil {
				return convertedParts, err
			}
			out = &genai.Part{
				FunctionCall: &genai.FunctionCall{
					Name: fc.Name,
					Args: argsMap,
				},
			}
			// Replay the reasoning signature that produced this call. Gemini 3.x
			// rejects the entire request when a functionCall part comes back
			// without it, so a miss here is a hard failure, not degraded quality.
			if sig, ok := thoughtSignatures[p.ID]; ok && len(sig) > 0 {
				out.ThoughtSignature = sig
			}
		case llms.ToolCallResponse:
			out = &genai.Part{
				FunctionResponse: &genai.FunctionResponse{
					Name: p.Name,
					Response: map[string]any{
						"response": p.Content,
					},
				},
			}
		default:
			// Skip unknown part types gracefully
			slog.Warn("googleai: skipping unknown content part type", "type", fmt.Sprintf("%T", part))
			continue
		}

		convertedParts = append(convertedParts, out)
	}
	return convertedParts, nil
}

// convertContent converts between a langchain MessageContent and genai content.
func convertContent(ctx context.Context, content llms.MessageContent, thoughtSignatures map[string][]byte) (*genai.Content, error) {
	parts, err := convertParts(ctx, content.Parts, thoughtSignatures)
	if err != nil {
		return nil, err
	}

	c := &genai.Content{
		Parts: parts,
	}

	switch content.Role {
	case llms.ChatMessageTypeSystem:
		c.Role = RoleSystem
	case llms.ChatMessageTypeAI:
		c.Role = RoleModel
	case llms.ChatMessageTypeHuman:
		c.Role = RoleUser
	case llms.ChatMessageTypeGeneric:
		c.Role = RoleUser
	case llms.ChatMessageTypeTool:
		c.Role = RoleUser
	case llms.ChatMessageTypeFunction:
		fallthrough
	default:
		return nil, fmt.Errorf("role %v not supported", content.Role)
	}

	return c, nil
}

// generateFromSingleMessage generates content from the parts of a single message.
func generateFromSingleMessage(
	ctx context.Context,
	client *genai.Client,
	modelName string,
	parts []llms.ContentPart,
	cfg *genai.GenerateContentConfig,
	opts *llms.CallOptions,
) (*llms.ContentResponse, error) {
	convertedParts, err := convertParts(ctx, parts, thoughtSignaturesFromOptions(opts))
	if err != nil {
		return nil, err
	}

	contents := []*genai.Content{
		{Parts: convertedParts, Role: RoleUser},
	}

	if opts.StreamingFunc == nil {
		resp, err := client.Models.GenerateContent(ctx, modelName, contents, cfg)
		if err != nil {
			return nil, err
		}
		if len(resp.Candidates) == 0 {
			return nil, ErrNoContentInResponse
		}
		return convertCandidates(modelName, resp.Candidates, resp.UsageMetadata)
	}
	return streamFromContents(ctx, client, modelName, contents, cfg, opts)
}

func generateFromMessages(
	ctx context.Context,
	client *genai.Client,
	modelName string,
	messages []llms.MessageContent,
	cfg *genai.GenerateContentConfig,
	opts *llms.CallOptions,
) (*llms.ContentResponse, error) {
	contents := make([]*genai.Content, 0, len(messages))
	// Resolved once: every replayed function call in this request looks up its
	// signature here (see MetadataThoughtSignatures).
	signatures := thoughtSignaturesFromOptions(opts)

	// Merge all system messages into a single SystemInstruction.
	// Google AI expects exactly one SystemInstruction — multiple system messages
	// must have their parts concatenated, not overwritten.
	var systemParts []*genai.Part
	for _, mc := range messages {
		content, err := convertContent(ctx, mc, signatures)
		if err != nil {
			return nil, err
		}
		if len(content.Parts) == 0 {
			continue // Skip messages with no valid parts (e.g. all empty text)
		}
		if content.Role == RoleSystem {
			systemParts = append(systemParts, content.Parts...)
			continue
		}
		contents = append(contents, content)
	}
	if len(systemParts) > 0 {
		cfg.SystemInstruction = &genai.Content{Role: RoleSystem, Parts: systemParts}
	}
	if filled := fillUnsignedCurrentTurnCalls(contents); filled > 0 {
		// Google warns the placeholder can lower answer quality on that step.
		slog.Info("googleai: sent placeholder thought signature for unsigned function calls",
			"model", modelName, "steps", filled)
	}

	if opts.StreamingFunc == nil {
		resp, err := client.Models.GenerateContent(ctx, modelName, contents, cfg)
		if err != nil {
			return nil, err
		}
		if len(resp.Candidates) == 0 {
			return nil, ErrNoContentInResponse
		}
		return convertCandidates(modelName, resp.Candidates, resp.UsageMetadata)
	}
	return streamFromContents(ctx, client, modelName, contents, cfg, opts)
}

// skipThoughtSignatureValidator is the value Google documents for a functionCall
// part the API did not generate (e.g. history from another model): it makes
// Gemini accept the part instead of rejecting the request.
var skipThoughtSignatureValidator = []byte("skip_thought_signature_validator")

// fillUnsignedCurrentTurnCalls gives each model step of the current turn that
// has no signature the placeholder on its first function call — the same shape
// Gemini itself returns (it signs only the first call of a parallel batch) —
// and returns how many steps it filled.
//
// Gemini 3.x checks signatures only on the current turn (everything after the
// last user text message) and rejects the whole request when one is missing.
// Calls there arrive unsigned when another model made them (a fallback from a
// non-Gemini model mid tool loop) or when the caller has no signature to send
// (the code agent's llm-server bridge). Earlier turns are left untouched.
func fillUnsignedCurrentTurnCalls(contents []*genai.Content) int {
	turnStart := 0
	for i, content := range contents {
		if content.Role != RoleUser {
			continue
		}
		for _, part := range content.Parts {
			if part.Text != "" {
				turnStart = i + 1
				break
			}
		}
	}
	filled := 0
	for _, content := range contents[turnStart:] {
		if content.Role != RoleModel {
			continue
		}
		var first *genai.Part
		signed := false
		for _, part := range content.Parts {
			if part.FunctionCall == nil {
				continue
			}
			if first == nil {
				first = part
			}
			if len(part.ThoughtSignature) > 0 {
				signed = true
			}
		}
		if first != nil && !signed {
			first.ThoughtSignature = skipThoughtSignatureValidator
			filled++
		}
	}
	return filled
}

// streamFromContents handles streaming generation and returns a fully accumulated response.
func streamFromContents(
	ctx context.Context,
	client *genai.Client,
	modelName string,
	contents []*genai.Content,
	cfg *genai.GenerateContentConfig,
	opts *llms.CallOptions,
) (*llms.ContentResponse, error) {
	return accumulateStream(ctx, modelName, client.Models.GenerateContentStream(ctx, modelName, contents, cfg), opts)
}

// accumulateStream folds stream chunks into one response, passing text to the
// caller's streaming function as it arrives.
func accumulateStream(
	ctx context.Context,
	modelName string,
	stream iter.Seq2[*genai.GenerateContentResponse, error],
	opts *llms.CallOptions,
) (*llms.ContentResponse, error) {
	// Accumulate parts and usage from stream chunks
	accCandidate := &genai.Candidate{
		Content: &genai.Content{},
	}
	var lastUsage *genai.GenerateContentResponseUsageMetadata
	// stoppedEarly: the stream did not run to its own end — the prompt was
	// blocked or the caller asked to stop. Neither is a cut-off.
	stoppedEarly := false

	for resp, err := range stream {
		if err != nil {
			return nil, fmt.Errorf("error in stream mode: %w", err)
		}

		if len(resp.Candidates) == 0 {
			// A blocked prompt says so in PromptFeedback. A chunk with no
			// candidates and no block reason is not a stop: during Gemini 500s
			// (dev 2026-10-20 01:28-01:30Z) streams ended this way after a few
			// tokens, and the fragment was returned as a finished answer. Keep
			// its usage and let the finish-reason check below decide.
			if resp.PromptFeedback != nil && resp.PromptFeedback.BlockReason != "" &&
				resp.PromptFeedback.BlockReason != genai.BlockedReasonUnspecified {
				stoppedEarly = true
				break
			}
			if resp.UsageMetadata != nil {
				lastUsage = resp.UsageMetadata
			}
			continue
		}
		if len(resp.Candidates) != 1 {
			return nil, fmt.Errorf("expect single candidate in stream mode; got %v", len(resp.Candidates))
		}
		respCandidate := resp.Candidates[0]
		if respCandidate.FinishReason != "" && respCandidate.FinishReason != genai.FinishReasonUnspecified {
			accCandidate.FinishReason = respCandidate.FinishReason
		}

		if respCandidate.Content == nil {
			break
		}

		accCandidate.Content.Parts = append(accCandidate.Content.Parts, respCandidate.Content.Parts...)
		accCandidate.Content.Role = respCandidate.Content.Role
		accCandidate.SafetyRatings = respCandidate.SafetyRatings
		accCandidate.CitationMetadata = respCandidate.CitationMetadata
		accCandidate.TokenCount += respCandidate.TokenCount

		if resp.UsageMetadata != nil {
			lastUsage = resp.UsageMetadata
		}

		// Stream text tokens as they arrive
		for _, part := range respCandidate.Content.Parts {
			if part.Thought {
				continue
			}
			if part.Text != "" {
				if opts.StreamingFunc(ctx, []byte(part.Text)) != nil {
					stoppedEarly = true
					goto done
				}
			}
		}
	}
done:
	if !stoppedEarly && (accCandidate.FinishReason == "" || accCandidate.FinishReason == genai.FinishReasonUnspecified) {
		return nil, ErrStreamIncomplete
	}
	return convertCandidates(modelName, []*genai.Candidate{accCandidate}, lastUsage)
}

// convertSchemaRecursive recursively converts a schema map to a genai.Schema
func convertSchemaRecursive(schemaMap map[string]any, toolIndex int, propertyPath string) (*genai.Schema, error) {
	schema := &genai.Schema{}

	if ty, ok := schemaMap["type"]; ok {
		tyString, ok := ty.(string)
		if !ok {
			return nil, fmt.Errorf("tool [%d], property [%s]: expected string for type", toolIndex, propertyPath)
		}
		schema.Type = convertToolSchemaType(tyString)
	}

	if desc, ok := schemaMap["description"]; ok {
		descString, ok := desc.(string)
		if !ok {
			return nil, fmt.Errorf("tool [%d], property [%s]: expected string for description", toolIndex, propertyPath)
		}
		schema.Description = descString
	}

	// Handle object properties recursively
	if properties, ok := schemaMap["properties"]; ok {
		propMap, ok := properties.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("tool [%d], property [%s]: expected map for properties", toolIndex, propertyPath)
		}

		schema.Properties = make(map[string]*genai.Schema)
		for propName, propValue := range propMap {
			valueMap, ok := propValue.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("tool [%d], property [%s.%s]: expect to find a value map", toolIndex, propertyPath, propName)
			}

			nestedPath := propName
			if propertyPath != "" {
				nestedPath = propertyPath + "." + propName
			}

			nestedSchema, err := convertSchemaRecursive(valueMap, toolIndex, nestedPath)
			if err != nil {
				return nil, err
			}
			schema.Properties[propName] = nestedSchema
		}
	} else if schema.Type == genai.TypeObject && propertyPath == "" {
		// For top-level object schemas without properties, this is an error
		return nil, fmt.Errorf("tool [%d]: expected to find a map of properties", toolIndex)
	}

	// Handle array items recursively
	if items, ok := schemaMap["items"]; ok && schema.Type == genai.TypeArray {
		itemMap, ok := items.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("tool [%d], property [%s]: expect to find a map for array items", toolIndex, propertyPath)
		}

		itemsPath := propertyPath + "[]"
		itemsSchema, err := convertSchemaRecursive(itemMap, toolIndex, itemsPath)
		if err != nil {
			return nil, err
		}
		schema.Items = itemsSchema
	}

	// Handle required fields
	if required, ok := schemaMap["required"]; ok {
		if rs, ok := required.([]string); ok {
			schema.Required = rs
		} else if ri, ok := required.([]any); ok {
			rs := make([]string, 0, len(ri))
			for _, r := range ri {
				rString, ok := r.(string)
				if !ok {
					return nil, fmt.Errorf("tool [%d], property [%s]: expected string for required", toolIndex, propertyPath)
				}
				rs = append(rs, rString)
			}
			schema.Required = rs
		} else {
			return nil, fmt.Errorf("tool [%d], property [%s]: expected array for required", toolIndex, propertyPath)
		}
	}

	return schema, nil
}

// ValidateTools reports whether the given tool definitions convert cleanly into
// this provider's native schema, WITHOUT performing any API call.
//
// Google AI is the strictest schema validator of the providers in use (it rejects
// a non-string `type`, and an array property with no `items`), and a native
// tool-calling planner advertises an agent's ENTIRE toolset in one request — so a
// single malformed tool schema fails every request for that agent, not just calls
// to that one tool. Exposing the conversion lets a build-time test audit every
// registered tool offline instead of discovering each break as a live 400.
func ValidateTools(tools []llms.Tool) error {
	_, err := convertTools(tools)
	return err
}

// convertTools converts from a list of langchaingo tools to a list of genai tools.
func convertTools(tools []llms.Tool) ([]*genai.Tool, error) {
	genaiFuncDecls := make([]*genai.FunctionDeclaration, 0, len(tools))
	for i, tool := range tools {
		if tool.Type != "function" {
			return nil, fmt.Errorf("tool [%d]: unsupported type %q, want 'function'", i, tool.Type)
		}

		genaiFuncDecl := &genai.FunctionDeclaration{
			Name:        tool.Function.Name,
			Description: tool.Function.Description,
		}

		// Expect the Parameters field to be a map[string]any, from which we will
		// extract properties to populate the schema.
		params, ok := tool.Function.Parameters.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("tool [%d]: unsupported type %T of Parameters", i, tool.Function.Parameters)
		}

		schema, err := convertSchemaRecursive(params, i, "")
		if err != nil {
			return nil, err
		}
		genaiFuncDecl.Parameters = schema

		// google genai only support one tool, multiple tools must be embedded into function declarations:
		// https://github.com/GoogleCloudPlatform/generative-ai/issues/636
		// https://cloud.google.com/vertex-ai/generative-ai/docs/multimodal/function-calling#chat-samples
		genaiFuncDecls = append(genaiFuncDecls, genaiFuncDecl)
	}

	// Return nil if no tools are provided
	if len(genaiFuncDecls) == 0 {
		return nil, nil
	}

	genaiTools := []*genai.Tool{{FunctionDeclarations: genaiFuncDecls}}

	return genaiTools, nil
}

// convertToolSchemaType converts a tool's schema type from its langchaingo
// representation (string) to a genai enum.
func convertToolSchemaType(ty string) genai.Type {
	switch ty {
	case "object":
		return genai.TypeObject
	case "string":
		return genai.TypeString
	case "number":
		return genai.TypeNumber
	case "integer":
		return genai.TypeInteger
	case "boolean":
		return genai.TypeBoolean
	case "array":
		return genai.TypeArray
	default:
		return genai.TypeUnspecified
	}
}

// showContent is a debugging helper for genai.Content.
func showContent(w io.Writer, cs []*genai.Content) {
	fmt.Fprintf(w, "Content (len=%v)\n", len(cs))
	for i, c := range cs {
		fmt.Fprintf(w, "[%d]: Role=%s\n", i, c.Role)
		for j, p := range c.Parts {
			fmt.Fprintf(w, "  Parts[%v]: ", j)
			switch {
			case p.Text != "":
				fmt.Fprintf(w, "Text %q\n", p.Text)
			case p.InlineData != nil:
				fmt.Fprintf(w, "Blob MIME=%q, size=%d\n", p.InlineData.MIMEType, len(p.InlineData.Data))
			case p.FunctionCall != nil:
				fmt.Fprintf(w, "FunctionCall Name=%v, Args=%v\n", p.FunctionCall.Name, p.FunctionCall.Args)
			case p.FunctionResponse != nil:
				fmt.Fprintf(w, "FunctionResponse Name=%v Response=%v\n", p.FunctionResponse.Name, p.FunctionResponse.Response)
			default:
				fmt.Fprintf(w, "unknown/empty part\n")
			}
		}
	}
}
