package integrations

import (
	"context"
	"fmt"

	"nudgebee/services/integrations/core"
	"nudgebee/services/security"

	"github.com/PagerDuty/go-pagerduty"
)

const (
	PagerDutyConfigUrl           = "url"
	PagerDutyConfigUsername      = "username"
	PagerDutyConfigPassword      = "password" // API key stored as password
	PagerDutyConfigAuthType      = "auth_type"
	PagerDutyConfigProjects      = "projects" // Services
	PagerDutyConfigLastConnected = "last_connected"
	PagerDutyConfigAllowComments = "allow_comments"
)

func init() {
	core.RegisterIntegration(PagerDuty{})
}

const IntegrationPagerDuty = "pagerduty"

type PagerDuty struct{}

func (p PagerDuty) Name() string {
	return IntegrationPagerDuty
}

func (p PagerDuty) Category() core.IntegrationCategory {
	return core.IntegrationCategoryTicketing
}

func (p PagerDuty) ConfigSchema() core.IntegrationSchema {
	return core.IntegrationSchema{
		Type:     core.ToolSchemaTypeObject,
		Required: []string{core.IntegrationConfigName, PagerDutyConfigPassword},
		Properties: map[string]core.IntegrationSchemaProperty{
			core.IntegrationConfigName: {
				Type:             core.ToolSchemaTypeString,
				Description:      "A unique name to identify this PagerDuty account configuration",
				Default:          "",
				AutoGenerateFunc: "",
				Priority:         100,
			},
			PagerDutyConfigUrl: {
				Type:        core.ToolSchemaTypeString,
				Description: "PagerDuty instance URL (e.g., api.pagerduty.com)",
				Priority:    99,
				Default:     "api.pagerduty.com",
				AllowEdit:   false,
			},
			PagerDutyConfigUsername: {
				Type:        core.ToolSchemaTypeString,
				Description: "PagerDuty username or email",
				Priority:    98,
			},
			PagerDutyConfigPassword: {
				Type:        core.ToolSchemaTypeString,
				Description: "PagerDuty API key",
				IsEncrypted: true,
				Priority:    97,
			},
			PagerDutyConfigAuthType: {
				Type:        core.ToolSchemaTypeString,
				Description: "Authentication type (token or application)",
				Default:     "token",
				Hidden:      true,
			},
			PagerDutyConfigProjects: {
				Type:        core.ToolSchemaTypeString,
				Description: "JSON array of PagerDuty services",
				Hidden:      true,
			},
			PagerDutyConfigLastConnected: {
				Type:        core.ToolSchemaTypeString,
				Description: "Last sync timestamp",
				Hidden:      true,
			},
			PagerDutyConfigAllowComments: {
				Type:        core.ToolSchemaTypeBoolean,
				Description: "Allow Comments",
				Priority:    96,
			},
		},
	}
}

func (p PagerDuty) ValidateConfig(ctx *security.SecurityContext, values []core.IntegrationConfigValue, accountId string) []error {
	apiKey := ""

	// Extract config values
	for _, config := range values {
		if config.Name == PagerDutyConfigPassword {
			apiKey = config.Value
		}
	}

	// Validate required fields
	if apiKey == "" {
		return []error{fmt.Errorf("pagerduty api key is required")}
	}

	// Create PagerDuty client and test connection
	client := pagerduty.NewClient(apiKey)

	// Test by listing services (limit to 1 for validation)
	_, err := client.ListServicesWithContext(context.Background(), pagerduty.ListServiceOptions{
		Limit: 1,
	})
	if err != nil {
		return []error{fmt.Errorf("pagerduty authentication failed: %w", err)}
	}

	return nil
}

// ListUsers enumerates PagerDuty users (email + name). Implements core.UserLister.
func (p PagerDuty) ListUsers(ctx context.Context, values []core.IntegrationConfigValue) ([]core.ExternalUser, error) {
	apiKey := core.ConfigValue(values, PagerDutyConfigPassword)
	if apiKey == "" {
		return nil, fmt.Errorf("pagerduty: missing api key")
	}
	client := pagerduty.NewClient(apiKey)
	return listPagerDutyUsers(func(offset uint) (*pagerduty.ListUsersResponse, error) {
		return client.ListUsersWithContext(ctx, pagerduty.ListUsersOptions{Limit: pagerDutyUserPageSize, Offset: offset})
	})
}

// listPagerDutyUsers walks PagerDuty's offset pagination through fetchPage. It is
// split from ListUsers so the paging limits can be tested without the API.
func listPagerDutyUsers(fetchPage func(offset uint) (*pagerduty.ListUsersResponse, error)) ([]core.ExternalUser, error) {
	var out []core.ExternalUser
	var offset uint
	for {
		resp, err := fetchPage(offset)
		if err != nil {
			return out, fmt.Errorf("pagerduty: list users: %w", err)
		}
		for _, u := range resp.Users {
			out = append(out, core.ExternalUser{ID: u.ID, Username: u.Email, Email: u.Email, DisplayName: u.Name})
		}
		if !resp.More {
			break
		}
		offset += pagerDutyUserPageSize
		// PagerDuty answers 400 once offset+limit passes 10,000, which would fail the
		// whole sync, so stop before that request and keep what was read.
		if offset+pagerDutyUserPageSize > pagerDutyMaxRecords {
			return out, fmt.Errorf("pagerduty: stopped at the %d-record pagination limit: %w", pagerDutyMaxRecords, core.ErrIncompleteUserList)
		}
	}
	return out, nil
}

const (
	pagerDutyUserPageSize = 100
	// pagerDutyMaxRecords is the most records PagerDuty's offset pagination serves.
	pagerDutyMaxRecords = 10000
)
