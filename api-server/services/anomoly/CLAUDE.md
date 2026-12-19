# Anomaly Detection Subsystem

> Cross-service feature. This package (`api-server/services/anomoly` — note the misspelled directory
> name, kept for historical reasons) is the **orchestration core**, but the feature spans
> `api-server`, `ml-k8s-server` (Python ML), the Next.js `app`, and `llm-server`. Read this before
> touching anomaly code anywhere.

There are **two distinct anomaly subsystems** sharing one `anomaly` table:

1. **K8s metric anomalies** — ML-based (IsolationForest / DBSCAN / ZScore), runs against Prometheus
   workload metrics. The bulk of this doc.
2. **Cloud spend anomalies** — statistical Z-score only, no ML server. See
   [`spend_anomaly.go`](spend_anomaly.go).

## Data flow (K8s metric path)

```
Frontend (Next.js)                api-server (Go)                  ml-k8s-server (Python)
─────────────────                ───────────────                  ──────────────────────
KubernetesAnomaly.tsx ──RPC──▶  /rpc/anomaly (api/anomaly.go)
  (trigger button)                     │  handleAnomaly() → async goroutine, returns 200 immediately
                                       ▼
                              anomoly/service.go
                                executeForAccountPairs()
                                  └─ ML path ──RabbitMQ──▶  controllers/anomaly.py  /anomaly
                                                               anomaly_algo/* (IsolationForest default)
                                      ProcessAnomaly() ◀──────┘  (RabbitMQ consumer)
                                       ▼
                              insert into `anomaly` table
                              + GenerateAnomalyEvent() + collectEvidences()
                                       │
Frontend reads ◀──GraphQL── anomalies_list / anomalies_list_v2 / anomaly_type_v2
```

## Key files

### api-server (Go)
| File | What |
|---|---|
| [`api/anomaly.go`](../api/anomaly.go) | RPC handler `handleAnomaly()`. Dispatches `anomaly_execute` (+ legacy `trigger_anomaly_execute` alias) and `anomaly_template_list`. Spawns an **async goroutine** and returns `200 {status:"triggered"}` — fire-and-forget. |
| [`service.go`](service.go) | Orchestration core. `Execute()` (batch all accounts), `ExecuteForAccount()` (manual), `executeForAccountPairs()` (fan-out apps × configs, per-tenant share + interleave via `fair_share.go`), `processSingleApplicationMlAsync()` (publish to RabbitMQ), `processSingleApplicationPrometheus()` (direct compare), `ProcessAnomaly()` (RabbitMQ consumer), `insertAnomaly()`, `GenerateAnomalyEvent()`, `collectEvidences()`. RabbitMQ consumer wired in `init()`. |
| [`model.go`](model.go) | `Anomaly` struct, `AnomalyType` enum (CPU, Memory, Latency, Network, ErrorRate, Replicas, CloudSpendAccount, CloudSpendService), `AnomalyTemplate`. |
| [`anamoly_template.json`](anamoly_template.json) | Embedded config for the 5 metric types — `change_operator`, `title`, `buffer_percentage`. |
| [`spend_anomaly.go`](spend_anomaly.go) | Separate Z-score spend detection (30-day baseline, Z≥3.0, ≥20% change). OPEN/RESOLVED state via `anomaly_status`. |
| [`../ml/service.go`](../ml/service.go) | `GetAnomaly()` — HTTP bridge to ml-k8s-server `/anomaly`. |
| [`../ml/entity.go`](../ml/entity.go) | `AnomalyRequest` / `AnomalyResponse` / `AnomalyInsight` wire types. |

### ml-k8s-server (Python)
| File | What |
|---|---|
| `server/controllers/anomaly.py` | Flask endpoints: `/anomaly` (template-based, predefined metrics) and `/anomaly/detect` (custom PromQL + custom time range). |
| `server/anomaly/anomaly_algo/__init__.py` | Algorithm factory → `(algo_class, config_class)` for ISOLATION_TREE (default), DB_SCAN, ZSCORE. |
| `server/anomaly/anomaly_algo/abstract.py` | Base pipeline. `TEMPLATES` dict (per-metric PromQL + tuned contamination/eps/thresholds), `process_metrics()` (main entry), zero-trimming + `check_new_workload_and_cancel()` (raises `CancelPrediction` on insufficient training data), metric-specific spike/threshold filters, `generate_insights()`. |
| `server/anomaly/anomaly_algo/isolation_tree.py` | IsolationForest: StandardScaler → train on historical → score eval window → IQR + spike filtering. |
| `db_scan.py`, `zscore.py` | Alternate algorithms. |

### Frontend (app/)
| File | What |
|---|---|
| `src/components1/k8s/details/KubernetesAnomaly.tsx` | Main listing + detail. `DrilldownChartComponent` plots metric line w/ training/eval phase markers, baseline, anomaly stars, insights list. Trigger button gated by `hasWriteAccess`. |
| `src/hooks/useTriggerAnomaly.ts` | Wraps the `anomaly_execute` mutation. |
| `src/api1/kubernetes1/index.ts` | GraphQL: `TRIGGER_ANOMALY_EXECUTE` (mutation), `anomalies_list` (grouped), `anomalies_list_v2` (detail+insights), `anomaly_type_v2` (filter opts). |
| `src/lib/anomalyInsights.ts` | Insight → human sentence, severity colors, metric value formatting. |
| `src/components1/k8s/investigate/cards/AnomalyCard.js` | Investigate-page card; rendered when `actionType==='metric_anomaly_enricher'` or `is_anomaly`. |
| `src/pages/kubernetes/details/[KubernetesDetails].jsx` | Anomaly tab (beta) + render. |

### llm-server
- `llm/llm-server/tools/tool_anomaly.go` — exposes `anomaly_execute` as a **read-only SQL tool** over the `anomaly` table (last 30 days). Used by the FinOps and Events agents to answer "any anomalies?" questions.

## Database

Table `anomaly`, created in
[`migrations/.../V474_anamoly_tables.up.sql`](../../migrations/migrations/app/1737625990010_V474_anamoly_tables.up.sql).
Notable columns / later migrations:
- `reference_value` JSONB — baseline stats + timeseries that the frontend chart replays.
- `current_value`, `anomaly_type`, `is_anomaly`, `evaluated_at`.
- `pod_name` (V496), `training_end_time` (V650), `insights` JSONB (V665), `anomaly_status` (V667, spend OPEN/RESOLVED).

Event dedup fingerprint (`anomalyFingerprint()` in `service.go`, also the `events.finding_id` for this event type): `anomaly|{account}|{type}|{name}|{namespace}`. Uses `|`, not `-` — account (UUID) and name/namespace (K8s DNS-1123 labels) routinely contain `-`, which makes a `-`-joined key ambiguous across different (name, namespace) pairs.

## RabbitMQ

ML path is async. Message `AnomalyProcessingMessage` (`service.go`) published with **1h TTL** to
`RabbitMqServicesAnomalyProcessingQueue`, consumed by `ProcessAnomaly()` at
`RabbitMqServicesAnomalyProcessingConcurrency`. Consumer registered in `init()`.

**Per-tenant share** ([`fair_share.go`](fair_share.go), #43446). Work grows with a tenant's apps, so
one hourly run enqueues at most `NB_ANOMALY_HOURLY_BUDGET` checks (default 0 = no cap, so it is off until an environment sets it), split
max-min fairly across tenants. A tenant over its share gets a window of its (sorted) work that moves
by one share each hour. While the tenant's work and share hold steady, every app is checked once every
`ceil(work / share)` hours. When either changes (apps come and go, or another tenant's demand moves
the share) the window jumps, and an app is picked about `share / work` of the time with no hard bound
on the gap. Tenants
are interleaved round-robin at enqueue. Apps that would be skipped anyway (not a Deployment/
StatefulSet, no ready pods) are filtered out first. A manual `anomaly_execute` for one account is not capped. The run logs `anomaly: tenant share for this run`
with `eligible` / `enqueued` / `deferred` per tenant.

**Deadline.** Each message carries `deadline` = run start + `NB_ANOMALY_WORK_ITEM_DEADLINE_MINUTES`
(default 55, under the hourly run; 0 = no deadline). The consumer skips a message past it and logs
`anomaly: work item expired before processing` — count that line to see expiries by tenant. The
broker's 1h TTL stays as the backstop for when no consumer is running. Size the budget to what the
consumers drain inside the deadline: pods × concurrency × deadline ÷ seconds per check.

Known gap: a deferred app is evaluated over the usual window (last hour once it has history), so the
hours between its checks are not scored. The coverage bound above is steady-state only; a persisted per-tenant
cursor would make it hold through changes.

## Feature flags

- `FEATURE_ANOMALY_DETECTION` — tenant gate; processing is skipped if off.
- `FEATURE_ANOMALY_DETECTION_ERROR_RATE` — **retired.** The catalog row was deleted in V900, so
  no tenant can set it and `IsFeatureEnabledByDefault` returns true for the missing row: error-rate
  anomalies now always run. `service.go` still reads the flag; that dead branch is queued for
  removal (see `llm/llm-server/docs/flag-cleanup-programme.md`).
- `FEATURE_ANOMALY_STABLE_CLOSE_ENABLED` (config, default off) with `NB_ANOMALY_CLOSE_STABLE_HOURS`
  (default 3) — see "Event lifecycle" below.
- `FEATURE_ANOMALY_RETURNED_DIGEST_ENABLED` (config, default off) — an anomaly that was resolved and
  fires again is listed as "returned" in the anomaly digest (#40046).

## Event lifecycle (K8s metric anomalies)

- One event per anomaly instance: the finding id is `anomalyFingerprint` (account, type, workload,
  namespace), so every detection upserts the same row. `starts_at` is rewritten on each anomalous
  detection, so on an open event it is the **latest** detection, not the first.
- `closeAnomalyEventIfOpen` resolves it on a run that evaluated the instance and found it clean. By
  default that is the first clean run. With `FEATURE_ANOMALY_STABLE_CLOSE_ENABLED`, the close is held
  until the latest detection is `NB_ANOMALY_CLOSE_STABLE_HOURS` old, so an instance that flaps hour to
  hour stays open. The hold lasts N to N+1 runs, and `ends_at` still records the first clean run
  (one detection cycle after `starts_at`).
- A run that returns no result for the instance (new workload, too little training data) closes
  nothing. `closeOrphanedAnomalyEvents` is the backstop for instances that stop being evaluated: it
  closes events not updated for 7 days. It never closes a flapping instance, because each anomalous
  detection bumps `updated_at`; with the stable-close flag on, such an instance stays open.

## Gotchas

- **Directory is misspelled** `anomoly` (Go package `anomoly`); the table/type/JSON is `anomaly`/`anamoly_template.json`. Don't "fix" the path — imports across the repo depend on it.
- **Fire-and-forget**: the RPC returns before any detection runs. A `200 {status:"triggered"}` means *queued*, not *done*. Results land asynchronously in the table.
- **New-workload guard**: ML cancels prediction (`CancelPrediction`) when there's too little real training data — Prometheus `or vector(0)` prefix zeros are trimmed first for memory/CPU. Expect empty results for fresh deployments by design.
- **`trigger_anomaly_execute`** is a legacy alias still accepted by the handler; `trigger_*` is on the actions.yaml "avoid" list — use `anomaly_execute`.
- Per-metric thresholds (contamination, min spike %, absolute floors) live in `abstract.py:TEMPLATES`, **not** in the Go template JSON. Tune detection sensitivity there.
