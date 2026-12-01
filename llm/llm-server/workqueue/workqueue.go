// Package workqueue is the fair work queue for Nubi (#37948).
//
// Every piece of work of an enabled source type is one row in llm_work_queue while
// it waits for, or holds, a slot. Each pod runs a fixed number of slots per lane and
// takes the next row when a slot frees. For an "exact" lane the pick is serialised
// across all pods, so a tenant's running limit and the slot kept free for other
// tenants hold exactly. Finished work is deleted; the work's own record (an event
// analysis, a message) keeps its history, so nothing here changes what readers see.
package workqueue

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"nudgebee/llm/common"
	"nudgebee/llm/config"
)

// Lane names. A lane is one set of slots; source types in different lanes never
// compete for a slot.
const (
	// LaneBackground runs automatic and workflow investigations.
	LaneBackground = "background"
)

// Source type names.
const (
	// SourceInvestigation is an automatic or workflow investigation of one alert.
	SourceInvestigation = "investigation"
)

// Outcome is what a handler reports when its work has ended.
type Outcome int

const (
	// Done: the work ended (successfully or not) and published its own result.
	Done Outcome = iota
	// Retry: the work could not run now and should be tried again later, the way a
	// RabbitMQ nack-and-requeue is today.
	Retry
)

// Item is one row of llm_work_queue.
type Item struct {
	ID          string     `db:"id"`
	Source      string     `db:"source"`
	Lane        string     `db:"lane"`
	Priority    int        `db:"priority"`
	NewestFirst bool       `db:"newest_first"`
	TenantID    string     `db:"tenant_id"`
	AccountID   string     `db:"account_id"`
	UserID      *string    `db:"user_id"`
	RefType     string     `db:"ref_type"`
	RefID       string     `db:"ref_id"`
	Request     []byte     `db:"request"`
	DedupKey    *string    `db:"dedup_key"`
	Status      string     `db:"status"`
	EnqueuedAt  time.Time  `db:"enqueued_at"`
	NotBefore   time.Time  `db:"not_before"`
	DeadlineAt  *time.Time `db:"deadline_at"`
	Attempts    int        `db:"attempts"`
	ClaimedBy   *string    `db:"claimed_by"`
	ClaimedAt   *time.Time `db:"claimed_at"`
	HeartbeatAt *time.Time `db:"heartbeat_at"`
}

// SourceType describes one kind of work once: where it runs, how it is ordered,
// how long it may wait, and the code that runs it.
type SourceType struct {
	Name string
	Lane string
	// Priority orders source types within a lane; lower goes first.
	Priority int
	// NewestFirst orders a tenant's waiting rows newest first instead of oldest first.
	NewestFirst bool
	// Deadline is how long a row may wait before Expire ends it. Zero means no
	// deadline. It gets the tenant so a per-tenant override can apply.
	Deadline func(tenantID string) time.Duration
	// RunTimeout bounds one run.
	RunTimeout time.Duration
	// Run does the work and blocks until it has ended.
	Run func(ctx context.Context, item Item) Outcome
	// Expire ends a row that waited past its deadline without ever starting, and
	// publishes whatever its callers wait for. The row is deleted only when it
	// returns nil; an error keeps it for the next tick.
	Expire func(ctx context.Context, item Item, waited time.Duration) error
	// GiveUp, optional, ends a row that used its attempts (its runs kept failing or
	// its pod kept dying), and publishes whatever its callers wait for. The row is
	// deleted only when it returns nil.
	GiveUp func(ctx context.Context, item Item) error
}

var (
	registryMu sync.RWMutex
	registry   = map[string]SourceType{}
)

// Register adds a source type. Call it from init().
func Register(s SourceType) {
	if s.Name == "" || s.Lane == "" || s.Run == nil {
		panic("workqueue: source type needs a name, a lane and Run")
	}
	registryMu.Lock()
	defer registryMu.Unlock()
	if _, dup := registry[s.Name]; dup {
		panic("workqueue: source type registered twice: " + s.Name)
	}
	registry[s.Name] = s
}

func sourceType(name string) (SourceType, bool) {
	registryMu.RLock()
	defer registryMu.RUnlock()
	s, ok := registry[name]
	return s, ok
}

// sourcesInLane lists the registered source types of a lane, sorted, so a lane
// keeps draining rows of a type after it is disabled.
func sourcesInLane(lane string) []string {
	registryMu.RLock()
	defer registryMu.RUnlock()
	var out []string
	for name, s := range registry {
		if s.Lane == lane {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

func lanes() []string {
	registryMu.RLock()
	defer registryMu.RUnlock()
	seen := map[string]bool{}
	var out []string
	for _, s := range registry {
		if !seen[s.Lane] {
			seen[s.Lane] = true
			out = append(out, s.Lane)
		}
	}
	sort.Strings(out)
	return out
}

// TenantOverride changes the queue's defaults for one tenant.
type TenantOverride struct {
	InvestigationDeadlineMinutes *int `json:"investigation_deadline_minutes,omitempty"`
	BackgroundMaxRunning         *int `json:"background_max_running,omitempty"`
}

// ParseTenantOverrides parses LLM_SERVER_WORK_QUEUE_TENANT_OVERRIDES strictly: unknown fields,
// blank or repeated tenant ids and values below 1 are errors. Tenant ids are trimmed
// and lowercased, the form Postgres prints a uuid in, so they match the claim's
// tenant_id::text.
func ParseTenantOverrides(raw string) (map[string]TenantOverride, error) {
	out := map[string]TenantOverride{}
	if strings.TrimSpace(raw) == "" {
		return out, nil
	}
	parsed := map[string]TenantOverride{}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&parsed); err != nil {
		return nil, fmt.Errorf("workqueue: invalid LLM_SERVER_WORK_QUEUE_TENANT_OVERRIDES: %w", err)
	}
	for key, o := range parsed {
		tenant := strings.ToLower(strings.TrimSpace(key))
		if tenant == "" {
			return nil, errors.New("workqueue: invalid LLM_SERVER_WORK_QUEUE_TENANT_OVERRIDES: blank tenant id")
		}
		if _, dup := out[tenant]; dup {
			return nil, fmt.Errorf("workqueue: invalid LLM_SERVER_WORK_QUEUE_TENANT_OVERRIDES: tenant %s appears twice", tenant)
		}
		out[tenant] = o
		if o.InvestigationDeadlineMinutes != nil && (*o.InvestigationDeadlineMinutes < 1 || *o.InvestigationDeadlineMinutes > 1440) {
			return nil, fmt.Errorf("workqueue: invalid LLM_SERVER_WORK_QUEUE_TENANT_OVERRIDES: tenant %s: investigation_deadline_minutes must be between 1 and 1440", tenant)
		}
		if o.BackgroundMaxRunning != nil && *o.BackgroundMaxRunning < 1 {
			return nil, fmt.Errorf("workqueue: invalid LLM_SERVER_WORK_QUEUE_TENANT_OVERRIDES: tenant %s: background_max_running must be at least 1", tenant)
		}
	}
	return out, nil
}

// settings is the queue's configuration, read once at Start.
type settings struct {
	enabled      map[string]bool
	overrides    map[string]TenantOverride
	reserve      int
	poll         time.Duration
	laneSlots    map[string]int
	investWindow time.Duration
}

var (
	current   settings
	currentMu sync.RWMutex
)

func loadSettings() (settings, error) {
	overrides, err := ParseTenantOverrides(config.Config.WorkQueueTenantOverrides)
	if err != nil {
		return settings{}, err
	}
	enabled := map[string]bool{}
	for _, name := range strings.Split(config.Config.WorkQueueSources, ",") {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		if _, ok := sourceType(name); !ok {
			return settings{}, fmt.Errorf("workqueue: unknown source type %q in llm_server_work_queue_sources", name)
		}
		enabled[name] = true
	}
	poll := time.Duration(config.Config.WorkQueuePollSeconds) * time.Second
	if poll <= 0 {
		poll = 5 * time.Second
	}
	window := time.Duration(config.Config.WorkQueueInvestigationDeadlineMinutes) * time.Minute
	if window <= 0 {
		window = 30 * time.Minute
	}
	return settings{
		enabled:      enabled,
		overrides:    overrides,
		reserve:      max(config.Config.WorkQueueBackgroundReserveSlots, 0),
		poll:         poll,
		laneSlots:    map[string]int{LaneBackground: max(config.Config.EventMqConcurrency, 1)},
		investWindow: window,
	}, nil
}

func getSettings() settings {
	currentMu.RLock()
	defer currentMu.RUnlock()
	return current
}

// Enabled reports whether new work of a source type goes through the queue. It is
// false until Start has run and when the settings were invalid.
func Enabled(source string) bool {
	return getSettings().enabled[source]
}

// InvestigationDeadline is the investigation live window for a tenant.
func InvestigationDeadline(tenantID string) time.Duration {
	s := getSettings()
	if o, ok := s.overrides[tenantID]; ok && o.InvestigationDeadlineMinutes != nil {
		return time.Duration(*o.InvestigationDeadlineMinutes) * time.Minute
	}
	if s.investWindow <= 0 {
		return 30 * time.Minute
	}
	return s.investWindow
}

// maxRunningOverrides maps tenant id to its own running limit in a lane.
func maxRunningOverrides(lane string) map[string]int {
	out := map[string]int{}
	if lane != LaneBackground {
		return out
	}
	for tenant, o := range getSettings().overrides {
		if o.BackgroundMaxRunning != nil {
			out[tenant] = *o.BackgroundMaxRunning
		}
	}
	return out
}

// NewItem is what a caller provides to Enqueue.
type NewItem struct {
	Source    string
	TenantID  string
	AccountID string
	UserID    string
	RefType   string
	RefID     string
	Request   []byte
	DedupKey  string
}

// ErrAlreadyQueued is returned by Enqueue when a row with the same dedup key is
// already waiting or running, so nothing new was added.
var ErrAlreadyQueued = errors.New("workqueue: already queued")

// Enqueue adds one row for an enabled source type and wakes this pod's slots.
func Enqueue(ctx context.Context, n NewItem) error {
	s, ok := sourceType(n.Source)
	if !ok {
		return fmt.Errorf("workqueue: unknown source type %q", n.Source)
	}
	if n.TenantID == "" || n.AccountID == "" || n.RefID == "" {
		return errors.New("workqueue: tenant, account and ref are required")
	}
	st, err := getStore()
	if err != nil {
		return err
	}
	var deadline time.Duration
	if s.Deadline != nil {
		deadline = s.Deadline(n.TenantID)
	}
	if err := st.insert(ctx, s, n, deadline); err != nil {
		return err
	}
	wake(s.Lane)
	return nil
}

var (
	startOnce sync.Once
	startErr  error
)

// claimsHere reports whether this process runs lanes and maintenance: in-cluster
// pods do, a developer's laptop does not unless forced, the same rule as the
// scheduler's leader election. A var so tests can force it.
var claimsHere = config.IsSchedulerLeaderEligible

// recheckEvery is how often a pod that started no lane looks for rows left in the
// table, e.g. by a pod still on the old setting during a rolling change.
const recheckEvery = 5 * time.Minute

// Start reads the settings and starts this pod's lane runners and its maintenance
// job. A lane with no enabled source type still starts, with one slow
// slot, while the table has rows for it, so work acked before a type was turned
// off (or before the settings became invalid) is finished rather than stranded.
func Start() error {
	startOnce.Do(func() {
		s, err := loadSettings()
		if err != nil {
			startErr = err
			slog.Error("workqueue: settings are invalid, the queue stays off for new work and every source keeps its old path", "error", err)
			// Rows already in the table are still finished, with default limits.
			s = settings{
				enabled:      map[string]bool{},
				poll:         drainPoll,
				laneSlots:    map[string]int{LaneBackground: max(config.Config.EventMqConcurrency, 1)},
				investWindow: 30 * time.Minute,
			}
		}
		if !claimsHere() {
			// A laptop pointed at a shared database must not take its rows: its
			// claim transaction crosses a slow link while holding the lane's lock,
			// and it would run that environment's work on the laptop. It doesn't
			// enqueue either, so nothing waits on a worker that never claims: every
			// source takes its old inline path, as with the queue off. Set before
			// the settings are published, so no reader sees a source on here.
			slog.Info("workqueue: off on an out-of-cluster worker; to use it here, set llm_server_scheduler_leader_eligible=true and a private LLM_SERVER_SERVICE_NAME",
				"configured", config.Config.WorkQueueSources)
			s.enabled = map[string]bool{}
			currentMu.Lock()
			current = s
			currentMu.Unlock()
			return
		}
		currentMu.Lock()
		current = s
		currentMu.Unlock()
		st, err := getStore()
		if err != nil {
			startErr = err
			slog.Error("workqueue: no database, the queue stays off", "error", err)
			currentMu.Lock()
			current.enabled = map[string]bool{}
			currentMu.Unlock()
			return
		}
		if !startLanes(st, s) {
			if err := common.NewLocalIntervalJob("work_queue_recheck", func() error {
				startLanes(st, s)
				return nil
			}, recheckEvery); err != nil {
				slog.Warn("workqueue: unable to schedule the leftover-row check", "error", err)
			}
		}
	})
	return startErr
}

var (
	lanesMu      sync.Mutex
	lanesStarted = map[string]bool{}
)

// startLanes starts every lane that is enabled or has rows, once, and reports
// whether any lane runs on this pod.
func startLanes(st *store, s settings) bool {
	lanesMu.Lock()
	defer lanesMu.Unlock()
	var started []string
	for _, lane := range lanes() {
		if lanesStarted[lane] {
			continue
		}
		// A lane with no enabled source type only starts to finish rows left in the
		// table; an install that never used it starts nothing, and only checks for
		// leftover rows (one SELECT EXISTS) every recheckEvery.
		if !laneEnabled(s, lane) && !st.hasRows(context.Background(), lane) {
			continue
		}
		startLane(st, lane, s)
		lanesStarted[lane] = true
		started = append(started, lane)
	}
	if len(started) > 0 {
		// Slots are reported while draining too, so fairness holds for the last rows.
		startSlotReports(st, s.laneSlots)
		startMaintenance(st)
		slog.Info("workqueue: started", "enabled", config.Config.WorkQueueSources, "lanes", started)
	}
	return len(lanesStarted) > 0
}
