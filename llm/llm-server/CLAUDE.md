# llm-server

Go service behind Nubi (the in-app AI). It also routes each chat or alert to an agent. The agent loops over LLM calls and tools (kubectl, cloud CLIs, logs/metrics/traces, DBs, tickets, MCP) and writes everything to `llm_conversation_*` tables. Repo-wide rules (PR flow, migrations, commit format) live in the root `CLAUDE.md`. This file covers only what is specific to llm-server.

## How to work

Optimize for the long-term health of the code, not for how much code you write. Sometimes the right answer is not to change the code at all.

- **Find the root cause first.** Read how the code works and check git history for why it is this way. Fix the cause, not the symptom.
- **Reproduce before fixing.** Don't trust the issue text, the error message or the proposed fix. Show the problem exists with a small reproducer; if you can't, keep investigating instead of guessing.
- **Reuse what exists.** Look for how the repo already solves similar problems and follow that. Only do it differently with a concrete reason.
- **Smallest diff.** A one-line fix stays one line. No unrelated refactors, new helpers, extra comments, formatting churn, debug scripts or generated files.
- **Only valuable work.** Skip cosmetic and speculative changes. If the current code is already correct, say so instead of inventing work.
- **Verify, then own it.** Run the relevant tests, lint and checks. Never claim a pass you didn't see; say what you couldn't run. Read the final diff, think about edge cases and other callers, and after opening a PR, fix CI failures before asking for review.

## Validate & test

```bash
make lint                                   # golangci-lint run (CI uses golangci-lint-action)
make test                                   # go test -race ./... with coverage
go test -race -run TestName ./agents/core   # one test
go vet -tags e2e ./...                      # CI type-checks e2e files; it does not run them
make validate                               # lint + test, required before build; takes 10+ minutes
```

- **Already failing on clean `main`:** `TestDoIterationParallel_{MultipleClientToolsAggregated,SameClientToolMultipleCalls,ConcurrentStatusAccess}` and `agents/core` as a whole. They are unit tests, but the executor path behind them opens a real Postgres connection. With no DB, the ping retries until the tests' fixed 5s/15s deadlines fire, and the message reads "possible deadlock". If only these fail, your change didn't cause it. Confirm by running them on `main`, and say so in the PR.

## Run locally (dev cluster; needs Cloudflare)

```bash
kubectl port-forward -n nudgebee svc/services-server        8120:8000 &
kubectl port-forward -n nudgebee svc/rag-server             8700:9999 &
kubectl port-forward -n nudgebee svc/relay-server           8110:8080 &
kubectl port-forward -n nudgebee svc/cloud-collector-server 8001:8000 &   # not 8000: llm-server's own default port
kubectl port-forward -n nudgebee svc/llm-gateway            8300:8000 &
```

- **`.env`:** viper reads it from the current directory and its parent (`config.go` adds `.` and `..`). That means a `.env` in `llm-server/` is picked up by package tests, which then hang on real DB connections. Generate it from the `nudgebee` k8s secret (`kubectl -n nudgebee get secret nudgebee -o json`, base64-decode every key). Repoint every in-cluster URL to the forwards above. Then run the built binary from a directory outside the worktree. Never commit it.
- **Relay gotcha (the most expensive silent failure here):** the in-cluster value is `http://relay-server:8080`; set it locally to `RELAY_SERVER_ENDPOINT=http://127.0.0.1:8110` to match the forward. If it's unset, it falls back to `127.0.0.1:52832`. The server boots fine, then every kubectl/CLI tool call fails with `unable to access relay server`, which looks like an agent regression. A dropped port-forward fails the same way. Grep for that string before trusting any run.

```bash
curl -X POST localhost:$PORT/v1/completions/chat -H "X-ACTION-TOKEN: $LLM_SERVER_TOKEN" \
  -H "x-tenant-id: <tenant>" -H "x-user-id: <user>" -H "Content-Type: application/json" \
  -d '{"query":"why is checkout crashlooping?","account_id":"<id>","session_id":"<uuid>","async":true}'
```

With `async:true` it returns 202, so then poll `POST /v1/completions/chat_get` for the answer. Tenant comes from headers; `account_id` alone returns 401. To re-run, send the same `session_id`, which appends a new message. Other routes: `/v1/agents/*`, `/v1/conversations/*`, `/v1/conversation/*`, `/v1/capabilities`, `/health`.

## Package map

- `cmd/`: entrypoint. `cmd/imports_enterprise.go` blank-imports `ee/`.
- `api/`: Gin handlers. Chat is in `chains.go` (`/v1/completions/*`). Also watches, remediation, event RCA and agents.
- `agents/`: concrete agents, one `agent_<name>.go` each (`chain_router.go` is the router). `agents/core/`: framework (executor, planners, critique, tool approval, scratchpad, memory hooks).
- `tools/`: tool implementations, one `tool_<name>.go` each. `tools/core/`: tool interface, factory, MCP integration.
- `llms/<provider>/`: provider clients forked from langchaingo. Fix provider-API quirks inside that provider's `GenerateContent`.
- `llms/runtime/` (`llmruntime`): every LLM call goes through it. It handles config/tier resolution, retries, circuit breaker, caching and token/cost usage. It never imports `agents/core`; it reaches it through `ConversationPort`.
- `llms/classify/`: LLM calls that pick one answer from a fixed list.
- `prompts/`: YAML prompts under `prompts/default/v1/{planners,agents,_fragments,_persona,tools,utilities}`, embedded in the binary.
- `knowledge/`: KBs, skills, RAG client. `analytics/`: AI cost reports. `attachments/`: images. `memory/`: legacy memory store.
- Also: `budget/` (LLM spend limits), `audit/`, `workspace/`, `cloud/`, `events/`, `services_server/` (client for services-server).
- `watch/`: watch dispatcher (leader-elected). `relay/`: calls into customer clusters. `security/`: `RequestContext`, auth, egress filter. `config/`: all config. `common/`: DB, MQ, worker pools.
- `ee/`: enterprise-only (memory-v2, PII scrubbing, Worker Bees, egress rules), stripped from the OSS build. `agents/core` exports hook variables; EE packages set them in their `init()`. OSS code must never import `ee/`; CI enforces this with `oss-boundary`. The OSS build also deletes every path in the repo-root `.oss-exclude` (memory prompts, `prompts/registry_memory.go`, memory e2e tests), so OSS code must not refer to those either. Add new EE-only files there.
- Import direction is one-way: `agents/core` → `llms/classify` → `llms/runtime` → `tools/core`. Never add an import that points back up.

## How a request runs

1. `POST /v1/completions/chat` creates or resumes the conversation. With `async`, it queues to a worker pool and returns 202.
2. Agent selection: an `@agent` in the query picks it directly; otherwise the router classifies the question (Investigate / FinOps / search / automation / general). Lookup is `core.GetNBAgent(ctx, name, accountId, status)`.
3. Planner: ReAct and Orchestrating agents run **ReAct4** (`planner_react_4.go`, the provider's native tool calling). That is the default when `LLM_SERVER_PLANNER_ENGINE=auto`, for every provider except sagemaker and huggingface, which fall back to ReAct3 (XML actions). Tool, Custom and Classification agents use their own planners. `executor_planner.go` runs the iterations: parallel actions, dependency and condition gates, persistence.
4. Sub-agents and tools: orchestrators call specialist agents and tools. CLI tools run in a per-account workspace pod through relay-server (`docs/workspace_design.md`). Writes go through tool approval.
5. Claim critique checks findings against the evidence index. Then the response formatter adds citations. Background tasks afterwards: title, memory extraction, follow-up suggestions.

Other entry points: alert auto-RCA (`/event/rca` + MQ consumer), watches (`docs/watch_functionality.md`), remediation (`api/remediation*.go`), automation runs from workflow-server.

## Hard rules

- **Never edit `planner_react_3.go`.** ReAct3 is fallback only. Put new planner behaviour in ReAct4 or shared code (`planner_react_shared.go`, `executor_planner.go`). Fix agent-specific bugs in the agent or its prompt, not the planner.
- **Agentic first, no hard-coding.** Let the LLM make the decisions: whether a command reads or writes, how long to wait, what to do next, whether a result is good enough. The planner plans; agents loop on feedback. Don't add regex, string matching, keyword lists, hard-coded thresholds or deterministic heuristics where an LLM call can decide. When something fails, give the model an error it can understand and recover from, not a code-side guard. Orchestrate the LLM well: good prompts, tools and loops, in an assistant-friendly tone.
- **Testing: end-to-end over unit, in existing files.** Don't create a new test file for a change; add cases to the agent's or package's existing `*_test.go` / `*_e2e_test.go`.
  - **What to write:** for a prompt or agent-behaviour change, add an e2e case. Use a one-line query written the way an end user would, run it through the real agent, and assert that the behaviour you changed actually happens.
  - **Example:** `TestK8sAgent_DirectAnswer` in `agents/agent_k8s_orchestrator_e2e_test.go`.
  - **How to run:** `go test -tags e2e -run <Test> ./agents/`, with the dev config exported in the shell, `TEST_ACCOUNT` / `TEST_USER` / `TEST_TENANT` set, and the port-forwards up.
  - A test must check behaviour that matters, not exist just to pass.
- **Safety controls must stay. Don't weaken them:**
  - Write tools need approval (`agents/core/tool_approval_policy.go`). Cross-account writes need approval too.
  - Unattended runs are read-only (`IsReadOnlyRun`, `read_only_run.go`) and refuse writes.
- **New config key:** add a `viper.SetDefault` in `config/config.go` plus an entry in `config/llm_env_key_registration_test.go`. Without `SetDefault`, k8s env vars never reach the key, and it is silently empty in every deployment. To verify locally, export the key in the process env; a `.env` entry proves nothing.
- **Prompts:** no literal `TODO`; `TestPromptContent_NoTODOMarkers` enforces it. Prompts are shared across agents, so change them only when the task asks you to. Put new prompt text in the section that matches how long it can be cached (`docs/caching.md`).
- **New code:**
  - Wrap errors with `fmt.Errorf("pkg: what failed: %w", err)`. Older code returns errors bare; don't copy that.
  - Log with `ctx.GetLogger()` from `*security.RequestContext`, which carries trace/conversation/agent ids. Don't use raw `slog`.
  - `*security.RequestContext` is the first parameter.
  - Never log tokens, credentials or PII. Agents hold no mutable state between calls.

## Adding things

```go
// agents/agent_<name>.go
func init() {
    core.RegisterNBAgentFactory("<name>", func(accountId string) (core.NBAgent, error) { return &MyAgent{accountId: accountId}, nil })
}
// NBAgent: GetName, GetNameAliases, GetDescription, GetPlannerType (core.AgentPlannerTypeReAct | ...Orchestrating),
//          GetSupportedTools(ctx), GetSystemPrompt(ctx, req). Renamed agents keep old names: RegisterNBAgentFactoryWithAliases.

// tools/tool_<name>.go   (see tools/tool_anomaly.go)
func init() {
    core.RegisterNBToolFactory("<name>", func(accountId string) (core.NBTool, error) { return MyTool{}, nil })
}
// NBTool: Name, Description, GetType, InputSchema, Call(core.NbToolContext, core.NBToolCallRequest) (core.NBToolResponse, error)
```

- **New agent:** add a prompt YAML in `prompts/default/v1/agents/`, register its module in `prompts/registry.go`, and load it with `prompts.GetPrompt(ctx, module, accountID, args...)` or `RenderPrompt`. Resolution order: experiment → account override → DB global → embedded file. A registered module without its YAML stops the server at startup (`MustResolveAll`).
- **New tool:** make it idempotent where possible. Return structured output, and errors that tell the LLM what to try next.
- **New provider:** add a client in `llms/<provider>/` and wire it in `llms/runtime`.
- MCP and workflow *executor types* are deprecated. Use MCP integrations and workflow tools instead.

## Database

- `sqlx` with hand-written parameterized SQL (`$1`); no ORM. Get the handle with `common.GetDatabaseManager(common.Metastore)`. Run transactions with `dbms.DoInTransaction(func(tx *sqlx.Tx) (any, error) {...})`. Use `sqlx.In` for IN clauses.
- Core tables: `llm_conversations` → `llm_conversation_messages` → `llm_conversation_agent` → `llm_conversation_tool_calls`, plus `_references`, `_token_usage` and `_agent_critiques`. Also `llm_agents`, `llm_tools`, `llm_watch_tasks`, `llm_tool_approval_*`, `llm_memory_*` and `llm_knowledgebases`. A conversation's link uses `session_id`, not the conversation id.
- Schema changes are Atlas migrations in `api-server/migrations/` (see the root `CLAUDE.md`). llm-server never runs migrations.

## Debugging

Filter logs by `trace_id`, `conversation_id`, `message_id`, `agent_id`. Executor lines start with `plannerexecutor:` (`generating plan`, `executing actions in parallel`, `breaking after 2 consecutive ...`). Design docs live in `docs/` (`planner_react_4.md`, `caching.md`, `memory-architecture.md`, `skills.md`, `llm-egress-filter.md`, `gateway-routing.md`).
