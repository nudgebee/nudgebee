package routing

import (
	"cmp"
	"fmt"
	"strings"
)

// knownMatchProviders are the runtime provider lanes a request can arrive on, so a
// rule's match.provider may be any of them. This is broader than knownProviders
// (the substitution targets) because matching only selects which requests a rule
// applies to — it needs no translation support. Custom and Vertex-OpenAI endpoints
// both route on the "vllm" lane, so that one value matches either.
var knownMatchProviders = map[string]bool{
	"anthropic": true, "openai": true, "gemini": true,
	"vllm": true, "vertex": true, "bedrock": true,
}

// knownProviders are the providers a rule may substitute/fallback TO. This stays the
// cross-provider-translation set (P2 substitution): the proxy can translate a request
// into these targets' schema and the response back. Targeting a vllm/vertex/bedrock
// lane is not wired yet, so those are deliberately absent here even though a rule may
// MATCH them above.
var knownProviders = map[string]bool{"anthropic": true, "openai": true, "gemini": true}

// ProviderAliases maps a "provider/model" prefix, as /v1 accepts it, to its Bifrost provider.
// "google"/"googleai" -> Gemini's public API; most others are OpenAI-compatible api-key
// providers, routable by alias alone (creds flow through the existing api-key plumbing).
var ProviderAliases = map[string]string{
	"anthropic":         "anthropic",
	"openai":            "openai",
	"gemini":            "gemini",
	"google":            "gemini",
	"googleai":          "gemini",
	"huggingface":       "huggingface",
	"hf":                "huggingface",
	"bedrock":           "bedrock",
	"groq":              "groq",
	"mistral":           "mistral",
	"cohere":            "cohere",
	"deepseek":          "deepseek",
	"xai":               "xai",
	"perplexity":        "perplexity",
	"openrouter":        "openrouter",
	"fireworks":         "fireworks",
	"cerebras":          "cerebras",
	"nebius":            "nebius",
	"parasail":          "parasail",
	"ollama":            "ollama",
	"vllm":              "vllm",
	"sgl":               "sgl",
	"azure":             "azure",
	"vertex":            "vertex",
	"vertexai":          "vertex",
	"vertexai_endpoint": "vertex",
}

// Validate checks a rule set. A target (or fallback) provider may differ from the
// addressed/match provider — that is P2 cross-provider substitution, where the proxy
// translates the request into the target's schema and the response back to the
// client's shape. The only provider constraint is that a set provider is a known one.
func Validate(rules []Rule) error {
	seen := map[string]bool{}
	for i := range rules {
		r := rules[i]
		if r.ID == "" {
			return fmt.Errorf("routing rule #%d: id is required", i)
		}
		if seen[r.ID] {
			return fmt.Errorf("routing rule %q: duplicate id", r.ID)
		}
		seen[r.ID] = true

		if r.Match.Provider != "" && !knownMatchProviders[r.Match.Provider] {
			return fmt.Errorf("routing rule %q: unknown match.provider %q", r.ID, r.Match.Provider)
		}
		if r.Target.Affinity != "" && r.Target.Affinity != AffinitySingle && r.Target.Affinity != AffinityPrefixHash {
			return fmt.Errorf("routing rule %q: invalid affinity %q (want %q or %q)", r.ID, r.Target.Affinity, AffinitySingle, AffinityPrefixHash)
		}

		if err := knownProviderOrEmpty(r.ID, "target", r.Target.Provider); err != nil {
			return err
		}
		for _, fb := range r.Target.Fallbacks {
			if err := knownProviderOrEmpty(r.ID, "fallback", fb.Provider); err != nil {
				return err
			}
		}

		// A cross-provider substitution needs an explicit target model: the client's
		// native model name won't exist on the target (e.g. claude-opus-4-8 on gemini),
		// so an empty model would forward a not-found id. Blocks don't route, so skip.
		if !r.Target.Deny && r.Target.Provider != "" && r.Target.Provider != r.Match.Provider && r.Target.Model == "" {
			return fmt.Errorf("routing rule %q: cross-provider target %q requires target.model (the requested model won't exist on the target provider)", r.ID, r.Target.Provider)
		}

		// A deprecation shield rewrites a retired model to a replacement — that
		// replacement model is required. A block (deny) doesn't route, so it's exempt.
		if !r.Target.Deny && r.Target.Deprecated && r.Target.Model == "" {
			return fmt.Errorf("routing rule %q: a deprecation needs target.model (the replacement to rewrite to)", r.ID)
		}
	}
	return nil
}

// ValidateForSave is Validate plus the admin write-path check that a rule does
// something. Loading stays on Validate so stored rules and config files still load.
func ValidateForSave(r Rule) error {
	if err := Validate([]Rule{r}); err != nil {
		return err
	}
	if !hasEffect(r.Target, r.Match.Provider) {
		return fmt.Errorf("routing rule %q does nothing: set a target model, a different target provider, a fallback, or block matching requests", r.ID)
	}
	// A rule forwards its model verbatim, so a /v1 "provider/model" prefix is never stripped and
	// every matched request fails. Free-form lanes (vllm/vertex/bedrock) are exempt.
	endpoints := r.Target.Fallbacks
	if !r.Target.Deny { // a block's model is only a suggestion shown to the client
		endpoints = append([]Endpoint{r.Target.Endpoint}, endpoints...)
	}
	for i, e := range endpoints {
		lane := cmp.Or(e.Provider, r.Match.Provider)
		prefix, m, ok := strings.Cut(strings.TrimSpace(e.Model), "/")
		p, aliased := ProviderAliases[strings.ToLower(prefix)]
		if ok && aliased && (lane == "" || knownProviders[lane]) {
			field := "fallback"
			if i == 0 && !r.Target.Deny {
				field = "target"
			}
			if !knownProviders[p] {
				return fmt.Errorf("%s model %q includes a provider prefix the provider won't recognize, and a rule can only switch to anthropic, openai or gemini: use one of those with its own model name", field, e.Model)
			}
			return fmt.Errorf("%s model %q includes a provider prefix the provider won't recognize: set the provider to %q and the model to %q", field, e.Model, p, m)
		}
	}
	return nil
}

// hasEffect reports whether a matched request would change: blocked, rewritten to
// another model/provider, sent to a named key, or given a fallback. Affinity/weight alone change nothing.
func hasEffect(t Target, matchProvider string) bool {
	if t.Deny || changesEndpoint(t.Endpoint, matchProvider) {
		return true
	}
	for _, fb := range t.Fallbacks {
		if changesEndpoint(fb, "") {
			return true
		}
	}
	return false
}

func changesEndpoint(e Endpoint, matchProvider string) bool {
	return e.Model != "" || e.KeyRef != "" || (e.Provider != "" && e.Provider != matchProvider)
}

// knownProviderOrEmpty enforces that a target/fallback provider is empty (= keep the
// addressed provider) or one of the known providers.
func knownProviderOrEmpty(ruleID, kind, provider string) error {
	if provider == "" {
		return nil // keep the addressed provider
	}
	if !knownProviders[provider] {
		return fmt.Errorf("routing rule %q: unknown %s.provider %q", ruleID, kind, provider)
	}
	return nil
}
