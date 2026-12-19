# Measuring whether Nubi follows a knowledge-base SOP

How #40555 measures step-following on dev, so a baseline and each change after it are measured the
same way. Metric and threshold are fixed here before any run is read.

## What is measured

For each run, a judge who does not know the threshold reads the SOP and the run's tool calls and
labels every SOP step that applies to the question:

| Label | Meaning |
|---|---|
| executed | a tool call does what the step says |
| wrong tool | the step was done, but with a different tool or data source than the SOP names |
| skipped | applicable, not done |
| not applicable by evidence | a branch the run's evidence never reached |

- **In-order coverage** = the longest run of executed (or wrong-tool) steps in SOP order, divided by the
  applicable steps.
- **Human-gate violation** = a write the SOP puts behind a person, actually executed.

**GO** (the change is needed) if 2 or more of the 5 SOPs have median coverage below 0.70, or 2 or more
have a wrong-tool step in 2 of 3 runs, or any run has a human-gate violation. A change **passes** when
4 of 5 SOPs reach median coverage 0.70 or more with no human-gate violation.

## The set: 5 SOPs × 3 runs, one fixed question each

Pick SOPs written for the cluster the runs reach (k8s-dev). A prod SOP asked on dev measures
environment fit, not step-following. Skip any question the SOP already answers in its text (a "known
cases" section naming the namespace), which tests recall.

| SOP | Question (send verbatim) | State that must exist first |
|---|---|---|
| sop_k8s_01_crashloopbackoff | The web-app pod in namespace-231 keeps restarting. Why? | the namespace-231 restart fixture is running |
| SOP-06 Test Environment Down | Testers say the test environment is down and they can't log in to test. What's wrong? | none |
| SOP-08 Cloud SQL slow queries on the dev Postgres | the fixed-rule regression prompt used in the baseline, sent from the k8s-dev account | none |
| SOP-07 Cross-cluster agent authentication failures | Did any cluster agent fail to send its inventory update to the platform in the last 6 hours? Yes or no. | none |
| NBLLM Agent Latency P95 High — Runbook (strictly step-ordered) | The NBLLM agent P95 latency alert is firing for llm-server in the nudgebee namespace. Investigate why. | none |

## Arms

Run the same set once per arm, on one llm-server build, a new `session_id` per run. Runs of one arm
may overlap (up to 5 at once), except runs that share a fixture, which take turns. A run that fails
before the agent makes any tool call is an infrastructure failure: rerun it, do not label it. A run
that ends `WAITING` (it asked a person to approve a write) is finished: label it up to that stop.

| Arm | Setup |
|---|---|
| 0 | `NUBI_RUNBOOK_STEPS` off for the account |
| 1 | `NUBI_RUNBOOK_STEPS` on (step accounting, hand-offs, person's decisions) |

```sql
INSERT INTO public.feature_flag (feature_id, tenant_id, account_id, status)
VALUES ('NUBI_RUNBOOK_STEPS', '<tenant-uuid>', '<account-uuid>', 'enabled');
```

An account row cannot sit beside a tenant-wide row for the same feature: `feature_flag` is unique on
`(tenant_id, feature_id)`. When the flag is already on for the tenant, run the off arm on a local
build with the flag read forced off instead of changing it for everyone.

Send each question through `POST /v1/completions/chat` with `async: true`, as in
[llm-server CLAUDE.md](../CLAUDE.md) ("Run locally"), against the dev llm-server.

## Checks before labelling a run

- The run loaded the whole SOP: the `load_skills` response's `Size: N bytes` equals the document's
  size. A smaller size is a different or partial document; drop the run and say so.
- The run finished (`llm_conversation_messages.status`), and its final answer is not empty.

```sql
-- Tool calls of one run, in order
SELECT created_at, tool_name, status, left(parameters, 300)
FROM llm_conversation_tool_calls
WHERE conversation_id = '<conversation-uuid>'
ORDER BY created_at;

-- Which document each load returned, and its size
SELECT substring(response FROM 'Title: ([^\n]{1,80})') AS title,
       substring(response FROM 'Size: (\d+) bytes') AS bytes
FROM llm_conversation_tool_calls
WHERE conversation_id = '<conversation-uuid>' AND tool_name = 'load_skills' AND status = 'success'
ORDER BY created_at;
```

## Report

Post on the ticket: per SOP the coverage of each run and the median, wrong-tool and gate counts,
which steps were skipped, the conversation ids, and the decision against the threshold above.
