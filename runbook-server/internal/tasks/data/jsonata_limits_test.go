package data

import (
	"context"
	"runtime/debug"
	"strings"
	"testing"
	"time"

	"nudgebee/runbook/internal/tasks/testutils"
)

// A recursive JSONata expression must fail the step, not overflow the stack
// and abort the whole process. The low max stack turns a missing limit into
// a fast crash of this test binary instead of a 1 GB stack.
func TestJSONataRunawayRecursionFailsTheStep(t *testing.T) {
	prev := debug.SetMaxStack(64 << 20)
	t.Cleanup(func() { debug.SetMaxStack(prev) })

	cases := map[string]string{
		"named recursion":         `( $f := function($x){ $f($x) }; $f(1) )`,
		"self-application":        `( $y := function($g){ $g($g) }; $y($y) )`,
		"recursion through $map":  `( $f := function($x){ $map([$x], $f) }; $f(1) )`,
		"recursion through $eval": `( $s := "$eval($s)"; $eval($s) )`,
		"deep nesting":            strings.Repeat("[", 20000) + "1" + strings.Repeat("]", 20000),
	}
	taskCtx := GetTestTaskContext()
	for name, expr := range cases {
		t.Run(name, func(t *testing.T) {
			start := time.Now()
			if _, err := (&TransformTask{}).Execute(taskCtx, map[string]any{"input": `{}`, "expression": expr}); err == nil {
				t.Fatal("want an error")
			}
			// Under the limits, not cut off by the inline-script timeout.
			if elapsed := time.Since(start); elapsed > inlineScriptTimeout/2 {
				t.Fatalf("took %v", elapsed)
			}
		})
	}

	if _, err := (&FilterTask{}).Execute(taskCtx, map[string]any{"list": `[1]`, "condition": cases["named recursion"]}); err == nil {
		t.Fatal("data.filter: want an error")
	}
}

// Bounded recursion, the reason an expression defines a recursive function,
// keeps working.
func TestJSONataBoundedRecursionStillWorks(t *testing.T) {
	out, err := (&TransformTask{}).Execute(GetTestTaskContext(), map[string]any{
		"input":      `{}`,
		"expression": `( $sum := function($n){ $n = 0 ? 0 : $n + $sum($n - 1) }; $sum(400) )`,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := out.(map[string]any)["data"]; got != float64(80200) {
		t.Fatalf("got %v", got)
	}
}

// Memory: a sequence past MaxSequenceLength is refused instead of allocated.
func TestJSONataHugeSequenceFailsTheStep(t *testing.T) {
	_, err := (&TransformTask{}).Execute(GetTestTaskContext(), map[string]any{
		"input":      `{}`,
		"expression": `$reduce([1..5000000], function($a, $v){ {"a": $a} }, {})`,
	})
	if err == nil || !strings.Contains(err.Error(), "D2015") {
		t.Fatalf("want D2015, got %v", err)
	}
}

// Work that never ends stops at the inline-script cap even when the step's
// own timeout is longer.
func TestJSONataStopsAtInlineScriptCap(t *testing.T) {
	orig := inlineScriptTimeout
	inlineScriptTimeout = 100 * time.Millisecond
	defer func() { inlineScriptTimeout = orig }()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	taskCtx := testutils.NewTestTaskContextWithContext(ctx, "test-tenant", "test-account", "test-user", &MockLogger{})

	start := time.Now()
	_, err := (&TransformTask{}).Execute(taskCtx, map[string]any{
		"input":      `{}`,
		"expression": `$count([1..900000].($count([1..900000])))`,
	})
	if err == nil {
		t.Fatal("want an error")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("stopped after %v", elapsed)
	}
}
