package agents

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// A postmortem is shared outside the team: plain headings in the Google SRE book's order, no emoji or dividers.
func TestDefaultPostmortemFormat_Shape(t *testing.T) {
	assert.True(t, strings.HasPrefix(DefaultPostmortemFormat, "# "))
	assert.NotContains(t, DefaultPostmortemFormat, "TODO")
	last := -1
	for _, heading := range []string{"## Summary", "## Impact", "## Root Causes", "## Trigger", "## Resolution", "## Detection", "## Action Items", "## Lessons Learned", "## Timeline"} {
		at := strings.Index(DefaultPostmortemFormat, heading)
		assert.Greater(t, at, last, heading)
		last = at
	}
	assert.NotContains(t, DefaultPostmortemFormat, "Supporting Information", "the analyzer appends it with real links")
	for _, line := range strings.Split(DefaultPostmortemFormat, "\n") {
		assert.NotEqual(t, "---", strings.TrimSpace(line), "no horizontal-rule dividers")
	}
	for _, r := range DefaultPostmortemFormat {
		assert.False(t, r >= 0x2190, "no emoji or pictographs: %q", r)
	}
}
