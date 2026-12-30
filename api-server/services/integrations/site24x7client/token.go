package site24x7client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"nudgebee/services/common"

	"golang.org/x/sync/singleflight"
)

// Error kinds. Callers decide breakers and notices on these, never on text.
var (
	ErrCredentials = errors.New("site24x7: credentials refused")
	ErrUnreachable = errors.New("site24x7: not reachable")
	ErrNotReadable = errors.New("site24x7: not readable with this connection")
	ErrQuota       = errors.New("site24x7: API limit reached")
	ErrBusy        = errors.New("site24x7: another server is refreshing the access token")
)

// Error carries one of the kinds above and an admin-facing detail.
type Error struct {
	Kind   error
	Detail string
}

func (e *Error) Error() string { return e.Detail }
func (e *Error) Unwrap() error { return e.Kind }

func fail(kind error, format string, args ...any) error {
	return &Error{Kind: kind, Detail: fmt.Sprintf(format, args...)}
}

const (
	refreshBefore = 5 * time.Minute  // a token this close to expiry is not used
	holdFor       = 10 * time.Minute // refused credentials are not retried within this
	quotaHoldFor  = 2 * time.Minute  // nor a client over Zoho's token cap
	pollEvery     = 250 * time.Millisecond
	pollFor       = 3 * time.Second
	lockWait      = 5 * time.Second
	mintTimeout   = 10 * time.Second
	maxTokenBody  = 64 << 10
)

// SharedStore is the cross-pod tier. Its own expiry is never trusted: every value
// carries expires_at, checked on read (the default in-memory cache ignores per-key
// TTLs, and a Redis error reads as a miss).
type SharedStore interface {
	Get(key string) ([]byte, bool)
	Set(key string, value []byte)
	Delete(key string)
}

// Locker serializes mints across pods. wait == 0 tries without waiting. release
// must be called when ok is true.
type Locker interface {
	Lock(ctx context.Context, key string, wait time.Duration) (release func(), ok bool, err error)
}

type tokenValue struct {
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
}

type hold struct {
	until  time.Time
	reason string
	kind   error // ErrCredentials when unset
}

// Tokens hands out access tokens: per-pod memory first, then the shared store,
// then a mint under the cross-pod lock.
type Tokens struct {
	HTTP   *http.Client
	Shared SharedStore
	Locker Locker
	Now    func() time.Time

	mu    sync.Mutex
	local map[string]tokenValue
	holds map[string]hold
	sf    singleflight.Group
}

// NewTokens builds a token source over the given tiers.
func NewTokens(httpClient *http.Client, shared SharedStore, locker Locker) *Tokens {
	return &Tokens{HTTP: httpClient, Shared: shared, Locker: locker, Now: time.Now,
		local: map[string]tokenValue{}, holds: map[string]hold{}}
}

func (t *Tokens) usable(v tokenValue) bool {
	return v.Token != "" && t.Now().Add(refreshBefore).Before(v.ExpiresAt)
}

func (t *Tokens) readShared(key string) (tokenValue, bool) {
	if t.Shared == nil {
		return tokenValue{}, false
	}
	raw, ok := t.Shared.Get(key)
	if !ok {
		return tokenValue{}, false
	}
	var v tokenValue
	if json.Unmarshal(raw, &v) != nil || !t.usable(v) {
		return tokenValue{}, false
	}
	return v, true
}

func (t *Tokens) keep(key string, v tokenValue) {
	t.mu.Lock()
	t.local[key] = v
	t.mu.Unlock()
}

// Get returns a usable access token for cfg.
func (t *Tokens) Get(ctx context.Context, cfg Config) (string, error) {
	key := cfg.tokenKey()
	t.mu.Lock()
	if h, ok := t.holds[cfg.hash()]; ok && t.Now().Before(h.until) {
		t.mu.Unlock()
		kind := h.kind
		if kind == nil {
			kind = ErrCredentials
		}
		return "", fail(kind, "%s (not retried until %s)", h.reason, common.PresentationTime(h.until))
	}
	v, ok := t.local[key]
	t.mu.Unlock()
	if ok && t.usable(v) {
		return v.Token, nil
	}
	if v, ok := t.readShared(key); ok {
		t.keep(key, v)
		return v.Token, nil
	}
	// The leader's context must not end the followers' wait: the mint runs on its own.
	res, err, _ := t.sf.Do(key, func() (any, error) {
		mintCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), pollFor+lockWait+mintTimeout)
		defer cancel()
		return t.acquire(mintCtx, cfg)
	})
	if err != nil {
		return "", err
	}
	return res.(string), nil
}

// acquire mints under the cross-pod lock, or picks up the token another pod minted.
func (t *Tokens) acquire(ctx context.Context, cfg Config) (string, error) {
	key := cfg.tokenKey()
	if v, ok := t.readShared(key); ok {
		t.keep(key, v)
		return v.Token, nil
	}
	if t.Locker == nil {
		return t.mintAndStore(ctx, cfg)
	}
	release, ok, err := t.Locker.Lock(ctx, key, 0)
	if err != nil {
		// The lock lives in Postgres; without it this pod still mints only once
		// (singleflight), which is what a single-pod install does anyway.
		return t.mintAndStore(ctx, cfg)
	}
	if !ok {
		deadline := t.Now().Add(pollFor)
		for t.Now().Before(deadline) {
			select {
			case <-ctx.Done():
				return "", fail(ErrUnreachable, "timed out waiting for the Site24x7 access token")
			case <-time.After(pollEvery):
			}
			if v, ok := t.readShared(key); ok {
				t.keep(key, v)
				return v.Token, nil
			}
		}
		release, ok, err = t.Locker.Lock(ctx, key, lockWait)
		if err != nil {
			return t.mintAndStore(ctx, cfg) // the lock itself failed, as above
		}
		if !ok {
			return "", fail(ErrBusy, "another server is refreshing the Site24x7 access token; try again shortly")
		}
	}
	defer release()
	if v, ok := t.readShared(key); ok {
		t.keep(key, v)
		return v.Token, nil
	}
	return t.mintAndStore(ctx, cfg)
}

func (t *Tokens) mintAndStore(ctx context.Context, cfg Config) (string, error) {
	v, err := t.mint(ctx, cfg)
	if err != nil {
		return "", err
	}
	key := cfg.tokenKey()
	t.keep(key, v)
	if t.Shared != nil {
		if raw, merr := json.Marshal(v); merr == nil {
			t.Shared.Set(key, raw)
		}
	}
	return v.Token, nil
}

// Invalidate drops cfg's token from both tiers, after Site24x7 refused it.
func (t *Tokens) Invalidate(cfg Config) {
	key := cfg.tokenKey()
	t.mu.Lock()
	delete(t.local, key)
	t.mu.Unlock()
	if t.Shared != nil {
		t.Shared.Delete(key)
	}
}

type zohoToken struct {
	AccessToken string `json:"access_token"`
	ExpiresIn   int64  `json:"expires_in"`
	Error       string `json:"error"`
}

// mint asks Zoho for a token with the client_credentials grant.
func (t *Tokens) mint(ctx context.Context, cfg Config) (tokenValue, error) {
	dc, ok := DataCenterFor(cfg.DataCenter)
	if !ok {
		return tokenValue{}, fail(ErrCredentials, "unknown Site24x7 data centre %q", cfg.DataCenter)
	}
	form := url.Values{
		"client_id":     {cfg.ClientID},
		"client_secret": {cfg.ClientSecret},
		"grant_type":    {"client_credentials"},
		"scope":         {cfg.scopes()},
	}
	ctx, cancel := context.WithTimeout(ctx, mintTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, dc.Accounts+"/oauth/v2/token", strings.NewReader(form.Encode()))
	if err != nil {
		return tokenValue{}, fail(ErrUnreachable, "could not build the Zoho token request: %v", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := t.HTTP.Do(req)
	if err != nil {
		return tokenValue{}, fail(ErrUnreachable, "the Zoho accounts server for data centre %q (%s) did not answer", cfg.DataCenter, dc.Accounts)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxTokenBody))
	if resp.StatusCode >= 500 {
		return tokenValue{}, fail(ErrUnreachable, "the Zoho accounts server answered HTTP %d", resp.StatusCode)
	}
	var zt zohoToken
	if json.Unmarshal(body, &zt) != nil {
		return tokenValue{}, fail(ErrUnreachable, "the Zoho accounts server answered HTTP %d with a body that is not a token response", resp.StatusCode)
	}
	if zt.AccessToken == "" {
		return tokenValue{}, t.refused(cfg, zt.Error, resp.StatusCode)
	}
	expiresIn := zt.ExpiresIn
	if expiresIn <= 0 {
		expiresIn = 3600
	}
	return tokenValue{Token: zt.AccessToken, ExpiresAt: t.Now().Add(time.Duration(expiresIn) * time.Second)}, nil
}

// refused turns Zoho's error into advice. A client error holds the credentials so
// no caller retries a wrong secret in a loop; a rate limit holds nothing.
func (t *Tokens) refused(cfg Config, code string, status int) error {
	code = Clean(code, 120)
	lower := strings.ToLower(code)
	if strings.Contains(lower, "too many") || strings.Contains(lower, "access denied") {
		// The cap is per client: hold briefly so no caller keeps minting into it.
		reason := fmt.Sprintf("Zoho refused a new access token (%s): too many tokens were requested for this client. Use a Self Client for Nudgebee alone", code)
		t.mu.Lock()
		t.holds[cfg.hash()] = hold{until: t.Now().Add(quotaHoldFor), reason: reason, kind: ErrQuota}
		t.mu.Unlock()
		return fail(ErrQuota, "%s", reason)
	}
	var reason string
	switch lower {
	case "invalid_client", "invalid_client_secret":
		reason = fmt.Sprintf("Zoho rejected the client (%s): check the client ID and secret, and that the Self Client was made in the Zoho API console of data centre %q", code, cfg.DataCenter)
	case "invalid_scope":
		reason = "Zoho refused the scopes Site24x7.Admin.Read and Site24x7.Reports.Read for this client"
	case "":
		reason = fmt.Sprintf("Zoho answered HTTP %d without a token", status)
	default:
		reason = fmt.Sprintf("Zoho refused the token request: %s", code)
	}
	t.mu.Lock()
	t.holds[cfg.hash()] = hold{until: t.Now().Add(holdFor), reason: reason}
	t.mu.Unlock()
	return fail(ErrCredentials, "%s", reason)
}
