package prompts

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// The web and Slack formatters only mention runbook steps when the feature is on.
func TestResponseFormatters_RunbookStepsFollowTheFlag(t *testing.T) {
	for _, name := range []string{PromptResponseFormatter, PromptResponseFormatterSlack} {
		raw := GetPromptForTest(name)
		off := ApplyRunbookSteps(raw, false)
		on := ApplyRunbookSteps(raw, true)

		assert.NotContains(t, strings.ToLower(off), "runbook", name+" flag off")
		assert.Contains(t, strings.ToLower(on), "runbook", name+" flag on")
		assert.NotContains(t, off, "⟦rb⟧")
		assert.NotContains(t, on, "⟦rb⟧")
	}
}
