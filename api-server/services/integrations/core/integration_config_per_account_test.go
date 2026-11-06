package core

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidatePerAccountOnly(t *testing.T) {
	schema := IntegrationSchema{Properties: map[string]IntegrationSchemaProperty{
		DefaultMetricsProvider: {Type: ToolSchemaTypeBoolean, Hidden: true, PerAccountOnly: true},
		DefaultLogProvider:     {Type: ToolSchemaTypeBoolean},
	}}

	t.Run("a per-account map is accepted", func(t *testing.T) {
		assert.NoError(t, validatePerAccountOnly(schema, []IntegrationConfigValue{
			{Name: DefaultMetricsProvider, Value: `{"acc-1":"true"}`},
		}))
	})

	t.Run("one value for every linked account is refused", func(t *testing.T) {
		for _, v := range []string{"true", "false", ""} {
			err := validatePerAccountOnly(schema, []IntegrationConfigValue{{Name: DefaultMetricsProvider, Value: v}})
			require.Error(t, err, v)
			assert.Contains(t, err.Error(), "per linked account")
		}
	})

	t.Run("an omitted flag and other properties are untouched", func(t *testing.T) {
		assert.NoError(t, validatePerAccountOnly(schema, []IntegrationConfigValue{{Name: DefaultLogProvider, Value: "true"}}))
		assert.NoError(t, validatePerAccountOnly(schema, nil))
	})
}
