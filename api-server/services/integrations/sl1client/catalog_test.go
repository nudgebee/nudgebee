package sl1client

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Shapes from the SL1 12.3.14 trial, organization 4.
const metricsAnswer = `{"data":{"metrics":[
  {"__typename":"VitalsMetric","id":"v1","name":"Availability"},
  {"__typename":"DynamicApplicationMetric","id":"m1","dynamicApplication":{"id":"A295","name":"Linux: CPU Performance"},
   "dynamicApplicationPresentation":{"id":"0D17","info":{"label":"CPU Overall Usage %","units":{"label":"%"}}}},
  {"__typename":"DynamicApplicationMetric","id":"m2","dynamicApplication":{"id":"B100","name":"Microsoft: Windows Server CPU Performance"},
   "dynamicApplicationPresentation":{"id":"0E01","info":{"label":"CPU Utilization","units":null}}},
  {"__typename":"DynamicApplicationMetric","id":"m3","dynamicApplication":{"id":"C200","name":"AWS: EC2 Instance Performance"},
   "dynamicApplicationPresentation":{"id":"0F02","info":{"label":"CPU Utilization","units":{"label":"%"}}}},
  {"__typename":"DynamicApplicationMetric","id":"m4","dynamicApplication":{"id":"D300","name":"Broken"},"dynamicApplicationPresentation":{"id":"x","info":{"label":"  "}}},
  {"__typename":"CollectionLabelMetric","id":"c1"}]}}`

func TestMetrics_KeepsPresentationsOnlyAndScopesByOrganization(t *testing.T) {
	var vars map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/gql", r.URL.Path)
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		require.NoError(t, json.Unmarshal(raw, &req))
		vars = req.Variables
		assert.Contains(t, req.Query, "deviceSearch")
		_, _ = w.Write([]byte(metricsAnswer))
	}))
	defer srv.Close()

	got, err := Config{Key: "cat", BaseURL: srv.URL, Username: "u", Password: "p"}.Metrics(context.Background(), "4")
	require.NoError(t, err)
	assert.Equal(t, "4", vars["org"])
	assert.Equal(t, []MetricDef{
		{AppID: "A295", AppName: "Linux: CPU Performance", PresentationID: "0D17", Label: "CPU Overall Usage %", Units: "%"},
		{AppID: "C200", AppName: "AWS: EC2 Instance Performance", PresentationID: "0F02", Label: "CPU Utilization", Units: "%"},
		{AppID: "B100", AppName: "Microsoft: Windows Server CPU Performance", PresentationID: "0E01", Label: "CPU Utilization"},
	}, got, "vitals, collection labels and unnamed presentations are dropped; sorted by label then app")

	_, err = Config{Key: "cat"}.Metrics(context.Background(), "4 OR 1")
	assert.ErrorContains(t, err, "not numeric")
}

func TestMetrics_AllOrganizationsAndRefusals(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		assert.NotContains(t, string(raw), "deviceSearch", "the service provider's own account asks without an organization")
		_, _ = w.Write([]byte(`{"errors":[{"message":"RESTRICTED_ACCESS"}],"data":null}`))
	}))
	defer srv.Close()
	_, err := Config{Key: "cat2", BaseURL: srv.URL}.Metrics(context.Background(), "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "metric list query refused: RESTRICTED_ACCESS")
}

func TestDevices_BuildsTheSearchAndReadsTheHierarchy(t *testing.T) {
	var searches []any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Variables map[string]any `json:"variables"`
		}
		require.NoError(t, json.Unmarshal(raw, &req))
		searches = append(searches, req.Variables["search"])
		if req.Variables["after"] == nil {
			_, _ = w.Write([]byte(`{"data":{"devices":{"pageInfo":{"hasNextPage":true},"edges":[
			  {"cursor":"c1","node":{"id":"1294","name":"FL1-Linux-02","organization":{"id":"4"},"deviceClass":{"class":"Linux","description":"Ubuntu"}}}]}}}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":{"devices":{"pageInfo":{"hasNextPage":false},"edges":[
		  {"cursor":"c2","node":{"id":"446","name":"cart","organization":{"id":"4"},"deviceClass":{"class":"Kubernetes","description":"Deployment"},
		   "dcmParentDevice":{"name":"default"},"dcmRootDevice":{"name":"FL1-Open-Telemetry-Website"}}}]}}}`))
	}))
	defer srv.Close()

	got, truncated, err := Config{Key: "dev", BaseURL: srv.URL}.Devices(context.Background(), DeviceQuery{Org: "4", AppIDs: []string{"A295"}, Name: " cart "})
	require.NoError(t, err)
	assert.False(t, truncated)
	assert.Equal(t, []ClusterDevice{
		{ID: "1294", Name: "FL1-Linux-02", Class: "Linux", Kind: "Ubuntu", OrgID: "4"},
		{ID: "446", Name: "cart", Class: "Kubernetes", Kind: "Deployment", Parent: "default", Root: "FL1-Open-Telemetry-Website", OrgID: "4"},
	}, got)
	require.Len(t, searches, 2)
	search, _ := json.Marshal(searches[0])
	assert.JSONEq(t, `{"and":[
	  {"organization":{"has":{"id":{"eq":"4"}}}},
	  {"alignedDynamicApplication":{"has":{"dynamicApplication":{"has":{"id":{"in":["A295"]}}}}}},
	  {"name":{"eq":"cart"}}]}`, string(search))

	_, _, err = Config{Key: "dev"}.Devices(context.Background(), DeviceQuery{Org: "4 OR 1"})
	assert.ErrorContains(t, err, "not numeric")
}
