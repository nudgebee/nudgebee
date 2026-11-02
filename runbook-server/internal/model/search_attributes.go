package model

import (
	"reflect"

	"go.temporal.io/sdk/temporal"
)

// ToTypedSearchAttributes converts the map[string]any shape used throughout
// runbook-server (string-kind values keyed by the SearchAttrXxx constants,
// plus a []string for SearchAttrExecutionTags) into Temporal's typed search
// attributes, replacing the deprecated untyped SearchAttributes field on
// StartWorkflowOptions, ChildWorkflowOptions, and ScheduleOptions.
//
// reflect.Kind() (not a plain v.(string) assertion) is used for the string
// case because some callers store a named string type (e.g.
// model.WorkflowTrigger) rather than a bare string; a plain assertion would
// silently drop that attribute.
func ToTypedSearchAttributes(attrs map[string]any) temporal.SearchAttributes {
	var updates []temporal.SearchAttributeUpdate
	for k, v := range attrs {
		rv := reflect.ValueOf(v)
		switch {
		case k == SearchAttrExecutionTags:
			if tags, ok := v.([]string); ok {
				updates = append(updates, temporal.NewSearchAttributeKeyKeywordList(k).ValueSet(tags))
			}
		case rv.Kind() == reflect.String:
			updates = append(updates, temporal.NewSearchAttributeKeyKeyword(k).ValueSet(rv.String()))
		}
	}
	return temporal.NewSearchAttributes(updates...)
}
