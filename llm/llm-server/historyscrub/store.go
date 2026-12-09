package historyscrub

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"

	"nudgebee/llm/common"
)

// sqlStore reads and writes Postgres. Table and column names come only from
// the targets list, never from input.
type sqlStore struct {
	dbms *common.DatabaseManager
}

func (s *sqlStore) Columns(ctx context.Context, table string, want []string) (map[string]string, error) {
	rows, err := s.dbms.Db.QueryContext(ctx, `SELECT column_name, data_type FROM information_schema.columns
		WHERE table_schema = 'public' AND table_name = $1`, table)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	wanted := map[string]bool{}
	for _, c := range want {
		wanted[c] = true
	}
	types := map[string]string{}
	for rows.Next() {
		var name, dataType string
		if err := rows.Scan(&name, &dataType); err != nil {
			return nil, err
		}
		if wanted[name] {
			types[name] = dataType
		}
	}
	return types, rows.Err()
}

func (s *sqlStore) Progress(ctx context.Context, name string) (string, bool, Stats, error) {
	var last sql.NullString
	var done bool
	var raw sql.NullString
	err := s.dbms.Db.QueryRowContext(ctx, `SELECT last_id, completed_at IS NOT NULL, stats::text
		FROM data_backfill_runs WHERE name = $1`, name).Scan(&last, &done, &raw)
	if err == sql.ErrNoRows {
		return "", false, Stats{}, nil
	}
	if err != nil {
		return "", false, Stats{}, err
	}
	var stats Stats
	if raw.Valid && raw.String != "" {
		if err := json.Unmarshal([]byte(raw.String), &stats); err != nil {
			return "", false, Stats{}, fmt.Errorf("decode stats: %w", err)
		}
	}
	return last.String, done, stats, nil
}

// SaveProgress never moves the cursor back or clears a finished pass, should
// two leaders overlap during a handoff (docs/data-backfills.md). The cursor is
// a uuid, so text order is key order. Stats follow the same rule: a writer
// behind the saved cursor, or one writing to a finished pass, does not replace
// them.
func (s *sqlStore) SaveProgress(ctx context.Context, name, lastID string, done bool, stats Stats) error {
	raw, err := json.Marshal(stats)
	if err != nil {
		return err
	}
	_, err = s.dbms.Db.ExecContext(ctx, `INSERT INTO data_backfill_runs (name, last_id, completed_at, stats, updated_at)
		VALUES ($1, $2, CASE WHEN $3 THEN now() END, $4::jsonb, now())
		ON CONFLICT (name) DO UPDATE SET last_id = greatest(data_backfill_runs.last_id, EXCLUDED.last_id),
			completed_at = coalesce(data_backfill_runs.completed_at, EXCLUDED.completed_at),
			stats = CASE WHEN data_backfill_runs.completed_at IS NULL
				AND EXCLUDED.last_id >= coalesce(data_backfill_runs.last_id, '')
				THEN EXCLUDED.stats ELSE data_backfill_runs.stats END,
			updated_at = now()`, name, lastID, done, string(raw))
	return err
}

// Batch reads up to limit rows after the cursor, cut short once their stored
// size passes maxBytes. A first query reads only ids and sizes
// (pg_column_size does not detoast); the second reads the rows up to the last
// id taken.
func (s *sqlStore) Batch(ctx context.Context, t target, columns []string, after string, limit int, maxBytes int64) ([]row, error) {
	sizeQuery := sizesSQL(t, columns)
	ids, bytes, err := s.sizes(ctx, sizeQuery, after, limit)
	if err != nil {
		return nil, err
	}
	n := takeWithinBytes(bytes, maxBytes)
	if n == 0 {
		return nil, nil
	}
	return s.rows(ctx, t, columns, after, ids[n-1])
}

// sizesSQL reads the ids and stored sizes of the next rows that have text.
// The id is selected under another name: an output column named "id" would
// make ORDER BY id sort by its text, and Postgres would then scan and sort the
// whole rest of the table for every batch instead of walking the primary key.
func sizesSQL(t target, columns []string) string {
	sizes := make([]string, len(columns))
	for i, c := range columns {
		sizes[i] = fmt.Sprintf(`COALESCE(pg_column_size(%q), 0)`, c)
	}
	return fmt.Sprintf(`SELECT id::text AS row_id, (%s)::bigint FROM public.%q WHERE id > $1::uuid AND %s ORDER BY id LIMIT $2`,
		strings.Join(sizes, " + "), t.table, anyNotNull(columns))
}

func (s *sqlStore) sizes(ctx context.Context, query, after string, limit int) ([]string, []int64, error) {
	rows, err := s.dbms.Db.QueryContext(ctx, query, after, limit)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = rows.Close() }()
	var ids []string
	var bytes []int64
	for rows.Next() {
		var id string
		var n int64
		if err := rows.Scan(&id, &n); err != nil {
			return nil, nil, err
		}
		ids = append(ids, id)
		bytes = append(bytes, n)
	}
	return ids, bytes, rows.Err()
}

// anyNotNull matches rows with text in at least one of columns. Rows with none
// have nothing to mask; skipping them in the query keeps the job from paging
// through them (on dev, 99% of llm_conversation_token_usage rows).
func anyNotNull(columns []string) string {
	conds := make([]string, len(columns))
	for i, c := range columns {
		conds[i] = fmt.Sprintf(`%q IS NOT NULL`, c)
	}
	return "(" + strings.Join(conds, " OR ") + ")"
}

// takeWithinBytes is how many leading rows fit in maxBytes, at least one.
func takeWithinBytes(sizes []int64, maxBytes int64) int {
	var total int64
	for i, n := range sizes {
		total += n
		if i > 0 && total > maxBytes {
			return i
		}
	}
	return len(sizes)
}

// rowsSQL reads the rows between two ids that have text (see sizesSQL for the
// row_id alias).
func rowsSQL(t target, columns []string) string {
	scope, status, stale, kind := "''", "''", "false", "''"
	if t.scope != "" {
		scope = fmt.Sprintf(`COALESCE(%q::text, '')`, t.scope)
	}
	if len(t.unfinished) > 0 {
		status = `COALESCE(status::text, '')`
		stale = fmt.Sprintf(`COALESCE(COALESCE(updated_at, created_at) < now() - interval '%d hours', false)`, int(staleAfter.Hours()))
	}
	if t.kindColumn != "" {
		kind = fmt.Sprintf(`COALESCE(%q::text, '')`, t.kindColumn)
	}
	selects := []string{"id::text AS row_id", scope, status, stale, kind}
	for _, c := range columns {
		selects = append(selects, fmt.Sprintf(`%q::text`, c))
	}
	return fmt.Sprintf(`SELECT %s FROM public.%q WHERE id > $1::uuid AND id <= $2::uuid AND %s ORDER BY id`,
		strings.Join(selects, ", "), t.table, anyNotNull(columns))
}

func (s *sqlStore) rows(ctx context.Context, t target, columns []string, after, through string) ([]row, error) {
	query := rowsSQL(t, columns)
	rows, err := s.dbms.Db.QueryContext(ctx, query, after, through)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []row
	for rows.Next() {
		r := row{values: map[string]string{}}
		vals := make([]sql.NullString, len(columns))
		dest := []any{&r.id, &r.scope, &r.status, &r.stale, &r.kind}
		for i := range vals {
			dest = append(dest, &vals[i])
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		for i, c := range columns {
			if vals[i].Valid {
				r.values[c] = vals[i].String
			}
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *sqlStore) Update(ctx context.Context, t target, id string, changes []change, types map[string]string) (bool, error) {
	query, args := updateSQL(t, id, changes, types)
	res, err := s.dbms.Db.ExecContext(ctx, query, args...)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// updateSQL rewrites each changed column only while it still holds the value
// that was read, so a write that landed in between is never overwritten.
func updateSQL(t target, id string, changes []change, types map[string]string) (string, []any) {
	args := []any{id}
	var sets, guards []string
	for _, c := range changes {
		args = append(args, c.new, c.old)
		sets = append(sets, fmt.Sprintf(`%q = $%d::%s`, c.column, len(args)-1, types[c.column]))
		guards = append(guards, fmt.Sprintf(`%q::text = $%d`, c.column, len(args)))
	}
	if _, ok := types["updated_at"]; ok && t.toolCalls {
		sets = append(sets, "updated_at = now()")
	}
	return fmt.Sprintf(`UPDATE public.%q SET %s WHERE id = $1::uuid AND %s`,
		t.table, strings.Join(sets, ", "), strings.Join(guards, " AND ")), args
}
