package opencostengine

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/opencost/opencost/core/pkg/log"
	"github.com/opencost/opencost/core/pkg/opencost"
	"github.com/opencost/opencost/core/pkg/protocol"
	"github.com/opencost/opencost/core/pkg/util/httputil"
	"github.com/opencost/opencost/core/pkg/util/timeutil"
	"github.com/opencost/opencost/pkg/costmodel"
	"github.com/opencost/opencost/pkg/env"
)

// streamableParams are the only query parameters serveAllocationStreaming
// handles itself. They are exactly what the spend sync sends. A request carrying
// anything else goes to upstream's handler, so the many options this path does
// not reimplement (idle, sharing, accumulation, filters) keep upstream's meaning.
var streamableParams = map[string]bool{"window": true, "step": true, "aggregate": true}

// serveAllocationStreaming answers /allocation/compute like upstream's
// ComputeAllocationHandler, but computes the window an hour at a time (see
// queryAllocationChunked) and writes the response one allocation at a time.
//
// Upstream encodes the whole AllocationSetRange before writing a byte: goccy
// builds the set's JSON, compacts it into a second buffer, and encoding/json's
// Encoder compacts it into a third. On a cluster with heavy pod churn (CI
// runners, Jobs) that is several copies of a response that grows with every pod
// that ran in the window, and it was the largest part of the heap at peak. Here
// the encoder only ever holds one allocation.
//
// The envelope and encoding match upstream's byte for byte (see
// allocation_stream_test.go). The content differs in two ways: pod labels and
// annotations are left out, and each set is the sum of hourly computes, which
// lands within ~0.5% of a single compute over the same set on the clusters
// measured. Returns false, having written nothing, when the request uses parameters this
// path does not handle.
//
// The parameter handling below is copied from upstream v1.120.4's
// ComputeAllocationHandler. A change to QueryAllocation's signature fails to
// compile, but a change to upstream's defaults would not, so
// TestOpenCostVersionPinnedForStreamingHandler fails on any OpenCost bump until
// someone re-checks this function against the new handler.
func serveAllocationStreaming(a *costmodel.Accesses, w http.ResponseWriter, r *http.Request) bool {
	for key := range r.URL.Query() {
		if !streamableParams[key] {
			return false
		}
	}
	qp := httputil.NewQueryParams(r.URL.Query())

	// No step means one set covering the window, as upstream's default does with
	// no accumulation. Upstream's named steps (day, week, ...) are left to it.
	stepRaw := strings.TrimSpace(strings.ToLower(qp.Get("step", "")))
	window, err := opencost.ParseWindowWithOffset(qp.Get("window", ""), env.GetParsedUTCOffset())
	if err != nil {
		http.Error(w, fmt.Sprintf("Invalid 'window' parameter: %s", err), http.StatusBadRequest)
		return true
	}
	step := window.Duration()
	if stepRaw != "" {
		if step, err = timeutil.ParseDuration(stepRaw); err != nil {
			return false
		}
	}
	aggregateBy, err := costmodel.ParseAggregationProperties(qp.GetList("aggregate", ","))
	if err != nil {
		http.Error(w, fmt.Sprintf("Invalid 'aggregate' parameter: %s", err), http.StatusBadRequest)
		return true
	}

	query := func(cw opencost.Window, cstep time.Duration) (*opencost.AllocationSetRange, error) {
		return a.Model.QueryAllocation(cw, cstep, aggregateBy, false, false, false, false, false, opencost.AccumulateOptionNone, false, "")
	}
	asr, err := queryAllocationChunked(query, window, step, computeChunk(), queryResolution(), time.Now())
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "bad request") {
			protocol.HTTP().WriteError(w, protocol.HTTP().BadRequest(err.Error()))
		} else {
			protocol.HTTP().WriteError(w, protocol.HTTP().InternalServerError(err.Error()))
		}
		return true
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	// The status line is already sent, so a failure past this point can only
	// cut the body short. The caller then fails to decode it and retries the
	// window on its next run, which is what a 500 would have led to anyway.
	if err := writeAllocationResponse(w, asr); err != nil {
		log.Errorf("cost-server: streaming allocation response: %s", err)
	}
	return true
}

// writeAllocationResponse writes {"code":200,"data":<asr>} followed by a
// newline, the envelope upstream's protocol.WriteData produces.
func writeAllocationResponse(w io.Writer, asr *opencost.AllocationSetRange) error {
	bw := bufio.NewWriterSize(w, 64*1024)
	if _, err := bw.WriteString(`{"code":200,"data":`); err != nil {
		return err
	}
	if err := writeAllocationSetRange(bw, asr); err != nil {
		return err
	}
	if _, err := bw.WriteString("}\n"); err != nil {
		return err
	}
	return bw.Flush()
}

func writeAllocationSetRange(bw *bufio.Writer, asr *opencost.AllocationSetRange) error {
	if asr == nil || asr.Allocations == nil {
		_, err := bw.WriteString("null")
		return err
	}
	if err := bw.WriteByte('['); err != nil {
		return err
	}
	for i, as := range asr.Allocations {
		if i > 0 {
			if err := bw.WriteByte(','); err != nil {
				return err
			}
		}
		if err := writeAllocationSet(bw, as); err != nil {
			return err
		}
	}
	return bw.WriteByte(']')
}

func writeAllocationSet(bw *bufio.Writer, as *opencost.AllocationSet) error {
	if as == nil || as.Allocations == nil {
		_, err := bw.WriteString("null")
		return err
	}
	// Map keys sorted, as encoding/json and goccy both emit them.
	names := make([]string, 0, len(as.Allocations))
	for name := range as.Allocations {
		names = append(names, name)
	}
	sort.Strings(names)

	if err := bw.WriteByte('{'); err != nil {
		return err
	}
	for i, name := range names {
		if i > 0 {
			if err := bw.WriteByte(','); err != nil {
				return err
			}
		}
		key, err := json.Marshal(name)
		if err != nil {
			return err
		}
		if _, err := bw.Write(key); err != nil {
			return err
		}
		if err := bw.WriteByte(':'); err != nil {
			return err
		}
		// json.Marshal (not MarshalJSON directly) so the Marshaler output is
		// compacted and HTML-escaped exactly as upstream's encoder does it.
		value, err := json.Marshal(as.Allocations[name])
		if err != nil {
			return fmt.Errorf("allocation %s: %w", name, err)
		}
		if _, err := bw.Write(value); err != nil {
			return err
		}
	}
	return bw.WriteByte('}')
}
