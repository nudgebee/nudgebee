package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/maximhq/bifrost/core/schemas"

	"nudgebee/llm-gateway/auth"
	"nudgebee/llm-gateway/common"
	"nudgebee/llm-gateway/config"
	"nudgebee/llm-gateway/edgeerr"
	"nudgebee/llm-gateway/metering"
	"nudgebee/llm-gateway/ratelimit"
	"nudgebee/llm-gateway/routing"
	"nudgebee/llm-gateway/security/egressfilter"
	"nudgebee/llm-gateway/settings"
)

// routeStage resolves the requested (provider, model) to a target via the routing
// engine and, when a rule resolves a different model, rewrites ONLY the model
// field/segment (faithful — not a schema translation). It runs first so downstream
// stages (limits, creds) see the resolved target.
type routeStage struct{ router routing.Resolver }

func (routeStage) Name() string { return "route" }

func (s routeStage) Handle(rc *RequestContext) (bool, error) {
	rc.Decision = s.router.Resolve(routing.Input{
		Provider: string(rc.Provider), Model: rc.Model,
		TenantID: rc.Identity.TenantID, UserID: rc.Identity.UserID,
	})
	// A block rule matched: reject with a clear 403 instead of forwarding.
	if rc.Decision.Denied {
		msg := fmt.Sprintf("Model %q is not permitted for your organization.", rc.Decision.RequestedModel)
		if alt := rc.Decision.ResolvedModel; alt != "" {
			msg = fmt.Sprintf("%s Use %q instead.", msg, alt)
		}
		rc.RejectReason = "blocked"
		edgeerr.Write(rc.Gin, rc.errorShape(), http.StatusForbidden, "model_not_allowed", msg)
		return true, nil
	}
	// Cross-provider substitution: the translate path (in the handler) parses the
	// original client body and builds a fresh request for the resolved provider, so
	// the body/path must be left untouched here — rewriting the model in an
	// Anthropic body to a Gemini id would corrupt it before the parser runs.
	if rc.Decision.Reason == routing.ReasonSubstitute {
		return false, nil
	}
	if rc.Decision.ResolvedModel != rc.Decision.RequestedModel {
		rc.Body, rc.Path = rewriteModel(rc.Provider, rc.Body, rc.Path, rc.Decision.ResolvedModel)
		rc.Model = rc.Decision.ResolvedModel
	}
	return false, nil
}

// ratelimitStage rejects (429) requests over a configured quota, keyed by identity.
// It reserves the request pre-call; token/cost usage is reconciled post-response by
// the metering step. A no-op for unlimited callers.
type ratelimitStage struct {
	limiter *ratelimit.Limiter
	pricer  *metering.Pricer
}

func (ratelimitStage) Name() string { return "ratelimit" }

func (s ratelimitStage) Handle(rc *RequestContext) (bool, error) {
	if !s.limiter.Enabled() {
		return false, nil
	}
	// Quotas match the routed target, as policyStage judges it, or the name the client asked
	// for: an alias to a capped model counts against that model (invariant 1).
	provider, model := routedTarget(rc)
	scope := quotaScope(rc.Identity, rc.Decision, provider, model)
	// Slots first: a request refused for being one too many in flight must not also use
	// up a requests-per-window unit, which can't be given back.
	release, ex := s.limiter.Acquire(rc.Ctx, scope, uuid.NewString())
	if ex != nil {
		rc.RejectReason = "rate_limited"
		rc.Gin.Header("Retry-After", "1")
		edgeerr.Write(rc.Gin, rc.errorShape(), http.StatusTooManyRequests, "rate_limit_exceeded",
			fmt.Sprintf("too many requests in flight for %s (limit %d at once); retry when one finishes", ex.Scope, int64(ex.Limit)))
		return true, nil
	}
	rc.releaseSlots = release
	var est func() ratelimit.Estimate
	if config.Config.QuotaHolds {
		est = func() ratelimit.Estimate { return quotaEstimate(s.pricer, rc, model) }
	}
	hold, ex := s.limiter.Reserve(rc.Ctx, scope, est)
	if ex == nil {
		rc.quotaHold = hold
		return false, nil
	}
	rc.ReleaseSlots()
	if ex.Unavailable {
		// The cost counter couldn't be read; refuse rather than let spend run unchecked.
		rc.RejectReason = "quota_unavailable"
		rc.Gin.Header("Retry-After", strconv.Itoa(heldRetryAfterSecs))
		edgeerr.Write(rc.Gin, rc.errorShape(), http.StatusServiceUnavailable, "quota_unavailable",
			fmt.Sprintf("%s limit for %s can't be checked right now; retry shortly", ex.Metric, ex.Scope))
		return true, nil
	}
	rc.RejectReason = "rate_limited"
	if ex.Held {
		// At cap only because of holds by requests in flight: budget frees as they settle.
		rc.QuotaHeld = true
		rc.Gin.Header("Retry-After", strconv.Itoa(heldRetryAfterSecs))
		edgeerr.Write(rc.Gin, rc.errorShape(), http.StatusTooManyRequests, "rate_limit_exceeded",
			fmt.Sprintf("%s limit for %s (%s window) is reserved by requests in progress; retry shortly",
				ex.Metric, ex.Scope, ex.Period))
		return true, nil
	}
	reset := ratelimit.ResetAt(ex.Period, time.Now())
	if secs := int(time.Until(reset).Seconds()) + 1; secs > 0 {
		rc.Gin.Header("Retry-After", strconv.Itoa(secs))
	}
	edgeerr.Write(rc.Gin, rc.errorShape(), http.StatusTooManyRequests, "rate_limit_exceeded",
		fmt.Sprintf("%s limit exceeded for %s (%s window); resets at %s",
			ex.Metric, ex.Scope, ex.Period, common.PresentationTime(reset)))
	return true, nil
}

// releaseHold refunds the request's quota hold unless meter already settled it.
func (rc *RequestContext) releaseHold() { rc.quotaHold.Release() }

// Retry-After for a refusal caused only by in-flight holds, which free within seconds.
const heldRetryAfterSecs = 5

// Output tokens held per request: max_tokens when smaller, else this. A longer reply can
// overrun the cap by the excess (bounded; settled to the actual afterwards).
const maxHeldOutputTokens = 4096

// quotaEstimate is a request's expected use: prompt ≈ body bytes / 4, plus the reply's
// max tokens (capped) for generative calls, priced at the routed model's rate.
func quotaEstimate(p *metering.Pricer, rc *RequestContext, model string) ratelimit.Estimate {
	in, out := len(rc.Body)/4, 0
	embeddings := rc.Endpoint == auth.EndpointEmbeddings
	if !embeddings {
		out = min(requestedMaxTokens(rc.Body), maxHeldOutputTokens)
	}
	e := ratelimit.Estimate{Tokens: int64(in + out)}
	if p != nil {
		e.CostUSD = estimateCostUSD(p, rc.Identity.TenantID, model, in, out, embeddings)
	}
	return e
}

// estimateCostUSD prices the prompt at the cached-input rate (a lower bound: caching
// clients mostly send cache reads), or the full rate for embeddings or a model with none.
func estimateCostUSD(p interface {
	CostUSD(tenantID, model string, input, output, cacheRead, cacheWrite int) float64
}, tenantID, model string, in, out int, embeddings bool) float64 {
	prompt := 0.0
	if !embeddings {
		prompt = p.CostUSD(tenantID, model, 0, 0, in, 0)
	}
	if prompt == 0 {
		prompt = p.CostUSD(tenantID, model, in, 0, 0, 0)
	}
	return prompt + p.CostUSD(tenantID, model, 0, out, 0, 0)
}

// requestedMaxTokens reads the reply cap from an OpenAI, Anthropic, Responses or Gemini
// body; maxHeldOutputTokens when absent.
func requestedMaxTokens(body []byte) int {
	// Skip parsing a large body that names no reply cap (max_*, or Gemini's maxOutputTokens).
	if !bytes.Contains(body, []byte(`"max_`)) && !bytes.Contains(body, []byte(`"maxOutputTokens"`)) {
		return maxHeldOutputTokens
	}
	var r struct {
		MaxTokens           *int `json:"max_tokens"`
		MaxCompletionTokens *int `json:"max_completion_tokens"`
		MaxOutputTokens     *int `json:"max_output_tokens"`
		GenerationConfig    struct {
			MaxOutputTokens *int `json:"maxOutputTokens"`
		} `json:"generationConfig"`
	}
	if json.Unmarshal(body, &r) == nil {
		for _, v := range []*int{r.MaxCompletionTokens, r.MaxTokens, r.MaxOutputTokens, r.GenerationConfig.MaxOutputTokens} {
			if v != nil && *v > 0 {
				return *v
			}
		}
	}
	return maxHeldOutputTokens
}

// quotaScope is the scope a request's quotas are checked (pre-call) and reconciled
// (post-call) against: the served provider/model plus what the client asked for.
func quotaScope(id auth.Identity, d routing.Decision, provider, model string) ratelimit.Scope {
	return ratelimit.Scope{
		TenantID:          id.TenantID,
		UserID:            id.UserID,
		APIKeyID:          id.APIKeyID,
		Provider:          provider,
		Model:             model,
		RequestedProvider: d.RequestedProvider,
		RequestedModel:    d.RequestedModel,
	}
}

// CredResolver resolves the provider credential for a specific request. ok=false
// means "no request-specific credential — fall back to the operator/account default"
// (nbAccount.GetKeysForProvider). An alternate resolver may be registered.
type CredResolver interface {
	Resolve(ctx context.Context, provider schemas.ModelProvider, id auth.Identity) (schemas.Key, bool)
}

// operatorCredsHook, when registered, reports whether an operator/account credential
// is configured for a provider. The resolver stage uses it to fail fast with a clear
// 403 when neither a per-request (tenant) key nor an operator key exists — instead of
// letting core call the provider with no credential (a confusing upstream error). Left
// nil until registered, in which case the stage can't determine coverage and does not
// block (preserves prior behavior).
var operatorCredsHook func(schemas.ModelProvider) bool

// RegisterOperatorCreds registers the operator-credential availability predicate.
func RegisterOperatorCreds(fn func(schemas.ModelProvider) bool) { operatorCredsHook = fn }

// noopCredResolver always falls back to the account/operator default. It is the
// default until an alternate resolver is registered.
type noopCredResolver struct{}

func (noopCredResolver) Resolve(context.Context, schemas.ModelProvider, auth.Identity) (schemas.Key, bool) {
	return schemas.Key{}, false
}

// credResolverHook is an optionally-registered credential resolver. When none is
// registered it is nil and credResolver falls back to noopCredResolver (operator
// default).
var credResolverHook CredResolver

// RegisterCredResolver registers an alternate credential resolver. When none is
// registered, credResolver returns the no-op (operator/account default) resolver.
func RegisterCredResolver(cr CredResolver) { credResolverHook = cr }

// credResolver returns the registered resolver, or the no-op default (falls back to
// the operator/account credential).
func credResolver() CredResolver {
	if credResolverHook == nil {
		return noopCredResolver{}
	}
	return credResolverHook
}

// modelResolverHook resolves a tenant's explicit client-facing model mapping to its provider,
// exact integration credential, and served model. Custom endpoints additionally return a path
// override when needed. It is nil on the OSS build (no tenant integration mappings).
// The urlPath return overrides the vLLM lane's request path (set on the Bifrost context by
// the resolver stage); it is empty for an ordinary custom endpoint and non-empty only for a
// vertex_openai upstream that must dial Vertex's openapi path.
var modelResolverHook func(tenantID, model string) (schemas.ModelProvider, schemas.Key, string, string, bool)

// ModelCatalogEntry describes one tenant-configured callable model name. The generic
// /v1/models endpoint merges these entries with its static advisory catalog.
type ModelCatalogEntry struct {
	ID          string
	Provider    schemas.ModelProvider
	ServedModel string
	Integration string
}

var modelCatalogResolverHook func(tenantID string) []ModelCatalogEntry

// RegisterModelResolver registers the provider-independent model-mapping resolver (EE).
func RegisterModelResolver(fn func(tenantID, model string) (schemas.ModelProvider, schemas.Key, string, string, bool)) {
	modelResolverHook = fn
}

// RegisterModelCatalogResolver registers the EE tenant model catalog provider.
func RegisterModelCatalogResolver(fn func(tenantID string) []ModelCatalogEntry) {
	modelCatalogResolverHook = fn
}

func resolveModelCatalog(tenantID string) []ModelCatalogEntry {
	if modelCatalogResolverHook == nil {
		return nil
	}
	return modelCatalogResolverHook(tenantID)
}

// resolveModelMapping consults the registered tenant model-mapping resolver, if any.
func resolveModelMapping(tenantID, model string) (schemas.ModelProvider, schemas.Key, string, string, bool) {
	if modelResolverHook == nil {
		return "", schemas.Key{}, "", "", false
	}
	return modelResolverHook(tenantID, model)
}

// bindMappedKey binds an exact integration key on bctx, with its vLLM path override when it
// has one. A previous target's override is cleared so it never carries over.
func bindMappedKey(bctx *schemas.BifrostContext, key schemas.Key, urlPath string) {
	bctx.SetValue(schemas.BifrostContextKeyDirectKey, key)
	if urlPath != "" {
		bctx.SetValue(schemas.BifrostContextKeyURLPath, urlPath)
	} else {
		bctx.ClearValue(schemas.BifrostContextKeyURLPath)
	}
}

// bindProviderCredential binds the tenant's key for provider, or clears any bound key so the
// operator default applies. It reports false when neither exists. Shared by the resolver
// stage and failover, so a fallback picks its credential exactly as a primary does.
func bindProviderCredential(ctx context.Context, bctx *schemas.BifrostContext, creds CredResolver, id auth.Identity, provider schemas.ModelProvider) bool {
	bctx.ClearValue(schemas.BifrostContextKeyURLPath)
	if creds != nil {
		if key, ok := creds.Resolve(ctx, provider, id); ok {
			bctx.SetValue(schemas.BifrostContextKeyDirectKey, key)
			return true
		}
	}
	bctx.ClearValue(schemas.BifrostContextKeyDirectKey)
	return operatorCredsHook == nil || operatorCredsHook(provider)
}

// resolverStage injects the tenant's provider credential for THIS request. When one
// is found it is set on the Bifrost context under BifrostContextKeyDirectKey, which
// core honors directly (bypassing the operator key pool); otherwise the request
// falls through to nbAccount's operator default.
type resolverStage struct{ creds CredResolver }

func (resolverStage) Name() string { return "resolver" }

func (s resolverStage) Handle(rc *RequestContext) (bool, error) {
	// A substitution may target another explicit client-facing mapping. Resolve it
	// after routing so the served model, exact account credential, and endpoint path
	// move together. Otherwise discard the source mapping before falling back to the
	// target provider's tenant/operator credential.
	if rc.Decision.Reason == routing.ReasonSubstitute {
		if _, key, served, path, mapped := resolveModelMapping(rc.Identity.TenantID, rc.Decision.ResolvedModel); mapped {
			if rc.Path == embeddingsPath && path != "" {
				rc.RejectReason = "unsupported_embeddings"
				edgeerr.Write(rc.Gin, edgeerr.OpenAI, http.StatusBadRequest, "invalid_request",
					"embeddings are not supported for this Vertex (OpenAI-compatible) endpoint")
				return true, nil
			}
			bindMappedKey(rc.Bctx, key, path)
			rc.MappedModel = served
			return false, nil
		}
		rc.MappedModel = ""
	}

	// A model mapping resolved before the pipeline selects an exact llm_gateway integration:
	// inject its key verbatim and skip the provider-wide lookup. A
	// vertex_openai upstream also carries a path override so the vLLM lane dials Vertex's
	// openapi endpoint instead of the default /v1/chat/completions.
	if rc.DirectKey != nil && rc.Decision.Reason != routing.ReasonSubstitute {
		bindMappedKey(rc.Bctx, *rc.DirectKey, rc.DirectKeyURLPath)
		return false, nil
	}
	provider := rc.Provider
	if rc.Decision.Reason == routing.ReasonSubstitute {
		provider = schemas.ModelProvider(rc.Decision.ResolvedProvider)
	}
	// No tenant credential and no operator credential: fail fast with a clear 403 rather
	// than letting core call the provider keyless (a confusing upstream auth error).
	if !bindProviderCredential(rc.Ctx, rc.Bctx, s.creds, rc.Identity, provider) {
		rc.RejectReason = "no_credentials"
		edgeerr.Write(rc.Gin, string(provider), http.StatusForbidden, "provider_not_configured",
			fmt.Sprintf("No %s credential is configured for your organization. Ask an administrator to add a %s key in NudgeBee integrations.",
				provider, provider))
		return true, nil
	}
	return false, nil
}

// filterStage scans the outbound request body for secrets before it leaves to the
// provider (egress DLP). Behavior is set by gateway_egress_filter_mode: off (no scan),
// detect (record only), enforce (block), redact (replace the secret + forward). A hit
// is signalled via x-nb-llm-dlp and recorded in the usage row either way.
type filterStage struct{}

func (filterStage) Name() string { return "filter" }

func (s filterStage) Handle(rc *RequestContext) (bool, error) {
	// Per-tenant DLP mode overrides the env default (EE); OSS resolves to the env value.
	// EffectiveMode caps enforce/redact to detect on the OSS build (detect-only).
	mode := egressfilter.EffectiveMode(egressfilter.ParseMode(settings.EgressMode(rc.Identity.TenantID, config.Config.EgressFilterMode)))
	if mode == egressfilter.ModeOff || len(rc.Body) == 0 {
		return false, nil
	}
	res := egressfilter.Scan(string(rc.Body))
	if !res.HasHits() {
		return false, nil
	}
	rules := res.RuleIDs()
	rc.Gin.Header("x-nb-llm-dlp", string(mode)+":"+strings.Join(rules, ","))
	rc.DLP = map[string]any{"mode": string(mode), "rules": rules}

	switch mode {
	case egressfilter.ModeEnforce:
		rc.RejectReason = "secret_blocked"
		edgeerr.Write(rc.Gin, rc.errorShape(), http.StatusForbidden, "secret_detected",
			"request blocked: it contains a credential/secret ("+strings.Join(rules, ", ")+"). Remove it or ask an administrator about the egress policy.")
		return true, nil
	case egressfilter.ModeRedact:
		rc.Body = []byte(egressfilter.Redact(string(rc.Body), res.Hits))
		rc.DLP["redacted"] = true
	}
	// detect (and redact) fall through — the request proceeds.
	return false, nil
}
