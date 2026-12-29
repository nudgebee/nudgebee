package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	pagerduty "github.com/PagerDuty/go-pagerduty"
	"github.com/andygrunwald/go-jira"
	"github.com/gin-gonic/gin"
	"github.com/google/go-github/v67/github"
	"github.com/lib/pq"
	servicenowsdkgo "github.com/michaeldcanady/servicenow-sdk-go"
	"github.com/michaeldcanady/servicenow-sdk-go/credentials"
	tableapi "github.com/michaeldcanady/servicenow-sdk-go/table-api"
	gitlab "gitlab.com/gitlab-org/api/client-go"

	"nudgebee/tickets-server/clients"
	"nudgebee/tickets-server/common"
	"nudgebee/tickets-server/database"
	"nudgebee/tickets-server/models"
	"nudgebee/tickets-server/services/cache"
	ticketmgr "nudgebee/tickets-server/services/ticket"
	"nudgebee/tickets-server/services/tools"
	"nudgebee/tickets-server/utils"
)

// createMetaNamespace is the cache namespace for create-meta blobs, keyed by
// "<integration_id>:<project_key>". The blob holds all issue-type templates, so
// issue_type is intentionally not part of the key.
const createMetaNamespace = "ticket_create_meta"

func init() {
	cache.CreateNamespace(createMetaNamespace)
}

// ValidateAndGetMetadata is the backward-compatible wrapper that accepts *gin.Context.
func ValidateAndGetMetadata(ctx *gin.Context, configuration models.TicketConfigurations) ([]map[string]interface{}, error) {
	return ValidateAndGetMetadataWithContext(ctx, configuration)
}

// ValidateAndGetMetadataWithContext validates credentials and fetches full metadata (projects, priorities, users).
// Accepts context.Context so it can be called from both HTTP handlers and background goroutines.
func ValidateAndGetMetadataWithContext(ctx context.Context, configuration models.TicketConfigurations) ([]map[string]interface{}, error) {
	validationFunctions := map[string]func(context.Context, models.TicketConfigurations) ([]map[string]interface{}, error){
		"jira":       validateJiraConfigurationAndReturnMetadata,
		"github":     validateGithubConfigurationAndReturnMetadata,
		"gitlab":     validateGitLabConfigurationAndReturnMetadata,
		"servicenow": validateServiceNowConfigurationAndReturnMetadata,
		"pagerduty":  validatePagerDutyConfigurationAndReturnMetadata,
		"zenduty":    validateZenDutyConfigurationAndReturnMetadata,
		"freshdesk":  validateFreshdeskConfigurationAndReturnMetadata,
	}

	if validateFunc, exists := validationFunctions[configuration.Tool]; exists {
		return validateFunc(ctx, configuration)
	}
	return nil, fmt.Errorf("invalid tool: %s (supported tools: jira, github, gitlab, servicenow, pagerduty, zenduty, freshdesk)", configuration.Tool)
}

// ExistingConfig holds the stored fields of an integration that the edit/test
// flows rehydrate when the request omits them. Found reports whether the
// integration was located at all (independent of whether a secret is stored).
type ExistingConfig struct {
	URL        string
	Password   string
	AuthType   string
	AppID      string
	PrivateKey string
	Found      bool
}

// LoadExistingConfig returns the stored, decrypted password and auth_type for an
// existing integration located by id or by (tenant, name, tool). Found is false
// only when no integration matches; a located integration with no stored secret
// still returns Found=true so callers can rehydrate other fields. Real database
// errors are propagated so callers can distinguish "not found" from "lookup failed".
//
// On edit flows the frontend may omit the password (leaving the stored secret
// untouched) and never sends auth_type. Both must be rehydrated: credential
// validation branches on auth_type (GitHub App installation ID vs user PAT), so a
// missing auth_type silently mis-validates a GitHub App integration as a token.
func LoadExistingConfig(id, tenant, name, tool string) (ExistingConfig, error) {
	var result ExistingConfig
	if tenant == "" {
		return result, nil
	}
	dbManager, err := database.GetDatabaseManager()
	if err != nil {
		return result, err
	}

	// Use Select (slice) rather than Get to avoid sql.ErrNoRows on empty results;
	// a zero-length slice is "not found" and a non-nil error is always a real DB failure.
	var ids []string
	if id != "" {
		if err := dbManager.Select(&ids, `SELECT id FROM integrations WHERE id = $1 AND tenant_id = $2 AND type = $3 LIMIT 1`, id, tenant, tool); err != nil {
			return result, fmt.Errorf("lookup integration by id: %w", err)
		}
	}
	if len(ids) == 0 && name != "" && tool != "" {
		if err := dbManager.Select(&ids, `
			SELECT id FROM integrations
			WHERE tenant_id = $1 AND name = $2 AND type = $3
			LIMIT 1
		`, tenant, name, tool); err != nil {
			return result, fmt.Errorf("lookup integration by tenant/name: %w", err)
		}
	}
	if len(ids) == 0 {
		return result, nil
	}
	result.Found = true

	// Fetch the rehydratable config values in one round-trip.
	var rows []struct {
		Name  string `db:"name"`
		Value string `db:"value"`
	}
	if err := dbManager.Select(&rows, `
		SELECT name, value FROM integration_config_values
		WHERE integration_id = $1 AND name IN ('url', 'password', 'auth_type', 'app_id', 'private_key')
	`, ids[0]); err != nil {
		return result, fmt.Errorf("lookup stored integration config: %w", err)
	}
	for _, row := range rows {
		switch row.Name {
		case "password", "private_key":
			if row.Value == "" {
				continue
			}
			plaintext, err := common.Decrypt(row.Value)
			if err != nil {
				return result, fmt.Errorf("decrypt stored %s: %w", row.Name, err)
			}
			if row.Name == "password" {
				result.Password = plaintext
			} else {
				result.PrivateKey = plaintext
			}
		case "url":
			result.URL = row.Value
		case "auth_type":
			result.AuthType = row.Value
		case "app_id":
			result.AppID = row.Value
		}
	}

	return result, nil
}

// ResolveGithubAppInstallation fills in the installation id of a GitHub
// integration that brings its own App, so customers need not look it up.
func ResolveGithubAppInstallation(ctx context.Context, configuration *models.TicketConfigurations) error {
	if configuration.Tool != "github" || configuration.AuthType != "application" || configuration.AppID == "" || configuration.PrivateKey == "" {
		return nil
	}
	app := clients.GithubApp{URL: configuration.URL, ID: configuration.AppID, PrivateKeyPEM: configuration.PrivateKey}
	id, err := clients.GithubAppInstallationID(ctx, app, configuration.Username)
	if err != nil {
		return fmt.Errorf("github app: %w", err)
	}
	configuration.Password = strconv.FormatInt(id, 10)
	return nil
}

// ErrGithubInstallationNotAccessible refuses linking an installation of
// Nudgebee's GitHub App that the authorizing GitHub user cannot access.
var ErrGithubInstallationNotAccessible = errors.New("the GitHub user who authorized this connection has no access to that GitHub App installation")

// signsWithNudgebeeGithubApp reports whether tokens for this GitHub config are
// minted with Nudgebee's App key: the same rule clients.githubAppJWT applies.
func signsWithNudgebeeGithubApp(tool, authType, appID, privateKey string) bool {
	return tool == "github" && authType == "application" && !(clients.GithubApp{ID: appID, PrivateKeyPEM: privateKey}).Own()
}

// githubLinkNeedsProof reports whether saving configuration would point
// Nudgebee's App at an installation this integration was not already using
// with Nudgebee's App. It compares the row as it will be saved, so changing
// auth_type, app_id or private_key around an unchanged id needs proof too.
func githubLinkNeedsProof(configuration models.TicketConfigurations, existing ExistingConfig) bool {
	if !signsWithNudgebeeGithubApp(configuration.Tool, configuration.AuthType, configuration.AppID, configuration.PrivateKey) {
		return false
	}
	alreadyLinked := existing.Found &&
		signsWithNudgebeeGithubApp(configuration.Tool, existing.AuthType, existing.AppID, existing.PrivateKey) &&
		existing.Password == configuration.Password
	return !alreadyLinked
}

// asSaved is the GitHub auth SaveTicketConfiguration will store: it keeps the
// stored auth_type, app_id and private_key when the request leaves them empty.
func asSaved(configuration models.TicketConfigurations, existing ExistingConfig) models.TicketConfigurations {
	if !existing.Found {
		return configuration
	}
	if configuration.AuthType == "" {
		configuration.AuthType = existing.AuthType
	}
	if configuration.AppID == "" {
		configuration.AppID = existing.AppID
	}
	if configuration.PrivateKey == "" {
		configuration.PrivateKey = existing.PrivateKey
	}
	return configuration
}

// VerifyNudgebeeGithubAppLink lets an installation of Nudgebee's GitHub App be
// linked only when the GitHub user behind userToken has access to it. Call it
// after rehydration, on the configuration as it will be saved.
func VerifyNudgebeeGithubAppLink(ctx context.Context, configuration models.TicketConfigurations, userToken string) error {
	if configuration.Tool != "github" {
		return nil
	}
	existing, err := LoadExistingConfig(configuration.ID, configuration.Tenant, configuration.Name, configuration.Tool)
	if err != nil {
		return fmt.Errorf("load existing integration: %w", err)
	}
	configuration = asSaved(configuration, existing)
	if !githubLinkNeedsProof(configuration, existing) {
		return nil
	}
	installationID, err := strconv.ParseInt(configuration.Password, 10, 64)
	if err != nil || installationID <= 0 {
		return fmt.Errorf("invalid github app installation ID")
	}
	ok, err := clients.GithubUserCanAccessInstallation(ctx, userToken, installationID)
	if err != nil {
		slog.Warn("GitHub installation access check failed", "tenant", configuration.Tenant, "installation_id", installationID, "error", err)
		return ErrGithubInstallationNotAccessible
	}
	if !ok {
		slog.Warn("GitHub installation not accessible to the authorizing user", "tenant", configuration.Tenant, "installation_id", installationID)
		return ErrGithubInstallationNotAccessible
	}
	return nil
}

// ShouldRehydrateCredentials reports whether an edit should reload the password/
// auth_type the frontend left blank. Gated on an id: a create is validated as
// submitted, so a user-token GitHub config can't inherit a same-named App
// integration's auth_type (both are type="github", differing only by auth_type).
// A GitHub App edit without a private key also reloads, to keep the stored key.
func ShouldRehydrateCredentials(id, password, authType, privateKey string) bool {
	return id != "" && (password == "" || authType == "" || (authType == "application" && privateKey == ""))
}

// ErrKeptSecretNewEndpoint refuses reusing a saved credential against a URL
// other than the saved one: the caller would otherwise choose where the
// tenant's stored token is sent.
var ErrKeptSecretNewEndpoint = errors.New("the saved credential can only be used with the saved URL; re-enter the credential to test or save a different URL")

// CheckKeptSecretEndpoint returns ErrKeptSecretNewEndpoint when configuration
// leaves a stored secret blank (password, or a GitHub App private key) - so the
// stored one would be used - while pointing at a different endpoint than the
// stored integration. A blank URL keeps the stored one on save and selects the
// provider's own default endpoint on test, so it is not a change.
func CheckKeptSecretEndpoint(configuration models.TicketConfigurations, existing ExistingConfig) error {
	if !existing.Found || strings.TrimSpace(configuration.URL) == "" {
		return nil
	}
	keepsSecret := (configuration.Password == "" && existing.Password != "") ||
		(configuration.PrivateKey == "" && existing.PrivateKey != "")
	if !keepsSecret {
		return nil
	}
	storedURL := existing.URL
	if configuration.Tool == "github" && storedURL == "" {
		storedURL = "https://api.github.com"
	}
	if endpointOf(configuration.URL) != endpointOf(storedURL) {
		return ErrKeptSecretNewEndpoint
	}
	return nil
}

// endpointOf reduces a URL to the scheme and host (with port) credentials are
// sent to, lowercased, with the scheme's default port dropped. A URL without a
// scheme is read as https, the way the tool clients read it.
func endpointOf(raw string) string {
	raw = strings.TrimSpace(raw)
	lower := strings.ToLower(raw)
	if !strings.HasPrefix(lower, "http://") && !strings.HasPrefix(lower, "https://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return strings.ToLower(strings.TrimRight(raw, "/"))
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	defaultPort := map[string]string{"https": "443", "http": "80"}[scheme]
	if port := u.Port(); port != "" && port != defaultPort {
		host += ":" + port
	}
	return scheme + "://" + host
}

// configValue is one integration_config_values row written by SaveTicketConfiguration.
type configValue struct {
	value       string
	isEncrypted bool
}

// valuesToUpdate drops blank values from an edit, so a field the request left
// blank keeps its stored value. A blank password or private key therefore keeps
// the saved secret, even when the edit matched the integration by name and the
// stored secret was never rehydrated into the request.
func valuesToUpdate(values map[string]configValue) map[string]configValue {
	kept := make(map[string]configValue, len(values))
	for name, cv := range values {
		if cv.value != "" {
			kept[name] = cv
		}
	}
	return kept
}

// duplicateNameError maps a Postgres unique-violation on the integration name to a
// user-facing "already exists" message; returns nil for any other error.
func duplicateNameError(err error, name, tool string) error {
	var pqErr *pq.Error
	if errors.As(err, &pqErr) && pqErr.Code == "23505" {
		return fmt.Errorf("an integration named %q already exists for %s; choose a different name or edit the existing one", name, tool)
	}
	return nil
}

// QuickValidateCredentials performs a lightweight auth-only check for each tool.
// It verifies credentials are valid without fetching all repos/projects/users.
func QuickValidateCredentials(ctx context.Context, configuration models.TicketConfigurations) error {
	switch configuration.Tool {
	case "github":
		return quickValidateGithub(ctx, configuration)
	case "jira":
		return quickValidateJira(configuration)
	case "gitlab":
		return quickValidateGitLab(configuration)
	case "servicenow":
		return quickValidateServiceNow(ctx, configuration)
	case "pagerduty":
		return quickValidatePagerDuty(ctx, configuration)
	case "zenduty":
		return quickValidateZenDuty(ctx, configuration)
	case "freshdesk":
		return quickValidateFreshdesk(ctx, configuration)
	default:
		return fmt.Errorf("invalid tool: %s (supported tools: jira, github, gitlab, servicenow, pagerduty, zenduty, freshdesk)", configuration.Tool)
	}
}

func quickValidateGithub(ctx context.Context, configuration models.TicketConfigurations) error {
	if configuration.AuthType != "application" {
		client, err := clients.CreateGithubClient(configuration.Password, configuration.URL)
		if err != nil {
			return err
		}
		user, _, err := client.Users.Get(ctx, configuration.Username)
		if err != nil || user.Login == nil || configuration.Username != *user.Login {
			return fmt.Errorf("github auth failed for user %s: %w", configuration.Username, err)
		}
		return nil
	}

	installationID, err := strconv.ParseInt(configuration.Password, 10, 64)
	if err != nil {
		return fmt.Errorf("invalid github app installation ID: %w", err)
	}
	client, err := clients.CreateGithubClientWithInstallationToken(ctx, clients.GithubApp{URL: configuration.URL, ID: configuration.AppID, PrivateKeyPEM: configuration.PrivateKey}, installationID)
	if err != nil {
		return fmt.Errorf("github app auth failed: %w", err)
	}
	// Verify by listing 1 repo
	_, _, err = client.Repositories.ListByOrg(ctx, configuration.Username, &github.RepositoryListByOrgOptions{
		ListOptions: github.ListOptions{PerPage: 1},
	})
	if err != nil {
		return fmt.Errorf("github app failed to list repos for org %s: %w", configuration.Username, err)
	}
	return nil
}

func quickValidateJira(configuration models.TicketConfigurations) error {
	isPAT := clients.IsJiraDataCenterPAT(configuration.AuthType)
	if configuration.URL == "" || configuration.Password == "" || (configuration.Username == "" && !isPAT) {
		return fmt.Errorf("jira url, username and api token are all required")
	}
	client, err := clients.CreateJiraClient(configuration.AuthType, configuration.Username, configuration.Password, configuration.URL)
	if err != nil {
		return fmt.Errorf("jira client creation failed: %w", err)
	}
	// `/rest/api/2/project` returns 200 with public projects on instances that
	// permit anonymous reads, so it can't distinguish "valid creds + 0 projects"
	// from "no creds at all". `/myself` is the canonical "who am I" endpoint —
	// it requires authenticated identity and returns 401 otherwise.
	req, err := client.NewRequest("GET", "rest/api/2/myself", nil)
	if err != nil {
		return fmt.Errorf("jira request creation failed: %w", err)
	}
	var me struct {
		AccountID    string `json:"accountId"`
		EmailAddress string `json:"emailAddress"`
		DisplayName  string `json:"displayName"`
		Name         string `json:"name"`
		Active       bool   `json:"active"`
	}
	if _, err = client.Do(req, &me); err != nil {
		return fmt.Errorf("jira auth failed: %w", err)
	}
	// Defense-in-depth: a 200 with an empty body would otherwise pass. Require
	// some user identity (accountId on Cloud, name on Server/DC).
	if me.AccountID == "" && me.Name == "" {
		return fmt.Errorf("jira auth failed: empty user response (credentials likely invalid)")
	}
	// On Jira Cloud the API token is bound to a specific email — accepting a
	// stranger's token under your own username is what the user is hitting. If
	// the email is visible (privacy setting permitting), require it to match.
	// When the email is hidden we can't enforce this, but the /myself success
	// already proves the token owner authenticated; the username is only used
	// to scope ticket attribution in our DB rows after that.
	// A Data Center PAT carries its own identity, so there is no username to
	// compare; Data Center also identifies users by login name, not email.
	if !isPAT && me.EmailAddress != "" &&
		!strings.EqualFold(me.EmailAddress, configuration.Username) &&
		!strings.EqualFold(me.Name, configuration.Username) {
		return fmt.Errorf("jira authenticated user '%s' does not match configured username '%s'", me.EmailAddress, configuration.Username)
	}
	return nil
}

func quickValidateGitLab(configuration models.TicketConfigurations) error {
	gitlabClient, err := clients.CreateGitLabClient(configuration.Password, configuration.URL)
	if err != nil {
		return fmt.Errorf("gitlab client creation failed: %w", err)
	}
	_, _, err = gitlabClient.Projects.ListProjects(&gitlab.ListProjectsOptions{
		ListOptions: gitlab.ListOptions{PerPage: 1},
		Membership:  gitlab.Ptr(true),
	})
	if err != nil {
		return fmt.Errorf("gitlab auth failed (URL: %s): %w", configuration.URL, err)
	}
	return nil
}

func quickValidateServiceNow(ctx context.Context, configuration models.TicketConfigurations) error {
	cred := credentials.NewBasicProvider(configuration.Username, configuration.Password)
	baseURL := utils.NormalizeServiceNowBaseURL(configuration.URL)
	client, err := servicenowsdkgo.NewServiceNowServiceClient(
		servicenowsdkgo.WithAuthenticationProvider(cred),
		servicenowsdkgo.WithURL(baseURL),
	)
	if err != nil {
		return fmt.Errorf("servicenow client creation failed: %w", err)
	}
	tableBuilder := tableapi.NewDefaultTableRequestBuilder2Internal(map[string]string{
		"baseurl": baseURL,
		"table":   "incident",
	}, client.GetRequestAdapter())
	getConfig := &tableapi.TableRequestBuilder2GetRequestConfiguration{
		QueryParameters: &tableapi.TableRequestBuilder2GetQueryParameters{Limit: 1},
	}
	if _, err := tableBuilder.Get(ctx, getConfig); err != nil {
		// The servicenow-sdk-go library has no error factory for non-2xx
		// statuses or HTML responses (e.g. SSO redirects), so its raw error
		// reads "no error factory is registered for this code" or "content type text/html does not have a factory registered".
		// Surface a user-actionable message instead.
		return interpretServiceNowError(err)
	}
	return nil
}

// interpretServiceNowError translates the SDK's terse status-code error into
// something a user can act on. Falls back to the raw error when the status
// code isn't one we recognize.
func interpretServiceNowError(err error) error {
	msg := err.Error()
	switch {
	case strings.Contains(msg, "401"):
		return fmt.Errorf("servicenow authentication failed: invalid username or password")
	case strings.Contains(msg, "403"):
		return fmt.Errorf("servicenow authentication failed: user lacks permission to read the incident table")
	case strings.Contains(msg, "404"):
		return fmt.Errorf("servicenow connection failed: instance URL not found (check the URL field)")
	case strings.Contains(msg, "text/html") || strings.Contains(msg, "factory registered"):
		return fmt.Errorf("servicenow connection failed: received HTML response instead of JSON (check instance URL, SSO, or proxy configuration)")
	default:
		return fmt.Errorf("servicenow auth failed: %w", err)
	}
}

func quickValidatePagerDuty(ctx context.Context, configuration models.TicketConfigurations) error {
	if configuration.Password == "" {
		return fmt.Errorf("pagerduty api key is required")
	}
	// Pass the user-entered URL into the client so a typo in the form fails
	// validation here instead of being masked by the SDK's hardcoded endpoint.
	client := clients.CreatePagerdutyClientWithURL(configuration.Password, configuration.URL)
	if _, err := client.ListServicesWithContext(ctx, pagerduty.ListServiceOptions{Limit: 1}); err != nil {
		return fmt.Errorf("pagerduty auth failed: %w", err)
	}
	// Username is required: it's used as the "From" email on every
	// ManageIncidents / CreateIncident call. Without this check, a bad email
	// only fails later at incident-creation time. We confirm it resolves to a
	// real user via PagerDuty's `?query=` filter and an exact (case-insensitive)
	// email match, since `query` is a fuzzy substring search.
	if configuration.Username == "" {
		return fmt.Errorf("pagerduty username (email) is required")
	}
	users, err := client.ListUsersWithContext(ctx, pagerduty.ListUsersOptions{Query: configuration.Username, Limit: 25})
	if err != nil {
		return fmt.Errorf("pagerduty user lookup failed: %w", err)
	}
	for _, u := range users.Users {
		if strings.EqualFold(u.Email, configuration.Username) {
			return nil
		}
	}
	return fmt.Errorf("pagerduty user '%s' not found in this account", configuration.Username)
}

func quickValidateZenDuty(ctx context.Context, configuration models.TicketConfigurations) error {
	if configuration.Password == "" {
		return fmt.Errorf("zenduty api token is required")
	}
	client := clients.CreateZenDutyClient(configuration.Password, configuration.URL)
	if _, err := client.ListTeams(ctx); err != nil {
		return fmt.Errorf("zenduty auth failed: %w", err)
	}
	// Email is stored on the integration row and used as the actor for downstream
	// ticket attribution. Token-based auth doesn't bind to an email, so without
	// this check a typo email + any valid token would be accepted silently.
	if configuration.Username != "" {
		users, err := client.ListUsers(ctx)
		if err != nil {
			return fmt.Errorf("zenduty user lookup failed: %w", err)
		}
		for _, u := range users {
			if strings.EqualFold(u.User.Email, configuration.Username) {
				return nil
			}
		}
		return fmt.Errorf("zenduty user '%s' not found in this account", configuration.Username)
	}
	return nil
}

func quickValidateFreshdesk(ctx context.Context, configuration models.TicketConfigurations) error {
	return tools.QuickValidateFreshdesk(ctx, configuration)
}

// PopulateMetadataAsync fetches full metadata in the background and updates the DB.
// It runs detached from the HTTP request context with its own timeout.
func PopulateMetadataAsync(integrationID string, configuration models.TicketConfigurations) {
	go func() {
		defer func() {
			if r := recover(); r != nil {
				slog.Error("Panic in background metadata sync", "integration_id", integrationID, "tool", configuration.Tool, "panic", r)
				_ = upsertConfigValue(integrationID, "metadata_sync_status", fmt.Sprintf("failed: panic: %v", r), false, configuration.CreatedBy)
			}
		}()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()

		slog.Info("Starting background metadata sync", "integration_id", integrationID, "tool", configuration.Tool)

		// Set status to syncing
		if err := upsertConfigValue(integrationID, "metadata_sync_status", "syncing", false, configuration.CreatedBy); err != nil {
			slog.Error("Failed to set metadata_sync_status to syncing", "integration_id", integrationID, "error", err)
			return
		}

		metadata, err := ValidateAndGetMetadataWithContext(ctx, configuration)
		if err != nil {
			slog.Error("Background metadata sync failed", "integration_id", integrationID, "tool", configuration.Tool, "error", err)
			_ = upsertConfigValue(integrationID, "metadata_sync_status", fmt.Sprintf("failed: %v", err), false, configuration.CreatedBy)
			return
		}

		if err := updateMetadataConfigValues(integrationID, metadata, configuration.CreatedBy); err != nil {
			slog.Error("Failed to persist background metadata", "integration_id", integrationID, "error", err)
			_ = upsertConfigValue(integrationID, "metadata_sync_status", fmt.Sprintf("failed: %v", err), false, configuration.CreatedBy)
			return
		}

		_ = upsertConfigValue(integrationID, "metadata_sync_status", "synced", false, configuration.CreatedBy)
		slog.Info("Background metadata sync completed", "integration_id", integrationID, "tool", configuration.Tool)
		// The save already broadcast with empty projects; a cache filled in
		// between would keep them until expiry.
		NotifyIntegrationChanged(ctx, configuration.Tenant)
	}()
}

// upsertConfigValue upserts a single config value for an integration.
func upsertConfigValue(integrationID, name, value string, isEncrypted bool, createdBy *string) error {
	dbManager, err := database.GetDatabaseManager()
	if err != nil {
		return fmt.Errorf("failed to get database manager: %w", err)
	}
	_, err = dbManager.Exec(`
		INSERT INTO integration_config_values (
			id, integration_id, name, value, is_encrypted,
			created_at, updated_at, created_by, updated_by
		)
		VALUES (gen_random_uuid(), $1, $2, $3, $4, NOW(), NOW(), $5, $5)
		ON CONFLICT (integration_id, name)
		DO UPDATE SET value = EXCLUDED.value, is_encrypted = EXCLUDED.is_encrypted, updated_at = NOW(), updated_by = EXCLUDED.updated_by
	`, integrationID, name, value, isEncrypted, createdBy)
	if err != nil {
		return fmt.Errorf("failed to upsert config value %s: %w", name, err)
	}
	return nil
}

// updateMetadataConfigValues persists projects, priorities, users, and last_connected from metadata.
func updateMetadataConfigValues(integrationID string, metadata []map[string]interface{}, createdBy *string) error {
	var projects []models.Project
	var priorities []models.Priority
	var users interface{}

	for _, entry := range metadata {
		if v, ok := entry["projects"].([]models.Project); ok {
			projects = v
		}
		if v, ok := entry["priorities"].([]models.Priority); ok {
			priorities = v
		}
		if v, ok := entry["users"]; ok {
			users = v
		}
	}

	projectsJSON, err := json.Marshal(projects)
	if err != nil {
		return fmt.Errorf("failed to marshal projects: %w", err)
	}
	prioritiesJSON, err := json.Marshal(priorities)
	if err != nil {
		return fmt.Errorf("failed to marshal priorities: %w", err)
	}
	usersJSON, err := json.Marshal(users)
	if err != nil {
		return fmt.Errorf("failed to marshal users: %w", err)
	}
	lastConnected := time.Now().Format(time.RFC3339)

	configEntries := map[string]string{
		"projects":       string(projectsJSON),
		"priorities":     string(prioritiesJSON),
		"users":          string(usersJSON),
		"last_connected": lastConnected,
	}

	for name, value := range configEntries {
		if err := upsertConfigValue(integrationID, name, value, false, createdBy); err != nil {
			return err
		}
	}

	// Metadata just changed (save, test, or the bi-hourly sync), so any cached
	// create-meta for this integration is potentially stale — drop it now rather
	// than waiting out the TTL. Next request re-warms from fresh data.
	invalidateCreateMetaCache(integrationID)
	return nil
}

// listJiraProjects returns every project the credential can browse. Cloud
// pages them through project/search; Server/Data Center returns the whole
// list from project in one response and ignores paging parameters.
func listJiraProjects(client *jira.Client) ([]models.Project, error) {
	cloud, err := clients.IsJiraCloud(client)
	if err != nil {
		return nil, fmt.Errorf("detecting Jira deployment: %w", err)
	}

	var raw []jira.Project
	if cloud {
		const (
			pageSize = 50
			maxPages = 200
		)
		for startAt, page := 0, 0; page < maxPages; page++ {
			req, err := client.NewRequest("GET", fmt.Sprintf("rest/api/2/project/search?startAt=%d&maxResults=%d", startAt, pageSize), nil)
			if err != nil {
				return nil, err
			}
			var result struct {
				Values []jira.Project `json:"values"`
				IsLast bool           `json:"isLast"`
			}
			if _, err := client.Do(req, &result); err != nil {
				return nil, err
			}
			raw = append(raw, result.Values...)
			if result.IsLast || len(result.Values) == 0 {
				break
			}
			startAt += len(result.Values)
		}
	} else {
		req, err := client.NewRequest("GET", "rest/api/2/project", nil)
		if err != nil {
			return nil, err
		}
		if _, err := client.Do(req, &raw); err != nil {
			return nil, err
		}
	}

	projects := make([]models.Project, 0, len(raw))
	for _, p := range raw {
		projects = append(projects, models.Project{Name: p.Name, Key: p.Key})
	}
	return projects, nil
}

func validateJiraConfigurationAndReturnMetadata(_ context.Context, configuration models.TicketConfigurations) ([]map[string]interface{}, error) {
	client, err := clients.CreateJiraClient(configuration.AuthType, configuration.Username, configuration.Password, configuration.URL)
	if err != nil {
		slog.Warn("Jira client creation failed", "error", err)
		return nil, err
	}

	// Data Center serves an unknown PAT as an anonymous user instead of refusing it,
	// so the reads below would succeed and store only what anonymous users can see.
	// myself is the call that needs an identity. Basic credentials are refused by
	// the reads themselves.
	if clients.IsJiraDataCenterPAT(configuration.AuthType) {
		req, err := client.NewRequest("GET", "rest/api/2/myself", nil)
		if err != nil {
			return nil, err
		}
		var me struct{}
		resp, err := client.Do(req, &me)
		if err != nil {
			if resp != nil {
				_ = resp.Body.Close()
			}
			slog.Warn("Jira identity check failed", "error", err)
			return nil, fmt.Errorf("jira auth failed: %w", err)
		}
	}

	projects, err := listJiraProjects(client)
	if err != nil {
		slog.Warn("Failed to fetch Jira projects", "error", err)
		return nil, err
	}

	priorities := make([]models.Priority, 0)
	priorityList, _, err := client.Priority.GetList()
	if err != nil {
		slog.Warn("Failed to fetch Jira priorities", "error", err)
		return nil, err
	}
	for _, p := range priorityList {
		priorities = append(priorities, models.Priority{Name: p.Name, ID: p.ID})
	}

	return []map[string]interface{}{
		{"projects": projects},
		{"priorities": priorities},
	}, nil
}

func validateGithubConfigurationAndReturnMetadata(ctx context.Context, configuration models.TicketConfigurations) ([]map[string]interface{}, error) {
	var client *github.Client
	var err error

	if configuration.AuthType != "application" {
		client, err = clients.CreateGithubClient(configuration.Password, configuration.URL)
		if err != nil {
			return nil, err
		}
	} else {
		installationIDStr := configuration.Password
		installationID, err := strconv.ParseInt(installationIDStr, 10, 64)
		if err != nil {
			return nil, err
		}
		client, err = clients.CreateGithubClientWithInstallationToken(ctx, clients.GithubApp{URL: configuration.URL, ID: configuration.AppID, PrivateKeyPEM: configuration.PrivateKey}, installationID)
		if err != nil {
			return nil, err
		}
	}

	var repositories []*github.Repository
	if configuration.AuthType != "application" {
		var user *github.User
		user, _, err = client.Users.Get(ctx, configuration.Username)
		if err != nil || user.Login == nil || configuration.Username != *user.Login {
			return nil, fmt.Errorf("github auth failed for user %s: %w", configuration.Username, err)
		}

		opts := &github.RepositoryListByAuthenticatedUserOptions{
			ListOptions: github.ListOptions{PerPage: 100},
		}
		for {
			repos, resp, err := client.Repositories.ListByAuthenticatedUser(ctx, opts)
			if err != nil {
				slog.Error("Failed to fetch GitHub repositories", "error", err)
				return nil, err
			}
			repositories = append(repositories, repos...)

			if resp.NextPage == 0 {
				break
			}
			opts.Page = resp.NextPage
		}
	} else {
		opts := &github.RepositoryListByOrgOptions{
			ListOptions: github.ListOptions{PerPage: 100},
		}
		for {
			repos, resp, err := client.Repositories.ListByOrg(ctx, configuration.Username, opts)
			if err != nil {
				slog.Error("Failed to fetch GitHub repositories", "error", err)
				return nil, err
			}
			repositories = append(repositories, repos...)

			if resp.NextPage == 0 {
				break
			}
			opts.Page = resp.NextPage
		}
	}

	var projects []models.Project
	var users []map[string]interface{}

	for _, repo := range repositories {
		if repo.HasProjects != nil && *repo.HasProjects {
			var repoUsers []string
			usersUnreadable := false

			// A token that can't read a repository's collaborators is refused on the
			// first page, and that repository is stored with no users, marked
			// users_unreadable so api-server's identity sync doesn't read the empty
			// list as everyone having left it. Any other failure is returned: the
			// caller saves what this function returns, so a partial list would
			// replace the stored users.
			collabOpts := &github.ListCollaboratorsOptions{
				ListOptions: github.ListOptions{PerPage: 100},
			}
			for {
				collabs, resp, err := client.Repositories.ListCollaborators(ctx, *repo.Owner.Login, *repo.Name, collabOpts)
				if err != nil {
					if ctx.Err() != nil {
						return nil, ctx.Err()
					}
					if collabOpts.Page <= 1 && isGithubNoAccess(err) {
						slog.Debug("Skipping GitHub collaborators, token lacks permission", "repo", *repo.Name, "error", err)
						usersUnreadable = true
						break
					}
					slog.Warn("Failed to fetch GitHub collaborators", "repo", *repo.Name, "error", err)
					return nil, fmt.Errorf("%w for %s: %w", errGithubCollaborators, *repo.FullName, err)
				}
				for _, u := range collabs {
					if u.Login != nil {
						repoUsers = append(repoUsers, *u.Login)
					}
				}

				if resp.NextPage == 0 {
					break
				}
				collabOpts.Page = resp.NextPage
			}

			entry := map[string]interface{}{
				"repository": *repo.FullName,
				"users":      repoUsers,
			}
			if usersUnreadable {
				entry["users_unreadable"] = true
			}
			users = append(users, entry)
			projects = append(projects, models.Project{Name: *repo.Name, Key: *repo.FullName})
		}
	}

	return []map[string]interface{}{
		{"projects": projects},
		{"users": users},
	}, nil
}

// errGithubCollaborators marks a failed collaborator read. The repository list
// has just accepted the credentials, so isAuthFailure never counts it.
var errGithubCollaborators = errors.New("github collaborator fetch failed")

// isGithubNoAccess reports a plain 403 or 404 from the GitHub API. A token without
// push access gets 403 from github.com, though the docs for listing collaborators
// list only 404. Rate-limit 403s are returned as their own error types by go-github
// and are not matched.
func isGithubNoAccess(err error) bool {
	var errResp *github.ErrorResponse
	if !errors.As(err, &errResp) || errResp.Response == nil {
		return false
	}
	return errResp.Response.StatusCode == http.StatusForbidden || errResp.Response.StatusCode == http.StatusNotFound
}

func validateServiceNowConfigurationAndReturnMetadata(ctx context.Context, configuration models.TicketConfigurations) ([]map[string]interface{}, error) {
	cred := credentials.NewBasicProvider(configuration.Username, configuration.Password)
	baseURL := utils.NormalizeServiceNowBaseURL(configuration.URL)
	client, err := servicenowsdkgo.NewServiceNowServiceClient(
		servicenowsdkgo.WithAuthenticationProvider(cred),
		servicenowsdkgo.WithURL(baseURL),
	)
	if err != nil {
		slog.Error("ServiceNow client creation failed", "error", err)
		return nil, err
	}

	tableBuilder := tableapi.NewDefaultTableRequestBuilder2Internal(map[string]string{
		"baseurl": baseURL,
		"table":   "incident",
	}, client.GetRequestAdapter())

	getConfig := &tableapi.TableRequestBuilder2GetRequestConfiguration{
		QueryParameters: &tableapi.TableRequestBuilder2GetQueryParameters{Limit: 1},
	}
	if _, err := tableBuilder.Get(ctx, getConfig); err != nil {
		interpretedErr := interpretServiceNowError(err)
		slog.Error("Failed to query ServiceNow table", "error", interpretedErr)
		return nil, interpretedErr
	}

	return []map[string]interface{}{
		{"projects": []models.Project{{Name: "Incident", Key: "incident"}}},
		{"priorities": []models.Priority{}},
	}, nil
}

func validatePagerDutyConfigurationAndReturnMetadata(ctx context.Context, configuration models.TicketConfigurations) ([]map[string]interface{}, error) {
	client := clients.CreatePagerdutyClientWithURL(configuration.Password, configuration.URL)

	services, err := tools.ListPagerDutyServices(ctx, client)
	if err != nil {
		slog.Error("Failed to fetch PagerDuty services", "error", err)
		return nil, err
	}

	var projects []models.Project
	for _, s := range services {
		projects = append(projects, models.Project{Name: s.Name, Key: s.ID})
	}

	return []map[string]interface{}{
		{"projects": projects},
		{"priorities": []models.Priority{}},
	}, nil
}

func validateZenDutyConfigurationAndReturnMetadata(ctx context.Context, configuration models.TicketConfigurations) ([]map[string]interface{}, error) {
	client := clients.CreateZenDutyClient(configuration.Password, configuration.URL)

	services, teams, err := client.ListAllServicesWithTeams(ctx)
	if err != nil {
		slog.Error("Failed to fetch ZenDuty services", "error", err)
		return nil, err
	}

	// Build projects list with team names for better identification
	var projects []models.Project
	for _, s := range services {
		// Format: "Service Name (Team Name)" for better UX
		displayName := fmt.Sprintf("%s (%s)", s.Name, s.TeamName)
		projects = append(projects, models.Project{Name: displayName, Key: s.UniqueID})
	}

	// ZenDuty urgency levels as priorities
	priorities := []models.Priority{
		{ID: "0", Name: "Low"},
		{ID: "1", Name: "Medium"},
		{ID: "2", Name: "High"},
	}

	// Store teams as users for reference
	var users []map[string]string
	for _, t := range teams {
		users = append(users, map[string]string{
			"id":   t.UniqueID,
			"name": t.Name,
		})
	}

	return []map[string]interface{}{
		{"projects": projects},
		{"priorities": priorities},
		{"users": users},
	}, nil
}

// validateFreshdeskConfigurationAndReturnMetadata validates Freshdesk credentials
// and returns the group list as projects (Project.Key is the numeric group_id)
// plus the four static Freshdesk priorities.
//
// Connectivity is validated with a ticket read (which a ticket-scoped key can do)
// so this is the authoritative validity gate — an invalid URL/key fails here and
// the caller (SyncConfigurations) correctly disables the integration. Listing
// groups is create-ticket metadata only and requires an admin-scoped key (a
// ticket-read-only key gets 403), so that 403 is treated as non-fatal: the
// integration stays enabled for read/RCA use with empty projects, instead of
// being disabled for lacking group permission. Any other group-list failure is
// returned, because storing empty projects would wipe a good list.
func validateFreshdeskConfigurationAndReturnMetadata(ctx context.Context, configuration models.TicketConfigurations) ([]map[string]interface{}, error) {
	if err := tools.QuickValidateFreshdesk(ctx, configuration); err != nil {
		return nil, err
	}

	projects, err := tools.FetchFreshdeskGroups(ctx, configuration)
	if errors.Is(err, tools.ErrFreshdeskForbidden) {
		slog.Warn("Freshdesk: could not list groups; create-ticket metadata unavailable, continuing with read-only capability", "error", err)
		projects = []models.Project{}
	} else if err != nil {
		return nil, err
	}

	priorities := []models.Priority{
		{ID: "1", Name: "Low"},
		{ID: "2", Name: "Medium"},
		{ID: "3", Name: "High"},
		{ID: "4", Name: "Urgent"},
	}

	return []map[string]interface{}{
		{"projects": projects},
		{"priorities": priorities},
	}, nil
}

func validateGitLabConfigurationAndReturnMetadata(ctx context.Context, configuration models.TicketConfigurations) ([]map[string]interface{}, error) {
	gitlabClient, err := clients.CreateGitLabClient(configuration.Password, configuration.URL)
	if err != nil {
		slog.Error("GitLab client creation failed", "error", err)
		return nil, err
	}

	// List accessible projects with pagination
	var projects []models.Project
	opts := &gitlab.ListProjectsOptions{
		ListOptions: gitlab.ListOptions{PerPage: 100},
		Membership:  gitlab.Ptr(true), // Only projects user has access to
	}

	for {
		projectPage, resp, err := gitlabClient.Projects.ListProjects(opts, gitlab.WithContext(ctx))
		if err != nil {
			slog.Error("Failed to fetch GitLab projects", "error", err)
			return nil, fmt.Errorf("GitLab failed to list projects (URL: %s): %w", configuration.URL, err)
		}

		for _, p := range projectPage {
			projects = append(projects, models.Project{
				Name: p.NameWithNamespace,
				Key:  p.PathWithNamespace, // Use path for identification (e.g., "group/project")
			})
		}

		if resp.NextPage == 0 {
			break
		}
		opts.Page = resp.NextPage
	}

	return []map[string]interface{}{
		{"projects": projects},
		{"priorities": []models.Priority{}}, // GitLab doesn't have Jira-style priorities
	}, nil
}

func SaveTicketConfiguration(config models.TicketConfigurations, metadata []map[string]interface{}) (models.TicketIntegrationCreateResponse, error) {
	var response models.TicketIntegrationCreateResponse

	// Reserved config keys that cannot be overwritten via config_values
	// These are system-managed and may contain sensitive/encrypted data
	reservedConfigKeys := map[string]bool{
		"url":                  true,
		"username":             true,
		"password":             true,
		"auth_type":            true,
		"projects":             true,
		"priorities":           true,
		"users":                true,
		"last_connected":       true,
		"metadata_sync_status": true,
		authFailedAtKey:        true,
		"app_id":               true,
		"private_key":          true,
	}

	var (
		projects   []models.Project
		priorities []models.Priority
		users      interface{}
	)

	// Parse metadata
	for _, entry := range metadata {
		if v, ok := entry["projects"].([]models.Project); ok {
			projects = v
		} else if entry["projects"] != nil {
			return response, fmt.Errorf("invalid type for 'projects': expected []Project, got %T", entry["projects"])
		}
		if v, ok := entry["priorities"].([]models.Priority); ok {
			priorities = v
		} else if entry["priorities"] != nil {
			return response, fmt.Errorf("invalid type for 'priorities': expected []Priority, got %T", entry["priorities"])
		}
		if v, ok := entry["users"]; ok {
			users = v
		}
	}

	// Encrypt password for storage
	encryptedPassword := config.Password
	if config.Password != "" {
		encrypted, err := common.Encrypt(config.Password)
		if err != nil {
			return response, fmt.Errorf("encrypt password: %w", err)
		}
		encryptedPassword = encrypted
	}
	// The App private key signs tokens for the customer's org: stored encrypted,
	// and an empty one on edit keeps the stored key (empty values are skipped).
	encryptedAppKey := ""
	if config.PrivateKey != "" {
		encrypted, err := common.Encrypt(config.PrivateKey)
		if err != nil {
			return response, fmt.Errorf("encrypt app private key: %w", err)
		}
		encryptedAppKey = encrypted
	}

	// Get database manager
	dbManager, err := database.GetDatabaseManager()
	if err != nil {
		return response, fmt.Errorf("failed to get database manager: %w", err)
	}

	// Prepare config values
	projectsJson, err := json.Marshal(projects)
	if err != nil {
		return response, fmt.Errorf("failed to marshal projects: %w", err)
	}
	prioritiesJson, err := json.Marshal(priorities)
	if err != nil {
		return response, fmt.Errorf("failed to marshal priorities: %w", err)
	}
	usersJson, err := json.Marshal(users)
	if err != nil {
		return response, fmt.Errorf("failed to marshal users: %w", err)
	}
	now := time.Now()

	var integrationID string
	var foundExisting bool

	// Check if integration exists by ID, belongs to current tenant and is this ticket tool,
	// so the id of any other integration type can't be updated through this path
	if config.ID != "" && config.Tenant != "" {
		var count int
		err := dbManager.Get(&count, `SELECT COUNT(*) FROM integrations WHERE id = $1 AND tenant_id = $2 AND type = $3`, config.ID, config.Tenant, config.Tool)
		if err == nil && count > 0 {
			integrationID = config.ID
			foundExisting = true
		}
	}

	// If not found by ID, check by tenant and name
	if !foundExisting && config.Tenant != "" && config.Name != "" {
		err := dbManager.Get(&integrationID, `
			SELECT id FROM integrations
			WHERE tenant_id = $1 AND name = $2 AND type = $3
			LIMIT 1
		`, config.Tenant, config.Name, config.Tool)
		if err == nil {
			foundExisting = true
			slog.Info("Found existing configuration by tenant and name, will update",
				"tenant", config.Tenant, "name", config.Name, "id", integrationID)
		}
	}

	// Set default URL for GitHub if not provided
	if config.Tool == "github" && config.URL == "" {
		config.URL = "https://api.github.com"
	}

	// If existing configuration found, update it
	if foundExisting {
		// Update integration metadata (include tenant_id check for defense in depth)
		_, err := dbManager.Exec(`
			UPDATE integrations
			SET name = $1, status = $2, updated_at = NOW(), updated_by = $3
			WHERE id = $4 AND tenant_id = $5
		`, config.Name, "enabled", config.CreatedBy, integrationID, config.Tenant)
		if err != nil {
			if dupErr := duplicateNameError(err, config.Name, config.Tool); dupErr != nil {
				return response, dupErr
			}
			return response, fmt.Errorf("failed to update integration: %w", err)
		}

		// Upsert config values
		configValues := map[string]configValue{
			"url":            {config.URL, false},
			"username":       {config.Username, false},
			"password":       {encryptedPassword, true},
			"auth_type":      {config.AuthType, false},
			"projects":       {string(projectsJson), false},
			"priorities":     {string(prioritiesJson), false},
			"users":          {string(usersJson), false},
			"last_connected": {now.Format(time.RFC3339), false},
			"app_id":         {config.AppID, false},
			"private_key":    {encryptedAppKey, true},
		}

		for name, cv := range valuesToUpdate(configValues) {
			_, err := dbManager.Exec(`
				INSERT INTO integration_config_values (
					id, integration_id, name, value, is_encrypted,
					created_at, updated_at, created_by, updated_by
				)
				VALUES (gen_random_uuid(), $1, $2, $3, $4, NOW(), NOW(), $5, $5)
				ON CONFLICT (integration_id, name)
				DO UPDATE SET value = EXCLUDED.value, is_encrypted = EXCLUDED.is_encrypted,
					updated_at = NOW(), updated_by = EXCLUDED.updated_by
			`, integrationID, name, cv.value, cv.isEncrypted, config.CreatedBy)
			if err != nil {
				return response, fmt.Errorf("failed to upsert config value %s: %w", name, err)
			}
		}

		// Save additional config values from request (skip reserved keys to prevent security bypass)
		for _, cv := range config.ConfigValues {
			if cv.Name == "" || cv.Value == "" {
				continue
			}
			// Prevent overwriting reserved/sensitive config keys
			if reservedConfigKeys[cv.Name] {
				slog.Warn("Attempted to set reserved config key via config_values, skipping",
					"key", cv.Name, "integration_id", integrationID)
				continue
			}
			_, err := dbManager.Exec(`
				INSERT INTO integration_config_values (
					id, integration_id, name, value, is_encrypted,
					created_at, updated_at, created_by, updated_by
				)
				VALUES (gen_random_uuid(), $1, $2, $3, false, NOW(), NOW(), $4, $4)
				ON CONFLICT (integration_id, name)
				DO UPDATE SET value = EXCLUDED.value, is_encrypted = EXCLUDED.is_encrypted, updated_at = NOW(), updated_by = EXCLUDED.updated_by
			`, integrationID, cv.Name, cv.Value, config.CreatedBy)
			if err != nil {
				return response, fmt.Errorf("failed to save additional config value %s: %w", cv.Name, err)
			}
		}

		response.ID = integrationID
		return response, nil
	}

	// No existing configuration found, insert new one
	if config.AuthType == "" {
		config.AuthType = "token"
	}

	// Insert integration
	err = dbManager.Get(&integrationID, `
		INSERT INTO integrations (
			id, tenant_id, type, source, name, status,
			created_at, updated_at, created_by, updated_by, labels
		)
		VALUES (gen_random_uuid(), $1, $2, $3, $4, $5, NOW(), NOW(), $6, $6, '{}'::json)
		RETURNING id
	`, config.Tenant, config.Tool, "user", config.Name, "enabled", config.CreatedBy)
	if err != nil {
		if dupErr := duplicateNameError(err, config.Name, config.Tool); dupErr != nil {
			return response, dupErr
		}
		slog.Error("Failed to insert integration", "error", err)
		return response, err
	}

	// Insert config values
	configValues := map[string]struct {
		value       string
		isEncrypted bool
	}{
		"url":            {config.URL, false},
		"username":       {config.Username, false},
		"password":       {encryptedPassword, true},
		"auth_type":      {config.AuthType, false},
		"projects":       {string(projectsJson), false},
		"priorities":     {string(prioritiesJson), false},
		"users":          {string(usersJson), false},
		"last_connected": {now.Format(time.RFC3339), false},
		"app_id":         {config.AppID, false},
		"private_key":    {encryptedAppKey, true},
	}

	for name, cv := range configValues {
		if cv.value == "" && name != "password" {
			continue
		}
		_, err := dbManager.Exec(`
			INSERT INTO integration_config_values (
				id, integration_id, name, value, is_encrypted,
				created_at, updated_at, created_by, updated_by
			)
			VALUES (gen_random_uuid(), $1, $2, $3, $4, NOW(), NOW(), $5, $5)
		`, integrationID, name, cv.value, cv.isEncrypted, config.CreatedBy)
		if err != nil {
			return response, fmt.Errorf("failed to insert config value %s: %w", name, err)
		}
	}

	// Save additional config values from request (skip reserved keys to prevent security bypass)
	for _, cv := range config.ConfigValues {
		if cv.Name == "" || cv.Value == "" {
			continue
		}
		// Prevent overwriting reserved/sensitive config keys
		if reservedConfigKeys[cv.Name] {
			slog.Warn("Attempted to set reserved config key via config_values, skipping",
				"key", cv.Name, "integration_id", integrationID)
			continue
		}
		_, err := dbManager.Exec(`
			INSERT INTO integration_config_values (
				id, integration_id, name, value, is_encrypted,
				created_at, updated_at, created_by, updated_by
			)
			VALUES (gen_random_uuid(), $1, $2, $3, false, NOW(), NOW(), $4, $4)
		`, integrationID, cv.Name, cv.Value, config.CreatedBy)
		if err != nil {
			return response, fmt.Errorf("failed to save additional config value %s: %w", cv.Name, err)
		}
	}

	response.ID = integrationID
	return response, nil
}

// TestConnection validates an existing ticketing integration by re-running the platform-specific
// connection check. It fetches stored credentials from the DB and attempts to authenticate
// against the external platform API. On success, it also persists the refreshed metadata.
func TestConnection(ctx *gin.Context, integrationID, tenantID string) models.TestConnectionResponse {
	config, err := fetchToolConfigurationForTenant(integrationID, tenantID)
	if err != nil {
		slog.Error("Test connection: failed to fetch configuration", "integration_id", integrationID, "error", err)
		return models.TestConnectionResponse{
			Success: false,
			Tool:    "",
			Error:   fmt.Sprintf("Failed to fetch integration configuration: %v", err),
		}
	}

	if config.Status != "enabled" {
		return models.TestConnectionResponse{
			Success: false,
			Tool:    config.Tool,
			Error:   "Integration is disabled",
		}
	}

	metadata, err := ValidateAndGetMetadata(ctx, config)
	if err != nil {
		slog.Warn("Test connection: validation failed", "integration_id", integrationID, "tool", config.Tool, "error", err)
		return models.TestConnectionResponse{
			Success: false,
			Tool:    config.Tool,
			Error:   fmt.Sprintf("Connection failed: %v", err),
		}
	}

	// Persist refreshed metadata to DB
	if err := updateMetadataConfigValues(integrationID, metadata, config.CreatedBy); err != nil {
		slog.Error("Test connection: failed to persist refreshed metadata", "integration_id", integrationID, "error", err)
	}

	// Count projects from metadata
	projectsCount := 0
	for _, entry := range metadata {
		if projects, ok := entry["projects"].([]models.Project); ok {
			projectsCount = len(projects)
		}
	}

	return models.TestConnectionResponse{
		Success:       true,
		Message:       fmt.Sprintf("Successfully connected to %s", config.Tool),
		Tool:          config.Tool,
		ProjectsCount: projectsCount,
	}
}

func FetchActiveIssueTemplates(ctx *gin.Context, request models.IssueTemplateMetaRequest) (interface{}, error) {
	tenantID := request.SessionVariables.UserTenantID
	if tenantID == "" {
		return nil, fmt.Errorf("tenant id missing from request")
	}
	config, err := fetchToolConfigurationForTenant(request.Input.IntegrationId, tenantID)
	if err != nil {
		slog.Error("Unable to fetch configuration", "id", request.Input.IntegrationId, "tenant", tenantID, "error", err)
		return nil, err
	}

	return fetchCreateMetaCached(ctx, config, request.Input.ProjectKey)
}

func FetchTransitionMetadata(ctx *gin.Context, request models.IssueTemplateMetaRequest) (interface{}, error) {
	tenantID := request.SessionVariables.UserTenantID
	if tenantID == "" {
		return nil, fmt.Errorf("tenant id missing from request")
	}
	config, err := fetchToolConfigurationForTenant(request.Input.IntegrationId, tenantID)
	if err != nil {
		return nil, err
	}
	manager, ok := ticketmgr.GetTicketManager(config.Tool)
	if !ok {
		return nil, fmt.Errorf("ticket transitions not supported for tool %s (integration %s)", config.Tool, config.ID)
	}
	provider, ok := manager.(ticketmgr.TransitionMetadataProvider)
	if !ok {
		return map[string]interface{}{"data": []interface{}{}}, nil
	}
	return provider.GetTransitionMeta(ctx, config, request.Input.ProjectKey)
}

// fetchCreateMetaCached returns the create-meta for (integration, project), serving
// from Redis/in-memory cache on a hit and falling through to a live per-tool fetch on
// a miss (then best-effort caching the result). The cache degrades gracefully: a miss
// or any cache error simply triggers the live path. All six tools are reached through
// the registry, so adding a tool needs no change here.
func fetchCreateMetaCached(ctx *gin.Context, config models.TicketConfigurations, projectKey string) (interface{}, error) {
	// Use the request context so a cache op is cancelled if the client disconnects.
	reqCtx := context.Background()
	if ctx != nil && ctx.Request != nil {
		reqCtx = ctx.Request.Context()
	}

	key := config.ID + ":" + projectKey
	if blob, ok := cache.Get(reqCtx, createMetaNamespace, key); ok {
		var cached interface{}
		if err := json.Unmarshal(blob, &cached); err == nil {
			return cached, nil
		}
		// Corrupted / schema-drifted entry: drop it so the cache self-heals.
		_ = cache.Delete(reqCtx, createMetaNamespace, key)
	}

	mgr, ok := ticketmgr.GetTicketManager(config.Tool)
	if !ok {
		return nil, fmt.Errorf("issue templates not supported for tool %s (integration %s)", config.Tool, config.ID)
	}
	meta, err := mgr.GetCreateMeta(ctx, config, projectKey)
	if err != nil {
		return nil, err
	}

	if blob, mErr := json.Marshal(meta); mErr == nil {
		ttl := time.Duration(common.Config.CacheExpirationMinutes) * time.Minute
		if sErr := cache.Set(reqCtx, createMetaNamespace, key, blob, ttl, config.ID); sErr != nil {
			slog.Warn("create-meta cache set failed", "error", sErr, "integration", config.ID, "project", projectKey)
		}
	}
	return meta, nil
}

// invalidateCreateMetaCache drops all cached create-meta for an integration. Called on
// integration save/test and the bi-hourly sync (often a background goroutine, so it uses
// a detached context — invalidation should complete regardless of any request).
func invalidateCreateMetaCache(integrationID string) {
	if err := cache.DeleteByIntegration(context.Background(), createMetaNamespace, integrationID); err != nil {
		slog.Warn("create-meta cache invalidation failed", "error", err, "integration", integrationID)
	}
}

func QueryIssueFieldDetails(ctx *gin.Context, request models.FieldValuesRequest) (interface{}, error) {
	tenantID := request.SessionVariables.UserTenantID
	if tenantID == "" {
		return nil, fmt.Errorf("tenant id missing from request")
	}
	config, err := fetchToolConfigurationForTenant(request.Input.IntegrationId, tenantID)
	if err != nil {
		slog.Error("Unable to fetch configuration", "id", request.Input.IntegrationId, "tenant", tenantID, "error", err)
		return nil, err
	}

	switch config.Tool {
	case "jira":
		return tools.QueryIssueFieldDetails(ctx, config, request)
	default:
		return nil, fmt.Errorf("field details query not supported for tool %s (integration %s)", config.Tool, config.ID)
	}
}
