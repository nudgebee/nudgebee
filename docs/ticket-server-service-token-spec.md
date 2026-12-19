# ticket-server service token: rollout spec

Part of #43649 (RBAC security review, 2026-11-10).

## Problem

ticket-server is the only backend that takes requests without checking a service token. api-server,
llm-server and runbook-server all reject a request that lacks theirs. ticket-server reads the tenant,
the user and a `session_variables.role` from the request body and acts on them:

- `role == "admin"` skips its per-ticket access check (`controllers/controller.go`
  `bindAndAuthoriseTicketRequest`).
- Its integration settings, connection tests and config listing have no per-user check.
- It registers `pprof` on the same router.

Its ingress is off by default, so it is reachable only from inside the cluster.

## What the token fixes, and what it doesn't

**It fixes:** requests from anything in the cluster that does not mount the shared `nudgebee`
secret. That means SSRF through a service that fetches URLs, workload pods (workspace and script
pods), and anything else running in the namespace. Today all of these can act as any tenant on
ticket-server.

**It doesn't fix:** a compromised Nudgebee service pod. Every service chart mounts the `nudgebee`
secret through `envFrom`, so every service pod holds `ACTION_API_SERVER_TOKEN`. That same token
already grants api-server, which is worse. Closing that gap takes two things, both follow-ups below:

- removing the `role == "admin"` trust and adding per-user checks to the config routes;
- narrowing the shared token (security sweep finding #10).

## Acceptance criteria

| # | Criterion | Shown by |
|---|---|---|
| AC1 | Every route except `GET /health` answers **401** without the token or with a wrong one, before any handler runs. `/debug/pprof/*` is included. | A unit test against the router `main.go` actually builds. `curl` from a debug pod in dev → 401 on `/tickets/list` and `/debug/pprof/`, 200 on `/health`. |
| AC2 | Every legitimate caller sends the token, through one helper per service. | Each flow under Verification exercised once in dev after PR 2. A test in each Go caller fails if ticket-server is called outside its helper. |
| AC3 | No environment loses ticketing when PR 2 deploys. | The pre-flight below passes for dev, test and prod before PR 2 merges. |
| AC4 | An on-prem upgrade to the PR 2 release needs no new values. | The token is `ACTION_API_SERVER_TOKEN`, which the chart generates and every caller already reads. |

## Decision

**Reuse `ACTION_API_SERVER_TOKEN`, sent as `X-ACTION-TOKEN`.** The repo's convention is one token
per service (`LLM_SERVER_TOKEN`, `WORKFLOW_SERVER_TOKEN`), so this needs a reason:

- ticket-server already holds this token (it uses it to call api-server), and so does every caller.
- The app gateway already sends it on all 9 ticket actions.
- A dedicated token keeps out no pod that holds this one, because they all mount the same secret.
- A dedicated token would need a new nudgebee-infra secret for dev, test and prod (KMS behind MFA)
  plus a chart change.

**No observe mode.** The first draft logged missing tokens for 3 days per environment before
enforcing. That was dropped for four reasons:

- The grep sweep already finds every caller in this repo.
- The logs couldn't name a caller: Go clients send no `User-Agent`, and pod IPs don't last.
- Any curl would have reset the clock, including our own verification curl.
- It kept the hole open for 9 days or more.

The three sibling services enforced in one step (runbook-server `667eb53ed8`, api-server
`b71e540f42`, llm-server `eda28ff873`). Here enforcement follows only once the callers are on prod.

## Callers

| Caller | Call sites | Sends a token today |
|---|---|---|
| App gateway (`app/src/lib/actions.yaml`, the `TICKET_SERVICE_URL` actions) | 9 actions | Yes |
| llm-server (`tools/tool_ticketsv2.go`) | 6 | No |
| api-server (`event/rca_writeback.go` `postIncidentComment`) | 1 | No |
| runbook-server (`services/ticket/service.go`) | 11 (incl. transition and assign) | No |
| runbook-server cron (`internal/system/cron_triggers.yaml`: `Ticket Configuration Metadata Sync`, `Ticket Status Sync`) | 2 | No. The trigger format takes `headers` with `value_from_env`, and `Anomaly Execute` already sends `ACTION_API_SERVER_TOKEN` that way. |

The list was found by grepping every route in `ticket-server/routes/routes.go` across Go, Python, TS
and YAML. Two independent sweeps agree. notifications-server defines `TICKET_SERVICE_URL` /
`CREATE_TICKET_ENDPOINT` but never calls them. nudgebee-infra can't be searched from this repo: grep
it for `ticket-server` before PR 2.

## Plan

**PR 1 (to `main`): callers send the token.** ticket-server doesn't change, so this is safe in any
deploy order.

- llm-server, api-server and runbook-server each route their ticket-server calls through one helper
  that sets `X-ACTION-TOKEN`.
- Each service gets a test that fails if a ticket-server URL is built outside its helper. This keeps
  the next new call site from skipping the header (CLAUDE.md principle 6).
- The two sync cron triggers get the `headers` block.
- docker-compose: give the `ticket-server` service the shared environment (`<<: *app-common`), so a
  local run carries the token. It has no environment block today.
- Promote `main` → `test` → `prod` as usual.

**Pre-flight (before PR 2 merges), per environment (dev, test, prod):**

1. `kubectl -n <ns> exec deploy/ticket-server -- sh -c 'test -n "$ACTION_API_SERVER_TOKEN" && echo set'`
   prints `set`.
2. PR 1's images are running for llm-server, services-server and workflow-server.
3. Grep nudgebee-infra for any other ticket-server caller.

A working ticket view for a non-admin user is supporting evidence. ticket-server's access check calls
api-server with this token, and api-server refuses requests without it.

**PR 2 (to `main`, merged after the pre-flight): ticket-server enforces.**

- Add a middleware shaped like `runbook-server/api/service_token.go`:
  - constant-time compare against `common.Config.ServiceApiServerToken`;
  - skip only `GET /health`;
  - an empty configured token refuses everything and logs an error at startup.
- It must be installed **before `pprof.Register(router)`**. Gin binds middleware at route
  registration, so a `Use` after it leaves `/debug/pprof` open.
- Move router construction into one function that `main` and the test both call.
- Release note:
  - ticket-server now requires `ACTION_API_SERVER_TOKEN` on inbound calls.
  - On GitOps installs that re-generate the token on each reconcile (`docs/architecture-decisions.md`,
    2026-06 entry), a re-roll now also breaks the two ticket sync crons until the pods restart.

## Verification (dev, after PR 2)

- Tickets page: list tickets, open one, read its comments, add a comment (gateway).
- Settings → Ticketing: list configs, test a connection, save a config (gateway).
- Nubi chat: list tickets, create one, comment on it (llm-server).
- An automation with ticket steps: create, transition, assign and resolve a ticket (runbook-server).
- The hourly `Ticket Status Sync` and the 2-hourly config sync succeed (runbook-server cron).
- An incident with PagerDuty RCA writeback posts its comment (api-server).
- From a debug pod: `/tickets/list` and `/debug/pprof/` answer 401, and `/health` answers 200.

## Rollback

- PR 1: revert. Sending an extra header changes nothing.
- PR 2: pin the previous ticket-server image tag (helm `image.tag` / nudgebee-infra). No caller needs
  touching.

## Follow-ups (each needs an issue before PR 2 merges)

1. Stop trusting `session_variables.role == "admin"` from the body, and add per-user checks to
   `add-configuration`, `rpc/list-configs`, `create-meta`, `query` and `search`. This is the part
   that changes the trust model for Nudgebee pods.
2. Move ticket-server to a dedicated token as part of finding #10.
3. Remove or authenticate the zero-caller routes `/tickets/get-ticket` and
   `/tickets/rpc/test-connection`.

## Out of scope

- The AI Gateway (`GATEWAY_ACTION_TOKEN`) and notifications-server (`NOTIFICATION_SERVER_TOKEN`)
  default to an empty token in the chart, which leaves their check off. That is a separate change:
  generate them in the chart like `LLM_SERVER_TOKEN`.
