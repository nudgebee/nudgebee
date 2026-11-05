// Package diagnostics builds the support bundle an install admin downloads
// from Settings > Diagnostics, and lists agents against a minimum version.
//
// Everything is read by this server from stores it already has: the
// Kubernetes API for its own namespace (pods, events, logs), the broker's
// management API, the agent and migration tables, and each connected agent
// through the install's relay. The browser packages and encrypts the returned
// sections; nothing leaves the install.
package diagnostics

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"nudgebee/services/audit"
	"nudgebee/services/common"
	"nudgebee/services/config"
	"nudgebee/services/internal/database"
	"nudgebee/services/relay"
	"nudgebee/services/security"

	"github.com/jmoiron/sqlx"
	corev1 "k8s.io/api/core/v1"
)

const (
	SectionPods     = "pods"
	SectionLogs     = "logs"
	SectionBroker   = "broker"
	SectionAgents   = "agents"
	SectionDatabase = "database"
	// SectionAgentLogs is each Kubernetes agent's own pods and problem log lines.
	SectionAgentLogs = "agent_logs"
)

// AllSections in bundle order.
var AllSections = []string{SectionPods, SectionLogs, SectionBroker, SectionAgents, SectionAgentLogs, SectionDatabase}

// Limits keep generation well inside the gateway's request lifetime and the
// response small enough to package in a browser.
const (
	sectionTimeout   = 60 * time.Second
	logWindow        = 6 * time.Hour
	logMaxBytes      = 2 << 20
	logTailLines     = 50
	logMaxProblems   = 200
	logParallel      = 6
	maxEvents        = 300
	maxQueues        = 200
	bundleLockKey    = "diagnostics_bundle"
	bundleFormatName = "nudgebee-diagnostics/v1"
)

type GenerateRequest struct {
	Sections []string `json:"sections"`
	// CaseID is an optional support ticket reference stored in the manifest.
	CaseID string `json:"case_id"`
}

type SectionResult struct {
	Status     string `json:"status"` // ok | error
	Error      string `json:"error,omitempty"`
	DurationMs int64  `json:"duration_ms"`
	Data       any    `json:"data,omitempty"`
}

type Manifest struct {
	Format      string    `json:"format"`
	GeneratedAt time.Time `json:"generated_at"`
	GeneratedBy string    `json:"generated_by"`
	CaseID      string    `json:"case_id,omitempty"`
	Sections    []string  `json:"sections"`
	LogWindow   string    `json:"log_window"`
	Note        string    `json:"note"`
}

type Bundle struct {
	Manifest Manifest                 `json:"manifest"`
	Sections map[string]SectionResult `json:"sections"`
	// SupportPublicKey is the age recipient the browser encrypts to.
	SupportPublicKey string `json:"support_public_key"`
}

type AgentsResponse struct {
	MinimumVersions map[string]string `json:"minimum_versions"`
	Agents          []AgentInfo       `json:"agents"`
}

var errDisabled = common.ErrorNotFound("diagnostics is not enabled on this install")

var errBusy = common.ErrorConflict("a diagnostics bundle is already being generated on this install; try again when it finishes")

func metastore() (*sqlx.DB, error) {
	dbm, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return nil, err
	}
	return dbm.Db, nil
}

// authorize: super admin, or a tenant admin on a single-tenant install. On a
// multi-tenant install the server's logs carry every tenant's data, so only a
// super admin may export them.
func authorize(ctx *security.RequestContext, db *sqlx.DB) error {
	if !config.Config.DiagnosticsEnabled {
		return errDisabled
	}
	sc := ctx.GetSecurityContext()
	if sc == nil {
		return common.ErrorUnauthorized("diagnostics: not authenticated")
	}
	if sc.IsSuperAdmin() {
		return nil
	}
	if !sc.IsTenantAdmin() {
		return common.ErrorUnauthorized("diagnostics: requires a tenant admin")
	}
	n, err := countTenants(ctx.GetContext(), db)
	if err != nil {
		return err
	}
	if n != 1 {
		return common.ErrorUnauthorized("diagnostics: this install has more than one tenant; a super admin must generate the bundle")
	}
	return nil
}

func normalizeSections(requested []string) ([]string, error) {
	if len(requested) == 0 {
		return slices.Clone(AllSections), nil
	}
	var out []string
	for _, s := range AllSections {
		if slices.Contains(requested, s) {
			out = append(out, s)
		}
	}
	for _, s := range requested {
		if !slices.Contains(AllSections, s) {
			return nil, common.ErrorBadRequest("diagnostics: unknown section " + s)
		}
	}
	return out, nil
}

// withBundleLock runs fn while holding an install-wide advisory lock, so two
// clicks on different replicas don't both scrape every pod's logs.
func withBundleLock(ctx context.Context, db *sqlx.DB, fn func() error) error {
	conn, err := db.Connx(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	var locked bool
	if err := conn.GetContext(ctx, &locked, `SELECT pg_try_advisory_lock(hashtextextended($1, 0))`, bundleLockKey); err != nil {
		return fmt.Errorf("diagnostics lock: %w", err)
	}
	if !locked {
		return errBusy
	}
	defer func() {
		// Unlock on a fresh context: the request context may already be done.
		_, _ = conn.ExecContext(context.Background(), `SELECT pg_advisory_unlock(hashtextextended($1, 0))`, bundleLockKey)
	}()
	return fn()
}

func runSection(parent context.Context, fn func(ctx context.Context) (any, error)) SectionResult {
	return runSectionTimeout(parent, sectionTimeout, fn)
}

func runSectionTimeout(parent context.Context, timeout time.Duration, fn func(ctx context.Context) (any, error)) SectionResult {
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	start := time.Now()
	data, err := fn(ctx)
	res := SectionResult{Status: "ok", Data: data, DurationMs: time.Since(start).Milliseconds()}
	if err != nil {
		res.Status, res.Error, res.Data = "error", Redact(err.Error()), nil
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			res.Error = "timed out after " + timeout.String() + ": " + res.Error
		}
	}
	return res
}

// GenerateBundle collects the requested sections. A failed section carries
// its error; it never fails the bundle.
func GenerateBundle(ctx *security.RequestContext, req GenerateRequest) (*Bundle, error) {
	db, err := metastore()
	if err != nil {
		return nil, err
	}
	if err := authorize(ctx, db); err != nil {
		return nil, err
	}
	sections, err := normalizeSections(req.Sections)
	if err != nil {
		return nil, err
	}

	bundle := &Bundle{
		Manifest: Manifest{
			Format: bundleFormatName, GeneratedAt: time.Now().UTC(), GeneratedBy: ctx.GetSecurityContext().GetUserId(),
			CaseID: req.CaseID, Sections: sections, LogWindow: logWindow.String(),
			Note: "Logs hold only error/warning lines and a short tail, with secrets masked. Masking cannot recognise every kind of customer data; review before sharing.",
		},
		Sections:         map[string]SectionResult{},
		SupportPublicKey: config.Config.DiagnosticsSupportPublicKey,
	}

	err = withBundleLock(ctx.GetContext(), db, func() error {
		collectSections(ctx.GetContext(), db, sections, bundle.Sections)
		return nil
	})
	status := audit.EventStatusSuccess
	if err != nil {
		status = audit.EventStatusFailure
	}
	recordAudit(ctx, sections, req.CaseID, status)
	if err != nil {
		return nil, err
	}
	ctx.GetLogger().Info("diagnostics: bundle generated", "sections", sections, "user_id", bundle.Manifest.GeneratedBy)
	return bundle, nil
}

func collectSections(ctx context.Context, db *sqlx.DB, sections []string, out map[string]SectionResult) {
	var mu sync.Mutex
	set := func(name string, r SectionResult) {
		mu.Lock()
		out[name] = r
		mu.Unlock()
	}
	var wg sync.WaitGroup
	run := func(name string, fn func(ctx context.Context) (any, error)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			set(name, runSection(ctx, fn))
		}()
	}

	wantPods, wantLogs := slices.Contains(sections, SectionPods), slices.Contains(sections, SectionLogs)
	if wantPods || wantLogs {
		// Logs need the pod list, so both share one Kubernetes pass.
		wg.Add(1)
		go func() {
			defer wg.Done()
			collectKube(ctx, wantPods, wantLogs, set)
		}()
	}
	if slices.Contains(sections, SectionBroker) {
		run(SectionBroker, func(ctx context.Context) (any, error) {
			c := config.Config
			return collectBroker(ctx, newBrokerClient(c.RabbitMqHost, c.RabbitMqManagementPort, c.RabbitMqUsername, c.RabbitMqPassword), maxQueues)
		})
	}
	if slices.Contains(sections, SectionAgents) {
		run(SectionAgents, func(ctx context.Context) (any, error) {
			return listAgentsResponse(ctx, db)
		})
	}
	if slices.Contains(sections, SectionAgentLogs) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			set(SectionAgentLogs, runSectionTimeout(ctx, agentSectionTimeout, func(ctx context.Context) (any, error) {
				return collectAgentLogs(ctx, db, relayAgentCall, relay.AgentConnected)
			}))
		}()
	}
	if slices.Contains(sections, SectionDatabase) {
		run(SectionDatabase, func(ctx context.Context) (any, error) {
			return collectDatabase(ctx, db)
		})
	}
	wg.Wait()
}

func collectKube(ctx context.Context, wantPods, wantLogs bool, set func(string, SectionResult)) {
	fail := func(err error) {
		r := SectionResult{Status: "error", Error: Redact(err.Error())}
		if wantPods {
			set(SectionPods, r)
		}
		if wantLogs {
			set(SectionLogs, r)
		}
	}
	kc, err := kubeClient()
	if err != nil {
		fail(err)
		return
	}
	ns, err := installNamespace(config.Config.DiagnosticsNamespace)
	if err != nil {
		fail(err)
		return
	}
	var pods []corev1.Pod
	podsResult := runSection(ctx, func(ctx context.Context) (any, error) {
		s, items, err := collectPods(ctx, kc, ns, maxEvents)
		pods = items
		return s, err
	})
	if wantPods {
		set(SectionPods, podsResult)
	}
	if !wantLogs {
		return
	}
	if podsResult.Status != "ok" {
		set(SectionLogs, SectionResult{Status: "error", Error: "pod list unavailable: " + podsResult.Error})
		return
	}
	set(SectionLogs, runSection(ctx, func(ctx context.Context) (any, error) {
		return collectLogs(ctx, kc, ns, pods, logLimits{
			Window: logWindow, MaxBytes: logMaxBytes, TailLines: logTailLines,
			MaxProblems: logMaxProblems, Parallel: logParallel,
		}), nil
	}))
}

func listAgentsResponse(ctx context.Context, db *sqlx.DB) (*AgentsResponse, error) {
	mins := ParseMinimumVersions(config.Config.DiagnosticsMinAgentVersions)
	agents, err := listAgents(ctx, db, mins)
	if err != nil {
		return nil, err
	}
	return &AgentsResponse{MinimumVersions: mins, Agents: agents}, nil
}

// ListAgents backs the version list on the Diagnostics page.
func ListAgents(ctx *security.RequestContext) (*AgentsResponse, error) {
	db, err := metastore()
	if err != nil {
		return nil, err
	}
	if err := authorize(ctx, db); err != nil {
		return nil, err
	}
	return listAgentsResponse(ctx.GetContext(), db)
}

// recordAudit writes who exported a bundle, super admins included: on a
// multi-tenant install they are the only ones who can export every tenant's logs.
func recordAudit(ctx *security.RequestContext, sections []string, caseID string, status audit.EventStatus) {
	sc := ctx.GetSecurityContext()
	req := &audit.AuditRequest{Audits: []audit.Audit{{
		UserId:        sc.GetUserId(),
		TenantId:      sc.GetTenantId(),
		EventTime:     time.Now(),
		EventCategory: audit.EventCategoryDiagnostics,
		EventType:     audit.EventTypeDiagnosticsBundleGenerate,
		EventState:    map[string]any{"sections": sections, "case_id": caseID},
		EventActor:    audit.EventActorApiService,
		EventTarget:   "diagnostics_bundle",
		EventAction:   audit.EventActionRead,
		EventStatus:   status,
	}}}
	if err := audit.CreateAuditIncludingSuperAdmin(ctx, req); err != nil {
		ctx.GetLogger().Error("diagnostics: audit write failed", "error", err)
	}
}
