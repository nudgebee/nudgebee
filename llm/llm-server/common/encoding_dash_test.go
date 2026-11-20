package common

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A field tagged json:"-" is never filled from the input, as with encoding/json.
// mapstructure v1.5.0 took "-" as the field's name, and with WeaklyTypedInput one
// value could fill fields of different types at once.
func TestDecodeMapToStructNeverFillsDashFields(t *testing.T) {
	type inner struct {
		Name   string `json:"name"`
		Secret string `json:"-"`
	}
	type request struct {
		Name    string            `json:"name"`
		ID      string            `json:"-"`
		ByHuman bool              `json:"-"`
		Inner   *inner            `json:"inner"`
		List    []inner           `json:"list"`
		Labels  map[string]string `json:"labels"`
	}
	in := map[string]any{
		"name":   "a",
		"-":      "1", // weakly typed: was "1" for ID and true for ByHuman
		"inner":  map[string]any{"name": "i", "-": "s"},
		"list":   []any{map[string]any{"name": "l", "-": "s"}},
		"labels": map[string]any{"-": "keep"},
	}
	var got request
	require.NoError(t, DecodeMapToStruct(in, &got))
	assert.Equal(t, "a", got.Name)
	assert.Empty(t, got.ID)
	assert.False(t, got.ByHuman)
	require.NotNil(t, got.Inner)
	assert.Empty(t, got.Inner.Secret)
	require.Len(t, got.List, 1)
	assert.Empty(t, got.List[0].Secret)
	assert.Equal(t, map[string]string{"-": "keep"}, got.Labels)
	assert.Contains(t, in, "-", "the caller's map is not changed")
}
