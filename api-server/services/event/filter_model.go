package event

import "time"

// EventFilterType defines the types of filters available for events
type EventFilterType string

const (
	EventFilterTypeNamespace      EventFilterType = "namespace"       // subject_namespace
	EventFilterTypeWorkload       EventFilterType = "workload"        // subject_owner
	EventFilterTypeSubjectType    EventFilterType = "subject_type"    // subject_type
	EventFilterTypeAggregationKey EventFilterType = "aggregation_key" // aggregation_key (event types)
	EventFilterTypeSource         EventFilterType = "source"          // source
	EventFilterTypePriority       EventFilterType = "priority"        // priority
	EventFilterTypeNBStatus       EventFilterType = "nb_status"       // nb_status (triage status)
	EventFilterTypeCluster        EventFilterType = "cluster"         // cluster
	EventFilterTypeLabelKey       EventFilterType = "label_key"       // JSONB label keys
	EventFilterTypeLabelValue     EventFilterType = "label_value"     // JSONB label values for a specific key
)

// validFilterTypes maps filter types for validation
var validFilterTypes = map[EventFilterType]bool{
	EventFilterTypeNamespace:      true,
	EventFilterTypeWorkload:       true,
	EventFilterTypeSubjectType:    true,
	EventFilterTypeAggregationKey: true,
	EventFilterTypeSource:         true,
	EventFilterTypePriority:       true,
	EventFilterTypeNBStatus:       true,
	EventFilterTypeCluster:        true,
	EventFilterTypeLabelKey:       true,
	EventFilterTypeLabelValue:     true,
}

// IsValidFilterType checks if the filter type is valid
func IsValidFilterType(ft EventFilterType) bool {
	return validFilterTypes[ft]
}

// Columns the StartTime/EndTime window may apply to.
const (
	EventFilterTimeColumnCreatedAt = "created_at"
	EventFilterTimeColumnStartsAt  = "starts_at"
)

// GetEventFilterValuesRequest represents the request to get filter values
type GetEventFilterValuesRequest struct {
	// AccountID is optional - if not provided, aggregate across all user-accessible accounts
	AccountID *string `json:"account_id,omitempty" mapstructure:"account_id"`

	// FilterTypes is the list of filter types to fetch (required, at least one)
	FilterTypes []EventFilterType `json:"filter_types" mapstructure:"filter_types" validate:"required,min=1"`

	// LabelKey is required when filter_types includes "label_value"
	LabelKey *string `json:"label_key,omitempty" mapstructure:"label_key"`

	// TimeRange for filtering events (optional)
	StartTime *time.Time `json:"start_time,omitempty" mapstructure:"start_time"`
	EndTime   *time.Time `json:"end_time,omitempty" mapstructure:"end_time"`

	// TimeColumn selects which timestamp StartTime/EndTime window on:
	// "created_at" (default) or "starts_at". A caller whose event list windows
	// on starts_at (the cloud account Events tab) must pass "starts_at" —
	// re-fired events are upserted with a fresh starts_at but keep their
	// original created_at, so created_at-windowed options miss them (#40329).
	TimeColumn *string `json:"time_column,omitempty" mapstructure:"time_column"`

	// Limit maximum number of values per filter type (default: 500, max: 1000)
	Limit *int `json:"limit,omitempty" mapstructure:"limit"`

	// IncludeCount includes event counts per filter value (default: false)
	// When false, queries use SELECT DISTINCT which is faster
	IncludeCount *bool `json:"include_count,omitempty" mapstructure:"include_count"`

	// Cross-filter fields: when set, the complementary filter is scoped to events
	// matching this value. SubjectNamespace filters the workload list; SubjectName
	// filters the namespace list. Both are optional.
	SubjectNamespace *string `json:"subject_namespace,omitempty" mapstructure:"subject_namespace"`
	SubjectName      *string `json:"subject_name,omitempty" mapstructure:"subject_name"`
}

// FilterValueItem represents a single filter value with optional count
type FilterValueItem struct {
	Value string `json:"value"`
	Count int64  `json:"count,omitempty"`
}

// FilterResult represents the result for a single filter type
type FilterResult struct {
	FilterType EventFilterType   `json:"filter_type"`
	Values     []FilterValueItem `json:"values"`
	// Total is the number of values returned, not the number that exist: the
	// query stops at the request's limit. HasMore says it stopped there.
	Total   int  `json:"total"`
	HasMore bool `json:"has_more"`
	// Error is set when this filter's query failed; Values is then empty because
	// the values are unknown, not because there are none.
	Error string `json:"error,omitempty"`
}

// GetEventFilterValuesResponse represents the response
type GetEventFilterValuesResponse struct {
	Filters   []FilterResult `json:"filters"`
	AccountID *string        `json:"account_id,omitempty"`
}
