import apiKubernetes from '@api1/kubernetes';
import apiAskNudgebee, { createConversationFetcher, getConversationRunsByToolCalls } from '@api1/ask-nudgebee';
import MarkDowns from '@shared/viewers/MarkDowns';
import { Typography, Box, CircularProgress } from '@mui/material';
import { Link } from '@ui/Link';
import { Chip } from '@ui/Chip';
import { Input } from '@ui/Input';
import { Select } from '@ui/Select';
import { Button as DsButton } from '@ui/Button';
import { Banner } from '@ui/Banner';
import DOMPurify from 'dompurify';
import KubernetesRightSizingUpdateForm from '@components/recommendations/KubernetesRightSizingUpdateForm';
import { useEffect, useState, useCallback, useRef } from 'react';
import ConversationLoader from '@shared/ConversationLoader';
import { describeAnalysisStage } from '@components/k8s/investigate/analysisStage';
import { ds } from 'src/utils/colors';
import { ANNOTATIONS } from '@lib/annotationKeys';
import { getAssistantLabel, getNubiIconUrl } from '@hooks/useTenantBranding';
import { remediationLinkText, splitAtNextSteps } from '@components/k8s/investigate/remediationLink';
import { hasFeatureAccess, hasWriteAccess } from '@lib/auth';
import SimpleDiffViewer from '@shared/viewers/SimpleDiffViewer';
import EventRaisePrPanel from './EventRaisePrPanel';
import { FiArrowRight } from 'react-icons/fi';
import { useConversationSuggestions } from '@hooks/useConversationSuggestions';
import { safeJSONParse } from '@utils/common';
import { getGraphqlErrorMessage } from '@lib/errorMessages';
import { toast } from '@ui/Toast';
import { reportContainsInvestigation } from '@utils/investigationReport';
import { formatClockCompact } from '@shared/format/Datetime';
import { buildDrawerTasks } from '@hooks/useLLMInvestigationControl';
import EvidenceDrawer from '@components/llm/common/EvidenceDrawer';
import { useOptionalNubiGlobalChat } from '@context/NubiGlobalChatContext';
import { OPEN_ALERT_PLAYBOOK, useAlertPlaybookSummary } from '@components/k8s/investigate/AlertPlaybookDrawer';
import {
  alertSessionOf,
  automaticInvestigationSkipped,
  investigationIsAsking,
  investigationWaitingReason,
} from '@components/k8s/investigate/investigationSession';
import { citationChipSx, findCitedTask, findLegacyCitedTask, parseCitationHref } from '@components/llm/utils/citationLinks';

// The analysis message's steps, listed with a note, when no single step can be opened.
const evidenceList = (steps, analysisMessageId, note) => {
  // Without the analysis's own message id, the latest message is the analysis; with one that is
  // not in the session, no other message's steps stand in for it.
  const analysis = analysisMessageId ? steps.messages.find((m) => m.id === analysisMessageId) : steps.messages[steps.messages.length - 1];
  if (!analysis) {
    return { open: true, tasks: [], conversationId: steps.conversationId, note: 'The steps of this analysis could not be found.' };
  }
  return { open: true, tasks: analysis?.tasks || [], conversationId: steps.conversationId, note };
};

const STEP_GONE_NOTE = 'That step is not in this analysis any more, so here are all the steps it took.';

// The URL-hash citations already opened on this page visit (see the hash effect in the card).
const openedHashCitations = new Set();

// A stage of the analysis read is still running or queued: a re-run is under way.
const rerunUnderWay = (res) =>
  Object.values(res?.task_statuses || {}).some((v) => ['in_progress', 'created', 'pending', 'queued'].includes(String(v || '').toLowerCase()));

// The tenant's remediation loop flag (cached after the first read); off when it cannot be read.
const remediationLoopFlagOn = async () => {
  try {
    return Boolean(await hasFeatureAccess('EVENT_REMEDIATION_LOOP'));
  } catch {
    return false;
  }
};

// What the evidence drawer shows for a citation, from the session's loaded steps — or null when a
// cited step is not among them yet, so the caller reads the session again.
const evidenceForCitation = (citation, steps, analysisMessageId) => {
  if (citation.rowId) {
    const owner = steps.messages.find((m) => findCitedTask(citation.rowId, m.tasks));
    return owner ? { open: true, tasks: owner.tasks, task: findCitedTask(citation.rowId, owner.tasks), conversationId: steps.conversationId } : null;
  }
  const list = evidenceList(
    steps,
    analysisMessageId,
    'This analysis was written before its citations pointed at a step, so here are all the steps it took.'
  );
  const byOrder = findLegacyCitedTask(citation.step, list.tasks);
  return byOrder
    ? { ...list, task: byOrder, note: 'Matched by step order: this analysis was written before its citations pointed at an exact step.' }
    : list;
};

// The model returns prose with single newlines between paragraphs, which markdown
// collapses into one run-on paragraph, so a blank line is inserted between them.
// That rewrite must not touch a markdown table or a fenced code block: a blank
// line between two table rows ends the table, and every row after it renders as
// literal '| Attribute | Value |' text (issue: the Event Details table in the
// Investigation Analysis card). Fenced blocks are passed through untouched and
// table rows are joined to their neighbours.
const isTableRow = (line) => line.trimStart().startsWith('|');

export function expandParagraphBreaks(text) {
  if (!text) {
    return '';
  }
  // Odd-indexed segments are fenced code blocks — left exactly as written.
  return text
    .split(/(```[\s\S]*?```)/g)
    .map((segment, index) => {
      if (index % 2 === 1) {
        return segment;
      }
      const lines = segment.split('\n');
      return lines.reduce((acc, line, i) => {
        if (i === 0) {
          return line;
        }
        const previous = lines[i - 1];
        const keepTight = line.trim() === '' || previous.trim() === '' || (isTableRow(line) && isTableRow(previous));
        return acc + (keepTight ? '\n' : '\n\n') + line;
      }, '');
    })
    .join('');
}

const ZERO_UUID = '00000000-0000-0000-0000-000000000000';

// How often a running analysis' status is read. There is no limit on the number of reads: a run
// takes 4 to 16 minutes, and a limit of 50 (about 4 minutes) left the page saying "Investigating"
// for a run that had since finished or failed. The reads only slow down once the run is a long one.
const STATUS_READ_MS = 5000;
const STATUS_READ_SLOW_MS = 15000;
const STATUS_READ_SLOW_AFTER_MS = 5 * 60 * 1000;
// Reads in a row that may get no answer before the page says it cannot read the status.
const UNANSWERED_READS_BEFORE_NOTICE = 3;
// How long a run read as killed is still read, for every tenant: a restart picks a killed run up within minutes, so
// one still killed after this is taken as ended.
const KILLED_READ_MAX_MS = 30 * 60 * 1000;
// What the card says when generateAiRecommendation returns '' (the request got no answer it could read).
const NO_ANSWER_REASON = 'Could not reach the server. Please try again.';

// How an analysis run started, as recorded by llm-server (events.AnalysisTrigger).
const ANALYSIS_TRIGGER_LABELS = {
  automatic: 'Automatic',
  runbook: 'Runbook',
  on_view: 'On view',
  rerun: 'Re-run',
  notification: 'Slack / Teams',
};

// "Re-run by Pat" — the trigger label plus who started it, when a person did.
const triggerText = (trigger, name) => {
  const label = ANALYSIS_TRIGGER_LABELS[trigger];
  if (!label) {
    return '';
  }
  return name ? `${label} by ${name}` : label;
};

class AskAiCard {
  constructor() {
    this.id = 'AskAiCard';
    this.icon = getNubiIconUrl();
    this.text = 'Investigation Analysis';
    this.resolveButton = false;
    this.insightData = [];
    this.renderContent = false;
    this.line = '';
    this.event = {};
    this.onDataUpdate = null;
    this.errorMessage = '';
    this.refreshRenderId = 0;
    this.isRefreshing = false;
  }

  // Method to set data update callback
  setDataUpdateCallback(callback) {
    this.onDataUpdate = callback;
    this.refreshRenderId += 1;
  }

  showCardInsights = async () => {
    let message = '';
    let component = null;

    if (this.aiData?.status?.toLowerCase() === 'completed') {
      this.insightData = this.insightData.filter((insight) => insight.message !== 'Ai Analysis in progress');
    }
    if (this.aiData?.file_details?.files?.[0]?.file_path) {
      let path = this.aiData?.file_details?.files?.[0]?.file_path;

      if (path) {
        if (path.startsWith('/')) {
          path = path.slice(1);
        }
        let paths = path.split('/');
        if (paths.length > 2) {
          path = paths.slice(-2).join('/');
        } else if (paths.length > 1) {
          path = paths.slice(1).join('/');
        }
      }

      let text = path;
      if (this.aiData?.file_details?.files?.[0]?.line_number) {
        text = text + ':' + this.aiData?.file_details?.files?.[0]?.line_number;
      }

      message = this?.aiData?.source_updates?.gitDiff ? `Found issue on file - ${text} ` : `File - ${text} `;

      if (this.aiData?.source_details?.[ANNOTATIONS.WORKLOAD_GIT_REPO]) {
        let githubRepoUrl = this.aiData?.source_details?.[ANNOTATIONS.WORKLOAD_GIT_REPO];
        let githubRepo = githubRepoUrl.replace('https://github.com/', '').split('/');
        // Offer "Raise PR" only when the log-analysis step already generated and
        // stored a fix diff (propose mode) for a mapped source repo. Raising the
        // PR replays that exact, user-reviewed diff — so with no stored diff
        // (config root cause / no fix needed) there is nothing to raise.
        this.resolveButton = !!this.aiData?.source_updates?.gitDiff;
        component = (
          <>
            {text && (
              <div
                style={{
                  display: 'flex',
                  alignItems: 'center',
                  gap: 'var(--ds-space-2)',
                  paddingY: ds.space.mul(0, 5),
                }}
              >
                <Typography fontSize={ds.text.bodyLg}>{message}</Typography>
                <Link
                  target='_blank'
                  href={`https://github.com/search?q=repo%3A${githubRepo[0]}%2F${githubRepo[1]}+${path}&type=code`}
                  style={{
                    textDecoration: 'underline',
                    fontWeight: 'var(--ds-font-weight-medium)',
                    lineHeight: 1.5,
                  }}
                >
                  {text}
                </Link>
              </div>
            )}
          </>
        );
      }
    } else if (this.aiData?.status?.toLowerCase() === 'in_progress') {
      message = 'Ai Analysis in progress';
    } else {
      // if status in_progress, optionally add your logic here
      return;
    }

    // Check for duplicates
    if (!this.insightData.some((insight) => insight.message === message)) {
      this.insightData.push({
        message,
        component,
        severity: 'Info',
      });
    }
  };

  canRenderContent = async (_, event) => {
    this.event = event;
    try {
      this.aiData = await apiKubernetes.generateAiRecommendation(event.cloud_account_id, event.id, 'pod_log_analysis');
      // generateAiRecommendation returns either the recommendation object
      // or the GraphQL/RPC error string from parseHttpResponseBodyMessage.
      // Show an error for the failure object, the string fallback, and the
      // empty/null cases — but stay silent while status is in_progress.
      const isStringError = typeof this.aiData === 'string';
      const isFailedStatus = this.aiData?.status?.toLowerCase() === 'failed';
      const isMissing = !this.aiData;
      if (!this.aiData?.analysis && !this.aiData?.summary && (isStringError || isFailedStatus || isMissing)) {
        const detail = isStringError ? this.aiData || NO_ANSWER_REASON : this.aiData?.status_reason || 'Unknown error';
        this.errorMessage = `Failed to generate investigation- ${detail}`;
      }
      if (this.aiData?.status?.toLowerCase() === 'completed') {
        this.showCardInsights();
        if (this.onDataUpdate && typeof this.onDataUpdate === 'function') {
          this.onDataUpdate(this);
        }
      }
      this.showCardInsights();
      this.renderContent = true;
    } catch (e) {
      console.error('Error:', e);
      this.renderContent = false;
    }
    return this.renderContent;
  };

  // A budget/GraphQL rejection returns the error string instead of a status
  // object; render it via the errorMessage view and stop any in-flight refresh
  // so we don't fake an in-progress run that polls the limit forever.
  showInvestigationError = (res) => {
    this.aiData = res;
    this.errorMessage = `Failed to generate investigation- ${res || NO_ANSWER_REASON}`;
    this.isRefreshing = false;
    // Match the normal refresh cleanup: an errored run offers no fix to resolve,
    // so drop any resolve affordance a prior completed run left on (gitDiff).
    this.resolveButton = false;
    this.refreshRenderId = (this.refreshRenderId || 0) + 1;
    if (this.onDataUpdate && typeof this.onDataUpdate === 'function') {
      this.onDataUpdate(this);
    }
  };

  refreshInvestigation = async () => {
    // Flag a regenerate in flight. The backend keeps the previous summary text
    // while the new run computes (UpsertEventAnalysisInProgress blanks analysis
    // but not summary), so without this flag the refresh is visually invisible —
    // the card keeps showing the old, completed-looking investigation. The
    // render uses it to show a "Regenerating…" banner until the new run lands.
    this.isRefreshing = true;
    try {
      // Kick off a fresh investigation. The server marks every analysis type
      // in_progress and returns the record (status in_progress, but with the
      // previous run's content still attached).
      const res = await apiKubernetes.generateAiRecommendation(this.event.cloud_account_id, this.event.id, 'pod_log_analysis', true);
      // A budget/GraphQL rejection comes back as the error string, not a status
      // object. Show it and stop — otherwise the forced in_progress below mounts
      // a poll that re-hits the limit every 5s and never resolves.
      if (typeof res === 'string') {
        this.showInvestigationError(res);
        return;
      }
      // Force status in_progress locally so the remounted card's poll useEffect
      // skips its `status === 'completed'` early-return and sets up the 5s poll.
      this.aiData = res && typeof res === 'object' ? { ...res, status: 'in_progress' } : { ...(this.aiData || {}), status: 'in_progress' };
      this.errorMessage = '';
      this.resolveButton = false;
      this.showCardInsights();
      // Bump refreshRenderId so the keyed AskAiCard (key includes refreshRenderId)
      // remounts: localAiData re-initialises from this in_progress aiData and the
      // poll loop restarts, polling to completion.
      this.refreshRenderId = (this.refreshRenderId || 0) + 1;
      if (this.onDataUpdate && typeof this.onDataUpdate === 'function') {
        this.onDataUpdate(this);
      }
    } catch (e) {
      this.isRefreshing = false;
      console.error('Error refreshing AI recommendation:', e);
    }
  };

  // The way back from a failed run is to start a new one. Offered on the same terms as the page's
  // "Refresh investigation" button, which does the same thing.
  retryActions = () =>
    (this.isFailed() || this.isError()) && hasWriteAccess(this.event?.cloud_account_id)
      ? [{ id: 'retry-investigation-btn', label: 'Retry', onClick: () => this.refreshInvestigation() }]
      : undefined;

  getHighLightsData = () => {
    return this.insightData;
  };

  getContentComponents = () => {
    return [() => this.renderAskAI()];
  };

  renderAskAI = () => {
    const cardInstance = this;
    const { event } = cardInstance;

    const AskAICardComponent = ({ noPadding = false }) => {
      const [localAiData, setLocalAiData] = useState(cardInstance.aiData);
      const [hasFetchedInitial, setHasFetchedInitial] = useState(!!cardInstance.aiData);
      // Set while status reads are getting no answer, so the page stops repeating the last status.
      const [statusUnreadable, setStatusUnreadable] = useState(false);
      const [, setWaitingConversation] = useState(null);
      const [followUpMessages, setFollowUpMessages] = useState([]);
      const [followUpLoading, setFollowUpLoading] = useState(false);
      const followUpPollRef = useRef(null);
      const { suggestions: followUpQuestions, fetchSuggestions, clearSuggestions } = useConversationSuggestions(event?.cloud_account_id);

      // State for inline follow-up questions (with options or text input)
      const [waitingFollowUpItems, setWaitingFollowUpItems] = useState([]);
      const [followUpSubmitting, setFollowUpSubmitting] = useState(false);
      const [followUpInputs, setFollowUpInputs] = useState({});
      // Which of the Root Cause / Investigation / Log Analysis sections is
      // currently shown. Chip click sets this; falls back to first available
      // section (see effectiveActiveSectionId below).
      const [activeSectionId, setActiveSectionId] = useState(null);
      const [selectedAnalysisVersion, setSelectedAnalysisVersion] = useState('live');
      // The steps behind the analysis, opened from one of its citations.
      const [evidence, setEvidence] = useState({ open: false });
      // Each session's steps as last read for a citation, by session; see openCitation.
      const evidenceStepsRef = useRef({});
      const lastFetchedConvIdRef = useRef(null);
      const isMountedRef = useRef(true);
      // One fetcher for the follow-up poll loop. Holds cursor + merged Maps,
      // so the 3s poll fetches only deltas — and the response payload always
      // contains full TOAST fields for any row that changed.
      const followUpFetcherRef = useRef(null);
      if (!followUpFetcherRef.current) {
        followUpFetcherRef.current = createConversationFetcher();
      }
      // The alert's one conversation: the investigation's steps and questions, the follow-up questions and the
      // remediation turns. Citations read its steps with their own fetcher, so the follow-up poll's cursor is not reset.
      const alertSession = alertSessionOf(event?.fingerprint);
      const evidenceFetchersRef = useRef({});
      // Stable across renders (it reads only a ref), so openCitation and the effects that depend on it don't re-run.
      const evidenceFetcherFor = useCallback((sessionId) => {
        if (!evidenceFetchersRef.current[sessionId]) evidenceFetchersRef.current[sessionId] = createConversationFetcher();
        return evidenceFetchersRef.current[sessionId];
      }, []);
      const nubiChat = useOptionalNubiGlobalChat();
      const playbookSummary = useAlertPlaybookSummary(event?.cloud_account_id, event?.id);
      // The Remediation tab's fixes made from this report's next steps (set by the page): {count, preparing, open}.
      const [remediationLink, setRemediationLink] = useState(cardInstance.remediationLink || null);
      // The tenant's remediation loop is on (set by the page with the link).
      const [remediationLoopOn, setRemediationLoopOn] = useState(Boolean(cardInstance.remediationLoopOn));
      useEffect(() => {
        const onLink = (e) => {
          if (!e?.detail || (e.detail.eventId && e.detail.eventId !== event?.id)) return;
          setRemediationLink(e.detail.link || null);
          setRemediationLoopOn(Boolean(e.detail.loopOn));
        };
        window.addEventListener('nb:remediation-link', onLink);
        return () => window.removeEventListener('nb:remediation-link', onLink);
      }, []);

      useEffect(() => {
        // Set on mount too: Strict Mode mounts, unmounts and mounts again, and the cleanup in
        // between would otherwise leave it false and drop every later response.
        isMountedRef.current = true;
        return () => {
          isMountedRef.current = false;
        };
      }, []);

      useEffect(() => {
        setSelectedAnalysisVersion('live');
      }, [event?.id]);

      const checkWaitingConversation = () => {
        if (!event?.fingerprint || !event?.cloud_account_id) return;
        apiAskNudgebee
          .llmConversationHistoryForInvestigation({
            account_id: event.cloud_account_id,
            session_id: alertSessionOf(event.fingerprint),
            status: 'WAITING',
            source: 'Investigation',
            limit: 1,
            offset: 0,
          })
          .then((res) => {
            const conversations = res?.data?.data?.llm_conversations || [];
            const conv = conversations[0] || null;
            setWaitingConversation(conv);
            if (conv) {
              // Only fetch detail when the waiting conversation changed (avoid repeated getLlmConversation calls). One
              // conversation holds every turn of the alert, so a later wait in it is told apart by its update time.
              const key = `${conv.id}:${conv.updated_at || ''}`;
              if (lastFetchedConvIdRef.current !== key) {
                lastFetchedConvIdRef.current = key;
                fetchWaitingFollowUps(conv);
              }
            } else {
              lastFetchedConvIdRef.current = null;
              setWaitingFollowUpItems([]);
            }
          })
          .catch((error) => {
            console.error('Failed to fetch waiting conversations for investigation:', error);
          });
      };

      const fetchWaitingFollowUps = (conv) => {
        apiAskNudgebee
          .getLlmConversation({
            conversationId: conv.id,
            accountId: event.cloud_account_id,
          })
          .then((detailRes) => {
            const convDetail = detailRes?.data?.data?.llm_conversations?.[0];
            const messages = convDetail?.llm_conversation_messages || [];
            let waitingMsg;
            for (let i = messages.length - 1; i >= 0; i--) {
              if (messages[i].status === 'WAITING') {
                waitingMsg = messages[i];
                break;
              }
            }
            // A remediation approval waiting in the alert's conversation is the Remediation tab's, not a question the
            // investigation is waiting on.
            if (!waitingMsg || !investigationIsAsking(messages)) {
              setWaitingFollowUpItems([]);
              return;
            }

            const items = [];

            // 1. Check for followup-type messages (same pattern as useLLMInvestigationControl)
            //    These are separate messages with message_type === 'followup' that haven't been answered yet
            const followupMsgs = messages.filter((m) => m.message_type === 'followup' && !m.response);
            const followupAgentIds = new Set();
            for (const fMsg of followupMsgs) {
              let msgConfig = {};
              try {
                if (fMsg.message_config) {
                  msgConfig = typeof fMsg.message_config === 'string' ? JSON.parse(fMsg.message_config) : fMsg.message_config;
                }
              } catch {
                // ignore
              }
              followupAgentIds.add(fMsg.parent_agent_id);
              items.push({
                id: fMsg.id,
                agentName: msgConfig.toolName || 'followup-question',
                question: msgConfig.question || fMsg.message,
                followupType: msgConfig.followupType || 'text',
                followupOptions: msgConfig.followupOptions || [],
                status: fMsg.status,
                // Fields needed for aiFollowupResponse (same as KubernetesLLMRequestResponseV2)
                account_id: event.cloud_account_id,
                conversation_id: conv.id,
                message_id: waitingMsg.id,
                agent_id: fMsg.parent_agent_id,
                parent_agent_id: fMsg.parent_agent_id,
              });
            }

            // 2. Check for waiting agents that DON'T already have a followup message
            //    Also skip parent agents whose child agent already has a followup
            const agents = waitingMsg.llm_conversation_agents || [];
            for (const agent of agents) {
              const hasChildWithFollowup = (agent.llm_conversation_tool_calls || []).some(
                (tc) => tc.child_agent_id && followupAgentIds.has(tc.child_agent_id)
              );
              if (agent.status === 'waiting' && agent.response && !followupAgentIds.has(agent.id) && !hasChildWithFollowup) {
                items.push({
                  id: agent.id,
                  agentName: agent.agent_name,
                  question: agent.response,
                  followupType: 'text',
                  followupOptions: [],
                  status: 'WAITING',
                  account_id: event.cloud_account_id,
                  conversation_id: conv.id,
                  message_id: waitingMsg.id,
                  agent_id: agent.id,
                  parent_agent_id: agent.parent_agent_id,
                });
              }
            }

            setWaitingFollowUpItems(items);
          })
          .catch((err) => {
            console.error('Failed to fetch conversation detail for follow-ups:', err);
            setWaitingFollowUpItems([]);
          });
      };

      const handleFollowUpSubmit = useCallback(
        async (responseText, item) => {
          if (followUpSubmitting || !responseText?.trim()) return;
          setFollowUpSubmitting(true);
          try {
            const resolvedParentAgentId = item.parent_agent_id === ZERO_UUID || !item.parent_agent_id ? item.agent_id : item.parent_agent_id;

            const res = await apiAskNudgebee.aiFollowupResponse({
              account_id: item.account_id,
              query: responseText,
              conversation_id: item.conversation_id,
              message_id: item.message_id,
              agent_id: item.agent_id,
              parent_agent_id: resolvedParentAgentId,
            });
            const failure = getGraphqlErrorMessage(res, 'Couldn’t submit your response. Please try again.');
            if (failure) {
              toast.error(failure);
              return;
            }

            // Remove answered item from list
            setWaitingFollowUpItems((prev) => prev.filter((i) => i.id !== item.id));
            setFollowUpInputs((prev) => {
              const updated = { ...prev };
              delete updated[item.id];
              return updated;
            });
            // Reset so next poll re-fetches conversation detail
            lastFetchedConvIdRef.current = null;
            // Re-check after a delay (guard against unmount)
            setTimeout(() => {
              if (isMountedRef.current) checkWaitingConversation();
            }, 3000);
          } catch (err) {
            console.error('Error submitting follow-up response:', err);
          } finally {
            setFollowUpSubmitting(false);
          }
        },
        [followUpSubmitting, event]
      );

      // Check on mount
      useEffect(() => {
        checkWaitingConversation();
      }, []);

      useEffect(() => {
        if (cardInstance.aiData?.status?.toLowerCase() === 'completed') {
          return;
        }

        let cancelled = false;
        let timer = null;
        let unansweredReads = 0;
        let killedSince = null;
        const startedAt = Date.now();
        // Each read is scheduled when the last one returns, so a slow answer never overlaps the next.
        const scheduleNextRead = () => {
          if (cancelled) return;
          timer = setTimeout(readStatus, Date.now() - startedAt < STATUS_READ_SLOW_AFTER_MS ? STATUS_READ_MS : STATUS_READ_SLOW_MS);
        };
        // The run carries on at the server whether or not the page can reach it, so an unanswered
        // read is retried, and after a few the page says the status is unknown instead of
        // repeating the last one it read.
        const countUnansweredRead = () => {
          unansweredReads += 1;
          if (unansweredReads >= UNANSWERED_READS_BEFORE_NOTICE) {
            setStatusUnreadable(true);
          }
        };
        const readStatus = async () => {
          try {
            const res = await apiKubernetes.generateAiRecommendation(event.cloud_account_id, event.id, 'pod_log_analysis');
            if (cancelled) return;
            if (typeof res === 'string' && res) {
              // Budget/GraphQL rejection mid-run: surface the error and stop the
              // poll instead of looping on a response that has no terminal status.
              cardInstance.showInvestigationError(res);
              return;
            }
            if (!res || typeof res !== 'object') {
              // No answer at all (network drop, gateway restart): the API layer returns ''.
              countUnansweredRead();
            } else {
              unansweredReads = 0;
              setStatusUnreadable(false);
              cardInstance.aiData = res;
              setLocalAiData(res);
              if (!hasFetchedInitial) {
                setHasFetchedInitial(true);
              }
              // A finished or failed run ends the poll. With the remediation loop on, a run read as killed can be
              // picked up again by the server (a restart resumes it), and stopping there left the card saying "a new
              // analysis is in progress" over a run that later completed, until the page was reloaded: keep reading.
              // With it off a killed run is final, as before the loop, unless a re-run is under way.
              const status = res?.status?.toLowerCase();
              killedSince = status === 'killed' ? killedSince ?? Date.now() : null;
              const ended =
                ['completed', 'failed'].includes(status) ||
                (status === 'killed' &&
                  (Date.now() - killedSince >= KILLED_READ_MAX_MS || (!rerunUnderWay(res) && !(await remediationLoopFlagOn()))));
              if (cancelled) return;
              if (ended) {
                cardInstance.isRefreshing = false;
                cardInstance.showCardInsights();
                if (cardInstance.onDataUpdate && typeof cardInstance.onDataUpdate === 'function') {
                  cardInstance.onDataUpdate(cardInstance);
                }
                return;
              }
              cardInstance.showCardInsights();
              // Re-check waiting status on each poll cycle
              checkWaitingConversation();
            }
          } catch (e) {
            if (cancelled) return;
            console.error('Error fetching AI recommendation:', e);
            countUnansweredRead();
          }
          scheduleNextRead();
        };
        scheduleNextRead();

        return () => {
          cancelled = true;
          clearTimeout(timer);
        };
      }, [hasFetchedInitial]);

      // A new answer or re-run can add steps the kept copy does not have.
      useEffect(() => {
        evidenceStepsRef.current = {};
      }, [followUpMessages.length, localAiData?.message_id]);

      // Fetch follow-up questions when analysis completes
      useEffect(() => {
        if (localAiData?.status?.toLowerCase() !== 'completed') return;
        if (!localAiData?.conversation_id || !localAiData?.message_id) return;
        if (followUpQuestions.length > 0) return;
        fetchSuggestions(localAiData.conversation_id, localAiData.message_id);
      }, [localAiData?.status, localAiData?.conversation_id, localAiData?.message_id]);

      // Cleanup polling on unmount
      useEffect(() => {
        return () => {
          if (followUpPollRef.current) clearInterval(followUpPollRef.current);
        };
      }, []);

      const handleFollowUpQuestion = useCallback(
        async (questionText) => {
          if (followUpLoading || !questionText) return;

          // Clear any existing polling interval before starting a new one
          if (followUpPollRef.current) {
            clearInterval(followUpPollRef.current);
            followUpPollRef.current = null;
          }

          const sessionId = `event-${event.fingerprint}`;
          setFollowUpLoading(true);
          clearSuggestions();

          // Add the question to the follow-up messages immediately
          setFollowUpMessages((prev) => [...prev, { type: 'question', text: questionText }]);

          try {
            const res = await apiAskNudgebee.aiGenerateInvestigate({
              account_id: event.cloud_account_id,
              query: questionText,
              session_id: sessionId,
            });
            const failure = getGraphqlErrorMessage(res, 'Failed to get a response. Please try again.');
            if (failure) {
              setFollowUpMessages((prev) => [...prev, { type: 'answer', text: failure }]);
              setFollowUpLoading(false);
              return;
            }

            // Reset the fetcher so this submit starts from a clean cursor on
            // the new (account_id, session_id) pair. The fetcher auto-resets
            // on identity change too, but explicit reset is clearer here and
            // prevents leaking state across rapid resubmits to the same id.
            followUpFetcherRef.current.reset();

            // Poll for the response. Each delta returns full TOAST fields for
            // any row that changed — no separate "full re-fetch on terminal"
            // step needed.
            let attempts = 0;
            followUpPollRef.current = setInterval(async () => {
              attempts++;
              try {
                const res = await followUpFetcherRef.current.fetch({
                  accountId: event.cloud_account_id,
                  sessionId,
                });
                const conversation = res?.data?.data?.llm_conversations?.[0];
                const messages = conversation?.llm_conversation_messages || [];
                const isComplete = conversation?.status === 'COMPLETED' || conversation?.status === 'FAILED';

                if (isComplete) {
                  clearInterval(followUpPollRef.current);
                  followUpPollRef.current = null;
                }

                // Find the latest answer message (type !== 'question', after our question)
                const lastMessage = messages[messages.length - 1];

                if (lastMessage && lastMessage.type !== 'question' && lastMessage.text) {
                  setFollowUpMessages((prev) => {
                    // Replace or add the answer for the latest question
                    const updated = [...prev];
                    const lastIdx = updated.length - 1;
                    if (lastIdx >= 0 && updated[lastIdx].type === 'question') {
                      return [...updated, { type: 'answer', text: lastMessage.text, messageId: lastMessage.id }];
                    }
                    // Update existing answer
                    if (lastIdx >= 0 && updated[lastIdx].type === 'answer') {
                      updated[lastIdx] = { type: 'answer', text: lastMessage.text, messageId: lastMessage.id };
                    }
                    return updated;
                  });
                }

                if (isComplete || attempts >= 60) {
                  clearInterval(followUpPollRef.current);
                  followUpPollRef.current = null;
                  setFollowUpLoading(false);
                  // Fetch new suggestions for the latest message
                  if (conversation?.id && lastMessage?.id) {
                    fetchSuggestions(conversation.id, lastMessage.id);
                  }
                }
              } catch (err) {
                console.error('Error polling follow-up response:', err);
                if (attempts >= 60) {
                  clearInterval(followUpPollRef.current);
                  followUpPollRef.current = null;
                  setFollowUpLoading(false);
                }
              }
            }, 3000);
          } catch (err) {
            console.error('Error sending follow-up question:', err);
            setFollowUpMessages((prev) => [...prev, { type: 'answer', text: 'Failed to get a response. Please try again.' }]);
            setFollowUpLoading(false);
          }
        },
        [event, followUpLoading, fetchSuggestions, clearSuggestions]
      );

      // A citation in the analysis or a follow-up answer opens the step it names, in the alert's conversation. Its
      // steps are read once and kept; they are read again only after a new follow-up answer, or when a link names a
      // step the kept copy does not have yet.
      const openCitation = useCallback(
        (href) => {
          const citation = parseCitationHref(href);
          if (!citation || !event?.fingerprint || !event?.cloud_account_id) {
            return false;
          }
          const sessionId = alertSessionOf(event.fingerprint);
          const keptSteps = evidenceStepsRef.current[sessionId];
          const kept = keptSteps && evidenceForCitation(citation, keptSteps, localAiData?.message_id);
          if (kept) {
            setEvidence(kept);
            return true;
          }
          setEvidence({ open: true, loading: true });
          evidenceFetcherFor(sessionId)
            .fetch({ accountId: event.cloud_account_id, sessionId })
            .then((res) => {
              if (!isMountedRef.current) return;
              const conversation = res?.data?.data?.llm_conversations?.[0];
              // A read overtaken by the follow-up poll comes back without the conversation; it is
              // not an empty session, so it is neither shown nor kept.
              if (!conversation) {
                setEvidence({ open: true, tasks: [], note: 'The steps could not be loaded. Close this and try again.' });
                return;
              }
              const steps = {
                conversationId: conversation?.id,
                messages: (conversation?.llm_conversation_messages || []).map((m) => ({
                  id: m.id,
                  tasks: buildDrawerTasks(m.llm_conversation_agents, m),
                })),
              };
              evidenceStepsRef.current = { ...evidenceStepsRef.current, [sessionId]: steps };
              const found = evidenceForCitation(citation, steps, localAiData?.message_id);
              if (found || !citation.rowId) {
                setEvidence(found || evidenceList(steps, localAiData?.message_id, STEP_GONE_NOTE));
                return;
              }
              // The cited step's run is not among the loaded ones: older than what the first load
              // returns, or in a conversation archived since. Read that run by the cited step's id.
              return getConversationRunsByToolCalls({ accountId: event.cloud_account_id, toolCallIds: [citation.rowId] }).then((runRes) => {
                if (!isMountedRef.current) return;
                const runConversation = runRes?.data?.data?.llm_conversations?.[0];
                const runSteps = {
                  conversationId: runConversation?.id,
                  messages: (runConversation?.llm_conversation_messages || []).map((m) => ({
                    id: m.id,
                    tasks: buildDrawerTasks(m.llm_conversation_agents, m),
                  })),
                };
                setEvidence(
                  evidenceForCitation(citation, runSteps, localAiData?.message_id) || evidenceList(steps, localAiData?.message_id, STEP_GONE_NOTE)
                );
              });
            })
            .catch(() => {
              if (isMountedRef.current) setEvidence({ open: true, tasks: [], note: 'The steps could not be loaded. Close this and try again.' });
            });
          return true;
        },
        [event?.fingerprint, event?.cloud_account_id, localAiData?.message_id]
      );

      // A link from outside the app (a Slack post of this analysis) names its step in the URL
      // hash; open it once the analysis has loaded. Once per page visit, not once per mount: the card
      // mounts again on a tab switch or a re-read, and the hash is still in the URL, so a per-mount
      // guard opened the steps drawer again by itself (while a plan was being written, say).
      useEffect(() => {
        if (!localAiData || typeof window === 'undefined') return;
        const hash = window.location.hash;
        if (!parseCitationHref(hash)) return;
        const key = `${window.location.pathname}${window.location.search}${hash}`;
        if (openedHashCitations.has(key)) return;
        if (openCitation(hash)) openedHashCitations.add(key);
      }, [localAiData, openCitation]);

      if (!localAiData) {
        return <ConversationLoader label='Loading the analysis' />;
      }

      const currentGeneratedAt = localAiData?.generated_at ? new Date(localAiData.generated_at).getTime() : null;
      const historicalVersions = (localAiData?.analysis_versions || []).filter((version) => {
        if (!version?.id || !version?.event_id || !version?.generated_at || !version?.data || !localAiData?.event_id) {
          return false;
        }
        const versionGeneratedAt = version.generated_at ? new Date(version.generated_at).getTime() : null;
        return !(
          localAiData?.status?.toLowerCase() === 'completed' &&
          version.event_id === localAiData?.event_id &&
          versionGeneratedAt === currentGeneratedAt
        );
      });
      // How this event's current run started, known from the moment it starts. Empty
      // when the live analysis is reused from another event.
      const liveTriggerLabel = triggerText(localAiData?.trigger, localAiData?.triggered_by_name);
      // The new run's own root cause, written when its investigation step ends; the code fix and the
      // report take minutes more. The status decides, not the text: a read as a run starts still
      // carries the previous run's text.
      const liveRootCauseReady = !!localAiData?.investigation && localAiData?.task_statuses?.investigation?.toUpperCase() === 'COMPLETED';
      const isShowingFallback =
        selectedAnalysisVersion === 'live' &&
        localAiData?.status?.toLowerCase() !== 'completed' &&
        historicalVersions.length > 0 &&
        !liveRootCauseReady;
      // While a new run is in progress, show this alert's own previous result before a related alert's.
      const fallbackVersion = historicalVersions.find((version) => version.event_id === event.id) || historicalVersions[0];
      const effectiveVersionId = isShowingFallback ? fallbackVersion.id : selectedAnalysisVersion;
      const selectedVersion = historicalVersions.find((version) => version.id === effectiveVersionId);
      const displayedAiData = selectedVersion?.data || (selectedVersion ? null : localAiData);
      const isViewingHistory = !!selectedVersion;

      let { analysis, summary, investigation, detailed_response, source_updates, task_statuses, code_analysis_enabled } = displayedAiData || {};

      // While a Refresh Investigation run is in flight, ignore any previous run's
      // content still on the live response (a re-run now gets its own empty rows,
      // but a server on the older in-place behaviour returns the old text) so every
      // section renders the in-progress loader instead of a stale, completed result.
      // The previous run itself is shown through the version fallback above.
      const isRegenerating =
        !isViewingHistory && !liveRootCauseReady && cardInstance.isRefreshing && localAiData?.status?.toLowerCase() === 'in_progress';
      if (isRegenerating) {
        analysis = '';
        summary = '';
        investigation = '';
        detailed_response = '';
      }

      const parsedAnalysis = typeof analysis === 'string' ? safeJSONParse(analysis) : null;
      if (parsedAnalysis) {
        // Only use the inner 'analysis' field — don't fall back to 'summary'
        // since that duplicates the Summary section content.
        analysis = parsedAnalysis.analysis || '';
      }

      const isTerminal = ['completed', 'failed', 'killed'].includes(displayedAiData?.status?.toLowerCase());

      // detailed_response is the report assembled from the investigation + event facts + code
      // findings. Until it lands the finished investigation is the root cause, and before that the
      // initial summary. A run that has ended keeps the two apart: older analyses have no report.
      const rootCauseSoFar = !isTerminal && task_statuses?.investigation?.toUpperCase() === 'COMPLETED' ? investigation : '';
      const summaryContent = detailed_response || rootCauseSoFar || summary;

      // Fold the Investigation section away once the report carries it. While the report is still
      // pending, and on older analyses where it was a separate rewrite, the two differ and both
      // sections stay.
      const investigationIsInReport = reportContainsInvestigation(summaryContent, investigation);

      let sections = [];

      // The step still running while the shown run is live. It is the wait line, and it also sits
      // above a first summary: the summary lands in about half a minute and the report that
      // replaces it takes minutes more, with nothing on the first screen saying so.
      const runningStage = isTerminal || isViewingHistory || statusUnreadable ? '' : describeAnalysisStage(task_statuses);
      // The same for the new run, when an older completed version is shown in its place.
      const liveStage =
        isShowingFallback && localAiData?.status?.toLowerCase() === 'in_progress' ? describeAnalysisStage(localAiData?.task_statuses) : '';
      // The latest run failed, and the reader is looking at the latest (or at the older version
      // shown in its place), not at a version picked from the list.
      const liveFailed = selectedAnalysisVersion === 'live' && localAiData?.status?.toLowerCase() === 'failed';
      // A re-investigation that waits for the alert's conversation (an approval, an answer, a step running) says why.
      const waitingReason = investigationWaitingReason(selectedAnalysisVersion === 'live' ? localAiData : null);
      const fallbackNote = isShowingFallback ? ' Showing the most recent completed version.' : '';
      // The alert's automatic investigation never ran (#37948): too late, or it kept failing.
      const skippedNote = automaticInvestigationSkipped(event?.labels, localAiData);

      const fallbackStatus = (taskStatus, content) => {
        const normalizedStatus = taskStatus?.toUpperCase();
        if (content) return 'COMPLETED';
        if (isTerminal && ['PENDING', 'IN_PROGRESS'].includes(normalizedStatus)) return 'FAILED';
        if (normalizedStatus) return normalizedStatus;
        if (isTerminal) return 'FAILED';
        return 'IN_PROGRESS';
      };

      if (task_statuses) {
        if (task_statuses.summary !== undefined || task_statuses.detailed_response !== undefined || summaryContent) {
          // Show content as soon as anything is available — no spinner once initial summary loads.
          const summaryStatus = summaryContent
            ? 'COMPLETED'
            : fallbackStatus(task_statuses.detailed_response || task_statuses.summary, summaryContent);
          sections.push({
            id: 'summary',
            label: 'Root Cause',
            status: summaryStatus,
            content: summaryContent,
          });
        }
        if (!investigationIsInReport && (task_statuses.investigation !== undefined || investigation)) {
          sections.push({
            id: 'investigation',
            label: 'Investigation',
            status: fallbackStatus(task_statuses.investigation, investigation),
            content: investigation,
          });
        }
        if (task_statuses.log_analysis !== undefined && analysis) {
          sections.push({
            id: 'log_analysis',
            label: 'Log Analysis',
            status: fallbackStatus(task_statuses.log_analysis, analysis),
            content: analysis,
          });
        }
      } else {
        if (summaryContent || !isTerminal) {
          sections.push({
            id: 'summary',
            label: 'Root Cause',
            status: summaryContent ? 'COMPLETED' : isTerminal ? 'FAILED' : 'IN_PROGRESS',
            content: summaryContent,
          });
        }
        if (!investigationIsInReport && (investigation || !isTerminal)) {
          sections.push({
            id: 'investigation',
            label: 'Investigation',
            status: investigation ? 'COMPLETED' : isTerminal ? 'FAILED' : 'IN_PROGRESS',
            content: investigation,
          });
        }
        if (analysis || !isTerminal) {
          sections.push({
            id: 'log_analysis',
            label: 'Log Analysis',
            status: analysis ? 'COMPLETED' : isTerminal ? 'FAILED' : 'IN_PROGRESS',
            content: analysis,
          });
        }
      }

      const cleanContent = (content) => {
        let finalContent = content || '';
        if (finalContent.startsWith('```markdown')) {
          finalContent = finalContent.replace(/^```markdown\s*/, '').replace(/```$/, '');
        }
        finalContent = expandParagraphBreaks(finalContent);
        return DOMPurify.sanitize(finalContent);
      };

      const renderExtras = () => {
        let extrasContent = '';

        if (displayedAiData?.pr_list?.length > 0) {
          displayedAiData.pr_list.forEach((pr) => {
            let component = '';
            if (displayedAiData?.file_details?.files?.length > 0) {
              const filePath = displayedAiData?.file_details?.files[0]?.file_path;
              component = filePath?.split('/')?.[0] ?? '';
            }
            if (displayedAiData?.root_cause_analysis) {
              extrasContent += `\n\n**Root Cause Analysis**\n\n${displayedAiData?.root_cause_analysis}`;
            }
            extrasContent += `\n\n**The issue was introduced by the following PRs:**\n 🔀 **\`PR #${pr.number.toString()} ${pr.state.toUpperCase()}\`**${
              component ? ` \`${component}\`` : ''
            }\n${pr.title}. ([PR #${pr.number}](${pr.url}), @${pr.author})\n`;
          });
        }

        const fileName = displayedAiData?.file_details?.files?.[0]?.file_path?.split('/').pop() || 'code';

        return (
          <Box>
            {extrasContent && (
              <MarkDowns data={DOMPurify.sanitize(extrasContent)} sx={{ width: '100%', padding: noPadding ? '0px' : undefined, maxHeight: 'auto' }} />
            )}

            {code_analysis_enabled !== false && source_updates?.gitDiff && (
              <Box sx={{ marginTop: 'var(--ds-space-4)' }}>
                <SimpleDiffViewer
                  gitDiff={source_updates.gitDiff}
                  fileName={fileName}
                  defaultExpanded={true}
                  title='Proposed Code Changes'
                  showHeader={true}
                />
              </Box>
            )}

            {code_analysis_enabled !== false && source_updates?.explanation && (
              <Box
                sx={{
                  marginTop: 'var(--ds-space-4)',
                  padding: 'var(--ds-space-3) var(--ds-space-4)',
                  backgroundColor: 'var(--ds-blue-100)',
                  borderLeft: '4px solid var(--ds-blue-500)',
                  borderRadius: 'var(--ds-radius-sm)',
                }}
              >
                <Typography
                  sx={{
                    fontSize: 'var(--ds-text-body-lg)',
                    fontWeight: 'var(--ds-font-weight-semibold)',
                    marginBottom: 'var(--ds-space-2)',
                    color: 'var(--ds-blue-700)',
                  }}
                >
                  {source_updates?.gitDiff
                    ? 'Reasoning behind the proposed code changes'
                    : displayedAiData?.file_details?.files?.[0]?.file_path
                    ? 'Code-level root cause identified'
                    : source_updates?.outcome === 'failed'
                    ? "Code check couldn't finish"
                    : 'No Code Changes Required'}
                </Typography>
                <MarkDowns data={source_updates.explanation} sx={{ fontSize: 'var(--ds-text-body)', lineHeight: 1.6 }} />
              </Box>
            )}

            {/* Not on an older version: the PR is raised from the live analysis, not the diff shown. */}
            {code_analysis_enabled !== false &&
              !isViewingHistory &&
              source_updates?.gitDiff &&
              displayedAiData?.source_details?.[ANNOTATIONS.WORKLOAD_GIT_REPO] && (
                /* No gitDiff prop on purpose: the diff is rendered immediately above this button, so
                 repeating it inside the confirmation would show the same patch twice. The
                 remediation row, which has no diff on screen, does pass it. */
                <EventRaisePrPanel
                  data={cardInstance.buildResolveData()}
                  repoUrl={displayedAiData?.source_details?.[ANNOTATIONS.WORKLOAD_GIT_REPO]}
                  filePath={source_updates?.file_path || displayedAiData?.file_details?.files?.[0]?.file_path}
                />
              )}
          </Box>
        );
      };

      return (
        <div style={{ width: '100%' }}>
          {/* Inline follow-up questions with options or text input */}
          {!isRegenerating && !isViewingHistory && waitingFollowUpItems.length > 0 && (
            <Box sx={{ mb: 'var(--ds-space-4)', display: 'flex', flexDirection: 'column', gap: 'var(--ds-space-3)' }}>
              {waitingFollowUpItems.map((item, idx) => {
                const hasOptions = item.followupOptions && item.followupOptions.length > 0;
                return (
                  <Box
                    key={item.id || idx}
                    sx={{
                      padding: 'var(--ds-space-4)',
                      backgroundColor: ds.yellow[100],
                      border: `0.5px solid ${ds.amber[300]}`,
                      borderRadius: 'var(--ds-radius-lg)',
                    }}
                  >
                    <Typography
                      sx={{
                        fontSize: 'var(--ds-text-body-lg)',
                        fontWeight: 'var(--ds-font-weight-semibold)',
                        color: ds.blue[500],
                        mb: 'var(--ds-space-2)',
                      }}
                    >
                      Agent - {item.agentName}
                    </Typography>
                    <Typography sx={{ fontSize: 'var(--ds-text-body)', color: ds.blue[500], mb: 'var(--ds-space-3)' }}>{item.question}</Typography>
                    {item.toolParams && (
                      <Box
                        sx={{
                          mb: 'var(--ds-space-3)',
                          p: 'var(--ds-space-2) var(--ds-space-3)',
                          backgroundColor: 'var(--ds-background-300)',
                          borderRadius: 'var(--ds-radius-md)',
                        }}
                      >
                        <MarkDowns
                          data={typeof item.toolParams === 'object' ? JSON.stringify(item.toolParams) : item.toolParams}
                          sx={{ width: '100%', padding: '0px' }}
                        />
                      </Box>
                    )}

                    {/* Option buttons (single_select / tool_confirmation / multi_select) */}
                    {hasOptions && (
                      <>
                        <Typography
                          sx={{
                            fontSize: 'var(--ds-text-body)',
                            fontWeight: 'var(--ds-font-weight-medium)',
                            color: ds.blue[500],
                            mb: 'var(--ds-space-2)',
                          }}
                        >
                          Options
                        </Typography>
                        <Box sx={{ display: 'flex', gap: 'var(--ds-space-3)', flexWrap: 'wrap' }}>
                          {item.followupOptions.map((option) => (
                            <Box
                              key={option}
                              data-testid={`followup-option-${option}`}
                              onClick={() => !followUpSubmitting && handleFollowUpSubmit(option, item)}
                              sx={{
                                padding: 'var(--ds-space-1) var(--ds-space-4)',
                                border: `1px solid ${ds.blue[500]}`,
                                borderRadius: 'var(--ds-radius-md)',
                                cursor: followUpSubmitting ? 'not-allowed' : 'pointer',
                                opacity: followUpSubmitting ? 0.6 : 1,
                                fontSize: 'var(--ds-text-body)',
                                fontWeight: 'var(--ds-font-weight-medium)',
                                color: ds.blue[500],
                                backgroundColor: 'var(--ds-background-100)',
                                transition: 'all 0.2s ease',
                                '&:hover': {
                                  backgroundColor: followUpSubmitting ? ds.background[100] : ds.blue[200],
                                  borderColor: followUpSubmitting ? ds.blue[500] : ds.blue[500],
                                },
                              }}
                            >
                              {option}
                            </Box>
                          ))}
                        </Box>
                      </>
                    )}

                    {/* Free text input for agents waiting without predefined options */}
                    {!hasOptions && (
                      <Box sx={{ display: 'flex', gap: 'var(--ds-space-2)', alignItems: 'flex-start', mt: 'var(--ds-space-1)' }}>
                        <Box sx={{ flex: 1 }} data-testid={`followup-input-${item.agentName}`}>
                          <Input
                            size='sm'
                            type='textarea'
                            placeholder='Type your response...'
                            value={followUpInputs[item.id] || ''}
                            onChange={(value) => setFollowUpInputs((prev) => ({ ...prev, [item.id]: value }))}
                            disabled={followUpSubmitting}
                            maxRows={3}
                            onKeyDown={(e) => {
                              if (e.key === 'Enter' && !e.shiftKey) {
                                e.preventDefault();
                                handleFollowUpSubmit(followUpInputs[item.id], item);
                              }
                            }}
                          />
                        </Box>
                        <DsButton
                          tone='primary'
                          size='sm'
                          disabled={followUpSubmitting || !followUpInputs[item.id]?.trim()}
                          loading={followUpSubmitting}
                          onClick={() => handleFollowUpSubmit(followUpInputs[item.id], item)}
                          data-testid={`followup-submit-${item.agentName}`}
                        >
                          Submit
                        </DsButton>
                      </Box>
                    )}

                    {followUpSubmitting && (
                      <Box sx={{ mt: 'var(--ds-space-2)', display: 'flex', alignItems: 'center', gap: 'var(--ds-space-2)' }}>
                        <CircularProgress size={14} />
                        <Typography sx={{ fontSize: 'var(--ds-text-small)', color: ds.brand[500] }}>Submitting response...</Typography>
                      </Box>
                    )}
                  </Box>
                );
              })}
            </Box>
          )}

          {(() => {
            // Derive the active section id inline: honor the user's click if
            // that section still exists (e.g. Log Analysis stays selected once
            // it finishes streaming), otherwise fall back to the first one.
            const effectiveActiveSectionId = activeSectionId && sections.some((s) => s.id === activeSectionId) ? activeSectionId : sections[0]?.id;
            return (
              <>
                {skippedNote && (
                  <Box data-testid='investigation-skipped-note'>
                    <Banner tone='info' surface='section' title={skippedNote.title} message={skippedNote.message} />
                  </Box>
                )}
                {liveFailed && (
                  <Banner
                    tone='critical'
                    surface='section'
                    title='The investigation failed'
                    message={`${localAiData?.status_reason || 'No reason was recorded.'}${fallbackNote}`}
                    actions={cardInstance.retryActions()}
                    actionsPlacement='inline'
                  />
                )}
                {waitingReason && !liveFailed && (
                  <Box data-testid='investigation-waiting-reason'>
                    <Banner tone='info' surface='section' title='The investigation is waiting' message={waitingReason} />
                  </Box>
                )}
                {statusUnreadable && (
                  <Banner
                    tone='warning'
                    surface='section'
                    message={`Can't read the investigation's status right now. Still trying.${fallbackNote}`}
                  />
                )}
                {isShowingFallback && !liveFailed && !statusUnreadable && (
                  <Box
                    sx={{
                      padding: 'var(--ds-space-3)',
                      marginBottom: 'var(--ds-space-3)',
                      backgroundColor: 'var(--ds-blue-100)',
                      borderRadius: 'var(--ds-radius-md)',
                    }}
                  >
                    <Typography sx={{ fontSize: 'var(--ds-text-body)', color: 'var(--ds-gray-800)' }}>
                      {/* A waiting run has not started: the banner above says why, so no step is shown as under way. */}
                      {waitingReason
                        ? 'Showing the most recent completed version until the new analysis starts.'
                        : `A new analysis is in progress${liveStage ? ` (${liveStage})` : ''}. Showing the most recent completed version.`}
                    </Typography>
                  </Box>
                )}
                {(sections.length > 0 || historicalVersions.length > 0) && (
                  <Box
                    sx={{
                      display: 'flex',
                      justifyContent: 'space-between',
                      alignItems: 'center',
                      gap: 'var(--ds-space-3)',
                      padding: 'var(--ds-space-2) 0',
                      marginBottom: 'var(--ds-space-4)',
                      borderBottom: '1px solid var(--ds-gray-300)',
                      flexWrap: 'wrap',
                    }}
                  >
                    <Box sx={{ display: 'flex', gap: 'var(--ds-space-2)', flexWrap: 'wrap' }}>
                      {sections.map((sec) => {
                        const isInProgress = sec.status === 'IN_PROGRESS' || sec.status === 'PENDING';
                        return (
                          <Chip
                            key={sec.id}
                            size='sm'
                            variant='filter'
                            selected={sec.id === effectiveActiveSectionId}
                            loading={isInProgress && !statusUnreadable}
                            onClick={() => setActiveSectionId(sec.id)}
                          >
                            {sec.label}
                          </Chip>
                        );
                      })}
                    </Box>
                    {playbookSummary && (
                      // The alert's learned playbook, which this investigation was given or will update (#44035).
                      <DsButton
                        tone='link'
                        size='xs'
                        data-testid='open-alert-playbook-header'
                        onClick={() => window.dispatchEvent(new CustomEvent(OPEN_ALERT_PLAYBOOK, { detail: { eventId: event?.id } }))}
                      >
                        {`Alert playbook · ${playbookSummary.findings} finding${playbookSummary.findings === 1 ? '' : 's'}`}
                      </DsButton>
                    )}
                    {/* The alert's chat holds the investigation's steps only with the remediation loop on (set by the page). */}
                    {nubiChat && event?.fingerprint && alertSession && remediationLoopOn ? (
                      <DsButton
                        tone='link'
                        size='xs'
                        data-testid='view-investigation-steps'
                        onClick={() =>
                          // The alert's conversation, as the Remediation tab opens it: its approvals stay answerable.
                          nubiChat.openWithContext({
                            accountId: event.cloud_account_id,
                            sessionId: alertSession,
                            eventId: event.id,
                          })
                        }
                      >
                        View investigation steps
                      </DsButton>
                    ) : null}
                    {historicalVersions.length === 0 && liveTriggerLabel && (
                      <Typography sx={{ fontSize: 'var(--ds-text-small)', color: 'var(--ds-gray-600)', whiteSpace: 'nowrap' }}>
                        Started: {liveTriggerLabel}
                      </Typography>
                    )}
                    {historicalVersions.length > 0 && (
                      <Box sx={{ display: 'flex', alignItems: 'center', gap: 'var(--ds-space-2)' }}>
                        <Typography sx={{ fontSize: 'var(--ds-text-small)', color: 'var(--ds-gray-600)', whiteSpace: 'nowrap' }}>
                          Analysis version
                        </Typography>
                        <Box sx={{ width: '280px' }}>
                          <Select
                            id='analysis-version-select'
                            value={selectedAnalysisVersion}
                            onChange={setSelectedAnalysisVersion}
                            clearable={false}
                            options={[
                              {
                                value: 'live',
                                label:
                                  localAiData?.status?.toLowerCase() === 'in_progress'
                                    ? `Latest${liveTriggerLabel ? ` · ${liveTriggerLabel}` : ''} · In progress`
                                    : `Latest${liveTriggerLabel ? ` · ${liveTriggerLabel}` : ''}${
                                        localAiData?.generated_at ? ` · ${formatClockCompact(localAiData.generated_at)}` : ''
                                      }`,
                              },
                              ...historicalVersions.map((version) => ({
                                value: version.id,
                                label: `${formatClockCompact(version.generated_at)}${
                                  version.event_id !== event.id
                                    ? ' · Recurring event'
                                    : triggerText(version.trigger, version.triggered_by_name)
                                    ? ` · ${triggerText(version.trigger, version.triggered_by_name)}`
                                    : ''
                                }`,
                              })),
                            ]}
                          />
                        </Box>
                      </Box>
                    )}
                  </Box>
                )}

                {event.id !== displayedAiData?.related_event_id && displayedAiData?.related_event_id && (
                  <Box sx={{ mt: 'var(--ds-space-4)', mb: 'var(--ds-space-2)', display: 'flex', alignItems: 'center', gap: 'var(--ds-space-2)' }}>
                    <Typography sx={{ fontSize: 'var(--ds-text-title)', fontWeight: 'var(--ds-font-weight-semibold)', color: ds.blue[500] }}>
                      Related Event:
                    </Typography>
                    <Link
                      target='_blank'
                      href={`/investigate?id=${encodeURIComponent(displayedAiData.related_event_id)}&accountId=${event?.cloud_account_id}`}
                      style={{
                        fontSize: 'var(--ds-text-body-lg)',
                        color: 'var(--ds-blue-500)',
                        textDecoration: 'underline',
                        fontWeight: 'var(--ds-font-weight-medium)',
                      }}
                    >
                      {displayedAiData.related_event_id.replace(/[^a-zA-Z0-9-]/g, '')}
                    </Link>
                  </Box>
                )}

                {(() => {
                  const activeSection = sections.find((sec) => sec.id === effectiveActiveSectionId);
                  if (!activeSection) return null;
                  return (
                    <Box sx={{ marginTop: 'var(--ds-space-4)' }}>
                      {activeSection.status === 'IN_PROGRESS' || activeSection.status === 'PENDING' ? (
                        !statusUnreadable && <ConversationLoader label={runningStage || 'Analysing the alert'} />
                      ) : activeSection.content && activeSection.content.trim() !== '' ? (
                        <>
                          {runningStage && (
                            <Box sx={{ marginBottom: 'var(--ds-space-3)' }}>
                              <ConversationLoader label={runningStage} />
                            </Box>
                          )}
                          {(() => {
                            const markdownSx = {
                              ...citationChipSx,
                              width: '100%',
                              padding: noPadding ? '0px' : undefined,
                              maxHeight: 'none',
                              overflowY: 'visible',
                            };
                            const content = cleanContent(activeSection.content);
                            const linkText = activeSection.id === 'summary' ? remediationLinkText(remediationLink, getAssistantLabel()) : '';
                            if (!linkText) {
                              return <MarkDowns data={content} sx={markdownSx} onLinkClick={openCitation} />;
                            }
                            // The report's next steps, made runnable in the Remediation tab: one line just above its Next
                            // Steps heading (at the top when the report has none). The report's text is not changed.
                            const linkLine = (
                              <Box sx={{ my: 'var(--ds-space-2)' }} data-testid='investigation-remediation-link'>
                                <DsButton tone='link' size='xs' onClick={() => remediationLink?.open?.()}>
                                  {linkText}
                                </DsButton>
                              </Box>
                            );
                            const parts = splitAtNextSteps(content);
                            return parts ? (
                              <>
                                {parts.before.trim() ? <MarkDowns data={parts.before} sx={markdownSx} onLinkClick={openCitation} /> : null}
                                {linkLine}
                                <MarkDowns data={parts.after} sx={markdownSx} onLinkClick={openCitation} />
                              </>
                            ) : (
                              <>
                                {linkLine}
                                <MarkDowns data={content} sx={markdownSx} onLinkClick={openCitation} />
                              </>
                            );
                          })()}
                        </>
                      ) : (
                        <Box
                          sx={{
                            padding: 'var(--ds-space-4)',
                            backgroundColor: 'var(--ds-background-200)',
                            border: '1px dashed var(--ds-brand-200)',
                            borderRadius: 'var(--ds-radius-lg)',
                            textAlign: 'center',
                          }}
                        >
                          <Typography sx={{ color: 'var(--ds-gray-600)', fontSize: 'var(--ds-text-body-lg)', fontStyle: 'italic' }}>
                            No {activeSection.label.toLowerCase()} content found.
                          </Typography>
                        </Box>
                      )}
                    </Box>
                  );
                })()}
              </>
            );
          })()}

          {!isRegenerating && renderExtras()}

          {/* Follow-up conversation messages */}
          {!isRegenerating && !isViewingHistory && followUpMessages.length > 0 && (
            <Box sx={{ mt: 'var(--ds-space-5)' }}>
              {followUpMessages.map((msg, idx) =>
                msg.type === 'question' ? (
                  <Box
                    key={`fu-q-${idx}`}
                    sx={{
                      mb: 'var(--ds-space-3)',
                      p: 'var(--ds-space-2) var(--ds-space-3)',
                      backgroundColor: ds.gray[100],
                      borderRadius: 'var(--ds-radius-lg)',
                    }}
                  >
                    <Typography sx={{ fontSize: 'var(--ds-text-body)', fontWeight: 'var(--ds-font-weight-medium)', color: ds.brand[500] }}>
                      {msg.text}
                    </Typography>
                  </Box>
                ) : (
                  <Box key={msg.messageId || `fu-a-${idx}`} sx={{ mb: 'var(--ds-space-4)' }}>
                    <MarkDowns
                      data={msg.text}
                      sx={{ ...citationChipSx, width: '100%', padding: '0px', maxHeight: 'none', overflowY: 'visible' }}
                      onLinkClick={openCitation}
                    />
                  </Box>
                )
              )}
              {followUpLoading && <ConversationLoader />}
            </Box>
          )}

          {/* Follow-up Questions */}
          {!isViewingHistory && !followUpLoading && followUpQuestions.length > 0 && localAiData?.status?.toLowerCase() === 'completed' && (
            <Box sx={{ mt: 'var(--ds-space-5)', mb: 'var(--ds-space-2)' }}>
              <Typography
                sx={{
                  fontSize: 'var(--ds-text-body-lg)',
                  color: ds.brand[500],
                  fontWeight: 'var(--ds-font-weight-medium)',
                  mb: 'var(--ds-space-2)',
                }}
              >
                Related Questions
              </Typography>
              <Box sx={{ display: 'flex', flexDirection: 'column' }}>
                {followUpQuestions.map((suggestion, idx) => {
                  const suggestionText = typeof suggestion === 'string' ? suggestion : suggestion?.message || '';
                  if (!suggestionText) return null;
                  return (
                    <Box
                      key={suggestion.id || idx}
                      data-testid={`follow-up-question-${idx}`}
                      sx={{
                        width: '100%',
                        p: 'var(--ds-space-2) 0px',
                        borderBottom: `0.5px solid ${ds.brand[150]}`,
                        cursor: 'pointer',
                        display: 'flex',
                        alignItems: 'center',
                        justifyContent: 'space-between',
                        transition: 'all 0.3s ease',
                        animation: `fadeIn 0.6s ease ${idx * 0.15}s both`,
                        '@keyframes fadeIn': {
                          '0%': { opacity: 0, transform: 'translateY(4px)' },
                          '100%': { opacity: 1, transform: 'translateY(0)' },
                        },
                        '&:hover': {
                          backgroundColor: ds.background[200],
                        },
                      }}
                      onClick={() => handleFollowUpQuestion(suggestionText)}
                    >
                      <Typography sx={{ fontSize: 'var(--ds-text-body)', color: ds.brand[500] }}>{suggestionText}</Typography>
                      <FiArrowRight size={16} color={ds.brand[500]} style={{ marginLeft: 'auto', flexShrink: 0 }} />
                    </Box>
                  );
                })}
              </Box>
            </Box>
          )}
          <EvidenceDrawer
            open={Boolean(evidence.open)}
            loading={evidence.loading}
            tasks={evidence.tasks}
            activeTask={evidence.task}
            note={evidence.note}
            accountId={event?.cloud_account_id}
            conversationId={evidence.conversationId}
            onClose={() => setEvidence({ open: false })}
            onSelectTask={(task) => setEvidence((prev) => ({ ...prev, task }))}
          />
        </div>
      );
    };

    return (
      <>
        {cardInstance.errorMessage ? (
          <Banner
            tone='critical'
            surface='section'
            message={cardInstance.errorMessage}
            actions={cardInstance.retryActions()}
            actionsPlacement='inline'
          />
        ) : (
          <AskAICardComponent noPadding={true} />
        )}
      </>
    );
  };

  // buildResolveData resolves the event's workload identity and packs the
  // request payload the Raise-PR apply path expects (shared by the inline
  // EventRaisePrPanel and the legacy ResolveComponent modal).
  buildResolveData = () => {
    let namespace = this.event?.subject_namespace,
      workload,
      workloadType,
      container = '';

    if (this.event.subject_type === 'pod') {
      let serviceKeys = this.event.service_key?.split('/') || [];
      workload = serviceKeys[2];
      workloadType = serviceKeys[1];
    }

    if (!workload) {
      for (let e of this.event.evidences || []) {
        if (e.type === 'json') {
          // e.data may arrive already parsed (object) or as a JSON string; guard
          // both, and never let a malformed evidence blob crash the resolve form.
          let jsonData;
          try {
            jsonData = typeof e.data === 'string' ? JSON.parse(e.data) : e.data;
          } catch {
            continue;
          }
          if (jsonData?.name === 'noisy_neighbours') {
            for (let n of jsonData.data.neighbours) {
              if (n.pod_name === this.event.subject_name && n.namespace === this.event.subject_namespace) {
                let kind = n.kind?.[0];
                if (kind) {
                  workload = kind.name;
                  workloadType = kind.kind;
                }
                break;
              }
            }
          }
        }
      }
    }

    if (!workload || workloadType === 'ReplicaSet') {
      let workloadSplit = this.event.subject_name?.split('-');
      workload = workloadSplit.slice(0, workloadSplit.length - 2).join('-');
      workloadType = 'Deployment';
    }

    return {
      id: this.event.id,
      accountId: this.event?.cloud_account_id,
      card_id: this.id,
      container_name: container,
      cloud_resourse: {
        meta: {
          namespace: namespace,
          controller: workload,
          controllerKind: workloadType,
          container: container,
          name: this.event.subject_name,
        },
      },
      aiData: this.aiData,
    };
  };

  ResolveComponent = (props) => {
    const data = this.buildResolveData();
    return (
      <KubernetesRightSizingUpdateForm
        open={props.open}
        onClose={props.onCloseComponent}
        onSuccess={props.onCloseComponent}
        onFailure={props.onCloseComponent}
        data={data}
        updateResourceType={'raise-pr'}
        recommendationSource='event'
        title={`Raise PR`}
      />
    );
  };

  getResolveComponent = () => {
    return this.ResolveComponent;
  };

  isCompleted = () => {
    return this.aiData?.status?.toLowerCase() === 'completed';
  };

  // One read of the analysis status, for the page while the card is not on screen (the card reads it only while
  // mounted; the Remediation tab follows it). Updates the card as its own read does, and returns the read.
  readStatusOnce = async () => {
    if (!this.event?.id) return null;
    const res = await apiKubernetes.generateAiRecommendation(this.event.cloud_account_id, this.event.id, 'pod_log_analysis');
    if (!res || typeof res !== 'object') return null;
    this.aiData = res;
    if (['completed', 'failed'].includes(String(res.status || '').toLowerCase())) {
      this.isRefreshing = false;
      this.showCardInsights();
      if (this.onDataUpdate && typeof this.onDataUpdate === 'function') this.onDataUpdate(this);
    }
    return res;
  };

  isFailed = () => {
    return this.aiData?.status?.toLowerCase() === 'failed';
  };

  // A budget/GraphQL rejection (budget exceeded, llm-server down, …) comes back
  // from generateAiRecommendation as the error string — even an empty one when
  // the error carries no parseable message — not a status='failed' object, so
  // isFailed() can't see it. A valid object or the demo-account null never hits
  // this, so refresh stays correctly gated for those.
  isError = () => {
    return typeof this.aiData === 'string';
  };
}

export default AskAiCard;
