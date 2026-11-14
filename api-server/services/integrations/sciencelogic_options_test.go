package integrations

import (
	"context"
	"encoding/base64"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nudgebee/services/integrations/core"
	"nudgebee/services/security"
)

const sl1Mask = "*************************************************"

func sl1OptionsCtx() *security.RequestContext {
	return security.NewRequestContext(context.Background(), security.NewSecurityContextForAuditRelay("tenant-1", ""), slog.Default(), nil, nil)
}

// stubNoSL1Tenant is the create flow: the tenant has no saved SL1 row yet.
func stubNoSL1Tenant(t *testing.T) {
	t.Helper()
	orig := sl1TenantIntegration
	sl1TenantIntegration = func(*security.RequestContext) (core.IntegrationDto, map[string]string, error) {
		return core.IntegrationDto{}, nil, ErrNoSL1Integration
	}
	t.Cleanup(func() { sl1TenantIntegration = orig })
}

// fakeSL1 answers the organization list and the clusters query, recording the
// basic-auth password each call carried.
func fakeSL1(t *testing.T, calls *int32, passwords *[]string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(calls, 1)
		if passwords != nil {
			raw, _ := base64.StdEncoding.DecodeString(strings.TrimPrefix(r.Header.Get("Authorization"), "Basic "))
			*passwords = append(*passwords, strings.SplitN(string(raw), ":", 2)[1])
		}
		switch r.URL.Path {
		case "/api/organization":
			_, _ = w.Write([]byte(`[{"URI":"/api/organization/4","description":"Fastlane"}]`))
		case "/gql":
			_, _ = w.Write([]byte(`{"data":{"devices":{"pageInfo":{"hasNextPage":false},"edges":[
			  {"cursor":"c1","node":{"id":"424","name":"FL1-Open-Telemetry-Website","organization":{"id":"4"},"deviceClass":{"class":"Kubernetes","description":"Cluster"}}}]}}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestListSL1Options_DirectFromTheForm(t *testing.T) {
	stubNoSL1Tenant(t)
	var calls int32
	srv := fakeSL1(t, &calls, nil)
	form := map[string]any{SL1URLKey: srv.URL, SL1UsernameKey: "u", SL1PasswordKey: "p", SL1TLSSkipVerifyKey: false}

	orgs, err := listSL1Organizations(sl1OptionsCtx(), form)
	require.NoError(t, err)
	assert.Equal(t, []core.AutoGenOption{{Label: "Fastlane", Value: "4"}}, orgs.Options)

	clusters, err := listSL1Clusters(sl1OptionsCtx(), form)
	require.NoError(t, err)
	assert.Equal(t, []core.AutoGenOption{{Label: "FL1-Open-Telemetry-Website", Value: "424", Group: "4"}}, clusters.Options,
		"each cluster carries its organization, so a card lists only its organizations' clusters")
}

func TestListSL1Options_KeptSecretOnlyForTheSavedURL(t *testing.T) {
	var calls int32
	var passwords []string
	srv := fakeSL1(t, &calls, &passwords)
	stubSL1Tenant(t, sl1TenantValues(SL1URLKey, srv.URL+"/", SL1PasswordKey, "saved-secret"))

	// The edit form sends the untyped password as a mask: the saved one is used.
	got, err := listSL1Organizations(sl1OptionsCtx(), map[string]any{SL1URLKey: srv.URL, SL1UsernameKey: "u", SL1PasswordKey: sl1Mask})
	require.NoError(t, err)
	assert.Len(t, got.Options, 1)
	assert.Equal(t, []string{"saved-secret"}, passwords)

	// A new URL never gets the saved password.
	other := fakeSL1(t, &calls, nil)
	before := atomic.LoadInt32(&calls)
	got, err = listSL1Organizations(sl1OptionsCtx(), map[string]any{SL1URLKey: other.URL, SL1UsernameKey: "u", SL1PasswordKey: ""})
	require.NoError(t, err)
	assert.Empty(t, got.Options)
	assert.Contains(t, got.Message, "Re-enter the SL1 password")
	assert.Equal(t, before, atomic.LoadInt32(&calls), "nothing is sent to the new host")
}

func TestListSL1Options_ForagerUsesOnlyTheSavedRow(t *testing.T) {
	ctx := sl1OptionsCtx()
	form := map[string]any{SL1ConnectionModeKey: SL1ConnectionModeVMAgent, SL1OwnerAccountKey: "someone-elses-account", SL1URLKey: "https://10.0.0.5"}

	// Create flow: nothing saved, so nothing to route through.
	stubNoSL1Tenant(t)
	got, err := listSL1Organizations(ctx, form)
	require.NoError(t, err)
	assert.Contains(t, got.Message, "load after the integration is saved")

	// A saved direct row being switched to a forager: still nothing to route through.
	stubSL1Tenant(t, sl1TenantValues(), "own-acct")
	got, err = listSL1Organizations(ctx, form)
	require.NoError(t, err)
	assert.Contains(t, got.Message, "load after the integration is saved")

	// A saved forager row: its own owner and datasource, whatever the form says.
	stubSL1Tenant(t, sl1TenantValues(SL1ConnectionModeKey, SL1ConnectionModeVMAgent, SL1OwnerAccountKey, "own-acct"), "own-acct")
	cfg, msg, err := sl1OptionsConfig(ctx, form)
	require.NoError(t, err, "the form's owner is not linked; using it would fail here")
	assert.Empty(t, msg)
	assert.True(t, cfg.ViaForager)
	assert.NotNil(t, cfg.ProxyTransport)
	assert.Equal(t, "sl1-int", cfg.Key)
}

func TestListSL1Options_NotReady(t *testing.T) {
	stubNoSL1Tenant(t)
	got, err := listSL1Organizations(sl1OptionsCtx(), map[string]any{})
	require.NoError(t, err)
	assert.Contains(t, got.Message, "Enter the SL1 URL")

	_, err = listSL1Organizations(sl1OptionsCtx(), map[string]any{SL1URLKey: "ftp://sl1.example.com", SL1PasswordKey: "p"})
	require.Error(t, err)

	got, err = listSL1Organizations(sl1OptionsCtx(), map[string]any{SL1URLKey: "https://sl1.example.com", SL1AuthTypeKey: "api_key", SL1APIKeyKey: sl1Mask})
	require.NoError(t, err)
	assert.Contains(t, got.Message, "Re-enter the SL1 API key")
}

func TestSL1FormValues(t *testing.T) {
	got := sl1FormValues(map[string]any{"a": " x ", "b": true, "c": nil, SL1PasswordKey: sl1Mask})
	assert.Equal(t, map[string]string{"a": "x", "b": "true", "c": "", SL1PasswordKey: ""}, got)
}

func TestListSL1Options_NeedsATenant(t *testing.T) {
	stubNoSL1Tenant(t)
	noTenant := security.NewRequestContext(context.Background(), nil, slog.Default(), nil, nil)
	_, err := listSL1Organizations(noTenant, map[string]any{SL1URLKey: "https://sl1.example.com", SL1PasswordKey: "p"})
	require.Error(t, err)
}
