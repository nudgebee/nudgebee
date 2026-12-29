package observability

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nudgebee/services/integrations/site24x7client"
	"nudgebee/services/security"
)

// fakeS247API serves monitors, statuses and a 1-minute series, and counts calls.
type fakeS247API struct {
	mu         sync.Mutex
	monitors   []site24x7client.Monitor
	statuses   []site24x7client.ServerStatus
	seriesErr  error
	gate       chan struct{} // when set, AttributeSeries waits for it
	empty      bool
	calls      atomic.Int32
	spans      [][2]time.Time
	statusHits atomic.Int32

	logTypes    []site24x7client.LogType
	logRows     map[string][]site24x7client.LogRow // by log type display name
	zone        string
	searchErr   error
	searches    []fakeSearch
	logTypeHits atomic.Int32
}

func (f *fakeS247API) Monitors(context.Context) ([]site24x7client.Monitor, error) {
	f.calls.Add(1)
	return f.monitors, nil
}

func (f *fakeS247API) ServerStatuses(context.Context) ([]site24x7client.ServerStatus, error) {
	f.calls.Add(1)
	f.statusHits.Add(1)
	return f.statuses, nil
}

func (f *fakeS247API) AttributeSeries(ctx context.Context, _ string, _ site24x7client.Attribute, start, end time.Time, _ int) ([]site24x7client.Point, error) {
	f.calls.Add(1)
	if f.gate != nil {
		select {
		case <-f.gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	f.mu.Lock()
	f.spans = append(f.spans, [2]time.Time{start, end})
	f.mu.Unlock()
	if f.seriesErr != nil {
		return nil, f.seriesErr
	}
	if f.empty {
		return nil, nil
	}
	var out []site24x7client.Point
	for t := start; t.Before(end); t = t.Add(time.Minute) {
		out = append(out, site24x7client.Point{At: t.Add(11 * time.Second), Value: float64(t.Minute())})
	}
	return out, nil
}

func (f *fakeS247API) LogTypes(context.Context) ([]site24x7client.LogType, error) {
	f.calls.Add(1)
	f.logTypeHits.Add(1)
	return f.logTypes, nil
}

// SearchLogs answers from f.logRows by the log type the query names, newest first
// unless asc, honouring the 1-based range; it records each query.
func (f *fakeS247API) SearchLogs(_ context.Context, q, start, end string, from, to int, asc bool) (site24x7client.LogSearch, error) {
	f.calls.Add(1)
	f.mu.Lock()
	f.searches = append(f.searches, fakeSearch{query: q, start: start, end: end, from: from, to: to, asc: asc})
	f.mu.Unlock()
	if f.searchErr != nil {
		return site24x7client.LogSearch{}, f.searchErr
	}
	lt := s247QueryLogType(q)
	rows := append([]site24x7client.LogRow(nil), f.logRows[lt]...)
	sort.Slice(rows, func(i, j int) bool {
		if asc {
			return rows[i].At.Before(rows[j].At)
		}
		return rows[i].At.After(rows[j].At)
	})
	total := int64(len(rows))
	if from-1 < len(rows) {
		rows = rows[from-1 : min(len(rows), to)]
	} else {
		rows = nil
	}
	return site24x7client.LogSearch{Rows: rows, Total: total, TimeZone: f.zone}, nil
}

type fakeSearch struct {
	query, start, end string
	from, to          int
	asc               bool
}

func (f *fakeS247API) searchLog() []fakeSearch {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeSearch(nil), f.searches...)
}

func (f *fakeS247API) seriesSpans() [][2]time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([][2]time.Time(nil), f.spans...)
}

// dropCache stores nothing, as a full or evicting cache.
type dropCache struct{}

func (dropCache) Get(string) ([]byte, bool) { return nil, false }
func (dropCache) Set(string, []byte)        {}

type s247MetricsHarness struct {
	now       time.Time
	api       *fakeS247API
	cfgErr    error
	inventory []vmInventoryEntry
}

var s247TestNow = time.Date(2026, 11, 22, 18, 7, 0, 0, time.UTC)

func useS247Metrics(t *testing.T) *s247MetricsHarness {
	t.Helper()
	h := &s247MetricsHarness{now: s247TestNow, api: &fakeS247API{
		monitors: []site24x7client.Monitor{
			{ID: "91234000000007007", Name: "web-portal-01", Type: "SERVER", Hostname: "web-portal-01", IP: "192.0.2.4", ServerType: "LINUX"},
			{ID: "91234000000013002", Name: "db-claims-01", Type: "SERVER", Hostname: "db-claims-01.corp.example", IP: "192.0.2.5", State: 5},
			{ID: "91234000000019003", Name: "customer-portal", Type: "URL"},
		},
	}}
	origCfg, origAPI, origCache, origHolds, origConfigs, origNow, origShared, origInv :=
		s247ConfigFor, s247NewAPI, s247Cache, s247Interactive, s247Configs, s247Now, s247Shared, s247Inventory
	s247ConfigFor = func(*security.RequestContext, string, string) (site24x7client.Config, error) {
		return site24x7client.Config{IntegrationID: "int-1", DataCenter: "in", ClientID: "1000.X", ClientSecret: "s"}, h.cfgErr
	}
	s247NewAPI = func(site24x7client.Config) (s247API, error) { return h.api, nil }
	s247Cache = &memS247Cache{m: map[string][]byte{}}
	s247Interactive = &s247Holds{until: map[string]time.Time{}}
	s247Configs = &s247ConfigCache{entries: map[string]s247ConfigEntry{}}
	s247Now = func() time.Time { return h.now }
	s247Shared = newS247Store(&memS247Cache{m: map[string][]byte{}})
	s247Inventory = func(*security.RequestContext, string) ([]vmInventoryEntry, error) { return h.inventory, nil }
	t.Cleanup(func() {
		s247ConfigFor, s247NewAPI, s247Cache, s247Interactive, s247Configs, s247Now, s247Shared, s247Inventory =
			origCfg, origAPI, origCache, origHolds, origConfigs, origNow, origShared, origInv
	})
	return h
}

func s247TestCtx() *security.RequestContext {
	return security.NewRequestContextForSuperAdmin(slog.Default(), nil, nil)
}

func s247TestSession(t *testing.T) *s247Session {
	t.Helper()
	s, err := openS247Session(s247TestCtx(), "acc-1")
	require.NoError(t, err)
	return s
}

var s247CPU, _ = site24x7client.AttributeFor("CPUUSEDPERCENT")

func TestS247Series_ColdDayIsOneCallThenOnlyTheTail(t *testing.T) {
	h := useS247Metrics(t)
	s := s247TestSession(t)
	ctx := context.Background()
	end := h.now
	start := end.Add(-23 * time.Hour)

	points, err := s.series(ctx, "91234000000007007", s247CPU, start, end, site24x7client.UnitRaw)
	require.NoError(t, err)
	require.Len(t, h.api.seriesSpans(), 1, "a cold 23-hour read widened to 24 hourly chunks is one call")
	span := h.api.seriesSpans()[0]
	assert.Equal(t, start.Truncate(time.Hour), span[0], "widened to the chunk boundary")
	assert.Equal(t, end.Truncate(time.Hour).Add(time.Hour), span[1])
	for _, p := range points {
		assert.False(t, p.At.Before(start) || p.At.After(end), "only the window is returned")
	}

	// Ten minutes later: the closed chunks are frozen, only the open tail is re-read.
	h.now = h.now.Add(10 * time.Minute)
	_, err = s.series(ctx, "91234000000007007", s247CPU, start.Add(10*time.Minute), h.now, site24x7client.UnitRaw)
	require.NoError(t, err)
	spans := h.api.seriesSpans()
	require.Len(t, spans, 2)
	// 17:00-18:00 was fetched at 18:07, before its end plus the 15-minute settle,
	// so it is read again with the open 18:00 chunk; everything older is frozen.
	assert.Equal(t, s247TestNow.Truncate(time.Hour).Add(-time.Hour), spans[1][0], "the refresh starts at the unsettled chunk")
	assert.Equal(t, 2*time.Hour, spans[1][1].Sub(spans[1][0]))

	// Within the open chunk's 2 minutes, nothing is fetched.
	h.now = h.now.Add(time.Minute)
	_, err = s.series(ctx, "91234000000007007", s247CPU, start.Add(10*time.Minute), h.now.Add(-time.Minute), site24x7client.UnitRaw)
	require.NoError(t, err)
	assert.Len(t, h.api.seriesSpans(), 2)
}

func TestS247Series_AWindowPastTheMeasuredSpanIsSplit(t *testing.T) {
	h := useS247Metrics(t)
	s := s247TestSession(t)
	_, err := s.series(context.Background(), "1", s247CPU, h.now.Add(-24*time.Hour), h.now, site24x7client.UnitRaw)
	require.NoError(t, err)
	spans := h.api.seriesSpans()
	require.Len(t, spans, 2, "25 widened hours is two calls of at most 24 h")
	assert.Equal(t, 24*time.Hour, spans[0][1].Sub(spans[0][0]))
	assert.Equal(t, spans[0][1], spans[1][0])
}

func TestS247ChunkTTL_FrozenOnlyAfterSettleAndWithPoints(t *testing.T) {
	chunk := time.Date(2026, 11, 22, 17, 0, 0, 0, time.UTC)
	assert.Equal(t, s247OpenTTL, s247ChunkTTL(chunk, site24x7client.UnitRaw, 60, chunk.Add(70*time.Minute)), "fetched 10 min after its end: not settled")
	assert.Equal(t, s247FrozenTTL, s247ChunkTTL(chunk, site24x7client.UnitRaw, 60, chunk.Add(75*time.Minute)))
	assert.Equal(t, s247OpenTTL, s247ChunkTTL(chunk, site24x7client.UnitRaw, 0, chunk.Add(48*time.Hour)), "an empty chunk is never frozen")
	day := time.Date(2026, 11, 21, 0, 0, 0, 0, time.UTC)
	assert.Equal(t, s247OpenTTL, s247ChunkTTL(day, site24x7client.UnitHourly, 24, day.Add(24*time.Hour+time.Hour)), "the last hourly bucket is still filling")
	assert.Equal(t, s247FrozenTTL, s247ChunkTTL(day, site24x7client.UnitHourly, 24, day.Add(24*time.Hour+75*time.Minute)))
}

func TestS247Series_EmptyAnswerIsReadAgainSoon(t *testing.T) {
	h := useS247Metrics(t)
	h.api.empty = true
	s := s247TestSession(t)
	start := h.now.Add(-48 * time.Hour).Truncate(time.Hour)
	_, err := s.series(context.Background(), "1", s247CPU, start, start.Add(time.Hour), site24x7client.UnitRaw)
	require.NoError(t, err)
	h.now = h.now.Add(3 * time.Minute)
	_, err = s.series(context.Background(), "1", s247CPU, start, start.Add(time.Hour), site24x7client.UnitRaw)
	require.NoError(t, err)
	assert.Len(t, h.api.seriesSpans(), 2, "a two-day-old empty hour is not frozen")
}

func TestS247Series_ConcurrentCallersShareOneCall(t *testing.T) {
	h := useS247Metrics(t)
	h.api.gate = make(chan struct{})
	s := s247TestSession(t)
	var wg sync.WaitGroup
	errs := make([]error, 3)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			// Different windows (a chart, Nubi, a card) over the same chunks.
			_, errs[i] = s.series(context.Background(), "1", s247CPU, h.now.Add(-time.Hour-time.Duration(i)*time.Minute), h.now.Add(-time.Duration(i)*time.Minute), site24x7client.UnitRaw)
		}(i)
	}
	time.Sleep(50 * time.Millisecond)
	close(h.api.gate)
	wg.Wait()
	for _, err := range errs {
		require.NoError(t, err)
	}
	assert.Len(t, h.api.seriesSpans(), 1, "waiters re-check the cache instead of each fetching")
}

func TestS247Series_ACallerLeavingDoesNotCancelTheFetch(t *testing.T) {
	h := useS247Metrics(t)
	h.api.gate = make(chan struct{})
	s := s247TestSession(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := s.series(ctx, "1", s247CPU, h.now.Add(-time.Hour), h.now, site24x7client.UnitRaw)
		done <- err
	}()
	time.Sleep(20 * time.Millisecond)
	cancel()
	require.Error(t, <-done)
	close(h.api.gate)
	// The detached fetch finished and stored the chunks for the next caller.
	require.Eventually(t, func() bool {
		pts, err := s.series(context.Background(), "1", s247CPU, h.now.Add(-time.Hour), h.now, site24x7client.UnitRaw)
		return err == nil && len(pts) > 0
	}, time.Second, 10*time.Millisecond)
	assert.Len(t, h.api.seriesSpans(), 1)
}

func TestS247Series_AnswersEvenWhenTheCacheKeepsNothing(t *testing.T) {
	h := useS247Metrics(t)
	s247Cache = dropCache{}
	s := s247TestSession(t)
	pts, err := s.series(context.Background(), "1", s247CPU, h.now.Add(-time.Hour), h.now, site24x7client.UnitRaw)
	require.NoError(t, err)
	assert.NotEmpty(t, pts)
}

func TestS247Breakers_InteractiveReadsNeverPauseCards(t *testing.T) {
	h := useS247Metrics(t)
	ctx := context.Background()

	// A quota refusal on an interactive read holds interactive reads only.
	h.api.seriesErr = fmt.Errorf("limit: %w", site24x7client.ErrQuota)
	s := s247TestSession(t)
	_, err := s.series(ctx, "1", s247CPU, h.now.Add(-time.Hour), h.now, site24x7client.UnitRaw)
	require.Error(t, err)
	assert.False(t, s247Shared.open("int-1"), "cards keep reading")
	_, err = openS247Session(s247TestCtx(), "acc-1")
	assert.ErrorIs(t, err, errS247Paused, "interactive reads are held")

	// A timeout trips nothing.
	h.now = h.now.Add(s247InteractiveHold + time.Second)
	h.api.seriesErr = fmt.Errorf("slow: %w", site24x7client.ErrUnreachable)
	s = s247TestSession(t)
	_, err = s.series(ctx, "2", s247CPU, h.now.Add(-time.Hour), h.now, site24x7client.UnitRaw)
	require.Error(t, err)
	assert.False(t, s247Shared.open("int-1", "int-1|acc-1"))
	_, err = openS247Session(s247TestCtx(), "acc-1")
	assert.NoError(t, err)

	// Refused credentials stop everyone: they are a fact about the client.
	h.api.seriesErr = fmt.Errorf("bad: %w", site24x7client.ErrCredentials)
	_, err = s.series(ctx, "3", s247CPU, h.now.Add(-time.Hour), h.now, site24x7client.UnitRaw)
	require.Error(t, err)
	assert.True(t, s247Shared.open("int-1"))
}

func TestS247Session_RespectsTheCardsOpenBreaker(t *testing.T) {
	useS247Metrics(t)
	s247Shared.trip(site24x7client.ErrUnreachable, "int-1", "acc-1")
	_, err := openS247Session(s247TestCtx(), "acc-1")
	assert.ErrorIs(t, err, errS247Paused)
	_, err = openS247Session(s247TestCtx(), "acc-2")
	assert.NoError(t, err, "the unreachable breaker is per account")
}

func TestS247Session_ConfigErrorIsReturned(t *testing.T) {
	h := useS247Metrics(t)
	h.cfgErr = errors.New("not linked")
	_, err := openS247Session(s247TestCtx(), "acc-1")
	assert.EqualError(t, err, "not linked")
}

// A caller that joins another caller's flight with a wider window gets its own
// chunks too, not "could not be read" (fresh-context review, finding 1).
func TestS247Series_AJoinerWithAWiderWindowIsAnswered(t *testing.T) {
	h := useS247Metrics(t)
	h.api.gate = make(chan struct{})
	s := s247TestSession(t)
	var wg sync.WaitGroup
	var narrowErr, wideErr error
	var wide []site24x7client.Point
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, narrowErr = s.series(context.Background(), "1", s247CPU, h.now.Add(-30*time.Minute), h.now, site24x7client.UnitRaw)
	}()
	time.Sleep(20 * time.Millisecond) // the narrow read leads the flight
	go func() {
		defer wg.Done()
		wide, wideErr = s.series(context.Background(), "1", s247CPU, h.now.Add(-5*time.Hour), h.now, site24x7client.UnitRaw)
	}()
	time.Sleep(20 * time.Millisecond)
	close(h.api.gate)
	wg.Wait()
	require.NoError(t, narrowErr)
	require.NoError(t, wideErr)
	assert.True(t, wide[0].At.Before(h.now.Add(-4*time.Hour)), "the wide window's older chunks were fetched")
}

// A sample stamped exactly at the end of a window that ends on a chunk boundary is
// returned (fresh-context review, finding 2).
func TestS247Series_ASampleAtTheWindowEndIsKept(t *testing.T) {
	h := useS247Metrics(t)
	s := s247TestSession(t)
	end := h.now.Truncate(time.Hour) // 18:00:00
	h.api.empty = false
	// The fake stamps samples at :11 past each minute; ask up to 18:00:11 exactly.
	pts, err := s.series(context.Background(), "1", s247CPU, end.Add(-time.Hour), end.Add(11*time.Second), site24x7client.UnitRaw)
	require.NoError(t, err)
	require.NotEmpty(t, pts)
	assert.Equal(t, end.Add(11*time.Second), pts[len(pts)-1].At)

	pts, err = s.series(context.Background(), "1", s247CPU, end.Add(-time.Hour).Add(11*time.Second), end, site24x7client.UnitRaw)
	require.NoError(t, err)
	assert.Equal(t, end.Add(-49*time.Second), pts[len(pts)-1].At, "nothing after end")
}
