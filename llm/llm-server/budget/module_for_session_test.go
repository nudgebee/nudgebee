package budget

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestModuleForSession(t *testing.T) {
	assert.Equal(t, ModuleIncident, ModuleForSession("incident-1"))
	assert.Equal(t, ModuleInvestigation, ModuleForSession("event-abc"))
	assert.Equal(t, ModuleInvestigation, ModuleForSession("event-rca-abc"))
	assert.Equal(t, ModuleUserInvestigation, ModuleForSession("chat-session"))
	assert.Equal(t, ModuleUserInvestigation, ModuleForSession(""))
}

func TestIncidentSpendIsNotCountedAsChat(t *testing.T) {
	assert.Contains(t, moduleQueryFilters[ModuleUserInvestigation], "NOT LIKE 'incident-%'")
	assert.Contains(t, moduleQueryFilters[ModuleIncident], "LIKE 'incident-%'")
	assert.Contains(t, rollupInsertSQL, "THEN 'incident'")
}
