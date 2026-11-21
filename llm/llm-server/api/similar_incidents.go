package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"

	"nudgebee/llm/budget"
	"nudgebee/llm/common"
	"nudgebee/llm/events"
	llmruntime "nudgebee/llm/llms/runtime"
	"nudgebee/llm/prompts"
	"nudgebee/llm/security"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"
	"github.com/tmc/langchaingo/llms"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
)

// Similar past incidents (#42424): below a completed root-cause report, the reader asks for past incidents in the
// same account that had the same cause. Computed on demand and cached per event in event_similar_incidents; the
// analysis pipeline and everything that reads its output are untouched. Design: #42424.
//
// generate claims the event under a short advisory-lock transaction and answers at once; the search runs detached
// and ends with a write guarded by the claim's started_at, so a run superseded by a takeover cannot overwrite it.
// get reads the row; the app polls it.

const (
	featureSimilarIncidents = "EVENT_SIMILAR_INCIDENTS"

	similarStatusRunning = "running"
	similarStatusDone    = "done"
	similarStatusFailed  = "failed"

	// Why get calls a row stale. A running row is stale only once abandoned.
	similarStaleAbandoned            = "abandoned"
	similarStaleFailed               = "failed"
	similarStaleInvestigationChanged = "investigation_changed"
	similarStaleExpired              = "expired"

	// A deploy kills the detached run; a claim older than this is taken over.
	similarAbandonAfter = 5 * time.Minute
	similarFreshFor     = 7 * 24 * time.Hour

	similarRunTimeout = 4 * time.Minute
	// Candidate gathering (A, and the Confluence pages of B in PR 2) shares this budget.
	similarGatherTimeout        = 30 * time.Second
	similarJudgeAttemptTimeout  = 90 * time.Second
	similarJudgeRetryMinBudget  = 100 * time.Second
	similarResultWriteTimeout   = 10 * time.Second
	similarLookback             = 90 * 24 * time.Hour
	similarGap                  = 2 * time.Hour
	similarCandidateLimit       = 200
	similarMaxClusters          = 30
	similarCauseChars           = 500
	similarCurrentCauseChars    = 4000
	similarMaxMatches           = 3
	similarMinScore             = 0.5
	similarFixCommandChars      = 300
	similarJudgeAgent           = "similar_incidents_judge"
	similarCausalityChainHeader = "Causality Chain (Root Cause)"
	similarFixNotRecorded       = "not recorded"
	similarSourceOK             = "ok"
	similarSourceNotConfigured  = "not_configured"
	similarSourceFailed         = "failed"
	similarVerdictMatched       = "matched"
	similarVerdictNone          = "none"
)

var errSimilarJudgeOutput = errors.New("similar incidents judge: unparseable reply")

// SimilarIncidentsRequest backs events_get_similar_incidents and events_generate_similar_incidents.
type SimilarIncidentsRequest struct {
	AccountId string `json:"account_id" mapstructure:"account_id"`
	EventId   string `json:"event_id" mapstructure:"event_id"`
}

// SimilarIncidentsRow is the stored search for one event.
type SimilarIncidentsRow struct {
	EventId      string          `db:"event_id" json:"event_id"`
	AnalysisId   string          `db:"analysis_id" json:"analysis_id"`
	Status       string          `db:"status" json:"status"`
	StatusReason string          `db:"status_reason" json:"-"` // raw error text: for operators, never sent to the client
	StartedAt    time.Time       `db:"started_at" json:"started_at"`
	ComputedAt   *time.Time      `db:"computed_at" json:"computed_at,omitempty"`
	Result       json.RawMessage `db:"-" json:"result,omitempty"`
	RawResult    []byte          `db:"result" json:"-"`
	// Computed with the database's clock when the row is read.
	Abandoned bool `db:"abandoned" json:"-"`
	Expired   bool `db:"expired" json:"-"`
}

// SimilarIncidentsResponse is what both actions return while the flag is on. stale_reason says why stale is set,
// so the block can label a result judged against an earlier root cause.
type SimilarIncidentsResponse struct {
	Enabled     bool                 `json:"enabled"`
	Row         *SimilarIncidentsRow `json:"row"`
	Stale       bool                 `json:"stale"`
	StaleReason string               `json:"stale_reason,omitempty"`
}

// similarDisabled is the whole answer while the flag is off.
var similarDisabled = map[string]bool{"enabled": false}

type similarResult struct {
	Verdict string         `json:"verdict"`
	Sources similarSources `json:"sources"`
	Matches []similarMatch `json:"matches"`
}

type similarSources struct {
	Events   string `json:"events"`
	RCAPages string `json:"rca_pages"`
}

type similarMatch struct {
	Kind  string `json:"kind"`
	Date  string `json:"date"`
	Title string `json:"title"`
	Cause string `json:"cause"`
	Fix   string `json:"fix"`
	URL   string `json:"url"`
	// Set on page rows only (PR 2): "document", or "chunk" when rag-server could not rebuild the page.
	PageScope string `json:"page_scope,omitempty"`
}

// similarEvent is the current event as the candidate rules need it.
type similarEvent struct {
	Fingerprint    string    `db:"fingerprint"`
	AggregationKey string    `db:"aggregation_key"`
	Title          string    `db:"title"`
	SubjectName    string    `db:"subject_name"`
	SubjectOwner   string    `db:"subject_owner"`
	Namespace      string    `db:"namespace"`
	StartsAt       time.Time `db:"starts_at"`
}

// similarCandidate is a past event with a completed investigation; Report is that investigation's text.
type similarCandidate struct {
	ID       string    `db:"id"`
	Title    string    `db:"title"`
	StartsAt time.Time `db:"starts_at"`
	Report   string    `db:"report"`
	Cause    string    `db:"-"`
	Fix      string    `db:"-"`
}

// similarJudgeItem is one candidate as the judge sees it: an "event", with the cause its investigation wrote, or an
// RCA "page" after the events, with the page's own text to quote from.
type similarJudgeItem struct {
	I     int    `json:"i"`
	Kind  string `json:"kind"`
	Date  string `json:"date,omitempty"`
	Title string `json:"title"`
	Cause string `json:"cause,omitempty"`
	Text  string `json:"text,omitempty"`
}

type similarJudgeInput struct {
	Current struct {
		Title string `json:"title"`
		Cause string `json:"cause"`
	} `json:"current"`
	Candidates []similarJudgeItem `json:"candidates"`
}

// similarJudgeMatch is one entry of the judge's reply. Date, Cause and Fix are quoted from a page (PR 2); they are
// ignored for event candidates, whose fields come from stored rows.
type similarJudgeMatch struct {
	I     int     `json:"i"`
	S     float64 `json:"s"`
	Date  string  `json:"date"`
	Cause string  `json:"cause"`
	Fix   string  `json:"fix"`
}

type similarJudgeOutput struct {
	Matches []similarJudgeMatch `json:"matches"`
}

// --- handlers ---------------------------------------------------------------------------------------------------

// HandleGetSimilarIncidentsApi returns the stored search for the event and whether it is stale. It never computes.
func HandleGetSimilarIncidentsApi(ctx *security.RequestContext, req SimilarIncidentsRequest) (any, int, error) {
	sec, status, err := similarIncidentsPreamble(ctx, req)
	if err != nil {
		return nil, status, err
	}
	on, err := common.IsFeatureEnabledForAccount(featureSimilarIncidents, sec.GetTenantId(), req.AccountId)
	if err != nil {
		return nil, http.StatusInternalServerError, fmt.Errorf("similar incidents: read feature flag: %w", err)
	}
	if !on {
		return similarDisabled, http.StatusOK, nil
	}
	dbms, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		return nil, http.StatusInternalServerError, fmt.Errorf("similar incidents: database: %w", err)
	}
	ev, err := loadSimilarEvent(ctx.GetContext(), dbms.Db, sec.GetTenantId(), req.AccountId, req.EventId)
	if err != nil {
		return nil, similarNotFoundStatus(err), err
	}
	row, err := getSimilarIncidentsRow(ctx.GetContext(), dbms.Db, req.AccountId, req.EventId)
	if err != nil {
		return nil, http.StatusInternalServerError, err
	}
	resp := SimilarIncidentsResponse{Enabled: true, Row: row}
	if row != nil {
		inv, err := events.NewEventAnalysisRepository(dbms).GetEventAnalysis(ctx, req.EventId, ev.Fingerprint,
			ev.AggregationKey, req.AccountId, events.AnalysisTypeInvestigation)
		if err != nil {
			return nil, http.StatusInternalServerError, fmt.Errorf("similar incidents: resolve investigation: %w", err)
		}
		current := ""
		if inv != nil {
			current = inv.ID
		}
		resp.StaleReason = similarStaleReason(row, current)
		resp.Stale = resp.StaleReason != ""
	}
	return resp, http.StatusOK, nil
}

// HandleGenerateSimilarIncidentsApi claims the event and starts the search in the background, answering at once
// with the row as claimed (or as found, when a fresh result or a live run already exists).
func HandleGenerateSimilarIncidentsApi(ctx *security.RequestContext, req SimilarIncidentsRequest) (any, int, error) {
	sec, status, err := similarIncidentsPreamble(ctx, req)
	if err != nil {
		return nil, status, err
	}
	judgeUser, err := similarIncidentsJudgeUser(sec)
	if err != nil {
		return nil, http.StatusForbidden, err
	}
	on, err := common.IsFeatureEnabledForAccount(featureSimilarIncidents, sec.GetTenantId(), req.AccountId)
	if err != nil {
		return nil, http.StatusInternalServerError, fmt.Errorf("similar incidents: read feature flag: %w", err)
	}
	if !on {
		return similarDisabled, http.StatusOK, nil
	}
	dbms, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		return nil, http.StatusInternalServerError, fmt.Errorf("similar incidents: database: %w", err)
	}
	ev, err := loadSimilarEvent(ctx.GetContext(), dbms.Db, sec.GetTenantId(), req.AccountId, req.EventId)
	if err != nil {
		return nil, similarNotFoundStatus(err), err
	}
	// Resolved exactly as the report resolves it: the mapping alone misses reused firings and pre-V850 events.
	inv, err := events.NewEventAnalysisRepository(dbms).GetEventAnalysis(ctx, req.EventId, ev.Fingerprint,
		ev.AggregationKey, req.AccountId, events.AnalysisTypeInvestigation)
	if err != nil {
		return nil, http.StatusInternalServerError, fmt.Errorf("similar incidents: resolve investigation: %w", err)
	}
	if inv == nil || inv.Status != string(events.AnalysisStatusCompleted) {
		return nil, http.StatusConflict, errors.New("similar incidents: the investigation of this event has not completed")
	}

	row, claimed, err := claimSimilarIncidents(ctx.GetContext(), dbms.Db, req.AccountId, req.EventId, inv.ID)
	if err != nil {
		return nil, http.StatusInternalServerError, err
	}
	if claimed {
		// Detached from the request: the nginx sidecar cuts the call at 120 s, and the caller polls get instead.
		detached, cancel := context.WithTimeout(context.WithoutCancel(ctx.GetContext()), similarRunTimeout)
		runCtx := security.NewRequestContext(detached, sec, ctx.GetLogger(), ctx.GetTracer(), ctx.GetMeter())
		go func() {
			defer cancel()
			// A panic in a detached goroutine would take the process down.
			defer func() {
				if r := recover(); r != nil {
					runCtx.GetLogger().Error("similar incidents: run panicked", "panic", r,
						"account_id", req.AccountId, "event_id", req.EventId)
				}
			}()
			runSimilarIncidents(runCtx, dbms.Db, similarRun{
				TenantID: sec.GetTenantId(), AccountID: req.AccountId, EventID: req.EventId, Event: ev,
				Investigation: inv.Summary, StartedAt: row.StartedAt, JudgeUser: judgeUser,
			})
		}()
	}
	return SimilarIncidentsResponse{Enabled: true, Row: row}, http.StatusOK, nil
}

// serveSimilarIncidents decodes the action envelope, runs handle and writes its answer.
func serveSimilarIncidents(c *gin.Context, tracer trace.Tracer, meter metric.Meter,
	handle func(*security.RequestContext, SimilarIncidentsRequest) (any, int, error)) {
	var req SimilarIncidentsRequest
	reqCtx, ok := bindDigestRequest(c, tracer, meter, &req)
	if !ok {
		return
	}
	data, status, err := handle(reqCtx, req)
	if err != nil {
		c.JSON(status, BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
		return
	}
	c.JSON(status, BuildApiResponse(data, nil))
}

// similarIncidentsPreamble validates the input and checks access: the same check as /v1/analyze/event, so a
// custom-role user who can read the report also sees the block.
func similarIncidentsPreamble(ctx *security.RequestContext, req SimilarIncidentsRequest) (*security.SecurityContext, int, error) {
	sec := ctx.GetSecurityContext()
	if sec == nil {
		return nil, http.StatusUnauthorized, errors.New("similar incidents: missing security context")
	}
	if _, err := uuid.Parse(req.AccountId); err != nil {
		return nil, http.StatusBadRequest, errors.New("similar incidents: account_id must be a uuid")
	}
	if _, err := uuid.Parse(req.EventId); err != nil {
		return nil, http.StatusBadRequest, errors.New("similar incidents: event_id must be a uuid")
	}
	if !sec.HasAccountAccess(req.AccountId, security.SecurityAccessTypeRead) &&
		!granted(sec, req.AccountId, moduleAiRca, "Read", "Write") {
		return nil, http.StatusForbidden, errors.New(errorUserAccessMessage)
	}
	return sec, http.StatusOK, nil
}

// similarIncidentsJudgeUser refuses a request with no real user (the judge call is billable and must be
// attributed to someone) and returns the user the call is recorded against: a super admin visiting a tenant they
// hold no role in is recorded as the system user, as everywhere in the /v1/analyze group.
func similarIncidentsJudgeUser(sec *security.SecurityContext) (string, error) {
	if sec.EffectiveUserIdForRPC() == "" {
		return "", errors.New("similar incidents: generating requires a requesting user")
	}
	return attributionUserId(sec, sec.GetUserId()), nil
}

func similarNotFoundStatus(err error) int {
	if errors.Is(err, sql.ErrNoRows) {
		return http.StatusNotFound
	}
	return http.StatusInternalServerError
}

// similarStaleReason applies the spec's stale rule; "" means the row is current. currentAnalysisID is the
// investigation the report shows now.
func similarStaleReason(row *SimilarIncidentsRow, currentAnalysisID string) string {
	switch {
	case row.Status == similarStatusRunning && row.Abandoned:
		return similarStaleAbandoned
	case row.Status == similarStatusRunning:
		// Still being computed; the block polls until it ends.
		return ""
	case row.Status == similarStatusFailed:
		return similarStaleFailed
	case row.AnalysisId != currentAnalysisID:
		return similarStaleInvestigationChanged
	case row.Expired:
		return similarStaleExpired
	}
	return ""
}

// --- storage ----------------------------------------------------------------------------------------------------

// similarRowColumns reads a row with abandoned/expired computed on the database's clock.
const similarRowColumns = `event_id::text AS event_id, analysis_id::text AS analysis_id, status,
	COALESCE(status_reason, '') AS status_reason, started_at, computed_at, result,
	(status = 'running' AND started_at < now() - make_interval(secs => $3)) AS abandoned,
	(computed_at IS NULL OR computed_at < now() - make_interval(secs => $4)) AS expired`

func getSimilarIncidentsRow(ctx context.Context, db sqlx.QueryerContext, accountID, eventID string) (*SimilarIncidentsRow, error) {
	var row SimilarIncidentsRow
	err := sqlx.GetContext(ctx, db, &row, `SELECT `+similarRowColumns+`
		FROM event_similar_incidents WHERE event_id = $1 AND cloud_account_id = $2`,
		eventID, accountID, similarAbandonAfter.Seconds(), similarFreshFor.Seconds())
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("similar incidents: read row: %w", err)
	}
	row.Result = json.RawMessage(row.RawResult)
	return &row, nil
}

// claimSimilarIncidents decides, under a per-event advisory lock, whether this request starts a run. The row is
// read after the lock is taken. A fresh done row for the same investigation, or a live run, is returned as is;
// otherwise the row is set to running with a new started_at, keeping any earlier result so a refresh does not
// hide it. The lock key has its own prefix, apart from lockRCAEvent's.
func claimSimilarIncidents(ctx context.Context, db *sqlx.DB, accountID, eventID, analysisID string) (*SimilarIncidentsRow, bool, error) {
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		return nil, false, fmt.Errorf("similar incidents: claim: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err = tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`,
		"similar:"+accountID+":"+eventID); err != nil {
		return nil, false, fmt.Errorf("similar incidents: claim: lock: %w", err)
	}
	row, err := getSimilarIncidentsRow(ctx, tx, accountID, eventID)
	if err != nil {
		return nil, false, err
	}
	if row != nil {
		fresh := row.Status == similarStatusDone && row.AnalysisId == analysisID && !row.Expired
		live := row.Status == similarStatusRunning && !row.Abandoned
		if fresh || live {
			return row, false, nil
		}
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO event_similar_incidents (event_id, cloud_account_id, analysis_id, status, started_at)
		VALUES ($1, $2, $3, 'running', now())
		ON CONFLICT (event_id) DO UPDATE SET cloud_account_id = EXCLUDED.cloud_account_id, analysis_id = EXCLUDED.analysis_id,
			status = 'running', status_reason = NULL, started_at = EXCLUDED.started_at`,
		eventID, accountID, analysisID); err != nil {
		return nil, false, fmt.Errorf("similar incidents: claim: upsert: %w", err)
	}
	row, err = getSimilarIncidentsRow(ctx, tx, accountID, eventID)
	if err != nil {
		return nil, false, err
	}
	if err = tx.Commit(); err != nil {
		return nil, false, fmt.Errorf("similar incidents: claim: commit: %w", err)
	}
	return row, true, nil
}

// finishSimilarIncidents writes a run's outcome only if the row is still this run's claim. A failure keeps the
// previous result and computed_at. Returns false when a takeover superseded the run, which writes nothing.
func finishSimilarIncidents(ctx context.Context, db sqlx.ExecerContext, eventID string, startedAt time.Time, result *similarResult, failure string) (bool, error) {
	var res sql.Result
	var err error
	if result != nil {
		b, merr := json.Marshal(result)
		if merr != nil {
			return false, fmt.Errorf("similar incidents: encode result: %w", merr)
		}
		res, err = db.ExecContext(ctx, `UPDATE event_similar_incidents
			SET status = 'done', result = $3, computed_at = now(), status_reason = NULL
			WHERE event_id = $1 AND status = 'running' AND started_at = $2`, eventID, startedAt, string(b))
	} else {
		res, err = db.ExecContext(ctx, `UPDATE event_similar_incidents
			SET status = 'failed', status_reason = $3
			WHERE event_id = $1 AND status = 'running' AND started_at = $2`, eventID, startedAt, failure)
	}
	if err != nil {
		return false, fmt.Errorf("similar incidents: write outcome: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("similar incidents: write outcome: %w", err)
	}
	return n > 0, nil
}

// loadSimilarEvent reads the event, which must belong to the account and tenant. sql.ErrNoRows when it does not.
func loadSimilarEvent(ctx context.Context, db sqlx.QueryerContext, tenantID, accountID, eventID string) (similarEvent, error) {
	var ev similarEvent
	err := sqlx.GetContext(ctx, db, &ev, `SELECT COALESCE(fingerprint, '') AS fingerprint,
		COALESCE(aggregation_key, '') AS aggregation_key, COALESCE(title, '') AS title,
		COALESCE(subject_name, '') AS subject_name, COALESCE(subject_owner, '') AS subject_owner,
		COALESCE(subject_namespace, '') AS namespace, COALESCE(starts_at, created_at) AS starts_at
		FROM events WHERE id = $1 AND cloud_account_id = $2 AND tenant = $3`, eventID, accountID, tenantID)
	if errors.Is(err, sql.ErrNoRows) {
		return ev, fmt.Errorf("similar incidents: event not found in this account: %w", err)
	}
	if err != nil {
		return ev, fmt.Errorf("similar incidents: read event: %w", err)
	}
	return ev, nil
}

// --- A. past-event candidates ----------------------------------------------------------------------------------

// similarCandidatesSQL lists past events of the same account and workload that have a completed investigation,
// newest first, with that investigation's text. Workload: the same subject_name or subject_owner (each also required
// to be non-empty, so the partial indexes stay usable under a generic plan) and the same namespace, an empty one
// matching only an empty one. Not the current incident: another fingerprint, outside its duplicate chain, and started
// at least two hours before the chain began. The fingerprint and investigation filters sit before the LIMIT, so a
// flapping workload cannot fill it with firings nobody investigated; report text is read only for the rows it keeps.
//
// The workload's ids come through the two indexes in a materialized CTE and are sorted afterwards. With the filters
// and ORDER BY starts_at DESC LIMIT in one query, a generic plan walked the account's whole window backwards on
// events_tenant_account_starts_idx (91k buffers on the largest dev account, against 32k this way).
const similarCandidatesSQL = `
WITH workload AS MATERIALIZED (
	SELECT e.id FROM events e
	 WHERE e.subject_name <> '' AND e.subject_name = $3 AND e.tenant = $1 AND e.cloud_account_id = $2
	   AND e.starts_at >= $6 AND e.starts_at <= $7
	UNION
	SELECT e.id FROM events e
	 WHERE e.subject_owner <> '' AND e.subject_owner = $4 AND e.tenant = $1 AND e.cloud_account_id = $2
	   AND e.starts_at >= $6 AND e.starts_at <= $7
),
cand AS (
	SELECT e.id, COALESCE(e.title, '') AS title, e.starts_at
	  FROM workload w
	  JOIN events e ON e.id = w.id
	 WHERE COALESCE(e.subject_namespace, '') = $5
	   AND COALESCE(e.fingerprint, '') <> $8
	   AND NOT EXISTS (SELECT 1 FROM event_duplicates d
	                    WHERE d.event_id = e.id AND d.cloud_account_id = $2
	                      AND d.first_event_id = (SELECT c.first_event_id FROM event_duplicates c
	                                               WHERE c.event_id = $9 AND c.cloud_account_id = $2))
	   AND EXISTS (SELECT 1 FROM event_analysis_mapping m
	                 JOIN event_log_analysis a ON a.id = m.analysis_id
	                WHERE m.event_id = e.id AND m.analysis_type = 'investigation'
	                  AND a.cloud_account_id = $2 AND a.status = 'COMPLETED')
	 ORDER BY e.starts_at DESC
	 LIMIT $10
)
SELECT c.id::text AS id, c.title, c.starts_at, COALESCE(a.summary, '') AS report
  FROM cand c
  JOIN event_analysis_mapping m ON m.event_id = c.id AND m.analysis_type = 'investigation'
  JOIN event_log_analysis a ON a.id = m.analysis_id AND a.cloud_account_id = $2
 ORDER BY c.starts_at DESC`

// listSimilarCandidates runs similarCandidatesSQL, keeping at most limit events. chainStart is when the current
// incident's duplicate chain began.
func listSimilarCandidates(ctx context.Context, db sqlx.QueryerContext, tenantID, accountID, eventID string, ev similarEvent, chainStart time.Time, limit int) ([]similarCandidate, error) {
	if ev.SubjectName == "" && ev.SubjectOwner == "" {
		return nil, nil
	}
	var out []similarCandidate
	err := sqlx.SelectContext(ctx, db, &out, similarCandidatesSQL,
		tenantID, accountID, ev.SubjectName, ev.SubjectOwner, ev.Namespace,
		chainStart.Add(-similarLookback).UTC(), chainStart.Add(-similarGap).UTC(), ev.Fingerprint, eventID, limit)
	if err != nil {
		return nil, fmt.Errorf("similar incidents: candidates: %w", err)
	}
	return out, nil
}

// similarChainStart is when the current incident began: the earliest firing of its duplicate chain near it.
func similarChainStart(ctx *security.RequestContext, dbms *common.DatabaseManager, accountID, eventID string, startsAt time.Time) time.Time {
	first, _, err := events.NewEventAnalysisRepository(dbms).GetDuplicateChainSpan(ctx, accountID, eventID, startsAt)
	if err != nil {
		ctx.GetLogger().Warn("similar incidents: duplicate chain lookup failed", "error", err)
	}
	if first != nil && first.Before(startsAt) {
		return *first
	}
	return startsAt
}

// similarCitationRun matches a run of step citations, "[Shell Execute - E3](#task-…), [… - E6](#task-…)", with the
// space before it. They point at another event's steps, so they are dead links here and only use up the cut.
var similarCitationRun = regexp.MustCompile(`\s*\[[^\[\]]*\]\(#task-[A-Za-z0-9_-]+\)(?:\s*,\s*\[[^\[\]]*\]\(#task-[A-Za-z0-9_-]+\))*`)

// causeOf is a report's Causality Chain section without step citations; "" when it has none.
func causeOf(report string) string {
	return strings.TrimSpace(similarCitationRun.ReplaceAllString(extractMarkdownSection(report, similarCausalityChainHeader), ""))
}

// withCauses keeps the candidates whose report has a Causality Chain section, with that section cut to
// similarCauseChars.
func withCauses(cands []similarCandidate) []similarCandidate {
	out := cands[:0]
	for _, c := range cands {
		cause := causeOf(c.Report)
		if cause == "" {
			continue
		}
		c.Cause = truncate(cause, similarCauseChars)
		c.Report = ""
		out = append(out, c)
	}
	return out
}

// clusterCandidates groups candidates whose starts_at lie within similarGap of the next one into one past incident,
// newest incident first, keeping at most similarMaxClusters. Input must be newest first.
func clusterCandidates(cands []similarCandidate) [][]similarCandidate {
	var clusters [][]similarCandidate
	for _, c := range cands {
		n := len(clusters)
		if n > 0 {
			last := clusters[n-1][len(clusters[n-1])-1]
			if last.StartsAt.Sub(c.StartsAt) <= similarGap {
				clusters[n-1] = append(clusters[n-1], c)
				continue
			}
		}
		if n == similarMaxClusters {
			break
		}
		clusters = append(clusters, []similarCandidate{c})
	}
	return clusters
}

// representative picks the member a past incident is shown by: one with a recorded fix, otherwise the newest.
// fixes maps a member's id to its fix; a fix found on any member counts for the whole incident.
func representative(cluster []similarCandidate, fixes map[string]string) similarCandidate {
	for _, c := range cluster {
		if f := fixes[c.ID]; f != "" {
			c.Fix = f
			return c
		}
	}
	c := cluster[0]
	c.Fix = similarFixNotRecorded
	return c
}

// similarFixRow is the newest recorded fix of one member, on the member or any firing of its duplicate chain.
type similarFixRow struct {
	MemberID   string         `db:"member_id"`
	Kind       sql.NullString `db:"kind"`
	Command    sql.NullString `db:"command"`
	PRURL      sql.NullString `db:"pr_url"`
	Workflow   sql.NullString `db:"workflow"`
	Card       sql.NullString `db:"card"`
	ResolvedBy sql.NullString `db:"resolved_by"`
}

// Tickets are not fixes, so only the four kinds that change something count. Members often share a chain, so each
// event in scope is read once (fix, resolved) and mapped back to its members.
const similarFixesSQL = `
WITH member AS (SELECT unnest($2::uuid[]) AS id),
scope AS (
	SELECT member.id AS member_id, member.id AS event_id FROM member
	UNION
	SELECT member.id, d2.event_id
	  FROM member
	  JOIN event_duplicates d1 ON d1.event_id = member.id AND d1.cloud_account_id = $1
	  JOIN event_duplicates d2 ON d2.first_event_id = d1.first_event_id AND d2.cloud_account_id = $1
),
fix AS MATERIALIZED (
	SELECT r.event_id, r.type, r.data, r.type_reference_id, r.created_at
	  FROM event_resolution r
	 WHERE r.event_id IN (SELECT event_id FROM scope)
	   AND r.status = 'Success' AND r.type IN ('CommandExecution', 'PullRequest', 'WorkflowExecution', 'DeploymentChange')
),
resolved AS MATERIALIZED (
	SELECT e.id AS event_id, e.labels->>'nb_resolved_by' AS resolved_by, e.starts_at
	  FROM events e
	 WHERE e.id IN (SELECT event_id FROM scope) AND e.cloud_account_id = $1
	   AND jsonb_typeof(e.labels) = 'object' AND e.labels ? 'nb_resolved_by'
)
SELECT member.id::text AS member_id, er.type AS kind, er.data->>'command' AS command,
       er.data->>'pr_url' AS pr_url, w.name AS workflow, er.data->'data'->>'card_id' AS card,
       rb.resolved_by
  FROM member
  LEFT JOIN LATERAL (
	SELECT f.type, f.data, f.type_reference_id
	  FROM fix f JOIN scope s ON s.event_id = f.event_id AND s.member_id = member.id
	 ORDER BY f.created_at DESC LIMIT 1
  ) er ON true
  LEFT JOIN workflows w ON er.type = 'WorkflowExecution' AND w.id::text = split_part(er.type_reference_id, ':', 1) AND w.tenant_id = $3
  LEFT JOIN LATERAL (
	SELECT r.resolved_by
	  FROM resolved r JOIN scope s ON s.event_id = r.event_id AND s.member_id = member.id
	 ORDER BY r.starts_at DESC LIMIT 1
  ) rb ON true`

// loadSimilarFixes returns each member's recorded fix as display text; members without one are absent.
func loadSimilarFixes(ctx context.Context, db sqlx.QueryerContext, tenantID, accountID string, memberIDs []string) (map[string]string, error) {
	if len(memberIDs) == 0 {
		return map[string]string{}, nil
	}
	var rows []similarFixRow
	if err := sqlx.SelectContext(ctx, db, &rows, similarFixesSQL, accountID, pq.Array(memberIDs), tenantID); err != nil {
		return nil, fmt.Errorf("similar incidents: fixes: %w", err)
	}
	out := make(map[string]string, len(rows))
	for _, r := range rows {
		if f := similarFixText(r); f != "" {
			out[r.MemberID] = f
		}
	}
	return out, nil
}

// similarFixText states a recorded fix in a line; "" when none was recorded.
func similarFixText(r similarFixRow) string {
	switch r.Kind.String {
	case "CommandExecution":
		if cmd := strings.TrimSpace(r.Command.String); cmd != "" {
			return "Ran " + truncate(cmd, similarFixCommandChars)
		}
		return "Ran a command"
	case "PullRequest":
		if u := strings.TrimSpace(r.PRURL.String); u != "" {
			return "Pull request " + u
		}
		return "Raised a pull request"
	case "WorkflowExecution":
		if n := strings.TrimSpace(r.Workflow.String); n != "" {
			return fmt.Sprintf("Ran the automation %q", n)
		}
		return "Ran an automation"
	case "DeploymentChange":
		if c := strings.TrimSpace(r.Card.String); c != "" {
			return "Applied a resource change from the " + c + " card"
		}
		return "Applied a resource change"
	}
	return resolvedByLine(r.ResolvedBy)
}

// --- the run ----------------------------------------------------------------------------------------------------

// similarRun is what a claimed run needs, captured before the request returns.
type similarRun struct {
	TenantID, AccountID, EventID string
	Event                        similarEvent
	Investigation                string
	StartedAt                    time.Time
	JudgeUser                    string
}

// runSimilarIncidents gathers candidates, asks the judge, and writes the outcome through the guarded write. It
// holds no transaction; the claim's started_at is its only tie to the row.
func runSimilarIncidents(ctx *security.RequestContext, db *sqlx.DB, run similarRun) {
	logger := ctx.GetLogger().With("account_id", run.AccountID, "event_id", run.EventID)
	result, err := computeSimilarIncidents(ctx, db, run)
	failure := ""
	if err != nil {
		failure = err.Error()
		logger.Warn("similar incidents: run failed", "error", err)
	}
	// A fresh context: the run's own may be the reason it failed.
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx.GetContext()), similarResultWriteTimeout)
	defer cancel()
	wrote, werr := finishSimilarIncidents(writeCtx, db, run.EventID, run.StartedAt, result, failure)
	switch {
	case werr != nil:
		logger.Error("similar incidents: could not store the outcome", "error", werr)
	case !wrote:
		logger.Info("similar incidents: run was superseded by a newer claim; outcome dropped")
	}
}

// computeSimilarIncidents returns the result, or an error that is stored as the failure reason.
func computeSimilarIncidents(ctx *security.RequestContext, db *sqlx.DB, run similarRun) (*similarResult, error) {
	gatherCtx, cancel := context.WithTimeout(ctx.GetContext(), similarGatherTimeout)
	defer cancel()
	dbms := &common.DatabaseManager{Db: db}
	chainStart := similarChainStart(ctx, dbms, run.AccountID, run.EventID, run.Event.StartsAt)
	cands, err := listSimilarCandidates(gatherCtx, db, run.TenantID, run.AccountID, run.EventID, run.Event, chainStart, similarCandidateLimit)
	if err != nil {
		return nil, err
	}
	clusters := clusterCandidates(withCauses(cands))
	var members []string
	for _, cl := range clusters {
		for _, c := range cl {
			members = append(members, c.ID)
		}
	}
	fixes, err := loadSimilarFixes(gatherCtx, db, run.TenantID, run.AccountID, members)
	if err != nil {
		return nil, err
	}
	reps := make([]similarCandidate, 0, len(clusters))
	for _, cl := range clusters {
		reps = append(reps, representative(cl, fixes))
	}

	result := &similarResult{
		Verdict: similarVerdictNone,
		Sources: similarSources{Events: similarSourceOK, RCAPages: similarSourceNotConfigured},
		Matches: []similarMatch{},
	}
	// Confluence RCA pages (section B), searched only where an integration marks an RCA tree.
	var pages []similarPage
	configured, err := similarRCAConfigured(gatherCtx, db, run.TenantID, run.AccountID)
	if err != nil {
		ctx.GetLogger().Warn("similar incidents: RCA tree lookup failed", "account_id", run.AccountID, "error", err)
		result.Sources.RCAPages = similarSourceFailed
	} else if configured {
		cause := causeOf(run.Investigation)
		pages, result.Sources.RCAPages = loadSimilarPages(ctx, run, strings.TrimSpace(run.Event.Title+"\n"+firstNonEmpty(cause, run.Investigation)))
	}
	if len(reps) == 0 && len(pages) == 0 {
		return result, nil
	}

	input, err := buildSimilarJudgeInput(run.Event.Title, run.Investigation, reps, pages...)
	if err != nil {
		return nil, err
	}
	// The judge works on the event's investigation, so it spends the investigation budget.
	if exceeded, reason := budget.CheckBudgetLimitsForReply(run.TenantID, run.AccountID, budget.ModuleInvestigation, ctx.GetLogger()); exceeded {
		return nil, fmt.Errorf("similar incidents: %s", reason)
	}
	ctx = llmruntime.WithUsageLink(ctx, llmruntime.UsageLink{TenantID: run.TenantID,
		SessionID: events.SessionIdPrefixEvent + "similar-" + run.EventID})
	out, err := judgeSimilarIncidents(ctx, run.AccountID, run.JudgeUser, input)
	if err != nil {
		return nil, err
	}
	result.Matches = similarMatches(out, reps, pages, run.AccountID)
	if len(result.Matches) > 0 {
		result.Verdict = similarVerdictMatched
	}
	return result, nil
}

// similarMatches turns the judge's reply into rows: an event's fields come from its stored rows, a page's from the
// judge's quotes, kept only when they are in the page. Event candidates are numbered first, then pages.
func similarMatches(out similarJudgeOutput, reps []similarCandidate, pages []similarPage, accountID string) []similarMatch {
	matches := []similarMatch{}
	for _, m := range validateSimilarJudge(out, len(reps)+len(pages)) {
		if m.I >= len(reps) {
			matches = append(matches, pageMatch(pages[m.I-len(reps)], m))
			continue
		}
		c := reps[m.I]
		matches = append(matches, similarMatch{
			Kind: "event", Date: c.StartsAt.UTC().Format(time.RFC3339), Title: c.Title, Cause: c.Cause, Fix: c.Fix,
			URL: incidentPageUrl(c.ID, accountID),
		})
	}
	return matches
}

// --- C. judge ---------------------------------------------------------------------------------------------------

// buildSimilarJudgeInput is the judge's user message: the current incident's title and cause, and each candidate
// numbered from 0. Without a Causality Chain section the report's opening stands in for the cause.
func buildSimilarJudgeInput(title, investigation string, reps []similarCandidate, pages ...similarPage) (string, error) {
	var in similarJudgeInput
	in.Current.Title = title
	cause := causeOf(investigation)
	if cause == "" {
		cause = strings.TrimSpace(investigation)
	}
	in.Current.Cause = truncate(cause, similarCurrentCauseChars)
	in.Candidates = make([]similarJudgeItem, 0, len(reps))
	for i, c := range reps {
		in.Candidates = append(in.Candidates, similarJudgeItem{
			I: i, Kind: "event", Date: c.StartsAt.UTC().Format(time.DateOnly), Title: c.Title, Cause: c.Cause,
		})
	}
	for i, p := range pages {
		in.Candidates = append(in.Candidates, similarJudgeItem{I: len(reps) + i, Kind: "page", Title: p.Title, Text: p.Text})
	}
	b, err := json.Marshal(in)
	if err != nil {
		return "", fmt.Errorf("similar incidents: encode judge input: %w", err)
	}
	return string(b), nil
}

// judgeSimilarIncidents asks the judge, each attempt under its own deadline, and once more when the first attempt
// fails and enough of the run's budget remains for a full second one.
func judgeSimilarIncidents(ctx *security.RequestContext, accountID, userID, input string) (similarJudgeOutput, error) {
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		if attempt > 0 {
			if dl, ok := ctx.GetContext().Deadline(); ok && time.Until(dl) < similarJudgeRetryMinBudget {
				break
			}
		}
		attemptCtx, cancel := context.WithTimeout(ctx.GetContext(), similarJudgeAttemptTimeout)
		reply, err := callSimilarJudge(security.NewRequestContext(attemptCtx, ctx.GetSecurityContext(), ctx.GetLogger(),
			ctx.GetTracer(), ctx.GetMeter()), accountID, userID, input)
		cancel()
		if err == nil {
			out, perr := parseSimilarJudgeOutput(reply)
			if perr == nil {
				return out, nil
			}
			err = perr
		}
		lastErr = err
	}
	return similarJudgeOutput{}, lastErr
}

// callSimilarJudge makes one reasoning-tier call and returns the reply text. A var so tests can stub it.
var callSimilarJudge = func(ctx *security.RequestContext, accountID, userID, input string) (string, error) {
	system, err := prompts.GetPromptStrict(ctx.GetContext(), prompts.PromptSimilarIncidentsJudge, accountID)
	if err != nil {
		return "", fmt.Errorf("similar incidents judge prompt: %w", err)
	}
	callCtx := security.NewRequestContext(
		context.WithValue(context.WithValue(ctx.GetContext(), llmruntime.ContextKeyModelTier, llmruntime.ModelTierReasoning),
			llmruntime.ContextKeyCacheScope, llmruntime.CacheScopeGlobal),
		ctx.GetSecurityContext(), ctx.GetLogger(), ctx.GetTracer(), ctx.GetMeter())
	messages := []llms.MessageContent{
		{Role: llms.ChatMessageTypeSystem, Parts: []llms.ContentPart{llms.TextContent{Text: system}}},
		{Role: llms.ChatMessageTypeHuman, Parts: []llms.ContentPart{llms.TextContent{Text: input}}},
	}
	result, err := llmruntime.GenerateAndTrackLLMContent(callCtx, userID, accountID, "", "", similarJudgeAgent, false,
		messages, true, llms.WithTemperature(0.0))
	if err != nil {
		return "", fmt.Errorf("similar incidents judge: %w", err)
	}
	if result == nil || len(result.Choices) == 0 {
		return "", fmt.Errorf("%w: empty reply", errSimilarJudgeOutput)
	}
	return result.Choices[0].Content, nil
}

// parseSimilarJudgeOutput reads the judge's reply from its first '{' to its last '}', which tolerates a code fence
// or prose around the JSON.
func parseSimilarJudgeOutput(text string) (similarJudgeOutput, error) {
	i, j := strings.Index(text, "{"), strings.LastIndex(text, "}")
	if i < 0 || j < i {
		return similarJudgeOutput{}, fmt.Errorf("%w: no JSON object", errSimilarJudgeOutput)
	}
	var out similarJudgeOutput
	if err := json.Unmarshal([]byte(text[i:j+1]), &out); err != nil {
		return similarJudgeOutput{}, fmt.Errorf("%w: %v", errSimilarJudgeOutput, err)
	}
	return out, nil
}

// validateSimilarJudge drops out-of-range and repeated indices and scores under similarMinScore, and keeps the
// similarMaxMatches best, highest score first.
func validateSimilarJudge(out similarJudgeOutput, n int) []similarJudgeMatch {
	seen := make(map[int]bool, len(out.Matches))
	kept := make([]similarJudgeMatch, 0, len(out.Matches))
	for _, m := range out.Matches {
		if m.I < 0 || m.I >= n || seen[m.I] || m.S < similarMinScore {
			continue
		}
		seen[m.I] = true
		kept = append(kept, m)
	}
	sort.SliceStable(kept, func(a, b int) bool { return kept[a].S > kept[b].S })
	if len(kept) > similarMaxMatches {
		kept = kept[:similarMaxMatches]
	}
	return kept
}
