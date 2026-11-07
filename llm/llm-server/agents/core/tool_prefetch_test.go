package core

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	toolcore "nudgebee/llm/tools/core"
)

// A prefetched lookup answers from what it resolved before the transaction:
// a known tool, and a missing one, without looking either up again.
func TestPrefetchAccountTools_AnswersFromPrefetch(t *testing.T) {
	names := toolcore.ListRegisteredSystemToolNames()
	require.NotEmpty(t, names)
	known := names[0]
	want, ok := toolcore.GetNBTool("", known)
	require.True(t, ok)

	lookup := prefetchAccountTools("", []string{known, "no-such-tool-43340", "", known})

	got, ok := lookup(known)
	assert.True(t, ok)
	assert.Equal(t, want.GetType(), got.GetType())
	_, ok = lookup("no-such-tool-43340")
	assert.False(t, ok)
}
