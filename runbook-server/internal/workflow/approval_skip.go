package workflow

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/google/uuid"
	commonpb "go.temporal.io/api/common/v1"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/temporal"

	"nudgebee/runbook/internal/model"
	"nudgebee/runbook/internal/tasks"
	"nudgebee/runbook/internal/tasks/types"
)

// One approval step that runs without asking (#44556).
//
// An account admin marks an approval step once the one change it gates has
// approvalSkipRequiredRuns approved runs with no failure. From then on the step
// answers itself with the option that change waits for, recording who allowed
// it, instead of asking. The mark is a row beside the workflow, not part of its
// versioned definition, and it binds the whole definition it was checked on by
// hash:
//
//   - approvalSkipTarget is the one rule for whether a definition lets an
//     approval answer from a mark. Marking runs it on the live version; every
//     run runs it again on the definition it executes, and the step answers
//     only when the hash, the gated step and the answer all match the mark.
//   - Any edit to the definition other than moving nodes changes the hash, so
//     saving it deletes the mark. A run that answered from a mark and then
//     failed deletes it too. The next run asks.
//   - That run-end demotion can miss (its activity runs out of retries, a run
//     is terminated, a worker dies), so the answer path also refuses after any
//     failed latest run and deletes the mark then (tasks.answerFromMark).
//   - A run the AI assistant started never answers from a mark
//     (runMayAnswerFromMarks).

const (
	approvalSkipRequiredRuns = 3
	// approvalSkipHashVersion starts every hash, so a change to what is hashed
	// can never match a mark set under the old rule.
	approvalSkipHashVersion = "v1:"
	// limitedScaleStep is the only change step with a limit of its own
	// (#44555: its min and max), so the only one that can run without asking.
	limitedScaleStep = "k8s.horizontal_rightsize"
)

// Why an approval step may not run without asking. Shown to admins.
const (
	skipFeatureOff         = "feature_off"          // the account does not have the feature
	skipAgentAutomation    = "agent_automation"     // an agent's automation
	skipNotPublished       = "not_published"        // no live version
	skipDraftDiffers       = "draft_differs"        // the draft differs from the live version; publish first
	skipNotApprovalStep    = "not_approval_step"    // not a top-level approval step of the live version
	skipNestedStep         = "nested_step"          // the step's id is that of a step inside another
	skipOptionsNotFixed    = "options_not_fixed"    // approval_options is not a written-out list
	skipNoChangeStep       = "no_change_step"       // no top-level step of the automation changes anything
	skipSeveralChangeSteps = "several_change_steps" // more than one top-level step changes something
	skipOtherChange        = "other_change"         // a change inside a step or a hook, of any step or of the automation
	skipTemplatedSteps     = "templated_steps"      // steps that come from a template
	skipConditionNotSimple = "condition_not_simple" // the change step is not gated on one answer of this approval
	skipDeleteStep         = "delete_step"          // a delete always asks
	skipNotLimitedStep     = "not_limited_step"     // the change step has no limit of its own
	skipMatrix             = "matrix"               // the change step fans out
	skipTemplatedTarget    = "templated_target"     // what it changes, or by how much, comes from a template
	skipOtherAccount       = "other_account"        // the change step acts on another account than the automation's
	skipNoLimit            = "no_limit"             // no min or max in the direction it scales
	skipTooFewCleanRuns    = "too_few_clean_runs"   // fewer than approvalSkipRequiredRuns approved runs with no failure
)

// limitedScaleParams are the params of limitedScaleStep that pick what it
// changes and by how much: each must be written out.
var limitedScaleParams = []string{"account_id", "namespace", "kind", "name", "direction", "scale_up", "scaling_mode", "change_by", "change_to", "min", "max", "gitops_config"}

// stepListKeys are the keys under which a step's content holds other steps or
// actions: inline bodies of groups, loops and switches, and hooks.
var stepListKeys = map[string]bool{"tasks": true, "cases": true, "branches": true, "default": true, "hooks": true, "success": true, "failure": true, "always": true}

func containsTemplate(v any) bool {
	raw, err := json.Marshal(v)
	return err != nil || isTemplated(string(raw))
}

// gatedConditionPattern matches the one condition an auto-answer can satisfy:
// the step runs when this approval's answer is one written-out option.
func gatedConditionPattern(approvalID string) *regexp.Regexp {
	q := regexp.QuoteMeta(approvalID)
	return regexp.MustCompile(`^\s*\{\{\s*[Tt]asks\[\s*['"]` + q + `['"]\s*\]\.output\.status\s*==\s*['"]([^'"{}]+)['"]\s*\}\}\s*$`)
}

// innerScan is what a step holds besides itself, at any depth: the highest
// tier of a step or action inside it (bodies, hooks), and whether a body or a
// step type comes from a template.
type innerScan struct {
	tier      int
	templated bool
}

func scanInner(v any) innerScan {
	raw, _ := json.Marshal(v)
	var doc any
	_ = json.Unmarshal(raw, &doc)
	if m, ok := doc.(map[string]any); ok {
		delete(m, "type") // the step itself, judged by the caller
	}
	sc := innerScan{tier: tasks.TierRead}
	sc.walk(doc, "")
	return sc
}

func (sc *innerScan) walk(node any, key string) {
	switch v := node.(type) {
	case string:
		if stepListKeys[key] && isTemplated(v) {
			sc.templated = true
		}
	case []any:
		for _, item := range v {
			sc.walk(item, key)
		}
	case map[string]any:
		if typ, ok := v["type"].(string); ok {
			// A step in a step list (nested tasks, cases, branches, hooks) whose type is not
			// registered counts as unrestricted, as a top-level step does. Elsewhere a "type"
			// key is a parameter (gitops_config holds one), so only registered types count.
			tier, known := tasks.TierFor(typ)
			if !known && !stepListKeys[key] {
				tier = tasks.TierRead
			}
			if tier > sc.tier {
				sc.tier = tier
			}
			if isTemplated(typ) {
				sc.templated = true
			}
		}
		for k, child := range v {
			sc.walk(child, strings.ToLower(k))
		}
	}
}

// ownTier is a step type's tier; a type that is not registered counts as
// unrestricted.
func ownTier(taskType string) int {
	tier, _ := tasks.TierFor(taskType)
	return tier
}

// approvalOptionsOf returns an approval's options and whether they are a
// written-out list (absent means the default).
func approvalOptionsOf(params map[string]any) ([]string, bool) {
	raw, present := params["approval_options"]
	if !present || raw == nil {
		return []string{"approve", "reject"}, true
	}
	list, ok := raw.([]any)
	if !ok {
		return nil, false
	}
	out := make([]string, 0, len(list))
	for _, o := range list {
		s, ok := o.(string)
		if !ok || s == "" || isTemplated(s) {
			return nil, false
		}
		out = append(out, s)
	}
	return out, len(out) > 0
}

func numberParam(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	}
	return 0, false
}

func positiveWhole(v any) bool {
	n, ok := numberParam(v)
	return ok && n > 0 && n == float64(int64(n))
}

// gatedStepReasons says why the change step cannot run without asking, and
// the answer it waits for.
func gatedStepReasons(gated model.Task, approvalID string, options []string, fixed bool) (string, []string) {
	var reasons []string
	answer := ""
	if m := gatedConditionPattern(approvalID).FindStringSubmatch(gated.If); m != nil && slices.Contains(gated.DependsOn, approvalID) {
		answer = m[1]
	}
	if answer == "" || (fixed && !slices.Contains(options, answer)) {
		reasons = append(reasons, skipConditionNotSimple)
	}
	switch {
	case strings.Contains(strings.ToLower(gated.Type), "delete"):
		return answer, append(reasons, skipDeleteStep)
	case gated.Type != limitedScaleStep:
		return answer, append(reasons, skipNotLimitedStep)
	}
	if len(gated.Matrix) > 0 {
		reasons = append(reasons, skipMatrix)
	}
	p := gated.Params
	templated := false
	for _, key := range limitedScaleParams {
		if v, ok := p[key]; ok && containsTemplate(v) {
			templated = true
		}
	}
	for _, key := range []string{"namespace", "kind", "name"} {
		if s, _ := p[key].(string); s == "" {
			templated = true
		}
	}
	direction := scaleDirection(p)
	if direction != "up" && direction != "down" {
		templated = true
	}
	_, by := numberParam(p["change_by"])
	_, to := numberParam(p["change_to"])
	if !by && !to {
		templated = true
	}
	if templated {
		reasons = append(reasons, skipTemplatedTarget)
	}
	hasMax, hasMin := positiveWhole(p["max"]), positiveWhole(p["min"])
	limited := map[string]bool{"up": hasMax, "down": hasMin}[direction]
	if direction != "up" && direction != "down" {
		limited = hasMax && hasMin
	}
	if !limited {
		reasons = append(reasons, skipNoLimit)
	}
	return answer, reasons
}

// scaleDirection is "up" or "down" as a horizontal rightsize reads its
// params, or whatever else was written there, lower-cased.
func scaleDirection(p map[string]any) string {
	direction, _ := p["direction"].(string)
	if up, ok := p["scale_up"].(bool); direction == "" && ok {
		direction = map[bool]string{true: "up", false: "down"}[up]
	}
	return strings.ToLower(direction)
}

// approvalSkipChange describes the gated top-level step of def for the admin
// who marks it. Call it only when approvalSkipTarget found no reason: its
// params are then written out, with a limit in the direction it scales.
func approvalSkipChange(def model.WorkflowDefinition, gatedID string) *model.ApprovalSkipChange {
	for _, t := range def.Tasks {
		if t.ID != gatedID {
			continue
		}
		p := t.Params
		c := &model.ApprovalSkipChange{StepID: t.ID, Direction: scaleDirection(p)}
		c.Kind, _ = p["kind"].(string)
		c.Namespace, _ = p["namespace"].(string)
		c.Name, _ = p["name"].(string)
		if n, ok := numberParam(p["change_by"]); ok {
			v := int64(n)
			c.ChangeBy = &v
		} else if n, ok := numberParam(p["change_to"]); ok {
			v := int64(n)
			c.ChangeTo = &v
		}
		if n, ok := numberParam(p[map[string]string{"up": "max", "down": "min"}[c.Direction]]); ok {
			c.Limit = int64(n)
		}
		if g, ok := p["gitops_config"].(map[string]any); ok {
			c.PullRequest, _ = g["enabled"].(bool)
		}
		return c
	}
	return nil
}

// approvalSkipTarget is the one rule for whether def lets the top-level
// approval step approvalID answer from a mark, and what it binds. It is a pure
// function of def, so the executor can run it again on every run.
//
// It holds when nothing in the whole definition is above read tier except one
// top-level change step (every step, everything inside one at any depth, and
// the definition's hooks are checked), and that step is gated on one
// written-out answer of the approval and is a limited scale on the
// automation's account whose target and size are written out. The hash covers
// the whole definition and is returned for any top-level approval step, even
// when some reason stands.
//
// accountID is the automation's account: the change step must act on it.
func approvalSkipTarget(def model.WorkflowDefinition, accountID, approvalID string) (model.ApprovalSkipTarget, []string) {
	ai := slices.IndexFunc(def.Tasks, func(t model.Task) bool { return t.ID == approvalID })
	if ai < 0 || strings.HasPrefix(approvalID, model.ReservedTaskIDPrefix) || def.Tasks[ai].Type != "core.approval" {
		return model.ApprovalSkipTarget{}, []string{skipNotApprovalStep}
	}
	var reasons []string
	add := func(rs ...string) {
		for _, r := range rs {
			if !slices.Contains(reasons, r) {
				reasons = append(reasons, r)
			}
		}
	}
	// Inline steps run renamed "<parent id>-<id>": an id of that form could
	// be one of them.
	for _, t := range def.Tasks {
		if t.ID != approvalID && strings.HasPrefix(approvalID, t.ID+"-") {
			add(skipNestedStep)
		}
	}
	options, fixed := approvalOptionsOf(def.Tasks[ai].Params)
	if !fixed {
		add(skipOptionsNotFixed)
	}

	var changes []model.Task
	for _, t := range def.Tasks {
		if ownTier(t.Type) > tasks.TierRead {
			changes = append(changes, t)
		}
		inner := scanInner(t)
		if inner.templated {
			add(skipTemplatedSteps)
		}
		if inner.tier > tasks.TierRead {
			add(skipOtherChange)
		}
	}
	if def.Hooks != nil {
		hooks := scanInner(map[string]any{"hooks": def.Hooks})
		if hooks.templated {
			add(skipTemplatedSteps)
		}
		if hooks.tier > tasks.TierRead {
			add(skipOtherChange)
		}
	}

	target := model.ApprovalSkipTarget{Hash: definitionHash(def)}
	switch {
	case len(changes) == 0:
		add(skipNoChangeStep)
		return target, reasons
	case len(changes) > 1:
		add(skipSeveralChangeSteps)
	}
	sort.Slice(changes, func(i, j int) bool { return changes[i].ID < changes[j].ID })
	// With several change steps the step is refused anyway; judge the one this
	// approval gates, so the other reasons describe the step the admin means.
	gated := changes[0]
	for _, c := range changes {
		if strings.Contains(c.If, approvalID) {
			gated = c
			break
		}
	}
	answer, gatedReasons := gatedStepReasons(gated, approvalID, options, fixed)
	add(gatedReasons...)
	// A mark is set by an admin of the automation's account, so the change
	// must land there: an account_id naming another account never qualifies.
	if acct, present := gated.Params["account_id"]; present {
		if s, _ := acct.(string); s != "" && s != accountID {
			add(skipOtherAccount)
		}
	}
	target.GatedTaskID, target.Answer = gated.ID, answer
	return target, reasons
}

// withoutLayout drops what moving a node on the canvas changes, at any depth.
func withoutLayout(steps []model.Task) []model.Task {
	if steps == nil {
		return nil
	}
	out := make([]model.Task, len(steps))
	for i, t := range steps {
		t.Layout = nil
		t.PrevEdges = nil
		t.Tasks = withoutLayout(t.Tasks)
		out[i] = t
	}
	return out
}

// definitionHash is what a mark binds: the whole definition as canonical JSON
// (struct fields in order, map keys sorted), triggers and hooks included. Left
// out is what moving a node on the canvas changes (layouts, _prev_edges) and
// what saving a webhook trigger fills in by itself (its system-managed secret
// and internal name), so moving a node or re-saving an unchanged definition
// keeps the hash and any other edit changes it.
func definitionHash(def model.WorkflowDefinition) string {
	def.Layout = nil
	def.Tasks = withoutLayout(def.Tasks)
	triggers := make([]model.Trigger, len(def.Triggers))
	for i, t := range def.Triggers {
		t.Layout = nil
		if t.Type == model.WorkflowTriggerWebhook {
			t.Internal = nil
			params := make(map[string]any, len(t.Params))
			for k, v := range t.Params {
				if k != "secret" {
					params[k] = v
				}
			}
			t.Params = params
		}
		triggers[i] = t
	}
	def.Triggers = triggers
	raw, err := json.Marshal(def)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return approvalSkipHashVersion + hex.EncodeToString(sum[:])
}

// approvalSkipTargets lists the top-level approval steps a run's definition
// lets answer from a mark. A dry run and a called inline definition have none:
// marks belong to a saved automation. Nor has an agent's automation, even one
// bound after it was marked.
func approvalSkipTargets(wf *model.Workflow) map[string]model.ApprovalSkipTarget {
	if wf == nil || wf.DryRun || wf.ID == "" || strings.HasPrefix(wf.ID, "inline-") || wf.Binding != nil {
		return nil
	}
	var out map[string]model.ApprovalSkipTarget
	for _, t := range wf.Definition.Tasks {
		if t.Type != "core.approval" {
			continue
		}
		if target, reasons := approvalSkipTarget(wf.Definition, wf.AccountID, t.ID); len(reasons) == 0 {
			if out == nil {
				out = map[string]model.ApprovalSkipTarget{}
			}
			out[t.ID] = target
		}
	}
	return out
}

// runMayAnswerFromMarks reports whether a run may answer approvals from marks,
// judged on its start memo. Not when the AI assistant started it
// (MemoWorkflowAITriggered): a person asks for an AI-started change. Nor when
// another run's core.call-workflow started it (MemoKeyCallWorkflowDepth): that
// caller may have been the assistant, or a Task Runner call the assistant
// made, and the run carries no marker of it. A marker that cannot be read
// counts as set.
func runMayAnswerFromMarks(memo *commonpb.Memo, dc converter.DataConverter) bool {
	fields := memo.GetFields()
	if _, called := fields[types.MemoKeyCallWorkflowDepth]; called {
		return false
	}
	p, ok := fields[model.MemoWorkflowAITriggered]
	if !ok {
		return true
	}
	var ai bool
	if dc == nil || dc.FromPayload(p, &ai) != nil {
		return false
	}
	return !ai
}

// approvalSkipParam is what the run passes the approval step task so it may
// answer from a mark; nil when this run's definition does not let it.
func approvalSkipParam(wf *model.Workflow, task model.Task) map[string]any {
	if wf == nil || task.Type != "core.approval" || task.OriginalID != "" {
		return nil
	}
	target, ok := wf.ApprovalSkipTargets[task.ID]
	if !ok {
		return nil
	}
	return map[string]any{"hash": target.Hash, "gated_task_id": target.GatedTaskID, "answer": target.Answer}
}

// approvalSkipDemotions returns the approvals this run answered from a mark
// whose gated step, or the run itself, then failed. A cancel is not a failure.
func approvalSkipDemotions(wf *model.Workflow, tplCtx *TemplateContext, workflowError error) []string {
	if wf == nil || tplCtx == nil || len(wf.ApprovalSkipTargets) == 0 {
		return nil
	}
	runFailed := workflowError != nil && !temporal.IsCanceledError(workflowError)
	var demoted []string
	for id, target := range wf.ApprovalSkipTargets {
		output, _ := tplCtx.Tasks[id]["output"].(map[string]any)
		if skipped, _ := output["ran_without_approval"].(bool); !skipped {
			continue
		}
		gatedFailed := taskStatusFailed(model.TaskStatus(fmt.Sprint(tplCtx.Tasks[target.GatedTaskID]["status"])))
		if runFailed || gatedFailed {
			demoted = append(demoted, id)
		}
	}
	sort.Strings(demoted)
	return demoted
}

// taskStatusFailed: the step ended in failure. A timeout is one; a cancel is not.
func taskStatusFailed(status model.TaskStatus) bool {
	return status == model.TaskStatusFailed || status == model.TaskStatusTimedOut
}

// readRuns reads the finished runs of a listing with their steps, newest
// first. A run that cannot be read fails the whole read: it may be a failure,
// and passing over it would let older clean runs count.
func readRuns(list []model.WorkflowExecutionSummary, read func(executionID string) (*model.WorkflowExecutionDetails, error)) ([]*model.WorkflowExecutionDetails, error) {
	var out []*model.WorkflowExecutionDetails
	for _, e := range list {
		if e.Status == model.WorkflowExecutionStatusRunning {
			continue
		}
		d, err := read(e.ID)
		if err != nil {
			return nil, fmt.Errorf("run %s could not be read, so no run is counted: %w", e.ID, err)
		}
		out = append(out, d)
	}
	return out, nil
}

func topLevelTask(details []model.TaskExecutionDetails, id string) *model.TaskExecutionDetails {
	for i := range details {
		if details[i].ID == id {
			return &details[i]
		}
	}
	return nil
}

// cleanApprovedRuns walks runs newest first and returns up to
// approvalSkipRequiredRuns that a person approved and that ran with no
// failure, for the step as target binds it. A failure after an answer (a
// person's or a mark's) ends the walk: only the runs since the last failure
// count. Draft and dry runs, runs whose version is not on record, runs of other
// definitions and answers without a signed-in user (an email link, the system)
// are passed over.
func cleanApprovedRuns(runs []*model.WorkflowExecutionDetails, approvalID string, target model.ApprovalSkipTarget) []model.ApprovalSkipRun {
	var out []model.ApprovalSkipRun
	for _, run := range runs {
		// Only a run whose own version row says what it ran: a run whose row is
		// gone is shown with today's live or draft definition, which hashes like
		// the current one by construction.
		if run == nil || run.Definition == nil || run.DefinitionSource != "version" {
			continue
		}
		if draft, _ := run.Memo[model.MemoWorkflowIsDraftRun].(bool); draft {
			continue
		}
		if definitionHash(*run.Definition) != target.Hash {
			continue
		}
		approval := topLevelTask(run.Tasks, approvalID)
		if approval == nil || approval.Status != model.TaskStatusCompleted {
			continue
		}
		output, _ := approval.Output.(map[string]any)
		if status, _ := output["status"].(string); status != target.Answer {
			continue
		}
		gated := topLevelTask(run.Tasks, target.GatedTaskID)
		gatedFailed := gated != nil && taskStatusFailed(gated.Status)
		switch run.Status {
		case model.WorkflowExecutionStatusFailed, model.WorkflowExecutionStatusTimedOut, model.WorkflowExecutionStatusTerminated:
			gatedFailed = true
		}
		if gatedFailed {
			break
		}
		if skipped, _ := output["ran_without_approval"].(bool); skipped {
			continue
		}
		approver, _ := output["approver"].(string)
		if id, err := uuid.Parse(approver); err != nil || id == uuid.Nil {
			continue
		}
		if gated == nil || gated.Status != model.TaskStatusCompleted || run.Status != model.WorkflowExecutionStatusCompleted {
			continue
		}
		out = append(out, model.ApprovalSkipRun{ExecutionID: run.Id, Approver: approver})
		if len(out) == approvalSkipRequiredRuns {
			break
		}
	}
	return out
}
