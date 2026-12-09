package agents

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// The RCA Format settings editor in the frontend relies on this constant being
// a usable Markdown skeleton — it is served verbatim as the "Nudgebee default"
// starting template. Lock its shape so a future edit can't quietly break it.
func TestDefaultRCAFormat_Shape(t *testing.T) {
	assert.NotEmpty(t, DefaultRCAFormat)
	assert.True(t, strings.HasPrefix(DefaultRCAFormat, "# "), "should start with a top-level Markdown heading")
	assert.NotContains(t, DefaultRCAFormat, "TODO")
	assert.Contains(t, DefaultRCAFormat, "5-Whys")
}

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
