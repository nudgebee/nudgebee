package observability

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nudgebee/services/integrations"
	"nudgebee/services/integrations/core"
)

type recordingRT struct{ got *http.Request }

func (r *recordingRT) RoundTrip(req *http.Request) (*http.Response, error) {
	r.got = req
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("{}")), Header: http.Header{}, Request: req}, nil
}

// Through the proxy agent every Elasticsearch request goes to the transport
// with no credential of ours; the agent applies its own.
func TestESRequest_ViaForager(t *testing.T) {
	cfg := BuildElasticsearchConfigFromValues([]core.IntegrationConfigValue{
		{Name: ElasticsearchUrl, Value: "https://es.internal:9200"}, {Name: ElasticsearchUsername, Value: "nb"},
		{Name: ElasticsearchPassword, Value: "p"}, {Name: integrations.ConnectionModeKey, Value: integrations.ConnectionModeVMAgent},
	})
	require.True(t, cfg.ViaForager)

	resp, err := esRequestCtx(context.Background(), http.MethodGet, cfg.Url+"/_search", "", cfg)
	if resp != nil {
		_ = resp.Body.Close()
	}
	assert.True(t, errors.Is(err, integrations.ErrForagerTransportMissing), "no transport: refuse, never dial")

	rt := &recordingRT{}
	cfg.Transport = rt
	resp, err = esRequestCtx(context.Background(), http.MethodPost, cfg.Url+"/logs-*/_search", `{"size":1}`, cfg)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.NotNil(t, rt.got)
	assert.Empty(t, rt.got.Header.Get("Authorization"))
	assert.Equal(t, "/logs-*/_search", rt.got.URL.Path)
}
