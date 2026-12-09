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

// Shapes from the SL1 12.3.14 trial's Kubernetes cluster 424 (two pages here).
const (
	clusterPage1 = `{"data":{"root":{"id":"424","name":"FL1-Open-Telemetry-Website","organization":{"id":"4"},
	  "deviceClass":{"class":"Kubernetes","description":"Cluster"}},
	  "devices":{"pageInfo":{"hasNextPage":true},"edges":[
	    {"cursor":"c1","node":{"id":"425","name":"ip-172-31-78-149","organization":{"id":"4"},"deviceClass":{"class":"Kubernetes","description":"Master Node"},"dcmParentDevice":{"name":"FL1-Open-Telemetry-Website"}}},
	    {"cursor":"c2","node":{"id":"430","name":"default","organization":{"id":"4"},"deviceClass":{"class":"Kubernetes","description":"Namespace"},"dcmParentDevice":{"name":"FL1-Open-Telemetry-Website - Namespace Folder"}}}]}}}`
	clusterPage2 = `{"data":{"root":{"id":"424","name":"FL1-Open-Telemetry-Website","organization":{"id":"4"},
	  "deviceClass":{"class":"Kubernetes","description":"Cluster"}},
	  "devices":{"pageInfo":{"hasNextPage":false},"edges":[
	    {"cursor":"c3","node":{"id":"446","name":"cart","organization":{"id":"4"},"deviceClass":{"class":"Kubernetes","description":"Deployment"},"dcmParentDevice":{"name":"default"}}}]}}}`
)

func TestClusterDevices_PostsTheQueryAndPagesByCursor(t *testing.T) {
	var afters []any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, http.MethodPost, r.Method)
		require.Equal(t, "/gql", r.URL.Path)
		assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
		assert.Equal(t, "Basic dTpw", r.Header.Get("Authorization"))
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Variables map[string]any `json:"variables"`
		}
		require.NoError(t, json.Unmarshal(raw, &req))
		assert.Equal(t, "424", req.Variables["id"])
		afters = append(afters, req.Variables["after"])
		if req.Variables["after"] == nil {
			_, _ = w.Write([]byte(clusterPage1))
			return
		}
		_, _ = w.Write([]byte(clusterPage2))
	}))
	defer srv.Close()

	got, err := Config{Key: "k8s", BaseURL: srv.URL, Username: "u", Password: "p"}.ClusterDevices(context.Background(), "424")
	require.NoError(t, err)
	assert.Equal(t, []any{nil, "c2"}, afters, "the second page starts after the last cursor")
	assert.Equal(t, ClusterDevice{ID: "424", Name: "FL1-Open-Telemetry-Website", Class: "Kubernetes", Kind: "Cluster", OrgID: "4"}, got.Root)
	require.Len(t, got.Devices, 3)
	assert.Equal(t, ClusterDevice{ID: "446", Name: "cart", Class: "Kubernetes", Kind: "Deployment", Parent: "default", OrgID: "4"}, got.Devices[2])
	assert.False(t, got.Truncated)
}

func TestClusterDevices_RefusalsAndBadIDs(t *testing.T) {
	_, err := Config{Key: "k8s"}.ClusterDevices(context.Background(), "424 OR 1")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not numeric")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"errors":[{"message":"User does not have required permissions."}],"data":null}`))
	}))
	defer srv.Close()
	_, err = Config{Key: "k8s", BaseURL: srv.URL}.ClusterDevices(context.Background(), "424")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "required permissions")

	empty := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":{"root":null,"devices":{"pageInfo":{"hasNextPage":false},"edges":[]}}}`))
	}))
	defer empty.Close()
	_, err = Config{Key: "k8s", BaseURL: empty.URL}.ClusterDevices(context.Background(), "999")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no SL1 device 999")
}

func TestClusterDevices_ForagerCarriesMethodAndBody(t *testing.T) {
	var method string
	var body []byte
	cfg := Config{Key: "k8s-f", ViaForager: true,
		ProxyTransport: func(_ context.Context, m, relPath string, _ http.Header, b []byte) (int, http.Header, []byte, error) {
			method, body = m, b
			assert.Equal(t, "/gql", relPath)
			return 200, nil, []byte(clusterPage2), nil
		}}
	got, err := cfg.ClusterDevices(context.Background(), "424")
	require.NoError(t, err)
	assert.Equal(t, http.MethodPost, method)
	assert.Contains(t, string(body), "componentRoot")
	assert.Len(t, got.Devices, 1)
}
