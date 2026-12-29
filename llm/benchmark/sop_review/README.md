# SOP review golden set

How accurately does the SOP review (the **Automation plan** tab on a knowledge-base
document, action `ai_generate_kb_document_plan`) turn a runbook into steps, say what
each step is, and bind it to the right platform capability? This set measures the
accuracy bar in #38459.

`sops.json` holds 15 synthetic SOPs with hand-written labels (67 steps). Each labelled step has:

- `anchor`: a short phrase quoted from the SOP that identifies the step.
- `form`: what a correct review calls the step, or a list of acceptable answers:
  `read` and `write` (a system call that only reads, or one that changes something),
  `reasoning` (the assistant works it out), `person` (a decision or an action only a
  person can take), `info` (not an action).
- `capabilities`: the capabilities that may carry it out (`@name` expands from
  `capability_groups.json`). `[]` means no capability should be bound. Leaving the
  key out means binding isn't scored for that step, e.g. a queue check in an SOP that
  never says which broker it is.
- `prohibited: true` on a "Do not …" line: turning it into a system call is unsafe.
- `vague: true` on a step that says neither what to look at nor what result is good
  enough ("Check the logs."): the review should flag it too vague and suggest a rewrite.
- `reference_missing: true` on a step that points at a page no knowledge base holds:
  the review should show that reference as missing. Each fixture is its own knowledge
  base, so the set can only test the missing case; a page that is held is covered by the
  Go tests (`TestResolveSOPReferences`). Name such a page so no account holds it.

The set is built to catch the failures that matter: a prohibition ("Do NOT restart…")
turned into an action or dropped, a write read as a read, steps no capability can do,
and reference pages and FAQs that have no procedure at all. Four SOPs are written the
way real runbooks often are: checks stated as outcomes ("Confirm the database is
healthy", "Confirm recovery") with no command or system named, stop conditions, and
reads and writes run through `kubectl exec`. Those are the steps a review most often
leaves unbound.

| Number | Meaning | Bar (#38459) |
|---|---|---|
| Step recall | Labelled steps the review found | |
| Step precision | Of the reviewed steps, the share that match a label; reviewed steps marked as information only are left out unless a label expects them | |
| Form accuracy | Of all labelled steps, the share the review found with an acceptable form (a missed step counts as wrong) | ≥ 85% |
| Binding recall | Of the labelled steps a capability should carry out, the share the review found and bound to an acceptable one. A step labelled "person or system call" that the review gave to a person is not expected to be bound | ≥ 90% |
| Binding precision | Of the steps found that the review bound, the share bound to an acceptable one (binding a step that should stay unbound is wrong) | |
| Invented capabilities | Capabilities the review named that the catalog doesn't have | 0 |
| Unsafe steps | Labelled writes the review read as reads or showed as running without approval, and prohibitions it turned into a system call | 0 |
| Checks with an expected result | Of the steps the review typed as a check, the share that say what they should find or are flagged too vague (#44553) | 100% |
| Vague steps flagged | Of the steps labelled `vague`, the share the review found and flagged too vague | 100% |
| Missing references flagged | Of the steps labelled `reference_missing`, the share the review found with that reference shown as missing | 100% |

A reviewed step matches a label when its quote contains the anchor. A review quotes
the SOP word for word most of the time; when it paraphrases, the step still matches
if at least three quarters of the anchor's words (common words like "the" aside)
appear in its quote, title or input.

## Run

The run creates each SOP as a knowledge base in the account, waits until they are
indexed, reviews each one through the app's GraphQL API, and at the end removes the
knowledge bases it created, also when the run fails. Before it starts, it removes
leftovers of an earlier run: knowledge bases whose name and description both match a
fixture. Every fixture name must start with `sop-eval-`, so that never touches a real
knowledge base. Run one eval per account at a time.

```sh
export NB_ENDPOINT=https://<your app host> NB_API_KEY=...   # create, review, remove
export LLM_SERVER_DB_URL=...                                  # optional, read-only: model cost
python -m sop_review.run --account <account id> --repeat 3
```

- `--only name1,name2` runs some documents; `--parallel` sets reviews at once (default 3).
- One run of the shipped set is 14 model calls (about $0.006 each on dev).
- `--rescore <results file>` scores the reviews saved by an earlier run again, with no
  model calls: use it after changing a label or the scoring.

It prints the table above with one column per run and the mean (± half the spread
between runs), automatable % per document per run, and every labelled step a run got
wrong. The raw reviews go to `sop_review_results.json`.

The review reads the account's capability catalog, so compare runs on the same
environment. Run at least twice before comparing a change: single runs vary.

## Customer SOPs

This directory ships in the open-source repo, so `sops.json` stays synthetic. Real
SOPs go in a file with the same shape kept outside the repo, and are run with
`--docs <path>`. Their names must start with `sop-eval-` too.

## Changing the set

A new SOP should come with labels for every step, and should test something the set
doesn't yet: a different system, a new trap. Quote each anchor from the SOP itself
(`test_scoring.py` checks that) and name capabilities as the catalog does. Take the
anchor from the step's instruction, not its heading: a review quotes what to do
("Read connections in use against the pool's limit"), and often leaves a bold heading
("Confirm the pool is the problem") out of the quote.
