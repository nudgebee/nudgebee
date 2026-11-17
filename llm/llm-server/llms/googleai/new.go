// package googleai implements a langchaingo provider for Google AI LLMs.
// See https://ai.google.dev/ for more details.
package googleai

import (
	"context"
	"strings"

	"github.com/tmc/langchaingo/callbacks"
	"github.com/tmc/langchaingo/llms"
	"google.golang.org/genai"
)

// GoogleAI is a type that represents a Google AI API client.
type GoogleAI struct {
	CallbacksHandler callbacks.Handler
	client           *genai.Client
	opts             Options
	model            string // Track current model for reasoning detection
}

var (
	_ llms.Model          = &GoogleAI{}
	_ llms.ReasoningModel = &GoogleAI{}
)

// New creates a new GoogleAI client.
func New(ctx context.Context, opts ...Option) (*GoogleAI, error) {
	clientOptions := DefaultOptions()
	for _, opt := range opts {
		opt(&clientOptions)
	}
	clientOptions.EnsureAuthPresent()

	gi := &GoogleAI{
		opts:  clientOptions,
		model: clientOptions.DefaultModel, // Store the default model
	}

	client, err := genai.NewClient(ctx, geminiClientConfig(clientOptions))
	if err != nil {
		return gi, err
	}

	gi.client = client
	return gi, nil
}

// geminiAPIVersion pins the Gemini API version: from genai v1.78.0 API-key
// clients default to v1, where explicit caching and preview models fail.
const geminiAPIVersion = "v1beta"

func geminiClientConfig(clientOptions Options) *genai.ClientConfig {
	clientConfig := &genai.ClientConfig{
		APIKey:      clientOptions.APIKey,
		Backend:     genai.BackendGeminiAPI,
		HTTPOptions: genai.HTTPOptions{APIVersion: geminiAPIVersion},
	}
	// Retarget the client at the NB AI Gateway when a base URL is configured.
	// Empty leaves the SDK default (Google directly) untouched.
	if clientOptions.BaseURL != "" {
		clientConfig.HTTPOptions.BaseURL = clientOptions.BaseURL
	}
	return clientConfig
}

// Close is a no-op for the new SDK client. The google.golang.org/genai client
// relies on the shared HTTP transport for connection pooling and does not
// expose a Close method — no explicit cleanup is required.
func (g *GoogleAI) Close() error {
	return nil
}

// SupportsReasoning implements the ReasoningModel interface.
// Returns true if the current model supports reasoning/thinking tokens.
func (g *GoogleAI) SupportsReasoning() bool {
	// Check the current model (may have been overridden by WithModel option)
	model := g.model
	if model == "" {
		model = g.opts.DefaultModel
	}

	// Gemini 2.0 models support reasoning/thinking capabilities
	if strings.Contains(model, "gemini-2.0") {
		return true
	}

	// Future Gemini 3+ models expected to support reasoning
	if strings.Contains(model, "gemini-3") || strings.Contains(model, "gemini-4") {
		return true
	}

	// Gemini Experimental models may have reasoning capabilities
	if strings.Contains(model, "gemini-exp") && strings.Contains(model, "thinking") {
		return true
	}

	return false
}
