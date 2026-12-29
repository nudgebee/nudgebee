package core

import (
	"context"
	"errors"
	"nudgebee/services/common"
)

// ExternalUser is a user/account discovered on an external integration (Slack,
// PagerDuty, ZenDuty, GitHub, ...). Email is empty for sources that don't expose
// it (e.g. GitHub returns logins only).
type ExternalUser struct {
	ID          string // provider-side id: Slack Uxxx, PD/ZD user id, GitHub login
	Username    string
	Email       string
	DisplayName string
}

// UserLister is an optional capability an Integration may implement to enumerate
// the external users/accounts it knows about. Identity sync uses this to map
// internal Nudgebee users to their external accounts by email. Only integrations
// with a user concept (ticketing/messaging) implement it — same optional-interface
// pattern as TestableIntegration.
type UserLister interface {
	ListUsers(ctx context.Context, values []IntegrationConfigValue) ([]ExternalUser, error)
}

// ErrIncompleteUserList is returned by a UserLister ALONGSIDE the users it did
// collect when the listing stopped short of the full set: a pagination safety cap
// was hit, or a configured scope (e.g. a GitLab group) could not be read. Callers
// may keep the partial users but must not treat absence from the list as removal
// at source. Check with errors.Is; listers wrap it with the reason.
var ErrIncompleteUserList = errors.New("user listing is incomplete")

// ConfigValue returns the (decrypted) value of a named config key from a config
// slice, or "" if absent. Encrypted values are transparently decrypted, so callers
// (e.g. ListUsers implementations during sync) get a usable token/key.
func ConfigValue(values []IntegrationConfigValue, name string) string {
	for _, v := range values {
		if v.Name != name {
			continue
		}
		if v.IsEncrypted {
			decrypted, err := common.Decrypt(v.Value)
			if err != nil {
				common.MetricsDecryptFailed(context.Background(), "integration_config_values")
				return ""
			}
			return decrypted
		}
		return v.Value
	}
	return ""
}
