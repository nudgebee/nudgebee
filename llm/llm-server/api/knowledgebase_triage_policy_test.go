package api

import (
	"testing"

	"nudgebee/llm/security"

	"github.com/stretchr/testify/assert"
)

func TestKbReadTriagePolicyAllowed_FailsClosedWithoutASecurityContext(t *testing.T) {
	assert.False(t, kbReadTriagePolicyAllowed(nil, "acct"))
	assert.False(t, kbReadTriagePolicyAllowed(&security.RequestContext{}, "acct"))
}
