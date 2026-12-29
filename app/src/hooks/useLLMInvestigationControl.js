import { useCallback, useRef, useEffect, useReducer } from 'react';
import { v4 as uuidv4 } from 'uuid';
import apiAskNudgebee, { createConversationFetcher } from '@api1/ask-nudgebee'; // Adjust path
import { snackbar } from '@shared/snackbarService';
import { parseHttpResponseBodyMessage, safeJSONParse } from 'src/utils/common'; // Adjust path
import { buildWorkflowConversationMessages } from '@components/workflow/utils';
import apiWorkflow from '@api1/workflow';
import { getUserSession } from '@lib/auth';
import { configKeyForSource, isWholeConfigSource } from '@utils/llmConfigSource';
import { getUpstreamStatus, mapUpstreamError } from '@lib/errorMessages';
import { collectAutoApprovals } from '@components/llm/utils/followupRecord';
import { buildMessagePlan } from '@components/llm/plan/planState';
import { previousConversationOf, systemNoteOf } from '@components/llm/utils/systemNote';
import { withStepRowIds } from '@components/llm/utils/stepReferences';

// metadata arrives as a JSON string or an already-parsed object.
const parseMessageMetadata = (metadata) => {
  if (!metadata) {
    return null;
  }
  if (typeof metadata === 'object') {
    return metadata;
  }
  try {
    return JSON.parse(metadata);
  } catch {
    return null;
  }
};

const NULL_AGENT_ID = '00000000-0000-0000-0000-000000000000';
const MAX_LEGACY_FORWARDED_RESPONSE_LENGTH = 16 * 1024;
const asText = (value) => (value == null ? '' : String(value));

const parseReferences = (raw) => {
  const parsed = typeof raw === 'string' ? safeJSONParse(raw) : raw;
  return Array.isArray(parsed) ? parsed : [];
};
// Steps numbered by the planner: every tool call of the agent except the critique's review rows
// and sub-steps a call fanned out into, oldest first.
const orderedCitationSteps = (toolCalls) =>
  (toolCalls || [])
    .filter((t) => {
      if (!t?.id || t.tool_name === 'react_critique') {
        return false;
      }
      const meta = typeof t.metadata === 'string' ? safeJSONParse(t.metadata) : t.metadata;
      return !meta?.parent_tool_call_id;
    })
    .map((t, index) => ({ t, index, at: Date.parse(t.created_at) || 0 }))
    .sort((a, b) => a.at - b.at || a.index - b.index)
    .map(({ t }) => ({ rowId: t.id, toolId: t.tool_id }));

export const buildDrawerTasks = (agents, message) => {
  const list = (agents || []).filter((agent) => agent.agent_name !== 'router');
  const agentIds = new Set(list.map((agent) => String(agent.id)));

  // child agent id -> its planner tool call, whose thought and execution metadata
  // are rendered on the actual agent row instead of a duplicate wrapper row.
  const spawnerToolByChildAgent = new Map();
  list.forEach((agent) => {
    (agent.llm_conversation_tool_calls || []).forEach((t) => {
      if (t.child_agent_id && agentIds.has(String(t.child_agent_id))) {
        spawnerToolByChildAgent.set(String(t.child_agent_id), { toolCall: t, parentAgentId: String(agent.id) });
      }
    });
  });

  // Older and partially-persisted agent-as-tool calls may omit child_agent_id.
  // Fall back only when the child has exactly one same-name tool call on its
  // recorded parent agent; ambiguous matches remain as separate rows.
  list.forEach((agent) => {
    const agentId = String(agent.id);
    if (spawnerToolByChildAgent.has(agentId)) {
      return;
    }
    const parentAgentId = agent.parent_agent_id && agent.parent_agent_id !== NULL_AGENT_ID ? String(agent.parent_agent_id) : null;
    if (!parentAgentId) {
      return;
    }
    const parentAgent = list.find((candidate) => String(candidate.id) === parentAgentId);
    const matches = (parentAgent?.llm_conversation_tool_calls || []).filter(
      (toolCall) => !toolCall.child_agent_id && toolCall.tool_name === agent.agent_name
    );
    if (matches.length === 1) {
      spawnerToolByChildAgent.set(agentId, { toolCall: matches[0], parentAgentId });
    }
  });
  const spawnerToolIds = new Set([...spawnerToolByChildAgent.values()].map((spawner) => String(spawner.toolCall.id)));

  // Some legacy nested agents were persisted with the orchestrator as parent
  // even though a direct child agent forwarded their response unchanged. New
  // calls carry explicit backend links; keep this fallback bounded and apply it
  // only for one unique, small, byte-identical response match.
  const forwardedParentByAgent = new Map();
  list.forEach((agent) => {
    const agentId = String(agent.id);
    if (
      spawnerToolByChildAgent.has(agentId) ||
      !agent.response ||
      typeof agent.response !== 'string' ||
      agent.response.length > MAX_LEGACY_FORWARDED_RESPONSE_LENGTH
    ) {
      return;
    }
    const storedParentId = agent.parent_agent_id && agent.parent_agent_id !== NULL_AGENT_ID ? String(agent.parent_agent_id) : null;
    if (!storedParentId) {
      return;
    }
    const forwardingParents = list.filter((candidate) => {
      const candidateSpawner = spawnerToolByChildAgent.get(String(candidate.id));
      return (
        candidateSpawner?.parentAgentId === storedParentId &&
        typeof candidate.response === 'string' &&
        candidate.response.length <= MAX_LEGACY_FORWARDED_RESPONSE_LENGTH &&
        candidate.response === agent.response &&
        String(candidate.id) !== agentId
      );
    });
    if (forwardingParents.length === 1) {
      forwardedParentByAgent.set(agentId, String(forwardingParents[0].id));
    }
  });

  const tasks = [];

  // Turn record, not a task -> chip/drawer filter it via `actionableTasks`. Never count unfiltered.
  if (message?.ack_message?.trim()) {
    tasks.push({
      id: message.id + '-acknowledgment',
      tool_id: message.id + '-acknowledgment',
      parentId: null,
      type: 'acknowledgment',
      text: message.ack_message,
      content: message.ack_message,
      created_at: message.created_at,
      updated_at: message.updated_at,
      user: message?.user?.display_name || 'System',
    });
  }

  list.forEach((agent) => {
    const toolCalls = agent.llm_conversation_tool_calls || [];
    const spawner = spawnerToolByChildAgent.get(String(agent.id));
    const spawnerTool = spawner?.toolCall;
    const agentReferences = toolCalls
      .flatMap((t) => withStepRowIds(parseReferences(t.references), t.id))
      .concat(parseReferences(agent.references), withStepRowIds(parseReferences(spawnerTool?.references), spawnerTool?.id));
    const parentAgentId = agent.parent_agent_id && agent.parent_agent_id !== NULL_AGENT_ID ? String(agent.parent_agent_id) : null;
    const parentId = spawner?.parentAgentId || forwardedParentByAgent.get(String(agent.id)) || parentAgentId;
    const isRootAgent = !parentId; // the top-level orchestrator — the drawer renders it as a container header
    const thought = asText(agent.thought || spawnerTool?.thought);
    tasks.push({
      id: agent.id,
      tool_id: agent.id,
      parentId,
      nodeKind: 'agent',
      type: 'tool_call',
      tool: agent.agent_name,
      agentName: isRootAgent ? undefined : agent.agent_name,
      text: isRootAgent ? agent.agent_name : undefined,
      response_status: agent.status,
      response_summary: agent.response_summary,
      log: thought.split('\n\nAction:')[0],
      thought,
      query: agent.query,
      response: { type: 'tool_call_response', text: agent.response },
      references: agentReferences.length > 0 ? agentReferences : undefined,
      metadata: spawnerTool?.metadata,
      // The input the parent sent this sub-agent (e.g. delegate_agent's prompt) —
      // Tool Details shows it as the step's Query box.
      toolParameters: spawnerTool?.parameters,
      // The parent's call that started this sub-agent; an answer citing that call opens this row.
      spawnerToolCallId: spawnerTool?.id,
      // The top-level agent's own steps in the order they ran. An answer saved before citations
      // carried a step's id cites it by its number (E5); this list maps that number to the step.
      citationSteps: isRootAgent ? orderedCitationSteps(toolCalls) : undefined,
      isPlannerAction: Boolean(spawnerTool),
      created_at: agent.created_at,
      updated_at: agent.updated_at,
    });

    // Sub-step rows (inventory queries, cluster commands) name the tool call that
    // produced them. They belong *inside* that tool's details — a lookup that
    // fanned out to twenty kubectl calls is one step you expand, not twenty
    // siblings burying the rest of the investigation in the task list.
    const parentToolCallId = (t) => {
      let meta = t.metadata;
      if (typeof meta === 'string') {
        try {
          meta = JSON.parse(meta);
        } catch {
          return null;
        }
      }
      return meta?.parent_tool_call_id || null;
    };
    const stepsByParent = new Map();
    toolCalls.forEach((t) => {
      const parent = parentToolCallId(t);
      if (!parent) {
        return;
      }
      const list = stepsByParent.get(parent) || [];
      list.push(t);
      stepsByParent.set(parent, list);
    });

    toolCalls.forEach((t) => {
      if (!t.id || parentToolCallId(t) || spawnerToolIds.has(String(t.id))) {
        return; // sub-steps render under their parent, not as their own task
      }
      const toolRefs = withStepRowIds(parseReferences(t.references), t.id);
      tasks.push({
        id: t.id,
        tool_id: t.id,
        parentId: agent.id,
        childSteps: stepsByParent.get(t.tool_id) || undefined,
        nodeKind: 'tool',
        type: 'tool_call',
        tool: t.tool_name,
        response_status: t.status,
        log: asText(t.thought).split('\n\nAction:')[0],
        thought: asText(t.thought),
        text: t.parameters,
        toolParameters: safeJSONParse(t.parameters) || {},
        references: toolRefs.length > 0 ? toolRefs : undefined,
        response: { type: 'tool_call_response', text: t.response },
        // Execution telemetry (exit status, duration, DB/relay split) — the
        // details header renders it, and this node is the only object it gets.
        metadata: t.metadata,
        created_at: t.created_at,
        updated_at: t.updated_at,
      });
    });
  });
  return tasks;
};

const parseConversationMessages = (conversationMessages, accountId) => {
  const allMessages = [];
  const queuedMessages = [];
  const collapsedIndexes = {}; // To track which items should be auto-collapsed

  if (!conversationMessages || conversationMessages.length === 0) {
    return { allMessages, queuedMessages, collapsedIndexes };
  }

  const agentIdMap = {};
  const followupMessages = {};

  // 1. Build Maps
  conversationMessages.forEach((cm) => {
    cm.llm_conversation_agents?.forEach((agent) => {
      agentIdMap[agent.id] = agent;
    });
    if (cm.message_type === 'followup') {
      if (!followupMessages[cm.parent_agent_id]) {
        followupMessages[cm.parent_agent_id] = [cm];
      } else {
        followupMessages[cm.parent_agent_id].push(cm);
      }
    }
  });

  // 1b. Orphan followups — followups whose parent_agent_id doesn't resolve to
  //     a row in llm_conversation_agent. Happens in newer memory-driven flows
  //     where the LLM emits followups against a synthetic agent id that's
  //     never persisted to the agent table. Without this fallback they'd
  //     never render: the existing loop at agentsWithoutRouter.forEach only
  //     calls pushFollowups() when iterating real agents.
  //
  //     Assigns each orphan to the most recent preceding generation message
  //     by chronological order — that's the conversation message they belong
  //     to in any plausible writer path.
  const orphanFollowupsByGenId = {};
  const sortedByCreated = [...conversationMessages].sort((a, b) => new Date(a.created_at).getTime() - new Date(b.created_at).getTime());
  let currentGenId = null;
  sortedByCreated.forEach((cm) => {
    if (cm.status === 'QUEUED') return;
    if (cm.message_type !== 'followup') {
      currentGenId = cm.id;
      return;
    }
    if (cm.parent_agent_id && !agentIdMap[cm.parent_agent_id] && currentGenId) {
      if (!orphanFollowupsByGenId[currentGenId]) orphanFollowupsByGenId[currentGenId] = [];
      orphanFollowupsByGenId[currentGenId].push(cm);
    }
  });

  const getParentAgents = (agentMessage) => {
    if (!agentMessage.parent_agent_id || agentMessage.parent_agent_id === NULL_AGENT_ID) {
      return [];
    }
    let parentAgents = [];
    let parentAgent = agentIdMap[agentMessage.parent_agent_id];
    const visited = new Set();
    while (parentAgent) {
      if (visited.has(parentAgent.id)) {
        break;
      }
      visited.add(parentAgent.id);
      if (!parentAgent.parent_agent_id || parentAgent.parent_agent_id === NULL_AGENT_ID) {
        break;
      }
      parentAgents.push(parentAgent.agent_name);
      parentAgent = agentIdMap[parentAgent.parent_agent_id];
    }
    return parentAgents.reverse();
  };

  conversationMessages.forEach((conversationMessage) => {
    if (conversationMessage.message_type === 'followup') {
      return;
    }

    if (conversationMessage.status === 'QUEUED') {
      const author = conversationMessage?.user?.display_name || conversationMessage?.user_display_name;
      // Messages carry only a display name and the session has no user id, so two members
      // with the same name both read as "You". This only affects the label; the server
      // enforces who may edit or delete.
      const isOwn = Boolean(author) && author === getUserSession()?.user?.name;
      queuedMessages.push({
        id: conversationMessage.id,
        text: conversationMessage.message,
        images: conversationMessage.attachments || [],
        config: conversationMessage.message_config,
        createdAt: new Date(conversationMessage.created_at).getTime(),
        user: isOwn ? 'You' : author || 'Workspace member',
        userId: conversationMessage.user_id,
        isServer: true,
      });
      return;
    }

    try {
      const toolRequestResponse = {};
      const messageSequence = [];
      const responseReferences = [];
      let agentsWithoutRouter = conversationMessage?.llm_conversation_agents?.filter((r) => r.agent_name !== 'router') ?? [];

      // Structured plan (#41443): when the notebook row carries one, the plan card
      // shows it, so the row is not also listed as a task card.
      const messagePlan = buildMessagePlan(agentsWithoutRouter);
      if (messagePlan) {
        agentsWithoutRouter = agentsWithoutRouter.filter((r) => r.id !== messagePlan.notebookAgentId);
      }

      // Planner Logic
      let hasPlanner = false;
      let plannerId = null;
      agentsWithoutRouter = agentsWithoutRouter.map((r) => {
        hasPlanner = hasPlanner || r.agent_name === 'planner';
        if (hasPlanner && !plannerId) {
          plannerId = r.id;
        }
        return r;
      });

      if (hasPlanner) {
        const queryAgents = [
          'query_generator',
          'elastic_search_query',
          'datadog_metrics_query',
          'logql_query_generator',
          'promql_query',
          'signoz_log_query_generator',
        ];
        agentsWithoutRouter = agentsWithoutRouter?.filter((r) => !queryAgents.includes(r.agent_name)) ?? [];
      }

      // Question Block
      if (!messageSequence.includes(conversationMessage.id + '-question')) {
        messageSequence.push(conversationMessage.id + '-question');
        toolRequestResponse[conversationMessage.id + '-question'] = {
          messageId: conversationMessage.id,
          text: conversationMessage.message,
          type: 'question',
          agentName: conversationMessage?.agent_name,
          parentAgents: getParentAgents(conversationMessage),
          created_at: conversationMessage.created_at,
          updated_at: conversationMessage.updated_at,
          user: conversationMessage?.user?.display_name || 'System',
          attachments: conversationMessage.attachments || [],
          liveStatus: parseMessageMetadata(conversationMessage.metadata)?.live_status,
          plan: messagePlan || undefined,
          // The platform's own turn: shown as a one-line note, not as a person's message.
          systemNote: systemNoteOf(conversationMessage.message_config) || undefined,
          previousConversationId: previousConversationOf(conversationMessage.message_config) || undefined,
        };

        if (conversationMessage.ack_message?.trim()) {
          messageSequence.push(conversationMessage.id + '-acknowledgment');
          toolRequestResponse[conversationMessage.id + '-acknowledgment'] = {
            text: conversationMessage.ack_message,
            content: conversationMessage.ack_message,
            type: 'acknowledgment',
            created_at: conversationMessage.created_at,
            updated_at: conversationMessage.updated_at,
            user: conversationMessage?.user?.display_name || 'System',
          };
        }
        if (hasPlanner) {
          messageSequence.push(plannerId);
        }
      }
      const plannerIdChildMapping = {};
      const childAgentsToSkip = [];

      // Pre-pass: collect all sub-agent IDs that should be hidden as separate task cards.
      // Building this upfront ensures correct exclusion regardless of iteration order —
      // previously, a child agent appearing before its parent in the list would not be skipped.
      // Any "*_orchestrator" agent (including the `_2` / `_lean` variants) plus the legacy
      // "*_debug" cloud/k8s orchestrators are treated as top-level orchestrators whose
      // sub-agent task cards are hoisted. An exact-match list missed the newer
      // `k8s_orchestrator_lean` / `aws_orchestrator_2` etc., so their sub-agent (which owns
      // most of the tool calls) was skipped and only the orchestrator's single sub-agent
      // invocation surfaced in Tool Details. Matching `_orchestrator` as a substring fixes
      // that; the explicit list stays only for the legacy `_debug` names — other `*_debug`
      // agents (postgres_debug, mysql_debug, …) are leaf tools, NOT orchestrators.
      const legacyDebugOrchestratorNames = ['k8s_debug', 'aws_debug', 'gcp_debug', 'azure_debug', 'datadog_debug'];
      const isOrchestratorAgent = (name) =>
        typeof name === 'string' && (name.includes('_orchestrator') || legacyDebugOrchestratorNames.includes(name));
      agentsWithoutRouter.forEach((agent) => {
        if (!isOrchestratorAgent(agent?.agent_name)) {
          (agent?.llm_conversation_tool_calls || []).forEach((t) => {
            if (t.child_agent_id) {
              childAgentsToSkip.push(t.child_agent_id);
            }
          });
        }
      });

      agentsWithoutRouter.forEach((agent) => {
        const followups = followupMessages[agent.id];

        const pushFollowups = () => {
          if (!followups) return;
          followups.forEach((fMsg, i) => {
            const key = fMsg.id + '-followup-question-' + i;
            messageSequence.push(key);
            toolRequestResponse[key] = {
              text: fMsg.message,
              type: 'followup-question',
              tool: 'followup-question',
              ack_message: fMsg.ack_message,
              asked_at: fMsg.created_at,
              last_updated_at: fMsg.updated_at,
              response: {
                type: 'followup-response',
                text: fMsg.response,
                status: fMsg.status,
                message_config: fMsg.message_config,
                message_id: conversationMessage.id,
                account_id: accountId,
                agent_id: agent.id,
                parent_agent_id: agent.parent_agent_id,
              },
            };
          });
        };

        if (isOrchestratorAgent(agent?.agent_name)) {
          (agent?.llm_conversation_tool_calls || []).forEach((t) => {
            // The plan card shows plan updates; no separate task row for them.
            if (messagePlan && t.tool_name === 'update_notebook_v2') return;
            if (t.child_agent_id) {
              plannerIdChildMapping[t.child_agent_id] = t.tool_id;
              messageSequence.push(t.child_agent_id);
            } else {
              plannerIdChildMapping[t.tool_id] = t.tool_id;
              toolRequestResponse[t.tool_id] = {
                response_text: t.response,
                response_status: t.status,
                text: t.parameters,
                // Carry the tool call's own reasoning so the card title and the
                // Tool Details "Thought" box show the thought — not the parameters
                // (those live in `toolParameters` and render as the "Query" box).
                log: asText(t.thought).split('\n\nAction:')[0],
                thought: asText(t.thought),
                // getCardTitle's in_progress branch reads `query`, not `text` — without
                // this, the row renders an empty title (just "-") for every poll between
                // this tool_call being created and its `child_agent_id` getting linked to
                // the spawned agent (whose own row does carry `query` and replaces this one).
                query: t.parameters,
                tool: t.tool_name,
                tool_id: t.id,
                type: 'tool_call',
                toolParameters: t.parameters,
                references: withStepRowIds(parseReferences(t.references), t.id),
                created_at: t.created_at,
                updated_at: t.updated_at,
                response: { type: 'tool_call_response', text: t.response },
              };
              messageSequence.push(t.tool_id);
            }
          });
          pushFollowups();
          return;
        }

        if (childAgentsToSkip.includes(agent.id)) {
          pushFollowups();
          return;
        }
        if ((agent?.llm_conversation_tool_calls?.length ?? 0) === 0 && agent?.agent_name !== 'planner') {
          agent['llm_conversation_tool_calls'] = [
            { thought: agent.thought, response: agent.response, created_at: agent.created_at, updated_at: agent.updated_at },
          ];
        }

        if (!messageSequence.includes(agent.id)) {
          messageSequence.push(agent.id);
        }
        pushFollowups();
        let toolCallIndex = (agent?.llm_conversation_tool_calls?.length ?? 0) - 1;
        if (toolCallIndex < 0) {
          toolCallIndex = 0;
        }
        const activeTool = agent?.llm_conversation_tool_calls?.[toolCallIndex] || {};
        let agentReferences = [];
        (agent?.llm_conversation_tool_calls || []).forEach((t) => {
          if (t.references) {
            if (typeof t.references === 'string') {
              const parsed = safeJSONParse(t.references);
              if (Array.isArray(parsed)) {
                const stamped = withStepRowIds(parsed, t.id);
                responseReferences.push(...stamped);
                agentReferences.push(...stamped);
              } else {
                console.warn('Failed to parse references for tool call:', t.tool_id);
              }
            } else if (Array.isArray(t.references)) {
              const stamped = withStepRowIds(t.references, t.id);
              responseReferences.push(...stamped);
              agentReferences.push(...stamped);
            }
          }
        });

        if (agent.references) {
          if (typeof agent.references === 'string') {
            const parsed = safeJSONParse(agent.references);
            if (Array.isArray(parsed)) {
              responseReferences.push(...parsed);
              agentReferences.push(...parsed);
            } else {
              console.warn('Failed to parse references for agent:', agent.id);
            }
          } else if (Array.isArray(agent.references)) {
            responseReferences.push(...agent.references);
            agentReferences.push(...agent.references);
          }
        }

        let parameters = {};
        if (activeTool.parameters) {
          const parsedParameters = safeJSONParse(activeTool?.parameters);
          if (parsedParameters) {
            parameters = parsedParameters;
          }
        }
        const parentAgentsList = getParentAgents(agent);
        toolRequestResponse[agent.id] = {
          // Map Agent to Message
          response_text: agent.response,
          response_status: agent.status,
          response_summary: agent.response_summary,
          log: asText(activeTool.thought || agent.thought).split('\n\nAction:')[0],
          tool: activeTool.tool_name ?? agent.agent_name,
          tool_id: agent.id,
          created_at: agent.created_at,
          updated_at: agent.updated_at,
          agentName: agent.agent_name,
          thought: asText(agent.thought),
          query: agent.query,
          parentAgents: parentAgentsList,
          plannerId: plannerIdChildMapping[agent.id],
          type: 'tool_call',
          toolParameters: parameters,
          references: agentReferences.length > 0 ? agentReferences : undefined,
          toolCalls: agent?.llm_conversation_tool_calls || [],
          response: {
            type: 'tool_call_response',
            text: activeTool.response,
            created_at: activeTool.created_at,
            updated_at: activeTool.updated_at,
          },
        };
      });

      // Render orphan followups for this generation message (their
      // parent_agent_id has no corresponding llm_conversation_agent row).
      const orphanFollowups = orphanFollowupsByGenId[conversationMessage.id] ?? [];
      orphanFollowups.forEach((fMsg, i) => {
        const key = fMsg.id + '-followup-question-orphan-' + i;
        messageSequence.push(key);
        toolRequestResponse[key] = {
          text: fMsg.message,
          type: 'followup-question',
          tool: 'followup-question',
          ack_message: fMsg.ack_message,
          asked_at: fMsg.created_at,
          last_updated_at: fMsg.updated_at,
          response: {
            type: 'followup-response',
            text: fMsg.response,
            status: fMsg.status,
            message_config: fMsg.message_config,
            message_id: conversationMessage.id,
            account_id: accountId,
            agent_id: fMsg.parent_agent_id,
            parent_agent_id: null,
          },
        };
      });

      const convResponse = conversationMessage.response && conversationMessage.status !== 'WAITING' ? conversationMessage.response : '';
      // For completed messages, always create a response entry even if the response text is empty
      // (lightweight polling query strips response text but the tab should still exist)
      const isMessageCompleted = ['COMPLETED', 'FAILED', 'KILLED', 'TERMINATED'].includes(conversationMessage.status);
      if (convResponse || isMessageCompleted) {
        messageSequence.push(conversationMessage.id);
        const lastAgent = conversationMessage?.llm_conversation_agents?.at(-1);
        toolRequestResponse[conversationMessage.id] = {
          text: convResponse,
          type: 'response',
          created_at: conversationMessage.created_at,
          updated_at: conversationMessage.updated_at,
          id: conversationMessage.id,
          agentName: lastAgent?.agent_name || '',
          parentAgents: [],
          references: responseReferences,
          ack_message: conversationMessage.ack_message,
          status: conversationMessage.status,
          // Seconds this turn spent parked on a followup waiting for a human
          // answer — already inside [created_at, updated_at]. ResponseMetaRail
          // subtracts it so the duration chip shows the model's own time.
          followup_wait_seconds: conversationMessage.followup_wait_seconds || 0,
          // Carry the raw `metadata` jsonb through to the UI response object —
          // MessageItem parses it and threads the per-message egressfilter
          // (and future per-subsystem) events into ResponseMetaRail. Without
          // this passthrough the chip never renders because this hook rebuilds
          // the UI object from scratch and drops every field it doesn't list.
          metadata: conversationMessage.metadata,
          // Full per-call tree for the Tasks drawer (every agent + tool call, parent-linked). The
          // inline stream renders the curated task cards above; the drawer renders this fuller view.
          drawerTasks: buildDrawerTasks(conversationMessage.llm_conversation_agents, conversationMessage),
          // Writes an approval rule let run without asking; listed with the turn's approvals.
          autoApprovals: collectAutoApprovals(conversationMessage.llm_conversation_agents),
        };
      }
      const finalData = messageSequence.map((s) => toolRequestResponse[s]).filter(Boolean);
      allMessages.push(...finalData);
    } catch (e) {
      console.error('Parse Error', e);
    }
  });

  return { allMessages, queuedMessages };
};

// Each task pick is a complete (credential, model) choice, so the credential
// travels with it — otherwise the task resolves its model through whatever
// credential the conversation-wide pin names.
const serializeTierModels = (picks) =>
  Object.fromEntries(
    Object.entries(picks).map(([tier, m]) => [
      tier,
      {
        provider: m.provider,
        model: m.model,
        ...(m.configSource && { llm_config_source: m.configSource }),
      },
    ])
  );

// Drops selections the newly-loaded account cannot serve. Switching account
// refetches the model list but the picks are sticky, so a db pin from the
// previous account would survive and be rejected downstream — llm-server
// refuses an integration uuid the account can't see, so the next turn fails
// with a confusing error instead of just falling back.
//
// Kept deliberately: picks with no configSource (they predate pinning and
// carry no account-bound id to check), and everything at all when the new list
// is empty — a failed fetch must not wipe a valid selection.
function pruneSelectionsForModels(state, models) {
  if (!models || models.length === 0) return state;
  const keys = new Set(models.map((m) => configKeyForSource(m.configSource)).filter(Boolean));
  const servable = (pick) => !pick?.configSource || keys.has(configKeyForSource(pick.configSource));

  const next = {};
  if (state.selectedModel && !servable(state.selectedModel)) next.selectedModel = null;
  if (state.selectedConfig && !servable(state.selectedConfig)) next.selectedConfig = null;
  if (state.selectedTierModels) {
    const kept = Object.fromEntries(Object.entries(state.selectedTierModels).filter(([, p]) => servable(p)));
    if (Object.keys(kept).length !== Object.keys(state.selectedTierModels).length) {
      next.selectedTierModels = Object.keys(kept).length > 0 ? kept : null;
    }
  }
  return Object.keys(next).length > 0 ? { ...state, ...next } : state;
}

// SET_MESSAGES updater: the parsed server messages, plus the optimistic question
// placeholders the server has not confirmed yet.
//
// Retire optimistic question placeholders by COUNT per text, not by
// comparing timestamps. An optimistic message's created_at is stamped
// on the client, while the confirmed question's created_at comes from
// the server. The old `confirmed.time >= optimistic.time` guard left a
// duplicate question rendered at the bottom of the thread whenever the
// browser clock ran ahead of the server by more than the request
// latency (commonly seen after clicking a suggested follow-up). Counting
// confirmed occurrences per question text is immune to clock skew and
// still lets a re-asked (same-text) question keep its placeholder until
// its own confirmation arrives.
const withPendingQuestions = (allMessages) => (prev) => {
  const norm = (t) => (t || '').trim();
  const countConfirmed = (list) =>
    list.reduce((acc, m) => {
      if (m.type !== 'question' || m.isOptimistic) return acc;
      const k = norm(m.text);
      acc.set(k, (acc.get(k) || 0) + 1);
      return acc;
    }, new Map());
  // confirmedNew - confirmedPrev = questions the server confirmed since the
  // last render; each such confirmation retires one matching placeholder.
  const confirmedNew = countConfirmed(allMessages);
  const confirmedPrev = countConfirmed(prev);
  const droppedSoFar = new Map();

  const optimistic = prev.filter((m) => {
    if (!m.isOptimistic) return false;
    const k = norm(m.text);
    const newlyConfirmed = Math.max(0, (confirmedNew.get(k) || 0) - (confirmedPrev.get(k) || 0));
    const dropped = droppedSoFar.get(k) || 0;
    if (dropped < newlyConfirmed) {
      droppedSoFar.set(k, dropped + 1);
      return false; // a fresh server confirmation now covers this placeholder
    }
    return true; // still awaiting its own confirmation
  });
  return [...allMessages, ...optimistic];
};

// --- Reducer ---

const initialState = {
  allowStop: false,
  isProcessing: false,
  currentlyProcessingQuestion: null,
  messages: [],
  queuedMessages: [],
  conversationStatus: '',
  conversationTitle: '',
  conversationIdAtDb: '',
  isLoading: false,
  // The server left out older runs of this conversation (it caps a load), and
  // whether the next page of them is being read.
  hasEarlierRuns: false,
  isLoadingEarlierRuns: false,
  needsConversationRefresh: false,
  availableCredentials: [],
  // Flat (config, model) rows straight from the server. Unlike
  // availableCredentials this keeps every config's own name, so the picker can
  // list configs rather than the credential groups they collapse into.
  availableModels: [],
  defaultModel: null,
  // The three selections are mutually exclusive — the reducer clears the other
  // two when one is set. selectedModel pins one model for every call,
  // selectedTierModels one per task, and selectedConfig hands the whole config
  // over so its own per-task models apply.
  selectedModel: null,
  selectedTierModels: null,
  selectedConfig: null,
  // "Clear all" in the picker. Distinct from both selections being null, which
  // is also the never-picked state and inherits the conversation's stored
  // config. Rides along with the next submitted turn, then resets.
  configCleared: false,
  // Extra per-turn request config contributed by composer extensions (the
  // ChatComposerToolbarExtra slot), merged into every chat turn's config.
  extraRequestConfig: {},
  // Server-advertised image capability (from ai_list_models). Defaults to
  // disabled so the attach UI stays hidden until the backend confirms support.
  queueSupport: { enabled: false, maxMessages: 5 },
  imageSupport: { enabled: false, maxPerMessage: 0, maxSizeMb: 0, allowedMimeTypes: [] },
  // True once ai_list_models has answered, so the composer can tell "still loading" from "none configured".
  modelsLoaded: false,
};

function investigationReducer(state, action) {
  switch (action.type) {
    case 'SET_MESSAGES':
      return {
        ...state,
        messages: typeof action.payload === 'function' ? action.payload(state.messages) : action.payload,
      };
    case 'SET_QUEUED_MESSAGES':
      return {
        ...state,
        queuedMessages: typeof action.payload === 'function' ? action.payload(state.queuedMessages) : action.payload,
      };
    case 'SET_CONVERSATION_STATUS':
      return { ...state, conversationStatus: action.payload };
    case 'SET_ALLOW_STOP':
      return { ...state, allowStop: action.payload };
    case 'SET_IS_PROCESSING':
      return { ...state, isProcessing: action.payload };
    case 'SET_CURRENTLY_PROCESSING_QUESTION':
      return { ...state, currentlyProcessingQuestion: action.payload };
    case 'SET_IS_LOADING':
      return { ...state, isLoading: action.payload };
    case 'SET_SELECTED_MODEL':
      return {
        ...state,
        selectedModel: action.payload,
        selectedTierModels: null,
        selectedConfig: null,
        configCleared: action.payload ? false : state.configCleared,
      };
    case 'SET_SELECTED_TIER_MODELS':
      return {
        ...state,
        selectedTierModels: action.payload,
        selectedModel: null,
        selectedConfig: null,
        configCleared: action.payload ? false : state.configCleared,
      };
    case 'SET_SELECTED_CONFIG':
      return {
        ...state,
        selectedConfig: action.payload,
        selectedModel: null,
        selectedTierModels: null,
        configCleared: action.payload ? false : state.configCleared,
      };
    case 'SET_CONFIG_CLEARED':
      // Clearing is one transition, not three: nulling both selections here
      // means callers can't half-apply it by firing only some of the callbacks.
      return action.payload
        ? { ...state, configCleared: true, selectedModel: null, selectedTierModels: null, selectedConfig: null }
        : { ...state, configCleared: false };
    case 'SET_EXTRA_REQUEST_CONFIG':
      return { ...state, extraRequestConfig: action.payload ?? {} };
    case 'SET_MODELS':
      return pruneSelectionsForModels(
        {
          ...state,
          availableCredentials: action.availableCredentials,
          availableModels: action.availableModels ?? state.availableModels,
          defaultModel: action.defaultModel,
          imageSupport: action.imageSupport ?? state.imageSupport,
          queueSupport: action.queueSupport ?? state.queueSupport,
          modelsLoaded: true,
        },
        action.availableModels
      );
    case 'UPDATE_CONVERSATION_META':
      // Atomic update for title + id + status (used in fetchConversation)
      return { ...state, ...action.fields };
    case 'INVESTIGATION_FAILED':
      return { ...state, isProcessing: false, currentlyProcessingQuestion: null, conversationStatus: 'FAILED' };
    case 'RESET':
      return {
        ...initialState,
        // Preserve loaded model list + capabilities across resets
        availableCredentials: state.availableCredentials,
        availableModels: state.availableModels,
        defaultModel: state.defaultModel,
        imageSupport: state.imageSupport,
        queueSupport: state.queueSupport,
        modelsLoaded: state.modelsLoaded,
      };
    default:
      return state;
  }
}

export const useLLMInvestigationControl = (accountId, eventId) => {
  const [state, dispatch] = useReducer(investigationReducer, initialState);

  const {
    allowStop,
    isProcessing,
    currentlyProcessingQuestion,
    messages,
    conversationStatus,
    conversationTitle,
    conversationIdAtDb,
    isLoading,
    availableCredentials,
    availableModels,
    defaultModel,
    selectedModel,
    selectedTierModels,
    selectedConfig,
    configCleared,
    extraRequestConfig,
    imageSupport,
  } = state;

  const currentSessionRef = useRef('');
  const investigationGenerationRef = useRef(0);
  const isMountedRef = useRef(true);
  const fetchIdRef = useRef(0);
  const abortControllerRef = useRef(null);
  const conversationStatusRef = useRef(conversationStatus);
  conversationStatusRef.current = conversationStatus;
  // One fetcher per hook instance. Holds a cursor + merged Maps of
  // messages/agents/tool_calls so each poll fetches only rows updated since
  // the last call. Auto-resets when the bound session/conversation identity
  // changes; resetInvestigationState calls reset() explicitly on teardown.
  const conversationFetcherRef = useRef(null);
  if (!conversationFetcherRef.current) {
    conversationFetcherRef.current = createConversationFetcher();
  }
  // Raw createConversationFetcher response body, kept so the download button in the
  // final-response card can dump the entire conversation JSON without refetching.
  // Set before the SET_MESSAGES dispatch so the ensuing re-render carries a fresh value.
  const rawConversationRef = useRef(null);

  useEffect(() => {
    isMountedRef.current = true;
    return () => {
      isMountedRef.current = false;
      if (abortControllerRef.current) {
        abortControllerRef.current.abort();
      }
    };
  }, []);

  // Stable setters – empty deps so references never change, preventing downstream re-renders
  const setMessages = useCallback((payload) => dispatch({ type: 'SET_MESSAGES', payload }), []);
  const setConversationStatus = useCallback((payload) => dispatch({ type: 'SET_CONVERSATION_STATUS', payload }), []);
  const setAllowStop = useCallback((payload) => dispatch({ type: 'SET_ALLOW_STOP', payload }), []);
  const setIsProcessing = useCallback((payload) => dispatch({ type: 'SET_IS_PROCESSING', payload }), []);
  const setCurrentlyProcessingQuestion = useCallback((payload) => dispatch({ type: 'SET_CURRENTLY_PROCESSING_QUESTION', payload }), []);
  const setSelectedModel = useCallback((payload) => dispatch({ type: 'SET_SELECTED_MODEL', payload }), []);

  useEffect(() => {
    if (!accountId) {
      return;
    }
    let cancelled = false;
    let retryTimer;

    const loadModels = () =>
      apiAskNudgebee
        .listModels(accountId)
        .then((res) => {
          if (!isMountedRef.current || cancelled) return;
          if (res?.errors?.length || !res?.data) {
            throw new Error('Unable to load model capabilities');
          }
          // credentials[] is the server's collapsed view: one entry per distinct
          // destination (provider + endpoint + key + type + version + region +
          // aws creds + adapter), each carrying the models reachable through it.
          // Only the server can compute this — endpoints and api keys are never
          // serialized — so no grouping happens here.
          //
          // sources[] is not for display. It maps every configured slot that
          // resolves to this credential, so a conversation pinned to e.g.
          // '…:tier:summary' still resolves to the credential that now
          // represents it.
          const availableCredentials = (res?.data?.credentials || []).map((c) => ({
            id: c.id,
            name: c.name,
            provider: c.provider,
            configSource: c.llm_config_source,
            sources: (c.sources || []).map((s) => s.llm_config_source),
            models: (c.models || []).map((m) => ({ model: m.model })),
          }));
          // models[] is the ungrouped view: one row per configured slot, each
          // naming its own config. credentials[] folds these together by
          // destination, which loses the per-config names the picker lists.
          const availableModels = (res?.data?.models || []).map((m) => ({
            model: m.model,
            provider: m.provider,
            configSource: m.llm_config_source,
            configName: m.config_name,
            isFallback: !!m.is_fallback,
          }));
          const defaultModel = res?.data?.default || null;
          const rawImageSupport = res?.data?.image_support;
          const imageSupport = rawImageSupport
            ? {
                enabled: !!rawImageSupport.enabled,
                maxPerMessage: rawImageSupport.max_per_message || 0,
                maxSizeMb: rawImageSupport.max_size_mb || 0,
                allowedMimeTypes: rawImageSupport.allowed_mime_types || [],
              }
            : undefined;
          dispatch({
            type: 'SET_MODELS',
            availableCredentials,
            availableModels,
            defaultModel,
            imageSupport,
            queueSupport: {
              enabled: !!res?.data?.queue_support?.enabled,
              maxMessages: res?.data?.queue_support?.max_messages > 0 ? res.data.queue_support.max_messages : 5,
            },
          });
        })
        .catch((err) => {
          if (cancelled) return;
          console.error('Failed to fetch models', err);
          // A server restart must not leave queuing disabled until a page reload.
          retryTimer = setTimeout(loadModels, 5000);
        });
    loadModels();

    return () => {
      cancelled = true;
      clearTimeout(retryTimer);
    };
  }, [accountId]);

  // --- STOP LOGIC ---
  const stopInvestigation = useCallback(
    async (conversationId, currentStatus, onStopSuccess) => {
      if (currentStatus === 'COMPLETED' || currentStatus === 'FAILED' || currentStatus === 'TERMINATED' || !allowStop) {
        return;
      }
      if (!conversationId) {
        // Safety net: the Stop button is gated at render time (allowStop also
        // requires conversationIdAtDb), so this branch is unreachable from the
        // primary UI. Kept because other callers of this hook could still fire
        // it, and firing the mutation with an empty id would surface the
        // backend's "conversation_id is required" 400 as a scary snackbar.
        snackbar.info('Stop is not available yet — the investigation is still being recorded. Try again in a moment.');
        return;
      }

      const sessionKey = currentSessionRef.current;
      let investigationGeneration = investigationGenerationRef.current;
      try {
        dispatch({ type: 'SET_IS_PROCESSING', payload: true });

        const res = await apiAskNudgebee.aiStopInvestigate({
          accountId: accountId,
          conversationId: conversationId,
        });

        if (!isMountedRef.current || currentSessionRef.current !== sessionKey || investigationGenerationRef.current !== investigationGeneration)
          return;

        const response = res?.data?.data?.ai_cancel_investigation || {};

        if (response?.data?.status === 'terminated') {
          // The cancellation response confirms the transaction committed. Retire
          // older polls so they cannot restore an in-progress snapshot afterward.
          fetchIdRef.current++;
          investigationGeneration = ++investigationGenerationRef.current;
          dispatch({
            type: 'UPDATE_CONVERSATION_META',
            fields: {
              conversationStatus: 'TERMINATED',
              currentlyProcessingQuestion: null,
              allowStop: false,
              isProcessing: false,
              needsConversationRefresh: true,
            },
          });
          snackbar.success('Investigation terminated successfully');
          if (onStopSuccess) {
            onStopSuccess();
          }
        } else {
          snackbar.error('Failed to stop investigation');
        }
      } catch (error) {
        console.error('Error stopping investigation:', error);
        if (isMountedRef.current && currentSessionRef.current === sessionKey && investigationGenerationRef.current === investigationGeneration) {
          snackbar.error('An error occurred while stopping the investigation');
        }
      } finally {
        if (isMountedRef.current && currentSessionRef.current === sessionKey && investigationGenerationRef.current === investigationGeneration) {
          dispatch({ type: 'SET_IS_PROCESSING', payload: false });
        }
      }
    },
    [accountId, allowStop]
  );

  const handleWorkflowGeneration = useCallback(
    async (finalQuery, llmSessionId, workflowId, workflowDefinition, currentCluster, onSuccess) => {
      const sessionKey = currentSessionRef.current;
      const investigationGeneration = investigationGenerationRef.current;
      const userSession = getUserSession();
      const config = {
        ...(selectedModel && {
          llm_provider: selectedModel.provider,
          llm_model_name: selectedModel.model,
          ...(selectedModel.configSource && { llm_config_source: selectedModel.configSource }),
        }),
        ...(!selectedModel &&
          selectedTierModels &&
          Object.keys(selectedTierModels).length > 0 && {
            llm_tier_models: serializeTierModels(selectedTierModels),
          }),
        // A whole-config pin carries no model: the config's own per-task models
        // decide, and the server rejects a model sent alongside it.
        ...(!selectedModel && !selectedTierModels && selectedConfig && { llm_config_source: selectedConfig.configSource }),
        ...(configCleared && !selectedModel && !selectedTierModels && !selectedConfig && { llm_config_reset: true }),
        ...(workflowId && { workflow_id: workflowId }),
        ...(!workflowId && workflowDefinition && { workflow_definition: workflowDefinition }),
        // Default the automation to the cluster/account the user is currently viewing so the
        // builder doesn't ask which account/cluster to target (#30162).
        ...(currentCluster?.value && { current_cluster_id: currentCluster.value }),
        ...(currentCluster?.label && { current_cluster: currentCluster.label }),
      };

      const res = await apiWorkflow.aiGenerateWorkflow(
        accountId,
        finalQuery,
        conversationIdAtDb || undefined,
        llmSessionId,
        Object.keys(config).length > 0 ? config : undefined,
        true
      );

      const response = res?.data?.ai_generate_workflow?.data ?? {};
      // Settle this submission independently of whether it still owns the conversation UI.
      if (!isMountedRef.current || currentSessionRef.current !== sessionKey || investigationGenerationRef.current !== investigationGeneration)
        return Boolean(response.query || response.response);

      if (!response?.query && !response?.response) {
        const errorMessage = res?.errors?.[0]?.message;
        const msg = errorMessage?.includes('budget') ? mapUpstreamError(429, errorMessage) : errorMessage || 'Failed to generate automation.';
        snackbar.error(msg);
        throw new Error('Automation generation failed');
      }

      const sessionIdToUse = response.session_id || llmSessionId;
      const newMessages = buildWorkflowConversationMessages(response, userSession?.user?.name || 'User', finalQuery);

      dispatch({
        type: 'UPDATE_CONVERSATION_META',
        fields: {
          conversationStatus: response.status || 'COMPLETED',
          ...(response.conversation_id && { conversationIdAtDb: response.conversation_id }),
          conversationTitle: response.query || finalQuery,
          ...(response.status !== 'IN_PROGRESS' && { isProcessing: false, currentlyProcessingQuestion: null }),
        },
      });
      dispatch({ type: 'SET_MESSAGES', payload: (prev) => [...prev, ...newMessages] });

      // One-shot, same as the chat path above.
      if (configCleared) {
        dispatch({ type: 'SET_CONFIG_CLEARED', payload: false });
      }
      if (onSuccess) {
        onSuccess(sessionIdToUse);
      }
    },
    [accountId, conversationIdAtDb, selectedModel, selectedTierModels, selectedConfig, configCleared]
  );

  const handleInvestigationGeneration = useCallback(
    async (finalQuery, llmSessionId, onSuccess, categorySource, images, optimisticMessageId) => {
      const sessionKey = currentSessionRef.current;
      const investigationGeneration = investigationGenerationRef.current;
      const requestPayload = {
        account_id: accountId,
        query: finalQuery,
        session_id: llmSessionId,
        ...(conversationIdAtDb && { conversation_id: conversationIdAtDb }),
      };

      // selectedTierModels is null or non-empty in practice (both the reducer's
      // own cleanup and the picker normalize an empty selection to null), but
      // checking key count directly rather than truthiness means that stays
      // true even if a future producer doesn't — {} is truthy in JS, so a bare
      // `!selectedTierModels` would silently skip the selectedConfig/
      // configCleared branches below for an empty-but-non-null value.
      const hasTierModels = selectedTierModels && Object.keys(selectedTierModels).length > 0;
      const config = {
        ...(selectedModel && {
          llm_provider: selectedModel.provider,
          llm_model_name: selectedModel.model,
          ...(selectedModel.configSource && { llm_config_source: selectedModel.configSource }),
        }),
        ...(!selectedModel &&
          hasTierModels && {
            llm_tier_models: serializeTierModels(selectedTierModels),
          }),
        // No provider/model: the config's own per-task models decide, and the
        // server rejects a model sent alongside a whole-config pin.
        ...(!selectedModel && !hasTierModels && selectedConfig && { llm_config_source: selectedConfig.configSource }),
        // Carries the picker's "Clear all" to the server. Sending nothing would
        // leave the conversation's stored config in force.
        ...(configCleared && !selectedModel && !hasTierModels && !selectedConfig && { llm_config_reset: true }),
        ...extraRequestConfig,
        // Scopes the turn to the event under investigation, so an automation the
        // model triggers gets tagged back to it (see tool_workflow_automation.go).
        ...(eventId && { event_id: eventId }),
      };
      if (Object.keys(config).length > 0) {
        requestPayload.config = config;
      }

      if (categorySource) {
        requestPayload.source = categorySource;
      }

      if (images?.length) {
        requestPayload.images = images;
      }

      const res = await apiAskNudgebee.aiGenerateInvestigate(requestPayload);

      const response = res?.data?.data?.ai_execute_investigation ?? {};
      // Settle this submission independently of whether it still owns the conversation UI.
      if (!isMountedRef.current || currentSessionRef.current !== sessionKey || investigationGenerationRef.current !== investigationGeneration)
        return Boolean(response.data?.query);

      if (!response?.data?.query) {
        const status = getUpstreamStatus(res?.data);
        const fallback = parseHttpResponseBodyMessage(res?.data) || 'Failed to start investigation.';
        snackbar.error(mapUpstreamError(status, fallback));
        throw new Error('Investigation generation failed');
      }

      // Refused before anything was saved (an @-mentioned agent the account can't use,
      // a missing integration): show why instead of waiting on a run that never started.
      if (response.data.status === 'FAILED') {
        const reason = response.data.response?.[0] || 'Failed to start investigation.';
        snackbar.error(reason);
        const error = new Error('Investigation generation failed');
        error.refusedReason = reason;
        throw error;
      }

      if (response.data.status === 'QUEUED' && response.data.message_id) {
        // This request raced with active work on the server. Retire only its
        // optimistic bubble; the persisted message belongs in the waiting list.
        if (optimisticMessageId) {
          dispatch({ type: 'SET_MESSAGES', payload: (previous) => previous.filter((m) => m.id !== optimisticMessageId) });
        }
        dispatch({
          type: 'SET_QUEUED_MESSAGES',
          payload: (previous) =>
            previous.some((m) => m.id === response.data.message_id)
              ? previous
              : [
                  ...previous,
                  {
                    id: response.data.message_id,
                    text: finalQuery,
                    images: images || [],
                    createdAt: Date.now(),
                    user: 'You',
                    isServer: true,
                  },
                ],
        });
        dispatch({ type: 'UPDATE_CONVERSATION_META', fields: { currentlyProcessingQuestion: null, isProcessing: false } });
      }
      dispatch({ type: 'SET_CONVERSATION_STATUS', payload: 'IN_PROGRESS' });
      // The reset is one-shot: it has reached the server, and re-sending it on
      // every later turn would keep clearing a config the user may have since
      // re-picked elsewhere.
      if (configCleared) {
        dispatch({ type: 'SET_CONFIG_CLEARED', payload: false });
      }
      if (onSuccess) {
        onSuccess(llmSessionId);
      }
    },
    [accountId, conversationIdAtDb, eventId, selectedModel, selectedTierModels, selectedConfig, configCleared, extraRequestConfig]
  );

  const startInvestigation = useCallback(
    async ({
      text,
      optimisticMessageId,
      queryPrefix: _queryPrefix,
      querySuffix,
      selectedSessionId,
      apiMode = 'investigate',
      workflowId,
      workflowDefinition,
      currentCluster,
      categorySource,
      images,
      onSuccess,
      onFailure,
    }) => {
      if (!text) {
        return;
      }

      investigationGenerationRef.current += 1;
      // A read already in flight (such as the re-read when the user returns to the tab) shows
      // the conversation before this send. Retire it so it cannot mark the conversation idle
      // and reopen the composer while the send is still being accepted.
      fetchIdRef.current++;
      const sessionKey = currentSessionRef.current;
      const investigationGeneration = investigationGenerationRef.current;
      const finalQuery = querySuffix ? `${text} ${querySuffix}` : text;
      const llmSessionId = selectedSessionId || (apiMode === 'investigate' && conversationIdAtDb ? undefined : uuidv4());

      dispatch({ type: 'UPDATE_CONVERSATION_META', fields: { currentlyProcessingQuestion: finalQuery, isProcessing: true } });

      try {
        if (apiMode === 'workflow') {
          return (await handleWorkflowGeneration(finalQuery, llmSessionId, workflowId, workflowDefinition, currentCluster, onSuccess)) !== false;
        } else {
          return (await handleInvestigationGeneration(finalQuery, llmSessionId, onSuccess, categorySource, images, optimisticMessageId)) !== false;
        }
      } catch (error) {
        // A late failure belongs to the submitted conversation, not whichever
        // conversation/account the user has opened while the request was pending.
        if (!isMountedRef.current || currentSessionRef.current !== sessionKey || investigationGenerationRef.current !== investigationGeneration)
          return false;
        console.error(error);
        dispatch({ type: 'INVESTIGATION_FAILED' });

        if (!error.message.includes('Automation') && !error.message.includes('Investigation')) {
          const status = error?.response?.status || error?.status;
          snackbar.error(status === 429 ? 'Monthly Budget Limit exceeded for this account.' : `An error occurred while generating ${apiMode}`);
        }

        if (onFailure) {
          onFailure(error);
        }
        return false;
      }
    },
    [accountId, conversationIdAtDb, handleWorkflowGeneration, handleInvestigationGeneration]
  );

  const resetInvestigationState = useCallback(() => {
    investigationGenerationRef.current += 1;
    // Abort any in-flight requests and invalidate pending fetches
    if (abortControllerRef.current) {
      abortControllerRef.current.abort();
      abortControllerRef.current = null;
    }
    fetchIdRef.current++;
    dispatch({ type: 'RESET' });
    currentSessionRef.current = ''; // Invalidate any in-flight fetchConversation calls
    conversationFetcherRef.current?.reset();
    rawConversationRef.current = null;
  }, []);

  const fetchConversation = useCallback(
    async (sessionId, conversationId, source, isNewChat, forceFull = false) => {
      if ((!sessionId && !conversationId) || (isNewChat && source === 'poll')) {
        return;
      }

      if (forceFull) conversationFetcherRef.current?.reset();

      // Abort previous in-flight request when starting a new non-poll fetch
      if (source !== 'poll' && abortControllerRef.current) {
        abortControllerRef.current.abort();
      }

      // Increment generation counter to detect "switch away and back" races
      const thisFetchId = ++fetchIdRef.current;
      const controller = source !== 'poll' ? new AbortController() : null;
      if (controller) {
        abortControllerRef.current = controller;
      }
      const signal = controller?.signal;

      // Check if this fetch is still the latest one or component unmounted
      const isStale = () => !isMountedRef.current || fetchIdRef.current !== thisFetchId;

      currentSessionRef.current = sessionId;
      if (source !== 'poll') {
        dispatch({ type: 'SET_IS_LOADING', payload: true });
        dispatch({ type: 'SET_SELECTED_MODEL', payload: null });
      }

      try {
        // When conversationId is known, fetch model config in parallel with conversation data
        const modelConfigPromise =
          source !== 'poll' && conversationId
            ? apiAskNudgebee.getModelConfig(accountId, conversationId, signal).catch((err) => {
                if (err?.name === 'AbortError' || err?.name === 'CanceledError') return null;
                console.error('Failed to fetch model config:', err);
                return null;
              })
            : Promise.resolve(null);

        // ai_get_conversation_v3 via the stateful fetcher: every call (initial
        // + poll) hits the same delta endpoint. The fetcher tracks a cursor +
        // merged maps internally, so polls fetch only rows updated since the
        // last call. New tool_call output appears the moment it's written —
        // no more "wait for terminal status to see responses" (the regression
        // PR #28028 introduced when it stripped TOAST columns to bound poll
        // cost). Live tool output is restored, polling cost is bounded by
        // change rate instead of conversation size.
        const res = await conversationFetcherRef.current.fetch({
          accountId,
          sessionId,
          conversationId,
          signal,
        });

        // After async response, check if this fetch is still relevant
        if (isStale()) return;

        const errors = res?.data?.errors ?? [];
        if (errors.length > 0) {
          if (!isStale() && source !== 'poll') {
            dispatch({ type: 'SET_CONVERSATION_STATUS', payload: 'FAILED' });
          }
          if (!isStale()) {
            dispatch({ type: 'SET_IS_LOADING', payload: false });
          }
          return { error: true };
        }

        const conversationResponses = res?.data?.data?.llm_conversations ?? [];

        if (conversationResponses.length > 0) {
          rawConversationRef.current = res?.data ?? null;
          const response = conversationResponses[conversationResponses.length - 1];

          // Atomic update for conversation metadata
          // The conversation-level status may be stale (e.g. COMPLETED from a previous question)
          // while a new question is still processing. Check individual message statuses to avoid
          // prematurely stopping the polling cycle.
          let effectiveStatus = response.status;
          if (['COMPLETED', 'FAILED', 'KILLED', 'TERMINATED'].includes(response.status)) {
            const msgs = response.llm_conversation_messages || [];
            const hasWaitingMessages = msgs.some((m) => m.message_type !== 'followup' && m.status === 'WAITING');
            const hasActiveMessages = msgs.some(
              (m) => m.message_type !== 'followup' && ['IN_PROGRESS', 'WAITING', 'WAITING_FOR_CLIENT_TOOL'].includes(m.status)
            );
            if (hasWaitingMessages) {
              effectiveStatus = 'WAITING';
            } else if (hasActiveMessages) {
              effectiveStatus = msgs.some((m) => m.message_type !== 'followup' && m.status === 'WAITING_FOR_CLIENT_TOOL')
                ? 'WAITING_FOR_CLIENT_TOOL'
                : 'IN_PROGRESS';
            }
          }
          if (!isStale()) {
            dispatch({
              type: 'UPDATE_CONVERSATION_META',
              fields: {
                conversationTitle: conversationResponses[0].title,
                conversationIdAtDb: conversationResponses[0].id,
                conversationStatus: effectiveStatus,
                hasEarlierRuns: Boolean(res?.data?.data?.older_runs_before),
                needsConversationRefresh: false,
              },
            });
          }

          // Fetch and set model configuration for this conversation
          if (!isStale() && source !== 'poll') {
            try {
              const modelConfigRes = conversationId
                ? await modelConfigPromise
                : await apiAskNudgebee.getModelConfig(accountId, conversationResponses[0].id, signal);
              if (!isStale() && modelConfigRes?.data && !modelConfigRes?.errors?.length) {
                const modelConfig = modelConfigRes.data;
                // Composer picks stored with the conversation come back here,
                // so the composer shows what the next turn will run with.
                dispatch({ type: 'SET_EXTRA_REQUEST_CONFIG', payload: modelConfig.extra_request_config ?? {} });
                const tierOverrides = modelConfig.tier_overrides;
                if (tierOverrides && Object.keys(tierOverrides).length > 0) {
                  // Per-task mode. The server reports `current` as the default
                  // model here, not a pick — hydrating it as a blanket
                  // selection would show a model the user never chose and, on
                  // the next turn, overwrite these picks.
                  dispatch({
                    type: 'SET_SELECTED_TIER_MODELS',
                    payload: Object.fromEntries(
                      Object.entries(tierOverrides).map(([tier, p]) => [
                        tier,
                        {
                          provider: p.provider,
                          model: p.model,
                          ...(p.llm_config_source && { configSource: p.llm_config_source }),
                        },
                      ])
                    ),
                  });
                } else if (isWholeConfigSource(modelConfig.config_source)) {
                  // A ':all' pin hands the whole config over, so there is no
                  // model to hydrate — `current` here is whatever that config
                  // resolved for the last call, not a pick.
                  dispatch({
                    type: 'SET_SELECTED_CONFIG',
                    payload: { configSource: modelConfig.config_source },
                  });
                } else if (modelConfig.is_custom && modelConfig.current) {
                  dispatch({
                    type: 'SET_SELECTED_MODEL',
                    payload: {
                      provider: modelConfig.current.provider,
                      model: modelConfig.current.model,
                      // config_source is reported independently of current —
                      // it lives in the message config, not on the conversation
                      // row — so a conversation can be pinned to a slot with or
                      // without a provider/model override. The picker resolves
                      // the slot's display name from the loaded rows, which may
                      // still be in flight at this point.
                      ...(modelConfig.config_source && { configSource: modelConfig.config_source }),
                    },
                  });
                }
              }
            } catch (error) {
              if (error?.name !== 'AbortError' && error?.name !== 'CanceledError') {
                console.error('Failed to fetch model config:', error);
              }
            }
          }

          if (!isStale() && source === 'poll') {
            dispatch({ type: 'SET_ALLOW_STOP', payload: true });
          }

          const { allMessages, queuedMessages } = parseConversationMessages(response.llm_conversation_messages, accountId);
          if (!isNewChat && !isStale()) {
            dispatch({ type: 'SET_QUEUED_MESSAGES', payload: queuedMessages });
            dispatch({ type: 'SET_MESSAGES', payload: withPendingQuestions(allMessages) });
            // Clear currentlyProcessingQuestion when we reach a terminal or waiting status.
            // WAITING means the agent is paused for user input (followup question) — the UI
            // should stop showing the loading indicator and let the user interact.
            const isTerminalStatus = ['COMPLETED', 'FAILED', 'KILLED', 'TERMINATED'].includes(effectiveStatus);
            const isWaitingStatus = effectiveStatus === 'WAITING';
            if (isTerminalStatus || isWaitingStatus) {
              dispatch({ type: 'UPDATE_CONVERSATION_META', fields: { currentlyProcessingQuestion: null, isProcessing: false } });
            }
          }
        } else if (!isStale() && source !== 'poll') {
          dispatch({ type: 'SET_CONVERSATION_STATUS', payload: 'NOT_FOUND' });
        }

        return { success: true, data: conversationResponses };
      } catch (error) {
        if (error?.name === 'AbortError' || error?.name === 'CanceledError') return;
        console.error(error);
        if (!isStale() && source !== 'poll') {
          dispatch({ type: 'SET_CONVERSATION_STATUS', payload: 'FAILED' });
        }
      } finally {
        if (source !== 'poll' && (!isStale() || !signal?.aborted)) {
          dispatch({ type: 'SET_IS_LOADING', payload: false });
        }
      }
    },
    [accountId]
  );

  // Reads the next page of older runs into the conversation shown. It leaves the
  // conversation's status alone: older runs are history. The fetcher returns null
  // when the conversation was reset or switched while the page was read.
  const loadEarlierRuns = useCallback(async () => {
    dispatch({ type: 'UPDATE_CONVERSATION_META', fields: { isLoadingEarlierRuns: true } });
    try {
      const res = await conversationFetcherRef.current.loadOlder();
      const response = res?.data?.data?.llm_conversations?.[0];
      if (!isMountedRef.current || !response) return;
      rawConversationRef.current = res.data;
      const { allMessages, queuedMessages } = parseConversationMessages(response.llm_conversation_messages, accountId);
      dispatch({ type: 'SET_QUEUED_MESSAGES', payload: queuedMessages });
      dispatch({ type: 'SET_MESSAGES', payload: withPendingQuestions(allMessages) });
      dispatch({ type: 'UPDATE_CONVERSATION_META', fields: { hasEarlierRuns: Boolean(res.data.data.older_runs_before) } });
    } catch (error) {
      console.error('Failed to load earlier runs:', error);
      if (isMountedRef.current) snackbar.error('Could not load earlier runs. Try again.');
    } finally {
      if (isMountedRef.current) dispatch({ type: 'UPDATE_CONVERSATION_META', fields: { isLoadingEarlierRuns: false } });
    }
  }, [accountId]);

  const checkConversationExists = useCallback(
    async (sessionId) => {
      if (!sessionId) {
        return { exists: false };
      }

      try {
        const res = await apiAskNudgebee.getLlmConversation({
          accountId,
          sessionId,
        });

        const errors = res?.data?.errors ?? [];
        if (errors.length > 0) {
          return { exists: false, error: true };
        }

        const conversations = res?.data?.data?.llm_conversations ?? [];
        return { exists: conversations.length > 0, data: conversations };
      } catch (error) {
        console.error(error);
        return { exists: false, error: true };
      }
    },
    [accountId]
  );

  const queueInvestigationMessage = useCallback(
    async ({ text, images }) => {
      if (!text || !text.trim()) return null;
      const sessionKey = currentSessionRef.current;
      const requestPayload = {
        account_id: accountId,
        query: text.trim(),
        queue_only: true,
        session_id: currentSessionRef.current || undefined,
      };
      if (conversationIdAtDb) {
        requestPayload.conversation_id = conversationIdAtDb;
      }
      if (selectedModel) {
        requestPayload.config = {
          llm_provider: selectedModel.provider,
          llm_model_name: selectedModel.model,
          ...(selectedModel.configSource && { llm_config_source: selectedModel.configSource }),
        };
      } else if (selectedTierModels && Object.keys(selectedTierModels).length > 0) {
        requestPayload.config = {
          llm_tier_models: serializeTierModels(selectedTierModels),
        };
      } else if (selectedConfig) {
        requestPayload.config = { llm_config_source: selectedConfig.configSource };
      }
      if (Object.keys(extraRequestConfig).length > 0) {
        requestPayload.config = { ...requestPayload.config, ...extraRequestConfig };
      }
      if (images?.length) {
        requestPayload.images = images;
      }
      const res = await apiAskNudgebee.aiGenerateInvestigate(requestPayload);
      const result = res?.data?.data?.ai_execute_investigation;
      const errors = res?.data?.errors?.length ? res.data.errors : result?.errors;
      if ((Array.isArray(errors) && errors.length > 0) || result?.data?.status !== 'QUEUED' || !result?.data?.message_id) {
        const error = new Error(errors?.[0]?.message || 'Unable to queue message. Please try again.');
        error.queueNotReady =
          getUpstreamStatus(res?.data) === 409 && error.message === 'Conversation is not ready to queue a message. Please retry your message.';
        // Only explicit queue-admission rejections prove nothing was saved.
        error.notAdmitted =
          getUpstreamStatus(res?.data) === 409 &&
          [
            'Conversation is not ready to queue a message. Please retry your message.',
            'history: conversation is no longer running; retry your message',
            'history: queued message capacity reached',
          ].includes(error.message);
        throw error;
      }
      if (isMountedRef.current && currentSessionRef.current === sessionKey && result.data.status === 'QUEUED' && result.data.message_id) {
        dispatch({
          type: 'SET_QUEUED_MESSAGES',
          payload: (previous) =>
            previous.some((m) => m.id === result.data.message_id)
              ? previous
              : [
                  ...previous,
                  {
                    id: result.data.message_id,
                    text: text.trim(),
                    images: images || [],
                    createdAt: Date.now(),
                    user: 'You',
                    isServer: true,
                  },
                ],
        });
      }
      return result.data;
    },
    [accountId, conversationIdAtDb, selectedModel, selectedTierModels, selectedConfig, extraRequestConfig]
  );

  return {
    messages,
    setMessages,
    queuedMessages: state.queuedMessages,
    queueSupport: state.queueSupport,
    needsConversationRefresh: state.needsConversationRefresh,
    setQueuedMessages: (msgs) => dispatch({ type: 'SET_QUEUED_MESSAGES', payload: msgs }),
    queueInvestigationMessage,
    conversationStatus,
    setConversationStatus,
    conversationTitle,
    conversationIdAtDb,
    rawConversation: rawConversationRef.current,
    allowStop,
    setAllowStop,
    stopInvestigation,
    startInvestigation,
    isProcessing,
    setIsProcessing,
    isLoading,
    currentlyProcessingQuestion,
    setCurrentlyProcessingQuestion,
    fetchConversation,
    hasEarlierRuns: state.hasEarlierRuns,
    isLoadingEarlierRuns: state.isLoadingEarlierRuns,
    loadEarlierRuns,
    resetInvestigationState,
    checkConversationExists,
    availableCredentials,
    availableModels,
    defaultModel,
    selectedModel,
    setSelectedModel,
    selectedTierModels,
    setSelectedTierModels: (picks) => dispatch({ type: 'SET_SELECTED_TIER_MODELS', payload: picks }),
    selectedConfig,
    setSelectedConfig: (cfg) => dispatch({ type: 'SET_SELECTED_CONFIG', payload: cfg }),
    clearModelConfig: () => dispatch({ type: 'SET_CONFIG_CLEARED', payload: true }),
    extraRequestConfig,
    setExtraRequestConfig: (config) => dispatch({ type: 'SET_EXTRA_REQUEST_CONFIG', payload: config }),
    imageSupport,
    modelsLoaded: state.modelsLoaded,
  };
};
