package core

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"nudgebee/services/config"
	"nudgebee/services/relay"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/nacl/box"
)

// testForager is a forager keypair plus the record the relay would hold for it.
type testForager struct {
	pub, priv *[32]byte
	agent     foragerAgent
}

func newTestForager(t *testing.T, agentID string) testForager {
	t.Helper()
	pub, priv, err := box.GenerateKey(rand.Reader)
	require.NoError(t, err)
	return testForager{pub: pub, priv: priv, agent: foragerAgent{
		AgentID:         agentID,
		SigningEnforced: true,
		EncPublicKey:    base64.StdEncoding.EncodeToString(pub[:]),
		EncKeyID:        encKeyID(pub[:]),
	}}
}

// open is the forager's side: it opens a blob and returns the plaintext.
func (f testForager) open(t *testing.T, blobB64 string) string {
	t.Helper()
	blob, err := base64.StdEncoding.DecodeString(blobB64)
	require.NoError(t, err)
	plain, ok := box.OpenAnonymous(nil, blob, f.pub, f.priv)
	require.True(t, ok, "blob does not open with this forager's key")
	return string(plain)
}

// withSealing sets forager_seal_credentials for one test.
func withSealing(t *testing.T, on bool) {
	t.Helper()
	prev := foragerSealingEnabled
	foragerSealingEnabled = func() bool { return on }
	t.Cleanup(func() { foragerSealingEnabled = prev })
}

// withForagers makes liveForagerAgents return the given agents per account.
func withForagers(t *testing.T, byAccount map[string][]foragerAgent) {
	t.Helper()
	prev := liveForagerAgentsFn
	liveForagerAgentsFn = func(acc string) ([]foragerAgent, error) { return byAccount[acc], nil }
	t.Cleanup(func() { liveForagerAgentsFn = prev })
}

func tempoValues(extra ...IntegrationConfigValue) []IntegrationConfigValue {
	return append([]IntegrationConfigValue{
		{Name: "connection_mode", Value: "vm_agent"},
		{Name: "tempo_url", Value: "https://Tempo.Internal:3200/"},
		{Name: "tempo_auth_type", Value: "bearer"},
		{Name: "tempo_token", Value: "tk_123"},
		{Name: "tempo_tenant_id", Value: "team-a"},
	}, extra...)
}

func TestBuildForagerConfig_AllowListOnly(t *testing.T) {
	entry := foragerAuthTypes["grafana_tempo"]

	config, creds, err := buildForagerConfig("grafana_tempo", entry, configValueMap(tempoValues(
		IntegrationConfigValue{Name: "tempo_insecure_skip_verify", Value: "true"},
		IntegrationConfigValue{Name: "tempo_password", Value: "unused"},
	)))
	require.NoError(t, err)
	assert.Equal(t, map[string]any{
		"base_url": "https://Tempo.Internal:3200", "auth_type": "bearer",
		"datasource_type": "grafana_tempo", "tls_skip_verify": true,
		"probe": map[string]any{"path": "/api/v2/search/tags", "headers": map[string]any{"X-Scope-OrgID": "team-a"}},
	}, config, "only allow-listed keys; the tenant reaches the forager only as the probe's header")
	assert.Equal(t, map[string]string{"bearer_token": "tk_123"}, creds)

	config, creds, err = buildForagerConfig("grafana_tempo", entry, map[string]string{
		"tempo_url": "http://tempo:3200", "tempo_auth_type": "basic", "tempo_username": "nb", "tempo_password": "p@ss",
	})
	require.NoError(t, err)
	assert.Equal(t, "basic", config["auth_type"])
	assert.Equal(t, map[string]string{"username": "nb", "password": "p@ss"}, creds)

	config, creds, err = buildForagerConfig("grafana_tempo", entry, map[string]string{"tempo_url": "http://tempo:3200", "tempo_auth_type": "none"})
	require.NoError(t, err)
	assert.NotContains(t, config, "auth_type")
	assert.Empty(t, creds)
	assert.Equal(t, map[string]any{"path": "/api/v2/search/tags"}, config["probe"], "no tenant, no probe header")
}

func TestBuildForagerConfig_Refusals(t *testing.T) {
	entry := foragerAuthTypes["grafana_tempo"]
	cases := map[string]map[string]string{
		"missing url":        {"tempo_auth_type": "none"},
		"not http":           {"tempo_url": "ftp://tempo", "tempo_auth_type": "none"},
		"no host":            {"tempo_url": "https://", "tempo_auth_type": "none"},
		"unsupported auth":   {"tempo_url": "https://tempo", "tempo_auth_type": "aws_sigv4"},
		"bearer, no token":   {"tempo_url": "https://tempo", "tempo_auth_type": "bearer"},
		"basic, no password": {"tempo_url": "https://tempo", "tempo_auth_type": "basic", "tempo_username": "nb"},
	}
	for name, values := range cases {
		t.Run(name, func(t *testing.T) {
			_, _, err := buildForagerConfig("grafana_tempo", entry, values)
			assert.Error(t, err)
		})
	}
}

// The plaintext inside the seal is the forager's contract
// (forager pkg/secrets/enckey.go sealedCredentials); this pins it byte for byte.
func TestSealForForager_PlaintextIsTheForagersContract(t *testing.T) {
	f := newTestForager(t, "agent-1")
	blob, keyID, err := sealForForager(f.agent.EncPublicKey, "ds-1", "tempo.internal", map[string]string{"bearer_token": "tk"})
	require.NoError(t, err)
	assert.Equal(t, f.agent.EncKeyID, keyID)
	assert.Len(t, keyID, 16)
	assert.Equal(t, `{"v":1,"id":"ds-1","host":"tempo.internal","creds":{"bearer_token":"tk"}}`, f.open(t, blob))

	blob, _, err = sealForForager(f.agent.EncPublicKey, "", "tempo.internal", map[string]string{})
	require.NoError(t, err)
	assert.Equal(t, `{"v":1,"id":"","host":"tempo.internal","creds":{}}`, f.open(t, blob))

	_, _, err = sealForForager("not-a-key", "ds", "h", nil)
	assert.Error(t, err)
}

func TestForagerHost(t *testing.T) {
	assert.Equal(t, "https://tempo.internal:3200", foragerHost(map[string]any{"base_url": "https://Tempo.Internal:3200/prefix"}))
	assert.Equal(t, "", foragerHost(map[string]any{}))
}

func TestLiveFromCapabilities(t *testing.T) {
	now := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	at := func(d time.Duration) string { return now.Add(-d).Format(time.RFC3339) }
	rows := []struct {
		ID   string `db:"id"`
		Caps string `db:"caps"`
	}{
		{"live", `{"connected":true,"last_seen":"` + at(5*time.Minute) + `","signing_enforced":true,"enc_public_key":"k","enc_key_id":"i"}`},
		{"stale", `{"connected":true,"last_seen":"` + at(30*time.Minute) + `"}`},
		{"disconnected", `{"connected":false,"last_seen":"` + at(time.Minute) + `"}`},
		{"never-greeted", `{}`},
		{"garbage", `not json`},
		{"legacy-live", `{"connected":true,"last_seen":"` + at(time.Minute) + `"}`},
	}
	live := liveFromCapabilities(rows, now)
	ids := []string{}
	for _, a := range live {
		ids = append(ids, a.AgentID)
	}
	assert.Equal(t, []string{"live", "legacy-live"}, ids)
	assert.True(t, live[0].SigningEnforced)
	assert.Equal(t, "", live[1].EncPublicKey)
}

func TestForagerForAccount_Gate(t *testing.T) {
	withSealing(t, true)
	ok := newTestForager(t, "agent-ok").agent
	noKey := ok
	noKey.AgentID, noKey.EncPublicKey = "agent-old", ""
	unsigned := ok
	unsigned.AgentID, unsigned.SigningEnforced = "agent-unsigned", false
	withForagers(t, map[string][]foragerAgent{
		"acc-ok":       {ok},
		"acc-two":      {ok, unsigned},
		"acc-old":      {noKey},
		"acc-unsigned": {unsigned},
	})

	agent, err := foragerForAccount("acc-ok")
	require.NoError(t, err)
	assert.Equal(t, "agent-ok", agent.AgentID)

	for acc, want := range map[string]string{
		"acc-none":     "no proxy agent is connected",
		"acc-two":      "2 proxy agents are connected (agent-ok, agent-unsigned)",
		"acc-old":      "too old",
		"acc-unsigned": "signing public key",
	} {
		_, err := foragerForAccount(acc)
		var notReady *ForagerNotReadyError
		require.True(t, errors.As(err, &notReady), "%s: %v", acc, err)
		assert.Contains(t, err.Error(), want, acc)
		assert.Contains(t, err.Error(), acc, "the message names the account")
	}
}

// Each account's credentials are sealed to that account's forager, for the
// integration id and the URL's host, and nothing else is stored in the clear.
func TestSealForagerDatasource_PerAccount(t *testing.T) {
	withSealing(t, true)
	f1, f2 := newTestForager(t, "agent-1"), newTestForager(t, "agent-2")
	withForagers(t, map[string][]foragerAgent{"acc-1": {f1.agent}, "acc-2": {f2.agent}})

	raw, err := sealForagerDatasource("grafana_tempo", "int-1", tempoValues(), []string{"acc-1", "acc-2"})
	require.NoError(t, err)
	assert.NotContains(t, raw, "tk_123", "the token never appears outside a seal")

	v, err := parseForagerDatasource(raw)
	require.NoError(t, err)
	assert.Equal(t, "https://Tempo.Internal:3200", v.Config["base_url"])
	want := `{"v":1,"id":"int-1","host":"https://tempo.internal:3200","creds":{"bearer_token":"tk_123"}}`
	assert.Equal(t, want, f1.open(t, v.Accounts["acc-1"].Blob))
	assert.Equal(t, want, f2.open(t, v.Accounts["acc-2"].Blob))
	assert.Equal(t, f1.agent.EncKeyID, v.Accounts["acc-1"].KeyID)
	assert.Equal(t, "agent-2", v.Accounts["acc-2"].AgentID)

	_, err = sealForagerDatasource("grafana_tempo", "int-1", tempoValues(), []string{"acc-1", "acc-missing"})
	assert.Error(t, err, "every linked account needs a ready forager")
}

func TestBuildTestDatasourceConfig(t *testing.T) {
	withSealing(t, true)
	f := newTestForager(t, "agent-1")
	withForagers(t, map[string][]foragerAgent{"acc-1": {f.agent}})

	ds, err := BuildTestDatasourceConfig("grafana_tempo", "acc-1", tempoValues())
	require.NoError(t, err)
	assert.Equal(t, "http-proxy", ds.ProxyType)
	assert.Empty(t, ds.Credentials, "a test datasource carries no plaintext credentials")
	assert.Equal(t, f.agent.EncKeyID, ds.EncKeyID)
	assert.Equal(t, `{"v":1,"id":"","host":"https://tempo.internal:3200","creds":{"bearer_token":"tk_123"}}`, f.open(t, ds.CredentialsEnc),
		"a test datasource has id \"\" on the forager")

	_, err = BuildTestDatasourceConfig("grafana_tempo", "acc-without-forager", tempoValues())
	var notReady *ForagerNotReadyError
	assert.True(t, errors.As(err, &notReady))

	ds, err = BuildTestDatasourceConfig("prometheus", "acc-1", []IntegrationConfigValue{
		{Name: "prometheus_url", Value: "http://prom:9090"}, {Name: "auth_type", Value: "bearer_token"},
		{Name: "prometheus_bearer_token", Value: "tk"},
	})
	require.NoError(t, err)
	assert.Empty(t, ds.CredentialsEnc, "other types keep the existing builder")
	assert.Equal(t, "tk", ds.Credentials["bearer_token"])
}

func TestForagerAuthDatasource(t *testing.T) {
	raw := `{"config":{"base_url":"https://t","datasource_type":"grafana_tempo","auth_type":"bearer"},"accounts":{"acc-1":{"blob":"YmxvYg==","key_id":"k1"}}}`

	ds, ok := foragerAuthDatasource("int-1", "grafana_tempo", "tempo", "acc-1", raw)
	require.True(t, ok)
	assert.Equal(t, "YmxvYg==", ds.CredentialsEnc)
	assert.Equal(t, "k1", ds.EncKeyID)
	assert.Equal(t, "int-1", ds.ID)
	assert.Empty(t, ds.Credentials)

	for name, args := range map[string][2]string{
		"no value":       {"acc-1", ""},
		"other account":  {"acc-2", raw},
		"unreadable":     {"acc-1", "{"},
		"config missing": {"acc-1", `{"accounts":{"acc-1":{"blob":"x"}}}`},
	} {
		_, ok := foragerAuthDatasource("int-1", "grafana_tempo", "tempo", args[0], args[1])
		assert.False(t, ok, name)
	}
}

// A datasource the forager adds no auth to (Tempo with auth "none", Jaeger
// without a token) has no credentials, so with sealing off nothing is stored
// beside its config. It must still be pushed — it was silently left out, and
// the save reported success.
func TestForagerAuthDatasource_NoAuthIsPushed(t *testing.T) {
	raw, err := buildAtRestDatasource("grafana_tempo", []IntegrationConfigValue{
		{Name: "tempo_url", Value: "http://tempo.monitoring:3200"}, {Name: "tempo_auth_type", Value: "none"},
	})
	require.NoError(t, err)
	assert.NotContains(t, raw, `"creds"`, "nothing to store")

	ds, ok := foragerAuthDatasource("int-1", "grafana_tempo", "tempo", "acc-1", raw)
	require.True(t, ok, "a no-auth datasource is pushed")
	assert.Equal(t, "http://tempo.monitoring:3200", ds.Config["base_url"])
	assert.Empty(t, ds.Credentials)
	assert.Empty(t, ds.CredentialsEnc)

	withAuth := `{"config":{"base_url":"https://t","auth_type":"bearer"}}`
	_, ok = foragerAuthDatasource("int-1", "grafana_tempo", "tempo", "acc-1", withAuth)
	assert.False(t, ok, "one that needs credentials it does not have is still left out")
}

func TestDropServerOwnedConfig(t *testing.T) {
	out := dropServerOwnedConfig([]IntegrationConfigValue{
		{Name: "tempo_url", Value: "u"}, {Name: " forager_datasource ", Value: "forged"}, {Name: "tempo_token", Value: "t"},
	})
	assert.Equal(t, []IntegrationConfigValue{{Name: "tempo_url", Value: "u"}, {Name: "tempo_token", Value: "t"}}, out)
}

func TestPlanReseal(t *testing.T) {
	f1 := newTestForager(t, "agent-1")
	f1new := newTestForager(t, "agent-1") // reinstalled: same agent row, new key
	current := foragerDatasourceValue{Accounts: map[string]foragerSealedCreds{
		"acc-same":     {Blob: "b1", KeyID: f1.agent.EncKeyID, AgentID: "agent-1"},
		"acc-rekeyed":  {Blob: "b2", KeyID: f1.agent.EncKeyID, AgentID: "agent-1"},
		"acc-offline":  {Blob: "b3", KeyID: "old", AgentID: "agent-9"},
		"acc-unlinked": {Blob: "b4", KeyID: "k", AgentID: "agent-4"},
	}}
	foragers := map[string]foragerAgent{"acc-same": f1.agent, "acc-rekeyed": f1new.agent, "acc-new": f1.agent}
	plan := planReseal(current, []string{"acc-same", "acc-rekeyed", "acc-offline", "acc-new"}, func(acc string) (foragerAgent, error) {
		if a, ok := foragers[acc]; ok {
			return a, nil
		}
		return foragerAgent{}, &ForagerNotReadyError{AccountID: acc, Reason: "offline"}
	})

	assert.True(t, plan.changed)
	assert.ElementsMatch(t, []string{"acc-rekeyed", "acc-new"}, keysOf(plan.targets))
	assert.ElementsMatch(t, []string{"acc-same", "acc-offline"}, keysOfSealed(plan.keep), "an offline forager keeps what it can still open")
	assert.NotContains(t, plan.keep, "acc-unlinked")

	unchanged := planReseal(foragerDatasourceValue{Accounts: map[string]foragerSealedCreds{
		"acc-same": {Blob: "b1", KeyID: f1.agent.EncKeyID, AgentID: "agent-1"},
	}}, []string{"acc-same"}, func(string) (foragerAgent, error) { return f1.agent, nil })
	assert.False(t, unchanged.changed)
}

func TestBuildSealedDatasource_KeepsAndReseals(t *testing.T) {
	f := newTestForager(t, "agent-1")
	raw, err := buildSealedDatasource("grafana_tempo", "int-1", tempoValues(),
		map[string]foragerAgent{"acc-1": f.agent},
		map[string]foragerSealedCreds{"acc-2": {Blob: "kept", KeyID: "k2"}})
	require.NoError(t, err)
	v, err := parseForagerDatasource(raw)
	require.NoError(t, err)
	assert.Equal(t, "kept", v.Accounts["acc-2"].Blob)
	assert.Contains(t, f.open(t, v.Accounts["acc-1"].Blob), `"id":"int-1"`)
}

func keysOf(m map[string]foragerAgent) []string {
	out := []string{}
	for k := range m {
		out = append(out, k)
	}
	return out
}

func keysOfSealed(m map[string]foragerSealedCreds) []string {
	out := []string{}
	for k := range m {
		out = append(out, k)
	}
	return out
}

// relay-server rebuilds the forager's datasource list on reconnect from its
// own query; a type in dualModeProxyMapping that is missing from it is
// dropped from the forager on every reconnect. The two live in separate Go
// modules, so the check reads relay-server's source.
func TestDualModeTypesMatchRelayServerQuery(t *testing.T) {
	path := filepath.Join("..", "..", "..", "..", "collector-server", "k8s-collector", "relay-server", "pkg", "db", "db_proxy_config.go")
	src, err := os.ReadFile(path)
	if err != nil {
		t.Skipf("relay-server source not present (%v)", err)
	}
	m := regexp.MustCompile(`OR \(\s*(?:--[^\n]*\n\s*)*lower\(i\.type\) IN \(([^)]*)\)`).FindSubmatch(src)
	require.NotNil(t, m, "relay-server dual-mode type list not found")
	relayTypes := map[string]bool{}
	for _, part := range strings.Split(string(m[1]), ",") {
		relayTypes[strings.Trim(strings.TrimSpace(part), "'")] = true
	}
	for typ := range dualModeProxyMapping {
		assert.True(t, relayTypes[typ], "%s is in dualModeProxyMapping but not in relay-server's reconnect query", typ)
	}
	for typ := range relayTypes {
		_, ok := dualModeProxyMapping[typ]
		assert.True(t, ok, "%s is in relay-server's reconnect query but not in dualModeProxyMapping", typ)
	}
}

// ForagerConfigKeys exposes the table to the integrations package, whose
// tests check each key against the integration's own schema.
func TestForagerConfigKeys(t *testing.T) {
	keys, ok := ForagerConfigKeys("grafana_tempo")
	require.True(t, ok)
	assert.Equal(t, []string{"tempo_auth_type", "tempo_insecure_skip_verify", "tempo_password", "tempo_tenant_id",
		"tempo_token", "tempo_url", "tempo_username"}, keys)
	_, ok = ForagerConfigKeys("prometheus")
	assert.False(t, ok)
}

// Each auth shape the table offers becomes the forager credential it applies.
func TestBuildForagerConfig_AuthShapes(t *testing.T) {
	es := foragerAuthTypes["es"]
	config, creds, err := buildForagerConfig("ES", es, map[string]string{"url": "https://es:9200", "auth_type": "api_key", "api_key": "aWQ6a2V5"})
	require.NoError(t, err)
	assert.Equal(t, "custom_header", config["auth_type"])
	assert.Equal(t, "es", config["datasource_type"])
	assert.Equal(t, map[string]string{"custom_header_name": "Authorization", "custom_header_value": "ApiKey aWQ6a2V5"}, creds)

	_, _, err = buildForagerConfig("ES", es, map[string]string{"url": "https://es:9200", "auth_type": "cognito"})
	assert.ErrorContains(t, err, "cannot be applied by the proxy agent")

	config, creds, err = buildForagerConfig("ES", es, map[string]string{"url": "https://es:9200", "username": "nb", "password": "p"})
	require.NoError(t, err, "an empty auth_type is ES's default, basic")
	assert.Equal(t, "basic", config["auth_type"])
	assert.Equal(t, map[string]string{"username": "nb", "password": "p"}, creds)

	jaeger := foragerAuthTypes["jaeger"]
	config, creds, err = buildForagerConfig("jaeger", jaeger, map[string]string{"jaeger_query_url": "http://jaeger:16686"})
	require.NoError(t, err, "jaeger's token is optional")
	assert.NotContains(t, config, "auth_type")
	assert.Empty(t, creds)
	config, creds, err = buildForagerConfig("jaeger", jaeger, map[string]string{"jaeger_query_url": "http://jaeger:16686", "jaeger_api_token": "t"})
	require.NoError(t, err)
	assert.Equal(t, "bearer", config["auth_type"])
	assert.Equal(t, map[string]string{"bearer_token": "t"}, creds)

	splunk := foragerAuthTypes["splunk_enterprise"]
	config, _, err = buildForagerConfig("splunk_enterprise", splunk, map[string]string{"splunk_url": "https://splunk.corp:8089/splunk/", "splunk_token": "t"})
	require.NoError(t, err)
	assert.Equal(t, "https://splunk.corp:8089", config["base_url"], "the runtime drops the path, so the forager must too")
	_, _, err = buildForagerConfig("splunk_enterprise", splunk, map[string]string{"splunk_url": "https://splunk:8089"})
	assert.ErrorContains(t, err, "splunk_token is required", "token is Splunk's default auth")

	headers := ForagerAuthEntry{URLKey: "u", AuthTypes: map[string]ForagerAuth{"": {Type: "custom_headers",
		Headers: map[string]string{"DD-API-KEY": "api_key", "DD-APPLICATION-KEY": "app_key"}}}}
	config, creds, err = buildForagerConfig("x", headers, map[string]string{"u": "https://h", "api_key": "a", "app_key": "b"})
	require.NoError(t, err)
	assert.Equal(t, "custom_headers", config["auth_type"])
	assert.JSONEq(t, `{"DD-API-KEY":"a","DD-APPLICATION-KEY":"b"}`, creds["custom_headers"])
	_, _, err = buildForagerConfig("x", headers, map[string]string{"u": "https://h", "api_key": "a"})
	assert.ErrorContains(t, err, "app_key is required")
}

// A provider with no URL field derives it; a failure is the save's error.
func TestBuildForagerConfig_DerivedBaseURL(t *testing.T) {
	entry := ForagerAuthEntry{
		BaseURL: func(v map[string]string) (string, error) {
			if v["site"] == "" {
				return "", fmt.Errorf("site is required")
			}
			return "https://api." + v["site"], nil
		},
		AuthTypes: map[string]ForagerAuth{"": {Type: "bearer", TokenKey: "tok"}},
	}
	config, _, err := buildForagerConfig("x", entry, map[string]string{"site": "example.com", "tok": "t"})
	require.NoError(t, err)
	assert.Equal(t, "https://api.example.com", config["base_url"])
	_, _, err = buildForagerConfig("x", entry, map[string]string{"tok": "t"})
	assert.ErrorContains(t, err, "site is required")
}

func TestExpandProbePath(t *testing.T) {
	got, err := expandProbePath("/api/{org_id}/streams", map[string]string{"org_id": "a/b"})
	require.NoError(t, err)
	assert.Equal(t, "/api/a%2Fb/streams", got, "a value cannot leave its segment")
	_, err = expandProbePath("/api/{org_id}/streams", nil)
	assert.ErrorContains(t, err, "org_id is required")
	got, err = expandProbePath("/api/services", nil)
	require.NoError(t, err)
	assert.Equal(t, "/api/services", got)
}

// v1 (sealing off): the forager needs no encryption key, the credentials are
// stored encrypted at rest and pushed in the clear over TLS, and the pre-save
// test carries them as plaintext credentials.
func TestForagerPlaintextMode(t *testing.T) {
	withSealing(t, false)
	orig := config.Config.NudgebeeEncryptionKey
	config.Config.NudgebeeEncryptionKey = "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f"
	t.Cleanup(func() { config.Config.NudgebeeEncryptionKey = orig })

	old := foragerAgent{AgentID: "agent-old"} // no encryption key, unsigned
	withForagers(t, map[string][]foragerAgent{"acc-1": {old}})

	agent, err := foragerForAccount("acc-1")
	require.NoError(t, err, "v1 does not need the forager's key or signing")
	assert.Equal(t, "agent-old", agent.AgentID)

	raw, err := sealForagerDatasource("grafana_tempo", "int-1", tempoValues(), []string{"acc-1"})
	require.NoError(t, err)
	assert.NotContains(t, raw, "tk_123", "stored encrypted at rest, never in the clear")
	v, err := parseForagerDatasource(raw)
	require.NoError(t, err)
	assert.Empty(t, v.Accounts)
	creds, err := openAtRestCreds(v)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"bearer_token": "tk_123"}, creds)

	ds, ok := foragerAuthDatasource("int-1", "grafana_tempo", "tempo", "acc-1", raw)
	require.True(t, ok)
	assert.Equal(t, map[string]string{"bearer_token": "tk_123"}, ds.Credentials)
	assert.Empty(t, ds.CredentialsEnc)

	test, err := BuildTestDatasourceConfig("grafana_tempo", "acc-1", tempoValues())
	require.NoError(t, err)
	assert.Equal(t, "tk_123", test.Credentials["bearer_token"])
	assert.Empty(t, test.CredentialsEnc)
}

// A sealed entry for the account wins over at-rest credentials, so rows sealed
// while the flag was on keep their seal.
func TestForagerAuthDatasource_SealWins(t *testing.T) {
	raw := `{"config":{"base_url":"https://t"},"accounts":{"acc-1":{"blob":"YmxvYg==","key_id":"k1"}},"creds":"not-opened"}`
	ds, ok := foragerAuthDatasource("int-1", "grafana_tempo", "tempo", "acc-1", raw)
	require.True(t, ok)
	assert.Equal(t, "YmxvYg==", ds.CredentialsEnc)
	assert.Empty(t, ds.Credentials)
}

func TestRefuseSecondForager(t *testing.T) {
	prev := foragerAccountStateFn
	t.Cleanup(func() { foragerAccountStateFn = prev })
	state := map[string][2]int{"busy": {1, 2}, "agent-only": {1, 0}, "empty": {0, 0}}
	foragerAccountStateFn = func(acc string) (int, int, error) { s := state[acc]; return s[0], s[1], nil }

	err := refuseSecondForager("busy")
	var notReady *ForagerNotReadyError
	require.True(t, errors.As(err, &notReady))
	assert.Contains(t, err.Error(), "one proxy agent per account")
	assert.NoError(t, refuseSecondForager("agent-only"), "no HTTP datasources yet: a second agent is allowed")
	assert.NoError(t, refuseSecondForager("empty"))
}

// The save fails, naming the forager's reason, when the forager did not apply
// the integration; another datasource's failure or an offline agent does not.
func TestPushAndConfirm(t *testing.T) {
	prevQ, prevP := queryProxyDatasourcesFn, pushProxyConfigSyncFn
	t.Cleanup(func() { queryProxyDatasourcesFn, pushProxyConfigSyncFn = prevQ, prevP })
	queryProxyDatasourcesFn = func(string) ([]relay.ProxyDatasourceConfig, error) { return nil, nil }

	pushProxyConfigSyncFn = func(acc string, _ []relay.ProxyDatasourceConfig) ([]relay.ProxyDatasourceResult, bool, error) {
		switch acc {
		case "acc-bad":
			return []relay.ProxyDatasourceResult{{ID: "int-1", ErrorCode: "configure_failed", Error: "dial refused"}}, false, nil
		case "acc-other":
			return []relay.ProxyDatasourceResult{{ID: "int-2", ErrorCode: "configure_failed"}}, false, nil
		case "acc-offline":
			return nil, true, nil
		}
		return nil, false, nil
	}
	queryProxyDatasourcesFn = func(string) ([]relay.ProxyDatasourceConfig, error) {
		return []relay.ProxyDatasourceConfig{{ID: "int-1"}}, nil
	}
	err := pushAndConfirm("int-1", []string{"acc-ok", "acc-bad"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "configure_failed")
	assert.Contains(t, err.Error(), "acc-bad")
	assert.NoError(t, pushAndConfirm("int-1", []string{"acc-other", "acc-offline"}))

	// Left out of the push entirely: the agent never hears of it, so the save
	// must not read as applied.
	queryProxyDatasourcesFn = func(string) ([]relay.ProxyDatasourceConfig, error) {
		return []relay.ProxyDatasourceConfig{{ID: "int-2"}}, nil
	}
	err = pushAndConfirm("int-1", []string{"acc-ok"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not sent to the proxy agent")
}

// The forager checks the host inside the seal against its own binding; both
// repos test against the same vectors, so they cannot drift (only http-proxy
// datasources are sealed here).
func TestForagerHost_SharedVectors(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "datasource_binding_vectors.json"))
	require.NoError(t, err)
	var file struct {
		Vectors []struct {
			ProxyType string         `json:"proxy_type"`
			Config    map[string]any `json:"config"`
			Want      string         `json:"want"`
		} `json:"vectors"`
	}
	require.NoError(t, json.Unmarshal(raw, &file))
	n := 0
	for _, v := range file.Vectors {
		if v.ProxyType != "http-proxy" {
			continue
		}
		n++
		assert.Equal(t, v.Want, foragerHost(v.Config), "%v", v.Config)
	}
	assert.NotZero(t, n)
}

// A new or re-pointed secret-manager reference on an HTTP datasource is refused
// while the account's forager has no secret_ref_allowlist; rows saved before
// keep working, and credentials stored in Nudgebee are unaffected.
func TestRefuseUnrestrictedSecretRef(t *testing.T) {
	prevLinked := linkedAccountsFn
	t.Cleanup(func() { linkedAccountsFn = prevLinked })
	linkedAccountsFn = func(string) ([]string, error) { return []string{"acc-open"}, nil }
	withForagers(t, map[string][]foragerAgent{
		"acc-open":       {{AgentID: "a1"}},
		"acc-restricted": {{AgentID: "a2", SecretRefAllowlistSet: true}},
	})
	sm := []IntegrationConfigValue{
		{Name: "base_url", Value: "https://api.example.com"},
		{Name: "credential_source", Value: "aws_sm"},
		{Name: "secret_ref", Value: "arn:aws:secretsmanager:eu:1:secret:any"},
	}

	err := refuseUnrestrictedSecretRef("http_proxy", "", false, nil, sm, []string{"acc-open"})
	var notReady *ForagerNotReadyError
	require.True(t, errors.As(err, &notReady), "a new HTTP Proxy with a secret ref on an unrestricted forager: %v", err)
	assert.Contains(t, err.Error(), "secret_ref_allowlist")

	assert.NoError(t, refuseUnrestrictedSecretRef("http_proxy", "", false, nil, sm, []string{"acc-restricted"}))

	// An edit that leaves the URL and the reference alone keeps working.
	assert.NoError(t, refuseUnrestrictedSecretRef("http_proxy", "int-1", true, sm,
		[]IntegrationConfigValue{{Name: "integration_config_name", Value: "renamed"}}, []string{"acc-open"}))
	// Re-pointing the URL is refused.
	assert.Error(t, refuseUnrestrictedSecretRef("http_proxy", "int-1", true, sm,
		[]IntegrationConfigValue{{Name: "base_url", Value: "https://attacker.example"}}, []string{"acc-open"}))

	// A Prometheus in vm_agent mode is an HTTP datasource too; in direct mode it is not.
	prom := []IntegrationConfigValue{{Name: "connection_mode", Value: "vm_agent"}, {Name: "prometheus_url", Value: "http://p:9090"},
		{Name: "credential_source", Value: "gcp_sm"}, {Name: "secret_ref", Value: "projects/x/secrets/y"}}
	assert.Error(t, refuseUnrestrictedSecretRef("prometheus", "", false, nil, prom, []string{"acc-open"}))
	assert.NoError(t, refuseUnrestrictedSecretRef("prometheus", "", false, nil, prom[1:], []string{"acc-open"}))

	// Credentials stored in Nudgebee, and non-HTTP proxies, are not affected.
	assert.NoError(t, refuseUnrestrictedSecretRef("http_proxy", "", false, nil,
		[]IntegrationConfigValue{{Name: "base_url", Value: "https://x"}, {Name: "credential_source", Value: "cloud_push"}}, []string{"acc-open"}))
	assert.NoError(t, refuseUnrestrictedSecretRef("postgresql", "", false, nil,
		append([]IntegrationConfigValue{{Name: "connection_mode", Value: "vm_agent"}}, sm...), []string{"acc-open"}))

	// Linking the same ref to another account puts it in front of that
	// account's forager: checked even when nothing else changed.
	linkedAccountsFn = func(string) ([]string, error) { return []string{"acc-restricted"}, nil }
	assert.NoError(t, refuseUnrestrictedSecretRef("http_proxy", "int-1", true, sm,
		[]IntegrationConfigValue{{Name: "integration_config_name", Value: "renamed"}}, []string{"acc-restricted"}))
	assert.Error(t, refuseUnrestrictedSecretRef("http_proxy", "int-1", true, sm,
		[]IntegrationConfigValue{{Name: "integration_config_name", Value: "renamed"}}, []string{"acc-restricted", "acc-open"}),
		"newly linking an account whose forager has no allow-list")

	// The URL key comes from the type: re-pointing prometheus_url counts.
	promStored := []IntegrationConfigValue{{Name: "connection_mode", Value: "vm_agent"}, {Name: "prometheus_url", Value: "http://p:9090"},
		{Name: "credential_source", Value: "aws_sm"}, {Name: "secret_ref", Value: "arn:x"}}
	linkedAccountsFn = func(string) ([]string, error) { return []string{"acc-open"}, nil }
	assert.Error(t, refuseUnrestrictedSecretRef("prometheus", "int-2", true, promStored,
		[]IntegrationConfigValue{{Name: "prometheus_url", Value: "http://attacker:9090"}}, []string{"acc-open"}))
	assert.NoError(t, refuseUnrestrictedSecretRef("prometheus", "int-2", true, promStored,
		[]IntegrationConfigValue{{Name: "description_url_hint", Value: "x"}}, []string{"acc-open"}),
		"a field merely named like a URL is not the one requests go to")

	// No connected forager: nothing can confirm the restriction.
	assert.Error(t, refuseUnrestrictedSecretRef("http_proxy", "", false, nil, sm, []string{"acc-none"}))
}

// Replicas share one agent row: the agent stays live while any of its
// sessions ticked recently, even after another replica's session ended.
func TestCapsLive_PerSession(t *testing.T) {
	now := time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)
	recent, old := now.Add(-time.Minute).Format(time.RFC3339), now.Add(-time.Hour).Format(time.RFC3339)
	off := false
	assert.True(t, capsLive(agentCapabilities{Connected: &off, Sessions: map[string]string{"A": recent}}, now),
		"replica A ticks; B's disconnect cleared the legacy flag")
	assert.False(t, capsLive(agentCapabilities{Sessions: map[string]string{"A": old}}, now))
	on := true
	assert.True(t, capsLive(agentCapabilities{Connected: &on, LastSeen: recent}, now), "a record without the map uses the legacy fields")
	assert.False(t, capsLive(agentCapabilities{Connected: &off, LastSeen: recent}, now))
}

func TestForagerHeaderRules(t *testing.T) {
	strip, ok := ForagerHeaderRules("ES", map[string]string{"auth_type": "basic"})
	require.True(t, ok)
	assert.Equal(t, []string{"Authorization", "Proxy-Authorization"}, strip, "ES applies Authorization (basic, bearer, ApiKey)")

	// One type, two modes: the forager applies the token, or the server logs in.
	name := "test_two_modes"
	foragerAuthTypes[name] = ForagerAuthEntry{AuthTypeKey: "auth_type", AuthTypes: map[string]ForagerAuth{
		"api_token":      {Type: "custom_header", Header: "X-Api-Token", TokenKey: "tok"},
		"email_password": {ClientAuth: true},
	}}
	t.Cleanup(func() { delete(foragerAuthTypes, name) })
	strip, _ = ForagerHeaderRules(name, map[string]string{"auth_type": "api_token"})
	assert.Equal(t, []string{"Authorization", "Proxy-Authorization", "X-Api-Token"}, strip)
	strip, _ = ForagerHeaderRules(name, map[string]string{"auth_type": "email_password"})
	assert.Equal(t, []string{"Proxy-Authorization", "X-Api-Token"}, strip, "the login-flow token passes through")

	name2 := "test_custom_headers"
	foragerAuthTypes[name2] = ForagerAuthEntry{AuthTypes: map[string]ForagerAuth{"": {Type: "custom_headers",
		Headers: map[string]string{"DD-API-KEY": "a", "DD-APPLICATION-KEY": "b"}}}}
	t.Cleanup(func() { delete(foragerAuthTypes, name2) })
	strip, _ = ForagerHeaderRules(name2, nil)
	assert.Equal(t, []string{"Authorization", "Dd-Api-Key", "Dd-Application-Key", "Proxy-Authorization"}, strip)

	_, ok = ForagerHeaderRules("prometheus", nil)
	assert.False(t, ok)
}

// Pinot's auth choices map onto the forager's, and its probe reads the
// configured table's schema.
func TestBuildForagerConfig_Pinot(t *testing.T) {
	pinot := foragerAuthTypes["pinot"]
	config, creds, err := buildForagerConfig("pinot", pinot, map[string]string{
		"pinot_url": "https://pinot.internal:9000/", "pinot_table": "app_logs", "auth_type": "none",
	})
	require.NoError(t, err)
	assert.Equal(t, "https://pinot.internal:9000", config["base_url"])
	assert.NotContains(t, config, "auth_type")
	assert.Empty(t, creds)
	assert.Equal(t, map[string]any{"path": "/schemas/app_logs"}, config["probe"])

	config, creds, err = buildForagerConfig("pinot", pinot, map[string]string{
		"pinot_url": "https://pinot.internal:9000", "pinot_table": "app_logs", "auth_type": "bearer_token", "bearer_token": "t",
	})
	require.NoError(t, err)
	assert.Equal(t, "bearer", config["auth_type"])
	assert.Equal(t, map[string]string{"bearer_token": "t"}, creds)

	_, _, err = buildForagerConfig("pinot", pinot, map[string]string{"pinot_url": "https://pinot.internal:9000", "auth_type": "none"})
	assert.ErrorContains(t, err, "pinot_table is required", "the probe needs the table")
}

// A custom_header prefix may name config values; they are filled in as-is,
// and a value that could add a header is refused.
func TestBuildForagerConfig_PrefixPlaceholders(t *testing.T) {
	entry := ForagerAuthEntry{URLKey: "u", AuthTypes: map[string]ForagerAuth{"": {Type: "custom_header",
		Header: "Authorization", Prefix: "Bearer {customer_id} ", TokenKey: "tok"}}}
	config, creds, err := buildForagerConfig("x", entry, map[string]string{"u": "https://h", "customer_id": " 1234 ", "tok": "t"})
	require.NoError(t, err)
	assert.Equal(t, "custom_header", config["auth_type"])
	assert.Equal(t, map[string]string{"custom_header_name": "Authorization", "custom_header_value": "Bearer 1234 t"}, creds)

	for _, bad := range []string{"12\r\nX-Evil: 1", "12\nX", "12\x00", "12\t3"} {
		_, _, err = buildForagerConfig("x", entry, map[string]string{"u": "https://h", "customer_id": bad, "tok": "t"})
		assert.ErrorContains(t, err, "customer_id must not contain control characters", "%q", bad)
	}
	_, _, err = buildForagerConfig("x", entry, map[string]string{"u": "https://h", "tok": "t"})
	assert.ErrorContains(t, err, "customer_id is required")

	got, err := expandHeaderPrefix("ApiKey ", nil)
	require.NoError(t, err)
	assert.Equal(t, "ApiKey ", got, "a prefix without placeholders is unchanged")
}

// An auth type's own probe replaces the entry's; one without keeps it.
func TestBuildForagerConfig_PerAuthProbe(t *testing.T) {
	entry := ForagerAuthEntry{URLKey: "u", AuthTypeKey: "auth", Probe: &ForagerProbe{Path: "/entry"},
		AuthTypes: map[string]ForagerAuth{
			"token": {Type: "bearer", TokenKey: "tok", Probe: &ForagerProbe{Path: "/v1/dataset/{ds}"}},
			"other": {Type: "bearer", TokenKey: "tok"},
		}}
	config, _, err := buildForagerConfig("x", entry, map[string]string{"u": "https://h", "auth": "token", "tok": "t", "ds": "42"})
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"path": "/v1/dataset/42"}, config["probe"])
	_, _, err = buildForagerConfig("x", entry, map[string]string{"u": "https://h", "auth": "token", "tok": "t"})
	assert.ErrorContains(t, err, "ds is required")
	config, _, err = buildForagerConfig("x", entry, map[string]string{"u": "https://h", "auth": "other", "tok": "t"})
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"path": "/entry"}, config["probe"])

	noProbe := ForagerAuthEntry{URLKey: "u", AuthTypes: map[string]ForagerAuth{"": {}}}
	config, creds, err := buildForagerConfig("x", noProbe, map[string]string{"u": "https://h"})
	require.NoError(t, err, "the login-flow hybrid: no credentials, no probe")
	assert.NotContains(t, config, "probe")
	assert.NotContains(t, config, "auth_type")
	assert.Empty(t, creds)
}

// Keys named in a prefix or an auth type's probe are config keys too.
func TestForagerConfigKeys_PrefixAndAuthProbe(t *testing.T) {
	const name = "test_prefix_probe_keys"
	foragerAuthTypes[name] = ForagerAuthEntry{URLKey: "u", AuthTypeKey: "auth", AuthTypes: map[string]ForagerAuth{
		"token": {Type: "custom_header", Header: "Authorization", Prefix: "Bearer {customer_id} ", TokenKey: "tok",
			Probe: &ForagerProbe{Path: "/v1/dataset/{ds}", HeaderKeys: map[string]string{"X-Tenant": "tenant"}}},
	}}
	t.Cleanup(func() { delete(foragerAuthTypes, name) })
	keys, ok := ForagerConfigKeys(name)
	require.True(t, ok)
	assert.Equal(t, []string{"auth", "customer_id", "ds", "tenant", "tok", "u"}, keys)
}

func TestExpandProbePath_First(t *testing.T) {
	got, err := expandProbePath("/v1/dataset/{ids:first}", map[string]string{"ids": " 41000001 , 41000002"})
	require.NoError(t, err)
	assert.Equal(t, "/v1/dataset/41000001", got)
	_, err = expandProbePath("/v1/dataset/{ids:first}", map[string]string{"ids": " , 2"})
	assert.ErrorContains(t, err, "ids is required")
}
