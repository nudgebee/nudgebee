package core

import (
	"testing"

	"nudgebee/llm/security"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

// Ticket-source integrations (GitHub, Jira, ...) carry their integration id
// on the config itself, as the other integration sources do: a conversation
// records which integration a call used from ToolConfig.Id.
func TestListToolConfigs_TicketIntegrationsCarryTheirId(t *testing.T) {
	ctx := security.NewRequestContextForTenantAdmin("ticket-id-tenant")

	t.Run("one integration type", func(t *testing.T) {
		mock := registerMockMetastore(t)
		mock.ExpectQuery(`AND i.type = \$2`).WithArgs("ticket-id-acct-1", "github").
			WillReturnRows(sqlmock.NewRows([]string{"id", "name", "username", "url", "password", "auth_type", "projects", "app_id", "private_key"}).
				AddRow("int-gh", "nudgebee", "u", "https://github.com", nil, "token", "", nil, nil))
		tool := schemaTool{fakeNBTool: fakeNBTool{name: "ticket_id_test_github"}, schema: ToolConfigSchema{ConfigSource: ToolConfigSourceTicket, ConfigType: "github"}}

		configs, err := ListToolConfigs(ctx, "ticket-id-acct-1", tool)
		require.NoError(t, err)
		require.Len(t, configs, 1)
		require.Equal(t, "int-gh", configs[0].Id)
	})

	t.Run("all ticket integrations", func(t *testing.T) {
		mock := registerMockMetastore(t)
		mock.ExpectQuery(`AND i.type IN \(`).WithArgs("ticket-id-acct-2").
			WillReturnRows(sqlmock.NewRows([]string{"id", "name", "type", "username", "url", "password", "auth_type", "projects", "app_id", "private_key"}).
				AddRow("int-jira", "jira-main", "jira", "u", "https://jira.example.com", nil, "basic", "", nil, nil))
		tool := schemaTool{fakeNBTool: fakeNBTool{name: "ticket_id_test_all"}, schema: ToolConfigSchema{ConfigSource: ToolConfigSourceTicketAll}}

		configs, err := ListToolConfigs(ctx, "ticket-id-acct-2", tool)
		require.NoError(t, err)
		require.Len(t, configs, 1)
		require.Equal(t, "int-jira", configs[0].Id)
	})
}
