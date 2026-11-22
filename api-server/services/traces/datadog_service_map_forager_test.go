package traces

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nudgebee/services/integrations"
)

type recordingTransport struct{ got *http.Request }

func (r *recordingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	r.got = req
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"data":[]}`)), Header: http.Header{}, Request: req}, nil
}

// Through the proxy agent the graph request stays on the datasource's host
// (no "api." stripping), carries no DD-* key, and refuses without a transport.
func TestFetchDatadogAPMGraphData_ViaForager(t *testing.T) {
	_, err := FetchDatadogAPMGraphData(&DatadogAPIConfig{Site: "api.datadoghq.com", ViaForager: true}, APMEntitiesGraphParams{})
	assert.True(t, errors.Is(err, integrations.ErrForagerTransportMissing))

	rt := &recordingTransport{}
	cfg := &DatadogAPIConfig{APIKey: "api-secret", ApplicationKey: "app-secret", Site: "api.datadoghq.com", ViaForager: true, Transport: rt}
	_, err = FetchDatadogAPMGraphData(cfg, APMEntitiesGraphParams{})
	require.NoError(t, err)
	require.NotNil(t, rt.got)
	assert.Equal(t, "api.datadoghq.com", rt.got.URL.Host)
	assert.Equal(t, "/api/unstable/apm/entities/graph", rt.got.URL.Path)
	assert.Empty(t, rt.got.Header.Get("DD-API-KEY"))
	assert.Empty(t, rt.got.Header.Get("DD-APPLICATION-KEY"))
}
