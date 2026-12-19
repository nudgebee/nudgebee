package knowledge

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestExcludeProductDocsFilter(t *testing.T) {
	require.Equal(t,
		map[string]any{"must_not": []any{map[string]any{"field": "source", "value": "nudgebee_docs"}}},
		ExcludeProductDocsFilter())
}
