package observability

import (
	"slices"
	"strings"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql/parser"

	"nudgebee/services/common"
)

// scopeRuleExprToEvent narrows an alert rule's expression to the one object the
// event fired for, and reports whether it did.
//
// The prometheus auto action re-runs the rule over the event's window. A rule that
// aggregates per object across a whole metric scans every object to draw one: an
// HTTP error-rate rule `sum by (namespace, workload)` over a cluster's request
// counters read 409M samples and held 19.5M in memory for a 70-minute card, and
// each re-occurrence of the event ran it again, which OOM-killed Prometheus
// (#43354). Scoped to the event's workload, it read 15.5M and held 0.74M, with the
// same value.
//
// It only scopes when that cannot change the event's own series: every selector
// must sit under an aggregation whose `by` keeps all the labels being matched.
// An aggregation combines only series that agree on its `by` labels, so dropping
// the inputs of other groups leaves this group's output as it was. A selector
// outside such an aggregation (`... and on(ns) kube_namespace_labels{...}`), a
// `without` aggregation, label_replace/label_join (which can invent the label) and
// absent (which answers for missing series) all leave the expression unscoped.
//
// The values come from SeriesMatchLabels, so a pod alert matches on the pod it
// named rather than the workload name the event was rewritten to. Labels the
// platform adds (kind, nb_*) are never used. The caller still has to fall back to
// the unscoped expression when the scoped one returns nothing: an event label can
// differ from the series label of the same name in ways this cannot see.
func scopeRuleExprToEvent(expr string, eventLabels map[string]string) (string, bool) {
	root, err := promQLParser.ParseExpr(expr)
	if err != nil {
		return expr, false
	}

	var groupings [][]string
	unsafe := false
	parser.Inspect(root, func(node parser.Node, _ []parser.Node) error {
		switch n := node.(type) {
		case *parser.AggregateExpr:
			if n.Without {
				unsafe = true
			}
			groupings = append(groupings, n.Grouping)
		case *parser.Call:
			switch n.Func.Name {
			// scalar() is NaN unless its input is one series, so how many groups
			// it sees decides its value.
			case "label_replace", "label_join", "absent", "absent_over_time", "scalar":
				unsafe = true
			}
		}
		return nil
	})
	if unsafe || len(groupings) == 0 {
		return expr, false
	}

	values := common.SeriesMatchLabels(eventLabels)
	var scope []*labels.Matcher
	for _, name := range groupings[0] {
		value := values[name]
		if value == "" || name == "kind" || strings.HasPrefix(name, "nb_") || !inEvery(groupings[1:], name) {
			continue
		}
		scope = append(scope, labels.MustNewMatcher(labels.MatchEqual, name, value))
	}
	if len(scope) == 0 {
		return expr, false
	}

	// A binary operation must also pair series on the scoped labels: `and on()`
	// keeps the left side when any right-hand group exists, so narrowing the
	// right side to one group changes the answer.
	covered := true
	parser.Inspect(root, func(node parser.Node, path []parser.Node) error {
		switch n := node.(type) {
		case *parser.VectorSelector:
			if !underGroupingWith(path, scope) {
				covered = false
			}
		case *parser.BinaryExpr:
			if !matchesOnScope(n.VectorMatching, scope) {
				covered = false
			}
		}
		return nil
	})
	if !covered {
		return expr, false
	}

	parser.Inspect(root, func(node parser.Node, _ []parser.Node) error {
		if selector, ok := node.(*parser.VectorSelector); ok {
			for _, m := range scope {
				if !hasMatcher(selector.LabelMatchers, m) {
					selector.LabelMatchers = append(selector.LabelMatchers, m)
				}
			}
		}
		return nil
	})
	return root.String(), true
}

func inEvery(groupings [][]string, name string) bool {
	for _, g := range groupings {
		if !slices.Contains(g, name) {
			return false
		}
	}
	return true
}

// matchesOnScope reports whether a binary operation pairs its sides on every
// scoped label. No matching clause pairs on all labels; on(...) must list them,
// ignoring(...) must not.
func matchesOnScope(m *parser.VectorMatching, scope []*labels.Matcher) bool {
	if m == nil {
		return true
	}
	for _, s := range scope {
		listed := slices.Contains(m.MatchingLabels, s.Name)
		if m.On != listed {
			return false
		}
	}
	return true
}

// underGroupingWith reports whether one of the selector's ancestors is an
// aggregation that groups by every scoped label.
func underGroupingWith(path []parser.Node, scope []*labels.Matcher) bool {
	for _, ancestor := range path {
		agg, ok := ancestor.(*parser.AggregateExpr)
		if !ok || agg.Without {
			continue
		}
		all := true
		for _, m := range scope {
			if !slices.Contains(agg.Grouping, m.Name) {
				all = false
				break
			}
		}
		if all {
			return true
		}
	}
	return false
}
