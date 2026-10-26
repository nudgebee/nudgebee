package routing

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestValidateForSave(t *testing.T) {
	ep := func(provider, model string) Endpoint { return Endpoint{Provider: provider, Model: model} }
	cases := []struct {
		name string
		rule Rule
		noOp bool
	}{
		// Rejected: the target changes nothing, whatever the rule matches.
		{"any to any", Rule{}, true},
		{"any to any, disabled", Rule{Enabled: false}, true},
		{"specific match, keep everything", Rule{Match: Match{Provider: "anthropic", Model: "claude-opus-4-8", UserID: "u1"}}, true},
		{"target provider equals match provider", Rule{Match: Match{Provider: "openai"}, Target: Target{Endpoint: ep("openai", "")}}, true},
		{"affinity only", Rule{Target: Target{Affinity: AffinityPrefixHash}}, true},
		{"weight only", Rule{Target: Target{Endpoint: Endpoint{Weight: 5}}}, true},
		{"empty fallback entry", Rule{Target: Target{Fallbacks: []Endpoint{{}}}}, true},

		// Accepted: every real action shape, including match-everything ones.
		{"match all, route to model", Rule{Target: Target{Endpoint: ep("", "gpt-5")}}, false},
		{"match all, route to provider+model", Rule{Target: Target{Endpoint: ep("gemini", "gemini-3.6-flash")}}, false},
		{"alias rewrite", Rule{Match: Match{Model: "nb-db-alias"}, Target: Target{Endpoint: ep("", "claude-haiku-4-5")}}, false},
		{"cross-provider substitution", Rule{Match: Match{Provider: "anthropic"}, Target: Target{Endpoint: ep("gemini", "gemini-3.6-flash")}}, false},
		{"lane switch with any match", Rule{Target: Target{Endpoint: ep("openai", "gpt-5")}}, false},
		{"block", Rule{Match: Match{Model: "claude-fable-5"}, Target: Target{Deny: true}}, false},
		{"block everything", Rule{Target: Target{Deny: true}}, false},
		{"deprecation shield", Rule{Match: Match{Model: "old"}, Target: Target{Deprecated: true, Endpoint: ep("", "new")}}, false},
		{"fallback only", Rule{Target: Target{Fallbacks: []Endpoint{ep("", "gpt-5-mini")}}}, false},
		{"key_ref only", Rule{Target: Target{Endpoint: Endpoint{KeyRef: "pool-b"}}}, false},
		{"affinity with a fallback", Rule{Target: Target{Affinity: AffinitySingle, Fallbacks: []Endpoint{ep("gemini", "gemini-3.6-flash")}}}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.rule.ID = "r1"
			err := ValidateForSave(tc.rule)
			if tc.noOp {
				assert.ErrorContains(t, err, "does nothing")
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

// Stored rules and config files keep loading through Validate: the no-op check is write-path only.
func TestValidate_StillAcceptsNoOpOnLoad(t *testing.T) {
	assert.NoError(t, Validate([]Rule{{ID: "legacy"}}))
}

// A target model is forwarded verbatim, so the /v1 "provider/model" form must be split into
// provider + model; free-form lanes (vllm/vertex/bedrock) may serve slash ids as-is.
func TestValidateForSave_ProviderPrefixedModel(t *testing.T) {
	ep := func(provider, model string) Endpoint { return Endpoint{Provider: provider, Model: model} }
	msg := func(field, model, provider, bare string) string {
		return fmt.Sprintf("%s model %q includes a provider prefix the provider won't recognize: set the provider to %q and the model to %q", field, model, provider, bare)
	}
	target := msg("target", "gemini/gemini-3.5-flash", "gemini", "gemini-3.5-flash")
	for name, tc := range map[string]struct {
		rule Rule
		want string
	}{
		"match all, prefixed target":     {Rule{Target: Target{Endpoint: ep("", "gemini/gemini-3.5-flash")}}, target},
		"prefix repeats target provider": {Rule{Target: Target{Endpoint: ep("gemini", "gemini/gemini-3.5-flash")}}, target},
		"google alias for gemini": {
			Rule{Target: Target{Endpoint: ep("", "google/gemini-3.5-flash")}},
			msg("target", "google/gemini-3.5-flash", "gemini", "gemini-3.5-flash"),
		},
		"prefix in another case": {
			Rule{Target: Target{Endpoint: ep("", "ANTHROPIC/claude-haiku-4-5")}},
			msg("target", "ANTHROPIC/claude-haiku-4-5", "anthropic", "claude-haiku-4-5"),
		},
		"leading space": {
			Rule{Target: Target{Endpoint: ep("", " gemini/gemini-3.5-flash")}},
			msg("target", " gemini/gemini-3.5-flash", "gemini", "gemini-3.5-flash"),
		},
		"provider a rule can't switch to": {
			Rule{Target: Target{Endpoint: ep("", "groq/llama-3.3-70b")}},
			`target model "groq/llama-3.3-70b" includes a provider prefix the provider won't recognize, and a rule can only switch to anthropic, openai or gemini: use one of those with its own model name`,
		},
		"prefixed fallback": {
			Rule{Match: Match{Provider: "openai"}, Target: Target{Fallbacks: []Endpoint{ep("", "anthropic/claude-haiku-4-5")}}},
			msg("fallback", "anthropic/claude-haiku-4-5", "anthropic", "claude-haiku-4-5"),
		},
	} {
		t.Run(name, func(t *testing.T) {
			tc.rule.ID = "r1"
			assert.EqualError(t, ValidateForSave(tc.rule), tc.want)
		})
	}
	for name, rule := range map[string]Rule{
		"vllm lane serves a slash id":     {Match: Match{Provider: "vllm"}, Target: Target{Endpoint: ep("", "openai/gpt-oss-120b")}},
		"vllm lane serves a google id":    {Match: Match{Provider: "vllm"}, Target: Target{Endpoint: ep("", "google/gemma-3-27b-it-maas")}},
		"non-provider prefix":             {Target: Target{Endpoint: ep("", "meta-llama/Llama-3.1-8B-Instruct")}},
		"block suggesting a /v1 model id": {Target: Target{Deny: true, Endpoint: ep("", "gemini/gemini-3.5-flash")}},
	} {
		t.Run(name, func(t *testing.T) {
			rule.ID = "r1"
			assert.NoError(t, ValidateForSave(rule))
		})
	}
}

// ValidateForSave still enforces the base checks.
func TestValidateForSave_RunsBaseChecks(t *testing.T) {
	err := ValidateForSave(Rule{ID: "r1", Target: Target{Endpoint: Endpoint{Provider: "nope", Model: "x"}}})
	assert.ErrorContains(t, err, "unknown target.provider")
}
