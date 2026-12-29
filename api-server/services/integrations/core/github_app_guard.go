package core

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"nudgebee/services/common"
	"nudgebee/services/internal/database"
	"nudgebee/services/security"
)

const githubIntegrationType = "github"

// ErrGithubAppLinkNotAllowed: only the GitHub connect flow, which proves the
// user's access to the installation on GitHub, may link Nudgebee's GitHub App.
var ErrGithubAppLinkNotAllowed = errors.New("integrations: connect Nudgebee's GitHub App from Integrations → GitHub; it cannot be linked here")

// refuseUnverifiedGithubAppLink stops this generic save from pointing
// Nudgebee's GitHub App at an installation the integration was not already
// using with it. Runs on decrypted request values, before any write.
func refuseUnverifiedGithubAppLink(ctx *security.RequestContext, requestType, integrationId string, incoming []IntegrationConfigValue) error {
	var storedType string
	var stored []IntegrationConfigValue
	if integrationId != "" {
		dbms, err := database.GetDatabaseManager(database.Metastore)
		if err != nil {
			return err
		}
		tenantId := ctx.GetSecurityContext().GetTenantId()
		err = dbms.Db.QueryRowxContext(ctx.GetContext(), `SELECT type FROM integrations WHERE id = $1 AND tenant_id = $2`, integrationId, tenantId).Scan(&storedType)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("integrations: failed to load integration type: %w", err)
		}
		if requestType != githubIntegrationType && storedType != githubIntegrationType {
			return nil
		}
		if stored, err = loadStoredConfigValues(ctx.GetContext(), tenantId, integrationId); err != nil {
			return fmt.Errorf("integrations: failed to load stored config: %w", err)
		}
	}
	return githubAppLinkError(requestType, storedType, stored, incoming)
}

// githubAppLinkError judges the row as it will be saved: stored values
// overlaid with the request's, the way the save loop upserts them.
func githubAppLinkError(requestType, storedType string, stored, incoming []IntegrationConfigValue) error {
	if requestType != githubIntegrationType && storedType != githubIntegrationType {
		return nil
	}
	if storedType != "" && storedType != requestType {
		return fmt.Errorf("integrations: this integration is a %s integration, not %s", storedType, requestType)
	}
	before := githubAuthValues(stored, nil)
	after := githubAuthValues(stored, incoming)
	if !after.signsWithNudgebeeApp() {
		return nil
	}
	if storedType != "" && before.signsWithNudgebeeApp() && before.password == after.password {
		return nil
	}
	return ErrGithubAppLinkNotAllowed
}

type githubAuth struct {
	authType, password, appID, privateKey string
}

func (a githubAuth) signsWithNudgebeeApp() bool {
	return a.authType == "application" && !(common.GithubApp{ID: a.appID, PrivateKeyPEM: a.privateKey}).Own()
}

func githubAuthValues(stored, incoming []IntegrationConfigValue) githubAuth {
	var auth githubAuth
	apply := func(values []IntegrationConfigValue, decrypt bool) {
		for _, v := range values {
			value := v.Value
			if decrypt {
				// An unreadable stored value stays as it is: the guard only
				// compares values, it never saves them.
				if plaintext, err := storedValuePlaintext(value, v.IsEncrypted); err == nil {
					value = plaintext
				}
			}
			value = strings.TrimSpace(value)
			switch strings.TrimSpace(v.Name) {
			case "auth_type":
				auth.authType = value
			case "password":
				auth.password = value
			case "app_id":
				auth.appID = value
			case "private_key":
				auth.privateKey = value
			}
		}
	}
	apply(stored, true)
	apply(incoming, false)
	return auth
}
