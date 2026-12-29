package db

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// lastConnectedAtWrite matches an assignment to the column in SQL (`SET ...
// last_connected_at = NOW()`), not a comparison such as `last_connected_at <= $5`.
var lastConnectedAtWrite = regexp.MustCompile(`last_connected_at\s*=[^=]`)

// last_connected_at identifies a relay session: the disconnect write applies only
// while it still equals the session's own connect stamp. Any other write to it makes
// the session look newer than itself, so a stopped agent stays CONNECTED until the
// api-server cron. That has now happened twice (k8s telemetry, #41927; proxy
// datasource health, #44930). Only UpdateRelayConnectionStatus may write it.
//
// It matches `last_connected_at =` inside one string literal, in functions and in
// package-level consts and vars. It does not see a write split across literals, an
// INSERT column list, or one outside this package (none exist for relay agents).
func TestOnlyRelayConnectionStatusWritesLastConnectedAt(t *testing.T) {
	files, err := filepath.Glob("*.go")
	require.NoError(t, err)

	writers := map[string]bool{}
	fset := token.NewFileSet()
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		require.NoError(t, err, name)
		for _, decl := range f.Decls {
			owner := "package-level declaration in " + name
			if fn, ok := decl.(*ast.FuncDecl); ok {
				owner = fn.Name.Name
			}
			ast.Inspect(decl, func(n ast.Node) bool {
				lit, ok := n.(*ast.BasicLit)
				if ok && lit.Kind == token.STRING && lastConnectedAtWrite.MatchString(lit.Value) {
					writers[owner] = true
				}
				return true
			})
		}
	}

	got := make([]string, 0, len(writers))
	for name := range writers {
		got = append(got, name)
	}
	sort.Strings(got)
	assert.Equal(t, []string{"UpdateRelayConnectionStatus"}, got,
		"only UpdateRelayConnectionStatus may write agent.last_connected_at; record liveness in connection_status.relayLastSeenAt instead")
}

func TestLastConnectedAtWritePattern(t *testing.T) {
	assert.True(t, lastConnectedAtWrite.MatchString("last_connected_at = NOW()"))
	assert.True(t, lastConnectedAtWrite.MatchString("last_connected_at=NOW()"))
	assert.False(t, lastConnectedAtWrite.MatchString("prev.last_connected_at <= $5"))
	assert.False(t, lastConnectedAtWrite.MatchString("last_connected_at == x"))
	assert.False(t, lastConnectedAtWrite.MatchString("SELECT last_connected_at FROM agent"))
}
