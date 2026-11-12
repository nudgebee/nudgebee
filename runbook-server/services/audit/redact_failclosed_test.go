package audit

import (
	"encoding/json"
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A value that cannot be JSON-encoded cannot be redacted, so it is withheld, never returned as it
// was: the caller logs a value it fails to marshal, secrets and all.
func TestRedactValue_UnencodableValueIsWithheld(t *testing.T) {
	assert.Equal(t, redactedPlaceholder, redactValue(map[string]any{"password": "hunter2", "ratio": math.NaN()}))
}

// A nil map or slice is still stored as null, not as {} or [].
func TestRedactValue_NilContainerStaysNull(t *testing.T) {
	for _, v := range []any{map[string]any(nil), []any(nil), []map[string]any(nil)} {
		data, err := json.Marshal(redactValue(v))
		require.NoError(t, err)
		assert.Equal(t, "null", string(data), "%T", v)
	}
}

func TestRedactAudit_UnencodableAttrIsDropped(t *testing.T) {
	got := redactAudit(Audit{EventAttr: map[string]any{"password": "hunter2", "ratio": math.NaN()}})
	assert.Equal(t, map[string]any{}, got.EventAttr)
}
