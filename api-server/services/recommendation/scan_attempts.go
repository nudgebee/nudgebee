package recommendation

import (
	"fmt"
	"regexp"
	"time"

	"nudgebee/services/common"
	"nudgebee/services/internal/database"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
)

// A running attempt beats at least every few minutes while it works (ml-k8s-server
// throttles the beat to once a minute), so this much silence means its pod is gone:
// a rollout kills the consumer thread with no exception, and nothing else would end
// the row.
const rightsizingScanStaleAfter = "15 minutes"

// Attempts older than this go, except the latest of each account, kind and scope,
// which is kept however old so every scope that ever ran still has a status.
const rightsizingScanRetention = "30 days"

// SweepRightsizingScanAttempts marks running rightsizing scan attempts that stopped
// reporting progress as lost, and deletes old attempts. ml-k8s-server writes the rows;
// a lost attempt that later reports progress or ends overwrites this.
func SweepRightsizingScanAttempts() (lost int64, deleted int64, err error) {
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return 0, 0, fmt.Errorf("rightsizing scan attempts: db: %w", err)
	}
	return sweepRightsizingScanAttempts(dbms.Db)
}

func sweepRightsizingScanAttempts(db *sqlx.DB) (int64, int64, error) {
	result, err := db.Exec(`UPDATE rightsizing_scan_attempts
		SET outcome = 'lost', reason_kind = 'lost', reason = 'the scan stopped reporting progress'
		WHERE outcome = 'running' AND progress_at < now() - interval '` + rightsizingScanStaleAfter + `'`)
	if err != nil {
		return 0, 0, fmt.Errorf("rightsizing scan attempts: mark lost: %w", err)
	}
	lost, err := result.RowsAffected()
	if err != nil {
		return 0, 0, fmt.Errorf("rightsizing scan attempts: mark lost: %w", err)
	}

	result, err = db.Exec(`DELETE FROM rightsizing_scan_attempts a
		WHERE a.started_at < now() - interval '` + rightsizingScanRetention + `'
		AND EXISTS (
			SELECT 1 FROM rightsizing_scan_attempts b
			WHERE b.account_id = a.account_id AND b.kind = a.kind AND b.scope = a.scope
			AND (b.started_at, b.attempt_id) > (a.started_at, a.attempt_id)
		)`)
	if err != nil {
		return lost, 0, fmt.Errorf("rightsizing scan attempts: delete old: %w", err)
	}
	deleted, err := result.RowsAffected()
	if err != nil {
		return lost, 0, fmt.Errorf("rightsizing scan attempts: delete old: %w", err)
	}
	return lost, deleted, nil
}

// RightsizingScan is the latest whole-account rightsizing scan attempt of one kind,
// as the rightsizing pages show it.
type RightsizingScan struct {
	AttemptId            string     `db:"attempt_id"`
	Kind                 string     `db:"kind"`
	Outcome              string     `db:"outcome"`
	ReasonKind           *string    `db:"reason_kind"`
	Reason               *string    `db:"reason"`
	StartedAt            time.Time  `db:"started_at"`
	ProgressAt           time.Time  `db:"progress_at"`
	EndedAt              *time.Time `db:"ended_at"`
	WorkloadsTotal       *int       `db:"workloads_total"`
	WorkloadsRead        *int       `db:"workloads_read"`
	SourceFailures       *int       `db:"source_failures"`
	InternalErrors       *int       `db:"internal_errors"`
	RecommendationsSaved *int       `db:"recommendations_saved"`
	// When the latest finished attempt of this kind ended: how old the stored
	// recommendations are when the latest attempt did not finish.
	LastFinishedAt *time.Time `db:"last_finished_at"`
}

// LatestRightsizingScans returns, for each kind, the account's latest whole-account
// scan attempt. Namespace scans (from automations) are not the account's scan.
func LatestRightsizingScans(accountId string) ([]RightsizingScan, error) {
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return nil, fmt.Errorf("rightsizing scan attempts: db: %w", err)
	}
	return latestRightsizingScans(dbms.Db, accountId)
}

func latestRightsizingScans(db *sqlx.DB, accountId string) ([]RightsizingScan, error) {
	if uuid.Validate(accountId) != nil {
		return nil, common.ErrorBadRequest("rightsizing scan attempts: account_id must be a uuid")
	}
	scans := []RightsizingScan{}
	err := db.Select(&scans, `
		WITH latest AS (
			SELECT DISTINCT ON (kind) *
			FROM rightsizing_scan_attempts
			WHERE account_id = $1::uuid AND scope = ''
			ORDER BY kind, started_at DESC, attempt_id DESC
		), finished AS (
			SELECT DISTINCT ON (kind) kind, ended_at
			FROM rightsizing_scan_attempts
			WHERE account_id = $1::uuid AND scope = '' AND outcome = 'finished'
			ORDER BY kind, started_at DESC, attempt_id DESC
		)
		SELECT l.attempt_id, l.kind, l.outcome, l.reason_kind, l.reason, l.started_at, l.progress_at, l.ended_at,
			l.workloads_total, l.workloads_read, l.source_failures, l.internal_errors, l.recommendations_saved,
			f.ended_at AS last_finished_at
		FROM latest l LEFT JOIN finished f ON f.kind = l.kind
		ORDER BY l.kind`, accountId)
	if err != nil {
		return nil, fmt.Errorf("rightsizing scan attempts: latest for account %s: %w", accountId, err)
	}
	return scans, nil
}

var (
	scanReasonURL      = regexp.MustCompile(`\b[a-zA-Z][a-zA-Z0-9+.-]*://[^\s'"()<>]+`)
	scanReasonPyHost   = regexp.MustCompile(`host='[^']*'`)
	scanReasonPath     = regexp.MustCompile(`(?i)\bwith url: \S+`)
	scanReasonLookup   = regexp.MustCompile(`\blookup \S+`)
	scanReasonQuoted   = regexp.MustCompile(`host="[^"]*"`)
	scanReasonIPv6     = regexp.MustCompile(`\[[0-9a-fA-F:.]+\](?::\d+)?`)
	scanReasonHostPort = regexp.MustCompile(`\b\d{1,3}(?:\.\d{1,3}){3}(?::\d+)?\b`)
	// A name with a port, dotted or not: "prometheus.monitoring.svc:9090", "signoz:8080".
	// Starts with a letter, so a time ("10:42") is left alone.
	scanReasonNamePort = regexp.MustCompile(`\b[a-zA-Z][a-zA-Z0-9-]*(?:\.[a-zA-Z0-9-]+)*:\d{2,5}\b`)
)

// RedactScanReason keeps a failed scan's reason readable while dropping where things
// are: URLs, hosts, internal paths and addresses. The provider's own words, such as
// "failed to connect to SigNoz", stay.
func RedactScanReason(reason string) string {
	reason = scanReasonURL.ReplaceAllString(reason, "<url>")
	reason = scanReasonPyHost.ReplaceAllString(reason, "host=<host>")
	reason = scanReasonPath.ReplaceAllString(reason, "with url: <url>")
	reason = scanReasonLookup.ReplaceAllString(reason, "lookup <host>")
	reason = scanReasonQuoted.ReplaceAllString(reason, "host=<host>")
	reason = scanReasonIPv6.ReplaceAllString(reason, "<host>")
	reason = scanReasonHostPort.ReplaceAllString(reason, "<host>")
	return scanReasonNamePort.ReplaceAllString(reason, "<host>")
}
