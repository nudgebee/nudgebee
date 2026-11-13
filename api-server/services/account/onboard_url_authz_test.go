package account

import (
	"context"
	"log/slog"
	"testing"

	"nudgebee/services/internal/testenv"
	"nudgebee/services/security"

	"github.com/stretchr/testify/require"
)

// The EventGrid / EventBridge onboarding URLs persist an external id on the
// account and hand out its setup template, so they need write access to the
// account: a read-only caller is refused before the database is touched.
func TestOnboardUrlsRefuseCallersWithoutUpdateAccess(t *testing.T) {
	withRole := func(role string) *security.SecurityContext {
		sc := security.NewSecurityContextForAuditRelay(testenv.FakeTenantID, testenv.FakeUserID)
		if role != "" {
			sc.AddRole(role)
		}
		return sc
	}
	cases := map[string]*security.SecurityContext{
		"user without a role":    withRole(""),
		"read-only tenant admin": withRole(security.AUTH_TENANT_READ_ADMIN_ROLE),
	}
	for name, sc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx := security.NewRequestContext(context.Background(), sc, slog.Default(), nil, nil)
			_, err := AzureEventGridOnboardUrl(ctx, AzureEventGridOnboardRequest{AccountId: testenv.FakeAccountID})
			require.EqualError(t, err, "unauthorized")
			_, err = AwsEventBridgeOnboardUrl(ctx, AwsEventBridgeOnboardRequest{AccountId: testenv.FakeAccountID})
			require.EqualError(t, err, "unauthorized")
		})
	}
}
