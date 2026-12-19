package event

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// Filter queries fetch limit+1 rows; the extra row means the list was cut short,
// which the response must say instead of presenting the capped list as complete.
func TestTrimFilterValues(t *testing.T) {
	items := func(n int) []FilterValueItem {
		out := make([]FilterValueItem, n)
		for i := range out {
			out[i] = FilterValueItem{Value: string(rune('a' + i))}
		}
		return out
	}
	got, more := trimFilterValues(items(4), 3)
	assert.Len(t, got, 3)
	assert.True(t, more)

	got, more = trimFilterValues(items(3), 3)
	assert.Len(t, got, 3)
	assert.False(t, more)

	got, more = trimFilterValues(nil, 3)
	assert.Empty(t, got)
	assert.False(t, more)
}
