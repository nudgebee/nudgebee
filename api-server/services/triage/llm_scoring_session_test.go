package triage

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// The classification's session charges it to the investigation budget's cost (event- prefix) without counting it
// as an investigation (event-triage- is cost-only in the llm-server budget).
func TestTriageSessionID(t *testing.T) {
	assert.Equal(t, "event-triage-e1", triageSessionID("e1"))
	assert.Equal(t, "", triageSessionID(""))
}
