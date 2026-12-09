package dashboard

import (
	"fmt"
	"strings"

	"nudgebee/services/integrations/core"
	"nudgebee/services/security"
)

// The integration config values that decide how a panel reaches a database.
// `connection_mode` is the authority: an integration switched from k8s to
// vm_agent can keep a stale k8s_secret value, and that value must not win.
const (
	configConnectionMode  = "connection_mode"
	configK8sSecret       = "k8s_secret"
	configDatasourceKey   = "datasource_key"
	configAgentType       = "agent_type"
	connectionModeVMAgent = "vm_agent"
)

var panelIntegrationConfigs = []string{configConnectionMode, configK8sSecret, configDatasourceKey, configAgentType}

// PanelIntegration is one integration a command panel can run against, and how
// it is reached.
type PanelIntegration struct {
	Id     string `json:"id"`
	Name   string `json:"name"`
	Source string `json:"source"`
	// ConnectionMode is "vm_agent" or "k8s", as the editor shows it.
	ConnectionMode string `json:"connection_mode"`
	// Automatic marks the integration an unpinned panel resolves to, so the
	// editor can name it instead of leaving the choice invisible.
	Automatic bool `json:"automatic"`

	VMAgent       bool   `json:"-"`
	K8sSecret     string `json:"-"`
	DatasourceKey string `json:"-"`
	AgentType     string `json:"-"`
}

// runnable reports whether a panel can reach this integration at all.
func (p PanelIntegration) runnable() bool {
	return p.VMAgent || p.K8sSecret != ""
}

// listIntegrationsWithConfigs is indirected so tests need no database.
var listIntegrationsWithConfigs = core.ListActiveIntegrationsByTypeWithConfigs

// listPanelIntegrations returns the account's integrations of the panel's
// datasource type, oldest first, with what it takes to reach each one.
func listPanelIntegrations(ctx *security.RequestContext, accountId, datasource string) ([]PanelIntegration, error) {
	dtos, err := listIntegrationsWithConfigs(ctx, accountId, datasource, panelIntegrationConfigs)
	if err != nil {
		return nil, err
	}
	out := make([]PanelIntegration, 0, len(dtos))
	for _, dto := range dtos {
		values := map[string]string{}
		for _, c := range dto.Configs {
			values[c.Name] = strings.TrimSpace(c.Value)
		}
		p := PanelIntegration{Id: dto.Id, Name: dto.Name, Source: dto.Source, ConnectionMode: "k8s"}
		if values[configConnectionMode] == connectionModeVMAgent {
			p.VMAgent = true
			p.ConnectionMode = connectionModeVMAgent
			// The key forager knows the datasource by. A hand-added vm_agent
			// integration has none and is pushed to forager under its own id —
			// the same default llm-server and the playbooks use.
			p.DatasourceKey = values[configDatasourceKey]
			if p.DatasourceKey == "" {
				p.DatasourceKey = dto.Id
			}
			p.AgentType = values[configAgentType]
		} else {
			p.K8sSecret = values[configK8sSecret]
		}
		out = append(out, p)
	}
	return out, nil
}

/*
automaticIntegration is the integration an unpinned panel runs against.

Before integration_id existed, ExecuteQuery took whichever row `LIMIT 1`
returned and could only run it if it had a Kubernetes secret. So every panel
that works today runs against a k8s-secret integration, and that preference
comes first — an account that has since gained a forager-registered row of the
same type keeps answering from the database its panels were written for. After
that a hand-added VM-agent connection, then a forager-registered one. Ties go
to the oldest, which the list is already ordered by.

Never an error for "more than one": that is the normal state of an account
with a forager beside a hand-added connection, and refusing it would break
every such panel on deploy. The editor names the automatic choice and lets the
author pin another.
*/
func automaticIntegration(candidates []PanelIntegration) (PanelIntegration, bool) {
	rank := func(p PanelIntegration) int {
		switch {
		case !p.VMAgent && p.K8sSecret != "":
			return 0
		case p.VMAgent && p.Source == "user":
			return 1
		case p.VMAgent:
			return 2
		default:
			return -1
		}
	}
	best, bestRank := PanelIntegration{}, -1
	for _, c := range candidates {
		r := rank(c)
		if r < 0 {
			continue
		}
		if bestRank < 0 || r < bestRank {
			best, bestRank = c, r
		}
	}
	return best, bestRank >= 0
}

// resolvePanelIntegration picks the integration a panel runs against: the one
// it pins, else the automatic one.
func resolvePanelIntegration(candidates []PanelIntegration, datasource, integrationId string) (PanelIntegration, error) {
	if integrationId != "" {
		for _, c := range candidates {
			if c.Id != integrationId {
				continue
			}
			if !c.runnable() {
				return PanelIntegration{}, fmt.Errorf("the %s integration %q has no Kubernetes secret configured", datasource, c.Name)
			}
			return c, nil
		}
		// Not linked to this account, disabled, deleted, or another tenant's —
		// the list is already scoped to all four, so the id alone reaches nothing.
		return PanelIntegration{}, fmt.Errorf("the %s integration this panel uses is not connected to this account; choose another in the panel editor", datasource)
	}
	if len(candidates) == 0 {
		return PanelIntegration{}, fmt.Errorf("no %s integration is connected to this account", datasource)
	}
	if picked, ok := automaticIntegration(candidates); ok {
		return picked, nil
	}
	return PanelIntegration{}, fmt.Errorf("the %s integration for this account has neither a Kubernetes secret nor a VM agent connection", datasource)
}

// ListPanelIntegrations lists what a panel on this account and datasource can
// run against, marking the one an unpinned panel resolves to.
//
// The caller is responsible for the account read check, as for ExecuteQuery.
func ListPanelIntegrations(ctx *security.RequestContext, req ListIntegrationsRequest) ([]PanelIntegration, error) {
	if !IsIntegrationDatasource(req.Datasource) {
		return nil, fmt.Errorf("a %s panel has no integration to choose", req.Datasource)
	}
	candidates, err := listPanelIntegrations(ctx, req.AccountId, req.Datasource)
	if err != nil {
		return nil, err
	}
	auto, hasAuto := automaticIntegration(candidates)
	out := make([]PanelIntegration, 0, len(candidates))
	for _, c := range candidates {
		if !c.runnable() {
			continue
		}
		c.Automatic = hasAuto && c.Id == auto.Id
		out = append(out, c)
	}
	return out, nil
}
