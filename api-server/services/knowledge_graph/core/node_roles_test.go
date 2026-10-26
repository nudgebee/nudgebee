package core

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestApplyUserRole_UserWinsAndDetectedIsKept(t *testing.T) {
	// A redis workload the classifier read as a database.
	props := map[string]interface{}{"name": "redis-master", PropRole: "database", PropEngine: "postgres"}
	props, qa := ApplyUserRole(props, nil, NodeRoleCache, "redis")

	want := map[string]string{
		PropRole: "cache", PropEngine: "redis", PropRoleSource: RoleSourceUser,
		PropDetectedRole: "database", PropDetectedEngine: "postgres",
	}
	for k, v := range want {
		if got := getNodeProp(props, k); got != v {
			t.Errorf("props[%s] = %q, want %q", k, got, v)
		}
	}
	if qa[PropRole] != "cache" || qa[PropEngine] != "redis" {
		t.Errorf("query_attributes not mirrored: %v", qa)
	}
}

func TestApplyUserRole_ReapplyKeepsFirstDetectedValue(t *testing.T) {
	// A resource patch carries the stored keys forward, so a second apply sees
	// the user's own role in "role"; it must not become the detected value.
	props, _ := ApplyUserRole(map[string]interface{}{PropRole: "database"}, nil, NodeRoleCache, "")
	props, _ = ApplyUserRole(props, nil, NodeRoleSearch, "")
	if got := getNodeProp(props, PropDetectedRole); got != "database" {
		t.Errorf("detected_role = %q, want database", got)
	}
	if got := getNodeProp(props, PropRole); got != "search" {
		t.Errorf("role = %q, want search", got)
	}
}

func TestApplyUserRole_EmptyEngineFallsBackToDetected(t *testing.T) {
	props, qa := ApplyUserRole(map[string]interface{}{PropEngine: "postgres"}, map[string]interface{}{}, NodeRoleDatabase, "")
	if getNodeProp(props, PropEngine) != "postgres" || qa[PropEngine] != "postgres" {
		t.Errorf("engine should fall back to the detected one: props=%v qa=%v", props, qa)
	}
	props, qa = ApplyUserRole(map[string]interface{}{}, map[string]interface{}{PropEngine: "stale"}, NodeRoleProxy, "")
	if _, ok := props[PropEngine]; ok {
		t.Errorf("no engine anywhere: props should have none, got %v", props)
	}
	if _, ok := qa[PropEngine]; ok {
		t.Errorf("no engine anywhere: query_attributes should have none, got %v", qa)
	}
}

func TestClearUserRole_RestoresDetectedAndIsNoOpOtherwise(t *testing.T) {
	props, qa := ApplyUserRole(map[string]interface{}{PropRole: "database", PropEngine: "postgres"}, nil, NodeRoleCache, "redis")
	props, qa = ClearUserRole(props, qa)
	if getNodeProp(props, PropRole) != "database" || getNodeProp(props, PropEngine) != "postgres" {
		t.Errorf("detected role not restored: %v", props)
	}
	for _, k := range []string{PropRoleSource, PropDetectedRole, PropDetectedEngine} {
		if _, ok := props[k]; ok {
			t.Errorf("%s left behind: %v", k, props)
		}
	}
	if qa[PropRole] != "database" {
		t.Errorf("query_attributes not restored: %v", qa)
	}

	// A classifier-only role is not the user's to clear.
	auto := map[string]interface{}{PropRole: "cache"}
	auto, _ = ClearUserRole(auto, nil)
	if getNodeProp(auto, PropRole) != "cache" {
		t.Errorf("classifier role must survive a clear: %v", auto)
	}
}

func TestApplyUserRoles_AppliesRowsAndStripsStaleUserRoles(t *testing.T) {
	tagged := &DbNode{ID: "a", Properties: map[string]interface{}{"name": "pg"}}
	stale, _ := ApplyUserRole(map[string]interface{}{PropRole: "database"}, nil, NodeRoleCache, "")
	removed := &DbNode{ID: "b", Properties: stale}
	plain := &DbNode{ID: "c", Properties: map[string]interface{}{PropRole: "messagequeue"}}

	ApplyUserRoles([]*DbNode{tagged, removed, plain, nil}, map[string]NodeRole{"a": {Role: NodeRoleDatabase, Engine: "postgres"}})

	if getNodeProp(tagged.Properties, PropRole) != "database" || tagged.QueryAttributes[PropRole] != "database" {
		t.Errorf("row not applied: %v %v", tagged.Properties, tagged.QueryAttributes)
	}
	if getNodeProp(removed.Properties, PropRole) != "database" || getNodeProp(removed.Properties, PropRoleSource) != "" {
		t.Errorf("a node whose row is gone must lose the user role: %v", removed.Properties)
	}
	if getNodeProp(plain.Properties, PropRole) != "messagequeue" {
		t.Errorf("a classifier role must be left alone: %v", plain.Properties)
	}
}

func TestEffectiveRole(t *testing.T) {
	cases := []struct {
		nt    NodeType
		props map[string]interface{}
		want  string
	}{
		{NodeTypeDatabase, nil, NodeRoleDatabase},
		{NodeTypeTopic, nil, NodeRoleMessageQueue},
		{NodeTypeWorkload, map[string]interface{}{PropRole: "cache"}, NodeRoleCache},
		{NodeTypeDatabase, map[string]interface{}{PropRole: "search"}, NodeRoleSearch},
		{NodeTypeStorage, nil, ""}, // persistent disks are Storage too: not object storage by type
		{NodeTypeWorkload, nil, ""},
		{NodeTypeCloudResource, map[string]interface{}{PropRole: "core-switch"}, ""}, // a custom kind's free role
	}
	for _, c := range cases {
		if got := EffectiveRole(c.nt, c.props); got != c.want {
			t.Errorf("EffectiveRole(%s, %v) = %q, want %q", c.nt, c.props, got, c.want)
		}
	}
}

func TestNodeRoleVocabularyAndTargets(t *testing.T) {
	for _, r := range NodeRoles {
		if !IsKnownNodeRole(r.Value) || r.Label == "" {
			t.Errorf("bad vocabulary entry %+v", r)
		}
	}
	for role := range NodeRoleTypeEquivalents {
		if !IsKnownNodeRole(role) {
			t.Errorf("type equivalent for unknown role %q", role)
		}
	}
	if IsKnownNodeRole("db") || IsKnownNodeRole("") {
		t.Error("only vocabulary values are roles")
	}
	for _, nt := range []NodeType{NodeTypeWorkload, NodeTypeComputeInstance, NodeTypeK8sService, NodeTypeCloudResource, NodeTypeDatabase} {
		if !IsNodeRoleTarget(nt) {
			t.Errorf("%s should accept a role", nt)
		}
	}
	for _, nt := range []NodeType{NodeTypeNamespace, NodeTypeCluster, NodeTypePod, NodeTypeNode, NodeTypeSubnet, NodeTypeVPC, NodeTypeContainerImage, NodeTypeUserAccount} {
		if IsNodeRoleTarget(nt) {
			t.Errorf("%s must not accept a role", nt)
		}
	}
	for _, nt := range ManualNodeTypes {
		if !IsNodeRoleTarget(nt) {
			t.Errorf("declarable type %s (custom kinds sit under these) must accept a role", nt)
		}
	}
}

func TestMaterializeManualNode_DropsRoleBookkeepingKeys(t *testing.T) {
	// A declaration stored before these keys were refused must still build,
	// and must not read as a user-set role. A free "role" stays.
	node, err := MaterializeManualNode(NodeTypeCloudResource, "NetworkSwitch", "external:t::CloudResource::sw1",
		map[string]interface{}{"name": "sw1"},
		ManualNodeDetails{Properties: map[string]interface{}{PropRole: "core-switch", PropRoleSource: RoleSourceUser, PropDetectedRole: "x"}},
		"t", "t")
	if err != nil {
		t.Fatalf("materialize: %v", err)
	}
	if _, ok := node.Properties[PropRoleSource]; ok {
		t.Errorf("role_source must be dropped: %v", node.Properties)
	}
	if _, ok := node.Properties[PropDetectedRole]; ok {
		t.Errorf("detected_role must be dropped: %v", node.Properties)
	}
	if getNodeProp(node.Properties, PropRole) != "core-switch" {
		t.Errorf("a free role property must survive: %v", node.Properties)
	}
}

func TestNormalizeEngine(t *testing.T) {
	for in, want := range map[string]string{"": "", " PostgreSQL ": "postgresql", "aurora-mysql": "aurora-mysql", "redis7.2": "redis7.2"} {
		got, err := NormalizeEngine(in)
		if err != nil || got != want {
			t.Errorf("NormalizeEngine(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"my sql", "<script>", strings.Repeat("a", 65)} {
		if _, err := NormalizeEngine(bad); err == nil {
			t.Errorf("NormalizeEngine(%q) should fail", bad)
		}
	}
}

func TestNodeTypesForRoles(t *testing.T) {
	got := NodeTypesForRoles([]string{NodeRoleMessageQueue, NodeRoleProxy, NodeRoleMessageQueue})
	if len(got) != 3 {
		t.Errorf("want MessageQueue, Queue, Topic once each, got %v", got)
	}
}

// TestEveryNodeWriterAppliesUserRoles fails when a file writes node
// properties to knowledge_graph_node without layering user roles on. Every
// such writer would otherwise strip the roles users set, silently, on its
// next run. A new writer must call ApplyStoredUserRoles (or ApplyUserRoles /
// ApplyUserRole / ClearUserRole) before it writes.
func TestEveryNodeWriterAppliesUserRoles(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	writes := []*regexp.Regexp{
		regexp.MustCompile(`Insert\([^\n]*"knowledge_graph_node"`),
		regexp.MustCompile(`(?i)INSERT\s+INTO\s+knowledge_graph_node\b`),
		regexp.MustCompile(`(?is)UPDATE\s+knowledge_graph_node\s+SET[^;` + "`" + `]*\bproperties\s*=`),
	}
	applies := regexp.MustCompile(`\b(ApplyStoredUserRoles|ApplyUserRoles|ApplyUserRole|ClearUserRole)\(`)

	var writers []string
	err = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if name := d.Name(); name == "vendor" || name == "testdata" || strings.HasPrefix(name, ".") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, w := range writes {
			if w.Match(src) {
				rel, _ := filepath.Rel(root, path)
				writers = append(writers, rel)
				if !applies.Match(src) {
					t.Errorf("%s writes knowledge_graph_node properties without applying user node roles; call core.ApplyStoredUserRoles before the write", rel)
				}
				break
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// Guard the guard: if the patterns stop matching the known writer, the
	// test passes vacuously.
	found := false
	for _, w := range writers {
		if strings.HasSuffix(w, filepath.Join("knowledge_graph", "core", "service.go")) {
			found = true
		}
	}
	if !found {
		t.Errorf("forcing test no longer sees core.SaveNodes as a writer (found %v); fix the patterns", writers)
	}
}

// Investigation insights count a node by what it acts as: a tagged Workload is
// a cache like a typed Cache node, and a tagged ExternalService is not listed
// again as an external service.
func TestBuildKGInsights_BucketsByEffectiveRole(t *testing.T) {
	graph := KnowledgeGraph{Nodes: []KgNode{
		{NodeType: NodeTypeWorkload, Properties: map[string]interface{}{"name": "redis-master", PropRole: NodeRoleCache}},
		{NodeType: NodeTypeCache, Properties: map[string]interface{}{"name": "elasticache-1"}},
		{NodeType: NodeTypeDatabase, Properties: map[string]interface{}{"name": "billing-rds"}},
		{NodeType: NodeTypeExternalService, Properties: map[string]interface{}{"name": "pg.example.internal", PropRole: NodeRoleDatabase}},
		{NodeType: NodeTypeExternalService, Properties: map[string]interface{}{"name": "api.stripe.com"}},
		{NodeType: NodeTypeComputeInstance, Properties: map[string]interface{}{"name": "mq-vm-01", PropRole: NodeRoleMessageQueue}},
		// A custom kind's free "role" is not in the vocabulary and changes nothing.
		{NodeType: NodeTypeWorkload, Properties: map[string]interface{}{"name": "sw-core-01", PropRole: "core-switch"}},
	}}
	var msgs []string
	for _, in := range buildKGInsights(graph, "checkout", nil, nil) {
		msgs = append(msgs, in.Message)
	}
	joined := strings.Join(msgs, "\n")
	for _, want := range []string{
		"Uses 2 caches: redis-master, elasticache-1",
		"Uses 2 databases: billing-rds, pg.example.internal",
		"Uses 1 message queues: mq-vm-01",
		"Connected to 1 external services: api.stripe.com",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("insights missing %q; got:\n%s", want, joined)
		}
	}
}

// The server is the only normalizer; UI and llm-server send raw text.
func TestNormalizeNodeRole(t *testing.T) {
	cases := map[string]string{
		"  Kafka Broker ":    "kafka-broker",
		"etl_worker":         "etl-worker",
		"Database":           "database",
		"Message Queue":      "messagequeue",
		"message-queue":      "messagequeue",
		"api_gateway":        "apigateway",
		"Load Balancer":      "loadbalancer",
		"object-storage":     "objectstorage",
		"core-switch":        "core-switch",
		"auth-":              "auth-", // not a slug, so not folded; ValidateNodeRole refuses it
		"cache--x":           "cache--x",
		"":                   "",
		"Kafka   Broker  v2": "kafka-broker-v2",
	}
	for in, want := range cases {
		if got := NormalizeNodeRole(in); got != want {
			t.Errorf("NormalizeNodeRole(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestValidateNodeRole_CustomRoles(t *testing.T) {
	role, engine, err := ValidateNodeRole(" Kafka Broker ", "Kafka")
	if err != nil || role != "kafka-broker" || engine != "kafka" {
		t.Fatalf("got %q %q %v, want kafka-broker kafka nil", role, engine, err)
	}
	if role, _, err := ValidateNodeRole("Message Queue", ""); err != nil || role != NodeRoleMessageQueue {
		t.Fatalf("a built-in typed with spaces must fold to it, got %q %v", role, err)
	}
	for _, bad := range []string{"", "  ", "auth-", "-db", "9lives", "kafka/broker", "<script>", "a--b",
		strings.Repeat("a", MaxCustomNodeRoleLen+1)} {
		if _, _, err := ValidateNodeRole(bad, ""); err == nil {
			t.Errorf("ValidateNodeRole(%q) accepted an invalid role", bad)
		}
	}
	if _, _, err := ValidateNodeRole(strings.Repeat("a", MaxCustomNodeRoleLen), ""); err != nil {
		t.Errorf("a %d-character role must be accepted: %v", MaxCustomNodeRoleLen, err)
	}
}

// A role is a built-in, or anything a user set. A custom kind's own free
// "role" property is not one.
func TestNodeRoleOf(t *testing.T) {
	cases := []struct {
		name  string
		props map[string]interface{}
		role  string
		ok    bool
	}{
		{"built-in detected", map[string]interface{}{PropRole: "cache", PropEngine: "redis"}, "cache", true},
		{"custom set by a user", map[string]interface{}{PropRole: "kafka-broker", PropRoleSource: RoleSourceUser}, "kafka-broker", true},
		{"custom kind's free property", map[string]interface{}{PropRole: "core-switch"}, "", false},
		{"none", map[string]interface{}{"name": "api"}, "", false},
		{"nil", nil, "", false},
	}
	for _, tc := range cases {
		role, _, ok := NodeRoleOf(tc.props)
		if role != tc.role || ok != tc.ok {
			t.Errorf("%s: NodeRoleOf = %q %v, want %q %v", tc.name, role, ok, tc.role, tc.ok)
		}
	}
	if got := EffectiveRole(NodeTypeWorkload, map[string]interface{}{PropRole: "kafka-broker", PropRoleSource: RoleSourceUser}); got != "kafka-broker" {
		t.Errorf("EffectiveRole of a user-set custom role = %q", got)
	}
	if got := EffectiveRole(NodeTypeDatabase, map[string]interface{}{PropRole: "core-switch"}); got != NodeRoleDatabase {
		t.Errorf("a free role property must not hide the type's role, got %q", got)
	}
}

// Set then Remove on a custom kind that describes itself with a free "role"
// gives the property back, but not as a role: query_attributes must not carry
// it, or a roles search would match a node nobody tagged.
func TestClearUserRole_CustomKindFreeRoleStaysOutOfQueryAttributes(t *testing.T) {
	props := map[string]interface{}{"name": "sw-core-01", PropRole: "core-switch"}
	props, qa := ApplyUserRole(props, nil, "kafka-broker", "")
	if qa[PropRole] != "kafka-broker" {
		t.Fatalf("a user role must be mirrored, got %v", qa[PropRole])
	}
	props, qa = ClearUserRole(props, qa)
	if props[PropRole] != "core-switch" {
		t.Errorf("Remove must give the free property back, got %v", props[PropRole])
	}
	if _, has := qa[PropRole]; has {
		t.Errorf("the free property must not be mirrored as a role, query_attributes = %v", qa)
	}
	// A detected built-in still comes back as a role.
	props, qa = ApplyUserRole(map[string]interface{}{PropRole: "cache", PropEngine: "redis"}, nil, "kafka-broker", "")
	_, qa = ClearUserRole(props, qa)
	if qa[PropRole] != "cache" || qa[PropEngine] != "redis" {
		t.Errorf("a detected built-in must be mirrored back, got %v", qa)
	}
}

// The investigation evidence card and slim nodes carry a role only when it is one.
func TestRoleReaders_IgnoreFreeRoleProperty(t *testing.T) {
	nodes := []KgNode{
		{ID: "a", NodeType: NodeTypeWorkload, Properties: map[string]interface{}{"name": "sw", PropRole: "core-switch"}},
		{ID: "b", NodeType: NodeTypeWorkload, Properties: map[string]interface{}{"name": "kb", PropRole: "kafka-broker", PropRoleSource: RoleSourceUser}},
	}
	ev := ToEvidenceNodes(nodes)
	if _, has := ev[0].Properties[PropRole]; has {
		t.Errorf("evidence card kept a free role property: %v", ev[0].Properties)
	}
	if ev[1].Properties[PropRole] != "kafka-broker" {
		t.Errorf("evidence card dropped a user-set custom role: %v", ev[1].Properties)
	}
	if got := ConvertKgNodeToKgNodeSlim(nodes[0]).Role; got != "" {
		t.Errorf("slim node carried a free role property as a role: %q", got)
	}
	if got := ConvertKgNodeToKgNodeSlim(nodes[1]).Role; got != "kafka-broker" {
		t.Errorf("slim node dropped a user-set custom role: %q", got)
	}
}
