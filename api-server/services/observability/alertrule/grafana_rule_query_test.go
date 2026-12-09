package alertrule

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGrafanaRuleUIDFromURL(t *testing.T) {
	cases := map[string]string{
		"https://grafana.example.com/alerting/grafana/aec1x9z/view?orgId=1": "aec1x9z",
		"https://gw.example.com/grafana/alerting/grafana/rule-1/view":       "rule-1",
		"http://prometheus:9090/graph?g0.expr=up+%3D%3D+0&g0.tab=1":         "",
		"https://grafana.example.com/d/abc/dashboard?viewPanel=2":           "",
		"": "",
	}
	for in, want := range cases {
		assert.Equal(t, want, GrafanaRuleUIDFromURL(in), in)
	}
}

// newGrafanaServer serves a provisioned rule and, optionally, a datasource,
// and fails the test on any request without the bearer token.
func newGrafanaServer(t *testing.T, ruleJSON, datasourceJSON string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer tok", r.Header.Get("Authorization"))
		switch r.URL.Path {
		case "/api/v1/provisioning/alert-rules/r1":
			_, _ = w.Write([]byte(ruleJSON))
		case "/api/datasources/uid/ds1":
			if datasourceJSON == "" {
				t.Errorf("datasource read although the rule model named its type")
			}
			_, _ = w.Write([]byte(datasourceJSON))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestFetchGrafanaRuleQuery_SkipsExpressionsAndUsesModelType(t *testing.T) {
	srv := newGrafanaServer(t, `{"uid":"r1","data":[
		{"refId":"A","datasourceUid":"ds1","model":{"expr":"rate(http_requests_total[5m])","datasource":{"type":"prometheus","uid":"ds1"}}},
		{"refId":"B","datasourceUid":"__expr__","model":{"expression":"A","type":"reduce"}},
		{"refId":"C","datasourceUid":"__expr__","model":{"expression":"B","type":"threshold"}}]}`, "")

	q, err := fetchGrafanaRuleQuery(srv.URL, "tok", "r1")
	require.NoError(t, err)
	assert.Equal(t, "rate(http_requests_total[5m])", q.Expr)
	assert.Equal(t, "ds1", q.DatasourceUID)
	assert.Equal(t, srv.URL+"/api/datasources/proxy/uid/ds1", q.ProxyURL)
	assert.Equal(t, "tok", q.Token)
}

func TestFetchGrafanaRuleQuery_ReadsDatasourceTypeWhenModelOmitsIt(t *testing.T) {
	srv := newGrafanaServer(t,
		`{"uid":"r1","data":[{"refId":"A","datasourceUid":"ds1","model":{"expr":"up == 0"}}]}`,
		`{"uid":"ds1","type":"prometheus"}`)

	q, err := fetchGrafanaRuleQuery(srv.URL, "tok", "r1")
	require.NoError(t, err)
	assert.Equal(t, "up == 0", q.Expr)
	assert.Equal(t, "prometheus", q.DatasourceType)
}

func TestFetchGrafanaRuleQuery_RejectsNonPrometheusDatasource(t *testing.T) {
	// rate({app="x"}[5m]) is valid PromQL too, so the datasource type, not the
	// expression, has to rule a Loki rule out.
	srv := newGrafanaServer(t,
		`{"uid":"r1","data":[{"refId":"A","datasourceUid":"ds1","model":{"expr":"rate({app=\"x\"}[5m])","datasource":{"type":"loki"}}}]}`, "")

	_, err := fetchGrafanaRuleQuery(srv.URL, "tok", "r1")
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrGrafanaRuleNoMetricQuery))
}

func TestFetchGrafanaRuleQuery_NoDatasourceQuery(t *testing.T) {
	srv := newGrafanaServer(t,
		`{"uid":"r1","data":[{"refId":"A","datasourceUid":"__expr__","model":{"expression":"1","type":"math"}}]}`, "")

	_, err := fetchGrafanaRuleQuery(srv.URL, "tok", "r1")
	assert.True(t, errors.Is(err, ErrGrafanaRuleNoMetricQuery))
}

func TestFetchGrafanaRuleQuery_ForbiddenNamesTheToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"message":"permissions needed: alert.provisioning:read"}`))
	}))
	defer srv.Close()

	_, err := fetchGrafanaRuleQuery(srv.URL, "tok", "r1")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "grafana_api_token")
	assert.Contains(t, err.Error(), "alert.provisioning:read")
}

func TestFetchGrafanaRuleQuery_ExpandsIntervalVariables(t *testing.T) {
	srv := newGrafanaServer(t,
		`{"uid":"r1","data":[{"refId":"A","datasourceUid":"ds1","model":{"expr":"sum(rate(http_requests_total[$__rate_interval])) / sum(rate(x[${__interval}]))","datasource":{"type":"prometheus"}}}]}`, "")

	q, err := fetchGrafanaRuleQuery(srv.URL, "tok", "r1")
	require.NoError(t, err)
	assert.Equal(t, "sum(rate(http_requests_total[5m])) / sum(rate(x[1m]))", q.Expr)
}
