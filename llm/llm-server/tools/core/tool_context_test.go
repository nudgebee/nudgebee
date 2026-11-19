package core

import (
	"reflect"
	"testing"
)

// TestNBQueryConfig_CurrentClusterHelpers guards that the current-cluster context fields (#30162)
// participate in IsEmpty and MergeFrom — otherwise the context is silently lost when configs are
// merged across agent boundaries, or a config carrying only it is treated as empty.
func TestNBQueryConfig_CurrentClusterHelpers(t *testing.T) {
	// IsEmpty: a config holding only the current-cluster context is NOT empty.
	if (NBQueryConfig{CurrentClusterId: "id-1"}).IsEmpty() {
		t.Fatal("IsEmpty: config with CurrentClusterId should not be empty")
	}
	if (NBQueryConfig{CurrentCluster: "prod-eks"}).IsEmpty() {
		t.Fatal("IsEmpty: config with CurrentCluster should not be empty")
	}
	if !(NBQueryConfig{}).IsEmpty() {
		t.Fatal("IsEmpty: zero config should be empty")
	}

	// MergeFrom: missing fields are filled from src...
	dst := NBQueryConfig{}
	dst.MergeFrom(NBQueryConfig{CurrentCluster: "prod-eks", CurrentClusterId: "id-1"})
	if dst.CurrentCluster != "prod-eks" || dst.CurrentClusterId != "id-1" {
		t.Fatalf("MergeFrom: expected fields copied, got %q / %q", dst.CurrentCluster, dst.CurrentClusterId)
	}

	// ...but existing values in dst are preserved.
	dst2 := NBQueryConfig{CurrentCluster: "keep", CurrentClusterId: "keep-id"}
	dst2.MergeFrom(NBQueryConfig{CurrentCluster: "other", CurrentClusterId: "other-id"})
	if dst2.CurrentCluster != "keep" || dst2.CurrentClusterId != "keep-id" {
		t.Fatalf("MergeFrom: expected existing values preserved, got %q / %q", dst2.CurrentCluster, dst2.CurrentClusterId)
	}
}

// TestNBQueryConfig_LogProviderOverride guards the same contract for the per-request
// log-provider override: MergeFrom is what carries config into a sub-agent executor
// resumed from saved state (executor_planner.go) and into follow-up turns, so a field
// missing from it is silently dropped on those paths.
func TestNBQueryConfig_LogProviderOverride(t *testing.T) {
	if (NBQueryConfig{LogProviderOverride: "k8s"}).IsEmpty() {
		t.Fatal("IsEmpty: config with LogProviderOverride should not be empty")
	}

	dst := NBQueryConfig{}
	dst.MergeFrom(NBQueryConfig{LogProviderOverride: "k8s"})
	if dst.LogProviderOverride != "k8s" {
		t.Fatalf("MergeFrom: expected override copied, got %q", dst.LogProviderOverride)
	}

	// An override set on this request wins over the one carried in from src.
	dst2 := NBQueryConfig{LogProviderOverride: "loki"}
	dst2.MergeFrom(NBQueryConfig{LogProviderOverride: "k8s"})
	if dst2.LogProviderOverride != "loki" {
		t.Fatalf("MergeFrom: expected existing override preserved, got %q", dst2.LogProviderOverride)
	}
}

// The chat depth pick is sticky the same way: a follow-up turn inherits it
// unless it picks again.
func TestNBQueryConfig_InvestigationDepth(t *testing.T) {
	if (NBQueryConfig{InvestigationDepth: "deep"}).IsEmpty() {
		t.Fatal("IsEmpty: config with InvestigationDepth should not be empty")
	}

	dst := NBQueryConfig{}
	dst.MergeFrom(NBQueryConfig{InvestigationDepth: "deep"})
	if dst.InvestigationDepth != "deep" {
		t.Fatalf("MergeFrom: expected depth copied, got %q", dst.InvestigationDepth)
	}

	dst2 := NBQueryConfig{InvestigationDepth: "quick"}
	dst2.MergeFrom(NBQueryConfig{InvestigationDepth: "deep"})
	if dst2.InvestigationDepth != "quick" {
		t.Fatalf("MergeFrom: expected this turn's pick preserved, got %q", dst2.InvestigationDepth)
	}
}

// Blanket (provider+model) and per-tier picks are mutually exclusive at the
// conversation row — switching modes nulls the other side. MergeFrom has to
// respect that, or a mode switch inherits the mode it just replaced.

func TestMergeFrom_TierPicksDoNotInheritStaleBlanket(t *testing.T) {
	// Turn 2 chooses per-tier models. Turn 1's blanket pick must NOT come back:
	// it would win for calls the tier picks were meant to govern.
	incoming := NBQueryConfig{
		LlmTierModels: map[string]TierModelPick{"reasoning": {Provider: "googleai", Model: "gemini-3.1-pro"}},
	}
	incoming.MergeFrom(NBQueryConfig{
		LlmProvider:     "googleai",
		LlmModelName:    "gemini-3-flash",
		LlmConfigSource: "db:int-1",
	})

	if incoming.LlmProvider != "" || incoming.LlmModelName != "" {
		t.Fatalf("stale blanket pick resurrected: provider=%q model=%q", incoming.LlmProvider, incoming.LlmModelName)
	}
	if len(incoming.LlmTierModels) != 1 {
		t.Fatalf("this turn's tier picks should stand, got %d", len(incoming.LlmTierModels))
	}
	if incoming.LlmConfigSource != "db:int-1" {
		t.Fatalf("the pin is orthogonal and must still inherit, got %q", incoming.LlmConfigSource)
	}
}

func TestMergeFrom_BlanketPickDoesNotInheritStaleTiers(t *testing.T) {
	// The mirror case: turn 2 chooses a blanket model, so turn 1's tier picks
	// must not linger.
	incoming := NBQueryConfig{LlmProvider: "googleai", LlmModelName: "gemini-2.5-flash"}
	incoming.MergeFrom(NBQueryConfig{
		LlmTierModels:   map[string]TierModelPick{"summary": {Provider: "googleai", Model: "gemini-3-flash"}},
		LlmConfigSource: "env:global",
	})

	if len(incoming.LlmTierModels) != 0 {
		t.Fatalf("stale tier picks resurrected: %v", incoming.LlmTierModels)
	}
	if incoming.LlmModelName != "gemini-2.5-flash" {
		t.Fatalf("this turn's blanket pick should stand, got %q", incoming.LlmModelName)
	}
	if incoming.LlmConfigSource != "env:global" {
		t.Fatalf("the pin is orthogonal and must still inherit, got %q", incoming.LlmConfigSource)
	}
}

func TestMergeFrom_TurnThatPicksNothingStillInherits(t *testing.T) {
	// The stickiness the feature relies on is unaffected: a turn choosing
	// neither mode inherits whichever was in force.
	blanket := NBQueryConfig{}
	blanket.MergeFrom(NBQueryConfig{LlmProvider: "googleai", LlmModelName: "gemini-3-flash", LlmConfigSource: "db:int-1"})
	if blanket.LlmModelName != "gemini-3-flash" || blanket.LlmConfigSource != "db:int-1" {
		t.Fatalf("blanket stickiness broken: %+v", blanket)
	}

	tiered := NBQueryConfig{}
	tiered.MergeFrom(NBQueryConfig{LlmTierModels: map[string]TierModelPick{"summary": {Provider: "googleai", Model: "x"}}})
	if len(tiered.LlmTierModels) != 1 {
		t.Fatalf("tier stickiness broken: %+v", tiered)
	}
}

// "Clear all" needs a signal distinct from "this turn picked nothing" — the
// latter is exactly the state that inherits the stored config.

func TestMergeFrom_ResetInheritsNothing(t *testing.T) {
	incoming := NBQueryConfig{LlmConfigReset: true}
	incoming.MergeFrom(NBQueryConfig{
		LlmProvider:     "googleai",
		LlmModelName:    "gemini-3-flash",
		LlmConfigSource: "db:int-1",
		LlmTierModels:   map[string]TierModelPick{"summary": {Provider: "googleai", Model: "x"}},
	})

	if incoming.LlmProvider != "" || incoming.LlmModelName != "" {
		t.Fatalf("blanket pick resurrected across a reset: %q / %q", incoming.LlmProvider, incoming.LlmModelName)
	}
	if incoming.LlmConfigSource != "" {
		t.Fatalf("pin resurrected across a reset: %q", incoming.LlmConfigSource)
	}
	if len(incoming.LlmTierModels) != 0 {
		t.Fatalf("tier picks resurrected across a reset: %v", incoming.LlmTierModels)
	}
}

func TestMergeFrom_ResetIsNotSticky(t *testing.T) {
	// The turn after a reset is an ordinary turn. If the flag inherited, every
	// later turn would keep wiping a config the user may have just re-picked.
	next := NBQueryConfig{}
	next.MergeFrom(NBQueryConfig{LlmConfigReset: true, LlmConfigSource: "db:int-1"})

	if next.LlmConfigReset {
		t.Fatal("reset flag inherited by the following turn")
	}
	if next.LlmConfigSource != "db:int-1" {
		t.Fatalf("ordinary inheritance broken after a reset turn: %q", next.LlmConfigSource)
	}
}

func TestIsEmpty_ResetOnlyConfigIsNotEmpty(t *testing.T) {
	// conversation.go replaces an "empty" request config wholesale with the
	// previous message's stored one — a reset that looked empty would come back
	// as the exact config it was meant to clear.
	if (NBQueryConfig{LlmConfigReset: true}).IsEmpty() {
		t.Fatal("a reset-only config must not read as empty")
	}
}

func TestMergeFrom_SkipConversationHistoryInheritsWithinTurn(t *testing.T) {
	// Sub-agent and resume merges of the same turn's stored config must keep
	// the flag, or a resumed event analysis reloads the prior occurrences.
	q := NBQueryConfig{Namespace: "nudgebee"}
	q.MergeFrom(NBQueryConfig{SkipConversationHistory: true})
	if !q.SkipConversationHistory {
		t.Fatal("skip-history flag lost on merge")
	}
}

func TestIsEmpty_SkipHistoryOnlyConfigIsNotEmpty(t *testing.T) {
	// An "empty" config is replaced wholesale by the stored one, which would
	// silently drop the flag.
	if (NBQueryConfig{SkipConversationHistory: true}).IsEmpty() {
		t.Fatal("a skip-history-only config must not read as empty")
	}
}

func TestMergeFrom_ReadOnlyRunInheritsWithinTurn(t *testing.T) {
	// Sub-agent and resume merges of the same turn's stored config keep the
	// flag, or a resumed alert investigation could raise approval prompts.
	q := NBQueryConfig{Namespace: "nudgebee"}
	q.MergeFrom(NBQueryConfig{ReadOnlyRun: true})
	if !q.ReadOnlyRun {
		t.Fatal("read-only flag lost on merge")
	}
	if (NBQueryConfig{ReadOnlyRun: true}).IsEmpty() {
		t.Fatal("a read-only-only config must not read as empty")
	}
}

// #40734: a sub-agent or resume of the alert's follow-up check keeps its strict reads.
func TestMergeFrom_StrictReadOnlyInheritsWithinTurn(t *testing.T) {
	q := NBQueryConfig{Namespace: "nudgebee"}
	q.MergeFrom(NBQueryConfig{ReadOnlyRun: true, StrictReadOnly: true})
	if !q.StrictReadOnly {
		t.Fatal("strict read-only flag lost on merge")
	}
	if (NBQueryConfig{StrictReadOnly: true}).IsEmpty() {
		t.Fatal("a strict-read-only config must not read as empty")
	}
}

// #40734: a sub-agent or resume of the background planning turn keeps its marker.
func TestMergeFrom_RemediationPlanTurnInheritsWithinTurn(t *testing.T) {
	q := NBQueryConfig{Namespace: "nudgebee"}
	q.MergeFrom(NBQueryConfig{ReadOnlyRun: true, StrictReadOnly: true, RemediationPlanTurn: "auto"})
	if q.RemediationPlanTurn != "auto" {
		t.Fatal("planning-turn marker lost on merge")
	}
	if (NBQueryConfig{RemediationPlanTurn: "replan"}).IsEmpty() {
		t.Fatal("a planning-turn config must not read as empty")
	}
}

// A restarted turn keeps its investigation run; a new turn drops it in core.inheritableMessageConfig.
func TestMergeFrom_InvestigationRunIdInheritsWithinTurn(t *testing.T) {
	q := NBQueryConfig{ReadOnlyRun: true}
	q.MergeFrom(NBQueryConfig{InvestigationRunId: "run-1"})
	if q.InvestigationRunId != "run-1" {
		t.Fatal("investigation run lost on merge")
	}
	q = NBQueryConfig{InvestigationRunId: "run-2"}
	q.MergeFrom(NBQueryConfig{InvestigationRunId: "run-1"})
	if q.InvestigationRunId != "run-2" {
		t.Fatal("the request's own run must win")
	}
}

// configFieldsNotMerged are the NBQueryConfig fields MergeFrom leaves behind, each on purpose.
var configFieldsNotMerged = map[string]string{
	"LlmConfigReset":         "one-shot: applies to the request that set it",
	"OriginalUserQuery":      "set by the planner from each request's own query",
	"SystemNote":             "that message only",
	"PreviousConversationId": "that message only, like SystemNote",
	"DelegatedTarget":        "per child-agent call, saved on the agent row",
	"ReadOnlyAgent":          "per child-agent call, saved on the agent row",
	"SelectedAccounts":       "read from the conversation on every turn",
}

// A new NBQueryConfig field has to choose: MergeFrom carries it, or it is listed above with the reason. A field that
// did neither lost the investigation run on every restarted turn, and the alert was investigated twice.
func TestMergeFrom_EveryFieldIsCarriedOrListed(t *testing.T) {
	typ := reflect.TypeFor[NBQueryConfig]()
	for i := range typ.NumField() {
		field := typ.Field(i)
		t.Run(field.Name, func(t *testing.T) {
			var src, got NBQueryConfig
			setNonZero(reflect.ValueOf(&src).Elem().Field(i))
			got.MergeFrom(src)
			merged := !reflect.ValueOf(got).Field(i).IsZero()
			_, listed := configFieldsNotMerged[field.Name]
			if merged == listed {
				t.Fatalf("merged=%v listed=%v: carry %s in MergeFrom, or list it in configFieldsNotMerged with the reason", merged, listed, field.Name)
			}
		})
	}
}

func setNonZero(v reflect.Value) {
	switch v.Kind() {
	case reflect.String:
		v.SetString("x")
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		v.SetInt(1)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		v.SetUint(1)
	case reflect.Float32, reflect.Float64:
		v.SetFloat(1)
	case reflect.Map:
		v.Set(reflect.MakeMap(v.Type()))
		v.SetMapIndex(reflect.ValueOf("x").Convert(v.Type().Key()), reflect.New(v.Type().Elem()).Elem())
	case reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), 1, 1))
		setNonZero(v.Index(0))
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		setNonZero(v.Elem())
	case reflect.Struct:
		for i := range v.NumField() {
			if v.Field(i).CanSet() {
				setNonZero(v.Field(i))
			}
		}
	}
}

func TestNBQueryConfig_DiscoveredTools(t *testing.T) {
	// IsEmpty checks DiscoveredTools
	if (NBQueryConfig{DiscoveredTools: []string{"postgres_query_execute"}}).IsEmpty() {
		t.Fatal("IsEmpty: config with DiscoveredTools should not be empty")
	}

	// MergeFrom accumulates and deduplicates DiscoveredTools
	dst := NBQueryConfig{DiscoveredTools: []string{"tool_a"}}
	src := NBQueryConfig{DiscoveredTools: []string{"tool_b", "tool_a"}}
	dst.MergeFrom(src)

	if len(dst.DiscoveredTools) != 2 {
		t.Fatalf("expected 2 unique tools, got %d: %v", len(dst.DiscoveredTools), dst.DiscoveredTools)
	}
	if dst.DiscoveredTools[0] != "tool_a" || dst.DiscoveredTools[1] != "tool_b" {
		t.Fatalf("unexpected DiscoveredTools contents: %v", dst.DiscoveredTools)
	}
}

func TestNBQueryConfig_KnowledgeHints(t *testing.T) {
	if (NBQueryConfig{KnowledgeHints: []string{"ci"}}).IsEmpty() {
		t.Fatal("IsEmpty: config with KnowledgeHints should not be empty")
	}
	dst := NBQueryConfig{}
	dst.MergeFrom(NBQueryConfig{KnowledgeHints: []string{"ci"}})
	if len(dst.KnowledgeHints) != 1 || dst.KnowledgeHints[0] != "ci" {
		t.Fatalf("MergeFrom: expected hints copied, got %v", dst.KnowledgeHints)
	}
	keep := NBQueryConfig{KnowledgeHints: []string{"keep"}}
	keep.MergeFrom(NBQueryConfig{KnowledgeHints: []string{"other"}})
	if keep.KnowledgeHints[0] != "keep" {
		t.Fatalf("MergeFrom: existing hints must be preserved, got %v", keep.KnowledgeHints)
	}
}

// A sub-agent's tool context has no conversation source. The person's chat is
// still known from the flag the top level recorded with the original question,
// and without it every tool call under a delegated agent read as unattended.
func TestHasLiveUser(t *testing.T) {
	cases := []struct {
		name     string
		ctx      NbToolContext
		expected bool
	}{
		{"user chat", NbToolContext{Source: "UserInvestigation"}, true},
		{"cli chat", NbToolContext{Source: "UserInvestigationCli"}, true},
		{"event investigation", NbToolContext{Source: "Investigation"}, false},
		{"automation", NbToolContext{Source: "Automation"}, false},
		{"sub-agent of a user chat", NbToolContext{OriginalQueryFromUser: true}, true},
		{"sub-agent of an unattended run", NbToolContext{}, false},
		{"a stated source wins over the flag", NbToolContext{Source: "Automation", OriginalQueryFromUser: true}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := c.ctx.HasLiveUser(); got != c.expected {
				t.Errorf("HasLiveUser() = %v, want %v", got, c.expected)
			}
		})
	}
}
