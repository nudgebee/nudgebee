// Package sl1client reads performance data from a ScienceLogic SL1 (Skylar One)
// REST API.
//
// SL1 keeps a device's metrics as Dynamic Applications, each with presentations:
//
//	GET /api/device/<id>/performance_data?limit=200&hide_filterinfo=1
//	-> [{"appname": "Linux: CPU Performance", "presentations": [
//	      {"presname": "CPU Overall Usage %", "data_found": "1", "collection_enabled": "1",
//	       "data": {"URI": "/api/device/1294/performance_data/2313/data?duration=24h"}}]}]
//
//	GET /api/device/<id>/performance_data/<presentation>/data?beginstamp=&endstamp=
//	-> {"data": {"<index>": {"<unix seconds>": "<value>"}}}
//
// One index per collected object (a CPU core, a disk, an interface); values are
// strings. SL1 does not return units. Verified on SL1 12.3.14.
package sl1client

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"nudgebee/services/common"
)

const (
	AuthBasic  = "basic"
	AuthAPIKey = "api_key"

	defaultTimeout = 30 * time.Second
	// maxResponseBytes bounds one response read into memory.
	maxResponseBytes = 8 << 20
)

// MaxConcurrentPerIntegration caps requests in flight to one SL1 from one process
// (SL1_MAX_CONCURRENT_REQUESTS, default 4). Every customer of a service provider
// shares that SL1 (and, in vm_agent mode, the owner account's forager), so alert
// storms and investigations must not fan out unbounded. API and worker are
// separate processes, so the cluster-wide worst case is this times the number of
// processes.
var MaxConcurrentPerIntegration = concurrencyFromEnv(os.Getenv("SL1_MAX_CONCURRENT_REQUESTS"))

func concurrencyFromEnv(raw string) int {
	if n, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil && n > 0 && n <= 64 {
		return n
	}
	return 4
}

// ErrSlotWait means a request never left Nudgebee: every slot for this SL1 stayed
// busy until the caller's deadline. It says nothing about SL1's health, so it must
// never open a circuit breaker; it deliberately does not wrap the context error,
// which a breaker would read as a timeout talking to SL1.
var ErrSlotWait = errors.New("sl1: Nudgebee is rate-limiting calls to SL1 and no request slot freed up in time")

// Same transport reuse as orionclient: one per TLS stance, a fresh Client per call.
var (
	secureTransport = &http.Transport{
		MaxIdleConns:        100,
		MaxIdleConnsPerHost: 20,
		IdleConnTimeout:     90 * time.Second,
	}
	// #nosec G402 -- opt-in per integration, for SL1 appliances on self-signed certificates.
	insecureTransport = &http.Transport{
		TLSClientConfig:     &tls.Config{InsecureSkipVerify: true},
		MaxIdleConns:        100,
		MaxIdleConnsPerHost: 20,
		IdleConnTimeout:     90 * time.Second,
	}
)

// ProxyTransport sends one HTTP request through a forager. It mirrors
// promclient.ProxyTransport so promforager.NewTransport carries it unchanged.
type ProxyTransport func(ctx context.Context, method, relPath string, header http.Header, body []byte) (int, http.Header, []byte, error)

// Config is one SL1 system.
type Config struct {
	// Key identifies the integration for the concurrency cap.
	Key           string
	BaseURL       string
	AuthType      string
	Username      string
	Password      string
	APIKey        string
	TLSSkipVerify bool

	// ViaForager is set when SL1 is only reachable from inside the customer's
	// network; requests then refuse to dial directly.
	ViaForager     bool
	ProxyTransport ProxyTransport

	Timeout time.Duration
}

// Presentation is one metric of a Dynamic Application on a device.
type Presentation struct {
	App               string
	Name              string
	ID                string
	DataFound         bool
	CollectionEnabled bool
}

// Series maps a collection index to its samples, unix seconds → value.
type Series map[string]map[int64]float64

// HTTPError is a non-2xx answer from SL1, kept typed so callers can tell a
// rejected credential (which says nothing about the device) from a missing device.
type HTTPError struct {
	Status int
	Msg    string
}

func (e *HTTPError) Error() string { return e.Msg }

var (
	semMu sync.Mutex
	sems  = map[string]chan struct{}{}
)

func semaphore(key string) chan struct{} {
	semMu.Lock()
	defer semMu.Unlock()
	s, ok := sems[key]
	if !ok {
		s = make(chan struct{}, MaxConcurrentPerIntegration)
		sems[key] = s
	}
	return s
}

// Probe makes the cheapest authenticated read: one device. It proves the URL is
// the SL1 REST API, the credentials work, and the user can read devices.
func (c Config) Probe(ctx context.Context) error {
	_, err := c.get(ctx, "/api/device", url.Values{"limit": {"1"}, "hide_filterinfo": {"1"}})
	return err
}

type rawPresentation struct {
	Presname          string `json:"presname"`
	DataFound         string `json:"data_found"`
	CollectionEnabled string `json:"collection_enabled"`
	Data              struct {
		URI string `json:"URI"`
	} `json:"data"`
}

type rawApp struct {
	Appname       string            `json:"appname"`
	Presentations []rawPresentation `json:"presentations"`
}

// PerformanceIndex lists the presentations a device has.
func (c Config) PerformanceIndex(ctx context.Context, deviceID string) ([]Presentation, error) {
	if !isDigits(deviceID) {
		return nil, fmt.Errorf("sl1: device id %q is not numeric", deviceID)
	}
	body, err := c.get(ctx, "/api/device/"+deviceID+"/performance_data", url.Values{"limit": {"200"}, "hide_filterinfo": {"1"}})
	if err != nil {
		return nil, err
	}
	var apps []rawApp
	if err := json.Unmarshal(body, &apps); err != nil {
		return nil, fmt.Errorf("sl1: device %s performance index is not the expected JSON list", deviceID)
	}
	out := []Presentation{}
	for _, a := range apps {
		for _, p := range a.Presentations {
			id, ok := PresentationID(deviceID, p.Data.URI)
			if !ok {
				continue
			}
			out = append(out, Presentation{
				App:               a.Appname,
				Name:              p.Presname,
				ID:                id,
				DataFound:         p.DataFound == "1",
				CollectionEnabled: p.CollectionEnabled == "1",
			})
		}
	}
	return out, nil
}

var presentationURI = regexp.MustCompile(`^/api/device/(\d+)/performance_data/(\d+)/data(\?.*)?$`)

// PresentationID takes the presentation id out of a data URI SL1 returned, and
// only for this device. The URI itself is never requested: the path is rebuilt
// from the two ids, so a server cannot steer a request elsewhere.
func PresentationID(deviceID, uri string) (string, bool) {
	m := presentationURI.FindStringSubmatch(uri)
	if m == nil || m[1] != deviceID {
		return "", false
	}
	return m[2], true
}

// PresentationData reads raw samples of one presentation between two instants.
func (c Config) PresentationData(ctx context.Context, deviceID, presentationID string, begin, end time.Time) (Series, error) {
	if !isDigits(deviceID) || !isDigits(presentationID) {
		return nil, fmt.Errorf("sl1: device or presentation id is not numeric")
	}
	q := url.Values{
		"beginstamp":      {strconv.FormatInt(begin.Unix(), 10)},
		"endstamp":        {strconv.FormatInt(end.Unix(), 10)},
		"hide_filterinfo": {"1"},
	}
	body, err := c.get(ctx, "/api/device/"+deviceID+"/performance_data/"+presentationID+"/data", q)
	if err != nil {
		return nil, err
	}
	return ParseSeries(body)
}

// ParseSeries reads a data response. Values SL1 sends as non-numbers are skipped.
func ParseSeries(body []byte) (Series, error) {
	var parsed struct {
		Data map[string]map[string]any `json:"data"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("sl1: presentation data is not the expected JSON")
	}
	out := Series{}
	for idx, points := range parsed.Data {
		samples := map[int64]float64{}
		for ts, raw := range points {
			t, err := strconv.ParseInt(ts, 10, 64)
			if err != nil {
				continue
			}
			var v float64
			switch x := raw.(type) {
			case string:
				f, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
				if err != nil {
					continue
				}
				v = f
			case float64:
				v = x
			default:
				continue
			}
			// ParseFloat accepts "NaN" and "Inf"; neither is a measurement.
			if math.IsNaN(v) || math.IsInf(v, 0) {
				continue
			}
			samples[t] = v
		}
		if len(samples) > 0 {
			out[idx] = samples
		}
	}
	return out, nil
}

// SortedIndexes returns a series' indexes in numeric order where possible.
func (s Series) SortedIndexes() []string {
	keys := make([]string, 0, len(s))
	for k := range s {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		a, aErr := strconv.Atoi(keys[i])
		b, bErr := strconv.Atoi(keys[j])
		if aErr == nil && bErr == nil {
			return a < b
		}
		return keys[i] < keys[j]
	})
	return keys
}

func (c Config) get(ctx context.Context, path string, query url.Values) ([]byte, error) {
	return c.do(ctx, http.MethodGet, path, query, nil)
}

// post sends a JSON body; SL1's GraphQL endpoint is the one caller.
func (c Config) post(ctx context.Context, path string, body []byte) ([]byte, error) {
	return c.do(ctx, http.MethodPost, path, nil, body)
}

func (c Config) do(ctx context.Context, method, path string, query url.Values, reqBody []byte) ([]byte, error) {
	sem := semaphore(c.Key)
	select {
	case sem <- struct{}{}:
		defer func() { <-sem }()
	case <-ctx.Done():
		return nil, ErrSlotWait
	}

	relPath := path
	if encoded := query.Encode(); encoded != "" {
		relPath += "?" + encoded
	}
	header := http.Header{"Accept": []string{"application/json"}}
	if reqBody != nil {
		header.Set("Content-Type", "application/json")
	}
	switch c.AuthType {
	case AuthAPIKey:
		header.Set("Authorization", "Bearer "+c.APIKey)
	default:
		header.Set("Authorization", basicAuth(c.Username, c.Password))
		if until, held := rejectedUntil(c); held {
			return nil, &HTTPError{Status: http.StatusUnauthorized, Msg: describeFailure(http.StatusUnauthorized, nil, c.AuthType) +
				fmt.Sprintf(" Not retried until %s, so repeated attempts do not lock the SL1 user. Changed credentials are tried at once; after fixing the user in SL1, test again after that time.", common.PresentationTime(until))}
		}
	}

	var (
		status     int
		respHeader http.Header
		body       []byte
		err        error
	)
	if c.ViaForager {
		if c.ProxyTransport == nil {
			return nil, fmt.Errorf("sl1: connection_mode=vm_agent needs a forager transport; refusing to dial SL1 directly")
		}
		status, respHeader, body, err = c.ProxyTransport(ctx, method, relPath, header, reqBody)
	} else {
		status, respHeader, body, err = c.doDirect(ctx, method, relPath, header, reqBody)
	}
	if status == http.StatusUnauthorized && c.AuthType != AuthAPIKey {
		holdRejected(c)
	}
	if err != nil {
		return nil, err
	}
	if status < 200 || status > 299 {
		return nil, &HTTPError{Status: status, Msg: describeFailure(status, respHeader, c.AuthType)}
	}
	return body, nil
}

// SL1 locks a user after a few failed logins in a row, API requests included
// (System > Settings > Behavior), and every account linked to the integration
// probes on each provider-status run (every 10 minutes). So once a user and
// password are refused, this process stops sending them for one run: about one
// failed login per run instead of one per account. Requests already in flight
// when the first 401 arrives still go out. The hold is short because a fix made
// on the SL1 side (the same credentials, now accepted) waits it out; changed
// credentials are a new key and go out at once. API keys are not held: SL1 does
// not lock them.
const rejectedHold = 10 * time.Minute

var (
	rejectedMu  sync.Mutex
	rejected    = map[string]time.Time{}
	rejectedNow = time.Now
)

func basicKey(c Config) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{c.BaseURL, c.Username, c.Password}, "\x00")))
	return hex.EncodeToString(sum[:])
}

func rejectedUntil(c Config) (time.Time, bool) {
	rejectedMu.Lock()
	defer rejectedMu.Unlock()
	until, ok := rejected[basicKey(c)]
	if ok && rejectedNow().Before(until) {
		return until, true
	}
	return time.Time{}, false
}

func holdRejected(c Config) {
	rejectedMu.Lock()
	defer rejectedMu.Unlock()
	now := rejectedNow()
	for k, until := range rejected {
		if !now.Before(until) {
			delete(rejected, k)
		}
	}
	rejected[basicKey(c)] = now.Add(rejectedHold)
}

func (c Config) doDirect(ctx context.Context, method, relPath string, header http.Header, reqBody []byte) (int, http.Header, []byte, error) {
	endpoint, err := JoinPath(c.BaseURL, relPath)
	if err != nil {
		return 0, nil, nil, err
	}
	var bodyReader io.Reader
	if reqBody != nil {
		bodyReader = bytes.NewReader(reqBody)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bodyReader)
	if err != nil {
		return 0, nil, nil, fmt.Errorf("sl1: building request: %w", err)
	}
	req.Header = header.Clone()

	timeout := c.Timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	transport := secureTransport
	if c.TLSSkipVerify {
		transport = insecureTransport
	}
	client := &http.Client{Timeout: timeout, Transport: transport}

	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, nil, fmt.Errorf("sl1: cannot reach %s: %w", req.URL.Host, err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		readErr := fmt.Errorf("sl1: reading response: %w", err)
		// A failed status says more (401: credentials) than the read error, so
		// keep both; errors.As still finds the HTTPError.
		if resp.StatusCode < 200 || resp.StatusCode > 299 {
			return resp.StatusCode, resp.Header, nil, errors.Join(&HTTPError{Status: resp.StatusCode, Msg: describeFailure(resp.StatusCode, resp.Header, c.AuthType)}, readErr)
		}
		return resp.StatusCode, resp.Header, nil, readErr
	}
	return resp.StatusCode, resp.Header, body, nil
}

// describeFailure turns SL1's answer into advice for the auth method in use. The
// status alone is ambiguous: SL1 marks a locked-out user only in X-EM7-Status-Code,
// and an SL1 without API keys (before Skylar One 12.5.20, or with the feature off)
// answers any Bearer token with 500 INT_ERROR rather than 401 (seen on 12.3.14).
func describeFailure(status int, header http.Header, authType string) string {
	apiKey := authType == AuthAPIKey
	switch {
	case status == http.StatusUnauthorized && apiKey:
		return "SL1 rejected the API key (401). Paste the JWT token shown once when the key was created, not its Key ID. " +
			"A key also stops working when it expires (24 hours unless set otherwise), or is deleted or regenerated."
	case status == http.StatusUnauthorized:
		return "SL1 rejected the credentials (401). Check the user and password. " +
			"A user that signs in only through SAML cannot use the SL1 API unless its authentication profile also has an Internal or AD/LDAP resource."
	case status == http.StatusForbidden && strings.EqualFold(header.Get("X-EM7-Status-Code"), "LOCKED"):
		return "SL1 has locked this user after too many failed logins (403 LOCKED). " +
			"Clear the lock in SL1 (the /api/access_lock resource) or wait for the lockout to end, then test again."
	case status == http.StatusForbidden:
		return "SL1 accepted the credentials but refused the request (403). The SL1 user needs read access to devices and their performance data in the customers' organizations."
	case status == http.StatusInternalServerError && apiKey:
		return "SL1 returned HTTP 500 to the API key. An SL1 without API keys (before Skylar One 12.5.20, or with API keys not enabled) answers every API key this way. " +
			"Use a user and password, or ask the SL1 administrator to enable API keys."
	case status == http.StatusNotFound:
		return "SL1 returned 404. Use the SL1 base URL (e.g. https://sl1.example.com), not a page of the web console."
	}
	// The body is not repeated: this text reaches the admin and the evidence card,
	// and a misconfigured URL could point at something that is not SL1.
	return fmt.Sprintf("SL1 returned HTTP %d", status)
}

// JoinPath appends an API path (which may carry a query) to a base URL.
func JoinPath(base, relPath string) (string, error) {
	u, err := ParseBaseURL(base)
	if err != nil {
		return "", err
	}
	return strings.TrimSuffix(u.String(), "/") + relPath, nil
}

// ParseBaseURL checks an SL1 base URL: http(s), a host, no query or fragment.
func ParseBaseURL(base string) (*url.URL, error) {
	trimmed := strings.TrimSpace(base)
	if trimmed == "" {
		return nil, fmt.Errorf("sl1: the server URL is empty")
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("must be an http or https base URL with a host (e.g. https://sl1.example.com)")
	}
	if u.User != nil {
		return nil, fmt.Errorf("must not carry a user or password; use the credential fields")
	}
	return u, nil
}

func basicAuth(user, pass string) string {
	req := http.Request{Header: http.Header{}}
	req.SetBasicAuth(user, pass)
	return req.Header.Get("Authorization")
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}
