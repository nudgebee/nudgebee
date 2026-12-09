package googleai

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/tmc/langchaingo/llms"
	"google.golang.org/genai"
)

// Gemini 3.x rejects a request whose history replays a functionCall part without
// the thoughtSignature it originally returned ("Function call is missing a
// thought_signature in functionCall parts"). These cover the two hops that make
// the signature survive: reading the replay map off CallOptions, and attaching
// it to the converted genai part.

func TestThoughtSignaturesFromOptions(t *testing.T) {
	want := map[string][]byte{"call_1": []byte("sig")}
	got := thoughtSignaturesFromOptions(&llms.CallOptions{
		Metadata: map[string]any{MetadataThoughtSignatures: want},
	})
	assert.Equal(t, want, got)
}

func TestThoughtSignaturesFromOptions_AbsentOrWrongTypeIsNil(t *testing.T) {
	assert.Nil(t, thoughtSignaturesFromOptions(nil))
	assert.Nil(t, thoughtSignaturesFromOptions(&llms.CallOptions{}))
	assert.Nil(t, thoughtSignaturesFromOptions(&llms.CallOptions{Metadata: map[string]any{}}))
	// Must degrade, not panic: Metadata is a shared bag other layers write to
	// (CachedContentName, ThinkingLevel, ThinkingBudget).
	assert.Nil(t, thoughtSignaturesFromOptions(&llms.CallOptions{
		Metadata: map[string]any{MetadataThoughtSignatures: "wrong-type"},
	}))
}

func TestHasAnyThoughtSignature(t *testing.T) {
	assert.False(t, hasAnyThoughtSignature(nil))
	assert.False(t, hasAnyThoughtSignature([][]byte{nil, {}}))
	assert.True(t, hasAnyThoughtSignature([][]byte{nil, []byte("sig")}))
}

func TestConvertParts_AttachesThoughtSignatureToFunctionCall(t *testing.T) {
	parts := []llms.ContentPart{
		llms.ToolCall{
			ID:           "call_1",
			Type:         "function",
			FunctionCall: &llms.FunctionCall{Name: "kubectl_execute", Arguments: `{"command":"get pods"}`},
		},
	}
	converted, err := convertParts(context.Background(), parts,
		map[string][]byte{"call_1": []byte("opaque-sig")})

	assert.NoError(t, err)
	assert.Len(t, converted, 1)
	assert.NotNil(t, converted[0].FunctionCall)
	assert.Equal(t, "kubectl_execute", converted[0].FunctionCall.Name)
	assert.Equal(t, []byte("opaque-sig"), converted[0].ThoughtSignature)
}

// A tool call with no known signature must still convert — non-thinking models
// and non-Gemini providers never produce one.
func TestConvertParts_NoSignatureStillConverts(t *testing.T) {
	parts := []llms.ContentPart{
		llms.ToolCall{
			ID:           "call_1",
			Type:         "function",
			FunctionCall: &llms.FunctionCall{Name: "kubectl_execute", Arguments: `{"command":"get pods"}`},
		},
	}
	for _, signatures := range []map[string][]byte{nil, {"other_id": []byte("sig")}} {
		converted, err := convertParts(context.Background(), parts, signatures)
		assert.NoError(t, err)
		assert.Len(t, converted, 1)
		assert.Nil(t, converted[0].ThoughtSignature)
	}
}

func userText(text string) *genai.Content {
	return &genai.Content{Role: RoleUser, Parts: []*genai.Part{{Text: text}}}
}

func modelCalls(signatures ...[]byte) *genai.Content {
	content := &genai.Content{Role: RoleModel}
	for _, sig := range signatures {
		content.Parts = append(content.Parts, &genai.Part{
			FunctionCall:     &genai.FunctionCall{Name: "get_weather"},
			ThoughtSignature: sig,
		})
	}
	return content
}

func toolResult() *genai.Content {
	return &genai.Content{Role: RoleUser, Parts: []*genai.Part{{
		FunctionResponse: &genai.FunctionResponse{Name: "get_weather"},
	}}}
}

// The failure this guards against: a fallback model inherits a tool loop whose calls another
// model made, so the current turn's calls carry no signature and Gemini
// rejects the request ("missing a thought_signature ... position 2").
func TestFillUnsignedCurrentTurnCalls_UnsignedStepGetsPlaceholderOnFirstCall(t *testing.T) {
	step1 := modelCalls(nil)
	step2 := modelCalls(nil, nil)
	contents := []*genai.Content{userText("q"), step1, toolResult(), step2, toolResult(), toolResult()}

	assert.Equal(t, 2, fillUnsignedCurrentTurnCalls(contents))

	assert.Equal(t, skipThoughtSignatureValidator, step1.Parts[0].ThoughtSignature)
	assert.Equal(t, skipThoughtSignatureValidator, step2.Parts[0].ThoughtSignature)
	assert.Nil(t, step2.Parts[1].ThoughtSignature, "Gemini signs only the first call of a parallel batch")
}

func TestFillUnsignedCurrentTurnCalls_KeepsRealSignatures(t *testing.T) {
	signedFirst := modelCalls([]byte("real"), nil)
	signedSecond := modelCalls(nil, []byte("real"))
	contents := []*genai.Content{userText("q"), signedFirst, toolResult(), toolResult(), signedSecond, toolResult(), toolResult()}

	assert.Equal(t, 0, fillUnsignedCurrentTurnCalls(contents))

	assert.Equal(t, []byte("real"), signedFirst.Parts[0].ThoughtSignature)
	assert.Nil(t, signedFirst.Parts[1].ThoughtSignature)
	assert.Nil(t, signedSecond.Parts[0].ThoughtSignature)
	assert.Equal(t, []byte("real"), signedSecond.Parts[1].ThoughtSignature)
}

// Gemini does not check signatures before the last user text message, so
// earlier turns are sent exactly as the caller built them.
func TestFillUnsignedCurrentTurnCalls_LeavesEarlierTurnsAlone(t *testing.T) {
	earlier := modelCalls(nil)
	current := modelCalls(nil)
	contents := []*genai.Content{userText("q1"), earlier, toolResult(), userText("ledger"), current, toolResult()}

	fillUnsignedCurrentTurnCalls(contents)

	assert.Nil(t, earlier.Parts[0].ThoughtSignature)
	assert.Equal(t, skipThoughtSignatureValidator, current.Parts[0].ThoughtSignature)
}

func TestFillUnsignedCurrentTurnCalls_NoCallsNoChange(t *testing.T) {
	answer := &genai.Content{Role: RoleModel, Parts: []*genai.Part{{Text: "done"}}}
	contents := []*genai.Content{userText("q"), answer}

	fillUnsignedCurrentTurnCalls(contents)
	fillUnsignedCurrentTurnCalls(nil)

	assert.Nil(t, answer.Parts[0].ThoughtSignature)
}
