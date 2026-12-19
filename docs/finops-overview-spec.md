# FinOps dashboard tab and one definition of spend windows — spec (v5)


## Review history

- **v1:** first draft.
- **Round 1 (v1):** `/challenge` **REVISE** (adversary + independent alternative). The alternative
  confirmed the core: only a server-side windows table can anchor windows to the data and give
  the agent the same row, and it is the same shape as the old monthly spend view. Fixes folded
  into v2: tenant pushed into the inner scans; a completeness rule for the newest day; YTD when
  the month has no data; the agent on the existing `/rpc/query` read path with per-currency
  output; permissions decided by the engine; no change to the shared `AnchorComponent`; v1 UI
  trimmed (anomalies, "Ask" buttons, provider stacking, currency switcher to v1.1).
- **Round 2 (v2):** `/challenge` **REVISE**. It verified the round-1 fixes (tenant pushdown via
  `locateBinaryFilter`, the system-context read path, the tab value, `since`) and found three
  more, folded into this version and marked *(r2)*:
  1. `current_date − 1` is not a completeness rule: CUR restates the whole month on every run
     (`usage_report_derive.go:129` `replacePreviousRuns`) and the collector treats yesterday as
     the last day it gets (`etl_usage_report.go:612`), so the newest stored day is always
     provisional → D is one day before the newest row (D2).
  2. The consumer moves were an unflagged cutover whose only safety was merge order → they sit
     behind the tenant flag with the old folds kept until GA, and PR A becomes purely additive
     (D3, Delivery).
  3. `updated_at` on resolutions is bumped by PR polls and value refreshes, so a 30-day window
     counts refreshes, not outcomes → v1's Results band is all-time, reusing the Resolutions
     tab's own query; a windowed view waits for a transition timestamp, which realized savings needs for
     its baseline anyway (D4).
  It also asked for one meaning of "spend" on the cloud-account card, an explicit statement that
  the old monthly spend view is untouched, and the agent's permission tightening called out
  (D2, D3).
- **v3:** this document. Round 2's required changes are applied as written, except fix 3,
  where the smaller option (drop the window) replaces the larger one (new column and five
  writer changes). Per the precedent in `docs/cpu-throttling-forecast-spec.md`, folding a
  REVISE's minimal fixes makes the verdict **PROCEED**, conditional on the mocks being approved.
  The architecture-decision entry is written when the spec is approved, not before.
- **v3 approved by the owner** (26 Oct), then reviewed by leadership:
  - stop at the dashboard; add a table view so technical users can scan every
    account and service for what needs action (MTD, YTD, projected, last month, top 5
    services, insights); don't build further until a new customer wants FinOps; put the
    engineering effort into agentic, autonomous actions through task-scoped bees.
  - "Overview" and "Summary" read as the same thing, so the tab needs another name;
    realized savings is P2; Nubi should answer these datapoints, including across accounts.
- **v4:** this document. Adds the table view (D9) and the agent's cross-account answers (D10,
  which absorbs v3's PR C), records leadership's scope, and leaves the tab name open. Pending
  `/challenge` round 3. The FinOps bee is tracked separately under the Worker Bees epic
  not in this spec.
- **Leadership prioritisation (26 Oct):**
  1. Ship Phase 0 and Phase 1, then stop. Phase 0 is a must, because today's rail shows a 29%
     drop that isn't real: fix the numbers first, then the tab. Two sprints; park the v1.1
     items too.
  2. A table view on the tab: one row per account, drilling down to services, with MTD, last
     month, variance, projected, YTD, top 5 services, open savings, and a "needs action" flag
     with a one-line insight. Read it from `spend_windows_v2` only; no new client-side fold.
  3. Park Phase 2 and 3 (budgets, commitments, efficiency score, showback, FOCUS) until a new
     customer wants FinOps, then build what they ask for.
  4. Put engineering effort into agentic actions through task-scoped bees. Realized savings
     moves to that track, because it proves our actions worked. Where
     possible, Phase 2 items become bees rather than tiles: anomaly triage, commitment
     expiry, untagged spend, weekly digest.
- **v5:** this document, rewritten to that prioritisation:
  - Phase 0 ships to every tenant (D3), with a one-release fallback to the current queries
    while the new table might not be served; only the tab is flagged.
  - `spend_windows_v2` gains a service grain and each account's biggest mover (D2), so the
    table view (D9) reads every spend figure from it and folds nothing in the browser.
  - Two sprints (Delivery). v1.1 and Phases 2–3 are parked; realized savings and the
    bee-shaped Phase 2 items belong to the agentic track, not this spec.
- **Round 3 (v4 changes):** `/challenge` **REVISE**, folded into v5 and marked *(r3)*:
  1. Extending `spend_summary` for top services would give the agent a third definition of
     "top services" (it groups by a resource join, drops non-positive rows, caps at 20 and
     ignores the completeness rule) → `spend_summary` stays untouched; the agent reads the
     service grain of `spend_windows_v2` (D10).
  2. An "all accounts" scope on a follows-target tool reads across accounts outside the
     resolver, and the engine does not narrow spend for namespace admins (spend tables have no
     namespace column) → a separate account-independent tool with an explicit `accounts`
     argument, and an engine gate that refuses namespace-only access to `spend` tables (D3,
     D10).
  3. The insights feed is mostly alert and recommendation cards (53 rules, 2 sourced from
     spend), so it would flag spend rows for pod crashes and double-count savings → dropped from
     the table; Kubernetes accounts do not expand into services; explicit row limit;
     `CustomTable`'s expand slot renders a nested table aligned to the parent's columns (D9).
  With these folded in, the verdict is **PROCEED** under the house rule, as in rounds 1–2.
- **Round 4 (v5 changes):** `/challenge` **REVISE**, folded in and marked *(r4)*:
  1. The "table not found" fallback has no typed signal: `/rpc/query` returns the same 400 for
     an unknown table, a permission refusal and a bad column, with a Go error dump as the
     message → replaced by an off-by-default kill switch and the merge rule (D3).
  2. `top_mover_*` on the default row groups every spend row by a JSON path the V999 covering
     index does not hold, on the hottest spend path, for every tenant → service-level columns
     are computed only when requested, and the service grain is bounded to two months (D2).
  3. The namespace gate sat on the wrong branch: the real exposure is a user who is account
     admin on one account and namespace admin on another, and closing it changes what they see
     on cluster pages → removed from this spec; tracked as its own bug (D3).
  4. `AccountScopeIndependent` means "no account-level data" and its stamp records one account
     → `spend_overview` gets a new multi-account scope kind instead (D10).
  Folded in, the verdict is **PROCEED** under the house rule.
- **Round 5 (agent PR):** `/challenge` **REVISE** on the agent plan, folded in and marked *(r5)*:
  1. The preloaded context is cached per account; read through the engine it would be
     authorised per user, so the first user's permissions would decide what everyone on the
     account sees, and it would lose its timeouts → it stays on in-process SQL, per currency.
  2. A permission refusal from one tool is routed around by its siblings (`spend_summary`,
     `spend_allocation` read the database with a free `account_id`) → the tightening is no
     longer claimed here; it moves with those tools, tracked separately.
  3. The new scope kind carries no mechanism and its stamp has no reader → no `spend_overview`
     and no new kind; `spend_forecast` gains `scope` and `by_service` (D10).
  Folded in, the verdict is **PROCEED**.

## Problem

1. **No tenant-wide FinOps view.** A FinOps owner opening Optimize sees a recommendation
   briefing (Summary) and lists. Spend over time, where it changed, and what the work has
   achieved are spread across per-account pages, the Home cards and Custom Dashboards.
2. **The same spend numbers are computed in five places, two ways.** Month-to-date, last month
   and projected month-end are folded client-side by the Optimize Summary rail
   (`listAccountsSpendSummary`), the Home account cards (`CLOUD_ACCOUNTS_OVERVIEW`), the cloud
   account summary (the old monthly spend view + `CloudCostSummary`), and the Kubernetes
   cluster summary (`GET_k8_SPEND_AGGREGATES`). The app projects `MTD × days_in_month ÷
   days_elapsed` (`lib/budget.ts`); the FinOps agent projects `MTD + trailing-7-day rate ×
   days_left` (`tool_spend_forecast.go`). They disagree for every account.
3. **The Summary rail's change badge is not like-for-like.** It compares a partial month with
   the whole previous month (`AccountClusterPane.tsx:149`, `useSummaryData.ts:497`), so it reads
   as a large drop late in every month whether or not spend fell.
4. **Both projections divide by days whose billing is not final.** Billing lands 1–2 days late
   and the newest day is restated on the next run, so every current formula under-projects.
5. **"Spend" has two meanings.** Four surfaces sum every non-credit row (discounts and Savings
   Plan negations included). The cloud-account card forecasts from positive rows only and
   labels `positive − credits` as "Net spend" (`CloudCostSummary.tsx:72-86`).

## Goal

1. One server-side definition of the monthly spend windows, the projection and the word
   "spend", read by every surface above and by the FinOps agent.
2. **Phase 0, first and for every tenant:** the existing spend screens move onto that
   definition, so the numbers agree and the rail's badge is like-for-like.
3. **Phase 1:** a new tab in Optimize (name to be decided) with spend, savings opportunity,
   results and a per-account table, built only from data we hold today; gated only if the owner
   approves a flag (D7).
4. Summary keeps its job and behaviour (default tab, drill-downs, e2e contract), except the
   rail's numbers, which Phase 0 corrects.
5. A table view of the same tab for technical users: every account, its top 5 services, what
   changed and what needs action (D9).
6. The FinOps agent answers the same datapoints, for one account or across all of them, from
   the same definition (D10).
7. Phase 0 and Phase 1 fit in two sprints. Then we stop.

## Non-goals (this spec)

- **Parked (leadership, 26 Oct):** the v1.1 items (anomaly tile and trend markers, "Ask
  {assistant}" per band, trend stacked by provider, currency switcher) and Phases 2–3
  (budgets, commitments, efficiency score, showback, FOCUS ingestion, Kubernetes idle
  cost, unit cost). Built only when a new customer asks for FinOps, and then only what they
  ask for.
- **Agentic track, not this spec:** realized savings with its resolution
  transition timestamp and a windowed Results band, and bees for safe savings, anomaly
  triage, commitment expiry, untagged spend and a weekly digest.
- **Not touched:** trimming Summary's tiles, making Overview the default tab, the shared
  `AnchorComponent`, the old monthly spend view (until GA), per-resource `spend_estimated`
  (`api1/resources:136`), the agent's arbitrary-window `spend_summary`, AI spend.

## Decisions

### D1. The new tab is appended while flagged; it moves first at GA

- **Name not decided.** "Overview" reads as the same thing as "Summary" (leadership review), so
  the tab's label, `id` and `fragment` are placeholders until the owner picks one. Candidates:
  "Spend" (what the page leads with), "Cost & Savings", "FinOps". The spec uses `overview`
  below as a stand-in.
- `{ name: 'Overview', id: 'overview', fragment: 'overview', value: 7 }` is appended after
  Auto Optimize in `filterOptions` (`pages/optimise/index.jsx`), before the flag-gated LLM
  Analyser. Value 7 is the next unused one on main (the AI Gateway tab moved to the sidenav).
  It has no `tabOptions`, so it needs no `value === index`, as LLM Analyser already shows.
  `AnchorComponent` is not touched: it resolves sub-tabs by array index in three places and
  nine pages depend on it.
- No hash still lands on Summary (value 0); the e2e rule "Summary is the default tab" holds.
- At GA the flag goes and the tab is always present. The GA PR moves it to the front,
  renumbers values to keep `value === index`, updates `optimiseTabOrder.test.ts`, deletes the
  old folds and the old monthly spend view, and is where the default-tab decision is taken.

### D2. `spend_windows_v2`: one row per account and billing currency

New query-engine table in `api-server/services/query/metadata.go`: `Derived`, `Metastore`,
`PermissionModule: "spend"`, `TenantIdColumnName: tenant_id`, `AccountIdColumnName:
account_id`. No `LIMIT`: one row per (account, currency). The old monthly spend view is not
changed *(r2)*.

**Scope pushdown.** The builder pushes `tenant_id` → `tenant` and `account_id` →
`cloud_account` (`_eq` or `_in`) into every inner scan with `extractFilterSQL`. The security
layer's tenant clause is an `_and` (`query/service.go:66`); `locateBinaryFilter` recurses into
it and `extractFilterSQL` leaves it in place, so the pushed copy is a planner hint and the
outer filter still enforces it.

**Measures *(r2)*.** Every spend row falls in exactly one class:

| Measure | Rows | Today's name |
|---|---|---|
| `charges` | `exclude_aggregate = false AND amount >= 0` | "gross" on the account card |
| `adjustments` | `exclude_aggregate = false AND amount < 0` (discounts, refunds, Savings Plan negations) | — |
| `credits` | `exclude_aggregate = true AND amount < 0` | "Credits / Discounts" |
| **`spend`** = `charges + adjustments` | `exclude_aggregate = false` | what the rail, Home, cluster summary and `spend_groupings_v2` already sum |

`spend` is the headline everywhere. It is the right FinOps figure: covered usage nets against
its Savings Plan negation instead of counting at on-demand price. Kubernetes accounts have only
`charges`, so their breakdown is not shown.

**Completeness *(r2)*.** For every producer, the newest stored day is provisional: CUR restates
the month on each run and the collector reads through yesterday. So **D**, the last day treated
as final, is `least(max(date), current_date) − 1 day` per (account, currency), and NULL when
that falls before `first(M)`. One rule for all producers; a producer that later writes final
days can opt into `max(date)`.

**Windows.** UTC calendar days (`spends.date`); **M** is the current UTC month.

| Column | Definition |
|---|---|
| `data_through` | D |
| `mtd_spend`, `mtd_charges`, `mtd_adjustments`, `mtd_credits` | Σ over `[first(M), D]`; 0 when D is NULL |
| `lm_same_period_spend` | Σ spend over `[first(M−1), first(M−1) + day(D) − 1]`, clamped to the end of M−1; 0 when D is NULL |
| `lm_full_spend` | Σ spend over M−1 |
| `ytd_spend` | Σ spend over `[first(year), D]`; when D is NULL, through the end of M−1 |
| `run_rate_daily` | the median day of the 7 days ending D, among the days that have rows, so one large day is not repeated over the month; falls back to `mtd_spend ÷ day(D)` |
| `projected_month_end` | `mtd_spend + run_rate_daily × (days_in(M) − day(D))`; NULL when D is NULL |
| `change_vs_same_period_pct` | `(mtd_spend − lm_same_period_spend) ÷ abs(lm_same_period_spend) × 100`; NULL when the denominator is 0 |
| `top_mover_service`, `top_mover_delta` | the service with the largest absolute change `mtd − lm_same_period` in this account and currency, and that change (for D9's one-line insight). Computed only when requested *(r4)* |

**Service grain *(v5)*.** When the request asks for `resource_service_name`, the table returns
one row per (account, currency, service) with the month windows (`mtd_spend`,
`lm_same_period_spend`, `lm_full_spend`, `change_vs_same_period_pct`, `run_rate_daily`,
`projected_month_end`), computed over the same D as its account, plus `service_rank` (1 =
largest `mtd_spend` within the account and currency) and `share_of_account_pct`. It scans only
`[first(M−1), D]`; `ytd_spend` exists at the account grain only *(r4)*.

**Cost control *(r4)*.** The service expression is a JSON path that the V999 covering index
(`spends (cloud_account, exclude_aggregate, date) INCLUDE (amount, unit)`) does not hold, so
grouping by it fetches heap rows. The builder adds the service CTE and `top_mover_*` only when
the request references them (the `references()` pattern of `recommendation_groupings_v2`,
`metadata.go:3687-3714`). Phase 0 consumers never reference them and keep the index-only plan;
PR A's body carries `EXPLAIN` for both grains on the largest dev tenant. The service expression is the one
the old monthly spend view already filters on (`tags -> 'nb_service_name' ->> 0`); rows with no
service tag group under "Untagged". D9 asks for `service_rank <= 5`, so the browser receives
the top 5 per account and adds nothing up. Without `resource_service_name` in the request, rows
stay one per (account, currency).

### D3. Phase 0: every consumer moves, for every tenant; the agent reads the same row

Phase 0 is not behind the pilot flag *(v5)*: leadership wants the wrong numbers fixed for
everyone first. Only the new tab would sit behind a flag, and no flag is added without the owner's approval (D7).

| Surface | After |
|---|---|
| Optimize Summary rail | `spend_windows_v2`; badge = `change_vs_same_period_pct` with "vs 1–{D} {Mon}"; "Prev. Month" becomes "Last month" |
| Home account cards | `spend_windows_v2` |
| Cloud account summary *(r2)* | `spend_windows_v2` for one account. Headline and forecast show `spend`; the breakdown lists charges, adjustments and credits by name; "Net spend" is removed, because `spend` already is the net figure. A visible change, shown before/after in PR B1 |
| Kubernetes cluster summary | `spend_windows_v2`; yearly = `ytd_spend + projected_month_end × months_left` |
| FinOps agent `spend_forecast` (all tenants, D10) | `doRPCQueryRequest(nbCtx, "spend_windows_v2", …)` |

- **Off switch and merge rule *(r4)*.** Round 4 proposed an off-by-default tenant flag that
  switches a tenant back to today's queries; it is a proposal awaiting the owner's approval
  (D7). PR B1 merges only after PR A runs on prod, checked through the prod app and
  recorded in the PR body. If api-server is ever rolled back past PR A, the flag is turned on
  for affected tenants until it is redeployed (if approved). The off switch, the old folds and
  the old monthly spend view are deleted on main once PR B1 is merged; a promotion carries both
  to prod together. Nothing keys on
  error text, and a missing table is an error like any other.
- **Agent path.** `doRPCQueryRequest` (`tool_event_rules.go:138`) is the existing read path from
  llm-server to the query engine. A human context sends the user; a system context
  (auto-investigation) collapses to api-server's tenant-admin branch (`api/actions.go:92`).
- **Agent output changes shape:** one forecast per (account, currency) with `data_through`. The
  tool description and the FinOps prompt line change with it; the prompt's "recent days may be
  partial" caveat is replaced by the `data_through` date.
- **Agent permission change *(r2, r3, r4, r5)*.** Today the FinOps tools query the database
  directly, so any chat user gets spend. Through the engine, `spend_forecast` needs
  `spend:Read`. That alone tightens nothing: `spend_summary` and `spend_allocation` still read
  the database directly with a free `account_id`, so a refused user gets the same figures from
  them *(r5)*. The tightening, and their currency labels, move with those two tools to the
  engine in their own change, tracked separately. The engine's handling of namespace roles on spend tables is not
  changed here: a user who is account admin on one account and namespace admin on another can
  read the second account's whole spend today (`query/service.go:94-100`, gateway admits the
  `account_admin` role to `spend_*`). Closing that changes what such users see on cluster pages,
  so it is a separate bug with its own sweep and before/after, not part of this spec.

### D4. Overview content (v1)

Scope bar: account multi-select (same component and URL param as Summary) and environment
(prod / non-prod), with the latest D in scope and the currencies whose D is earlier ("Data
through 24 Oct · INR accounts through 23 Oct"). Each currency block states its own D in its
comparison caption; the account table shows each account's D.

**Spend band.** One block per billing currency, as the Summary rail does today.

- Tiles: *Spend this month* (`Σ mtd_spend`, badge vs `Σ lm_same_period_spend`, caption "vs
  1–{D} {Mon}"), *Projected month end* (`Σ projected_month_end`, caption with the daily rate
  and days left), *Last month* (`Σ lm_full_spend`). Hover on the month tile shows charges,
  adjustments and credits (cloud accounts only).
- Trend: `spend_groupings_v2` grouped by `spend_date, currency_type`, last 90 days,
  `exclude_aggregate = false`, one line per currency block, ending at D.
- Top movers: one query with two `spend_groupings_v2` aliases by `resource_service_name,
  account_id, currency_type` for `[first(M), D]` and the same-period window, diffed, top 5 by
  |Δ| within the currency. Window dates come from `data_through`.

**Savings band** (USD, labelled)

- The calls Summary already makes (`getK8sRecommendationSummaryByRuleName`,
  `getK8sRecommendationSafetyGroups`, `getK8sRecommendationSummaryByAccount`), scoped to the
  **Cost tab's** categories and status (`RECOMMENDATION_CATEGORIES`, `DEFAULT_STATUS`).
  `sum_estimated_savings` is already de-duplicated by `dedupe_group`.
- Tiles: *Open savings* with a split by category; *Safe to apply now* (`safety_band = safe`)
  with the not-assessed share as a caption; *Needs review* (`review` + `risky`), so the safe
  figure is never read as the whole opportunity. Links open the Cost tab with the same filters
  (`?safety=`), so the destination total equals the tile.

**Results band *(r2)*.** All time, labelled so: the Resolutions tab's own status totals
(`getRecommendationResolutionStatusTotals`), *Resolved* (count and estimated USD/mo), *In
progress*, *Failed*. Each links to Resolutions with `status`, which already reads it, so the
list and its status cards match the tile. A dashed placeholder says realized savings arrives
with realized savings.

**By account** — one row per scoped account: provider, spend this month (own currency) and
change, open savings, safe savings, critical findings, data through. Row → account page;
savings cell → Cost tab filtered to that account.

### D5. Currency rules

Spend in billing currency, per currency. Savings in USD from every producer, always labelled.
No tile or cell divides savings by spend or adds across currencies.

### D6. Permissions: the engine decides

- The tab shows when the flag is on and the user has any read path to spend or
  recommendations (`hasReadAccess` on any account, or `hasPermission('spend' |
  'recommendations', 'Read')`). That predicate only hides the tab.
- Each band issues its request. A 401/403 replaces the band with one line ("Spend needs the
  Spend permission"). The gateway admits no namespace-admin role to `spend_*`
  (`actions.yaml:5473-5477`), so namespace admins see exactly this line.
- A failed request shows an inline retry, never `$0`. No billing rows at all: "No billing data
  yet" with a link to billing setup. D NULL: "No {Month} data yet" instead of `$0` and
  `-100%`.

### D7. Flag, navigation and search

- **Flags are proposals.** Two were proposed: one gating the new tab, and an off-by-default
  switch returning a tenant's Phase 0 screens to today's queries. Neither is added without the
  owner's approval; PR A adds none.
- `navSearchPages.ts`: `{ group: 'Optimize', label: 'FinOps Overview', path:
  '/optimise#overview' }`, hidden in `GlobalPageSearch.jsx` while the tab is gated (as for
  LLM Analyser). Sidebar flyout (`layout/index.jsx`): same entry, same gate.

### D8. Load budget

At most 6 requests on mount (windows, trend, movers, savings ×2, results), each band with its
own skeleton. Cold load on the largest dev tenant no slower than Summary's on the same tenant.
Numbers, and an `EXPLAIN` of the tenant-wide windows query showing an index on `spends` and no
cross-tenant scan, in the PR bodies.

### D9. Table view (leadership request)

A "Cards | Table" toggle (`ds/Toggle`) at the right end of the Spend band's header bar, and in
the same place on the table's header in the Table view; the choice is kept in the URL
(`?view=table`) so a link opens it *(r6)*. Same scope bar, same numbers, laid out so a technical
user can scan every account and its services for what needs action. **Cards is the tab as it
stands, unchanged** (its By account table keeps its columns and its expandable service rows); the
detail lives in the Table view *(r6)*.

- **Account rows** (`CustomTable`), grouped in one block per billing currency: spend this
  month (MTD), last month, variance (change vs the same days last month, amount and %),
  projected month end, year to date, open savings and safe now (USD, labelled), critical
  findings, and **Needs action** with a one-line insight. The data-through day sits under the
  account name. An account billed in two currencies has a row in each block; its savings show
  on its main currency's row only, so they are never counted twice *(r6)*.
- **Expanding a cloud account** shows its top 5 services with this month, change, last month
  and projected (the service grain carries all four) and each service's share of the account, as a nested table in the row's expand slot whose columns
  line up with the parent's (`CustomTable` renders the expand slot as one full-width cell,
  `CustomTable.jsx:498-506`) *(r3)*. Kubernetes accounts do not expand: their spend is node
  cost with no service tag, and a namespace breakdown is out of scope *(r3)*.
- **Needs action** is a flag, not a score. It is set when either holds, and the one-line
  insight states the first that applies *(r3: the insights feed is dropped)*:
  1. spend is up more than 20% vs the same days → "{service} up {change} vs 1–{D} {Mon}", the
     account's largest rising service by the service grain's `mover_rank` (the order of
     `top_mover_*`), else "Spend up {pct}% vs 1–{D} {Mon}" *(r6)*;
  2. savings safe to apply → "{amount}/mo safe to apply".
  Rows sort by variance within their currency block, largest absolute change first; every
  column sorts within the block; a search box matches account and service names.
- **Data, no client-side fold *(v5)*.** Every spend figure, at account and service level,
  comes from `spend_windows_v2` (D2): account rows from the default grain, service rows from
  the service grain filtered to `service_rank <= 5`, requested with an explicit limit of 2,000
  rows; a response with `hasMore` set shows "Too many accounts to list; narrow the scope"
  instead of a partial table *(r3)*. The browser only renders and sorts what the server
  returned. Open and safe savings come from the D4 savings aggregate grouped by account. Year
  to date widens the scan, so only the Table view asks for it, when it opens *(r6)*.
- **Permissions.** Spend and savings are separate requests; a refused one blanks only its
  columns, with the reason in the column header tooltip (D6); the flag's rules skip a source
  the user cannot read.
- Not in v1: CSV export, saved column layouts, services beyond the top 5, a Kubernetes
  namespace breakdown, insights.

### D10. The FinOps agent answers the same datapoints, across accounts (leadership request)

Today `spend_summary` and `spend_forecast` answer for the conversation's account, the agent's
preloaded context prints 30-day spend with a hardcoded `$` (wrong for INR accounts,
`agent_finops.go` ~480), and nothing answers "which accounts went up most this month?".

*(r5: one tool, not two.)* Round 5 rejected a second tool (`spend_overview`) with a new account
scope kind: the kind would carry no mechanism of its own (the rule lives in the tool), its
`account_ids` stamp has no reader in the app, and the agent would address accounts three ways.

- **`spend_forecast`** reads `spend_windows_v2` through `doRPCQueryRequest`, the same rows the
  screens read: one row per account and billing currency, with `data_through`. It stays a
  follows-target tool: the conversation's account by default, another single account through
  the existing `target` input (with its read check). Its own free `account_id` input is
  removed.
  - `scope=all_accounts` sends no account filter, so the engine limits rows to the accounts the
    requesting user can read, as it does for the screens. A run with no person behind it (the
    system user, or a read-only alert investigation) reads only its own account, because the
    engine answers an empty user as tenant admin; a request with no user at all is refused.
  - `by_service=true` reads the service grain, the top 5 services per account.
  - The response lists the accounts it read. With `scope=all_accounts` it also returns one total per
    billing currency, summed by the tool, with the earliest and latest `data_through`: a total the
    model adds itself is not the screens' number.
- **`spend_summary` is not touched *(r3)*.** It keeps answering arbitrary windows.
- **Preloaded context** stays on its in-process SQL and timeouts *(r5)*: it is cached per
  account, so reading it as the requesting user would let the first user's permissions decide
  what everyone on the account sees. It prints each total in its billing currency.
- **Prompt:** month, projection, cross-account and top-service questions go to
  `spend_forecast`; it never adds across currencies, never writes a non-USD figure with `$`, and
  quotes `data_through`.
- No router change and no change to `tools/core`. Agent tests pin the `scope` and `by_service`
  inputs, the per-currency output and the run-without-a-person rule.

## Delivery

Two sprints, Phase 0 first. Then stop *(v5)*.

| Sprint | Pull request | Scope |
|---|---|---|
| 1 | **PR A, api-server** (`feat(query)`) | `spendWindowsSQL`, `spend_windows_v2` with its service grain and top mover computed only when requested (D2), unit tests on the window maths, `EXPLAIN` for both grains. Additive. |
| 1 | **PR B1, app** (`fix(ui)`, Phase 0) | The four consumer moves for every tenant, through one shared reader (D3). Merged after PR A runs on prod. Phase 0 load: no screen slower than today on the largest dev tenant, numbers in the PR. |
| 1 | **PR C, llm-server** (`feat(llm)`, D10) | `spend_forecast` on `doRPCQueryRequest` with `scope` and `by_service` *(r5)*, per-currency output and preload, prompt lines. Its only failure mode is a tool error in chat. |
| 2 | **PR B2, app** (`feat(ui)`, Phase 1) | The new tab, gated if the owner approves a flag (D7): cards (D4), search and sidebar entries, e2e. |
| 2 | **PR D, app** (`feat(ui)`, D9) | The table view on the tab. |
| after PR B1 on main | **cleanup** | Delete the off switch (if added), the old folds and the old monthly spend view. |

**Tickets:** Phase 0 (PRs A and B1), the tab (PR B2), the table view (PR D), the FinOps agent
across accounts (PR C). The agentic track (realized savings, FinOps bees) is separate, under
the Worker Bees epic.

## Acceptance criteria

1. **Like-for-like badge (Phase 0, every tenant).** The Summary rail badge equals
   `(mtd_spend − lm_same_period_spend) ÷ abs(lm_same_period_spend)` for the same accounts; PR B1
   shows the SQL and the screenshot side by side.
2. **One projection.** For one AWS and one GCP account, the Home card, cloud-account summary,
   Kubernetes cluster summary (for a cluster account), Summary rail and a FinOps chat answer to
   "what will this month's bill be?" show the same projected month end and the same
   data-through date. Screenshots plus the conversation link.
3. **Off switch (if approved).** With it on for a tenant, the four screens show today's
   numbers; with it off, the new ones. Phase 0 screens are no slower than today on the largest
   dev tenant.
4. **Window maths** (unit tests): newest row dated yesterday is provisional (D = the day
   before); 1st and 2nd of the month (D NULL); 31 Mar (Feb clamp); 2-day lag; a new account with
   3 days of data; adjustments and credits present; YTD with D NULL; two currencies on one
   account; multi-account `_in` and tenant-wide scope; service grain sums to the account and
   ranks correctly; `top_mover_*` on an account whose services move in opposite directions.
5. **Automated callers:** an auto-investigation that calls `spend_forecast` (system context)
   gets an answer, not an error.
6. **Tab, flag on, tenant admin:** all bands render; each tile reproduces from a query in the
   PR; each tile link lands on a list whose total or count equals the tile.
7. **Tab, flag off:** no tab, no search or sidebar entry.
8. **Namespace admin and a recommendations-only custom role:** spend band and spend columns
   collapse to the one-line reason, no console error; savings and results render. In chat,
   `spend_forecast` refuses a recommendations-only custom role, and an auto-investigation's
   `scope=all_accounts` call answers for its own account only *(r5)*.
9. **Multi-currency tenant** (accounts billed in two currencies): spend per currency, savings labelled
   USD, no cross-currency total, on the cards and in the table.
10. **Visible changes called out:** the account card's move to `spend` (PR B1, before/after for
    one account) and the agent's permission tightening (PR C).
11. **e2e:** `node scripts/e2e-impact.js` clean; Optimize specs pass; a new spec checks
    the tab's bands and table (flag on) and the absent tab (flag off).
12. **Load:** D8 numbers in PR B2's body; `EXPLAIN` for both grains in PR A's, showing the account grain keeps the index-only plan.
13. **Table view (D9):** for one tenant, every account row's MTD, last month, variance,
    projected and YTD equal the cards and the Summary rail; each service row matches the
    account page's service breakdown for the same days; the browser makes no spend
    calculation beyond sorting (checked in review); "Needs action" appears exactly on the rows
    that meet a rule, with the insight of the first rule that applies; Kubernetes rows do not
    expand; a scope over the row limit shows the "narrow the scope" message.
14. **Agent across accounts (D10):** "Which accounts' spend went up most this month?", "What
    will all accounts cost this month?" and "Top 5 services for aws-prod this month" return the
    table view's figures per currency, with the same data-through date, through
    `spend_forecast`; an INR account's preloaded spend is labelled INR, not $ *(r5)*.

## Open questions

Kept here rather than in the review doc shared with the architect and CTO/CEO.

### For architecture review

1. **Agent identity for automated callers.** `spend_forecast` reads `spend_windows_v2` over
   `/rpc/query` as the user; system contexts take api-server's tenant-admin branch, as other
   read tools already do. Acceptable, or should system contexts get a narrower identity?
2. **Temporary duplication.** The old spend folds stay beside `spend_windows_v2` until GA so
   the flag is a real off switch. Acceptable for one release?
3. **Completeness rule.** One rule for every producer (the newest stored day is provisional),
   or should collectors write an explicit "final through" date per account?
4. **History for later measures.** Efficiency score, idle % and realized savings need a daily
   snapshot table; commitments are "read live, never stored" (ADR, Oct 2026). Exception, or a
   different source for ESR history?
5. **Resolution transition timestamp.** Needed by realized savings and a windowed Results
   band; it touches every status writer. Owned by the realized-savings spec?

### For the owner and leadership

1. **Tab name:** "Overview" (our Admin landing tab; Vantage, Kubecost, PerfectScale, Harness)
   vs "FinOps".
2. **Pilot placement:** appended after Auto Optimize (this spec) vs first (needs the shared
   `AnchorComponent` change and a check of every page that uses it).
3. **Realized savings in the same quarter:** without it the Overview is a good
   table-stakes page; with it, it matches CAST AI and PerfectScale on the number that renews
   contracts. A capacity call for leadership.
4. **Order of v1.1:** anomalies, "Ask" buttons per band, or provider stacking.
5. **Default tab at GA:** Overview for users with spend access, Summary for everyone, or a
   per-user choice.
