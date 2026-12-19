package integrations

import (
	"context"
	"fmt"
	"net/http"
	neturl "net/url"
	"strings"
	"time"

	"github.com/andygrunwald/go-jira"
	"nudgebee/services/integrations/core"
	"nudgebee/services/security"
)

const (
	JiraConfigUrl           = "url"
	JiraConfigUsername      = "username"
	JiraConfigPassword      = "password"
	JiraConfigAuthType      = "auth_type"
	JiraConfigProjects      = "projects"
	JiraConfigPriorities    = "priorities"
	JiraConfigLastConnected = "last_connected"
)

// Jira auth types. Cloud and Server/Data Center username+password both use HTTP
// Basic; Data Center personal access tokens must be sent as a bearer token and
// are rejected with 401 over Basic. Existing integrations store "token" or have
// no auth_type row, and both keep resolving to Basic.
//
// ticket-server and llm-server build their own Jira clients from the same
// stored config, so a change here must be mirrored there.
const (
	JiraAuthToken         = "token"
	JiraAuthDataCenterPAT = "datacenter_pat"
)

func jiraIsDataCenterPAT(authType string) bool {
	return strings.TrimSpace(authType) == JiraAuthDataCenterPAT
}

func init() {
	core.RegisterIntegration(Jira{})
}

const IntegrationJira = "jira"

type Jira struct{}

func (j Jira) Name() string {
	return IntegrationJira
}

func (j Jira) Category() core.IntegrationCategory {
	return core.IntegrationCategoryTicketing
}

func (j Jira) ConfigSchema() core.IntegrationSchema {
	return core.IntegrationSchema{
		Type:     core.ToolSchemaTypeObject,
		Required: []string{JiraConfigUrl, JiraConfigPassword},
		Properties: map[string]core.IntegrationSchemaProperty{
			JiraConfigUrl: {
				Type:        core.ToolSchemaTypeString,
				Description: "Jira instance URL (e.g., company.atlassian.net)",
			},
			JiraConfigUsername: {
				Type:         core.ToolSchemaTypeString,
				Description:  "Jira username or email",
				ShowWhen:     map[string]any{JiraConfigAuthType: []any{JiraAuthToken}},
				RequiredWhen: map[string]any{JiraConfigAuthType: []any{JiraAuthToken}},
			},
			JiraConfigPassword: {
				Type:        core.ToolSchemaTypeString,
				Description: "API token, password, or Data Center personal access token — whichever the selected authentication method uses",
				IsEncrypted: true,
			},
			JiraConfigAuthType: {
				Type:        core.ToolSchemaTypeString,
				Description: "Authentication method: username + API token/password (Cloud or Data Center), or Data Center personal access token",
				Default:     JiraAuthToken,
				Enum:        []any{JiraAuthToken, JiraAuthDataCenterPAT},
			},
			JiraConfigProjects: {
				Type:        core.ToolSchemaTypeString,
				Description: "JSON array of Jira projects",
			},
			JiraConfigPriorities: {
				Type:        core.ToolSchemaTypeString,
				Description: "JSON array of Jira priorities",
			},
			JiraConfigLastConnected: {
				Type:        core.ToolSchemaTypeString,
				Description: "Last sync timestamp",
			},
		},
	}
}

func (j Jira) ValidateConfig(ctx *security.SecurityContext, values []core.IntegrationConfigValue, accountId string) []error {
	url := ""
	username := ""
	password := ""
	authType := ""

	// Extract config values
	for _, config := range values {
		switch config.Name {
		case JiraConfigUrl:
			url = config.Value
		case JiraConfigUsername:
			username = config.Value
		case JiraConfigPassword:
			password = config.Value
		case JiraConfigAuthType:
			authType = config.Value
		}
	}

	// Validate required fields
	if url == "" {
		return []error{fmt.Errorf("jira url is required")}
	}
	if username == "" && !jiraIsDataCenterPAT(authType) {
		return []error{fmt.Errorf("jira username is required")}
	}
	if password == "" {
		return []error{fmt.Errorf("jira password/token is required")}
	}
	if u, err := neturl.Parse(normalizeJiraURL(url)); err != nil || u.Host == "" {
		return []error{fmt.Errorf("jira url %q is not a valid address; use a host such as company.atlassian.net or jira.company.com/jira", url)}
	}

	// Test connection by creating client and fetching projects
	jiraClient, err := newJiraClient(url, authType, username, password, 15*time.Second)
	if err != nil {
		return []error{err}
	}

	// Try to fetch projects to validate credentials
	apiEndpoint := "rest/api/2/project?startAt=0&maxResults=1"
	req, err := jiraClient.NewRequest("GET", apiEndpoint, nil)
	if err != nil {
		return []error{fmt.Errorf("failed to create jira request: %w", err)}
	}

	var projects []jira.Project
	_, err = jiraClient.Do(req, &projects)
	if err != nil {
		return []error{fmt.Errorf("jira authentication failed: %w", err)}
	}

	return nil
}

const (
	jiraUserPageSize = 50
	jiraMaxPages     = 200 // safety cap → up to 10k users
)

// normalizeJiraURL turns the stored Jira "url" config value into a base URL. The
// value is whatever the tenant typed: a bare host, a host with a context path
// ("jira.company.com/jira"), or a full address with https:// or http://. A scheme
// is added only when none is present, so http:// instances keep working, and
// trailing slashes are dropped. Keep in step with ticket-server's NormalizeJiraURL
// and llm-server's sanitizeURL.
func normalizeJiraURL(raw string) string {
	raw = strings.TrimSpace(raw)
	lower := strings.ToLower(raw)
	if !strings.HasPrefix(lower, "http://") && !strings.HasPrefix(lower, "https://") {
		raw = "https://" + raw
	}
	u, err := neturl.Parse(raw)
	if err != nil {
		return strings.TrimRight(raw, "/")
	}
	return strings.TrimRight(u.String(), "/")
}

// newJiraClient builds a Jira client for the given instance with the supplied
// request timeout: bearer auth for Data Center personal access tokens, Basic
// otherwise. Shared by ValidateConfig and ListUsers so the client construction
// lives in one place.
func newJiraClient(url, authType, username, password string, timeout time.Duration) (*jira.Client, error) {
	var httpClient *http.Client
	if jiraIsDataCenterPAT(authType) {
		tp := jira.BearerAuthTransport{Token: password}
		httpClient = tp.Client()
	} else {
		tp := jira.BasicAuthTransport{Username: username, Password: password}
		httpClient = tp.Client()
	}
	httpClient.Timeout = timeout
	client, err := jira.NewClient(httpClient, normalizeJiraURL(url))
	if err != nil {
		return nil, fmt.Errorf("jira: failed to create client: %w", err)
	}
	return client, nil
}

// ListUsers enumerates Jira users for identity sync. Cloud serves the bulk
// users/search endpoint; Server/Data Center lacks it and instead matches every
// user through user/search with a wildcard username. Jira Cloud frequently
// omits emailAddress (GDPR), in which case the account is login-only
// (manual-map, like GitHub); Server/DC returns the email.
// Implements core.UserLister.
func (j Jira) ListUsers(ctx context.Context, values []core.IntegrationConfigValue) ([]core.ExternalUser, error) {
	url := core.ConfigValue(values, JiraConfigUrl)
	username := core.ConfigValue(values, JiraConfigUsername)
	password := core.ConfigValue(values, JiraConfigPassword)
	authType := core.ConfigValue(values, JiraConfigAuthType)
	if url == "" || password == "" || (username == "" && !jiraIsDataCenterPAT(authType)) {
		return nil, fmt.Errorf("jira: url, username and password/token are required")
	}

	jiraClient, err := newJiraClient(url, authType, username, password, 20*time.Second)
	if err != nil {
		return nil, err
	}

	cloud, err := jiraIsCloud(ctx, jiraClient)
	if err != nil {
		return nil, fmt.Errorf("jira: detect deployment: %w", err)
	}
	listPath := "rest/api/2/users/search?"
	if !cloud {
		listPath = "rest/api/2/user/search?username=.&"
	}

	var out []core.ExternalUser
	for page := 0; page < jiraMaxPages; page++ {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		endpoint := fmt.Sprintf("%sstartAt=%d&maxResults=%d", listPath, page*jiraUserPageSize, jiraUserPageSize)
		req, err := jiraClient.NewRequestWithContext(ctx, "GET", endpoint, nil)
		if err != nil {
			return nil, fmt.Errorf("jira: build request: %w", err)
		}
		var users []jira.User
		if _, err := jiraClient.Do(req, &users); err != nil {
			return nil, fmt.Errorf("jira: list users failed: %w", err)
		}
		if len(users) == 0 {
			return out, jiraListingEndErr(cloud)
		}
		for _, u := range users {
			if eu, ok := mapJiraUser(u); ok {
				out = append(out, eu)
			}
		}
		if len(users) < jiraUserPageSize {
			return out, jiraListingEndErr(cloud)
		}
	}
	return out, fmt.Errorf("jira: stopped at %d-page safety cap: %w", jiraMaxPages, core.ErrIncompleteUserList)
}

// jiraListingEndErr is what ListUsers returns once the user search runs out of
// results. On Cloud that is the end of the list. Server/Data Center's user/search
// stops at a fixed total and then returns empty pages — 100 users on Jira 10
// (JRASERVER-78660), 1000 before 8.6.1 (JRASERVER-65089) — which looks exactly like
// the end, so the list is never treated as complete there and nobody is pruned.
func jiraListingEndErr(cloud bool) error {
	if cloud {
		return nil
	}
	return fmt.Errorf("jira: server/data center user search may stop at a fixed total: %w", core.ErrIncompleteUserList)
}

// jiraIsCloud reports whether the instance is Jira Cloud rather than
// Server/Data Center, which expose different user endpoints.
func jiraIsCloud(ctx context.Context, jiraClient *jira.Client) (bool, error) {
	req, err := jiraClient.NewRequestWithContext(ctx, "GET", "rest/api/2/serverInfo", nil)
	if err != nil {
		return false, err
	}
	var info struct {
		DeploymentType string `json:"deploymentType"`
	}
	if _, err := jiraClient.Do(req, &info); err != nil {
		return false, err
	}
	return strings.EqualFold(info.DeploymentType, "Cloud"), nil
}

// mapJiraUser converts a Jira user to an ExternalUser, skipping app/bot accounts
// and deactivated users (the bulk users/search endpoint returns inactive users
// too) — consistent with the active-only filter the other integrations apply.
// ID prefers accountId (Cloud), falling back to name/key (Server). Email is often
// empty on Cloud → login-only. Pure (no I/O) for unit testing.
func mapJiraUser(u jira.User) (core.ExternalUser, bool) {
	if u.AccountType == "app" || !u.Active {
		return core.ExternalUser{}, false
	}
	id := u.AccountID
	if id == "" {
		id = u.Name
	}
	if id == "" {
		id = u.Key
	}
	if id == "" {
		return core.ExternalUser{}, false
	}
	username := u.Name
	if username == "" {
		username = u.AccountID
	}
	return core.ExternalUser{
		ID:          id,
		Username:    username,
		Email:       u.EmailAddress,
		DisplayName: u.DisplayName,
	}, true
}
