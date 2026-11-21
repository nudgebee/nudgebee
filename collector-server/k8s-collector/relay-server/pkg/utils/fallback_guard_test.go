package utils

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"nudgebee/relay-server/pkg/safehttp"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The agent HTTP fallback calls a URL the agent reports about itself, so it
// must refuse internal addresses at dial time (#43927).

func useFallbackAllowed(t *testing.T, cidrs ...string) {
	t.Helper()
	nets, err := safehttp.ParseCIDRs(cidrs)
	require.NoError(t, err)
	ConfigureFallbackClient(nets)
	t.Cleanup(func() { ConfigureFallbackClient(nil) })
}

// fallbackGet returns the response status code, or the error from the client.
func fallbackGet(t *testing.T, rawURL string) (int, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	require.NoError(t, err)
	resp, err := fallbackClient.Do(req)
	if err != nil {
		return 0, err
	}
	_ = resp.Body.Close()
	return resp.StatusCode, nil
}

func countingServer(t *testing.T, network, addr string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	ln, err := net.Listen(network, addr)
	if err != nil {
		t.Skipf("cannot listen on %s %s: %v", network, addr, err)
	}
	var hits atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte(`{"data":{"secret":"internal"}}`))
	}))
	_ = srv.Listener.Close()
	srv.Listener = ln
	srv.Start()
	t.Cleanup(srv.Close)
	return srv, &hits
}

func TestFallbackClient_BlocksInternalAddresses(t *testing.T) {
	cases := map[string]string{
		"private IPv4":      "http://10.0.0.1:8080/",
		"cloud metadata":    "http://169.254.169.254/latest/meta-data/",
		"CGNAT":             "http://100.64.0.1/",
		"IPv4 loopback":     "http://127.0.0.1:1/",
		"IPv6 loopback":     "http://[::1]:1/",
		"IPv6 unique local": "http://[fd00::1]/",
		"NAT64 metadata":    "http://[64:ff9b::a9fe:a9fe]/",
	}
	for name, u := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := fallbackGet(t, u)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "blocked dial to restricted IP")
		})
	}
}

func TestFallbackClient_BlocksHostnameResolvingToPrivateIP(t *testing.T) {
	srv, hits := countingServer(t, "tcp4", "127.0.0.1:0")
	_, port, _ := net.SplitHostPort(srv.Listener.Addr().String())

	_, err := fallbackGet(t, "http://localhost:"+port+"/")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "blocked dial to restricted IP")
	assert.Zero(t, hits.Load())
}

func TestFallbackClient_DoesNotFollowRedirects(t *testing.T) {
	// The internal target is on IPv6 loopback, which is not allowed; the
	// redirector is on an allowed address. A followed redirect would hit it.
	target, targetHits := countingServer(t, "tcp6", "[::1]:0")
	useFallbackAllowed(t, "127.0.0.1/32")

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/latest/meta-data/", http.StatusFound)
	}))
	t.Cleanup(redirector.Close)

	status, err := fallbackGet(t, redirector.URL+"/api/trigger/action")
	require.NoError(t, err)
	assert.Equal(t, http.StatusFound, status)
	assert.Zero(t, targetHits.Load())
}

func TestFallbackClient_AllowedCIDRReachable(t *testing.T) {
	srv, hits := countingServer(t, "tcp4", "127.0.0.1:0")
	useFallbackAllowed(t, "127.0.0.1/32")

	status, err := fallbackGet(t, srv.URL+"/")
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, int32(1), hits.Load())

	// Allowing one network does not open the others.
	_, err = fallbackGet(t, "http://169.254.169.254/")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "blocked dial to restricted IP")
}

func TestFallbackClient_PublicAddressPassesGuard(t *testing.T) {
	// 1.1.1.1:9 is public; the dial may time out or be refused offline, but
	// it must not be stopped by the guard.
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://1.1.1.1:9/", nil)
	require.NoError(t, err)
	resp, err := fallbackClient.Do(req)
	if resp != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		assert.NotContains(t, err.Error(), "blocked dial")
	}
}

func TestFallbackPost_InternalAgentURLNotReturned(t *testing.T) {
	gin.SetMode(gin.TestMode)
	srv, hits := countingServer(t, "tcp4", "127.0.0.1:0")

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	FallbackPost(c, *slog.Default(), srv.URL, map[string]string{"action_name": "x"})

	assert.Equal(t, http.StatusBadGateway, rec.Code)
	assert.False(t, strings.Contains(rec.Body.String(), "internal"))
	assert.Zero(t, hits.Load())
}

func TestParseCIDRs(t *testing.T) {
	nets, err := safehttp.ParseCIDRs(strings.Split(" 10.1.0.0/16, ,fd00::/8, 10.0.0.5, fd00::5", ","))
	require.NoError(t, err)
	require.Len(t, nets, 4)
	assert.Equal(t, "10.0.0.5/32", nets[2].String())
	assert.Equal(t, "fd00::5/128", nets[3].String())

	for _, bad := range []string{"not-an-ip", "10.0.0.0/33"} {
		_, err = safehttp.ParseCIDRs([]string{bad})
		assert.Error(t, err, bad)
	}
}
