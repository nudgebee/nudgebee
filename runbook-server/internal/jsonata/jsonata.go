// Package jsonata compiles and evaluates JSONata expressions for
// runbook-server with the resource limits every caller needs. Expressions are
// tenant-authored, and an unbounded one would otherwise exhaust the stack or
// memory of the shared process. Evaluation also stops when the context passed
// to Eval ends, so callers pass the step's context.
package jsonata

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/recolabs/gnata"
)

const (
	// MaxRecursionDepth bounds lambda recursion (errors D1011 / U1001). A
	// runaway tail-recursive function reaches it in about half a second.
	// Calls through partial application, composition and built-in callbacks
	// have gnata's own fixed bound of 1,500.
	MaxRecursionDepth = 500

	// MaxSequenceLength bounds the sequences an evaluation builds (ranges,
	// arrays, $map, $reduce over a range, ...; error D2015), which bounds the
	// memory a single expression can allocate.
	MaxSequenceLength = 1_000_000
)

// Expr is a compiled expression. It is safe for concurrent use.
type Expr struct {
	expr *gnata.Expression
}

// Compile parses expr with the limits above.
func Compile(expr string) (*Expr, error) {
	e, err := gnata.Compile(expr, gnata.WithStack(MaxRecursionDepth), gnata.WithSequence(MaxSequenceLength))
	if err != nil {
		return nil, err
	}
	return &Expr{expr: e}, nil
}

// Eval evaluates the expression against data until ctx ends. It returns
// (nil, nil) when the expression's value is undefined.
func (e *Expr) Eval(ctx context.Context, data any) (any, error) {
	data, err := jsonValue(data)
	if err != nil {
		return nil, fmt.Errorf("input is not representable as JSON: %w", err)
	}
	return e.expr.Eval(ctx, data)
}

// jsonValue returns data in the form encoding/json decodes into (maps,
// []any, float64, string, bool, nil), the only form gnata reads. Other Go
// values, such as []map[string]any or a struct from an earlier step's
// output, go through a JSON round trip; JSON-decoded data is returned as is.
func jsonValue(data any) (any, error) {
	if isJSONValue(data) {
		return data, nil
	}
	b, err := json.Marshal(data)
	if err != nil {
		return nil, err
	}
	var out any
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func isJSONValue(v any) bool {
	switch v := v.(type) {
	case nil, bool, float64, string:
		return true
	case []any:
		for _, item := range v {
			if !isJSONValue(item) {
				return false
			}
		}
		return true
	case map[string]any:
		for _, item := range v {
			if !isJSONValue(item) {
				return false
			}
		}
		return true
	default:
		return false
	}
}
