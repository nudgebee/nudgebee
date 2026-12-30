package handlers

import (
	"bytes"
	"context"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric/noop"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	tracenoop "go.opentelemetry.io/otel/trace/noop"

	"nudgebee/relay-server/pkg/config"
	"nudgebee/relay-server/pkg/server/metrics"
)

// replyingRPCClient answers every Call with reply and counts the calls.
type replyingRPCClient struct {
	recordingRPCClient
	reply []byte
	calls atomic.Int32
}

func (r *replyingRPCClient) Call(context.Context, string, string, []byte, string) ([]byte, error) {
	r.calls.Add(1)
	return r.reply, nil
}

// sizeTestRelay serves /request with the given limits and returns the router,
// the RPC client and a reader for the metrics it records.
func sizeTestRelay(t *testing.T, wsLimit, brokerLimit int64, reply string) (*gin.Engine, *replyingRPCClient, *sdkmetric.ManualReader) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	reader := sdkmetric.NewManualReader()
	require.NoError(t, metrics.Init(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("test")))
	cfg := &config.Config{}
	cfg.HTTP.WriteTimeout = time.Second
	cfg.WS.MaxMessageBytes = wsLimit
	cfg.RabbitMQ.MaxMessageBytes = brokerLimit
	rpc := &replyingRPCClient{reply: []byte(reply)}
	tr := tracenoop.NewTracerProvider().Tracer("test")
	meter := noop.NewMeterProvider().Meter("test")
	r := gin.New()
	r.POST("/request", NewRequestHandler(&fakeStore{allowed: true}, rpc, &fakeEnsurer{}, &fakeProber{}, cfg, nil, &tr, &meter, routingLogger()))
	return r, rpc, reader
}

func k8sRequest(action string, padding int) []byte {
	return []byte(`{"body":{"account_id":"acct-1","action_name":"` + action + `","action_params":{"script":"` + strings.Repeat("x", padding) + `"}}}`)
}

func post(r *gin.Engine, body []byte) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("POST", "/request", bytes.NewReader(body)))
	return w
}

// collected returns the int64 sum (counter) or count (histogram) per action for
// the named metric.
func collected(t *testing.T, reader *sdkmetric.ManualReader, name string) map[string]int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))
	out := map[string]int64{}
	action := func(set attribute.Set) string {
		v, _ := set.Value("action")
		return v.AsString()
	}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != name {
				continue
			}
			switch data := m.Data.(type) {
			case metricdata.Sum[int64]:
				for _, dp := range data.DataPoints {
					out[action(dp.Attributes)] += dp.Value
				}
			case metricdata.Histogram[int64]:
				for _, dp := range data.DataPoints {
					out[action(dp.Attributes)] += int64(dp.Count)
				}
			}
		}
	}
	return out
}

// A request the broker would refuse is answered 413 before it is published:
// publishing it would close the channel every other request shares.
func TestRequestHandler_RefusesARequestOverTheBrokerLimit(t *testing.T) {
	r, rpc, reader := sizeTestRelay(t, 1<<20, 4<<10, `{"status_code":200}`)

	w := post(r, k8sRequest("pod_script_run_enricher", 8<<10))

	assert.Equal(t, 413, w.Code)
	assert.Contains(t, w.Body.String(), "message broker")
	assert.Zero(t, rpc.calls.Load(), "an over-limit request must not be published")
	assert.Equal(t, map[string]int64{"pod_script_run_enricher": 1}, collected(t, reader, "nb_relay_requests_too_large_total"))
}

// A body larger than anything the relay can deliver is refused while it is read.
func TestRequestHandler_RefusesABodyOverTheReadLimit(t *testing.T) {
	r, rpc, reader := sizeTestRelay(t, 4<<10, 1<<20, `{"status_code":200}`)

	w := post(r, k8sRequest("get_resource", 8<<10))

	assert.Equal(t, 413, w.Code)
	assert.Contains(t, w.Body.String(), "relay's")
	assert.Zero(t, rpc.calls.Load())
	assert.Equal(t, map[string]int64{"unknown": 1}, collected(t, reader, "nb_relay_requests_too_large_total"))
}

func TestRequestHandler_RecordsReplySizeByAction(t *testing.T) {
	reply := `{"status_code":200,"data":{"findings":[]}}`
	r, rpc, reader := sizeTestRelay(t, 1<<20, 1<<20, reply)

	w := post(r, k8sRequest("get_resource", 10))

	require.Equal(t, 200, w.Code, w.Body.String())
	assert.Equal(t, int32(1), rpc.calls.Load())
	assert.Equal(t, map[string]int64{"get_resource": 1}, collected(t, reader, "nb_relay_agent_reply_bytes"))
	assert.Empty(t, collected(t, reader, "nb_relay_agent_replies_too_large_total"))
}

// The relay's own "too large" reply is counted per action, not recorded as a
// reply size (its few bytes say nothing about how big the agent's answer was).
func TestRequestHandler_CountsTooLargeRepliesByAction(t *testing.T) {
	reply := `{"status_code":413,"action":"error","data":"agent reply was 20.7 MiB, over the message broker's 16.0 MiB message limit"}`
	r, _, reader := sizeTestRelay(t, 1<<20, 1<<20, reply)

	w := post(r, k8sRequest("kubectl_command_executor", 10))

	require.Equal(t, 200, w.Code)
	assert.Equal(t, map[string]int64{"kubectl_command_executor": 1}, collected(t, reader, "nb_relay_agent_replies_too_large_total"))
	assert.Empty(t, collected(t, reader, "nb_relay_agent_reply_bytes"))
}

// A failure reply (here the relay's own 504) is not a reply size.
func TestRequestHandler_FailureRepliesAreNotReplySizes(t *testing.T) {
	r, _, reader := sizeTestRelay(t, 1<<20, 1<<20, `{"status_code":504,"action":"error","data":"request expired"}`)

	require.Equal(t, 200, post(r, k8sRequest("get_resource", 10)).Code)
	assert.Empty(t, collected(t, reader, "nb_relay_agent_reply_bytes"))
	assert.Empty(t, collected(t, reader, "nb_relay_agent_replies_too_large_total"))
}

// Limits of 0 mean no cap, as before.
func TestRequestHandler_NoLimitsConfiguredPublishesAsBefore(t *testing.T) {
	r, rpc, _ := sizeTestRelay(t, 0, 0, `{"status_code":200}`)

	w := post(r, k8sRequest("get_resource", 64<<10))

	require.Equal(t, 200, w.Code, w.Body.String())
	assert.Equal(t, int32(1), rpc.calls.Load())
}
