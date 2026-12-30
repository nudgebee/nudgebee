package testenv

import (
	"slices"
	"strings"
	"unicode"
)

// ProjectK8sFields does to obj what the agent's get_resource `fields` param does
// (nudgebee/k8s-agent runner/pkg/kube/project_fields.go), for tests that check a
// caller's field list still covers everything its parser reads: parse a full
// fixture and its projection, and compare.
//
// Same rules: dotted camelCase paths; a path keeps the whole value at its last
// segment; on an array the rest of the path applies to each map element and other
// elements are kept; apiVersion, kind and metadata name/namespace/uid are always
// kept; a malformed path is ignored; no fields means the whole object.
func ProjectK8sFields(obj map[string]any, fields []string) map[string]any {
	if len(fields) == 0 {
		return obj
	}
	tree := map[string]any{}
	paths := append([]string{"apiVersion", "kind", "metadata.name", "metadata.namespace", "metadata.uid"}, fields...)
	for _, path := range paths {
		segments := strings.Split(path, ".")
		if slices.Contains(segments, "") {
			continue
		}
		node := tree
		for i, seg := range segments {
			child, seen := node[seg].(map[string]any)
			if seen && len(child) == 0 {
				break
			}
			if i == len(segments)-1 {
				node[seg] = map[string]any{}
				break
			}
			if !seen {
				child = map[string]any{}
				node[seg] = child
			}
			node = child
		}
	}
	return projectMap(obj, tree)
}

func projectMap(obj map[string]any, tree map[string]any) map[string]any {
	out := map[string]any{}
	for key, rawSub := range tree {
		value, ok := obj[key]
		if !ok {
			continue
		}
		sub := rawSub.(map[string]any)
		if len(sub) == 0 {
			out[key] = value
			continue
		}
		switch v := value.(type) {
		case map[string]any:
			out[key] = projectMap(v, sub)
		case []any:
			elems := make([]any, len(v))
			for i, e := range v {
				if m, ok := e.(map[string]any); ok {
					elems[i] = projectMap(m, sub)
				} else {
					elems[i] = e
				}
			}
			out[key] = elems
		}
	}
	return out
}

// AgentK8sObject is obj as get_resource with `fields` sends it: projected, then
// with keys snake_cased the agent's way (runner/pkg/kube/snake.go), leaving the
// keys of labels, annotations and data maps alone.
func AgentK8sObject(obj map[string]any, fields []string) map[string]any {
	return snakeKeys(ProjectK8sFields(obj, fields), "").(map[string]any)
}

var userDataFields = map[string]bool{
	"labels": true, "annotations": true, "match_labels": true, "node_selector": true,
	"data": true, "string_data": true, "binary_data": true, "sysctls": true,
}

func snakeKeys(v any, parent string) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			if userDataFields[parent] {
				out[k] = val
				continue
			}
			key := snakeCase(k)
			out[key] = snakeKeys(val, key)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = snakeKeys(item, parent)
		}
		return out
	default:
		return v
	}
}

func snakeCase(s string) string {
	if s == "" || strings.ContainsAny(s, "_./-:") {
		return s
	}
	runes := []rune(s)
	var b strings.Builder
	for i, r := range runes {
		if i > 0 && unicode.IsUpper(r) {
			prev := runes[i-1]
			if unicode.IsLower(prev) || unicode.IsDigit(prev) || (i+1 < len(runes) && unicode.IsLower(runes[i+1])) {
				b.WriteByte('_')
			}
		}
		b.WriteRune(unicode.ToLower(r))
	}
	return b.String()
}
