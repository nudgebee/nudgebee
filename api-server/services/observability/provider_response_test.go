package observability

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"

	"nudgebee/services/config"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReadProviderBody(t *testing.T) {
	prev := config.Config.ObservabilityProviderMaxResponseBytes
	t.Cleanup(func() { config.Config.ObservabilityProviderMaxResponseBytes = prev })
	config.Config.ObservabilityProviderMaxResponseBytes = 8

	b, err := readProviderBody(strings.NewReader("12345678"))
	require.NoError(t, err, "exactly the limit passes")
	assert.Equal(t, "12345678", string(b))

	b, err = readProviderBody(strings.NewReader("123456789"))
	require.ErrorIs(t, err, ErrProviderResponseTooLarge)
	assert.Contains(t, err.Error(), "over the 8 bytes limit; narrow the time range or the query")
	assert.Nil(t, b, "a body cut at the cap is not usable, so none is returned")

	b, err = readProviderBody(iotest.TimeoutReader(strings.NewReader("1234")))
	require.Error(t, err)
	assert.Nil(t, b, "a failed read returns no bytes either")

	for _, off := range []int64{0, -1} {
		config.Config.ObservabilityProviderMaxResponseBytes = off
		b, err = readProviderBody(strings.NewReader("123456789"))
		require.NoError(t, err, "a cap of %d turns the check off", off)
		assert.Len(t, b, 9)
	}
}

// Every provider response in this package is read with a size cap. An
// uncapped io.ReadAll or a streamed body lets one raw query grow the pod's
// memory without bound; use readProviderBody, cappedProviderBody for streaming
// decoders, or io.LimitReader for a purpose-specific cap. Parsed
// with go/ast, so a body held in a variable (r := resp.Body; io.ReadAll(r)) or
// a multi-line call is caught too.
func TestProviderResponsesAreReadWithACap(t *testing.T) {
	files, err := filepath.Glob("*.go")
	require.NoError(t, err)
	fset := token.NewFileSet()
	for _, f := range files {
		// The helper itself reads uncapped only when the cap is turned off.
		if strings.HasSuffix(f, "_test.go") || f == "provider_response.go" {
			continue
		}
		file, err := parser.ParseFile(fset, f, nil, 0)
		require.NoError(t, err)
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || !isPkgCall(call, "ReadAll", "io", "ioutil") {
				return true
			}
			if len(call.Args) == 1 {
				if inner, ok := call.Args[0].(*ast.CallExpr); ok && isPkgCall(inner, "LimitReader", "io") {
					return true
				}
			}
			t.Errorf("%s: io.ReadAll without a size cap; use readProviderBody or io.LimitReader", fset.Position(call.Pos()))
			return true
		})
		// A body handed to anything else (json.NewDecoder, bufio.NewScanner, a
		// decoder helper) is streamed without a cap; wrap it in cappedProviderBody.
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			if id, ok := call.Fun.(*ast.Ident); ok && (id.Name == "readProviderBody" || id.Name == "cappedProviderBody") {
				return true
			}
			// io.LimitReader is a purpose-specific cap; fmt formats the reader
			// value into a message without reading it.
			if isPkgCall(call, "LimitReader", "io") || isPkgCall(call, "Errorf", "fmt") || isPkgCall(call, "Sprintf", "fmt") {
				return true
			}
			for _, arg := range call.Args {
				if sel, ok := arg.(*ast.SelectorExpr); ok && sel.Sel.Name == "Body" {
					t.Errorf("%s: response body read without a size cap; wrap it in cappedProviderBody or use readProviderBody", fset.Position(arg.Pos()))
				}
			}
			return true
		})
	}
}

// isPkgCall reports a call of pkg.name for any of the given package names.
func isPkgCall(call *ast.CallExpr, name string, pkgs ...string) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != name {
		return false
	}
	id, ok := sel.X.(*ast.Ident)
	if !ok {
		return false
	}
	for _, p := range pkgs {
		if id.Name == p {
			return true
		}
	}
	return false
}

func TestResponseTooLarge(t *testing.T) {
	capErr := fmt.Errorf("elasticsearch: %w: over the 64.0 MB limit", ErrProviderResponseTooLarge)
	assert.True(t, responseTooLarge(capErr), "a wrapped call error")
	perQuery := "failed to read OpenObserve response: " + capErr.Error()
	other := "OpenObserve query failed with status 500: boom"
	assert.True(t, responseTooLarge(nil, &other, &perQuery), "one metric query's error")
	assert.False(t, responseTooLarge(errors.New("timeout"), &other, nil))
}

// A streaming decoder over a capped body fails with the named error, rather than
// decoding a cut-off body as if it were complete.
func TestCappedProviderBody(t *testing.T) {
	prev := config.Config.ObservabilityProviderMaxResponseBytes
	t.Cleanup(func() { config.Config.ObservabilityProviderMaxResponseBytes = prev })
	config.Config.ObservabilityProviderMaxResponseBytes = 16

	var v map[string]string
	err := json.NewDecoder(cappedProviderBody(strings.NewReader(`{"a":"bcdefghijklmnopqrstuvwxyz"}`))).Decode(&v)
	require.ErrorIs(t, err, ErrProviderResponseTooLarge)

	err = json.NewDecoder(cappedProviderBody(strings.NewReader(`{"a":"b"}`))).Decode(&v)
	require.NoError(t, err, "a body within the cap decodes as before")

	sc := bufio.NewScanner(cappedProviderBody(strings.NewReader("line one\nline two\nline three\n")))
	for sc.Scan() {
	}
	require.ErrorIs(t, sc.Err(), ErrProviderResponseTooLarge)

	config.Config.ObservabilityProviderMaxResponseBytes = 0
	err = json.NewDecoder(cappedProviderBody(strings.NewReader(`{"a":"bcdefghijklmnopqrstuvwxyz"}`))).Decode(&v)
	require.NoError(t, err, "a cap of 0 turns the check off")
}
