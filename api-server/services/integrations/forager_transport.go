package integrations

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"nudgebee/services/common"
	"nudgebee/services/integrations/core"
	"nudgebee/services/integrations/promforager"
)

// ErrForagerTransportMissing is returned when a config reached through a
// forager has no transport attached: the request is refused rather than
// dialled from this process.
var ErrForagerTransportMissing = errors.New("this integration is reached through the proxy agent, but no proxy transport was attached; refusing to connect directly")

// foragerRoundTripper sends requests built against an integration's own
// base URL through the account's forager (#44486). The forager holds that
// base URL as the datasource's base_url, so only the part of the path after
// it, and the query, are sent. Requests for any other host are refused, and
// the headers the provider's table entry names (core.ForagerHeaderRules) are
// dropped: the forager adds the credentials it holds, and none travel with
// the request — except a login-flow provider's short-lived token.
type foragerRoundTripper struct {
	base  *url.URL
	strip []string
	next  http.RoundTripper
}

// newForagerRoundTripper reaches baseURL through accountID's forager
// datasource datasourceKey, removing strip from every request.
func newForagerRoundTripper(baseURL, accountID, datasourceKey, agentType string, strip []string) (http.RoundTripper, error) {
	u, err := url.Parse(strings.TrimRight(strings.TrimSpace(baseURL), "/"))
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("invalid base URL for the proxy agent: %q", baseURL)
	}
	if agentType == "" {
		agentType = "proxy"
	}
	return foragerRoundTripper{base: u, strip: strip, next: promforager.NewTransport(accountID, datasourceKey, agentType)}, nil
}

func (t foragerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if !strings.EqualFold(req.URL.Host, t.base.Host) || req.URL.Scheme != t.base.Scheme {
		return nil, fmt.Errorf("proxy agent: refusing a request for %s://%s; this datasource only reaches %s://%s",
			req.URL.Scheme, req.URL.Host, t.base.Scheme, t.base.Host)
	}
	// Cut on the escaped form so an encoded "/" (%2F) in a segment — a label
	// key like app.kubernetes.io/name in a tag path — stays one segment.
	relEsc, underBase := strings.CutPrefix(req.URL.EscapedPath(), t.base.EscapedPath())
	if !underBase || (relEsc != "" && !strings.HasPrefix(relEsc, "/")) {
		return nil, fmt.Errorf("proxy agent: path %q is outside the datasource's base path %q", req.URL.Path, t.base.Path)
	}
	rel, err := url.PathUnescape(relEsc)
	if err != nil {
		return nil, fmt.Errorf("proxy agent: invalid path %q: %w", relEsc, err)
	}

	out := req.Clone(req.Context())
	out.URL = &url.URL{Path: rel, RawPath: relEsc, RawQuery: req.URL.RawQuery}
	for _, h := range t.strip {
		out.Header.Del(h)
	}
	return t.next.RoundTrip(out)
}

// Connection modes of an integration that can be reached through the
// account's proxy agent (#44486).
const (
	ConnectionModeKey     = "connection_mode"
	ConnectionModeDirect  = "direct"
	ConnectionModeVMAgent = "vm_agent"
)

// connectionModeProperty is the connection_mode schema field for provider.
func connectionModeProperty(provider string) core.IntegrationSchemaProperty {
	return core.IntegrationSchemaProperty{
		Type: core.ToolSchemaTypeString,
		Description: "How Nudgebee reaches " + provider + ": directly, or through the proxy agent running in your network " +
			"(for one Nudgebee cannot reach). Through the proxy agent, the credentials are encrypted so only that agent can read them.",
		Enum:    []any{ConnectionModeDirect, ConnectionModeVMAgent},
		Default: ConnectionModeDirect, Priority: 92, IsTestable: true,
	}
}

// IsViaForager reports whether an integration's config values set
// connection_mode=vm_agent.
func IsViaForager(values []core.IntegrationConfigValue) bool {
	for _, v := range values {
		if v.Name == ConnectionModeKey {
			return strings.TrimSpace(v.Value) == ConnectionModeVMAgent
		}
	}
	return false
}

// ForagerTransportFor is the transport that reaches baseURL through
// accountID's proxy agent, for the saved integration integrationID with
// config values. The datasource key is the integration id unless the agent
// registered the datasource itself.
func ForagerTransportFor(integrationType, integrationID string, values []core.IntegrationConfigValue, accountID, baseURL string) (http.RoundTripper, error) {
	plain := make(map[string]string, len(values))
	for _, v := range values {
		plain[v.Name] = v.Value
	}
	strip, ok := core.ForagerHeaderRules(integrationType, plain)
	if !ok {
		return nil, fmt.Errorf("%s cannot be reached through the proxy agent", integrationType)
	}
	if accountID == "" {
		return nil, errors.New("account_id is required to reach an integration through the proxy agent")
	}
	key, agentType := "", ""
	for _, v := range values {
		switch v.Name {
		case "datasource_key":
			key = strings.TrimSpace(v.Value)
		case "agent_type":
			agentType = strings.TrimSpace(v.Value)
		}
	}
	if key == "" {
		key = integrationID
	}
	if key == "" {
		return nil, errors.New("this integration is not saved yet; save it before querying it through the proxy agent")
	}
	return newForagerRoundTripper(baseURL, accountID, key, agentType, strip)
}

// foragerHTTPOptions are the client options of a provider config: the
// forager transport when it is reached through the proxy agent (a missing
// transport is refused, never dialled directly), otherwise TLS verification
// as configured.
func foragerHTTPOptions(viaForager bool, transport http.RoundTripper, insecureSkipVerify bool) ([]common.HttpOption, error) {
	if viaForager {
		if transport == nil {
			return nil, ErrForagerTransportMissing
		}
		return []common.HttpOption{common.HttpWithClient(&http.Client{Transport: transport})}, nil
	}
	if insecureSkipVerify {
		return []common.HttpOption{common.HttpWithInsecureSkipVerify()}, nil
	}
	return nil, nil
}
