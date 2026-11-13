# ReAct3 Planner — Design Document

## Overview

ReAct3 is the XML-based rollback and capability-fallback planner. It combines the reasoning-acting loop of ReAct with parallel action execution and iterative replanning with multi-action parallelism. Agents that declare `AgentPlannerTypeOrchestrating` or `AgentPlannerTypeReAct` use ReAct4 by default when the selected model supports native tools, and otherwise run under ReAct3. The declared type expresses *intent*; runtime routing chooses the implementation.

Historically ReAct3 was gated by two config flags (`LlmServerRewooToReact3Enabled`, `LlmServerReAct3Enabled`) that promoted the older ReWoo and ReAct2 planners to ReAct3 in prod. Both flags were on in every environment and were deleted before ReAct4 became the default.

```
User Query
  → LLM Reasoning (thought + action selection)
  → Action(s) Execution (single or parallel)
  → Observation(s) appended to scratchpad
  → LLM Reasoning (reflect on observations)
  → ... (iterate until final answer or max iterations)
  → Critique (quality gate for top-level investigation agents)
  → Refinement (if rejected, with feedback)
  → Response
```

## Key Files

| File | Purpose |
|------|---------|
| `agents/core/planner_react_3.go` | Main planner: plan generation, output parsing, parallel actions, critique |
| `agents/core/planner_react_shared.go` | Symbols shared across ReAct-family planners (`generateToolId`, `RetryConfig`, `ErrParseFailure`, critique/summary interfaces), extracted when `planner_react_2.go` was deleted |
| `agents/core/executor_planner.go` | Execution engine: iteration loop, parallel/sequential routing, write pre-flight |
| `agents/core/executor.go` | Agent executor: effective planner type, config-driven upgrade, response formatting |
| `agents/prompts_repo/planner_react_3_base.txt` | Base system prompt with parallel action format |
| `agents/prompts_repo/planner_react_critiquer.txt` | Answer critique prompt |

## What Changed from ReAct2

| Aspect | ReAct2 | ReAct3 |
|--------|--------|--------|
| Actions per iteration | 1 | 1 or N (parallel) |
| XML format | `<action>` only | `<action>` or `<actions>` (plural) |
| Parallel execution | Not supported | Via executor worker pool + dependency graph |
| Write safety | N/A | Pre-flight check falls back to sequential |
| Scratchpad grouping | Flat list | Groups parallel actions under shared thought |
| Config-driven upgrade | N/A | Was gated by flags; now the unconditional runtime for ReAct and Orchestrating agents |

## Core Data Structures

### NBReActPlanner3

```go
type NBReActPlanner3 struct {
    Notebook                string   // Investigation state for long-term memory
    refinementAttempts      int      // Critique rejection count
    postRefinementToolIndex int      // Tool boundary for scratchpad compression
    enableCritique          bool     // Per-agent critique override
    request                 NBAgentRequest
    agent                   NBAgent
}
```

### Action XML Formats

**Single action** (backward compatible with ReAct2):

```xml
<thought_action>
  <thought>I need to check the pod status first</thought>
  <action>
    <tool_name>kubectl</tool_name>
    <tool_input>get pods -n production</tool_input>
  </action>
</thought_action>
```

**Parallel actions** (new in ReAct3):

```xml
<thought_action>
  <thought>I'll check pods, services, and deployments simultaneously</thought>
  <actions>
    <action>
      <tool_name>kubectl</tool_name>
      <tool_input>get pods -n production</tool_input>
    </action>
    <action>
      <tool_name>kubectl</tool_name>
      <tool_input>get services -n production</tool_input>
    </action>
    <action>
      <tool_name>kubectl</tool_name>
      <tool_input>get deployments -n production</tool_input>
    </action>
  </actions>
</thought_action>
```

**Final answer**:

```xml
<final_answer>
  <thought>Based on the investigation...</thought>
  <content>The root cause is...</content>
</final_answer>
```

### Prompt Constraints on Parallel Actions

The system prompt enforces:
- Limit parallel actions to 3-5 tools per step (max 5)
- NEVER parallelize actions that create, modify, or delete resources
- Only read/query operations should be parallelized
- First step: prefer a single discovery action before parallelizing

## Effective Planner Type Resolution

In `executor.go`:

```go
effectivePlannerType := agent.GetPlannerType()

if effectivePlannerType == AgentPlannerTypeOrchestrating ||
   effectivePlannerType == AgentPlannerTypeReAct {
    effectivePlannerType = AgentPlannerTypeReAct3
}
```

This affects:
1. **Prompt template selection**: agents get ReAct-style prompts (iterative, not plan-upfront)
2. **Planner instantiation**: `NewReActAgent3()` for every ReAct / ReAct3 / Orchestrating agent
3. **Execution routing**: parallel execution enabled for the resulting ReAct3 planner instance
4. **Response formatting**: multi-agent response formatter runs on every completed top-level turn

### Instance Detection at Runtime

```go
_, isReAct3Planner := e.agentPlanner.(*NBReActPlanner3)
```

Used in `executor_planner.go` to gate parallel execution.

## Execution Flow

### Phase 1: Plan Generation

The `Plan()` method (main loop, `maxOuterIterations = 5`):

```
for attempt 0..5:
  1. Build scratchpad from intermediateSteps
  2. Call LLM with scratchpad + input
  3. Parse output → actions[] or finishAction
  4. On parse failure: retry with XML recovery prompts (max 2)
  5. On final answer: run critique (if enabled)
  6. Return actions or finish
```

**Special cases**:
- **Direct summarization**: If last tool was successful and `ShouldSummarizeNow()`, invoke summary tool immediately without LLM reflection
- **Summary tool used**: Return observation as final answer directly

### Phase 2: Output Parsing (Multi-Stage Robustness)

`parseOutputInternal()` attempts extraction in order:

1. **Direct extraction**: Try on raw LLM output
2. **XML sanitization**: Close unclosed tags, fix common typos
3. **Escape ampersands**: Handle bare `&` entities
4. **Fix mismatched tags**: Diagnostic repair for common patterns
5. **Fallback**: Return diagnostic error for retry prompt

**Parallel action parsing** (`processToolActions()`):
- Requires `<actions>` (plural) block
- Validates minimum 2 actions (otherwise falls through to single-action parsing)
- Extracts shared `<thought>` across all actions
- Generates deterministic `toolID` via `generateToolId(toolName, input)`
- All actions in a batch share the same thought/log

**Single action parsing** (`processToolAction()`):
- Backward compatible with ReAct2 format
- Looks for `<thought_action>`, `<tool_name>`, `<action>` tags

### Phase 3: Executor Routing (Sequential vs Parallel)

In `executor_planner.go`, the decision point:

```
if len(actions) > 1 && PlannerParallelExecEnabled && isReAct3 {
    // Pre-flight write detection
    for each action:
        if tool implements ToolRequestInference:
            reqType = InferToolRequestType(action)
            if reqType != Read → hasWriteAction = true
        else if tool implements ToolRequestInferencePrompt:
            // Can't cheaply classify → assume potentially write
            hasWriteAction = true

    if hasWriteAction:
        → sequential (log: "falling back to sequential — potential write actions")
    else:
        → doIterationParallel()
}
```

**Why pre-flight write detection**: Only one approval followup can be active at a time. If 3 parallel `kubectl delete` commands all trigger approval, they collide — only the last one survives. Sequential execution ensures each approval completes before the next begins.

**Classification tiers**:
- `ToolRequestInference`: Static keyword heuristic (fast, no LLM call)
- `ToolRequestInferencePrompt`: LLM-based classification (slow, deferred)
- If only LLM-based available: conservatively assume write → sequential

### Phase 4: Parallel Execution

`doIterationParallel()` in `executor_planner.go`:

```
1. Build ActionNode dependency graph (intra-batch only)
   - Each action → ActionNode with internal dependencies
   - External dependencies (from previous iterations) filtered out

2. Create semaphore: buffered channel with LLMServerAgentMaxParallel permits

3. Start each ready node (zero pending deps) in its own goroutine (`goParallelAction`; no shared pool, #43347):
   - Acquire semaphore permit
   - Check context cancellation
   - Build query context from dependency outputs
   - Evaluate conditions (expression or LLM)
   - Call doAction() → execute tool
   - Mutex-protected result storage
   - Release semaphore, send result to channel

4. Result collection loop:
   - On result: append to steps, clear from dependent nodes, resubmit newly ready
   - On terminal response (waiting, followup): early exit
   - On context done: abort

5. Return accumulated steps
```

**Thread safety**: Mutex protects `completedSteps` map and node status updates.

### Phase 5: Scratchpad Building

The scratchpad reconstructs LLM context from execution history:

**Parallel group detection**: Consecutive steps sharing the same `Action.Log` (thought) are grouped under a single `<actions>` wrapper:

```
Thought: I'll check pods, services, and deployments simultaneously

Observation [kubectl - get pods]:
NAME              READY   STATUS
api-server        1/1     Running
worker            0/1     CrashLoopBackOff

Observation [kubectl - get services]:
NAME          TYPE        CLUSTER-IP
api-service   ClusterIP   10.0.0.5

Observation [kubectl - get deployments]:
NAME          READY   UP-TO-DATE
api-server    3/3     3
worker        0/1     1
```

**Semantic compression**:
- Context-window-gated: compression only activates once the scratchpad approaches the resolved model window (`LlmServerScratchpadCompressionActivationFraction`, default 0.75); below that, observations are kept full
- Pre-refinement steps (before `postRefinementToolIndex`): always compressed to keep the refined investigation focused, independent of window pressure
- Within an active pass — recent steps (last `recentStepsFullContext`, 10): full observation context; older steps: LLM summary or byte truncation + `[output truncated — N chars]`
- Per-observation hard cap `LlmServerScratchpadMaxObservationChars` (default 65536) always applies as a safety net
- UTF-8 safe truncation at byte boundaries
- Hard ceiling/fallback budget: `LlmServerAgentMaxScratchpadChars` (used when the model window can't be resolved)

### Phase 6: Critique & Refinement

**Trigger conditions** (only for meaningful quality gating):

```go
isTopLevel := request.ParentAgentId == "" || request.ParentAgentId == request.AgentId
critiqueAllowed := enableCritique ||
    (isTopLevel && IsInvestigationRequestTask())
```

- Only top-level agents (not sub-agents like kubectl, logs)
- Only investigation queries (not simple queries)
- Optional per-agent override via `CritiqueEnabled()` interface

**`runCritique()` method**:

1. Build critique prompt with: input, scratchpad, final answer, available tools, tool descriptions
2. LLM returns `<decision>accept|refine</decision>` + `<feedback>`
3. Up to 2 retries on empty/unparseable decision
4. On `refine`: append feedback + prior answer to message history, loop again (max 2 refinement attempts)
5. `postRefinementToolIndex` updated to track tool boundary for compression
6. Critique persisted to DB for analysis

**Critique rules** (from `planner_react_critiquer.txt`):
- Reject status-only answers ("Running" is not a root cause)
- Reject manual CLI instructions (zero tolerance for "please run kubectl...")
- Enforce side effects when workspace tools available
- Require 5-Whys root cause chain for investigations
- Reject tool failure surfacing when alternatives exist in notebook

### Phase 7: Fallback Summarization

If the main loop breaks with an error but has prior steps:

1. Build scratchpad from all executed steps
2. Call LLM: "synthesize this data into a summary"
3. Return synthesis instead of raw error

## Notebook & Memory

### Notebook

Stores investigation state across iterations:

- Updated via `<update_notebook>` tag in LLM output
- Passed to all LLM calls to maintain long-term context
- Serialized in `Marshal()` for conversation persistence
- Format: plain text, LLM-managed investigation tracking

### Memory Generation (Post-Execution)

Triggered asynchronously after execution completes:
- Background worker extracts patterns/facts from response
- Injected into knowledge base for next conversation turn

## State Persistence

### Marshal/Unmarshal

Serializes full planner state as JSON for conversation resumption:

```go
// Serialized fields
- Notebook
- refinementAttempts
- postRefinementToolIndex

// Executor-level (in executor_planner.go)
- currentIteration
- steps (accumulated tool results)
- currentActions (in-flight batch)
- toolCallCache
- stepKeys (duplicate prevention map)
```

### stepKeys Map

Tracks which tool actions have been processed to prevent duplicates:

```go
stepKeys map[string]bool  // toolID → processed
```

**Critical**: Must be restored in `Unmarshal()`. Without restoration, writes to `stepKeys` after conversation resumption cause `"assignment to entry in nil map"` panic. Belt-and-suspenders approach:
1. Restore from serialized `stepKeys` data
2. Rebuild from restored steps (ensure every step's toolID is present)

## Prompt Structure & Caching

### System Message (stable, cached at Account scope)

```
┌──────────────────────────────────────────────┐
│ 1. Base prompt (planner_react_3_base.txt)     │
│    - Tool names and descriptions              │
│    - Response format rules (single + parallel)│
│    - Shared rules (context, time, data prot.) │
├──────────────────────────────────────────────┤
│ 2. Client tools priority (if any)             │
├──────────────────────────────────────────────┤
│ 3. AccountContext / GlobalContext (optional)  │
├──────────────────────────────────────────────┤
│ 4. Agent-specific prompt (domain expertise)   │
└──────────────────────────────────────────────┘
```

### Human Message (dynamic, changes every iteration)

```
┌──────────────────────────────────────────────┐
│ request AccountPrompt / global preferences   │
│ <task_context>                                │
│   today, conversation_context, history        │
│ </task_context>                               │
│ <question>{user input}</question>             │
│ {scratchpad}  ← grows each iteration          │
└──────────────────────────────────────────────┘
```

This split enables LLM provider-level prompt caching on the stable system prefix. See [caching.md](caching.md) for details.

## Error Handling

### Parse Failure Retries

Up to 2 retry attempts with escalating prompts:
- Diagnostic reason for failure
- Tool names list (prevents hallucinated tools)
- Format reinforcement examples
- Backoff: `time.Sleep(retryCount * time.Second)`

### Consecutive Failed Iterations

Executor tracks iterations with zero valid actions:
- After 2 consecutive failures → break loop
- Triggers summarization fallback (synthesize whatever was collected)

### Tool Call Caching

`turnToolCallCache` normalizes results across plan regeneration within a single turn:
- Prevents duplicate tool executions when the LLM re-emits the same action
- Cache hits/misses logged at executor termination

## Historical Comparison — What ReAct3 Replaced

ReAct3 replaced two earlier planners that used to coexist behind config flags:

| Aspect | ReWoo (deleted) | ReAct2 (deleted) | ReAct3 (fallback) |
|--------|-----------------|-----------------|------------------|
| Planning | Full plan upfront, then execute | Iterative single-action | Iterative, single or parallel actions |
| Replanning | Mid-execution review on failure | Inherent in loop | Inherent in loop |
| Parallel | DAG-based dependency resolution | None | `<actions>` blocks with pre-flight write check |
| Solver | Dedicated solver LLM pass | LLM emits `<final_answer>` in loop | Same |
| Critique | Plan critique + Answer critique | Answer critique only | Answer critique only |
| Adaptability | Fixed plan, review on failure | Adaptive per iteration | Adaptive per iteration |
| Recovery | Skip propagation + replanning | Reflect on failure → alternative | Reflect on failure → alternative |

### Migration Outcome

- The ReWoo planner and its flag (`LlmServerRewooToReact3Enabled`) have been deleted.
- The ReAct2 → ReAct3 flag (`LlmServerReAct3Enabled`) has been deleted.
- `planner_react_2.go` and `planner_rewoo_2.go` have been deleted; symbols ReAct3 still needs were extracted to `planner_react_shared.go`.
- Orchestrating and ReAct agents use ReAct4 by default, with ReAct3 retained as the explicit rollback and native-tool capability fallback.

## Test Coverage

Key test cases in `planner_react_3_test.go`:

| Test | Validates |
|------|-----------|
| `TestReAct3ParseSingleAction` | Backward compatibility with ReAct2 format |
| `TestReAct3ParseParallelActions` | Three-action parallel parsing |
| `TestReAct3ParseParallelActionsWithCDATA` | CDATA handling in tool_input |
| `TestReAct3ParseParallelMixedCDATAAndPlain` | Mixed CDATA + plain text inputs |
| `TestReAct3ParseParallelEmptyActionsBlock` | Edge case: empty `<actions>` block |
| `TestReAct3MarshalUnmarshal` | State serialization roundtrip including stepKeys |
| Scratchpad building tests | Parallel group detection, compression, size budgeting |
