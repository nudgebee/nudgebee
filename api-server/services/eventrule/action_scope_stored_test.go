package eventrule

import (
	"strings"
	"testing"

	"nudgebee/services/eventrule/playbooks"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// At execute time an action may leave the alert's account only for a value the
// rule gives as written under the same key; a value a template produced must be
// the alert's own account.
func TestCheckActionScope_StoredParams(t *testing.T) {
	fakeLookups(t)
	cases := []struct {
		name     string
		stored   map[string]any
		rendered map[string]any
		allowed  bool
	}{
		{"literal other account in the rule", map[string]any{"account_id": acctA2}, map[string]any{"account_id": acctA2}, true},
		{"literal other account, variant key", map[string]any{"Account_ID": acctA2}, map[string]any{"Account_ID": acctA2}, true},
		{"literal other account, different case", map[string]any{"account_id": "A2A2A2A2-0000-0000-0000-000000000000"}, map[string]any{"account_id": acctA2}, true},
		{"literal other tenant's account", map[string]any{"account_id": acctB1}, map[string]any{"account_id": acctB1}, false},
		{"template rendering to the alert's account", map[string]any{"account_id": "{{ labels.acct }}"}, map[string]any{"account_id": acctA1}, true},
		// A rule saved before the save-time check could hold a template; it must
		// not reach another account even within the tenant.
		{"pre-check rule, template rendering to another account", map[string]any{"account_id": "{{ labels.acct }}"}, map[string]any{"account_id": acctA2}, false},
		{"template wrapping the literal", map[string]any{"account_id": "{{ '" + acctA2 + "' }}"}, map[string]any{"account_id": acctA2}, false},
		{"other account named under another key only", map[string]any{"note": acctA2}, map[string]any{"note": acctA2, "account_id": acctA2}, false},
		{"other account added by rendering", map[string]any{"command": "{{ labels.cmd }}"}, map[string]any{"command": "x", "account_id": acctA2}, false},
		{"no stored params", nil, map[string]any{"account_id": acctA2}, false},
		{"literal integration on another account", map[string]any{"datasource_id": integA}, map[string]any{"datasource_id": integA}, true},
		{"templated integration on another account", map[string]any{"datasource_id": "{{ labels.ds }}"}, map[string]any{"datasource_id": integA}, false},
		{"templated tenant integration with no account", map[string]any{"datasource_id": "{{ labels.ds }}"}, map[string]any{"datasource_id": integAUnlink}, true},
		{"literal other tenant's integration", map[string]any{"datasource_id": integB}, map[string]any{"datasource_id": integB}, false},
		{"templated datasource key", map[string]any{"datasource_id": "{{ labels.ds }}"}, map[string]any{"datasource_id": "postgres-main"}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := checkActionScope(acctA1, tc.stored, tc.rendered)
			if tc.allowed {
				assert.NoError(t, err)
			} else {
				assert.Error(t, err)
			}
		})
	}
}

// The params as rendered for a real step, then checked as ExecutePlaybook does.
func TestCheckActionScope_RenderedFromAlert(t *testing.T) {
	fakeLookups(t)
	cases := []struct {
		name        string
		stored      map[string]any
		labels      map[string]string
		annotations map[string]string
		allowed     bool
	}{
		{
			name:    "templated key cannot become account_id",
			stored:  map[string]any{"command": "get pods", "{{ labels.k }}": acctA2},
			labels:  map[string]string{"k": "account_id"},
			allowed: true, // the key stays as written, so no account is named
		},
		{
			name:    "label value cannot add an account_id member",
			stored:  map[string]any{"command": "{{ labels.cmd }}"},
			labels:  map[string]string{"cmd": `get pods", "account_id": "` + acctA2},
			allowed: true,
		},
		{
			name:        "annotation value cannot add an account_id member",
			stored:      map[string]any{"query": "{{ annotations.q }}", "nested": map[string]any{"x": "{{ annotations.q }}"}},
			annotations: map[string]string{"q": `up"}, "account_id": "` + acctA2 + `", "y": {"z": "`},
			allowed:     true,
		},
		{
			name:    "label choosing the account",
			stored:  map[string]any{"account_id": "{{ labels.acct }}"},
			labels:  map[string]string{"acct": acctA2},
			allowed: false,
		},
		{
			name:    "label naming the alert's own account",
			stored:  map[string]any{"account_id": "{{ labels.acct }}"},
			labels:  map[string]string{"acct": acctA1},
			allowed: true,
		},
		{
			name:    "literal other account kept by rendering",
			stored:  map[string]any{"account_id": acctA2, "command": "{{ labels.cmd }}"},
			labels:  map[string]string{"cmd": "get pods"},
			allowed: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			event := playbooks.PlaybookEvent{Labels: tc.labels, Annotations: tc.annotations}
			rendered, err := evaluateRawParamsTemplates(tc.stored, event, map[string]any{}, map[string]map[string]any{})
			require.NoError(t, err)
			if _, named := tc.stored["account_id"]; !named {
				for key := range rendered {
					assert.False(t, strings.EqualFold(key, "account_id"), "rendering added %q: %v", key, rendered)
				}
			}
			err = checkActionScope(acctA1, tc.stored, rendered)
			if tc.allowed {
				assert.NoError(t, err)
			} else {
				assert.Error(t, err)
			}
		})
	}
}

func TestCheckManualActionScope(t *testing.T) {
	fakeLookups(t)
	cases := []struct {
		name    string
		tenant  string
		account string
		args    map[string]any
		allowed bool
	}{
		{"account of the tenant, no args", tenantA, acctA1, nil, true},
		{"args naming the same account", tenantA, acctA1, map[string]any{"account_id": acctA1}, true},
		{"account of another tenant", tenantA, acctB1, nil, false},
		{"args naming another account of the tenant", tenantA, acctA1, map[string]any{"account_id": acctA2}, false},
		{"args naming another tenant's account", tenantA, acctA1, map[string]any{"account_id": acctB1}, false},
		{"integration linked to another account", tenantA, acctA1, map[string]any{"datasource_id": integA}, false},
		{"integration linked to the account", tenantA, acctA2, map[string]any{"datasource_id": integA}, true},
		{"account not a uuid", tenantA, "acct", nil, false},
		{"tenant not a uuid", "tenant", acctA1, nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckManualActionScope(tc.tenant, tc.account, tc.args)
			if tc.allowed {
				assert.NoError(t, err)
			} else {
				assert.Error(t, err)
			}
		})
	}
}
