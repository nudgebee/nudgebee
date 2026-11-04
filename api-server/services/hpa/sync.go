// Package hpa keeps each workload's HorizontalPodAutoscaler spec on its
// k8s_workloads row, so rightsizing and apply paths can tell an autoscaled
// workload from one with no HPA without asking the cluster.
//
// Readers never interpret hpa on its own: fn_k8s_workload_hpa_status combines it
// with the sync state on the account's agent row into unknown, present or absent.
package hpa

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"nudgebee/services/internal/database"
	"nudgebee/services/relay"
	"nudgebee/services/security"

	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"
	"golang.org/x/sync/errgroup"
)

const (
	// SyncDeadline bounds one hourly run across all accounts.
	SyncDeadline = 30 * time.Minute

	syncParallelism     = 4
	relayTimeoutSeconds = 60

	// syncLockKey names the Postgres advisory lock that keeps runs from overlapping.
	// The rpc-cron call can land on any api-server pod, so a mutex would not do.
	syncLockKey = "k8s_hpa_sync"
)

// account is one cluster to sync, with the sync state its last run left behind.
// That state decides whether this run's outcome is news worth logging.
type account struct {
	AccountId         string `db:"cloud_account_id"`
	TenantId          string `db:"tenant"`
	Supported         string `db:"hpa_supported"`
	UnsupportedReason string `db:"hpa_unsupported_reason"`
	SyncError         string `db:"hpa_sync_error"`
}

// fetchFunc lists an account's HPAs. It is a parameter so the sync can be tested
// without a relay.
type fetchFunc func(ctx context.Context, accountId string) (map[string]any, error)

// Sync refreshes the stored HPAs of every eligible K8s account, or of accountIds
// when given. A run that finds another one in progress exits without doing anything.
func Sync(ctx *security.RequestContext, accountIds []string) error {
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return err
	}
	unlock, ok, err := trySyncLock(ctx.GetContext(), dbms.Db)
	if err != nil {
		return err
	}
	if !ok {
		ctx.GetLogger().Info("hpa sync: another run holds the lock, exiting")
		return nil
	}
	defer unlock()

	accounts, err := listAccounts(ctx.GetContext(), dbms.Db, accountIds)
	if err != nil {
		return fmt.Errorf("hpa sync: list accounts: %w", err)
	}
	syncAccounts(ctx.GetContext(), ctx.GetLogger(), dbms.Db, accounts, fetchHPAs)
	return nil
}

// trySyncLock takes the run lock without waiting. It is a session-level lock on one
// dedicated connection rather than a transaction-scoped one, because a run must not
// hold a transaction open for its whole length; if the pod dies, the connection
// closes and Postgres releases the lock. ok is false when another run holds it.
func trySyncLock(ctx context.Context, db *sqlx.DB) (unlock func(), ok bool, err error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("hpa sync: lock: get connection: %w", err)
	}
	var got bool
	if err := conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock(hashtext($1))`, syncLockKey).Scan(&got); err != nil {
		_ = conn.Close()
		return nil, false, fmt.Errorf("hpa sync: lock: %w", err)
	}
	if !got {
		_ = conn.Close()
		return nil, false, nil
	}
	return func() {
		if _, err := conn.ExecContext(context.Background(), `SELECT pg_advisory_unlock(hashtext($1))`, syncLockKey); err != nil {
			slog.Error("hpa sync: failed to release the lock; closing its connection releases it", "error", err)
		}
		_ = conn.Close()
	}, true, nil
}

// listAccounts returns K8s accounts whose in-cluster agent was alive within a day.
// last_connected_at alone cannot say that: it is when the session started, so a
// session up for more than a day would drop out and its rows would all read
// unknown. relayLastSeenAt moves every 10 minutes for a live session.
func listAccounts(ctx context.Context, db *sqlx.DB, accountIds []string) ([]account, error) {
	var accounts []account
	err := db.SelectContext(ctx, &accounts, `
		SELECT ca.id::varchar AS cloud_account_id,
		       ca.tenant::varchar AS tenant,
		       COALESCE(a.connection_status->>'hpa_supported', '') AS hpa_supported,
		       COALESCE(a.connection_status->>'hpa_unsupported_reason', '') AS hpa_unsupported_reason,
		       COALESCE(a.connection_status->>'hpa_sync_error', '') AS hpa_sync_error
		FROM cloud_accounts ca
		INNER JOIN agent a ON ca.id = a.cloud_account_id AND a.type = 'k8s'
		WHERE ca.cloud_provider = 'K8s'
		  AND ca.status = 'active'
		  AND a.status = 'CONNECTED'
		  AND GREATEST(a.last_connected_at::timestamptz, (a.connection_status->>'relayLastSeenAt')::timestamptz) > now() - interval '1 DAY'
		  AND (COALESCE(cardinality($1::uuid[]), 0) = 0 OR ca.id = ANY($1::uuid[]))`,
		pq.Array(accountIds))
	return accounts, err
}

func syncAccounts(ctx context.Context, logger *slog.Logger, db *sqlx.DB, accounts []account, fetch fetchFunc) {
	t0 := time.Now()
	var synced, unsupported, failed atomic.Int64
	var g errgroup.Group
	g.SetLimit(syncParallelism)
	for _, acc := range accounts {
		if ctx.Err() != nil {
			break
		}
		g.Go(func() error {
			switch err := syncAccount(ctx, logger.With("account_id", acc.AccountId, "tenant_id", acc.TenantId), db, acc, fetch); {
			case err == nil:
				synced.Add(1)
			case errors.As(err, new(*unsupportedError)):
				unsupported.Add(1)
			default:
				failed.Add(1)
			}
			return nil
		})
	}
	_ = g.Wait()
	logger.Info("hpa sync: done", "accounts", len(accounts), "synced", synced.Load(), "unsupported", unsupported.Load(),
		"failed", failed.Load(), "duration", time.Since(t0), "deadline_error", ctx.Err())
}

// syncAccount runs one account and records how it went on the agent row.
func syncAccount(ctx context.Context, logger *slog.Logger, db *sqlx.DB, acc account, fetch fetchFunc) error {
	err := refreshAccount(ctx, logger, db, acc, fetch)
	if ctx.Err() != nil {
		// The run's deadline, not the account, ended this. The account's rows go stale
		// and read unknown; its sync state says nothing new.
		return ctx.Err()
	}

	var unsupported *unsupportedError
	switch {
	case err == nil:
		if acc.Supported == "false" || acc.SyncError != "" {
			logger.Info("hpa sync: account recovered")
		}
		return nil
	case errors.As(err, &unsupported):
		if acc.Supported != "false" || acc.UnsupportedReason != unsupported.reason {
			logger.Warn("hpa sync: account cannot report HPAs", "reason", unsupported.reason, "error", unsupported.message)
		}
		if stampErr := stampAgent(ctx, db, acc.AccountId, map[string]any{
			"hpa_supported":          false,
			"hpa_unsupported_reason": unsupported.reason,
			"hpa_sync_error":         nil,
		}); stampErr != nil {
			logger.Error("hpa sync: failed to record unsupported state", "error", stampErr)
		}
		return err
	default:
		if acc.SyncError != err.Error() {
			logger.Warn("hpa sync: account failed", "error", err)
		}
		if stampErr := stampAgent(ctx, db, acc.AccountId, map[string]any{"hpa_sync_error": err.Error()}); stampErr != nil {
			logger.Error("hpa sync: failed to record sync error", "error", stampErr)
		}
		return err
	}
}

// refreshAccount reads the cluster's HPAs and writes them in one transaction. The
// snapshot time comes from the database because readers compare it with created_at,
// and it is taken before the read so that a row inserted while the read is in flight
// counts as newer than the snapshot and reads unknown, not absent.
func refreshAccount(ctx context.Context, logger *slog.Logger, db *sqlx.DB, acc account, fetch fetchFunc) error {
	var snapshotAt time.Time
	if err := db.GetContext(ctx, &snapshotAt, `SELECT now()`); err != nil {
		return fmt.Errorf("read database time: %w", err)
	}

	response, fetchErr := fetch(ctx, acc.AccountId)
	// A failed call can still carry the agent's reply, which says more than the error.
	hpas, err := parseResponse(response)
	if fetchErr != nil {
		var unsupported *unsupportedError
		if errors.As(err, &unsupported) {
			return err
		}
		return fetchErr
	}
	if err != nil {
		return err
	}

	targets, conflicts := byTarget(hpas)
	for _, c := range conflicts {
		logger.Info("hpa sync: workload has more than one HPA, keeping the first by name",
			"namespace", c.Namespace, "kind", c.Kind, "name", c.Name, "kept", c.Kept, "ignored", c.Ignored)
	}
	return writeSnapshot(ctx, logger, db, acc, snapshotAt, targets)
}

func writeSnapshot(ctx context.Context, logger *slog.Logger, db *sqlx.DB, acc account, snapshotAt time.Time, targets []workloadHPA) error {
	payload, err := json.Marshal(targets)
	if err != nil {
		return fmt.Errorf("encode HPAs: %w", err)
	}

	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer database.LogRollback(tx, logger)

	if _, err := tx.ExecContext(ctx, `
		UPDATE k8s_workloads w
		SET hpa = t.hpa
		FROM jsonb_to_recordset($3::jsonb) AS t(namespace text, kind text, name text, hpa jsonb)
		WHERE w.tenant_id = $1 AND w.cloud_account_id = $2
		  AND w.namespace = t.namespace AND w.kind = t.kind AND w.name = t.name
		  AND w.hpa IS DISTINCT FROM t.hpa`,
		acc.TenantId, acc.AccountId, payload); err != nil {
		return fmt.Errorf("set hpa: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE k8s_workloads w
		SET hpa = NULL
		WHERE w.tenant_id = $1 AND w.cloud_account_id = $2 AND w.hpa IS NOT NULL
		  AND NOT EXISTS (
		      SELECT 1 FROM jsonb_to_recordset($3::jsonb) AS t(namespace text, kind text, name text)
		      WHERE w.namespace = t.namespace AND w.kind = t.kind AND w.name = t.name)`,
		acc.TenantId, acc.AccountId, payload); err != nil {
		return fmt.Errorf("clear hpa: %w", err)
	}
	if err := stampAgent(ctx, tx, acc.AccountId, map[string]any{
		"hpa_synced_at":          snapshotAt,
		"hpa_sync_error":         nil,
		"hpa_supported":          true,
		"hpa_unsupported_reason": nil,
	}); err != nil {
		return fmt.Errorf("stamp agent: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// stampAgent merges fields into connection_status on the account's k8s agent row.
// Other services own the rest of that column, so it is never replaced. A key that
// no longer applies is set to JSON null, which ->> reads as NULL.
func stampAgent(ctx context.Context, db sqlx.ExecerContext, accountId string, fields map[string]any) error {
	payload, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `
		UPDATE agent
		SET connection_status = COALESCE(connection_status, '{}'::jsonb) || $2::jsonb
		WHERE cloud_account_id = $1 AND type = 'k8s'`,
		accountId, payload)
	return err
}

func fetchHPAs(ctx context.Context, accountId string) (map[string]any, error) {
	return relay.ExecuteContext(ctx, relay.RelayExecuteRequest{
		Body: relay.ActionExecuteBody{
			AccountID:  accountId,
			ActionName: "get_resource",
			ActionParams: map[string]any{
				"group":          "autoscaling",
				"version":        "v2",
				"resource_type":  "horizontalpodautoscalers",
				"all_namespaces": true,
			},
			Origin: "services-server",
		},
		NoSinks:        true,
		Cache:          false,
		TimeoutSeconds: relayTimeoutSeconds,
		MaxAttempts:    1,
	})
}
