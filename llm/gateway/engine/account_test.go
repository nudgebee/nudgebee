package engine

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"nudgebee/llm-gateway/config"
)

func TestUpstreamRetry_DefaultsAndClamps(t *testing.T) {
	prev := config.Config
	t.Cleanup(func() { config.Config = prev })

	config.Config.UpstreamMaxRetries, config.Config.UpstreamRetryBackoffInitialMs, config.Config.UpstreamRetryBackoffMaxMs = 2, 1000, 5000
	nc := defaultProviderConfig("").NetworkConfig
	assert.Equal(t, 2, nc.MaxRetries)
	assert.Equal(t, time.Second, nc.RetryBackoffInitial)
	assert.Equal(t, 5*time.Second, nc.RetryBackoffMax)

	// Negative would make core skip the request entirely; huge would multiply upstream load.
	config.Config.UpstreamMaxRetries = -1
	n, _, _ := upstreamRetry()
	assert.Equal(t, 0, n)
	config.Config.UpstreamMaxRetries = 50
	n, _, _ = upstreamRetry()
	assert.Equal(t, maxUpstreamRetries, n)

	// A max below the initial backoff is lifted to it.
	config.Config.UpstreamRetryBackoffInitialMs, config.Config.UpstreamRetryBackoffMaxMs = 2000, 100
	_, initial, ceiling := upstreamRetry()
	assert.Equal(t, 2*time.Second, initial)
	assert.Equal(t, initial, ceiling)
}
