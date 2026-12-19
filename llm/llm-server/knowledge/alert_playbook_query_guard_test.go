package knowledge

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// Alert playbook rows live in llm_knowledgebases (kb_type alert_playbook) but are
// internal state of event analysis: no knowledge-base read may show one and no
// knowledge-base write may change one. This test reads every SQL string in the
// server's non-test Go code that names llm_knowledgebases and requires each to
// leave those rows out in one of three ways:
//
//  1. its function scopes the query through a helper that leaves them out:
//     KBAccountScope (account reads) or resolveKBForWrite (the write gate,
//     whose owner read does not find a playbook row);
//  2. its own WHERE / JOIN carries a kb_type predicate that excludes the type
//     ("kb_type = 'manual'", "kb_type <> 'alert_playbook'", ...). A kb_type
//     column that is only selected or set does not count;
//  3. it is on alertPlaybookQueryAllowlist, keyed by file and function, with
//     the reason it cannot reach a playbook row.
//
// A new query fails here with its file and line until it does one of the three.
// The check is textual: the reasons on the allowlist are what a reviewer reads.

// alertPlaybookQueryGates are the helpers of rule 1.
var alertPlaybookQueryGates = []string{"KBAccountScope", "resolveKBForWrite"}

// alertPlaybookOwnerFiles are the feature's own data access: the only code that
// reads and writes playbook rows. Paths are relative to llm/llm-server.
var alertPlaybookOwnerFiles = []string{"events/playbook_*.go"}

// alertPlaybookQueryAllowlist is rule 3: "<file>:<function>" (methods as
// Type.Method, package-level values by name) to the reason the query cannot
// reach an alert playbook row.
var alertPlaybookQueryAllowlist = map[string]string{
	// Org-only: a playbook row always has an account.
	"knowledge/knowledgebase_org.go:SetKBAccountOverride":       "reads an organisation KB only (account_id IS NULL)",
	"knowledge/knowledgebase_org.go:ListKBAccountOverrides":     "reads an organisation KB only (account_id IS NULL)",
	"knowledge/knowledgebase_org.go:invalidateIfOrgKBNameClash": "reads organisation KB names only (account_id IS NULL), to clear caches",
	"knowledge/knowledgebase_sync.go:ensureKBForIntegration":    "keyed by integration_id on the organisation row; a playbook has no integration",

	// Keyed by the row the caller already owns or just wrote.
	"knowledge/knowledgebase_visibility.go:KBMappingsJoin":      "virtual mapping rows for the organisation ids from the visibility rows, which leave playbooks out; every caller also applies KBAccountScope",
	"knowledge/knowledgebase_org.go:kbNameTaken":                "name clash check on a name the user typed; a playbook name fails the user name rule, so it can never be one",
	"knowledge/knowledgebase_service.go:kbFullRowSelect":        "row select without a WHERE; every caller adds KBAccountScope or account_id IS NULL",
	"knowledge/knowledgebase_service.go:createKnowledgebase":    "name check on a user-typed name (playbook names fail the name rule), the insert of a manual row, and the read-back of that new row",
	"knowledge/knowledgebase_service.go:updateKBStatus":         "status of a KB id the caller resolved through a gated read or its own insert",
	"knowledge/knowledgebase_service.go:updateKBStatusError":    "status of a KB id the caller resolved through a gated read or its own insert",
	"knowledge/knowledgebase_always_load.go:validateAlwaysLoad": "only called by MapKBToAgent after its KBAccountScope check of the same id",
	"knowledge/knowledgebase_pdf.go:resolveKBIngestPayload":     "filename of a PDF id indexed by a gated write (create or resolveKBForWrite)",
	"knowledge/knowledgebase_sync.go:recoverStuckKBs":           "only rows in status processing; a playbook row is written active and never indexed",
	"knowledge/skill_sources.go:skillSourceSelect":              "counts rows of a skill source (source_id); a playbook has no source",
	"knowledge/skill_sources.go:UpdateSkillSourceVisibility":    "rows of a skill source (source_id); a playbook has no source",
	"knowledge/skill_sources.go:applySourceVisibility":          "an id from a skill source's rows or its own insert",
	"knowledge/skill_sources.go:deleteSkillSourceRows":          "rows of a skill source (source_id); a playbook has no source",
	"knowledge/skill_sources.go:syncSkillSource":                "rows of a skill source (source_id), and its own insert of a manual row",
	"knowledge/skill_sources.go:sourceHasFailedSkills":          "rows of a skill source (source_id); a playbook has no source",

	// Other services' reads keyed by something a playbook never has.
	"agents/core/conversation_dao.go:ConversationDao.ListAgentReferences": "joins the references an account's conversations recorded by KB uuid; the reference to a playbook is recorded under an id that is not a uuid",
}

// knownSQLConstants are identifiers whose value the scan substitutes when a
// query is built by concatenation.
var knownSQLConstants = map[string]string{
	"KBTypeAlertPlaybook": KBTypeAlertPlaybook,
	"KBTypeManual":        KBTypeManual,
	"KBTypeIntegration":   KBTypeIntegration,
}

type kbQuerySite struct {
	file, fn string
	line     int
	sql      string
	gated    bool
}

func TestKnowledgebaseQueriesLeaveOutAlertPlaybooks(t *testing.T) {
	sites := scanKnowledgebaseQueries(t, "..")
	require.NotEmpty(t, sites, "the scan found no llm_knowledgebases query; is the root right?")

	used := map[string]bool{}
	for _, s := range sites {
		key := s.file + ":" + s.fn
		switch {
		case ownedByPlaybookDAO(s.file):
			used[s.file] = true
		case s.gated, excludesAlertPlaybook(s.sql):
		default:
			if _, ok := alertPlaybookQueryAllowlist[key]; ok {
				used[key] = true
				continue
			}
			t.Errorf("llm/llm-server/%s:%d (%s): a query on llm_knowledgebases can reach alert playbook rows. "+
				"Scope it with KBAccountScope, add a kb_type predicate that excludes 'alert_playbook', "+
				"or allowlist %q with the reason it cannot reach one", s.file, s.line, s.fn, key)
		}
	}
	for key := range alertPlaybookQueryAllowlist {
		if !used[key] {
			t.Errorf("alertPlaybookQueryAllowlist has %q, which no longer has an unscoped llm_knowledgebases query; remove it", key)
		}
	}
	for _, pattern := range alertPlaybookOwnerFiles {
		matched := false
		for file := range used {
			if ok, _ := path.Match(pattern, file); ok {
				matched = true
			}
		}
		if !matched {
			t.Errorf("alertPlaybookOwnerFiles has %q, which matches no file with an llm_knowledgebases query; update it", pattern)
		}
	}
}

func ownedByPlaybookDAO(file string) bool {
	return slices.ContainsFunc(alertPlaybookOwnerFiles, func(p string) bool {
		ok, _ := path.Match(p, file)
		return ok
	})
}

// excludesAlertPlaybook reports whether sql's WHERE or JOIN part has a kb_type
// predicate that leaves alert playbook rows out.
var (
	sqlFilterStart  = regexp.MustCompile(`(?i)\b(WHERE|JOIN)\b`)
	kbTypePredicate = regexp.MustCompile(`(?i)\bkb_type\b(?:\s*,\s*'[a-z_]*'\s*\))?\s*(<>|!=|=|NOT\s+IN|IN)\s*(\([^)]*\)|'[a-z_]*')`)
	sqlQuoted       = regexp.MustCompile(`'([a-z_]*)'`)
)

func excludesAlertPlaybook(sql string) bool {
	start := sqlFilterStart.FindStringIndex(sql)
	if start == nil {
		return false
	}
	for _, m := range kbTypePredicate.FindAllStringSubmatch(sql[start[0]:], -1) {
		op := strings.ToUpper(strings.Join(strings.Fields(m[1]), " "))
		var values []string
		for _, q := range sqlQuoted.FindAllStringSubmatch(m[2], -1) {
			values = append(values, q[1])
		}
		hasPlaybook := slices.Contains(values, KBTypeAlertPlaybook)
		switch op {
		case "=", "IN":
			if len(values) > 0 && !hasPlaybook {
				return true
			}
		case "<>", "!=", "NOT IN":
			if hasPlaybook {
				return true
			}
		}
	}
	return false
}

func TestExcludesAlertPlaybook(t *testing.T) {
	for sql, want := range map[string]bool{
		`SELECT id FROM llm_knowledgebases WHERE id = $1 AND kb_type <> 'alert_playbook'`:         true,
		`SELECT id FROM llm_knowledgebases kb WHERE COALESCE(kb.kb_type, 'manual') = 'manual'`:    true,
		`UPDATE llm_knowledgebases kb SET status = 'x' WHERE kb.kb_type = 'integration'`:          true,
		`SELECT 1 FROM llm_knowledgebases WHERE kb_type NOT IN ('alert_playbook', 'integration')`: true,
		`SELECT 1 FROM llm_knowledgebases WHERE kb_type IN ('manual', 'integration')`:             true,
		`SELECT kb_type FROM llm_knowledgebases WHERE id = $1`:                                    false,
		`UPDATE llm_knowledgebases SET kb_type = 'manual' WHERE id = $1`:                          false,
		`SELECT 1 FROM llm_knowledgebases WHERE kb_type <> 'integration'`:                         false,
		`SELECT 1 FROM llm_knowledgebases WHERE kb_type = 'alert_playbook'`:                       false,
		`SELECT 1 FROM llm_knowledgebases WHERE kb_type IN ('manual', 'alert_playbook')`:          false,
		`SELECT 1 FROM llm_knowledgebases WHERE kb_type = $2`:                                     false,
		`INSERT INTO llm_knowledgebases (kb_type) VALUES ('manual')`:                              false,
	} {
		if got := excludesAlertPlaybook(sql); got != want {
			t.Errorf("excludesAlertPlaybook(%q) = %v, want %v", sql, got, want)
		}
	}
}

// scanKnowledgebaseQueries returns every SQL string under root that names
// llm_knowledgebases, with the function it is in and whether that function
// calls a gate.
func scanKnowledgebaseQueries(t *testing.T, root string) []kbQuerySite {
	t.Helper()
	var sites []kbQuerySite
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			name := d.Name()
			if p != root && (strings.HasPrefix(name, ".") || name == "vendor" || name == "testdata" || name == "node_modules") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, p, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		for _, decl := range f.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				if d.Body == nil {
					continue
				}
				gated := callsQueryGate(d.Body)
				for _, s := range sqlStringsIn(fset, d.Body) {
					s.file, s.fn, s.gated = rel, funcKey(d), gated
					sites = append(sites, s)
				}
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					vs, ok := spec.(*ast.ValueSpec)
					if !ok {
						continue
					}
					for i, value := range vs.Values {
						name := vs.Names[min(i, len(vs.Names)-1)].Name
						for _, s := range sqlStringsIn(fset, value) {
							s.file, s.fn = rel, name
							sites = append(sites, s)
						}
					}
				}
			}
		}
		return nil
	})
	require.NoError(t, err)
	return sites
}

func funcKey(d *ast.FuncDecl) string {
	if d.Recv == nil || len(d.Recv.List) == 0 {
		return d.Name.Name
	}
	typ := d.Recv.List[0].Type
	if star, ok := typ.(*ast.StarExpr); ok {
		typ = star.X
	}
	switch x := typ.(type) {
	case *ast.IndexExpr:
		typ = x.X
	case *ast.IndexListExpr:
		typ = x.X
	}
	if id, ok := typ.(*ast.Ident); ok {
		return id.Name + "." + d.Name.Name
	}
	return d.Name.Name
}

func callsQueryGate(body ast.Node) bool {
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || found {
			return !found
		}
		var name string
		switch fn := call.Fun.(type) {
		case *ast.Ident:
			name = fn.Name
		case *ast.SelectorExpr:
			name = fn.Sel.Name
		}
		if slices.Contains(alertPlaybookQueryGates, name) {
			found = true
		}
		return !found
	})
	return found
}

// sqlStringsIn returns the strings in n that name llm_knowledgebases. A query
// concatenated from parts is read as one string: its literals, the known
// constants, and "?" for anything else.
func sqlStringsIn(fset *token.FileSet, n ast.Node) []kbQuerySite {
	var out []kbQuerySite
	var visit func(ast.Node) bool
	visit = func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.BinaryExpr:
			if x.Op != token.ADD {
				return true
			}
			var parts []ast.Expr
			flattenConcat(x, &parts)
			var b strings.Builder
			line := 0
			for _, p := range parts {
				text, ok := constantText(p)
				if !ok {
					b.WriteString(" ? ")
					ast.Inspect(p, visit)
					continue
				}
				if line == 0 && strings.Contains(text, "llm_knowledgebases") {
					line = fset.Position(p.Pos()).Line
				}
				b.WriteString(text)
			}
			if line != 0 {
				out = append(out, kbQuerySite{line: line, sql: b.String()})
			}
			return false
		case *ast.BasicLit:
			if text, ok := constantText(x); ok && strings.Contains(text, "llm_knowledgebases") {
				out = append(out, kbQuerySite{line: fset.Position(x.Pos()).Line, sql: text})
			}
		}
		return true
	}
	ast.Inspect(n, visit)
	return out
}

func flattenConcat(e ast.Expr, parts *[]ast.Expr) {
	if b, ok := e.(*ast.BinaryExpr); ok && b.Op == token.ADD {
		flattenConcat(b.X, parts)
		flattenConcat(b.Y, parts)
		return
	}
	if p, ok := e.(*ast.ParenExpr); ok {
		flattenConcat(p.X, parts)
		return
	}
	*parts = append(*parts, e)
}

func constantText(e ast.Expr) (string, bool) {
	switch x := e.(type) {
	case *ast.BasicLit:
		if x.Kind != token.STRING {
			return "", false
		}
		s, err := strconv.Unquote(x.Value)
		return s, err == nil
	case *ast.Ident:
		v, ok := knownSQLConstants[x.Name]
		return v, ok
	case *ast.SelectorExpr:
		v, ok := knownSQLConstants[x.Sel.Name]
		return v, ok
	}
	return "", false
}
