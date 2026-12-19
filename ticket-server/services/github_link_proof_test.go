package services

import (
	"context"
	"testing"

	"nudgebee/tickets-server/models"

	"github.com/stretchr/testify/assert"
)

func TestGithubLinkNeedsProof(t *testing.T) {
	nudgebeeApp := func(installationID string) models.TicketConfigurations {
		return models.TicketConfigurations{Tool: "github", AuthType: "application", Password: installationID}
	}
	linked := ExistingConfig{Found: true, AuthType: "application", Password: "7"}

	cases := map[string]struct {
		config   models.TicketConfigurations
		existing ExistingConfig
		want     bool
	}{
		"new link":                        {nudgebeeApp("7"), ExistingConfig{}, true},
		"edit keeps the linked id":        {nudgebeeApp("7"), linked, false},
		"edit swaps the id":               {nudgebeeApp("8"), linked, true},
		"token row flipped to our app":    {nudgebeeApp("7"), ExistingConfig{Found: true, AuthType: "token", Password: "7"}, true},
		"own-app row flipped to our app":  {nudgebeeApp("7"), ExistingConfig{Found: true, AuthType: "application", AppID: "42", PrivateKey: "pem", Password: "7"}, true},
		"app id without a key is our app": {models.TicketConfigurations{Tool: "github", AuthType: "application", AppID: "junk", Password: "7"}, ExistingConfig{}, true},
		"own app needs no proof":          {models.TicketConfigurations{Tool: "github", AuthType: "application", AppID: "42", PrivateKey: "pem", Password: "7"}, ExistingConfig{}, false},
		"user token needs no proof":       {models.TicketConfigurations{Tool: "github", AuthType: "token", Password: "ghp_x"}, ExistingConfig{}, false},
		"other tool needs no proof":       {models.TicketConfigurations{Tool: "gitlab", AuthType: "application", Password: "7"}, ExistingConfig{}, false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, githubLinkNeedsProof(tc.config, tc.existing))
		})
	}
}

func TestVerifyNudgebeeGithubAppLinkSkipsOtherTools(t *testing.T) {
	// No database is touched for a tool other than GitHub.
	err := VerifyNudgebeeGithubAppLink(context.Background(), models.TicketConfigurations{Tool: "gitlab", AuthType: "application", Password: "7"}, "")
	assert.NoError(t, err)
}

// A request that leaves auth_type empty keeps the stored one, so swapping the
// id of a linked row by name with auth_type blank still needs proof.
func TestAsSavedKeepsStoredAuth(t *testing.T) {
	existing := ExistingConfig{Found: true, AuthType: "application", Password: "7"}
	saved := asSaved(models.TicketConfigurations{Tool: "github", Password: "8"}, existing)
	assert.Equal(t, "application", saved.AuthType)
	assert.True(t, githubLinkNeedsProof(saved, existing))

	ownApp := ExistingConfig{Found: true, AuthType: "application", AppID: "42", PrivateKey: "pem", Password: "7"}
	saved = asSaved(models.TicketConfigurations{Tool: "github", AuthType: "application", Password: "7"}, ownApp)
	assert.False(t, githubLinkNeedsProof(saved, ownApp), "an own-App edit that resends no key keeps the stored key")
}
