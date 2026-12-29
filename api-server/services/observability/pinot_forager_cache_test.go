package observability

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// Two tenants with the same in-network Pinot URL and table are two Pinots in
// vm_agent mode (each URL resolves inside its own customer's network), so
// they must not share a cached schema or timestamp format.
func TestPinotUserCacheKey_ScopedByAccount(t *testing.T) {
	cfg := &PinotConfig{Url: "http://pinot-controller.pinot.svc:9000", Table: "logs"}
	a := pinotUserCacheKey("acc-a", cfg)
	assert.NotEqual(t, a, pinotUserCacheKey("acc-b", cfg))
	assert.Equal(t, a, pinotUserCacheKey("acc-a", cfg))
}
