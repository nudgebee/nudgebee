package core

import (
	"errors"
	"fmt"

	"github.com/jmoiron/sqlx"

	"nudgebee/llm/common"
	"nudgebee/llm/security"
	toolcore "nudgebee/llm/tools/core"
)

// Organisation-wide custom agents (#41073): who can use one, and each
// account's switch. The visibility rule itself is in tools/core/org_items.go.

// SetCustomAgentVisibility widens an account agent to the organisation (or
// selected accounts), switches between those two, or moves an organisation
// agent back to targetAccountId. Tenant admins, or a tenant-wide
// ai_agents:Write grant (CanShareOrgItem).
func SetCustomAgentVisibility(context *security.RequestContext, agentId, visibility string, accountIds []string, targetAccountId string) error {
	dbms, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		return fmt.Errorf("agent: failed to get database manager: %w", err)
	}
	// Widening validates the agent's tools. Resolve them from an unlocked read
	// before the transaction opens; see prefetchAccountTools. Only for a caller
	// the transaction will authorise: tool discovery reaches the agent's
	// account (MCP servers, runbook-server).
	var preAccountId string
	var lookupTool toolLookup
	if visibility != toolcore.VisibilityAccount {
		if pre, err := toolcore.LoadOrgItemOwner(dbms.Db, toolcore.OrgAgentKind, agentId); err == nil && !pre.IsOrg() &&
			toolcore.CanShareOrgItem(context, toolcore.OrgAgentKind, pre.TenantId) {
			if tools, err := readAgentTools(dbms.Db, agentId); err == nil {
				preAccountId, lookupTool = pre.AccountId, prefetchAccountTools(pre.AccountId, tools)
			}
		}
	}
	var owner toolcore.OrgItemOwner
	_, err = dbms.DoInTransaction(func(tx *sqlx.Tx) (any, error) {
		o, err := toolcore.LockOrgItemOwner(tx, toolcore.OrgAgentKind, agentId)
		if err != nil {
			return nil, err
		}
		owner = o
		if !toolcore.CanShareOrgItem(context, toolcore.OrgAgentKind, owner.TenantId) {
			return nil, errors.New("auth: unauthorized")
		}
		if visibility != toolcore.VisibilityAccount && !owner.IsOrg() {
			// Widening: for organisation its tools must work in every account;
			// for selected accounts they must cover the same accounts.
			tools, err := readAgentTools(tx, agentId)
			if err != nil {
				return nil, err
			}
			lookup := lookupTool
			if lookup == nil || owner.AccountId != preAccountId {
				// The agent moved between the read and the lock: rare, so look up directly.
				lookup = directToolLookup(owner.AccountId)
			}
			if _, err := validateOrgAgentTools(tx, lookup, owner.TenantId, owner.AccountId, owner.Name, tools, visibility, accountIds); err != nil {
				return nil, err
			}
		}
		return nil, toolcore.SetOrgItemVisibility(tx, toolcore.OrgAgentKind, owner, visibility, accountIds, targetAccountId, context.GetSecurityContext().GetUserId())
	})
	if err != nil {
		return err
	}
	invalidateOrgAgentCaches(owner.TenantId, append([]string{owner.AccountId, targetAccountId}, accountIds...), owner.Name)
	return nil
}

// readAgentTools reads the tool names of agent agentId.
func readAgentTools(q sqlx.Queryer, agentId string) ([]string, error) {
	var toolsJSON string
	if err := sqlx.Get(q, &toolsJSON, `SELECT COALESCE(tools::text, '[]') FROM llm_agents WHERE id = $1::uuid`, agentId); err != nil {
		return nil, fmt.Errorf("agent: failed to read tools: %w", err)
	}
	var tools []string
	if err := common.UnmarshalJson([]byte(toolsJSON), &tools); err != nil {
		return nil, fmt.Errorf("agent: failed to read tools: %w", err)
	}
	return tools, nil
}

// toolLookup resolves a tool name to the account's tool, like toolcore.GetNBTool.
type toolLookup func(tool string) (toolcore.NBTool, bool)

// directToolLookup looks each tool up when asked. Use it outside a transaction.
func directToolLookup(accountId string) toolLookup {
	return func(tool string) (toolcore.NBTool, bool) { return toolcore.GetNBTool(accountId, tool) }
}

// prefetchAccountTools looks up tools now, before a transaction opens, and
// answers later lookups from the result. On a cache miss GetNBTool queries the
// pool (and may call an MCP server), so inside a transaction it holds the
// transaction's connection and row lock while it waits for a second
// connection; with a capped pool, enough callers doing that at once wait on
// each other. A tool not prefetched falls back to a direct lookup.
func prefetchAccountTools(accountId string, tools []string) toolLookup {
	found := make(map[string]toolcore.NBTool, len(tools))
	looked := make(map[string]bool, len(tools))
	for _, tool := range tools {
		if tool == "" || looked[tool] {
			continue
		}
		looked[tool] = true
		if nbTool, ok := toolcore.GetNBTool(accountId, tool); ok {
			found[tool] = nbTool
		}
	}
	return func(tool string) (toolcore.NBTool, bool) {
		if looked[tool] {
			nbTool, ok := found[tool]
			return nbTool, ok
		}
		return toolcore.GetNBTool(accountId, tool)
	}
}

// SetCustomAgentAccountSwitch switches an organisation agent on or off for one
// account. An account admin may switch an organisation-wide agent for their
// account; choosing the accounts of a selected-accounts agent is for tenant
// admins.
func SetCustomAgentAccountSwitch(context *security.RequestContext, agentId, accountId string, enabled bool) error {
	if accountId == "" {
		return errors.New("accountId is required")
	}
	dbms, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		return fmt.Errorf("agent: failed to get database manager: %w", err)
	}
	var name string
	_, err = dbms.DoInTransaction(func(tx *sqlx.Tx) (any, error) {
		owner, err := toolcore.LockOrgItemOwner(tx, toolcore.OrgAgentKind, agentId)
		if err != nil {
			return nil, err
		}
		if !toolcore.CanSwitchOrgItem(context, toolcore.OrgAgentKind, owner, accountId) {
			return nil, errors.New("auth: unauthorized")
		}
		name = owner.Name
		return nil, toolcore.SetOrgItemAccountSwitch(tx, toolcore.OrgAgentKind, owner, accountId, context.GetSecurityContext().GetUserId(), enabled)
	})
	if err != nil {
		return err
	}
	InvalidateCustomAgentToolsCache(accountId, name)
	return nil
}

// ListCustomAgentAccountSwitches lists the per-account switches of one
// organisation agent for a caller of its tenant.
func ListCustomAgentAccountSwitches(context *security.RequestContext, agentId string) ([]toolcore.OrgItemAccountSwitch, error) {
	dbms, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		return nil, fmt.Errorf("agent: failed to get database manager: %w", err)
	}
	owner, err := toolcore.LoadOrgItemOwner(dbms.Db, toolcore.OrgAgentKind, agentId)
	if err != nil {
		return nil, err
	}
	if !owner.IsOrg() || !toolcore.CanReadOrgItemSwitches(context, toolcore.OrgAgentKind, owner.TenantId) {
		return nil, errors.New("auth: unauthorized")
	}
	return toolcore.ListOrgItemAccountSwitches(dbms.Db, toolcore.OrgAgentKind, agentId)
}

// ListSwitchedOffOrgAgents returns the organisation-wide agents accountId
// switched off, marked SwitchedOff, so the agent list can offer to switch them
// back on. No other read returns them.
func ListSwitchedOffOrgAgents(context *security.RequestContext, accountId string) []AgentDto {
	if accountId == "" {
		return nil
	}
	dbms, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		getLogger(context).Error("ListSwitchedOffOrgAgents: failed to get database manager", "error", err)
		return nil
	}
	rows, err := dbms.Db.Queryx("select lg.* from llm_agents lg where lg.type = $2 and "+toolcore.OrgAgentKind.SwitchedOffScope("lg", 1), accountId, AgentTypeCustom)
	if err != nil {
		getLogger(context).Error("ListSwitchedOffOrgAgents: query failed", "error", err, "accountId", accountId)
		return nil
	}
	defer func() {
		if err := rows.Close(); err != nil {
			getLogger(context).Error("ListSwitchedOffOrgAgents: failed to close rows", "error", err)
		}
	}()
	var agents []AgentDto
	for rows.Next() {
		agent, err := serializeRowToAgent(context, rows)
		if err != nil {
			getLogger(context).Error("ListSwitchedOffOrgAgents: failed to serialize row", "error", err)
			continue
		}
		agent.SwitchedOff = true
		agents = append(agents, agent)
	}
	return agents
}
