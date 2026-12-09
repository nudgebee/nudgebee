package query

import "fmt"

// The Cost scope: the recommendations the FinOps tab counts as savings. The
// app keeps the same lists in app/src/components/optimise-new/utils.ts
// (RECOMMENDATION_CATEGORIES, DEFAULT_STATUS, UPGRADE_PLANNER_RULES), and
// TestRecommendationCostViewMatchesApp fails when the two differ.
var (
	recommendationCostCategories = []string{"RightSizing", "InfraUpgrade", "K8sSpotRecommendation"}
	recommendationCostStatuses   = []string{"Open", "InProgress"}
	// The upgrade planner's checks are stored as InfraUpgrade, but they plan
	// cluster upgrades rather than save money.
	recommendationUpgradePlannerRules = []string{
		"k8s_api_deprecated",
		"k8s_api_deleted",
		"kube_proxy_version",
		"eks_add_ons_version",
		"eks_cluster_upgrade",
		"cluster_upgrade_confidence",
		"k8s_helm_compatibility",
		"helm_chart_upgrade",
		"pre_flight",
		"post_flight",
	}
)

// recommendationCostView expands the cost_view filter, which is not a column,
// into the Cost scope's category, status and rule_name filters, ANDed with the
// rest of the request. It must be a single _eq true on the and-chain; false or
// anything else is refused rather than read as "not the Cost scope". The
// caller's request is never changed.
func recommendationCostView(request QueryRequest) (QueryRequest, error) {
	f, holder := locateBinaryFilter(&request.Where, "cost_view")
	if holder == nil {
		return request, nil
	}
	if v, ok := f[Eq].(bool); !ok || !v || len(f) != 1 {
		return request, fmt.Errorf("recommendation_groupings_v2 needs cost_view as a single _eq true")
	}
	request.Where = cloneWhereClause(request.Where)
	_, holder = locateBinaryFilter(&request.Where, "cost_view")
	delete(holder, "cost_view")
	// As a client's list decodes, so every filter renderer reads them.
	list := func(vals []string) []any {
		out := make([]any, len(vals))
		for i, v := range vals {
			out[i] = v
		}
		return out
	}
	request.Where.And = append(request.Where.And,
		QueryWhereClause{Binary: BinaryWhereClause{"category": {In: list(recommendationCostCategories)}}},
		QueryWhereClause{Binary: BinaryWhereClause{"status": {In: list(recommendationCostStatuses)}}},
		QueryWhereClause{Binary: BinaryWhereClause{"rule_name": {NotIn: list(recommendationUpgradePlannerRules)}}},
	)
	return request, nil
}
