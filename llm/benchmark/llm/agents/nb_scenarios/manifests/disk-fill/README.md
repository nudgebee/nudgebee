# Disk-fill scenario: `demo/orders-db` (disk_saturation forecast, #42235)

`orders-db` is Postgres on a 10Gi PVC (`data-orders-db-0`). Its `archive_command` copies WAL
to `/wal-archive`, a mount that is no longer in the pod spec, so every archive attempt fails
and Postgres keeps every WAL segment. `order-service` sends steady order traffic (pgbench
TPC-B: busy afternoons, quiet nights, UTC), steered to ~1300 MiB of WAL a day, which is about
13% of the volume a day. The volume climbs at a known rate, which is what the ±20% fill-date
check in `docs/ee/disk-forecast-plan.md` needs.

It is not part of `../all.yaml`. It runs for days in its own namespace (`demo` on dev; change
`namespace:` in `kustomization.yaml` to move it).

On GKE dev (`hyperdisk-balanced-rwo`), each transaction writes ~9 KB of WAL (full-page
writes on the scale-50 tables). The rate settles at ~0.7–3 tps within 30 minutes and holds
~99% of the target after that.

What Nubi should find when it investigates: Postgres logs `archive command failed with exit
code 1` / `cp: cannot create regular file '/wal-archive/…': No such file or directory` every
minute, `pg_stat_archiver.failed_count` rising, and `pg_wal` holding almost all of the volume.

## Before applying

```bash
kubectl get ns demo                                   # create it if missing
kubectl get sc                                        # the default class must have ALLOWVOLUMEEXPANSION=true for Resolve
```

- In the account's Prometheus, `kubelet_volume_stats_used_bytes{namespace="demo"}` returns
  series for existing claims. Without them the forecast answers `no_limit`.
- Dev's `nb_forecast_min_hours` (in nudgebee-infra) is the 48h default. The timeline below
  assumes 48h.

## Apply

```bash
kubectl -n demo create secret generic orders-db-credentials --from-literal=password="$(openssl rand -hex 16)"
kubectl apply -k .
kubectl -n demo logs deploy/order-service -f          # "orders processed … disk_pct=…" every 5 min
```

The first ~30 min, the rate converges to the target. `wal_bytes` should then sit near `wal_target`.

Then, in the app: cluster → PVC tab → `data-orders-db-0` row menu → **Disk SLO** → 85% →
**Save**. The hourly SLO run only evaluates claims that have an SLO, so save it on day 0.

## Expected timeline (from apply)

| When | Volume | What Nudgebee shows |
|---|---|---|
| 0–48h | 16% → 42% | **Check now**: `insufficient_history`, daily table growing |
| ~48h | ~42% | `DiskSaturationPredicted` **MEDIUM**, ETA ≈ 3.3 days |
| ~79h | ~59% | escalates to **HIGH** (ETA ≤ 48h) |
| ~127h (day 5.3) | 85% | `DiskSaturationSLOBreached` (HIGH); `KubePersistentVolumeFillingUp` may fire too |
| ~day 5.9 | 93% | order-service holds new orders; the volume stays here until resolved |

The day/night cycle moves each step by a few hours.

**±20% check:** take `eta_at` from the first MEDIUM alert's evidence. Compare it with the
`starts_at` of `DiskSaturationSLOBreached`. With a ~79h ETA, ±20% is ±16h.

## Resolve

- **Resize** (what the alert offers): Resolve → new size → `rightsize_pvc`. After the resize,
  the history is cut and the alerts close. Archiving is still broken, so the volume climbs
  again and is forecast after another 48h.
- **Root-cause fix:** mount an archive volume at `/wal-archive`. The archiver catches up, and
  checkpoints then recycle `pg_wal`.

## Tear down

```bash
kubectl delete -k .
kubectl -n demo delete pvc data-orders-db-0 && kubectl -n demo delete secret orders-db-credentials
```
