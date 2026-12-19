package observability

import (
	"sort"

	"nudgebee/services/query"
)

// expandListOperators rewrites the _in / _not_in filters of a where clause for a log
// source that does not render them itself (its GetSupportedOperators omits them):
// `ns _in [a, b]` becomes `ns = a OR ns = b`, and `ns _not_in [a, b]` becomes
// `ns != a AND ns != b`. The UI sends these lists for several chips on one label, which
// mean OR (or "none of") for every provider; most log sources render _or but not the
// list operators, and would otherwise reject the filter. A source that advertises an
// operator receives it unchanged.
func expandListOperators(where query.QueryWhereClause, source LogSource) query.QueryWhereClause {
	native := map[query.BinaryWhereClauseType]bool{}
	for _, op := range source.GetSupportedOperators() {
		native[query.BinaryWhereClauseType(op)] = true
	}
	if native[query.In] && native[query.NotIn] {
		return where
	}
	return expandListOperatorsIn(where, native)
}

func expandListOperatorsIn(where query.QueryWhereClause, native map[query.BinaryWhereClauseType]bool) query.QueryWhereClause {
	out := query.QueryWhereClause{}
	for _, c := range where.And {
		out.And = append(out.And, expandListOperatorsIn(c, native))
	}
	for _, c := range where.Or {
		out.Or = append(out.Or, expandListOperatorsIn(c, native))
	}
	if where.Not != nil {
		not := expandListOperatorsIn(*where.Not, native)
		out.Not = &not
	}

	kept := query.BinaryWhereClause{}
	var expanded []query.QueryWhereClause
	fields := make([]string, 0, len(where.Binary))
	for field := range where.Binary {
		fields = append(fields, field)
	}
	sort.Strings(fields)
	for _, field := range fields {
		ops := where.Binary[field]
		opNames := make([]string, 0, len(ops))
		for op := range ops {
			opNames = append(opNames, string(op))
		}
		sort.Strings(opNames)
		for _, name := range opNames {
			op := query.BinaryWhereClauseType(name)
			val := ops[op]
			if (op == query.In || op == query.NotIn) && !native[op] {
				if clause, ok := listAsBinaries(field, op, val); ok {
					expanded = append(expanded, clause)
					continue
				}
			}
			if kept[field] == nil {
				kept[field] = map[query.BinaryWhereClauseType]any{}
			}
			kept[field][op] = val
		}
	}
	if len(expanded) == 0 {
		out.Binary = where.Binary
		return out
	}
	if len(kept) > 0 {
		out.Binary = kept
	}
	// The rest of this clause stays one unit; the rewritten lists are ANDed beside it.
	if len(out.Binary) == 0 && len(out.And) == 0 && len(out.Or) == 0 && out.Not == nil {
		if len(expanded) == 1 {
			return expanded[0]
		}
		return query.QueryWhereClause{And: expanded}
	}
	return query.QueryWhereClause{And: append([]query.QueryWhereClause{out}, expanded...)}
}

// listAsBinaries renders one list filter as an OR of _eq (for _in) or an AND of _neq
// (for _not_in). It leaves the filter alone (false) when the value is not a non-empty
// list, so the source reports it as it would have.
func listAsBinaries(field string, op query.BinaryWhereClauseType, val any) (query.QueryWhereClause, bool) {
	var values []any
	switch v := val.(type) {
	case []any:
		values = v
	case []string:
		for _, s := range v {
			values = append(values, s)
		}
	default:
		return query.QueryWhereClause{}, false
	}
	if len(values) == 0 {
		return query.QueryWhereClause{}, false
	}
	single := query.Eq
	if op == query.NotIn {
		single = query.Nq
	}
	// Values arrive from JSON as strings, numbers or booleans; each is a valid _eq /
	// _neq operand as it is.
	terms := make([]query.QueryWhereClause, len(values))
	for i, v := range values {
		terms[i] = query.QueryWhereClause{Binary: query.BinaryWhereClause{field: {single: v}}}
	}
	if len(terms) == 1 {
		return terms[0], true
	}
	if op == query.NotIn {
		return query.QueryWhereClause{And: terms}, true
	}
	return query.QueryWhereClause{Or: terms}, true
}
