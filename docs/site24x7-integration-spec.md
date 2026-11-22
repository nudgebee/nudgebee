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
