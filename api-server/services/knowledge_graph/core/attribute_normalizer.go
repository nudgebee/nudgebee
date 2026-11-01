package core

import (
	"fmt"
	"strings"
)

// NormalizeRegion folds the spellings one cloud region is stored under ("South
// Central US", "southcentralus") into its region code. The Azure key builder uses
// it for the key's location, and the region attribute rule below for the stored
// value, so the two always agree. A no-op on AWS and GCP region codes. It never
// merges regions: GCP us-east1 and AWS us-east-1 stay two values (#42970).
func NormalizeRegion(region string) string {
	return strings.ToLower(strings.ReplaceAll(region, " ", ""))
}

// attributeRules canonicalise a stored attribute's value, keyed by attribute name.
// Add a rule only for a measured duplicate (#42853: Azure stores some regions
// under their display name). Names, label values and cloud tags are
// case-sensitive and must never get one.
var attributeRules = map[string]func(string) string{
	"region": NormalizeRegion,
}

// filterRuleAliases name fields that hold another attribute's value: the
// ontology copies region into location for most types.
var filterRuleAliases = map[string]string{"location": "region"}

// filterValueVariants returns the spellings a filter value may be stored under:
// the value as given and, when a rule rewrites it, the canonical spelling. Both
// are needed because a node keeps the old spelling until its account rebuilds.
func filterValueVariants(key, value string) []string {
	rule, ok := attributeRules[key]
	if !ok {
		rule, ok = attributeRules[filterRuleAliases[key]]
	}
	if ok {
		if canonical := rule(value); canonical != value {
			return []string{value, canonical}
		}
	}
	return []string{value}
}

// jsonbContainsVariants is the SQL condition "column holds key=value under any of
// its spellings", with its args; placeholders start at $argCounter.
func jsonbContainsVariants(column, key, value string, argCounter int) (string, []interface{}, error) {
	variants := filterValueVariants(key, value)
	conds := make([]string, len(variants))
	args := make([]interface{}, len(variants))
	for i, v := range variants {
		filterJSON, err := marshalSingleKeyValue(key, v)
		if err != nil {
			return "", nil, err
		}
		conds[i] = fmt.Sprintf("%s @> $%d::jsonb", column, argCounter+i)
		args[i] = filterJSON
	}
	if len(conds) == 1 {
		return conds[0], args, nil
	}
	return "(" + strings.Join(conds, " OR ") + ")", args, nil
}

// filterValueMatches reports whether a stored value matches a filter value under
// any of its spellings; the in-memory twin of jsonbContainsVariants.
func filterValueMatches(key, stored, wanted string) bool {
	for _, v := range filterValueVariants(key, wanted) {
		if stored == v {
			return true
		}
	}
	return false
}

// normalizeAttributes applies the rules to one attribute map in place.
func normalizeAttributes(attrs map[string]interface{}) {
	if attrs == nil {
		return
	}
	for key, rule := range attributeRules {
		if v, ok := attrs[key].(string); ok {
			attrs[key] = rule(v)
		}
	}
}

// normalizeNodeAttributes applies the rules to every map a node is stored with.
// NewNode normalises properties before query_attributes and ontology_attributes
// are derived from them (the ontology copies region into fields with other
// names, such as location); SaveNodes calls this for nodes built without NewNode.
func normalizeNodeAttributes(node *DbNode) {
	normalizeAttributes(node.Properties)
	normalizeAttributes(node.QueryAttributes)
	normalizeAttributes(node.OntologyAttributes)
}
