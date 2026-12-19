package proxy

import (
	"context"

	"github.com/gin-gonic/gin"
	"github.com/maximhq/bifrost/core/schemas"

	"nudgebee/llm-gateway/auth"
	"nudgebee/llm-gateway/edgeerr"
	"nudgebee/llm-gateway/ratelimit"
	"nudgebee/llm-gateway/routing"
)

// RequestContext is the mutable state threaded through the request pipeline. It is
// built once per request after auth, then passed to each Stage in order. Stages
// read identity/provider and may: rewrite the request shape (route), inject a
// per-request credential onto Bctx (resolver), filter the body (filter), or reject
// the request (ratelimit). Terminal passthrough + metering are NOT stages — they
// run after the pipeline on the (possibly mutated) RequestContext.
type RequestContext struct {
	Gin  *gin.Context
	Ctx  context.Context
	Bctx *schemas.BifrostContext

	Identity auth.Identity
	Provider schemas.ModelProvider

	// Mutable request shape. The route stage may rewrite Model/Body/Path (alias/tier
	// resolution); the filter stage may transform Body.
	Model string
	Path  string
	Body  []byte

	Streaming bool

	// Endpoint is the family a key policy restricts (auth.Endpoint*, or endpointMeta);
	// empty for a path the gateway does not model. Generative marks a call that creates
	// output, which must name a model when the key is limited to models.
	Endpoint   string
	Generative bool

	// FilterModelList cuts a provider's model list to what a restricted caller may use.
	FilterModelList bool

	// Generic marks the provider-agnostic /v1 surface, whose clients always speak
	// OpenAI's error shape whichever provider serves the request.
	Generic bool

	// DirectKey, when non-nil, is the exact integration credential selected by a model
	// mapping before the pipeline (and may carry a custom upstream's base URL). The
	// resolver stage injects it verbatim, bypassing provider-wide credential lookup.
	DirectKey *schemas.Key

	// DirectKeyURLPath, when non-empty, overrides the vLLM lane's request path for the
	// DirectKey above (set on the Bifrost context by the resolver stage). Used by a
	// vertex_openai upstream to dial Vertex's `…/endpoints/openapi/chat/completions`.
	DirectKeyURLPath string

	// MappedModel is the served model selected by an explicit client-facing mapping.
	// Model retains the client name through the routing stage so policies and metering see
	// what the caller requested; the handler applies MappedModel before dispatch only when
	// routing did not replace that request with a different target.
	MappedModel string

	// Set by the route stage; consumed by metering as the routing decision record.
	Decision routing.Decision

	// RejectReason is set by whichever stage stops the request (rate_limited, quota_unavailable,
	// no_credentials, blocked, …); the handler records it on the rejection usage row.
	RejectReason string

	// PolicyTarget is the provider/model a policy refusal was about, which after routing
	// may differ from the model the client asked for. Recorded on the rejection row.
	PolicyTarget string

	// RefusalSuppressed marks a key-policy refusal over its key's cap: answered, not recorded.
	RefusalSuppressed bool

	// quotaHold is what the ratelimit stage held against tokens/cost limits; meter settles
	// it, and releaseHold refunds it on any path that never meters.
	quotaHold *ratelimit.Hold
	// QuotaHeld marks a 429 caused only by in-flight holds (recorded as derived.quota_held).
	QuotaHeld bool

	// DLP is set by the egress-filter stage when a secret is detected: the mode taken
	// and the rule ids that fired. Recorded on the usage row and signalled to the client.
	DLP map[string]any

	// releaseSlots frees the concurrent-request slots the ratelimit stage took.
	releaseSlots func()
}

// ReleaseSlots frees any concurrent-request slots this request holds. Handlers defer it
// before running the pipeline, so it runs however the request ends.
func (rc *RequestContext) ReleaseSlots() {
	if rc.releaseSlots != nil {
		rc.releaseSlots()
		rc.releaseSlots = nil
	}
}

// errorShape is the error envelope the caller's SDK parses: the addressed provider's on a
// native mount, OpenAI's on the /v1 surface.
func (rc *RequestContext) errorShape() string {
	if rc.Generic {
		return edgeerr.OpenAI
	}
	return string(rc.Provider)
}

// Stage is one step in the request pipeline. Handle may mutate rc in place.
//
//   - stop=true means the stage has ALREADY written a response (a rejection, e.g.
//     429) and the pipeline must halt without calling the provider.
//   - a non-nil err is a fatal internal error; the runner writes a 500.
//
// The control stages (route, ratelimit, resolver, filter) are pluggable; an unset
// stage defaults to pass-through.
type Stage interface {
	Name() string
	Handle(rc *RequestContext) (stop bool, err error)
}

// Pipeline runs its stages in order, halting on the first stop or error.
type Pipeline struct{ stages []Stage }

// NewPipeline builds a pipeline from stages in execution order.
func NewPipeline(stages ...Stage) *Pipeline { return &Pipeline{stages: stages} }

// Run executes each stage in order. It returns stop=true if a stage short-circuited
// (response already written), or a non-nil err on a fatal stage error.
func (p *Pipeline) Run(rc *RequestContext) (stop bool, err error) {
	for _, s := range p.stages {
		stop, err = s.Handle(rc)
		if err != nil || stop {
			return stop, err
		}
	}
	return false, nil
}
