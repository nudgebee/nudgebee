---
description: Create GitHub issues using repo templates (feature, bug, spike)
user-invocable: true
allowed-tools:
  - Bash
  - Read
  - Glob
  - Grep
  - AskUserQuestion
---

# Create GitHub Issue

Create a GitHub issue using the repository's issue templates. Optional argument: `$ARGUMENTS` (issue type: `feature`, `bug`, or `spike`).

## Available Issue Types

| Type | Template | Title Format | Labels |
|------|----------|--------------|--------|
| `feature` | FEATURE-REQUEST.yml | `[REQUEST] - <title>` | — |
| `bug` | BUG-REPORT.yml | `[BUG] - <title>` | `bug` |
| `spike` | SPIKE-REQUEST.yml | `[REQUEST] - <title>` | — |

---

## Audience & Tone (read this first)

**Binding style contract: [`docs/writing-for-readers.md`](../../../docs/writing-for-readers.md).** Read it before drafting. The rules below are its issue-specific application; where they seem to disagree, that file wins.

Issues are read by a **mixed audience**: PMs, support, QA, and engineers. Most readers skim the title and the first paragraph before deciding whether to care. Write the top of every issue for that reader, not for the engineer who will eventually fix it.

**Budget: the form fields above `## Technical Details` total ≤ 200 words.** `Technical Details` has no limit — over-budget prose gets *demoted* there, never trimmed to nothing. If the top of the issue does not fit one screen, it is not finished.

**Two-layer structure for every issue:**
1. **Top half — plain language.** Title + description + impact + reproduction described in terms of what a *user of the product* sees or does. Anyone in the company should understand it.
2. **Bottom half — `## Technical Details`.** Code paths, error messages, commit SHAs, library names, struct fields, migration IDs, log fragments. This is for whoever picks up the work.

**Rules of thumb:**

- **DO** lead with user-visible symptom and impact.
- **DO** describe reproduction the way a tester or customer would do it (UI clicks, settings, observable behaviour), not the way a developer would (SQL queries against internal tables).
- **DO** put internal terminology, code references, commits, library versions, log lines, and SQL errors under `## Technical Details`.
- **DON'T** put internal symbol names, library names, file paths, struct fields, error messages, or commit SHAs in the **title**.
- **DON'T** use internal jargon in the description without a one-line plain-English gloss first.
- **DON'T** assume the reader knows the codebase. Service names are fine; internal struct names, DAO methods, and migration filenames are not (those go in Technical Details).
- **DON'T** pad. Delete any sentence that restates its own heading, hedges, or exists to look thorough. If deleting it costs no meaning, it should stay deleted.
- **DON'T** write `None` / `N/A` / `Negligible` under a heading — delete the heading instead.

### Title — symptom-first, plain language

A good title names **what is broken from the outside**, not **what the code is doing wrong inside**.

Rule: if a non-engineer reading the title can't tell **what the user notices**, it's too technical.

Things that almost never belong in a title:
- Function, method, or class names
- Struct or column names
- Library names and versions
- Migration filenames or version numbers
- SQL or error-message fragments
- Commit SHAs

### Description — lead with what the user sees

Before writing, answer for yourself:
1. **What does a user / customer / operator actually observe is wrong?**
2. **What is the blast radius?** (One feature? All tenants? Just dev?)
3. **Since when?** (Date or version, if known.)

Open the description with those three things in plain English. Then, *only after that*, you may say "Internally, the cause is…" with a one-sentence summary. Save the deep dive for `## Technical Details`.

### Reproduction — user actions, not developer actions

Reproduction steps should be something a tester, support engineer, or PM could follow without opening the codebase. Use UI flows, settings, and observable behaviour. If the bug genuinely has no user-visible surface (a background job, a silent data drift), say so explicitly in the description, then put the developer-level probe (SQL, log query, kubectl command) under `## Technical Details`.

---

## Step 0: Check for an Existing Ticket First (mandatory)

Before drafting anything, search for an existing issue that already covers this — open **and** closed:

```bash
gh issue list --state all --search "<keywords>" --limit 10 --json number,title,state
gh issue list --assignee "@me" --state open --limit 30 --json number,title
```

- **A related issue exists** → propose linking or commenting on it instead of creating a duplicate. Only proceed to create if the user confirms the existing one doesn't cover this.
- **The same bug is already ticketed** → add the new evidence (env, steps, screenshot, restated Expected if it changed) as a comment on that ticket instead of filing a duplicate. Read its board Status first (`projectItems.fieldValues`, Step 7 query). If it is **In Review, QA - Prod, Re-Open or Done**, do not post a "still reproduces" comment: report it to the user and let them decide whether to re-open. Do not reassign or relabel someone else's ticket without the user's word.
- **This work stems from a parent/original ticket** (sprint ticket, epic, prior bug) → carry that number forward; it MUST appear in the new issue's body (`Reference Issues` section or `Part of #<n>` in the description) AND be linked as a native sub-issue in Step 6.5, so traceability is preserved.

Never skip this step — orphan issues with no link to the work that spawned them are the failure mode this skill must avoid.

## Step 1: Determine Issue Type

If `$ARGUMENTS` specifies a type (`feature`, `bug`, `spike`), use that. Otherwise, ask the user:

```
What type of issue would you like to create?
- feature: New feature or enhancement request
- bug: Report a bug or defect
- spike: Exploratory work to answer a question
```

## Step 1.5: Ask whether the ticket is backend only (bug and feature)

This skill is used by the whole team, and many tickets are filed by developers for work with no screen. For a `bug` or `feature`, **always ask this follow-up** with `AskUserQuestion` before gathering anything else, even when the answer looks obvious. Skip it for `spike`.

- Question: `Is this ticket backend only?`
- Header: `Backend only`
- Options, in this order:
  1. `Yes` — no UI change and nothing a user sees on screen (API, job, collector, data, infra)
  2. `No` — the user sees it in the UI, or the fix touches the UI

What the answer changes:

| | `Yes` (backend only) | `No` (has a UI surface) |
|---|---|---|
| Reproduction steps | The API call, job, query or log probe that shows it, step by step | UI clicks as a tester would do them |
| Expected / Actual | The API response, stored value, job result or log line, with real values | What is on screen, quoted |
| Acceptance Criteria | API / data / log checks (response field, status code, row count, job outcome) and no regression in the callers | UI checks, UI-vs-API parity, sibling screens, no new console error or failed request |
| Screenshots | Not required; put the request, response and error text in Logs | **Required**, defect boxed and labelled |
| Client details | Omit | Only if the browser or OS matters |
| Stream (Step 7) | `API`, `Data`, `Infra` or `Ai` | `UI` or `UX` (or `API` when the screen is right but the data behind it is wrong) |
| Feature: Basic Example | The API call or behaviour change | The user's flow on screen |

Keep the answer for the rest of the run; in batch mode ask once per ticket, unless the user says the whole batch is the same.

## Step 2: Gather Information Based on Type

### For Feature Request

Ask or infer from context. **The web form is the source of truth for this schema** —
these mirror `.github/ISSUE_TEMPLATE/FEATURE-REQUEST.yml` one for one.

1. **Title**: Short descriptive title (user-outcome phrased, not implementation phrased)
2. **Function** (required): Troubleshooting / collectors · AI · Integrations · Notifications / tickets / optimize · UI / API / auth · Platform · Not sure. Decides who owns the decision.
3. **Who asked for this** (required): Customer — named account · Prospect — active deal · Sales / field feedback · Support — recurring ticket · Our own judgement · Internal / team need. **Never invent a customer** — "Our own judgement" is a valid and common answer.
4. **Summary** (required): What capability is missing and who needs it
5. **What this unblocks** (required): The account, deal, renewal or support load behind it — or state plainly that it is a bet on product direction. Main input to prioritisation.
6. **How we will know it worked** (required): The observable change after it ships. A number is best; a behaviour is fine. Do not write "users like it".
7. **What we are not doing instead** (required): The trade-off accepted by building this now. "Nothing" is legitimate for genuinely small work.
8. **Basic Example** (optional): How it should look from the user's side (UI flow, API call, etc.)
9. **Drawbacks** (optional): Cost, complexity, who it might disrupt
10. **Unresolved questions** (optional)
11. **Parent / epic** (optional): The larger piece of work this slices, as `#<n>`
12. **Related work** (optional): One link per line, prefixed with the relationship — `Part of #123` · `Blocked by #123` · `Blocks #123` · `Related to #123` · `Duplicates #123` · `Supersedes #123`

If you cannot answer 5, 6 or 7 from context, **ask** rather than filling them with
plausible-sounding text. An invented customer or a fabricated metric is worse than
an empty field, because it survives into prioritisation as if it were evidence.

### For Bug Report

Ask or infer from context. **Separate user-facing info from technical info up front** — you will need both, and they go in different sections of the body.

Form fields (top of body — these mirror `BUG-REPORT.yml` one for one):
1. **Title**: Symptom-first, no internal terminology. See "Title" rules above.
2. **Environment** (required): Production / OSS / QA / Test / Dev / Local only / Not sure. Pick the highest environment it reproduces in. Use "Not sure" only when it really is unknown.
3. **Description** (required): What a user observes, in plain language.
4. **Impact** (required): Who is affected, how badly, since when.
5. **Link** (optional): The affected page, dashboard, or conversation — where a reader should look first. For a Nubi / chat bug, link the failing conversation.
6. **Reproduction steps** (required): As a user would do it. Fall back to "observable via logs/DB only" if no UI surface exists. Reproduce it yourself before filing; a bug you could not reproduce is shown to the user first, not filed.
7. **Expected** (always fill it for a bug, even though the form marks it optional): What the user should see or be able to do at the last step, with the real value, label or state (`The Status filter lists Running, Stopped and Pending`, not `Filter should work`), plus one line on **why**: the on-screen label or hint, the API field behind the element, the same control on a sibling page, or the ticket/PR that defined the behaviour. If the right behaviour is an open product decision, list the options and say the decision is open; do not invent one.
8. **Actual** (always fill it with Expected): What is on screen now, quoted, line for line against Expected.
9. **Acceptance Criteria** (always fill it for a bug): 3–6 `- [ ]` items QA can mark pass/fail on the UI or in the network tab, using the real names and numbers (`EC2 Summary count equals the Services tab count (both 168)`, not `Counts match`). Cover, in order: (1) the fixed behaviour on the exact surface/account/filter where it was found; (2) UI-vs-API parity when it was a value mismatch (which field of which operation); (3) the same check on sibling surfaces in scope; (4) no regression next to it and no new console error or failed request. Never "should work properly" or "bug is fixed".
10. **Screenshots** — decided by the Step 1.5 answer. **Backend only = No:** required, including "minor" bugs: the defective part boxed in red with a one-line label giving the values (`EC2 Summary: 177 · Services tab: 168`), clipped to the card or table, not the full page. If the bad value only shows in the network tab, box the on-screen element and put the API value in the label. **Backend only = Yes:** not required; put the request, response and error text in Logs instead.
11. **Logs** (optional): Raw log lines, stack traces, SQL errors.
12. **Client details** (optional): Browser / OS, only if the bug is client-side. Skip for backend bugs.

Technical (bottom of body, under `## Technical Details` — no counterpart in the form):
13. **Root cause** (if known): One short paragraph naming code paths, commits, migrations, dependencies.
14. **Code links**: File/line, commit, or PR that explains the cause. This used to go in the form's URL field; that field is now a user-facing `Link`, so code pointers belong here instead.
15. **Control run** (Nubi / chat bugs): the conversation URL of a run that behaved correctly, when you have one.

Triage (not in the body; shown with the draft in Step 5, applied in Steps 6–7):
16. **Assignee**: the developer who owns the area (see Step 6).
17. **Priority / Stream**: see Step 7.
18. **Release label**: `Release-Blocker` / `HotFix` / none — see "Release labels" below.

### For Spike Request

Ask or infer:

1. **Title**: The question the spike answers, not the implementation
2. **Summary** (required)
3. **Objectives** (required): The specific questions to answer
4. **Result Summary** (required): What the deliverable looks like (doc, prototype, decision memo)
5. **Next Steps** (required): What this unblocks
6. **Unresolved Questions** (optional)
7. **Reference Issues** (optional)

## Step 3: Generate Issue Content

### Feature Request Body

**The web form is the source of truth for this schema.** GitHub renders
`.github/ISSUE_TEMPLATE/FEATURE-REQUEST.yml` as `###` headings whose text matches each
field's `label`. Match them exactly so form-filed and skill-filed issues parse the same.

```markdown
### Function
{function}

### Who asked for this
{source}

### Summary
{summary — what capability is missing, who needs it, plain language}

### What this unblocks
{unblocks — the account, deal, renewal or support load; or the stated bet}

### How we will know it worked
{success — observable change, ideally a number}

### What we are not doing instead
{tradeoff — or "Nothing" if the work is genuinely small}

### Basic Example
{basic_example — user-side flow, screenshots or pseudo-UI welcome, or "None"}

### Drawbacks
{drawbacks or "None"}

### Unresolved questions
{unresolved_questions or "None"}

### Parent / epic
{parent or "None"}

### Related work
{related — one relationship-prefixed link per line, or "None"}
```

### Bug Report Body

**The web form is the source of truth for this schema.** GitHub renders
`.github/ISSUE_TEMPLATE/BUG-REPORT.yml` as `###` headings whose text matches each
field's `label` exactly. Emit the same headings, in the same order, with the same
capitalisation — an issue filed by this skill must be indistinguishable from one
filed through the form, so that anything parsing the corpus sees one schema rather
than two. Do **not** use `##` for these, and do not rename them.

```markdown
### Environment
{Exactly one of: Production | OSS | QA / Test | Dev | Local only | Not sure}

### Description
{One paragraph, plain language, what the user observes is wrong. No internal symbol names. If you must reference an internal concept, gloss it in plain English first.}

### Impact
- **Who is affected**: {all tenants / specific feature users / dev-only / etc.}
- **Severity**: {what the user can't do, or what they see incorrectly}
- **Since when**: {date or version, "unknown" if not known}

### Link
{URL to the affected page, resource, conversation or dashboard — whatever gets a reader to the problem fastest. Optional; omit the heading entirely if there is nothing useful to link.}

### Reproduction steps
{Numbered steps a tester or support engineer could follow without reading the codebase. If the bug has no user-visible surface, say so and explain how to detect it — then put the probe in Technical Details.}

### Expected
{What the user should see at the last step, with the real value or state, and one line on why.}

### Actual
{What is on screen now, quoted, line for line against Expected.}

### Acceptance Criteria
- [ ] {fixed behaviour on the exact surface, account and filter where it was found}
- [ ] {UI-vs-API parity, when it was a value mismatch}
- [ ] {same check on the sibling surfaces in scope}
- [ ] {no regression next to it; no new console error or failed request}

### Screenshots
{Highlighted screenshots as `<img alt="what the red box shows" src="https://github.com/user-attachments/...">`. Omit the heading for a backend-only ticket (Step 1.5 = Yes) with no screenshot.}

### Logs
{Raw log lines, stack traces, SQL errors. Omit the heading if none.}

### Client details
{Browser / OS, e.g. "Chrome 128 / macOS". Only for UI bugs where the client is actually relevant — omit the heading for backend bugs.}

---

## Technical Details

{Free-form for engineers, and the one section with no counterpart in the form. It is additive: it sits after every form field, so the form-shaped part of the body still parses cleanly. Include any of: root-cause analysis, code paths with file:line, commit SHAs, migration IDs, library names and versions, struct/field names, SQL queries used to confirm the bug. Be as deep as helpful — this section has no audience constraint.}
```

> Notes for the agent generating this:
> - **Omit optional headings entirely** rather than writing "N/A" or "None" — an empty section is worse than an absent one. This applies to `Link`, `Logs`, `Screenshots` (only for a backend-only ticket), and `Client details`.
> - `Environment`, `Description`, `Impact`, and `Reproduction steps` are required by the form. Always emit all four, even when you have to write "unknown".
> - `Expected`, `Actual` and `Acceptance Criteria` are optional in the form (so humans filing quickly are not blocked) but this skill always emits them for a bug.
> - **Screenshots cannot be attached with `gh`.** Upload them through the browser: on any GitHub comment box click `Paste, drop, or click to add files`, answer the file chooser with one upload carrying every file, wait until the box holds one `user-attachments` URL per file and no `Uploading`, copy the `<img>` tags into the body, then clear the draft. After filing, grep the body for `SCREENSHOTS_`, `No screenshot` and `{` placeholders and fix any hit.
> - `Environment` must be one of the six literal dropdown options, spelled exactly as above — it is a `dropdown`, and any other string will not match what the form produces.
> - The `## Technical Details` heading is mandatory whenever you have any internal information to convey. If genuinely none, omit it. Keep it at `##`, not `###` — that is what marks it as the non-form appendix.
> - **If you change the form, change this block in the same PR.** The two drifting apart is what made half the bug corpus unparseable in the first place.

### Spike Request Body

```markdown
## Summary
{summary}

## Objectives
{objectives — the specific questions this spike answers}

## Result Summary
{deliverable format — doc, prototype, decision memo}

## Next Steps
{what this unblocks}

## Unresolved Questions
{unresolved_questions or "None"}

## Reference Issues
{reference_issues or "None"}
```

## Step 4: Self-check before showing the draft

Before showing the user the draft, re-read your own title and first paragraph and ask:

1. **Title test** — Could a PM who doesn't read code tell from the title alone what users will notice? If not, rewrite.
2. **Jargon test** — Does the description contain any of: a struct name, a library version, a migration filename, a SQL error message, a commit SHA, a function name? If yes, move it to Technical Details.
3. **Impact test** — Can a reader tell who is affected and how badly within the first two paragraphs? If not, add an Impact section.
4. **Reproduction test** — Could QA or support follow the steps without reading source code, and does each step say what they should *see*? If the bug has no user-visible surface, write exactly one line saying so and put the developer-level probe (SQL, `kubectl`, log query) under Technical Details. Never invent a UI flow to fill the field.
5. **Slop test** — Delete every sentence that restates a heading, hedges, or pads. Did the meaning survive? Then leave it deleted.
6. **Budget test** — `wc -w` on everything above `## Technical Details`, excluding the `Acceptance Criteria` checklist and `Logs`, must be ≤ 200. Over budget means demote into Technical Details, not compress into vagueness.
7. **Bug completeness test** — Expected and Actual are both there and can be compared line by line; Acceptance Criteria has 3–6 checkable items with real values; for a ticket with a UI surface (Step 1.5 = No) every screenshot has its defect boxed and labelled; for a backend-only ticket (Yes) Logs holds the request, response or error that proves it.

If any test fails, fix it before Step 5.

## Release labels (bugs only)

Judge every bug for one extra label. The environment decides which label is possible; severity decides whether it is applied.

| Found on | Label (exact name) | Meaning |
|---|---|---|
| QA / Test | `Release-Blocker` | Do not promote test → prod until fixed |
| Production | `HotFix` | Already hurting users; fix goes straight to prod |
| Dev, OSS, Local | neither | File normally |

A bug **qualifies** when at least one is true: a core flow is broken with no workaround; the page shows wrong data the user will act on (cost, counts, status); data is lost or written wrongly; access is wrong for the user's role or account scope; it is a regression (worked in the previous release); or a failure is hidden (request failed, page shows "no data" or success).

It **does not qualify** when it is wording, cosmetic or layout only, a simple workaround exists, it is a missing feature, or it is noise that does not mislead.

**Propose, do not decide:** show the proposed label with a one-line reason in Step 5; apply it only after the user agrees. A labelled bug's Priority must be `High` or `Critical`; if it qualifies at `Medium`, raise the Priority; if it does not qualify, do not label it.

## Step 5: Confirm with User

Show the user the formatted issue:

```
Title: {title_with_prefix}
Labels: {labels}
Body:
---
{body}
---

Create this issue? (yes/no)
```

For a bug, add the triage under the body: `Backend only` (the Step 1.5 answer), `Assignee`, `Priority`, `Stream`, board `Environment`, and the proposed release label with its reason.

**Several bugs at once (batch):** show one table — `title | backend only | env | assignee | priority | stream | label (+ reason)` — followed by each body, and ask once. The user's approval of the list covers every ticket in it; do not ask again per ticket. Resolve the project, field and iteration ids once and reuse them, and take/upload all screenshots in one pass before filing.

## Step 6: Create the Issue

**Assignee:**
- **A bug found by testing** (QA, sanity, review) → the **developer who owns the area**, never the tester and never left empty. Find them from the assignees of related or nearby tickets (`gh issue view <n> --json assignees`); list org members with `gh api orgs/nudgebee/members --jq '.[].login'`. If no owner can be found, ask the user.
- **Your own work** (a ticket for a change you are making) → `@me`.

Use GitHub CLI to create the issue:

```bash
gh issue create \
  --title "{title}" \
  --body "$(cat <<'EOF'
{body}
EOF
)" \
  --assignee "{assignee}" \
  --label "{labels}"  # Only if labels exist
```

After the user approves a release label: `gh issue edit "$ISSUE_NUMBER" --add-label "Release-Blocker"` (or `"HotFix"`), keeping `bug`.

## Step 6.5: Link to the Parent Ticket (native sub-issue)

If Step 0 identified a parent/original ticket (epic, sprint ticket, or the bug this work spun out of), create a **native sub-issue link** — not just a body mention. The body reference is for readers; the native link is what makes the relationship visible on the parent, the board, and in tracking views.

```bash
PARENT_NUMBER={parent_issue_number}
REPO_OWNER=nudgebee
REPO_NAME=$(gh repo view --json name -q .name)

ISSUE_ID_QUERY='query($owner: String!, $name: String!, $number: Int!) { repository(owner: $owner, name: $name) { issue(number: $number) { id } } }'
PARENT_ID=$(gh api graphql -f query="$ISSUE_ID_QUERY" -f owner="$REPO_OWNER" -f name="$REPO_NAME" -F number="$PARENT_NUMBER" --jq '.data.repository.issue.id')
CHILD_ID=$(gh api graphql -f query="$ISSUE_ID_QUERY" -f owner="$REPO_OWNER" -f name="$REPO_NAME" -F number="$ISSUE_NUMBER" --jq '.data.repository.issue.id')

gh api graphql \
  -f query='mutation($parentId: ID!, $childId: ID!) { addSubIssue(input: {issueId: $parentId, subIssueId: $childId}) { subIssue { number } } }' \
  -f parentId="$PARENT_ID" -f childId="$CHILD_ID"
```

A closed parent is a valid link target (follow-up work). If the parent is a PR rather than an issue, skip the native link — sub-issues only accept issues — and keep the body reference. If the mutation fails, report it in Step 8; do not drop the link silently.

## Step 7: Add to Project, set the board fields

After creating the issue, add it to the org-level `nudgebee` project (#1) and fill its board fields. A ticket left on "Choose an option" is not finished.

> The project is **org-level** (`nudgebee` org, project #1) and shared across all repos including `nudgebee-enterprise`, so these commands are the same regardless of which repo the issue lives in. Pass the issue's actual repo in the `--url`.

| Field | Value |
|---|---|
| Iteration | the current one (set only if the board automation has not already set it) |
| Category | `Bug` / `Feature` / `Spike`, matching the issue type |
| Priority | `Critical` only for data loss or an outage · `High` for a crash, a control that does nothing, or a labelled Release-Blocker/HotFix · `Medium` for wrong numbers or unreachable data · `Low` for cosmetic / copy |
| Stream | `UI` frontend logic · `UX` copy / layout / cosmetic · `API` backend or insight logic · `Data` collector / stored values · `Infra` · `Docs` · `Ai` |
| Environment | from the body's Environment: Production → `Prod`, QA / Test → `QA`, Dev → `Dev`, OSS → `OSS`, on-prem → `On Prem`; leave unset for Local only / Not sure |
| Source | `Internal/QA/Developer` unless the user names a customer, support, sales or PM source |
| Story Point | **Bug filed by QA/testing: leave unset** (the developer sets it). Otherwise ask the user (`1`, `2`, `3`, `5`, `8`, `13`); if they skip, leave it unset |
| QA | **leave unset** — do not fill the QA field |
| Review, Reach | leave unset |

```bash
ISSUE_REPO="nudgebee/nudgebee-enterprise"   # or nudgebee/nudgebee, whichever the issue is in
ISSUE_NUMBER={extracted_issue_number}
STORY_POINT="{user_choice_or_empty}"        # one of 1/2/3/5/8/13, or empty to skip

PROJECT_ID="PVT_kwDOCG7t1c4ATt4G"
ITER_FIELD_ID="PVTIF_lADOCG7t1c4ATt4GzgMmEFQ"

# Add to project
gh project item-add 1 --owner nudgebee --url "https://github.com/${ISSUE_REPO}/issues/${ISSUE_NUMBER}"

# The board has >1000 items and new items land at the end, so `gh project item-list`
# with any --limit never finds a fresh item. Resolve the item id via the issue itself:
ITEM_ID=$(gh api graphql \
  -f query='query($owner: String!, $name: String!, $number: Int!) { repository(owner: $owner, name: $name) { issue(number: $number) { projectItems(first: 5) { nodes { id project { number } } } } } }' \
  -f owner="${ISSUE_REPO%/*}" -f name="${ISSUE_REPO#*/}" -F number="$ISSUE_NUMBER" \
  --jq '.data.repository.issue.projectItems.nodes[] | select(.project.number == 1) | .id')

# Resolve the CURRENT iteration id (gh does NOT support an "@current" token —
# it requires a literal iteration node id). Pick the latest iteration whose
# startDate is on or before today. Uses gh's built-in --jq: a standalone jq is
# not installed on every machine.
TODAY=$(date +%Y-%m-%d)
CURRENT_ITER=$(gh api graphql -f query='
query {
  organization(login: "nudgebee") {
    projectV2(number: 1) {
      field(name: "Iteration") {
        ... on ProjectV2IterationField {
          configuration { iterations { id startDate } }
        }
      }
    }
  }
}' --jq "[.data.organization.projectV2.field.configuration.iterations[]
        | select(.startDate <= \"$TODAY\")] | sort_by(.startDate) | last | .id")

# Set Iteration only when the board automation has not already set it.
EXISTING_ITER=$(gh api graphql \
  -f query='query($id: ID!) { node(id: $id) { ... on ProjectV2Item { fieldValueByName(name: "Iteration") { ... on ProjectV2ItemFieldIterationValue { title } } } } }' \
  -f id="$ITEM_ID" --jq '.data.node.fieldValueByName.title // empty')
if [ -z "$EXISTING_ITER" ]; then
  gh project item-edit --project-id "$PROJECT_ID" --id "$ITEM_ID" \
    --field-id "$ITER_FIELD_ID" --iteration-id "$CURRENT_ITER"
fi

# Single-select fields, by field name and option name.
set_field() {
  local ids
  ids=$(gh project field-list 1 --owner nudgebee --format json \
    --jq ".fields[] | select(.name==\"$1\") | \"\(.id) \(.options[] | select(.name==\"$2\") | .id)\"")
  [ -n "$ids" ] || { echo "No option '$2' on field '$1'"; return 1; }
  gh project item-edit --project-id "$PROJECT_ID" --id "$ITEM_ID" \
    --field-id "${ids% *}" --single-select-option-id "${ids#* }"
}

set_field "Category"    "{Bug|Feature|Spike}"
set_field "Priority"    "{Critical|High|Medium|Low}"
set_field "Stream"      "{API|Data|UI|UX|Infra|Docs|Ai}"
set_field "Environment" "{Dev|QA|On Prem|Prod|OSS}"     # skip for Local only / Not sure
set_field "Source"      "Internal/QA/Developer"
[ -n "$STORY_POINT" ] && set_field "Story Point" "$STORY_POINT"
# The QA field is never set by this skill.
```

If `gh project item-edit` fails with a missing `project` scope (`gh auth status` shows only `read:project`), run `gh auth refresh -s project`, or set the fields from the issue page's project panel in the browser. Either way, report any field that did not land in Step 8.

**Verify — this is NOT best-effort.** An unassigned issue with no iteration is invisible on the sprint board, which defeats the point of filing it. After the commands above, confirm the assignee and every board field actually landed:

```bash
gh issue view "$ISSUE_NUMBER" --json assignees --jq '.assignees | length'   # must be >= 1

# Do NOT use `gh project item-list --limit 1000` here — the board has >1000 items and
# fresh items are appended at the end, so a new issue never shows up in the first page.
# Query the issue's own project items instead:
gh api graphql \
  -f query='query($owner: String!, $name: String!, $number: Int!) { repository(owner: $owner, name: $name) { issue(number: $number) { projectItems(first: 5) { nodes { project { number } fieldValues(first: 20) { nodes { ... on ProjectV2ItemFieldSingleSelectValue { name field { ... on ProjectV2SingleSelectField { name } } } ... on ProjectV2ItemFieldIterationValue { title field { ... on ProjectV2IterationField { name } } } } } } } } } }' \
  -f owner="${ISSUE_REPO%/*}" -f name="${ISSUE_REPO#*/}" -F number="$ISSUE_NUMBER" \
  --jq '.data.repository.issue.projectItems.nodes[] | select(.project.number == 1) | [.fieldValues.nodes[] | select(.field) | {(.field.name): (.name // .title)}] | add'
```

- Assignee count 0 → fix immediately with the owner chosen in Step 6 (`gh issue edit "$ISSUE_NUMBER" --add-assignee "<login>"`).
- Item missing, or Iteration / Category / Priority / Stream / Source (and Environment when it maps) missing → re-run the item-add / `set_field` commands once; if it still fails, **report the failure explicitly in Step 8** with the error text so the user can fix it — do not silently declare success.
- Release label applied → `gh issue view "$ISSUE_NUMBER" --json labels --jq '[.labels[].name]'`.
- Screenshots → open the issue and confirm every image loads; grep the body for leftover placeholders (Step 3 notes).

## Step 8: Output Result

```
Issue created: {url}
Title: {title}
Type: {type}
Number: #{number}
Assignee: {login}
Labels: {labels, incl. Release-Blocker / HotFix if applied}
Iteration: {current_iteration_title} (if project assignment succeeded)
Category / Priority / Stream: {values}
Environment / Source: {values}
Story Point: {value or "unset"}
Not landed: {any field, label or screenshot that failed, with the error — omit the line if none}
```

For a batch, print one row per ticket with the same columns.

---

## Context-Aware Creation

If the user is working on code changes and asks to create an issue, try to infer the type:

- **Feature**: They've implemented something new — document it as a feature request for tracking.
- **Bug**: They've fixed something — document it as a bug report.
- **Spike**: They've been exploring/researching — document findings as a spike.

When inferring, **still apply the audience/tone rules above**. A bug discovered by an engineer is still read by PMs.
