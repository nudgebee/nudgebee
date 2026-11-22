# Site24x7 integration

Epic: #44935 (original request #44132, PoC tracker #39781). Today, Site24x7 alerts reach Nudgebee only as email, through the `email-alert-ingest` workflow automation. This spec makes Site24x7 a native integration. Its alerts arrive by webhook and close on recovery. Investigations can read the monitor behind each alert, and later Nubi and the Metrics and Logs screens can read it too.

Every behaviour below was observed on a live Site24x7 account (India DC trial, 2026-11-22; spike #44936) unless it is marked **unverified**.

## Scope

| PR | Piece | Sub-issues | Status |
|---|---|---|---|
| 1 | **Alerts in**: `site24x7_webhook`, posted by Site24x7's own Webhook integration | #44937 (webhook type), #44943, #44947 (tile and setup steps) | This spec, in detail |
| 2 | **Monitor data on Site24x7 alerts**: a `site24x7` connection (region + Zoho OAuth) and an evidence card | #44937 (`site24x7` type), #44938, #44944 | This spec, in outline; challenged again before coding |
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

## PR 2: monitor data on Site24x7 alerts (outline)

**Connection.** A `site24x7` integration under Observability holds these fields:

- **Region:** one of 10 data centres. Each maps to an API host and a Zoho accounts host; JP, UK and AE use `app.`, and CA uses `zohocloud.ca`.
- **Client ID and client secret:** from a Zoho Self Client.
- **Refresh token:** optional.

**One grant ships first, chosen at PR 2's challenge:**

- `client_credentials` is proven on the trial and needs only id + secret, but Site24x7 doesn't document it.
- `refresh_token` is documented, but needs a one-time grant code.

The other grant can follow if a customer needs it. The Zoho Self Client must be used by Nudgebee alone, because the token cap is per client.

Scopes are read-only: `Site24x7.Admin.Read, Reports.Read, Operations.Read`.

Zoho caps a client at 10 access tokens per 10 minutes, and a token lives an hour. So one token per integration is cached through the existing Redis-backed `common.Cache*` and refreshed about 5 minutes before it expires, behind a single-flight lock. Pods never mint their own tokens.

Test Connection probes `GET /monitors` and returns pass/fail with Site24x7's own error text.

**Evidence card.** For a firing `site24x7_webhook` event, an auto-action reads that monitor's data in 2 API calls:

- the raw performance report from 30 minutes before the outage start to now (1-minute rows; CPU, memory, disk, load; per-core and per-partition series by label);
- the last 24 hours of `/reports/outage/{id}`.

**Bounding the calls:**

- The card is cached in Redis per monitor + outage, so a repeat, a second pod, or an escalation within the same outage reuses it.
- A per-monitor daily call budget is kept in Redis, default 40, which is 20% of Site24x7's documented ~200 calls per monitor per day. Over the budget, the event gets a short notice card instead of new calls. That leaves headroom for PR 3–5 and for alert storms.
- The quota itself has not been measured yet, and is measured on the trial before PR 2 merges.

Email-ingested events get no card. The email path is the one this epic replaces, and matching it would need lookups by monitor name, which is not unique.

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
