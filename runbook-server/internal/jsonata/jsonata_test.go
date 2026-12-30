package jsonata

import (
	"context"
	"encoding/json"
	"regexp"
	"testing"
)

// Constructs the previous library (xiatechs/jsonata-go) supported, some through
// its own rewriting before parsing, that existing automations may rely on.
func TestCompatibilityWithPreviousLibrary(t *testing.T) {
	var data any
	_ = json.Unmarshal([]byte(`{
		"a": {"b c": 1, "d": [3, 1, 2]},
		"first name": "Ann",
		"rows": [{"name": "x", "v": 1}, {"name": "y", "v": 2}],
		"ts": "2026-11-22T10:00:00.000Z",
		"obj": {"z": 1, "a": 2, "m": 3}
	}`), &data)

	cases := []struct {
		name, expr, want string
	}{
		{"quoted path step", `a."b c"`, `1`},
		{"single-quoted path step", `a.'b c'`, `1`},
		{"quoted first step", `"a".d[0]`, `3`},
		{"quoted step after $", `$."first name"`, `"Ann"`},
		{"bare string stays a literal", `"first name"`, `"first name"`},
		{"comment", `/* note */ a.d[0]`, `3`},
		{"lambda with parameter", `$map(rows, function($v){ $v.name & "!" })`, `["x!","y!"]`},
		{"lambda reads context via parameter only", `rows.$map(v, function($n){ $n * 10 })`, `[10,20]`},
		{"predicate and sort", `rows[v > 1].name`, `"y"`},
		{"toMillis ISO", `$toMillis(ts)`, `1795341600000`},
		{"fromMillis picture", `$fromMillis(1795341600000, '[Y0001]-[M01]-[D01]', '+0530')`, `"2026-11-22"`},
		{"string of object sorts keys", `$string(obj)`, `"{\"a\":2,\"m\":3,\"z\":1}"`},
		{"missing field is undefined", `nope`, `undefined`},
		{"join of undefined", `$join(nope, ",")`, `undefined`},
		{"distinct append", `$distinct(a.d ~> $append([1, 3]))`, `[3,1,2]`},
		{"split and index", `$split("a/b/c", "/")[-1]`, `"c"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e, err := Compile(tc.expr)
			if err != nil {
				t.Fatalf("compile: %v", err)
			}
			got, err := e.Eval(context.Background(), data)
			if err != nil {
				t.Fatalf("eval: %v", err)
			}
			s := "undefined"
			if got != nil {
				b, _ := json.Marshal(got)
				s = string(b)
			}
			if s != tc.want {
				t.Fatalf("got %s, want %s", s, tc.want)
			}
		})
	}

	// $now() keeps the ISO 8601 form with milliseconds and Z.
	e, _ := Compile(`$now()`)
	got, _ := e.Eval(context.Background(), nil)
	if s, _ := got.(string); !regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}\.\d{3}Z$`).MatchString(s) {
		t.Fatalf("$now() = %v", got)
	}
}

// Go values that are not JSON-decoded, such as an earlier step's typed
// output, are read the same as their JSON form.
func TestEvalConvertsGoValues(t *testing.T) {
	type pod struct {
		Name string `json:"name"`
		CPU  int    `json:"cpu"`
	}
	e, _ := Compile(`$[cpu > 50].name`)
	got, err := e.Eval(context.Background(), []pod{{"a", 90}, {"b", 10}})
	if err != nil || got != "a" {
		t.Fatalf("got %v, %v", got, err)
	}
}
