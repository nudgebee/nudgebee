# Observability — Service Guide

This package reads metrics, logs and traces from every observability provider through one set of interfaces (`LogSource`, `MetricSource`, `TraceSource` in `service.go`) and serves them to the screens, utilisation, event evidence, workflow tasks, the knowledge graph and Nubi.

## Working on a provider: use the playbook

Before you add a provider, add a signal (logs, metrics, traces, alerts) to an existing one, fix a provider-specific bug, or review a provider PR, read [`provider-playbook/PLAYBOOK.md`](provider-playbook/PLAYBOOK.md) (enterprise repo only; the directory is excluded from the OSS snapshot). It is the checklist for every vertical a provider touches: configuration and auth, field mappings, query sources, utilisation, alerts and evidence, UI, Nubi agents, docs, and the end-to-end tests that prove each one.

Read the sections the task touches, not the whole file. Then:

1. Run the wiring audit on your branch before opening the PR and fix every gap it reports for your provider, or mark it not applicable with a reason:
   `python3 api-server/services/observability/provider-playbook/provider_registry_audit.py --ref HEAD`
2. For a new provider, propose the epic and sub-issues from the playbook's epic template, and create them only after the user confirms (through `/create-issue`; the root CLAUDE.md forbids creating issues unprompted). Hold the change to the playbook's Definition of Done.
3. A provider is not done when its queries return data. Most provider bugs here were a list or switch nobody added the provider to, which fails with no error: an empty drop-down, a blank Service Map, a mapping that matches nothing.

## UI support for a provider: use the shared flow, not provider-specific code

The query screens drive every provider through the same calls (`metrics_list_names`, `metrics_list_labels`, `metrics_list_label_values`, the default-provider lookup), and the provider's `MetricSource` / `LogSource` answers them. When a provider is missing on screen, add it to the existing hand-maintained provider lists and let the backend's answers do the rest. Do not add provider-specific UI branches, operators, query builders or formatting unless the shared flow cannot handle the case, and say why in the PR.

For that to work, the source has to answer the shared calls the way a store like Prometheus does:

- **Native metric names, no mapping.** `FetchMetricList` returns the names the provider itself uses (Prometheus metric names, ScienceLogic presentation names, …). Do not rename them into a Nudgebee vocabulary, and do not collapse them into one pseudo-metric with the real name hidden in a label.
- **At least one operator.** `GetSupportedOperators` must list `_eq` at minimum. The Builder asks for label values only after an operator is picked, so an empty list stops it at the operator step.
- **Labels and values the Builder can use.** Label values must work from the metric and the label, honouring `label_matchers` when values depend on other labels, and `GetQuery` / `FetchMetricsQuery` must accept the Builder's label matchers.

Example (#42963): ScienceLogic answered the metric list with one pseudo-metric, `sl1`, and listed no operators. Its metric list never loaded only because `sciencelogic` was missing from the provider lists in `LogQueryBuilderAutocomplete.jsx`. Past that, the Builder stopped at the operator step. The fix is in the source (native presentation names, `_eq`, matchers), not an SL1-specific builder.

## When you find a gap the playbook does not cover, update it

If the work turns up something the playbook misses, update it rather than only fixing the instance. That covers a new hand-maintained list or switch, a failure class no section mentions, a stale path or step, or a check that was a false positive.

- Fix what the task asked for first; do not widen the provider change.
- Then edit `PLAYBOOK.md` per its "Keeping this playbook current" section: name the file, the function or list, the failure it prevents, and the issue or PR that found it.
- If the gap is a hand-maintained list, add a `CHECKS` entry to `provider_registry_audit.py` and re-run it.
- Ship the playbook change as its own PR titled `docs(observability): <what the playbook now covers>`, linked to the issue that surfaced the gap. Tell the user you found the gap and propose the PR; open it once they agree.
