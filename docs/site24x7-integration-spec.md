# Site24x7 integration

Epic: #44935 (original request #44132, PoC tracker #39781). Today, Site24x7 alerts reach Nudgebee only as email, through the `email-alert-ingest` workflow automation. This spec makes Site24x7 a native integration. Its alerts arrive by webhook and close on recovery. Investigations can read the monitor behind each alert, and later Nubi and the Metrics and Logs screens can read it too.

Every behaviour below was observed on a live Site24x7 account (India DC trial, 2026-11-22; spike #44936) unless it is marked **unverified**.

## Scope

| PR | Piece | Sub-issues | Status |
|---|---|---|---|
| 1 | **Alerts in**: `site24x7_webhook`, posted by Site24x7's own Webhook integration | #44937 (webhook type), #44943, #44947 (tile and setup steps) | Merged (#44952) |
| 2 | **Monitor data on Site24x7 alerts**: a `site24x7` connection (region + Zoho OAuth) and an evidence card | #44937 (`site24x7` type), #44938, #44944 | This spec, in detail |
| 3 | Site24x7 as a metrics provider + Nubi metrics | #44939, #44946 | Planned; challenged again after PR 2 is in use |
| 4 | AppLogs and Infrastructure Events in Query Logs + Nubi logs | #44940, #44946 | Planned |
| 5 | VM utilisation keys | #44942 | Planned |
| — | Traces, KG call edges | #44941, #44945 | Not applicable: Site24x7 has no trace store |

The email automation is unchanged. A customer who can't add a webhook keeps the email path.

## PR 1: alerts in

### How Site24x7 sends an alert

The customer adds the alert in Site24x7 at **Admin → Third-Party Integrations → Add → Webhooks**, with these settings:

- URL: `https://<host>/api/webhooks/site24x7?token=<token>`
- Method: POST
- **Post as JSON**: on
- **Send Incident Parameters**: on
- **Trouble** and **Critical** alerts: on
- Resources: all monitors, or chosen monitors, groups or tags

Site24x7 posts once when a monitor's status changes to DOWN, TROUBLE or CRITICAL, and once more when it goes back to UP. The body is fixed by Site24x7, and we don't ask the customer to write a template.

Site24x7 can also create this webhook through its API (`POST /integration/webhooks`, scope `Site24x7.Admin.Create`). Auto-provisioning is left out of PR 1 because it needs a write scope, which the PR 2 connection deliberately doesn't ask for.

### Contract (`POST /api/webhooks/site24x7`)

Site24x7's incident-parameter body. The fields we use:

| Field | Observed | Use |
|---|---|---|
| `STATUS` | `DOWN` / `TROUBLE` / `CRITICAL` / `UP` | required. UP resolves; the others fire |
| `MONITOR_ID_IN_TEXT` | `"74748000000007007"` | required (falls back to `MONITOR_ID`) |
| `MONITOR_ID` | **a JSON number on TROUBLE/UP and a string on DOWN** | fallback only. It is decoded with `UseNumber` and never as a float64, because the value is larger than 2^53 |
| `MONITORNAME` | `PRD-WEB-PORTAL01` | required. Event subject and title |
| `OUTAGE_TIME_UNIX_FORMAT` | `"1795349470075"` (epoch ms, always a string) | firing key and event start. It is the same on firing and recovery, and the same as the reports API's `outage_id` |
| `ATTRIBUTE_NAMES` | `CPUUSEDPERCENT`, `AVAILABILITY` | the condition. It is a label only, never part of the identity |
| `INCIDENT_REASON` | `CPU Usage exceeds 90 %`; recovery adds ` (Resolved)` | title and description |
| `MONITORTYPE` | `SERVER`, `URL`, … | subject kind, label |
| `IPv4` | `["10.0.0.4"]` | `instance` label, which links the event to the VM through `ResolveVMSubject` |
| `FAILED_ATTRIBUTES[]` | `{attributeName, reason, poll_value, unit}` | description and labels |
| `TOP_PROCESS_BY_CPU`, `TOP_PROCESS_BY_MEMORY` | top 5 processes (agent servers only) | description: process name, pid, CPU % and memory MB only. **The command line and path are dropped**, because they are host-controlled text that can carry passwords, DSNs or tokens, and the description reaches the database, the evidence card and the RCA prompt. Control characters are stripped |
| `ALARM_CATEGORY`, `TAGS`, `MONITOR_GROUPNAME`, `MONITORURL`, `RCA_LINK`, `MONITOR_DASHBOARD_LINK`, `TIMEZONE` | | labels and the event URL. The dashboard link must be `https://` on a Site24x7 host |

A body with no status, monitor id or monitor name gets a 400 that names the missing field. Text dates (`INCIDENT_TIME`, `*_ISO`) are never parsed. The email path's 5h30m-early bug came from parsing IST text dates, so all times come from the epoch fields.

### Identity

Every post states the monitor's whole current status. A monitor has one status at a time: DOWN, TROUBLE, CRITICAL or UP. Nudgebee keeps **two alerts per monitor**:

| Class | Opened by | Meaning |
|---|---|---|
| `down` | DOWN | the monitor is unreachable or its agent has stopped |
| `threshold` | TROUBLE, CRITICAL | it is up but breaching a threshold |

Each post is turned into the state it states, so one post can yield two deliveries. ProcessEventWebook returns a slice, and each item is routed on its own:

| Post | `down` alert | `threshold` alert |
|---|---|---|
| DOWN | fire | resolve |
| TROUBLE / CRITICAL | resolve | fire |
| UP | resolve | resolve |

DOWN resolves `threshold` because Site24x7 does the same. On the E2E run its alarm report ended the TROUBLE outage at the moment the DOWN began, and it sent no UP for it. A first version left `threshold` open on DOWN, and the CPU event then stayed open 2.5 minutes longer than Site24x7's own record.

A resolve for an alert with no open event closes nothing and inserts nothing. `routeWebhookEvent` → `resolveEvent` → `closeEventsByResolveKey` matches zero rows.

- **Alert** (fingerprint = EventId): `s247:<integration>:<monitor_id>|<class>`.
- **Firing** (FiringKey): `OUTAGE_TIME_UNIX_FORMAT`. It was observed equal on TROUBLE→UP and on DOWN→UP. A new firing after a close has a new outage time, so it opens a new event that is linked in history.
- **Resolve end time** (EventEndsAt): `ALERT_TIME` of the post, on **every** resolve item, implied ones included. A fingerprint close only guards on `starts_at <= ends_at` (`ResolveEventQuery`), and an unset end time falls back to the delivery time (`ResolveEndsAt`). Without this, a delayed TROUBLE(T1) processed after a newer DOWN(T2) would close the live down event.
- **Retries** fold through `finding_id` (fingerprint + outage time). `WebhookId` (`s247-<fingerprint>-<outage>-<status>-<ALERT_TIME>`) is only a label for tracing a delivery: nothing on this path dedupes by it.
- **Replay.** The parser implements `SkipResolvedReplay`. Replaying a stored delivery forces it to "triggered" (`ReplayWebhookEvent`), and an implied resolve-down replayed that way would open a false host-down event.

**Why two classes, and the two designs rejected:**

- **One alert per monitor + condition (`ATTRIBUTE_NAMES`)** leaves events open for good. A recovery closes only on an exact fingerprint match (`resolveEvent`, `event/types/close.go`). So TROUBLE(CPU) → DOWN(AVAILABILITY) → UP(AVAILABILITY) would never close the CPU event, and every later CPU firing would fold into it (`firingRowQuery` prefers the open row).
- **One alert per monitor** closes correctly but hides an escalation. A repeat delivery updates only labels, priority and subject (`repeatDeliveryUpdateSQL`, `event/service.go`), and runs no new investigation. So a host going down while a CPU event is open would keep the CPU title and description and get no host-down RCA. Its DOWN post could also carry a new outage time. A late retry of that DOWN after the UP would then match no closed row and open a FIRING row that no further UP closes.
- **With two classes**, a host-down is its own event with its own title, description and investigation. Inside one class, only one kind of incident folds: a CPU breach followed by a memory breach is still "threshold". The closed-row arm of `firingRowQuery` works per class, because each class's start is its own outage time.

**Ordering.** Posts are processed off a queue. If a TROUBLE is processed before an earlier DOWN, the `down` event stays open until the next UP or TROUBLE, which closes it. Nothing stays open after the monitor recovers.

**Verified on the E2E run (2026-11-22):**

- **TROUBLE then DOWN.** The DOWN carries a new outage time, as the per-monitor design feared. Site24x7 ends the TROUBLE at that moment and sends no UP for it.
- **DOWN then agent back while the CPU is still at 100%.** Site24x7 sent UP, not TROUBLE, with the DOWN's outage time. A later CPU breach is a new TROUBLE outage.

**Still unverified:**

- **Two thresholds breached at once**, CPU and memory.
- **A URL monitor's payload.** The trial's URL monitor never polled.

These affect labels and descriptions only. Whether an event closes depends only on the status table above.

### Event shape

| Field | Value |
|---|---|
| Title | `<INCIDENT_REASON without " (Resolved)"> on <MONITORNAME>` |
| Priority | DOWN, CRITICAL → High; TROUBLE → Medium |
| Rule (alertname, aggregation key) | `Site24x7 <MONITORTYPE> down` or `Site24x7 <MONITORTYPE> threshold`. It is fixed per fingerprint, so a fold never changes it and log analysis keyed on (fingerprint, aggregation key) keeps one chain. The condition (`CPUUSEDPERCENT`) is the `s247_condition` label |
| Subject | `MONITORNAME`. Kind is `host` for SERVER-family types, otherwise `other`. Sets `nb_skip_workload_match` |
| Start | `OUTAGE_TIME_UNIX_FORMAT` |
| Labels | `source_tool=Site24x7`, `s247_monitor_id`, `s247_monitor_type`, `s247_status`, `s247_outage_id`, `s247_condition`, `s247_alarm_category`, `s247_group`, `s247_tags` (comma-joined), `instance` (first IPv4), `ip`, `url` (URL monitors) |
| Description | The reason, each failed attribute with its poll value and unit, then top processes by CPU and by memory (name, pid, CPU %, memory MB). Kept under 4 KB. The RCA prompt reads the description, so the culprit process reaches the investigation with no API call. Like every source's, it is written by the event's first post. A repeat updates labels and priority only (`repeatDeliveryUpdateSQL`), so the latest status and condition are in the labels |

Site24x7's own per-integration choices (Trouble and Critical on or off; which monitors) decide what is sent, so Nudgebee adds no severity floor.

**Routing customers.** The existing webhook account mapping works on these labels. Route on tags, for example `{"rules":[{"match":{"s247_tags":["customer:finance"]},"accountId":"…"}]}`. Tags arrived in every real post. `MONITOR_GROUPNAME` did not, even for a monitor in a group, so `s247_group` is set only when Site24x7 sends it. An unmatched alert stays on the integration's own account.

### UI

The work is a catalog tile under Alerts with the Site24x7 icon, plus the setup steps above with the webhook URL to copy. It follows ScienceLogic PR 1's file list and uses no provider-specific components.

### Known limitations

- **No signature.** Site24x7 sends none. The token in the URL is the authentication, as for every `?token=` webhook. Sending it as `Authorization: Bearer` through a Site24x7 custom header would keep it out of URLs. **Unverified** whether Site24x7 lets a custom header be named `Authorization`. If it does, the setup steps will say to use the header.
- **Delivery lag.** Site24x7 posts when its agent uploads, which can be 17 s to 3 min after the poll. The event start comes from the payload, not from when the post arrived.
- **A post can go missing.** On the E2E run, one TROUBLE never reached the receiver, though its UP did. The local receiver answered three earlier posts after Site24x7's 30 s timeout (it processed them synchronously, with no RabbitMQ), so that may be the cause; it is unproven. A stray UP closes nothing and is harmless. Deployed, the receiver queues the delivery and answers at once.
- A website monitor has no IP, so it links to no VM or KG node. The same is true on the email path.
- **Top processes are not always sent.** The spike's CPU alert carried `TOP_PROCESS_BY_CPU` and `TOP_PROCESS_BY_MEMORY` (a 4.9 KB body). The E2E run's CPU alert, on the same monitor and with the same kind of load, did not (a 1.4 KB body). The description then carries only the reason and the failed attribute's poll value. PR 2's evidence card is what reliably shows the monitor's data.
- **VM linking.** VMs are linked by the first IPv4 within the event's account. If two VMs in one account share a private IP (overlapping VNets), the most recently seen one wins (`ResolveVMSubject`, `LIMIT 1`).
- **Link the webhook to one account.** A webhook linked to several accounts sends every alert to the first of them (`lookupIntegrationByToken`). Customers are routed with mapping rules instead.

### Moving a customer off the email path

The email automation and this webhook produce events with different sources, and those never fold together. So when a customer turns the webhook on, Site24x7's sender must be removed from their email poller's filter (or the email automation paused for Site24x7) in the same change. Otherwise every incident opens two events and two investigations. This is an operational step in the setup guide, not code.

## PR 2: monitor data on Site24x7 alerts

An investigation on a Site24x7 alert shows what the monitor measured around the alert, and its recent outages. Today it sees only the alert's own text. This is the core of #44132.

### Connection (`site24x7` integration)

The `site24x7` integration is registered with category `observability_platform` (migration). Its schema:

| Field | Type | Notes |
|---|---|---|
| name, `account_id` | | as every integration |
| `data_center` | enum, required | `us`, `eu`, `in`, `au`, `cn`, `jp`, `ca`, `uk`, `ae`, `sa`. Each maps to an API host and a Zoho accounts host (table below) |
| `client_id` | string, required, testable | the Self Client's client ID (`1000.…`) |
| `client_secret` | string, required, encrypted, testable | the Self Client's client secret |

It has no default-provider toggles; those come with PR 3.

| `data_center` | API base | Zoho accounts host |
|---|---|---|
| us | `https://www.site24x7.com/api` | `https://accounts.zoho.com` |
| eu | `https://www.site24x7.eu/api` | `https://accounts.zoho.eu` |
| in | `https://www.site24x7.in/api` | `https://accounts.zoho.in` |
| au | `https://www.site24x7.net.au/api` | `https://accounts.zoho.com.au` |
| cn | `https://www.site24x7.cn/api` | `https://accounts.zoho.com.cn` |
| jp | `https://app.site24x7.jp/api` | `https://accounts.zoho.jp` |
| ca | `https://www.site24x7.ca/api` | `https://accounts.zohocloud.ca` |
| uk | `https://app.site24x7.uk/api` | `https://accounts.zoho.uk` |
| ae | `https://app.site24x7.ae/api` | `https://accounts.zoho.ae` |
| sa | `https://www.site24x7.sa/api` | `https://accounts.zoho.sa` |

These hosts are fixed in code. Nudgebee never calls a host the user typed, so there is no egress check to make.

**Grant: `client_credentials` only** (decided 2026-11-22).

- **Token request:** `POST <accounts>/oauth/v2/token` with `client_id`, `client_secret`, `grant_type=client_credentials` and `scope=Site24x7.Admin.Read,Site24x7.Reports.Read`. It was proven on the trial with no `soid`.
- **Not documented by Site24x7.** Its docs describe grant code → refresh token. A `refresh_token` grant can be added later if a customer's Zoho org refuses this one.
- **Scopes:** `Admin.Read` for `/monitors` and `Reports.Read` for the reports. Nothing writes.
- **Header:** `Authorization: Zoho-oauthtoken <token>`, with `Accept: application/json; version=2.0`.

**Token cache.** Zoho allows 10 access tokens per 10 minutes per client, and a token lives an hour.

`common/cache.go` cannot be trusted for expiry. The default provider is `in_memory` (bigcache), whose store ignores per-key TTLs: one LifeWindow applies to the whole cache, set by whichever namespace registers first. On Redis, a read error looks the same as a miss. So nothing below relies on a cache TTL or on the cache being up.

- **Three tiers, each carrying its own expiry inside the value** (`{token, expires_at}`), checked on read:
  1. **A per-pod copy in process memory**, used first. A Redis blip never fails a pod that already has a token.
  2. **A shared copy in `common/cache`** (namespace `site24x7_token`, key = integration id + a hash of the data centre, client id and secret). A token minted by one pod is reused by the others when Redis is the provider.
  3. **Minting**, used only when both are missing or within 5 minutes of expiry.
- **Single-flight across pods with a Postgres transaction advisory lock** (`pg_try_advisory_xact_lock(hashtext(key))`, as in `integrationhealth/refresh.go`). A transaction-scoped lock survives the transaction-mode pooler planned in the decision log, and a session lock would not.
  - The holder re-reads tier 2, mints if it still has nothing, and writes tiers 1 and 2. The lock frees itself when the transaction ends or the pod dies.
  - A pod that does not get the lock re-reads tier 2 every 250 ms for up to 3 s.
  - If it still has nothing, it takes the lock in blocking form inside a transaction with `SET LOCAL lock_timeout = '5s'` (not a database default), then repeats the check-then-mint. So mints stay serialized even when Redis is down: at worst one per pod per hour.
  - That exceeds Zoho's 10 per 10 minutes only if more than 10 pods start cold together while Redis is down. This is accepted.
- **Within a pod**, a `singleflight.Group` collapses concurrent misses.
- **A 401 from Site24x7** with a cached token drops tiers 1 and 2, mints once more under the lock, and retries the call once.
- **The token is never logged or returned.**
- **The Self Client must be used by Nudgebee alone**, because the cap is per client. The setup guide says so.

**Hold on refused credentials.** When Zoho answers `invalid_client` (or any 4xx naming the client), every call for that config hash stops for 10 minutes, with the reason recorded. The hold lives in process memory, as ScienceLogic's does. Changing the secret changes the hash and clears it. Nothing retries a refused secret in a loop.

**ValidateConfig** checks shape only and returns every error at once:

- `data_center` is one of the enum;
- `client_id` is not empty and starts with `1000.`;
- `client_secret` is not empty.

Values are trimmed first.

**TestConnection** probes the API in order and stops at the first failure:

1. **Mint a token.** Zoho's error is turned into advice:
   - `invalid_client`: wrong client ID or secret, or a client from another data centre's console.
   - unreachable or 5xx: the Zoho accounts host for the chosen region is not answering.
2. **`GET /monitors`** (Admin.Read).
3. **`GET /current_status`** (Reports.Read). A 401 or 403 here names the missing scope or a free plan, which has no API access.

A raw HTML body is never echoed, and each step has a 10 s timeout.

Zoho's answers were verified live (`TestLiveSite24x7`, skipped unless credentials are set):

- a wrong secret gives `invalid_client_secret`;
- a client from another data centre's console gives `invalid_client`;
- both are held for 10 minutes, with advice naming the data centre.

Tokens are minted with the parameters in the form body, so the secret never sits in a URL.

**Still unverified:** Site24x7's answer for a free plan or an exceeded quota. The trial is neither.

**Resolving the config: per account, not per tenant.** `GetSite24x7ConfigForAccount(sc, accountId)` returns the `site24x7` integration linked to the event's account:

- **none linked, and none in the tenant** → `ErrNoSite24x7Integration`, which means no card and no notice;
- **none linked, but the tenant has one** → a notice: "A Site24x7 connection exists but is not linked to this account; link it to read monitor data." Webhook routing on tags can drift from the link list, so drift shows up on the event rather than looking like "not configured";
- **one linked** → that integration, with its secret decrypted;
- **two or more linked** → a notice naming them.

ScienceLogic's tenant-wide "one per tenant" resolver is rejected here. A tenant with monitors in two regions, or with two Site24x7 accounts, needs two connections (the region is per connection). Linking each one to the accounts its webhook routes alerts to is what ties a monitor id to the credentials that can read it. The setup guide says: link the connection to the same accounts as the webhook. An admin who links a connection to an account grants that account its Site24x7 data, so a monitor id posted to that account's webhook is read with that connection.

### Evidence cards (`site24x7_monitor_data` and `site24x7_alarms` auto-actions)

Two playbook auto-actions, registered like `sl1_device_metrics`. A playbook action returns one card, so each card is its own action. Each action makes one call; the shared rules below apply to each.

**When it runs (`CanAutoExecute`), all of:**

- the source is `site24x7_webhook` and the status is firing;
- `s247_monitor_id` is all digits;
- the action has not already run on this event;
- at least 8 s remain before the event deadline;
- a `site24x7` integration is linked to the event's account;
- no hold or breaker is open.

**What they read: one call per action, 10 s per call, 20 s per action, responses capped at 8 MB:**

1. `GET /reports/performance/{monitor_id}?period=50&unit_of_time=1&start_date=…&end_date=…`. The window runs from 30 minutes before the outage start (`s247_outage_id`) to now, capped at 6 hours, with UTC offsets (`+0000`). It returns the overall charts, at 1-minute resolution.
2. `GET /reports/alarm/{monitor_id}?period=1`, which covers the last 24 hours (`site24x7_alarms`). The alarms report lists downs and troubles; the outage report lists downs only. Verified live: 11 alarms in 24 h on the trial.

Per-core and per-partition series are not fetched. The spike shows them only in responses to a separate `report_attribute=CPU|DISK` request, and the overall CPU, memory and disk charts answer the question.

A timeout, connection error or 5xx is retried once after 1 s, within the action budget.

**Card 1: "Site24x7 monitor data"** (format `json`, the same `OutputMetricQuery` shape as the SL1 card, so the UI charts it).

- **Overall charts.** Each `chart_data` entry keyed by location `0` becomes one series per value column:
  - the series name is the chart's own name (`OverallCPUChart`, `OverallMemoryChart`, `OverallDiskUtilization`, …), with no mapping layer;
  - the unit comes from the matching `table_data` entry;
  - **Only the three verified charts are read**: `OverallCPUChart` (%), `OverallMemoryChart` (%) and `OverallDiskUtilization` (%).
  - **Disk keeps column 2, the used %.** Column 1 is the free %. On the trial, at 18:59 IST the row was `[86.41, 13.59]`, while the per-poll log's "Disk Used (%)" read 13.42 and the `/` partition was 18% used. The spike first read column 1 as used; that was wrong.
  - Charts whose columns are unnamed and unverified are skipped rather than guessed, for example a URL monitor's six-column response-time breakdown. Such a monitor gets the "no samples" notice in PR 2.
- **Rows** arrive newest first and are sorted ascending.
- **Labels:** `__name__`, `monitor`, `s247_monitor_id`, `unit`.
- **metadata** `query`: `{provider: "site24x7", s247_monitor_id, start, end}`.
- **The card title shows the data's end time.** An agent uploads in batches, so a fetch made seconds after the alert can end before the breaching sample. The breaching value itself is in the event description, from the webhook's poll value.

**Card 2: "Site24x7 recent alarms"** (markdown, `site24x7_alarms`). A table of the last 24 hours' alarms for the monitor, newest first and at most 10 rows: start, end (or "ongoing"), kind (down, trouble, critical, suspended, maintenance) and reason.

- Reasons are cleaned and bounded as the webhook description is.
- With no outages, the line says so.

**Insights** (up to 4 lines, fed to the investigation prompt):

- one line per overall chart: `Site24x7 <chart> on <monitor>: latest X, avg Y, max Z<unit> (<range UTC>)`;
- one line for outages: `<N> outages in the last 24 h; the latest: <reason> (<start>–<end>)`.

**Reuse: never stale data presented as current.**

**The outage start (the anchor)** used for the window and for the checks below is `s247_outage_id`, if it is a plausible epoch: from the year 2000 to now + 24 h, the same bound as PR 1's firing key. Otherwise it is the event's start, and failing that, now.

Successful reads are stored, with the fetch time and the data's end inside the value. The data's end is the last sample's time for the monitor data, and the newest listed alarm's start for the alarms. It is never the fetch time, so a read made before the outage's own sample or alarm arrived does not cover that outage. They are stored in the per-pod tier and in `common/cache` (namespace `site24x7_card`, key = integration + account + monitor + alert class). The class is `down` or `threshold`. For a later event of the same monitor, class and account:

1. **The stored card covers this outage**, meaning its data ends at or after the anchor, and it was fetched under 30 minutes ago: it is reused as it is.
2. **Otherwise, if the last fresh fetch for this class is 20 minutes old or more:** a fresh fetch.
3. **Otherwise (it does not cover this outage, and the last fetch is under 20 minutes old):** no fetch. The event gets a pointer card instead of stale data: "Monitor data was last read at HH:MM UTC, before this outage began at HH:MM; it is not read again within 20 minutes, to stay inside Site24x7's API quota." The insight line says the same.

- **No "latest".** Insight lines never say "latest". They say what the data covers: `Site24x7 <chart> on <monitor>, up to HH:MM UTC: last X, avg Y, max Z<unit>`. Outages are given as `<N> outages in the 24 h before HH:MM UTC; the most recent: <reason> (<start>–<end>)`.
- **Throttle per class.** The 20-minute limit is kept separately for `threshold` and `down`. A DOWN that follows its TROUBLE has a new outage, and fetches its own data even when the TROUBLE card is minutes old. The escalation is the event that most needs the data.
- **The ceiling.** 72 fresh fetches (144 calls) per monitor, class and account per day.
  - A monitor flapping in one class all day can reach 144 calls. One flapping in both classes can reach 288, which is over the documented ~200.
  - This is accepted. Such a monitor is broken in a way the alerts already show. When Site24x7 refuses a call over its quota, the event gets a "not reachable / quota" notice, and nothing retries.
- **Why no counter.** `common/cache.go` has no atomic increment, and the default in-memory provider would drop a 25 h counter within its LifeWindow.
- **The account is in the key**, so a card is never served to another account (as SL1 does).

**Breaker.**

- **Integration-wide, 5 minutes:** only `invalid_client` from Zoho, or a 401 that survives a fresh token. Both mean the credentials are broken.
- **For that integration and account, 5 minutes:** a network error or timeout after the retry.
- **This monitor only, 20 minutes:** a 403 or 404 for a monitor (for example a monitor id from a Site24x7 account this connection cannot read) gives a notice and opens no breaker. The answer will not change, so later events of that monitor in the account get the same notice without a call until 20 minutes have passed.
- **Quota:** Zoho's "too many tokens" answer or a Site24x7 429 pauses the whole integration, because both limits are per client. The token source also holds a client over Zoho's cap for 2 minutes.
- Breakers live in process memory, as SL1's do.

**Notice cards** (markdown, one line, also one insight):

- credentials refused, with the TestConnection advice;
- Site24x7 not reachable;
- monitor not readable with this connection;
- no data in the window, for example a monitor that was suspended;
- more than one `site24x7` integration linked to the account;
- a connection exists in the tenant but is not linked to this account;
- data read before this outage began (the pointer card above).

Notices are not stored in the reuse cache, so the next event tries again.

**Known limitations.**

- A failed fetch is not retried later for the same event. Auto-actions run once per event, and a repeat post does not re-run them.
- A broken connection is noticed through these notices only. The provider-status cron probes default providers, and this integration has none until PR 3.

Email-ingested events get no card. The email path is the one this epic replaces, and matching it would need lookups by monitor name, which is not unique.

### Registries and UI

- **Allow lists:** `site24x7` joins `observabilityIntegrationTypes` (`api/actions_integration_authz.go`), its mirror `app/src/lib/integrationProviderGrants.ts`, and `validIntegrationManageTypes` (`ee/customrole/service.go`). This closes the provider audit's two remaining Site24x7 gaps.
- **Observability tile:** "Site24x7", using the same logo as the webhook.
- **Form:** generated from the schema. The region field shows a short label per data centre.
- **Setup text:**
  - open the Zoho API console for your region;
  - create a Self Client used only by Nudgebee;
  - copy its client ID and secret.

  No grant code is needed.
- **No provider-specific UI.**

### Acceptance (PR 2)

1. **Unit tests.**
   - Fixtures: real trial responses in `testdata/site24x7/`, scrubbed: the overall charts and an outage report.
   - Data-centre host table.
   - `ValidateConfig` matrix.
   - `TestConnection` advice per failure, against a fake Zoho and a fake Site24x7: `invalid_client`, unreachable, a 403 on reports, an HTML 5xx.
   - Token cache:
     - one mint for N concurrent callers on one pod;
     - a second pod waits on the lock;
     - a 401 re-mints exactly once;
     - the hold after `invalid_client`;
     - the advisory lock held by a dead transaction is free.
   - Card building:
     - series per overall chart, sorted ascending;
     - disk's second column dropped with its label;
     - insight lines;
     - outage table.
   - Token tiers:
     - Redis down: the per-pod copy is used; mints stay serialized by the advisory lock;
     - an expired value is ignored even when the cache still returns it.
   - Reuse:
     - a covering card is reused;
     - a non-covering card older than 20 minutes is re-fetched;
     - a non-covering card under 20 minutes old gives the pointer card, never the stale insights;
     - notices are not reused;
     - a covering card older than 30 minutes is not reused;
     - the TROUBLE and DOWN throttles are independent;
   - Anchor: a missing, zero, pre-2000 or far-future `s247_outage_id` falls back to the event start, then to now.
   - Breaker scopes: a 404 for a monitor opens none.
   - Resolution:
     - none in the tenant: silent;
     - none linked but one in the tenant: notice;
     - one linked;
     - two linked.
   - `CanAutoExecute` gates.
2. **Live, trial (auth matrix, per the playbook).** The result table goes in the PR:
   - valid client;
   - wrong secret;
   - client ID from another data centre (pick `us` with the India client);
   - empty fields;
   - edit with secrets untouched;
   - a viewer opening the integration: no secret in the page or the RPC.
3. **Live E2E on the trial and VM**, as for PR 1:
   - A CPU alert produces the event, and on it both cards: the CPU series rises inside the window, and the outage list shows the alert's outage.
   - An agent stop minutes later (TROUBLE → DOWN) gives the DOWN event its own fresh cards. The investigation quotes the card when it runs where llm-server is available (dev after deploy).
4. **Quota.** The number of API calls a full E2E run spends, read from Site24x7's own usage if it exposes one, otherwise counted from Nudgebee's request log, is recorded in the PR.
5. **Registry audit:** Site24x7 has no gaps.

### Not in PR 2

- Site24x7 as a metrics provider (Query Metrics, Nubi): PR 3, #44939 / #44946.
- AppLogs: PR 4.
- The `refresh_token` grant.
- Auto-provisioning the webhook.

## PR 3: Site24x7 server metrics on the VM page, and in Nubi

Issues: #44942 (VM Utilization & Health) in full, #44946 (Nubi) for metrics, and #44939 for the metric source. #44939's Query Metrics, Builder and dashboard parts follow in a small PR, because those screens only accept Kubernetes and cloud accounts (`[KubernetesDetails].jsx` sends a self-hosted account to `/vm`, and `panelAccounts.ts` admits only `cloud` and `kubernetes`). The customer's machines are a self-hosted VM account, so the order is VM first (decided 2026-11-22, after `/challenge` round 1 returned REVISE).

Analogs: ScienceLogic SL1 on main for the VM percent keys and Nubi (`sciencelogic_vm.go`, `agent_sciencelogic_metrics.go`), Orion for VM identity matching (`orion_vm_resolve.go`), and Orion's `orion_metrics.go` for a small metric source.

### What Site24x7 answers (verified on the trial, 2026-11-22)

`GET /reports/performance/{monitor_id}?period=50&start_date&end_date&unit_of_time=U&report_attribute=A` returns, beside the unnamed chart columns used in PR 2, a `table_data` object that names each series itself:

```json
"table_data": {"0": {"CPUUSEDPERCENT": {"title": "CPU Usage", "unit": "%", "average": 14.16,
                                       "chart_data": [["2026-11-17T18:33:51+0530", 3.0], ...]}}}
```

| `report_attribute` | `table_data` attribute | title | unit | checked against |
|---|---|---|---|---|
| `CPU` | `CPUUSEDPERCENT` | CPU Usage | % | OverallCPUChart col 1, every row equal |
| `MEMORY` | `MEMUSEDPERCENT` | Memory Utilization | % | OverallMemoryChart col 1, every row equal |
| `DISK` | `DISKUSEDPERCENT` | Overall Disk Usage | % | OverallDiskUtilization col 2 (13.59 → 14.0, rounded) |
| `SYSTEMLOAD` | `SYSTEMLOAD5` | 5 min Avg | Load | SystemLoadTimeChart col 2 |
| `PROCESS` | `BLOCKEDPROCESS` | Blocked Process | Count | ProcessChart col 2 |

- Other attribute families tried (`NETWORK`, `SWAP`, `INODE`, `PROCESSES`, `CPU_CORE`, `DISKIO`, `AVAILABILITY`, `THROUGHPUT`) answer HTTP 500 "Invalid data provided". Per-core and per-partition series have no `table_data` name and are left out.
- `unit_of_time`: `1` raw polls (Site24x7 keeps them 30 days), `2` hourly, `3` daily. Hourly rows exist only for hours with data.
- **URL monitors have no `table_data`.** Their one chart (`LocationResponseTimeChart`) has unnamed columns, so `RESPONSETIME`, which #44939 lists, is **not** in PR 3. It stays out until a named source is found.
- `/monitors` gives each monitor `monitor_id`, `display_name`, `type` (`SERVER`, `URL`, …), `hostname`, `ipaddress`, `server_type` and `state` (5 = suspended).

### What the customer sees

1. **VM page → Metrics tab and Utilization card:** CPU % and memory % over the chosen window for each VM matched to a Site24x7 server monitor. The disk, core and byte keys say why they are empty: Site24x7 reports disk as a percentage only, and gives no core count or bytes under a name.
2. **VM fleet view:** the latest CPU % and memory % for each matched VM.
3. **VM status card:** Connected when a matched monitor has a sample in the last 15 minutes. The other states keep their meaning.
4. **Nubi, VM chat:** "what was PRD-WEB-PORTAL01's CPU over the last day" is answered from Site24x7.

The disk key cannot be a percentage: no utilisation key takes one, and `DISKUSEDPERCENT` is used only by Nubi.

### VM keys (`site24x7_vm.go`)

| Key | Source |
|---|---|
| `cpu_usage_percent` | `CPUUSEDPERCENT` (`report_attribute=CPU`) |
| `memory_usage_percent` | `MEMUSEDPERCENT` (`report_attribute=MEMORY`) |
| `vm_fleet_cpu_pct`, `vm_fleet_mem_pct` | `/current_status/type/SERVER` `attributes[cpu]`, `attributes[mem]`, per matched VM |
| `vm_fleet_identity` (`instance`, `instance_id`, `local_ipv4`), `vm_fleet_hostname` (`instance`, `hostname`) | the matched VM's inventory row, so the UI's `joinFleetMetrics` can join (as `sl1VMFleetResults`) |
| every other VM key | a note naming why (as `sl1VMRefusals`) |

- **Identity (`s247MatchMonitor`).** The VM's IP (`vm_ip`, or the inventory row's `ip`) is matched to the monitor's `ipaddress`, then its hostname (`vm_hostname` or `name`) to `hostname`, then `display_name` (case-insensitive, short name). It runs against the cached `/monitors` list, `SERVER` monitors only. An identifier matching several monitors falls through to the next identifier; only when every identifier is ambiguous or unmatched does it give no match, with a note naming the ids. This is Orion's rule: another machine's numbers are worse than none. The same function serves the VM keys, the status check and the metric source's `ip` / `host` matchers (below), so the VM page and Nubi cannot disagree.
- **Wiring.**
  - `FetchMetricUtilisation` gets a `site24x7` case that answers the `vm` and `vm_fleet` kinds. Kubernetes kinds get the note "Site24x7 monitors servers, not Kubernetes workloads".
  - `vmMetricsSupported` gains `site24x7`. `vmHostCardSupported` excludes it, because its alerts already carry the PR 2 cards.
  - `vmMetricsUnsupportedNote` lists Site24x7 among the providers that work.
  - `CheckVMMetricsStatus` routes `site24x7` to `s247VMStatus`, as `sl1VMStatus`. It never sends the node-agent PromQL.
  - `utilisationEmptyReason.js` is checked for a provider-named branch; it needs none if the notes carry the reason.
- **Fleet and status read: one call.** Verified 2026-11-22 on a resumed monitor: `/current_status/type/SERVER` returns, for each up server monitor, `attributes: [{attribute_key: "cpu", attribute_value: 6.5, unit: "%"}, {"mem": 19.01}, {"disk": 13.51}]` and `last_polled_time`. A suspended monitor has neither. One cached call (5 minutes) answers the fleet keys and the status card for every VM, however many there are. The VM list polls every 60 seconds (`VmInventory.tsx`); the 5-minute cache answers four of every five polls.
- **Status meaning.** Connected when at least one matched monitor's `last_polled_time` is within 15 minutes **and** it carries a CPU or memory value, as SL1's "a sample in the last 15 minutes". The value matters: Site24x7 keeps polling a down server and moving `last_polled_time` on, with every attribute `"-"`. In the E2E, an agent stopped 19 minutes earlier still had a poll time a minute old, and the first build read Connected.

### Metric source (`site24x7_metrics.go`), for Nubi and later Query Metrics

- **Names** are the five `table_data` attributes; values are read from `table_data`, never a chart column. The catalog is a fixed table offered only for `SERVER` monitors.
- **Query form:** `CPUUSEDPERCENT{monitor="PRD-WEB-PORTAL01"}`, or with `monitor_id`, `ip` or `host` in place of `monitor`. `ip` and `host` resolve through `s247MatchMonitor`, so Nubi can name a VM by the IP it sees in VM chat.
  - It is parsed with the existing `promQLParser.ParseMetricSelector`: the names are valid identifiers, and `sum(` / `rate(` fail in the parser.
  - Only `=` is accepted, and a selector needs at least one of `monitor`, `monitor_id`, `ip` or `host`. All of them must resolve to the same single monitor.
  - At most 4 selectors per request. Each selector's failure goes in its own result's `Error`.
- **Refusals are errors, never an empty success:**
  - a `monitor` name matching several monitors (the error names their ids, so the next query uses `monitor_id`);
  - a non-`SERVER` monitor;
  - an unknown name;
  - `!=`, `=~` or `!~`.
- **Labels offered:** `monitor`, `monitor_id`, `ip` and `host`; each alone identifies a monitor. Series carry all four plus `server_type`.
- **Label values** come from the cached `/monitors` list and honour `label_matchers` and Nubi's `filter`. `tool_prometheus.go` pushes the filter to the provider for `site24x7`, as it does for `sciencelogic`, so a monitor past the value cap is still found.
- **Operators:** `_eq`. `WrapAggregate` refuses, as Orion's does.
- **Window:** ≤ 24 h raw; ≤ 30 days hourly; longer is cut to 30 days with a note. Instant reads the last 15 minutes raw and returns the newest sample. Points are returned as Site24x7 sent them, with no resampling, which is what makes "matches the report" true.
- **Which connection:** `core.PickServerReachableIntegration(sc, accountId, core.DefaultMetricsProvider, rows)`, as `GetOrionConfigFor`. With several Site24x7 connections linked, the one marked default for metrics wins. `GetSite24x7ConfigForAccount`, which refuses two linked connections, stays the evidence cards' resolver.
- **The default checkbox applies to VM accounts only, enforced where it is written.** For a user integration, the checkbox writes one value to every linked account (`integration_config.go`), and `writeAccountDefault` clears every other integration's flag on each account it sets. PR 2 asks admins to link the connection to every account the webhook routes to, which may include a Kubernetes cluster. Ticking the box would therefore wipe that cluster's own chosen provider, and unticking would not restore it.
  - So the save path consults a small registry in `integrations/core`, `defaultAccountTypes[integrationType][column]`, holding `site24x7` → `default_metrics_provider` → `{vm}`.
  - For a restricted pair, one query reads the linked accounts' `account_type`. The flag is written only for allowed accounts; other accounts, and other integrations' flags on them, are untouched.
  - The resolver has no special case.

### Quota: a chunked, coalescing cache

The API budget is about 200 calls a day per monitor (support KB; a newer FAQ says no limit; never observed on the trial). One performance call returns one attribute of one monitor.

**Measured on the trial (2026-11-22):**
- One raw call for a 24-hour window returned every poll. On a dense day it gave 227 rows, the same rows and values as seven one-hour calls over the same span.
- The newest raw sample was 2.5 minutes old. Two raw rows can share one timestamp.
- Hourly buckets are stamped at the account's local hour (IST: :30 UTC). The current hour's bucket changes until the hour ends.

**Chunk rules**
1. Series are stored in chunks keyed by integration, credential hash, monitor, attribute, unit and chunk start. Raw data uses 1-hour UTC chunks; hourly data uses 1-day UTC chunks. A bucket belongs to the chunk holding its timestamp.
2. A request is widened to chunk boundaries before anything is fetched. The chunks it lacks or holds stale are fetched as one contiguous span, **split into calls of at most the measured span**: 24 hours raw, 30 days hourly. Each answer is split by timestamp and stored. A cold 24-hour read is at most 2 calls; a refresh re-reads only the open tail.
2a. **Rows are kept as Site24x7 sent them.** An exact duplicate (same timestamp and value) is collapsed. Two rows with one timestamp and different values are both kept, in API order. The acceptance 1 diff applies the same rule.
3. Each stored chunk records `fetched_at` and its expiry, inside the value (the default `in_memory` cache ignores per-key TTLs).
4. **A chunk is frozen (kept 24 hours) only if it was fetched after its end plus the settle time:** 15 minutes for raw (6× the measured lag, and over the agent's 5-minute check frequency), and 1 hour 15 minutes for hourly (the last bucket covers the hour after its stamp). Any other chunk keeps for 2 minutes.
5. **An empty answer is never frozen.** A chunk with no points keeps for 2 minutes whatever its age, because a stopped agent, a suspended monitor and a failed read all look alike.
6. **singleflight per monitor, attribute and unit**, not per span. A second caller waits, then re-checks the cache, so the VM tab and Nubi asking at once make one call. The shared fetch runs on a detached context (`context.WithoutCancel`, 30-second timeout), as PR 2's token mint and SL1's fleet read do, so a caller navigating away does not cancel it for the others.
7. There is no manual invalidation. A credential change starts a new key, and the longest wrong answer possible is a frozen chunk that was fetched after the settle time yet still incomplete. That needs a batch later than 15 minutes, which was not seen.

**Other caches:** `/monitors` for 10 minutes; `/current_status/type/SERVER` for 5 minutes.

**Every call is logged** (`site24x7: api call`, with integration, path, status and duration; never the query or token), so the allowance spent can be counted from the api-server log.

**Per pod.** With no Redis (`CACHE_PROVIDER` unset on on-prem installs without `redis.enabled`), every cache and singleflight is per pod, so N API pods can make up to N times the calls. This is a stated limit. Worker pods read no metrics.

| Use | Calls |
|---|---|
| VM list open all day (polls every 60 s; fleet gauges + status) | 288 a day per pod, for any number of VMs |
| A VM's Metrics tab, 24 h, cold | 2–4 (CPU, memory; a window widened past 24 h is split) |
| The same, refreshed later | 2 (the open tail) |
| A Nubi run (≤ 10 tool calls) | ≤ 10, fewer where chunks are cached |

The first row is the floor while anyone keeps the VM list open: one server monitor's whole allowance (200) is below it, and two monitors' (400) above it. Whether `/current_status` counts against the per-monitor pool is unknown. The PR records the observed spend (acceptance 8), and the 5-minute fleet cache is the one constant to raise if it does.

### Breakers: interactive reads never silence alert cards

- PR 2's breaker store stays where it is (`eventrule_action_site24x7.go`), with its keys and durations unchanged. New callers (metric source, VM keys, VM status, Nubi) read through it, under the rules SL1 on main uses (`lookupOnly` / `authBreaksOnly`):
  - Every caller respects an open breaker.
  - **Refused credentials** trip the integration-wide breaker, whoever sees them first: they are facts about the client.
  - **A quota refusal seen by an interactive read** (metric source, VM keys, status, Nubi) opens an interactive-only hold for 5 minutes, which interactive reads respect and cards do not. **A quota refusal seen by a card** opens the integration-wide breaker, as in PR 2. So no interactive read can pause cards through a breaker. If the shared pool really is exhausted, cards meet Site24x7's own refusal and show the PR 2 quota notice. No local rule can prevent that; the fleet cache and the chunk rules keep interactive spend small.
  - An interactive timeout or unreachable error never trips the card's per-account unreachable breaker; the error shows only in the request that met it.
- **Breaker state is per process.** API pods and `SERVER_ROLE=worker` pods do not share it, which the spec now says plainly.
- **Unobserved quota answer:** `site24x7client` maps only HTTP 429 to `ErrQuota`. A different "over quota" shape would surface as "not readable" and pause nothing. It stays unverified until a real answer is seen, and the PR says so.

### Registration

- **api-server:**
  - `getMetricsSource` case `site24x7`.
  - `explicitDefaultOnly["metrics"]`: the integration is already linked to accounts for webhook routing, so it must never be picked by elimination.
  - `allProviderCaps` (`SupportsRawQuery`).
  - `RightsizingUnsupported`, so no pod query reaches it.
  - `core.DefaultMetricsProvider` in the integration schema: the standard checkbox, and the switch that turns all of the above on for an account.
- **llm-server:**
  - `agent_site24x7_metrics.go`, a clone of the SL1 agent with the five names, the one-monitor selector and the refusals.
  - A `newMetricsAgent` case, and refusal of AI query generation.
  - `vmMetricsFromSL1` generalised to a provider set, with a Site24x7 prompt block.
  - `nbctlServedProviders` and `nbctlQueryLanguages`.
  - The capability catalog (pass-through, read-only), `tool_account_scopes.go`, and the provider-listing tests.
- **Not in PR 3** (the Kubernetes-screen follow-up): `LogQueryBuilderAutocomplete.jsx` and `LogGenerateQuery.js` lists, `metrics_query_site24x7` query history and its `module_check` migration. The registry audit will list these as the open metrics-scope gaps until then.

### Acceptance (PR 3)

All of it is on the VM test-bed account, with Site24x7 set as its default metrics provider, the trial VM running and its monitor resumed.

1. **Point for point:** the VM page's CPU % for the matched VM over 24 h has the same timestamps and values as Site24x7's Performance report for that window. A script diffs the `get_vm_metrics` answer against a direct API read.
2. **Keys:** CPU % and memory % render; every other VM key carries its note; the fleet view shows both VMs' latest values.
3. **Status:** the card says Connected. With the agent stopped for over 15 minutes it says Not reporting, not Connected.
3a. **Default scope:** start with a Kubernetes account that has its own user-marked metrics default and is also linked to the Site24x7 connection. After the box is ticked and saved, that integration is still the cluster's default in `integrations_cloud_accounts`, its Query Metrics still uses it, and the VM account's flag is set. Covered by a test on the save path (`restrictDefaultAccounts`, mocked database). It is not checked on dev, where it would mean linking the connection to a shared cluster account.
4. **Identity:** a VM with no matching monitor gets "no Site24x7 server monitor matches …", and two monitors with one IP give the ambiguity note (unit test).
5. **Nubi:** in VM chat, "what was this VM's CPU over the last day and when did it peak", asked on a VM whose Nudgebee name differs from its Site24x7 display name, answers with the report's peak time and value. The tool calls go to Site24x7 by `ip` (llm-server run locally).
6. **Source contract (RPC):** a wrong monitor, a URL monitor, a duplicate display name and `!=` each give a per-result error; a 7-day window is hourly.
7. **Cards are safe:** an interactive timeout and an interactive 429 each leave the next alert's cards unaffected (unit tests on the breaker rules).
7a. **Chunks:** unit tests for widening to boundaries, the settle rule, never freezing an empty chunk, duplicate timestamps, and two concurrent callers making one call.
8. **Quota:** the calls spent by steps 1–5 are counted from the request log and recorded. Re-reading step 1 within 2 minutes makes no call; after 2 minutes, one call per attribute.

### Not in PR 3

- Query Metrics, Builder, dashboards and query history for Site24x7: the Kubernetes-screen follow-up.
- URL monitors' response time (no named series), per-core and per-partition series, disk bytes.
- AppLogs and Nubi logs: PR 4, #44940.

## PR 4: Site24x7 AppLogs on the VM Logs tab

Issue: #44940. Stacked on PR 3 (#44967). `/challenge`: round 1 REVISE, round 2 PROCEED with the amendments below folded in. The user chose this cut on 2026-11-23: **the VM Logs tab and its status only**, opt-in. The alert "Host logs" card stays off for Site24x7, and Nubi logs on VM accounts become their own PR for every provider, since no VM account has a logs tool today, Orion's included. Analog: Orion's Log Analyzer source (`orion_logs.go`).

### What Site24x7 answers (verified on the trial, 2026-11-23)

`GET /applog/search/{start}/{end}/{from}-{to}/{asc|desc}?query=<q>`, read scope only.

- **Time.** `start` and `end` are `DD-MM-YYYY HH:mm:ss` in the **Site24x7 account's time zone**. The answer names that zone (`"timezone": "Asia/Kolkata"`); no other read API exposes it. Epoch and ISO forms are refused or come back empty. Each row carries `_zl_timestamp`, epoch milliseconds, which is exact.
- **Paging.** `from-to` is 1-based; 1–1000 was served whole, and both `asc` and `desc` work. `numFound` gives the total.
- **Rows.** Custom log types carry the fields of their pattern in lower case (`host`, `process`, `message`), plus `_zl_*` metadata. The built-in **Infrastructure Events** log type (on every account, and the only one a fresh account has) carries `monitorid`, `ipaddress`, `sourcename`, `severity`, `eventtype`, `layer` and `message`, with no `host`.
- **A query must start with one log type**, by its display name: `logtype="NB Syslog" and …`. A query without one is refused (HTTP 500).
- **Log types are listed** by `GET /applog/logtypes` (custom ones only; Infrastructure Events is always there), each with its `log_pattern` (`$DateTime:date$ $Host$ $Process$: $Message$`), whose `$Name$` tokens are its fields in lower case.
- **The zone is named by any answer for a past window, even an empty one**, but not for a window in the account's future.
- `groupby` returns no values through this API, so distinct values cannot be read from it.
- **AppLogs need the `Site24x7.Operations.Read` scope.** With only `Admin.Read` and `Reports.Read` (PR 2's scopes) every `/applog/*` call answers 401. Found in the E2E: the spike's own helper had always asked for more scopes.
- **The log profile's time zone decides each row's timestamp.** A profile set to IST on a server that logs in UTC files every line 5.5 hours early. This is customer configuration; the setup guide says to match it.

**Operators, probed on 18 marker lines among 2,012 rows:**

| Query | Result | Use |
|---|---|---|
| `f="v"`, `f!="v"` | exact, **case-sensitive** | `_eq`, `_neq` |
| `f in("a","b")`, `f notin("a")` | as documented | `_in`, `_nin` |
| `f CONTAINS "v"` | **whole tokens**, case-insensitive (`alph` finds nothing; `p.yment` works) | `_icontains` |
| `f NOTCONTAINS "v"` | the complement of CONTAINS | `_nicontains` |
| `f STARTSWITH "v"` | works | `_starts_with` if the vocabulary has it; else not offered |
| `f LIKE "a*b"` | `*` wildcard, **case-sensitive**, first 100 characters only | `_like` (with `%` rewritten to `*`) |
| `and`, `or`, `( )` | work | `_and`, `_or` |
| `not ( … )`, `DOES NOT CONTAIN`, `NOT CONTAINS` | **200 with no rows: a silent wrong answer** | never sent |
| two log types (`or`, `in`) | **empty, or refused** | never sent: one call per log type |
| a field the log type lacks (`=`, `CONTAINS`) | **200 with no rows** | never sent: the type is skipped |
| `message CONTAINS "ERROR"` / `LIKE "*error*"` / `LIKE "*ERROR*"` | 10 / 8 / 0 rows | no case-insensitive substring exists |

### Opt-in only

- `explicitDefaultOnly["logs"]` gains `site24x7`. A linked Site24x7 connection serves logs only where it is marked `default_log_provider`; it never becomes a candidate by elimination, so an account with one log store keeps it. Test: linked but unmarked, the account's provider is unchanged.
- `core.DefaultLogProvider` joins the schema, and `defaultAccountTypes` gains `site24x7` → `default_log_provider` → `{vm}`.
- **Logs use a token of their own.** A logs session asks for `LogsScopes` (PR 2's scopes plus `Operations.Read`) on a token keyed apart from the metrics and card token. So a Self Client that cannot be granted `Operations.Read` loses logs only.
  - A credential refusal on a logs read opens a logs-only hold, with the message "the Zoho Self Client needs the Site24x7.Operations.Read scope". It never trips the integration-wide breaker the cards respect.
  - With the log-provider box ticked, Test Connection also reads `/applog/logtypes` with those scopes and says so if it fails.
- **The session takes its scope.** `openS247Session(ctx, account, scope)` picks the connection marked default for that signal (`PickServerReachableIntegration` with `DefaultMetricsProvider` or `DefaultLogProvider`); the config cache key includes the scope. All PR 4 reads are interactive, so PR 3's rules apply unchanged. That includes a `logs` action someone configures on an event rule by hand, which reaches the source from a worker; it is explicit configuration, so it is accepted as interactive.
- **The Host logs card is off for Site24x7.** `canAutoExecuteLogsForVM` asks `vmHostLogsCardSupported(provider)`, false for `site24x7`, beside PR 3's `vmHostCardSupported`. A Site24x7 alert keeps PR 2's monitor-data and alarms cards. Turning the card on is a later decision, once AppLogs' share of the API allowance is known.

### Log source (`site24x7_logs.go`)

- **The query is Site24x7's own language.** The canonical where clause renders to it, per log type. Code mode takes one query as typed, after a check, token-aware and outside quoted values, that it names exactly one `logtype` and has no bare `not` (`notin`, `NOTCONTAINS` and a quoted "cannot" pass).
- **The source speaks canonical names.** `GetLabelMapping` holds aliases only (`content`, `body`, `_body`, `log` → `message`; `node`, `hostname` → `host`; `level` → `severity`), because `FetchLogs` applies one flat map before the source sees a clause and reverses it onto rows. The source then resolves each canonical name to a field of each log type.
- **Fields per log type.** Custom types: the `$Name$` tokens of their `log_pattern`, lower-cased. Infrastructure Events: a fixed list (`message`, `severity`, `sourcename`, `ipaddress`, `monitorid`, `eventtype`, `layer`). Its rows are returned with `host` set from `sourcename`; probed: `sourcename="PRD-WEB-PORTAL01"` matched 5 events of that server. A canonical name maps to the first field the type has:

| Canonical | Field, by preference |
|---|---|
| `message`, `content`, `body`, `_body`, `log` | `message` |
| `node`, `host`, `hostname` | `host`, then `sourcename` (Infrastructure Events) |
| `app` | `process` |
| `level`, `severity` | `severity` |
| `ip` | `ipaddress` |
| `log_type` | (selects the types) |

- **A field a type lacks is never sent**, since Site24x7 answers that with an empty success. Per type, the clause is simplified first:
  - a positive condition on a missing field (`_eq`, `_in`, `_icontains`, `_contains`, `_like`) is false;
  - a negative one (`_neq`, `_not_in`, `_nicontains`) is true;
  - then `_and` and `_or` fold.

  A type whose clause folds to false is not read. If every type folds to false, the request fails naming the fields. So `{_or: [{host: X}, {severity: "Critical"}]}` reads syslog by `host` and Infrastructure Events by both. Refused: namespace, pod, container, service, cluster, trace_id.
- **Operators, with what each really does.** The shared operator catalog cannot carry per-provider text, so the Code-mode sample query and the setup guide state these semantics:

| Canonical | Site24x7 | Note |
|---|---|---|
| `_eq`, `_neq` | `=`, `!=` | case-sensitive |
| `_in`, `_not_in` | `in(…)`, `notin(…)` | |
| `_icontains`, `_nicontains` | `CONTAINS`, `NOTCONTAINS` | **whole words**, any case |
| `_nlike` with a bare value (no `%`, `*`) | `NOTCONTAINS` | what the Builder sends for a "not icontains" chip; `_nlike` with a wildcard is refused |
| `_contains` | `LIKE "*v*"` | case-sensitive substring, first 100 characters (the Builder's CONTAINS chip) |
| `_like` | `LIKE` (`%` → `*`) | case-sensitive, first 100 characters |
| `_and`, `_or` | `and`, `or`, `( )` | |
| `_not` over `_eq`, `_in`, `_icontains` | `!=`, `notin`, `NOTCONTAINS` | pushed down; any other `_not` is refused |
| `_ilike`, `_regex`, … | — | refused with a message naming the closest operator (`_icontains` for "contains, any case") |

- **Values** holding `"` or a backslash are refused (escaping is undocumented, and the probe did not behave as escaping).
- **Log types read:** those named by `log_type` (`_eq`, `_in`); otherwise every type of the connection (custom ones plus Infrastructure Events) whose clause does not fold to false. **More than 4 is refused**, with a message listing the types and asking for a `log_type`, rather than silently reading a subset: `FetchLogsResult` has no field for "some types were left out", and the Logs tab shows none.
- **Merged paging.** Each type is read for `offset + limit` rows (≤ 1000), the rows are merged by `_zl_timestamp` in the requested order, and `offset … offset+limit` is returned. `Total` is the sum of the types' `numFound`; `Truncated` is set when a type had more than it returned. `Query` holds one line per type.
- **Window and zone.** The zone is learned once a day per connection from a search over a past window: 40 to 14 hours ago in UTC wall-clock time, which is in the past for every zone. An empty answer still names the zone. If no zone comes back, reads fail with "could not learn the Site24x7 account's time zone", never with a guessed window. Rows are kept only if `_zl_timestamp` is in the window, and a window is at most 7 days. The zone is cached with its expiry in the value.
- **Labels:** the canonical names a connection's types can answer, plus `log_type`. Computed from the cached type list.
- **Label values:** `log_type` from the type list; `severity` from a fixed list; `host` and `app` from the latest 1000 rows of the last 24 hours of each type that has the field, one call per type (at most 4, most active first), cached 10 minutes, so the values are ones that exist in the logs. The request's own time range is ignored. The Builder accepts typed values, so a quiet host can still be entered. No values for `message`.
- **Results:** `OutputLog{Timestamp, Message, Labels, Severity}`, with `labels.log_type` set.
- **Caches:** the type list for 10 minutes, the zone for a day, label values for 10 minutes; results are not cached.

### Status (Agent Details → Logs)

`vm_logs_status` gains an optional `LogPresenceSource` interface. It is used when the source implements it, instead of a provider branch. Site24x7's version reads the 4 most active custom types (by `log_usage` in the type list) over the status lookback (10 minutes), with a one-row search each, cached for 2 minutes. It reports connected when any type has rows. Infrastructure Events do not count: they exist whether or not AppLogs ships. The card's copy ("holds logs from the last 10 minutes") holds as written.

### Registration

- `getLogSource` (`site24x7`, user), `allProviderCaps` (raw query on), `provider_ref_test.go`.
- App: `LogQueryBuilderAutocomplete` value-lookup list, `LogGenerateQuery`, a `QueryModeSwitcher` sample query (`logtype="…" and message CONTAINS "error"`), and `LOGS_PROVIDERS` in `setupRegistry`. The UI does change; there is no Site24x7-specific screen.
- No query-history module here: `log_query_site24x7` is added with `metrics_query_site24x7` in the Query Metrics follow-up's migration.

### Acceptance (PR 4)

On the VM test-bed account with Site24x7 as its default log provider, two trial log types shipping syslog and auth.log, and the profiles' zone matching the server:

1. **Same rows as Site24x7:** a Logs-tab query for the markers over 30 minutes returns the rows (time, host, message) a direct search returns. A 2-hour read with no `log_type` merges both types and Infrastructure Events in time order. Page 2 does not repeat page 1.
2. **Operators:** each advertised operator matches the direct search's count. The playbook's partition invariants hold for `_eq`/`_neq`, `_in`/`_not_in` and `_icontains`/`_nicontains`, the last also through the Builder's `_nlike` chip. `_not` over each pushed-down operator equals its negation. An `_or` over a field only one type has reads both types.
3. **Refusals:** each of these fails with a message, never an empty success:
   - a field no type has;
   - two log types in Code mode;
   - `not ( … )`;
   - `_ilike`, and `_nlike` with a wildcard;
   - a value with a quote;
   - a window over 7 days;
   - more than 4 types with no `log_type`.
4. **Opt-in:** an account linked to Site24x7 but not marked keeps its logs provider (unit test); a VM host alert on a Site24x7-logs account gets no Host logs card (unit test).
5. **Status:** Agent Details → Logs says connected while the agent ships, and not once it stops for 10 minutes.
6. **Quota:** the calls spent by steps 1–3 and 5 are counted from the call log.

### Not in PR 4

- Nubi logs on VM accounts, for every provider: its own PR.
- The Host logs card for Site24x7 alerts.
- Query history for Site24x7 logs (the Query Metrics follow-up adds its module).
- Log groups and counts; configuring log types from Nudgebee.

## Acceptance (PR 1)

1. **Unit tests**, using real trial payloads as fixtures (scrubbed of tags and IPs):
   - fire, repeat, recover, and re-fire identity;
   - `MONITOR_ID` as a number and as a string, with values above 2^53;
   - the status table: every sequence of DOWN / TROUBLE / CRITICAL / UP ending in UP leaves no open event. Tested on the parser's output and against a real database (DB-gated test);
   - TROUBLE → DOWN → UP opens two events and closes both;
   - a late DOWN retry after UP leaving its event closed;
   - a delayed TROUBLE(T1) processed after a newer DOWN(T2) leaving the down event open (end time = `ALERT_TIME`);
   - `SkipResolvedReplay` returning true;
   - command lines never reaching the description;
   - each required field rejected by name;
   - priority table;
   - `instance` set from `IPv4`;
   - description bound;
   - the registry tests: firing identity, label help, aggregation key.
2. **Dev, live trial.** The trial's webhook points at dev.
   - A CPU threshold alert on PRD-WEB-PORTAL01 opens one event linked to the VM on the test-bed account, with the top process in its description, and UP closes it.
   - An agent stop opens a separate "down" event, and the agent start closes it.
   - A CPU alert left firing, then an agent stop, then the agent start: two events, a CPU one and a host-down one with its own investigation, both closed at the end.
   - Then the three unverified cases above.
3. **Registry audit** `provider_registry_audit.py --ref HEAD` reports no gap for `site24x7_webhook` that PR 1 owns.

## Rollback

PR 1 adds a webhook type and touches no shared path. To roll back, revert it; webhooks already configured in Site24x7 will get 404s until it is removed there.
