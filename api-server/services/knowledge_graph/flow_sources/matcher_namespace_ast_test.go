package flow_sources

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// nameOnlyMatchAllowList holds name-only MatchCriteria literals that are
// deliberately not guarded yet, keyed by "file:Receiver.function" (or
// "file:function" for a plain function), with the ticket that holds them back.
//
// Cloud/DNS enrichment stays as it is until #39266's shadow-mode measurement
// of the k8s-DNS ladder (currentMatch vs strictMatch) is reviewed: guarding
// any of these would change what that measurement compares against.
//
// FindWorkloadByName has no callers; it is left as it is, as in #40077.
var nameOnlyMatchAllowList = map[string]string{
	"matcher.go:NodeMatcher.FindWorkloadByName":                                 "no callers",
	"enrichment_strategies.go:K8sInternalDNSStrategy.matchByNameOnly":           "#39266",
	"enrichment_strategies.go:AWSHostnamePatternStrategy.matchByNameProperty":   "#39266",
	"enrichment_strategies.go:AzureHostnamePatternStrategy.matchByNameProperty": "#39266",
	"enrichment_strategies.go:GCPHostnamePatternStrategy.matchByNameProperty":   "#39266",
	"enrichment_strategies.go:GenericNameStrategy.Match":                        "#39266",
	"cloud_enrichment.go:CloudEnricher.EnrichExternalServices":                  "#39266",
}

// TestMatchCriteriaNameLookupsDeclareNamespace is a tripwire against the
// name-only-match bug class (#34692, #34698, #35168, #37205, #37373, #39266,
// nb-39546, nb-40076): every MatchCriteria literal in this package that
// matches on a name path must either match on namespace too, pass
// ObservedNamespace, or — when the caller has no namespace — say
// RejectAmbiguous: true or NamespaceAgnostic: true.
//
// It reads composite literals only, so it is a tripwire, not a proof: a
// literal that sets ObservedNamespace to an empty variable, or criteria
// assembled field by field after the literal, both pass.
func TestMatchCriteriaNameLookupsDeclareNamespace(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}

	fset := token.NewFileSet()
	checked := 0
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		src, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		file, err := parser.ParseFile(fset, path, src, 0)
		if err != nil {
			t.Fatal(err)
		}

		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			allowKey := path + ":" + funcKey(fn)
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				for _, lit := range matchCriteriaLiterals(n) {
					checked++
					if !nameOnlyWithoutNamespace(lit) {
						continue
					}
					if _, allowed := nameOnlyMatchAllowList[allowKey]; allowed {
						continue
					}
					t.Errorf("%s (%s): MatchCriteria matches on name without a namespace. "+
						"Set ObservedNamespace to the observed namespace; if the caller genuinely has "+
						"none, set RejectAmbiguous: true (refuse a name found in two namespaces) or "+
						"NamespaceAgnostic: true (name-only is intended).", fset.Position(lit.Pos()), allowKey)
				}
				return true
			})
		}
	}

	if checked == 0 {
		t.Fatal("found no MatchCriteria literals; the tripwire is not looking at the right files")
	}
}

// funcKey names fn as "Receiver.function" for a method, else "function".
func funcKey(fn *ast.FuncDecl) string {
	if fn.Recv == nil || len(fn.Recv.List) == 0 {
		return fn.Name.Name
	}
	recv := fn.Recv.List[0].Type
	if star, ok := recv.(*ast.StarExpr); ok {
		recv = star.X
	}
	if id, ok := recv.(*ast.Ident); ok {
		return id.Name + "." + fn.Name.Name
	}
	return fn.Name.Name
}

// matchCriteriaLiterals returns the MatchCriteria literals n introduces: a
// MatchCriteria{...} itself, or the type-elided elements of a
// []MatchCriteria{{...}, ...}.
func matchCriteriaLiterals(n ast.Node) []*ast.CompositeLit {
	lit, ok := n.(*ast.CompositeLit)
	if !ok {
		return nil
	}
	if isIdent(lit.Type, "MatchCriteria") {
		return []*ast.CompositeLit{lit}
	}
	arr, ok := lit.Type.(*ast.ArrayType)
	if !ok || !isIdent(arr.Elt, "MatchCriteria") {
		return nil
	}
	var out []*ast.CompositeLit
	for _, elt := range lit.Elts {
		if el, ok := elt.(*ast.CompositeLit); ok && el.Type == nil {
			out = append(out, el)
		}
	}
	return out
}

func nameOnlyWithoutNamespace(lit *ast.CompositeLit) bool {
	matchesName, matchesNamespace := false, false
	for _, elt := range lit.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		switch {
		case isIdent(kv.Key, "ObservedNamespace"):
			return false
		case isIdent(kv.Key, "NamespaceAgnostic") && isIdent(kv.Value, "true"):
			return false
		case isIdent(kv.Key, "RejectAmbiguous") && isIdent(kv.Value, "true"):
			return false
		case isIdent(kv.Key, "PropertyMatches"):
			for _, p := range propertyPaths(kv.Value) {
				switch p {
				// getPropertyValue reads a top-level path from properties, so
				// both spellings of each path reach the same property.
				case "name", "properties.name", "service_name", "properties.service_name":
					matchesName = true
				case "namespace", "properties.namespace":
					matchesNamespace = true
				}
			}
		}
	}
	return matchesName && !matchesNamespace
}

// propertyPaths returns the string-literal PropertyPath values in a
// []PropertyMatch{...} literal.
func propertyPaths(expr ast.Expr) []string {
	list, ok := expr.(*ast.CompositeLit)
	if !ok {
		return nil
	}
	var paths []string
	for _, elt := range list.Elts {
		pm, ok := elt.(*ast.CompositeLit)
		if !ok {
			continue
		}
		for _, f := range pm.Elts {
			kv, ok := f.(*ast.KeyValueExpr)
			if !ok || !isIdent(kv.Key, "PropertyPath") {
				continue
			}
			if bl, ok := kv.Value.(*ast.BasicLit); ok && bl.Kind == token.STRING {
				if v, err := strconv.Unquote(bl.Value); err == nil {
					paths = append(paths, v)
				}
			}
		}
	}
	return paths
}

func isIdent(expr ast.Expr, name string) bool {
	id, ok := expr.(*ast.Ident)
	return ok && id.Name == name
}
