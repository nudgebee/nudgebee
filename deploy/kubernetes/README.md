# Deploying Nudgebee on Kubernetes

This directory holds the Helm charts that install Nudgebee on any Kubernetes cluster. **For the quickest install, see the [root README's "Deploy to Kubernetes (Helm)"](../../README.md#deploy-to-kubernetes-helm) section** — it walks through the OCI install in five commands.

This document is the **production reference**: required values, toggleable subcharts, bringing your own infrastructure, ingress + TLS, upgrade flow, and troubleshooting.

> The chart architecture (umbrella pattern, build pipeline, how subcharts are wired) is documented separately in [`NB_HELM_CHART_GUIDE.md`](./NB_HELM_CHART_GUIDE.md). Read that if you're modifying the charts themselves rather than installing them.

## What's in this directory

```
deploy/kubernetes/
├── nudgebee/                       # Umbrella chart — what users actually install
│   ├── Chart.yaml                  # Declares all subchart dependencies
│   ├── values.yaml                 # Default values across the platform
│   ├── values-enterprise.yaml      # Enterprise overrides
│   ├── values-monitoring.yaml      # Opt-in overlay: ServiceMonitor + PrometheusRule (needs Prometheus Operator)
│   └── templates/                  # Cross-cutting templates (secrets, migrations)
│
├── app/                            # Frontend (Next.js)
├── services-server/                # Core Go backend
├── ticket-server/                  # Ticket lifecycle service
├── notifications/                  # Notification delivery
├── workflow-server/                # Runbook / workflow orchestration
├── llm-server/                     # LLM session state + routing
├── llm-gateway/                    # AI Gateway — LLM passthrough, metering, auth & rate limits
├── rag-server/                     # RAG retrieval against Qdrant
├── ml-k8s-server/                  # ML pipelines for rightsizing + anomaly
├── cloud-collector-server/         # Cloud-scan collector
├── k8s-collector/                  # K8s metrics collector
├── relay-server/                   # K8s relay gateway
├── benchmark-server/               # LLM benchmark harness
├── migrations/                     # Database migration job (pre-install/pre-upgrade hook)
│
├── nudgebee-qdrant-server/         # Qdrant vector DB (local chart over upstream image)
├── nudgebee-python-base-image/     # Shared Python base image
├── nudgebee-ml-base-image/         # Shared ML base image
├── nudgebee-cloud-collector-base-image/
├── nudgebee-debug/                 # Debug image
├── otel/                           # OpenTelemetry collector
└── NB_HELM_CHART_GUIDE.md          # Chart architecture for contributors
```

The umbrella chart (`nudgebee/`) is what end users install. It declares the per-service charts (under `file://../<service>/`) plus external subcharts (ClickHouse, Temporal) as dependencies. Redis, RabbitMQ and PostgreSQL are rendered by the umbrella chart itself (`templates/redis/`, `templates/rabbitmq/`, `templates/postgresql/`, official images).

## Required configuration

The chart's `$knownKeys` validator (in `nudgebee/templates/secrets-nudgebee.yaml`) rejects unknown keys at install time. Misspelled values fail loud, not silent.

### Always-required

| Value                                       | Why required                                                                         |
|---------------------------------------------|--------------------------------------------------------------------------------------|
| `nudgebee_secret.NUDGEBEE_ENCRYPTION_KEY`   | 32-byte hex (`openssl rand -hex 32`). Encrypts integration credentials at rest. **Losing it makes previously encrypted DB rows unreadable** — generate once, store in your secret manager. The chart `fail`s if empty or left as `__REPLACE__`. |
| `nudgebee_secret.BASE_URL`                  | Public URL the app is reachable at (e.g. `https://nudgebee.acme.io`). Used as the OAuth redirect base and in email links. |

`NEXTAUTH_SECRET`, `ACTION_API_SERVER_TOKEN`, `CLOUD_COLLECTOR_SERVER_TOKEN`, `LLM_SERVER_TOKEN` and `LLM_SERVER_JWT_SECRET` are **auto-generated** by the chart on fresh installs (lookup-or-generate pattern) and reused on upgrade — you don't need to set them for a chart-managed Secret. The service tokens are distinct per destination. GitOps users who do offline render (Argo CD, Flux) must set these values explicitly or use an externally managed Secret that contains them, because `lookup` returns empty during offline rendering.

If you supply the shared `nudgebee` Secret yourself, include non-empty `ACTION_API_SERVER_TOKEN` and `CLOUD_COLLECTOR_SERVER_TOKEN` values. Each caller and destination reads the matching value from that Secret; a missing value makes private routes return 503. It must also hold `LLM_SERVER_TOKEN`, `LLM_SERVER_JWT_SECRET` and `RELAY_SERVER_SECRET_KEY` (`openssl rand -hex 32` each): llm-server refuses to start without the last two.

The bundled datastores' passwords are generated the same way — see [Datastore passwords](#datastore-passwords).

#### Where the encryption key is delivered

The chart puts `NUDGEBEE_ENCRYPTION_KEY` (and `NUDGEBEE_ENCRYPTION_KEY_PREVIOUS`, the optional second key every decrypt helper also tries during a key rotation; leave it empty otherwise) in its own Secret, `nudgebee-encryption`. Only the services that read or write encrypted values mount it: services-server (and its worker), llm-server, workflow-server, ticket-server, cloud-collector-server, relay-server, notifications, rag-server, llm-gateway and app. It is no longer in the shared `nudgebee` Secret that every pod loads.

If you manage the Secrets yourself:

| You set | The key is read from |
|---|---|
| `global.existingEncryptionSecretName` | that Secret. Use it to keep the key out of the shared Secret. `nudgebee_secret.NUDGEBEE_ENCRYPTION_KEY` is then not required. Put `NUDGEBEE_ENCRYPTION_KEY_PREVIOUS` into that Secret too during a rotation. Give it a name other than `nudgebee-encryption`: the chart's own `nudgebee-encryption` Secret is kept (`helm.sh/resource-policy: keep`) when it stops rendering it. |
| `global.existingNudgebeeSecretName` | your shared Secret, as before. Every pod that loads it still sees the key; move the key to its own Secret and set `global.existingEncryptionSecretName` to stop that. It must be a Secret you manage: naming the chart's own `nudgebee` Secret without `nudgebee_secret.existingSecretName` fails the render, since that Secret no longer holds the key. |
| only `nudgebee_secret.existingSecretName` | the chart stops with an error asking for one of the two values above, since it can't tell which Secret holds the key. |

### Often-set

| Value                                       | Purpose                                                                   |
|---------------------------------------------|---------------------------------------------------------------------------|
| `nudgebee_secret.NUDGEBEE_LICENSE`          | License JWT (commercial / EE). Leave empty for OSS — server short-circuits to `licenseType=free`. |
| `nudgebee_secret.EMAIL_*`                   | SMTP host / port / user / password / from-address for outbound email     |
| `global.imagePullSecrets`                   | If pulling images from a private registry                                 |
| `global.storageClass`                       | StorageClass for every PVC in the stack (postgresql, redis, rabbitmq, clickhouse, qdrant). Empty uses the cluster's default StorageClass; `"-"` binds pre-created PVs. When set it wins over per-component settings (bitnami precedence) — to give one store its own class, leave this empty and set e.g. `nudgebee-qdrant-server.persistence.storageClass` per component. Set it before the first install: a bound PVC's storage class can't be changed later. |

For the full set of values + their defaults, see [`nudgebee/values.yaml`](./nudgebee/values.yaml).

## Toggleable subcharts

Each major subchart is gated by an `enabled` flag in the umbrella `values.yaml`. Defaults shown:

| Subchart                  | Default     | Notes                                                                    |
|---------------------------|-------------|--------------------------------------------------------------------------|
| `postgresql`              | `true`      | Primary RDBMS. Disable + point `APP_DATABASE_URL` at an external Postgres |
| `rabbitmq`                | `true`      | Message bus. Disable + set `RABBIT_MQ_*` env vars for an external broker  |
| `redis`                   | `true`      | Cache. Disable + set `REDIS_SERVER_*` for an external Redis               |
| `temporal`                | `true`      | Workflow engine. Disable only if the workflow-server is also disabled     |
| `nudgebee-qdrant-server`  | `true`      | Vector DB for RAG. Disable if the LLM / RAG features aren't used          |
| `clickhouse`              | `false`     | Analytics / observability. Enable for trace + log analytics pipelines     |

Each Nudgebee service (e.g. `services-server`, `ticket-server`) is similarly gated by an `enabled` flag — disable any service you don't need.

## Bringing your own infrastructure

The pattern is the same for every bundled subchart: disable it, then set the connection env vars in `nudgebee_secret`.

```yaml
# values-prod.yaml
postgresql:
  enabled: false

nudgebee_secret:
  APP_DATABASE_URL: 'postgresql://user:pass@your-rds.example.com:5432/nudgebee?sslmode=require'
  # If you change APP_DATABASE_URL, you must also update the temporal.server.config.persistence
  # section so Temporal points at the same Postgres host.
```

Apply at install time:

```bash
helm install nudgebee oci://ghcr.io/nudgebee/charts/nudgebee \
  -n nudgebee --create-namespace \
  -f values-prod.yaml \
  --wait --timeout 20m
```

Equivalents for the other bundled subcharts:

| Disabling | Set in `nudgebee_secret`                                                |
|-----------|-------------------------------------------------------------------------|
| Postgres  | `APP_DATABASE_URL` + `TEMPORAL_DB_PASSWORD` (+ matching Temporal persistence config) |
| RabbitMQ  | `RABBIT_MQ_HOST` / `_PORT` / `_USERNAME` / `_PASSWORD`                  |
| Redis     | `REDIS_SERVER_HOST` / `_PORT` / `REDIS_USER_NAME` / `REDIS_USER_PASSWORD` |
| ClickHouse | `CLICKHOUSE_HOST` / `CLICKHOUSE_USER` / `CLICKHOUSE_PASSWORD`          |
| Qdrant    | `QDRANT_URL` (e.g. `http://qdrant.example:6333`), and `QDRANT_API_KEY` if the server requires a key |

If you manage the `nudgebee` Secret yourself (`existingSecretName`), add `QDRANT_URL: http://nudgebee-qdrant-server:6333` to it even with the bundled Qdrant. That host is the bundled Qdrant's Service name with the default `nudgebee-qdrant-server.fullnameOverride`; if you change or clear that override, use the Service's new name (`kubectl get svc -n <namespace>`). Without `QDRANT_URL`, rag-server keeps its index on the pod's own disk and loses it on every restart.

rag-server sends `QDRANT_API_KEY` in a request header, so use it with an `https://` `QDRANT_URL`.

Upgrading from a chart that did not set `QDRANT_URL`: the bundled Qdrant starts empty. rag-server reloads the built-in documents when it restarts. Press **Sync** on each knowledge base you added yourself to index it again.

### Postgres user permissions for Nubi's database tools

Nubi's database tools (events, anomaly, recommendations, resolutions, security) run the SQL the AI writes as a read-only role, `nb_llm_sql_tools`, that can read only the current account's rows of the views in schema `nb_llm_tools`. Migrations create the schema and views; the role needs these permissions:

| Database user | Needs |
|---|---|
| The user in `APP_DATABASE_URL` (runs migrations) | `CREATEROLE`, or superuser, so migration V1112 can create the role. The bundled Postgres runs migrations as a superuser. |
| The user llm-server connects as (`LLM_SERVER_DB_URL`, defaults to `APP_DATABASE_URL`) | Membership in `nb_llm_sql_tools` (on PostgreSQL 16+, with the `SET` option, which a plain `GRANT` gives). V1112 grants it to the migration user; grant it yourself if `LLM_SERVER_DB_URL` uses a different user. |
| `nb_llm_sql_tools` | `NOLOGIN`, `USAGE` on schema `nb_llm_tools`, `SELECT` on the views in it. Nothing else. |

Without the role, migrations still succeed (V1112 logs a NOTICE), but those tools refuse every query until it exists. To set it up by hand, after migrations have run, as a superuser:

```sql
CREATE ROLE nb_llm_sql_tools NOLOGIN;
GRANT nb_llm_sql_tools TO <llm-server db user>;
GRANT USAGE ON SCHEMA nb_llm_tools TO nb_llm_sql_tools;
GRANT SELECT ON ALL TABLES IN SCHEMA nb_llm_tools TO nb_llm_sql_tools;
```

Check it with `SELECT pg_has_role('<llm-server db user>', 'nb_llm_sql_tools', 'SET');` (use `'MEMBER'` before PostgreSQL 16); it must return `true`. Setting `LLM_SERVER_AGENT_SQL_SCOPED_ROLE=false` on llm-server runs the tools as llm-server's own user instead, which can read the whole database; only use it if the role cannot be created.

### Postgres user permissions for Nubi's database tools

Nubi's database tools (events, anomaly, recommendations, resolutions, security) run the SQL the AI writes as a read-only role, `nb_llm_sql_tools`, that can read only the current account's rows of the views in schema `nb_llm_tools`. Migrations create the schema and views; the role needs these permissions:

| Database user | Needs |
|---|---|
| The user in `APP_DATABASE_URL` (runs migrations) | `CREATEROLE`, or superuser, so migration V1112 can create the role. The bundled Postgres runs migrations as a superuser. |
| The user llm-server connects as (`LLM_SERVER_DB_URL`, defaults to `APP_DATABASE_URL`) | Membership in `nb_llm_sql_tools` (on PostgreSQL 16+, with the `SET` option, which a plain `GRANT` gives). V1112 grants it to the migration user; grant it yourself if `LLM_SERVER_DB_URL` uses a different user. |
| `nb_llm_sql_tools` | `NOLOGIN`, `USAGE` on schema `nb_llm_tools`, `SELECT` on the views in it. Nothing else. |

Without the role, migrations still succeed (V1112 logs a NOTICE), but those tools refuse every query until it exists. To set it up by hand, after migrations have run, as a superuser:

```sql
CREATE ROLE nb_llm_sql_tools NOLOGIN;
GRANT nb_llm_sql_tools TO <llm-server db user>;
GRANT USAGE ON SCHEMA nb_llm_tools TO nb_llm_sql_tools;
GRANT SELECT ON ALL TABLES IN SCHEMA nb_llm_tools TO nb_llm_sql_tools;
```

Check it with `SELECT pg_has_role('<llm-server db user>', 'nb_llm_sql_tools', 'SET');` (use `'MEMBER'` before PostgreSQL 16); it must return `true`. Setting `LLM_SERVER_AGENT_SQL_SCOPED_ROLE=false` on llm-server runs the tools as llm-server's own user instead, which can read the whole database; only use it if the role cannot be created.

## Monitoring (Prometheus Operator)

`ServiceMonitor` and `PrometheusRule` are Prometheus Operator CRDs. A cluster without the operator has no such kinds, and installing them there fails the release with `no matches for kind "ServiceMonitor" in version "monitoring.coreos.com/v1"` — so **the chart creates none of them by default** and installs anywhere.

The exporters are unaffected: the Postgres and RabbitMQ metrics sidecars still run and still serve `/metrics`. What's off is the automatic discovery and the shipped alert rules.

If your cluster runs the operator:

```bash
kubectl get crd servicemonitors.monitoring.coreos.com   # confirms it's installed

helm upgrade --install nudgebee oci://ghcr.io/nudgebee/charts/nudgebee \
  -n nudgebee \
  --set postgresql.metrics.serviceMonitor.enabled=true \
  --set postgresql.metrics.prometheusRule.enabled=true \
  --set rabbitmq.metrics.serviceMonitor.enabled=true \
  --set rabbitmq.metrics.prometheusRule.enabled=true
```

Those same four values ship as [`values-monitoring.yaml`](./nudgebee/values-monitoring.yaml) inside the chart — use `-f values-monitoring.yaml` when you install from a checkout, or copy the block into your own values file:

```yaml
postgresql:
  metrics:
    serviceMonitor: { enabled: true }
    prometheusRule: { enabled: true }
rabbitmq:
  metrics:
    serviceMonitor: { enabled: true }
    prometheusRule: { enabled: true }
```

On an operator-equipped cluster the install notes print the same command, so it isn't easy to miss.

Charts Nudgebee owns (currently `k8s-collector`) go further: their ServiceMonitor is also gated on `.Capabilities`, so it is skipped rather than fatal even if you enable metrics on a cluster without the CRDs. For offline rendering — `helm template`, Argo CD, Flux — capabilities are not detectable, so pass `--api-versions monitoring.coreos.com/v1` to get those resources.

## Ingress + TLS

The umbrella chart does not bundle an ingress controller or cert-manager — install them once per cluster, then write your own `Ingress` resource that points at the `app` service.

### Install ingress-nginx (one-time per cluster)

```bash
helm upgrade --install ingress-nginx ingress-nginx \
  --repo https://kubernetes.github.io/ingress-nginx \
  -n ingress-nginx --create-namespace
```

Reference: <https://kubernetes.github.io/ingress-nginx/deploy/>

### Install cert-manager (one-time per cluster)

```bash
helm repo add jetstack https://charts.jetstack.io
helm repo update

helm install cert-manager jetstack/cert-manager \
  -n cert-manager --create-namespace \
  --version v1.15.0 \
  --set installCRDs=true
```

Reference: <https://cert-manager.io/docs/installation/helm/>

### Example Ingress for Nudgebee

```yaml
apiVersion: networking.k8s.io/v1
kind: Ingress
metadata:
  name: nudgebee
  namespace: nudgebee
  annotations:
    cert-manager.io/cluster-issuer: letsencrypt-prod
    nginx.ingress.kubernetes.io/proxy-body-size: 50m
spec:
  ingressClassName: nginx
  tls:
    - hosts: [nudgebee.example.com]
      secretName: nudgebee-tls
  rules:
    - host: nudgebee.example.com
      http:
        paths:
          - path: /
            pathType: Prefix
            backend:
              service:
                name: app
                port:
                  number: 80
```

Remember to also set `nudgebee_secret.BASE_URL=https://nudgebee.example.com` in the chart values so the app advertises the correct public URL.

## Production checklist

Before flipping production traffic onto the install:

- [ ] **`NUDGEBEE_ENCRYPTION_KEY` is stored in your secret manager** (not just in values.yaml). Lose this and every encrypted DB row becomes unreadable.
- [ ] **`BASE_URL` matches the ingress host.** Wrong value breaks OAuth redirects + email links.
- [ ] **Postgres backup is configured.** Bundled `postgresql.enabled=true` is fine for getting started but doesn't ship with automated backups — for prod, point at an external managed Postgres.
- [ ] **Resource requests/limits set** on at least `services-server`, `llm-server`, `rag-server` to avoid OOM under load.
- [ ] **Pod-level network policies** restrict pod-to-pod traffic to expected paths.
- [ ] **Observability sidecars** (Datadog / NewRelic agents / Prometheus exporters) wired in if you run them — Nudgebee already exposes Prometheus metrics on each service's `/metrics`.
- [ ] **HPA / KEDA** (optional) — bundled charts don't add autoscalers by default.
- [ ] **Image registry mirrored**, if you don't want to fetch from `ghcr.io/nudgebee` at deploy time. See [Use your own registry](#use-your-own-registry).
- [ ] **For GitOps (Argo CD / Flux):** explicitly set `NEXTAUTH_SECRET`, `ACTION_API_SERVER_TOKEN`, `CLOUD_COLLECTOR_SERVER_TOKEN`, `LLM_SERVER_TOKEN`, `LLM_SERVER_JWT_SECRET`, `WORKFLOW_SERVER_TOKEN` and the [datastore passwords](#datastore-passwords), or reference an external shared Secret containing them — offline rendering can't use the chart's lookup-or-generate fallback, so on Argo CD unset datastore passwords stay on the old built-in values.
- [ ] **No datastore is on the old built-in password.** `helm upgrade` prints a warning listing any that are; rotate them per [Datastore passwords](#datastore-passwords).

## Datastore passwords

The bundled Postgres, Redis, RabbitMQ and ClickHouse need passwords, and RabbitMQ an Erlang cookie. Charts before this change fell back to fixed values (`password`, `default` for ClickHouse, a constant cookie) when you set nothing.

| Value | Used by |
|---|---|
| `nudgebee_secret.POSTGRES_PASSWORD` | Postgres `postgres` user. `APP_DATABASE_URL` and Temporal's login follow it unless you set them. |
| `nudgebee_secret.TEMPORAL_DB_PASSWORD` | Temporal's Postgres login. Only needed for an external database. |
| `nudgebee_secret.REDIS_USER_PASSWORD` | Redis |
| `nudgebee_secret.RABBIT_MQ_PASSWORD` | RabbitMQ user `user` |
| `nudgebee_secret.RABBIT_MQ_ERLANG_COOKIE` | RabbitMQ node and CLI authentication |
| `nudgebee_secret.CLICKHOUSE_PASSWORD` | ClickHouse `default` user (when `clickhouse.enabled`) |

Leave them unset and the chart:

- keeps the value already in the cluster's Secret — including the old built-in one, so an upgrade never changes a password under a running datastore;
- generates a random 32-character value for a datastore that doesn't exist yet (fresh install, or one you enable later), when it can read the cluster (`helm install`, `helm upgrade`, `--dry-run=server`);
- falls back to the old built-in value when it can't read the cluster (`helm template`, Argo CD, `--dry-run=client`; Flux runs a real `helm upgrade`, so it can), because a random value there would change on every render while the datastore keeps the one it started with;
- when it can read the cluster, stops with an error naming the value to set when the datastore exists but its Secret doesn't — a deleted Secret, or a reinstall after `helm uninstall`, which keeps the Postgres and RabbitMQ volumes. Set the old value, or delete the volume if the data isn't needed.

Set them explicitly when:

- **the datastore is external** — the chart can't know its password;
- **you render offline (Argo CD)** — the chart can't read the cluster, so unset values stay on the old built-in ones, which are public. Set every value above: for an existing install, to what your cluster has now (`kubectl get secret redis -n nudgebee -o jsonpath='{.data.redis-password}' | base64 -d`, and so on), then rotate per [Rotating a password](#rotating-a-password); for a new install, to values you generate (`openssl rand -hex 16`) before the first sync. One exception: if Postgres or RabbitMQ was **first started** by an offline render of a chart from 2026-11-06 to this fix, it was initialised with a random value that later syncs replaced, and no Secret holds it any more. Delete its data volume (`data-postgresql-0`, `data-rabbitmq-0`) if the data isn't needed, or reset the password inside the datastore (`ALTER ROLE postgres PASSWORD '…'`, `rabbitmqctl change_password user '…'`) to the value you set. Redis re-reads its password on restart and needs neither;
- **you manage the `nudgebee` Secret yourself (`existingSecretName`)** — it must carry the same values the datastores get.

### Rotating a password

Postgres and RabbitMQ store the password in their data directory when it is first created, so changing the Secret alone doesn't change it. Run `helm upgrade` with the new value **first** — its pre-upgrade migration job still connects with the old one — then change it in the datastore, then restart. None of the datastore StatefulSets restart on a Secret change. Services lose their connections until both sides match — plan a short window.

```bash
NS=nudgebee
NEW=$(openssl rand -hex 16)

# Postgres: chart first (APP_DATABASE_URL and Temporal follow), then the database.
# The running pod still has the old password in its environment.
helm upgrade nudgebee <chart> -n $NS -f values-prod.yaml --set nudgebee_secret.POSTGRES_PASSWORD="$NEW"
kubectl exec -n $NS postgresql-0 -c postgresql -- \
  sh -c "PGPASSWORD=\"\$POSTGRES_PASSWORD\" psql -U postgres -c \"ALTER USER postgres PASSWORD '$NEW'\""

# RabbitMQ: chart first, then the broker, then restart the broker.
helm upgrade nudgebee <chart> -n $NS -f values-prod.yaml --set nudgebee_secret.RABBIT_MQ_PASSWORD="$NEW"
kubectl exec -n $NS rabbitmq-0 -- rabbitmqctl change_password user "$NEW"
kubectl rollout restart -n $NS statefulset/rabbitmq

# Redis, the Erlang cookie and ClickHouse read the Secret at start: set it, then restart the datastore.
helm upgrade nudgebee <chart> -n $NS -f values-prod.yaml --set nudgebee_secret.REDIS_USER_PASSWORD="$NEW"
kubectl rollout restart -n $NS statefulset/redis-master   # or statefulset/rabbitmq, statefulset/clickhouse-shard0 ...

# Then restart everything that connects to it.
kubectl rollout restart -n $NS deployment
```

Put the new value in your values file (or secret manager) so the next upgrade keeps it. If you use `existingSecretName` for the `nudgebee` Secret, update the password there too.

## Use your own registry

`global.image.registry` only moves first-party images. To move everything, including third-party, scanner and runtime images, generate an overlay for the chart version you are installing. You need `helm`, `yq` and Python 3.12 or newer.

```bash
CHART=oci://ghcr.io/nudgebee/charts/nudgebee
python3 scripts/registry_overlay.py list --chart "$CHART" --version <X.Y.Z> \
  --registry registry.example.com/nudgebee > images.txt
python3 scripts/registry_overlay.py overlay --chart "$CHART" --version <X.Y.Z> \
  --registry registry.example.com/nudgebee --pull-secret my-pull-secret > values-registry.yaml
```

Copy each `<source> <target>` pair in `images.txt` to your registry, keeping multi-arch manifests. Then install with `-f values-registry.yaml` as the last values file. Helm replaces lists rather than merging them, so the overlay's lists win over yours: its pull secret lists, and the agent's `nudgebee-agent.runner.additional_env_vars` (it adds `MOVER_IMAGE` to the chart's defaults). Add your own pull secrets or runner env vars to the overlay. The tool stops with an error on chart versions too old to list their runtime images.

`global.imagePullSecrets` takes the usual Kubernetes form, `- name: my-pull-secret`; the platform services copy it as is. The bundled Postgres, Redis and RabbitMQ read it too, and their own `image.pullSecrets` take either that form or a plain name.

The overlay pins that chart version's tags, so regenerate it and re-copy the images on every upgrade. Copy `:latest` images again as well: `code-analysis-agent` is not re-pulled by tag name alone.

A pull secret reaches the platform pods and the agent's scanner and shell jobs. Profiler pods, the PVC mover, runbook Kubernetes script Jobs, and the agent's ClickHouse and its schema-upgrade Job do not use one yet, so an authenticated registry needs those images pullable another way. `images.txt` also lists the Trivy vulnerability DB that image scans download; see [below](#image-scans-without-internet-access).

### Image scans without internet access

Image scans download the Trivy vulnerability DB from `ghcr.io/nudgebee/trivy-db:2` on every scan. The overlay points `services-server.env.TRIVY_DB_REPOSITORY` at your registry, and `images.txt` lists the DB with the images, so the same copy step mirrors it. Your copy must be readable without credentials. If your registry's certificate is from a private CA, also set:

```yaml
services-server:
  env:
    # Scans run inside the image being scanned, which does not trust that CA.
    TRIVY_DB_REPOSITORY_INSECURE: 'true'
```

We refresh the DB every 6 hours. Copy it again at least daily, since findings for CVEs published after your copy are missing until you do.

## Upgrade flow

```bash
helm upgrade nudgebee oci://ghcr.io/nudgebee/charts/nudgebee \
  -n nudgebee \
  -f values-prod.yaml \
  --wait --timeout 20m
```

A post-install / pre-upgrade Helm hook runs DB migrations via Atlas (see [`api-server/migrations/README.md`](../../api-server/migrations/README.md)). If the migration job fails, the Helm release is marked failed — fix the root cause and retry the upgrade. Pass `--atomic` if you want Helm to automatically roll back on failure.

Don't use `--reuse-values`: it keeps the previous chart's defaults, including the app image tags each release pins, so the release would keep running the old images. The chart stops such an upgrade with an error. Pass your values file (`-f`) as above, or `--reset-then-reuse-values`.

To pin a specific chart version, add `--version <X.Y.Z>`. `helm history nudgebee -n nudgebee` shows past releases for rollback (`helm rollback nudgebee <revision>`).

### Upgrading to the release with generated datastore passwords

Helm upgrades keep each datastore's current password and print a warning if it is still the old built-in one. **Argo CD:** an unset datastore password renders as the old built-in value, as before, so a sync doesn't change it; set them in your values and rotate — see [Datastore passwords](#datastore-passwords).

### Upgrading to the release with one PostgreSQL image

The bundled PostgreSQL moves to `ghcr.io/nudgebee/postgres:16.16-ubi9-nb1` on every platform. Data is kept and PostgreSQL restarts once.

- **From the default image (`16.15-trixie-nb1`):** no index check or rebuild, whatever the database size. `helm rollback` works too, but the old image checks its indexes again for up to 4 minutes.
- **From the OpenShift image (`rhel9/postgresql-16`):** some text indexes are rebuilt before PostgreSQL accepts connections. We estimate 10 to 30 minutes for a 200 GB database, so pass a long `--timeout` and don't use `--atomic`. Don't roll back to that image: lookups on some rare characters could miss rows.
- **You use your own registry:** copy the new image there before upgrading.
- **You set `postgresql.image` yourself:** also set `postgresql.image.flavor` to `official` or `redhat`, or PostgreSQL won't start.

### Upgrading to the release with Red Hat's RabbitMQ image

The bundled RabbitMQ moves from `ghcr.io/nudgebee/rabbitmq` to `registry.access.redhat.com/hi/rabbitmq`, the same RabbitMQ version. It needs no pull credentials, and queues, messages and users are kept. The broker restarts once.

If your cluster can't reach `registry.access.redhat.com`, copy the image to your registry before upgrading, or the RabbitMQ pod won't start: regenerate the overlay as in [Use your own registry](#use-your-own-registry). With `global.imageRegistry` set, the image is read from `<your registry>/hi/rabbitmq`.

### Upgrading to the release that needs only our registries

RabbitMQ, the UI's nginx and the `helm test` pods now use our copies of Red Hat's images, so an install no longer pulls them from `registry.access.redhat.com`. The images and their tags are the same as Red Hat's; only the address changes. RabbitMQ and the UI pods restart once. OpenShift installs that use `values-openshift.yaml` stay on Red Hat's originals.

- **You use the registry overlay:** regenerate it as for any upgrade, and copy the images it lists. In your registry, nginx is now named `nginx` instead of `nginx-126`; the other names don't change.
- **You set `global.imageRegistry`:** RabbitMQ is now read from `<your registry>/nudgebee/rabbitmq`, not `<your registry>/hi/rabbitmq`. Copy it there first, or set `rabbitmq.image.repository` to `hi/rabbitmq`.
- **You set only `app.nginx.image.registry`:** the image is now read from `<your registry>/nudgebee/nginx`. Copy it there first, or set `app.nginx.image.repository` to `ubi9/nginx-126`.

### Upgrading to the release with the UBI Redis image

The bundled Redis moves from `ghcr.io/nudgebee/redis:7.2.17-alpine` to `ghcr.io/nudgebee/redis:7.2.17-ubi9-nb1`, the same Redis version. On OpenShift it replaces `registry.redhat.io/rhel9/redis-7`. It needs no pull credentials, and the data is kept. Redis restarts once.

If you mirror images to your own registry, copy the new tag before upgrading.

### Upgrading from 1.12 or older

1.13 deploys the official PostgreSQL, RabbitMQ and Redis images instead of the Bitnami subcharts.

- **There is no rollback to 1.12 once RabbitMQ 4 has started.** RabbitMQ 3.13 can't boot on 4.x data (`timeout_waiting_for_khepri_projections`). Recover by upgrading to 1.13 again; no data is lost. The RabbitMQ pod never becomes ready on 3.13, so the StatefulSet won't replace it on its own: run `kubectl delete pod -n nudgebee rabbitmq-0` after the upgrade starts.
- The first PostgreSQL start on the new image checks the text indexes and refreshes each database's recorded collation version before it accepts connections. It takes seconds on a typical install; on a very large database it gives up after a few minutes, leaving a harmless warning and the command to run later in its log.

## Troubleshooting

**Install fails with `[ERROR] Unknown key '<NAME>' found in nudgebee_secret`**
The chart rejects misspelled or stale keys at install time. Either correct the key name or move it to `additional_env_vars` (the escape hatch).

**Install fails with `[ERROR] NUDGEBEE_ENCRYPTION_KEY is required`**
The chart refuses to auto-generate this — it's the single value you must persist outside the cluster. Generate one with `openssl rand -hex 32` and pass via `--set nudgebee_secret.NUDGEBEE_ENCRYPTION_KEY=<value>`. Upgraders coming from old defaults: see the chart error message for the migration value.

**Install or upgrade fails with `[ERROR] The <datastore> password could not be read from the cluster`**
The datastore already exists (StatefulSet or data volume) but the Secret holding its password is missing — deleted, or this is a reinstall onto volumes a previous release left behind. Set the current value in `nudgebee_secret` (the error names the key). An install that never set it is on the old built-in value, which the error shows. See [Datastore passwords](#datastore-passwords).

**Install fails with `[ERROR] APP_DATABASE_URL is required`, `TEMPORAL_DB_PASSWORD is required` or `POSTGRES_PASSWORD is required`**
`postgresql.enabled=false`, or `postgresql.auth.existingSecret` names a Secret the chart can't read, so it can't know the credentials. Set the named values — see [Bringing your own infrastructure](#bringing-your-own-infrastructure).

**Pods stuck `Pending` because of pull-secret errors**
Set `global.imagePullSecrets` and provide credentials via `nudgebee_registry_secret`, or pre-create the pull secret in the `nudgebee` namespace and reference it by name.

`global.imagePullSecrets` takes the usual Kubernetes form, `- name: my-pull-secret`; the platform services copy it as is. The bundled Postgres, Redis and RabbitMQ read it too, and their own `image.pullSecrets` take either that form or a plain name.

**App shows wrong OAuth redirect / email links**
`nudgebee_secret.BASE_URL` doesn't match the ingress host. Update + re-run `helm upgrade`.

**Bootstrap admin password**
The chart enables a bootstrap login pinned to the required `admin.email`; other
email addresses cannot use it. The password is generated per installation and
preserved across upgrades. Retrieve it with:
```bash
kubectl -n nudgebee get secret nudgebee \
  -o jsonpath='{.data.NEXTAUTH_DUMMY_CREDS_PASSWORD}' | base64 -d
```
After configuring and verifying SSO, LDAP, or magic-link authentication, disable
the bootstrap login:
```bash
helm upgrade ... --set nudgebee_secret.NEXTAUTH_DUMMY_CREDS_ENABLED=false
```

## Going deeper

- [`NB_HELM_CHART_GUIDE.md`](./NB_HELM_CHART_GUIDE.md) — chart architecture: umbrella pattern, external vs internal dependencies, image build pipeline (read this if modifying charts).
- [`nudgebee/values.yaml`](./nudgebee/values.yaml) — every available knob with inline comments.
- [`api-server/migrations/README.md`](../../api-server/migrations/README.md) — DB migration mechanics + recovery from `dirty=true`.
- Root [`README.md`](../../README.md) — quickstart, local-dev compose, architecture diagram.
