package model

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"nudgebee/runbook/internal/gonjasafe"

	"github.com/go-playground/validator/v10"
)

// EventFilterValidator validates event filter syntax and delimiters.
// Defaults to ValidateFilterDelimiters and gonjasafe.FromString; overridden by
// events.CompileFilter in internal/events to share the centralized compilation logic.
var EventFilterValidator = func(filter string) error {
	if err := ValidateFilterDelimiters(filter); err != nil {
		return err
	}
	_, err := gonjasafe.FromString(filter)
	return err
}

const eventFilterNeedsTemplateMsg = `Event trigger filter: Filter expression should use template syntax like {{ event.property == "value" }}`

// ValidateFilterDelimiters checks that brackets, parentheses, and braces are
// properly balanced within a filter string, taking into account strings and comments.
func ValidateFilterDelimiters(filter string) error {
	var stack []rune
	n := len(filter)
	inSingleQuote := false
	inDoubleQuote := false

	for i := 0; i < n; i++ {
		ch := rune(filter[i])

		// Handle comments: {# ... #}
		if !inSingleQuote && !inDoubleQuote && ch == '{' && i+1 < n && filter[i+1] == '#' {
			closeIdx := -1
			for j := i + 2; j+1 < n; j++ {
				if filter[j] == '#' && filter[j+1] == '}' {
					closeIdx = j + 1
					break
				}
			}
			if closeIdx == -1 {
				return fmt.Errorf("unclosed comment '{#'")
			}
			i = closeIdx
			continue
		}

		// Handle string escapes
		if (inSingleQuote || inDoubleQuote) && ch == '\\' {
			i++ // skip next escaped character
			continue
		}

		// Handle string literals
		if ch == '\'' && !inDoubleQuote {
			inSingleQuote = !inSingleQuote
			continue
		}
		if ch == '"' && !inSingleQuote {
			inDoubleQuote = !inDoubleQuote
			continue
		}

		// Inside string literals, ignore delimiters
		if inSingleQuote || inDoubleQuote {
			continue
		}

		switch ch {
		case '(', '[', '{':
			stack = append(stack, ch)
		case ')':
			if len(stack) == 0 {
				return fmt.Errorf("unexpected closing delimiter ')'")
			}
			top := stack[len(stack)-1]
			if top != '(' {
				return fmt.Errorf("mismatched delimiter: expected closing for '%c', found ')'", top)
			}
			stack = stack[:len(stack)-1]
		case ']':
			if len(stack) == 0 {
				return fmt.Errorf("unexpected closing delimiter ']'")
			}
			top := stack[len(stack)-1]
			if top != '[' {
				return fmt.Errorf("mismatched delimiter: expected closing for '%c', found ']'", top)
			}
			stack = stack[:len(stack)-1]
		case '}':
			if len(stack) == 0 {
				return fmt.Errorf("unexpected closing delimiter '}'")
			}
			top := stack[len(stack)-1]
			if top != '{' {
				return fmt.Errorf("mismatched delimiter: expected closing for '%c', found '}'", top)
			}
			stack = stack[:len(stack)-1]
		}
	}

	if inSingleQuote || inDoubleQuote {
		return fmt.Errorf("unclosed string literal in filter")
	}

	if len(stack) > 0 {
		return fmt.Errorf("unclosed delimiter '%c'", stack[len(stack)-1])
	}

	return nil
}

type WorkflowDefinition struct {
	Version  string         `yaml:"version,omitempty" json:"version,omitempty" validate:"workflowversion"`
	Inputs   []Input        `yaml:"inputs,omitempty" json:"inputs,omitempty"`
	Triggers []Trigger      `yaml:"triggers" json:"triggers" validate:"required,min=1,dive"`
	Tasks    []Task         `yaml:"tasks" json:"tasks" validate:"required,min=1,dive"`
	Hooks    *Hooks         `yaml:"hooks,omitempty" json:"hooks,omitempty"`
	Output   map[string]any `yaml:"output,omitempty" json:"output,omitempty"`
	// SetExecutionTags list of template strings to generate tags for the execution (e.g. "service:{{ Inputs.service }}")
	SetExecutionTags []string `yaml:"set_execution_tags,omitempty" json:"set_execution_tags,omitempty"`
	// Workflow-level retry policy (overrides per-task if set)
	RetryPolicy *WorkflowRetryPolicy `yaml:"retry_policy,omitempty" json:"retry_policy,omitempty"`
	// Workflow-level timeout (overrides per-task if set), e.g. "30m"
	Timeout string `yaml:"timeout,omitempty" json:"timeout,omitempty" validate:"omitempty,duration"`
	// LLMDescription tells the AI assistant what this automation does and, more
	// importantly, WHEN to reach for it (e.g. "Restarts the payment consumers and
	// drains the stuck queue. Use when payment-service pods are crashlooping with
	// RabbitMQ timeouts."). Required before Workflow.AIInvocable can be set.
	//
	// This lives in the definition — not on the workflow row — because it is
	// content: it snapshots with a published version, so the AI sees what is live
	// rather than a half-finished draft.
	LLMDescription string `yaml:"llm_description,omitempty" json:"llm_description,omitempty"`
	// MaxTier is the highest step tier (tasks.TierRead = 1 to TierUnrestricted
	// = 3) a run of this automation may execute; 0 means no ceiling. It is set
	// from the tier the automation's steps were checked at, so a step that only
	// appears at run time — rendered from a template or an earlier step's
	// output — is refused instead of run.
	MaxTier int `yaml:"max_tier,omitempty" json:"max_tier,omitempty" validate:"min=0,max=3"`
	// Presentation-only canvas layout (per-task coords live on Task.Layout / Trigger.Layout).
	Layout *WorkflowDefinitionLayout `yaml:"layout,omitempty" json:"layout,omitempty"`
}

// WorkflowDefinitionLayout holds workflow-canvas presentation state.
type WorkflowDefinitionLayout struct {
	Viewport *WorkflowViewport `yaml:"viewport,omitempty" json:"viewport,omitempty"`
}

// WorkflowViewport stores ReactFlow camera state (pan + zoom).
type WorkflowViewport struct {
	X    float64 `yaml:"x" json:"x"`
	Y    float64 `yaml:"y" json:"y"`
	Zoom float64 `yaml:"zoom" json:"zoom"`
}

// WorkflowTaskLayout stores a single node's canvas coordinates.
type WorkflowTaskLayout struct {
	X float64 `yaml:"x" json:"x"`
	Y float64 `yaml:"y" json:"y"`
}

// WorkflowRetryPolicy defines retry policy for the whole workflow or as a template for tasks.
type WorkflowRetryPolicy struct {
	InitialInterval        string   `yaml:"initial_interval,omitempty" json:"initial_interval,omitempty"` // e.g. "1s"
	BackoffCoefficient     float64  `yaml:"backoff_coefficient,omitempty" json:"backoff_coefficient,omitempty"`
	MaximumInterval        string   `yaml:"maximum_interval,omitempty" json:"maximum_interval,omitempty"` // e.g. "1m"
	MaximumAttempts        int32    `yaml:"maximum_attempts,omitempty" json:"maximum_attempts,omitempty"`
	NonRetryableErrorTypes []string `yaml:"non_retryable_error_types,omitempty" json:"non_retryable_error_types,omitempty"`
}

// FailurePolicy defines how to handle failures for a task.
type FailurePolicy struct {
	Retry  *WorkflowRetryPolicy `yaml:"retry,omitempty" json:"retry,omitempty"`
	Action string               `yaml:"action,omitempty" json:"action,omitempty"` // e.g. "continue", "fail" (default)
}

// ApprovalSkip is an account admin's mark on one approval step: it answers
// itself with Answer, the option its one change step (GatedTaskID) waits for,
// while the definition a run executes hashes to StepHash (#44556).
type ApprovalSkip struct {
	TaskID      string `json:"task_id"`
	GatedTaskID string `json:"gated_task_id"`
	Answer      string `json:"answer"`
	StepHash    string `json:"-"`
	// Undo is the admin's note on how to undo the change, written when marking.
	Undo      string `json:"undo"`
	CleanRuns int    `json:"clean_runs"`
	// QualifyingRuns are the approved runs with no failure the mark was set on.
	QualifyingRuns []ApprovalSkipRun `json:"qualifying_runs"`
	AllowedBy      string            `json:"allowed_by"`
	AllowedByName  string            `json:"allowed_by_name,omitempty"`
	AllowedAt      time.Time         `json:"allowed_at"`
}

// ApprovalSkipRun is one approved run with no failure a mark was set on.
type ApprovalSkipRun struct {
	ExecutionID string `json:"execution_id"`
	Approver    string `json:"approver"`
}

// ApprovalSkipTarget is what a definition lets one approval step answer from
// a mark: the hash of the whole definition, the change step it gates and the
// option that step waits for.
type ApprovalSkipTarget struct {
	Hash        string `json:"hash"`
	GatedTaskID string `json:"gated_task_id"`
	Answer      string `json:"answer"`
}

// ApprovalSkipCheck says whether an approval step may run without asking,
// and why not.
type ApprovalSkipCheck struct {
	TaskID       string        `json:"task_id"`
	GatedTaskID  string        `json:"gated_task_id,omitempty"`
	Answer       string        `json:"answer,omitempty"`
	CleanRuns    int           `json:"clean_runs"`
	RequiredRuns int           `json:"required_runs"`
	ScannedRuns  int           `json:"scanned_runs"`
	Eligible     bool          `json:"eligible"`
	Reasons      []string      `json:"reasons"`
	Skip         *ApprovalSkip `json:"skip"`
	// Change is what the gated step does, set when the definition passes the
	// rule, so an admin confirms the real change before marking.
	Change *ApprovalSkipChange `json:"change,omitempty"`
}

// ApprovalSkipChange is the one change a marked approval step lets through:
// a horizontal rightsize, by or to a replica count, held by a limit.
type ApprovalSkipChange struct {
	StepID    string `json:"step_id"`
	Kind      string `json:"kind"`
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	Direction string `json:"direction"`
	// Exactly one of ChangeBy and ChangeTo is set, in replicas.
	ChangeBy *int64 `json:"change_by,omitempty"`
	ChangeTo *int64 `json:"change_to,omitempty"`
	// Limit is the max when scaling up, the min when scaling down.
	Limit int64 `json:"limit"`
	// PullRequest is true when the step opens a GitOps pull request instead
	// of changing the cluster.
	PullRequest bool `json:"pull_request"`
}

// WorkflowUser represents user information for created_by/updated_by fields.
type WorkflowUser struct {
	ID          string `json:"id"`
	DisplayName string `json:"display_name"`
	Username    string `json:"username"`
}

type Workflow struct {
	ID                         string                  `json:"id" yaml:"id"`
	TenantID                   string                  `json:"tenant_id" yaml:"tenant_id"`
	AccountID                  string                  `json:"account_id" yaml:"account_id"`
	Definition                 WorkflowDefinition      `json:"definition" yaml:"definition" validate:"required"`
	Tags                       map[string]any          `json:"tags,omitempty" yaml:"tags,omitempty"`
	Status                     WorkflowStatus          `json:"status,omitempty" yaml:"status,omitempty"`
	LastExecutionStatus        WorkflowExecutionStatus `json:"last_execution_status,omitempty" yaml:"last_execution_status,omitempty"`
	LastExecutionStatusMessage *string                 `json:"last_execution_status_message,omitempty" yaml:"last_execution_status_message,omitempty"`
	LastExecutionTime          *time.Time              `json:"last_execution_time,omitempty" yaml:"last_execution_time,omitempty"`
	LastExecutionVersion       *int                    `json:"last_execution_version,omitempty" yaml:"last_execution_version,omitempty"`
	// LastExecutionFailedStepCount is derived from the status message of a
	// completed last run whose continue-on-failure steps failed.
	LastExecutionFailedStepCount int    `json:"last_execution_failed_step_count,omitempty" yaml:"-"`
	Name                         string `json:"name" yaml:"name" validate:"required,workflowname"`
	// Description is the human-facing workflow description. Workflow YAML has
	// always accepted a top-level `description:` key; before this field existed
	// yaml.v3 silently discarded it.
	Description *string `json:"description,omitempty" yaml:"description,omitempty"`
	// AIInvocable opts this workflow in to invocation by the AI assistant.
	// Default false — the AI cannot run an automation nobody opted in.
	//
	// Workflow-level rather than part of the versioned definition so that
	// revocation is immediate: unchecking it stops AI runs at once instead of
	// waiting for a publish + make-live, and a version rollback cannot silently
	// re-expose an automation. Enforced server-side on every AI-originated
	// workflow run, so it is a real boundary and not merely a discovery filter
	// — within its scope, which is workflow execution, including a dry run of
	// a saved workflow. Running a single task standalone and dry-running a
	// composed definition are separate routes that have no workflow to opt in;
	// see the SCOPE note on assertAIInvocationAllowed.
	//
	// Setting it requires the definition to carry a non-empty LLMDescription and
	// a manual trigger (see validateWorkflowStructLevel).
	AIInvocable bool `json:"ai_invocable" yaml:"ai_invocable,omitempty"`
	// AIAutoApprove lets the AI assistant run this workflow without pausing for
	// the in-chat confirmation card. Default false — every AI-originated run
	// asks first unless a human has said otherwise for this specific automation.
	//
	// It narrows nothing and widens nothing about WHICH automations the AI may
	// run: assertAIInvocationAllowed and the calling user's own RBAC apply
	// exactly as before. It only removes the "are you sure" step, and only for
	// the automation tool synthesised from this workflow.
	//
	// Meaningless without AIInvocable, and validated as such: there is no
	// "auto-approve an automation the AI may not invoke". The two service paths
	// that drop AIInvocable (an AI-originated update, and a definition that
	// stops supporting AI invocation) drop this with it, so the pair can never
	// come apart.
	AIAutoApprove bool          `json:"ai_auto_approve" yaml:"ai_auto_approve,omitempty"`
	CreatedBy     string        `json:"created_by,omitempty" yaml:"created_by,omitempty"`
	CreatedByUser *WorkflowUser `json:"created_by_user,omitempty" yaml:"created_by_user,omitempty"`
	UpdatedBy     string        `json:"updated_by,omitempty" yaml:"updated_by,omitempty"`
	UpdatedByUser *WorkflowUser `json:"updated_by_user,omitempty" yaml:"updated_by_user,omitempty"`
	CreatedAt     time.Time     `json:"created_at,omitempty" yaml:"created_at,omitempty"`
	UpdatedAt     time.Time     `json:"updated_at,omitempty" yaml:"updated_at,omitempty"`
	// CreatedFromSessionID is the LLM conversation session_id that produced this
	// workflow. Set on create only; never overwritten by Update so the UI can always
	// deep-link back to the original chat. NULL for UI/manual workflows.
	CreatedFromSessionID *string      `json:"created_from_session_id,omitempty" yaml:"created_from_session_id,omitempty"`
	TriggerDetails       *TriggerInfo `json:"trigger_details,omitempty" yaml:"trigger_details,omitempty"`
	DryRun               bool         `json:"dry_run,omitempty" yaml:"dry_run,omitempty"`
	// TriggeredByUser is a transient field populated before workflow execution.
	// Identifies the user who triggered this run (manual/retrigger). Empty for
	// scheduled/webhook/event-rule triggers.
	TriggeredByUser *WorkflowUser `json:"triggered_by_user,omitempty" yaml:"triggered_by_user,omitempty"`
	// SourceWorkflowID is a transient field set on dry runs only: the saved
	// automation the dry run was started from, checked to exist in the account.
	SourceWorkflowID string `json:"source_workflow_id,omitempty" yaml:"source_workflow_id,omitempty"`
	// RunAsUserID (workflows.run_as_user_id) is the owner unattended runs
	// (schedule, event, webhook) act as, returned for display. Set server-side
	// on create and make-live; never trusted from a request body — run starts
	// read the owner from the store.
	RunAsUserID string `json:"run_as_user_id,omitempty" yaml:"-"`
	// Binding (workflows.bee) is set when the workflow is bound to an agent.
	// Returned for display; set only by an install path, never from a request
	// body.
	Binding *WorkflowBinding `json:"bee,omitempty" yaml:"-"`
	// PrincipalUserID is a transient field set when a run starts: whose rights
	// every step of this run is checked against. The requester for manual and
	// AI runs, RunAsUserID otherwise. Carried in the Temporal input, so it must
	// serialize.
	PrincipalUserID string `json:"principal_user_id,omitempty" yaml:"-"`
	// ApprovalGate is a transient field set when a run starts with an approval
	// in front of its own steps (ApprovalGateTaskID): the gate's reference,
	// which only an approval made through the run gate's own decision carries.
	// Set only by the run tail, never trusted from a stored row or a request.
	ApprovalGate string `json:"approval_gate,omitempty" yaml:"-"`
	// ApprovalGatePassed is set during a gated run, in the run's own memory,
	// once its approval gate accepted an approval. Never serialized, so no
	// input can set it.
	ApprovalGatePassed bool `json:"-" yaml:"-"`
	// ApprovalSkips are the approval steps an account admin let run without
	// asking (workflow_approval_skips), filled in for the editor on read. Never
	// read from a request body: only UpdateApprovalSkip writes them.
	ApprovalSkips []ApprovalSkip `json:"approval_skips,omitempty" yaml:"-"`
	// ApprovalSkipTargets is set when a run starts, in the run's own memory:
	// each top-level approval step this run's definition lets answer from a
	// mark, keyed by its id. Never serialized, so no input can set it.
	ApprovalSkipTargets map[string]ApprovalSkipTarget `json:"-" yaml:"-"`
	// ApprovalSkipDemotions is set when a run ends: the approvals it answered
	// from a mark whose gated step, or the run, then failed. The run's final
	// status update deletes those marks. Serialized only to reach that
	// activity; the executor clears it when a run starts.
	ApprovalSkipDemotions []string `json:"approval_skip_demotions,omitempty" yaml:"-"`
	// RestrictToAccountConfigs is set when the triggering user lacks tenant read
	// access. When true, FetchWorkflowConfigsActivity drops tenant-scoped configs
	// from the run so a `{{ Configs.<tenant_key> }}` reference cannot resolve.
	// Default (zero value) preserves existing behavior for scheduled / event-rule
	// / child-workflow triggers.
	RestrictToAccountConfigs bool `json:"-" yaml:"-"`
	// LiveVersionID is the workflow_versions.id pointed at by
	// workflows.live_version_id. Determines which snapshot Execute runs against;
	// independent of Status. Null only for legacy rows without any published
	// version (post-V736 backfill should leave none in that state).
	LiveVersionID *string `json:"live_version_id,omitempty" yaml:"live_version_id,omitempty"`
	// LiveVersionNumber is the denormalized version_number for the live version.
	// Surfaced so the UI can render badges ("Live: v3") without a second roundtrip.
	LiveVersionNumber *int `json:"live_version_number,omitempty" yaml:"live_version_number,omitempty"`
	// LiveVersionName is the optional user-facing label for the live version.
	LiveVersionName *string `json:"live_version_name,omitempty" yaml:"live_version_name,omitempty"`
	// DraftVersionID is the workflow_versions.id the current draft (workflows.definition)
	// was last branched off — set on create, on publish (= new version), and on restore.
	// Plain draft edits (Update) do NOT mutate it. The editor uses this for accurate
	// lineage rendering ("Draft based on v2, Live is v3") so the strip no longer lies
	// when the user has rolled back to an older version.
	DraftVersionID *string `json:"draft_version_id,omitempty" yaml:"draft_version_id,omitempty"`
	// DraftVersionNumber / DraftVersionName are denormalized projections of the
	// version DraftVersionID points at, surfaced so the editor can render badges
	// without a second roundtrip.
	DraftVersionNumber *int    `json:"draft_version_number,omitempty" yaml:"draft_version_number,omitempty"`
	DraftVersionName   *string `json:"draft_version_name,omitempty" yaml:"draft_version_name,omitempty"`
	// LiveVersionStatus mirrors workflow_versions.status for the live version.
	// Surfaced so the listing / editor can render the per-version state without a
	// second query. Kept in lockstep with workflows.status by the DAO.
	LiveVersionStatus WorkflowStatus `json:"live_version_status,omitempty" yaml:"live_version_status,omitempty"`
	// DraftDiffersFromLive is true when the draft (workflows.definition) differs
	// from the live version's snapshot (JSONB semantic comparison), or when no
	// live version exists yet. Computed by Find; drives the editor's Publish
	// button state and the PublishWorkflow no-change guard. Intentionally not
	// json-omitempty — false ("in sync with live") is a meaningful value.
	DraftDiffersFromLive bool `json:"draft_differs_from_live" yaml:"draft_differs_from_live,omitempty"`
}

// TriggerInfo holds dynamic, non-persisted information about a workflow's triggers.
type TriggerInfo struct {
	NextScheduledRun *time.Time `json:"next_scheduled_run,omitempty"`
}

// MaxWorkflowVersionsPerWorkflow is the retention cap for workflow_versions
// rows per workflow. The live version is always protected from pruning, so the
// effective non-live retention is N-1. Single place to bump if product needs
// deeper history.
const MaxWorkflowVersionsPerWorkflow = 50

// WorkflowVersionSource describes why a version snapshot was written.
type WorkflowVersionSource string

const (
	WorkflowVersionSourceCreate  WorkflowVersionSource = "create"
	WorkflowVersionSourcePublish WorkflowVersionSource = "publish"
	WorkflowVersionSourceRestore WorkflowVersionSource = "restore"
)

// WorkflowVersion is one snapshot of a workflow's definition at a point in time.
type WorkflowVersion struct {
	ID                  string                `json:"id"`
	WorkflowID          string                `json:"workflow_id"`
	VersionNumber       int                   `json:"version_number"`
	Definition          WorkflowDefinition    `json:"definition"`
	Source              WorkflowVersionSource `json:"source"`
	RestoredFromVersion *int                  `json:"restored_from_version,omitempty"`
	Name                *string               `json:"name,omitempty"`
	Description         *string               `json:"description,omitempty"`
	IsLive              bool                  `json:"is_live"`
	// Status is the per-version runtime gate (ACTIVE / PAUSED / INACTIVE). When this
	// version is live, workflows.status mirrors it. Defaults to PAUSED on insert so a
	// brand-new workflow does not silently start firing scheduled / event triggers.
	Status        WorkflowStatus `json:"status,omitempty"`
	CreatedBy     string         `json:"created_by,omitempty"`
	CreatedByUser *WorkflowUser  `json:"created_by_user,omitempty"`
	CreatedAt     time.Time      `json:"created_at"`
}

// WorkflowVersionMemo builds the canonical execution-to-version Temporal Memo
// (MemoWorkflowVersionID / Number / Name) for a version snapshot. Every path
// that runs a specific version — manual/webhook/event/optimization
// (ExecuteWorkflow), retry, scheduled runs, and call-workflow — stamps the same
// keys so GetDetailedWorkflowExecution and retry resolve the run to its version.
func WorkflowVersionMemo(v *WorkflowVersion) map[string]any {
	if v == nil {
		return nil
	}
	name := ""
	if v.Name != nil {
		name = *v.Name
	}
	return map[string]any{
		MemoWorkflowVersionID:     v.ID,
		MemoWorkflowVersionNumber: int64(v.VersionNumber),
		MemoWorkflowVersionName:   name,
	}
}

// WorkflowStatus defines the administrative status of a workflow definition.
type WorkflowStatus string

const (
	// WorkflowStatusActive means the workflow is enabled and can be triggered.
	WorkflowStatusActive WorkflowStatus = "ACTIVE"
	// WorkflowStatusInactive means the workflow is disabled and cannot be triggered.
	WorkflowStatusInactive WorkflowStatus = "INACTIVE"
	// WorkflowStatusPaused means a scheduled workflow is paused, but other triggers may be allowed.
	WorkflowStatusPaused WorkflowStatus = "PAUSED"
)

// WorkflowExecutionStatus defines the possible statuses of a workflow execution.
type WorkflowExecutionStatus string

const (
	WorkflowExecutionStatusRunning        WorkflowExecutionStatus = "RUNNING"
	WorkflowExecutionStatusCompleted      WorkflowExecutionStatus = "COMPLETED"
	WorkflowExecutionStatusFailed         WorkflowExecutionStatus = "FAILED"
	WorkflowExecutionStatusCanceled       WorkflowExecutionStatus = "CANCELED"
	WorkflowExecutionStatusTerminated     WorkflowExecutionStatus = "TERMINATED"
	WorkflowExecutionStatusTimedOut       WorkflowExecutionStatus = "TIMED_OUT"
	WorkflowExecutionStatusContinuedAsNew WorkflowExecutionStatus = "CONTINUED_AS_NEW"
	WorkflowExecutionStatusUnspecified    WorkflowExecutionStatus = "UNSPECIFIED"
)

// TaskStatus defines the possible statuses of a task.
type TaskStatus string

const (
	TaskStatusScheduled TaskStatus = "SCHEDULED"
	TaskStatusStarted   TaskStatus = "STARTED"
	TaskStatusCompleted TaskStatus = "COMPLETED"
	TaskStatusFailed    TaskStatus = "FAILED"
	TaskStatusSkipped   TaskStatus = "SKIPPED"
	TaskStatusTimedOut  TaskStatus = "TIMED_OUT"
	TaskStatusCanceled  TaskStatus = "CANCELED"
)

type Input struct {
	ID          string `yaml:"id" json:"id" validate:"required"`
	Description string `yaml:"description,omitempty" json:"description,omitempty"`
	Type        string `yaml:"type,omitempty" json:"type,omitempty"`
	Default     any    `yaml:"default,omitempty" json:"default,omitempty"`
	Required    bool   `yaml:"required,omitempty" json:"required,omitempty"`
}

type WorkflowTrigger string

const (
	WorkflowTriggerSchedule     WorkflowTrigger = "schedule"
	WorkflowTriggerManual       WorkflowTrigger = "manual"
	WorkflowTriggerWebhook      WorkflowTrigger = "webhook"
	WorkflowTriggerEvent        WorkflowTrigger = "event"
	WorkflowTriggerOptimization WorkflowTrigger = "optimization"
	// WorkflowTriggerCalled tags a run started by another workflow's
	// core.call-workflow step. It is a RUN tag only — deliberately absent from
	// ValidateWorkflowTrigger, since no one can declare it on a definition.
	WorkflowTriggerCalled WorkflowTrigger = "called"
)

// LifecyclePhase is the event-lifecycle phase an event trigger subscribes to,
// declared via the trigger's `on` param. It is a FROZEN WIRE CONTRACT coupled
// by value with api-server's event/lifecycle package (which stamps the phase
// onto the event map as `lifecycle_phase`). Only ADD values — never rename, or
// saved workflow trigger definitions stop matching.
type LifecyclePhase string

const (
	LifecyclePhaseEventCreated           LifecyclePhase = "event.created"
	LifecyclePhaseEventTriaged           LifecyclePhase = "event.triaged"
	LifecyclePhaseEventUpdated           LifecyclePhase = "event.updated"
	LifecyclePhaseInvestigationEnqueued  LifecyclePhase = "investigation.enqueued"
	LifecyclePhaseInvestigationWaiting   LifecyclePhase = "investigation.waiting"
	LifecyclePhaseInvestigationCompleted LifecyclePhase = "investigation.completed"
	LifecyclePhaseInvestigationFailed    LifecyclePhase = "investigation.failed"
	LifecyclePhaseEventResolved          LifecyclePhase = "event.resolved"
	LifecyclePhaseEventClosed            LifecyclePhase = "event.closed"
)

// ErrNoLiveVersion: the workflow has no published version to run. It does not
// heal by retrying, so triggers count it as a permanent failure.
var ErrNoLiveVersion = errors.New("has no live version")

// DefaultLifecyclePhase is assumed when an event trigger omits `on`, so
// pre-lifecycle workflows keep firing at event creation (back-compat).
const DefaultLifecyclePhase = LifecyclePhaseEventCreated

var validLifecyclePhases = map[LifecyclePhase]bool{
	LifecyclePhaseEventCreated:           true,
	LifecyclePhaseEventTriaged:           true,
	LifecyclePhaseEventUpdated:           true,
	LifecyclePhaseInvestigationEnqueued:  true,
	LifecyclePhaseInvestigationWaiting:   true,
	LifecyclePhaseInvestigationCompleted: true,
	LifecyclePhaseInvestigationFailed:    true,
	LifecyclePhaseEventResolved:          true,
	LifecyclePhaseEventClosed:            true,
}

// IsValidLifecyclePhase reports whether p is a known lifecycle phase.
func IsValidLifecyclePhase(p string) bool {
	return validLifecyclePhases[LifecyclePhase(p)]
}

// emittedLifecyclePhases are the phases api-server actually publishes today
// (#43158); a trigger on any other known phase would save but never fire.
var emittedLifecyclePhases = map[LifecyclePhase]bool{
	LifecyclePhaseEventCreated:           true,
	LifecyclePhaseInvestigationCompleted: true,
	LifecyclePhaseInvestigationFailed:    true,
}

// IsEmittedLifecyclePhase reports whether api-server emits phase p to workflows.
func IsEmittedLifecyclePhase(p string) bool {
	return emittedLifecyclePhases[LifecyclePhase(p)]
}

type TriggerInternal struct {
	Name string `json:"name,omitempty"`
}

type Trigger struct {
	Type     WorkflowTrigger     `yaml:"type" json:"type" validate:"required,workflowtrigger"`
	Params   map[string]any      `yaml:"params" json:"params,omitempty"`
	Internal *TriggerInternal    `yaml:"-" json:"internal,omitempty"`
	Layout   *WorkflowTaskLayout `yaml:"layout,omitempty" json:"layout,omitempty"`
}

// EventTypes returns an event trigger's params.event_type, which is stored as a single
// string or a list (what the builder saves). Empty means a wildcard rule.
func (t Trigger) EventTypes() []string {
	var types []string
	switch v := t.Params["event_type"].(type) {
	case string:
		if v != "" {
			types = []string{v}
		}
	case []any:
		for _, item := range v {
			if s, ok := item.(string); ok && s != "" {
				types = append(types, s)
			}
		}
	case []string:
		for _, s := range v {
			if s != "" {
				types = append(types, s)
			}
		}
	}
	return types
}

// ListenAccounts returns the accounts whose events fire this trigger: params.accounts
// (event) or params.clusters (optimization), else the workflow's own account.
func (t Trigger) ListenAccounts(ownAccountID string) []string {
	key := ""
	switch t.Type {
	case WorkflowTriggerEvent:
		key = "accounts"
	case WorkflowTriggerOptimization:
		key = "clusters"
	default:
		return []string{ownAccountID}
	}
	var accounts []string
	switch v := t.Params[key].(type) {
	case []any:
		for _, item := range v {
			if s, ok := item.(string); ok && s != "" {
				accounts = append(accounts, s)
			}
		}
	case []string:
		for _, s := range v {
			if s != "" {
				accounts = append(accounts, s)
			}
		}
	}
	if len(accounts) == 0 {
		return []string{ownAccountID}
	}
	return accounts
}

// HasManualTrigger reports whether the definition declares a manual trigger.
//
// AI invocation is restricted to manually-triggerable automations: a schedule /
// webhook / event-driven automation already has its own trigger contract, and
// firing one out of band from a chat turn is not what its author signed up for.
// Used both by validation (before AIInvocable can be set) and by the
// AI-trigger gate, which re-checks it against the LIVE version at run time.
func (d WorkflowDefinition) HasManualTrigger() bool {
	for _, t := range d.Triggers {
		if t.Type == WorkflowTriggerManual {
			return true
		}
	}
	return false
}

// SupportsAIInvocation reports whether this definition carries what the
// AI-invocation opt-in depends on: something to tell the assistant when to reach
// for the automation, and a manual trigger to reach for it with.
//
// validateWorkflowStructLevel enforces the same two conditions, but separately,
// so it can name which one is missing. This is for the callers that need the
// combined answer as a value: a save that swaps in a definition unable to carry
// the grant drops the grant instead of failing outright, which is what the
// settings UI does when the preconditions stop holding.
func (d WorkflowDefinition) SupportsAIInvocation() bool {
	return strings.TrimSpace(d.LLMDescription) != "" && d.HasManualTrigger()
}

const optimizationNeedsFilterMsg = "Optimization trigger needs at least one filter: Cluster, Category or Rule Name"

// optimizationParamsHaveFilter reports whether params would build a non-empty event filter.
func optimizationParamsHaveFilter(params map[string]any) bool {
	for _, key := range []string{"categories", "rule_names", "clusters"} {
		arr, _ := params[key].([]any)
		for _, item := range arr {
			if s, ok := item.(string); ok && s != "" {
				return true
			}
		}
	}
	if s, ok := params["filter"].(string); ok {
		s = strings.TrimSpace(s)
		s = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(s, "{{"), "}}"))
		return s != ""
	}
	return false
}

// Validate performs struct-level validation for Trigger.
//
// Every trigger type states its own param requirements in its case below, and each
// case is nil-safe (map reads and ranges on a nil map are no-ops, len(nil) is 0), so
// a nil Params block reaches the switch and fails whatever that type actually
// requires. There is deliberately no pre-switch short-circuit: the previous one
// exempted every type except event/optimization, which meant `webhook` (needs
// integration_name) and `schedule` (needs cron) were never checked when the caller
// omitted params entirely — validate answered OK and the subsequent save 400'd
// (#35384). Keep per-type knowledge in the case, never in a guard above it, or the
// next type that gains a required param reintroduces the same hole.
func (t Trigger) Validate(sl validator.StructLevel) {
	switch t.Type {
	case WorkflowTriggerSchedule:
		cronVal, cronOk := t.Params["cron"]
		if !cronOk {
			sl.ReportError(t.Params, "params", "Params", "cron_missing", "")
			return
		}
		cronStr, cronStrOk := cronVal.(string)
		if !cronStrOk || cronStr == "" {
			sl.ReportError(t.Params, "params", "Params", "cron_invalid", "")
			return
		}
		// Parse here rather than letting Temporal be the first thing that reads
		// the expression: schedule registration happens after the workflow row
		// is committed, so a cron Temporal rejects used to leave a scheduleless
		// workflow behind while the API reported a failure.
		if err := ValidateCronExpression(cronStr); err != nil {
			sl.ReportError(t.Params, "params", "Params", "cron_syntax_invalid", "")
			return
		}
		if overlapVal, ok := t.Params["overlap_policy"]; ok {
			overlapStr, ok := overlapVal.(string)
			if !ok {
				sl.ReportError(t.Params, "params", "Params", "overlap_policy_invalid_type", "")
				return
			}
			switch overlapStr {
			case "Skip", "BufferOne", "BufferAll", "CancelOther", "TerminateOther", "AllowAll":
				// Valid
			default:
				sl.ReportError(t.Params, "params", "Params", "overlap_policy_invalid_value", "")
				return
			}
		}
		if catchupVal, ok := t.Params["catchup_window"]; ok {
			catchupStr, ok := catchupVal.(string)
			if !ok {
				sl.ReportError(t.Params, "params", "Params", "catchup_window_invalid_type", "")
				return
			}
			if _, err := time.ParseDuration(catchupStr); err != nil {
				sl.ReportError(t.Params, "params", "Params", "catchup_window_invalid_duration", "")
				return
			}
		}

		// Allow arbitrary params for inputs to support parameter mapping
		// We no longer strictly validate unsupported parameters for schedule triggers

	case WorkflowTriggerWebhook:
		integrationIDVal, integrationIDOk := t.Params["integration_name"]
		if !integrationIDOk {
			sl.ReportError(t.Params, "params", "Params", "integration_name_missing", "")
			return
		}
		integrationIDStr, integrationIDStrOk := integrationIDVal.(string)
		if !integrationIDStrOk || integrationIDStr == "" {
			sl.ReportError(t.Params, "params", "Params", "integration_name_invalid", "")
			return
		}

		// Check for unsupported parameters
		allowedParams := map[string]struct{}{
			"integration_name": {},
			"secret":           {},
			"filter":           {},
		}
		for param := range t.Params {
			if _, exists := allowedParams[param]; !exists {
				sl.ReportError(t.Params, "params", "Params", "unsupported_webhook_param", "Unsupported parameter: "+param)
				return
			}
		}

		// Validate Jinja filter syntax
		if filterVal, ok := t.Params["filter"]; ok {
			filterStr, ok := filterVal.(string)
			if !ok {
				sl.ReportError(t.Params, "params", "Params", "filter_invalid_type", "Filter must be a string")
				return
			}
			if filterStr != "" {
				if _, err := gonjasafe.FromString(filterStr); err != nil {
					sl.ReportError(t.Params, "params", "Params", "filter_invalid_syntax", "Invalid Jinja (Gonja) filter: "+err.Error())
					return
				}
			}
		}
	case WorkflowTriggerEvent:
		allowedParams := map[string]struct{}{
			"event_type": {},
			"filter":     {},
			"on":         {},
			"accounts":   {},
		}
		for param := range t.Params {
			if _, exists := allowedParams[param]; !exists {
				sl.ReportError(t.Params, "params", "Params", "unsupported_event_param", "Unsupported parameter: "+param)
				return
			}
		}

		// `accounts` lists the accounts whose events fire this trigger (default: own).
		if val, ok := t.Params["accounts"]; ok && val != nil {
			arr, arrOk := val.([]any)
			if !arrOk {
				sl.ReportError(t.Params, "params", "Params", "accounts_invalid_type", "accounts must be an array")
				return
			}
			for _, item := range arr {
				if s, strOk := item.(string); !strOk || s == "" {
					sl.ReportError(t.Params, "params", "Params", "accounts_invalid_item", "accounts items must be non-empty strings")
					return
				}
			}
		}

		// `on` is the lifecycle phase this trigger fires on (default
		// event.created when omitted). Must be a known phase.
		if raw, ok := t.Params["on"]; ok && raw != nil {
			s, strOk := raw.(string)
			if !strOk {
				sl.ReportError(t.Params, "params", "Params", "on_invalid_type", "on must be a string lifecycle phase")
				return
			}
			if s != "" && !IsValidLifecyclePhase(s) {
				sl.ReportError(t.Params, "params", "Params", "on_invalid_phase", "Unknown lifecycle phase: "+s)
				return
			}
			if s != "" && !IsEmittedLifecyclePhase(s) {
				sl.ReportError(t.Params, "params", "Params", "on_phase_not_emitted",
					"Lifecycle phase "+s+" is not emitted yet, so this trigger would never fire; use event.created, investigation.completed or investigation.failed")
				return
			}
		}

		var eventTypes []string
		if raw, ok := t.Params["event_type"]; ok && raw != nil {
			switch v := raw.(type) {
			case string:
				if v != "" {
					eventTypes = []string{v}
				}
			case []any:
				for _, item := range v {
					s, strOk := item.(string)
					if !strOk || s == "" {
						sl.ReportError(t.Params, "params", "Params", "event_type_invalid_item", "event_type items must be non-empty strings")
						return
					}
					eventTypes = append(eventTypes, s)
				}
			case []string:
				for _, s := range v {
					if s == "" {
						sl.ReportError(t.Params, "params", "Params", "event_type_invalid_item", "event_type items must be non-empty strings")
						return
					}
					eventTypes = append(eventTypes, s)
				}
			default:
				sl.ReportError(t.Params, "params", "Params", "event_type_invalid_type", "event_type must be a string or array of strings")
				return
			}
		}

		filterStr := ""
		if filterVal, ok := t.Params["filter"]; ok {
			s, ok := filterVal.(string)
			if !ok {
				sl.ReportError(t.Params, "params", "Params", "filter_invalid_type", "Filter must be a string")
				return
			}
			if s != "" {
				// Mirrors the builder form: a filter with no template tags renders as itself and never matches.
				if strings.TrimSpace(s) != "" && !strings.Contains(s, "{{") && !strings.Contains(s, "{%") {
					sl.ReportError(t.Params, "params", "Params", "filter_invalid_syntax", eventFilterNeedsTemplateMsg)
					return
				}
				if err := EventFilterValidator(s); err != nil {
					sl.ReportError(t.Params, "params", "Params", "filter_invalid_syntax", "Invalid Jinja (Gonja) filter: "+err.Error())
					return
				}
			}
			filterStr = strings.TrimSpace(s)
		}

		if len(eventTypes) == 0 && filterStr == "" {
			sl.ReportError(t.Params, "params", "Params", "event_trigger_needs_filter", "Event trigger requires at least one of: event_type, or filter")
			return
		}
	case WorkflowTriggerManual:
		// Manual trigger accepts optional input parameters
	case WorkflowTriggerOptimization:
		if len(t.Params) == 0 {
			sl.ReportError(t.Params, "params", "Params", "optimization_trigger_needs_params", optimizationNeedsFilterMsg)
			return
		}
		// Check for unsupported parameters
		allowedParams := map[string]struct{}{
			"categories": {},
			"rule_names": {},
			"clusters":   {},
			"filter":     {},
		}
		for param := range t.Params {
			if _, exists := allowedParams[param]; !exists {
				sl.ReportError(t.Params, "params", "Params", "unsupported_optimization_param", "Unsupported parameter: "+param)
				return
			}
		}
		// Validate that array params contain strings
		for _, arrayParam := range []string{"categories", "rule_names", "clusters"} {
			if val, ok := t.Params[arrayParam]; ok {
				arr, arrOk := val.([]any)
				if !arrOk {
					sl.ReportError(t.Params, "params", "Params", arrayParam+"_invalid_type", arrayParam+" must be an array")
					return
				}
				for _, item := range arr {
					if _, strOk := item.(string); !strOk {
						sl.ReportError(t.Params, "params", "Params", arrayParam+"_invalid_item", arrayParam+" items must be strings")
						return
					}
				}
			}
		}

		// Validate Jinja filter syntax if provided
		if filterVal, ok := t.Params["filter"]; ok {
			filterStr, ok := filterVal.(string)
			if !ok {
				sl.ReportError(t.Params, "params", "Params", "filter_invalid_type", "Filter must be a string")
				return
			}
			if filterStr != "" {
				if _, err := gonjasafe.FromString(filterStr); err != nil {
					sl.ReportError(t.Params, "params", "Params", "filter_invalid_syntax", "Invalid Jinja (Gonja) filter: "+err.Error())
					return
				}
			}
		}

		// Empty lists build no filter and the trigger loader drops unfiltered
		// optimization rules (storage.BuildOptimizationFilter), so it would never fire.
		if !optimizationParamsHaveFilter(t.Params) {
			sl.ReportError(t.Params, "params", "Params", "optimization_trigger_needs_params", optimizationNeedsFilterMsg)
		}
	}
}

type Task struct {
	ID            string         `yaml:"id" json:"id" validate:"required,taskid"`
	Type          string         `yaml:"type" json:"type" validate:"required"`
	Params        map[string]any `yaml:"params,omitempty" json:"params,omitempty"`
	Tasks         []Task         `yaml:"tasks,omitempty" json:"tasks,omitempty"`
	SetVars       map[string]any `yaml:"set_vars,omitempty" json:"set_vars,omitempty" validate:"setvars"`
	SetState      map[string]any `yaml:"set_state,omitempty" json:"set_state,omitempty" validate:"setstate"`
	DependsOn     []string       `yaml:"depends_on,omitempty" json:"depends_on,omitempty" validate:"dive"`
	If            string         `yaml:"if,omitempty" json:"if,omitempty"`
	Matrix        map[string]any `yaml:"matrix,omitempty" json:"matrix,omitempty"`
	FailurePolicy *FailurePolicy `yaml:"failure_policy,omitempty" json:"failure_policy,omitempty"` // advanced failure policy for this task
	Timeout       string         `yaml:"timeout,omitempty" json:"timeout,omitempty" validate:"omitempty,duration"`
	Hooks         *Hooks         `yaml:"hooks,omitempty" json:"hooks,omitempty"`
	Disabled      bool           `yaml:"disabled,omitempty" json:"disabled,omitempty"`
	// PrevEdges is opaque UI metadata, written by the frontend toggle-disable
	// flow and round-tripped through the workflow definition. Nothing in the
	// executor, validator, or any other backend code path reads it, which is
	// why the type is `any`: the frontend has shipped two shapes
	// (`[]StashedEdge` from the original disable PR and `{originals, splices?}`
	// from the splice-on-disable PR), and `app/src/components1/workflow/utils/
	// toggleTaskDisable.ts` (`unpackStash`) is the canonical reader that
	// normalizes both. Do not narrow the type here without first converging
	// the frontend on a single canonical shape and migrating saved workflows.
	PrevEdges any                 `yaml:"_prev_edges,omitempty" json:"_prev_edges,omitempty"`
	Layout    *WorkflowTaskLayout `yaml:"layout,omitempty" json:"layout,omitempty"`
	// OriginalID is the pre-rename ID of a task hydrated into an inline child
	// scope as "<parent>-<id>". Runtime only, never serialized.
	OriginalID string `yaml:"-" json:"-"`
}

// SetVarConfig is a helper struct for validating the polymorphic set_vars field.
type SetVarConfig struct {
	Value any `yaml:"value" json:"value" validate:"required"`
	// Future: Sensitive bool
}

// SetStateConfig is a helper struct for validating the polymorphic set_state field.
type SetStateConfig struct {
	Value any    `yaml:"value" json:"value" validate:"required"`
	TTL   string `yaml:"ttl,omitempty" json:"ttl,omitempty" validate:"omitempty,duration"`
}

// WorkflowStateItem represents a single persistent state entry with metadata.
type WorkflowStateItem struct {
	Key                      string     `json:"key"`
	Value                    any        `json:"value"`
	UpdatedAt                time.Time  `json:"updated_at"`
	ExpiresAt                *time.Time `json:"expires_at,omitempty"`
	LastUpdatedByExecutionID string     `json:"last_updated_by_execution_id,omitempty"`
	LastUpdatedByTaskID      string     `json:"last_updated_by_task_id,omitempty"`
}

// TaskDefinition represents the metadata for a registered task type.
type TaskDefinition struct {
	Name         string         `json:"name"`
	DisplayName  string         `json:"display_name,omitempty"`
	Description  string         `json:"description,omitempty"`
	InputSchema  map[string]any `json:"input_schema,omitempty"`
	OutputSchema map[string]any `json:"output_schema,omitempty"`
	RuntimeNotes []string       `json:"runtime_notes,omitempty"`
	Aliases      []string       `json:"aliases,omitempty"`
}

type ListTaskDefinitionResponse struct {
	Tasks []TaskDefinition `json:"tasks"`
}

type Action struct {
	Type   string         `yaml:"type" json:"type" validate:"required"`
	Params map[string]any `yaml:"params" json:"params"`
}

type Hooks struct {
	Success []Action `yaml:"success" json:"success"`
	Failure []Action `yaml:"failure" json:"failure"`
	Always  []Action `yaml:"always" json:"always"`
}

type ListWorkflowRequest struct {
	NextPageToken       string                  `json:"next_page_token,omitempty"`
	Limit               int                     `json:"limit,omitempty"`
	Tags                map[string]string       `json:"tags,omitempty"`
	TagsText            []string                `json:"tags_text,omitempty"`
	Name                string                  `json:"name,omitempty"`
	Status              WorkflowStatus          `json:"status,omitempty"`
	LastExecutionStatus WorkflowExecutionStatus `json:"last_execution_status,omitempty"`
	TriggerType         string                  `json:"trigger_type,omitempty"`
	CreatedBy           string                  `json:"created_by,omitempty"`
	// AIInvocable filters to workflows opted in to (or out of) AI invocation.
	// A pointer so that "unset" stays distinct from "explicitly false" — the
	// AI-tool discovery listing asks for true, while the normal UI listing sends
	// nothing and keeps seeing every workflow.
	AIInvocable *bool `json:"ai_invocable,omitempty"`
}

type ListWorkflowResponse struct {
	Workflows     []Workflow `json:"workflows"`
	NextPageToken string     `json:"next_page_token,omitempty"`
	TotalCount    int        `json:"total_count"`
}

// AIWorkflowCandidate is one automation the AI assistant may run, as returned by
// the AI search. Deliberately narrow: the AI needs to decide *whether* this is
// the right automation and *what to pass it*, nothing more. The full definition
// — every task, its rendered params, the canvas layout — would be a large
// distraction in a chat turn.
type AIWorkflowCandidate struct {
	ID string `json:"id"`
	// AccountID is the account the automation belongs to and runs on. A search
	// across the caller's other accounts returns automations from several.
	AccountID string `json:"account_id,omitempty"`
	// Name is the human name, useful both for matching and for naming the
	// automation back to the user before running it.
	Name string `json:"name"`
	// Description is the human-facing summary; LLMDescription says when to reach
	// for this automation and is the field that actually drives selection.
	Description    string `json:"description,omitempty"`
	LLMDescription string `json:"llm_description"`
	// Inputs is the live version's input declaration, so the model can fill
	// parameters in without a second round trip to workflow_get.
	Inputs []Input `json:"inputs,omitempty"`
	// AutoApprove says the author has allowed the assistant to run this
	// automation without asking the user to confirm first.
	AutoApprove bool `json:"auto_approve,omitempty"`
	// HasApprovalStep: the live definition contains a core.approval task, so a
	// run can stop and wait for a person partway.
	HasApprovalStep bool `json:"has_approval_step,omitempty"`
	// Version is the live version's id, so a caller can tell the automation
	// changed since it last read it. Empty where it is not read.
	Version string `json:"version,omitempty"`
}

// AIInvocableWorkflow pairs a workflow's identity with the definition that would
// actually run — the live version snapshot, not the draft.
type AIInvocableWorkflow struct {
	ID          string
	AccountID   string
	Name        string
	Description string
	// AutoApprove mirrors Workflow.AIAutoApprove. It travels with the candidate
	// because llm-server decides whether to show a confirmation card at the
	// moment it synthesises the tool, and has no other route to this column.
	AutoApprove bool
	// Version is the live version's id (workflows.live_version_id); empty where
	// it is not read.
	Version string
	// Definition is the LIVE version's definition.
	Definition WorkflowDefinition
}

// AIToolCandidate is an automation that is, or could be, offered to the AI
// assistant as a tool: not an agent's, and either opted in or carrying an AI
// description in its draft. Live is the published version's definition, nil
// when nothing is published.
type AIToolCandidate struct {
	ID            string
	Name          string
	Description   string
	AccountID     string
	Status        WorkflowStatus
	AIInvocable   bool
	AIAutoApprove bool
	CreatedBy     *WorkflowUser
	Live          *WorkflowDefinition
}

// AIToolSetting is one row of the AI settings list: an automation's two AI
// flags and whether the assistant is offered it right now, with the reason
// when it is not (see workflow.aiOfferReason for the codes).
type AIToolSetting struct {
	ID               string         `json:"id"`
	Name             string         `json:"name"`
	AccountID        string         `json:"account_id"`
	Status           WorkflowStatus `json:"status"`
	AIInvocable      bool           `json:"ai_invocable"`
	AIAutoApprove    bool           `json:"ai_auto_approve"`
	Offered          bool           `json:"offered"`
	NotOfferedReason string         `json:"not_offered_reason,omitempty"`
	CreatedByUser    *WorkflowUser  `json:"created_by_user,omitempty"`
}

// ListAIToolSettingsResponse is the AI settings list.
type ListAIToolSettingsResponse struct {
	Workflows []AIToolSetting `json:"workflows"`
}

// AIWorkflowSearchResponse is the AI search result set.
type AIWorkflowSearchResponse struct {
	Workflows []AIWorkflowCandidate `json:"workflows"`
	// TotalInvocable is how many automations were eligible before ranking, so a
	// caller can tell "nothing matched your query" from "nothing is opted in" —
	// two situations that need very different advice to the user.
	TotalInvocable int `json:"total_invocable"`
}

// WorkflowCaller is a lightweight projection returned by ListCallers — just
// enough to render a "where used" warning before deleting / renaming a workflow
// without serialising the entire calling workflow's definition.
type WorkflowCaller struct {
	ID     string         `json:"id"`
	Name   string         `json:"name"`
	Status WorkflowStatus `json:"status"`
}

type ListWorkflowCallersResponse struct {
	Callers []WorkflowCaller `json:"callers"`
}

// UpdateWorkflowExecutionSignal defines the payload for updating a workflow execution.
type UpdateWorkflowExecutionSignal struct {
	Inputs map[string]any `json:"inputs"`
}

// StateUpdateDTO is used to pass state updates from Executor to Activity
type StateUpdateDTO struct {
	Value any    `json:"value"`
	TTL   string `json:"ttl,omitempty"` // Duration string, e.g., "1h"
}

// TaskExecutionDetails holds details about a single task's execution within a workflow run.
type TaskExecutionDetails struct {
	ID               string                 `json:"id"`                    // Our internal Task ID
	ActivityID       string                 `json:"activity_id,omitempty"` // Temporal Activity ID
	Type             string                 `json:"type"`
	Status           TaskStatus             `json:"status"` // e.g., "SCHEDULED", "STARTED", "COMPLETED", "FAILED", "TIMED_OUT" (can map from Temporal enums)
	ScheduledEventID int64                  `json:"scheduled_event_id,omitempty"`
	StartedEventID   int64                  `json:"started_event_id,omitempty"`
	CompletedEventID int64                  `json:"completed_event_id,omitempty"`
	StartTime        *time.Time             `json:"start_time,omitempty"`
	EndTime          *time.Time             `json:"end_time,omitempty"`
	Input            map[string]any         `json:"input,omitempty"`
	RenderedParams   map[string]any         `json:"rendered_params,omitempty"`
	Output           any                    `json:"output,omitempty"`
	Error            string                 `json:"error,omitempty"`
	Attempt          int                    `json:"attempt,omitempty"`
	RetryPolicy      *WorkflowRetryPolicy   `json:"retry_policy,omitempty"` // Details about retry policy
	Children         []TaskExecutionDetails `json:"children,omitempty"`     // For group tasks
}

// WorkflowExecutionDetails holds comprehensive information about a workflow execution.
type WorkflowExecutionDetails struct {
	WorkflowId       string                  `json:"workflow_id"`
	Id               string                  `json:"id"`
	ParentWorkflowID string                  `json:"parent_workflow_id,omitempty"`
	TriggeredBy      string                  `json:"triggered_by,omitempty"`
	Status           WorkflowExecutionStatus `json:"status"` // Overall workflow status
	StartTime        *time.Time              `json:"start_time"`
	CloseTime        *time.Time              `json:"close_time"`
	HistoryLength    int64                   `json:"history_length"`
	Inputs           map[string]any          `json:"inputs,omitempty"` // Workflow inputs
	TaskQueue        string                  `json:"task_queue,omitempty"`
	HistorySizeBytes int64                   `json:"history_size_bytes,omitempty"`
	SearchAttributes map[string]any          `json:"search_attributes,omitempty"`
	Memo             map[string]any          `json:"memo,omitempty"`
	WorkflowResult   any                     `json:"workflow_result"` // New field for overall workflow result
	Error            string                  `json:"error,omitempty"` // Failure reason if the workflow failed
	Tasks            []TaskExecutionDetails  `json:"tasks"`           // Details for each task
	FailedSteps
	// Definition is the workflow definition snapshot captured when this run started,
	// reconstructed from the Temporal WORKFLOW_EXECUTION_STARTED event input. This may
	// differ from the current saved definition if the workflow was edited after the run.
	// Use this (not the live saved def) when diagnosing what actually failed.
	Definition *WorkflowDefinition `json:"definition,omitempty"`
	// VersionID / VersionNumber / VersionName link this execution back to the
	// workflow_versions row that was live at trigger time. Sourced from the
	// Temporal Memo keys stamped by ExecuteWorkflow. Nil for legacy runs that
	// predate execution-to-version linkage.
	VersionID     *string `json:"version_id,omitempty"`
	VersionNumber *int    `json:"version_number,omitempty"`
	VersionName   *string `json:"version_name,omitempty"`
	// DefinitionSource explains where Definition came from:
	//   "version"       — loaded from workflow_versions by VersionID (preferred)
	//   "live_fallback" — version row missing or no Memo keys; loaded from
	//                     workflows.definition (current draft). UI should warn.
	//   "history"       — reconstructed from Temporal history (non-persisted
	//                     workflows: inline / dry-run).
	DefinitionSource string `json:"definition_source,omitempty"`
}

// WorkflowExecutionSummary provides a concise overview of a workflow execution.
// WorkflowID is the automation definition ID (stable across runs) — same ID
// callers pass to endpoints like GET /workflows/{id}/runs/{execution_id}.
// TemporalWorkflowID is Temporal's internal per-run workflow ID; it is not
// serialized because it is only meaningful inside server-side Temporal calls
// (e.g. TerminateWorkflow) and leaking it has previously confused clients.
type WorkflowExecutionSummary struct {
	WorkflowID         string                  `json:"workflow_id"`
	TemporalWorkflowID string                  `json:"-"`
	ID                 string                  `json:"id"` // This is the RunID
	Status             WorkflowExecutionStatus `json:"status"`
	StartTime          *time.Time              `json:"start_time,omitempty"`
	CloseTime          *time.Time              `json:"close_time,omitempty"`
	TriggeredBy        string                  `json:"triggered_by,omitempty"`
	TriggerType        string                  `json:"trigger_type,omitempty"`
	ParentWorkflowID   string                  `json:"parent_workflow_id,omitempty"`
	WorkflowName       string                  `json:"workflow_name,omitempty"`
	Version            *int                    `json:"version,omitempty"`
	VersionNumber      *int                    `json:"version_number,omitempty"`
	FailedSteps
}

// FailedSteps marks a completed run whose continue-on-failure steps failed;
// zero on a clean run. Read back from the run's Memo.
type FailedSteps struct {
	FailedStepCount      int    `json:"failed_step_count,omitempty"`
	FirstFailedStep      string `json:"first_failed_step,omitempty"`
	FirstFailedStepError string `json:"first_failed_step_error,omitempty"`
}

// ListWorkflowExecutionResponse contains a list of workflow executions.
type ListWorkflowExecutionResponse struct {
	Executions    []WorkflowExecutionSummary `json:"executions"`
	NextPageToken string                     `json:"next_page_token,omitempty"`
}

type WorkflowEventTriggerRule struct {
	WorkflowID     string          `db:"id"`
	TenantID       string          `db:"tenant_id"`
	AccountID      string          `db:"account_id"`
	EventType      string          `db:"event_type"`
	Filter         string          `db:"filter"`
	TriggerType    WorkflowTrigger `db:"trigger_type"`
	LifecyclePhase string          `db:"lifecycle_phase"`
	// ListenAccountID is the account whose events fire this rule; empty means AccountID.
	ListenAccountID string `db:"listen_account_id"`
}

// CheckTriggerMatchRequest asks whether a payload would fire a trigger. The trigger
// is passed in full, not looked up: the builder's copy may not be saved yet.
type CheckTriggerMatchRequest struct {
	TriggerType WorkflowTrigger `json:"trigger_type" validate:"required"`
	// Params as persisted: event -> filter/event_type/on;
	// optimization -> categories/rule_names/clusters/filter.
	Params  map[string]any `json:"params"`
	Payload map[string]any `json:"payload" validate:"required"`
}

// CheckTriggerMatchGate names the stage that decided the result, so the UI can say
// which part of the configuration rejected the event.
type CheckTriggerMatchGate string

const (
	CheckTriggerGateEventType CheckTriggerMatchGate = "event_type"
	CheckTriggerGatePhase     CheckTriggerMatchGate = "lifecycle_phase"
	CheckTriggerGateFilter    CheckTriggerMatchGate = "filter"
	CheckTriggerGateAccount   CheckTriggerMatchGate = "account"
)

// CheckTriggerMatchResponse reports whether the payload matched. Error is set
// when the filter could not be evaluated at all (bad syntax, a filter that
// panics) — distinct from a filter that evaluated cleanly to false.
type CheckTriggerMatchResponse struct {
	Matched bool                  `json:"matched"`
	Gate    CheckTriggerMatchGate `json:"gate,omitempty"`
	Reason  string                `json:"reason,omitempty"`
	Error   string                `json:"error,omitempty"`
	// Filter is the expression that was evaluated. For optimization triggers
	// this is the expression built from the dropdowns, which the user never sees
	// otherwise.
	Filter string `json:"filter,omitempty"`
}

// DryRunWorkflowRequest defines the input for a workflow dry-run.
type DryRunWorkflowRequest struct {
	Definition WorkflowDefinition `json:"definition" validate:"required"`
	Inputs     map[string]any     `json:"inputs"`
	// Name is the automation name, surfaced in notifications (e.g. approval
	// emails). Falls back to a synthetic placeholder when empty.
	Name string `json:"name,omitempty"`
	// WorkflowID names the saved automation Definition was read from, when it
	// was. An AI-originated dry run that names one faces the same gate as a
	// real run of it (assertAIDryRunAllowed).
	WorkflowID string `json:"workflow_id,omitempty"`
}

// DryRunWorkflowResponse defines the output for a workflow dry-run.
type DryRunWorkflowResponse struct {
	// ExecutionID is the dry run's Temporal workflow id ("dry-run-…").
	ExecutionID string                  `json:"execution_id,omitempty"`
	Status      WorkflowExecutionStatus `json:"status"`
	Output      any                     `json:"output,omitempty"`
	Error       string                  `json:"error,omitempty"`
	Tasks       []TaskExecutionDetails  `json:"tasks,omitempty"`
	Inputs      map[string]any          `json:"inputs,omitempty"`
}
