package bedrockclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/document"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
	"github.com/aws/smithy-go"
	"github.com/tmc/langchaingo/llms"
)

// These keys equal googleai's GenerationInfoThoughtSignatures and
// MetadataThoughtSignatures, so the planner's existing per-tool-call signature
// plumbing carries Claude's signed reasoning through tool loops unchanged.
const (
	GenerationInfoReasoning = "thought_signatures"
	MetadataReasoning       = "thought_signatures_by_tool_call_id"
)

// reasoningPrefix tags the replay blob so a value from another provider is ignored.
const reasoningPrefix = "bedrock-reasoning-v1:"

// converseReasoning is one reasoningContent block kept for replay.
type converseReasoning struct {
	Text      string `json:"text,omitempty"`
	Signature string `json:"signature,omitempty"`
	Redacted  []byte `json:"redacted,omitempty"`
}

// UsesConverse reports whether modelID goes through Converse when the flag is
// on. Imported nudgebee.* models keep their own path: Converse supports
// imported models only for some architectures.
func UsesConverse(modelID string) bool {
	return getProvider(modelID) != "nudgebee"
}

// CreateConverseCompletion sends messages through Converse, or ConverseStream
// when the caller streams.
func (c *Client) CreateConverseCompletion(ctx context.Context, modelID string, messages []llms.MessageContent, options llms.CallOptions) (*llms.ContentResponse, error) {
	toolConfig := buildConverseToolConfig(options.Tools)
	msgs, system, err := buildConverseTurns(messages, modelID, reasoningFromOptions(options), toolConfig != nil)
	if err != nil {
		return nil, err
	}
	if len(msgs) == 0 {
		return nil, fmt.Errorf("bedrock converse (model=%s): no non-system message to send", modelID)
	}

	input := &bedrockruntime.ConverseInput{
		ModelId:  aws.String(modelID),
		Messages: msgs,
		System:   system,
	}
	if len(system) == 0 {
		input.System = nil
	}
	input.InferenceConfig, input.AdditionalModelRequestFields = converseInferenceConfig(modelID, options)
	input.ToolConfig = toolConfig

	stream := options.StreamingFunc != nil
	for {
		var resp *llms.ContentResponse
		if stream {
			resp, err = converseStream(ctx, c.client, input, options)
		} else {
			resp, err = converse(ctx, c.client, input)
		}
		if err == nil {
			return resp, nil
		}
		// Some models reject a system prompt, or tool use while streaming; drop
		// each unsupported feature once and retry instead of failing the step.
		msg := validationMessage(err)
		switch {
		case len(input.System) > 0 && strings.Contains(msg, "system"):
			input.Messages = foldSystemIntoFirstUserTurn(input.System, input.Messages)
			input.System = nil
		case stream && input.ToolConfig != nil && strings.Contains(msg, "stream"):
			stream = false
		default:
			return nil, fmt.Errorf("bedrock converse (model=%s): %w", modelID, err)
		}
	}
}

func validationMessage(err error) string {
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) && apiErr.ErrorCode() == "ValidationException" {
		return strings.ToLower(apiErr.ErrorMessage())
	}
	return ""
}

func foldSystemIntoFirstUserTurn(system []types.SystemContentBlock, msgs []types.Message) []types.Message {
	var parts []string
	for _, b := range system {
		if t, ok := b.(*types.SystemContentBlockMemberText); ok {
			parts = append(parts, t.Value)
		}
	}
	if len(parts) == 0 || len(msgs) == 0 {
		return msgs
	}
	text := strings.Join(parts, "\n\n")
	out := make([]types.Message, len(msgs))
	copy(out, msgs)
	first := out[0]
	// A turn can't mix text and tool results, so a leading tool-result turn
	// carries the instructions inside its first result.
	if len(first.Content) > 0 {
		if tr, ok := first.Content[0].(*types.ContentBlockMemberToolResult); ok {
			cp := *tr
			cp.Value.Content = append([]types.ToolResultContentBlock{&types.ToolResultContentBlockMemberText{Value: text}}, tr.Value.Content...)
			first.Content = append([]types.ContentBlock{&cp}, first.Content[1:]...)
			out[0] = first
			return out
		}
	}
	first.Content = append([]types.ContentBlock{&types.ContentBlockMemberText{Value: text}}, first.Content...)
	out[0] = first
	return out
}

// converseInferenceConfig maps sampling options. Claude's thinking and top_k
// travel in additionalModelRequestFields; thinking forbids changed sampling.
func converseInferenceConfig(modelID string, options llms.CallOptions) (*types.InferenceConfiguration, document.Interface) {
	cfg := &types.InferenceConfiguration{}
	if len(options.StopWords) > 0 {
		cfg.StopSequences = options.StopWords
	}

	if getProvider(modelID) != "anthropic" {
		if options.MaxTokens > 0 {
			cfg.MaxTokens = aws.Int32(int32(options.MaxTokens))
		}
		if options.Temperature > 0 {
			cfg.Temperature = aws.Float32(float32(options.Temperature))
		}
		if options.TopP > 0 {
			cfg.TopP = aws.Float32(float32(options.TopP))
		}
		return cfg, nil
	}

	maxTokens := getMaxTokens(options.MaxTokens, 2048)
	cfg.MaxTokens = aws.Int32(int32(maxTokens))
	thinking, outputConfig := resolveAnthropicThinking(modelID, options, maxTokens)
	extra := map[string]any{}
	if thinking != nil {
		extra["thinking"] = thinking
	}
	if outputConfig != nil {
		extra["output_config"] = outputConfig
	}
	thinkingActive := (thinking != nil && thinking.Type != "disabled") || (outputConfig != nil && outputConfig.Effort != "")
	if !thinkingActive {
		if options.Temperature > 0 {
			cfg.Temperature = aws.Float32(float32(options.Temperature))
		}
		if options.TopP > 0 {
			cfg.TopP = aws.Float32(float32(options.TopP))
		}
		if options.TopK > 0 {
			extra["top_k"] = options.TopK
		}
	}
	if len(extra) == 0 {
		return cfg, nil
	}
	return cfg, document.NewLazyDocument(extra)
}

// buildConverseToolConfig returns nil when there are no usable tools: Converse
// rejects an empty tool configuration.
func buildConverseToolConfig(tools []llms.Tool) *types.ToolConfiguration {
	cfg := types.ToolConfiguration{}
	for _, t := range tools {
		if t.Function == nil || t.Function.Name == "" {
			continue
		}
		params := t.Function.Parameters
		if params == nil {
			params = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		cfg.Tools = append(cfg.Tools, &types.ToolMemberToolSpec{Value: types.ToolSpecification{
			Name:        aws.String(t.Function.Name),
			Description: aws.String(t.Function.Description),
			InputSchema: &types.ToolInputSchemaMemberJson{Value: document.NewLazyDocument(params)},
		}})
	}
	if len(cfg.Tools) == 0 {
		return nil
	}
	return &cfg
}

// converseCachePoint converts a cache marker for modelID, or nil when the model
// takes no cache points. Claude keeps the InvokeModel gating (3.7+, 1h TTL from
// 4.5); Amazon Nova takes 5-minute cache points.
func converseCachePoint(modelID string, cc *llms.CacheControl) *types.CachePointBlock {
	if cc == nil {
		return nil
	}
	if acc := anthropicCacheControlFor(modelID, cc); acc != nil {
		cp := &types.CachePointBlock{Type: types.CachePointTypeDefault}
		if acc.TTL == "1h" {
			cp.Ttl = types.CacheTTLOneHour
		}
		return cp
	}
	if getProvider(modelID) == "amazon" && strings.Contains(strings.ToLower(modelID), "nova") {
		return &types.CachePointBlock{Type: types.CachePointTypeDefault}
	}
	return nil
}

func isToolResultBlock(b types.ContentBlock) bool {
	_, ok := b.(*types.ContentBlockMemberToolResult)
	return ok
}

func isCachePointBlock(b types.ContentBlock) bool {
	_, ok := b.(*types.ContentBlockMemberCachePoint)
	return ok
}

// buildConverseTurns converts messages into Converse turns. Tool calls go in
// the assistant turn as toolUse blocks, preceded by the signed reasoning that
// produced them; tool results go in a user turn as toolResult blocks. Same-role
// runs are coalesced because Converse requires alternating roles, and text that
// lands on a tool-result turn is folded into a tool result because Converse
// rejects a turn that mixes the two. Without nativeTools (no toolConfig on the
// request) tool calls and results are sent as text instead.
func buildConverseTurns(messages []llms.MessageContent, modelID string, reasoning map[string][]converseReasoning, nativeTools bool) ([]types.Message, []types.SystemContentBlock, error) {
	var out []types.Message
	var system []types.SystemContentBlock

	appendBlock := func(role types.ConversationRole, block types.ContentBlock) {
		n := len(out)
		if n == 0 || out[n-1].Role != role {
			out = append(out, types.Message{Role: role, Content: []types.ContentBlock{block}})
			return
		}
		last := out[n-1].Content
		// The last real block decides the turn's kind; cache points are neutral.
		lastReal := -1
		for i := len(last) - 1; i >= 0; i-- {
			if !isCachePointBlock(last[i]) {
				lastReal = i
				break
			}
		}
		if lastReal < 0 || isCachePointBlock(block) || isToolResultBlock(last[lastReal]) == isToolResultBlock(block) {
			out[n-1].Content = append(out[n-1].Content, block)
			return
		}
		if text, ok := block.(*types.ContentBlockMemberText); ok {
			if prior, isTR := last[lastReal].(*types.ContentBlockMemberToolResult); isTR {
				prior.Value.Content = append(prior.Value.Content, &types.ToolResultContentBlockMemberText{Value: text.Value})
				return
			}
		}
		if tr, ok := block.(*types.ContentBlockMemberToolResult); ok {
			var folded []types.ToolResultContentBlock
			var kept []types.ContentBlock
			for _, b := range last {
				if t, isText := b.(*types.ContentBlockMemberText); isText {
					folded = append(folded, &types.ToolResultContentBlockMemberText{Value: t.Value})
					continue
				}
				kept = append(kept, b)
			}
			tr.Value.Content = append(folded, tr.Value.Content...)
			out[n-1].Content = append(kept, tr)
			return
		}
		out = append(out, types.Message{Role: role, Content: []types.ContentBlock{block}})
	}

	for _, m := range messages {
		role := types.ConversationRoleUser
		if m.Role == llms.ChatMessageTypeAI {
			role = types.ConversationRoleAssistant
		}
		reasoningAdded := false
		for _, part := range m.Parts {
			var cc *llms.CacheControl
			if cached, ok := part.(llms.CachedContent); ok {
				part, cc = cached.ContentPart, cached.CacheControl
			}
			cp := converseCachePoint(modelID, cc)

			if m.Role == llms.ChatMessageTypeSystem {
				text, ok := part.(llms.TextContent)
				if !ok || strings.TrimSpace(text.Text) == "" {
					continue
				}
				system = append(system, &types.SystemContentBlockMemberText{Value: text.Text})
				if cp != nil {
					system = append(system, &types.SystemContentBlockMemberCachePoint{Value: *cp})
				}
				continue
			}

			var block types.ContentBlock
			blockRole := role
			switch p := part.(type) {
			case llms.TextContent:
				if strings.TrimSpace(p.Text) == "" {
					continue
				}
				block = &types.ContentBlockMemberText{Value: p.Text}
			case llms.BinaryContent:
				format, ok := converseImageFormat(p.MIMEType)
				if !ok || len(p.Data) == 0 {
					block = &types.ContentBlockMemberText{Value: "[An image attachment could not be loaded.]"}
					break
				}
				block = &types.ContentBlockMemberImage{Value: types.ImageBlock{
					Format: format,
					Source: &types.ImageSourceMemberBytes{Value: p.Data},
				}}
			case llms.ToolCall:
				if p.FunctionCall == nil {
					continue
				}
				blockRole = types.ConversationRoleAssistant
				if !nativeTools {
					// Converse rejects toolUse blocks in a request without
					// toolConfig, so a tool-less call sees the history as text.
					block = &types.ContentBlockMemberText{Value: fmt.Sprintf("[called tool %s with %s]", p.FunctionCall.Name, p.FunctionCall.Arguments)}
					break
				}
				args := map[string]any{}
				if strings.TrimSpace(p.FunctionCall.Arguments) != "" {
					if err := json.Unmarshal([]byte(p.FunctionCall.Arguments), &args); err != nil {
						return nil, nil, fmt.Errorf("bedrock converse: tool call %q has unparseable arguments: %w", p.FunctionCall.Name, err)
					}
				}
				block = &types.ContentBlockMemberToolUse{Value: types.ToolUseBlock{
					Name:      aws.String(p.FunctionCall.Name),
					ToolUseId: aws.String(p.ID),
					Input:     document.NewLazyDocument(args),
				}}
			case llms.ToolCallResponse:
				content := p.Content
				if strings.TrimSpace(content) == "" {
					content = "(no output)"
				}
				blockRole = types.ConversationRoleUser
				if !nativeTools {
					block = &types.ContentBlockMemberText{Value: fmt.Sprintf("[result of tool %s]\n%s", p.Name, content)}
					break
				}
				block = &types.ContentBlockMemberToolResult{Value: types.ToolResultBlock{
					Status:    types.ToolResultStatusSuccess,
					ToolUseId: aws.String(p.ToolCallID),
					Content:   []types.ToolResultContentBlock{&types.ToolResultContentBlockMemberText{Value: content}},
				}}
			default:
				return nil, nil, fmt.Errorf("bedrock converse: unsupported content part %T", part)
			}

			appendBlock(blockRole, block)
			// Claude requires the signed reasoning first in the assistant turn
			// that carries the tool calls it produced.
			if tc, ok := part.(llms.ToolCall); ok && nativeTools && !reasoningAdded {
				if blocks := reasoning[tc.ID]; len(blocks) > 0 {
					reasoningAdded = true
					idx := len(out) - 1
					out[idx].Content = append(reasoningContentBlocks(blocks), out[idx].Content...)
				}
			}
			if cp != nil {
				appendBlock(blockRole, &types.ContentBlockMemberCachePoint{Value: *cp})
			}
		}
	}

	// Converse requires the exchange to begin with a user turn.
	for len(out) > 0 && out[0].Role == types.ConversationRoleAssistant {
		out = out[1:]
	}
	return out, system, nil
}

func converseImageFormat(mime string) (types.ImageFormat, bool) {
	switch strings.ToLower(strings.TrimSpace(mime)) {
	case "image/png":
		return types.ImageFormatPng, true
	case "image/jpeg", "image/jpg":
		return types.ImageFormatJpeg, true
	case "image/gif":
		return types.ImageFormatGif, true
	case "image/webp":
		return types.ImageFormatWebp, true
	}
	return "", false
}

func reasoningContentBlocks(blocks []converseReasoning) []types.ContentBlock {
	out := make([]types.ContentBlock, 0, len(blocks))
	for _, b := range blocks {
		if len(b.Redacted) > 0 {
			out = append(out, &types.ContentBlockMemberReasoningContent{Value: &types.ReasoningContentBlockMemberRedactedContent{Value: b.Redacted}})
			continue
		}
		out = append(out, &types.ContentBlockMemberReasoningContent{Value: &types.ReasoningContentBlockMemberReasoningText{Value: types.ReasoningTextBlock{
			Text:      aws.String(b.Text),
			Signature: aws.String(b.Signature),
		}}})
	}
	return out
}

// reasoningFromOptions decodes the replayed reasoning, keyed by tool-call id.
// Values that are not ours (another provider's signatures) are skipped.
func reasoningFromOptions(options llms.CallOptions) map[string][]converseReasoning {
	raw, _ := options.Metadata[MetadataReasoning].(map[string][]byte)
	if len(raw) == 0 {
		return nil
	}
	out := make(map[string][]converseReasoning, len(raw))
	for id, b := range raw {
		payload, ok := strings.CutPrefix(string(b), reasoningPrefix)
		if !ok {
			continue
		}
		var blocks []converseReasoning
		if err := json.Unmarshal([]byte(payload), &blocks); err == nil && len(blocks) > 0 {
			out[id] = blocks
		}
	}
	return out
}

// encodeReasoning returns the replay blob for signed or redacted reasoning, or
// nil. Unsigned reasoning (Qwen, DeepSeek) is not replayed: those models don't
// require it and some reject reasoning blocks in input.
func encodeReasoning(blocks []converseReasoning) []byte {
	kept := make([]converseReasoning, 0, len(blocks))
	for _, b := range blocks {
		if b.Signature != "" || len(b.Redacted) > 0 {
			kept = append(kept, b)
		}
	}
	if len(kept) == 0 {
		return nil
	}
	data, err := json.Marshal(kept)
	if err != nil {
		return nil
	}
	return append([]byte(reasoningPrefix), data...)
}

func converse(ctx context.Context, client *bedrockruntime.Client, input *bedrockruntime.ConverseInput) (*llms.ContentResponse, error) {
	resp, err := client.Converse(ctx, input)
	if err != nil {
		return nil, err
	}
	if resp == nil {
		return nil, errors.New("empty response from Bedrock")
	}
	msg, ok := resp.Output.(*types.ConverseOutputMemberMessage)
	if !ok {
		return nil, fmt.Errorf("unexpected output type %T", resp.Output)
	}

	acc := &converseAccumulator{}
	for _, c := range msg.Value.Content {
		switch b := c.(type) {
		case *types.ContentBlockMemberText:
			acc.text.WriteString(b.Value)
		case *types.ContentBlockMemberReasoningContent:
			switch r := b.Value.(type) {
			case *types.ReasoningContentBlockMemberReasoningText:
				acc.reasoning = append(acc.reasoning, converseReasoning{Text: aws.ToString(r.Value.Text), Signature: aws.ToString(r.Value.Signature)})
			case *types.ReasoningContentBlockMemberRedactedContent:
				acc.reasoning = append(acc.reasoning, converseReasoning{Redacted: r.Value})
			}
		case *types.ContentBlockMemberToolUse:
			args := "{}"
			if b.Value.Input != nil {
				data, err := b.Value.Input.MarshalSmithyDocument()
				if err != nil {
					return nil, fmt.Errorf("marshal tool arguments for %q: %w", aws.ToString(b.Value.Name), err)
				}
				args = string(data)
			}
			acc.addToolCall(aws.ToString(b.Value.ToolUseId), aws.ToString(b.Value.Name), args)
		}
	}
	return acc.response(string(resp.StopReason), resp.Usage), nil
}

func converseStream(ctx context.Context, client *bedrockruntime.Client, input *bedrockruntime.ConverseInput, options llms.CallOptions) (*llms.ContentResponse, error) {
	out, err := client.ConverseStream(ctx, &bedrockruntime.ConverseStreamInput{
		ModelId:                      input.ModelId,
		Messages:                     input.Messages,
		System:                       input.System,
		InferenceConfig:              input.InferenceConfig,
		ToolConfig:                   input.ToolConfig,
		AdditionalModelRequestFields: input.AdditionalModelRequestFields,
	})
	if err != nil {
		return nil, err
	}
	stream := out.GetStream()
	if stream == nil {
		return nil, errors.New("failed to get stream from response")
	}
	defer func() { _ = stream.Close() }()

	acc := &converseAccumulator{}
	type toolBlock struct {
		id, name string
		input    strings.Builder
	}
	tools := map[int32]*toolBlock{}
	var order []int32
	reasoning := map[int32]*converseReasoning{}
	var reasoningOrder []int32
	var stopReason string
	var usage *types.TokenUsage

	for event := range stream.Events() {
		switch e := event.(type) {
		case *types.ConverseStreamOutputMemberContentBlockStart:
			if start, ok := e.Value.Start.(*types.ContentBlockStartMemberToolUse); ok {
				idx := aws.ToInt32(e.Value.ContentBlockIndex)
				tools[idx] = &toolBlock{id: aws.ToString(start.Value.ToolUseId), name: aws.ToString(start.Value.Name)}
				order = append(order, idx)
			}
		case *types.ConverseStreamOutputMemberContentBlockDelta:
			idx := aws.ToInt32(e.Value.ContentBlockIndex)
			switch d := e.Value.Delta.(type) {
			case *types.ContentBlockDeltaMemberText:
				acc.text.WriteString(d.Value)
				if err := options.StreamingFunc(ctx, []byte(d.Value)); err != nil {
					return nil, err
				}
			case *types.ContentBlockDeltaMemberToolUse:
				if tb := tools[idx]; tb != nil {
					tb.input.WriteString(aws.ToString(d.Value.Input))
				}
			case *types.ContentBlockDeltaMemberReasoningContent:
				r := reasoning[idx]
				if r == nil {
					r = &converseReasoning{}
					reasoning[idx] = r
					reasoningOrder = append(reasoningOrder, idx)
				}
				switch rd := d.Value.(type) {
				case *types.ReasoningContentBlockDeltaMemberText:
					r.Text += rd.Value
				case *types.ReasoningContentBlockDeltaMemberSignature:
					r.Signature += rd.Value
				case *types.ReasoningContentBlockDeltaMemberRedactedContent:
					r.Redacted = append(r.Redacted, rd.Value...)
				}
			}
		case *types.ConverseStreamOutputMemberMessageStop:
			stopReason = string(e.Value.StopReason)
		case *types.ConverseStreamOutputMemberMetadata:
			usage = e.Value.Usage
		}
	}
	if err := stream.Err(); err != nil {
		return nil, err
	}

	for _, idx := range reasoningOrder {
		acc.reasoning = append(acc.reasoning, *reasoning[idx])
	}
	for _, idx := range order {
		tb := tools[idx]
		acc.addToolCall(tb.id, tb.name, tb.input.String())
	}
	return acc.response(stopReason, usage), nil
}

type converseAccumulator struct {
	text      strings.Builder
	reasoning []converseReasoning
	toolCalls []llms.ToolCall
}

func (a *converseAccumulator) addToolCall(id, name, args string) {
	if strings.TrimSpace(args) == "" || args == "null" {
		args = "{}"
	}
	a.toolCalls = append(a.toolCalls, llms.ToolCall{
		ID:           id,
		Type:         "function",
		FunctionCall: &llms.FunctionCall{Name: name, Arguments: args},
	})
}

// response builds the choice. Converse's inputTokens excludes cache reads and
// writes, the Anthropic convention getDetailedTokenInfo expects for these keys.
func (a *converseAccumulator) response(stopReason string, usage *types.TokenUsage) *llms.ContentResponse {
	info := map[string]any{}
	if usage != nil {
		info["input_tokens"] = int(aws.ToInt32(usage.InputTokens))
		info["output_tokens"] = int(aws.ToInt32(usage.OutputTokens))
		if v := int(aws.ToInt32(usage.CacheReadInputTokens)); v > 0 {
			info["CacheReadInputTokens"] = v
		}
		if v := int(aws.ToInt32(usage.CacheWriteInputTokens)); v > 0 {
			info["CacheCreationInputTokens"] = v
		}
		oneHour := 0
		for _, d := range usage.CacheDetails {
			if d.Ttl == types.CacheTTLOneHour {
				oneHour += int(aws.ToInt32(d.InputTokens))
			}
		}
		if oneHour > 0 {
			info["CacheCreation1hInputTokens"] = oneHour
		}
	}

	var thinking strings.Builder
	for _, r := range a.reasoning {
		thinking.WriteString(r.Text)
	}
	if thinking.Len() > 0 {
		info["thinking"] = thinking.String()
	}
	// Positional with ToolCalls: the reasoning belongs to the turn, so it rides
	// on the first call and is replayed ahead of the whole turn.
	if blob := encodeReasoning(a.reasoning); blob != nil && len(a.toolCalls) > 0 {
		signatures := make([][]byte, len(a.toolCalls))
		signatures[0] = blob
		info[GenerationInfoReasoning] = signatures
	}

	choice := &llms.ContentChoice{
		Content:        strings.TrimSpace(a.text.String()),
		StopReason:     stopReason,
		GenerationInfo: info,
		ToolCalls:      a.toolCalls,
	}
	if len(a.toolCalls) > 0 {
		choice.FuncCall = a.toolCalls[0].FunctionCall
	}
	return &llms.ContentResponse{Choices: []*llms.ContentChoice{choice}}
}
