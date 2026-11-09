package prompts

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"nudgebee/llm/config"
	"nudgebee/llm/identity"
)

// A renamed assistant must reach the prompt text, not just the UI: the loader
// has to read the name through identity, which the branding row can override.
func TestReplaceIdentityPlaceholders_UsesBrandingOverride(t *testing.T) {
	prevName, prevCompany := config.Config.AIAssistantName, config.Config.AIAssistantCompany
	config.Config.AIAssistantName, config.Config.AIAssistantCompany = "Rob", "Acme"
	t.Cleanup(func() {
		identity.SetAssistantNameOverride("")
		config.Config.AIAssistantName, config.Config.AIAssistantCompany = prevName, prevCompany
	})

	const tmpl = "You are {{@assistant_name}}, created by {{@assistant_company}}."
	assert.Equal(t, "You are Rob, created by Acme.", replaceIdentityPlaceholders(tmpl))

	identity.SetAssistantNameOverride("Ria")
	assert.Equal(t, "You are Ria, created by Acme.", replaceIdentityPlaceholders(tmpl))
}
