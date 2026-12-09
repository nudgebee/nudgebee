# ScienceLogic SL1 (Skylar One) integration

Ticket: #42963. A service provider's single SL1 instance monitors 200+ customers, each an SL1 *organization*, and its events need to become Nudgebee events, routed per customer and investigated.

## Scope

| Piece | Status |
|---|---|
| **Alerts in** — `sciencelogic_webhook`, pushed by an SL1 Run Book Snippet | This spec (PR 1) |
| **Device metrics on SL1 alerts** — the `sl1_device_metrics` auto-action attaches the alerting device's recent SL1 metrics to the event | PR 2a (section below) |
| SL1 as a selectable metrics provider (query language for the AI) and VM utilisation keys | Planned (2b, 2c); re-challenged after 2a is in use |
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

## Device metrics on SL1 alerts (PR 2a)

When a firing `sciencelogic_webhook` event carries `sl1_device_id`, the `sl1_device_metrics` auto-action reads that device's recent metrics from SL1 and stores one evidence card: charts in the UI, and in the investigation prompt up to four summary lines ("SL1 CPU Overall Usage % on web-01: latest 81.0%, avg 71.0%, max 92.0% (17:40–17:50 UTC)") plus each series' first / min / max / last.

**Credentials.** A separate `sciencelogic` integration (Observability → ScienceLogic SL1): URL, user + password or API key, TLS skip, and connection mode. The action reads it tenant-wide, so it works for every account an SL1 alert reaches, linked or not. (Since 2b-1 it is also a metrics provider; see below.)

**Who may see which device.** The action reads only the device the alert names. The alert is already in the account (routed there by the webhook's account mapping), which is the permission; no organization list is consulted.

**What is read.** Device performance index, then at most 8 presentations from a fixed catalog (Linux, Windows Server, VMware VM, Kubernetes node and workload, AWS EC2), over the alert start − 60 min → now (at most 6 h), raw 5-minute data. Units SL1 does not report are converted only where verified (Linux and VMware memory KB → bytes; Kubernetes node "CPU Cores" millicores → cores); others are labelled "as reported by SL1". Up to 4 indexes (cores, disks, interfaces) are charted separately; more reduce to avg + max (percentages) or a sum.

**Load on a shared SL1.** One index call and at most 8 data calls per alert, 10 s each, 4 at once; the whole action ≤ 20 s and within the enrichment budget. A second alert on the same device within 2 minutes reuses the card. A rejected credential (401/403) stops calls to that SL1 for 5 minutes for every account; an unreachable SL1 or a timeout stops them for 5 minutes for the account that hit it. Any other SL1 answer (404, 429, 5xx), and a request that waited for a slot and never left Nudgebee, stop nothing. At most 4 requests are in flight to one SL1 per process (`SL1_MAX_CONCURRENT_REQUESTS`); with the API and worker deployments that is 4 × processes cluster-wide.

**On-prem SL1 (beta).** In `vm_agent` mode requests go through the forager of the service provider account (`owner_account_id`; for an integration saved before that field existed, its one linked account), for every alert and every query, whichever account asks. The forager defines the SL1 datasource locally (as for Orion); nothing is pushed. It stays beta until a forager run proves it forwards the per-request `Authorization` header.

**When there is no card, or a notice instead.** No `sciencelogic` integration → no card. Non-device entities (business services) → no card. SL1 unreachable, credentials rejected, or no catalog metric with data → a short notice card saying which.

## SL1 as a metrics provider (PR 2b-1)

An account can use ScienceLogic SL1 as its metrics provider. The AI investigation then reads any device the account may see, not only an alerting one.

**Linking and the default.** The one `sciencelogic` integration is linked to the service provider's own account and to each customer account that opts in. SL1 is never chosen as an account's metrics provider on its own (`explicitDefaultOnly`): an admin ticks the dialog's default metrics provider checkbox, which, as for every integration, makes SL1 the default of every account selected in the form when it is saved. To keep some linked accounts on their own store, link them in a separate save with the box unticked, or set their default elsewhere afterwards.

**Who may see which device.** `owner_account_id` (the service provider's account, which must be linked) reads every organization. `organization_account_mapping` lists the SL1 organizations each customer account may read: `[{"account_id":"…","organization_ids":["4"]}]`. A linked account with no entry reads nothing and is told so; an entry for an account that is not linked does nothing. Device lookups ask SL1 for the account's organizations, and Nudgebee then compares every returned device's own organization exactly; SL1's filter is never the check. A device the account may not see is reported exactly like one that does not exist.

**Editing it in the form.** Under Advanced Settings the dialog shows one card per account selected in the form, by name, so nobody needs an account, organization or cluster ID. A customer card picks SL1 organizations; a Kubernetes account's card (and the service provider's) also picks its cluster, from only the clusters in the chosen organizations. The choices are read from SL1 through the form's option loaders (`listSL1Organizations`, `listSL1Clusters`, `integrations/sciencelogic_options.go`) once Test Connection has passed, or on opening a saved integration. Directly, they use the form's URL and login; a password the user did not re-type is taken from the saved integration only while the URL is the saved one. Through a forager they use only the saved integration (its service provider account and datasource), so they load after the first save. The cards write the same JSON as before: an account taken out of the selection loses its entry, and a customer with no organization has none.

**Query language.** One selector, PromQL-shaped so the existing tools carry it, with no functions:

```
sl1{device="web-01", app="Linux: CPU Performance", presentation="CPU Overall Usage %"}
```

`device` (exact SL1 name) and `presentation` are required; `app` separates a presentation name several Dynamic Applications share. At most 4 selectors per request; raw data, clipped to the last 24 h. Label values list the account's devices (filtered on SL1, at most 500), or one device's apps and presentations with their units. Ordinary PromQL and aggregates are refused by name.

**In the Query Metrics Builder** (see the 2026-11 Builder entry in `docs/architecture-decisions.md`), metric names are SL1's own presentation names from SL1's GraphQL metric list, e.g. `CPU Overall Usage %{device="web-01"}` (the name is everything before the first `{`). Labels are `device`, `app`, `parent_device`, `root_device` and `device_class` (SL1's class description); the operator is `=` only, and the Builder's `_eq` label matchers are accepted. A query still reads exactly one device; when a name is shared, the error names the labels that tell the devices apart.

**Where it is used.** llm-server's `sciencelogic_metrics` agent (discover the device's presentations, then query), reached through the `metrics` agent for any account whose provider is SL1, and from the VM orchestrator for VM accounts whose provider is SL1 (no other VM account's tools or prompt change).

**Pages and jobs.** Nudgebee's VM and Kubernetes pages and the Kubernetes alert metrics card ask for utilisation keys. SL1 answers the Kubernetes ones and, for VM pages, CPU and memory as percentages (both below). Rightsizing, KRR scans and volume analysis refuse an SL1 account with a stated reason (SL1 has no per-pod or per-container series), and CPU forecasts already refuse providers they do not support. No request is ever routed to another metrics store.

**Health.** SL1 is checked like every other metrics provider: the provider-status cron probes a Kubernetes account's default provider every 10 minutes through `TestIntegrationConnection`, which runs SL1's `ValidateConfig` (its probe is cached for a minute per configuration, so many accounts cost one call). The result shows in the provider-status view and the integration's Health column. One difference: a failing or recovered notice for SL1 goes to the service provider account (`owner_account_id`), naming the cluster it failed for, never to the customer's account; with no owner set, nobody is notified. Accounts that are not Kubernetes clusters get no SL1 status, as for every provider, and through a forager the check is the URL shape only.

**Rollback.** There is no feature flag. To back 2b-1 out, revert it and clear the SL1 default flags, or the accounts that had SL1 as default will have no metrics provider:

```sql
UPDATE integrations_cloud_accounts ica SET default_metrics_provider = false
FROM integrations i WHERE i.id = ica.integration_id AND i.type = 'sciencelogic' AND ica.default_metrics_provider;
```

## Kubernetes pages from SL1 (PR 2c)

A Kubernetes account whose metrics provider is SL1 shows SL1's numbers on its workload pages, node list and detail, and cluster overview, and on alert metric cards about a workload.

**Which cluster.** The account's entry in Organization access names its SL1 cluster: `{"account_id":"…","organization_ids":["4"],"cluster_device_id":"424"}`. The service provider account may have an entry with only `cluster_device_id`. Without one, every key says so. The cluster's devices are read with one SL1 GraphQL call (`devices(search: {componentRoot: …})`, cached a minute per integration and cluster); REST has no hierarchy fields. The cluster device and every device under it must be in an organization the account may read, checked on every request.

**How a request finds its device.** A workload is the controller with that name, kind (Deployment, Stateful Set, Daemon Set, Job; any of them for `workload`) and namespace (its SL1 parent). Nodes are matched by name, so this assumes SL1's node device names are the Kubernetes node names (true on the trial; the live test checks it). The node list's `n1.*|n2.*` is matched as a regex, capped at 50 nodes. Cluster keys read the cluster device and the sum of its nodes.

**Units.** SL1's REST API gives no units (its GraphQL metric list labels some). These were derived from SL1's own numbers on the trial's one-node cluster (SL1 12.3.14, Kubernetes PowerPack), each against an independent figure:

| SL1 presentation | Unit | Evidence |
|---|---|---|
| Controller Pod Performance / CPU | cores | all workloads sum to 5.78 against the node's 6.14 cores used |
| Controller Pod Performance / Memory | MiB | the unit SL1's own GraphQL metric list gives it. The data cannot separate MB from MiB (5% apart); no trial controller is above its limit read as MiB but under it read as MB, so the label is not contradicted (`frontend` is above its limit either way: SL1 sums 43 pods for its 1 replica) |
| Controller Performance / Total CPU Resource Request, Limit | millicores | rke2-coredns 100/100, opensearch 1000 |
| Controller Performance / Total Memory Request, Limit | MB | every value is the published Mi × 1.048576 (checkout 20Mi → 20.97152) |
| Node Performance / CPU Cores | millicores | 6141 at 76.76% means an 8-core node |
| Node Performance / Memory Bytes | MiB | 11479.16 of 31556.8 MiB is exactly its 36.38% |
| Node Performance / CPU Utilization, Memory Utilization | % | answer `cpu_usage_percent` / `memory_usage_percent` per node; with usage they estimate the node's capacity (`cpu_total` / `mem_total` at node scope), which SL1 does not report |
| Cluster Performance / Total CPU Capacity, Requests | cores | capacity 8; requests 1.595 = the controllers' requests summed |
| Cluster Performance / Total Memory Capacity, Requests | MB | capacity 33089.74 = the node's 32314204 KiB in MB |
| Linux: Memory Performance / Physical Memory Size (on the node device) | KiB | 32314204 KiB = 33089744896 B, the cluster's Total Memory Capacity exactly; answers node-scope `mem_total` when SL1 also monitors the node as a Linux host |

Each of these presentations has one index (the PowerPack totals per controller, node and cluster). A presentation that comes back with several is reported, not summed.

**What is answered.**
- Workload: `cpu_usage`, `memory_usage`, `cpu_request`, `cpu_limit`, `memory_request`, `memory_limit`, and for Deployments and Stateful Sets `replica_defined`, `replica_ready`.
- Node: `cpu_usage`, `memory_usage` (summed over the matched nodes) and `cpu_usage_line`, `memory_usage_line` (one series per node, labelled `node`). `mem_total` is the node's Physical Memory Size where SL1 has it, otherwise estimated; `cpu_total` is always estimated (SL1 has no per-node core count).
- Node trends page (kind `node`, no node named): only `active_nodes`, one series per node, value 1, at each 5-minute slot the node reported its CPU Cores (polls floored to a shared grid, so the page's count per timestamp lines up). The other node keys still need a node name.
- Cluster: `cpu_total`, `mem_total`, `cpu_request`, `memory_request` from the cluster device; `cpu_real`, `mem_real`, `cpu_usage_trend`, `mem_usage_trend` as the nodes' sum per poll (each poll is matched with every other node's nearest sample within one polling interval, and left out if a node has none, so a missed poll never shows as a dip; a node with no samples at all is left out of the sum with a note); `p50_*`, `p90_*`, `max_usage_*` as that sum's percentile or maximum over the window.

**What gets a note.** Anything about a pod or container (SL1 has no pod devices): pod-scoped requests, `*_by_pod` keys, and the alert cards that ask about a pod, which are most of them. Namespace totals (namespace devices carry no data). `pod_count` and `no_of_pods` (SL1's counts include ended pods: 113 pods against a 110-pod capacity on the trial, and 43 for `frontend`'s 1 replica). Cluster `cpu_limit` / `memory_limit` (SL1 has none; the overview shows "-"). Rollouts and CronJobs. Windows over 24 h are cut to the last 24 h with a note. Rightsizing, forecasts, HPA and overcommit still refuse SL1.

**Load.** A workload page is one index read (cached ten minutes per device) and one data read per key. A node list costs one data read per node and key. These share the integration's per-process request slots with alert evidence; a slot wait is reported as Nudgebee throttling, never as SL1 down.

## VM pages from SL1 (PR 2c-VM)

A VM account whose metrics provider is SL1 shows each VM's CPU and memory **as a percentage** on the VM list, the VM metrics panel and the VM summary card. SL1 reports a VM's CPU only as a percentage and knows no core count or memory total for most VMs, so it answers the percent keys `cpu_usage_percent`, `memory_usage_percent`, `vm_fleet_cpu_pct` and `vm_fleet_mem_pct`. The cores and bytes keys (`cpu_usage_line`, `cpu_total`, `memory_usage_line`, `mem_total`, their fleet forms) keep their units for every provider and come back empty from SL1 with a note. The percent keys are optional: every other provider leaves them empty without a note, so its pages and empty states are unchanged.

**Which device is the VM.** The first of these that names exactly one SL1 device in the account's organizations wins (`sl1Session.resolveIdentity`, `observability/sciencelogic_vm.go`):
1. The VM's IP (`filter.ip`). One IP on two devices, as with private ranges reused by two customers on one SL1, falls through to the next rule.
2. Its AWS instance id: the EC2 component device whose name ends in `: <instance id>` (`us-east-1f FL1-Linux-02: t3.xlarge: i-0bb…`).
3. Its name, case-insensitively.

A VM monitored both by an agent and as an EC2 component is two SL1 devices; the IP picks the agent's, which has memory. The answer, a miss included, is kept ten minutes.

**What each platform gives** (verified on SL1 12.3.14; each has one index there, and several are averaged):

| Platform | CPU % | Memory % |
|---|---|---|
| Linux agent | Linux: CPU Performance / CPU Overall Usage % | Linux: Memory Performance / Physical Memory Utilization |
| Windows Server | Microsoft: Windows Server CPU Performance / CPU Utilization | Microsoft: Windows Server Memory Performance / Memory Usage |
| VMware VM | VMware: VirtualMachine CPU Performance / CPU Usage Average Percent | VMware: VirtualMachine Memory Performance / Memory Usage Average (active memory) |
| Net-SNMP host | Net-SNMP: CPU / Overall CPU | Net-SNMP: Physical Memory / Physical Memory Utilization |
| AWS EC2 component | AWS: EC2 Instance Performance / CPU Utilization | none: EC2 reports no memory without an agent (note) |

Not shown yet, with a note: disk space and disk I/O, per-service data, absolute memory ("3.2 of 7.6 GiB", from Linux Physical Memory Size or Net-SNMP Total Physical Memory, through the bytes keys).

**The VM list and the status.** The list's gauges and the VM metrics status come from one fleet read per integration and account: the account's VMs from inventory, ordered by name and capped at 50 (with a note), each matched as above and read for its latest CPU and memory percentage in the last 15 minutes. Callers share the running read, which runs on its own deadline, and a read that worked is kept two minutes, longer than the list's one-minute refresh. Worst case per read: per VM one device lookup per organization (cached ten minutes), one presentation index (cached ten minutes) and two data reads, so at most 50 × (organizations + 3) calls cold and 100 warm, through the integration's four request slots. The status is connected when at least one VM has a sample in those 15 minutes.

**Breakers.** A slow or failed read on the VM pages does not pause the account's other SL1 use (alert cards, Nubi): only SL1 refusing the credential opens a breaker from them.

**Alert card.** The generic "Host metrics" alert card stays off for SL1; SL1 alerts carry their device and get the SL1 device metrics card.

