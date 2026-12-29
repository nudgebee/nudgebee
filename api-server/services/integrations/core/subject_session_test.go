package core

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// The subject lookup's session charges it to the investigation budget's cost (event- prefix) without counting it
// as an investigation (event-subject- is cost-only in the llm-server budget).
func TestSubjectSessionID(t *testing.T) {
	assert.Equal(t, "event-subject-a1", subjectSessionID("a1"))
	assert.Equal(t, "", subjectSessionID(""))
}
