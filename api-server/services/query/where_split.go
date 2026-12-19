package query

import (
	"fmt"

	"github.com/samber/lo"
)

// splitWhereByColumns separates the filters on matchColumns from the rest of
// where, so a DefGenerator can push them somewhere the outer query can't reach
// (a subquery, a CTE, an EXISTS).
//
// Only _and is split child by child, because AND distributes. An _or or _not
// subtree moves to matched only when every column in it is in matchColumns;
// otherwise it stays whole in remaining. Splitting it would change its meaning:
// a OR b would become a AND b, and NOT(a AND b) would become NOT a AND NOT b
// (#43351).
//
// A matched column left in remaining that way must still be one the outer query
// can evaluate. Where it isn't, the caller rejects the request with
// rejectUnsplitColumns rather than evaluating it against the wrong column.
func splitWhereByColumns(where QueryWhereClause, matchColumns []string) (matched QueryWhereClause, remaining QueryWhereClause) {
	matched = QueryWhereClause{Binary: make(BinaryWhereClause)}
	remaining = QueryWhereClause{Binary: make(BinaryWhereClause)}

	for col, clauses := range where.Binary {
		if lo.Contains(matchColumns, col) {
			matched.Binary[col] = clauses
		} else {
			remaining.Binary[col] = clauses
		}
	}

	for _, andClause := range where.And {
		matchChild, restChild := splitWhereByColumns(andClause, matchColumns)
		if hasFilters(matchChild) {
			matched.And = append(matched.And, matchChild)
		}
		if hasFilters(restChild) {
			remaining.And = append(remaining.And, restChild)
		}
	}

	if len(where.Or) > 0 {
		allMatch := true
		for _, orClause := range where.Or {
			if !whereColumnsAllIn(orClause, matchColumns) {
				allMatch = false
				break
			}
		}
		if allMatch {
			matched.Or = append(matched.Or, where.Or...)
		} else {
			remaining.Or = append(remaining.Or, where.Or...)
		}
	}

	if where.Not != nil {
		if whereColumnsAllIn(*where.Not, matchColumns) {
			matched.Not = where.Not
		} else {
			remaining.Not = where.Not
		}
	}

	return matched, remaining
}

// whereColumnsAllIn reports whether every Binary column in the clause tree
// belongs to matchColumns.
func whereColumnsAllIn(where QueryWhereClause, matchColumns []string) bool {
	for col := range where.Binary {
		if !lo.Contains(matchColumns, col) {
			return false
		}
	}
	for _, andClause := range where.And {
		if !whereColumnsAllIn(andClause, matchColumns) {
			return false
		}
	}
	for _, orClause := range where.Or {
		if !whereColumnsAllIn(orClause, matchColumns) {
			return false
		}
	}
	if where.Not != nil {
		if !whereColumnsAllIn(*where.Not, matchColumns) {
			return false
		}
	}
	return true
}

// rejectUnsplitColumns returns an error when remaining still filters on one of
// columns. splitWhereByColumns leaves a column there only when it sits in an
// _or or _not together with other columns. Use it for columns the outer query
// can't evaluate correctly, so the request fails instead of returning rows
// filtered on something else.
func rejectUnsplitColumns(table string, remaining QueryWhereClause, columns ...string) error {
	for _, col := range columns {
		if whereReferencesColumns(remaining, map[string]bool{col: true}) {
			return fmt.Errorf("%s: the %s filter can't be combined with filters on other columns inside _or or _not", table, col)
		}
	}
	return nil
}

// rejectNestedFlagColumns returns an error when matched filters on one of
// columns anywhere but its top-level Binary map. Some generators read a flag
// column only from there (matched.Binary[col]), so a copy under _and, _or or
// _not would otherwise be dropped without a trace.
func rejectNestedFlagColumns(table string, matched QueryWhereClause, columns ...string) error {
	nested := QueryWhereClause{And: matched.And, Or: matched.Or, Not: matched.Not}
	for _, col := range columns {
		if whereReferencesColumns(nested, map[string]bool{col: true}) {
			return fmt.Errorf("%s: the %s filter must be a top-level filter, not inside _and, _or or _not", table, col)
		}
	}
	return nil
}
