package integrations

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nudgebee/services/integrations/core"
)

// assertForagerKeysInSchema checks every config key the forager-auth table
// reads for integrationType is a property of its schema: a renamed key would
// otherwise build the forager datasource from an empty value.
func assertForagerKeysInSchema(t *testing.T, integrationType string, schema core.IntegrationSchema) {
	t.Helper()
	keys, ok := core.ForagerConfigKeys(integrationType)
	require.True(t, ok, "%s is not in the forager-auth table", integrationType)
	for _, key := range keys {
		_, inSchema := schema.Properties[key]
		assert.True(t, inSchema, "%s: key %q is not in its schema", integrationType, key)
	}
}
