package core

import (
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nudgebee/llm/security"
	toolcore "nudgebee/llm/tools/core"
)

func TestValidateOrgAgentTools(t *testing.T) {
	const tenant = "00000000-0000-0000-0000-000000000001"
	visibilityRows := func(v ...string) *sqlmock.Rows {
		rows := sqlmock.NewRows([]string{"visibility"})
		for _, x := range v {
			rows.AddRow(x)
		}
		return rows
	}

	tests := []struct {
		name     string
		tool     string
		toolRows []string // visibilities of llm_tools rows with that name
		agentRow []string // visibilities of llm_agents rows with that name (queried only when no tool row)
		mcp      []string // the tenant's MCP integrations (queried only when neither table has the name)
		want     AgentPlannerType
		wantErr  string
	}{
		{name: "organisation tool", tool: "deploy-check", toolRows: []string{"organisation"}, want: AgentPlannerTypeReAct},
		{name: "tool of one account", tool: "deploy-check", toolRows: []string{"account"},
			wantErr: "deploy-check, which not every account can use; an organisation agent can use built-in, organisation-wide and MCP tools only"},
		{name: "tool of selected accounts", tool: "deploy-check", toolRows: []string{"selected_accounts"}, wantErr: "deploy-check, which not every account can use"},
		{name: "organisation agent as a tool", tool: "triage", agentRow: []string{"organisation"}, want: AgentPlannerTypeOrchestrating},
		{name: "agent of selected accounts", tool: "triage", agentRow: []string{"selected_accounts"}, wantErr: "triage, which not every account can use"},
		{name: "agent of one account", tool: "triage", agentRow: []string{"account"}, wantErr: "triage, which not every account can use"},
		{name: "unknown name without an account", tool: "nothing-here", mcp: []string{"GitHub Prod"}, wantErr: "nothing-here which does not exist"},
		{name: "MCP tool without an account", tool: "github_prod_list_issues", mcp: []string{"GitHub Prod"}, want: AgentPlannerTypeReAct},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer func() { _ = db.Close() }()

			mock.ExpectQuery(`FROM llm_tools WHERE type = 'custom'`).WithArgs(tenant, tt.tool).WillReturnRows(visibilityRows(tt.toolRows...))
			if len(tt.toolRows) == 0 {
				mock.ExpectQuery(`FROM llm_agents WHERE type = 'custom'`).WithArgs(tenant, tt.tool).WillReturnRows(visibilityRows(tt.agentRow...))
			}
			if len(tt.toolRows) == 0 && len(tt.agentRow) == 0 {
				mcp := sqlmock.NewRows([]string{"name"})
				for _, n := range tt.mcp {
					mcp.AddRow(n)
				}
				mock.ExpectQuery(`FROM integrations WHERE tenant_id`).WithArgs(tenant).WillReturnRows(mcp)
			}

			got, err := validateOrgAgentTools(sqlx.NewDb(db, "postgres"), directToolLookup(""), tenant, "", "self", []string{tt.tool}, toolcore.VisibilityOrganisation, nil)
			if tt.wantErr != "" {
				assert.ErrorContains(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tt.want, got)
			}
			assert.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestValidateOrgAgentToolsRefusesItself(t *testing.T) {
	_, err := validateOrgAgentTools(nil, directToolLookup(""), "t", "", "Triage", []string{"triage"}, toolcore.VisibilityOrganisation, nil)
	assert.ErrorContains(t, err, "cannot contain name of agent itself")
}

// A selected-accounts agent may use a tool scoped to the same (or a superset
// of) its own accounts — unlike a true organisation agent, it doesn't need
// the tool to work in every account (#42907).
func TestValidateOrgAgentToolsSelectedAccounts(t *testing.T) {
	const tenant = "00000000-0000-0000-0000-000000000001"
	const accountA = "00000000-0000-0000-0000-0000000000aa"
	const accountB = "00000000-0000-0000-0000-0000000000bb"

	tests := []struct {
		name            string
		agentAccountIds []string
		toolAccountIds  []string
		wantErr         string
	}{
		{name: "tool covers the agent's exact accounts", agentAccountIds: []string{accountA}, toolAccountIds: []string{accountA}},
		{name: "tool covers a superset of the agent's accounts", agentAccountIds: []string{accountA}, toolAccountIds: []string{accountA, accountB}},
		{name: "tool misses one of the agent's accounts", agentAccountIds: []string{accountA, accountB}, toolAccountIds: []string{accountA},
			wantErr: "deploy-check, which isn't shared with every account this agent uses"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer func() { _ = db.Close() }()

			mock.ExpectQuery(`FROM llm_tools WHERE type = 'custom'`).WithArgs(tenant, "deploy-check").
				WillReturnRows(sqlmock.NewRows([]string{"visibility"}).AddRow("selected_accounts"))
			rows := sqlmock.NewRows([]string{"account_id"})
			for _, id := range tt.toolAccountIds {
				rows.AddRow(id)
			}
			mock.ExpectQuery(`JOIN llm_tool_account_overrides`).WithArgs(tenant, "deploy-check").WillReturnRows(rows)

			got, err := validateOrgAgentTools(sqlx.NewDb(db, "postgres"), directToolLookup(""), tenant, "", "self", []string{"deploy-check"},
				toolcore.VisibilitySelectedAccounts, tt.agentAccountIds)
			if tt.wantErr != "" {
				assert.ErrorContains(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
				assert.Equal(t, AgentPlannerTypeReAct, got)
			}
			assert.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

// The config a create request sends (the wizard's max steps, model, thinking
// level) is stored with the agent, not replaced by an empty one.
func TestCreateCustomAgentStoresConfig(t *testing.T) {
	mock := agentGrantMockDB(t)
	mock.ExpectBegin()
	mock.ExpectExec(`pg_advisory_xact_lock`).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(`SELECT t.visibility`).WillReturnRows(sqlmock.NewRows([]string{"visibility", "account_name"}))
	mock.ExpectExec(`insert into llm_agents`).
		WithArgs(sqlmock.AnyArg(), "deploy_checker", "checks a deploy", `{"max_turns":5}`,
			sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(),
			sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	caller := agentGrantCaller(t, []string{security.AUTH_TENANT_ADMIN_ROLE}, nil, nil, nil)
	_, err := CreateCustomAgent(caller, "", AgentDto{
		Name: "deploy_checker", Description: "checks a deploy", SystemPrompt: "check it",
		Visibility: toolcore.VisibilityOrganisation, Config: map[string]any{"max_turns": 5},
	}, nil, false)
	require.NoError(t, err)
	require.NoError(t, mock.ExpectationsWereMet())
}

// A selected-accounts agent's Update Agent save must not be rejected as if it
// were an organisation agent when its tool is scoped to the same accounts
// (#42907).
func TestUpdateCustomAgentAcceptsSelectedAccountsAgentTool(t *testing.T) {
	mock := agentGrantMockDB(t)
	mock.ExpectBegin()
	mock.ExpectExec(`FOR UPDATE`).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(`SELECT t.id::text AS id`).WillReturnRows(agentOwnerRow(agentGrantTenant, "selected_accounts"))
	mock.ExpectQuery(`FROM llm_agent_account_overrides`).
		WillReturnRows(sqlmock.NewRows([]string{"account_id", "account_name", "enabled"}).
			AddRow(agentGrantAccountA, "iteration-test", true))
	mock.ExpectQuery(`FROM llm_tools WHERE type = 'custom'`).WithArgs(agentGrantTenant, "deploy-check").
		WillReturnRows(sqlmock.NewRows([]string{"visibility"}).AddRow("selected_accounts"))
	mock.ExpectQuery(`JOIN llm_tool_account_overrides`).WithArgs(agentGrantTenant, "deploy-check").
		WillReturnRows(sqlmock.NewRows([]string{"account_id"}).AddRow(agentGrantAccountA))
	mock.ExpectQuery(`SELECT id, name, description, status`).
		WillReturnRows(sqlmock.NewRows([]string{"id", "name", "description", "status", "system_prompt", "system_prompt_variables", "tools", "config", "created_at", "created_by", "updated_at", "updated_by"}).
			AddRow(agentGrantItem, "triage", "d", "enabled", "p", "[]", "[]", "{}", nil, nil, nil, nil))
	mock.ExpectExec(`UPDATE llm_agents SET`).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(`SELECT id, name, description, status`).
		WillReturnRows(sqlmock.NewRows([]string{"id", "name", "description", "status", "system_prompt", "system_prompt_variables", "tools", "config", "created_at", "created_by", "updated_at", "updated_by"}).
			AddRow(agentGrantItem, "triage", "d", "enabled", "p", "[]", `["deploy-check"]`, "{}", nil, nil, nil, nil))
	mock.ExpectCommit()

	caller := agentGrantCaller(t, []string{security.AUTH_TENANT_ADMIN_ROLE}, nil, nil, nil)
	name := "triage"
	_, err := UpdateCustomAgent(caller, agentGrantAccountA, AgentUpdateDto{
		Id:     agentGrantItem,
		Name:   &name,
		Status: AgentStatusEnabled,
		Tools:  []string{"deploy-check"},
	})
	require.NoError(t, err)
	require.NoError(t, mock.ExpectationsWereMet())
}
