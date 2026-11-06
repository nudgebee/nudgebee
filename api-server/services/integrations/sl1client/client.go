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
	"context"
	"crypto/tls"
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
	switch c.AuthType {
	case AuthAPIKey:
		header.Set("Authorization", "Bearer "+c.APIKey)
	default:
		header.Set("Authorization", basicAuth(c.Username, c.Password))
	}

	var (
		status int
		body   []byte
		err    error
	)
	if c.ViaForager {
		if c.ProxyTransport == nil {
			return nil, fmt.Errorf("sl1: connection_mode=vm_agent needs a forager transport; refusing to dial SL1 directly")
		}
		status, _, body, err = c.ProxyTransport(ctx, http.MethodGet, relPath, header, nil)
	} else {
		status, body, err = c.doDirect(ctx, relPath, header)
	}
	if err != nil {
		return nil, err
	}
	if status < 200 || status > 299 {
		return nil, &HTTPError{Status: status, Msg: describeFailure(status, body)}
	}
	return body, nil
}

func (c Config) doDirect(ctx context.Context, relPath string, header http.Header) (int, []byte, error) {
	endpoint, err := JoinPath(c.BaseURL, relPath)
	if err != nil {
		return 0, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return 0, nil, fmt.Errorf("sl1: building request: %w", err)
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
		return 0, nil, fmt.Errorf("sl1: cannot reach %s: %w", req.URL.Host, err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		readErr := fmt.Errorf("sl1: reading response: %w", err)
		// A failed status says more (401: credentials) than the read error, so
		// keep both; errors.As still finds the HTTPError.
		if resp.StatusCode < 200 || resp.StatusCode > 299 {
			return resp.StatusCode, nil, errors.Join(&HTTPError{Status: resp.StatusCode, Msg: describeFailure(resp.StatusCode, nil)}, readErr)
		}
		return resp.StatusCode, nil, readErr
	}
	return resp.StatusCode, body, nil
}

func describeFailure(status int, _ []byte) string {
	switch status {
	case http.StatusUnauthorized:
		return "SL1 rejected the credentials (401). Check the user and password or API key."
	case http.StatusForbidden:
		return "SL1 accepted the credentials but refused the request (403). The SL1 user needs read access to devices and their performance data in the customers' organizations."
	case http.StatusNotFound:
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
