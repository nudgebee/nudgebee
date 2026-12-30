package ratelimit

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"
)

// Limiter enforces quotas against a CounterStore. Limits come from a source
// (metastore config), the store holds live counters.
type Limiter struct {
	store  CounterStore
	leases LeaseStore // slots for the concurrent metric; nil leaves it unenforced
	limits LimitSource
	now    func() time.Time // injectable for tests
	// costFailOpen lets requests through when a cost counter can't be read (old behaviour).
	costFailOpen bool
}

// LimitSource returns the limits applicable to a scope (tenant + optional user, key, model).
type LimitSource interface {
	LimitsFor(tenant, user, apiKey, model string) []Limit
}

// New builds a Limiter. A nil store disables enforcement (allow-all).
func New(store CounterStore, limits LimitSource) *Limiter {
	return &Limiter{store: store, limits: limits, now: time.Now}
}

// WithLeases sets the store that holds concurrent-request slots and returns l.
func (l *Limiter) WithLeases(ls LeaseStore) *Limiter {
	l.leases = ls
	return l
}

// WithCostFailOpen sets whether a cost limit allows (true) or refuses (false, the default)
// requests while its counter store is unreachable, and returns l.
func (l *Limiter) WithCostFailOpen(open bool) *Limiter {
	l.costFailOpen = open
	return l
}

// releaseTimeout bounds one release attempt; it runs after the client may be gone.
const releaseTimeout = 2 * time.Second

// Acquire takes a slot for every concurrent limit that applies to s, all or nothing.
// On success it returns a release func (never nil) that frees them; it must run when
// the request ends, and uses its own context because the request's may be cancelled by
// then. When a limit is full it frees what it took and returns that limit.
func (l *Limiter) Acquire(ctx context.Context, s Scope, member string) (func(), *Exceeded) {
	noop := func() {}
	if !l.Enabled() || l.leases == nil {
		return noop, nil
	}
	var held []string
	release := func() {
		for _, k := range held {
			l.releaseOne(k, member)
		}
	}
	for _, lim := range l.limits.LimitsFor(s.TenantID, s.UserID, s.APIKeyID, s.Model) {
		if !lim.Enabled || lim.Metric != MetricConcurrent || !lim.appliesTo(s) {
			continue
		}
		k := leaseKey(lim.TenantID, lim.UserID, lim.APIKeyID, lim.Model)
		ok, err := l.leases.Acquire(ctx, k, member, lim.intCap(), LeaseTTL)
		if err != nil {
			slog.Error("ratelimit: concurrency acquire failed — allowing", "error", err, "key", k)
			continue // fail-open, as Check does
		}
		if !ok {
			release()
			return noop, exceeded(lim)
		}
		held = append(held, k)
	}
	if len(held) == 0 {
		return noop, nil
	}
	return release, nil
}

// releaseOne frees one slot, retrying once; a slot that still fails expires after LeaseTTL.
func (l *Limiter) releaseOne(k, member string) {
	for attempt := 0; attempt < 2; attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), releaseTimeout)
		err := l.leases.Release(ctx, k, member)
		cancel()
		if err == nil {
			return
		}
		slog.Error("ratelimit: concurrency release failed", "error", err, "key", k, "attempt", attempt+1)
	}
}

// builderHook is an optionally-registered limiter builder. When none is registered
// it is nil, Build returns nil, and Limiter.Enabled() is nil-safe (allow-all), so
// enforcement is disabled.
var builderHook func() *Limiter

// RegisterBuilder registers a limiter builder. When none is registered, Build
// returns nil (enforcement disabled).
func RegisterBuilder(fn func() *Limiter) { builderHook = fn }

// Build returns a fully-wired Limiter from the registered builder, or nil when none
// is registered (enforcement disabled — allow-all). A nil *Limiter is allow-all
// (Enabled() is nil-safe), so callers can use the result directly.
func Build() *Limiter {
	if builderHook == nil {
		return nil
	}
	return builderHook()
}

// Close releases resources held by the limiter's limit source — e.g. a background
// refresh ticker. Safe to call on a nil Limiter (allow-all, nothing to release).
func (l *Limiter) Close() error {
	if l == nil {
		return nil
	}
	if c, ok := l.limits.(interface{ Close() error }); ok {
		return c.Close()
	}
	return nil
}

// Enabled reports whether enforcement is active (store + limits configured).
func (l *Limiter) Enabled() bool { return l != nil && l.store != nil && l.limits != nil }

// Estimate is a request's expected token and cost use, held against tokens/cost limits
// before the call so parallel requests can't all pass a nearly-spent cap.
type Estimate struct {
	Tokens  int64
	CostUSD float64
}

// Hold is what Reserve took from tokens/cost counters for one request. Settle swaps it
// for the actual use; Release refunds it. Whichever runs first wins; both are nil-safe.
type Hold struct {
	l       *Limiter
	entries map[string]heldEntry // limit identity -> counter key and amount held
	done    atomic.Bool
}

type heldEntry struct {
	key    string
	amount int64
	ttl    time.Duration
}

// Check evaluates all applicable limits before the provider call, holding nothing for
// tokens/cost (they only refuse once already at cap). See Reserve.
func (l *Limiter) Check(ctx context.Context, s Scope) *Exceeded {
	_, ex := l.Reserve(ctx, s, nil)
	return ex
}

// CheckModel is Check over only the limits naming s's served model, for a failover target:
// tenant/user/key-wide limits were already counted for the primary (#43913).
func (l *Limiter) CheckModel(ctx context.Context, s Scope) *Exceeded {
	_, ex := l.reserve(ctx, s, nil, true)
	return ex
}

// Reserve evaluates all applicable limits before the provider call. For requests it
// atomically counts one. For tokens/cost it refuses only at cap, otherwise holds
// min(estimate, what's left), so a burst stops once holds fill the cap. est is called
// at most once, only when a tokens/cost limit applies; nil holds nothing. On refusal
// any holds already taken are refunded. Returns the first tripped limit, or nil.
func (l *Limiter) Reserve(ctx context.Context, s Scope, est func() Estimate) (*Hold, *Exceeded) {
	return l.reserve(ctx, s, est, false)
}

func (l *Limiter) reserve(ctx context.Context, s Scope, est func() Estimate, modelOnly bool) (*Hold, *Exceeded) {
	if !l.Enabled() {
		return nil, nil
	}
	now := l.now()
	h := &Hold{l: l, entries: map[string]heldEntry{}}
	var e *Estimate
	for _, lim := range l.limits.LimitsFor(s.TenantID, s.UserID, s.APIKeyID, s.Model) {
		// A model-scoped row only applies to that model. Guarding here (not only in the
		// store) keeps the rule in one place and testable without the EE index.
		if !lim.Enabled || !lim.appliesTo(s) {
			continue
		}
		if modelOnly && (lim.Model == "" || !modelMatches(lim.Model, s.Provider, s.Model)) {
			continue
		}
		k := key(lim.TenantID, lim.UserID, lim.APIKeyID, lim.Model, lim.Metric, lim.Period, now)
		switch lim.Metric {
		case MetricRequests:
			allowed, _, err := l.store.CheckAndIncr(ctx, k, 1, lim.intCap(), ttl(lim.Period))
			if err != nil {
				slog.Error("ratelimit: counter check failed — allowing", "error", err, "key", k)
				continue // fail-open: never block traffic on a limiter outage
			}
			if !allowed {
				h.Release()
				return nil, exceeded(lim)
			}
		case MetricTokens, MetricCost:
			if e == nil {
				e = &Estimate{}
				if est != nil {
					*e = est()
				}
			}
			want := e.Tokens
			if lim.Metric == MetricCost {
				want = int64(e.CostUSD * costScale)
			}
			held, ok, err := l.store.Reserve(ctx, k, want, lim.intCap(), ttl(lim.Period))
			if err != nil {
				// A cost cap guards spend, so an unreadable one refuses (#43905); tokens stay open.
				if lim.Metric == MetricCost && !l.costFailOpen {
					slog.Error("ratelimit: cost counter unreachable — refusing", "error", err, "key", k)
					h.Release()
					ex := exceeded(lim)
					ex.Unavailable = true
					return nil, ex
				}
				slog.Error("ratelimit: counter reserve failed — allowing", "error", err, "key", k)
				continue
			}
			if !ok {
				h.Release()
				ex := exceeded(lim)
				ex.Held = l.heldOnly(ctx, k, lim.intCap())
				return nil, ex
			}
			if held > 0 {
				// Duplicate rows share one counter key: sum, so a refund returns both holds.
				e := h.entries[lim.id()]
				h.entries[lim.id()] = heldEntry{key: k, amount: e.amount + held, ttl: ttl(lim.Period)}
			}
		}
	}
	if len(h.entries) == 0 {
		return nil, nil
	}
	return h, nil
}

// Release refunds every amount the hold took, for a request that never reached Settle
// (refused by a later stage, failed, cancelled). Uses its own context: the request's
// may already be cancelled.
func (h *Hold) Release() {
	if h == nil || !h.done.CompareAndSwap(false, true) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	for _, e := range h.entries {
		h.l.refund(ctx, e, e.amount)
	}
}

// refund returns amount to e's counter and drops the whole hold from its held counter.
func (l *Limiter) refund(ctx context.Context, e heldEntry, amount int64) {
	if amount != 0 {
		if err := l.store.Add(ctx, e.key, -amount, e.ttl); err != nil {
			slog.Error("ratelimit: hold refund failed", "error", err, "key", e.key)
		}
	}
	if err := l.store.Add(ctx, HeldKey(e.key), -e.amount, e.ttl); err != nil {
		slog.Error("ratelimit: held counter refund failed", "error", err, "key", e.key)
	}
}

// heldOnly reports whether a counter at cap would be under it without in-flight holds.
func (l *Limiter) heldOnly(ctx context.Context, k string, capVal int64) bool {
	held, err := l.store.Get(ctx, HeldKey(k))
	if err != nil || held <= 0 {
		return false
	}
	cur, err := l.store.Get(ctx, k)
	return err == nil && cur-held < capVal
}

// Reconcile adds the actual usage after a response: token counts and cost (USD).
// Only the tokens/cost limits configured for the scope are updated (requests were
// already counted in Check).
func (l *Limiter) Reconcile(ctx context.Context, s Scope, tokens int, costUSD float64) {
	l.Settle(ctx, nil, s, tokens, costUSD)
}

// Settle records a request's actual tokens and cost against s, the target actually
// served. A limit the hold covers gets actual minus held on the counter it was held on;
// any other applicable limit (e.g. a failover target's) gets the actual; a held limit
// that no longer applies is refunded. A hold already settled or released counts as none.
func (l *Limiter) Settle(ctx context.Context, h *Hold, s Scope, tokens int, costUSD float64) {
	if !l.Enabled() {
		return
	}
	var held map[string]heldEntry
	if h != nil && h.done.CompareAndSwap(false, true) {
		held = h.entries
	}
	// Once the hold is claimed its writes must land even if the caller's context is cancelled.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	now := l.now()
	for _, lim := range l.limits.LimitsFor(s.TenantID, s.UserID, s.APIKeyID, s.Model) {
		if !lim.Enabled || !lim.appliesTo(s) {
			continue
		}
		var actual int64
		switch lim.Metric {
		case MetricTokens:
			actual = int64(tokens)
		case MetricCost:
			actual = int64(costUSD * costScale)
		default:
			continue
		}
		if e, ok := held[lim.id()]; ok {
			l.refund(ctx, e, e.amount-actual) // swap the hold for the actual on its own window
			delete(held, lim.id())
			continue
		}
		if actual == 0 {
			continue
		}
		k := key(lim.TenantID, lim.UserID, lim.APIKeyID, lim.Model, lim.Metric, lim.Period, now)
		if err := l.store.Add(ctx, k, actual, ttl(lim.Period)); err != nil {
			slog.Error("ratelimit: reconcile failed", "error", err, "key", k)
		}
	}
	for _, e := range held {
		l.refund(ctx, e, e.amount)
	}
}

func exceeded(l Limit) *Exceeded {
	scope := "tenant"
	switch {
	case l.APIKeyID != "" && l.Model != "":
		scope = "key+model"
	case l.APIKeyID != "":
		scope = "key"
	case l.UserID != "":
		scope = "user"
	}
	return &Exceeded{Metric: l.Metric, Period: l.Period, Limit: l.Value, Scope: scope}
}
