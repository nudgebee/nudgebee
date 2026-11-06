# ScienceLogic SL1 (Skylar One) integration

Ticket: #42963. A service provider's single SL1 instance monitors 200+ customers, each an SL1 *organization*, and its events need to become Nudgebee events, routed per customer and investigated.

## Scope

| Piece | Status |
|---|---|
| **Alerts in** — `sciencelogic_webhook`, pushed by an SL1 Run Book Snippet | This spec (PR 1) |
| **Device metrics in investigations** — fetch the alerted device's CPU / memory / disk from SL1 during an investigation | Next; design pending (an Orion-style VM-page provider was REDESIGNed: nothing in Nudgebee lists that customer's VMs, so it would show nothing) |
| Topology import, acknowledge back into SL1, network-device metrics | Later |

## How SL1 sends an event

SL1 has no native webhook. A **Run Book action** of type **Snippet** (Python, run on the SL1 database server) builds the body from run-book variables (`EM7_VALUES`) and posts it. It is used twice:

- on an **Active Events** automation policy, with `STATUS = "firing"`;
- on a **Cleared Events** automation policy (runs exactly once, when an event clears), with `STATUS = "resolved"`.

The Snippet is generated in the integration's setup dialog (`buildScienceLogicSnippet` in `app/src/lib/webhookUrl.ts`). It sends the token as `Authorization: Bearer`, not in the URL.

## Contract (`POST /api/webhooks/sciencelogic`)

A flat JSON object of strings. A value SL1 could not fill (its literal `%x`, `None`, `null`, empty) is treated as missing.

| Field | Variable | |
|---|---|---|
| `status` | set in the Snippet | required: `firing` / `resolved` |
| `policy_id` | `%3` | required |
| `policy_name` | `%_event_policy_name` | the rule name; falls back to `SL1 event policy <policy_id>` |
| `organization_id` | `%o` | required — account mapping routes on it |
| `entity_id` or `entity_name` | `%x` / `%X` | one required |
| `event_id` | `%e` | the firing key; without it every firing shares one row |
| `entity_type`, `sub_entity_id`, `sub_entity_name` | `%1`, `%y`, `%Y` | `1` = device; sub-entity `0` = none |
| `severity` / `severity_text` | `%s` (0–4) / `%S` | 4,3 → High; 2 → Medium; 1 → Low |
| `organization`, `ip`, `message`, `url`, `counter`, `first_seen`, `last_seen`, `cleared_at`, `cleared_by`, `policy_external_id` | `%O %a %M %H %c %D %d %5 %4 %E` | optional; `url` must be http(s); `first_seen` used only as unix seconds |

A malformed body gets a 400 naming each bad field; SL1 shows it in the action's output (`EM7_RESULT`).

## Identity

- **Alert** (fingerprint = EventId): `sl1:<integration>:<policy_id>|<entity_type>:<entity_id>|<sub_entity_id>`. Entity ids are numbered per type, so the type is part of it. With no entity id, `name:<entity_name>` is used and labelled `sl1_identity=name_fallback` (a rename leaves the old event open). Likewise, with no sub-entity id the sub-entity's name is used (`name:<sub_entity_name>`), so two processes or interfaces under one policy stay two alerts (seen with real SL1 alerts delivered without `%y`).
- **Firing** (FiringKey): `event_id`. SL1 keeps it across repeats (the counter rises) and on the clear; a firing after a clear gets a new id, so it opens a new event linked in history.
- A clear closes the alert's open event by fingerprint.

## Which events become investigations

Every new event starts an investigation, and one SL1 feeds every customer through one tenant. So:

- a firing with severity 0 (Healthy — SL1's "outage ended" notices) is skipped;
- a firing below the integration's **Minimum severity** (`min_severity`: notice | minor | major | critical, default **minor**) is skipped;
- a clear always passes, so an event that was kept can close.

## Routing customers

Labels carry `sl1_organization_id` and `sl1_organization`. The existing webhook **account mapping** (rules shape: `{"rules":[{"match":{"sl1_organization_id":["4","9"]},"accountId":"…"}]}`) sends each organization to its account; one rule may list several ids; an unmapped organization stays on the integration's own account (make that a catch-all). Event rules are not written by the parser: native rule registration files them under the event's mapped account.

## Known limitations

- Two active SL1 events on the same policy, entity and sub-entity fold into one Nudgebee event; the first clear closes it while the other is still active, and the other's next repeat opens a new event.
- A clear that arrives late (a retried Cleared Events action for an earlier event) closes whichever event is open for the same policy, entity and sub-entity, because a clear closes by fingerprint; the same holds for the Orion webhook.
- If `%_event_policy_name` is not filled, the rule name falls back to `SL1 event policy <policy_id>` instead of rejecting the event.
- Verified against SL1 12.3.14 through its REST API, not yet through a Run Book Snippet: date formats inside `EM7_VALUES`, `EM7_RESULT`, and whether SL1 needs an outbound proxy.

## Acceptance

1. Unit tests: fire / repeat / clear / re-fire identity; duplicate rows; sub-entity and entity-type identity; name fallback; unresolved variables; each required field rejected; severity table and floor; account mapping on `sl1_organization_id`; registry tests (firing identity, label help, aggregation key).
2. Dev, with live trial alerts posted in the native body: an alert becomes an event with an investigation, its clear closes it, a healthy notice and a notice-level firing are skipped, a bad body gets a 400 naming the field, and an organization mapping rule routes to the mapped account.
3. The customer's dev SL1: the Snippet pasted into two Run Book actions repeats (2) with no bridge.
