package identity

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"nudgebee/llm/config"
)

func withConfiguredName(t *testing.T, name string) {
	t.Helper()
	prev := config.Config.AIAssistantName
	config.Config.AIAssistantName = name
	t.Cleanup(func() {
		config.Config.AIAssistantName = prev
		nameOverride.Store(nil)
	})
}

func TestAssistantName_UsesConfiguredNameWithoutOverride(t *testing.T) {
	withConfiguredName(t, "Rob")
	assert.Equal(t, "Rob", AssistantName())
}

func TestSetAssistantNameOverride(t *testing.T) {
	withConfiguredName(t, "Rob")

	assert.True(t, SetAssistantNameOverride("Ria"), "a new name is a change")
	assert.Equal(t, "Ria", AssistantName())

	assert.False(t, SetAssistantNameOverride("Ria"), "the same name again is not a change")

	assert.True(t, SetAssistantNameOverride(""), "clearing the override restores the configured name")
	assert.Equal(t, "Rob", AssistantName())

	assert.False(t, SetAssistantNameOverride("Rob"), "an override equal to the configured name changes nothing")
	assert.Equal(t, "Rob", AssistantName())
}
