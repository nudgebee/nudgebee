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

func TestOrganizations_ReadsTheLinkList(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, http.MethodGet, r.Method)
		require.Equal(t, "/api/organization", r.URL.Path)
		assert.Equal(t, "1", r.URL.Query().Get("hide_filterinfo"))
		assert.Empty(t, r.URL.Query().Get("extended_fetch"), "a view-only user may not extended_fetch organizations")
		// Shape from the SL1 12.3.14 trial, plus one unnamed and one odd link.
		_, _ = w.Write([]byte(`[{"URI":"/api/organization/4","description":"Fastlane"},
		  {"URI":"/api/organization/7","description":" "},{"URI":"/api/device/9","description":"not an org"}]`))
	}))
	defer srv.Close()

	got, err := Config{Key: "orgs", BaseURL: srv.URL, Username: "u", Password: "p"}.Organizations(context.Background())
	require.NoError(t, err)
	assert.Equal(t, []Organization{{ID: "4", Name: "Fastlane"}, {ID: "7", Name: "Organization 7"}}, got)
}

func TestOrganizations_Refused(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()
	_, err := Config{Key: "orgs-403", BaseURL: srv.URL}.Organizations(context.Background())
	require.Error(t, err)
}

func TestKubernetesClusters_KeepsOnlyKubernetesClustersAndPages(t *testing.T) {
	var afters []any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, http.MethodPost, r.Method)
		require.Equal(t, "/gql", r.URL.Path)
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		require.NoError(t, json.Unmarshal(raw, &req))
		assert.Contains(t, req.Query, `description: { eq: "Cluster" }`)
		afters = append(afters, req.Variables["after"])
		if req.Variables["after"] == nil {
			_, _ = w.Write([]byte(`{"data":{"devices":{"pageInfo":{"hasNextPage":true},"edges":[
			  {"cursor":"c1","node":{"id":"424","name":"FL1-Open-Telemetry-Website","organization":{"id":"4"},"deviceClass":{"class":"Kubernetes","description":"Cluster"}}},
			  {"cursor":"c2","node":{"id":"1308","name":"Demo","organization":{"id":"4"},"deviceClass":{"class":"VMware","description":"Cluster"}}}]}}}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":{"devices":{"pageInfo":{"hasNextPage":false},"edges":[
		  {"cursor":"c3","node":{"id":"900","name":"edge","organization":{"id":"7"},"deviceClass":{"class":"Kubernetes","description":"Cluster"}}}]}}}`))
	}))
	defer srv.Close()

	got, err := Config{Key: "clusters", BaseURL: srv.URL}.KubernetesClusters(context.Background())
	require.NoError(t, err)
	assert.Equal(t, []any{nil, "c2"}, afters)
	assert.Equal(t, []ClusterDevice{
		{ID: "424", Name: "FL1-Open-Telemetry-Website", Class: "Kubernetes", Kind: "Cluster", OrgID: "4"},
		{ID: "900", Name: "edge", Class: "Kubernetes", Kind: "Cluster", OrgID: "7"},
	}, got, "the VMware cluster is dropped")
}

func TestKubernetesClusters_QueryRefused(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"errors":[{"message":"User does not have required permissions."}],"data":null}`))
	}))
	defer srv.Close()
	_, err := Config{Key: "clusters-refused", BaseURL: srv.URL}.KubernetesClusters(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "required permissions")
}
