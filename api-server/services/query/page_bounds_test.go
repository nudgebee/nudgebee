package query

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestValidatePageBounds(t *testing.T) {
	ok := []QueryRequest{
		{},
		{Limit: 5000},
		{Limit: MaxRequestLimit, Offset: MaxRequestOffset},
		{Limit: -1, Offset: -1}, // non-positive values already mean "default" / "none"
	}
	for _, r := range ok {
		assert.NoError(t, ValidatePageBounds(r), "%+v", r)
	}
	assert.Error(t, ValidatePageBounds(QueryRequest{Limit: MaxRequestLimit + 1}))
	assert.Error(t, ValidatePageBounds(QueryRequest{Offset: MaxRequestOffset + 1}))
}

// executeSqlQuery used to reserve `limit` rows before reading any, so one
// request with a huge limit could exhaust memory. Only the up-front reservation
// is capped; the result still grows to whatever the query returns.
func TestInitialRowCapacity(t *testing.T) {
	assert.Equal(t, maxInitialRowCapacity, initialRowCapacity(0))
	assert.Equal(t, maxInitialRowCapacity, initialRowCapacity(-5))
	assert.Equal(t, 10, initialRowCapacity(10))
	assert.Equal(t, maxInitialRowCapacity, initialRowCapacity(maxInitialRowCapacity))
	assert.Equal(t, maxInitialRowCapacity, initialRowCapacity(1_000_000_000))
}
