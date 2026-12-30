package sl1client

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Shapes below are from an SL1 12.3.14 trial: device 1294 (a Linux host).
const indexFixture = `[
 {"appname":"Linux: CPU Performance","presentations":[
   {"presname":"CPU Overall Usage %","data_found":"1","collection_enabled":"1",
    "data":{"URI":"/api/device/1294/performance_data/2313/data?duration=24h"}},
   {"presname":"Processes","data_found":"0","collection_enabled":"1",
    "data":{"URI":"/api/device/1294/performance_data/2314/data?duration=24h"}}]},
 {"appname":"Elsewhere","presentations":[
   {"presname":"Steered","data_found":"1","collection_enabled":"1",
    "data":{"URI":"https://evil.example/api/device/1294/performance_data/1/data"}},
   {"presname":"Other device","data_found":"1","collection_enabled":"1",
    "data":{"URI":"/api/device/9999/performance_data/7/data"}}]}
]`

const dataFixture = `{"data":{"0":{"1793641264":"50.27","1793641564":"48.1","1793641864":"n/a","1793642164":"NaN","1793642464":"Inf"},"1":{}}}`

func serve(t *testing.T, check func(r *http.Request)) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if check != nil {
			check(r)
		}
		switch {
		case r.URL.Path == "/api/device":
			_, _ = w.Write([]byte(`{"x":1}`))
		case r.URL.Path == "/api/device/1294/performance_data":
			_, _ = w.Write([]byte(indexFixture))
		case strings.HasPrefix(r.URL.Path, "/api/device/1294/performance_data/2313/data"):
			_, _ = w.Write([]byte(dataFixture))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestProbe_BasicAndBearer(t *testing.T) {
	var got string
	srv := serve(t, func(r *http.Request) { got = r.Header.Get("Authorization") })

	require.NoError(t, Config{Key: "a", BaseURL: srv.URL, AuthType: AuthBasic, Username: "u", Password: "p"}.Probe(context.Background()))
	assert.Equal(t, "Basic dTpw", got)

	require.NoError(t, Config{Key: "a", BaseURL: srv.URL, AuthType: AuthAPIKey, APIKey: "k1"}.Probe(context.Background()))
	assert.Equal(t, "Bearer k1", got)
}

func TestProbe_ReadableFailures(t *testing.T) {
	for status, want := range map[int]string{401: "rejected the credentials", 403: "read access", 404: "base URL"} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(status) }))
		err := Config{Key: "b", BaseURL: srv.URL}.Probe(context.Background())
		srv.Close()
		require.Error(t, err)
		var httpErr *HTTPError
		require.True(t, errors.As(err, &httpErr))
		assert.Equal(t, status, httpErr.Status)
		assert.Contains(t, err.Error(), want)
	}
}

func TestPerformanceIndex_KeepsOnlyThisDevicesOwnPaths(t *testing.T) {
	srv := serve(t, nil)
	idx, err := Config{Key: "c", BaseURL: srv.URL}.PerformanceIndex(context.Background(), "1294")
	require.NoError(t, err)
	require.Len(t, idx, 2, "a foreign host or another device's path is dropped")
	assert.Equal(t, Presentation{App: "Linux: CPU Performance", Name: "CPU Overall Usage %", ID: "2313", DataFound: true, CollectionEnabled: true}, idx[0])
	assert.False(t, idx[1].DataFound)

	_, err = Config{Key: "c", BaseURL: srv.URL}.PerformanceIndex(context.Background(), "../etc")
	assert.Error(t, err)
}

func TestPresentationData_ParsesStringsAndSkipsNonNumbers(t *testing.T) {
	var q string
	srv := serve(t, func(r *http.Request) { q = r.URL.RawQuery })
	begin := time.Unix(1793640000, 0)
	s, err := Config{Key: "d", BaseURL: srv.URL}.PresentationData(context.Background(), "1294", "2313", begin, begin.Add(time.Hour))
	require.NoError(t, err)
	assert.Contains(t, q, "beginstamp=1793640000")
	assert.Contains(t, q, "endstamp=1793643600")
	require.Len(t, s, 1, "an index with no numeric sample is dropped; NaN and Inf are not samples")
	assert.Equal(t, map[int64]float64{1793641264: 50.27, 1793641564: 48.1}, s["0"])
}

func TestForagerMode_UsesTransportAndRefusesDirect(t *testing.T) {
	_, err := Config{Key: "e", BaseURL: "https://sl1.internal", ViaForager: true}.PerformanceIndex(context.Background(), "1294")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "refusing to dial")

	var path, auth string
	cfg := Config{Key: "e", AuthType: AuthAPIKey, APIKey: "k", ViaForager: true,
		ProxyTransport: func(_ context.Context, method, relPath string, header http.Header, _ []byte) (int, http.Header, []byte, error) {
			path, auth = relPath, header.Get("Authorization")
			return 200, nil, []byte(indexFixture), nil
		}}
	_, err = cfg.PerformanceIndex(context.Background(), "1294")
	require.NoError(t, err)
	assert.Equal(t, "/api/device/1294/performance_data?hide_filterinfo=1&limit=200", path)
	assert.Equal(t, "Bearer k", auth, "the forager forwards the per-request credential")
}

func TestConcurrencyCapPerIntegration(t *testing.T) {
	release := make(chan struct{})
	inFlight, peak := 0, 0
	mu := make(chan struct{}, 1)
	cfg := Config{Key: "cap", ViaForager: true,
		ProxyTransport: func(context.Context, string, string, http.Header, []byte) (int, http.Header, []byte, error) {
			mu <- struct{}{}
			inFlight++
			if inFlight > peak {
				peak = inFlight
			}
			<-mu
			<-release
			mu <- struct{}{}
			inFlight--
			<-mu
			return 200, nil, []byte(`{}`), nil
		}}
	done := make(chan struct{})
	for i := 0; i < MaxConcurrentPerIntegration+3; i++ {
		go func() { _ = cfg.Probe(context.Background()); done <- struct{}{} }()
	}
	time.Sleep(100 * time.Millisecond)
	close(release)
	for i := 0; i < MaxConcurrentPerIntegration+3; i++ {
		<-done
	}
	assert.Equal(t, MaxConcurrentPerIntegration, peak)
}

func TestParseBaseURL(t *testing.T) {
	for _, ok := range []string{"https://sl1.example.com", "http://10.0.0.5:8080/"} {
		_, err := ParseBaseURL(ok)
		assert.NoError(t, err, ok)
	}
	for _, bad := range []string{"", "sl1.example.com", "ftp://x", "https://x/?a=1", "https://admin:secret@sl1.example.com"} {
		_, err := ParseBaseURL(bad)
		assert.Error(t, err, bad)
	}
}

func TestFailureTextNeverEchoesTheBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("internal-secret-token=abc123"))
	}))
	defer srv.Close()
	err := Config{Key: "f", BaseURL: srv.URL}.Probe(context.Background())
	require.Error(t, err)
	assert.Equal(t, "SL1 returned HTTP 500", err.Error())
	assert.NotContains(t, err.Error(), "secret")
}

// A body that cannot be read on a failed status still reports the status, so a
// 401 keeps its credential advice.
func TestBodyReadFailureKeepsTheStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "100")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte("short"))
	}))
	defer srv.Close()
	err := Config{Key: "g", BaseURL: srv.URL}.Probe(context.Background())
	require.Error(t, err)
	var httpErr *HTTPError
	require.True(t, errors.As(err, &httpErr))
	assert.Equal(t, http.StatusUnauthorized, httpErr.Status)
	assert.Contains(t, err.Error(), "rejected the credentials")
	assert.Contains(t, err.Error(), "reading response")
}

func failWith(t *testing.T, status int, header map[string]string) (*httptest.Server, *int) {
	t.Helper()
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		for k, v := range header {
			w.Header().Set(k, v)
		}
		w.WriteHeader(status)
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

// Each auth method gets advice for what actually went wrong with it. Statuses and
// headers are the ones an SL1 12.3.14 returned.
func TestFailureAdvicePerAuthMethod(t *testing.T) {
	for _, tc := range []struct {
		name, auth string
		status     int
		header     map[string]string
		want       string
	}{
		{"basic 401", AuthBasic, 401, map[string]string{"X-EM7-Status-Code": "NO_AUTH"}, "Check the user and password"},
		{"basic 401 names SAML", AuthBasic, 401, nil, "SAML"},
		{"api key 401", AuthAPIKey, 401, nil, "not its Key ID"},
		{"api key 401 names expiry", AuthAPIKey, 401, nil, "expires"},
		{"locked user", AuthBasic, 403, map[string]string{"X-EM7-Status-Code": "LOCKED"}, "locked this user"},
		{"plain 403", AuthBasic, 403, nil, "read access"},
		{"api key on an SL1 without API keys", AuthAPIKey, 500, map[string]string{"X-EM7-Status-Code": "INT_ERROR"}, "12.5.20"},
	} {
		srv, _ := failWith(t, tc.status, tc.header)
		err := Config{Key: tc.name, BaseURL: srv.URL, AuthType: tc.auth, Username: "u", Password: tc.name, APIKey: "k"}.Probe(context.Background())
		require.Error(t, err, tc.name)
		assert.Contains(t, err.Error(), tc.want, tc.name)
	}

	srv, _ := failWith(t, 500, nil)
	err := Config{Key: "basic500", BaseURL: srv.URL, AuthType: AuthBasic, Username: "u", Password: "p"}.Probe(context.Background())
	assert.Equal(t, "SL1 returned HTTP 500", err.Error(), "a 500 on basic auth says nothing about API keys")
}

func holdClock(t *testing.T) *time.Time {
	t.Helper()
	now := time.Unix(1_800_000_000, 0)
	orig := rejectedNow
	rejectedNow = func() time.Time { return now }
	t.Cleanup(func() { rejectedNow = orig })
	return &now
}

// A refused user and password is not resent for rejectedHold, so the
// provider-status run (every account, every 10 minutes) cannot lock the SL1 user.
func TestRejectedBasicCredentialsAreHeld(t *testing.T) {
	now := holdClock(t)
	srv, hits := failWith(t, 401, nil)
	bad := Config{Key: "h", BaseURL: srv.URL, AuthType: AuthBasic, Username: "u", Password: "wrong"}

	require.Error(t, bad.Probe(context.Background()))
	for i := 0; i < 5; i++ {
		err := bad.Probe(context.Background())
		var httpErr *HTTPError
		require.True(t, errors.As(err, &httpErr))
		assert.Equal(t, http.StatusUnauthorized, httpErr.Status)
		assert.Contains(t, err.Error(), "Not retried until Jan 15, 2027 08:10:00 UTC,")
	}
	assert.Equal(t, 1, *hits, "one failed login per hold, however many callers")

	changed := bad
	changed.Password = "fixed"
	require.Error(t, changed.Probe(context.Background()))
	assert.Equal(t, 2, *hits, "changed credentials are tried at once")

	*now = now.Add(rejectedHold)
	require.Error(t, bad.Probe(context.Background()))
	assert.Equal(t, 3, *hits, "the hold ends")
}

// SL1 does not lock API keys, and an expired one is fixed only by saving a new key.
func TestRejectedAPIKeysAreNotHeld(t *testing.T) {
	holdClock(t)
	srv, hits := failWith(t, 401, nil)
	cfg := Config{Key: "k", BaseURL: srv.URL, AuthType: AuthAPIKey, APIKey: "eyJ.x.y"}
	for i := 0; i < 3; i++ {
		require.Error(t, cfg.Probe(context.Background()))
	}
	assert.Equal(t, 3, *hits)
}
