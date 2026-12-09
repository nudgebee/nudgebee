package opencostengine

import (
	"errors"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/opencost/opencost/core/pkg/source"
)

// The usage query formats and QueryCPUUsageMax's node handling mirror upstream
// OpenCost at this version. Bumping it means re-reading upstream's
// metricsquerier.go usage queries and the apply* order in allocation.go, then
// updating this pin.
const mirroredOpenCostVersion = "v1.120.4"

func TestOpenCostVersionMatchesMirroredQueries(t *testing.T) {
	gomod, err := os.ReadFile("../../go.mod")
	if err != nil {
		t.Fatalf("read go.mod: %v", err)
	}
	for _, mod := range []string{
		"github.com/opencost/opencost",
		"github.com/opencost/opencost/core",
		"github.com/opencost/opencost/modules/prometheus-source",
	} {
		want := regexp.MustCompile(`(?m)^\s*` + regexp.QuoteMeta(mod) + `\s+` + regexp.QuoteMeta(mirroredOpenCostVersion) + `\b`)
		if !want.Match(gomod) {
			t.Errorf("%s is not at %s: re-check the mirrored usage queries in querier.go, then update mirroredOpenCostVersion", mod, mirroredOpenCostVersion)
		}
	}
}

func TestAllocatedQuery_TakesNodeFromKubeStateMetrics(t *testing.T) {
	got := allocatedQuery(queryFmtCPURequests, queryFmtCPUUsage, "", "1d", "")
	want := `avg(avg_over_time(kube_pod_container_resource_requests{resource="cpu", unit="core", container!="", container!="POD", node!=""}[1d])) by (container, pod, namespace, node)` +
		` or on(container, pod, namespace) (` +
		`avg(rate(container_cpu_usage_seconds_total{container!="", container!="POD"}[1d])) by (container, pod, namespace)` +
		` * on(pod, namespace) group_left(node) ` +
		`topk by (pod, namespace) (1, max by (pod, namespace, node) (max_over_time(kube_pod_info{node!=""}[1d]))))` +
		` or on(container, pod, namespace) ` +
		`avg(rate(container_cpu_usage_seconds_total{container!="", container!="POD", node!=""}[1d])) by (container, pod, namespace, node)`
	if got != want {
		t.Errorf("allocatedQuery =\n%s\nwant\n%s", got, want)
	}
}

func TestAllocatedQuery_ScopesEveryMatchToTheCluster(t *testing.T) {
	got := allocatedQuery(queryFmtRAMRequests, queryFmtRAMUsage, `, cluster="c1"`, "1d", ", cluster")
	for _, frag := range []string{
		`or on(container, pod, namespace, cluster) (`,
		`* on(pod, namespace, cluster) group_left(node)`,
		`topk by (pod, namespace, cluster)`,
		`max by (pod, namespace, node, cluster)`,
		`kube_pod_info{node!="", cluster="c1"}`,
		`container_memory_working_set_bytes{container!="", container!="POD", node!="", cluster="c1"}[1d])) by (container, pod, namespace, node, cluster)`,
	} {
		if !strings.Contains(got, frag) {
			t.Errorf("query missing %q:\n%s", frag, got)
		}
	}
}

func TestUsageQueries_DoNotGroupByNode(t *testing.T) {
	by := regexp.MustCompile(`by \(([^)]*)\)\s*$`)
	for name, f := range map[string]string{
		"cpu avg": queryFmtCPUUsageAvg,
		"ram avg": queryFmtRAMUsageAvg,
		"ram max": queryFmtRAMUsageMax,
	} {
		q := strings.ReplaceAll(f, "%s", "")
		m := by.FindStringSubmatch(q)
		if m == nil {
			t.Fatalf("%s: no by clause in %s", name, q)
		}
		for _, label := range strings.Split(m[1], ",") {
			if l := strings.TrimSpace(label); l == "node" || l == "instance" {
				t.Errorf("%s groups by %q, which lets a cAdvisor label reassign the pod's node", name, l)
			}
		}
	}
}

func TestFailedFuture_ReportsTheErrorToTheQueryGroup(t *testing.T) {
	boom := errors.New("prometheus timeout")
	grp := source.NewQueryGroup()
	f := source.WithGroup(grp, failedFuture[source.CPUUsageMaxResult]("QueryCPUUsageMax", boom))
	if _, err := f.Await(); !errors.Is(err, boom) {
		t.Errorf("Await err = %v, want %v", err, boom)
	}
	if !grp.HasErrors() {
		t.Error("query group did not record the failure, so ComputeAllocation would not fail")
	}
}

func TestWithoutNode_ClearsNodeAndNeverReturnsNil(t *testing.T) {
	in := []*source.ContainerMetricResult{{Node: "db", Instance: "gke-node-1", Pod: "p"}, nil}
	out := withoutNode(in)
	if len(out) != 2 || out[0].Node != "" || out[0].Instance != "" || out[0].Pod != "p" {
		t.Errorf("withoutNode = %+v", out[0])
	}

	empty := withoutNode(nil)
	if empty == nil {
		t.Fatal("withoutNode(nil) returned nil")
	}
	done := make(chan struct{})
	go func() {
		_, _ = source.NewFutureFrom(empty).Await()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("future over no results never resolved")
	}
}
