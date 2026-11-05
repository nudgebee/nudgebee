package diagnostics

import (
	"log/slog"
	"testing"

	"nudgebee/services/config"
	"nudgebee/services/security"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A shared multi-tenant deployment never sets DIAGNOSTICS_ENABLED, so even a
// super admin is refused there: the bundle would hold every tenant's logs.
func TestAuthorizeRefusedWhenDisabled(t *testing.T) {
	prev := config.Config.DiagnosticsEnabled
	t.Cleanup(func() { config.Config.DiagnosticsEnabled = prev })
	config.Config.DiagnosticsEnabled = false

	err := authorize(security.NewRequestContextForSuperAdmin(slog.Default(), nil, nil), nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not enabled")
}

func TestAuthorizeSuperAdminWhenEnabled(t *testing.T) {
	prev := config.Config.DiagnosticsEnabled
	t.Cleanup(func() { config.Config.DiagnosticsEnabled = prev })
	config.Config.DiagnosticsEnabled = true

	assert.NoError(t, authorize(security.NewRequestContextForSuperAdmin(slog.Default(), nil, nil), nil))
}
