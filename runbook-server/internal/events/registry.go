package events

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"nudgebee/runbook/internal/gonjasafe"
	"nudgebee/runbook/internal/model"

	"github.com/nikolalohinski/gonja/v2/exec"
)

func init() {
	model.EventFilterValidator = func(filter string) error {
		_, err := CompileFilter(filter)
		return err
	}
}

type TriggerStore interface {
	FindEventTriggers(ctx context.Context) ([]model.WorkflowEventTriggerRule, error)
}

type CompiledRule struct {
	Rule  model.WorkflowEventTriggerRule
	Query *exec.Template
}

type EventRegistry struct {
	store  TriggerStore
	logger *slog.Logger

	mu sync.RWMutex
	// map[EventType][]CompiledRule — rules scoped to a specific event_type.
	triggers map[string][]CompiledRule
	// Rules with no event_type scope; evaluated against every event. Each must have a compiled Query.
	wildcard []CompiledRule

	// ready is closed by the first successful Refresh. Until then the registry
	// holds no rules, and "no match" means "not loaded", not "nothing to run".
	ready     chan struct{}
	readyOnce sync.Once
}

func NewEventRegistry(store TriggerStore, logger *slog.Logger) *EventRegistry {
	return &EventRegistry{
		store:    store,
		logger:   logger,
		triggers: make(map[string][]CompiledRule),
		ready:    make(chan struct{}),
	}
}

// Ready is closed once the registry has loaded its rules at least once.
func (r *EventRegistry) Ready() <-chan struct{} {
	return r.ready
}

// IsReady reports whether the registry has loaded its rules at least once.
func (r *EventRegistry) IsReady() bool {
	select {
	case <-r.ready:
		return true
	default:
		return false
	}
}

// WaitReady waits up to timeout for the first load and reports whether it
// happened.
func (r *EventRegistry) WaitReady(ctx context.Context, timeout time.Duration) bool {
	if r.IsReady() {
		return true
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-r.ready:
		return true
	case <-timer.C:
		return false
	case <-ctx.Done():
		return false
	}
}

func (r *EventRegistry) Refresh(ctx context.Context) error {
	rules, err := r.store.FindEventTriggers(ctx)
	if err != nil {
		return fmt.Errorf("failed to fetch event triggers: %w", err)
	}

	newTriggers := make(map[string][]CompiledRule)
	var newWildcard []CompiledRule
	for _, rule := range rules {
		var query *exec.Template
		if rule.Filter != "" {
			q, err := CompileFilter(rule.Filter)
			if err != nil {
				r.logger.Error("failed to compile gonja filter", "workflow_id", rule.WorkflowID, "filter", rule.Filter, "error", err)
				continue
			}
			query = q
		}

		cr := CompiledRule{Rule: rule, Query: query}
		if rule.EventType == "" {
			// Wildcard rules must have a filter — an unfiltered wildcard would match every event.
			// The validator enforces this; we drop here defensively to protect against legacy/malformed rows.
			if query == nil {
				r.logger.Warn("dropping wildcard event trigger with no filter", "workflow_id", rule.WorkflowID)
				continue
			}
			newWildcard = append(newWildcard, cr)
			continue
		}
		newTriggers[rule.EventType] = append(newTriggers[rule.EventType], cr)
	}

	r.mu.Lock()
	r.triggers = newTriggers
	r.wildcard = newWildcard
	r.mu.Unlock()
	r.readyOnce.Do(func() { close(r.ready) })

	if len(rules) > 0 {
		r.logger.Info("refreshed event triggers", "count", len(rules), "wildcard_count", len(newWildcard))
	}
	return nil
}

func (r *EventRegistry) StartSync(ctx context.Context, interval time.Duration) {
	// Initial load: retry with backoff rather than wait a whole interval, since
	// event triggers can't match anything until it succeeds.
	for backoff := time.Second; ; backoff = min(backoff*2, interval) {
		err := r.Refresh(ctx)
		if err == nil {
			break
		}
		r.logger.Error("initial event registry refresh failed; retrying", "retry_in", backoff, "error", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := r.Refresh(ctx); err != nil {
				r.logger.Error("event registry refresh failed", "error", err)
			}
		}
	}
}

// Match returns the event triggers that fire for an event of the given type,
// account, and lifecycle phase. phase is the event's lifecycle phase
// (model.DefaultLifecyclePhase when the producer didn't stamp one); a rule only
// matches when its declared phase (params.on, default event.created) equals it.
func (r *EventRegistry) Match(eventType string, accountID string, payload any, phase string) []model.WorkflowEventTriggerRule {
	r.mu.RLock()
	defer r.mu.RUnlock()

	var matches []model.WorkflowEventTriggerRule
	matches = r.evaluateRules(r.triggers[eventType], accountID, payload, phase, matches)
	matches = r.evaluateRules(r.wildcard, accountID, payload, phase, matches)
	return matches
}

func (r *EventRegistry) evaluateRules(candidates []CompiledRule, accountID string, payload any, phase string, matches []model.WorkflowEventTriggerRule) []model.WorkflowEventTriggerRule {
	for _, c := range candidates {
		// Strict tenancy check: the event must come from an account this rule listens to.
		// Listen accounts outside the workflow's own are access-checked at save time.
		listenAccountID := c.Rule.ListenAccountID
		if listenAccountID == "" {
			listenAccountID = c.Rule.AccountID
		}
		if listenAccountID != accountID {
			continue
		}

		// Lifecycle-phase gate: a trigger only fires on the phase it declared
		// (params.on, default event.created). Exact match — distinct phases
		// (event.created vs event.triaged vs investigation.completed) never
		// cross, so a single event publishing multiple phases can't double-fire
		// the same workflow. An empty stored phase defaults to event.created
		// (back-compat for rows not produced by the phase-aware DAO).
		rulePhase := c.Rule.LifecyclePhase
		if rulePhase == "" {
			rulePhase = string(model.DefaultLifecyclePhase)
		}
		if rulePhase != phase {
			continue
		}

		matched, err := EvaluateFilter(c.Query, payload)
		if err != nil {
			r.logger.Warn("failed to evaluate gonja filter", "workflow_id", c.Rule.WorkflowID, "filter", c.Rule.Filter, "error", err)
			continue
		}
		if matched {
			matches = append(matches, c.Rule)
		}
	}
	return matches
}

// CompileFilter compiles a filter the same way Refresh does, so callers outside the
// registry report the same syntax errors the live evaluator would.
func CompileFilter(filter string) (*exec.Template, error) {
	if err := model.ValidateFilterDelimiters(filter); err != nil {
		return nil, fmt.Errorf("syntax error in filter: %w", err)
	}
	return gonjasafe.FromString(filter)
}

// EvaluateFilter renders a compiled filter against a payload. A nil query means
// "no filter", matching everything. Single evaluator behind both the live registry
// and the trigger simulator — a second copy would drift.
func EvaluateFilter(query *exec.Template, payload any) (bool, error) {
	if query == nil {
		return true, nil
	}

	// Jinja context uses map[string]any. Inject the built-in date/time vars (now,
	// datetime, timestamp_iso, …) — mirroring workflow task rendering — so trigger
	// filters can do date-based logic, e.g.
	// {{ now() | tz("Asia/Kolkata") | strftime("%H") | int >= 9 }}.
	nowUTC := time.Now().UTC()
	ctx := exec.NewContext(map[string]any{
		"event":         payload,
		"now":           func() time.Time { return time.Now().UTC() },
		"date":          nowUTC.Format("02012006"),
		"date_iso":      nowUTC.Format("2006-01-02"),
		"date_us":       nowUTC.Format("01/02/2006"),
		"time":          nowUTC.Format("1504"),
		"time_hms":      nowUTC.Format("15:04:05"),
		"datetime":      nowUTC.Format("02012006_1504"),
		"timestamp_iso": nowUTC.Format(time.RFC3339),
	})

	var buf bytes.Buffer
	// Recover from filter panics (e.g. tz with an invalid zone, time_add with a
	// bad duration) so a single malformed filter skips its rule instead of
	// crashing the evaluator.
	err := func() (err error) {
		defer func() {
			if rec := recover(); rec != nil {
				if e, ok := rec.(error); ok {
					err = e
				} else {
					err = fmt.Errorf("filter panic: %v", rec)
				}
			}
		}()
		return query.Execute(&buf, ctx)
	}()
	if err != nil {
		return false, err
	}

	// Interpret the template output as a boolean
	// For consistency with task 'if' conditions, assume 'true' or '1' as positive matches.
	resultStr := buf.String()
	return resultStr == "true" || resultStr == "True" || resultStr == "1", nil
}
