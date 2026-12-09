# notifications-server

FastAPI service that delivers notifications to Slack, Microsoft Teams, Google Chat, and email. Consumes notification events from RabbitMQ and exposes an HTTP API for synchronous send, OAuth installation flows, and incoming platform webhooks.

Part of the [Nudgebee](https://github.com/nudgebee/nudgebee) monorepo. See the root [README](../README.md) for the full-stack quick start.

## Quick Start (Local Development)

### Prerequisites

- Python 3.11+
- [uv](https://docs.astral.sh/uv/getting-started/installation/)
- Running Postgres (`postgres:16`) and RabbitMQ (`rabbitmq:3-management`)

Bring up the infra containers from the repo root:

```bash
docker compose up -d postgres rabbitmq
```

### 1. Install dependencies

```bash
cd notifications-server
uv sync
```

### 2. Configure environment

Create `notifications-server/.env` with the minimum local-dev values:

```bash
cat > .env <<'EOF'
# Database
NOTIFICATION_DB_URL=postgresql+asyncpg://postgres:postgrespassword@localhost:5432/nudgebee

# RabbitMQ
RABBIT_MQ_HOST=localhost
RABBIT_MQ_PORT=5672
RABBIT_MQ_USERNAME=guest
RABBIT_MQ_PASSWORD=guest

# Auth — must match api-server's ACTION_API_SERVER_TOKEN
ACTION_API_SERVER_TOKEN=youractiontoken

# Frontend base URL (used in email/Slack/Teams links)
BASE_URL=http://localhost:3000
EOF
```

Add credentials only for the channels you intend to test (Slack, Teams, Google Chat, email) — see [Configuration](#configuration) below.

### 3. Run the server

```bash
uv run uvicorn notifications_server.server:app --host 0.0.0.0 --port 8080 --reload
```

Listens on <http://localhost:8080>. Health check: <http://localhost:8080/health>.

### 4. Run tests

```bash
uv run pytest
```

### 5. Lint

```bash
uv run black --check .
uv run flake8 .
uv run mypy notifications_server
```

Auto-fix formatting: `uv run black .`

## Architecture

```
            +--------------------+        +-----------+
            |   api-server       |        |  app      |
            |   workflow-server  |        |  (Next.js)|
            +---------+----------+        +-----+-----+
                      |  RabbitMQ                | HTTP
                      v  (queue: notifications)  v
                +-----+--------------------------+-----+
                |          notifications-server        |
                |  +-----------+   +----------------+  |
                |  | Consumer  |   |  HTTP routers  |  |
                |  +-----+-----+   +--------+-------+  |
                |        |                  |          |
                |        v                  v          |
                |   NotificationProcessor / CommonService
                +---+----+---+----------+-----+--------+
                    |    |   |          |     |
                    v    v   v          v     v
                  Slack Teams GChat    SMTP   Postgres
```

**Two ingress paths:**

1. **RabbitMQ consumer** — Background asyncio task consumes `notifications` queue. Used by api-server, workflow-server, and collectors to fire-and-forget event notifications (findings, anomalies, daily highlights, etc.).
2. **HTTP API** — Synchronous endpoints used by the frontend (OAuth installs, send-email for signup) and other backend services (send-message, channel/user listing, reactions).

## HTTP API Surface

| Method | Path | Purpose |
|---|---|---|
| GET | `/health` | Liveness probe |
| POST | `/api/messages/send` | Send a notification to one or more configured channels |
| POST | `/api/emails/send` | Send an email (raw body or template) |
| POST | `/api/users/send` | Send a direct message to a platform user |
| POST | `/api/channels/list` | List channels for a platform (RPC action) |
| POST | `/api/channels/join` | Bot joins a channel (Slack) |
| POST | `/api/channels/message` | Send a message to a channel (Slack) |
| POST | `/api/users/list` | List users for a platform (RPC action) |
| POST | `/api/reactions/add` | Add an emoji reaction to a message |
| POST | `/api/threads/messages` | Fetch messages from a thread |
| POST | `/api/notifications/test` | Send a test notification (RPC action) |
| POST | `/api/rules/save` | Create/update a notification routing rule (RPC action) |
| POST | `/api/integrations/link/ms-teams` | Redeem a Teams connect link: bind the team to the workspace |
| POST | `/api/integrations/ms-teams/disconnect` | Release every Teams team of the workspace (RPC action) |
| GET | `/api/integrations/install/google` | Begin Google Chat OAuth install |
| POST | `/api/integrations/callback/google` | Complete Google Chat OAuth install |
| GET | `/slack/install` | Begin Slack OAuth install |
| GET | `/slack/oauth_redirect` | Slack OAuth callback |
| POST | `/webhooks/slack/events` | Slack Events API webhook |
| POST | `/webhooks/slack/interactive` | Slack interactive components webhook |
| POST | `/webhooks/msteams/events` | MS Teams Bot Framework webhook |
| POST | `/webhooks/google-chat/events` | Google Chat events webhook |
| POST | `/llm/response` | Async callback for LLM completions |

Endpoints under `/api/` that mutate routing rules or test notifications require the `X-ACTION-TOKEN` header (must match `ACTION_API_SERVER_TOKEN`). Webhook endpoints validate platform-specific signatures (Slack signing secret, etc.) at the transport layer.

## Configuration

All configuration is via environment variables. Defaults assume a Kubernetes deployment with service-discovery DNS; override for local dev.

### Core

| Variable | Default | Purpose |
|---|---|---|
| `NOTIFICATION_DB_URL` | `postgresql://postgres:password@127.0.0.1:5432/nudgebee` | Async Postgres DSN |
| `BASE_URL` | *(empty)* | Frontend base URL used in outbound links |
| `ACTION_API_SERVER_TOKEN` | required | Shared token for services-server calls, including branding lookups |
| `LLM_SERVER_TOKEN` | *(empty)* | Shared secret for LLM callbacks |

### RabbitMQ

| Variable | Default |
|---|---|
| `RABBIT_MQ_HOST` | `localhost` |
| `RABBIT_MQ_PORT` | `5672` |
| `RABBIT_MQ_USERNAME` | `guest` |
| `RABBIT_MQ_PASSWORD` | `password` |
| `NOTIFICATIONS_QUEUE` | `notifications` |
| `RABBITMQ_PREFETCH_COUNT` | `20` |
| `RABBITMQ_DEAD_LETTER_DELAY_MS` | `5000` |

### Redis / cache

| Variable | Default |
|---|---|
| `CACHE_PROVIDER` | `memory` (alt: `redis`) |
| `REDIS_SERVER_HOST` | `localhost` |
| `REDIS_SERVER_PORT` | `6379` |
| `REDIS_USER_PASSWORD` | *(empty for local)* |
| `CACHE_EXPIRATION_MINUTES` | `30` |

### Slack

| Variable | Required for |
|---|---|
| `SLACK_CLIENT_ID` | OAuth install flow |
| `SLACK_CLIENT_SECRET` | OAuth install flow |
| `SLACK_SIGNING_SECRET` | Webhook signature verification |
| `SLACK_BOT_TOKEN` | Bot-token mode (alternative to OAuth) |
| `SLACK_AUTH_TYPE` | `OAuth` (default) or `BotToken` |

Configure the Slack App's redirect URL to `${BASE_URL}/api/integrations/slack/callback` and the event subscription URL to `${BASE_URL}/api/webhooks/slack/events`.

> The Next.js frontend exposes the callback at `/api/integrations/slack/callback` (since the PR that restructured `/api/*` to the 7-surface canonical model). The Next.js handler proxies to notifications-server's internal Bolt route at `/slack/oauth_redirect` — that internal path is the Slack Bolt library's default and is unchanged.

### Microsoft Teams

| Variable | Required for |
|---|---|
| `MS_TEAMS_CLIENT_ID` | The bot's Entra app id |
| `MS_TEAMS_CLIENT_SECRET` | The bot's Entra app secret |
| `MS_TEAMS_BOT_TENANT_ID` | Home tenant of a SingleTenant Azure Bot; the Bot Connector token is issued there. Leave empty for a MultiTenant bot |
| `MS_TEAMS_ACTION_SIGNING_KEY` | Signs the data on Teams card buttons (Suppress, Ask Nubi, workflow approvals, answer feedback) and the bot's Connect link. Leave empty to send Teams cards without action buttons; teams can't be connected without it |
| `MS_TEAMS_THINKING_STEPS_ENABLED` | `true`: a chat question gets a "Thinking…" message that shows Nubi's steps and becomes the answer. `false`: a plain "working on it" reply |
| `MS_TEAMS_ANSWER_CARDS_ENABLED` | `true`: chat answers are cards, with tables and feedback buttons. `false`: plain text answers |
| `MS_TEAMS_AUTHORITY` | `https://login.microsoftonline.com/common` |
| `MS_TEAMS_BOT_ENDPOINT` | Bot Framework endpoint |

Teams goes through the bot only; no Microsoft Graph permission is used and there is no Microsoft sign-in. Use a multi-tenant Entra app registration with a SingleTenant Azure Bot, enable its Microsoft Teams channel (and accept the channel's terms), point the messaging endpoint at `${BASE_URL}/api/webhooks/msteams/events`, and add the NudgeBee Teams app to the teams that should get alerts. The bot posts to a team's standard channels only; private and shared channels aren't listed.

**Connecting a team.** Each Teams team belongs to one workspace; a workspace can have many teams, and one Microsoft tenant can serve several workspaces. While a team isn't connected and `MS_TEAMS_ACTION_SIGNING_KEY` is set, the bot's welcome card in it carries a **Connect Microsoft Teams** button for the person who added the bot, and an @mention of the bot gets a button for the person who mentioned it (one per person per team every 5 minutes). Each opens `${BASE_URL}/integrations/ms-teams/connect` and works for 7 days, only for that person: it carries an HMAC of their Teams sign-in name (UPN) under the signing key, never the name or email itself. They confirm it there, signed in to NudgeBee with that same email as a workspace admin (tenant admin, super admin, or the messaging-platforms write permission), which binds the team to that workspace. Guests, people from another Microsoft tenant, personal Microsoft accounts, public mailbox domains and `*.onmicrosoft.com` accounts get no link; the bot logs why (`no_upn`, `guest`, `role`, `cross_tenant`, `consumer_tenant`, `public_domain`, `onmicrosoft`, `lookup_failed`, `key_unset`, …), never who. A team connected to another workspace can't be taken (`team_linked_elsewhere`), and a workspace's teams all come from one Microsoft tenant (`other_microsoft_tenant`). Removing the app from a team, or deleting or archiving the team, releases it; adding the app back needs a new link, even for the same workspace. Disconnect on the Integrations page releases every team of the workspace. The app calls `POST /api/integrations/link/ms-teams` to redeem a link.

**Moving a team to another workspace.** Remove the app from the team in Teams (or disconnect the workspace that has it), add it back, and open the new link signed in to the rightful workspace. The previous workspace's channel mappings for that team are deleted; its rules that sent there fail with "app isn't added to this team" in delivery history until they are pointed elsewhere. To see who has a team: `SELECT tenant_id, status FROM integrations WHERE type = 'ms_teams_team' AND name = '<team Entra group id>'` (`enabled` = connected).

### Google Chat

| Variable | Required for |
|---|---|
| `GOOGLE_CLIENT_ID` | OAuth |
| `GOOGLE_CLIENT_SECRET` | OAuth |
| `GOOGLE_CHAT_PROJECT_NUMBER` | Chat API |

Configure the Google Cloud project's OAuth redirect to `${BASE_URL}/api/integrations/google/callback` and the Chat app's event endpoint to `${BASE_URL}/api/webhooks/google-chat/events`.

### Email (SMTP)

| Variable | Purpose |
|---|---|
| `EMAIL_SERVER_HOST` | SMTP host |
| `EMAIL_SERVER_PORT` | SMTP port |
| `EMAIL_SERVER_TLS` | `auto` (default: SSL on 465, STARTTLS on 587), `ssl`, `starttls`, or `none` for a plain-SMTP relay |
| `EMAIL_SERVER_USER` | SMTP username (optional; leave empty for relays that don't require auth) |
| `EMAIL_SERVER_PASSWORD` | SMTP password (optional) |
| `EMAIL_FROM` | Default From address |
| `EMAIL_FROM_NAME` | Optional display name for the From header; the branding row's `email.fromName` takes precedence |
| `EMAIL_MAX_CONCURRENT_SENDS` | Concurrency limit (default 10) |

### Upstream service URLs

| Variable | Default | Used for |
|---|---|---|
| `SERVICE_API_SERVER_URL` | `http://services-server:8000` | Audit logs, security context, AI feedback |
| `AUTO_PILOT_URL` | `http://auto-pilot-server:9988` | Skip scheduled optimize executions |
| `LLM_SERVER_URL` | `http://llm-server:8000` | LLM completions |
| `WORKFLOW_SERVER_URL` | `http://workflow-server:8000` | Workflow approvals |
| `WORKFLOW_SERVER_TOKEN` | — | `X-ACTION-TOKEN` for deciding Auto Optimize approvals from Slack / Teams buttons (shared `nudgebee` secret) |

## Branding

Branding is configured in the database, in the same `tenant_branding_override` table the web app uses. This service has no request host, so it applies the row whose host matches its **`BASE_URL`** hostname, fetched from services-server (`GET /v1/branding/overrides`, using `SERVICE_API_SERVER_URL` and `ACTION_API_SERVER_TOKEN`) at startup and every 60 seconds ([`configs/branding_overrides.py`](notifications_server/configs/branding_overrides.py)).

- The row's `title` names the product in every notification (email subject and footer, Slack, Teams, Discord, Google Chat).
- The row's optional `email.fromName` is the display name on the From line of every email, e.g. `Acme Ops <alerts@example.com>`. The address itself stays `EMAIL_FROM`. Unset or `""` falls back to `EMAIL_FROM_NAME`.
- The row's optional `email` block (`logoUrl`, `supportEmail`, `primaryColor`, `headerBgColor`, `footerBgColor`, `footerLinkColor`, `address`, `copyrightStartYear`) restyles email. `logoUrl` is root-relative and made absolute with `BASE_URL`.
- A row whose `title` renames the product and sets no `email.logoUrl` sends **no logo**: the email footer and the Microsoft Teams and Google Chat welcome/connect cards drop the image rather than show the bundled one beside the partner's name.

The bundled [`branding/default/theme.json`](notifications_server/branding/default/theme.json) is the fallback for anything else the row doesn't set, for a missing `BASE_URL`, and for messages sent before the first successful fetch. A failed refresh keeps the last values it applied. `TENANT_BRANDING_FILE` is no longer read.

The email footer links to the Privacy and Terms pages only when the host's row sets them, in its top-level `privacyUrl` and `termsUrl`. With no row there are none: the web app's bundled pages name one company's legal entity, which is not who runs a self-hosted install. Our own hosts set the links on their row the same way a partner does. A row that renames the product and leaves one out sends no link for it.

## RabbitMQ Message Format

The consumer reads JSON messages from the `notifications` queue. Failed messages are sent to a delayed queue (`notifications_delayed_v2`) and dead-lettered back onto `notifications` after `RABBITMQ_DEAD_LETTER_DELAY_MS` ms. After `TASK_RETRY_COUNT` attempts, a message is parked in `notifications_dlq` instead of being retried again.

Message envelope (see `notifications_server/schemas/message.py` for the full Pydantic model):

```json
{
  "tenant_id": "<uuid>",
  "type": "finding",
  "parameters": { /* type-specific payload */ },
  "thread": { "platform": "slack", "channel_id": "...", "team_id": "..." }
}
```

`type` accepts `"generic"`, `"finding"`, or a template name. The matching template handler renders the message and dispatches to all configured channels for the tenant.

## Project Layout

```
notifications_server/
├── server.py              # FastAPI entrypoint, lifespan, router mounting
├── routers/               # HTTP route handlers
│   ├── common.py          # /api/messages, /api/emails, /api/channels, ...
│   ├── tools.py           # OAuth install + callback flows
│   ├── actions.py         # /webhooks/* (Slack, Teams, Google Chat events)
│   └── llm_callbacks.py   # /llm/response
├── services/              # Business logic per platform + shared services
├── clients/               # Thin wrappers over Slack/Teams/GChat SDKs
├── processors/            # RabbitMQ message processors
├── rabbitmq/              # Consumer + connection management
├── repositories/          # SQLAlchemy data access
├── models/                # ORM models, enums
├── schemas/               # Pydantic request/response models
├── message_templates/     # Per-platform rendering (slack, ms_teams, google_chat)
├── emailer/               # SMTP sender + Jinja templates
├── branding/default/      # Default theme.json + assets
└── configs/settings.py    # Pydantic Settings (all env vars)
```

## Local OAuth Testing

OAuth-install flows (Slack, MS Teams, Google Chat) require the platform to be able to reach **your** dev environment's callback URL — `localhost` won't work. Use a tunnel:

```bash
# Option A: ngrok
ngrok http 3000           # the Next.js frontend on :3000 — handles /api/integrations/<provider>/callback

# Option B: Cloudflare Tunnel
cloudflared tunnel --url http://localhost:3000
```

Then in your `.env`:

```bash
BASE_URL=https://<your-tunnel>.ngrok.app
```

Update the provider-side app configuration to match:

| Provider     | Redirect / event URL to register with the provider                          |
|--------------|------------------------------------------------------------------------------|
| Slack        | OAuth redirect: `${BASE_URL}/api/integrations/slack/callback` <br> Event subscription: `${BASE_URL}/api/webhooks/slack/events` |
| MS Teams     | Bot messaging endpoint: `${BASE_URL}/api/webhooks/msteams/events` |
| Google Chat  | OAuth redirect: `${BASE_URL}/api/integrations/google/callback` <br> Chat app event URL: `${BASE_URL}/api/webhooks/google-chat/events` |

The Next.js frontend handles the user-facing callback paths and proxies to notifications-server's internal Bolt / OAuth handlers — see the [root CLAUDE.md](../CLAUDE.md) on the `/api/integrations/<provider>/*` surface.

## Troubleshooting

**OAuth redirect mismatch** — Provider returns `redirect_uri_mismatch` after the user authorizes. The URL registered in the provider's app config must match `BASE_URL` exactly (scheme, host, port, no trailing slash). Re-check after rotating tunnel URLs.

**Slack webhook signature failures** — `SLACK_SIGNING_SECRET` must match the *Signing Secret* shown in the Slack App's *Basic Information* page, not the *Verification Token* (legacy). The signing secret rotates if the app is regenerated.

**MS Teams bot not receiving messages** — Bot must be registered in Azure Bot Service AND added to the Teams app manifest. The `MS_TEAMS_BOT_ENDPOINT` env must point at `${BASE_URL}/api/webhooks/msteams/events`. Check the Bot Service "Channels" tab for delivery diagnostics.

**Google Chat events not arriving** — Chat-app event URL is configured per-project in the Google Cloud console; verifying it requires returning a `200 OK` to Google's verification ping at the URL. Confirm the consumer is running (RabbitMQ + DB up) before the URL verification.

**Notifications stuck in the queue** — Check the consumer is running (`docker logs notifications-server` or the pod logs). Failed messages go to `notifications_delayed_v2` and retry after `RABBITMQ_DEAD_LETTER_DELAY_MS`, up to `TASK_RETRY_COUNT` times; after that they land in `notifications_dlq` and stop retrying. Nothing consumes that queue; a broker policy caps it at 128MB and expires messages parked since the policy applied after 14 days. Inspect `notifications_dlq` for messages that are permanently failing due to a malformed body or bad platform credentials.

**Emails not sent** — `EMAIL_SERVER_PASSWORD` cleartext leaks happen via misconfigured SMTP debug logging. Verify `EMAIL_SERVER_HOST` resolves, port `EMAIL_SERVER_PORT` is open from the pod (`kubectl exec -- nc -zv host port`), and the SMTP server accepts `EMAIL_FROM` as a sender (some relays reject unverified domains).

## Contributing

This service follows the monorepo conventions documented in the root [CONTRIBUTING.md](../CONTRIBUTING.md). In short:

- Run `uv run black .`, `uv run flake8 .`, `uv run mypy notifications_server`, and `uv run pytest` before pushing.
- Open PRs against `main`; CI deploys to test and prod via subsequent automated PRs.
