package prompts

import (
	"regexp"
	"strings"
)

// Prompt text that belongs to the runbook-steps feature sits between these markers in the
// prompt files. ApplyRunbookSteps keeps the text and drops the markers when the feature is on,
// and removes the marked text altogether when it is off, so with the flag off the prompt is the
// one that shipped before the feature.
const (
	runbookStepsOpen  = "⟦rb⟧"
	runbookStepsClose = "⟦/rb⟧"
)

var runbookStepsBlockRe = regexp.MustCompile(`(?s)` + regexp.QuoteMeta(runbookStepsOpen) + `.*?` + regexp.QuoteMeta(runbookStepsClose))

// ApplyRunbookSteps resolves the runbook-steps markers in a rendered prompt.
func ApplyRunbookSteps(prompt string, enabled bool) string {
	if enabled {
		return strings.NewReplacer(runbookStepsOpen, "", runbookStepsClose, "").Replace(prompt)
	}
	return runbookStepsBlockRe.ReplaceAllString(prompt, "")
}
