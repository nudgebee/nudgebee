package clients

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestZendutyRetryWait(t *testing.T) {
	// Exponential backoff when header is empty or invalid
	assert.Equal(t, 1*time.Second, zendutyRetryWait("", 0))
	assert.Equal(t, 2*time.Second, zendutyRetryWait("", 1))
	assert.Equal(t, 4*time.Second, zendutyRetryWait("", 2))
	assert.Equal(t, 8*time.Second, zendutyRetryWait("invalid", 3))
	assert.Equal(t, 1*time.Second, zendutyRetryWait("-5", 0))

	// Honor valid Retry-After header
	assert.Equal(t, 5*time.Second, zendutyRetryWait("5", 0))
	assert.Equal(t, 10*time.Second, zendutyRetryWait(" 10 ", 1))

	// Cap at zendutyMaxRetryWait (30s)
	assert.Equal(t, zendutyMaxRetryWait, zendutyRetryWait("120", 0))
	assert.Equal(t, zendutyMaxRetryWait, zendutyRetryWait("", 10))
}

func TestZenDutyClient_DoRequest_Retry429Success(t *testing.T) {
	var attempts int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		att := atomic.AddInt32(&attempts, 1)
		if att < 3 {
			w.Header().Set("Retry-After", "0") // 0 will fall back to exponential backoff or 0s
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"detail":"Rate limit exceeded"}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"success":true}`))
	}))
	defer server.Close()

	client := &ZenDutyClient{
		apiKey:     "test-key",
		baseURL:    server.URL,
		httpClient: server.Client(),
	}

	body, err := client.doRequest(context.Background(), http.MethodGet, "/test", nil)
	require.NoError(t, err)
	assert.JSONEq(t, `{"success":true}`, string(body))
	assert.Equal(t, int32(3), atomic.LoadInt32(&attempts))
}

func TestZenDutyClient_DoRequest_Retry429Exhausted(t *testing.T) {
	var attempts int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&attempts, 1)
		w.Header().Set("Retry-After", "0")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"detail":"Rate limit exceeded"}`))
	}))
	defer server.Close()

	client := &ZenDutyClient{
		apiKey:     "test-key",
		baseURL:    server.URL,
		httpClient: server.Client(),
	}

	_, err := client.doRequest(context.Background(), http.MethodGet, "/test", nil)
	require.Error(t, err)

	statusErr, ok := err.(ZenDutyStatusError)
	require.True(t, ok)
	assert.Equal(t, http.StatusTooManyRequests, statusErr.StatusCode)
	// Initial attempt + 3 retries = 4 attempts
	assert.Equal(t, int32(zendutyMaxRetries+1), atomic.LoadInt32(&attempts))
}

func TestZenDutyClient_DoRequest_ContextCanceled(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "10")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"detail":"Rate limit exceeded"}`))
	}))
	defer server.Close()

	client := &ZenDutyClient{
		apiKey:     "test-key",
		baseURL:    server.URL,
		httpClient: server.Client(),
	}

	ctx, cancel := context.WithCancel(context.Background())
	// Cancel quickly
	time.AfterFunc(50*time.Millisecond, cancel)

	_, err := client.doRequest(ctx, http.MethodGet, "/test", nil)
	require.Error(t, err)
	assert.Equal(t, context.Canceled, err)
}
