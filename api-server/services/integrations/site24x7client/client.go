package site24x7client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"nudgebee/services/common"
	"nudgebee/services/internal/database"

	"github.com/lib/pq"
)

const (
	maxBody        = 8 << 20
	requestTimeout = 10 * time.Second
	tokenNamespace = "site24x7_token"
)

// Client reads one integration's Site24x7 account.
type Client struct {
	cfg     Config
	apiBase string
	http    *http.Client
	tokens  *Tokens
}

var (
	defaultOnce   sync.Once
	defaultTokens *Tokens
	defaultHTTP   = &http.Client{Timeout: requestTimeout}
)

// sharedTokens is the process-wide token source over the cache and Postgres.
func sharedTokens() *Tokens {
	defaultOnce.Do(func() {
		common.CacheCreateNamespace(tokenNamespace, common.CacheNamespaceWithExpiration(time.Hour))
		defaultTokens = NewTokens(defaultHTTP, cacheStore{}, pgLocker{})
	})
	return defaultTokens
}

// New builds a client over the shared token source.
func New(cfg Config) (*Client, error) {
	return NewWith(cfg, defaultHTTP, sharedTokens())
}

// NewWith builds a client with explicit parts, for tests.
func NewWith(cfg Config, httpClient *http.Client, tokens *Tokens) (*Client, error) {
	dc, ok := DataCenterFor(cfg.DataCenter)
	if !ok {
		return nil, fail(ErrCredentials, "unknown Site24x7 data centre %q", cfg.DataCenter)
	}
	return &Client{cfg: cfg, apiBase: dc.API, http: httpClient, tokens: tokens}, nil
}

// envelope is Site24x7's response wrapper: code 0 on success, error_code otherwise.
type envelope struct {
	Code      *int            `json:"code"`
	ErrorCode int             `json:"error_code"`
	Message   string          `json:"message"`
	Data      json.RawMessage `json:"data"`
}

// get calls path with query and decodes the envelope's data into out. A 401 drops
// the token and retries once with a fresh one.
func (c *Client) get(ctx context.Context, path string, query url.Values, out any) error {
	for attempt := 0; attempt < 2; attempt++ {
		status, body, err := c.do(ctx, path, query)
		if err != nil {
			return err
		}
		if status == http.StatusUnauthorized && attempt == 0 {
			c.tokens.Invalidate(c.cfg)
			continue
		}
		return decode(status, body, out)
	}
	return fail(ErrCredentials, "Site24x7 refused a fresh access token (HTTP 401)")
}

func (c *Client) do(ctx context.Context, path string, query url.Values) (int, []byte, error) {
	token, err := c.tokens.Get(ctx, c.cfg)
	if err != nil {
		return 0, nil, err
	}
	u := c.apiBase + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return 0, nil, fail(ErrUnreachable, "could not build the Site24x7 request: %v", err)
	}
	req.Header.Set("Authorization", "Zoho-oauthtoken "+token)
	req.Header.Set("Accept", "application/json; version=2.0")
	began := time.Now()
	resp, err := c.http.Do(req)
	// One line per call, so the API allowance Nudgebee spends can be counted from
	// the log. The path names the report and monitor; the query and token are left out.
	status := 0
	if resp != nil {
		status = resp.StatusCode
	}
	slog.Info("site24x7: api call", "integration_id", c.cfg.IntegrationID, "path", path, "status", status, "duration_ms", time.Since(began).Milliseconds())
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return 0, nil, fail(ErrUnreachable, "Site24x7 did not answer in time")
		}
		return 0, nil, fail(ErrUnreachable, "Site24x7 (%s) did not answer", c.apiBase)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return 0, nil, fail(ErrUnreachable, "reading the Site24x7 answer failed")
	}
	if len(body) > maxBody {
		return 0, nil, fail(ErrUnreachable, "the Site24x7 answer was larger than %d MB", maxBody>>20)
	}
	return resp.StatusCode, body, nil
}

func decode(status int, body []byte, out any) error {
	var env envelope
	jsonErr := json.Unmarshal(body, &env)
	msg := strings.TrimSpace(env.Message)
	if jsonErr != nil {
		msg = "" // never echo an HTML page
	}
	switch {
	case status == http.StatusOK && jsonErr == nil && (env.Code == nil || *env.Code == 0) && env.ErrorCode == 0:
		if out == nil {
			return nil
		}
		if err := json.Unmarshal(env.Data, out); err != nil {
			return fail(ErrUnreachable, "Site24x7 answered with data in an unexpected shape")
		}
		return nil
	case status == http.StatusUnauthorized:
		return fail(ErrCredentials, "Site24x7 refused the access token (HTTP 401)%s", suffix(msg))
	case status == http.StatusForbidden || status == http.StatusNotFound:
		return fail(ErrNotReadable, "Site24x7 answered HTTP %d%s", status, suffix(msg))
	case status == http.StatusTooManyRequests:
		return fail(ErrQuota, "Site24x7's API limit was reached (HTTP 429)%s", suffix(msg))
	case status >= 500:
		return fail(ErrUnreachable, "Site24x7 answered HTTP %d", status)
	default:
		code := ""
		if env.ErrorCode != 0 {
			code = fmt.Sprintf(" (error %d)", env.ErrorCode)
		}
		return fail(ErrNotReadable, "Site24x7 answered HTTP %d%s%s", status, code, suffix(msg))
	}
}

func suffix(msg string) string {
	msg = Clean(msg, 200)
	if msg == "" {
		return ""
	}
	return ": " + msg
}

// Clean makes remote text safe for one line of a card: control characters become
// spaces and the length is cut on a rune boundary.
func Clean(s string, max int) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, s)
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > max {
		s = string(r[:max]) + "…"
	}
	return s
}

// ListMonitors is the cheapest Admin.Read call; Test Connection uses it.
func (c *Client) ListMonitors(ctx context.Context) (int, error) {
	var monitors []json.RawMessage
	if err := c.get(ctx, "/monitors", nil, &monitors); err != nil {
		return 0, err
	}
	return len(monitors), nil
}

// CurrentStatus is the cheapest Reports.Read call; Test Connection uses it.
func (c *Client) CurrentStatus(ctx context.Context) error {
	return c.get(ctx, "/current_status", url.Values{"group_required": {"false"}}, nil)
}

// cacheStore is the shared tier over common/cache.
type cacheStore struct{}

func (cacheStore) Get(key string) ([]byte, bool) { return common.CacheGet(tokenNamespace, key) }
func (cacheStore) Set(key string, v []byte) {
	_ = common.CacheSet(tokenNamespace, key, v, common.CacheSetWithExpiration(time.Hour))
}
func (cacheStore) Delete(key string) { _ = common.CacheDelete(tokenNamespace, key) }

// pgLocker serializes mints across pods with a transaction advisory lock (as
// integrationhealth/refresh.go does): it ends with the transaction or the pod, and
// survives a transaction-mode pooler. wait > 0 blocks under SET LOCAL lock_timeout.
type pgLocker struct{}

func (pgLocker) Lock(ctx context.Context, key string, wait time.Duration) (func(), bool, error) {
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return nil, false, err
	}
	tx, err := dbms.Db.BeginTxx(ctx, nil)
	if err != nil {
		return nil, false, err
	}
	release := func() { _ = tx.Rollback() }
	lockKey := "site24x7_token:" + key
	if wait <= 0 {
		var got bool
		if err := tx.GetContext(ctx, &got, `SELECT pg_try_advisory_xact_lock(hashtextextended($1, 0))`, lockKey); err != nil {
			release()
			return nil, false, err
		}
		if !got {
			release()
			return nil, false, nil
		}
		return release, true, nil
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf("SET LOCAL lock_timeout = '%dms'", wait.Milliseconds())); err != nil {
		release()
		return nil, false, err
	}
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, lockKey); err != nil {
		release()
		var pqErr *pq.Error
		if errors.As(err, &pqErr) && pqErr.Code == "55P03" { // lock_not_available: lock_timeout expired
			return nil, false, nil
		}
		return nil, false, err
	}
	return release, true, nil
}
