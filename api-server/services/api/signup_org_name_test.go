package api

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"nudgebee/services/tenant"
)

// The approver approves the tenant onboarding will really create, not the
// name typed on the signup form (#43871).
func TestWithOrgNameToCreate_NamesTheGeneratedTenant(t *testing.T) {
	str := func(s string) *string { return &s }
	records := withOrgNameToCreate([]tenant.TenantOnboardingRecord{
		{Id: "a", TenantName: str("Acme Corp"), UserDisplayname: str("Jane Doe"), Username: str("jane@acme.example")},
		{Id: "b", TenantName: str("Acme Corp"), Username: str("bob@acme.example")},
	})

	assert.Equal(t, "Jane's Org", records[0].OrgNameToCreate)
	assert.Equal(t, "bob's Org", records[1].OrgNameToCreate)
	// The typed name is left as it was, for the approver to compare.
	assert.Equal(t, "Acme Corp", *records[0].TenantName)
}
