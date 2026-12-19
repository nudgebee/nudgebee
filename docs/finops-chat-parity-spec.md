# FinOps chat answers with the FinOps tab's numbers — spec (v2)

## Review history

- **Round 1 (v1):** `/challenge` **REVISE**. Folded in as *(r1)*:
  1. The model can still pick a rolling-window tool for a calendar-month question. Tool
     descriptions and the prompt now split "the tab's figures" from "arbitrary windows", and an
     e2e case asserts the routing (D4).
  2. Removing `spend_allocation group_by=tag` would drop rolling-window tag answers, which nothing
     replaces. It stays, labelled (D2).
  3. Chat-question acceptance is non-deterministic, and a TypeScript-parsing drift test is
     fragile. Per-tool parity checks against the app's queries are added, and the drift test
     fails when it finds no list (D1, acceptance).
- **Round 2 (v2):** `/challenge` **PROCEED**, with three mitigations:
  1. Verify the Tags view on dev before PR 1 changes its scoping, and record its numbers as the
     baseline for acceptance 8.
  2. Measure the keys read with `scope_spend` on dev, and add it to the Tags view's prod read-cost
     check before promotion.
  3. Keep the new tool descriptions short, and keep the parity script in the repo as a re-runnable
     dev check.

### Mitigation results

1. **Tags view on dev, 2 Nov 2026 (October, all accounts):** every feature works. The baseline is
   the table in acceptance 8.
2. **Keys read with the scope columns, dev's largest tenant, October:** the scope step costs about
   0.25 s; the whole read takes 2.4 s (1.1 s filtered). The read is dominated by the two scans it already had: the daily roll-up (about 2.2 s)
   and the key scan (about 1.8 s). The first version re-ran the scope aggregate once per bill line
   (over 120 s), because the planner estimates the key scan at a few rows. Aggregating coverage
   per account first, and materializing the scope, fixed it. Unfiltered bills come from the
   window's daily roll-up and filtered bills from the key scan, so no new scan of the bill is
   added. The prod number is taken with the Tags view's prod check, before promotion.

## Problem

The FinOps tab (Optimize → Spend) and the FinOps chat agent should give the same number for the
same question. Today they agree only on this month's spend and its movers:

| Figure on the tab | Chat today | Agrees? |
|---|---|---|
| Spend this month, same days last month, last month, projection | `spend_forecast` (`spend_windows_v2`) | yes |
| Top services and biggest changes | `spend_forecast by_service` | yes |
| A past month (month picker) | nothing; `spend_summary` uses rolling windows | no |
| Year to date (Table view) | single account only | no |
| Open savings, safe, needs review, by category | free SQL over `recommendation_view` | not guaranteed |
| Results (resolutions by status) | free SQL over `recommendation_resolution_view` | not guaranteed |
| Spend anomaly markers (open, expected) | free SQL over `anomaly` | not guaranteed |
| Tags: coverage, split, untagged, can't be tagged, by account, value drill, tag filter | `spend_allocation group_by=tag`: one account, rolling window, own read of the bill | no |

Three of the tab's numbers are computed in the browser, not on the server:

- the Cost scope: which categories, statuses and rules count as savings;
- the savings roll-up into safe, review and not assessed;
- the tag view's cloud scoping, which measures a key against the bill of the clouds that use it.

A chat tool that copied that logic into Go would drift from the tab.

## Goal

For the same accounts, month and filters, every figure on the FinOps tab equals what the chat's
tools return, and stays equal when either side changes.

## Non-goals

- New analysis the tab doesn't show, such as forecasts beyond month end, budgets or showback.
- Write actions, such as applying tags or recommendations from the chat.
- Router or planner changes. This adds and changes tools and the FinOps agent's prompt only.
- The 90-day daily trend series. Questions about it are answered from month totals and movers.

## Decisions

### D1. One definition per number, on the server

Wherever the tab computes a number in the browser, that computation moves into the query-engine
table both sides read. The chat tools then pass rows through with light formatting, never
recomputing.

- **The Cost scope becomes a server filter.** `recommendation_groupings_v2` gains `cost_view`, a
  filter that is not a column, like `month`. It expands on the server to the Cost tab's
  categories (RightSizing, InfraUpgrade, K8sSpotRecommendation), the open statuses (Open,
  InProgress) and the exclusion of the upgrade planner's rules.
  - The Spend tab's savings band switches to it. Other users of the TypeScript lists keep them
    for now.
  - A Go test reads the TypeScript constants and fails if the two lists differ, so they can't
    drift silently. *(r1)* It matches the exact export names (`RECOMMENDATION_CATEGORIES`,
    `DEFAULT_STATUS`, `UPGRADE_PLANNER_RULES`) and fails when it finds an empty list or none, so a
    reformat never passes vacuously.
- **Tag cloud scoping moves to the server.** `spend_tag_keys_v2` gains `providers` (the clouds
  whose accounts carry the key) and `scope_spend` (per currency, the bill of the in-scope cloud
  accounts of those providers, or the filtered spend under tag filters), with `scope_accounts` and
  `scope_data_through` for the split's header. A currency of those clouds where no line carries
  the key still gets rows, with no coverage, so it reads as untagged rather than dropping out.
  - The view's chips, overview and split header read `covered_spend / scope_spend`.
  - The browser's `totalsFor` / `totalsForKey` scoping goes away, so the app and the chat read
    one definition.
- **The savings roll-up stays a plain sum.** Open, safe, review (review + risky), not assessed and
  by category are sums of `recommendation_groupings_v2` rows. The tool sums them the same way,
  with a Go test on the same fixture values the Jest test uses.

### D2. The chat's tools

- **`spend_forecast`** gains:
  - `month` (`YYYY-MM`, the last 12 months; the same filter as the tab's month picker);
  - `with_ytd` (year to date, for any scope).

  Without them it reads exactly as today.
- **`spend_tags`** (new), with three modes and the same scope rules as `spend_forecast`:

  | Mode | What it returns |
  |---|---|
  | `keys` | Each key's coverage per currency, its clouds, and the clouds it leaves out (naming clouds whose tags we don't read) |
  | `split` | One key: values, other values, untagged by service or by account, can't be tagged |
  | `value` | One value's accounts, services and top resources |

  Every mode takes `month` and `filters` (a list of key = value pairs, ANDed).
- **`finops_savings`** (new): the tab's Savings and Results bands, optionally per account.
  - Savings: open, safe, review, not assessed % and by category, in USD, from
    `recommendation_groupings_v2` with `cost_view`.
  - Results: counts and savings by status, from `recommendation_resolution_groupings_v2`.
- **`spend_anomalies`** (new): the tab's markers (open and recently marked expected), with start
  date and event, from `anomaly_spend_markers_v2`.
- *(r1)* **`spend_allocation` keeps `group_by=tag`** for rolling windows ("the last 7 days"), the
  one thing `spend_tags` doesn't answer. Its description, and `spend_summary`'s, say they read
  rolling windows over one account and are not comparable to the FinOps tab. Any answer from
  them says so.

### D3. Scope and permissions

The tools read through `doRPCQueryRequest`, as `spend_forecast` does, so the user's account
permissions apply. They follow `spend_forecast`'s scope rules: `account` (default, or a target)
or `all_accounts`, and an unattended run is pinned to its own account. Each response carries the
same caveats the tab shows:
- `data_through`;
- one row per billing currency, never summed across currencies;
- clouds left out, and spend that can't be tagged.

*(r2, found while building PR 2)* `all_accounts` means the user's **active** accounts, read from
`accounts_list` as the tab reads them, and passed to the spend tables explicitly. The spend
tables don't filter by account status, so a disabled account's old billing rows would otherwise
count (on dev in October: 6 AWS accounts instead of the tab's 4). This also changes
`spend_forecast`'s `all_accounts`, which used to send no account filter. Savings and results
still send no filter, exactly as the tab does, so they match it: savings already cover active
accounts only, and results cover every account the user can read, on both sides. Reading the
list needs the Accounts permission, as the tab does.

### D4. The agent's prompt

The FinOps agent's tool-selection lines name the new tools and when to use them: a past month,
year to date, tags, savings and results, and anomalies. The rule is to quote tool figures as
given, never re-sum them. This is a prompt change to one agent, not a router change.

*(r1)* The routing rule: a calendar month, this month, year to date, tag coverage or split,
savings, results or anomalies → `spend_forecast`, `spend_tags`, `finops_savings`,
`spend_anomalies`. An arbitrary window ("last 7 days", "since the 3rd") → `spend_summary` or
`spend_allocation`, saying the figure is not the tab's. An e2e case asks about "October" and
asserts that `spend_forecast` was called with `month`.

## Delivery

Two PRs, because llm-server needs the server columns deployed first:

1. **Server and app:**
   - `cost_view` on `recommendation_groupings_v2`, with the drift test;
   - `providers` and `scope_spend` on `spend_tag_keys_v2`, with DB tests;
   - the Spend tab switched to both, and its browser scoping removed.

   The Tags view must look identical on dev before and after.
2. **llm-server:**
   - `spend_forecast` with `month` and `with_ytd`;
   - `spend_tags`, `finops_savings` and `spend_anomalies`;
   - `spend_allocation` without tags;
   - the prompt lines.

   Tests: unit tests per tool against canned responses, and e2e cases in the FinOps agent's
   existing e2e file.

## Acceptance criteria

*(r1)* **Tool-level parity (deterministic, the gate):** on dev, all accounts, October 2026, a
script calls each tool and the app's own query for the same inputs, and the figures are equal to
the cent:
- `spend_forecast`: totals, per account and year to date;
- `spend_tags`: keys, split and filtered split for Environment and Customer;
- `finops_savings`: savings and results;
- `spend_anomalies`: markers.

The output goes in the PR.

**Chat answers (e2e, behaviour):** on dev, all accounts, October 2026, the chat's answers equal
the tab's figures:

1. "What did we spend in October, and how does it compare to September?" equals the Spend cards
   for Oct 2026, per currency.
2. "Year to date per account" equals the Table view's Year to date column.
3. "How much can we save, and how much is safe?" equals the Savings band (open, safe, review).
4. "What have we resolved?" equals the Results band.
5. "Which spend anomalies are open?" lists the markers the tab shows.
6. "Which tags cover most of our bill?" equals the key overview: coverage, tagged, not tagged and
   clouds left out.
7. "Split October by Environment" equals the split. "Only production, split by Customer" equals
   the filtered split.
8. After PR 1, the Tags view on dev shows the same numbers as before for every key, filtered and
   unfiltered. The baseline (October 2026, all active accounts):

   | View | Figures |
   |---|---|
   | Customer | 27.5%: $1,930 of $7,011, one account, AWS only |
   | Environment | 25%: $1,756 of $7,011, three accounts, AWS only |
   | The three one-click-deploy GCP keys | 27%: ₹1.31M of ₹4.82M, two accounts |
   | Filter Environment = production | $1,717 across three accounts; split by Customer: $1,715 + $2 could carry it |
9. The drift test fails when a Cost scope list changes on one side only.

## Open questions

- Whether `cost_view` should also replace the Cost tab's own lists. That's a separate change
  across about 20 call sites.
