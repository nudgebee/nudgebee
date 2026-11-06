# Spend allocation view: spend by tag — spec (v4)

## Review history

- **v1:** first draft, from the approved clickable mock (Allocation view, By tag first, then By
  owner).
- **Round 1 (v1):** `/challenge` **REVISE** (adversary + independent alternative): the ownership
  resolver answers for live resources only; Kubernetes cluster accounts estimate compute the cloud
  bill already holds; Nubi's `spend_allocation` tool already has a definition; one tag table
  instead of two. Folded into v2.
- **Round 2 (v2):** `/challenge` **REVISE**. By tag held. By owner did not, for reasons a patch
  cannot fix (see "By owner: redesign" below), so v3 ships By tag alone and moves By owner to its
  own design. Round 2's By tag fixes are marked *(r2)*: where cluster accounts are excluded, and
  the split shape returning `tag_key`.
- **Round 3 (v3):** `/challenge` **REVISE**. It confirmed the cluster exclusion keeps D identical
  and that tag values are never empty or JSON null, and found, folded in as *(r3)*:
  1. No index carries `tags`, so every view open re-reads and detoasts a month of bill rows; the
     "narrow the window" fallback would break reconciliation. The fallback is gone; storage is
     decided by a prod measurement of the coverage read, with a key-level daily table as the
     answer if it misses (D7).
  2. The split is unbounded for the tooling keys users will click first (one value per resource):
     top 50 values per currency plus an "Other values" row; `value_count` per currency, server
     side (D3).
  3. Mechanics: the three shapes become three tables instead of one table that sniffs the
     request; columns declared without `Def`; filters pushed into the inner scan before any
     limit; the resource name comes from a `cloud_resourses` join (D3).
  4. Reconciliation is asserted after rounding to 2 dp (`amount` is `float8`).

## Problem

Spend in the app stops at account and service. The bill already says more: every bill row in
`spends` keeps all of its resource's provider tags (AWS `resourceTags/*`, GCP labels). Nothing
shows how much of the bill a tag reaches, or splits spend by a tag's values; the cloud account
Services tab can only filter on whether a tag key exists.

Tag coverage is thin, and that is the first thing customers need to see. Measured on prod (28 Oct
2026, last 7 final days, bill rows): across 12 tenant–currency pairs the best single tag key
covers a median **12%** of spend, none reaches 80%, and the keys most tenants share are added by
tooling, not by people. Ownership-style keys (`team`, `owner`, `environment`) cover about 0–2%
where they exist.

## Goal

An **Allocation** view on the Optimize → Spend tab, beside Cards and Table, showing for this
month's cloud bill:

1. how much of the bill each tag key reaches, per billing currency;
2. one key's split by value, with the change against the same days last month;
3. the biggest spend missing that key, by service, down to the resources, exportable so teams can
   tag them.

## Non-goals (this spec)

- Spend by owner (see "By owner: redesign").
- Projection, run rate or open savings per tag value.
- Kubernetes cluster accounts (D2).
- Azure tags (the Azure billing query asks for none; a separate spike).
- Folding tag values that differ only in case (`production` and `Production` stay two values).
- Moving Nubi's `spend_allocation` tool (D6).
- Any change to Cards, Table or the account-level spend definition.

## Decisions

### D1. Placement: a third view on the Spend bar

The Spend bar's view switch becomes **Cards | Table | Allocation**, deep-linked as
`?view=allocation` the same way `?view=table` is (`SpendLayout`, `LAYOUTS` in `SpendView.tsx`).
The environment filter applies. The view loads only while open, cached per scope, as the Table
view's windows are (`useSpendData.ts`). There is no lens switch in v1; By owner adds one, with By
tag first, when it ships.

Rejected: a separate Optimize tab (splits spend across two tabs and repeats the filter and the
"through" date); a group-by inside Table (tag rows have no projection or savings, so the table
would change shape).

### D2. Scope, window and reconciliation *(r2)*

- **Scope:** cloud bill accounts. Kubernetes cluster accounts (`cloud_accounts.cloud_provider =
  'K8s'`) are left out: their rows are OpenCost estimates (written with the column defaults
  `exclude_aggregate = false`, `unit = 'USD'`), and where a cluster runs in an onboarded cloud
  account that compute is already on the cloud bill. `spend_tags_v2` excludes them in its own SQL
  (a join to `cloud_accounts`), so no client can include them. The app requests the stated total
  from `spend_windows_v2` with the same account list, built from the accounts it already loads,
  minus `cloud_provider === 'K8s'`.
- **Window:** this month through each account's D against the same days of last month, built in
  package `query` from `spend_windows_v2`'s own fragments (`spendWindowsParams`,
  `spendWindowsDailySums`, `spendWindowsD`, the `daily` and `acct` CTEs) over the same `{scope}`,
  so D is identical by construction. Bill rows only (`exclude_aggregate = false`), per billing
  currency, never converted.
- **Reconciliation:** per currency, the value rows plus the "No [key] tag" row equal the sum of
  `spend_windows_v2.mtd_spend` over the same cloud accounts. The view states that total ("$X
  cloud bill across N accounts"), not the Cards total, which includes clusters.

### D3. Three query-engine tables *(r2, r3)*

Derived tables beside `spend_windows_v2`, read over `/rpc/query`, scoped by `account_id` like
every spend table, built by one SQL builder in package `query` that shares D2's fragments. Each
table has one row shape, so a client never depends on which columns or filters it happened to
name.

Every row names its account (`account_id`), because the engine applies an account-scoped
reader's restriction to the outer query as an `account_id` filter; the app sums accounts per
currency. Figures that cannot be summed across accounts (a distinct count, a top-N ranking) are
computed in the SQL over the rows the pushed-down scope admits, which already carries the
caller's tenant and accounts, and repeated on each account's row.

- **`spend_tag_keys_v2`** (coverage): one row per (account, currency, key) on the window's bill
  rows: `covered_spend`, `value_count` (distinct values across every account in scope),
  `data_through`. Keys starting `nb_` are ours and never listed. The currency's total comes from
  `spend_windows_v2` over the same accounts (D2).
- **`spend_tag_values_v2`** (split; `tag_key: {_eq: …}` required, refused otherwise): rows per
  (account, currency, `row_kind`, label) with `mtd_spend`, `lm_same_period_spend`,
  `resource_count`, `data_through`. `row_kind` is `value` (one of the currency's top 50 values,
  in `tag_value`), `other_values` (the rest), `untagged` (spend without the key, for one of the
  currency's top 10 services, in `resource_service_name`) or `untagged_other_services`. The caps
  keep the response bounded for keys with one value per resource; the rows of a currency still
  add up to its bill.
- **`spend_tag_resources_v2`** (drawer; `tag_key` and `resource_service_name` `_eq` required):
  the top 100 resources of one service without the key, `resource_id`, `resource_name` (from a
  join to `cloud_resourses`; `spends` has no name column), `account_id`, `mtd_spend`.

Mechanics:

- Filter columns (`tag_key`, `resource_service_name`) are declared **without** a `Def`, as
  `spend_windows_v2` declares its service column. The outer WHERE renders a `Def` against the
  derived alias, so a table that declares one must strip it before the outer query runs.
- Required filters are read from the `_and` chain (top level or nested, as `extractFilterSQL`
  finds them), applied in the inner scan before any limit, and spliced as quoted literals through
  `QuoteLiteral`, the engine's norm, as `account_id` is. A required filter that is missing, is not
  an `_eq`, or sits under `_or` or `_not` (where it would not constrain every row) is refused with
  an error naming it.
- Values are read as `COALESCE(tags->key->>0, tags->>key)`: provider tags are stored as
  one-element arrays; the collectors never write empty keys or values.
- Unit is `NULLIF(COALESCE(s.unit, ''), '')`, as in `spend_windows_v2`. A key present only on
  negative lines shows negative coverage as stored.

### D4. Key display

AWS keys are stored with their CUR prefix (`user:Team`, `aws:…`); the UI shows `user:` keys
without it and filters with the stored key. Keys starting `aws:`, `goog-` or `system:` carry a
**Provider** label. Other tooling keys (`karpenter.sh/…`, `kubernetes.io/…`) carry no label: the
prefix does not prove who set them.

### D5. Untagged resources and export

Each service in "Biggest spend without [key]" opens a drawer of its top 100 resources missing the
key (`spend_tag_resources_v2`), linking each to its resource page. **Export CSV** on the view
exports the rows on screen, including the Other values row (the export says values beyond the top
50 are combined); the drawer's export writes its resources. Both use the `DownloadButton`
already on the cloud account Services tab. Commitment fees and other lines with no resource say
so instead of opening an empty drawer.

### D6. One definition with Nubi

The view's definition is the bill's: `spends.tags` on bill rows through D. Nubi's
`spend_allocation` reads current resource tags over a trailing window, so for the same key the two
can differ. This spec does not change the tool. A follow-up for the AI team, who own Nubi's tools,
proposes that the tool read `spend_tags_v2` for this month's tag questions.

### D7. Load budget and storage *(r3)*

No index on `spends` carries `tags`: `idx_spends_tenant_account_aggregate_date` includes only
`amount` and `unit`, and there is no GIN index. Every read below fetches and detoasts the tags of
every bill row in the month, and the coverage read expands every key of every row (about 15–35 per
row). On dev, the split for one key took 5 s.

**Before build**, measured read-only on prod for the largest tenant, with the month window:

1. the coverage read (`spend_tag_keys_v2`'s SQL);
2. the split read for the widest key.

**Budget:** each under 3 s at p90 warm.

**Measured (28 Oct 2026, prod, largest tenant by bill rows: 87,262 this month across 2 cloud
accounts; read-only, two runs each):**

| Read | First run | Second run |
|---|---|---|
| Coverage, every key, month to date | 1.21 s | 0.73 s |
| Split for the widest key (3,414 values), this month and the same days last month | 3.44 s | 0.41 s |

Both are within budget warm, so v1 reads `spends` directly and adds no table. The split's first
run is over 3 s because it reads last month's pages, which the view's own coverage read does not
warm; the view loads the split only when a key is picked, so that cost lands on the click, not
on opening the view. The split returned 6,767 (value, service) groups before the top-50 cap,
confirming the cap is needed. Re-measure if a tenant's bill grows past about 3× these rows.

- **Both within budget:** the tables read `spends` as written above.
- **Over budget:** coverage moves to a daily table written by the billing sync, in the same
  transaction that writes `spends` (it already stages every line in `nb_spend_stage`): one row
  per (tenant, account, date, unit, key) with the covered amount. Keys × account-days, not
  resource-days, so it stays small; values stay out of it, so keys with one value per resource
  do not grow it. The split, which reads one key, keeps reading `spends`; if it also misses, it
  gets the same table extended with (value, service) for keys under a value-count threshold.
- **Never:** a narrower window. It would no longer reconcile with `spend_windows_v2` (D2).

## Delivery

1. **api-server:** the three tables, with tests for the refused-filter cases (missing, not
   `_eq`, under `_or`), cluster accounts excluded, a key with more than 50 values closing through the
   Other row, and reconciliation against `spend_windows_v2` on fixture data. No new table (D7's
   measurement).
2. **app:** the Allocation view, the drawer and CSV export.

Steps 1 and 2 ship in the same promotion.

## Acceptance criteria

- On dev, for each currency, the value rows plus "Other values" plus "No [key] tag" equal
  `spend_windows_v2`'s `mtd_spend` summed over the same cloud accounts, after rounding both to
  2 dp.
- The Environment key on dev matches a read-only SQL check run at the same time: its coverage of
  the USD cloud bill and the production and dev values.
- No cluster account's spend appears in any row, whatever account list the request sends.
- A user scoped to some accounts sees only those accounts.
- `?view=allocation` opens the view directly; Cards and Table are unchanged.
- D7's budget holds on prod.

## Open questions

1. **Feature flag.** None is proposed; the view is additive. Should it ship behind one?

## By owner: redesign (not in this spec)

The mock's By owner lens summed this month's bill per owner through `ownership.Resolve`. Two review
rounds showed the resolver is the wrong foundation for money:

- It answers for live resources only. A resource retired mid-month loses its owner, so its whole
  month moves out of its team's row the day it retires, and every resource billed only last month
  is already inactive (the billing sync retires what the current run did not bill).
- It hides that state from anyone who cannot assign owners (`canSeeResourceState`), so two
  viewers would see different "No owner" totals.
- Its `cloud_tag` rules cannot match today: `parseLabels` reads tags as `map[string]string`, but
  cloud resource tags are arrays (8,519 of 8,527 tagged resources on dev), so every resource reads
  as untagged and the overlap check is blind the same way.

**Direction:** evaluate ownership over each spend row's own facts (its tags, service, region and
account as billed) with the ownership rule matcher exported as a pure function, and look up manual
assignments by resource id without the liveness check. Attribution is then reproducible and the
same for every viewer. It changes the ownership package and needs its own spec and `/challenge`.

**Prerequisites, tracked separately:** `cloud_tag` rules matching array-valued tags; billed
resources marked `Deleted` (on dev, 18,464 GCP and 3,118 AWS resources on this month's bill).
