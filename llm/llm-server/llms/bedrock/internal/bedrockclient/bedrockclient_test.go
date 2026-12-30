package bedrockclient

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tmc/langchaingo/llms"
)

func TestGetProvider(t *testing.T) {
	cases := map[string]string{
		"anthropic.claude-sonnet-4-6":                 "anthropic",
		"us.anthropic.claude-sonnet-4-6":              "anthropic",
		"us-gov.anthropic.claude-sonnet-4-6":          "anthropic",
		"eu.anthropic.claude-sonnet-4-6":              "anthropic",
		"apac.anthropic.claude-sonnet-4-6":            "anthropic",
		"jp.anthropic.claude-sonnet-4-6":              "anthropic",
		"au.anthropic.claude-sonnet-4-6":              "anthropic",
		"ca.anthropic.claude-sonnet-4-6":              "anthropic",
		"global.anthropic.claude-sonnet-4-6":          "anthropic",
		"ap.anthropic.claude-sonnet-4-6":              "anthropic",
		"sa.anthropic.claude-sonnet-4-6":              "anthropic",
		"af.anthropic.claude-sonnet-4-6":              "anthropic",
		"me.anthropic.claude-sonnet-4-6":              "anthropic",
		"us.anthropic.claude-haiku-4-5-20251001-v1:0": "anthropic",
		"apac.meta.llama3-1-70b-instruct-v1:0":        "meta",
		"arn:aws:bedrock:ap-northeast-1:123456789012:inference-profile/jp.anthropic.claude-sonnet-4-6": "anthropic",
	}
	for modelID, want := range cases {
		assert.Equal(t, want, getProvider(modelID), modelID)
	}
}

// fakeBedrock serves Converse/ConverseStream from canned handlers and records
// each request body, so the real SDK serializers and parsers run end to end.
type fakeBedrock struct {
	bodies  []map[string]any
	respond func(w http.ResponseWriter, r *http.Request, n int)
}

func (f *fakeBedrock) client(t *testing.T) *Client {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		f.bodies = append(f.bodies, body)
		f.respond(w, r, len(f.bodies))
	}))
	t.Cleanup(srv.Close)
	return NewClient(bedrockruntime.New(bedrockruntime.Options{
		Region:           "us-east-1",
		BaseEndpoint:     aws.String(srv.URL),
		Credentials:      credentials.NewStaticCredentialsProvider("AKID", "SECRET", ""),
		RetryMaxAttempts: 1,
	}))
}

func writeEvent(t *testing.T, w io.Writer, eventType, payload string) {
	msg := eventstream.Message{
		Headers: eventstream.Headers{
			{Name: ":message-type", Value: eventstream.StringValue("event")},
			{Name: ":event-type", Value: eventstream.StringValue(eventType)},
			{Name: ":content-type", Value: eventstream.StringValue("application/json")},
		},
		Payload: []byte(payload),
	}
	require.NoError(t, eventstream.NewEncoder().Encode(w, msg))
}

func toolLoopMessages() []llms.MessageContent {
	return []llms.MessageContent{
		{Role: llms.ChatMessageTypeSystem, Parts: []llms.ContentPart{llms.WithCacheControl(llms.TextContent{Text: "You are Nubi."}, &llms.CacheControl{Type: "ephemeral", Duration: time.Hour})}},
		{Role: llms.ChatMessageTypeHuman, Parts: []llms.ContentPart{llms.TextContent{Text: "why is checkout crashing?"}}},
		{Role: llms.ChatMessageTypeAI, Parts: []llms.ContentPart{
			llms.TextContent{Text: "Checking pods."},
			llms.ToolCall{ID: "t1", Type: "function", FunctionCall: &llms.FunctionCall{Name: "kubectl", Arguments: `{"cmd":"get pods"}`}},
		}},
		{Role: llms.ChatMessageTypeTool, Parts: []llms.ContentPart{llms.WithCacheControl(llms.ToolCallResponse{ToolCallID: "t1", Name: "kubectl", Content: "checkout CrashLoopBackOff"}, &llms.CacheControl{Type: "ephemeral"})}},
	}
}

func TestBuildConverseTurns_NativeToolBlocksReasoningAndCachePoints(t *testing.T) {
	reasoning := map[string][]converseReasoning{"t1": {{Text: "look at pods", Signature: "sig-1"}}}
	msgs, system, err := buildConverseTurns(toolLoopMessages(), "us.anthropic.claude-sonnet-4-5-20250929-v1:0", reasoning, true)
	require.NoError(t, err)

	require.Len(t, system, 2)
	cp, ok := system[1].(*types.SystemContentBlockMemberCachePoint)
	require.True(t, ok, "system prompt is followed by a cache point")
	assert.Equal(t, types.CacheTTLOneHour, cp.Value.Ttl)

	require.Len(t, msgs, 3)
	assert.Equal(t, types.ConversationRoleUser, msgs[0].Role)

	assistant := msgs[1]
	assert.Equal(t, types.ConversationRoleAssistant, assistant.Role, "the tool call is in the assistant turn")
	require.Len(t, assistant.Content, 3)
	r, ok := assistant.Content[0].(*types.ContentBlockMemberReasoningContent)
	require.True(t, ok, "signed reasoning leads the assistant turn")
	rt := r.Value.(*types.ReasoningContentBlockMemberReasoningText)
	assert.Equal(t, "sig-1", aws.ToString(rt.Value.Signature))
	_, ok = assistant.Content[1].(*types.ContentBlockMemberText)
	assert.True(t, ok)
	tu, ok := assistant.Content[2].(*types.ContentBlockMemberToolUse)
	require.True(t, ok)
	assert.Equal(t, "t1", aws.ToString(tu.Value.ToolUseId))

	user := msgs[2]
	assert.Equal(t, types.ConversationRoleUser, user.Role)
	require.Len(t, user.Content, 2)
	_, ok = user.Content[0].(*types.ContentBlockMemberToolResult)
	assert.True(t, ok)
	_, ok = user.Content[1].(*types.ContentBlockMemberCachePoint)
	assert.True(t, ok, "the cache marker on the tool result becomes a cache point")
}

func TestBuildConverseTurns_NoCachePointsForModelsWithoutCaching(t *testing.T) {
	for _, model := range []string{"qwen.qwen3-32b-v1:0", "deepseek.v3.2", "us.anthropic.claude-3-5-sonnet-20240620-v1:0"} {
		msgs, system, err := buildConverseTurns(toolLoopMessages(), model, nil, true)
		require.NoError(t, err)
		assert.Len(t, system, 1, model)
		for _, m := range msgs {
			for _, b := range m.Content {
				assert.False(t, isCachePointBlock(b), model)
			}
		}
	}
	// Claude 3.7 caches, but only for 5 minutes.
	_, system, err := buildConverseTurns(toolLoopMessages(), "us.anthropic.claude-3-7-sonnet-20250219-v1:0", nil, true)
	require.NoError(t, err)
	require.Len(t, system, 2)
	assert.Empty(t, system[1].(*types.SystemContentBlockMemberCachePoint).Value.Ttl)
}

func TestBuildConverseTurns_ToolHistoryAsTextWithoutTools(t *testing.T) {
	reasoning := map[string][]converseReasoning{"t1": {{Text: "x", Signature: "s"}}}
	msgs, _, err := buildConverseTurns(toolLoopMessages(), "us.anthropic.claude-sonnet-4-5-20250929-v1:0", reasoning, false)
	require.NoError(t, err)
	require.Len(t, msgs, 3)
	for _, m := range msgs {
		for _, b := range m.Content {
			switch b.(type) {
			case *types.ContentBlockMemberToolUse, *types.ContentBlockMemberToolResult, *types.ContentBlockMemberReasoningContent:
				t.Fatalf("tool-less request carries %T", b)
			}
		}
	}
	assert.Contains(t, msgs[1].Content[1].(*types.ContentBlockMemberText).Value, "kubectl")
	assert.Contains(t, msgs[2].Content[0].(*types.ContentBlockMemberText).Value, "CrashLoopBackOff")
}

func TestCreateConverseCompletion_DropsSystemThenStreamingOnSuccessiveRejections(t *testing.T) {
	fake := &fakeBedrock{respond: func(w http.ResponseWriter, r *http.Request, n int) {
		reject := func(msg string) {
			w.Header().Set("X-Amzn-ErrorType", "ValidationException")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"message":"`+msg+`"}`)
		}
		switch n {
		case 1:
			reject("This model doesn't support system messages.")
		case 2:
			reject("This model doesn't support tool use in streaming mode.")
		default:
			assert.True(t, strings.HasSuffix(r.URL.Path, "/converse"), r.URL.Path)
			_, _ = io.WriteString(w, `{"output":{"message":{"role":"assistant","content":[{"text":"ok"}]}},"stopReason":"end_turn","usage":{"inputTokens":1,"outputTokens":1,"totalTokens":2}}`)
		}
	}}
	resp, err := fake.client(t).CreateConverseCompletion(context.Background(), "mistral.mistral-7b-instruct-v0:2", toolLoopMessages(), llms.CallOptions{
		Tools:         []llms.Tool{{Type: "function", Function: &llms.FunctionDefinition{Name: "kubectl"}}},
		StreamingFunc: func(context.Context, []byte) error { return nil },
	})
	require.NoError(t, err)
	assert.Equal(t, "ok", resp.Choices[0].Content)
	assert.Len(t, fake.bodies, 3)
}

func TestReasoningReplay_RoundTripAndForeignValuesIgnored(t *testing.T) {
	blob := encodeReasoning([]converseReasoning{{Text: "unsigned"}, {Text: "signed", Signature: "s"}})
	require.NotNil(t, blob)
	assert.Nil(t, encodeReasoning([]converseReasoning{{Text: "qwen thinking, no signature"}}))

	opts := llms.CallOptions{Metadata: map[string]any{MetadataReasoning: map[string][]byte{
		"t1": blob,
		"t2": []byte("gemini-thought-signature-bytes"),
	}}}
	got := reasoningFromOptions(opts)
	assert.Equal(t, map[string][]converseReasoning{"t1": {{Text: "signed", Signature: "s"}}}, got)
}

func TestConverseInferenceConfig_ClaudeThinkingAndTopK(t *testing.T) {
	cfg, extra := converseInferenceConfig("qwen.qwen3-32b-v1:0", llms.CallOptions{Temperature: 0.2, TopK: 40})
	assert.Nil(t, extra, "top_k is only sent where its field name is known")
	assert.Nil(t, cfg.MaxTokens)
	assert.InDelta(t, 0.2, aws.ToFloat32(cfg.Temperature), 1e-6)

	cfg, extra = converseInferenceConfig("us.anthropic.claude-sonnet-4-5-20250929-v1:0", llms.CallOptions{Temperature: 0.2, TopK: 40})
	assert.Equal(t, int32(2048), aws.ToInt32(cfg.MaxTokens))
	require.NotNil(t, extra)
	raw, err := extra.MarshalSmithyDocument()
	require.NoError(t, err)
	assert.JSONEq(t, `{"top_k":40}`, string(raw))
}

func TestCreateConverseCompletion_ToolCallUsageAndReasoning(t *testing.T) {
	fake := &fakeBedrock{respond: func(w http.ResponseWriter, r *http.Request, _ int) {
		assert.True(t, strings.HasSuffix(r.URL.Path, "/converse"), r.URL.Path)
		_, _ = io.WriteString(w, `{"output":{"message":{"role":"assistant","content":[
			{"reasoningContent":{"reasoningText":{"text":"need logs","signature":"sig-9"}}},
			{"text":"Fetching logs."},
			{"toolUse":{"toolUseId":"t2","name":"logs","input":{"pod":"checkout"}}}]}},
			"stopReason":"tool_use",
			"usage":{"inputTokens":12,"outputTokens":7,"totalTokens":119,"cacheReadInputTokens":100,"cacheWriteInputTokens":0}}`)
	}}
	resp, err := fake.client(t).CreateConverseCompletion(context.Background(), "us.anthropic.claude-sonnet-4-5-20250929-v1:0", toolLoopMessages(), llms.CallOptions{
		Tools: []llms.Tool{{Type: "function", Function: &llms.FunctionDefinition{Name: "logs", Parameters: map[string]any{"type": "object"}}}},
	})
	require.NoError(t, err)

	body := fake.bodies[0]
	msgs := body["messages"].([]any)
	assistant := msgs[1].(map[string]any)
	assert.Equal(t, "assistant", assistant["role"])
	assert.Contains(t, assistant["content"].([]any)[1], "toolUse")
	assert.NotNil(t, body["toolConfig"])

	c := resp.Choices[0]
	assert.Equal(t, "Fetching logs.", c.Content)
	assert.Equal(t, "tool_use", c.StopReason)
	require.Len(t, c.ToolCalls, 1)
	assert.Equal(t, "t2", c.ToolCalls[0].ID)
	assert.JSONEq(t, `{"pod":"checkout"}`, c.ToolCalls[0].FunctionCall.Arguments)
	assert.Equal(t, 12, c.GenerationInfo["input_tokens"])
	assert.Equal(t, 100, c.GenerationInfo["CacheReadInputTokens"])
	assert.Equal(t, "need logs", c.GenerationInfo["thinking"])
	sigs := c.GenerationInfo[GenerationInfoReasoning].([][]byte)
	require.Len(t, sigs, 1)
	replay := reasoningFromOptions(llms.CallOptions{Metadata: map[string]any{MetadataReasoning: map[string][]byte{"t2": sigs[0]}}})
	assert.Equal(t, "sig-9", replay["t2"][0].Signature)
}

func TestCreateConverseCompletion_FoldsSystemPromptWhenModelRejectsIt(t *testing.T) {
	fake := &fakeBedrock{respond: func(w http.ResponseWriter, _ *http.Request, n int) {
		if n == 1 {
			w.Header().Set("X-Amzn-ErrorType", "ValidationException")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"message":"This model doesn't support system messages."}`)
			return
		}
		_, _ = io.WriteString(w, `{"output":{"message":{"role":"assistant","content":[{"text":"ok"}]}},"stopReason":"end_turn","usage":{"inputTokens":1,"outputTokens":1,"totalTokens":2}}`)
	}}
	msgs := []llms.MessageContent{
		llms.TextParts(llms.ChatMessageTypeSystem, "Be brief."),
		llms.TextParts(llms.ChatMessageTypeHuman, "hi"),
	}
	resp, err := fake.client(t).CreateConverseCompletion(context.Background(), "mistral.mistral-7b-instruct-v0:2", msgs, llms.CallOptions{})
	require.NoError(t, err)
	assert.Equal(t, "ok", resp.Choices[0].Content)
	require.Len(t, fake.bodies, 2)
	assert.Nil(t, fake.bodies[1]["system"])
	first := fake.bodies[1]["messages"].([]any)[0].(map[string]any)["content"].([]any)[0].(map[string]any)
	assert.Equal(t, "Be brief.", first["text"])
}

func TestCreateConverseCompletion_StreamsTextToolDeltasAndSignedReasoning(t *testing.T) {
	fake := &fakeBedrock{respond: func(w http.ResponseWriter, r *http.Request, _ int) {
		assert.True(t, strings.HasSuffix(r.URL.Path, "/converse-stream"), r.URL.Path)
		w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
		writeEvent(t, w, "messageStart", `{"role":"assistant"}`)
		writeEvent(t, w, "contentBlockDelta", `{"contentBlockIndex":0,"delta":{"reasoningContent":{"text":"check "}}}`)
		writeEvent(t, w, "contentBlockDelta", `{"contentBlockIndex":0,"delta":{"reasoningContent":{"text":"pods"}}}`)
		writeEvent(t, w, "contentBlockDelta", `{"contentBlockIndex":0,"delta":{"reasoningContent":{"signature":"sig-s"}}}`)
		writeEvent(t, w, "contentBlockStop", `{"contentBlockIndex":0}`)
		writeEvent(t, w, "contentBlockDelta", `{"contentBlockIndex":1,"delta":{"text":"Looking."}}`)
		writeEvent(t, w, "contentBlockStart", `{"contentBlockIndex":2,"start":{"toolUse":{"toolUseId":"t3","name":"kubectl"}}}`)
		writeEvent(t, w, "contentBlockDelta", `{"contentBlockIndex":2,"delta":{"toolUse":{"input":"{\"cmd\":"}}}`)
		writeEvent(t, w, "contentBlockDelta", `{"contentBlockIndex":2,"delta":{"toolUse":{"input":"\"get pods\"}"}}}`)
		writeEvent(t, w, "contentBlockStop", `{"contentBlockIndex":2}`)
		writeEvent(t, w, "messageStop", `{"stopReason":"tool_use"}`)
		writeEvent(t, w, "metadata", `{"usage":{"inputTokens":5,"outputTokens":9,"totalTokens":914,"cacheReadInputTokens":800,"cacheWriteInputTokens":100,"cacheDetails":[{"ttl":"1h","inputTokens":100}]},"metrics":{"latencyMs":10}}`)
	}}
	var streamed strings.Builder
	resp, err := fake.client(t).CreateConverseCompletion(context.Background(), "us.anthropic.claude-sonnet-4-5-20250929-v1:0", toolLoopMessages(), llms.CallOptions{
		StreamingFunc: func(_ context.Context, chunk []byte) error { streamed.Write(chunk); return nil },
	})
	require.NoError(t, err)
	c := resp.Choices[0]
	assert.Equal(t, "Looking.", streamed.String())
	assert.Equal(t, "Looking.", c.Content)
	require.Len(t, c.ToolCalls, 1)
	assert.Equal(t, "t3", c.ToolCalls[0].ID)
	assert.JSONEq(t, `{"cmd":"get pods"}`, c.ToolCalls[0].FunctionCall.Arguments)
	assert.Equal(t, "check pods", c.GenerationInfo["thinking"])
	assert.Equal(t, 800, c.GenerationInfo["CacheReadInputTokens"])
	assert.Equal(t, 100, c.GenerationInfo["CacheCreationInputTokens"])
	assert.Equal(t, 100, c.GenerationInfo["CacheCreation1hInputTokens"])
	sigs := c.GenerationInfo[GenerationInfoReasoning].([][]byte)
	got := reasoningFromOptions(llms.CallOptions{Metadata: map[string]any{MetadataReasoning: map[string][]byte{"t3": sigs[0]}}})
	assert.Equal(t, []converseReasoning{{Text: "check pods", Signature: "sig-s"}}, got["t3"])
}

func TestCreateConverseCompletion_FallsBackToNonStreamingForToolUse(t *testing.T) {
	fake := &fakeBedrock{respond: func(w http.ResponseWriter, r *http.Request, _ int) {
		if strings.HasSuffix(r.URL.Path, "/converse-stream") {
			w.Header().Set("X-Amzn-ErrorType", "ValidationException")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"message":"This model doesn't support tool use in streaming mode."}`)
			return
		}
		_, _ = io.WriteString(w, `{"output":{"message":{"role":"assistant","content":[{"toolUse":{"toolUseId":"t4","name":"kubectl","input":{}}}]}},"stopReason":"tool_use","usage":{"inputTokens":1,"outputTokens":1,"totalTokens":2}}`)
	}}
	resp, err := fake.client(t).CreateConverseCompletion(context.Background(), "deepseek.v3.2", toolLoopMessages(), llms.CallOptions{
		Tools:         []llms.Tool{{Type: "function", Function: &llms.FunctionDefinition{Name: "kubectl"}}},
		StreamingFunc: func(context.Context, []byte) error { return nil },
	})
	require.NoError(t, err)
	require.Len(t, fake.bodies, 2)
	require.Len(t, resp.Choices[0].ToolCalls, 1)
	assert.Equal(t, "{}", resp.Choices[0].ToolCalls[0].FunctionCall.Arguments)
}

func TestUsesConverse_KeepsImportedModelsOnTheirPath(t *testing.T) {
	assert.False(t, UsesConverse("nudgebee.arn:aws:bedrock:us-east-1:123456789012:imported-model/abc"))
	for _, m := range []string{"qwen.qwen3-32b-v1:0", "deepseek.v3.2", "openai.gpt-oss-120b-1:0", "mistral.mistral-large-3-675b-instruct", "us.anthropic.claude-sonnet-4-5-20250929-v1:0", "us.meta.llama3-1-70b-instruct-v1:0"} {
		assert.True(t, UsesConverse(m), m)
	}
}
