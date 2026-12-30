package integrations

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"nudgebee/services/integrations/core"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	swTenant = "11111111-2222-3333-4444-555555555555"
	swApp    = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
)

type fakeEntra struct {
	key     *rsa.PrivateKey
	kid     string
	fetches atomic.Int32
	down    atomic.Bool
	hold    chan struct{}
	server  *httptest.Server
}

func newFakeEntra(t *testing.T) *fakeEntra {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	f := &fakeEntra{key: key, kid: "kid-1"}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.fetches.Add(1)
		if f.hold != nil {
			<-f.hold
		}
		if f.down.Load() || r.URL.Path != "/"+swTenant+"/discovery/v2.0/keys" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{
			"kty": "RSA", "kid": f.kid,
			"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
			"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
		}}})
	}))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeEntra) keySet() *entraKeySet {
	return newEntraKeySet(f.server.URL, f.server.Client())
}

func v1Claims(now time.Time) jwt.MapClaims {
	return jwt.MapClaims{
		"iss":   "https://sts.windows.net/" + swTenant + "/",
		"tid":   swTenant,
		"aud":   "api://" + swApp,
		"appid": azureActionGroupsAppID,
		"roles": []string{azureSecureWebhookRole},
		"iat":   now.Add(-time.Minute).Unix(),
		"nbf":   now.Add(-time.Minute).Unix(),
		"exp":   now.Add(time.Hour).Unix(),
	}
}

func (f *fakeEntra) sign(t *testing.T, claims jwt.MapClaims, kid string) string {
	t.Helper()
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	tok.Header["kid"] = kid
	s, err := tok.SignedString(f.key)
	require.NoError(t, err)
	return s
}

func swSettings(uri string) []core.IntegrationConfigValue {
	return []core.IntegrationConfigValue{
		{Name: "token", Value: "nb-token"},
		{Name: AzureMonitorConfigEntraTenantID, Value: swTenant},
		{Name: AzureMonitorConfigEntraAppID, Value: swApp},
		{Name: AzureMonitorConfigEntraAppIDURI, Value: uri},
	}
}

func bearer(token string) map[string]string {
	return map[string]string{"Authorization": "Bearer " + token}
}

func TestAzureSecureWebhookAccepts(t *testing.T) {
	f := newFakeEntra(t)
	keys := f.keySet()
	now := time.Now()

	assert.NoError(t, verifyAzureSecureWebhook(keys, bearer(f.sign(t, v1Claims(now), f.kid)), swSettings(""), now), "v1 token, default App ID URI")

	v2 := v1Claims(now)
	v2["iss"] = "https://login.microsoftonline.com/" + swTenant + "/v2.0"
	v2["aud"] = swApp
	delete(v2, "appid")
	v2["azp"] = azureActionGroupsAppID
	assert.NoError(t, verifyAzureSecureWebhook(keys, bearer(f.sign(t, v2, f.kid)), swSettings(""), now), "v2 token")

	custom := v1Claims(now)
	custom["aud"] = "https://webhooks.example.com/nudgebee"
	assert.NoError(t, verifyAzureSecureWebhook(keys, bearer(f.sign(t, custom, f.kid)), swSettings("https://webhooks.example.com/nudgebee"), now), "custom App ID URI")

	assert.Equal(t, int32(1), f.fetches.Load(), "keys are cached")
}

func TestAzureSecureWebhookRejects(t *testing.T) {
	f := newFakeEntra(t)
	now := time.Now()
	other, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	with := func(change func(jwt.MapClaims)) string {
		c := v1Claims(now)
		change(c)
		return f.sign(t, c, f.kid)
	}
	forged := jwt.NewWithClaims(jwt.SigningMethodRS256, v1Claims(now))
	forged.Header["kid"] = f.kid
	forgedToken, err := forged.SignedString(other)
	require.NoError(t, err)
	hs := jwt.NewWithClaims(jwt.SigningMethodHS256, v1Claims(now))
	hsToken, err := hs.SignedString([]byte("secret"))
	require.NoError(t, err)

	cases := []struct {
		name    string
		headers map[string]string
		reason  string
	}{
		{"no header", map[string]string{}, "Bearer token missing"},
		{"basic auth", map[string]string{"Authorization": "Basic Zm9vOmJhcg=="}, "Bearer token missing"},
		{"not a jwt", bearer("nb-token"), "not a valid Microsoft Entra token"},
		{"wrong signing key", bearer(forgedToken), "not a valid Microsoft Entra token"},
		{"hmac token", bearer(hsToken), "not a valid Microsoft Entra token"},
		{"expired", bearer(with(func(c jwt.MapClaims) { c["exp"] = now.Add(-10 * time.Minute).Unix() })), "expired"},
		{"no expiry", bearer(with(func(c jwt.MapClaims) { delete(c, "exp") })), "not a valid"},
		{"other tenant issuer", bearer(with(func(c jwt.MapClaims) { c["iss"] = "https://sts.windows.net/99999999-2222-3333-4444-555555555555/" })), "another Entra tenant"},
		{"other tid", bearer(with(func(c jwt.MapClaims) { c["tid"] = "99999999-2222-3333-4444-555555555555" })), "another Entra tenant"},
		{"other audience", bearer(with(func(c jwt.MapClaims) { c["aud"] = "api://99999999-bbbb-cccc-dddd-eeeeeeeeeeee" })), "another application"},
		{"other caller", bearer(with(func(c jwt.MapClaims) { c["appid"] = "99999999-5575-4561-ac7f-899cc907d62a" })), "not requested by Azure Monitor"},
		{"no role", bearer(with(func(c jwt.MapClaims) { c["roles"] = []string{"Other"} })), "lacks the ActionGroupsSecureWebhook role"},
		{"unknown kid", bearer(f.sign(t, v1Claims(now), "kid-unknown")), "not signed by a key Microsoft publishes"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			requireRejected(t, verifyAzureSecureWebhook(f.keySet(), tc.headers, swSettings(""), now), tc.reason)
		})
	}
}

func TestAzureSecureWebhookSettings(t *testing.T) {
	f := newFakeEntra(t)
	now := time.Now()

	assert.NoError(t, verifyAzureSecureWebhook(f.keySet(), map[string]string{}, []core.IntegrationConfigValue{{Name: "token", Value: "t"}}, now),
		"without Entra settings the check is off")
	assert.Zero(t, f.fetches.Load())

	half := []core.IntegrationConfigValue{{Name: AzureMonitorConfigEntraTenantID, Value: swTenant}}
	requireRejected(t, verifyAzureSecureWebhook(f.keySet(), bearer(f.sign(t, v1Claims(now), f.kid)), half, now), "settings are incomplete")

	uriOnly := []core.IntegrationConfigValue{{Name: AzureMonitorConfigEntraAppIDURI, Value: "api://x"}}
	requireRejected(t, verifyAzureSecureWebhook(f.keySet(), bearer(f.sign(t, v1Claims(now), f.kid)), uriOnly, now), "settings are incomplete")

	notGUID := []core.IntegrationConfigValue{
		{Name: AzureMonitorConfigEntraTenantID, Value: "contoso.onmicrosoft.com/../x"},
		{Name: AzureMonitorConfigEntraAppID, Value: swApp},
	}
	requireRejected(t, verifyAzureSecureWebhook(f.keySet(), bearer(f.sign(t, v1Claims(now), f.kid)), notGUID, now), "settings are incomplete")
	assert.Zero(t, f.fetches.Load(), "nothing is fetched for a tenant that is not a GUID")

	m := AzureMonitorWebhook{}
	assert.Empty(t, m.ValidateConfig(nil, nil, ""))
	assert.Empty(t, m.ValidateConfig(nil, swSettings(""), ""))
	assert.Len(t, m.ValidateConfig(nil, half, ""), 1)
	assert.Len(t, m.ValidateConfig(nil, notGUID, ""), 1)
	assert.Len(t, m.ValidateConfig(nil, uriOnly, ""), 1)
}

func TestEntraKeySetRefetch(t *testing.T) {
	f := newFakeEntra(t)
	keys := f.keySet()
	now := time.Now()
	settings := swSettings("")

	// Keys rotated at Microsoft: an unknown kid refetches, but at most every 10 seconds.
	require.NoError(t, verifyAzureSecureWebhook(keys, bearer(f.sign(t, v1Claims(now), f.kid)), settings, now))
	f.kid = "kid-2"
	rotated := f.sign(t, v1Claims(now), "kid-2")
	requireRejected(t, verifyAzureSecureWebhook(keys, bearer(rotated), settings, now.Add(5*time.Second)), "not signed by a key")
	assert.Equal(t, int32(1), f.fetches.Load(), "no refetch within 10 seconds")
	require.NoError(t, verifyAzureSecureWebhook(keys, bearer(rotated), settings, now.Add(15*time.Second)))
	assert.Equal(t, int32(2), f.fetches.Load())

	// Microsoft unreachable: cached keys keep working past the TTL.
	f.down.Store(true)
	later := now.Add(25 * time.Hour)
	require.NoError(t, verifyAzureSecureWebhook(keys, bearer(f.sign(t, v1Claims(later), "kid-2")), settings, later))
	assert.Equal(t, int32(3), f.fetches.Load())

	// With no current key set, an unknown kid may be a rotation we missed: 503, retried.
	err := verifyAzureSecureWebhook(keys, bearer(f.sign(t, v1Claims(later), "kid-3")), settings, later.Add(time.Second))
	require.ErrorIs(t, err, errEntraKeysUnavailable)

	// Past the maximum age, old keys are no longer trusted.
	stale := now.Add(entraKeysMaxAge + time.Hour)
	err = verifyAzureSecureWebhook(keys, bearer(f.sign(t, v1Claims(stale), "kid-2")), settings, stale)
	require.ErrorIs(t, err, errEntraKeysUnavailable)
}

func TestEntraKeysUnavailable(t *testing.T) {
	f := newFakeEntra(t)
	f.down.Store(true)
	now := time.Now()
	err := verifyAzureSecureWebhook(f.keySet(), bearer(f.sign(t, v1Claims(now), f.kid)), swSettings(""), now)
	require.ErrorIs(t, err, errEntraKeysUnavailable)
	assert.NotErrorIs(t, err, core.ErrWebhookSignatureInvalid, "an outage is answered 503, not 401")
}

// A fetch in flight holds up neither deliveries whose key is cached nor, beyond
// its own duration, the callers waiting for it.
func TestEntraKeySetFetchDoesNotBlockCachedKeys(t *testing.T) {
	f := newFakeEntra(t)
	keys := f.keySet()
	now := time.Now()
	settings := swSettings("")
	cached := f.sign(t, v1Claims(now), f.kid)
	require.NoError(t, verifyAzureSecureWebhook(keys, bearer(cached), settings, now))

	f.hold = make(chan struct{})
	later := now.Add(15 * time.Second)
	waiting := make(chan error, 2)
	for range 2 {
		go func() {
			waiting <- verifyAzureSecureWebhook(keys, bearer(f.sign(t, v1Claims(now), "kid-new")), settings, later)
		}()
	}
	require.Eventually(t, func() bool { return f.fetches.Load() == 2 }, 5*time.Second, 10*time.Millisecond)

	done := make(chan error, 1)
	go func() { done <- verifyAzureSecureWebhook(keys, bearer(cached), settings, later) }()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("cached key blocked by a fetch in flight")
	}

	close(f.hold)
	for range 2 {
		requireRejected(t, <-waiting, "not signed by a key")
	}
	assert.Equal(t, int32(2), f.fetches.Load(), "concurrent callers share one fetch")
}
