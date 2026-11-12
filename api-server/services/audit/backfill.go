package audit

import (
	"context"
	"crypto/md5" //nolint:gosec // a change detector, not a security control
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"time"

	"nudgebee/services/common"
	"nudgebee/services/internal/database"

	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"
)

// The redaction backfill runs the current rules over audit rows written before
// them: rows from before the writer redacted at all (2026-07-02), rows the SQL
// trigger stored with full table rows (V700 to V895, 2026-05-16 to 2026-08-25,
// jira_configurations passwords included), and rows whose secrets sat inside
// values that the earlier key-only rules could not see.
//
// It is idempotent and safe on several replicas: one runner holds a session
// advisory lock, each UPDATE applies only while the row still holds what was
// read (md5 of every column it reads), and progress is kept in
// background_job_state, so a run stopped by a deploy resumes where it was and a
// finished table is not scanned again. Changing redactionBackfillVersion makes
// every table run again, for when the rules change.
const (
	redactionBackfillVersion = "v1"
	redactionBackfillLockKey = "audit_redaction_backfill"
	// The smallest uuid: the keyset starts before every row.
	redactionBackfillStart = "00000000-0000-0000-0000-000000000000"
	// redactionCatchUpMargin widens the catch-up sweep before the job's first
	// start, for clock skew and for rows written just before it.
	redactionCatchUpMargin = time.Hour
)

// Batch size and the pause between batches keep the job a light background
// load on a large table. Tests shrink them.
var (
	redactionBatchSize  = 500
	redactionBatchPause = 200 * time.Millisecond
	// redactionBeforeUpdate runs between a row's read and its update; tests
	// use it to change the row meanwhile. Nil in production.
	redactionBeforeUpdate func(table, id string)
)

// RedactionBackfillResult counts what one run did.
type RedactionBackfillResult struct {
	Scanned int `json:"scanned"`
	// Rechecked counts rows the catch-up sweep read again before a table was
	// marked done (see catchUpRedaction).
	Rechecked int `json:"rechecked"`
	Redacted  int `json:"redacted"`
	// Changed counts rows written by someone else between the read and the
	// update; the update was skipped. A row the writer rewrites is already
	// redacted by it.
	Changed int `json:"changed"`
}

// redactionTable is one table the backfill covers: the columns it reads and
// how each one is redacted.
type redactionTable struct {
	job   string
	table string
	// timeColumn holds when a row was written, in UTC; the catch-up sweep
	// selects on it.
	timeColumn string
	columns    []string
	redact     func(column, value string) string
}

var redactionTables = []redactionTable{
	{
		job:        "audit_redaction:audit:" + redactionBackfillVersion,
		table:      "audit",
		timeColumn: "event_time",
		columns:    []string{"event_state", "event_prev_state", "event_attr", "event_target"},
		redact: func(column, value string) string {
			if column == "event_target" {
				return RedactText(value)
			}
			return redactStoredJSON(value)
		},
	},
	{
		job:        "audit_redaction:upgrade_plan_audit:" + redactionBackfillVersion,
		table:      "upgrade_plan_audit",
		timeColumn: "created_at",
		columns:    []string{"old_value", "new_value"},
		redact:     func(_, value string) string { return RedactText(value) },
	},
}

// redactStoredJSON redacts one stored audit column the way the writer does
// (redactAudit), and returns value unchanged when nothing in it is secret.
// Unchanged is decided on the parsed value, not the text: the SQL trigger
// stores Postgres's JSON formatting, which re-encoding would alter on every row.
// A value that is not JSON is treated as text.
func redactStoredJSON(value string) string {
	if strings.TrimSpace(value) == "" {
		return value
	}
	if !json.Valid([]byte(value)) {
		return RedactText(value)
	}
	before := decodeGeneric([]byte(value))
	after := redactGeneric(decodeGeneric([]byte(value)))
	if reflect.DeepEqual(before, after) {
		return value
	}
	out, err := common.MarshalJson(after)
	if err != nil {
		return value
	}
	return string(out)
}

// BackfillRedaction redacts every table in redactionTables not yet finished
// under the current rules version. It returns early when another replica holds
// the lock, and stops at ctx cancellation with its cursor saved.
func BackfillRedaction(ctx context.Context, logger *slog.Logger) (RedactionBackfillResult, error) {
	result := RedactionBackfillResult{}
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return result, err
	}
	unlock, ok, err := tryRedactionBackfillLock(ctx, dbms.Db)
	if err != nil {
		return result, err
	}
	if !ok {
		logger.Info("audit redaction backfill: another replica is running it")
		return result, nil
	}
	defer unlock()

	for _, t := range redactionTables {
		if err := backfillRedactionTable(ctx, dbms.Db, t, &result, logger); err != nil {
			return result, err
		}
	}
	logger.Info("audit redaction backfill complete", "scanned", result.Scanned,
		"rechecked", result.Rechecked, "redacted", result.Redacted, "changed", result.Changed)
	return result, nil
}

// tryRedactionBackfillLock takes a session advisory lock on a dedicated
// connection without waiting (the pattern of slo/execute_lock.go): a run can
// outlast any transaction worth holding open, and a dead pod's connection
// closes and releases the lock.
func tryRedactionBackfillLock(ctx context.Context, db *sqlx.DB) (unlock func(), ok bool, err error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("audit redaction backfill: lock connection: %w", err)
	}
	var got bool
	if err := conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock(hashtext($1))`, redactionBackfillLockKey).Scan(&got); err != nil {
		_ = conn.Close()
		return nil, false, fmt.Errorf("audit redaction backfill: lock: %w", err)
	}
	if !got {
		_ = conn.Close()
		return nil, false, nil
	}
	return func() {
		if _, err := conn.ExecContext(context.Background(), `SELECT pg_advisory_unlock(hashtext($1))`, redactionBackfillLockKey); err != nil {
			slog.Error("audit redaction backfill: failed to release the lock; closing its connection releases it", "error", err)
		}
		_ = conn.Close()
	}, true, nil
}

// redactionStatements are the SQL a table's run uses. Table and column names
// come from redactionTables, never from input.
type redactionStatements struct {
	afterCursor string // the next keyset batch
	byIDs       string // the rows of a list of ids
	sinceStart  string // ids of rows written since the job started, minus the margin
	update      string
}

func newRedactionStatements(t redactionTable) redactionStatements {
	// Update parameters: the new values ($1..$n), the id ($n+1), the md5 of
	// each value read ($n+2..$2n+1) and whether each column changed
	// ($2n+2..$3n+1). Only changed columns are written, so a NULL read as ''
	// stays NULL.
	n := len(t.columns)
	selectCols := make([]string, n)
	setCols := make([]string, n)
	guards := make([]string, n)
	for i, c := range t.columns {
		selectCols[i] = fmt.Sprintf("COALESCE(%s, '')", c)
		setCols[i] = fmt.Sprintf("%s = CASE WHEN $%d::boolean THEN $%d ELSE %s END", c, 2*n+2+i, i+1, c)
		guards[i] = fmt.Sprintf("md5(COALESCE(%s, '')) = $%d", c, n+2+i)
	}
	cols := strings.Join(selectCols, ", ")
	return redactionStatements{
		afterCursor: fmt.Sprintf(`SELECT id::text, %s FROM %s WHERE id > $1::uuid ORDER BY id LIMIT $2`, cols, t.table),
		byIDs:       fmt.Sprintf(`SELECT id::text, %s FROM %s WHERE id = ANY($1::uuid[]) ORDER BY id`, cols, t.table),
		sinceStart: fmt.Sprintf(`SELECT id::text FROM %s
			WHERE %s >= ((SELECT started_at FROM background_job_state WHERE job = $1) - $2 * interval '1 second') AT TIME ZONE 'UTC'
			ORDER BY id`, t.table, t.timeColumn),
		update: fmt.Sprintf(`UPDATE %s SET %s WHERE id = $%d::uuid AND %s`,
			t.table, strings.Join(setCols, ", "), n+1, strings.Join(guards, " AND ")),
	}
}

func backfillRedactionTable(ctx context.Context, db *sqlx.DB, t redactionTable, result *RedactionBackfillResult, logger *slog.Logger) error {
	if _, err := db.ExecContext(ctx,
		`INSERT INTO background_job_state (job, cursor) VALUES ($1, $2) ON CONFLICT (job) DO NOTHING`,
		t.job, redactionBackfillStart); err != nil {
		return fmt.Errorf("audit redaction backfill: %s: state: %w", t.table, err)
	}
	var cursor string
	var done bool
	if err := db.QueryRowContext(ctx,
		`SELECT cursor, done_at IS NOT NULL FROM background_job_state WHERE job = $1`, t.job).Scan(&cursor, &done); err != nil {
		return fmt.Errorf("audit redaction backfill: %s: state: %w", t.table, err)
	}
	if done {
		return nil
	}
	if cursor == "" {
		cursor = redactionBackfillStart
	}
	stmts := newRedactionStatements(t)

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		ids, values, err := readRedactionRows(ctx, db, stmts.afterCursor, len(t.columns), cursor, redactionBatchSize)
		if err != nil {
			return fmt.Errorf("audit redaction backfill: %s: read: %w", t.table, err)
		}
		redacted, changed, err := redactRows(ctx, db, t, stmts.update, ids, values)
		if err != nil {
			return err
		}
		result.Scanned += len(ids)
		result.Redacted += redacted
		result.Changed += changed
		if len(ids) > 0 {
			cursor = ids[len(ids)-1]
		}
		if err := saveRedactionProgress(ctx, db, t, cursor, len(ids), 0, redacted, changed); err != nil {
			return err
		}
		if len(ids) < redactionBatchSize {
			break
		}
		if err := pauseRedaction(ctx); err != nil {
			return err
		}
	}

	if err := catchUpRedaction(ctx, db, t, stmts, result); err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx,
		`UPDATE background_job_state SET done_at = now(), updated_at = now() WHERE job = $1`, t.job); err != nil {
		return fmt.Errorf("audit redaction backfill: %s: mark done: %w", t.table, err)
	}
	logger.Info("audit redaction backfill: table done", "table", t.table, "job", t.job)
	return nil
}

// catchUpRedaction rechecks every row written since the job first started
// (minus redactionCatchUpMargin) before the table is marked done. Ids are random
// uuids, so a row inserted during the run by a pod still on the old code, which
// stored it unredacted, can sort below the cursor and would otherwise never be
// read. Neither table has an index on its time column, so this is one
// sequential scan per table, once, when its keyset pass ends. A service that
// still writes unredacted rows after a table is done is not covered: delete
// the job's row in background_job_state to run it again.
func catchUpRedaction(ctx context.Context, db *sqlx.DB, t redactionTable, stmts redactionStatements, result *RedactionBackfillResult) error {
	ids, err := readRedactionIDs(ctx, db, stmts.sinceStart, t.job, int(redactionCatchUpMargin.Seconds()))
	if err != nil {
		return fmt.Errorf("audit redaction backfill: %s: catch-up: %w", t.table, err)
	}

	for start := 0; start < len(ids); start += redactionBatchSize {
		if start > 0 {
			if err := pauseRedaction(ctx); err != nil {
				return err
			}
		}
		chunk := ids[start:min(start+redactionBatchSize, len(ids))]
		got, values, err := readRedactionRows(ctx, db, stmts.byIDs, len(t.columns), pq.Array(chunk))
		if err != nil {
			return fmt.Errorf("audit redaction backfill: %s: catch-up read: %w", t.table, err)
		}
		redacted, changed, err := redactRows(ctx, db, t, stmts.update, got, values)
		if err != nil {
			return err
		}
		result.Rechecked += len(got)
		result.Redacted += redacted
		result.Changed += changed
		if err := saveRedactionProgress(ctx, db, t, "", 0, len(got), redacted, changed); err != nil {
			return err
		}
	}
	return nil
}

// redactRows applies the table's rules to rows already read and writes back
// the ones that change, each only while it still holds what was read.
func redactRows(ctx context.Context, db *sqlx.DB, t redactionTable, update string, ids []string, values [][]string) (redacted, changed int, err error) {
	n := len(t.columns)
	for i, id := range ids {
		read := values[i]
		next := make([]string, n)
		differs := false
		for j, v := range read {
			next[j] = t.redact(t.columns[j], v)
			differs = differs || next[j] != v
		}
		if !differs {
			continue
		}
		args := make([]any, 0, 3*n+1)
		for _, v := range next {
			args = append(args, v)
		}
		args = append(args, id)
		for _, v := range read {
			sum := md5.Sum([]byte(v)) //nolint:gosec // change detector
			args = append(args, hex.EncodeToString(sum[:]))
		}
		for j := range read {
			args = append(args, next[j] != read[j])
		}
		if redactionBeforeUpdate != nil {
			redactionBeforeUpdate(t.table, id)
		}
		res, err := db.ExecContext(ctx, update, args...)
		if err != nil {
			return redacted, changed, fmt.Errorf("audit redaction backfill: %s: update %s: %w", t.table, id, err)
		}
		if affected, _ := res.RowsAffected(); affected > 0 {
			redacted++
		} else {
			changed++
		}
	}
	return redacted, changed, nil
}

// saveRedactionProgress stores the cursor (unless empty) and adds to the
// job's counters.
func saveRedactionProgress(ctx context.Context, db *sqlx.DB, t redactionTable, cursor string, scanned, rechecked, redacted, changed int) error {
	if _, err := db.ExecContext(ctx, `
		UPDATE background_job_state
		   SET cursor = CASE WHEN $2 = '' THEN cursor ELSE $2 END,
		       stats = jsonb_build_object(
		           'scanned',   COALESCE((stats->>'scanned')::bigint, 0) + $3,
		           'rechecked', COALESCE((stats->>'rechecked')::bigint, 0) + $4,
		           'redacted',  COALESCE((stats->>'redacted')::bigint, 0) + $5,
		           'changed',   COALESCE((stats->>'changed')::bigint, 0) + $6),
		       updated_at = now()
		 WHERE job = $1`, t.job, cursor, scanned, rechecked, redacted, changed); err != nil {
		return fmt.Errorf("audit redaction backfill: %s: save progress: %w", t.table, err)
	}
	return nil
}

func pauseRedaction(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(redactionBatchPause):
		return nil
	}
}

// readRedactionIDs returns the ids a query selects, closing its rows before
// any row is updated.
func readRedactionIDs(ctx context.Context, db *sqlx.DB, query string, args ...any) ([]string, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func readRedactionRows(ctx context.Context, db *sqlx.DB, query string, ncols int, args ...any) ([]string, [][]string, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = rows.Close() }()
	var ids []string
	var values [][]string
	for rows.Next() {
		var id string
		vals := make([]string, ncols)
		dest := make([]any, 0, ncols+1)
		dest = append(dest, &id)
		for i := range vals {
			dest = append(dest, &vals[i])
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, nil, err
		}
		ids = append(ids, id)
		values = append(values, vals)
	}
	return ids, values, rows.Err()
}
