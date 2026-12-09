package event

import (
	"strings"
	"testing"
)

// The cloud account Events tab windows its list on starts_at, but the filter
// option queries windowed on created_at. A re-fired event (e.g. an ongoing
// spend anomaly) is upserted with a fresh starts_at while created_at stays at
// first detection, so it sat in the list with its source missing from the
// Source dropdown (#40329). time_column lets the caller align the two.
func TestApplyTimeColumn(t *testing.T) {
	startsAt := EventFilterTimeColumnStartsAt
	createdAt := EventFilterTimeColumnCreatedAt

	t.Run("starts_at rewrites both window predicates on every template", func(t *testing.T) {
		templates := map[string]string{
			"namespace":             queryNamespaceFilter,
			"namespace_count":       queryNamespaceFilterWithCount,
			"workload":              queryWorkloadFilter,
			"workload_count":        queryWorkloadFilterWithCount,
			"subject_type":          querySubjectTypeFilter,
			"subject_type_count":    querySubjectTypeFilterWithCount,
			"aggregation_key":       queryAggregationKeyFilter,
			"aggregation_key_count": queryAggregationKeyFilterWithCount,
			"source":                querySourceFilter,
			"source_count":          querySourceFilterWithCount,
			"priority":              queryPriorityFilter,
			"priority_count":        queryPriorityFilterWithCount,
			"nb_status":             queryNBStatusFilter,
			"nb_status_count":       queryNBStatusFilterWithCount,
			"cluster":               queryClusterFilter,
			"cluster_count":         queryClusterFilterWithCount,
			"label_keys":            queryLabelKeysFilter,
			"label_values":          queryLabelValuesFilter,
			"label_values_count":    queryLabelValuesFilterWithCount,
		}
		req := GetEventFilterValuesRequest{TimeColumn: &startsAt}
		for name, tmpl := range templates {
			got := applyTimeColumn(tmpl, req)
			if strings.Contains(got, "created_at") {
				t.Errorf("%s: created_at survived the rewrite:\n%s", name, got)
			}
			if !strings.Contains(got, "starts_at >= $3") || !strings.Contains(got, "starts_at <= $4") {
				t.Errorf("%s: window predicates not rewritten to starts_at:\n%s", name, got)
			}
		}
	})

	t.Run("default leaves created_at untouched", func(t *testing.T) {
		if got := applyTimeColumn(querySourceFilter, GetEventFilterValuesRequest{}); got != querySourceFilter {
			t.Errorf("nil time_column must not rewrite the query")
		}
	})

	t.Run("explicit created_at leaves query untouched", func(t *testing.T) {
		req := GetEventFilterValuesRequest{TimeColumn: &createdAt}
		if got := applyTimeColumn(querySourceFilter, req); got != querySourceFilter {
			t.Errorf("created_at time_column must not rewrite the query")
		}
	})
}

func TestValidateFilterRequestTimeColumn(t *testing.T) {
	base := GetEventFilterValuesRequest{FilterTypes: []EventFilterType{EventFilterTypeSource}}

	for _, valid := range []string{EventFilterTimeColumnCreatedAt, EventFilterTimeColumnStartsAt} {
		req := base
		req.TimeColumn = &valid
		if err := validateFilterRequest(req); err != nil {
			t.Errorf("time_column %q rejected: %v", valid, err)
		}
	}

	bogus := "updated_at; DROP TABLE events"
	req := base
	req.TimeColumn = &bogus
	if err := validateFilterRequest(req); err == nil {
		t.Errorf("invalid time_column accepted")
	}
}
