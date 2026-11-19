package core

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// A name of only whitespace is refused before any lookup or DB write (#42404).
func TestCreateIntegrationConfig_RejectsBlankName(t *testing.T) {
	for _, name := range []string{"", " ", "   ", "\t\n"} {
		_, err := CreateIntegrationConfig(nil, "", "workflow_webhook", name, nil, nil, []string{"acc-1"}, true, "user")
		require.EqualError(t, err, "integrations: integrationConfig.name is required", "name %q", name)
	}
}
