# Skill pick-rate eval

Does a normal chat load the right skill for a question asked the way users ask it?
The eval brings its own skills and questions, so the numbers don't depend on what
an account happens to hold:

- `skills.json`: 20 synthetic skills for made-up services (cart-api, ledger-worker,
  events-bus…), including near-miss pairs such as a service's incident runbook and
  its release checklist, so picking the wrong one of two similar skills shows up.
- `cases.json`: questions phrased the way users ask (no skill names, no `/`), each
  with the skills that count as right (`expect`), or an empty list when no skill
  should load.

| Number | Meaning |
|---|---|
| Accuracy | Of all cases, the share that ended correctly: a right skill loaded, or nothing loaded when nothing should |
| Precision | Of the chats that loaded any skill, the share where a right one was loaded |
| Recall (right skill) | Of the cases that should load a skill, the share where an expected skill was loaded |
| F1 | Harmonic mean of precision and recall |
| Wrong skill | Of the cases that should load a skill, the share where only other skills were loaded |
| Missed | Cases that should load a skill but loaded none |
| False load | Of the cases that should load none, the share where any skill was loaded |

A skill counts as loaded when a `load_skills` call in the chat recorded it as a
reference (`llm_conversation_tool_calls.references`, `type = knowledge_base`).
`load_skills` is called with an opaque candidate id, so the reference is what names
the skill.

## Run

Use an account set aside for this eval: the account's own skills compete with the
eval's, so numbers are only comparable within one account. The run creates the 20
skills in the account (account-scoped knowledge bases), waits until they are
indexed, and removes them at the end, also when the run fails. A knowledge base is
only removed when its name and description both match a fixture.

Each case is sent as a normal chat with `nbctl nubi query`, under your nbctl login
(production model and settings, normal agent routing). `nbctl` doesn't return a tool
call's references, so the skills each chat loaded are read from the database:

```sh
export NB_ENDPOINT=https://<your app host> NB_API_KEY=...   # create/remove the skills
export LLM_SERVER_DB_URL=...                                  # read-only use
python -m skill_pick.run --profile dev --account <account id> --repeat 3
```

- `--only id1,id2` runs some cases; `--parallel` sets chats at once within a run (default 2).
- A chat that stops at an approval prompt is still scored: what it loaded before the
  prompt is what selection chose.
- Every case is a real chat: 36 chats per run, and they may run read-only cluster
  commands as usual.

It prints one row per run plus the mean (± half the spread between runs), and a per-case table with each
run's outcome and the skills loaded. Full results go to `skill_pick_results.json`.

Run it on the same build at least twice before comparing a change: single runs vary.
Hold the model fixed; this compares skill selection, not models.

## Changing the set

Keep skills and questions synthetic: this directory ships in the open-source repo.
A new question should target a skill in `skills.json`; a new skill should come with
at least one question, or be a deliberate near-miss of one that has.
