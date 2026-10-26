package tools

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"testing"

	"nudgebee/llm/tools/core"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The role list here is a copy of the api-server's (a separate Go module);
// this fails when the two drift, before the tool offers a role the graph does
// not know or hides one it does.
func TestKGNodeRolesMatchAPIServer(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("..", "..", "..", "api-server", "services", "knowledge_graph", "core", "node_roles.go"))
	require.NoError(t, err)
	var server []string
	for _, m := range regexp.MustCompile(`NodeRole\w+\s*=\s*"([^"]+)"`).FindAllStringSubmatch(string(src), -1) {
		server = append(server, m[1])
	}
	require.NotEmpty(t, server, "no role constants found; fix the pattern")
	ours := append([]string(nil), kgNodeRoleValues...)
	sort.Strings(server)
	sort.Strings(ours)
	assert.Equal(t, server, ours)
}

func TestParseKGSearchInput_Roles(t *testing.T) {
	in, err := parseKGSearchInput(core.NBToolCallRequest{Command: `{"query":"","roles":[" Database ","cache"]}`})
	require.NoError(t, err)
	assert.Equal(t, []string{"database", "cache"}, in.Roles)

	in, err = parseKGSearchInput(core.NBToolCallRequest{Arguments: map[string]any{"roles": []any{"MessageQueue", ""}}})
	require.NoError(t, err)
	assert.Equal(t, []string{"messagequeue"}, in.Roles)
}

func TestValidateKGSearchInput_Roles(t *testing.T) {
	// roles alone is a filter: "find all databases" needs nothing else.
	assert.Nil(t, validateKGSearchInput(kgSearchInput{Roles: []string{"database"}}))
	// Roles are open: a user-defined one is a valid filter, not an error.
	assert.Nil(t, validateKGSearchInput(kgSearchInput{Roles: []string{"kafka-broker"}}))
}

// An empty roles search names the roles that exist, built-in and custom in
// use, so a guessed name ("etl-job", "db") is retried as the real one.
func TestKGRoleSearchMissHint(t *testing.T) {
	hint := kgRoleSearchMissHint([]string{"etl-job"}, stringsFromAny([]any{"etl-worker", "session-store", 3}))
	assert.Contains(t, hint, "role(s) etl-job.")
	assert.Contains(t, hint, "database, cache, messagequeue")
	assert.Contains(t, hint, "Custom roles in use in this tenant: etl-worker, session-store.")

	// A built-in miss still names the custom roles when there are some.
	assert.Contains(t, kgRoleSearchMissHint([]string{"cache"}, []string{"session-store"}), "session-store")
	// A built-in miss in a tenant with no custom roles is an ordinary empty result.
	assert.Empty(t, kgRoleSearchMissHint([]string{"database"}, nil))
	// A guess with no custom roles in use still names the built-ins.
	assert.Contains(t, kgRoleSearchMissHint([]string{"db"}, nil), "Built-in roles: database")
	assert.NotContains(t, kgRoleSearchMissHint([]string{"db"}, nil), "Custom roles")
	assert.Empty(t, kgRoleSearchMissHint(nil, []string{"etl-worker"}))
}

func TestKGSearchNodesTool_SchemaOffersRoles(t *testing.T) {
	schema := KGSearchNodesTool{}.InputSchema()
	roles, ok := schema.Properties["roles"]
	require.True(t, ok)
	_, hasEnum := roles.Items["enum"]
	assert.False(t, hasEnum, "roles are open: an enum would refuse a user-defined role")
	for _, r := range kgNodeRoleValues {
		assert.Contains(t, roles.Description, r, "the description lists every built-in")
	}
	assert.Contains(t, roles.Description, "etl-worker")
}

func TestFormatKGSearchResponse_RoleColumn(t *testing.T) {
	out := formatKGSearchResponse(map[string]any{
		"nodes": []any{
			map[string]any{"id": "n1", "name": "redis-master", "node_type": "Workload", "properties": map[string]any{"role": "cache", "engine": "redis"}},
			map[string]any{"id": "n2", "name": "billing-prod", "node_type": "Database", "properties": map[string]any{"engine": "postgres"}},
			map[string]any{"id": "n3", "name": "sw-core-01", "node_type": "CloudResource", "properties": map[string]any{"role": "core-switch"}},
			map[string]any{"id": "n4", "name": "kafka-0", "node_type": "Workload", "properties": map[string]any{"role": "kafka-broker", "role_source": "user"}},
		},
		"total_count": 4,
	}, nil)
	assert.Contains(t, out, "| Type | Role |")
	// Type stays the exact value node_types takes; the role has its own cell.
	assert.Contains(t, out, "| Workload | cache (redis) |")
	assert.Contains(t, out, "| Database |  |")
	// A custom kind's free "role" is not a role.
	assert.NotContains(t, out, "core-switch")
	// A role a user typed is one.
	assert.Contains(t, out, "| Workload | kafka-broker |")
}

func TestFormatKGTraverseResponse_ShowsRole(t *testing.T) {
	out := formatKGTraverseResponse(map[string]any{
		"data": map[string]any{
			"nodes": []any{
				map[string]any{"id": "a", "kind": "Workload", "name": "checkout"},
				map[string]any{"id": "b", "kind": "Workload", "name": "redis-master", "role": "cache", "engine": "redis"},
			},
			"edges": []any{map[string]any{"source_node_id": "a", "dest_node_id": "b", "relationship_type": "CALLS"}},
		},
		"seed_node_ids": []any{"b"},
	}, nil, 50)
	assert.Contains(t, out, "redis-master [id: b] (Workload, acts as cache (redis))")
	assert.Contains(t, out, "- checkout (Workload) [id: a] → CALLS → redis-master (Workload, acts as cache (redis)) [id: b]")
	// Counts stay by type.
	assert.Contains(t, out, "2 Workload")
}

func TestFormatKGGetNodeResponse_Role(t *testing.T) {
	userSet := formatKGGetNodeResponse(map[string]any{
		"id": "n1", "node_type": "Workload",
		"properties": map[string]any{
			"name": "redis-master", "role": "cache", "engine": "redis",
			"role_source": "user", "detected_role": "database", "detected_engine": "postgres",
		},
	})
	assert.Contains(t, userSet, "- Role: cache (redis), set by a user; detected: database (postgres)")
	// The bookkeeping keys are folded into that line, not listed again.
	for _, k := range []string{"role_source", "detected_role", "detected_engine", "role", "engine"} {
		assert.NotContains(t, userSet, "- "+k+":")
	}

	// A custom kind's free role is not a role: no Role line, and it stays a property.
	custom := formatKGGetNodeResponse(map[string]any{
		"id": "n4", "node_type": "CloudResource", "properties": map[string]any{"name": "sw-core-01", "role": "core-switch"},
	})
	assert.NotContains(t, custom, "- Role:")
	assert.Contains(t, custom, "core-switch")

	detected := formatKGGetNodeResponse(map[string]any{
		"id": "n2", "node_type": "Workload", "properties": map[string]any{"name": "pg", "role": "database"},
	})
	assert.Contains(t, detected, "- Role: database, detected")

	none := formatKGGetNodeResponse(map[string]any{"id": "n3", "node_type": "Workload", "properties": map[string]any{"name": "api"}})
	assert.NotContains(t, none, "- Role:")

	// A user-typed role over a custom kind's free one: the free value kept
	// aside is not a detection, and is not reported as one.
	typed := formatKGGetNodeResponse(map[string]any{
		"id": "n5", "node_type": "CloudResource",
		"properties": map[string]any{"name": "sw-core-01", "role": "kafka-broker", "role_source": "user", "detected_role": "core-switch"},
	})
	assert.Contains(t, typed, "- Role: kafka-broker, set by a user\n")
	assert.NotContains(t, typed, "core-switch")
}

// A slim node's role is already filtered by the api-server, so traverse shows
// any role it carries, built-in or user-defined.
func TestFormatKGTraverseResponse_ShowsCustomRole(t *testing.T) {
	out := formatKGTraverseResponse(map[string]any{
		"data": map[string]any{
			"nodes": []any{map[string]any{"id": "k", "kind": "Workload", "name": "kafka-0", "role": "kafka-broker"}},
		},
		"seed_node_ids": []any{"k"},
	}, nil, 50)
	assert.Contains(t, out, "kafka-0 [id: k] (Workload, acts as kafka-broker)")
}
