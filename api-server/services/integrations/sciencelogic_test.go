package integrations

import (
	"context"
	"encoding/base64"
	"strconv"
	"strings"
	"testing"
	"time"

	"nudgebee/services/integrations/core"
	"nudgebee/services/integrations/sl1client"
	"nudgebee/services/security"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func sl1Values(kv ...string) []core.IntegrationConfigValue {
	out := []core.IntegrationConfigValue{}
	for i := 0; i+1 < len(kv); i += 2 {
		out = append(out, core.IntegrationConfigValue{Name: kv[i], Value: kv[i+1]})
	}
	return out
}

func stubSL1Probe(t *testing.T, err error) *int {
	t.Helper()
	calls := 0
	orig, origTimer := probeSL1, sl1ProbeTimer
	probeSL1 = func(context.Context, sl1client.Config) error { calls++; return err }
	now := time.Unix(1_800_000_000, 0)
	sl1ProbeTimer = func() time.Time { return now }
	sl1ProbeMu.Lock()
	sl1ProbeOK = map[string]time.Time{}
	sl1ProbeMu.Unlock()
	t.Cleanup(func() { probeSL1, sl1ProbeTimer = orig, origTimer })
	return &calls
}

func TestScienceLogicValidateConfig_RequiredFields(t *testing.T) {
	stubSL1Probe(t, nil)
	errs := ScienceLogic{}.ValidateConfig(nil, sl1Values(SL1URLKey, "https://sl1.example.com"), "")
	assert.Len(t, errs, 2, "basic auth needs username and password")

	errs = ScienceLogic{}.ValidateConfig(nil, sl1Values(SL1URLKey, "https://sl1.example.com", SL1AuthTypeKey, "api_key"), "")
	assert.Len(t, errs, 1, "api_key auth needs the key")

	errs = ScienceLogic{}.ValidateConfig(nil, sl1Values(SL1URLKey, "sl1.example.com", SL1UsernameKey, "u", SL1PasswordKey, "p"), "")
	assert.Len(t, errs, 1, "a URL without scheme is rejected")

	errs = ScienceLogic{}.ValidateConfig(nil, sl1Values(SL1URLKey, "https://sl1.example.com", SL1AuthTypeKey, "kerberos"), "")
	assert.NotEmpty(t, errs)
}

func TestScienceLogicValidateConfig_ForagerModeSkipsEgressAndProbe(t *testing.T) {
	calls := stubSL1Probe(t, nil)
	cfg := sl1Values(SL1URLKey, "https://10.1.2.3", SL1ConnectionModeKey, SL1ConnectionModeVMAgent,
		SL1UsernameKey, "u", SL1PasswordKey, "p", SL1OwnerAccountKey, acctOwner)
	assert.Empty(t, ScienceLogic{}.ValidateConfig(nil, cfg, ""))
	assert.NoError(t, ScienceLogic{}.TestConnection(nil, cfg, ""))
	assert.Equal(t, 0, *calls)
}

// Save runs ValidateConfig once per linked account; none of them may wait on SL1.
func TestScienceLogicValidateConfig_NeverProbes(t *testing.T) {
	calls := stubSL1Probe(t, &sl1client.HTTPError{Status: 401, Msg: "SL1 rejected the credentials (401)."})
	cfg := sl1Values(SL1URLKey, "https://sl1.example.com", SL1UsernameKey, "u", SL1PasswordKey, "bad")
	assert.Empty(t, ScienceLogic{}.ValidateConfig(nil, cfg, "acct"))
	assert.Equal(t, 0, *calls)
}

func TestScienceLogicTestConnection_ProbeOncePerConfig(t *testing.T) {
	calls := stubSL1Probe(t, nil)
	cfg := sl1Values(SL1URLKey, "https://sl1.example.com", SL1UsernameKey, "u", SL1PasswordKey, "p")
	for i := 0; i < 3; i++ {
		assert.NoError(t, ScienceLogic{}.TestConnection(nil, cfg, "acct"))
	}
	assert.Equal(t, 1, *calls)

	other := sl1Values(SL1URLKey, "https://sl1.example.com", SL1UsernameKey, "u", SL1PasswordKey, "changed")
	assert.NoError(t, ScienceLogic{}.TestConnection(nil, other, "acct"))
	assert.Equal(t, 2, *calls, "a different credential is probed again")
}

func TestScienceLogicTestConnection_ProbeFailureIsNotCached(t *testing.T) {
	calls := stubSL1Probe(t, &sl1client.HTTPError{Status: 401, Msg: "SL1 rejected the credentials (401)."})
	cfg := sl1Values(SL1URLKey, "https://sl1.example.com", SL1UsernameKey, "u", SL1PasswordKey, "bad")
	err := ScienceLogic{}.TestConnection(nil, cfg, "")
	assert.ErrorContains(t, err, "401")
	assert.Error(t, ScienceLogic{}.TestConnection(nil, cfg, ""))
	assert.Equal(t, 2, *calls)
}

func TestScienceLogicIsTestable(t *testing.T) {
	var integration core.Integration = ScienceLogic{}
	_, ok := integration.(core.TestableIntegration)
	assert.True(t, ok, "without TestConnection the integration diagnosis reports SL1 as not testable")
}

// SL1 is a metrics provider with the usual default checkbox: shown in the form and
// off unless an admin ticks it.
func TestScienceLogicDefaultFlagIsTheStandardCheckbox(t *testing.T) {
	prop, ok := ScienceLogic{}.ConfigSchema().Properties[core.DefaultMetricsProvider]
	assert.True(t, ok)
	assert.False(t, prop.Hidden)
	assert.Equal(t, false, prop.Default)
	assert.Equal(t, core.IntegrationCategoryMetrics, ScienceLogic{}.Category())
}

// The forager mode is not offered until it has been tested end to end.
func TestScienceLogicOffersOnlyDirectConnection(t *testing.T) {
	prop := ScienceLogic{}.ConfigSchema().Properties[SL1ConnectionModeKey]
	assert.Equal(t, []any{SL1ConnectionModeDirect}, prop.Enum)
	assert.Equal(t, SL1ConnectionModeDirect, prop.Default)
}

const (
	acctOwner = "11111111-1111-1111-1111-111111111111"
	acctA     = "22222222-2222-2222-2222-222222222222"
	acctB     = "33333333-3333-3333-3333-333333333333"
	acctOut   = "44444444-4444-4444-4444-444444444444"
)

func TestParseSL1OrgMapping(t *testing.T) {
	entries, err := ParseSL1OrgMapping(`[{"account_id":"` + acctA + `","organization_ids":[" 4 ","9"]}]`)
	assert.NoError(t, err)
	assert.Equal(t, []SL1OrgEntry{{AccountID: acctA, OrganizationIDs: []string{"4", "9"}}}, entries)

	entries, err = ParseSL1OrgMapping("  ")
	assert.NoError(t, err)
	assert.Empty(t, entries)

	tooMany := make([]string, sl1MaxOrgsPerAccount+1)
	for i := range tooMany {
		tooMany[i] = `"1"`
	}
	for name, raw := range map[string]string{
		"not json":        `{`,
		"not a list":      `{"account_id":"` + acctA + `"}`,
		"bad account":     `[{"account_id":"acc-1","organization_ids":["4"]}]`,
		"duplicate":       `[{"account_id":"` + acctA + `","organization_ids":["4"]},{"account_id":"` + acctA + `","organization_ids":["9"]}]`,
		"no orgs":         `[{"account_id":"` + acctA + `","organization_ids":[]}]`,
		"non-numeric org": `[{"account_id":"` + acctA + `","organization_ids":["4 OR 1"]}]`,
		"too many orgs":   `[{"account_id":"` + acctA + `","organization_ids":[` + strings.Join(tooMany, ",") + `]}]`,
		"bad cluster":     `[{"account_id":"` + acctA + `","organization_ids":["4"],"cluster_device_id":"424 OR 1"}]`,
	} {
		_, err := ParseSL1OrgMapping(raw)
		assert.Error(t, err, name)
	}
}

func TestParseSL1OrgMapping_ClusterDevice(t *testing.T) {
	entries, err := ParseSL1OrgMapping(`[{"account_id":"` + acctA + `","organization_ids":["4"],"cluster_device_id":" 424 "},` +
		`{"account_id":"` + acctOwner + `","cluster_device_id":"500"}]`)
	assert.NoError(t, err, "an entry may name only a cluster: the service provider account's")
	assert.Equal(t, []SL1OrgEntry{
		{AccountID: acctA, OrganizationIDs: []string{"4"}, ClusterDeviceID: "424"},
		{AccountID: acctOwner, ClusterDeviceID: "500"},
	}, entries)
}

func TestScienceLogicValidateConfig_ClusterOnlyEntryIsTheOwners(t *testing.T) {
	stubSL1Probe(t, nil)
	values := func(mapping string) []core.IntegrationConfigValue {
		return sl1Values(SL1URLKey, "https://sl1.example.com", SL1UsernameKey, "u", SL1PasswordKey, "p",
			SL1OwnerAccountKey, acctOwner, SL1OrgMappingKey, mapping)
	}
	assert.Empty(t, ScienceLogic{}.ValidateConfig(nil, values(`[{"account_id":"`+acctOwner+`","cluster_device_id":"424"}]`), ""))
	errs := ScienceLogic{}.ValidateConfig(nil, values(`[{"account_id":"`+acctA+`","cluster_device_id":"424"}]`), "")
	if assert.Len(t, errs, 1) {
		assert.Contains(t, errs[0].Error(), "only the service provider account")
	}
}

func TestGetSL1ConfigForAccount_BrokenMappingFailsForTheOwnerToo(t *testing.T) {
	stubSL1Tenant(t, sl1TenantValues(SL1OwnerAccountKey, acctOwner, SL1OrgMappingKey, `{`), acctOwner)
	_, _, err := GetSL1ConfigForAccount(nil, acctOwner)
	assert.ErrorContains(t, err, SL1OrgMappingKey, "a broken mapping is reported, not read as no cluster")
}

func TestGetSL1ConfigForAccount_ClusterDevice(t *testing.T) {
	mapping := `[{"account_id":"` + acctA + `","organization_ids":["4"],"cluster_device_id":"424"},` +
		`{"account_id":"` + acctOwner + `","cluster_device_id":"500"},{"account_id":"` + acctB + `","cluster_device_id":"600"}]`
	stubSL1Tenant(t, sl1TenantValues(SL1OwnerAccountKey, acctOwner, SL1OrgMappingKey, mapping), acctOwner, acctA, acctB)

	_, scope, err := GetSL1ConfigForAccount(nil, acctA)
	assert.NoError(t, err)
	assert.Equal(t, SL1Scope{IntegrationID: "sl1-int", OrgIDs: []string{"4"}, ClusterDeviceID: "424"}, scope)

	_, scope, err = GetSL1ConfigForAccount(nil, acctOwner)
	assert.NoError(t, err)
	assert.Equal(t, SL1Scope{IntegrationID: "sl1-int", All: true, ClusterDeviceID: "500"}, scope)

	_, _, err = GetSL1ConfigForAccount(nil, acctB)
	assert.ErrorIs(t, err, ErrSL1NoOrganizations, "a cluster without organizations gives a customer account nothing")
}

func TestScienceLogicValidateConfig_OwnerAndMapping(t *testing.T) {
	stubSL1Probe(t, nil)
	base := []string{SL1URLKey, "https://sl1.example.com", SL1UsernameKey, "u", SL1PasswordKey, "p"}
	with := func(kv ...string) []core.IntegrationConfigValue {
		return sl1Values(append(append([]string{}, base...), kv...)...)
	}

	assert.Empty(t, ScienceLogic{}.ValidateConfig(nil, with(SL1OwnerAccountKey, acctOwner,
		SL1OrgMappingKey, `[{"account_id":"`+acctA+`","organization_ids":["4"]}]`), ""))
	assert.Len(t, ScienceLogic{}.ValidateConfig(nil, with(SL1OwnerAccountKey, "not-an-account"), ""), 1)
	assert.Len(t, ScienceLogic{}.ValidateConfig(nil, with(SL1OrgMappingKey, `[{]`), ""), 1)
	assert.Len(t, ScienceLogic{}.ValidateConfig(nil, sl1Values(SL1URLKey, "https://10.1.2.3", SL1ConnectionModeKey, SL1ConnectionModeVMAgent,
		SL1UsernameKey, "u", SL1PasswordKey, "p"), ""), 1, "through a forager the service provider account is required")
}

// stubSL1Tenant replaces the tenant's integration row and its links.
func stubSL1Tenant(t *testing.T, values map[string]string, linked ...string) {
	t.Helper()
	origTenant, origLinked := sl1TenantIntegration, sl1LinkedAccounts
	sl1TenantIntegration = func(*security.RequestContext) (core.IntegrationDto, map[string]string, error) {
		return core.IntegrationDto{Id: "sl1-int"}, values, nil
	}
	sl1LinkedAccounts = func(string) ([]string, error) { return linked, nil }
	t.Cleanup(func() { sl1TenantIntegration, sl1LinkedAccounts = origTenant, origLinked })
}

func sl1TenantValues(kv ...string) map[string]string {
	m := map[string]string{SL1URLKey: "https://sl1.example.com", SL1UsernameKey: "u", SL1PasswordKey: "p"}
	for i := 0; i+1 < len(kv); i += 2 {
		m[kv[i]] = kv[i+1]
	}
	return m
}

func TestGetSL1ConfigForAccount_Scope(t *testing.T) {
	mapping := `[{"account_id":"` + acctA + `","organization_ids":["4"]},{"account_id":"` + acctOut + `","organization_ids":["9"]}]`
	stubSL1Tenant(t, sl1TenantValues(SL1OwnerAccountKey, acctOwner, SL1OrgMappingKey, mapping), acctOwner, acctA, acctB)

	cfg, scope, err := GetSL1ConfigForAccount(nil, acctOwner)
	assert.NoError(t, err)
	assert.Equal(t, "sl1-int", cfg.Key)
	assert.True(t, scope.All, "the service provider account sees every organization")

	_, scope, err = GetSL1ConfigForAccount(nil, strings.ToUpper(acctA))
	assert.NoError(t, err)
	assert.False(t, scope.All)
	assert.Equal(t, []string{"4"}, scope.OrgIDs)
	assert.True(t, scope.Allows("4"))
	assert.False(t, scope.Allows("41"), "organizations compare exactly")
	assert.False(t, scope.Allows(""))

	_, _, err = GetSL1ConfigForAccount(nil, acctB)
	assert.ErrorIs(t, err, ErrSL1NoOrganizations, "linked with no entry reads nothing")

	_, _, err = GetSL1ConfigForAccount(nil, acctOut)
	assert.ErrorIs(t, err, ErrSL1NotLinked, "an entry for an account that is not linked is inert")
}

func TestGetSL1ConfigForAccount_OwnerOnlyCountsWhileLinked(t *testing.T) {
	stubSL1Tenant(t, sl1TenantValues(SL1OwnerAccountKey, acctOwner), acctA)
	_, _, err := GetSL1ConfigForAccount(nil, acctOwner)
	assert.ErrorIs(t, err, ErrSL1NotLinked)
	_, _, err = GetSL1ConfigForAccount(nil, acctA)
	assert.ErrorIs(t, err, ErrSL1NoOrganizations)
}

func TestSL1Forager_AlwaysTheServiceProviderAccount(t *testing.T) {
	vm := []string{SL1ConnectionModeKey, SL1ConnectionModeVMAgent}
	mapping := `[{"account_id":"` + acctA + `","organization_ids":["4"]}]`

	stubSL1Tenant(t, sl1TenantValues(append(vm, SL1OwnerAccountKey, acctOwner, SL1OrgMappingKey, mapping)...), acctOwner, acctA)
	cfg, _, err := GetSL1ConfigForAccount(nil, acctA)
	assert.NoError(t, err)
	assert.NotNil(t, cfg.ProxyTransport, "a customer account's query goes through the owner's forager")
	cfg, err = GetSL1ConfigForTenant(nil)
	assert.NoError(t, err)
	assert.NotNil(t, cfg.ProxyTransport)

	stubSL1Tenant(t, sl1TenantValues(append(vm, SL1OwnerAccountKey, acctOwner)...), acctA)
	_, err = GetSL1ConfigForTenant(nil)
	assert.ErrorContains(t, err, "not linked")

	stubSL1Tenant(t, sl1TenantValues(vm...), acctA)
	cfg, err = GetSL1ConfigForTenant(nil)
	assert.NoError(t, err, "saved before the owner field existed: the one linked account is the owner")
	assert.NotNil(t, cfg.ProxyTransport)

	stubSL1Tenant(t, sl1TenantValues(vm...), acctA, acctB)
	_, err = GetSL1ConfigForTenant(nil)
	assert.ErrorContains(t, err, "service provider account")
}

func sl1JWT(t *testing.T, exp int64) string {
	t.Helper()
	enc := base64.RawURLEncoding.EncodeToString
	return enc([]byte(`{"alg":"HS256","typ":"JWT"}`)) + "." + enc([]byte(`{"exp":`+strconv.FormatInt(exp, 10)+`}`)) + ".sig"
}

func TestCheckSL1APIKey(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	assert.ErrorContains(t, checkSL1APIKey("", now), "required")
	assert.ErrorContains(t, checkSL1APIKey("42", now), "numeric Key ID", "the Key ID from the API Keys page is not the bearer value")
	assert.ErrorContains(t, checkSL1APIKey(sl1JWT(t, now.Add(-time.Minute).Unix()), now), "expired on Jan 15, 2027 07:59:00 UTC;")
	assert.NoError(t, checkSL1APIKey(sl1JWT(t, now.Add(time.Hour).Unix()), now))
	assert.NoError(t, checkSL1APIKey("opaque-token-sl1-decides", now), "a value that is not a JWT is left to the live probe")
	assert.NoError(t, checkSL1APIKey(sl1JWT(t, 1e15), now), "an absurd exp is ignored, not read as an overflowed past date")
}

func TestScienceLogicValidateConfig_APIKey(t *testing.T) {
	calls := stubSL1Probe(t, nil)
	base := []string{SL1URLKey, "https://sl1.example.com", SL1AuthTypeKey, sl1client.AuthAPIKey}
	with := func(key string) []core.IntegrationConfigValue {
		return sl1Values(append(append([]string{}, base...), SL1APIKeyKey, key)...)
	}
	assert.Len(t, ScienceLogic{}.ValidateConfig(nil, with(""), ""), 1)
	assert.Len(t, ScienceLogic{}.ValidateConfig(nil, with("17"), ""), 1)
	assert.Len(t, ScienceLogic{}.ValidateConfig(nil, with(sl1JWT(t, 1)), ""), 1, "expired")
	assert.Empty(t, ScienceLogic{}.ValidateConfig(nil, with(sl1JWT(t, time.Now().Add(time.Hour).Unix())), ""))
	assert.Equal(t, 0, *calls)
}

// A pasted "Authorization: Bearer" value would otherwise be sent as "Bearer Bearer …".
func TestNewSL1Config_DropsPastedBearerPrefix(t *testing.T) {
	cfg := NewSL1Config("k", map[string]string{SL1AuthTypeKey: sl1client.AuthAPIKey, SL1APIKeyKey: "  Bearer eyJabc.def.ghi "})
	assert.Equal(t, "eyJabc.def.ghi", cfg.APIKey)
}

func TestScienceLogicConnectionNotes_APIKeyExpiry(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	orig := sl1Now
	sl1Now = func() time.Time { return now }
	t.Cleanup(func() { sl1Now = orig })
	notes := func(kv ...string) []string {
		return ScienceLogic{}.ConnectionNotes(nil, sl1Values(kv...), "")
	}

	soon := notes(SL1AuthTypeKey, sl1client.AuthAPIKey, SL1APIKeyKey, sl1JWT(t, now.Add(3*24*time.Hour).Unix()))
	require.Len(t, soon, 1)
	assert.Contains(t, soon[0], "expires on Jan 18, 2027 08:00:00 UTC.")
	past := notes(SL1AuthTypeKey, sl1client.AuthAPIKey, SL1APIKeyKey, sl1JWT(t, now.Add(-time.Hour).Unix()))
	require.Len(t, past, 1)
	assert.Contains(t, past[0], "expired on Jan 15, 2027 07:00:00 UTC.")
	assert.Empty(t, notes(SL1AuthTypeKey, sl1client.AuthAPIKey, SL1APIKeyKey, sl1JWT(t, now.Add(30*24*time.Hour).Unix())))
	assert.Empty(t, notes(SL1AuthTypeKey, sl1client.AuthAPIKey, SL1APIKeyKey, "opaque"))
	assert.Empty(t, notes(SL1UsernameKey, "u", SL1PasswordKey, "p"), "basic credentials do not expire")
}
