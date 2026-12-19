// Package boundgranttest runs the bound-grant pin of a package that owns
// llm-server actions in security.BoundGrantOwners. Imported by tests only.
package boundgranttest

import (
	"reflect"
	"sort"
	"testing"

	"nudgebee/llm/security"
)

// Run requires every action security.BoundGrantOwners gives to owner to name a
// test in tests, and every action in tests to be owned by owner. It then runs
// each named test once, as a subtest named after the first action naming it, so
// a mapping to a test that fails fails the pin.
func Run(t *testing.T, owner string, tests map[string]func(*testing.T)) {
	t.Helper()
	for action, o := range security.BoundGrantOwners {
		if _, ok := tests[action]; o == owner && !ok {
			t.Errorf("%s is owned by %s but names no bound-grant test", action, owner)
		}
	}
	actions := make([]string, 0, len(tests))
	for action := range tests {
		if o := security.BoundGrantOwners[action]; o != owner {
			t.Errorf("%s names a test in %s but security.BoundGrantOwners gives it to %q", action, owner, o)
		}
		actions = append(actions, action)
	}
	sort.Strings(actions)
	ran := map[uintptr]bool{}
	for _, action := range actions {
		test := tests[action]
		if test == nil {
			t.Errorf("%s names a nil test", action)
			continue
		}
		if p := reflect.ValueOf(test).Pointer(); !ran[p] {
			ran[p] = true
			t.Run(action, test)
		}
	}
}
