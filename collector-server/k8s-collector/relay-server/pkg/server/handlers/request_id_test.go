package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"go.opentelemetry.io/otel/metric/noop"
	tracer "go.opentelemetry.io/otel/trace/noop"

	"nudgebee/relay-server/pkg/config"
	"nudgebee/relay-server/pkg/models"
	"nudgebee/relay-server/pkg/mq"
)

// idRecordingRPC records the correlation ID and published request_id of every
// call. fakeRPCClient is passed by value, so it cannot record.
type idRecordingRPC struct {
	fakeRPCClient
	mu       sync.Mutex
	corrIDs  []string
	bodyRIDs []string
}

func (r *idRecordingRPC) Call(_ context.Context, _, _ string, payload []byte, corrID string) ([]byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.corrIDs = append(r.corrIDs, corrID)
	r.bodyRIDs = append(r.bodyRIDs, gjson.GetBytes(payload, "request_id").String())
	return []byte(`{"status_code":200}`), nil
}

func requestRouter(rpc mq.RPCClient) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	cfg := &config.Config{}
	cfg.HTTP.WriteTimeout = time.Second
	cfg.RabbitMQ.ExchangeName = "exch"
	tr := tracer.NewTracerProvider().Tracer("test")
	meter := noop.NewMeterProvider().Meter("test")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	r.POST("/request", NewRequestHandler(&fakeStore{allowed: true}, rpc, &fakeEnsurer{}, nil, cfg, nil, &tr, &meter, logger))
	return r
}

// Requests without a request_id used to get the clock's nanoseconds as their
// ID, so two arriving in the same nanosecond shared one and got each other's
// replies. Each must now get its own, and the published body must carry the
// same ID the reply is matched on.
func TestRequestHandler_MissingRequestIDGetsUniqueID(t *testing.T) {
	rpc := &idRecordingRPC{}
	router := requestRouter(rpc)
	body, _ := json.Marshal(models.ExternalActionRequest{Body: models.ActionRequestBody{AccountID: "acct1"}})

	const n = 50
	var wg sync.WaitGroup
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w := httptest.NewRecorder()
			req := httptest.NewRequest("POST", "/request", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			router.ServeHTTP(w, req)
			require.Equal(t, 200, w.Code)
		}()
	}
	wg.Wait()

	require.Len(t, rpc.corrIDs, n)
	seen := map[string]bool{}
	for i, id := range rpc.corrIDs {
		_, err := uuid.Parse(id)
		require.NoError(t, err, "generated ID %q is not a UUID", id)
		require.False(t, seen[id], "ID %q given to two requests", id)
		seen[id] = true
		require.Equal(t, id, rpc.bodyRIDs[i], "published request_id must match the correlation ID")
	}
}

// A caller-supplied request_id that is already in flight is refused with 409,
// at once, instead of the caller waiting out its timeout.
func TestRequestHandler_DuplicateRequestIDIs409(t *testing.T) {
	rpc := fakeRPCClient{err: fmt.Errorf("%w: rid123", mq.ErrDuplicateCorrID)}
	router := setupRouter(&fakeStore{allowed: true}, rpc)
	b, _ := json.Marshal(models.ExternalActionRequest{
		Body:      models.ActionRequestBody{AccountID: "acct1"},
		RequestID: "rid123",
	})
	w := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/request", bytes.NewBuffer(b))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(w, req)

	require.Equal(t, 409, w.Code)
	var resp map[string][]map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.Equal(t, float64(409), resp["errors"][0]["code"])
}
