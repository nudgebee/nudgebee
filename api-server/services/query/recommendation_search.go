package query

import (
	"fmt"
)

// recommendationSearchColumn is a filter-only column on recommendations_v2 and
// recommendation_groupings_v2: a recommendation matches when its
// account_object_id or its active resource's name matches the pattern.
//
// The search box used to send this as
// _or: [{account_object_id: _ilike}, {resource_name: _ilike}]. resource_name
// comes from the cloud_resourses join, so Postgres had to join every
// recommendation in scope before it could test either side of the OR, and
// reading resource_name also forced recommendation_groupings_v2 onto its
// joined, windowed path. That took 14.4s on dev for one tenant (#43351).
//
// Here each side of the OR is its own indexed lookup, combined with UNION:
// account_object_id through idx_recommendation_account_object_id_trgm, and the
// resource name through idx_cloud_resourses_name_trgm (V868). That index covers
// active resources only, so a recommendation no longer matches by the name of
// a resource that has been deleted; it still matches by account_object_id.
const recommendationSearchColumn = "search"

// extractRecommendationSearch removes the search filter from request and returns
// a function that renders it as a predicate on the given recommendation id
// column, or nil when the request doesn't search. The filter can only be ANDed
// with the rest of the request (top level, or under _and); inside _or or _not
// it is rejected rather than silently applied as an AND.
func extractRecommendationSearch(request *QueryRequest, tenantId string) (func(idColumn string) string, error) {
	if !whereReferencesColumns(request.Where, map[string]bool{recommendationSearchColumn: true}) {
		return nil, nil
	}
	filter, holder := locateBinaryFilter(&request.Where, recommendationSearchColumn)
	if holder == nil {
		return nil, fmt.Errorf("%q can't be used inside _or or _not", recommendationSearchColumn)
	}
	delete(holder, recommendationSearchColumn)
	cleanEmptyAndClauses(&request.Where)
	if whereReferencesColumns(request.Where, map[string]bool{recommendationSearchColumn: true}) {
		return nil, fmt.Errorf("%q can be given only once, and not inside _or or _not", recommendationSearchColumn)
	}

	pattern, ok := filter[ILike].(string)
	if !ok || len(filter) != 1 {
		return nil, fmt.Errorf("%q supports only _ilike with a string pattern", recommendationSearchColumn)
	}

	dialect := &postgresDialect{}
	quoted := dialect.QuoteLiteral(pattern)
	recTenant, crTenant := "", ""
	if tenantId != "" {
		recTenant = " AND rs.tenant_id = " + dialect.QuoteLiteral(tenantId)
		crTenant = " AND crs.tenant = " + dialect.QuoteLiteral(tenantId)
	}
	subquery := `(
				SELECT rs.id FROM recommendation rs
				WHERE rs.account_object_id ILIKE ` + quoted + recTenant + `
				UNION
				SELECT rs.id FROM cloud_resourses crs
				JOIN recommendation rs ON rs.resource_id = crs.id
				WHERE crs.is_active = true AND crs.name ILIKE ` + quoted + crTenant + recTenant + `
			)`
	return func(idColumn string) string {
		return idColumn + " IN " + subquery
	}, nil
}
