package observability

import (
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"

	"nudgebee/services/integrations"
	"nudgebee/services/relay"
)

type tooLargeTransport struct{}

func (tooLargeTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, fmt.Errorf("proxy: %w", relay.ErrResponseTooLarge)
}

// Through the proxy agent the relay caps replies below Tempo's own limit, so
// a trace that opens directly can be refused; the user is told what to do.
func TestTempoGet_ProxyAgentResponseTooLarge(t *testing.T) {
	cfg := integrations.GrafanaTempoConfig{URL: "http://tempo.monitoring:3200", ViaForager: true, Transport: tooLargeTransport{}}
	_, err := tempoGet(cfg, "/api/traces/abc", nil)
	assert.True(t, errors.Is(err, relay.ErrResponseTooLarge))
	assert.ErrorContains(t, err, "narrow the time range")
}
