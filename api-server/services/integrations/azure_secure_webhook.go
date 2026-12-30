package integrations

import (
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"nudgebee/services/integrations/core"

	"github.com/golang-jwt/jwt/v5"
)

// Azure Monitor "Secure Webhook" deliveries carry a Microsoft Entra access
// token issued to Microsoft's action-group service for an app the customer
// registers. With the customer's tenant and app saved, a delivery is accepted
// only when that token checks out; the ?token= in the URL still picks the
// integration.
const (
	AzureMonitorConfigEntraTenantID = "entra_tenant_id"
	AzureMonitorConfigEntraAppID    = "entra_application_id"
	AzureMonitorConfigEntraAppIDURI = "entra_application_id_uri"

	// Application ID of Microsoft's "AzNS AAD Webhook" app, which action
	// groups use to request the token.
	azureActionGroupsAppID = "461e8683-5575-4561-ac7f-899cc907d62a"
	// App role that Microsoft's action-group setup script creates on the
	// customer's app and assigns to the AzNS AAD Webhook service principal.
	azureSecureWebhookRole = "ActionGroupsSecureWebhook"

	entraLoginBaseURL   = "https://login.microsoftonline.com"
	entraTokenLeeway    = 5 * time.Minute
	entraKeysTTL        = 24 * time.Hour
	entraKeysMinRefetch = 10 * time.Second
	// Keys older than this are not trusted, even while fetches fail, so a key
	// Microsoft withdrew is not accepted forever.
	entraKeysMaxAge  = 7 * 24 * time.Hour
	entraKeysMaxBody = 1 << 20
)

var guidPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// errEntraKeysUnavailable: Microsoft's signing keys could not be fetched and
// none are cached. The delivery is answered 503 so Azure retries it.
var errEntraKeysUnavailable = errors.New("microsoft entra signing keys unavailable")

var entraKeys = newEntraKeySet(entraLoginBaseURL, &http.Client{Timeout: 10 * time.Second})

func (m AzureMonitorWebhook) VerifyWebhookSender(headers map[string]string, settings []core.IntegrationConfigValue, now time.Time) error {
	return verifyAzureSecureWebhook(entraKeys, headers, settings, now)
}

func verifyAzureSecureWebhook(keys *entraKeySet, headers map[string]string, settings []core.IntegrationConfigValue, now time.Time) error {
	tenantID := strings.TrimSpace(core.ConfigValue(settings, AzureMonitorConfigEntraTenantID))
	appID := strings.TrimSpace(core.ConfigValue(settings, AzureMonitorConfigEntraAppID))
	appIDURI := strings.TrimSpace(core.ConfigValue(settings, AzureMonitorConfigEntraAppIDURI))
	if tenantID == "" && appID == "" && appIDURI == "" {
		return nil
	}
	// Half-saved settings fail closed instead of turning the check off.
	if !guidPattern.MatchString(tenantID) || !guidPattern.MatchString(appID) {
		return rejectSecureWebhook("Secure Webhook settings are incomplete: save the Entra tenant ID and application ID as GUIDs")
	}

	raw, ok := bearerToken(headers)
	if !ok {
		return rejectSecureWebhook("Authorization: Bearer token missing; send alerts with an Azure Secure Webhook action")
	}

	claims := &entraClaims{}
	parser := jwt.NewParser(
		jwt.WithValidMethods([]string{"RS256"}),
		jwt.WithExpirationRequired(),
		jwt.WithLeeway(entraTokenLeeway),
		jwt.WithTimeFunc(func() time.Time { return now }),
	)
	_, err := parser.ParseWithClaims(raw, claims, func(t *jwt.Token) (any, error) {
		kid, _ := t.Header["kid"].(string)
		return keys.key(tenantID, kid, now)
	})
	if errors.Is(err, errEntraKeysUnavailable) {
		return err
	}
	if errors.Is(err, errEntraUnknownKey) {
		return rejectSecureWebhook("token is not signed by a key Microsoft publishes for the saved tenant")
	}
	if errors.Is(err, jwt.ErrTokenExpired) || errors.Is(err, jwt.ErrTokenNotValidYet) {
		return rejectSecureWebhook("token is expired or not yet valid; check the server clock")
	}
	if err != nil {
		return rejectSecureWebhook("token is not a valid Microsoft Entra token")
	}

	issuers := []string{
		"https://sts.windows.net/" + tenantID + "/",
		entraLoginBaseURL + "/" + tenantID + "/v2.0",
	}
	if !slices.ContainsFunc(issuers, func(iss string) bool { return strings.EqualFold(iss, claims.Issuer) }) ||
		!strings.EqualFold(claims.TenantID, tenantID) {
		return rejectSecureWebhook("token was issued by another Entra tenant than the saved tenant ID")
	}
	audiences := []string{appID, "api://" + appID}
	if appIDURI != "" {
		audiences = append(audiences, appIDURI)
	}
	if !slices.ContainsFunc(claims.Audience, func(aud string) bool {
		return slices.ContainsFunc(audiences, func(want string) bool { return strings.EqualFold(aud, want) })
	}) {
		return rejectSecureWebhook("token is for another application than the saved application ID")
	}
	caller := claims.AppID
	if caller == "" {
		caller = claims.AuthorizedParty
	}
	if !strings.EqualFold(caller, azureActionGroupsAppID) {
		return rejectSecureWebhook("token was not requested by Azure Monitor action groups")
	}
	if !slices.Contains(claims.Roles, azureSecureWebhookRole) {
		return rejectSecureWebhook("token lacks the " + azureSecureWebhookRole + " role; run Microsoft's action-group setup script for this application")
	}
	return nil
}

func rejectSecureWebhook(reason string) error {
	return &core.WebhookSignatureError{Reason: reason}
}

func bearerToken(headers map[string]string) (string, bool) {
	v := strings.TrimSpace(core.HeaderValue(headers, "Authorization"))
	scheme, token, found := strings.Cut(v, " ")
	if !found || !strings.EqualFold(scheme, "Bearer") {
		return "", false
	}
	token = strings.TrimSpace(token)
	return token, token != ""
}

// entraClaims holds the claims of v1 (appid) and v2 (azp) access tokens.
type entraClaims struct {
	jwt.RegisteredClaims
	TenantID        string   `json:"tid"`
	AppID           string   `json:"appid"`
	AuthorizedParty string   `json:"azp"`
	Roles           []string `json:"roles"`
}

var errEntraUnknownKey = errors.New("token signing key not published by microsoft entra")

// entraKeySet caches each tenant's Entra signing keys in memory. Keys are
// fetched only for a tenant ID from saved settings, never from the token.
// Fetches for one tenant are at least entraKeysMinRefetch apart, so tokens
// with unknown key IDs cannot make every request call Microsoft.
type entraKeySet struct {
	baseURL string
	client  *http.Client

	mu      sync.Mutex
	tenants map[string]*entraTenantKeys
}

// entraTenantKeys has its own lock, and the lock is never held during a
// fetch: deliveries whose key is cached are not held up by a slow fetch, and
// callers that need the fetch wait for the one in flight.
type entraTenantKeys struct {
	mu          sync.Mutex
	keys        map[string]*rsa.PublicKey
	fetchedAt   time.Time
	lastAttempt time.Time
	fetching    chan struct{}
}

func newEntraKeySet(baseURL string, client *http.Client) *entraKeySet {
	return &entraKeySet{baseURL: baseURL, client: client, tenants: map[string]*entraTenantKeys{}}
}

func (s *entraKeySet) key(tenantID, kid string, now time.Time) (*rsa.PublicKey, error) {
	s.mu.Lock()
	t := s.tenants[tenantID]
	if t == nil {
		t = &entraTenantKeys{}
		s.tenants[tenantID] = t
	}
	s.mu.Unlock()

	t.mu.Lock()
	if k, ok := t.keys[kid]; ok && now.Sub(t.fetchedAt) < entraKeysTTL {
		t.mu.Unlock()
		return k, nil
	}
	switch done := t.fetching; {
	case done != nil:
		t.mu.Unlock()
		<-done
	case t.lastAttempt.IsZero() || now.Sub(t.lastAttempt) >= entraKeysMinRefetch:
		t.lastAttempt = now
		done = make(chan struct{})
		t.fetching = done
		t.mu.Unlock()

		keys, err := s.fetch(tenantID)

		t.mu.Lock()
		if err == nil {
			t.keys, t.fetchedAt = keys, now
		} else {
			// Old keys stay usable: Microsoft keeps a key published for weeks
			// after it stops signing with it.
			slog.Warn("azure secure webhook: failed to fetch entra signing keys", "tenant_id", tenantID, "error", err)
		}
		t.fetching = nil
		close(done)
		t.mu.Unlock()
	default:
		t.mu.Unlock()
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	if t.keys == nil || now.Sub(t.fetchedAt) > entraKeysMaxAge {
		return nil, errEntraKeysUnavailable
	}
	if k, ok := t.keys[kid]; ok {
		return k, nil
	}
	// A key set fetched within the refetch window is current, so a key missing
	// from it is refused (401). Otherwise the refetch failed or was skipped:
	// answer 503 so Azure retries instead of dropping a newly rotated key.
	if now.Sub(t.fetchedAt) < entraKeysMinRefetch {
		return nil, errEntraUnknownKey
	}
	return nil, errEntraKeysUnavailable
}

func (s *entraKeySet) fetch(tenantID string) (map[string]*rsa.PublicKey, error) {
	resp, err := s.client.Get(s.baseURL + "/" + tenantID + "/discovery/v2.0/keys")
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected status %d", resp.StatusCode)
	}
	var set struct {
		Keys []struct {
			Kty string `json:"kty"`
			Kid string `json:"kid"`
			N   string `json:"n"`
			E   string `json:"e"`
		} `json:"keys"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, entraKeysMaxBody)).Decode(&set); err != nil {
		return nil, fmt.Errorf("decode keys: %w", err)
	}
	keys := map[string]*rsa.PublicKey{}
	for _, k := range set.Keys {
		if k.Kty != "RSA" || k.Kid == "" {
			continue
		}
		n, errN := base64.RawURLEncoding.DecodeString(k.N)
		e, errE := base64.RawURLEncoding.DecodeString(k.E)
		if errN != nil || errE != nil || len(e) == 0 || len(e) > 4 {
			continue
		}
		keys[k.Kid] = &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(new(big.Int).SetBytes(e).Int64())}
	}
	if len(keys) == 0 {
		return nil, errors.New("no RSA keys in response")
	}
	return keys, nil
}
