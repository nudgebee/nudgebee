package common

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A field tagged json:"-" is never filled from the input, as with encoding/json.
func TestDecodeMapToStructNeverFillsDashFields(t *testing.T) {
	type inner struct {
		Name   string `json:"name"`
		Secret string `json:"-"`
	}
	type request struct {
		Name   string            `json:"name"`
		Passed bool              `json:"-"`
		Inner  *inner            `json:"inner"`
		List   []inner           `json:"list"`
		Labels map[string]string `json:"labels"`
	}
	in := map[string]any{
		"name":   "a",
		"-":      true,
		"inner":  map[string]any{"name": "i", "-": "s"},
		"list":   []any{map[string]any{"name": "l", "-": "s"}},
		"labels": map[string]any{"-": "keep"},
	}
	var got request
	require.NoError(t, DecodeMapToStruct(in, &got))
	assert.Equal(t, "a", got.Name)
	assert.False(t, got.Passed)
	require.NotNil(t, got.Inner)
	assert.Empty(t, got.Inner.Secret)
	require.Len(t, got.List, 1)
	assert.Empty(t, got.List[0].Secret)
	assert.Equal(t, map[string]string{"-": "keep"}, got.Labels)
	assert.Contains(t, in, "-", "the caller's map is not changed")
}
