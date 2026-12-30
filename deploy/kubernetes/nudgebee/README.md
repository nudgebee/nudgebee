# Nudgebee

Installs the Nudgebee control plane (web UI, API, workflow, LLM and collector
services, with their PostgreSQL, Redis, RabbitMQ and Temporal) and, by default,
the Nudgebee agent that connects the cluster it runs on.

## Requirements

- Kubernetes 1.27 or later (OpenShift 4.14 or later)
- Helm 3
- A default StorageClass, or `global.storageClass` set

## Install

```sh
helm install nudgebee oci://ghcr.io/nudgebee/charts/nudgebee \
  --namespace nudgebee --create-namespace \
  --set admin.email=you@example.com \
  --set nudgebee_secret.NUDGEBEE_ENCRYPTION_KEY="$(openssl rand -hex 32)" \
  --set nudgebee_secret.BASE_URL=https://nudgebee.example.com
```

Store the encryption key somewhere safe: every upgrade needs the same one, and without it
the stored credentials cannot be read. On OpenShift, take `values-openshift.yaml` from the
chart (`helm pull --untar`) and add it with `-f`.

Check that the web UI answers:

```sh
helm test nudgebee -n nudgebee
```

## Common settings

| Value | Default | Purpose |
|---|---|---|
| `admin.email` | none | First admin and their sign-in name. Required. Also the only person who can change AI budgets, unless you list others in `additional_env_vars.LLM_SERVER_BUDGET_EDITORS`. |
| `nudgebee_secret.NUDGEBEE_ENCRYPTION_KEY` | none | 64 hex characters. Encrypts stored credentials. Required. |
| `nudgebee_secret.BASE_URL` | `http://localhost:3000` | Address users open in a browser. |
| `global.storageClass` | cluster default | StorageClass for every volume the chart creates. |
| `global.imagePullSecrets` | `[]` | Pull secrets for a private registry. |
| `agent.enabled` | `true` | Install the agent for the cluster that hosts Nudgebee. |
| `postgresql.enabled`, `redis.enabled`, `rabbitmq.enabled` | `true` | Set `false` to use an external service. |

Use `--set-string` for a password, key or user name made only of digits: `--set`
turns it into a number, which the schema rejects (and which would lose leading zeros).

`values.yaml` documents every setting. `values-small.yaml`, `values-medium.yaml`
and `values-large.yaml` size the stack; pass one with `-f`.

## Datastore passwords and upgrades

See [the deployment guide](https://github.com/nudgebee/nudgebee/blob/main/deploy/kubernetes/README.md) for datastore password rotation and upgrade notes.
