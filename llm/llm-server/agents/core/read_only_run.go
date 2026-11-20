package core

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"nudgebee/llm/common"
	"nudgebee/llm/security"
	toolcore "nudgebee/llm/tools/core"
)

// readOnlyRunKey marks a run that no person is watching, such as the automatic
// investigation of an alert. Such a run cannot get an approval answered, so a
// write it decides to make is refused on the spot instead of waiting on a
// prompt nobody sees. The mark lives on the context of this run; the run's
// message also saves it (NBQueryConfig.ReadOnlyRun) so a recovered run stays
// read-only. A person's later turn on the same conversation does not inherit
// it and keeps its approval prompts.
type readOnlyRunKey struct{}

// WithReadOnlyRun returns a copy of ctx for a run that runs read-only: every
// action classified as a write is refused as a failed step. Use it for runs
// with no person to approve changes.
func WithReadOnlyRun(ctx *security.RequestContext) *security.RequestContext {
	if ctx == nil {
		return nil
	}
	return ctx.WithContext(context.WithValue(ctx.GetContext(), readOnlyRunKey{}, true))
}

// IsReadOnlyRun reports whether ctx belongs to a read-only run.
func IsReadOnlyRun(ctx *security.RequestContext) bool {
	if ctx == nil {
		return false
	}
	readOnly, _ := ctx.GetContext().Value(readOnlyRunKey{}).(bool)
	return readOnly
}

// unattendedRunKey marks a run nobody is waiting on, such as an automation's AI
// step. Such a run holds admin authority but is not a person: approvedByPerson
// rejects the system user, so an approval it asks for can never be answered and
// the step sat WAITING until the 12-hour sweeper ended the whole automation,
// taking its remaining steps with it. The mark says "ask nobody" without
// refusing the writes a rule already allows, which is what a read-only run does.
type unattendedRunKey struct{}

// WithUnattendedRun returns a copy of ctx for a run with nobody to answer a
// question. Writes are not refused for being unattended: a matching tool
// approval rule still lets them through, and only a call that would prompt is
// ended.
func WithUnattendedRun(ctx *security.RequestContext) *security.RequestContext {
	if ctx == nil {
		return nil
	}
	return ctx.WithContext(withUnattendedRunContext(ctx.GetContext()))
}

// withUnattendedRunContext marks a plain context, for the caller that installs
// the mark on the RequestContext every holder shares rather than on a copy.
func withUnattendedRunContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, unattendedRunKey{}, true)
}

// IsUnattendedRun reports whether this run has nobody who could answer a
// prompt. A read-only run is always unattended; it additionally refuses writes.
func IsUnattendedRun(ctx *security.RequestContext) bool {
	if ctx == nil {
		return false
	}
	if IsReadOnlyRun(ctx) {
		return true
	}
	unattended, _ := ctx.GetContext().Value(unattendedRunKey{}).(bool)
	return unattended
}

// AIReadOnlyModeFeature is the tenant flag that makes every AI run read-only:
// a write is refused before any approval is asked for or a recorded one is used.
const AIReadOnlyModeFeature = "AI_READ_ONLY_MODE"

type readOnlyTenantKey struct{}

// withReadOnlyTenant marks ctx as running for a tenant whose AI is read-only.
// Unlike a read-only run, the person can still be asked questions.
func withReadOnlyTenant(ctx *security.RequestContext) *security.RequestContext {
	if ctx == nil {
		return nil
	}
	return ctx.WithContext(context.WithValue(ctx.GetContext(), readOnlyTenantKey{}, true))
}

// isReadOnlyTenant reports whether ctx runs for a read-only tenant.
// TenantReadOnly reports whether the tenant owning accountID has AI set to
// read-only, for paths that run a change without an agent (Remediation Run).
func TenantReadOnly(ctx *security.RequestContext, accountID string) bool {
	return tenantReadOnly(ctx, accountID)
}

// IsReadOnlyTenant reports whether the run's tenant has AI set to read-only.
// Agents that write outside the planner's tool gate (the code agent's pull
// requests) check it themselves.
func IsReadOnlyTenant(ctx *security.RequestContext) bool { return isReadOnlyTenant(ctx) }

// WithReadOnlyTenant marks a run as belonging to a read-only tenant.
func WithReadOnlyTenant(ctx *security.RequestContext) *security.RequestContext {
	return withReadOnlyTenant(ctx)
}

func isReadOnlyTenant(ctx *security.RequestContext) bool {
	if ctx == nil {
		return false
	}
	readOnly, _ := ctx.GetContext().Value(readOnlyTenantKey{}).(bool)
	return readOnly
}

type tenantReadOnlyEntry struct {
	on bool
	at time.Time
}

const tenantReadOnlyTTL = 30 * time.Second

// tenantReadOnlyMaxStale bounds how long a cached answer is kept while
// lookups fail; past it the tenant counts as read-only.
const tenantReadOnlyMaxStale = 5 * time.Minute

var (
	tenantReadOnlyCache  sync.Map     // tenant id -> tenantReadOnlyEntry
	tenantReadOnlyLookup atomic.Value // func(tenantID string) (bool, error)
)

func init() {
	tenantReadOnlyLookup.Store(func(tenantID string) (bool, error) {
		return common.IsFeatureEnabled(AIReadOnlyModeFeature, tenantID)
	})
}

// SetTenantReadOnlyLookup replaces how the tenant flag is read, clears the
// cache, and returns a func restoring the previous lookup. End-to-end tests use
// it to run real conversations without changing a shared database.
func SetTenantReadOnlyLookup(lookup func(tenantID string) (bool, error)) (restore func()) {
	previous := tenantReadOnlyLookup.Load()
	tenantReadOnlyLookup.Store(lookup)
	clearTenantReadOnlyCache()
	return func() {
		tenantReadOnlyLookup.Store(previous)
		clearTenantReadOnlyCache()
	}
}

func clearTenantReadOnlyCache() {
	tenantReadOnlyCache.Range(func(key, _ any) bool {
		tenantReadOnlyCache.Delete(key)
		return true
	})
}

// tenantReadOnly reports whether the tenant that owns accountID (else the
// tenant of ctx) has AI set to read-only. A failed lookup keeps the last known
// answer for a while, and otherwise counts as read-only.
func tenantReadOnly(ctx *security.RequestContext, accountID string) bool {
	tenantID := ""
	if accountID != "" {
		var err error
		if tenantID, err = security.GetTenantIdFromAccountId(accountID); err != nil {
			if ctx != nil {
				ctx.GetLogger().Warn("read-only mode: tenant lookup failed", "account", accountID, "error", err)
			}
			return true
		}
	}
	if tenantID == "" && ctx != nil && ctx.GetSecurityContext() != nil {
		tenantID = ctx.GetSecurityContext().GetTenantId()
	}
	return tenantReadOnlyForTenant(ctx, tenantID)
}

// tenantReadOnlyForTenant is tenantReadOnly for a known tenant id.
func tenantReadOnlyForTenant(ctx *security.RequestContext, tenantID string) bool {
	if tenantID == "" {
		return false
	}
	cached, _ := tenantReadOnlyCache.Load(tenantID)
	entry, found := cached.(tenantReadOnlyEntry)
	if found && time.Since(entry.at) < tenantReadOnlyTTL {
		return entry.on
	}
	lookup := tenantReadOnlyLookup.Load().(func(string) (bool, error))
	on, err := lookup(tenantID)
	if err != nil {
		if ctx != nil {
			ctx.GetLogger().Warn("read-only mode lookup failed", "tenant", tenantID, "error", err)
		}
		if found && time.Since(entry.at) < tenantReadOnlyMaxStale {
			return entry.on
		}
		return true
	}
	tenantReadOnlyCache.Store(tenantID, tenantReadOnlyEntry{on: on, at: time.Now()})
	return on
}

// readOnlyRefusesUndecided reports whether a call nothing classified must be
// refused in a read-only tenant or read-only run. A tool that can vouch for its
// own input (the shell) is refused unless the input is safe; a read-only tenant
// also refuses undecided MCP and custom container tools. Other built-in
// unclassified tools are reads.
func readOnlyRefusesUndecided(ctx *security.RequestContext, tool toolcore.NBTool, input string) bool {
	tenant := isReadOnlyTenant(ctx)
	if !tenant && !IsReadOnlyRun(ctx) {
		return false
	}
	if safety, ok := tool.(toolcore.ReadOnlySafety); ok {
		return !safety.ReadOnlySafe(input)
	}
	if !tenant {
		return false
	}
	if impl := toolcore.ImplTypeFor(tool); impl == toolcore.ToolImplTypeMCP || impl == toolcore.ToolImplTypeContainer {
		return true
	}
	// A tool with its own classifier can write; undecided, it is refused.
	_, classified := tool.(toolcore.ToolRequestInference)
	return classified
}

// readOnlyPromptClassify classifies an input a read-only mode could not vouch
// for. Tests replace it.
var readOnlyPromptClassify = inferToolRequestTypeFromPrompt

// fixedPrompt serves one classifier prompt for any input.
type fixedPrompt string

func (p fixedPrompt) InferToolRequestTypePrompt(*security.RequestContext, string, string) (string, error) {
	return string(p), nil
}

// undecidedReadOnlyRefusal keeps the read-only run's guidance when that run is
// also on a read-only tenant.
func undecidedReadOnlyRefusal(ctx *security.RequestContext) string {
	if IsReadOnlyRun(ctx) {
		return readOnlyRefusal("unclassified", 1)
	}
	return readOnlyTenantRefusal("unclassified")
}

// readOnlyTenantRefusal is the observation for a write refused because the
// tenant's AI is set to read-only.
func readOnlyTenantRefusal(requestType toolcore.ToolRequestType) string {
	return fmt.Sprintf("Not run: AI is set to read-only for this workspace, so this %s action was refused, and no approval can allow it. "+
		"Get the same evidence a read-only way if there is one. Otherwise do not retry: tell the user the change that is needed, "+
		"so they can make it themselves.", requestType)
}

// readOnlyTenantRule is what every agent is told when its tenant's AI is
// read-only, so it says so and hands the change to the user instead of trying it.
const readOnlyTenantRule = "AI is set to read-only in this workspace. You may look things up, but every change " +
	"(restart, scale, delete, patch, apply, create, update, run an automation, open a pull request or ticket) " +
	"is refused before it runs, and no approval can allow it. Do not try changes. When a change is needed, " +
	"say that this workspace is read-only, explain the change, and give the exact command or steps so the user can make it themselves."

// applyReadOnlyTenantRule adds readOnlyTenantRule to the agent's instructions
// for a read-only tenant.
func applyReadOnlyTenantRule(ctx *security.RequestContext, request *NBAgentRequest) {
	if !isReadOnlyTenant(ctx) {
		return
	}
	request.AgentInstructions = strings.TrimSpace(request.AgentInstructions + "\n\n" + readOnlyTenantRule)
}

type readOnlyAgentKey struct{}

// NBAgentReadOnlyProvider is an agent that refuses changes: its writes, and
// those of the agents it calls, are refused as a step, the way a read-only run
// refuses them. Unlike a read-only run it still asks the person questions.
type NBAgentReadOnlyProvider interface {
	ReadOnly() bool
}

// withReadOnlyAgent marks ctx as running under the read-only agent name. The
// first such agent in a run stays the one named.
func withReadOnlyAgent(ctx *security.RequestContext, name string) *security.RequestContext {
	if ctx == nil || readOnlyAgentOf(ctx) != "" {
		return ctx
	}
	return ctx.WithContext(context.WithValue(ctx.GetContext(), readOnlyAgentKey{}, name))
}

// readOnlyAgentOf names the read-only agent ctx runs under, or "".
func readOnlyAgentOf(ctx *security.RequestContext) string {
	if ctx == nil {
		return ""
	}
	name, _ := ctx.GetContext().Value(readOnlyAgentKey{}).(string)
	return name
}

// readOnlyAgentRefusal is the observation for a write refused because the
// agent (or the one that called it) is set to read-only.
func readOnlyAgentRefusal(requestType toolcore.ToolRequestType, agent string) string {
	return fmt.Sprintf("Not run: %s is set to read-only, so this %s action was refused. "+
		"Get the same evidence a read-only way if there is one. Otherwise do not retry: tell the user the change that is needed, "+
		"so they can make it themselves or ask an agent that may make changes.", agent, requestType)
}

// readOnlyRefusal is the observation for a write refused in a read-only run.
// The first refusal of a tool says how to get the evidence without a change;
// later ones say to stop trying writes. Both ask the model to report what it
// could not check, so the answer and the remediation stage still carry it.
func readOnlyRefusal(requestType toolcore.ToolRequestType, refusals int) string {
	if refusals > 1 {
		return fmt.Sprintf("Not run: this is a read-only investigation, and %d write actions have already been refused in it. Do not retry write actions. "+
			"Continue with read-only evidence, and list what you could not check under \"Not checked (needs write access)\" in your answer.", refusals-1)
	}
	return fmt.Sprintf("Not run: this is an automatic, read-only investigation (no person is available to approve changes), so this %s action was refused. "+
		"Get the same evidence a read-only way, for example: `redis-cli INFO` or `GET` instead of `SET`; "+
		"`kubectl exec <existing pod> -- curl -s <url>` instead of starting a debug pod; "+
		"`gh api --method GET` when passing `-f`/`-F` fields (without it gh sends a POST); "+
		"the logs and metrics tools instead of commands on the host. "+
		"If there is no read-only way, do not retry: list it under \"Not checked (needs write access)\" in your answer with what it would have shown, and continue.", requestType)
}

// ReadOnlyChoiceRefusal is what a read-only run gets instead of asking a person
// to choose (which configuration, account or repository to use). Nobody answers
// in such a run, so the question would only stop it until the waiting expiry.
// It sends the model to name the choice itself when the alert or evidence
// settles it, and otherwise to carry on without it and report the gap, the way
// readOnlyRefusal does for writes.
func ReadOnlyChoiceRefusal(what string, options []string) string {
	choices := ""
	if len(options) > 0 {
		choices = " (" + strings.Join(options, ", ") + ")"
	}
	return fmt.Sprintf("Not asked: this is an automatic investigation with no one available to answer questions, so I can't ask which %s to use%s. "+
		"If the alert or the evidence so far identifies one, call again naming it explicitly. "+
		"Otherwise continue without it, and list it under \"Not checked\" in your answer with what it would have shown.", what, choices)
}

// unattendedWriteRefusal is what an automation's AI step gets instead of asking
// for an approval nobody will answer. It ends the step now so the automation's
// later steps still run, where waiting left the whole run sitting until the
// 12-hour expiry. Unlike a read-only run, nothing here refuses the write for
// being unattended: a tool approval rule that allows unattended runs lets it
// through before this point is reached.
func unattendedWriteRefusal(requestType toolcore.ToolRequestType) string {
	return fmt.Sprintf("Not run: this %s action needs an approval and this is an automated run with nobody to give one, so the step ends here instead of waiting. "+
		"Do not retry it. Report what you established without it and name the action you could not take. "+
		"To let an automation make this change, add a tool approval rule that allows it for unattended runs.", requestType)
}

// UnattendedChoiceRefusal is the same for a configuration choice an automated
// run cannot be asked to make.
func UnattendedChoiceRefusal(what string, options []string) string {
	choices := ""
	if len(options) > 0 {
		choices = " (" + strings.Join(options, ", ") + ")"
	}
	return fmt.Sprintf("Not asked: this is an automated run with nobody to answer, so I can't ask which %s to use%s. "+
		"If the task itself names one, call again naming it explicitly. Otherwise continue without it and say so in your answer.", what, choices)
}

// choiceNotAsked is the refusal for a choice this run cannot put to anyone,
// worded for whichever kind of run it is.
func choiceNotAsked(ctx *security.RequestContext, what string, options []string) string {
	if IsReadOnlyRun(ctx) {
		return ReadOnlyChoiceRefusal(what, options)
	}
	return UnattendedChoiceRefusal(what, options)
}

// ReadOnlyQuestionRefusal is what a read-only run gets instead of asking a
// person an open question: nobody is there to answer it.
const ReadOnlyQuestionRefusal = "Not asked: this is an automatic investigation with no one available to answer questions. " +
	"Continue with what the evidence shows, and state any assumption or open question in your answer."

// UnattendedQuestionRefusal is the same for an automated run: an open question
// would hold the step until the waiting expiry and take the automation's later
// steps with it.
const UnattendedQuestionRefusal = "Not asked: this is an automated run with nobody available to answer questions. " +
	"Continue with what the evidence shows, and state any assumption or open question in your answer."

// QuestionNotAsked is the refusal for a question this run cannot put to anyone.
func QuestionNotAsked(ctx *security.RequestContext) string {
	if IsReadOnlyRun(ctx) {
		return ReadOnlyQuestionRefusal
	}
	return UnattendedQuestionRefusal
}

// messageRanReadOnly reports whether a stored message was saved by a
// read-only run (see NBQueryConfig.ReadOnlyRun). Only the run's own messages
// carry it: a person's follow-up on the same conversation is a new message
// that does not inherit it.
func messageRanReadOnly(message ConversationMessage) bool {
	if message.MessageConfig == nil || *message.MessageConfig == "" {
		return false
	}
	var cfg toolcore.NBQueryConfig
	if err := common.UnmarshalJson([]byte(*message.MessageConfig), &cfg); err != nil {
		return false
	}
	return cfg.ReadOnlyRun
}

// isOwnRunWorkspaceSource reports whether a turn from this source gets its own
// workspace directory. These are the sources whose conversation is reused for
// every firing or run of the same thing, so one run's saved files would
// otherwise be in the directory the next run lists (#43290). A person's chat is
// not here on purpose: a later turn there should still find what an earlier turn
// saved.
func isOwnRunWorkspaceSource(source ConversationSource) bool {
	switch source {
	case ConversationSourceInvestigation, ConversationSourceAutomation, ConversationSourceInstantNotification:
		return true
	}
	return false
}
