package observability

import (
	"fmt"
	"nudgebee/services/common"
	"nudgebee/services/eventrule/playbooks"
	"nudgebee/services/query"
	"nudgebee/services/security"
	"sort"
	"strings"
)

const (
	// slowSpanScanLimit is how many of the workload's own spans are read,
	// longest first, to pick its slowest requests from. Sorted again in memory
	// because not every trace source honours an order on duration.
	slowSpanScanLimit = 200
	// slowTraceLimit is how many of the slowest requests are expanded into full
	// traces.
	slowTraceLimit = 3
	// slowTraceSpanLimit caps the spans read for one slow request's trace.
	slowTraceSpanLimit = 1000
	// slowTimeTopOps is how many operations the time breakdown names.
	slowTimeTopOps = 3
)

// isRequestEntrySpan reports whether a span is a request the workload served
// (server or message-consumer side). Client spans are left out: a long-lived
// stream the workload holds open (a feature-flag EventStream lasts
// minutes) or a node-agent client span with no children would otherwise take
// every slot. Span kinds are spelled per provider ("Server",
// "SPAN_KIND_SERVER", "server"), hence the substring match.
func isRequestEntrySpan(s common.OpenTelemetryTrace) bool {
	kind := strings.ToLower(s.SpanKind)
	return strings.Contains(kind, "server") || strings.Contains(kind, "consumer")
}

// pickSlowestRequestSpans returns the longest request-entry spans, one per
// trace, up to limit.
func pickSlowestRequestSpans(spans []common.OpenTelemetryTrace, limit int) []common.OpenTelemetryTrace {
	entries := make([]common.OpenTelemetryTrace, 0, len(spans))
	for _, s := range spans {
		if s.TraceID != "" && s.SpanID != "" && s.DurationNs > 0 && isRequestEntrySpan(s) {
			entries = append(entries, s)
		}
	}
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].DurationNs > entries[j].DurationNs })

	seen := map[string]struct{}{}
	var out []common.OpenTelemetryTrace
	for _, s := range entries {
		if _, ok := seen[s.TraceID]; ok {
			continue
		}
		seen[s.TraceID] = struct{}{}
		out = append(out, s)
		if len(out) == limit {
			break
		}
	}
	return out
}

// querySlowestRequestTraces returns the workload's slowest served requests in
// the window and the spans of each request (its subtree in the trace). A
// latency alert has no error spans, and the most recent spans of a busy
// workload are its fast, healthy requests, so an investigation never sees that
// the slow ones spent their time in a downstream service's database query. own is the query the requests were
// picked from, for the evidence's executed-query info.
func (a *observabilityTracesAction) querySlowestRequestTraces(ctx *security.RequestContext, accountId, workload, namespace string, startMs, endMs int64) (roots, spans []common.OpenTelemetryTrace, own TracesResult, err error) {
	own, err = GetTraces(ctx, TracesV3Request{
		AccountId:            accountId,
		StartTime:            startMs,
		EndTime:              endMs,
		IncludeExecutedQuery: true,
		QueryRequest: TracesQueryBuilderRequest{
			Where: query.QueryWhereClause{
				Binary: query.BinaryWhereClause{
					"workload_name":      {query.Eq: workload},
					"workload_namespace": {query.Eq: namespace},
				},
			},
			Limit:   slowSpanScanLimit,
			OrderBy: []query.QueryOrderBy{{Column: "duration_ns", Order: query.Desc}},
		},
	})
	if err != nil {
		return nil, nil, own, fmt.Errorf("querySlowestRequestTraces: own spans: %w", err)
	}
	var all []common.OpenTelemetryTrace
	for _, r := range pickSlowestRequestSpans(own.Traces, slowTraceLimit) {
		// One trace per query, so a wide trace cannot crowd the others out of
		// the row limit. A trace that fills the limit is left out: its later
		// spans are missing, and a request whose calls are missing would read
		// as time spent in the request itself — the caller the evidence is
		// meant to stop blaming.
		tree, expErr := a.queryTraceTrees(ctx, accountId, []string{r.TraceID}, startMs, endMs, slowTraceSpanLimit)
		if expErr != nil {
			ctx.GetLogger().Warn("traces auto action: slow request trace read failed, skipped",
				"trace_id", r.TraceID, "error", expErr)
			continue
		}
		if len(tree.Traces) >= slowTraceSpanLimit {
			ctx.GetLogger().Info("traces auto action: slow request trace too wide to read whole, skipped",
				"trace_id", r.TraceID, "spans", len(tree.Traces))
			continue
		}
		roots = append(roots, r)
		all = append(all, tree.Traces...)
	}
	if len(roots) == 0 {
		return nil, nil, own, nil
	}
	return roots, requestSubtrees(roots, mergeSpansDedup(roots, all)), own, nil
}

// spanForest indexes spans by trace and span id with their direct children,
// so a request can be walked from its entry span by parent_span_id.
type spanForest struct {
	byID     map[string]common.OpenTelemetryTrace
	children map[string][]string
}

func spanKey(traceID, spanID string) string { return traceID + "/" + spanID }

func newSpanForest(spans []common.OpenTelemetryTrace) spanForest {
	f := spanForest{byID: make(map[string]common.OpenTelemetryTrace, len(spans)), children: make(map[string][]string, len(spans))}
	for _, s := range spans {
		if s.TraceID == "" || s.SpanID == "" {
			continue
		}
		id := spanKey(s.TraceID, s.SpanID)
		if _, dup := f.byID[id]; dup {
			continue
		}
		f.byID[id] = s
		if s.ParentSpanID != "" {
			p := spanKey(s.TraceID, s.ParentSpanID)
			f.children[p] = append(f.children[p], id)
		}
	}
	return f
}

// walk visits each root's subtree depth first, children in start order, and
// calls visit with each span and its own time (duration minus its direct
// children's, never below zero).
func (f spanForest) walk(roots []common.OpenTelemetryTrace, visit func(s common.OpenTelemetryTrace, self int64)) {
	visited := map[string]struct{}{}
	var rec func(id string)
	rec = func(id string) {
		if _, ok := visited[id]; ok {
			return
		}
		visited[id] = struct{}{}
		s := f.byID[id]
		kids := f.children[id]
		sort.SliceStable(kids, func(i, j int) bool { return f.byID[kids[i]].Timestamp < f.byID[kids[j]].Timestamp })
		self := s.DurationNs
		for _, c := range kids {
			self -= f.byID[c].DurationNs
		}
		if self < 0 {
			self = 0
		}
		visit(s, self)
		for _, c := range kids {
			rec(c)
		}
	}
	for _, r := range roots {
		if _, ok := f.byID[spanKey(r.TraceID, r.SpanID)]; ok {
			rec(spanKey(r.TraceID, r.SpanID))
		}
	}
}

// requestSubtrees returns the spans under each root (the root included), in
// call order. A trace can be far wider than the request: a load generator's
// root span covers a whole user session, and its other requests would add
// services the slow request never called.
func requestSubtrees(roots, spans []common.OpenTelemetryTrace) []common.OpenTelemetryTrace {
	var out []common.OpenTelemetryTrace
	newSpanForest(spans).walk(roots, func(s common.OpenTelemetryTrace, _ int64) { out = append(out, s) })
	return out
}

// slowRequestTimeInsight says where the slowest requests spent their time: the
// own time of every span under each slow request, summed per service and
// operation. A slowdown inside a called service then reads as that service's
// operation — "product-catalog sql.conn.query 301 ms" — instead of as the
// caller's span that waited for it. Shares are of the summed own time, so
// parallel calls cannot push them past 100%.
func slowRequestTimeInsight(workload string, roots, spans []common.OpenTelemetryTrace) (playbooks.PlaybookActionResponseInsight, bool) {
	if len(roots) == 0 {
		return playbooks.PlaybookActionResponseInsight{}, false
	}
	type opKey struct{ service, span string }
	own := map[opKey]int64{}
	var total int64
	newSpanForest(spans).walk(roots, func(s common.OpenTelemetryTrace, self int64) {
		if self > 0 {
			own[opKey{s.ServiceName, s.SpanName}] += self
			total += self
		}
	})
	if total == 0 {
		return playbooks.PlaybookActionResponseInsight{}, false
	}
	durations := make([]string, 0, len(roots))
	for _, r := range roots {
		durations = append(durations, formatSpanMs(r.DurationNs))
	}

	ops := make([]opKey, 0, len(own))
	for k := range own {
		ops = append(ops, k)
	}
	sort.Slice(ops, func(i, j int) bool {
		if own[ops[i]] != own[ops[j]] {
			return own[ops[i]] > own[ops[j]]
		}
		return ops[i].service+ops[i].span < ops[j].service+ops[j].span
	})
	if len(ops) > slowTimeTopOps {
		ops = ops[:slowTimeTopOps]
	}
	parts := make([]string, 0, len(ops))
	for _, k := range ops {
		parts = append(parts, fmt.Sprintf("%s `%s` %s (%d%%)", firstNonEmpty(k.service, "unknown service"), firstNonEmpty(k.span, "unknown"), formatSpanMs(own[k]), own[k]*100/total))
	}
	return playbooks.PlaybookActionResponseInsight{
		Message: fmt.Sprintf("Slowest %d %s requests (%s): own time in %s.",
			len(roots), workload, strings.Join(durations, ", "), strings.Join(parts, ", ")),
		Severity: "High",
	}, true
}

func formatSpanMs(ns int64) string {
	ms := float64(ns) / 1e6
	if ms >= 10 {
		return fmt.Sprintf("%.0f ms", ms)
	}
	return fmt.Sprintf("%.1f ms", ms)
}
