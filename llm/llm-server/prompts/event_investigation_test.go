package prompts

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// eventInvestigationArgCount is the number of positional %s placeholders in
// event_investigation.txt. generateEventAnalysisPrompt must pass exactly this
// many args, in template order: id, definition, title, description, labels,
// time, window start, window end, source, summary.
const eventInvestigationArgCount = 10

// TestEventInvestigationPrompt_RendersCleanly locks the positional-arg
// contract: GetPrompt uses fmt.Sprintf, so an arg-count mismatch silently
// injects %!s(MISSING) / %!(EXTRA ...) artifacts into every automated
// investigation prompt.
func TestEventInvestigationPrompt_RendersCleanly(t *testing.T) {
	assert.Equal(t, eventInvestigationArgCount, strings.Count(GetPromptForTest(PromptEventInvestigation), "%s"),
		"placeholder count changed — update generateEventAnalysisPrompt's GetPrompt args and this test together")

	args := make([]any, eventInvestigationArgCount)
	for i := range args {
		args[i] = "arg"
	}
	rendered := GetPromptForTest(PromptEventInvestigation, args...)
	assert.NotEmpty(t, rendered)
	assert.NotContains(t, rendered, "%!", "prompt must render without Sprintf artifacts")
	assert.Contains(t, rendered, "Incident Window", "prompt must surface the incident window")
	assert.Contains(t, rendered, "Evidence Discipline", "prompt must carry the evidence-discipline rules")
	assert.Contains(t, rendered, "Do NOT reacquire event details", "prompt must reuse evidence already collected by internal tools")
	assert.Contains(t, rendered, "not mandatory checkboxes", "prompt must make telemetry retrieval gap-driven")
	assert.Contains(t, rendered, "not a completed investigation", "prompt must not confuse evidence reuse with investigation completion")
	assert.Contains(t, rendered, "Do not stop after selecting, listing, or restating events", "prompt must require causal investigation beyond event selection")
	assert.NotContains(t, rendered, "use your available tools to pull the logs, metrics, and traces", "prompt must not mandate redundant modality-wide retrieval")
}

// The runbook section is an allowed header, and every header downstream
// consumers match is still allowed.
func TestEventInvestigation_RunbookStepsHeaderAllowed(t *testing.T) {
	raw, err := os.ReadFile("default/v1/utilities/event_investigation.yaml")
	require.NoError(t, err)
	body := string(raw)
	for _, header := range []string{"### 📝 Event Summary", "### 🔍 Quick Investigation", "### Causality Chain (Root Cause)", "### 📋 Findings", "### 📖 Runbook Steps", "### 💡 Recommended Data Retrieval", "### 🧭 Next Steps", "### Related Alerts Check"} {
		assert.Contains(t, body, "`"+header+"`", "allowed headers list")
	}
}

func eventPromptArgs() []any {
	args := make([]any, eventInvestigationArgCount)
	for i := range args {
		args[i] = "arg"
	}
	return args
}

// With the flag off the event prompt carries nothing of the runbook-steps feature: no section,
// no header-contract entry, no extra guidance, no leftover markers.
func TestEventInvestigationPrompt_FlagOffHasNoRunbookSteps(t *testing.T) {
	off := ApplyRunbookSteps(GetPromptForTest(PromptEventInvestigation, eventPromptArgs()...), false)

	for _, forbidden := range []string{"Runbook Steps", "📖", "Escalation rule", "done or skipped", "another procedure", "waiting for a person", runbookStepsOpen, runbookStepsClose} {
		assert.NotContains(t, off, forbidden)
	}
	// Every header downstream consumers match is still there.
	for _, header := range []string{"### 📝 Event Summary", "### 🔍 Quick Investigation", "### Causality Chain (Root Cause)", "### 📋 Findings", "### 💡 Recommended Data Retrieval", "### 🧭 Next Steps"} {
		assert.Contains(t, off, header)
	}
}

func TestEventInvestigationPrompt_FlagOnHasTheSection(t *testing.T) {
	on := ApplyRunbookSteps(GetPromptForTest(PromptEventInvestigation, eventPromptArgs()...), true)

	assert.Contains(t, on, "### 📖 Runbook Steps\n")
	assert.Contains(t, on, "`### 📖 Runbook Steps`")
	assert.Contains(t, on, "Escalation rule:")
	// #40555: a hand-off to another procedure is followed; an unattended run never takes a person's decision.
	assert.Contains(t, on, "A step that sends you to another procedure is a step: load that procedure with load_skills")
	assert.Contains(t, on, "list that step as waiting for a person")
	assert.False(t, strings.Contains(on, runbookStepsOpen) || strings.Contains(on, runbookStepsClose), "no markers left")
}

// Alert text comes from outside. Markers in it must not be read as the runbook-steps markers:
// the template is resolved before the values go in, so the event fields and the rest of the
// template survive whatever the alert says, with the flag off or on.
func TestEventInvestigationPrompt_MarkersInAlertTextAreInert(t *testing.T) {
	args := eventPromptArgs()
	args[0] = "EVENT-ID"
	args[2] = "TITLE-X"
	args[3] = "desc ⟦rb⟧ opens a block but never closes it, then ⟦/rb⟧ closes one"
	args[9] = "SUMMARY-X"

	for _, enabled := range []bool{false, true} {
		out := GetPromptWithRunbookSteps(t.Context(), PromptEventInvestigation, "acct", enabled, args...)

		for _, kept := range []string{"EVENT-ID", "TITLE-X", "SUMMARY-X", "opens a block but never closes it", "### 🧭 Next Steps", "Section-header contract (STRICT)"} {
			assert.Contains(t, out, kept, "enabled=%v", enabled)
		}
		assert.Equal(t, enabled, strings.Contains(out, "### 📖 Runbook Steps"), "enabled=%v", enabled)
	}

	// With the flag off, the rest of the prompt is the same whatever the alert says: putting the
	// plain values back gives exactly the prompt built from plain values.
	plain := eventPromptArgs()
	offHostile := GetPromptWithRunbookSteps(t.Context(), PromptEventInvestigation, "acct", false, args...)
	offPlain := GetPromptWithRunbookSteps(t.Context(), PromptEventInvestigation, "acct", false, plain...)
	restored := offHostile
	for i := range args {
		restored = strings.Replace(restored, args[i].(string), plain[i].(string), 1)
	}
	assert.Equal(t, offPlain, restored)
}

// #42314: an alert for a pod on a cluster the account is not connected to was
// confirmed with a same-named workload in another namespace of the connected
// cluster. Rule 11 applies only when kubectl finds nothing, so the name match
// switched it off, and rule 4 let the name match stand as "same workload".
func TestEventInvestigationPrompt_SameNameIsNotTheAlertsWorkload(t *testing.T) {
	rendered := GetPromptForTest(PromptEventInvestigation, eventPromptArgs()...)

	for phrase, why := range map[string]string{
		"A workload with the same name in another namespace is not the alert's workload by default":                     "rule 12 must exist",
		"rule 11 applies, and the same-named workload's pods, logs, metrics and alerts are not evidence for this alert": "on an unconnected cluster the same-named workload must not be evidence",
		"the alert's namespace label may be wrong":                                                                      "a wrong namespace label on a connected cluster must not be read as another cluster",
		"a candidate with the same name in another namespace is a different workload":                                   "rule 4 must not confirm a related alert on a name match",
	} {
		assert.Contains(t, rendered, phrase, why)
	}
}

// #46936: readers found the report too long to scan — paragraphs, the root
// cause restated in several sections, durations in milliseconds. The short
// answer must open Quick Investigation, not precede the Event Summary:
// splitFinalAnswer drops anything written before that heading as the model's
// own notes.
func TestEventInvestigationPrompt_ConciseWriting(t *testing.T) {
	rendered := GetPromptForTest(PromptEventInvestigation, eventPromptArgs()...)

	for phrase, why := range map[string]string{
		"Use bullets with one fact each":                           "sections must be bullets, not paragraphs",
		"Say each fact once":                                       "the root cause and numbers must not repeat across sections",
		"Write ranges as `3.1s–129s`":                              "durations must be in seconds",
		"Do not append \"(as of ...)\" notes":                      "values must not carry as-of notes",
		"on its first mention only":                                "backticks only on first mention",
		"Start with one or two plain sentences, before any bullet": "Quick Investigation must open with the short answer",
		"put no numbers, identifiers or citations in it":           "the short answer must not repeat the numbers the bullets carry",
		"never add a step to reach five":                           "the why chain must not be padded",
		"provide one to three actionable next steps":               "next steps must be capped",
		`Start directly with "### 📝 Event Summary"`:                "the answer must still open with the Event Summary heading",
	} {
		assert.Contains(t, rendered, phrase, why)
	}
	assert.NotContains(t, rendered, "concise 2-3 sentence paragraph", "the telemetry paragraph is replaced by two one-line bullets")
	assert.Contains(t, rendered, "### 🔍 Quick Investigation\n[Start with one or two plain sentences",
		"the short answer must be the first thing under the Quick Investigation heading")
}
