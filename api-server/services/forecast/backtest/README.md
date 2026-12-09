# Forecast backtest

Replays the SLO forecast engine (`forecast.Fit`, through the same post-fetch code
`Evaluate` runs) against series recorded from a real cluster, and scores every run against
what the same series did next. Use it to tune and prove forecast gates on real data instead
of synthetic shapes (#42060).

Two parts:

- `export/` records fixtures from a Prometheus-compatible API. No Nudgebee database is needed.
- `backtest_test.go` (build tag `backtest`) replays them. Normal CI never runs it.

## 1. Record fixtures

Port-forward the cluster's metrics store. This is an example; use your store's service name:

```sh
kubectl -n victoria port-forward svc/<vmsingle svc> 8428
```

Then, from `api-server/services`:

```sh
go run ./forecast/backtest/export \
  --prom-url http://localhost:8428 \
  --cluster-label 'cluster="dev"' \
  --days 14 \
  --out forecast/backtest/testdata
```

| Flag | Meaning |
|---|---|
| `--prom-url` | Prometheus HTTP API (VictoriaMetrics vmselect/vmsingle work). Required. |
| `--cluster-label` | The account's cluster matcher. It replaces `__CLUSTER__` exactly as the relay does. Leave it empty for a single-cluster store. |
| `--start`, `--end` | RFC3339. Defaults: `--end` is now, `--start` is `--days` (14) before it. |
| `--namespace` | Only this namespace. |
| `--condition` | `cpu_throttling`, `cpu_saturation`, `memory_saturation` or `all` (default). |
| `--anonymise`, `--salt` | Hash namespace, workload, container, pod and cluster names. Use it for prod data. The salt is random unless given. |
| `--chunk`, `--parallel` | `query_range` span per request (default 7 days) and fixtures fetched at once (default 4). |

The exporter logs a RabbitMQ connection error at start. That comes from the `observability`
package's init, and it is harmless here.

**What it records.** The exporter writes one gzipped JSON fixture per workload and condition,
and for memory per container. Each fixture holds the metadata, every series `Evaluate` fetches
for that preset at its 5m step, and the PromQL that ran. The PromQL is rendered by the
production builder (`observability.PrometheusWorkloadQueries` on `forecast.TrendRequest`), so it
is the query `Evaluate` runs. The forecast keys' PromQL does not depend on the range
(`TestExport_QueriesDoNotDependOnTheSpan`), so one query over 14 days returns the same samples
as many 72h ones.

**Which workloads.** Production lists a workload's pods from the collector's `k8s_pods`
inventory. The exporter has no database, so it uses kube-state-metrics, the way the knowledge
graph does:

- `kube_pod_owner` maps each pod to its owner;
- `kube_replicaset_owner` maps a ReplicaSet to its Deployment;
- `kube_pod_container_resource_limits` gives the limits.

The CPU presets get every workload with a CPU limit. The memory preset gets every (workload,
container) with a memory limit. Pods are every pod the workload owned during the span.
ReplicaSets without a Deployment, Jobs and bare pods are skipped.

## 2. Replay

```sh
go test -tags backtest ./forecast/backtest/... -run TestBacktest -v -count=1 -timeout 60m
```

| Variable | Default | Meaning |
|---|---|---|
| `BACKTEST_FIXTURES` | `forecast/backtest/testdata` | Directory of `*.json.gz` to replay. |
| `BACKTEST_REPORT` | `forecast/backtest/testdata/report.json` | Where the JSON report goes. |
| `NB_FORECAST_*` | Config defaults | Today's engine reads its guard rails from config, as production does. |

Relative paths in these variables are from `forecast/backtest`, where `go test` runs.
The test skips when there are no fixtures. It replays each fixture hourly, from the first
full 72h window to the end of the span. Each run sees only the samples at or before its end.

## 3. Read the report

There is one row per fixture, threshold and engine, then a `TOTAL` row per condition,
threshold and engine. Configured SLO thresholds are not in the series, so each fixture is
scored at a grid: throttling 25/50/75, saturation 80/90, memory 80/90. Set
`meta.thresholds` in a fixture to score it at its real threshold instead.

"Breach" means the trailing 6-bucket mean of the hourly value reached the threshold, which is
how the engine decides `breached`.

| Column | Meaning |
|---|---|
| `runs` | Hourly runs replayed. |
| `proj`, `high` | Runs that projected a breach, and those at HIGH. |
| `true` | Projected, and breached within 1.5 × ETA (at least 6h). |
| `false` | Projected, and never came within MinRise/2 of the threshold before the span ended. Runs whose 1.5 × ETA runs past the span are excluded. |
| `late/near` | Projected, and came close or breached only after 1.5 × ETA. |
| `unres` | Projected, and the 1.5 × ETA window runs past the recorded span. |
| `missed` | Not projected (or insufficient history), yet breached within 48h. |
| `ETA err p50` | Median of \|actual − ETA\| / actual over true breaches. |
| `changes/wk` | Alert state changes (none, MEDIUM, HIGH, BREACHED) per workload-week. |
| `HIGH pages/wk` | New HIGH alerts per workload-week. They are counted through `Sync`'s lifecycle: closing needs two clean runs, and a re-fire waits out the cooldown. The cooldown is `nb_forecast_refire_cooldown_hours` (default 24), so an env var or `.env` in the working directory changes this column. |
| `OOM warned` | Memory only. Of the runs followed by an OOM kill within 24h (from the recorded OOM key), how many were projected or breached. |

`report.json` holds the same scores, plus the status counts per row.

## A/B a candidate

Add an `Engine` to `engines` in `backtest_test.go`. There are two ways:

- `Params`: a candidate `forecast.Params`, such as a future gate behind a `Params` flag;
- `Run`: a prototype outside the engine, with the same inputs as `forecast.Replay`.

`History` lengthens the window each run sees, for gates that read more than 72h. The first
engine is the baseline. `eta<=7d`, the horizon cap the issue proposes, is there as an example.

## Limits

- Discovery is kube-state-metrics, not the inventory. A pod that kube-state-metrics never
  saw is missing, and the inventory may name a workload differently.
- Runs are at whole hours. Production runs at whatever minute the hourly job fires, so the
  newest bucket here always holds a single 5m sample.
- Failed runs and the 24h unverified close are not modelled in the page count.
