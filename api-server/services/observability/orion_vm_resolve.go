package observability

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"nudgebee/services/integrations"
	"nudgebee/services/integrations/orionclient"
	"nudgebee/services/security"
)

// resolveOrionNode finds the Orion NodeID for the VM a request is about.
//
// It mirrors resolveVMInstance, which does the same job against a PromQL store,
// and makes the same judgement on ambiguity: an identifier matching more than one
// node resolves to nothing, because showing another machine's numbers is worse than
// showing none. Orion makes that case real — a node added twice, or a host and its
// management interface, share one IP address.
func resolveOrionNode(ctx *security.RequestContext, req GetUtilisationTrendRequest, meta RequestMetadata) vmLookup {
	if len(orionNodeProbes(meta)) == 0 {
		return vmLookup{Reason: "this VM carries no IP address or hostname to look up in Orion"}
	}

	cfg, err := integrations.GetOrionConfig(ctx, req.AccountId)
	if err != nil {
		return vmLookup{Reason: "the Orion server could not be queried: " + err.Error()}
	}

	m := matchOrionNode(ctx.GetContext(), ctx.GetLogger().With("account_id", req.AccountId), cfg, meta)
	switch {
	case m.NodeID != "":
		return vmLookup{Instance: m.NodeID}
	case m.Ambiguous != nil:
		return vmLookup{Reason: fmt.Sprintf("more than one Orion node matches this VM (NodeID %s); its identifier is not unique in Orion", strings.Join(m.Ambiguous, ", "))}
	case m.Err != nil:
		return vmLookup{Reason: "the Orion server could not be queried: " + m.Err.Error()}
	}
	return vmLookup{Reason: "no Orion node matching " + vmIdentifiersTried(meta) + " is monitored on this SolarWinds Platform server"}
}

// orionNodeMatch is what one Orion server says about a machine: exactly one node,
// several (Ambiguous), or none. Err is the first lookup that failed, and matters
// only when nothing matched.
type orionNodeMatch struct {
	NodeID    string
	Ambiguous []string
	Err       error
	// Answered is set when at least one probe got an answer, so the server is up
	// even if another probe was refused.
	Answered bool
}

// matchOrionNode runs the identity probes, strongest first, against one server.
// The metrics resolver and the orion_logs alert card both go through here, so
// the two cannot disagree about which machine an alert is.
func matchOrionNode(ctx context.Context, logger *slog.Logger, cfg orionclient.Config, meta RequestMetadata) orionNodeMatch {
	var m orionNodeMatch
	for _, probe := range orionNodeProbes(meta) {
		rows, qErr := cfg.Query(ctx, probe.Query, probe.Params)
		if qErr != nil {
			logger.Warn("observability: Orion node lookup failed", "using", probe.Using, "error", qErr)
			if m.Err == nil {
				m.Err = qErr
			}
			// A server that did not answer, or a run out of time, fails the
			// remaining probes the same way; only a refused statement is worth
			// moving past.
			var refused *orionclient.QueryError
			if !errors.As(qErr, &refused) || ctx.Err() != nil {
				break
			}
			continue
		}

		m.Answered = true
		seen := map[string]bool{}
		var ids []string
		for _, row := range rows {
			if id := orionLabel(row["instance"]); id != "" && !seen[id] {
				seen[id] = true
				ids = append(ids, id)
			}
		}
		switch len(ids) {
		case 1:
			if !orionNodeIDValid(ids[0]) {
				continue
			}
			return orionNodeMatch{NodeID: ids[0], Answered: true}
		case 0:
		default:
			m.Ambiguous = ids
		}
	}
	if m.Ambiguous != nil {
		m.Err = nil
	}
	return m
}
