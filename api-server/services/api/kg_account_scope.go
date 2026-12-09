package api

import (
	"nudgebee/services/knowledge_graph/core"
	"nudgebee/services/security"
	"nudgebee/services/tenant"
)

// kgAccountScope decides which graph nodes a reader may see. A node whose cloud_account_id is not one
// of the tenant's cloud accounts (empty, the tenant id, or an integration id) is tenant-level, passed
// to mayCross as "". mayCross is asked only when a result holds more than one account.
type kgAccountScope struct {
	canRead   func(accountID string) bool
	mayCross  func(from, to string) bool
	isAccount func(id string) bool // nil treats every non-empty id as an account
}

func newKGAccountScope(ctx *security.RequestContext) kgAccountScope {
	sc := ctx.GetSecurityContext()
	tenantID := sc.GetTenantId()
	known := map[string]bool{}
	crossPairs := map[[2]string]bool{}
	return kgAccountScope{
		canRead: func(accountID string) bool { return sc.CanAccessAccount(accountID, security.SecurityAccessTypeRead) },
		mayCross: func(from, to string) bool {
			pair := [2]string{from, to}
			v, ok := crossPairs[pair]
			if !ok {
				v = tenant.MayCrossOrLog(ctx, tenantID, from, to)
				crossPairs[pair] = v
			}
			return v
		},
		isAccount: func(id string) bool {
			if id == tenantID {
				return false
			}
			v, ok := known[id]
			if !ok {
				v = sc.IsTenantAccount(id)
				known[id] = v
			}
			return v
		},
	}
}

// account returns the node's cloud account, or "" for a tenant-level node.
func (s kgAccountScope) account(cloudAccountID string) string {
	if cloudAccountID == "" || (s.isAccount != nil && !s.isAccount(cloudAccountID)) {
		return ""
	}
	return cloudAccountID
}

// filterSlimGraph keeps nodes the reader may see and edges between kept nodes. Unless every account in
// the result may reach every other, it also drops edges one account may not cross and, when seeds are
// given, nodes in accounts no seed may reach (a tenant-level seed counts as "").
func (s kgAccountScope) filterSlimGraph(g core.KnowledgeGraphSlim, seedIDs []string) core.KnowledgeGraphSlim {
	accountOf := make(map[string]string, len(g.Nodes))
	accounts := map[string]bool{}
	for _, n := range g.Nodes {
		acc := s.account(n.AccountID)
		accountOf[n.ID] = acc
		if acc != "" {
			accounts[acc] = true
		}
	}
	tenantLevelSeed := false
	for _, id := range seedIDs {
		if acc, ok := accountOf[id]; ok && acc == "" {
			tenantLevelSeed = true
		}
	}
	// A tenant-level seed reaching even one account is crossing.
	involved := make([]string, 0, len(accounts)+1)
	for acc := range accounts {
		involved = append(involved, acc)
	}
	if tenantLevelSeed {
		involved = append(involved, "")
	}
	crossAll := s.allMayCross(involved)
	seeded := !crossAll && len(seedIDs) > 0
	origins := map[string]bool{}
	if seeded {
		for _, id := range seedIDs {
			if acc, ok := accountOf[id]; ok {
				origins[acc] = true
			}
		}
	}
	reached := func(acc string) bool {
		for o := range origins {
			if s.mayCross(o, acc) {
				return true
			}
		}
		return false
	}

	kept := make(map[string]bool, len(g.Nodes))
	nodes := make([]core.KgNodeSlim, 0, len(g.Nodes))
	for _, n := range g.Nodes {
		if acc := accountOf[n.ID]; acc != "" {
			if !s.canRead(acc) || (seeded && !reached(acc)) {
				continue
			}
		}
		kept[n.ID] = true
		nodes = append(nodes, n)
	}
	edges := make([]core.KgEdgeSlim, 0, len(g.Edges))
	for _, e := range g.Edges {
		if !kept[e.SourceNodeID] || !kept[e.DestinationNodeID] {
			continue
		}
		src, dst := accountOf[e.SourceNodeID], accountOf[e.DestinationNodeID]
		if !crossAll && src != "" && dst != "" && !s.mayCross(src, dst) {
			continue
		}
		edges = append(edges, e)
	}
	g.Nodes, g.Edges = nodes, edges
	return g
}

// allMayCross reports whether each of the accounts may reach every other one.
func (s kgAccountScope) allMayCross(accounts []string) bool {
	for _, from := range accounts {
		for _, to := range accounts {
			if from != to && !s.mayCross(from, to) {
				return false
			}
		}
	}
	return true
}

func (s kgAccountScope) filterSearchNodes(resp *core.SearchNodesResponse) {
	if resp == nil {
		return
	}
	nodes := make([]core.SearchNodeResult, 0, len(resp.Nodes))
	for _, n := range resp.Nodes {
		if acc := s.account(n.CloudAccountID); acc == "" || s.canRead(acc) {
			nodes = append(nodes, n)
		}
	}
	resp.TotalCount = max(resp.TotalCount-(len(resp.Nodes)-len(nodes)), len(nodes))
	resp.Nodes = nodes
}
