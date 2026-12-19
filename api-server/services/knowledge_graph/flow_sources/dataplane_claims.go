package flow_sources

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/jmoiron/sqlx"
)

// Per-resource schedule and backoff for the Azure data-plane caller sources,
// persisted in knowledge_graph_flow_source_claims (migration V1094). Flow
// sources are rebuilt for every tenant message, so this table is what carries a
// resource's schedule from one hourly run to the next (#43473).
//
// resource_id is a lowercased ARM id, or accountClaimPrefix + cloud account id
// for an account-level backoff.

const (
	defaultClaimsTable = "public.knowledge_graph_flow_source_claims"
	accountClaimPrefix = "account:"
	maxClaimBackoff    = 24 * time.Hour
)

// claimRow is one stored schedule entry.
type claimRow struct {
	ResourceID string    `db:"resource_id"`
	NextRunAt  time.Time `db:"next_run_at"`
	Failures   int       `db:"failures"`
}

// claimStore is what the engine needs from the table. now is passed in (the
// engine's clock) rather than read from the database, so tests can control it.
type claimStore interface {
	// Load returns every row for (tenant, source), keyed by resource_id.
	Load(ctx context.Context, tenantID, source string) (map[string]claimRow, error)
	// Claim reserves a resource until next, if it is due at now (no row, or
	// next_run_at <= now). It reports whether this caller got it.
	Claim(ctx context.Context, tenantID, source, resourceID string, now, next time.Time) (bool, error)
	// Succeed records a successful run: failures reset, next run at next, and
	// outcome ("ok", or "no_rows" for a query that found nothing) kept as
	// last_outcome so logs-off resources can be told from healthy ones.
	Succeed(ctx context.Context, tenantID, source, resourceID string, now, next time.Time, outcome string) error
	// Fail records a failed run and returns how long the resource backs off:
	// 1 h, 2 h, 4 h … capped at 24 h.
	Fail(ctx context.Context, tenantID, source, resourceID string, now time.Time) (time.Duration, error)
}

// pgClaimStore implements claimStore on Postgres. table is injectable so the
// DB-gated tests can run against a throwaway schema.
type pgClaimStore struct {
	db    *sqlx.DB
	table string
}

func newPgClaimStore(db *sqlx.DB, table string) *pgClaimStore {
	if table == "" {
		table = defaultClaimsTable
	}
	return &pgClaimStore{db: db, table: table}
}

func (s *pgClaimStore) Load(ctx context.Context, tenantID, source string) (map[string]claimRow, error) {
	var rows []claimRow
	q := fmt.Sprintf(`SELECT resource_id, next_run_at, failures FROM %s WHERE tenant_id = $1 AND source = $2`, s.table)
	if err := s.db.SelectContext(ctx, &rows, q, tenantID, source); err != nil {
		return nil, fmt.Errorf("load flow source claims: %w", err)
	}
	out := make(map[string]claimRow, len(rows))
	for _, r := range rows {
		out[r.ResourceID] = r
	}
	return out, nil
}

func (s *pgClaimStore) Claim(ctx context.Context, tenantID, source, resourceID string, now, next time.Time) (bool, error) {
	// One statement: insert when there is no row, otherwise advance only a due
	// row. RETURNING yields a row exactly when this caller won the claim.
	q := fmt.Sprintf(`
		INSERT INTO %[1]s AS c (tenant_id, source, resource_id, next_run_at, failures, last_outcome, updated_at)
		VALUES ($1, $2, $3, $5, 0, 'claimed', $4)
		ON CONFLICT (tenant_id, source, resource_id) DO UPDATE
			SET next_run_at = EXCLUDED.next_run_at, last_outcome = 'claimed', updated_at = EXCLUDED.updated_at
			WHERE c.next_run_at <= $4
		RETURNING 1`, s.table)
	var one int
	err := s.db.QueryRowxContext(ctx, q, tenantID, source, resourceID, now, next).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("claim flow source resource: %w", err)
	}
	return true, nil
}

func (s *pgClaimStore) Succeed(ctx context.Context, tenantID, source, resourceID string, now, next time.Time, outcome string) error {
	q := fmt.Sprintf(`
		INSERT INTO %[1]s AS c (tenant_id, source, resource_id, next_run_at, failures, last_outcome, updated_at)
		VALUES ($1, $2, $3, $5, 0, $6, $4)
		ON CONFLICT (tenant_id, source, resource_id) DO UPDATE
			SET next_run_at = EXCLUDED.next_run_at, failures = 0, last_outcome = EXCLUDED.last_outcome, updated_at = EXCLUDED.updated_at`, s.table)
	if _, err := s.db.ExecContext(ctx, q, tenantID, source, resourceID, now, next, outcome); err != nil {
		return fmt.Errorf("record flow source success: %w", err)
	}
	return nil
}

func (s *pgClaimStore) Fail(ctx context.Context, tenantID, source, resourceID string, now time.Time) (time.Duration, error) {
	// The delay doubles per stored failure: a row with f failures waits 2^f hours
	// (f = 0 → 1 h), capped at 24 h. Computed in SQL from the stored count so
	// concurrent writers can't lose an increment. The exponent is capped before
	// power(): 2^31 hours overflows an interval, and a resource that fails every
	// day would reach that in about a month.
	q := fmt.Sprintf(`
		INSERT INTO %[1]s AS c (tenant_id, source, resource_id, next_run_at, failures, last_outcome, updated_at)
		VALUES ($1, $2, $3, $4::timestamptz + interval '1 hour', 1, 'failed', $4::timestamptz)
		ON CONFLICT (tenant_id, source, resource_id) DO UPDATE
			SET next_run_at = $4::timestamptz + LEAST(interval '1 hour' * power(2, LEAST(c.failures, 5)), interval '24 hours'),
			    failures = c.failures + 1, last_outcome = 'failed', updated_at = $4::timestamptz
		RETURNING next_run_at`, s.table)
	var next time.Time
	if err := s.db.QueryRowxContext(ctx, q, tenantID, source, resourceID, now).Scan(&next); err != nil {
		return 0, fmt.Errorf("record flow source failure: %w", err)
	}
	return next.Sub(now), nil
}
