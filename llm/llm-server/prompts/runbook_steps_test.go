package prompts

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// Taking the marked text out must leave the rest of the prompt exactly as the unmarked text,
// so the flag-off prompt is the prompt that shipped before the feature.
func TestApplyRunbookSteps_OffRemovesOnlyTheMarkedText(t *testing.T) {
	in := "before ⟦rb⟧feature text⟦/rb⟧after\n  ⟦rb⟧block\n\n  ⟦/rb⟧### next"
	assert.Equal(t, "before after\n  ### next", ApplyRunbookSteps(in, false))
	assert.Equal(t, "before feature textafter\n  block\n\n  ### next", ApplyRunbookSteps(in, true))
}
