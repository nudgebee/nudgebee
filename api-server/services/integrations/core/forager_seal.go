package core

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/lib/pq"
	"golang.org/x/crypto/nacl/box"

	"nudgebee/services/common"
	"nudgebee/services/config"
	"nudgebee/services/internal/database"
)

// Integrations whose credentials the customer's forager applies (#44486).
//
// For these types a vm_agent row is pushed to the forager as an http-proxy
// datasource built ONLY from the server-owned `forager_datasource` config
// value written at save time: an allow-listed config (base_url, auth_type,
// tls_skip_verify, datasource_type) and, per linked account, the credentials
// sealed to that account's forager key (NaCl sealed box over {v, id, host,
// creds}). Neither builder — this one or relay-server's reconnect builder —
// reads the plaintext credentials to push them, so relay-server and the broker
// only ever carry the sealed blob. The format must stay byte-compatible with
// the forager's secrets.EncKeypair.Open.

// ForagerDatasourceConfigName is the server-owned config value holding the
// forager datasource of a forager-auth integration. Clients cannot set it: it
// is dropped from a save's payload and rebuilt from the stored credentials.
const ForagerDatasourceConfigName = "forager_datasource"

// foragerLiveWindow is how long a forager counts as connected after its last
// greeting or health tick. The forager reports health every 10 minutes by
// default; 2.5 ticks tolerates one lost report.
const foragerLiveWindow = 25 * time.Minute

const sealedCredentialsVersion = 1

// foragerLookupTimeout bounds the read of an account's proxy agents; it runs
// on the save path.
const foragerLookupTimeout = 5 * time.Second

// ForagerAuthEntry says how to build a forager datasource from one
// integration type's config values. Keys are the integration's own config
// value names.
type ForagerAuthEntry struct {
	URLKey string
	// BaseURL derives the base URL for a provider with no URL field (a site,
	// realm or region). When set, URLKey is ignored.
	BaseURL func(values map[string]string) (string, error)
	// HostOnly drops any path from the base URL, for a provider whose runtime
	// does the same (Splunk Enterprise's NormalizeSplunkEnterpriseURL), so the
	// forager's base_url is exactly what request URLs are built against.
	HostOnly bool
	// BaseURLKeys are the config keys BaseURL reads, for ForagerConfigKeys.
	BaseURLKeys      []string
	AuthTypeKey      string // "" = the type has no auth-type choice; AuthTypes[""] applies
	UsernameKey      string
	PasswordKey      string
	TLSSkipVerifyKey string
	// AuthTypes maps the integration's auth-type value to how the forager
	// applies it. An auth type not listed cannot be applied by the forager
	// and is refused (SigV4, Cognito, a login step).
	AuthTypes map[string]ForagerAuth
	// Probe is the authenticated request the forager runs to prove the
	// credentials, in the pre-save test and its health report (nil: none).
	Probe *ForagerProbe
}

// ForagerAuth is one auth type as the forager's http proxy applies it.
type ForagerAuth struct {
	// Type is the forager http-proxy auth_type: "" (none), "basic" (the
	// entry's UsernameKey/PasswordKey), "bearer", "custom_header" or
	// "custom_headers".
	Type string
	// TokenKey holds the bearer or custom_header token.
	TokenKey string
	// Header and Prefix name the custom_header and what precedes the token
	// in its value ("Authorization", "ApiKey "). Prefix may name config
	// values as {key} ("Bearer {customer_id} "); a value with a control
	// character (CR, LF, …) is refused, so it cannot add a header.
	Header, Prefix string
	// Headers are custom_headers: header name → config key of its value.
	Headers map[string]string
	// Optional lets the token be empty, which then means no auth.
	Optional bool
	// ClientAuth marks a login-flow auth type (the approved hybrid): the
	// server obtains a short-lived token and sends it on each request, so
	// Authorization passes through to the forager instead of being stripped.
	// Type must be "" — the forager adds no credential of its own.
	ClientAuth bool
	// Probe, when set, replaces the entry's Probe for this auth type: a
	// provider whose auth types reach different APIs, or where one of them
	// has nothing for the forager to prove (a login step the server runs).
	Probe *ForagerProbe
}

// ForagerProbe is a provider's credential check: a fixed API path, plus
// non-secret headers whose values come from config keys (a tenant header).
type ForagerProbe struct {
	// Path may name config values as {key} (e.g. "/api/{openobserve_org_id}/streams");
	// each is path-escaped. A placeholder whose value is empty fails the save.
	Path string
	// HeaderKeys maps a header name to the config key holding its value;
	// headers whose value is empty are left out.
	HeaderKeys map[string]string
}

// foragerAuthTypes lists the forager-auth integration types, keyed by the
// lower-cased integration type. Adding a type here does not offer the mode
// in the UI: that needs `vm_agent` in the type's connection_mode enum.
var foragerAuthTypes = map[string]ForagerAuthEntry{
	"grafana_tempo": {
		URLKey:           "tempo_url",
		AuthTypeKey:      "tempo_auth_type",
		UsernameKey:      "tempo_username",
		PasswordKey:      "tempo_password",
		TLSSkipVerifyKey: "tempo_insecure_skip_verify",
		AuthTypes: map[string]ForagerAuth{
			"": {}, "none": {}, "basic": {Type: "basic"},
			"bearer": {Type: "bearer", TokenKey: "tempo_token"},
		},
		// The query API itself, not /api/echo: a gateway commonly lets echo
		// through unauthenticated, and a multi-tenant Tempo needs the tenant.
		Probe: &ForagerProbe{Path: "/api/v2/search/tags", HeaderKeys: map[string]string{"X-Scope-OrgID": "tempo_tenant_id"}},
	},
	"jaeger": {
		URLKey: "jaeger_query_url",
		// Jaeger has no auth of its own; a token is for a gateway in front.
		AuthTypes: map[string]ForagerAuth{"": {Type: "bearer", TokenKey: "jaeger_api_token", Optional: true}},
		Probe:     &ForagerProbe{Path: "/api/services"},
	},
	"es": {
		URLKey:           "url",
		AuthTypeKey:      "auth_type",
		UsernameKey:      "username",
		PasswordKey:      "password",
		TLSSkipVerifyKey: "es_tls_skip_verify",
		// cognito signs each request with SigV4 on our side: not offered.
		AuthTypes: map[string]ForagerAuth{
			"": {Type: "basic"}, "basic": {Type: "basic"},
			"api_key":      {Type: "custom_header", Header: "Authorization", Prefix: "ApiKey ", TokenKey: "api_key"},
			"bearer_token": {Type: "bearer", TokenKey: "bearer_token"},
		},
		// What the direct-mode validation checks, so the same role passes.
		Probe: &ForagerProbe{Path: "/_cluster/health"},
	},
	"splunk_enterprise": {
		URLKey:           "splunk_url",
		AuthTypeKey:      "splunk_auth_type",
		UsernameKey:      "splunk_username",
		PasswordKey:      "splunk_password",
		TLSSkipVerifyKey: "splunk_insecure_skip_verify",
		HostOnly:         true,
		AuthTypes: map[string]ForagerAuth{
			"": {Type: "bearer", TokenKey: "splunk_token"}, "token": {Type: "bearer", TokenKey: "splunk_token"},
			"basic": {Type: "basic"},
		},
		Probe: &ForagerProbe{Path: "/services/server/info"},
	},
	// The user source: an agent-source row has no connection_mode, so it is never vm_agent.
	"pinot": {
		URLKey:           "pinot_url",
		AuthTypeKey:      "auth_type",
		UsernameKey:      "username",
		PasswordKey:      "password",
		TLSSkipVerifyKey: "pinot_tls_skip_verify",
		AuthTypes: map[string]ForagerAuth{
			"": {}, "none": {}, "basic": {Type: "basic"},
			"bearer_token": {Type: "bearer", TokenKey: "bearer_token"},
		},
		// The table's schema: what the direct-mode validation reads.
		Probe: &ForagerProbe{Path: "/schemas/{pinot_table}"},
	},
}

// RegisterForagerAuthType adds a forager-auth type from its integration's
// package, for an entry that needs that package's code (a BaseURL derived
// from a site or region). Call it from init(); name is lower-cased.
func RegisterForagerAuthType(name string, entry ForagerAuthEntry) {
	name = strings.ToLower(name)
	if _, dup := foragerAuthTypes[name]; dup {
		panic("forager auth type registered twice: " + name)
	}
	foragerAuthTypes[name] = entry
}

// IsForagerAuthType reports whether the forager applies this type's
// credentials in vm_agent mode.
func IsForagerAuthType(integrationType string) bool {
	_, ok := foragerAuthTypes[strings.ToLower(integrationType)]
	return ok
}

// ForagerHeaderRules says which request headers the server's forager
// transport removes for a forager-auth integration with config values:
// Authorization and Proxy-Authorization, plus every header the type's auth
// applies (DD-API-KEY, X-SF-TOKEN, …), so a credential the server set by
// mistake never travels. When the integration's auth type is ClientAuth (a
// login-flow hybrid) Authorization is kept: it carries the short-lived token.
// ok is false for a type not in the table.
func ForagerHeaderRules(integrationType string, values map[string]string) (strip []string, ok bool) {
	e, ok := foragerAuthTypes[strings.ToLower(integrationType)]
	if !ok {
		return nil, false
	}
	authIn := ""
	if e.AuthTypeKey != "" {
		authIn = strings.ToLower(strings.TrimSpace(values[e.AuthTypeKey]))
	}
	seen := map[string]bool{"Proxy-Authorization": true, "Authorization": true}
	for _, a := range e.AuthTypes {
		if a.Header != "" {
			seen[http.CanonicalHeaderKey(a.Header)] = true
		}
		for h := range a.Headers {
			seen[http.CanonicalHeaderKey(h)] = true
		}
	}
	if e.AuthTypes[authIn].ClientAuth {
		delete(seen, "Authorization")
	}
	strip = make([]string, 0, len(seen))
	for h := range seen {
		strip = append(strip, h)
	}
	sort.Strings(strip)
	return strip, true
}

// ForagerConfigKeys returns every config key a forager-auth type's entry
// reads, so the integration's own tests can check each is in its schema: a
// renamed key would otherwise build the datasource from an empty value.
func ForagerConfigKeys(integrationType string) ([]string, bool) {
	e, ok := foragerAuthTypes[strings.ToLower(integrationType)]
	if !ok {
		return nil, false
	}
	seen := map[string]bool{}
	add := func(k string) {
		if k != "" {
			seen[k] = true
		}
	}
	add(e.URLKey)
	for _, k := range e.BaseURLKeys {
		add(k)
	}
	add(e.AuthTypeKey)
	add(e.TLSSkipVerifyKey)
	for _, a := range e.AuthTypes {
		if a.Type == "basic" {
			add(e.UsernameKey)
			add(e.PasswordKey)
		}
		add(a.TokenKey)
		for _, k := range a.Headers {
			add(k)
		}
	}
	addProbe := func(p *ForagerProbe) {
		if p == nil {
			return
		}
		for _, k := range p.HeaderKeys {
			add(k)
		}
		for _, m := range probePlaceholder.FindAllStringSubmatch(p.Path, -1) {
			add(m[1])
		}
	}
	addProbe(e.Probe)
	for _, a := range e.AuthTypes {
		for _, m := range probePlaceholder.FindAllStringSubmatch(a.Prefix, -1) {
			add(m[1])
		}
		addProbe(a.Probe)
	}
	keys := make([]string, 0, len(seen))
	for k := range seen {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys, true
}

// foragerDatasourceValue is the stored `forager_datasource` value.
type foragerDatasourceValue struct {
	Config map[string]any `json:"config"`
	// Accounts holds the credentials sealed to each account's forager key
	// (forager_seal_credentials on).
	Accounts map[string]foragerSealedCreds `json:"accounts,omitempty"`
	// Creds holds the credentials encrypted at rest with the server's key
	// (common.Encrypt over their JSON) when sealing is off. Both builders open
	// it and push the credentials over TLS, as for Prometheus. A sealed entry
	// for the account wins over it.
	Creds string `json:"creds,omitempty"`
}

// foragerSealingEnabled reports whether forager-auth credentials are sealed to
// the forager's key (later phase) rather than pushed over TLS (v1).
var foragerSealingEnabled = func() bool { return config.Config.ForagerSealCredentials }

// foragerSealedCreds is one account's sealed credentials.
type foragerSealedCreds struct {
	Blob    string `json:"blob"`
	KeyID   string `json:"key_id"`
	AgentID string `json:"agent_id,omitempty"`
}

// sealedPlaintext is what the sealed box holds. Field names and order are the
// forager's contract (secrets.sealedCredentials); changing them breaks every
// deployed forager.
type sealedPlaintext struct {
	V     int               `json:"v"`
	ID    string            `json:"id"`
	Host  string            `json:"host,omitempty"`
	Creds map[string]string `json:"creds"`
}

// buildForagerConfig turns decrypted config values into the forager
// datasource config and the credentials to seal. Only the fields the entry
// names are read; nothing else reaches the forager.
func buildForagerConfig(integrationType string, entry ForagerAuthEntry, values map[string]string) (map[string]any, map[string]string, error) {
	urlName, rawBase := entry.URLKey, values[entry.URLKey]
	if entry.BaseURL != nil {
		var err error
		if rawBase, err = entry.BaseURL(values); err != nil {
			return nil, nil, err
		}
		urlName = "the base URL"
	}
	base := strings.TrimRight(strings.TrimSpace(rawBase), "/")
	if base == "" {
		return nil, nil, fmt.Errorf("%s is required", urlName)
	}
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return nil, nil, fmt.Errorf("%s must be an http(s) URL with a host", urlName)
	}
	if entry.HostOnly {
		base = u.Scheme + "://" + u.Host
	}

	authIn := ""
	if entry.AuthTypeKey != "" {
		authIn = strings.ToLower(strings.TrimSpace(values[entry.AuthTypeKey]))
	}
	auth, ok := entry.AuthTypes[authIn]
	if !ok {
		return nil, nil, fmt.Errorf("auth type %q cannot be applied by the proxy agent; use %s", authIn, supportedAuthTypes(entry))
	}

	config := map[string]any{"base_url": base, "datasource_type": strings.ToLower(integrationType)}
	creds := map[string]string{}
	token := strings.TrimSpace(values[auth.TokenKey])
	switch {
	case auth.Type == "basic":
		user, pass := strings.TrimSpace(values[entry.UsernameKey]), values[entry.PasswordKey]
		if user == "" || pass == "" {
			return nil, nil, fmt.Errorf("%s and %s are required for basic auth", entry.UsernameKey, entry.PasswordKey)
		}
		config["auth_type"] = "basic"
		creds["username"], creds["password"] = user, pass
	case (auth.Type == "bearer" || auth.Type == "custom_header") && token == "" && auth.Optional:
		// No token: the forager adds no auth.
	case auth.Type == "bearer":
		if token == "" {
			return nil, nil, fmt.Errorf("%s is required for bearer auth", auth.TokenKey)
		}
		config["auth_type"] = "bearer"
		creds["bearer_token"] = token
	case auth.Type == "custom_header":
		if token == "" {
			return nil, nil, fmt.Errorf("%s is required for %s auth", auth.TokenKey, authIn)
		}
		prefix, err := expandHeaderPrefix(auth.Prefix, values)
		if err != nil {
			return nil, nil, err
		}
		config["auth_type"] = "custom_header"
		creds["custom_header_name"], creds["custom_header_value"] = auth.Header, prefix+token
	case auth.Type == "custom_headers":
		headers := map[string]string{}
		for name, key := range auth.Headers {
			v := strings.TrimSpace(values[key])
			if v == "" {
				return nil, nil, fmt.Errorf("%s is required", key)
			}
			headers[name] = v
		}
		raw, err := json.Marshal(headers)
		if err != nil {
			return nil, nil, err
		}
		config["auth_type"] = "custom_headers"
		creds["custom_headers"] = string(raw)
	}
	if entry.TLSSkipVerifyKey != "" && strings.EqualFold(strings.TrimSpace(values[entry.TLSSkipVerifyKey]), "true") {
		config["tls_skip_verify"] = true
	}
	probeSpec := entry.Probe
	if auth.Probe != nil {
		probeSpec = auth.Probe
	}
	if probeSpec != nil {
		path, err := expandProbePath(probeSpec.Path, values)
		if err != nil {
			return nil, nil, err
		}
		probe := map[string]any{"path": path}
		headers := map[string]any{}
		for name, key := range probeSpec.HeaderKeys {
			if v := strings.TrimSpace(values[key]); v != "" {
				headers[name] = v
			}
		}
		if len(headers) > 0 {
			probe["headers"] = headers
		}
		config["probe"] = probe
	}
	return config, creds, nil
}

// probePlaceholder is {key}, or {key:first} for the first entry of a
// comma-separated value (Observe's log_dataset_id may list several).
var probePlaceholder = regexp.MustCompile(`\{([a-z0-9_]+)(:first)?\}`)

// placeholderValue resolves one placeholder match against config values.
func placeholderValue(m string, values map[string]string) (key, value string) {
	sub := probePlaceholder.FindStringSubmatch(m)
	key, value = sub[1], strings.TrimSpace(values[sub[1]])
	if sub[2] != "" {
		first, _, _ := strings.Cut(value, ",")
		value = strings.TrimSpace(first)
	}
	return key, value
}

// expandProbePath fills a probe path's {key} placeholders from config values.
func expandProbePath(path string, values map[string]string) (string, error) {
	var missing string
	out := probePlaceholder.ReplaceAllStringFunc(path, func(m string) string {
		key, v := placeholderValue(m, values)
		if v == "" && missing == "" {
			missing = key
		}
		return url.PathEscape(v)
	})
	if missing != "" {
		return "", fmt.Errorf("%s is required", missing)
	}
	return out, nil
}

// expandHeaderPrefix fills a custom_header prefix's {key} placeholders from
// config values. Unlike a probe path nothing is escaped, so a value holding a
// control character is refused: a CR or LF would let it inject a header.
func expandHeaderPrefix(prefix string, values map[string]string) (string, error) {
	var bad error
	out := probePlaceholder.ReplaceAllStringFunc(prefix, func(m string) string {
		key, v := placeholderValue(m, values)
		switch {
		case bad != nil:
		case v == "":
			bad = fmt.Errorf("%s is required", key)
		case strings.ContainsFunc(v, unicode.IsControl):
			bad = fmt.Errorf("%s must not contain control characters", key)
		}
		return v
	})
	if bad != nil {
		return "", bad
	}
	return out, nil
}

func supportedAuthTypes(entry ForagerAuthEntry) string {
	var names []string
	for k := range entry.AuthTypes {
		if k != "" {
			names = append(names, k)
		}
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

// foragerHost is what the forager binds credentials to for an http-proxy
// datasource: base_url's origin, scheme://host:port, lower-cased, with the
// scheme's default port filled in. It must equal the forager's
// datasourceBinding, which checks it when opening the seal; both sides test
// against testdata/datasource_binding_vectors.json (mirrored in the forager
// repo). "" when base_url is not an absolute URL.
func foragerHost(config map[string]any) string {
	raw, _ := config["base_url"].(string)
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Hostname() == "" || u.Scheme == "" {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	port := u.Port()
	if port == "" {
		switch scheme {
		case "https", "wss":
			port = "443"
		case "http", "ws":
			port = "80"
		}
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if port == "" {
		return scheme + "://" + host
	}
	return scheme + "://" + net.JoinHostPort(host, port)
}

// encKeyID names a forager encryption key the way the forager does: the
// first 16 hex characters of the SHA-256 of the raw public key.
func encKeyID(pub []byte) string {
	sum := sha256.Sum256(pub)
	return hex.EncodeToString(sum[:8])
}

// sealForForager seals creds for datasource id and host to a forager's
// base64 X25519 public key.
func sealForForager(pubB64, id, host string, creds map[string]string) (blobB64, keyID string, err error) {
	pubBytes, err := base64.StdEncoding.DecodeString(pubB64)
	if err != nil || len(pubBytes) != 32 {
		return "", "", errors.New("the proxy agent reported an invalid encryption key")
	}
	var pub [32]byte
	copy(pub[:], pubBytes)
	plain, err := json.Marshal(sealedPlaintext{V: sealedCredentialsVersion, ID: id, Host: host, Creds: creds})
	if err != nil {
		return "", "", fmt.Errorf("marshaling credentials: %w", err)
	}
	sealed, err := box.SealAnonymous(nil, plain, &pub, rand.Reader)
	if err != nil {
		return "", "", fmt.Errorf("sealing credentials: %w", err)
	}
	return base64.StdEncoding.EncodeToString(sealed), encKeyID(pub[:]), nil
}

// foragerAgent is what the relay recorded about one connected forager.
type foragerAgent struct {
	AgentID               string
	SigningEnforced       bool
	SecretRefAllowlistSet bool
	EncPublicKey          string
	EncKeyID              string
}

// agentCapabilities mirrors relay-server's db.AgentCapabilities as stored in
// agent.connection_status->'capabilities'.
type agentCapabilities struct {
	SigningEnforced bool `json:"signing_enforced"` // absent reads as false
	// SecretRefAllowlistSet: the forager restricts which secret-manager refs
	// http-proxy datasources may read (absent reads as false).
	SecretRefAllowlistSet bool   `json:"secret_ref_allowlist_set"`
	EncPublicKey          string `json:"enc_public_key"`
	EncKeyID              string `json:"enc_key_id"`
	Connected             *bool  `json:"connected"`
	LastSeen              string `json:"last_seen"`
	// Sessions maps each live relay session to its last_seen. Replicas of
	// one forager share the agent row, so when present this decides liveness:
	// the agent is live while any session ticked within foragerLiveWindow.
	Sessions map[string]string `json:"sessions"`
}

// liveForagerAgentsFn is liveForagerAgents, swappable in tests.
var liveForagerAgentsFn = liveForagerAgents

// liveForagerAgents returns the account's foragers that are connected now:
// connected per their last session event and seen within foragerLiveWindow.
func liveForagerAgents(accountID string) ([]foragerAgent, error) {
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return nil, fmt.Errorf("integrations: database manager: %w", err)
	}
	var rows []struct {
		ID   string `db:"id"`
		Caps string `db:"caps"`
	}
	ctx, cancel := context.WithTimeout(context.Background(), foragerLookupTimeout)
	defer cancel()
	if err := dbms.Db.SelectContext(ctx, &rows, `
		SELECT id::text AS id, COALESCE(connection_status->'capabilities', '{}'::jsonb)::text AS caps
		FROM agent
		WHERE cloud_account_id = $1::uuid AND type = 'proxy'
	`, accountID); err != nil {
		return nil, fmt.Errorf("integrations: read proxy agents of account %s: %w", accountID, err)
	}
	return liveFromCapabilities(rows, time.Now()), nil
}

func liveFromCapabilities(rows []struct {
	ID   string `db:"id"`
	Caps string `db:"caps"`
}, now time.Time) []foragerAgent {
	var live []foragerAgent
	for _, r := range rows {
		var caps agentCapabilities
		if err := json.Unmarshal([]byte(r.Caps), &caps); err != nil {
			continue
		}
		if !capsLive(caps, now) {
			continue
		}
		live = append(live, foragerAgent{
			AgentID:               r.ID,
			SigningEnforced:       caps.SigningEnforced,
			SecretRefAllowlistSet: caps.SecretRefAllowlistSet,
			EncPublicKey:          caps.EncPublicKey,
			EncKeyID:              caps.EncKeyID,
		})
	}
	return live
}

// capsLive reports whether an agent row is live. With a per-session map, any
// session that ticked within foragerLiveWindow keeps it live — a replica's
// disconnect does not take the others down. Records from a relay without the
// map fall back to its connected flag and last_seen.
func capsLive(caps agentCapabilities, now time.Time) bool {
	fresh := func(ts string) bool {
		seen, err := time.Parse(time.RFC3339, ts)
		return err == nil && now.Sub(seen) <= foragerLiveWindow
	}
	if len(caps.Sessions) > 0 {
		for _, ts := range caps.Sessions {
			if fresh(ts) {
				return true
			}
		}
		return false
	}
	return caps.Connected != nil && *caps.Connected && fresh(caps.LastSeen)
}

// ForagerNotReadyError says why an account's forager cannot take sealed
// credentials, in words an admin can act on.
type ForagerNotReadyError struct {
	AccountID string
	Reason    string
}

func (e *ForagerNotReadyError) Error() string {
	return fmt.Sprintf("proxy agent for account %s: %s", e.AccountID, e.Reason)
}

// foragerForAccount returns the one forager that can take sealed credentials
// for the account, or a ForagerNotReadyError saying what to fix. v1 serves a
// forager-auth integration through exactly one forager per account.
func foragerForAccount(accountID string) (foragerAgent, error) {
	live, err := liveForagerAgentsFn(accountID)
	if err != nil {
		return foragerAgent{}, err
	}
	switch len(live) {
	case 0:
		return foragerAgent{}, &ForagerNotReadyError{AccountID: accountID,
			Reason: "no proxy agent is connected; install or start it, then save again"}
	case 1:
	default:
		ids := make([]string, 0, len(live))
		for _, a := range live {
			ids = append(ids, a.AgentID)
		}
		sort.Strings(ids)
		return foragerAgent{}, &ForagerNotReadyError{AccountID: accountID,
			Reason: fmt.Sprintf("%d proxy agents are connected (%s); this connection needs exactly one", len(live), strings.Join(ids, ", "))}
	}
	agent := live[0]
	if !foragerSealingEnabled() {
		// v1: credentials travel over TLS, as for Prometheus; the forager's
		// encryption key and signature checks are not required yet.
		return agent, nil
	}
	if agent.EncPublicKey == "" {
		return foragerAgent{}, &ForagerNotReadyError{AccountID: accountID,
			Reason: "the proxy agent is too old to accept encrypted credentials; update it, then save again"}
	}
	if !agent.SigningEnforced {
		return foragerAgent{}, &ForagerNotReadyError{AccountID: accountID,
			Reason: "the proxy agent does not verify Nudgebee's message signatures; set its signing public key, then save again"}
	}
	return agent, nil
}

// configValueMap is name → value for already-decrypted config values.
func configValueMap(values []IntegrationConfigValue) map[string]string {
	m := make(map[string]string, len(values))
	for _, v := range values {
		m[v.Name] = v.Value
	}
	return m
}

// sealForagerDatasource builds the `forager_datasource` value for an
// integration: its allow-listed config and, for each account, the credentials
// sealed to that account's forager for datasource id integrationID. values
// must be decrypted.
func sealForagerDatasource(integrationType, integrationID string, values []IntegrationConfigValue, accountIDs []string) (string, error) {
	targets := make(map[string]foragerAgent, len(accountIDs))
	for _, acc := range accountIDs {
		agent, err := foragerForAccount(acc)
		if err != nil {
			return "", err
		}
		targets[acc] = agent
	}
	if !foragerSealingEnabled() {
		return buildAtRestDatasource(integrationType, values)
	}
	return buildSealedDatasource(integrationType, integrationID, values, targets, nil)
}

// buildAtRestDatasource is the forager_datasource value when sealing is off:
// the allow-listed config, and the credentials encrypted with the server's
// key. values must be decrypted.
func buildAtRestDatasource(integrationType string, values []IntegrationConfigValue) (string, error) {
	entry, ok := foragerAuthTypes[strings.ToLower(integrationType)]
	if !ok {
		return "", fmt.Errorf("integrations: %s is not a forager-auth type", integrationType)
	}
	config, creds, err := buildForagerConfig(integrationType, entry, configValueMap(values))
	if err != nil {
		return "", err
	}
	v := foragerDatasourceValue{Config: config}
	if len(creds) > 0 {
		raw, err := json.Marshal(creds)
		if err != nil {
			return "", err
		}
		if v.Creds, err = common.Encrypt(string(raw)); err != nil {
			return "", fmt.Errorf("integrations: encrypt forager credentials: %w", err)
		}
	}
	out, err := json.Marshal(v)
	return string(out), err
}

// openAtRestCreds decrypts a forager_datasource value's at-rest credentials.
func openAtRestCreds(v foragerDatasourceValue) (map[string]string, error) {
	if v.Creds == "" {
		return nil, nil
	}
	raw, err := common.Decrypt(v.Creds)
	if err != nil {
		return nil, fmt.Errorf("integrations: decrypt forager credentials: %w", err)
	}
	var creds map[string]string
	if err := json.Unmarshal([]byte(raw), &creds); err != nil {
		return nil, fmt.Errorf("integrations: forager credentials are not valid JSON: %w", err)
	}
	return creds, nil
}

// parseForagerDatasource reads a stored `forager_datasource` value.
func parseForagerDatasource(raw string) (foragerDatasourceValue, error) {
	var v foragerDatasourceValue
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		return v, fmt.Errorf("integrations: forager_datasource is not valid JSON: %w", err)
	}
	if v.Config == nil {
		return v, errors.New("integrations: forager_datasource has no config")
	}
	return v, nil
}

// dropServerOwnedConfig removes config values only the server writes, so a
// client cannot set them and a UI that round-trips them does not fail the
// schema check.
func dropServerOwnedConfig(values []IntegrationConfigValue) []IntegrationConfigValue {
	out := values[:0:0]
	for _, v := range values {
		if strings.TrimSpace(v.Name) == ForagerDatasourceConfigName {
			continue
		}
		out = append(out, v)
	}
	return out
}

// foragerAccountStateFn is foragerAccountState, swappable in tests.
var foragerAccountStateFn = foragerAccountState

// foragerAccountState counts an account's proxy agents and its forager-auth
// integrations in vm_agent mode.
func foragerAccountState(accountID string) (agents, httpDatasources int, err error) {
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return 0, 0, fmt.Errorf("integrations: database manager: %w", err)
	}
	types := make([]string, 0, len(foragerAuthTypes))
	for t := range foragerAuthTypes {
		types = append(types, t)
	}
	ctx, cancel := context.WithTimeout(context.Background(), foragerLookupTimeout)
	defer cancel()
	err = dbms.Db.QueryRowContext(ctx, `
		SELECT
		  (SELECT count(*) FROM agent WHERE cloud_account_id = $1::uuid AND type = 'proxy'),
		  (SELECT count(*) FROM integrations i
		     JOIN integrations_cloud_accounts ica ON ica.integration_id = i.id
		    WHERE ica.cloud_account_id = $1::uuid AND lower(i.type) = ANY($2)
		      AND EXISTS (SELECT 1 FROM integration_config_values v
		                   WHERE v.integration_id = i.id AND v.name = 'connection_mode' AND v.value = 'vm_agent'))
	`, accountID, pq.Array(types)).Scan(&agents, &httpDatasources)
	if err != nil {
		return 0, 0, fmt.Errorf("integrations: read proxy agents of account %s: %w", accountID, err)
	}
	return agents, httpDatasources, nil
}

// refuseSecondForager refuses a new proxy agent for an account that already
// has one serving HTTP datasources through it.
func refuseSecondForager(accountID string) error {
	agents, httpDatasources, err := foragerAccountStateFn(accountID)
	if err != nil {
		return err
	}
	if agents > 0 && httpDatasources > 0 {
		return &ForagerNotReadyError{AccountID: accountID, Reason: fmt.Sprintf(
			"this account already has a proxy agent serving %d HTTP integration(s); one proxy agent per account is supported", httpDatasources)}
	}
	return nil
}

// secretManagerSources are credential sources that make the forager read a
// secret from the customer's secret manager by reference.
var secretManagerSources = map[string]bool{"aws_sm": true, "gcp_sm": true, "azure_kv": true}

// isHTTPProxyIntegration reports whether a proxy integration is served by the
// forager's http proxy.
func isHTTPProxyIntegration(integrationType string) bool {
	t := strings.ToLower(integrationType)
	if t == "http_proxy" {
		return true
	}
	m, ok := dualModeProxyMapping[t]
	return ok && m.ProxyType == "http-proxy"
}

// httpProxyURLKeys names the config value holding the URL a legacy
// forager-served HTTP type sends requests to; forager-auth types use their
// table entry's URLKey.
var httpProxyURLKeys = map[string]string{
	"http_proxy": "base_url", "prometheus": "prometheus_url", "loki": "loki_url", "signoz": "signoz_url",
}

func httpProxyURLKey(integrationType string) string {
	t := strings.ToLower(integrationType)
	if k, ok := httpProxyURLKeys[t]; ok {
		return k
	}
	return foragerAuthTypes[t].URLKey
}

// secretRefRepointed reports whether a save introduces or re-points a
// secret-manager reference: a new integration that uses one, or an edit that
// changes the reference, the credential source or the URL it is sent to.
func secretRefRepointed(integrationType string, isUpdate bool, stored, sent []IntegrationConfigValue) bool {
	if !isUpdate {
		return true
	}
	before, after := configValueMap(stored), configValueMap(sent)
	for _, name := range []string{"secret_ref", "credential_source", httpProxyURLKey(integrationType)} {
		if v, ok := after[name]; ok && name != "" && strings.TrimSpace(v) != strings.TrimSpace(before[name]) {
			return true
		}
	}
	return false
}

// linkedAccountsFn returns the accounts an integration is linked to now;
// swappable in tests.
var linkedAccountsFn = linkedAccounts

func linkedAccounts(integrationID string) ([]string, error) {
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return nil, fmt.Errorf("integrations: database manager: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), foragerLookupTimeout)
	defer cancel()
	var ids []string
	if err := dbms.Db.SelectContext(ctx, &ids,
		`SELECT cloud_account_id::text FROM integrations_cloud_accounts WHERE integration_id = $1::uuid`, integrationID); err != nil {
		return nil, fmt.Errorf("integrations: read linked accounts of %s: %w", integrationID, err)
	}
	return ids, nil
}

// refuseUnrestrictedSecretRef refuses a new or re-pointed secret-manager
// reference on an HTTP datasource served by a forager without a
// secret_ref_allowlist: whoever edits the integration chooses both the URL and
// the secret, so an unrestricted forager would send any secret its cloud role
// can read to a server of their choosing. Rows saved before the upgrade keep
// working; the forager still resolves them for the types that had refs before.
func refuseUnrestrictedSecretRef(integrationType, integrationID string, isUpdate bool, stored, sent []IntegrationConfigValue, accountIDs []string) error {
	values := sent
	if isUpdate {
		values = overlayOnStored(stored, sent)
	}
	if !isHTTPProxyIntegration(integrationType) || !IsProxyIntegration(integrationType, values) {
		return nil
	}
	if !secretManagerSources[strings.ToLower(strings.TrimSpace(configValueMap(values)["credential_source"]))] {
		return nil
	}
	// Re-pointed: every linked account's forager must restrict refs. Not
	// re-pointed: only accounts this save newly links — the same ref now in
	// front of another forager and another cloud role.
	check := accountIDs
	if !secretRefRepointed(integrationType, isUpdate, stored, sent) {
		before, err := linkedAccountsFn(integrationID)
		if err != nil {
			return err
		}
		was := make(map[string]bool, len(before))
		for _, a := range before {
			was[a] = true
		}
		check = nil
		for _, a := range accountIDs {
			if !was[a] {
				check = append(check, a)
			}
		}
	}
	for _, acc := range check {
		live, err := liveForagerAgentsFn(acc)
		if err != nil {
			return err
		}
		if len(live) == 0 {
			return &ForagerNotReadyError{AccountID: acc, Reason: "no proxy agent is connected to confirm it restricts secret references; start it, then save again"}
		}
		for _, a := range live {
			if !a.SecretRefAllowlistSet {
				return &ForagerNotReadyError{AccountID: acc, Reason: "the proxy agent has no secret_ref_allowlist, so it would hand any secret it can read to this URL; " +
					"set secret_ref_allowlist in its forager.yaml (or use credentials stored in Nudgebee), then save again"}
			}
		}
	}
	return nil
}
