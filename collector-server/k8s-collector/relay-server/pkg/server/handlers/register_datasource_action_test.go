package handlers

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestIsDatasourceAction(t *testing.T) {
	for _, a := range []string{"datasource_health_update", "datasource_inventory", "datasource_metadata"} {
		assert.True(t, isDatasourceAction(a), a)
	}
	for _, a := range []string{"", "greeting", "datasource_config_sync", "pong"} {
		assert.False(t, isDatasourceAction(a), a)
	}
}
