package observability

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"nudgebee/services/common"
	"nudgebee/services/integrations"
	"nudgebee/services/integrations/core"
	"nudgebee/services/integrations/site24x7client"
	"nudgebee/services/security"
)

// Site24x7 behind the VM pages, the metric source and Nubi (spec PR 3).
//
// Every read here is interactive: a person or Nubi is waiting. The rules that keep
// those reads from costing alert evidence (the PR 2 cards) are:
//   - every read respects the cards' open breakers (s247Shared);
//   - refused credentials trip the integration-wide breaker, whoever sees them;
//   - a quota refusal opens an interactive-only hold (s247Interactive), which
//     cards do not read;
//   - a timeout or unreachable error trips nothing.
//
// Breaker state is per process: API and worker pods do not share it.

const (
	s247MetricsNamespace = "site24x7_metrics"

	s247SessionConfigTTL = time.Minute
	s247MonitorsTTL      = 10 * time.Minute
	s247StatusTTL        = 5 * time.Minute
	s247InteractiveHold  = 5 * time.Minute
	s247FetchTimeout     = 30 * time.Second

	// Chunks: raw polls in 1-hour UTC chunks, hourly buckets in 1-day UTC chunks.
	s247RawChunk    = time.Hour
	s247HourlyChunk = 24 * time.Hour
	// One call covers at most what was measured to come back whole.
	s247RawMaxCall    = 24 * time.Hour
	s247HourlyMaxCall = 30 * 24 * time.Hour
	// A chunk is frozen only when fetched this long after its end: the raw lag
	// measured 2.5 minutes, and an hourly bucket covers the hour after its stamp.
	s247RawSettle    = 15 * time.Minute
	s247HourlySettle = 75 * time.Minute
	s247OpenTTL      = 2 * time.Minute
	s247FrozenTTL    = 24 * time.Hour
)

// s247API is the part of site24x7client the interactive reads use.
type s247API interface {
	Monitors(ctx context.Context) ([]site24x7client.Monitor, error)
	ServerStatuses(ctx context.Context) ([]site24x7client.ServerStatus, error)
	AttributeSeries(ctx context.Context, monitorID string, a site24x7client.Attribute, start, end time.Time, unit int) ([]site24x7client.Point, error)
	LogTypes(ctx context.Context) ([]site24x7client.LogType, error)
	SearchLogs(ctx context.Context, query, start, end string, from, to int, asc bool) (site24x7client.LogSearch, error)
}

// Seams so tests need no Site24x7 and no database.
var (
	s247ConfigFor          = integrations.GetSite24x7ConfigFor
	s247NewAPI             = func(cfg site24x7client.Config) (s247API, error) { return site24x7client.New(cfg) }
	s247Cache       s247KV = sharedS247Metrics{}
	s247Interactive        = &s247Holds{until: map[string]time.Time{}}
	s247Flight      singleflight.Group
	s247Configs     = &s247ConfigCache{entries: map[string]s247ConfigEntry{}}
)

// s247KV is the cache the series, monitors and statuses live in. Every value
// carries its own expiry: the default in-memory cache ignores per-key TTLs.
type s247KV interface {
	Get(key string) ([]byte, bool)
	Set(key string, v []byte)
}

type sharedS247Metrics struct{}

var s247NamespaceOnce sync.Once

func (sharedS247Metrics) ns() string {
	s247NamespaceOnce.Do(func() {
		common.CacheCreateNamespace(s247MetricsNamespace, common.CacheNamespaceWithExpiration(s247FrozenTTL))
	})
	return s247MetricsNamespace
}
func (c sharedS247Metrics) Get(key string) ([]byte, bool) { return common.CacheGet(c.ns(), key) }
func (c sharedS247Metrics) Set(key string, v []byte) {
	_ = common.CacheSet(c.ns(), key, v, common.CacheSetWithExpiration(s247FrozenTTL))
}

// s247Holds is the interactive-only quota hold, per integration.
type s247Holds struct {
	mu    sync.Mutex
	until map[string]time.Time
}

func (h *s247Holds) open(integrationID string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return s247Now().Before(h.until[integrationID])
}

func (h *s247Holds) hold(integrationID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.until[integrationID] = s247Now().Add(s247InteractiveHold)
}

type s247ConfigCache struct {
	mu      sync.Mutex
	entries map[string]s247ConfigEntry
}

// s247Session is one account's interactive access to its Site24x7 connection.
type s247Session struct {
	accountID string
	cfg       site24x7client.Config
	api       s247API
	// logs is set for an AppLogs session: its token carries LogsScopes, and a
	// credential refusal pauses logs only (s247LogsHold), never the alert cards.
	logs bool
}

// s247LogsHold keys the logs-only hold of an integration.
func s247LogsHold(integrationID string) string { return integrationID + "|logs" }

// errS247LogsScope explains a refused AppLogs read: the usual cause is the
// Self Client lacking Operations.Read, which the other surfaces do not need.
var errS247LogsScope = errors.New("Site24x7 refused the AppLogs read: the Zoho Self Client needs the Site24x7.Operations.Read scope for logs, besides Admin.Read and Reports.Read")

// errS247Paused is returned while a breaker or hold is open.
var errS247Paused = errors.New("Site24x7 calls for this connection are paused for a few minutes after a refused credential or the API limit")

// openS247Session resolves the account's metrics connection and refuses while a
// breaker is open.
func openS247Session(ctx *security.RequestContext, accountID string) (*s247Session, error) {
	return openS247SessionFor(ctx, accountID, core.DefaultMetricsProvider)
}

// openS247LogsSession resolves the account's logs connection, which may be a
// different Site24x7 connection from its metrics one.
func openS247LogsSession(ctx *security.RequestContext, accountID string) (*s247Session, error) {
	return openS247SessionFor(ctx, accountID, core.DefaultLogProvider)
}

// openS247SessionFor resolves the connection marked default for one signal
// (core.DefaultMetricsProvider or core.DefaultLogProvider) and refuses while a
// breaker is open.
func openS247SessionFor(ctx *security.RequestContext, accountID, defaultFor string) (*s247Session, error) {
	if accountID == "" {
		return nil, errors.New("site24x7: account id is required")
	}
	cfg, err := s247Configs.get(ctx, accountID, defaultFor)
	if err != nil {
		return nil, err
	}
	logs := defaultFor == core.DefaultLogProvider
	if logs {
		cfg.Scopes = site24x7client.LogsScopes
		if s247Interactive.open(s247LogsHold(cfg.IntegrationID)) {
			return nil, errS247LogsScope
		}
	}
	if s247Shared.open(cfg.IntegrationID, cfg.IntegrationID+"|"+accountID) || s247Interactive.open(cfg.IntegrationID) {
		return nil, errS247Paused
	}
	api, err := s247NewAPI(cfg)
	if err != nil {
		return nil, err
	}
	return &s247Session{accountID: accountID, cfg: cfg, api: api, logs: logs}, nil
}

func (c *s247ConfigCache) get(ctx *security.RequestContext, accountID, defaultFor string) (site24x7client.Config, error) {
	tenant := ""
	if sc := ctx.GetSecurityContext(); sc != nil {
		tenant = sc.GetTenantId()
	}
	key := tenant + "|" + accountID + "|" + defaultFor
	now := s247Now()
	c.mu.Lock()
	if e, ok := c.entries[key]; ok && now.Sub(e.at) < s247SessionConfigTTL {
		c.mu.Unlock()
		return e.cfg, e.err
	}
	c.mu.Unlock()
	cfg, err := s247ConfigFor(ctx, accountID, defaultFor)
	c.mu.Lock()
	c.entries[key] = s247ConfigEntry{cfg: cfg, err: err, at: now}
	c.mu.Unlock()
	return cfg, err
}

// note applies the interactive breaker rules to a failed call.
func (s *s247Session) note(err error) {
	switch {
	case errors.Is(err, site24x7client.ErrCredentials) && s.logs:
		// Most likely the logs scope, which the cards do not use: pause logs only.
		s247Interactive.hold(s247LogsHold(s.cfg.IntegrationID))
	case errors.Is(err, site24x7client.ErrCredentials):
		s247Shared.trip(err, s.cfg.IntegrationID, s.accountID)
	case errors.Is(err, site24x7client.ErrQuota):
		s247Interactive.hold(s.cfg.IntegrationID)
	}
}

// keyPrefix scopes every cached value to the connection and its credentials.
func (s *s247Session) keyPrefix() string {
	return s.cfg.CacheKey()
}

// s247Entry is a cached value with its expiry.
type s247Entry[T any] struct {
	Value     T         `json:"v"`
	ExpiresAt time.Time `json:"e"`
}

func s247CacheLoad[T any](key string) (T, bool) {
	var zero T
	raw, ok := s247Cache.Get(key)
	if !ok {
		return zero, false
	}
	var e s247Entry[T]
	if json.Unmarshal(raw, &e) != nil || !s247Now().Before(e.ExpiresAt) {
		return zero, false
	}
	return e.Value, true
}

func s247CacheStore[T any](key string, v T, ttl time.Duration) {
	if raw, err := json.Marshal(s247Entry[T]{Value: v, ExpiresAt: s247Now().Add(ttl)}); err == nil {
		s247Cache.Set(key, raw)
	}
}

// detached runs fn once per key across concurrent callers, on a context no single
// caller can cancel.
func (s *s247Session) detached(ctx context.Context, key string, fn func(context.Context) (any, error)) (any, error) {
	ch := s247Flight.DoChan(key, func() (any, error) {
		c, cancel := context.WithTimeout(context.WithoutCancel(ctx), s247FetchTimeout)
		defer cancel()
		v, err := fn(c)
		if err != nil {
			s.note(err)
		}
		return v, err
	})
	select {
	case r := <-ch:
		return r.Val, r.Err
	case <-ctx.Done():
		return nil, fmt.Errorf("the request ended before Site24x7 answered: %w", ctx.Err())
	}
}

// monitors is the connection's monitor list, cached 10 minutes.
func (s *s247Session) monitors(ctx context.Context) ([]site24x7client.Monitor, error) {
	key := s.keyPrefix() + ":monitors"
	if v, ok := s247CacheLoad[[]site24x7client.Monitor](key); ok {
		return v, nil
	}
	v, err := s.detached(ctx, key, func(c context.Context) (any, error) {
		if v, ok := s247CacheLoad[[]site24x7client.Monitor](key); ok {
			return v, nil
		}
		m, err := s.api.Monitors(c)
		if err != nil {
			return nil, err
		}
		s247CacheStore(key, m, s247MonitorsTTL)
		return m, nil
	})
	if err != nil {
		return nil, err
	}
	return v.([]site24x7client.Monitor), nil
}

// statuses is every server monitor's newest poll, cached 5 minutes: it answers the
// fleet gauges and the status card for every VM in one call.
func (s *s247Session) statuses(ctx context.Context) ([]site24x7client.ServerStatus, error) {
	key := s.keyPrefix() + ":status"
	if v, ok := s247CacheLoad[[]site24x7client.ServerStatus](key); ok {
		return v, nil
	}
	v, err := s.detached(ctx, key, func(c context.Context) (any, error) {
		if v, ok := s247CacheLoad[[]site24x7client.ServerStatus](key); ok {
			return v, nil
		}
		st, err := s.api.ServerStatuses(c)
		if err != nil {
			return nil, err
		}
		s247CacheStore(key, st, s247StatusTTL)
		return st, nil
	})
	if err != nil {
		return nil, err
	}
	return v.([]site24x7client.ServerStatus), nil
}

// s247Chunk is one stored stretch of a series.
type s247Chunk struct {
	Points    []site24x7client.Point `json:"p"`
	FetchedAt time.Time              `json:"f"`
}

func s247ChunkSize(unit int) time.Duration {
	if unit == site24x7client.UnitHourly {
		return s247HourlyChunk
	}
	return s247RawChunk
}

func s247MaxCall(unit int) time.Duration {
	if unit == site24x7client.UnitHourly {
		return s247HourlyMaxCall
	}
	return s247RawMaxCall
}

func s247Settle(unit int) time.Duration {
	if unit == site24x7client.UnitHourly {
		return s247HourlySettle
	}
	return s247RawSettle
}

// s247ChunkTTL is how long a fetched chunk keeps: frozen only when it holds points
// and was fetched after its end plus the settle time; otherwise briefly, because a
// stopped agent, a suspended monitor and a failed read all look empty.
func s247ChunkTTL(chunkStart time.Time, unit int, points int, fetchedAt time.Time) time.Duration {
	if points > 0 && !fetchedAt.Before(chunkStart.Add(s247ChunkSize(unit)+s247Settle(unit))) {
		return s247FrozenTTL
	}
	return s247OpenTTL
}

// series reads one attribute of one monitor between start and end through the
// chunk cache. The window is widened to chunk boundaries; the chunks missing are
// fetched as one contiguous span, in calls of at most the measured span.
func (s *s247Session) series(ctx context.Context, monitorID string, a site24x7client.Attribute, start, end time.Time, unit int) ([]site24x7client.Point, error) {
	size := s247ChunkSize(unit)
	from := start.UTC().Truncate(size)
	// The chunk holding end is always included, so a sample stamped exactly at end
	// (a window ending on a boundary) is read.
	to := end.UTC().Truncate(size).Add(size)
	base := fmt.Sprintf("%s:series:%s:%s:%d:", s.keyPrefix(), monitorID, a.Name, unit)
	chunkKey := func(t time.Time) string { return base + t.Format(time.RFC3339) }

	load := func() (map[time.Time][]site24x7client.Point, []time.Time) {
		have := map[time.Time][]site24x7client.Point{}
		var missing []time.Time
		for t := from; t.Before(to); t = t.Add(size) {
			if c, ok := s247CacheLoad[s247Chunk](chunkKey(t)); ok {
				have[t] = c.Points
			} else {
				missing = append(missing, t)
			}
		}
		return have, missing
	}

	have, missing := load()
	got := map[time.Time][]site24x7client.Point{}
	// A caller that joined another caller's flight gets that caller's chunks, which
	// may not cover its own window: it then leads a flight of its own. Two rounds
	// suffice, since the second flight is led by a caller missing its chunks.
	for round := 0; len(missing) > 0 && round < 3; round++ {
		// The flight's answer is shared by every waiter, so a chunk the cache will not
		// keep (full, evicting, or no cache) is still answered from it.
		fetched, err := s.detached(ctx, base, func(c context.Context) (any, error) {
			fresh := map[time.Time][]site24x7client.Point{}
			// Another caller may have filled them while this one waited.
			_, missing := load()
			if len(missing) == 0 {
				return fresh, nil
			}
			spanStart, spanEnd := missing[0], missing[len(missing)-1].Add(size)
			for callStart := spanStart; callStart.Before(spanEnd); {
				callEnd := callStart.Add(s247MaxCall(unit))
				if callEnd.After(spanEnd) {
					callEnd = spanEnd
				}
				points, err := s.api.AttributeSeries(c, monitorID, a, callStart, callEnd, unit)
				if err != nil {
					return nil, err
				}
				fetchedAt := s247Now()
				byChunk := map[time.Time][]site24x7client.Point{}
				for _, p := range points {
					if p.At.Before(callStart) || !p.At.Before(callEnd) {
						continue // outside this call: its chunk would be stored partial
					}
					t := p.At.Truncate(size)
					byChunk[t] = append(byChunk[t], p)
				}
				for t := callStart; t.Before(callEnd); t = t.Add(size) {
					pts := site24x7client.DedupePoints(byChunk[t])
					fresh[t] = pts
					s247CacheStore(chunkKey(t), s247Chunk{Points: pts, FetchedAt: fetchedAt}, s247ChunkTTL(t, unit, len(pts), fetchedAt))
				}
				callStart = callEnd
			}
			return fresh, nil
		})
		if err != nil {
			return nil, err
		}
		if flight, ok := fetched.(map[time.Time][]site24x7client.Point); ok {
			for t, pts := range flight {
				got[t] = pts
			}
		}
		have, missing = load()
		var still []time.Time
		for _, t := range missing {
			if pts, ok := got[t]; ok {
				have[t] = pts
			} else {
				still = append(still, t)
			}
		}
		missing = still
	}
	if len(missing) > 0 {
		return nil, errors.New("Site24x7 data for part of this window could not be read; try again")
	}

	var out []site24x7client.Point
	for t := from; t.Before(to); t = t.Add(size) {
		for _, p := range have[t] {
			if !p.At.Before(start) && !p.At.After(end) {
				out = append(out, p)
			}
		}
	}
	return out, nil
}
