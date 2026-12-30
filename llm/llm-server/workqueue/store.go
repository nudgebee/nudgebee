package workqueue

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"

	"nudgebee/llm/common"
	"nudgebee/llm/config"
)

// heartbeatEvery is how often a slot refreshes its running row. A var so tests can
// shorten it.
var heartbeatEvery = 30 * time.Second

// staleAfter is how old a running row's heartbeat may be before the row is
// treated as belonging to a dead pod: three heartbeats, so one slow heartbeat
// write does not hand a live row to another slot.
const (
	staleAfter = 90 * time.Second
	// maxAge ends any waiting row older than this, claimed before or not, so rows left
	// by a rollback are never run days late.
	maxAge = 6 * time.Hour
	// maxAttempts bounds how often one row is put back after a failed or lost run.
	maxAttempts = 5
	// noFleetLimit is the tenant limit used when no pod has reported its slots yet.
	noFleetLimit = 1 << 30
)

// store holds the SQL for llm_work_queue.
type store struct {
	db *sqlx.DB
	// serviceName and localPrefix pick live pods out of nb_workers.
	serviceName string
	localPrefix string
	heartbeat   time.Duration

	multiTenantMu sync.Mutex
	multiTenantAt time.Time
	multiTenant   bool
}

var (
	storeOnce sync.Once
	theStore  *store
	storeErr  error
)

func getStore() (*store, error) {
	storeOnce.Do(func() {
		dbm, err := common.GetDatabaseManager(common.Metastore)
		if err != nil {
			storeErr = fmt.Errorf("workqueue: database: %w", err)
			return
		}
		theStore = newStore(dbm.Db)
	})
	return theStore, storeErr
}

func newStore(db *sqlx.DB) *store {
	return &store{
		db:          db,
		serviceName: config.SERVICE_NAME,
		localPrefix: config.LocalWorkerNamePrefix,
		heartbeat:   time.Duration(max(config.Config.ServerHeartBeatTimeoutSecond, 1)) * time.Second,
	}
}

func (s *store) insert(ctx context.Context, src SourceType, n NewItem, deadline time.Duration) error {
	request := n.Request
	if len(request) == 0 {
		request = nil
	} else if !json.Valid(request) {
		return errors.New("workqueue: request is not valid JSON")
	}
	res, err := s.db.ExecContext(ctx, `INSERT INTO llm_work_queue
		(id, source, lane, priority, newest_first, tenant_id, account_id, user_id, ref_type, ref_id, request, dedup_key, deadline_at)
		VALUES ($1, $2, $3, $4, $5, $6::uuid, $7::uuid, NULLIF($8, '')::uuid, $9, $10, $11::jsonb, NULLIF($12, ''),
			CASE WHEN $13::double precision > 0 THEN now() + make_interval(secs => $13::double precision) END)
		ON CONFLICT (dedup_key) WHERE dedup_key IS NOT NULL DO NOTHING`,
		uuid.NewString(), src.Name, src.Lane, src.Priority, src.NewestFirst, n.TenantID, n.AccountID, n.UserID,
		n.RefType, n.RefID, nullableJSON(request), n.DedupKey, deadline.Seconds())
	if err != nil {
		return fmt.Errorf("workqueue: insert: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrAlreadyQueued
	}
	return nil
}

func nullableJSON(b []byte) any {
	if b == nil {
		return nil
	}
	return string(b)
}

// isMultiTenant reports whether more than one tenant exists. The slot kept free
// for other tenants only applies then. Cached for a minute.
func (s *store) isMultiTenant(ctx context.Context) bool {
	s.multiTenantMu.Lock()
	if time.Since(s.multiTenantAt) < time.Minute {
		multi := s.multiTenant
		s.multiTenantMu.Unlock()
		return multi
	}
	s.multiTenantMu.Unlock()
	// The query runs without the lock, so a slow database never holds up other slots.
	var multi bool
	if err := s.db.GetContext(ctx, &multi, `SELECT count(*) > 1 FROM (SELECT 1 FROM tenant LIMIT 2) t`); err != nil {
		// Unknown: keep the safer answer for fairness, a kept slot.
		return true
	}
	s.multiTenantMu.Lock()
	s.multiTenant, s.multiTenantAt = multi, time.Now()
	s.multiTenantMu.Unlock()
	return multi
}

// laneCapacity sums the slots that live llm-server pods report for a lane.
func (s *store) laneCapacity(ctx context.Context, tx *sqlx.Tx, lane string) (int, error) {
	var capacity int
	err := tx.GetContext(ctx, &capacity, `SELECT COALESCE(SUM((work_slots->>$1)::int), 0)
		FROM nb_workers
		WHERE worker_type = $2
		  AND updated_at > timezone('utc', now()) - make_interval(secs => $3::double precision)
		  AND worker_name NOT LIKE $4
		  AND work_slots->>$1 IS NOT NULL`, lane, s.serviceName, s.heartbeat.Seconds(), s.localPrefix+"%")
	return capacity, err
}

// tenantLimit is how many rows of a lane one tenant may run: every slot but the
// reserve, when the install has more than one tenant.
func tenantLimit(capacity, reserve int, multiTenant bool) int {
	if capacity <= 0 {
		return noFleetLimit
	}
	if !multiTenant {
		reserve = 0
	}
	return max(capacity-reserve, 1)
}

// claimSQL picks the next waiting row of a lane: highest source priority, then the
// tenant with the fewest running, then the account with the fewest running, then the
// row's own order. Tenants at their limit are skipped. $4 maps tenant id to a
// per-tenant limit that replaces $3.
const claimSQL = `WITH running AS (
		SELECT tenant_id, account_id, count(*) AS n
		FROM llm_work_queue
		WHERE lane = $1 AND status = 'running'
		GROUP BY tenant_id, account_id
	), tenants AS (
		SELECT tenant_id, sum(n) AS n FROM running GROUP BY tenant_id
	)
	SELECT q.id
	FROM llm_work_queue q
	LEFT JOIN tenants t ON t.tenant_id = q.tenant_id
	LEFT JOIN running r ON r.tenant_id = q.tenant_id AND r.account_id = q.account_id
	WHERE q.lane = $1
	  AND q.status = 'waiting'
	  AND q.not_before <= now()
	  AND q.source = ANY($2)
	  AND COALESCE(t.n, 0) < COALESCE((($4::jsonb) ->> (q.tenant_id::text))::int, $3)
	  -- A row that never started is not taken past its deadline; maintenance ends it.
	  AND (q.deadline_at IS NULL OR q.deadline_at > now() OR q.claimed_at IS NOT NULL)
	ORDER BY q.priority,
	         COALESCE(t.n, 0),
	         COALESCE(r.n, 0),
	         -- Inside a tenant and account, a row that started before (a redelivery
	         -- after a lost pod, or a retry) goes first, so newest-first ordering can
	         -- never leave it waiting. It comes after the tenant terms, so a bursting
	         -- tenant's retries never take a slot ahead of a quieter tenant's alert.
	         (q.claimed_at IS NULL),
	         CASE WHEN q.newest_first THEN q.enqueued_at END DESC NULLS LAST,
	         q.enqueued_at
	LIMIT 1
	FOR UPDATE OF q SKIP LOCKED`

// claim takes the next row of a lane for this worker, or returns nil when there is
// none it may take. Claims of one lane are serialised across pods by an advisory
// lock, so per-tenant limits hold exactly.
func (s *store) claim(ctx context.Context, lane, worker string, sources []string, reserve int, overrides map[string]int) (*Item, error) {
	if len(sources) == 0 {
		return nil, nil
	}
	multi := s.isMultiTenant(ctx)
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("workqueue: begin claim: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	// A claim that can't get the lock within 5 s gives up until the next poll.
	if _, err := tx.ExecContext(ctx, `SET LOCAL lock_timeout = '5s'`); err != nil {
		return nil, fmt.Errorf("workqueue: claim lock timeout: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext('llm_work_claim:' || $1))`, lane); err != nil {
		return nil, fmt.Errorf("workqueue: claim lock: %w", err)
	}
	capacity, err := s.laneCapacity(ctx, tx, lane)
	if err != nil {
		return nil, fmt.Errorf("workqueue: lane capacity: %w", err)
	}
	limits, err := json.Marshal(overrides)
	if err != nil {
		return nil, err
	}
	var id string
	err = tx.GetContext(ctx, &id, claimSQL, lane, pq.Array(sources), tenantLimit(capacity, reserve, multi), string(limits))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("workqueue: pick: %w", err)
	}
	var item Item
	if err := tx.GetContext(ctx, &item, `UPDATE llm_work_queue
		SET status = 'running', claimed_by = $2, claimed_at = now(), heartbeat_at = now()
		WHERE id = $1 RETURNING *`, id, worker); err != nil {
		return nil, fmt.Errorf("workqueue: mark running: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("workqueue: commit claim: %w", err)
	}
	return &item, nil
}

// hasRows reports whether a lane has any row. An error counts as no rows: the
// table is missing until the migration runs, and then there is nothing to finish.
func (s *store) hasRows(ctx context.Context, lane string) bool {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var exists bool
	if err := s.db.GetContext(ctx, &exists, `SELECT EXISTS (SELECT 1 FROM llm_work_queue WHERE lane = $1)`, lane); err != nil {
		return false
	}
	return exists
}

func (s *store) touch(ctx context.Context, id, worker string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE llm_work_queue SET heartbeat_at = now()
		WHERE id = $1 AND claimed_by = $2 AND status = 'running'`, id, worker)
	return err
}

// finish deletes a finished row, retrying a few times: a row left running would be
// handed to another slot and run again.
func (s *store) finish(ctx context.Context, id, worker string) error {
	var err error
	for attempt := range 3 {
		if attempt > 0 {
			time.Sleep(time.Duration(attempt) * time.Second)
		}
		if _, err = s.db.ExecContext(ctx, `DELETE FROM llm_work_queue WHERE id = $1 AND claimed_by = $2`, id, worker); err == nil {
			return nil
		}
	}
	return err
}

// retryResult says what retry did with a row.
type retryResult int

const (
	// retryKept: the row waits again.
	retryKept retryResult = iota
	// retryGaveUp: the row used its attempts. It is still this worker's and still
	// running; the caller publishes the failure and then deletes it.
	retryGaveUp
	// retryNotOwned: the row is no longer this worker's (maintenance put it back
	// after missed heartbeats and another slot owns it now), so nothing was done.
	retryNotOwned
)

// retry puts a claimed row back to waiting after delay, or reports that it used its
// attempts.
func (s *store) retry(ctx context.Context, id, worker string, delay time.Duration) (retryResult, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE llm_work_queue
		SET status = 'waiting', claimed_by = NULL, heartbeat_at = NULL, attempts = attempts + 1,
		    not_before = now() + make_interval(secs => $3::double precision)
		WHERE id = $1 AND claimed_by = $2 AND attempts + 1 < $4`, id, worker, delay.Seconds(), maxAttempts)
	if err != nil {
		return retryKept, err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		return retryKept, nil
	}
	var owned bool
	if err := s.db.GetContext(ctx, &owned, `SELECT EXISTS (SELECT 1 FROM llm_work_queue WHERE id = $1 AND claimed_by = $2)`, id, worker); err != nil {
		return retryKept, err
	}
	if owned {
		return retryGaveUp, nil
	}
	return retryNotOwned, nil
}

// reapStale puts running rows whose pod stopped heartbeating back to waiting, the
// way RabbitMQ redelivers an unacked message, and returns their source types. Rows
// that have used their attempts stay for endGaveUp.
func (s *store) reapStale(ctx context.Context) ([]string, error) {
	var sources []string
	err := s.db.SelectContext(ctx, &sources, `UPDATE llm_work_queue
		SET status = 'waiting', claimed_by = NULL, heartbeat_at = NULL, attempts = attempts + 1, not_before = now()
		WHERE id IN (
			SELECT id FROM llm_work_queue
			WHERE status = 'running' AND heartbeat_at < now() - make_interval(secs => $1::double precision)
			  AND attempts + 1 < $2
			FOR UPDATE SKIP LOCKED)
		RETURNING source`, staleAfter.Seconds(), maxAttempts)
	return sources, err
}

// expiredSQL selects waiting rows that are past their deadline and never started,
// plus any waiting row older than maxAge. A row that started before (a redelivery
// or a retry) has work today's recovery owns, so its deadline no longer applies.
const expiredSQL = `SELECT * FROM llm_work_queue
	WHERE status = 'waiting'
	  AND ((deadline_at IS NOT NULL AND deadline_at < now() AND claimed_at IS NULL)
	       OR enqueued_at < now() - make_interval(secs => $2::double precision))
	ORDER BY enqueued_at
	LIMIT $1
	FOR UPDATE SKIP LOCKED`

// gaveUpSQL selects running rows of dead pods that have used their attempts.
const gaveUpSQL = `SELECT * FROM llm_work_queue
	WHERE status = 'running'
	  AND heartbeat_at < now() - make_interval(secs => $2::double precision)
	  AND attempts + 1 >= $3
	ORDER BY enqueued_at
	LIMIT $1
	FOR UPDATE SKIP LOCKED`

// endRows locks up to limit rows matching query, calls end for each, and deletes
// only the rows whose end succeeded, in one transaction. A row whose callers could
// not be told (the broker was down, the pod died) is kept and tried again on the
// next tick, so nothing is dropped without its completion going out.
//
// A publish that went out before a failed commit is sent again next tick, so callers
// see these at least once; a repeated FAILED for a workflow token is ignored by the
// workflow side, and api-server drops the status a late or given-up row sends.
func (s *store) endRows(ctx context.Context, query string, args []any, end func(Item) error) (ended []Item, failed int, err error) {
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = tx.Rollback() }()
	var items []Item
	if err := tx.SelectContext(ctx, &items, query, args...); err != nil {
		return nil, 0, err
	}
	var done []Item
	var ids []string
	for _, item := range items {
		if endErr := end(item); endErr != nil {
			failed++
			continue
		}
		done = append(done, item)
		ids = append(ids, item.ID)
	}
	if len(ids) > 0 {
		if _, err := tx.ExecContext(ctx, `DELETE FROM llm_work_queue WHERE id = ANY($1::uuid[])`, pq.Array(ids)); err != nil {
			return nil, failed, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, failed, err
	}
	return done, failed, nil
}

func (s *store) endExpired(ctx context.Context, limit int, end func(Item) error) ([]Item, int, error) {
	return s.endRows(ctx, expiredSQL, []any{limit, maxAge.Seconds()}, end)
}

func (s *store) endGaveUp(ctx context.Context, limit int, end func(Item) error) ([]Item, int, error) {
	return s.endRows(ctx, gaveUpSQL, []any{limit, staleAfter.Seconds(), maxAttempts}, end)
}

func (s *store) stats(ctx context.Context) ([]common.WorkQueueStat, error) {
	var rows []struct {
		Lane   string `db:"lane"`
		Source string `db:"source"`
		Status string `db:"status"`
		Count  int64  `db:"n"`
	}
	if err := s.db.SelectContext(ctx, &rows, `SELECT lane, source, status, count(*) AS n
		FROM llm_work_queue GROUP BY lane, source, status`); err != nil {
		return nil, err
	}
	// Every registered source reports both statuses, zero included, so "empty" and
	// "maintenance stopped reporting" look different.
	counts := map[[3]string]int64{}
	for _, lane := range lanes() {
		for _, source := range sourcesInLane(lane) {
			counts[[3]string{lane, source, "waiting"}] = 0
			counts[[3]string{lane, source, "running"}] = 0
		}
	}
	for _, r := range rows {
		counts[[3]string{r.Lane, r.Source, r.Status}] = r.Count
	}
	out := make([]common.WorkQueueStat, 0, len(counts))
	for k, n := range counts {
		out = append(out, common.WorkQueueStat{Lane: k[0], Source: k[1], Status: k[2], Count: n})
	}
	return out, nil
}

// reportSlots writes this pod's slots per lane into its nb_workers row. It is a
// separate statement from the heartbeat, so a missing column never breaks it.
func (s *store) reportSlots(ctx context.Context, worker string, slots map[string]int) error {
	b, err := json.Marshal(slots)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `UPDATE nb_workers SET work_slots = $3::jsonb
		WHERE worker_type = $1 AND worker_name = $2`, s.serviceName, worker, string(b))
	return err
}
