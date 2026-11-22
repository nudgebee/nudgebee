package site24x7client

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeZoho mints tokens; fakeAPI answers Site24x7 calls. Both count requests.
type fakeServers struct {
	zoho, api  *httptest.Server
	mints      atomic.Int32
	apiCalls   atomic.Int32
	mintReply  func() (int, string)
	apiReply   func(r *http.Request) (int, string)
	lastSecret atomic.Value
}

func newFakes(t *testing.T) *fakeServers {
	t.Helper()
	f := &fakeServers{}
	f.mintReply = func() (int, string) {
		return 200, `{"access_token":"tok-` + time.Now().Format("150405.000000") + `","expires_in":3600,"token_type":"Bearer"}`
	}
	f.apiReply = func(*http.Request) (int, string) { return 200, `{"code":0,"message":"success","data":[]}` }
	f.zoho = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mints.Add(1)
		_ = r.ParseForm()
		f.lastSecret.Store(r.PostForm.Get("client_secret") + "|" + r.PostForm.Get("grant_type") + "|" + r.PostForm.Get("scope"))
		code, body := f.mintReply()
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body))
	}))
	f.api = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.apiCalls.Add(1)
		code, body := f.apiReply(r)
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body))
	}))
	orig := dataCenters["us"]
	dataCenters["us"] = DataCenter{API: f.api.URL + "/api", Accounts: f.zoho.URL}
	t.Cleanup(func() { dataCenters["us"] = orig; f.zoho.Close(); f.api.Close() })
	return f
}

type memStore struct {
	mu   sync.Mutex
	m    map[string][]byte
	down bool
}

func (s *memStore) Get(k string) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.down {
		return nil, false
	}
	v, ok := s.m[k]
	return v, ok
}
func (s *memStore) Set(k string, v []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.down {
		s.m[k] = v
	}
}
func (s *memStore) Delete(k string) { s.mu.Lock(); delete(s.m, k); s.mu.Unlock() }

// fakeLocker grants the lock unless refuse says otherwise.
type fakeLocker struct {
	refuseTry, refuseWait bool
	calls                 atomic.Int32
}

func (l *fakeLocker) Lock(_ context.Context, _ string, wait time.Duration) (func(), bool, error) {
	l.calls.Add(1)
	if (wait == 0 && l.refuseTry) || (wait > 0 && l.refuseWait) {
		return nil, false, nil
	}
	return func() {}, true, nil
}

var testCfg = Config{IntegrationID: "int-1", DataCenter: "us", ClientID: "1000.ABC", ClientSecret: "s3cret"}

func newTestClient(t *testing.T, f *fakeServers, store SharedStore, locker Locker) (*Client, *Tokens) {
	t.Helper()
	tokens := NewTokens(http.DefaultClient, store, locker)
	c, err := NewWith(testCfg, http.DefaultClient, tokens)
	require.NoError(t, err)
	return c, tokens
}

func TestDataCenters_EveryRegionHasFixedHosts(t *testing.T) {
	require.Len(t, DataCenterCodes(), 10)
	for _, code := range DataCenterCodes() {
		dc, ok := DataCenterFor(code)
		require.True(t, ok)
		assert.True(t, strings.HasPrefix(dc.API, "https://") && strings.HasSuffix(dc.API, "/api"), code)
		assert.True(t, strings.HasPrefix(dc.Accounts, "https://accounts.zoho"), code)
	}
	ca, _ := DataCenterFor("ca")
	assert.Equal(t, "https://accounts.zohocloud.ca", ca.Accounts)
	jp, _ := DataCenterFor("jp")
	assert.Equal(t, "https://app.site24x7.jp/api", jp.API)
}

func TestTokens_MintsWithClientCredentialsInTheBody(t *testing.T) {
	f := newFakes(t)
	c, _ := newTestClient(t, f, &memStore{m: map[string][]byte{}}, &fakeLocker{})
	_, err := c.ListMonitors(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "s3cret|client_credentials|"+Scopes, f.lastSecret.Load())
}

func TestTokens_OneMintForConcurrentCallersThenReuse(t *testing.T) {
	f := newFakes(t)
	c, _ := newTestClient(t, f, &memStore{m: map[string][]byte{}}, &fakeLocker{})
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); _, _ = c.ListMonitors(context.Background()) }()
	}
	wg.Wait()
	_, _ = c.ListMonitors(context.Background())
	assert.Equal(t, int32(1), f.mints.Load())
}

func TestTokens_SecondPodReusesTheSharedToken(t *testing.T) {
	f := newFakes(t)
	store := &memStore{m: map[string][]byte{}}
	podA, _ := newTestClient(t, f, store, &fakeLocker{})
	podB, _ := newTestClient(t, f, store, &fakeLocker{})
	_, _ = podA.ListMonitors(context.Background())
	_, _ = podB.ListMonitors(context.Background())
	assert.Equal(t, int32(1), f.mints.Load())
}

func TestTokens_ExpiredSharedValueIsIgnoredEvenIfTheCacheReturnsIt(t *testing.T) {
	f := newFakes(t)
	store := &memStore{m: map[string][]byte{}}
	stale, _ := json.Marshal(tokenValue{Token: "old", ExpiresAt: time.Now().Add(2 * time.Minute)})
	store.Set(testCfg.tokenKey(), stale) // within refreshBefore: not usable
	c, _ := newTestClient(t, f, store, &fakeLocker{})
	_, err := c.ListMonitors(context.Background())
	require.NoError(t, err)
	assert.Equal(t, int32(1), f.mints.Load())
}

func TestTokens_RedisDownStillWorksWithOneMintPerPod(t *testing.T) {
	f := newFakes(t)
	c, _ := newTestClient(t, f, &memStore{m: map[string][]byte{}, down: true}, &fakeLocker{})
	for i := 0; i < 3; i++ {
		_, err := c.ListMonitors(context.Background())
		require.NoError(t, err)
	}
	assert.Equal(t, int32(1), f.mints.Load(), "the per-pod copy serves later calls")
}

func TestTokens_WaitsForAnotherPodsMint(t *testing.T) {
	f := newFakes(t)
	store := &memStore{m: map[string][]byte{}}
	locker := &fakeLocker{refuseTry: true}
	c, _ := newTestClient(t, f, store, locker)
	go func() {
		time.Sleep(300 * time.Millisecond)
		v, _ := json.Marshal(tokenValue{Token: "from-other-pod", ExpiresAt: time.Now().Add(time.Hour)})
		store.Set(testCfg.tokenKey(), v)
	}()
	_, err := c.ListMonitors(context.Background())
	require.NoError(t, err)
	assert.Equal(t, int32(0), f.mints.Load(), "the token another pod minted is used")
}

func TestTokens_BusyWhenTheLockStaysTaken(t *testing.T) {
	if testing.Short() {
		t.Skip("waits the full poll window")
	}
	f := newFakes(t)
	c, _ := newTestClient(t, f, &memStore{m: map[string][]byte{}}, &fakeLocker{refuseTry: true, refuseWait: true})
	_, err := c.ListMonitors(context.Background())
	assert.True(t, errors.Is(err, ErrBusy), "%v", err)
	assert.Equal(t, int32(0), f.mints.Load())
}

func TestTokens_RefusedClientIsHeldNotRetried(t *testing.T) {
	f := newFakes(t)
	f.mintReply = func() (int, string) { return 200, `{"error":"invalid_client"}` }
	c, _ := newTestClient(t, f, &memStore{m: map[string][]byte{}}, &fakeLocker{})
	_, err := c.ListMonitors(context.Background())
	require.True(t, errors.Is(err, ErrCredentials))
	assert.Contains(t, err.Error(), "client ID and secret")
	_, err = c.ListMonitors(context.Background())
	require.True(t, errors.Is(err, ErrCredentials))
	assert.Contains(t, err.Error(), "not retried until")
	assert.Equal(t, int32(1), f.mints.Load())
}

func TestTokens_TooManyTokensIsQuotaAndHeldBriefly(t *testing.T) {
	f := newFakes(t)
	f.mintReply = func() (int, string) {
		return 400, `{"error":"You have made too many requests continuously. Please try again after some time."}`
	}
	c, _ := newTestClient(t, f, &memStore{m: map[string][]byte{}}, &fakeLocker{})
	_, err := c.ListMonitors(context.Background())
	assert.True(t, errors.Is(err, ErrQuota), "%v", err)
	_, err = c.ListMonitors(context.Background())
	assert.True(t, errors.Is(err, ErrQuota), "%v", err)
	assert.Contains(t, err.Error(), "not retried until")
	assert.Equal(t, int32(1), f.mints.Load(), "no caller keeps minting into the cap")
}

func TestNumber_MissedPollsAreNotSamples(t *testing.T) {
	for _, raw := range []string{`""`, `null`, `"NaN"`, `"Inf"`, `"-Inf"`, `"abc"`, ``} {
		_, ok := number(json.RawMessage(raw))
		assert.False(t, ok, raw)
	}
	for raw, want := range map[string]float64{`12.5`: 12.5, `"13.4"`: 13.4, `0`: 0} {
		v, ok := number(json.RawMessage(raw))
		assert.True(t, ok, raw)
		assert.Equal(t, want, v, raw)
	}
}

func TestClean_OneSafeLine(t *testing.T) {
	assert.Equal(t, "a b [2J c", Clean("a\nb\x1b[2J c", 50), "the escape character is gone; printable text stays")
	assert.Equal(t, "ééé…", Clean("éééé", 3), "cut on a rune boundary")
}

func TestClient_401DropsTheTokenAndRetriesOnce(t *testing.T) {
	f := newFakes(t)
	var n atomic.Int32
	f.apiReply = func(*http.Request) (int, string) {
		if n.Add(1) == 1 {
			return 401, `{"error_code":1001,"message":"Unauthorized"}`
		}
		return 200, `{"code":0,"data":[{},{}]}`
	}
	c, _ := newTestClient(t, f, &memStore{m: map[string][]byte{}}, &fakeLocker{})
	got, err := c.ListMonitors(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 2, got)
	assert.Equal(t, int32(2), f.mints.Load())
	assert.Equal(t, int32(2), f.apiCalls.Load())
}

func TestClient_ErrorKinds(t *testing.T) {
	cases := []struct {
		status int
		body   string
		kind   error
	}{
		{403, `{"error_code":1003,"message":"Access denied"}`, ErrNotReadable},
		{404, `{"error_code":1004,"message":"Monitor not found"}`, ErrNotReadable},
		{429, `{"message":"rate limited"}`, ErrQuota},
		{503, `<html><body>Service Unavailable</body></html>`, ErrUnreachable},
		{400, `{"error_code":1000,"message":"Invalid data provided for the resource"}`, ErrNotReadable},
	}
	for _, tc := range cases {
		f := newFakes(t)
		f.apiReply = func(*http.Request) (int, string) { return tc.status, tc.body }
		c, _ := newTestClient(t, f, &memStore{m: map[string][]byte{}}, &fakeLocker{})
		_, err := c.ListMonitors(context.Background())
		assert.True(t, errors.Is(err, tc.kind), "HTTP %d: %v", tc.status, err)
		assert.NotContains(t, err.Error(), "<html", "an HTML page is never echoed")
	}
}

func TestClient_UnreachableAccountsHost(t *testing.T) {
	f := newFakes(t)
	f.zoho.Close()
	c, _ := newTestClient(t, f, &memStore{m: map[string][]byte{}}, &fakeLocker{})
	_, err := c.ListMonitors(context.Background())
	assert.True(t, errors.Is(err, ErrUnreachable), "%v", err)
}

func TestPerformance_ParsesTheOverallCharts(t *testing.T) {
	f := newFakes(t)
	body, err := os.ReadFile("testdata/performance_raw.json")
	require.NoError(t, err)
	var gotQuery string
	f.apiReply = func(r *http.Request) (int, string) { gotQuery = r.URL.RawQuery; return 200, string(body) }
	c, _ := newTestClient(t, f, &memStore{m: map[string][]byte{}}, &fakeLocker{})
	start := time.Date(2026, 11, 17, 13, 0, 0, 0, time.UTC)
	series, err := c.Performance(context.Background(), "91234000000007007", start, start.Add(30*time.Minute))
	require.NoError(t, err)
	assert.Contains(t, gotQuery, "period=50")
	assert.Contains(t, gotQuery, "unit_of_time=1")
	assert.Contains(t, gotQuery, "start_date=2026-11-17T13%3A00%3A00%2B0000")

	require.Len(t, series, 3)
	assert.Equal(t, []string{"OverallCPUChart", "OverallMemoryChart", "OverallDiskUtilization"},
		[]string{series[0].Chart, series[1].Chart, series[2].Chart})
	for _, s := range series {
		assert.Equal(t, "%", s.Unit)
		for i := 1; i < len(s.Points); i++ {
			assert.True(t, s.Points[i-1].At.Before(s.Points[i].At), "%s ascending", s.Chart)
		}
	}
	// Disk: the used column (2), not the free one (1). At 18:59:51 IST the row was [86.41, 13.59].
	disk := series[2]
	last := disk.Points[len(disk.Points)-1]
	assert.Equal(t, time.Date(2026, 11, 17, 13, 29, 51, 0, time.UTC), last.At)
	assert.InDelta(t, 13.59, last.Value, 0.001)
}

func TestAlarms_ParseNewestFirstWithKinds(t *testing.T) {
	f := newFakes(t)
	body, err := os.ReadFile("testdata/alarms.json")
	require.NoError(t, err)
	var gotPath, gotQuery string
	f.apiReply = func(r *http.Request) (int, string) {
		gotPath, gotQuery = r.URL.Path, r.URL.RawQuery
		return 200, string(body)
	}
	c, _ := newTestClient(t, f, &memStore{m: map[string][]byte{}}, &fakeLocker{})
	alarms, err := c.Alarms(context.Background(), "91234000000007007")
	require.NoError(t, err)
	assert.Equal(t, "/api/reports/alarm/91234000000007007", gotPath)
	assert.Equal(t, "period=1", gotQuery)
	require.Len(t, alarms, 41)
	for i := 1; i < len(alarms); i++ {
		assert.False(t, alarms[i].Start.After(alarms[i-1].Start))
	}
	kinds := map[string]bool{}
	for _, a := range alarms {
		kinds[a.Kind] = true
	}
	assert.Equal(t, map[string]bool{"down": true, "trouble": true, "suspended": true}, kinds)
}
