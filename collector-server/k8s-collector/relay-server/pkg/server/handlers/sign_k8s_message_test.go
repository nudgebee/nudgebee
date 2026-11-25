package handlers

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"io"
	"log/slog"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"go.opentelemetry.io/otel/metric/noop"
	tracenoop "go.opentelemetry.io/otel/trace/noop"

	"nudgebee/relay-server/pkg/config"
	"nudgebee/relay-server/pkg/signing"
)

// payloadRecordingRPC records every published payload.
type payloadRecordingRPC struct {
	fakeRPCClient
	mu       sync.Mutex
	payloads [][]byte
	resp     []byte
}

func (r *payloadRecordingRPC) Call(_ context.Context, _, _ string, payload []byte, _ string) ([]byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.payloads = append(r.payloads, payload)
	return r.resp, nil
}

func testSigner(t *testing.T) (*signing.Signer, ed25519.PublicKey) {
	t.Helper()
	seed := make([]byte, ed25519.SeedSize)
	for i := range seed {
		seed[i] = byte(i + 11)
	}
	s, err := signing.NewSigner(base64.StdEncoding.EncodeToString(seed), "k1", slog.New(slog.NewTextHandler(io.Discard, nil)))
	require.NoError(t, err)
	return s, ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey)
}

func requireV2(t *testing.T, pub ed25519.PublicKey, published []byte, kind string) []byte {
	t.Helper()
	signedPayload := []byte(gjson.GetBytes(published, "relay_signed_payload").String())
	require.NotEmpty(t, signedPayload, "relay_signed_payload missing: %s", published)
	sig, err := base64.StdEncoding.DecodeString(gjson.GetBytes(published, "relay_signature_v2").String())
	require.NoError(t, err)
	msg := signing.V2Message(kind, gjson.GetBytes(published, "relay_signed_at").String(), gjson.GetBytes(published, "relay_nonce").String(), signedPayload)
	require.True(t, ed25519.Verify(pub, msg, sig), "relay_signature_v2 does not verify")
	return signedPayload
}

func signingTestConfig(signK8s bool) *config.Config {
	cfg := &config.Config{}
	cfg.HTTP.WriteTimeout = time.Second
	cfg.RabbitMQ.ExchangeName = "exch"
	cfg.Signing.SignK8sEnabled = signK8s
	return cfg
}

// A pod-shell request to a k8s agent is published with a v2 signature over the
// exact request it carries.
func TestWSHandler_SignsTerminalRequest(t *testing.T) {
	signer, pub := testSigner(t)
	rpc := &payloadRecordingRPC{resp: []byte(`{"status_code":200,"data":"{}"}`)}
	gin.SetMode(gin.TestMode)
	r := gin.New()
	tr := tracenoop.NewTracerProvider().Tracer("test")
	meter := noop.NewMeterProvider().Meter("test")
	r.POST("/ws", WSHandler(&fakeStore{allowed: true}, rpc, signingTestConfig(true), signer, &tr, &meter, slog.New(slog.NewTextHandler(io.Discard, nil))))

	w := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/ws", bytes.NewBufferString(`{"account_id":"11111111-1111-1111-1111-11111111111a","action":"start","name":"web","namespace":"shop"}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	require.Equal(t, 200, w.Code, w.Body.String())

	require.Len(t, rpc.payloads, 1)
	signed := requireV2(t, pub, rpc.payloads[0], signing.KindTerminal)
	require.Equal(t, "start", gjson.GetBytes(signed, "action").String())
	require.Equal(t, "web", gjson.GetBytes(signed, "name").String())
	// The outer request is unchanged for agents that don't verify.
	require.Equal(t, "start", gjson.GetBytes(rpc.payloads[0], "action").String())
}

// The signing kill-switch leaves the message unsigned.
func TestWSHandler_SignK8sDisabled(t *testing.T) {
	signer, _ := testSigner(t)
	rpc := &payloadRecordingRPC{resp: []byte(`{"status_code":200,"data":"{}"}`)}
	gin.SetMode(gin.TestMode)
	r := gin.New()
	tr := tracenoop.NewTracerProvider().Tracer("test")
	meter := noop.NewMeterProvider().Meter("test")
	r.POST("/ws", WSHandler(&fakeStore{allowed: true}, rpc, signingTestConfig(false), signer, &tr, &meter, slog.New(slog.NewTextHandler(io.Discard, nil))))

	w := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/ws", bytes.NewBufferString(`{"account_id":"11111111-1111-1111-1111-11111111111a","action":"read","session_id":"s"}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	require.Len(t, rpc.payloads, 1)
	require.False(t, gjson.GetBytes(rpc.payloads[0], "relay_signature_v2").Exists())
}

// A Grafana proxy call to a k8s agent is published with a v2 signature over the
// serialized HTTP request.
func TestGrafanaHandler_SignsK8sRequest(t *testing.T) {
	signer, pub := testSigner(t)
	rpc := &payloadRecordingRPC{resp: []byte(`{"status_code":200,"data":"{}"}`)}
	gin.SetMode(gin.TestMode)
	r := gin.New()
	tr := tracenoop.NewTracerProvider().Tracer("test")
	meter := noop.NewMeterProvider().Meter("test")
	r.Any("/grafana/*path", NewGrafanaHandler(&fakeStore{allowed: true}, rpc, nil, signingTestConfig(true), signer, &tr, &meter, slog.New(slog.NewTextHandler(io.Discard, nil))))

	w := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/grafana/api/dashboards/db", bytes.NewBufferString(`{"dashboard":{}}`))
	req.Header.Set("X-NB-ACCOUNT-ID", "11111111-1111-1111-1111-11111111111a")
	r.ServeHTTP(w, req)

	require.Len(t, rpc.payloads, 1)
	signed := requireV2(t, pub, rpc.payloads[0], signing.KindHTTP)
	require.Equal(t, "POST", gjson.GetBytes(signed, "method").String())
	require.Equal(t, gjson.GetBytes(rpc.payloads[0], "url").String(), gjson.GetBytes(signed, "url").String())
}
