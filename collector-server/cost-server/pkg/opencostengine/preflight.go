package opencostengine

import (
	"context"
	"fmt"
	"net/http"

	"github.com/opencost/opencost/core/pkg/util/httputil"
	"github.com/opencost/opencost/modules/prometheus-source/pkg/prom"
	prometheus "github.com/prometheus/client_golang/api"
)

// checkPrometheus runs upstream's validation on a client that owns no goroutines,
// so that a cluster which cannot answer fails here instead of inside
// prom.NewPrometheusDataSource.
//
// That constructor starts QueryConcurrency workers before it validates, and
// RateLimitedPrometheusClient has no way to stop them: the closer sentinel its
// workers wait for is never sent, and a failed constructor does not even return
// the client. Failed builds are not cached, so without this check every sync of
// a dead cluster would leave another set of workers and their connection behind.
//
// A rate-limited answer passes when retries are on, because only upstream's client
// retries those. If the limit outlasts its retries, that build still leaks.
func checkPrometheus(cfg *prom.OpenCostPrometheusConfig) error {
	inner, err := prometheus.NewClient(prometheus.Config{Address: cfg.ServerEndpoint})
	if err != nil {
		return fmt.Errorf("failed to build prometheus client: %w", err)
	}
	client := &preflightClient{Client: inner, cfg: cfg.ClientConfig}

	metadata, err := prom.Validate(client, cfg)
	if client.rateLimited && cfg.ClientConfig.RateLimitRetryOpts != nil {
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to query prometheus at %s: %w", cfg.ServerEndpoint, err)
	}
	if !metadata.Running {
		return fmt.Errorf("prometheus at %s is not running", cfg.ServerEndpoint)
	}
	return nil
}

// preflightClient applies the same tenant header and auth that
// RateLimitedPrometheusClient.Do does. It uses the Prometheus API's default
// transport, which all preflights share, so it leaves no connections behind.
type preflightClient struct {
	prometheus.Client
	cfg         *prom.PrometheusClientConfig
	rateLimited bool
}

func (c *preflightClient) Do(ctx context.Context, req *http.Request) (*http.Response, []byte, error) {
	if c.cfg.HeaderXScopeOrgId != "" {
		req.Header.Set(prom.HeaderXScopeOrgId, c.cfg.HeaderXScopeOrgId)
	}
	c.cfg.Auth.Apply(req)

	res, body, err := c.Client.Do(ctx, req)
	if res != nil && httputil.IsRateLimited(res, body) {
		c.rateLimited = true
	}
	return res, body, err
}
