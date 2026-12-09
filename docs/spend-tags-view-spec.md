# Spend tab, Tags view: a working layout — spec (v2)

Builds on `docs/spend-allocation-spec.md` (v4), which defined the three spend-by-tag tables and
the first Tags view. This spec changes how the view reads and adds drill-down and a tag filter.
The tables, the window and reconciliation from v4 still hold unless a decision below says
otherwise.

## Review history

- **v1:** written from a clickable prototype in the real app, driven by the product owner on dev
  data for October 2026. Every decision below was looked at on screen before it was written down.
- **Round 1 (v1):** `/challenge` **REVISE**. Folded into v2, marked *(r1)*:
  1. Scoping a key to the clouds where it already appears can flatter coverage: a cloud with no
     line carrying the key yet drops out of the denominator. The view now names the clouds a key
     leaves out (D1).
  2. The filter and the drawer add full-month scans of `tags`, which no index covers, on every
     click. Read cost is now measured on prod before the build, with a fallback decided up
     front (D7).
  3. A Tags-only filter shown in the global filter bar invites a mismatch on Cards and Table.
     The filter, split key and month now live in the URL, and Cards and Table say the filter
     applies to the Tags view (D5).
  4. The Tags view moves out of `SpendView.tsx` into its own file (Delivery).
- **Round 2 (v2):** `/challenge` **PROCEED**, with the build gated on D7. Two fixes folded in as
  *(r2)*: a cloud whose tags we do not read is named as such, not as untagged (D1); the URL keeps
  key and value in separate parameters, because keys and values contain colons (D5).

## Problem

The first Tags view stacked three cards: a coverage table, the split for one key and the
untagged spend. On dev it showed four problems:

1. **The same key had two coverage figures.** The table and the split used different
   denominators early in a month (36% vs 56% on 2 Nov for one key).
2. **A key was measured against clouds that cannot carry it.** Picking a GCP label split the AWS
   bill as well and reported AWS spend as "could carry it" (89% for one GCP key).
3. **The untagged list led with lines nobody can tag.** Savings Plans fees and other lines with no
   resource topped "Biggest spend without the key".
4. **A value was a dead end.** Nothing said what a value's spend was made of, which accounts it
   came from, or let the view narrow to it.

## Goal

A FinOps owner can see, for any month:

- which keys cover how much of the bill they can reach, and how much is left to tag;
- for one key, what each value costs, and what it is made of (accounts, services, resources);
- where the untagged spend sits, by service or by account, with the resources to tag;
- the bill narrowed to one tag value, split by another key.

## Non-goals

- A tag filter on the Cards or Table views. It stays on the Tags view.
- Kubernetes namespace cost from GKE labels. Most clusters do not enable GKE cost allocation
  (on dev every line reads `goog-k8s-unsupported-sku` or `goog-k8s-unknown`), and the cluster
  collector already allocates namespace cost.
- Merging keys that cover the same lines (tooling keys that come in threes).
- Open savings per value. The drawer leaves a placeholder; it needs findings joined by resource.
- *(r1)* Treating one tag written differently on each cloud as one key (`user:Team` on AWS,
  `team` on GCP). Each shows as its own key, scoped to its own cloud. Reconsider if customers
  ask for one coverage figure per tagging policy across clouds.

## Decisions

### D1. A key is measured against the clouds that use it

A key's providers are the clouds of the accounts whose bill carries it. Its coverage, its split
and its untagged spend read only the cloud accounts of those providers, per billing currency.
Within a provider every account counts, tagged or not: an AWS account with no `Customer` tag is
tagging debt. A GCP label never splits an AWS bill.

*(r1)* The view names the clouds a key leaves out, wherever its coverage is shown:

- the split's caption: "GCP accounts only · AWS and Azure have no line with this key";
- the key overview: the same note under the coverage line, for keys that leave a cloud in scope
  out.

So a policy key that has not reached a cloud yet reads as "not on GCP", never as better coverage
with no explanation. *(r2)* A cloud whose tags are not read at all (Azure, per v4) is named as
"Azure tags aren't read yet", never as having no line with the key. The Account filter is never changed by picking a key.

*Why not the account filter:* a tag value usually spans accounts. Narrowing to one account
automatically would hide that, and would change a filter the user did not touch. Tools we
compared (AWS Cost Explorer, Azure Cost Analysis, Vantage, CloudZero) keep filters and group-by
independent.

### D2. Split by: a capped key picker, and an overview when no key is picked

- The top **5** keys by coverage are chips: cloud icon, key, coverage %. Keys people set come
  before provider keys (`aws:`, `goog-`, `system:`).
- The rest are in **More keys**, a searchable list grouped by cloud, each with its %.
- Clicking the selected chip clears the split and shows the **key overview**, one row per key:
  - **Coverage:** bold %, a short bar, then "`$1.9k` of `$7k` · `$5.1k` not tagged", one line per
    currency.
  - **Accounts:** the cloud icon and the number of accounts carrying the key; names on hover.
  - **Values**, and **Split by this →**.
- The view opens on the best-covered key, as in v4.

"Not tagged" is the bill of the key's clouds minus what carries it. It includes lines no tag can
sit on; the caption says so.

### D3. The split for one key

Per currency:

- **One bar in four parts:** the values (top five coloured), other values, *could carry the key*
  (hatched) and *can't be tagged* (grey), with a legend in amounts.
- **The values table:** value, this month, vs last month, share, accounts (icon, count, names on
  hover), resources. A value opens its drawer (D4).
- **"No {key} tag"**, in place under the table rather than a separate card:
  - **By service** (default): taggable services, with accounts and resources, each opening the
    resources to tag (v4 drawer, unchanged).
  - **By account**: each account's taggable spend without the key and its share of that
    account's bill, with **Focus on this account →**, which sets the Account filter.
  - One line for the spend that **can't be tagged**: lines with no resource, such as fees,
    Savings Plans and tax.

*Server change:* "can't be tagged" is read from the bill, not guessed from a zero resource count.
`spend_tag_values_v2` gains `row_kind = 'untagged_no_resource'` for lines without the key and
without `cloud_resource_id`. The rows of a currency still add up to its bill.

### D4. The value drawer

Opening a value shows, for the month:

- **Tiles:** spend vs last month, share of the bill, and an open-savings placeholder.
- **Accounts:** each account's spend for the value, with **Filter to this account →**.
- **Services:** spend, change, share of the value.
- **Top resources:** the ten largest, with the rest in the CSV.
- **Filter by {value}**, which applies D5 with this key and value.

*Server change:* `spend_tag_resources_v2` takes an optional `tag_value`. With it, the table
returns the top resources carrying key = value, across services unless one is named. Without it,
nothing changes. Rows carry `resource_service_name`. A value's services come from
`spend_tag_values_v2` split by `nb_service_name` under the D5 filter, so no new table is needed.

### D5. Filter by tag (Tags view only)

- A two-step picker in the Tags header: **Filter by tag**, keys grouped by cloud with their value
  count (no %), then **Value**.
- Once set, it shows as a chip in the filter bar, beside Account and Environment:
  **Tag: Environment = production ×**. Clearing the chip clears the filter.
- *(r1)* On Cards and Table, the chip stays, greyed, as **Tag filter: Tags view only**. Clicking
  it goes back to the Tags view. The filter is kept, never applied to Cards or Table, and never
  hidden.
- *(r1)* The month, the split key and the tag filter are in the URL, beside the `view` parameter
  the Spend tab already keeps. *(r2)* Each is its own encoded parameter
  (`?month=2026-10&tagKey=user%3ACustomer&filterKey=user%3AEnvironment&filterValue=production`),
  never one joined string: keys such as `aws:eks:cluster-name`, and values, contain colons. A
  shared link opens the same view.
- Under the filter, every number on the view is the filtered spend. The split moves off the
  filter key, which would be 100% of itself.

*Server change:* `spend_tag_keys_v2`, `spend_tag_values_v2` and `spend_tag_resources_v2` take
optional `tag_filter_key` / `tag_filter_value` pairs, each pair in one filter object, ANDed when
there are several. The value drawer sends its own value and the view's filter together, so its
services and resources add up to the value's row under the filter. The pair narrows the scans that sum spend.
Pairs never narrow the window: each account's final day D is still read from its whole bill.
Like `month`, they are not columns. They are parsed, removed from a copy of the request's filters
(so the caller's request is never changed), and refused when a pair is split across objects, has
one half only, or has an empty value. Every value the request supplies reaches the SQL as a
quoted literal passed through the placeholder replacer, never as template text.

### D6. Shares under a filter

Under D5, "share of the account's bill" in **By account** divides by the account's filtered
spend, read from the values rows, not by its whole bill. (The prototype divided by the whole
bill, which read 0% everywhere.)

### D7. Read cost, measured before the build *(r1)*

The view reads `spend_tag_keys_v2` and `spend_tag_values_v2` on open, both again on every filter
change, and two more reads when a value drawer opens (its services and its resources). No index
covers `tags`. v4 measured, for the largest prod tenant, coverage at 0.73 s warm and the widest
split at 0.41 s warm and 3.4 s cold.

**Gate waived for the first build.** On 2 Nov 2026 the product owner waived running this before
the build, once v2 passed review. The measurement now runs on prod after merge, before the
change is promoted to prod, and a miss takes the fallback below.

**The measurement:**

- Run the generated SQL read-only on prod for the largest tenant, cold then warm:
  - the filtered keys and values reads, with the widest filter key;
  - the drawer's two reads, for the widest value.
- Budget: each read under **3 s cold and 1 s warm**.

**Result, 4 Nov 2026: missed, then fixed for the worst case.** On prod's two largest tenants, a
split by a key with 2,200 to 3,200 values never finished (over 90 s). The bill is estimated at one
row, so the labels joined it to the ranked lists as a nested loop. The labels now look values up in
the ranked lists instead of joining them: on the same synthetic data that read went from 53 s to
0.6 s at 100k bill lines a month, with the same rows.

Every other read costs what reading and unpacking the bill lines costs, and it grows with them. On
synthetic data on a laptop, opening the view took about 2 s at 100k lines a month and 20 to 30 s at
1M, and reads did not finish in 4 minutes at 10M. Prod's tenants are not a customer sample, so the
fallback below depends on customers' line counts, not on prod.

**If a read misses:** take v4's D7 fallback, a key-level daily table of spend by (account,
currency, key, value), before building. The filter, the overview and the drawer would then read
it, and only the resources read would scan `spends`. The fallback is a schema change, so it goes
through its own `/challenge`.

## Delivery

0. *(r1)* D7's prod measurement: waived before the build, run after merge (D7).

Then one PR, app and server together. The server changes are additive and every new filter is
optional, so other callers of the tables are unchanged.

1. **Server:** D3's `untagged_no_resource` row kind, D4's `tag_value` mode and service name, and
   D5's filter pair. Unit tests for parsing and refusals; DB tests for the filter keeping D,
   rows adding up under a filter, value-mode resources, and no-resource lines.
2. **App:**
   - *(r1)* the Tags view in its own file, `spend/TagsView.tsx`, with `SpendView.tsx` mounting it;
   - the picker, overview, split, drawer, filter and chips (D1–D6);
   - *(r1)* the URL state (D5);
   - CSV export kept per v4;
   - Jest for the provider scoping, the toggle, the drawer's account filter and the picker.

## Acceptance criteria

On dev, Oct 2026:

1. A GCP key's split shows only the GCP accounts and says so. No AWS service appears under "could
   carry it".
2. A key's chip %, overview % and split header % are the same number.
3. Under every key and currency, values + other + untagged rows add up to the bill of the key's
   clouds, to the cent after rounding. Under a tag filter, they add up to the filtered spend.
4. "Can't be tagged" equals the sum of lines with no resource and without the key.
5. A value's drawer totals equal its row. Its accounts and services each add up to it.
6. With **Tag: Environment = production**, the Customer split adds up to production's spend, and
   clearing the chip restores the unfiltered view.
7. Clicking the selected chip shows the overview. **Split by this →** returns to a split.
8. *(r1)* Every read in D7 meets its budget on prod for the largest tenant, measured on the
   merged code before promotion to prod.
9. *(r1)* A key that is on AWS only names the other clouds in scope as having no line with it,
   wherever its coverage is shown.
10. *(r1)* A copied link with a month, split key and tag filter opens the same view. On Cards,
    the chip reads "Tag filter: Tags view only" and Cards' numbers are unfiltered.

## Open questions

- *(r1)* D7's prod numbers, measured after merge.

- Whether **By account** should open the resources to tag for that account, across services.
  That needs `spend_tag_resources_v2` without a service when no `tag_value` is given.
