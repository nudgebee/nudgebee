package relay

import (
	"errors"
	"strings"

	"nudgebee/llm/security"
)

// ErrNoScope is Execute's refusal, before any request is sent, when the call
// names neither a tenant nor a platform caller.
var ErrNoScope = errors.New("relay: missing caller scope")

// Scope says on whose behalf a relay call is made. The relay refuses a tenant
// scope whose tenant does not own the account. Build it with ForTenant,
// FromRequestContext or Platform; the zero Scope is refused.
type Scope struct {
	tenantID       string
	userID         string
	platformCaller string
}

// ForTenant scopes a call to tenantID, acting for userID (may be empty). An
// empty tenant gives a Scope that Execute refuses: never fill it in from the
// target account, which would make the relay's check always pass.
func ForTenant(tenantID, userID string) Scope {
	return Scope{tenantID: strings.TrimSpace(tenantID), userID: strings.TrimSpace(userID)}
}

// Platform scopes background work that acts for no tenant. caller names it as
// "<service>/<purpose>" so the relay can count it.
func Platform(caller string) Scope {
	return Scope{platformCaller: strings.TrimSpace(caller)}
}

// superAdminCaller is the platform caller for a request context with no
// tenant: the superadmin context background flows (queued conversations,
// remediation follow-ups) run under.
const superAdminCaller = "llm-server/superadmin-context"

// FromRequestContext scopes a call to the tenant and user of ctx. A context
// with no tenant (the superadmin context) becomes a named platform call; a
// nil context gives the zero Scope.
func FromRequestContext(ctx *security.RequestContext) Scope {
	if ctx == nil || ctx.GetSecurityContext() == nil {
		return Scope{}
	}
	sc := ctx.GetSecurityContext()
	if strings.TrimSpace(sc.GetTenantId()) == "" {
		return Platform(superAdminCaller)
	}
	return ForTenant(sc.GetTenantId(), sc.EffectiveUserIdForRPC())
}

// apply adds the scope headers, or returns ErrNoScope.
func (s Scope) apply(headers map[string]string) error {
	switch {
	case s.tenantID != "":
		headers["X-TENANT-ID"] = s.tenantID
		if s.userID != "" {
			headers["X-USER-ID"] = s.userID
		}
	case s.platformCaller != "":
		headers["X-NB-PLATFORM-CALLER"] = s.platformCaller
	default:
		return ErrNoScope
	}
	return nil
}
