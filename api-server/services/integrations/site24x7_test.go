package integrations

import (
	"context"
	"errors"
	"strings"
	"testing"

	"nudgebee/services/integrations/core"
	"nudgebee/services/integrations/site24x7client"
	"nudgebee/services/security"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func s247ConnValues(dc, id, secret string) []core.IntegrationConfigValue {
	return []core.IntegrationConfigValue{
		{Name: Site24x7DataCenterKey, Value: dc},
		{Name: Site24x7ClientIDKey, Value: id},
		{Name: Site24x7ClientSecretKey, Value: secret},
	}
}

func TestSite24x7Connection_ValidateConfig(t *testing.T) {
	ok := Site24x7{}.ValidateConfig(nil, s247ConnValues(" in ", " 1000.ABCDEF ", "s"), "")
	assert.Empty(t, ok, "values are trimmed first")

	errs := Site24x7{}.ValidateConfig(nil, s247ConnValues("india", "", ""), "")
	require.Len(t, errs, 3, "every problem at once")
	joined := strings.Join([]string{errs[0].Error(), errs[1].Error(), errs[2].Error()}, " | ")
	assert.Contains(t, joined, "data_center must be one of")
	assert.Contains(t, joined, "client_id is required")
	assert.Contains(t, joined, "client_secret is required")

	errs = Site24x7{}.ValidateConfig(nil, s247ConnValues("us", "ABCDEF", "s"), "")
	require.Len(t, errs, 1)
	assert.Contains(t, errs[0].Error(), `starts with "1000."`)
}

func TestSite24x7Connection_SchemaMarksTheSecretEncrypted(t *testing.T) {
	schema := Site24x7{}.ConfigSchema()
	assert.True(t, schema.Properties[Site24x7ClientSecretKey].IsEncrypted)
	assert.False(t, schema.Properties[Site24x7ClientIDKey].IsEncrypted)
	assert.Len(t, schema.Properties[Site24x7DataCenterKey].Enum, 10)
	assert.Equal(t, core.IntegrationCategoryObservabilityPlatform, Site24x7{}.Category())
}

type fakeS247Probe struct{ monitorsErr, statusErr, logsErr error }

func (f fakeS247Probe) ListMonitors(context.Context) (int, error) { return 3, f.monitorsErr }
func (f fakeS247Probe) CurrentStatus(context.Context) error       { return f.statusErr }
func (f fakeS247Probe) LogTypes(context.Context) ([]site24x7client.LogType, error) {
	return nil, f.logsErr
}

// With the log-provider box ticked, Test Connection also reads AppLogs, on a token
// asking for Operations.Read; without it, a client lacking that scope still saves.
func TestSite24x7Connection_TestConnectionChecksAppLogsOnlyForLogs(t *testing.T) {
	orig := site24x7ClientFor
	t.Cleanup(func() { site24x7ClientFor = orig })
	var scopes []string
	refused := &site24x7client.Error{Kind: site24x7client.ErrCredentials, Detail: "Site24x7 refused the access token (HTTP 401)"}
	site24x7ClientFor = func(cfg site24x7client.Config) (site24x7Probe, error) {
		scopes = append(scopes, cfg.Scopes)
		return fakeS247Probe{logsErr: refused}, nil
	}
	values := s247ConnValues("in", "1000.A", "s")
	assert.NoError(t, Site24x7{}.TestConnection(nil, values, ""), "metrics only: AppLogs not checked")
	assert.Equal(t, []string{""}, scopes)

	scopes = nil
	err := Site24x7{}.TestConnection(nil, append(values, core.IntegrationConfigValue{Name: core.DefaultLogProvider, Value: "true"}), "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Site24x7.Operations.Read")
	assert.Equal(t, []string{"", site24x7client.LogsScopes}, scopes)
}

func TestSite24x7Connection_TestConnectionAdvice(t *testing.T) {
	orig := site24x7ClientFor
	t.Cleanup(func() { site24x7ClientFor = orig })
	run := func(p fakeS247Probe) error {
		site24x7ClientFor = func(site24x7client.Config) (site24x7Probe, error) { return p, nil }
		return Site24x7{}.TestConnection(nil, s247ConnValues("in", "1000.A", "s"), "")
	}
	assert.NoError(t, run(fakeS247Probe{}))

	err := run(fakeS247Probe{monitorsErr: &site24x7client.Error{Kind: site24x7client.ErrCredentials, Detail: "Zoho rejected the client (invalid_client)"}})
	require.Error(t, err)
	assert.True(t, errors.Is(err, site24x7client.ErrCredentials))
	assert.Contains(t, err.Error(), "invalid_client")

	err = run(fakeS247Probe{statusErr: &site24x7client.Error{Kind: site24x7client.ErrNotReadable, Detail: "Site24x7 answered HTTP 403"}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Site24x7.Reports.Read")
	assert.Contains(t, err.Error(), "free Site24x7 plans")
}

func TestSite24x7Connection_ResolvedPerAccount(t *testing.T) {
	origList, origLinked := site24x7TenantIntegrations, site24x7LinkedAccounts
	t.Cleanup(func() { site24x7TenantIntegrations, site24x7LinkedAccounts = origList, origLinked })

	// Plain values: decryption is common.Decrypt's job, tested there; this is about which row wins.
	dto := func(id, dc string) core.IntegrationDto {
		return core.IntegrationDto{Id: id, Configs: []core.IntegrationConfigValue{
			{Name: Site24x7DataCenterKey, Value: dc},
			{Name: Site24x7ClientIDKey, Value: "1000." + id},
			{Name: Site24x7ClientSecretKey, Value: "s3cret"},
		}}
	}
	links := map[string][]string{"int-in": {"acct-a", "acct-b"}, "int-eu": {"acct-c", "acct-b"}}
	site24x7LinkedAccounts = func(id string) ([]string, error) { return links[id], nil }
	set := func(dtos ...core.IntegrationDto) {
		site24x7TenantIntegrations = func(*security.RequestContext, string) ([]core.IntegrationDto, error) { return dtos, nil }
	}

	set()
	_, err := GetSite24x7ConfigForAccount(nil, "acct-a")
	assert.True(t, errors.Is(err, ErrNoSite24x7Integration), "none in the tenant: silent")

	set(dto("int-in", "in"), dto("int-eu", "eu"))
	cfg, err := GetSite24x7ConfigForAccount(nil, "acct-a")
	require.NoError(t, err)
	assert.Equal(t, site24x7client.Config{IntegrationID: "int-in", DataCenter: "in", ClientID: "1000.int-in", ClientSecret: "s3cret"}, cfg)

	cfg, err = GetSite24x7ConfigForAccount(nil, "acct-c")
	require.NoError(t, err)
	assert.Equal(t, "eu", cfg.DataCenter, "a second region is its own connection")

	_, err = GetSite24x7ConfigForAccount(nil, "acct-z")
	assert.True(t, errors.Is(err, ErrSite24x7NotLinked), "exists but not linked: a notice, not silence")

	_, err = GetSite24x7ConfigForAccount(nil, "acct-b")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "2 Site24x7 connections are linked")
}
