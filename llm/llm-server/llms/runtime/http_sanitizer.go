package runtime

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"strings"
	"sync"
	"time"
)

const defaultLLMHTTPTimeout = 5 * time.Minute

// maxRejectionBodyBytes bounds how much of a 400 body is read to look for a temperature rejection.
const maxRejectionBodyBytes = 64 << 10

// temperatureRejectedTargets remembers (endpoint, model) pairs whose provider rejected
// temperature, so later calls strip it up front. The model name alone cannot tell:
// an Azure deployment can be named anything.
var temperatureRejectedTargets sync.Map

// temperatureSanitizingClient intercepts outgoing HTTP requests to LLM provider APIs
// and removes the "temperature" field from the JSON payload when the targeted model
// does not support temperature (e.g. Anthropic claude-sonnet-5 / opus-5, OpenAI o1/o3/gpt-5).
type temperatureSanitizingClient struct {
	provider string
	client   *http.Client
}

func newAnthropicHTTPClient(baseClient ...*http.Client) *temperatureSanitizingClient {
	return newTemperatureSanitizingClient("anthropic", baseClient...)
}

func newOpenAIHTTPClient(baseClient ...*http.Client) *temperatureSanitizingClient {
	return newTemperatureSanitizingClient("openai", baseClient...)
}

func newTemperatureSanitizingClient(provider string, baseClient ...*http.Client) *temperatureSanitizingClient {
	var hc *http.Client
	if len(baseClient) > 0 && baseClient[0] != nil {
		hc = baseClient[0]
	} else {
		hc = &http.Client{
			Timeout: defaultLLMHTTPTimeout,
		}
	}
	return &temperatureSanitizingClient{
		provider: provider,
		client:   hc,
	}
}

func (c *temperatureSanitizingClient) Do(req *http.Request) (*http.Response, error) {
	if req.Body == nil {
		return c.client.Do(req)
	}
	mediaType, _, err := mime.ParseMediaType(req.Header.Get("Content-Type"))
	if err != nil || (mediaType != "application/json" && !strings.HasSuffix(mediaType, "+json")) {
		return c.client.Do(req)
	}

	bodyBytes, err := io.ReadAll(req.Body)
	_ = req.Body.Close()
	if err != nil {
		return nil, fmt.Errorf("temperature sanitizer: read request body: %w", err)
	}

	if !bytes.Contains(bodyBytes, []byte(`"temperature"`)) {
		return c.client.Do(withBody(req, bodyBytes))
	}
	model := payloadModel(bodyBytes)
	key := req.URL.Host + req.URL.Path + "|" + model // path: classic Azure carries the deployment in the URL
	if _, rejected := temperatureRejectedTargets.Load(key); rejected || !ModelSupportsTemperature(c.provider, model) {
		return c.client.Do(withBody(req, stripTemperature(bodyBytes)))
	}

	resp, err := c.client.Do(withBody(req, bodyBytes))
	if err != nil || resp.StatusCode != http.StatusBadRequest {
		return resp, err
	}

	// The model name did not say the model rejects temperature, so it was sent. If the
	// provider rejected it, retry once without it and remember the target.
	head, _ := io.ReadAll(io.LimitReader(resp.Body, maxRejectionBodyBytes))
	retryBody := stripTemperature(bodyBytes)
	if !isTemperatureRejection(head) || len(retryBody) == len(bodyBytes) {
		resp.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(head), resp.Body), resp.Body}
		return resp, nil
	}
	_ = resp.Body.Close()
	if _, seen := temperatureRejectedTargets.LoadOrStore(key, struct{}{}); !seen {
		slog.Warn("LLM provider rejected temperature; retrying without it and omitting it for this model from now on",
			"provider", c.provider, "target", key)
	}
	return c.client.Do(withBody(req, retryBody))
}

func withBody(req *http.Request, body []byte) *http.Request {
	out := req.Clone(req.Context())
	out.Body = io.NopCloser(bytes.NewReader(body))
	out.ContentLength = int64(len(body))
	out.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(body)), nil
	}
	return out
}

// stripTemperature returns the body without its temperature field, or unchanged if it has none.
func stripTemperature(bodyBytes []byte) []byte {
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(bodyBytes, &payload); err != nil {
		return bodyBytes
	}
	if _, hasTemp := payload["temperature"]; !hasTemp {
		return bodyBytes
	}
	delete(payload, "temperature")
	newBytes, err := json.Marshal(payload)
	if err != nil {
		return bodyBytes
	}
	return newBytes
}

func payloadModel(bodyBytes []byte) string {
	var payload struct {
		Model string `json:"model"`
	}
	_ = json.Unmarshal(bodyBytes, &payload)
	return payload.Model
}

// isTemperatureRejection reports whether a 400 body says the model does not accept
// temperature at all, e.g. "Unsupported value: 'temperature' does not support 0 with this
// model". An out-of-range value is a caller error and must not match.
func isTemperatureRejection(body []byte) bool {
	var parsed struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(body, &parsed)
	msg := strings.ToLower(parsed.Error.Message)
	if msg == "" {
		msg = strings.ToLower(string(body))
	}
	return strings.Contains(msg, "temperature") &&
		(strings.Contains(msg, "unsupported") || strings.Contains(msg, "not support") || strings.Contains(msg, "deprecated"))
}
