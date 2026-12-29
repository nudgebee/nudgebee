# Rotating `NUDGEBEE_ENCRYPTION_KEY`

`NUDGEBEE_ENCRYPTION_KEY` encrypts every stored integration credential, cloud account secret and workflow-server (Temporal) payload. Rotating it takes two restarts and two jobs, and the old key stays loaded until nothing needs it. Skipping a step, or retiring the old key too early, leaves rows that nothing can decrypt.

Every decrypt tries `NUDGEBEE_ENCRYPTION_KEY` (KEY) first, then `NUDGEBEE_ENCRYPTION_KEY_PREVIOUS` (PREVIOUS). Encryption always uses KEY. Pods read both only at startup, so a Secret change takes effect only after a restart.

## Before you start

1. **Generate the new key and store it** (sops, vault) before you change anything: `openssl rand -hex 32`. Losing it after Phase B loses the data.
2. **Work out both fingerprints offline.** A fingerprint is the first 8 hex characters of the sha256 of the decoded key. Every service logs it, and the write jobs require it. Compute it yourself; never copy it from the pod you're about to call, or the check that protects you from a pod still on the old key does nothing.
   ```bash
   printf %s "$KEY" | xxd -r -p | shasum -a 256 | cut -c1-8
   ```
3. **Know where your key lives**:
   - Default chart install: `nudgebee_secret.NUDGEBEE_ENCRYPTION_KEY` and `nudgebee_secret.NUDGEBEE_ENCRYPTION_KEY_PREVIOUS` in your values. Quote them, or pass them with `--set-string`: a key made only of digits otherwise reads as a number.
   - `global.existingEncryptionSecretName` or `global.existingNudgebeeSecretName`: edit `NUDGEBEE_ENCRYPTION_KEY` and `NUDGEBEE_ENCRYPTION_KEY_PREVIOUS` in that Secret. Setting PREVIOUS in values fails the render.
   - SaaS: the environment's encryption Secret in the infra repo.

   Before you write a key into a Secret the chart doesn't render, check it is 64 hex characters (`^[0-9a-fA-F]{64}$`). The chart validates only the Secret it writes, and the app doesn't refuse to start on a malformed previous key: it logs the error and then fails on its first decrypt.
4. **Take a database snapshot**, and check that migration V1138 is applied. Without it the re-encrypt run clears integration health. This query needs no extra grants and returns `true` when the live trigger has the re-encrypt check:
   ```sql
   SELECT COALESCE(position('nudgebee.reencrypt' in pg_get_functiondef(to_regprocedure('fn_integration_config_values_reset_health()'))) > 0, false);
   ```
5. **For workflow-server's decode counter**, metrics export must be on (`otel_metrics_exporter`).
6. **List the deployments that hold the key**: services-server (and its worker, if enabled), llm-server, workflow-server, ticket-server, cloud-collector-server, relay-server, notifications, rag-server, llm-gateway, app. `kubectl get deploy -n <namespace>` gives their exact names. Below, "restart all" means `kubectl rollout restart` each one, then `kubectl rollout status` until it completes.
7. **Find the Secret your pods read.** The commands below use `nudgebee`. With `global.existingNudgebeeSecretName`, per-service Secrets (`nudgebee-<service>`) or SaaS overrides, the key and the tokens live elsewhere. Check `kubectl get deploy/<name> -o yaml` for the `secretKeyRef` and `envFrom` names.

## Checking what a pod holds

The Go and Python services log `encryption_key_fp` and `encryption_key_previous_fp` at startup, at info level. With no previous key, the Go services log an empty `encryption_key_previous_fp`. The Python services leave the field out and log an unset key as `unset`.

```bash
kubectl logs deploy/<name> -n <namespace> | grep encryption_key_fp
```

The app logs them when its encryption module loads, so check it directly. An unset key prints `e3b0c442`:

```bash
kubectl exec deploy/<app> -n <namespace> -- node -e "const c=require('crypto');for(const k of ['NUDGEBEE_ENCRYPTION_KEY','NUDGEBEE_ENCRYPTION_KEY_PREVIOUS'])console.log(k,c.createHash('sha256').update(Buffer.from(process.env[k]||'','hex')).digest('hex').slice(0,8))"
```

## Steps

### Phase A: load the new key for reading

Set `KEY=old`, `PREVIOUS=new`. Restart all. Every pod must show KEY = old fingerprint and PREVIOUS = new fingerprint. Nothing is written with the new key yet.

You can skip this phase and go straight to Phase B, restarting all deployments at once. During that restart, pods that haven't restarted yet can't read what restarted ones write. On dev this failed two workflow-server activities in about a minute. Skip it only where that's acceptable.

### Phase B: write with the new key

Set `KEY=new`, `PREVIOUS=old`. Restart all, and confirm every pod shows KEY = new and PREVIOUS = old. Note the time the last rollout completed: **T_B**. From here on, a pod in either phase reads what the other writes.

### Re-encrypt the database

The job runs inside the HTTP request, so call it from inside the cluster, not through an ingress with a short timeout. If a call drops, run it again: it resumes.

```bash
kubectl port-forward deploy/<services-server> 8000:8000 -n <namespace>
TOKEN=$(kubectl get secret nudgebee -n <namespace> -o jsonpath='{.data.ACTION_API_SERVER_TOKEN}' | base64 -d)
```

Or run each call inside the services-server pod, so the token never leaves the cluster. The pod already has it in `$ACTION_API_SERVER_TOKEN`:

```bash
kubectl exec deploy/<services-server> -n <namespace> -c services-server -- sh -c \
  'curl -sS -X POST localhost:8000/v1/integration/encryption/reencrypt -H "X-ACTION-TOKEN: $ACTION_API_SERVER_TOKEN" -H "Content-Type: application/json" -d "{\"census_only\": true}"'
```

1. **Census, which writes nothing.** Save the output: its `neither_ciphertext_shaped` counts are your baseline.
   ```bash
   curl -sS -X POST localhost:8000/v1/integration/encryption/reencrypt \
     -H "X-ACTION-TOKEN: $TOKEN" -H 'Content-Type: application/json' -d '{"census_only": true}'
   ```
   The response lists, under `stores.<name>`, `scanned`, `ok_primary`, `previous_only`, `reencrypted`, `cas_conflicts`, `neither`, `neither_ciphertext_shaped` and `suspect_nested`, plus the pod's `encryption_key_fp` and `encryption_key_previous_fp`.
2. **Write run.** `expect_key_fp` is the new key's fingerprint from step 2 of "Before you start". A pod with a different key refuses.
   ```bash
   curl -sS -X POST localhost:8000/v1/integration/encryption/reencrypt \
     -H "X-ACTION-TOKEN: $TOKEN" -H 'Content-Type: application/json' -d '{"expect_key_fp": "<new fingerprint>"}'
   ```
   Repeat until `previous_only` is 0 in every store. A `cas_conflicts` count means a user changed that value during the run; the next run picks it up. A page that waits more than 5 seconds for a locked row fails the run; run it again.

It covers these stores; the response uses these names:

| Store | What it holds |
|---|---|
| `integration_config_values` | Integration secrets |
| `integration_config_values.forager_datasource` | The `creds` field inside a forager datasource's JSON, when credential sealing is off |
| `cloud_accounts` | `access_secret` |
| `configs` | Secret configs (`type = 'secret'`) |
| `messaging_platforms` | `token` |
| `cloud_account_onboarding_errors` | `config` |
| `jira_configurations` | Legacy `password` |
| `cloud_accounts.agent_access_secret` | Legacy agent secret |
| `agent.access_secret` | Legacy agent secret |
| `user_auths.credential` | Legacy API tokens |

It reads only api-server's database. workflow-server writes `configs`, notifications writes `messaging_platforms` and `integration_config_values`, and ticket-server writes `integration_config_values`, through their own database URLs. Those are the same database by default; confirm it on your install before you trust `previous_only=0`.

### Reseal Temporal schedules

Schedules keep their workflow arguments exactly as they were sealed, and copy them into every run they start.

```bash
kubectl port-forward deploy/<workflow-server> 8001:8000 -n <namespace>
WF_TOKEN=$(kubectl get secret nudgebee -n <namespace> -o jsonpath='{.data.WORKFLOW_SERVER_TOKEN}' | base64 -d)
curl -sS -X POST localhost:8001/internal/schedules/reseal \
  -H "X-ACTION-TOKEN: $WF_TOKEN" -H 'Content-Type: application/json' -d '{"expect_key_fp": "<new fingerprint>"}'
```

The workflow-server image has no `curl`, so for the in-cluster form send it from the services-server pod. That pod also holds `$WORKFLOW_SERVER_TOKEN` and `$WORKFLOW_SERVER_URL`:

```bash
kubectl exec deploy/<services-server> -n <namespace> -c services-server -- sh -c \
  'curl -sS -X POST "$WORKFLOW_SERVER_URL/internal/schedules/reseal" -H "X-ACTION-TOKEN: $WORKFLOW_SERVER_TOKEN" -H "Content-Type: application/json" -d "{\"expect_key_fp\": \"<new fingerprint>\"}"'
```

It uses workflow-server's own token, not api-server's. The counts are under `result`. Repeat until `result.resealed` and `result.failed` are both 0, and note that time: **T_R**. Run it when nobody is editing workflows or Auto Optimize settings, and don't restart workflow-server meanwhile: a schedule changed in the same instant, by a user or by a pod's boot-time sync, can be overwritten with its previous version.

### Retire the old key

Wait until **all** of these hold:

- **The census is clean.** It shows `previous_only=0` in every store. `neither_ciphertext_shaped` must not be above your baseline: plaintext hex such as sha256 values looks the same, which is why it has a baseline. Check each id `suspect_nested` logs. Usual causes:
  - a secret whose plaintext is itself long hex, such as an agent secret, which is fine;
  - a value encrypted twice, whose inner layer the job doesn't re-encrypt. Retiring the key loses the inner layer, so re-enter those secrets first.
- **The last reseal was clean:** `resealed=0` and `failed=0`.
- **No running workflow started before the cutover.** The cutover T is the later of T_B and T_R. This command, which needs advanced visibility, must return 0:
  ```bash
  temporal workflow count --namespace default --address <frontend> --query "ExecutionStatus='Running' AND StartTime < '<T>'"
  ```
  A workflow parked on a timer or an approval decodes nothing, so the counter below can't show it. Without advanced visibility, list the running workflows and check their start times.
- **No old-key decodes for a full Temporal retention window after T:** `temporal_payload_decoded_total{previous="true"}` stays at 0.
- **At least one notifications cache lifetime (`cache_expiration_minutes`) has passed since the write run.** notifications caches messaging tokens in Redis, and re-encrypting the database doesn't refresh that cache.
- **No other column holds ciphertext.** Sweep a replica or snapshot, not the primary, for ciphertext anywhere inside a value: a run of 56 or more lowercase hex characters, possibly prefixed `enc:`. Match substrings, not whole values, because ciphertext can sit inside JSON, as the forager `creds` field does. Cover `text`, `varchar`, `jsonb` and `bytea` columns. Anything outside the stores above needs adding to the job, or purging, first. Old `audit` rows and the removed auto-pilot service's configs hold copies nothing reads; they don't block retirement.

Then remove PREVIOUS from your values or Secret and restart all. Confirm no pod shows a PREVIOUS fingerprint (the app check prints `e3b0c442`), and run the census once more. Keep the old key in offline storage for a while.

## Rolling back

- **During Phase A:** remove PREVIOUS and restart all.
- **During or after Phase B:** go back to Phase A (`KEY=old`, `PREVIOUS=new`) and restart all. This is safe at any time, even after the re-encrypt run, because both keys stay loaded.
- **Never drop the new key once a Phase B pod has run.** That means no `KEY=old` without `PREVIOUS=new`. `helm rollback` to a revision from before Phase A does exactly that, and anything written or re-encrypted under the new key becomes unreadable. Never roll back to an image from before this change, either.

## Named keys (workflow-server only)

workflow-server can also seal Temporal payloads with a named key from `NUDGEBEE_ENCRYPTION_KEYS` (`nudgebee_encryption_primary_key_id`). Set these through the workflow-server chart's `env` map (`workflow-server.env` in the umbrella chart) or your own Secret; under `nudgebee_secret` they fail the render. A normal rotation doesn't need it. If you use it, change the primary in two steps: add the new key to every pod with the primary unchanged and restart, then make it the primary and restart again. A pod that doesn't hold a named key fails every workflow sealed with it, permanently. Then run the reseal.
