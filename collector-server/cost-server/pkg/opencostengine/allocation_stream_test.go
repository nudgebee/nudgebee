package opencostengine

import (
	"bytes"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/opencost/opencost/core/pkg/opencost"
	"github.com/opencost/opencost/pkg/costmodel"
)

// The streaming writer must produce the bytes upstream's WriteData does: the
// spend sync and the collector parse this response, and the package promises a
// response byte-identical to the standalone opencost server.

func upstreamBody(t *testing.T, asr *opencost.AllocationSetRange) []byte {
	t.Helper()
	rec := httptest.NewRecorder()
	costmodel.WriteData(rec, asr, nil)
	return rec.Body.Bytes()
}

func streamedBody(t *testing.T, asr *opencost.AllocationSetRange) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := writeAllocationResponse(&buf, asr); err != nil {
		t.Fatalf("writeAllocationResponse: %v", err)
	}
	return buf.Bytes()
}

func assertSameBytes(t *testing.T, asr *opencost.AllocationSetRange) {
	t.Helper()
	want, got := upstreamBody(t, asr), streamedBody(t, asr)
	if !bytes.Equal(want, got) {
		n := len(want)
		if len(got) < n {
			n = len(got)
		}
		i := 0
		for i < n && want[i] == got[i] {
			i++
		}
		lo := max(0, i-80)
		t.Fatalf("bodies differ at byte %d (upstream %d bytes, streamed %d)\nupstream: %q\nstreamed: %q",
			i, len(want), len(got), want[lo:min(len(want), i+80)], got[lo:min(len(got), i+80)])
	}
}

func TestStreamedAllocationResponseMatchesUpstream(t *testing.T) {
	start := time.Date(2026, 10, 28, 0, 0, 0, 0, time.UTC)

	t.Run("multiple sets of mock allocations", func(t *testing.T) {
		assertSameBytes(t, opencost.NewAllocationSetRange(
			opencost.GenerateMockAllocationSet(start),
			opencost.GenerateMockAllocationSetWithAssetProperties(start.Add(24*time.Hour)),
		))
	})

	t.Run("labels needing escapes", func(t *testing.T) {
		// HTML-sensitive and non-ASCII characters exercise the escaping both
		// encoders apply to Marshaler output.
		props := &opencost.AllocationProperties{
			Cluster:   "cluster1",
			Namespace: "ci",
			Pod:       "runner-<a&b>-é",
			Container: "runner",
			Labels:    map[string]string{"note": `quote " back\slash <tag> & amp`, "unicode": "日本 "},
		}
		alloc := opencost.NewMockUnitAllocation("ci/runner-<a&b>-é", start, 24*time.Hour, props)
		assertSameBytes(t, opencost.NewAllocationSetRange(opencost.NewAllocationSet(start, start.Add(24*time.Hour), alloc)))
	})

	t.Run("empty set", func(t *testing.T) {
		assertSameBytes(t, opencost.NewAllocationSetRange(opencost.NewAllocationSet(start, start.Add(24*time.Hour))))
	})

	t.Run("no sets", func(t *testing.T) {
		assertSameBytes(t, opencost.NewAllocationSetRange())
	})

	t.Run("nil set and nil allocation", func(t *testing.T) {
		withNil := opencost.NewAllocationSet(start, start.Add(24*time.Hour))
		withNil.Allocations["gone"] = nil
		assertSameBytes(t, &opencost.AllocationSetRange{Allocations: []*opencost.AllocationSet{nil, withNil}})
	})
}

// serveAllocationStreaming copies upstream's parameter defaults rather than
// calling them, and queryAllocationChunked relies on AllocationSet.Insert merging
// a repeated allocation the way upstream's accumulation does. A version bump has
// to re-check both by hand: compare serveAllocationStreaming with the new
// ComputeAllocationHandler (pkg/costmodel/aggregation.go) and the chunk loop with
// QueryAllocation's step loop (pkg/costmodel/costmodel.go), then update
// checkedOpenCostVersion.
func TestOpenCostVersionPinnedForStreamingHandler(t *testing.T) {
	const checkedOpenCostVersion = "v1.120.4"
	// Test binaries carry no dependency build info, so read the module's go.mod
	// (tests run in the package directory).
	goMod, err := os.ReadFile("../../go.mod")
	if err != nil {
		t.Fatalf("read go.mod: %v", err)
	}
	for _, line := range strings.Split(string(goMod), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != "github.com/opencost/opencost" {
			continue
		}
		if fields[1] != checkedOpenCostVersion {
			t.Fatalf("opencost is %s but serveAllocationStreaming was checked against %s: "+
				"compare it with the new ComputeAllocationHandler and queryAllocationChunked with QueryAllocation's step loop, then update checkedOpenCostVersion",
				fields[1], checkedOpenCostVersion)
		}
		return
	}
	t.Fatal("github.com/opencost/opencost not required in go.mod")
}

// Requests the streaming path does not reimplement must reach upstream's
// handler untouched: serveAllocationStreaming returns false before it writes.
func TestServeAllocationStreamingLeavesOtherRequestsToUpstream(t *testing.T) {
	for _, query := range []string{
		"window=1761609600,1761695999&step=1d&aggregate=node&includeIdle=true",
		"window=1761609600,1761695999&accumulate=true",
		"window=1761609600,1761695999&step=day&aggregate=namespace,pod",
	} {
		t.Run(query, func(t *testing.T) {
			rec := httptest.NewRecorder()
			// No engine is needed: every one of these is rejected before it is used.
			if serveAllocationStreaming(&costmodel.Accesses{}, rec, httptest.NewRequest("GET", "/allocation/compute?"+query, nil)) {
				t.Fatal("handled a request the streaming path does not support")
			}
			if rec.Body.Len() != 0 || len(rec.Header()) != 0 {
				t.Fatalf("wrote before deferring to upstream: headers %v, body %q", rec.Header(), rec.Body.String())
			}
		})
	}
}
