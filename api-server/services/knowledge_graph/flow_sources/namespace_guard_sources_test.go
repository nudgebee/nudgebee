package flow_sources

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"nudgebee/services/knowledge_graph/core"
	"nudgebee/services/traces"
)

// Repros for nb-40076: the namespace guard of nb-39546 wired into the flow
// sources other than traces. The shared shape is a workload `payments` that
// exists only in `shop`, observed in `demo`, a namespace the cluster really has
// (demo/frontend lives there). Datadog has no namespace, so its shape is
// `payments` in both `shop` and `demo`.

func nsServiceNode(id, name, namespace, accountID string) *core.DbNode {
	n := nsWorkloadNode(id, name, namespace, accountID)
	n.NodeType = core.NodeTypeService
	n.UniqueKey = "k8s:" + accountID + ":" + namespace + ":Service::" + name
	return n
}

// ---- GCP traces (ConvertServiceMapToGraph -> matchServiceToNode) ----------

// The GCP traces flow source hands its service map to ConvertServiceMapToGraph.
// payments is traced in demo, only shop/payments exists: the call must get its
// own demo node, never an edge into shop/payments.
func TestGCPTraces_ConvertServiceMap_NoCrossNamespaceNameMatch(t *testing.T) {
	const acct = "acct-1"
	frontend := nsServiceNode("node-frontend", "frontend", "demo", acct)
	shopPayments := nsServiceNode("node-shop-payments", "payments", "shop", acct)

	base := NewBaseFlowSource(gcpTracesSourceName, core.FlowSourceCategoryTracing, true, slog.Default())
	base.InitializeNodeMatcher([]*core.DbNode{frontend, shopPayments})

	sm := &traces.ServiceMap{
		Applications: []traces.ServiceApplication{
			nsApp("Service", "demo", "frontend", []traces.UpstreamLink{
				{Id: "demo:Service:payments", RequestCount: 10},
			}),
			nsApp("Service", "demo", "payments", nil),
		},
	}

	nodes, edges, err := ConvertServiceMapToGraph(sm, acct, "tenant-1", base, slog.Default(), gcpTracesSourceName)
	if err != nil {
		t.Fatalf("convert: %v", err)
	}

	var demoPayments *core.DbNode
	for _, n := range nodes {
		if n.Properties["name"] == "payments" && n != shopPayments {
			demoPayments = n
		}
	}
	if demoPayments == nil || demoPayments.Properties["namespace"] != "demo" {
		t.Fatalf("no payments node minted in demo; nodes: %v", nodeNames(nodes))
	}

	found := false
	for _, e := range edges {
		if e.SourceNodeID == shopPayments.ID || e.DestinationNodeID == shopPayments.ID {
			t.Errorf("CALLS edge %s -> %s touches shop/payments", e.SourceNodeID, e.DestinationNodeID)
		}
		if e.SourceNodeID == frontend.ID && e.DestinationNodeID == demoPayments.ID {
			found = true
		}
	}
	if !found {
		t.Errorf("missing CALLS edge demo/frontend -> demo/payments")
	}
}

// matchServiceToNode strategies 2, 4 and 5 each search by name alone.
func TestMatchServiceToNode_NoCrossNamespaceNameMatch(t *testing.T) {
	t.Run("strategy 2: same account, name only", func(t *testing.T) {
		const acct = "acct-1"
		frontend := nsWorkloadNode("node-frontend", "frontend", "demo", acct)
		shopPayments := nsWorkloadNode("node-shop-payments", "payments", "shop", acct)
		m := NewNodeMatcher([]*core.DbNode{frontend, shopPayments})

		if n, err := matchServiceToNode(m, "payments", "Deployment", "demo", nil, acct, nil); err == nil {
			t.Fatalf("payments traced in demo matched %s, want no match", n.UniqueKey)
		}
		// The guard only rejects: a same-namespace workload still matches.
		if n, err := matchServiceToNode(m, "frontend", "Deployment", "demo", nil, acct, nil); err != nil || n != frontend {
			t.Fatalf("frontend traced in demo = %v, %v; want demo/frontend", n, err)
		}
	})

	t.Run("strategy 4: any account, demo known only in the observing account", func(t *testing.T) {
		frontendA := nsWorkloadNode("node-frontend", "frontend", "demo", "acct-a")
		paymentsB := nsWorkloadNode("node-payments-b", "payments", "shop", "acct-b")
		m := NewNodeMatcher([]*core.DbNode{frontendA, paymentsB})

		if n, err := matchServiceToNode(m, "payments", "Deployment", "demo", nil, "acct-a", nil); err == nil {
			t.Fatalf("payments traced in acct-a/demo matched %s, want no match", n.UniqueKey)
		}
	})

	t.Run("strategy 5: service label", func(t *testing.T) {
		const acct = "acct-1"
		frontend := nsWorkloadNode("node-frontend", "frontend", "demo", acct)
		shopWorker := nsWorkloadNode("node-shop-worker", "payments-worker", "shop", acct)
		shopWorker.Properties["service_name"] = "payments"
		m := NewNodeMatcher([]*core.DbNode{frontend, shopWorker})

		labels := map[string]string{"service": "payments"}
		if n, err := matchServiceToNode(m, "payments-api", "Deployment", "demo", labels, acct, nil); err == nil {
			t.Fatalf("payments-api in demo matched %s by service label, want no match", n.UniqueKey)
		}
	})
}

// A namespace the cluster does not have (an OTel logical service.namespace)
// never blocks a match, and the kill switch restores the name-only match.
func TestMatchServiceToNode_UnknownNamespaceAndKillSwitch(t *testing.T) {
	const acct = "acct-1"
	frontend := nsWorkloadNode("node-frontend", "frontend", "demo", acct)
	shopPayments := nsWorkloadNode("node-shop-payments", "payments", "shop", acct)

	t.Run("namespace known nowhere never rejects", func(t *testing.T) {
		m := NewNodeMatcher([]*core.DbNode{frontend, shopPayments})
		if n, err := matchServiceToNode(m, "payments", "Deployment", "checkout-team", nil, acct, nil); err != nil || n != shopPayments {
			t.Fatalf("payments in unknown checkout-team = %v, %v; want shop/payments", n, err)
		}
	})

	t.Run("kill switch off", func(t *testing.T) {
		t.Setenv(namespaceGuardEnvEnabled, "false")
		m := NewNodeMatcher([]*core.DbNode{frontend, shopPayments})
		if n, err := matchServiceToNode(m, "payments", "Deployment", "demo", nil, acct, nil); err != nil || n != shopPayments {
			t.Fatalf("guard off: payments in demo = %v, %v; want today's shop/payments", n, err)
		}
	})
}

// ---- New Relic APM (K8s internal DNS) ------------------------------------

// A call to payments.demo.svc.cluster.local names demo. Strategy 2 of
// matchK8sInternalDNS used to drop the namespace and take shop/payments.
func TestNewRelic_MatchK8sInternalDNS_NoCrossNamespaceNameMatch(t *testing.T) {
	const acct = "acct-1"
	frontend := nsWorkloadNode("node-frontend", "frontend", "demo", acct)
	shopPayments := nsWorkloadNode("node-shop-payments", "payments", "shop", acct)

	t.Run("callee in another known namespace is refused", func(t *testing.T) {
		src := newNRSourceWithNodes([]*core.DbNode{frontend, shopPayments})
		if n := src.matchK8sInternalDNS("payments.demo.svc.cluster.local", acct); n != nil {
			t.Fatalf("payments.demo matched %s in namespace %v, want no match", n.UniqueKey, n.Properties["namespace"])
		}
	})

	t.Run("same namespace still matches", func(t *testing.T) {
		src := newNRSourceWithNodes([]*core.DbNode{frontend, shopPayments})
		if n := src.matchK8sInternalDNS("frontend.demo.svc.cluster.local", acct); n != frontend {
			t.Fatalf("frontend.demo = %v, want demo/frontend", n)
		}
	})

	t.Run("namespace known nowhere never rejects", func(t *testing.T) {
		src := newNRSourceWithNodes([]*core.DbNode{frontend, shopPayments})
		if n := src.matchK8sInternalDNS("payments.checkout-team.svc.cluster.local", acct); n != shopPayments {
			t.Fatalf("payments.checkout-team = %v, want shop/payments", n)
		}
	})

	t.Run("kill switch off", func(t *testing.T) {
		t.Setenv(namespaceGuardEnvEnabled, "false")
		src := newNRSourceWithNodes([]*core.DbNode{frontend, shopPayments})
		if n := src.matchK8sInternalDNS("payments.demo.svc.cluster.local", acct); n != shopPayments {
			t.Fatalf("guard off: payments.demo = %v, want today's shop/payments", n)
		}
	})
}

// ---- eBPF strategy 5 (service label) -------------------------------------

// Strategy 5 matches on the service label alone, so it needs the observed
// namespace too: a label on a workload in shop must not bind an observation
// in the known namespace demo.
func TestEbpfFlowSource_MatchApplicationToNode_ServiceLabelStaysInNamespace(t *testing.T) {
	const acct = "acct-1"
	frontend := nsWorkloadNode("node-frontend", "frontend", "demo", acct)
	shopWorker := nsWorkloadNode("node-shop-worker", "payments-worker", "shop", acct)
	shopWorker.Properties["service_name"] = "payments"
	demoWorker := nsWorkloadNode("node-demo-worker", "checkout-worker", "demo", acct)
	demoWorker.Properties["service_name"] = "checkout"
	nodes := []*core.DbNode{frontend, shopWorker, demoWorker}

	paymentsInDemo := &core.ServiceApplication{
		Id:     core.ServiceApplicationId{Name: "payments-api", Kind: "Deployment", Namespace: "demo"},
		Labels: map[string]string{"service": "payments"},
	}

	t.Run("label in another known namespace is refused", func(t *testing.T) {
		source := NewEbpfFlowSource(slog.Default())
		source.InitializeNodeMatcher(nodes)
		if node, err := source.matchApplicationToNode(paymentsInDemo, acct); err == nil {
			t.Fatalf("payments-api in demo matched %s in namespace %v by service label, want no match",
				node.UniqueKey, node.Properties["namespace"])
		}
	})

	t.Run("label in the same namespace still matches", func(t *testing.T) {
		source := NewEbpfFlowSource(slog.Default())
		source.InitializeNodeMatcher(nodes)
		app := &core.ServiceApplication{
			Id:     core.ServiceApplicationId{Name: "checkout-api", Kind: "Deployment", Namespace: "demo"},
			Labels: map[string]string{"service": "checkout"},
		}
		node, err := source.matchApplicationToNode(app, acct)
		if err != nil || node != demoWorker {
			t.Fatalf("checkout-api in demo = %v, %v; want demo/checkout-worker", node, err)
		}
	})

	t.Run("kill switch off", func(t *testing.T) {
		t.Setenv(namespaceGuardEnvEnabled, "false")
		source := NewEbpfFlowSource(slog.Default())
		source.InitializeNodeMatcher(nodes)
		node, err := source.matchApplicationToNode(paymentsInDemo, acct)
		if err != nil || node != shopWorker {
			t.Fatalf("guard off: payments-api in demo = %v, %v; want today's shop/payments-worker", node, err)
		}
	})
}

// ---- Datadog APM (no namespace: refuse ambiguous names) -------------------

// Datadog entities carry no namespace. payments runs in both shop and demo, so
// any pick is a guess: the entity must match neither.
func TestDatadogMatcher_RefusesNameInTwoNamespaces(t *testing.T) {
	const acct = "acct-1"
	shopPayments := nsServiceNode("node-shop-payments", "payments", "shop", acct)
	demoPayments := nsServiceNode("node-demo-payments", "payments", "demo", acct)
	nodes := []*core.DbNode{shopPayments, demoPayments}

	t.Run("service tag", func(t *testing.T) {
		src := newDDSourceWithNodes(nodes)
		if n, err := src.matchEntityToNode(ddTestEntity("dd-payments", "payments"), "payments", "Service", acct); err == nil {
			t.Fatalf("ambiguous payments matched %s in namespace %v, want no match", n.UniqueKey, n.Properties["namespace"])
		}
	})

	t.Run("contains fallback", func(t *testing.T) {
		src := newDDSourceWithNodes(nodes)
		entity := &traces.APMEntity{
			ID:         "dd-inferred-payments",
			Attributes: traces.APMEntityAttributes{IDTags: map[string]string{"peer.hostname": "payments"}},
		}
		if n, err := src.matchEntityToNode(entity, "payments", "ExternalService", acct); err == nil {
			t.Fatalf("ambiguous payments matched %s in namespace %v via contains, want no match",
				n.UniqueKey, n.Properties["namespace"])
		}
	})

	t.Run("kill switch off", func(t *testing.T) {
		t.Setenv(namespaceGuardEnvEnabled, "false")
		src := newDDSourceWithNodes(nodes)
		if n, err := src.matchEntityToNode(ddTestEntity("dd-payments", "payments"), "payments", "Service", acct); err != nil || n == nil {
			t.Fatalf("guard off: ambiguous payments = %v, %v; want today's first-found match", n, err)
		}
	})
}

// A name that exists in one namespace only is not ambiguous and still links.
func TestDatadogMatcher_UniqueNameStillMatches(t *testing.T) {
	const acct = "acct-1"
	shopPayments := nsServiceNode("node-shop-payments", "payments", "shop", acct)
	demoFrontend := nsServiceNode("node-demo-frontend", "frontend", "demo", acct)
	src := newDDSourceWithNodes([]*core.DbNode{shopPayments, demoFrontend})

	n, err := src.matchEntityToNode(ddTestEntity("dd-payments", "payments"), "payments", "Service", acct)
	if err != nil || n != shopPayments {
		t.Fatalf("unique payments = %v, %v; want shop/payments", n, err)
	}
}

// The per-run summary LogMetrics prints carries the refused ambiguous lookups,
// so a tester can see them without debug logging.
func TestDatadogMatcher_AmbiguityInRunSummary(t *testing.T) {
	const acct = "acct-1"
	var buf bytes.Buffer
	src := NewDatadogAPMFlowSource(slog.New(slog.NewTextHandler(&buf, nil)))
	src.InitializeNodeMatcher([]*core.DbNode{
		nsServiceNode("node-shop-payments", "payments", "shop", acct),
		nsServiceNode("node-demo-payments", "payments", "demo", acct),
	})

	if _, err := src.matchEntityToNode(ddTestEntity("dd-payments", "payments"), "payments", "Service", acct); err == nil {
		t.Fatal("ambiguous payments matched, want no match")
	}
	src.LogMetrics()

	out := buf.String()
	if !strings.Contains(out, "namespace guard refused ambiguous name matches") ||
		!strings.Contains(out, "source=datadog-apm") ||
		!strings.Contains(out, "payments in demo,shop") {
		t.Errorf("run summary missing the ambiguity line; got:\n%s", out)
	}
}

func nodeNames(nodes []*core.DbNode) []string {
	out := make([]string, 0, len(nodes))
	for _, n := range nodes {
		name, _ := n.Properties["name"].(string)
		ns, _ := n.Properties["namespace"].(string)
		out = append(out, ns+"/"+name)
	}
	return out
}

// ---- Fix round 1 ---------------------------------------------------------

// A node a flow source minted from a logical namespace (an OTel
// service.namespace no cluster has) must not make a cluster-unique name
// ambiguous: payments exists in the cluster only in demo.
func TestDatadogMatcher_LogicalNamespaceIsNotAmbiguous(t *testing.T) {
	const acct = "acct-1"
	demoPayments := nsServiceNode("node-demo-payments", "payments", "demo", acct)
	minted := nsServiceNode("node-minted-payments", "payments", "checkout-team", acct)
	minted.Source = "traces"
	minted.UniqueKey = "traces:" + acct + ":checkout-team:Service::payments"

	for name, nodes := range map[string][]*core.DbNode{
		"cluster node first": {demoPayments, minted},
		"minted node first":  {minted, demoPayments},
	} {
		t.Run(name, func(t *testing.T) {
			src := newDDSourceWithNodes(nodes)
			n, err := src.matchEntityToNode(ddTestEntity("dd-payments", "payments"), "payments", "Service", acct)
			if err != nil || n != demoPayments {
				t.Fatalf("payments = %v, %v; want demo/payments", n, err)
			}
			if count, _ := src.GetNodeMatcher().AmbiguityRejectionSummary(); count != 0 {
				t.Errorf("ambiguity rejections = %d, want 0", count)
			}
		})
	}
}

// New Relic service names (peer.service, hostname, caller service.name,
// NerdGraph targets) carry no namespace either, so they get Datadog's rule.
func TestNewRelic_NameWithoutNamespaceRefusesAmbiguous(t *testing.T) {
	const acct = "acct-1"
	shopPayments := nsServiceNode("node-shop-payments", "payments", "shop", acct)
	demoPayments := nsServiceNode("node-demo-payments", "payments", "demo", acct)
	demoFrontend := nsServiceNode("node-demo-frontend", "frontend", "demo", acct)
	nodes := []*core.DbNode{shopPayments, demoPayments, demoFrontend}

	t.Run("ambiguous name is refused and counted", func(t *testing.T) {
		src := newNRSourceWithNodes(nodes)
		if n := src.resolveTarget("peer_service", "payments", "", "", acct, nil); n != nil {
			t.Fatalf("ambiguous payments matched %s in namespace %v, want no match", n.UniqueKey, n.Properties["namespace"])
		}
		count, sample := src.GetNodeMatcher().AmbiguityRejectionSummary()
		if count == 0 || len(sample) != 1 || sample[0] != "payments in demo,shop" {
			t.Errorf("ambiguity summary = %d %v, want >0 [payments in demo,shop]", count, sample)
		}
	})

	t.Run("unique name still matches", func(t *testing.T) {
		src := newNRSourceWithNodes(nodes)
		if n := src.resolveTarget("peer_service", "frontend", "", "", acct, nil); n != demoFrontend {
			t.Fatalf("unique frontend = %v, want demo/frontend", n)
		}
	})

	t.Run("kill switch off", func(t *testing.T) {
		t.Setenv(namespaceGuardEnvEnabled, "false")
		src := newNRSourceWithNodes(nodes)
		if n := src.resolveTarget("peer_service", "payments", "", "", acct, nil); n == nil {
			t.Fatal("guard off: ambiguous payments got no match, want today's first-found match")
		}
	})
}
