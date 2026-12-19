// Package identity is the name the assistant introduces itself with in prompts.
//
// The name is LLM_SERVER_AI_ASSISTANT_NAME unless an EE extension (ee/branding)
// supplies the one from this deployment's branding row, so renaming the
// assistant in branding, which the UI already shows, reaches the model too
// without an infra change. OSS installs no extension and always uses the
// configured name.
package identity

import (
	"context"
	"sync/atomic"

	"nudgebee/llm/config"
)

var nameOverride atomic.Pointer[string]

// StartBrandingRefreshFn keeps the override current for the life of ctx.
// ee/branding fills it from init() and main calls it once. The OSS default is a
// no-op, which leaves the configured name in force.
var StartBrandingRefreshFn = func(_ context.Context) {}

// AssistantName returns the name the assistant introduces itself with.
func AssistantName() string {
	if p := nameOverride.Load(); p != nil {
		return *p
	}
	return config.Config.AIAssistantName
}

// SetAssistantNameOverride makes name the assistant's name, and "" goes back to
// the configured one. It reports whether AssistantName changed, so the caller
// knows when text that already embeds the old name has to be rebuilt.
func SetAssistantNameOverride(name string) bool {
	before := AssistantName()
	if name == "" {
		nameOverride.Store(nil)
	} else {
		nameOverride.Store(&name)
	}
	return AssistantName() != before
}
