package runtime

// Credential-only connectivity probe. A config that names a provider and its
// credentials but no model anywhere (the v2 "Add credentials" form saves the
// credential first and attaches models afterwards) cannot run the chat ping in
// probeOne — every provider's chat API takes the model in the request. So the
// credential is verified with the provider's cheapest authenticated read
// instead: a model listing, or an identity call. None of these generate text,
// so nothing is billed.
//
// What this proves: the key / access key is accepted by the provider at the
// configured endpoint. What it cannot prove: that a particular model is
// enabled for it (Bedrock model access, Azure deployment names, OpenAI keys
// restricted to specific models). That remains the per-model probe's job when
// a model is added.
//
// The AI Gateway has the same idea for ITS provider configs
// (llm/gateway/configtest — different config keys, runs from the gateway's
// network, SSRF-guarded). The two are not shared code (separate Go modules);
// when a provider's listing URL or auth header changes, update both.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	awsbedrock "github.com/aws/aws-sdk-go-v2/service/bedrock"
)

// credentialProbeSource labels the single ProbeResult a credential-only test
// returns, where a model probe would carry "global" / "tier-…" / "agent-…".
const credentialProbeSource = "credential"

// anthropicModelsVersion is the anthropic-version header the models listing
// requires.
const anthropicModelsVersion = "2023-06-01"

// azureModelsAPIVersion is the api-version the Azure OpenAI models listing is
// called with when the config carries none (the v1 chat style needs none).
const azureModelsAPIVersion = "2024-10-21"

// Hosts for providers whose config has no endpoint field that would point the
// listing elsewhere. Variables so tests can aim them at an httptest server.
var (
	googleAIBaseURL      = "https://generativelanguage.googleapis.com"
	huggingFaceWhoAmIURL = "https://huggingface.co/api/whoami-v2"
)

// errCredentialUntestable marks a credential that cannot be verified without a
// model: a custom gateway with no model listing, a Hugging Face endpoint whose
// token need not be a Hub token, SageMaker (endpoint-only) and Vertex AI (ADC).
// Reported as Untestable, not as a failure — same as Vertex AI in probeOne.
var errCredentialUntestable = errors.New("credential cannot be verified without a model")

// The endpoint a credential probe dials is typed by a tenant admin, and the
// probe runs from llm-server's network. The chat probe has always dialled the
// same endpoints, but it never echoes a response body; this probe does (the
// provider's wording is what api-server humanizes), so without a guard an
// admin could point it at an internal service and read its error page. Two
// rules, both decided at dial time on the address actually being connected to
// (a separate lookup could be rebound between check and dial):
//   - link-local (the cloud metadata endpoint) and the unspecified address are
//     never dialled;
//   - a private / loopback target is dialled (self-hosted vLLM/Ollama live
//     there, exactly as the runtime reaches them) but its body is withheld.
//
// credentialLoopbackIsPrivate lets the package tests, whose httptest servers
// sit on 127.0.0.1, read the bodies they assert on.
var credentialLoopbackIsPrivate = true

// credentialTarget records what the dialer learned about the connection.
type credentialTarget struct{ private atomic.Bool }

// probeAddrClass classifies the IP:port the dialer is about to connect to.
func probeAddrClass(address string) (private bool, err error) {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return false, err
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false, fmt.Errorf("credential probe: unexpected non-IP dial address %q", host)
	}
	if ip.IsUnspecified() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
		return true, fmt.Errorf("credential probe: refusing to dial %s (link-local / unspecified address)", host)
	}
	if ip.IsLoopback() {
		return credentialLoopbackIsPrivate, nil
	}
	return ip.IsPrivate(), nil
}

// credentialHTTPClient returns the probe's client — the config's OAuth /
// extra-header transport when one applies, else a plain one — with the
// classifying dialer underneath and the URL logger on top, like the model
// probe's clients. Fails closed: a transport the dialer cannot be installed
// under is an error, not a probe without the guard.
func credentialHTTPClient(authClient *http.Client) (*http.Client, *credentialTarget, error) {
	target := &credentialTarget{}
	dialer := &net.Dialer{
		Timeout: 8 * time.Second,
		Control: func(_, address string, _ syscall.RawConn) error {
			private, err := probeAddrClass(address)
			if err != nil {
				return err
			}
			if private {
				target.private.Store(true)
			}
			return nil
		},
	}
	var base *http.Transport
	if t, ok := http.DefaultTransport.(*http.Transport); ok {
		base = t.Clone()
	} else {
		// Something wrapped the default transport (tracing libraries do). The
		// probe needs only proxy settings and sane timeouts from it.
		base = &http.Transport{Proxy: http.ProxyFromEnvironment, ForceAttemptHTTP2: true, TLSHandshakeTimeout: 10 * time.Second}
	}
	base.DialContext = dialer.DialContext

	client := &http.Client{Timeout: defaultLLMHTTPTimeout, Transport: base}
	if authClient != nil {
		at, ok := authClient.Transport.(*llmAuthTransport)
		if !ok {
			return nil, nil, fmt.Errorf("credential probe: cannot install the dial guard under %T", authClient.Transport)
		}
		withDialer := *at
		withDialer.base = base
		clone := *authClient
		clone.Transport = &withDialer
		client = &clone
	}
	return wrapProbeURLLogging(client), target, nil
}

// hasAnyModelConfigured reports whether cfg names a model anywhere: the
// global primary / fallbacks, a tier model, a per-agent model, or a fallback
// slot / reference. Tuning keys such as llm_model_context_size are not models.
func hasAnyModelConfigured(cfg map[string]string) bool {
	for k, v := range cfg {
		if strings.TrimSpace(v) == "" {
			continue
		}
		switch {
		case k == cfgKeyModel || k == cfgKeyFallbacks,
			strings.HasPrefix(k, cfgKeyModel+"_"), strings.HasPrefix(k, cfgKeyFallbacks+"_"),
			strings.HasPrefix(k, "llm_tier_model_"),
			strings.HasPrefix(k, llmFallbackRefSourceKey), strings.HasPrefix(k, llmFallbackRefModelKey),
			strings.HasPrefix(k, llmFallbackProviderKey), strings.HasPrefix(k, llmFallbackModelKey):
			return true
		}
	}
	return false
}

// probeCredential verifies cfg's credentials with the provider without naming
// a model. It returns one ProbeResult with an empty Model and the
// "credential" source.
func probeCredential(ctx context.Context, cfg map[string]string) ProbeResult {
	provider := strings.ToLower(strings.TrimSpace(cfg[cfgKeyProvider]))
	res := ProbeResult{Provider: provider, Source: credentialProbeSource}
	var err error
	switch provider {
	case "openai", ProviderCustom:
		err = probeOpenAICredential(ctx, cfg)
	case "azure":
		err = probeAzureCredential(ctx, cfg)
	case "anthropic":
		err = probeAnthropicCredential(ctx, cfg)
	case "googleai":
		err = probeGoogleAICredential(ctx, cfg)
	case "huggingface":
		err = probeHuggingFaceCredential(ctx, cfg)
	case "bedrock":
		err = probeBedrockCredential(ctx, cfg)
	case "sagemaker", "vertexai":
		err = errCredentialUntestable
	default:
		err = fmt.Errorf("unknown llm_provider %q", provider)
	}
	switch {
	case errors.Is(err, errCredentialUntestable):
		res.OK, res.Untestable = true, true
	case err != nil:
		res.Error = err.Error()
	default:
		res.OK = true
	}
	return res
}

// credentialGET performs one authenticated GET and classifies the response.
// 2xx accepts the credential. When missingIsUntestable is set, a 404 / 405 /
// 501 means the endpoint simply has no listing (custom gateways) rather than a
// rejected credential. Everything else — 401 / 403 above all — is reported
// with the status line and a short body excerpt for api-server to humanize;
// the excerpt is withheld when the dialer landed on a private address (see
// credentialLoopbackIsPrivate).
//
// Credentials travel in headers, never in the URL, so the probe URL log line
// (wrapProbeURLLogging) is safe.
func credentialGET(ctx context.Context, client *http.Client, target *credentialTarget, endpointURL string, headers map[string]string, missingIsUntestable bool) error {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpointURL, nil)
	if err != nil {
		return fmt.Errorf("credential probe: build request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("credential probe: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
	excerpt := func() string {
		if target != nil && target.private.Load() {
			return "response body withheld (private address)"
		}
		return bodySnippet(body)
	}

	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return nil
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return fmt.Errorf("HTTP %d %s: %s", resp.StatusCode, http.StatusText(resp.StatusCode), excerpt())
	case missingIsUntestable && (resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed || resp.StatusCode == http.StatusNotImplemented):
		return errCredentialUntestable
	default:
		return fmt.Errorf("HTTP %d %s: %s", resp.StatusCode, http.StatusText(resp.StatusCode), excerpt())
	}
}

// bodySnippet collapses a response body to one short line so the error stays
// readable in a toast but keeps the provider's own wording (which api-server's
// humanizeProviderError matches on, e.g. "API key not valid").
func bodySnippet(b []byte) string {
	s := strings.Join(strings.Fields(string(b)), " ")
	if len(s) > 300 {
		s = s[:300] + "…"
	}
	if s == "" {
		return "no response body"
	}
	return s
}

// probeOpenAICredential lists models at the OpenAI (or custom OpenAI-compatible)
// base URL. Mirrors newOpenAIFromConfig / newCustomFromConfig: a custom
// provider must name its endpoint (defaulting to api.openai.com would pass a
// valid OpenAI key against the wrong service) and gets the OAuth / extra-header
// transport; plain openai uses its static key.
func probeOpenAICredential(ctx context.Context, cfg map[string]string) error {
	isCustom := strings.EqualFold(cfg[cfgKeyProvider], ProviderCustom)
	base := strings.TrimSpace(cfg[cfgKeyAPIEndpoint])
	if base == "" {
		if isCustom {
			return fmt.Errorf("llm provider %q requires llm_provider_api_endpoint (e.g. https://openrouter.ai/api/v1)", ProviderCustom)
		}
		base = "https://api.openai.com/v1"
	}
	var authClient *http.Client
	oauthMode := false
	if isCustom {
		var err error
		authClient, oauthMode, err = probeAuthHTTPClient(cfg)
		if err != nil {
			return err
		}
	}
	headers := map[string]string{}
	if !oauthMode {
		headers["Authorization"] = "Bearer " + cfg[cfgKeyAPIKey]
	}
	client, target, err := credentialHTTPClient(authClient)
	if err != nil {
		return err
	}
	// A custom gateway may not implement the listing at all; that is not a
	// rejected credential, it just needs a model to be verified.
	return credentialGET(ctx, client, target, strings.TrimRight(base, "/")+"/models", headers, isCustom)
}

// probeAzureCredential lists the models the Azure OpenAI resource can serve —
// the documented data-plane listing, which takes the resource key in the
// api-key header (or the Entra ID bearer the OAuth transport presents) and
// works for both the v1 and classic chat styles. Other Azure AI hosts (Foundry
// project endpoints) may not serve this path: a 404 there means "no listing",
// not a rejected key, so it is reported untestable; a bad key is a 401 on
// every host and still fails.
func probeAzureCredential(ctx context.Context, cfg map[string]string) error {
	endpoint := normalizeAzureEndpoint(cfg[cfgKeyAPIEndpoint])
	if endpoint == "" {
		return errors.New("azure provider requires llm_provider_api_endpoint (e.g. https://<resource>.openai.azure.com)")
	}
	authClient, oauthMode, err := probeAuthHTTPClient(cfg)
	if err != nil {
		return err
	}
	headers := map[string]string{}
	if !oauthMode {
		if strings.TrimSpace(cfg[cfgKeyAPIKey]) == "" {
			return errors.New("azure provider requires llm_provider_api_key or Entra ID (llm_auth_type=oauth_client_credentials) settings")
		}
		headers["api-key"] = cfg[cfgKeyAPIKey]
	}
	version := strings.TrimSpace(cfg[cfgKeyAPIVersion])
	if version == "" {
		version = azureModelsAPIVersion
	}
	client, target, err := credentialHTTPClient(authClient)
	if err != nil {
		return err
	}
	return credentialGET(ctx, client, target, endpoint+"/openai/models?api-version="+url.QueryEscape(version), headers, true)
}

// probeAnthropicCredential lists models at api.anthropic.com (or the configured
// endpoint, which the chat client treats as the /v1 base as well).
func probeAnthropicCredential(ctx context.Context, cfg map[string]string) error {
	base := strings.TrimSpace(cfg[cfgKeyAPIEndpoint])
	if base == "" {
		base = "https://api.anthropic.com/v1"
	}
	headers := map[string]string{
		"x-api-key":         cfg[cfgKeyAPIKey],
		"anthropic-version": anthropicModelsVersion,
	}
	client, target, err := credentialHTTPClient(nil)
	if err != nil {
		return err
	}
	return credentialGET(ctx, client, target, strings.TrimRight(base, "/")+"/models", headers, false)
}

// probeGoogleAICredential lists models on the Gemini API. The key goes in the
// x-goog-api-key header — the query-string form would put it in every URL log.
func probeGoogleAICredential(ctx context.Context, cfg map[string]string) error {
	base := strings.TrimSpace(cfg[cfgKeyAPIEndpoint])
	if base == "" {
		base = googleAIBaseURL
	}
	headers := map[string]string{"x-goog-api-key": cfg[cfgKeyAPIKey]}
	client, target, err := credentialHTTPClient(nil)
	if err != nil {
		return err
	}
	return credentialGET(ctx, client, target, strings.TrimRight(base, "/")+"/v1beta/models", headers, false)
}

// probeHuggingFaceCredential checks the token against the Hub's identity
// endpoint. A config with its own endpoint (a Dedicated Endpoint or a
// self-hosted server) may be secured by something other than a Hub token, so
// it is left for the per-model probe.
func probeHuggingFaceCredential(ctx context.Context, cfg map[string]string) error {
	if strings.TrimSpace(cfg[cfgKeyAPIEndpoint]) != "" {
		return errCredentialUntestable
	}
	headers := map[string]string{"Authorization": "Bearer " + cfg[cfgKeyAPIKey]}
	client, target, err := credentialHTTPClient(nil)
	if err != nil {
		return err
	}
	return credentialGET(ctx, client, target, huggingFaceWhoAmIURL, headers, false)
}

// probeBedrockCredential calls ListFoundationModels in the configured region —
// the call AWS's own getting-started guide uses to check Bedrock auth and
// permissions. The region is required: without it the probe would silently
// use the pod's own AWS environment.
func probeBedrockCredential(ctx context.Context, cfg map[string]string) error {
	if strings.TrimSpace(cfg[cfgKeyRegion]) == "" {
		return errors.New("bedrock provider requires llm_provider_region (e.g. us-east-1)")
	}
	awsCfg, err := bedrockAWSConfig(ctx, cfg)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	if _, err := awsbedrock.NewFromConfig(awsCfg).ListFoundationModels(ctx, &awsbedrock.ListFoundationModelsInput{}); err != nil {
		return fmt.Errorf("bedrock: %w", err)
	}
	return nil
}
