package audit

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The app posts sign-in and tenant-switch events to /v1/audit
// (app/src/lib/authAudit.ts, #43412). These are the exact bodies it sends; a
// row that fails to decode or validate here is dropped in production with only
// a log line, so the contract is pinned on this side.
func TestAuthEventPayloadsFromApp(t *testing.T) {
	cases := map[string]string{
		"sign-in": `{"audits":[{"user_id":"33333333-3333-4333-8333-333333333333","tenant_id":"11111111-1111-4111-8111-111111111111",
			"event_time":"2026-11-05T12:51:45.123Z","event_category":"USERS","event_type":"USER_AUTH_LOGIN",
			"event_state":{"username":"ada@example.com","tenant_id":"11111111-1111-4111-8111-111111111111","tenant_name":"Acme"},
			"event_actor":"UI_SERVICE","event_target":"ada@example.com","event_action":"READ","event_status":"SUCCESS",
			"event_attr":{"provider":"saml","ip":"203.0.113.7","forwarded_for":"203.0.113.7, 10.0.1.5","user_agent":"Mozilla/5.0"}}]}`,
		// An unknown user has no user id; the row is filed by email domain.
		"refused sign-in, unknown user": `{"audits":[{"tenant_id":"11111111-1111-4111-8111-111111111111",
			"event_time":"2026-11-05T12:51:45.123Z","event_category":"USERS","event_type":"USER_AUTH_LOGIN",
			"event_state":{"username":"eve@acme.com"},
			"event_actor":"UI_SERVICE","event_target":"eve@acme.com","event_action":"READ","event_status":"FAILURE",
			"event_attr":{"provider":"saml","reason":"user_not_allowed","ip":"203.0.113.7"}}]}`,
		"refused tenant switch": `{"audits":[{"user_id":"33333333-3333-4333-8333-333333333333","tenant_id":"22222222-2222-4222-8222-222222222222",
			"event_time":"2026-11-05T12:51:45.123Z","event_category":"USERS","event_type":"TENANT_SWITCH",
			"event_state":{"username":"ada@example.com","from_tenant_id":"11111111-1111-4111-8111-111111111111","from_tenant_name":"Acme","to_tenant_id":"22222222-2222-4222-8222-222222222222","to_tenant_name":null},
			"event_actor":"UI_SERVICE","event_target":"ada@example.com","event_action":"READ","event_status":"FAILURE",
			"event_attr":{"reason":"not_a_member"}}]}`,
	}

	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			var req AuditRequest
			require.NoError(t, json.Unmarshal([]byte(body), &req))
			require.NoError(t, validateAuditRequest(&req))
			a := req.Audits[0]
			assert.False(t, a.EventTime.IsZero(), "event_time must parse")
			assert.Contains(t, []EventType{EventTypeUserLogin, EventTypeTenantSwitch}, a.EventType)
			assert.Equal(t, EventActionRead, a.EventAction)
			assert.Equal(t, EventActorUiService, a.EventActor)
		})
	}
}
