package observability

import (
	"nudgebee/services/common"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func slowSpan(trace, id, parent, service, name, kind, ts string, ms float64) common.OpenTelemetryTrace {
	return common.OpenTelemetryTrace{
		TraceID: trace, SpanID: id, ParentSpanID: parent, ServiceName: service,
		SpanName: name, SpanKind: kind, Timestamp: ts, DurationNs: int64(ms * 1e6),
	}
}

// A slow PlaceOrder in a demo shop: the load generator's
// session span holds earlier storefront requests as siblings, and the order's
// time sits in product-catalog's SQL query under checkout's GetProduct calls.
func slowOrderTrace() []common.OpenTelemetryTrace {
	return []common.OpenTelemetryTrace{
		slowSpan("t1", "lg", "", "load-generator", "user_checkout_multi", "Internal", "10:34:00.000", 723.3),
		slowSpan("t1", "fe-get", "lg", "frontend", "GET /api/products", "Server", "10:34:00.010", 7.1),
		slowSpan("t1", "pc-fe", "fe-get", "product-catalog", "oteldemo.ProductCatalogService/GetProduct", "Server", "10:34:00.011", 5.3),
		slowSpan("t1", "fe-po", "lg", "frontend", "grpc.oteldemo.CheckoutService/PlaceOrder", "Client", "10:34:00.100", 686),
		slowSpan("t1", "po", "fe-po", "checkout", "oteldemo.CheckoutService/PlaceOrder", "Server", "10:34:00.101", 685.1),
		slowSpan("t1", "prep", "po", "checkout", "prepareOrderItemsAndShippingQuoteFromCart", "Internal", "10:34:00.102", 562.3),
		slowSpan("t1", "gp1", "prep", "checkout", "oteldemo.ProductCatalogService/GetProduct", "Client", "10:34:00.103", 64.7),
		slowSpan("t1", "pc1", "gp1", "product-catalog", "oteldemo.ProductCatalogService/GetProduct", "Server", "10:34:00.104", 64.2),
		slowSpan("t1", "sql1", "pc1", "product-catalog", "sql.conn.query", "Client", "10:34:00.105", 62.2),
		slowSpan("t1", "gp2", "prep", "checkout", "oteldemo.ProductCatalogService/GetProduct", "Client", "10:34:00.170", 192),
		slowSpan("t1", "pc2", "gp2", "product-catalog", "oteldemo.ProductCatalogService/GetProduct", "Server", "10:34:00.171", 191.5),
		slowSpan("t1", "sql2", "pc2", "product-catalog", "sql.conn.query", "Client", "10:34:00.172", 178.1),
		slowSpan("t1", "quote", "prep", "checkout", "HTTP POST", "Client", "10:34:00.370", 234.9),
		slowSpan("t1", "ship", "quote", "shipping", "POST /get-quote", "Server", "10:34:00.371", 230.6),
		slowSpan("t1", "pay", "po", "checkout", "oteldemo.PaymentService/Charge", "Client", "10:34:00.700", 2.3),
	}
}

func TestPickSlowestRequestSpans_ServedRequestsOnly(t *testing.T) {
	spans := []common.OpenTelemetryTrace{
		slowSpan("t9", "stream", "", "checkout", "flagd.evaluation.v2.Service/EventStream", "Client", "", 600000),
		slowSpan("t8", "ebpf", "", "checkout", "POST", "", "", 231),
		slowSpan("t1", "po", "", "checkout", "PlaceOrder", "Server", "", 685),
		slowSpan("t1", "prep", "po", "checkout", "prepare", "Internal", "", 562),
		slowSpan("t2", "po2", "", "checkout", "PlaceOrder", "SPAN_KIND_SERVER", "", 71),
		slowSpan("t3", "po3", "", "checkout", "PlaceOrder", "server", "", 344),
		slowSpan("t4", "c4", "", "checkout", "orders consume", "Consumer", "", 20),
		slowSpan("t1", "po-dup", "", "checkout", "PlaceOrder", "Server", "", 300),
	}

	got := pickSlowestRequestSpans(spans, 3)

	require.Len(t, got, 3)
	assert.Equal(t, []string{"po", "po3", "po2"}, []string{got[0].SpanID, got[1].SpanID, got[2].SpanID},
		"sorted here, not trusted to the source; a stream or client span never takes a slot; one per trace")
}

func TestPickSlowestRequestSpans_NoServedRequests(t *testing.T) {
	spans := []common.OpenTelemetryTrace{slowSpan("t9", "stream", "", "recommendation", "EventStream", "Client", "", 600000)}
	assert.Empty(t, pickSlowestRequestSpans(spans, 3))
}

func TestRequestSubtrees_DropsSessionSiblings(t *testing.T) {
	trace := slowOrderTrace()
	root := trace[4] // checkout PlaceOrder

	got := requestSubtrees([]common.OpenTelemetryTrace{root}, trace)

	ids := make([]string, 0, len(got))
	for _, s := range got {
		ids = append(ids, s.SpanID)
	}
	assert.Equal(t, []string{"po", "prep", "gp1", "pc1", "sql1", "gp2", "pc2", "sql2", "quote", "ship", "pay"}, ids,
		"the order's own calls in call order; the session span and the earlier storefront request are not part of it")
}

func TestSlowRequestTimeInsight_NamesTheDownstreamQuery(t *testing.T) {
	trace := slowOrderTrace()
	root := trace[4]

	in, ok := slowRequestTimeInsight("checkout", []common.OpenTelemetryTrace{root}, requestSubtrees([]common.OpenTelemetryTrace{root}, trace))

	require.True(t, ok)
	assert.Equal(t, "High", in.Severity, "the investigate page buckets only Critical/High/Info")
	assert.Equal(t,
		"Slowest 1 checkout requests (685 ms): own time in product-catalog `sql.conn.query` 240 ms (35%), shipping `POST /get-quote` 231 ms (33%), checkout `oteldemo.CheckoutService/PlaceOrder` 120 ms (17%).",
		in.Message)
}

func TestSlowRequestTimeInsight_ParallelCallsStayUnder100Percent(t *testing.T) {
	spans := []common.OpenTelemetryTrace{
		slowSpan("t1", "root", "", "api", "GET /x", "Server", "1", 100),
		slowSpan("t1", "a", "root", "db", "query a", "Client", "2", 90),
		slowSpan("t1", "b", "root", "db", "query b", "Client", "2", 90),
	}

	in, ok := slowRequestTimeInsight("api", spans[:1], spans)

	require.True(t, ok)
	assert.Contains(t, in.Message, "db `query a` 90 ms (50%)")
	assert.Contains(t, in.Message, "db `query b` 90 ms (50%)")
	assert.NotContains(t, in.Message, "api `GET /x`", "a parent fully covered by its calls has no own time")
}

func TestSlowRequestTimeInsight_NothingToReport(t *testing.T) {
	_, ok := slowRequestTimeInsight("api", nil, nil)
	assert.False(t, ok)

	zero := []common.OpenTelemetryTrace{slowSpan("t1", "root", "", "api", "GET /x", "Server", "1", 0)}
	_, ok = slowRequestTimeInsight("api", zero, zero)
	assert.False(t, ok)
}
