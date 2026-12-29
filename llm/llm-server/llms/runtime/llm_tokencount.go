package runtime

import (
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"sync"

	"github.com/pkoukk/tiktoken-go"                        // OpenAI/GPT + fallback
	tiktoken_loader "github.com/pkoukk/tiktoken-go-loader" // embedded BPE vocab (offline)
	anthropic "github.com/qhenkart/anthropic-tokenizer-go" // Claude
)

var anthropicTokenizer *anthropic.Tokenizer
var modelEncodingMap = map[string]*tiktoken.Tiktoken{}
var modelEncodingMutex = &sync.RWMutex{}

func init() {
	// Use the offline BPE loader so tiktoken resolves encodings (e.g.
	// cl100k_base) from vocab embedded in the binary instead of downloading it
	// from a remote blob store on first use. This removes a runtime network
	// dependency on cold start and makes token counting deterministic in tests
	// and air-gapped environments.
	tiktoken.SetBpeLoader(tiktoken_loader.NewOfflineLoader())
}

// InitTokenizers initializes expensive tokenizers once at startup
func InitTokenizers() error {
	var err error
	anthropicTokenizer, err = anthropic.New()
	if err != nil {
		return fmt.Errorf("failed to initialize anthropic tokenizer: %w", err)
	}
	return nil
}

func CountTokens(provider, model, text string) (int, error) {
	switch provider {
	case "openai", "azure":
		return countOpenAITokens(model, text)
	case "anthropic":
		return countAnthropicTokens(text)
	default:
		return countFallbackTokens(text)
	}
}

func countOpenAITokens(model, text string) (int, error) {
	modelEncodingMutex.RLock()
	enc, ok := modelEncodingMap[model]
	modelEncodingMutex.RUnlock()
	if ok {
		return len(enc.Encode(text, nil, nil)), nil
	}

	// Not in map, so create it. This is slow, so do it outside the lock.
	newEnc, err := tiktoken.EncodingForModel(model)
	if err != nil {
		// If we can't get a specific encoder, fall back.
		// The fallback also uses the map, so no lock should be held.
		return countFallbackTokens(text)
	}

	// Got a new encoder, now get a write lock to add it to the map.
	modelEncodingMutex.Lock()
	defer modelEncodingMutex.Unlock()

	// Double-check in case another goroutine created it while we were creating ours.
	// The one in the map should be preferred to avoid replacing it unnecessarily.
	if enc, ok := modelEncodingMap[model]; ok {
		return len(enc.Encode(text, nil, nil)), nil
	}

	// It's still not there, so add the one we created.
	modelEncodingMap[model] = newEnc
	return len(newEnc.Encode(text, nil, nil)), nil
}

func countAnthropicTokens(text string) (int, error) {
	if anthropicTokenizer == nil {
		return 0, fmt.Errorf("anthropic tokenizer not initialized, call InitTokenizers first")
	}
	// Tokens() already returns int
	return anthropicTokenizer.Tokens(text), nil
}

func countFallbackTokens(text string) (int, error) {
	// o200k_base (GPT-4o / o-series vocab) is a closer approximation than the
	// older cl100k_base for modern non-OpenAI models (Gemini, Qwen, Llama-3+),
	// which keeps the token-budget gates that drive summarization recovery from
	// undercounting. The vocab ships offline in tiktoken-go-loader's assets.
	defaultEncodingName := "o200k_base"

	modelEncodingMutex.RLock()
	enc, ok := modelEncodingMap[defaultEncodingName]
	modelEncodingMutex.RUnlock()
	if ok {
		return len(enc.Encode(text, nil, nil)), nil
	}

	// Not in map, create it.
	newEnc, err := tiktoken.GetEncoding(defaultEncodingName)
	if err != nil {
		return 0, err // Can't do much if the default fails.
	}

	// Got the encoder, now lock and add it.
	modelEncodingMutex.Lock()
	defer modelEncodingMutex.Unlock()

	// Double-check
	if enc, ok := modelEncodingMap[defaultEncodingName]; ok {
		return len(enc.Encode(text, nil, nil)), nil
	}

	modelEncodingMap[defaultEncodingName] = newEnc
	return len(newEnc.Encode(text, nil, nil)), nil
}

// GetLlmMaxTokenLength returns a safe max token length for common/famous models.
// Add new models in the obvious places or extend the substring checks.
// claudeLargeContextRE matches the Claude generations that document a
// 1,000,000 window; everything older is 200,000. Mirrors the CASE in V885 so
// the catalog and this fallback cannot disagree — a split that had gpt-4o at
// 32,000 here and 128,000 there.
var claudeLargeContextRE = regexp.MustCompile(`claude-(fable|mythos|opus|sonnet)-5\b|claude-(opus|sonnet)-4[.-]([6-9]|[1-9][0-9]{1,2})([^0-9]|$)`)

// gpt5LargeContextRE matches GPT-5.4 and newer, which document a 1,050,000
// window; plain GPT-5 documents 400,000. Keyed on the generation rather than a
// fixed list of ids so a future point release cannot fall through to the
// smaller window — the exact hole this table exists to close. The trailing
// ([^0-9]|$) stops a dated id like claude-opus-4-20250514 matching on "20".
var gpt5LargeContextRE = regexp.MustCompile(`gpt-5[.-]([4-9]|[1-9][0-9]{1,2})([^0-9]|$)`)

func GetLlmMaxTokenLength(model string) int {
	n := normalizeModel(model)

	// small / exact-known legacy OpenAI models
	switch n {
	case "gpt-3.5-turbo-0301", "gpt-3.5-turbo-0613":
		return 4_096
	case "gpt-3.5-turbo-16k-0613", "gpt-3.5-turbo-1106":
		return 16_384
	case "gpt-4-0314", "gpt-4-0613":
		return 8_192
	case "gpt-4-32k-0314", "gpt-4-32k-0613":
		return 32_768
	}

	// substring / family-based fallbacks (covers platform variants)
	switch {
	// OpenAI newer families
	case gpt5LargeContextRE.MatchString(n):
		// GPT-5.4 and newer point releases → 1,050,000 window, 922,000 max input
		return 1_050_000
	case strings.Contains(n, "gpt-5"):
		// GPT-5 / GPT-5-mini / GPT-5-nano → 400,000 total window, 272,000 max input
		return 400_000
	case strings.Contains(n, "gpt-4o"):
		// GPT-4o / GPT-4o-mini → 128,000
		return 128_000
	case strings.Contains(n, "gpt-4.1"):
		// GPT-4.1 / GPT-4.1-mini / GPT-4.1-nano → up to ~1,000,000 tokens
		return 1_000_000
	case strings.Contains(n, "o3") || strings.Contains(n, "o4-mini"):
		// OpenAI reasoning models (o3 / o4-mini) → ~200,000 tokens
		return 200_000

	// Anthropic Claude family (Opus / Sonnet long-context)
	case claudeLargeContextRE.MatchString(n):
		// Claude 4.6 generation onward → 1,000,000
		return 1_000_000
	case strings.Contains(n, "claude"):
		// Every earlier Claude generation → 200,000
		return 200_000

	// Amazon Titan (Bedrock)
	case strings.Contains(n, "titan-text-premier") || strings.Contains(n, "amazon-titan-text-premier"):
		return 32_768
	case strings.Contains(n, "titan-text-express"):
		return 8_192

	// Meta LLaMA 4 family
	case strings.Contains(n, "llama-4-scout") || strings.Contains(n, "scout"):
		// Llama 4 Scout → very large context (up to ~10,000,000 tokens per Meta announcements)
		return 10_000_000
	case strings.Contains(n, "llama-4-maverick") || strings.Contains(n, "maverick"):
		// Llama 4 Maverick → up to ~1,000,000 tokens (common published value)
		return 1_000_000

	// LLaMA 3 family (legacy values)
	case strings.Contains(n, "llama3-1-70b") || strings.Contains(n, "llama3-1-70b-instruct"):
		return 131_072
	case strings.Contains(n, "llama3-70b") || strings.Contains(n, "llama3-8b"):
		return 8_192

	// Google Gemini / Gemma
	case strings.Contains(n, "gemini-4"):
		return 1_048_576 // every Gemini 4 model: 1M window shared by input, thinking and output

	case strings.Contains(n, "gemini-3-pro"):
		return 2_000_000 // Gemini 3 Pro → 2M tokens

	case strings.Contains(n, "gemini-3-flash"):
		return 1_000_000 // Gemini 3 Flash → 1M tokens

	case strings.Contains(n, "gemini-3"):
		// Generic gemini-3 fallback
		return 1_000_000

	case strings.Contains(n, "gemini-1.5-pro"):
		return 2_000_000 // Gemini 1.5 Pro → 2M tokens

	case strings.Contains(n, "gemini-1.5-flash"):
		return 1_000_000 // Gemini 1.5 Flash → 1M tokens

	case strings.Contains(n, "gemini-2.0-pro"):
		return 2_000_000 // Gemini 2.0 Pro → 2M tokens

	case strings.Contains(n, "gemini-2.0-flash"):
		return 1_048_576 // Gemini 2.0 Flash → 1,048,576 tokens (2^20)

	case strings.Contains(n, "gemini-2.5-pro") || strings.Contains(n, "gemini-2-5-pro"):
		return 1_000_000 // Gemini 2.5 Pro → 1M tokens (will be 2M soon)

	case strings.Contains(n, "gemini-2.5-flash") || strings.Contains(n, "gemini-2-5-flash"):
		return 1_000_000 // Gemini 2.5 Flash → 1M tokens

	// Gemma open models
	case strings.Contains(n, "gemma-3"):
		// Gemma 3 family supports ~128K token contexts for 4B/12B/27B variants
		return 131_072
	case strings.Contains(n, "gemma"):
		// older gemma family (small) → fall back to 8K
		return 8_192

	// Qwen open models (self-hosted, e.g. Qwen3 on vLLM)
	case strings.Contains(n, "qwen"):
		// Qwen3 family supports up to a 256K token context
		return 262_144
	}

	// final safe global default
	warnUnknownContextWindow(model)
	return unknownModelContextWindow
}

// unknownModelContextWindow is the window assumed for a model no rule above
// knows. It is small for most current models, so it cuts prompts early.
const unknownModelContextWindow = 32_000

// unknownWindowWarned holds the models already warned about, so the warning is
// logged once per model rather than on every token count.
var unknownWindowWarned sync.Map

func warnUnknownContextWindow(model string) {
	if _, seen := unknownWindowWarned.LoadOrStore(model, struct{}{}); seen {
		return
	}
	slog.Warn("llm: context window unknown for model, assuming the fallback; prompts may be cut early until a rule or catalog row is added",
		"model", model, "assumed_tokens", unknownModelContextWindow)
}

// GetLlmMaxOutputTokens returns the model's output-token ceiling from the
// pricing catalog, built-in rows only (no account context, so no tenant rows
// and no per-account config key). Call sites that know the account/provider
// should use ResolveMaxOutputTokens instead. Returns 0 when the catalog has
// no entry — the caller applies its conservative floor.
//
// Ceiling values live in llm_model_pricing.max_output_tokens (V878), editable
// from the Model Pricing tab; they were previously a hardcoded table here.
func GetLlmMaxOutputTokens(model string) int {
	return ResolveMaxOutputTokens("", "", model)
}

// GetLlmDefaultThinkingLevel returns the default thinking level for a model.
// Returns "" for non-thinking models or models that use thinkingBudget instead (caller should skip ThinkingConfig).
func GetLlmDefaultThinkingLevel(model string) string {
	n := normalizeModel(model)
	switch {
	case strings.Contains(n, "gemini-2.5") || strings.Contains(n, "gemini-2-5"):
		return ""
	case strings.Contains(n, "gemini-3") && strings.Contains(n, "pro") && !strings.Contains(n, "3.1"):
		return "low"
	case strings.Contains(n, "gemini-3"), strings.Contains(n, "gemini-4"):
		return "medium"
	}
	return ""
}

// ClampThinkingLevelForModel ensures the requested thinking level is supported by the model.
// Returns "none" for models that do not support thinking at all (caller should clear ThinkingConfig).
// Returns "low" for models that support thinking but not "minimal" (e.g. gemini-3.1-pro-preview).
// Returns the requested level unchanged if no clamping is needed.
func ClampThinkingLevelForModel(model, level string) string {
	n := normalizeModel(model)
	// flash-lite models do not support thinking at all — clear any thinking config.
	if strings.Contains(n, "flash-lite") || strings.Contains(n, "flashlite") {
		return "none"
	}
	if level != "minimal" {
		return level
	}
	// gemini-3 Pro variants require at least "low"; flash variants accept "minimal".
	if strings.Contains(n, "gemini-3") && !strings.Contains(n, "flash") {
		return "low"
	}
	if strings.Contains(n, "gemini-2.5-pro") || strings.Contains(n, "gemini-2-5-pro") {
		return "low"
	}
	return level
}

// GetLlmMinCacheTokens returns the minimum number of tokens required to create a
// cached content entry for the given model. Values sourced from Google AI documentation.
// Models not listed here do not support context caching.
func GetLlmMinCacheTokens(model string) int {
	n := normalizeModel(model)

	switch {
	// Gemini 4 has no explicit caching: "Explicit caching ... is not supported ... for
	// Gemini 4 models", and cachedContents.create returns 400. Implicit caching still
	// applies on Google's side, so 0 here only stops us creating cache objects.
	case strings.Contains(n, "gemini-4"):
		return 0
	// Gemini 2.5 Pro requires 4,096 tokens minimum
	case strings.Contains(n, "gemini-2.5-pro") || strings.Contains(n, "gemini-2-5-pro"):
		return 4_096
	// Gemini 2.5 Flash requires 1,024 tokens minimum
	case strings.Contains(n, "gemini-2.5-flash") || strings.Contains(n, "gemini-2-5-flash"):
		return 1_024
	// Gemini 2.0 Flash requires 1,024 tokens minimum
	case strings.Contains(n, "gemini-2.0-flash") || strings.Contains(n, "gemini-2-0-flash"):
		return 1_024
	// Gemini 1.5 Pro/Flash require 32,768 tokens minimum
	case strings.Contains(n, "gemini-1.5"):
		return 32_768
	// Gemini 3 Flash requires 1,024 tokens minimum (same as 2.x Flash family).
	// Matched on "flash" rather than on enumerated names: the previous form
	// listed only gemini-3-flash and gemini-3.0-flash, so every dotted release
	// (gemini-3.5-flash, gemini-3.7-flash, gemini-3.1-flash-lite) fell through
	// to the Pro branch below and was told it needed 4,096 tokens — which
	// silently disabled caching for every Flash model actually in use (#38511).
	// Must stay ahead of the gemini-3 catch-all.
	case strings.Contains(n, "gemini-3") && strings.Contains(n, "flash"):
		return 1_024
	// Gemini 3 Pro / other Gemini 3 variants — use 4,096
	case strings.Contains(n, "gemini-3"):
		return 4_096
	}

	// 0 means caching is not supported / unknown for this model
	return 0
}

// ScratchpadCharsPerToken translates a model context window (tokens) into a char
// budget for compression gating. We deliberately use the DENSE end of the ratio (~3
// bytes/token for code/JSON, vs ~4 for prose): converting window→chars with the small
// ratio yields a smaller, safer char budget, so the scratchpad's worst-case token
// footprint stays under the configured window fraction even for dense content. The
// scratchpad is only part of the prompt, and the reactive token-limit handler is the
// final backstop — so erring toward a tighter budget here avoids window overflow.
const ScratchpadCharsPerToken = 3
