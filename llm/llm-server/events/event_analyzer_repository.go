package events

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"nudgebee/llm/common"
	"nudgebee/llm/config"
	"nudgebee/llm/security"

	"github.com/jmoiron/sqlx"
)

// findCurrentAnalysisID resolves, and locks, the event_log_analysis row a write
// should land on, returning "" when there is none yet.
//
// An event owns a specific analysis run via event_analysis_mapping, so that is
// the authoritative lookup. Without an eventId there is nothing to look up and
// we fall back to the newest row for the fingerprint identity.
//
// Both lookups take FOR UPDATE: the row is about to be written, and the lock is
// what serialises concurrent writers for the same event.
//
// The fallback orders on COALESCE(updated_at, recorded_at). updated_at is
// nullable with no default (V443) and NULLs sort first on a plain DESC, so
// ordering on the bare column ranks legacy rows as the newest. Every caller
// needs that ordering, which is exactly why it lives here and not at each site.
func findCurrentAnalysisID(tx *sqlx.Tx, eventId, fingerprint, accountId, aggKey string, analysisType EventAnalysisType) (string, error) {
	var (
		analysisID string
		err        error
	)
	if eventId != "" {
		err = tx.QueryRowx(
			`SELECT analysis_id FROM event_analysis_mapping WHERE event_id=$1 AND analysis_type=$2 FOR UPDATE`,
			eventId, analysisType,
		).Scan(&analysisID)
	} else {
		err = tx.QueryRowx(
			`SELECT id FROM event_log_analysis WHERE event_fingerprint = $1 AND cloud_account_id = $2 AND event_aggregation_key = $3 AND analysis_type = $4 ORDER BY COALESCE(updated_at, recorded_at) DESC LIMIT 1 FOR UPDATE`,
			fingerprint, accountId, aggKey, analysisType,
		).Scan(&analysisID)
	}
	if err != nil {
		// No row yet is the ordinary first-write case, not a failure. Return the
		// empty id explicitly rather than falling through on the assumption that
		// Scan left the target untouched.
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		return "", err
	}
	return analysisID, nil
}

// upsertAnalysisMapping points (eventId, analysisType) at analysisID and reports
// how many rows that affected.
//
// repoint decides how a pre-existing mapping row is treated, and the two modes
// are not interchangeable:
//
//   - repoint == true: the caller already holds this event's mapping row and is
//     moving it to a newer analysis run (a forced regenerate). DO NOTHING here
//     would affect zero rows and, for callers that gate on the count, silently
//     abandon the write.
//   - repoint == false: a fresh claim, where the mapping primary key is the
//     concurrency gate. A conflict means a racing dispatcher registered the
//     event first, so zero rows affected is the signal to back out.
func upsertAnalysisMapping(tx *sqlx.Tx, eventId, analysisID string, analysisType EventAnalysisType, repoint bool) (int64, error) {
	query := `INSERT INTO event_analysis_mapping (event_id, analysis_id, analysis_type) VALUES ($1, $2, $3) ON CONFLICT (event_id, analysis_type) DO NOTHING`
	if repoint {
		query = `INSERT INTO event_analysis_mapping (event_id, analysis_id, analysis_type) VALUES ($1, $2, $3) ON CONFLICT (event_id, analysis_type) DO UPDATE SET analysis_id = EXCLUDED.analysis_id`
	}
	res, err := tx.Exec(query, eventId, analysisID, analysisType)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// EventAnalysisRepository handles database operations for event analysis.
type EventAnalysisRepository struct {
	dbManager *common.DatabaseManager
	// analysisFreshness bounds how long a COMPLETED analysis may be reused for a
	// different event sharing its fingerprint. Zero disables the bound, which is
	// the previous behaviour. See config.EventAnalysisFreshnessHours.
	analysisFreshness time.Duration
	// settings are the account's event analysis settings; zero value when the
	// repository was built without an account. See NewEventAnalysisRepositoryForAccount.
	settings EventAnalysisSettings
}

// NewEventAnalysisRepository creates a new repository for event analysis.
func NewEventAnalysisRepository(dbManager *common.DatabaseManager) *EventAnalysisRepository {
	return &EventAnalysisRepository{
		dbManager:         dbManager,
		analysisFreshness: time.Duration(config.Config.EventAnalysisFreshnessHours) * time.Hour,
	}
}

// SetAnalysisFreshness overrides the freshness duration (for tests).
func (r *EventAnalysisRepository) SetAnalysisFreshness(d time.Duration) {
	r.analysisFreshness = d
}

// EventAnalysisType defines the type of analysis being performed.
type EventAnalysisType string

const (
	AnalysisTypeSummary          EventAnalysisType = "summary"
	AnalysisTypeInvestigation    EventAnalysisType = "investigation"
	AnalysisTypeLog              EventAnalysisType = "log_analysis"
	AnalysisTypeRCA              EventAnalysisType = "rca_analysis"
	AnalysisTypeDetailedResponse EventAnalysisType = "detailed_response"
	AnalysisTypeRemediation      EventAnalysisType = "remediation"
)

const (
	SessionIdPrefixEvent    = "event-"
	SessionIdPrefixIncident = "incident-"
	SessionIdPrefixEventRCA = "event-rca-"
	// Alert triage and the alert subject lookup run in the event pipeline before any investigation. Their event-
	// prefix charges their cost to the investigation budget; they are not investigations, so they are left out of
	// its conversation count (budget.CostOnlySession).
	SessionIdPrefixEventTriage  = "event-triage-"
	SessionIdPrefixEventSubject = "event-subject-"
	// An alert's conversation past its size is renamed event-archived-<fingerprint>-<unix ms> and the next run
	// starts a fresh event-<fingerprint> (#44529). The event- prefix keeps its cost under the investigation budget;
	// it is no longer the alert's conversation (AlertFingerprintOfSession).
	SessionIdPrefixEventArchived = "event-archived-"
)

// AnalysisStatus defines the status of an analysis.
type AnalysisStatus string

const (
	AnalysisStatusInProgress AnalysisStatus = "IN_PROGRESS"
	AnalysisStatusCompleted  AnalysisStatus = "COMPLETED"
	AnalysisStatusFailed     AnalysisStatus = "FAILED"
	AnalysisStatusCreated    AnalysisStatus = "CREATED"
)

// EventInfo holds basic information about an event fetched from the database.
type EventInfo struct {
	ID             string
	Fingerprint    string
	AggregationKey string
	// Freshness anchor for IsAnalysisStaleForEvent. Zero if the row had none.
	CreatedAt time.Time
}

// EventAnalysis represents an event analysis record from the database.
type EventAnalysis struct {
	ID             string
	Analysis       string
	Status         string
	Summary        string
	RelatedEventId string
	// StatusReason carries the failure detail emitted by the agent / pipeline
	// when ``Status == FAILED``. Populated by ``UpdateEventAnalysisStatus`` and
	// surfaced to the UI so users see *why* a run failed instead of an opaque
	// "Failed" badge.
	StatusReason string
	// UpdatedAt is the row's last-touch timestamp. Used to detect a stale RCA
	// report: the RCA is derived from the summary/investigation/log rows, so an
	// input row newer than the RCA row means the report no longer reflects the
	// latest findings.
	UpdatedAt time.Time
}

type EventAnalysisEventVersion struct {
	EventID          string    `db:"event_id"`
	RelatedEventID   string    `db:"related_event_id"`
	VersionRank      int       `db:"version_rank"`
	GeneratedAt      time.Time `db:"generated_at"`
	Summary          string    `db:"summary"`
	Investigation    string    `db:"investigation"`
	Analysis         string    `db:"analysis"`
	DetailedResponse string    `db:"detailed_response"`
	// Trigger and TriggeredBy are how the version's run started and who started
	// it (see SetAnalysisTrigger); empty when not recorded.
	Trigger     string `db:"trigger"`
	TriggeredBy string `db:"triggered_by"`
	// TriggeredByName is that user's display name; empty when unknown.
	TriggeredByName string `db:"triggered_by_name"`
}

// AnalysisTrigger records how an event analysis run started.
type AnalysisTrigger string

const (
	// AnalysisTriggerAutomatic: the alert arrived and was queued for analysis.
	AnalysisTriggerAutomatic AnalysisTrigger = "automatic"
	// AnalysisTriggerRunbook: a workflow's "Investigate event" step queued it.
	AnalysisTriggerRunbook AnalysisTrigger = "runbook"
	// AnalysisTriggerOnView: someone viewed the alert and the app asked for an analysis that did not exist yet.
	AnalysisTriggerOnView AnalysisTrigger = "on_view"
	// AnalysisTriggerRerun: someone asked for a fresh analysis (refresh / regenerate).
	AnalysisTriggerRerun AnalysisTrigger = "rerun"
	// AnalysisTriggerNotification: the "Ask Nubi to Analyse" button in a Slack / Teams notification.
	AnalysisTriggerNotification AnalysisTrigger = "notification"
)

// SetAnalysisTrigger records how a run started on the log-analysis row the run
// has just claimed for eventId. Every run claims that row (a re-run claims a new
// one), so it identifies the run; other stage rows are not stamped. Call it only
// when this caller starts a run: a run redone on the same row (a retry, or an RCA
// refreshing a stale analysis) then shows who started it this time, and recovery,
// which never calls it, keeps the label. A row shared from another event is never
// stamped. An empty triggeredBy is stored as NULL.
func (r *EventAnalysisRepository) SetAnalysisTrigger(ctx *security.RequestContext, eventId string, trigger AnalysisTrigger, triggeredBy string) error {
	if eventId == "" || trigger == "" {
		return nil
	}
	var by any
	if triggeredBy != "" {
		by = triggeredBy
	}
	_, err := r.dbManager.Db.Exec(
		`UPDATE event_log_analysis a SET trigger = $3, triggered_by = $4
		 FROM event_analysis_mapping m
		 WHERE m.event_id = $1 AND m.analysis_type = $2 AND a.id = m.analysis_id AND a.event_id = m.event_id`,
		eventId, AnalysisTypeLog, string(trigger), by)
	if err != nil {
		return fmt.Errorf("SetAnalysisTrigger: %w", err)
	}
	return nil
}

// GetAnalysisTrigger returns how the event's current run started and the display
// name of the person who started it, from the log-analysis row the event is mapped
// to. Both are empty when nothing is recorded or the row belongs to another event.
// The users join casts triggered_by to uuid only when it is one, so it uses the
// users primary key and a malformed value yields no name instead of an error.
func (r *EventAnalysisRepository) GetAnalysisTrigger(ctx *security.RequestContext, eventId string) (trigger, triggeredByName string, err error) {
	var row struct {
		Trigger string `db:"trigger"`
		Name    string `db:"triggered_by_name"`
	}
	err = r.dbManager.Db.Get(&row, `
		SELECT COALESCE(a.trigger, '') AS trigger, COALESCE(u.display_name, '') AS triggered_by_name
		FROM event_analysis_mapping m
		JOIN event_log_analysis a ON a.id = m.analysis_id AND a.event_id = m.event_id
		LEFT JOIN users u ON u.id = CASE WHEN a.triggered_by ~* '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$' THEN a.triggered_by::uuid END
		WHERE m.event_id = $1 AND m.analysis_type = $2`, eventId, AnalysisTypeLog)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil
	}
	if err != nil {
		return "", "", fmt.Errorf("GetAnalysisTrigger: %w", err)
	}
	return row.Trigger, row.Name, nil
}

const eventAnalysisHistoryLimit = 5

// ListCompletedEventAnalysisVersions assembles full historical versions from
// the rows already retained in event_log_analysis. Ranking within each
// (event, analysis type) aligns the four stages from the same generation while
// leaving event_analysis_mapping free to keep pointing at only the live rows.
// Rows of every status are ranked, and a version is listed only when all four of
// its stages are COMPLETED: a re-run has its own row for each stage (see
// StartFreshStages), so while it is unfinished, or after it fails, its
// rank holds no complete version and the previous run still lines up as one.
func (r *EventAnalysisRepository) ListCompletedEventAnalysisVersions(ctx *security.RequestContext, fingerprint, accountID, aggKey string) ([]EventAnalysisEventVersion, error) {
	var versions []EventAnalysisEventVersion
	err := r.dbManager.Db.Select(&versions, `
		WITH ranked AS (
			SELECT
				a.*,
				ROW_NUMBER() OVER (
					PARTITION BY a.event_id, a.analysis_type
					ORDER BY COALESCE(a.updated_at, a.recorded_at) DESC, a.id DESC
				) AS version_rank
			FROM event_log_analysis a
			WHERE a.event_fingerprint = $1
			  AND a.cloud_account_id = $2
			  AND a.event_aggregation_key = $3
			  AND a.analysis_type IN ($4, $5, $6, $7)
			  AND a.event_id IS NOT NULL
		)
		, versions AS (
		SELECT
			a.event_id,
			a.event_id::text AS related_event_id,
			a.version_rank,
			MAX(COALESCE(a.updated_at, a.recorded_at)) AS generated_at,
			COALESCE(MAX(a.summary) FILTER (WHERE a.analysis_type = $4), '') AS summary,
			COALESCE(MAX(a.summary) FILTER (WHERE a.analysis_type = $5), '') AS investigation,
			COALESCE(MAX(a.analysis) FILTER (WHERE a.analysis_type = $6), '') AS analysis,
			COALESCE(MAX(a.summary) FILTER (WHERE a.analysis_type = $7), '') AS detailed_response,
			COALESCE(MAX(a.trigger) FILTER (WHERE a.analysis_type = $6), '') AS trigger,
			COALESCE(MAX(a.triggered_by) FILTER (WHERE a.analysis_type = $6), '') AS triggered_by
		FROM ranked a
		GROUP BY a.event_id, a.version_rank
		HAVING COUNT(DISTINCT a.analysis_type) FILTER (WHERE a.status = $8) = 4
		)
		SELECT v.*, COALESCE(u.display_name, '') AS triggered_by_name
		FROM versions v
		LEFT JOIN users u ON u.id = CASE WHEN v.triggered_by ~* '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$' THEN v.triggered_by::uuid END
		ORDER BY v.generated_at DESC
		LIMIT $9`, fingerprint, accountID, aggKey,
		AnalysisTypeSummary, AnalysisTypeInvestigation, AnalysisTypeLog, AnalysisTypeDetailedResponse,
		AnalysisStatusCompleted, eventAnalysisHistoryLimit)
	if err != nil {
		ctx.GetLogger().Warn("analyzer: failed to list mapped analysis versions", "error", err, "event_fingerprint", fingerprint)
		return nil, fmt.Errorf("ListCompletedEventAnalysisVersions: %w", err)
	}
	return versions, nil
}

// ErrEventNotFound distinguishes a missing event from a retryable database error.
var ErrEventNotFound = errors.New("analyzer: event not found")

// GetEventInfo fetches basic event details (ID, fingerprint, aggregation key) from the database.
func (r *EventAnalysisRepository) GetEventInfo(ctx *security.RequestContext, eventId string, accountId string) (*EventInfo, error) {
	eventSqlQuery := `SELECT id, fingerprint, aggregation_key, created_at FROM events WHERE id = $1 and cloud_account_id = $2;`
	rows, err := r.dbManager.Db.Queryx(eventSqlQuery, eventId, accountId)
	if err != nil {
		ctx.GetLogger().Warn("analyzer: failed to get event from database", "error", err, "event_id", eventId)
		return nil, err
	}
	defer func() {
		if err := rows.Close(); err != nil {
			ctx.GetLogger().Error("analyzer: unable to close rows in getEventInfo", "error", err, "event_id", eventId)
		}
	}()

	var dbEventId, dbEventFingerprint, dbEventAggregationKey sql.NullString
	var dbEventCreatedAt sql.NullTime
	if rows.Next() {
		if err := rows.Scan(&dbEventId, &dbEventFingerprint, &dbEventAggregationKey, &dbEventCreatedAt); err != nil {
			ctx.GetLogger().Warn("analyzer: failed to scan event from database", "error", err, "event_id", eventId)
			return nil, err
		}
		if dbEventId.String == "" {
			return nil, fmt.Errorf("%w - %s", ErrEventNotFound, eventId)
		}
		return &EventInfo{
			ID:             dbEventId.String,
			Fingerprint:    dbEventFingerprint.String,
			AggregationKey: dbEventAggregationKey.String,
			CreatedAt:      dbEventCreatedAt.Time,
		}, nil
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return nil, fmt.Errorf("%w - %s", ErrEventNotFound, eventId)
}

// GetEventNamespace returns the event's subject namespace, or "" if it has none.
func (r *EventAnalysisRepository) GetEventNamespace(ctx *security.RequestContext, eventId, accountId string) (string, error) {
	var namespace sql.NullString
	err := r.dbManager.Db.QueryRowx(`SELECT subject_namespace FROM events WHERE id = $1 AND cloud_account_id = $2`, eventId, accountId).Scan(&namespace)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		ctx.GetLogger().Warn("analyzer: failed to get event namespace", "error", err, "event_id", eventId)
		return "", err
	}
	return namespace.String, nil
}

// HasAnalysisMapping reports whether the event is already bound to an analysis
// of any type, i.e. whether it has been analysed (or reused one) before.
func (r *EventAnalysisRepository) HasAnalysisMapping(ctx *security.RequestContext, eventId string) (bool, error) {
	var exists bool
	err := r.dbManager.Db.QueryRowx(`SELECT EXISTS (SELECT 1 FROM event_analysis_mapping WHERE event_id = $1)`, eventId).Scan(&exists)
	if err != nil {
		ctx.GetLogger().Warn("analyzer: failed to check event analysis mapping", "error", err, "event_id", eventId)
		return false, err
	}
	return exists, nil
}

// GetAnalysisIdFromMapping returns the analysis_id for a given (event_id, analysis_type) pair.
// Returns empty string and nil error if no mapping exists.
func (r *EventAnalysisRepository) GetAnalysisIdFromMapping(ctx *security.RequestContext, eventId string, analysisType EventAnalysisType) (string, error) {
	if eventId == "" {
		return "", nil
	}
	var analysisId string
	err := r.dbManager.Db.QueryRowx(
		`SELECT analysis_id FROM event_analysis_mapping WHERE event_id=$1 AND analysis_type=$2`,
		eventId, analysisType,
	).Scan(&analysisId)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		ctx.GetLogger().Warn("analyzer: error querying event_analysis_mapping", "error", err, "event_id", eventId, "analysis_type", analysisType)
		return "", err
	}
	return analysisId, nil
}

// IsAnalysisStale reports whether a COMPLETED analysis is too old to be reused
// for a newly arriving event. Zero freshness disables the bound, which is the
// previous behaviour; an unknown timestamp is never treated as stale.
//
// This is the reuse bound, and it has to be applied at EVERY gate that decides
// to reuse a stage instead of regenerating it -- the outer gates in
// getOrCreateEventAnalysisStatus and the per-step caches inside
// analyzeEventUsingAgentsAndUpdateDb alike. Applying it to only some of them is
// worse than not applying it at all: an outer gate that rejects a stale analysis
// dispatches the pipeline, and per-step caches that still consider that stage
// fresh reuse it, write nothing, and leave updated_at where it was -- so the next
// event for the fingerprint takes the same path, and every event after it, with
// no run ever advancing the timestamp that would stop the cycle.
//
// The bound deliberately does not live in ClaimEventAnalysis alone. That is a
// concurrency gate reached only when log_analysis is not already COMPLETED, so a
// bound placed there never sees the case it was written for: a new event whose
// fingerprint is fully analysed and days old.
func (r *EventAnalysisRepository) IsAnalysisStale(writtenAt time.Time) bool {
	return r.analysisFreshness > 0 && !writtenAt.IsZero() && time.Since(writtenAt) > r.analysisFreshness
}

// IsAnalysisStaleForEvent measures the analysis age against when the event
// fired rather than against now, so "already investigated" can't lapse on a
// wall-clock timer. Only executeEventInvestigation uses it; every other gate
// keeps the now-based IsAnalysisStale.
//
// This does not reopen the dispatch-but-skip loop the IsAnalysisStale comment
// warns about: a per-step cache skips only when the stage is inside the window
// relative to now, which (an event can't fire in the future) means it is also
// inside the window relative to eventCreatedAt -- so this gate would not have
// dispatched. Falls back to the now-based bound when eventCreatedAt is zero.
func (r *EventAnalysisRepository) IsAnalysisStaleForEvent(writtenAt, eventCreatedAt time.Time) bool {
	if r.analysisFreshness <= 0 || writtenAt.IsZero() {
		return false
	}
	if eventCreatedAt.IsZero() {
		return time.Since(writtenAt) > r.analysisFreshness
	}
	return eventCreatedAt.Sub(writtenAt) > r.analysisFreshness
}

// GetEventAnalysis fetches an existing analysis from the database.
// If eventId is provided, it first checks event_analysis_mapping for a direct match.
func (r *EventAnalysisRepository) GetEventAnalysis(ctx *security.RequestContext, eventId, fingerprint, aggKey, accountId string, analysisType EventAnalysisType) (*EventAnalysis, error) {
	if eventId != "" {
		analysisId, err := r.GetAnalysisIdFromMapping(ctx, eventId, analysisType)
		if err != nil {
			return nil, err
		}
		if analysisId != "" {
			// COALESCE, not bare updated_at: the column is nullable with no default
			// (V443), and callers use this timestamp to decide whether the analysis is
			// still fresh enough to reuse. A legacy NULL would scan as the zero time
			// and read as infinitely stale, forcing a regenerate on every event.
			sqlQuery := `SELECT id, analysis, status, event_id, summary, status_reason, COALESCE(updated_at, recorded_at) AS updated_at FROM event_log_analysis WHERE id = $1 AND cloud_account_id = $2;`
			var id, analysis, status, relatedEventId, summary, statusReason sql.NullString
			var updatedAt sql.NullTime
			err := r.dbManager.Db.QueryRowx(sqlQuery, analysisId, accountId).Scan(&id, &analysis, &status, &relatedEventId, &summary, &statusReason, &updatedAt)
			if err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return nil, nil
				}
				ctx.GetLogger().Warn("analyzer: failed to query mapped event_log_analysis by id", "error", err, "analysis_id", analysisId)
				return nil, err
			}
			return &EventAnalysis{
				ID:             id.String,
				Analysis:       analysis.String,
				Status:         status.String,
				Summary:        summary.String,
				RelatedEventId: relatedEventId.String,
				StatusReason:   statusReason.String,
				UpdatedAt:      updatedAt.Time,
			}, nil
		}
	}

	// COALESCE for the same reason as the mapped branch above; the ORDER BY
	// already uses it, so the selected value now matches the sort key.
	sqlQuery := `SELECT id, analysis, status, event_id, summary, status_reason, COALESCE(updated_at, recorded_at) AS updated_at FROM event_log_analysis WHERE event_fingerprint = $1 and cloud_account_id = $2 and event_aggregation_key = $3 and analysis_type = $4 ORDER BY COALESCE(updated_at, recorded_at) DESC LIMIT 1;`
	rows, err := r.dbManager.Db.Queryx(sqlQuery, fingerprint, accountId, aggKey, analysisType)
	if err != nil {
		ctx.GetLogger().Warn("analyzer: failed to get log_analysis from database", "error", err)
		return nil, err
	}
	defer func() {
		if err := rows.Close(); err != nil {
			ctx.GetLogger().Error("analyzer: unable to close rows in getAnalysis", "error", err, "event_fingerprint", fingerprint, "event_aggregation_key", aggKey)
		}
	}()

	var id, analysis, status, relatedEventId, summary, statusReason sql.NullString
	var updatedAt sql.NullTime
	if rows.Next() {
		if err := rows.Scan(&id, &analysis, &status, &relatedEventId, &summary, &statusReason, &updatedAt); err != nil {
			ctx.GetLogger().Warn("analyzer: failed to scan analysis from database", "error", err)
			return nil, err
		}
		return &EventAnalysis{
			ID:             id.String,
			Analysis:       analysis.String,
			Status:         status.String,
			Summary:        summary.String,
			RelatedEventId: relatedEventId.String,
			StatusReason:   statusReason.String,
			UpdatedAt:      updatedAt.Time,
		}, nil
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Return nil, nil if no analysis is found
	return nil, nil
}

// UpsertEventAnalysisInProgress inserts or updates an analysis entry to 'IN_PROGRESS'.
func (r *EventAnalysisRepository) UpsertEventAnalysisInProgress(ctx *security.RequestContext, eventId, fingerprint, accountId, aggKey string, analysisType EventAnalysisType) error {
	tx, err := r.dbManager.Db.Beginx()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	existingId, err := findCurrentAnalysisID(tx, eventId, fingerprint, accountId, aggKey, analysisType)
	if err != nil {
		return err
	}

	if existingId != "" {
		// Stamp event_id only when we got here through the mapping; the
		// fingerprint fallback has no event to attribute the row to.
		if eventId != "" {
			_, err = tx.Exec(
				`UPDATE event_log_analysis SET status=$2, status_reason=NULL, event_id=$3, updated_at=NOW() WHERE id=$1`,
				existingId, AnalysisStatusInProgress, eventId,
			)
		} else {
			_, err = tx.Exec(
				`UPDATE event_log_analysis SET status=$2, status_reason=NULL, updated_at=NOW() WHERE id=$1`,
				existingId, AnalysisStatusInProgress,
			)
		}
		if err != nil {
			ctx.GetLogger().Warn("analyzer: failed to update analysis in progress", "error", err, "analysis_id", existingId)
			return err
		}
		return tx.Commit()
	}

	var dbEventId any = eventId
	if eventId == "" {
		dbEventId = nil
	}

	insertQuery := `INSERT INTO event_log_analysis (event_id, event_fingerprint, analysis, summary, status, cloud_account_id, event_aggregation_key, analysis_type) VALUES ($1, $2, $3, $4, $5, $6, $7, $8) RETURNING id`
	var analysisId string
	err = tx.QueryRowx(insertQuery, dbEventId, fingerprint, "", "", AnalysisStatusInProgress, accountId, aggKey, analysisType).Scan(&analysisId)
	if err != nil {
		ctx.GetLogger().Warn("analyzer: failed to insert analysis in progress", "error", err, "event_id", eventId)
		return err
	}

	if eventId != "" {
		if _, err = upsertAnalysisMapping(tx, eventId, analysisId, analysisType, true); err != nil {
			return err
		}
	}

	return tx.Commit()
}

// StartFreshStages gives each listed stage of eventId a new IN_PROGRESS row when
// its mapped row is finished (COMPLETED or FAILED), and points the event's mapping
// at it, in one transaction. A re-run then writes its results to rows of its own,
// the way a new event with the same fingerprint does: the previous run's rows are
// kept as they were, every run has exactly one row per stage, and the history
// lines runs up correctly. A stage whose mapped row is IN_PROGRESS is a run still
// going and is left alone (replacing it would leave an orphan for recovery to
// re-dispatch), as is a stage with no mapping. Call it only for explicit re-runs.
func (r *EventAnalysisRepository) StartFreshStages(ctx *security.RequestContext, eventId, fingerprint, accountId, aggKey string, stages ...EventAnalysisType) error {
	if eventId == "" || len(stages) == 0 {
		return nil
	}
	tx, err := r.dbManager.Db.Beginx()
	if err != nil {
		return fmt.Errorf("StartFreshStages: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	for _, stage := range stages {
		var status string
		err := tx.Get(&status, `
			SELECT a.status FROM event_analysis_mapping m
			JOIN event_log_analysis a ON a.id = m.analysis_id
			WHERE m.event_id = $1 AND m.analysis_type = $2
			FOR UPDATE OF m`, eventId, stage)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return fmt.Errorf("StartFreshStages: read %s: %w", stage, err)
		}
		if status == string(AnalysisStatusInProgress) {
			continue
		}
		var id string
		if err := tx.QueryRowx(
			`INSERT INTO event_log_analysis (event_id, event_fingerprint, analysis, summary, status, cloud_account_id, event_aggregation_key, analysis_type) VALUES ($1, $2, '', '', $3, $4, $5, $6) RETURNING id`,
			eventId, fingerprint, AnalysisStatusInProgress, accountId, aggKey, stage,
		).Scan(&id); err != nil {
			return fmt.Errorf("StartFreshStages: insert %s: %w", stage, err)
		}
		if _, err := upsertAnalysisMapping(tx, eventId, id, stage, true); err != nil {
			return fmt.Errorf("StartFreshStages: map %s: %w", stage, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("StartFreshStages: %w", err)
	}
	return nil
}

// ClaimEventAnalysis atomically claims an analysis row for processing.
//
// CONCURRENCY & RECOVERY DESIGN:
// Multiple entry points (MQ consumers, HTTP endpoints, retry loops) fire
// concurrently for the same event fingerprint when an alert bursts.
//
//  1. Multi-replica leader serialization: When eventId is provided, claims are
//     serialized per (event_id, analysis_type) in event_analysis_mapping.
//  2. Atomic Winner Selection: Uses ON CONFLICT DO NOTHING with RowsAffected()
//     check so exactly one concurrent caller wins the claim.
//  3. Duplicate-dispatch prevention (#29472):
//     - IN_PROGRESS rows are never stolen by another worker.
//     - The force flag controls COMPLETED handling:
//     * force == false (auto dispatch): a COMPLETED fingerprint row returns
//     claimed = false and binds eventId to the existing analysis.
//     * force == true (regenerate): a COMPLETED row IS re-claimed so explicit
//     regeneration re-runs the pipeline.
func (r *EventAnalysisRepository) ClaimEventAnalysis(ctx *security.RequestContext, eventId, fingerprint, accountId, aggKey string, analysisType EventAnalysisType, force bool) (bool, error) {
	if accountId == "" {
		return false, errors.New("accountId cannot be empty")
	}

	tx, err := r.dbManager.Db.Beginx()
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()

	// hadMapping records that this (eventId, analysisType) already owns a mapping
	// row, which we hold locked for the rest of the transaction. It decides how the
	// mapping insert below resolves a conflict: a forced regenerate must repoint the
	// mapping at the new historical row, whereas a fresh claim must treat a conflict
	// as "another dispatcher won" and back out.
	hadMapping := false
	if eventId != "" {
		var existingId string
		err = tx.QueryRowx(
			`SELECT analysis_id FROM event_analysis_mapping WHERE event_id=$1 AND analysis_type=$2 FOR UPDATE`,
			eventId, analysisType,
		).Scan(&existingId)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}

		if existingId != "" {
			hadMapping = true
			var currentStatus string
			var currentWrittenAt sql.NullTime
			err := tx.QueryRowx(`SELECT status, COALESCE(updated_at, recorded_at) FROM event_log_analysis WHERE id = $1`, existingId).Scan(&currentStatus, &currentWrittenAt)
			if err != nil {
				return false, err
			}
			if currentStatus == string(AnalysisStatusInProgress) {
				return false, nil
			}
			// Routed through IsAnalysisStale rather than re-deriving the comparison:
			// the inline copy this replaces omitted the zero-time guard, so a row
			// whose COALESCE(updated_at, recorded_at) scanned as 0001-01-01 read as
			// ~2000 years stale and was reclaimed on every event forever.
			staleMapping := currentWrittenAt.Valid && r.IsAnalysisStale(currentWrittenAt.Time)
			if currentStatus == string(AnalysisStatusCompleted) && !force && !staleMapping {
				return false, nil
			}
			if !force && !staleMapping {
				res, err := tx.Exec(`UPDATE event_log_analysis SET status = $2, status_reason = NULL, updated_at = NOW() WHERE id = $1 AND status <> $3`, existingId, AnalysisStatusInProgress, AnalysisStatusInProgress)
				if err != nil {
					return false, err
				}
				affected, _ := res.RowsAffected()
				if err := tx.Commit(); err != nil {
					return false, err
				}
				return affected > 0, nil
			}
		}
	}

	var existingStatus string
	var existingAnalysisId string
	var existingWrittenAt sql.NullTime
	err = tx.QueryRowx(
		`SELECT id, status, COALESCE(updated_at, recorded_at) FROM event_log_analysis WHERE id = (SELECT id FROM event_log_analysis WHERE event_fingerprint = $1 AND cloud_account_id = $2 AND event_aggregation_key = $3 AND analysis_type = $4 ORDER BY COALESCE(updated_at, recorded_at) DESC LIMIT 1) FOR UPDATE`,
		fingerprint, accountId, aggKey, analysisType,
	).Scan(&existingAnalysisId, &existingStatus, &existingWrittenAt)

	// A completed analysis for this fingerprint is only reusable while it is
	// recent enough to still describe the system. Past that, a newly arriving
	// event would otherwise be bound to findings produced against telemetry from
	// days ago — and, since V850 gives it a mapping row, bound permanently: it
	// would never pick up a later run for the same fingerprint. Falling through
	// here lets the new event claim and generate against current data.
	//
	// IN_PROGRESS is deliberately not aged out. An active run is never stolen
	// regardless of how long it has been going -- doing so would reintroduce the
	// duplicate-dispatch bug (#29472) this gate exists to prevent, since a slow
	// run is indistinguishable here from a dead one. Dead runs are handled
	// elsewhere: the sync tick in api/conversation_sync.go marks an IN_PROGRESS
	// analysis FAILED once it exceeds its own maxRecoveryAge, and FAILED falls
	// through this condition and is claimable. That constant is separate from
	// this window and is NOT affected by the config knob below, despite both
	// being natural to set to 24h.
	//
	// FAILED and CREATED are likewise unaffected by the bound: neither matches
	// this condition, so both already fall through to a fresh claim.
	if err == nil {
		staleForReuse := r.analysisFreshness > 0 && existingWrittenAt.Valid &&
			time.Since(existingWrittenAt.Time) > r.analysisFreshness

		if existingStatus == string(AnalysisStatusInProgress) || (existingStatus == string(AnalysisStatusCompleted) && !force && !staleForReuse) {
			if eventId != "" {
				// hadMapping here means a forced regenerate declined to steal the
				// active run. The mapping still points at this event's previous,
				// now-superseded analysis, so repoint it at the run that is actually
				// live — DO NOTHING would leave the regenerate showing stale output.
				if _, err = upsertAnalysisMapping(tx, eventId, existingAnalysisId, analysisType, hadMapping); err != nil {
					return false, err
				}
			}
			if err := tx.Commit(); err != nil {
				return false, err
			}
			return false, nil
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}

	var dbEventId any = eventId
	if eventId == "" {
		dbEventId = nil
	}

	insertQuery := `INSERT INTO event_log_analysis (event_id, event_fingerprint, analysis, summary, status, cloud_account_id, event_aggregation_key, analysis_type) VALUES ($1, $2, '', '', $3, $4, $5, $6) RETURNING id`
	var analysisId string
	err = tx.QueryRowx(insertQuery, dbEventId, fingerprint, AnalysisStatusInProgress, accountId, aggKey, analysisType).Scan(&analysisId)
	if err != nil {
		ctx.GetLogger().Warn("analyzer: failed to claim analysis in database", "error", err, "event_id", eventId)
		return false, err
	}

	if eventId != "" {
		// Forced regenerate on an event that already had a mapping repoints it at
		// the new historical row; DO NOTHING there would affect zero rows and back
		// the whole claim out, silently turning every regenerate into a no-op.
		//
		// A fresh claim instead uses the mapping primary key as the concurrency
		// gate: zero rows affected means a racing dispatcher inserted it first, so
		// back out and let that one run.
		affected, err := upsertAnalysisMapping(tx, eventId, analysisId, analysisType, hadMapping)
		if err != nil {
			return false, err
		}
		if !hadMapping && affected == 0 {
			_ = tx.Rollback()
			return false, nil
		}
	}

	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// SaveEventRCAAnalysis completes legacy fingerprint-session work during recovery.
// New dispatches use ClaimRCAAttempt/FinishRCAAttempt with an explicit attempt ID.
func (r *EventAnalysisRepository) SaveEventRCAAnalysis(ctx *security.RequestContext, legacyID, eventId, fingerprint, accountId, aggKey, analysisResult string) error {
	if eventId == "" {
		return errors.New("event ID is required to retain RCA history")
	}
	tx, err := r.dbManager.Db.Beginx()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err = lockRCAEvent(tx, accountId, eventId); err != nil {
		return err
	}
	var status string
	if err = tx.Get(&status, `SELECT status FROM event_log_analysis WHERE id=$1 AND event_id=$2 AND cloud_account_id=$3 AND analysis_type='rca_analysis' FOR UPDATE`, legacyID, eventId, accountId); err != nil {
		return err
	}
	if status != string(AnalysisStatusInProgress) {
		return tx.Commit()
	}
	if err = preserveSharedRCAReport(tx, eventId, accountId); err != nil {
		return err
	}
	// Retire legacy in-flight status without discarding any retained report text.
	if _, err = tx.Exec(`UPDATE event_log_analysis SET status='FAILED',status_reason='superseded by recovered RCA' WHERE id=$1 AND cloud_account_id=$2 AND analysis_type='rca_analysis' AND status='IN_PROGRESS'`, legacyID, accountId); err != nil {
		return err
	}
	var id string
	err = tx.QueryRowx(`INSERT INTO event_log_analysis (event_id,analysis,status,event_fingerprint,cloud_account_id,event_aggregation_key,analysis_type,updated_at) VALUES ($1,$2,'COMPLETED',$3,$4,$5,'rca_analysis',NOW()) RETURNING id`, eventId, analysisResult, fingerprint, accountId, aggKey).Scan(&id)
	if err != nil {
		return err
	}
	if _, err = upsertAnalysisMapping(tx, eventId, id, AnalysisTypeRCA, true); err != nil {
		return err
	}
	if err = pruneRCAReports(tx, eventId, accountId); err != nil {
		return err
	}
	return tx.Commit()
}

// GetLatestAnalysisUpdatedAt returns the newest updated_at across the given
// analysis types for one event identity, in a single query. Returns the zero
// time when no matching rows exist.
func (r *EventAnalysisRepository) GetLatestAnalysisUpdatedAt(ctx *security.RequestContext, fingerprint, aggKey, accountId string, analysisTypes []EventAnalysisType) (time.Time, error) {
	if len(analysisTypes) == 0 {
		return time.Time{}, nil
	}
	placeholders := make([]string, len(analysisTypes))
	args := []any{fingerprint, accountId, aggKey}
	for i, aType := range analysisTypes {
		placeholders[i] = fmt.Sprintf("$%d", i+4)
		args = append(args, aType)
	}
	query := fmt.Sprintf(`SELECT MAX(updated_at) FROM event_log_analysis WHERE event_fingerprint = $1 AND cloud_account_id = $2 AND event_aggregation_key = $3 AND analysis_type IN (%s);`, strings.Join(placeholders, ", "))
	var latest sql.NullTime
	if err := r.dbManager.Db.Get(&latest, query, args...); err != nil {
		return time.Time{}, fmt.Errorf("GetLatestAnalysisUpdatedAt: failed to query max updated_at: %w", err)
	}
	return latest.Time, nil
}

// eventRuleDefinitionQuery picks one event_rules row for an alert. Rows are
// unique per source, so one alert can have several: a rule synced from the
// provider (prometheus, AWS_CloudWatch_Alarm, GCP_Metric_Alert) next to a stub
// created when the alert first arrived by webhook (AWS_EventBridge,
// prometheus_alertmanager_webhook), whose expr is empty or a one-line summary.
// Without an ORDER BY the stub could win and the investigation prompt got a
// blank Event Definition, so prefer a populated expr, then the fullest one,
// then the most recently updated.
const eventRuleDefinitionQuery = `select expr, annotations::jsonb from event_rules er
	where er.account_id = $1 and er.alert = $2
	order by (er.expr <> '') desc, length(er.expr) desc, er.updated_at desc nulls last
	limit 1`

// EventRuleExpr is one enabled rule's alert name and expression.
type EventRuleExpr struct {
	Alert string
	Expr  string
}

const eventRuleExprsQuery = `select alert, expr from event_rules where account_id = $1 and enabled and expr <> ''`

// ListEventRuleExprs lists the account's enabled rules that have an expression.
func (r *EventAnalysisRepository) ListEventRuleExprs(ctx *security.RequestContext, accountId string) ([]EventRuleExpr, error) {
	rows, err := r.dbManager.Db.Query(eventRuleExprsQuery, accountId)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err := rows.Close(); err != nil {
			ctx.GetLogger().Error("analyzer: unable to close rows in listEventRuleExprs", "error", err)
		}
	}()
	var out []EventRuleExpr
	for rows.Next() {
		var rule EventRuleExpr
		if err := rows.Scan(&rule.Alert, &rule.Expr); err != nil {
			return nil, err
		}
		out = append(out, rule)
	}
	return out, rows.Err()
}

// GetEventRuleDefinition fetches the rule definition and annotations for a given aggregation key.
func (r *EventAnalysisRepository) GetEventRuleDefinition(ctx *security.RequestContext, accountId string, aggregationKey string) (string, map[string]any, error) {
	rows, err := r.dbManager.Db.Query(eventRuleDefinitionQuery, accountId, aggregationKey)
	if err != nil {
		return "", nil, err
	}
	defer func() {
		if err := rows.Close(); err != nil {
			ctx.GetLogger().Error("analyzer: unable to close rows in getEventRuleDefinition", "error", err, "rule", aggregationKey)
		}
	}()

	var expr string
	var annotations []byte
	if rows.Next() {
		if err := rows.Scan(&expr, &annotations); err != nil {
			return "", nil, err
		}
		annotationMap := map[string]any{}
		if err := json.Unmarshal(annotations, &annotationMap); err != nil {
			return expr, nil, err
		}
		return expr, annotationMap, nil
	}
	if err := rows.Err(); err != nil {
		return "", nil, err
	}
	return "", nil, nil
}

// Bounds on how far a duplicate chain may widen an incident window around the
// event's own start: a long-lived chain (a daily alarm on occurrence 50) must not
// stretch one investigation across days.
const (
	duplicateChainLookback  = 6 * time.Hour
	duplicateChainLookahead = time.Hour
)

// GetDuplicateChainSpan returns the earliest and latest starts_at of the events in
// eventId's duplicate chain that fall near around (see duplicateChainLookback /
// duplicateChainLookahead). Both are nil when the event has no chain row.
func (r *EventAnalysisRepository) GetDuplicateChainSpan(ctx *security.RequestContext, accountId, eventId string, around time.Time) (*time.Time, *time.Time, error) {
	var first, last sql.NullTime
	err := r.dbManager.Db.QueryRow(`select min(e.starts_at), max(e.starts_at)
		from event_duplicates d
		join events e on e.id = d.event_id
		where d.cloud_account_id = $1
		  and d.first_event_id = (select first_event_id from event_duplicates where event_id = $2 and cloud_account_id = $1)
		  and e.starts_at between $3 and $4`,
		accountId, eventId, around.Add(-duplicateChainLookback), around.Add(duplicateChainLookahead)).Scan(&first, &last)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil, nil
		}
		return nil, nil, fmt.Errorf("GetDuplicateChainSpan: %w", err)
	}
	var f, l *time.Time
	if first.Valid {
		f = &first.Time
	}
	if last.Valid {
		l = &last.Time
	}
	return f, l, nil
}

// maxFirings caps the firings ListWorkloadFirings returns; a flapping alert
// fires thousands of times, and only its latest firings set its pattern.
const maxFirings = 500

// Firing is one firing of an alert: when it started and, once it closed, when
// it ended (nil while it is still open).
type Firing struct {
	StartsAt time.Time  `db:"starts_at"`
	EndsAt   *time.Time `db:"ends_at"`
}

// ListWorkloadFirings returns this alert's firings on this workload of the
// account that started between since and until, oldest first, keeping the
// latest maxFirings. The workload is the owner (a pod's Deployment or
// StatefulSet) or, without one, the subject: a fingerprint would count a
// Deployment's restarted pod as a new alert, and hid about one repeat problem
// in seven.
func (r *EventAnalysisRepository) ListWorkloadFirings(ctx *security.RequestContext, accountId, aggregationKey, namespace, workload string, since, until time.Time) ([]Firing, error) {
	var firings []Firing
	err := r.dbManager.Db.Select(&firings, `select starts_at, ends_at from events
		where cloud_account_id = $1 and aggregation_key = $2
		  and coalesce(subject_namespace, '') = $3
		  and coalesce(nullif(subject_owner, ''), subject_name, '') = $4
		  and starts_at > $5 and starts_at <= $6
		order by starts_at desc limit $7`, accountId, aggregationKey, namespace, workload, since, until, maxFirings)
	if err != nil {
		return nil, fmt.Errorf("ListWorkloadFirings: %w", err)
	}
	slices.Reverse(firings)
	return firings, nil
}

// UpdateAnalysisSummary replaces the stored text of one completed analysis row,
// only while it still holds previous (a regenerate that wrote since wins), and
// without touching updated_at, which decides how long the row is reused.
func (r *EventAnalysisRepository) UpdateAnalysisSummary(ctx *security.RequestContext, analysisId, previous, summary string) error {
	if _, err := r.dbManager.Db.Exec(`UPDATE event_log_analysis SET summary = $3 WHERE id = $1 AND summary = $2 AND status = $4`,
		analysisId, previous, summary, AnalysisStatusCompleted); err != nil {
		return fmt.Errorf("UpdateAnalysisSummary: %w", err)
	}
	return nil
}

// GetEventRuleActionDefinitions fetches action definitions for a given alert rule.
func (r *EventAnalysisRepository) GetEventRuleActionDefinitions(ctx *security.RequestContext, accountId string, aggregationKey string) ([]map[string]any, error) {
	rows, err := r.dbManager.Db.Query(`select action_params
		from agent_playbook
		where alert_name = $2 and cloud_account_id = $1`, accountId, aggregationKey)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err := rows.Close(); err != nil {
			ctx.GetLogger().Error("analyzer: unable to close rows in getAlertRuleActionDefinitions", "error", err)
		}
	}()

	alertRuleActionDefinitions := []map[string]any{}
	for rows.Next() {
		var actionParams []byte
		err = rows.Scan(&actionParams)
		if err != nil {
			ctx.GetLogger().Error("analyzer: unable to scan rows in getAlertRuleActionDefinitions", "error", err)
			continue
		}
		err := common.UnmarshalJson(actionParams, &alertRuleActionDefinitions)
		if err != nil {
			ctx.GetLogger().Error("analyzer: unable to unmarshal rows in getAlertRuleActionDefinitions", "error", err)
			continue
		}
		break
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return alertRuleActionDefinitions, nil
}

// UpdateEventAnalysisStatusById updates status on a specific analysis row by its UUID.
func (r *EventAnalysisRepository) UpdateEventAnalysisStatusById(ctx *security.RequestContext, analysisId, status, statusReason string) error {
	_, err := r.dbManager.Db.Exec(
		`UPDATE event_log_analysis SET status=$2, status_reason=$3, updated_at=NOW() WHERE id=$1`,
		analysisId, status, statusReason,
	)
	if err != nil {
		ctx.GetLogger().Warn("analyzer: failed to update analysis status by id", "error", err, "analysis_id", analysisId)
		return err
	}
	return nil
}

// UpdateEventAnalysisStatusForEvent sets the status of eventId's own row for a
// stage, found through event_analysis_mapping. Unlike UpdateEventAnalysisStatus
// it never touches another event's row: a pause or failure belongs to this
// run, and writing it to the fingerprint's latest row marked an older firing's
// finished analysis in progress, which the stuck-analysis reaper then re-ran.
// No mapping means nothing is updated.
func (r *EventAnalysisRepository) UpdateEventAnalysisStatusForEvent(ctx *security.RequestContext, eventId string, analysisType EventAnalysisType, status, statusReason string) error {
	_, err := r.dbManager.Db.Exec(
		`UPDATE event_log_analysis a SET status=$3, status_reason=$4, updated_at=NOW()
		 FROM event_analysis_mapping m
		 WHERE m.analysis_id = a.id AND m.event_id = $1 AND m.analysis_type = $2`,
		eventId, analysisType, status, statusReason,
	)
	if err != nil {
		return fmt.Errorf("update %s status for event %s: %w", analysisType, eventId, err)
	}
	return nil
}

// UpdateEventAnalysisStatus updates the status and status reason for the latest log analysis entry.
func (r *EventAnalysisRepository) UpdateEventAnalysisStatus(ctx *security.RequestContext, eventFingerprint string, cloudAccountId string, aggregationKey string, status string, statusReason string, analysisType EventAnalysisType) error {
	ctx.GetLogger().Info("analyzer: updating event analysis entry", "event_fingerprint", eventFingerprint, "account_id", cloudAccountId, "event_aggregation_key", aggregationKey, "analysis_type", analysisType, "status", status)
	updateQuery := `UPDATE event_log_analysis SET status=$2, status_reason=$3, updated_at=NOW() WHERE id IN (SELECT id FROM event_log_analysis WHERE event_fingerprint = $1 AND event_aggregation_key = $4 AND cloud_account_id = $5 AND analysis_type = $6 ORDER BY COALESCE(updated_at, recorded_at) DESC LIMIT 1);`
	_, err := r.dbManager.Db.Exec(updateQuery, eventFingerprint, status, statusReason, aggregationKey, cloudAccountId, analysisType)
	if err != nil {
		ctx.GetLogger().Warn("analyzer: failed to update analysis status in database", "error", err, "event_id", eventFingerprint)
		return err
	}
	return nil
}

// UpsertEventAnalysisStatus records a terminal status for an analysis stage,
// creating the row when the stage never produced one.
//
// UpdateEventAnalysisStatus cannot do this. It is a bare UPDATE, so when a stage
// is skipped before it ever inserted a row the statement matches nothing, changes
// nothing, and still returns nil. The caller believes it marked the stage
// COMPLETED; the database has no such row. allEventAnalysisTypesCompleted then
// never sees that stage as complete, the pipeline can never report itself
// finished, and every later event sharing the fingerprint re-enters it -- writing
// another detailed_response row each time, now that V850 permits more than one
// row per identity.
//
// Scope is the fingerprint identity, matching UpdateEventAnalysisStatus rather
// than the per-event mapping. A skip decision is a property of the event's shape
// (a missing label, no logs), so it holds for every event sharing the
// fingerprint; resolving through the mapping instead would insert a fresh row for
// each unmapped event, which is the duplication this exists to stop.
//
// ClearedAnalysisDoc is what a terminal-skip writes into a log_analysis row's
// analysis column in place of a real result. It is a parseable empty result
// rather than "" so the Raise-PR consumer (api-server ApplyEventResolution)
// reports "no proposed code fix is stored" instead of failing to parse "".
//
// It carries no findings, so anything that treats a stored analysis as CONTENT
// — notably the RCA and synthesis prompt builders — must test with
// HasStoredAnalysisContent, not `!= ""`.
const ClearedAnalysisDoc = `{"source_updates":{}}`

// HasStoredAnalysisContent reports whether a stored analysis string holds a
// real result, as opposed to being absent or the cleared placeholder above.
// Prompt builders must use this: feeding the placeholder to an LLM under a
// "## Log Analysis" heading presents `{"source_updates":{}}` as findings.
func HasStoredAnalysisContent(analysis string) bool {
	trimmed := strings.TrimSpace(analysis)
	return trimmed != "" && trimmed != ClearedAnalysisDoc
}

// clearPayload controls whether a pre-existing row's stored analysis is reset.
// The log stage passes true: a prior run may have stored a code-change plan or
// diff, and a re-run concluding no change must clear it so a stale fix isn't
// reachable behind "Raise PR" (#37005 §4). It is reset to a minimal valid result
// doc ({"source_updates":{}}) rather than "" so the Raise-PR consumer parses it
// and reports "no proposed code fix is stored" instead of an empty-string parse
// error. The investigation debug-skip passes false: a Datadog event re-firing
// without a service label must not erase a previously stored investigation
// summary, which still feeds finalResponse.Investigation and the RCA input.
func (r *EventAnalysisRepository) UpsertEventAnalysisStatus(ctx *security.RequestContext, eventId, eventFingerprint, cloudAccountId, aggregationKey, status, statusReason string, analysisType EventAnalysisType, clearPayload bool) error {
	ctx.GetLogger().Info("analyzer: recording event analysis stage status", "event_fingerprint", eventFingerprint, "account_id", cloudAccountId, "event_aggregation_key", aggregationKey, "analysis_type", analysisType, "status", status)

	tx, err := r.dbManager.Db.Beginx()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	// Empty eventId forces the fingerprint branch of the lookup -- see the scope
	// note above.
	existingId, err := findCurrentAnalysisID(tx, "", eventFingerprint, cloudAccountId, aggregationKey, analysisType)
	if err != nil {
		return err
	}

	// When clearPayload wipes a stored plan/diff, leave a minimal valid result
	// document rather than "" so the Raise-PR consumer
	// (api-server ApplyEventResolution) parses it and reports "no proposed code
	// fix is stored" instead of failing on an empty-string JSON parse.
	clearedAnalysis := ""
	if clearPayload {
		clearedAnalysis = ClearedAnalysisDoc
	}

	if existingId != "" {
		updateQuery := `UPDATE event_log_analysis SET status=$2, status_reason=$3, updated_at=NOW() WHERE id=$1`
		if clearPayload {
			updateQuery = `UPDATE event_log_analysis SET analysis=$4, summary='', status=$2, status_reason=$3, updated_at=NOW() WHERE id=$1`
		}
		args := []any{existingId, status, statusReason}
		if clearPayload {
			args = append(args, clearedAnalysis)
		}
		if _, err = tx.Exec(updateQuery, args...); err != nil {
			ctx.GetLogger().Warn("analyzer: failed to update analysis status in database", "error", err, "analysis_id", existingId)
			return err
		}
		return tx.Commit()
	}

	var dbEventId any = eventId
	if eventId == "" {
		dbEventId = nil
	}

	var analysisId string
	if err = tx.QueryRowx(
		`INSERT INTO event_log_analysis (event_id, event_fingerprint, analysis, summary, status, status_reason, cloud_account_id, event_aggregation_key, analysis_type) VALUES ($1, $2, $8, '', $3, $4, $5, $6, $7) RETURNING id`,
		dbEventId, eventFingerprint, status, statusReason, cloudAccountId, aggregationKey, analysisType, clearedAnalysis,
	).Scan(&analysisId); err != nil {
		ctx.GetLogger().Warn("analyzer: failed to insert skipped analysis stage", "error", err, "event_fingerprint", eventFingerprint, "analysis_type", analysisType)
		return err
	}

	if eventId != "" {
		if _, err = upsertAnalysisMapping(tx, eventId, analysisId, analysisType, true); err != nil {
			return err
		}
	}

	return tx.Commit()
}

// UpsertEventAnalysis inserts or updates an analysis entry.
func (r *EventAnalysisRepository) UpsertEventAnalysis(ctx *security.RequestContext, eventId, analysis, summary, status, fingerprint, accountId, aggKey string, analysisType EventAnalysisType) error {
	tx, err := r.dbManager.Db.Beginx()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	existingId, err := findCurrentAnalysisID(tx, eventId, fingerprint, accountId, aggKey, analysisType)
	if err != nil {
		return err
	}

	if existingId != "" {
		if eventId != "" {
			_, err = tx.Exec(
				`UPDATE event_log_analysis SET analysis=$2, summary=$3, status=$4, status_reason=NULL, event_id=$5, updated_at=NOW() WHERE id=$1`,
				existingId, analysis, summary, status, eventId,
			)
		} else {
			_, err = tx.Exec(
				`UPDATE event_log_analysis SET analysis=$2, summary=$3, status=$4, status_reason=NULL, updated_at=NOW() WHERE id=$1`,
				existingId, analysis, summary, status,
			)
		}
		if err != nil {
			ctx.GetLogger().Warn("analyzer: failed to update analysis row in database", "error", err, "analysis_id", existingId)
			return err
		}
		return tx.Commit()
	}

	var dbEventId any = eventId
	if eventId == "" {
		dbEventId = nil
	}

	insertQuery := `INSERT INTO event_log_analysis (event_id, event_fingerprint, analysis, summary, status, cloud_account_id, event_aggregation_key, analysis_type) VALUES ($1, $2, $3, $4, $5, $6, $7, $8) RETURNING id`
	var analysisId string
	err = tx.QueryRowx(insertQuery, dbEventId, fingerprint, analysis, summary, status, accountId, aggKey, analysisType).Scan(&analysisId)
	if err != nil {
		ctx.GetLogger().Warn("analyzer: failed to update analysis in database", "error", err, "event_id", eventId)
		return err
	}

	if eventId != "" {
		if _, err = upsertAnalysisMapping(tx, eventId, analysisId, analysisType, true); err != nil {
			return err
		}
	}

	return tx.Commit()
}

// InProgressAnalysis holds minimal data to identify and restart a stuck analysis.
type InProgressAnalysis struct {
	ID                  string
	EventId             string
	AccountId           string
	EventFingerprint    string
	EventAggregationKey string
	AnalysisType        EventAnalysisType
	UpdatedAt           time.Time
	// StatusReason is why the row waits, when something recorded one (e.g. ParkEventAnalysis).
	StatusReason string
}

// ListInProgressAnalysis returns all analysis entries that are currently 'IN_PROGRESS'.
func (r *EventAnalysisRepository) ListInProgressAnalysis(ctx *security.RequestContext) ([]InProgressAnalysis, error) {
	sqlQuery := `SELECT id, event_id, cloud_account_id, event_fingerprint, event_aggregation_key, analysis_type, COALESCE(updated_at, recorded_at) as updated_at, COALESCE(status_reason, '') AS status_reason FROM event_log_analysis WHERE status = 'IN_PROGRESS';`
	rows, err := r.dbManager.Db.Queryx(sqlQuery)
	if err != nil {
		ctx.GetLogger().Warn("analyzer: failed to list in-progress analyses", "error", err)
		return nil, err
	}
	defer func() {
		if err := rows.Close(); err != nil {
			ctx.GetLogger().Error("analyzer: unable to close rows in ListInProgressAnalysis", "error", err)
		}
	}()

	var results []InProgressAnalysis
	for rows.Next() {
		var a InProgressAnalysis
		if err := rows.Scan(&a.ID, &a.EventId, &a.AccountId, &a.EventFingerprint, &a.EventAggregationKey, &a.AnalysisType, &a.UpdatedAt, &a.StatusReason); err != nil {
			ctx.GetLogger().Warn("analyzer: failed to scan in-progress analysis", "error", err)
			continue
		}
		results = append(results, a)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return results, nil
}

type EventKnowledgebase struct {
	Description string `json:"description"`
	Impact      string `json:"impact"`
	Diagnosis   string `json:"diagnosis"`
	Mitigation  string `json:"mitigation"`
}

// GetKnowledgebase inserts or updates an analysis entry.
func (r *EventAnalysisRepository) GetKnowledgebase(ctx *security.RequestContext, rulename string) (EventKnowledgebase, bool) {
	knowledgeQuery := `select description, impact, diagnosis, mitigation from knowledge_base where lower(rule_name) = lower($1)`
	rows, err := r.dbManager.Db.Queryx(knowledgeQuery, rulename)
	if err != nil {
		ctx.GetLogger().Debug("analyzer: failed to get knowledge_base from database", "error", err, "rule_name", rulename)
		return EventKnowledgebase{}, false
	}
	defer func() {
		if err := rows.Close(); err != nil {
			ctx.GetLogger().Error("analyzer: unable to close rows in getKnowledgebase", "error", err, "rule_name", rulename)
		}
	}()

	var description, impact, diagnosis, mitigation sql.NullString
	if rows.Next() {
		if err := rows.Scan(&description, &impact, &diagnosis, &mitigation); err != nil {
			ctx.GetLogger().Debug("analyzer: failed to scan knowledgebase from database", "error", err, "rule_name", rulename)
			return EventKnowledgebase{}, false
		}
		kb := EventKnowledgebase{
			Description: description.String,
			Impact:      impact.String,
			Diagnosis:   diagnosis.String,
			Mitigation:  mitigation.String,
		}
		return kb, true
	}
	if err := rows.Err(); err != nil {
		ctx.GetLogger().Debug("analyzer: rows error in getKnowledgebase", "error", err, "rule_name", rulename)
		return EventKnowledgebase{}, false
	}
	return EventKnowledgebase{}, false
}

// RecordRemediationVerification merges a verify result into the execute attempt it checked, under
// data.verify. It updates the newest matching attempt rather than inserting a row: a verify is a
// fact about an attempt, not an attempt of its own, and filing it separately counted one remediation
// three times and listed a rollback as though it had resolved the event.
//
// jsonb_set on the existing data keeps every key the execute run wrote (command, exit_code,
// success, exit_code_reported) — this is additive, so no migration.
func (r *EventAnalysisRepository) RecordRemediationVerification(ctx *security.RequestContext, eventId, executeCommand string, verify map[string]any) error {
	verifyJSON, err := json.Marshal(verify)
	if err != nil {
		return fmt.Errorf("RecordRemediationVerification: marshal: %w", err)
	}
	// type_reference_id holds the execute command, which is how an attempt is identified. Scoped to
	// CommandExecution so a same-named reference on another resolution type cannot be hit, and to runs
	// that ended: not one still running, a declined step or one the operator marked done.
	res, err := r.dbManager.Db.Exec(
		`UPDATE event_resolution
		    SET data = jsonb_set(COALESCE(data, '{}'::jsonb), '{verify}', $3::jsonb, true),
		        updated_at = NOW()
		  WHERE id = (
		        SELECT id FROM event_resolution
		         WHERE event_id = $1 AND type = 'CommandExecution' AND type_reference_id = $2
		           AND status IN `+SettledRunStatuses+` AND COALESCE(data->>'manual', '') <> 'true'
		         ORDER BY created_at DESC
		         LIMIT 1
		  )`,
		eventId, executeCommand, string(verifyJSON))
	if err != nil {
		return fmt.Errorf("RecordRemediationVerification: %w", err)
	}
	// No matching attempt is not an error: the execute may have failed before it was recorded, or a
	// verify may have been run on its own. Nothing to annotate, nothing to report.
	if affected, err := res.RowsAffected(); err == nil && affected == 0 {
		ctx.GetLogger().Info("remediation: no execute attempt to attach verification to",
			"event_id", eventId, "execute_command", executeCommand)
	}
	return nil
}

func (r *EventAnalysisRepository) InsertEventRecommendationResolution(ctx *security.RequestContext, eventId string, parentConversationId string, prUrl string) error {
	_, err := r.dbManager.Db.Exec(`INSERT INTO event_resolution (id, event_id, type, data, status, type_reference_id, resolver_type, resolver_id, status_message) values ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
		common.GenerateUUID(),
		eventId,
		"PullRequest",
		"{}",
		"Success",
		prUrl,
		"NBLLM",
		parentConversationId,
		"PR raised successfully")
	return err
}

// GetAccountRCAFormat fetches the custom RCA format for a given account.
func (r *EventAnalysisRepository) GetAccountRCAFormat(ctx *security.RequestContext, accountId string) (string, error) {
	var format string
	query := `SELECT value FROM cloud_account_attrs WHERE cloud_account_id = $1 AND name = 'rca_report_format'`
	err := r.dbManager.Db.Get(&format, query, accountId)
	if err != nil {
		if err == sql.ErrNoRows {
			return "", nil // No custom format exists
		}
		ctx.GetLogger().Error("analyzer: failed to get account RCA format", "error", err, "account_id", accountId)
		return "", err
	}
	return format, nil
}

// SetAccountRCAFormat sets the custom RCA format for a given account.
func (r *EventAnalysisRepository) SetAccountRCAFormat(ctx *security.RequestContext, accountId string, format string) error {
	if format == "" {
		// Delete the format if empty
		_, err := r.dbManager.Db.Exec(`DELETE FROM cloud_account_attrs WHERE cloud_account_id = $1 AND name = 'rca_report_format'`, accountId)
		return err
	}

	query := `
		INSERT INTO cloud_account_attrs (cloud_account_id, name, value, created_at, updated_at)
		VALUES ($1, 'rca_report_format', $2, NOW(), NOW())
		ON CONFLICT (cloud_account_id, name) DO UPDATE SET value = EXCLUDED.value, updated_at = NOW();
	`
	_, err := r.dbManager.Db.Exec(query, accountId, format)
	return err
}

// IsPipelineSession reports whether session is a triage or subject-lookup call (event-triage-, event-subject-):
// charged to the investigation budget by its event- prefix, but neither an alert's conversation nor an
// investigation.
func IsPipelineSession(session string) bool {
	return strings.HasPrefix(session, SessionIdPrefixEventTriage) || strings.HasPrefix(session, SessionIdPrefixEventSubject)
}

// AlertFingerprintOfSession is the alert fingerprint of an alert's conversation, event-<fingerprint>, and
// whether session is one. An RCA session (event-rca-<fingerprint>) is not, nor is a pipeline call
// (IsPipelineSession) or an archived conversation (SessionIdPrefixEventArchived).
func AlertFingerprintOfSession(session string) (string, bool) {
	if strings.HasPrefix(session, SessionIdPrefixEventRCA) || IsPipelineSession(session) || strings.HasPrefix(session, SessionIdPrefixEventArchived) {
		return "", false
	}
	fingerprint, ok := strings.CutPrefix(session, SessionIdPrefixEvent)
	return fingerprint, ok && fingerprint != ""
}
