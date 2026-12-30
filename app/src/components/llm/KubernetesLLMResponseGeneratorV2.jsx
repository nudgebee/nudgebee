import { useOptimisticQueue } from '@hooks/useOptimisticQueue';
import { ArrowRightYellowIcon, ChatRoundedIcon, ListIcon, SaveIconOutlinelight, SaveIconOutlineselect, ShareIconBlue, UsersIcon } from '@assets';
import { useTenantBranding, getNubiIconUrl } from '@hooks/useTenantBranding';
import { useBrowserNotification } from '@hooks/useBrowserNotification';
import NotifyBanner from '@shared/NotifyBanner';
import Text from '@shared/format/Text';
import ClusterDropDown from '@shared/navigation/ClusterDropDown';
import ConversationLoader from '@shared/ConversationLoader';
import { LiveStatusLoader } from './common/liveStatus';
import Tooltip from '@ui/Tooltip';
import InfoOutlinedIcon from '@mui/icons-material/InfoOutlined';
import { Skeleton } from '@ui/Skeleton';
import AskNudgebeeLayout from '@shared/layout/AskNudgebeeLayoutV2';
import { MAIN_RAIL_WIDTH, NUBI_SUBNAV_WIDTH, CONVERSATION_LIST_WIDTH_PX } from '@shared/layout/railWidths';
import { Button } from '@ui/Button';
import { toast as snackbar } from '@ui/Toast';
import { useData } from '@context/DataContext';
import { useOptionalNubiGlobalChat } from '@context/NubiGlobalChatContext';
import { useAgentConfiguration } from '@hooks/useAgentConfiguration';
import { useClusterInsights } from '@hooks/useClusterInsights';
import { useConversationManager } from '@hooks/useConversationManager';
import { useConversationSuggestions } from '@hooks/useConversationSuggestions';
import { useLLMInvestigationControl } from '@hooks/useLLMInvestigationControl';
import { useTokenUsage } from '@hooks/useTokenUsage';
import { useFollowLatest } from '@hooks/useFollowLatest';
import { getUserSession, hasReadAccess, hasPermission, hasGrantOnAccount, canRunAI, hasFeatureAccess } from '@lib/auth';
import { applyFiltersOnRouter } from '@lib/router';
import { Avatar, Box, CircularProgress, Typography } from '@mui/material';
import { Divider } from '@ui/Divider';
import { Card } from '@ui/Card';
import { useRouter } from 'next/router';
import PropTypes from 'prop-types';
import { useEffect, useLayoutEffect, useRef, useReducer, useMemo, useCallback, useState } from 'react';
import { ds } from '@utils/colors';
import AutoSuggestTextarea from '@components/k8s/common/TextAreaV2';
import { SummaryBlock } from '@components/k8s/KubernetesClusterSummary';
import { isFailedCachedConversation } from '@api1/ask-nudgebee';
import { isCompleteWorkflowDefinition } from './utils/isCompleteWorkflowDefinition';
import { isConversationActivelyExecuting } from './utils/conversationStatus';
import { readNubiConversationPointer, writeNubiConversationPointer, clearNubiConversationPointer } from './utils/nubiConversationPointer';
import { isPendingCrossAccountOpen } from './utils/crossAccountOpen';
import ConversationShimmer from './common/ConversationShimmer';
import { ConversationTokenUsage } from './common/TokenUsageDisplay';
import ConversationList from './ConversationListV2';
import ConversationListDrawer from './ConversationListDrawer';
import DynamicGreeting from './DynamicGreeting';
import NubiWelcome from './NubiWelcome';
import JumpToLatestPill from './common/JumpToLatestPill';
import QuestionNavigator from './common/QuestionNavigator';
import FollowupSheet from './common/FollowupSheet';
import MessageStream from './MessageStream';
import TroubleshootList from './TroubleshootList';
import SetupProgressBanner from '@components/onboarding/SetupProgressBanner';
import SafeIcon from '@shared/icons/SafeIcon';
import { useQueuedMessages } from '@hooks/useQueuedMessages';
import QueuedMessagesBanner from './common/QueuedMessagesBanner';
import { Callout } from '@ui/Callout';

// --- Component-level state reducer ---

function componentReducer(state, action) {
  switch (action.type) {
    case 'SET_FIELD':
      return {
        ...state,
        [action.field]: typeof action.payload === 'function' ? action.payload(state[action.field]) : action.payload,
      };
    case 'NEW_CHAT':
      return {
        ...state,
        selectedSessionId: '',
        selectedConversationId: '',
        generateQuestionText: '',
        collapsedObj: {},
        showFullText: {},
        isTokenDataFetched: false,
        isFetchingTokenData: false,
      };
    case 'SELECT_CONVERSATION':
      return {
        ...state,
        selectedSessionId: action.sessionId,
        selectedConversationId: '',
        collapsedObj: {},
        showFullText: {},
        isTokenDataFetched: false,
        isFetchingTokenData: false,
      };
    case 'CLEAR_CONVERSATION':
      // Both session and conversation IDs cleared (e.g. browser back to root)
      return {
        ...state,
        selectedSessionId: '',
        selectedConversationId: '',
        collapsedObj: {},
        showFullText: {},
      };
    default:
      return state;
  }
}

// How long a conversation's usage snapshot is trusted before the next hover
// re-reads it. Bounds the extra traffic (at most one refetch per conversation
// per window) while still picking up rows written after the run settled.
const TOKEN_USAGE_TTL_MS = 30_000;

// The event-investigation pipeline (llm-server `api/event_analyzer.go`) runs its
// phases — summary, root cause, log analysis, synthesis — as SEPARATE turns on a
// single `event-<fingerprint>` conversation. Between phases the conversation row
// legitimately reads COMPLETED for a stretch before the next phase flips it back
// to IN_PROGRESS, so the normal poll (which stops on the first terminal status)
// leaves a follow-up drawer opened mid-investigation frozen on phase 1 until it
// is closed and reopened. The final synthesis turn is worse still: it writes a
// message straight to COMPLETED and never flips the conversation status at all,
// so there is no status transition to observe — only new message content.
//
// While such a drawer stays open on an investigation session we have seen
// running, keep re-polling across a terminal status. The window is re-armed both
// on a status flip back to non-terminal AND on any new message arriving, so it
// tracks real pipeline activity rather than a fixed span from one phase edge; it
// finally lapses this long after the last new content. Generous because a phase
// can be re-dispatched via MQ rather than chained in-process.
const INVESTIGATION_PHASE_GAP_GRACE_MS = 120_000;
const INVESTIGATION_TERMINAL_STATUSES = ['COMPLETED', 'FAILED', 'KILLED', 'TERMINATED'];

const getInitials = (name) => {
  if (!name?.trim()) {
    return '?';
  }
  const parts = name.trim().split(/\s+/);
  const first = parts[0].charAt(0).toUpperCase();
  const last = parts.length > 1 ? parts[parts.length - 1].charAt(0).toUpperCase() : '';
  return first + last;
};

const NOOP = () => {};

// The full page's fixed header and composer start past the app rail plus Nubi's sub-nav.
const NUBI_NAV_WIDTH_PX = MAIN_RAIL_WIDTH + NUBI_SUBNAV_WIDTH;

const KubernetesLLMResponseGenerator = ({
  accountId,
  query = '',
  // A message the opener prepared for the person to review and send (not sent on its own).
  draft = '',
  queryPrefix = '',
  querySuffix = '',
  popup = false,
  source = 'ask_nudgbee_chat',
  categorySource = '',
  sessionId = '',
  conversationId = '',
  // Scopes a new investigation turn to an event, so a triggered automation
  // gets tagged back to it (see useLLMInvestigationControl).
  eventId = '',
  apiMode = 'investigate', // 'investigate' | 'workflow'
  workflowId = '',
  workflowDefinition = null,
  onWorkflowGenerated = undefined, // callback(workflowJson) when workflow build completes
  onConversationComplete = undefined, // callback(sessionId) on every terminal turn in workflow mode (fires even when the assistant mutated the workflow server-side without echoing JSON)
  newChatSignal = undefined,
  historySignal = undefined,
  historyButtonRef = undefined,
  drawerIsOpen = true,
  // Owns the shared localStorage "last opened conversation" pointer — global drawer only.
  persistLastSession = true,
  // callback(sessionId) whenever the conversation on screen changes — lets the
  // global drawer point "Open full page" at the current chat without reading cache.
  onActiveSessionChange = undefined,
}) => {
  const router = useRouter();
  const { assistantName, baseTitle } = useTenantBranding();
  const nubiGlobalChat = useOptionalNubiGlobalChat();
  const reportWipActivity = nubiGlobalChat?.reportWipActivity ?? NOOP;

  const previousAccountIdRef = useRef(accountId);
  // Set when the chat list opens a conversation from another account; consumed by the
  // account-switch effect so that navigation keeps its session instead of resetting.
  const pendingCrossAccountOpenRef = useRef(null);
  // Separate refs for separate IDs
  const previousSessionIdRef = useRef(router.query.session_id);
  const previousConversationIdRef = useRef(router.query.conversation_id);
  const previousConversationStatusRef = useRef('');

  const textareaRef = useRef(null);
  const bottomRef = useRef(null);
  const scrollContainerRef = useRef(null);
  const followingLatestRef = useFollowLatest(scrollContainerRef);
  const processedSessionIds = useRef(new Set());
  const prevSessionConvIdRef = useRef({ sessionId, conversationId });
  const isAlertOpen = useRef(false);
  const currentSessionRef = useRef('');
  // When the current conversation's usage snapshot was last read (0 = never).
  // Only consulted once isTokenDataFetched is true, i.e. after a fetch for THIS
  // conversation, so a switch never has to reset it.
  const tokenUsageFetchedAtRef = useRef(0);

  // Clear processed IDs only when session/conversation actually changes.
  // Comparing against a ref (instead of clearing on every effect setup) avoids
  // wiping the dedup set during React StrictMode's simulated remount, which
  // would otherwise let runAutoCheck fire handleGenerateInvestigation twice
  // and produce duplicate optimistic question messages.
  useEffect(() => {
    if (prevSessionConvIdRef.current.sessionId !== sessionId || prevSessionConvIdRef.current.conversationId !== conversationId) {
      processedSessionIds.current.clear();
      prevSessionConvIdRef.current = { sessionId, conversationId };
    }
  }, [sessionId, conversationId]);

  const { selectedCluster, setSelectedCluster, allCluster } = useData();

  const [uiState, uiDispatch] = useReducer(componentReducer, null, () => {
    let restoredSessionId = router.query.session_id || sessionId || '';
    if (popup && persistLastSession && !restoredSessionId) {
      const stored = readNubiConversationPointer(accountId);
      if (stored) {
        restoredSessionId = stored;
      }
    }

    return {
      generateQuestionText: queryPrefix || '',
      isConversationListVisible: false,
      collapsedObj: {},
      // Per-question "Show more / Show less" expand state, keyed by message index —
      // mirrors collapsedObj so each question bubble owns its own toggle (issue #35751).
      showFullText: {},
      // Distinct State for Session ID and Conversation ID
      selectedSessionId: restoredSessionId,
      selectedConversationId: router.query.conversation_id || conversationId || '',
      isTokenDataFetched: false,
      isFetchingTokenData: false,
    };
  });

  // Auto-open conversation list when navigating with ?status=WAITING
  useEffect(() => {
    if (!router.isReady) {
      return;
    }
    if (router.query.status === 'WAITING') {
      uiDispatch({ type: 'SET_FIELD', field: 'isConversationListVisible', payload: true });
    }
  }, [router.isReady, router.query.status]);

  const {
    generateQuestionText,
    isConversationListVisible,
    collapsedObj,
    showFullText,
    selectedSessionId,
    selectedConversationId,
    isTokenDataFetched,
    isFetchingTokenData,
  } = uiState;

  // Stable field setters
  const setGenerateQuestionText = useCallback((payload) => uiDispatch({ type: 'SET_FIELD', field: 'generateQuestionText', payload }), []);
  const setIsConversationListVisible = useCallback((payload) => uiDispatch({ type: 'SET_FIELD', field: 'isConversationListVisible', payload }), []);
  const setCollapsedObj = useCallback((payload) => uiDispatch({ type: 'SET_FIELD', field: 'collapsedObj', payload }), []);
  const setShowFullText = useCallback((payload) => uiDispatch({ type: 'SET_FIELD', field: 'showFullText', payload }), []);
  const setSelectedSessionId = useCallback((payload) => uiDispatch({ type: 'SET_FIELD', field: 'selectedSessionId', payload }), []);
  const setSelectedConversationId = useCallback((payload) => uiDispatch({ type: 'SET_FIELD', field: 'selectedConversationId', payload }), []);
  const setIsTokenDataFetched = useCallback((payload) => uiDispatch({ type: 'SET_FIELD', field: 'isTokenDataFetched', payload }), []);
  const setIsFetchingTokenData = useCallback((payload) => uiDispatch({ type: 'SET_FIELD', field: 'isFetchingTokenData', payload }), []);

  // Must stay below the uiState destructure and the setters above: a dependency
  // array is evaluated during render, so listing them any earlier is a TDZ throw.
  useEffect(() => {
    if (!popup || !persistLastSession || !drawerIsOpen) {
      return;
    }

    if (!selectedSessionId) {
      const stored = readNubiConversationPointer(accountId);
      if (stored) {
        setSelectedSessionId(stored);
      }
    }
  }, [popup, persistLastSession, drawerIsOpen, selectedSessionId, setSelectedSessionId, accountId]);

  // Report the conversation on screen upward. Deliberately NOT persisted here:
  // merely opening the drawer onto a conversation (investigate "Ask a follow up")
  // must not overwrite the cached "last opened" pointer — only genuine engagement
  // (send / history-pick, below) does. "Open full page" uses this live value.
  useEffect(() => {
    onActiveSessionChange?.(selectedSessionId);
  }, [selectedSessionId, onActiveSessionChange]);

  const isNewChat = useMemo(() => !selectedSessionId && !selectedConversationId, [selectedSessionId, selectedConversationId]);
  const { troubleShootData, optimizationData } = useClusterInsights(accountId);
  const {
    rawConversations,
    likedConversations,
    selectedConversation,
    activeFilter,
    savingStates,
    handleLike,
    setLikedConversations,
    setRawConversations,
    setSelectedConversation,
  } = useConversationManager();
  const { enabledAgents, loadingAgents, allSkills } = useAgentConfiguration(accountId);
  const { tokenUsageData, messageTokenData, fetchTokenUsage, resetTokenMetrics, getAgentTokenDataForMessage, getReasoningForTool } =
    useTokenUsage(accountId);
  const { suggestions: conversationSuggestions, fetchSuggestions, clearSuggestions } = useConversationSuggestions(accountId);
  const {
    allowStop,
    setAllowStop,
    stopInvestigation,
    startInvestigation,
    currentlyProcessingQuestion,
    setCurrentlyProcessingQuestion,
    resetInvestigationState,
    fetchConversation,
    hasEarlierRuns,
    isLoadingEarlierRuns,
    loadEarlierRuns,
    isLoading: isConversationLoading,
    messages,
    setMessages,
    queuedMessages: serverQueuedMessages,
    queueInvestigationMessage,
    queueSupport = { enabled: false, maxMessages: 5 },
    needsConversationRefresh,
    conversationStatus,
    setConversationStatus,
    conversationTitle,
    conversationIdAtDb,
    rawConversation,
    checkConversationExists,
    availableCredentials,
    availableModels,
    defaultModel,
    selectedModel,
    setSelectedModel,
    selectedTierModels,
    setSelectedTierModels,
    selectedConfig,
    setSelectedConfig,
    clearModelConfig,
    extraRequestConfig,
    setExtraRequestConfig,
    imageSupport,
    modelsLoaded,
  } = useLLMInvestigationControl(accountId, eventId);
  // While a model call waits on a retry or a summary, the thinking indicator shows why.
  const runningLiveStatus = useMemo(() => {
    if (!Array.isArray(messages)) {
      return undefined;
    }
    for (let i = messages.length - 1; i >= 0; i--) {
      if (messages[i]?.type === 'question') {
        return messages[i].liveStatus;
      }
    }
    return undefined;
  }, [messages]);

  const isConversationInProgress = useMemo(
    () => conversationStatus === 'IN_PROGRESS' || !!currentlyProcessingQuestion,
    [conversationStatus, currentlyProcessingQuestion]
  );

  const isChatScreen = useMemo(
    () => Boolean(router.query.session_id || router.query.conversation_id || currentlyProcessingQuestion),
    [router.query.session_id, router.query.conversation_id, currentlyProcessingQuestion]
  );

  // The pre-chat landing view: no session/conversation picked yet and nothing is running.
  const isEmptyLandingScreen = !popup && selectedSessionId === '' && selectedConversationId === '' && !currentlyProcessingQuestion;

  const navigatorQuestions = useMemo(
    () =>
      messages
        .map((m, index) => ({ m, index }))
        .filter(({ m }) => (m.tool ?? m.type) === 'question')
        .map(({ m, index }) => ({ id: `task-card-${index}`, text: (m.text || '').trim() })),
    [messages]
  );

  // Conversation-wide total for the header's hover metrics — sums each
  // response's already-loaded followup_wait_seconds, no extra fetch needed.
  const followupWaitSeconds = useMemo(
    () => messages.filter((m) => (m.tool ?? m.type) === 'response').reduce((sum, m) => sum + (m.followup_wait_seconds || 0), 0),
    [messages]
  );

  // Backend holds the parent conversationMessage in WAITING between a followup answer
  // POST and the next agent tick — `isConversationInProgress` (IN_PROGRESS-only) goes
  // false in that window, so anything that means "is the system working right now?"
  // (loader, run-end UI gating) must use `isSystemBusy` instead.
  const TERMINAL_FOLLOWUP_STATUSES = ['COMPLETED', 'TERMINATED', 'KILLED', 'FAILED'];
  const isSystemBusy = useMemo(
    () =>
      !!currentlyProcessingQuestion ||
      (conversationStatus !== '' && conversationStatus !== 'NOT_FOUND' && !TERMINAL_FOLLOWUP_STATUSES.includes(conversationStatus)),
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [conversationStatus, currentlyProcessingQuestion]
  );

  const [optimisticFollowupAnswer, setOptimisticFollowupAnswer] = useState(null);

  // ── Investigation follow-up drawer: bridge the gaps between pipeline phases ──
  // See INVESTIGATION_PHASE_GAP_GRACE_MS. Only a `event-<fingerprint>` session
  // opened in the drawer needs this; every other chat is a single conversation
  // that ends when it ends.
  const isInvestigationFollowupSession = useMemo(
    () => popup && !selectedConversationId && selectedSessionId.startsWith('event-'),
    [popup, selectedConversationId, selectedSessionId]
  );

  // Latch: has this investigation been observed running while the drawer was
  // open? Guards against re-polling an investigation that already finished and
  // that the user merely reopened to read. Reset whenever the session changes so
  // a stale latch from a previous event's drawer doesn't carry over.
  const sawInvestigationActiveRef = useRef(false);
  const investigationLatchSessionRef = useRef('');
  const investigationPhaseWatchDeadlineRef = useRef(0);
  const lastInvestigationMsgCountRef = useRef(0);
  useEffect(() => {
    if (!isInvestigationFollowupSession) {
      sawInvestigationActiveRef.current = false;
      investigationLatchSessionRef.current = '';
      investigationPhaseWatchDeadlineRef.current = 0;
      lastInvestigationMsgCountRef.current = 0;
      return;
    }
    if (investigationLatchSessionRef.current !== selectedSessionId) {
      investigationLatchSessionRef.current = selectedSessionId;
      sawInvestigationActiveRef.current = false;
      investigationPhaseWatchDeadlineRef.current = 0;
      lastInvestigationMsgCountRef.current = messages.length;
    }
    if (isConversationActivelyExecuting(conversationStatus) || conversationStatus === 'WAITING' || currentlyProcessingQuestion) {
      sawInvestigationActiveRef.current = true;
    }
    // A later phase's turn — the synthesis turn especially, which writes straight
    // to COMPLETED and never flips the conversation status — surfaces only as new
    // message content. Treat that as fresh activity so the bridge keeps polling
    // past it, and only lets the window lapse once the pipeline goes quiet.
    if (messages.length > lastInvestigationMsgCountRef.current) {
      lastInvestigationMsgCountRef.current = messages.length;
      if (sawInvestigationActiveRef.current) {
        investigationPhaseWatchDeadlineRef.current = Date.now() + INVESTIGATION_PHASE_GAP_GRACE_MS;
      }
    }
  }, [isInvestigationFollowupSession, selectedSessionId, conversationStatus, currentlyProcessingQuestion, messages.length]);

  // Keep re-polling the session across a phase's terminal status until the next
  // phase turn appears (status flips off-terminal and the main poll effect
  // re-arms itself, or a new message lands) or the grace window elapses with no
  // new turn.
  useEffect(() => {
    if (!isInvestigationFollowupSession || !drawerIsOpen || !sawInvestigationActiveRef.current) {
      return;
    }
    if (!INVESTIGATION_TERMINAL_STATUSES.includes(conversationStatus)) {
      // Mid-phase: the main poll owns the loop — just keep the window fresh for
      // the next between-phase gap.
      investigationPhaseWatchDeadlineRef.current = Date.now() + INVESTIGATION_PHASE_GAP_GRACE_MS;
      return;
    }
    if (investigationPhaseWatchDeadlineRef.current === 0 || Date.now() >= investigationPhaseWatchDeadlineRef.current) {
      // No window armed (0 = sentinel), or it elapsed with no new turn — the
      // investigation is done; nothing to bridge.
      return;
    }
    const id = setInterval(() => {
      if (Date.now() >= investigationPhaseWatchDeadlineRef.current) {
        clearInterval(id);
        return;
      }
      fetchConversation(selectedSessionId, '', 'poll', false);
    }, 5000);
    return () => clearInterval(id);
    // messages.length: re-evaluate when content lands so a re-armed window can
    // restart a loop that had already stopped at the previous deadline.
  }, [isInvestigationFollowupSession, drawerIsOpen, conversationStatus, selectedSessionId, fetchConversation, messages.length]);

  // Derive the latest follow-up that's waiting for the user — this is what the bottom-anchored
  // FollowupSheet renders. The followup message itself is saved as IN_PROGRESS while it sits
  // waiting on the user; only COMPLETED/TERMINATED/KILLED/FAILED are terminal and disqualify
  // it from being the active prompt. Falls back to nothing when none qualify.
  const activeWaitingFollowup = useMemo(() => {
    for (let i = messages.length - 1; i >= 0; i--) {
      const m = messages[i];
      const type = m?.tool ?? m?.type;
      if (type !== 'followup-question') {
        continue;
      }
      const status = m?.response?.status;
      if (!TERMINAL_FOLLOWUP_STATUSES.includes(status)) {
        return m;
      }
    }
    return null;
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [messages]);

  // Anchor for the "still working" loader's elapsed-time stopwatch — the latest
  // question's created_at (the same timestamp the "Xm ago" label next to the question
  // renders from). A per-task-row `response_status === 'in_progress'` anchor was tried
  // first, but that status is transient — by the time a poll response reaches the
  // client the row has often already flipped to 'success', so there's no reliable
  // window where it reads 'in_progress'. The question's created_at has no such race:
  // it exists the instant the question is submitted and doesn't change for the rest
  // of that turn, so the stopwatch survives a page refresh with real elapsed time
  // instead of resetting to 0:00.
  const activeQuestionStartedAt = useMemo(() => {
    for (let i = messages.length - 1; i >= 0; i--) {
      const m = messages[i];
      const type = m?.tool ?? m?.type;
      if (type === 'question' && m?.created_at) {
        return m.created_at;
      }
    }
    return null;
  }, [messages]);

  const activeFollowupKey = activeWaitingFollowup
    ? `${activeWaitingFollowup.response?.message_id || ''}:${activeWaitingFollowup.response?.agent_id || ''}`
    : null;

  // True once the user has optimistically answered the currently-active followup — hides the
  // sheet the instant they submit, before the poll confirms it.
  const isActiveFollowupOptimisticallyAnswered = Boolean(activeFollowupKey) && optimisticFollowupAnswer?.key === activeFollowupKey;

  // Only surface the followup prompt while the conversation itself is still open. The
  // per-message terminal check above can lag the conversation (a stale followup message can
  // still read IN_PROGRESS after the run finished), so gate on conversationStatus too —
  // a COMPLETED conversation must never render an answerable followup sheet. Also drop it the
  // moment the user optimistically answers, so the sheet collapses into its inline pill
  // instead of sitting with a loader until the next poll.
  const showFollowupSheet = Boolean(activeWaitingFollowup) && conversationStatus !== 'COMPLETED' && !isActiveFollowupOptimisticallyAnswered;

  // Tell the page when a follow-up appears or is answered in this conversation (same pattern as
  // nb:event-resolution-changed), so a tab showing the same alert reads again at once: the remediation tab shows the
  // approval chat is asking for within one read.
  const followupSessionId = selectedSessionId || router.query.session_id || sessionId;
  const announceFollowup = useCallback(
    (kind) => {
      if (followupSessionId && typeof window !== 'undefined') {
        window.dispatchEvent(new CustomEvent('nb:conversation-followup', { detail: { sessionId: followupSessionId, kind } }));
      }
    },
    [followupSessionId]
  );
  useEffect(() => {
    if (activeFollowupKey) announceFollowup('asked');
  }, [activeFollowupKey, announceFollowup]);

  const displayMessages = useMemo(() => {
    if (!optimisticFollowupAnswer) {
      return messages;
    }
    return messages.map((m) => {
      const type = m?.tool ?? m?.type;
      if (type !== 'followup-question') {
        return m;
      }
      const key = `${m.response?.message_id || ''}:${m.response?.agent_id || ''}`;
      if (key !== optimisticFollowupAnswer.key || TERMINAL_FOLLOWUP_STATUSES.includes(m.response?.status)) {
        return m;
      }
      return { ...m, response: { ...m.response, status: 'COMPLETED', text: optimisticFollowupAnswer.answer } };
    });
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [messages, optimisticFollowupAnswer]);

  // Drop the overlay once the server confirms the answer — the polled `messages` now carry the
  // real terminal status + text, so we stop shadowing them with the optimistic copy.
  useEffect(() => {
    if (!optimisticFollowupAnswer) {
      return;
    }
    const confirmed = messages.some((m) => {
      const type = m?.tool ?? m?.type;
      if (type !== 'followup-question') {
        return false;
      }
      const key = `${m.response?.message_id || ''}:${m.response?.agent_id || ''}`;
      return key === optimisticFollowupAnswer.key && TERMINAL_FOLLOWUP_STATUSES.includes(m.response?.status);
    });
    if (confirmed) {
      setOptimisticFollowupAnswer(null);
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [messages, optimisticFollowupAnswer]);

  const currentSessionId = router.query.session_id || sessionId;
  const notifyNavigateTo = currentSessionId ? `/ask-nudgebee?accountId=${accountId}&session_id=${currentSessionId}` : '';
  const {
    showBanner: showNotifyBanner,
    handleEnable: handleNotifyEnable,
    handleDismiss: handleNotifyDismiss,
  } = useBrowserNotification({
    isProcessing: Boolean(currentlyProcessingQuestion),
    status: conversationStatus,
    hasResults: messages.length > 0,
    title: currentlyProcessingQuestion || assistantName || baseTitle,
    navigateTo: notifyNavigateTo,
  });

  const handleStopInvestigation = useCallback(() => {
    stopInvestigation(conversationIdAtDb, conversationStatus, clearSuggestions);
  }, [conversationIdAtDb, conversationStatus, stopInvestigation, clearSuggestions]);

  const executeInvestigation = useCallback(
    async (text, images, preserveDraftOnFailure = false, pendingSubmission = false) => {
      if (!text) {
        return false;
      }

      // Verify user has access to the account before starting investigation.
      // canRunAI also accepts an ai_misc:Execute custom grant (bare or bound to
      // this account) — hasReadAccess alone only sees built-in roles, which
      // left every pure custom-role holder unable to send a single message.
      if (accountId && !canRunAI(accountId)) {
        snackbar.error('You do not have permission to perform this action');
        return false;
      }

      let processedText = text;
      // Set currentlyProcessingQuestion FIRST - this ensures isConversationInProgress is true immediately
      setCurrentlyProcessingQuestion(processedText);
      setGenerateQuestionText('');
      setConversationStatus('');
      clearSuggestions();
      if (popup) {
        reportWipActivity();
      }

      // Add optimistic question message immediately so user sees their question right away.
      // Pending submissions show it too: their queue row stays hidden unless the save fails.
      const optimisticMessageId = `optimistic-${Date.now()}`;
      if (apiMode !== 'workflow') {
        const optimisticQuestionMessage = {
          id: optimisticMessageId,
          text: processedText,
          type: 'question',
          created_at: new Date().toISOString(),
          user: 'You',
          isOptimistic: true,
          // Local base64 for instant preview; same render shape as persisted
          // attachments (which add id/size/description and may have null data).
          attachments: (images || []).map((img) => ({ data: img.data, mime_type: img.mime_type })),
        };
        setMessages((prev) => [...prev, optimisticQuestionMessage]);
      }

      let refusedReason = null;
      // Call Hook with both IDs (one or both might be empty)
      const started = await startInvestigation({
        text: processedText,
        optimisticMessageId,
        queryPrefix,
        querySuffix,
        selectedSessionId,
        selectedConversationId,
        apiMode,
        workflowId,
        workflowDefinition,
        // Current cluster/account the user is viewing — lets the builder default to it instead of
        // asking which account/cluster to target (#30162). Only consumed in workflow mode.
        currentCluster: selectedCluster,
        categorySource,
        images,
        popup,
        router,
        onSuccess: (llmSessionId) => {
          // Conversation-id-only routes retain that identity, including pending follow-ups.
          if (!llmSessionId) return;
          if (!popup) {
            // Standardize on session_id for new chats, clear conversation_id to avoid ambiguity
            applyFiltersOnRouter(router, { session_id: llmSessionId, conversation_id: null }, { shallow: true });
          } else if (persistLastSession) {
            writeNubiConversationPointer(accountId, llmSessionId);
          }
          setSelectedSessionId(llmSessionId);
          setSelectedConversationId(''); // Reset conversationId as we have a fresh session
          // A late response must not overwrite the next draft.
          setConversationStatus('IN_PROGRESS');
        },
        onFailure: (error) => {
          refusedReason = error?.refusedReason ?? null;
          setConversationStatus('FAILED');
          setMessages((previous) => previous.filter((message) => message.id !== optimisticMessageId));
          if (preserveDraftOnFailure && !pendingSubmission) setGenerateQuestionText(text);
          if (!popup && !preserveDraftOnFailure) {
            applyFiltersOnRouter(router, { session_id: '', conversation_id: '' });
          }
        },
      });
      // An unconfirmed pending send reappears in the waiting list for recovery; a
      // superseded request skips onFailure, so retire its bubble here too.
      if (pendingSubmission && started === false) {
        setMessages((previous) => previous.filter((message) => message.id !== optimisticMessageId));
        // The server refused it before saving anything, so the waiting-list row
        // offers it back to the composer instead of asking for a refresh.
        if (refusedReason) {
          const error = new Error(refusedReason);
          error.notAdmitted = true;
          throw error;
        }
      }
      return started;
    },
    [
      accountId,
      queryPrefix,
      querySuffix,
      selectedSessionId,
      selectedConversationId,
      apiMode,
      workflowId,
      workflowDefinition,
      selectedCluster,
      categorySource,
      popup,
      persistLastSession,
      router,
      startInvestigation,
      setConversationStatus,
      clearSuggestions,
      reportWipActivity,
    ]
  );

  const {
    queuedMessages,
    isExpanded: isQueueExpanded,
    toggleExpanded: toggleQueueExpanded,
    remove: removeQueuedMessage,
    update: updateQueuedMessage,
    sendNow: sendNowQueuedMessage,
    clear: clearQueuedMessages,
    maxQueuedMessages,
    isMaxQueueReached: isServerMaxQueueReached,
    error: queueActionError,
  } = useQueuedMessages({
    isConversationInProgress,
    conversationStatus,
    conversationId: conversationIdAtDb,
    accountId,
    maxQueuedMessages: queueSupport.maxMessages,
    serverQueuedMessages,
    onDispatch: async (msg) => {
      await executeInvestigation(msg.text, msg.images);
    },
    onStop: handleStopInvestigation,
    onRefresh: async () => {
      if (queueScopeRef.current !== `${accountId}:${conversationIdAtDb}:${selectedSessionId}`) return;
      await fetchConversation(selectedSessionId, conversationIdAtDb, 'poll', false, true);
    },
  });

  const composerHasDraftRef = useRef(false);
  const trackComposerDraft = useCallback((hasDraft) => {
    composerHasDraftRef.current = hasDraft;
  }, []);
  const [queueImageDraft, setQueueImageDraft] = useState(undefined);
  const [queueSubmitError, setQueueSubmitError] = useState(null);
  const [aiReadOnly, setAiReadOnly] = useState(false);
  useEffect(() => {
    let cancelled = false;
    hasFeatureAccess('AI_READ_ONLY_MODE')
      .then((on) => {
        if (!cancelled) setAiReadOnly(on);
      })
      .catch((err) => {
        console.error('Failed to check AI read-only mode:', err);
      });
    return () => {
      cancelled = true;
    };
  }, []);
  const readOnlyNote = aiReadOnly ? (
    <Box
      data-testid='nubi-read-only-note'
      sx={{ display: 'flex', justifyContent: 'flex-end', alignItems: 'center', gap: ds.space[1], pt: ds.space[1] }}
    >
      <Typography
        sx={{
          fontSize: 'var(--ds-text-caption)',
          fontFamily: ds.font.sans,
          fontWeight: 'var(--ds-font-weight-medium)',
          color: 'var(--ds-gray-600)',
        }}
      >
        Read-only mode
      </Typography>
      <Tooltip
        variant='explainer'
        placement='top'
        title='Read-only mode'
        desc='Nubi can investigate and answer questions, but nothing changes: changes from Nubi, automations and Remediation Run are refused, and no approval can allow them. Nubi gives you the command to run yourself.'
      >
        <Box
          component='span'
          tabIndex={0}
          aria-label='What read-only mode means'
          data-testid='nubi-read-only-info'
          sx={{ display: 'inline-flex', color: 'var(--ds-gray-500)', cursor: 'help' }}
        >
          <InfoOutlinedIcon sx={{ fontSize: 'var(--ds-text-small)' }} />
        </Box>
      </Tooltip>
    </Box>
  ) : null;

  const queueScope = `${accountId}:${conversationIdAtDb}:${selectedSessionId}`;
  const queueScopeRef = useRef(queueScope);
  queueScopeRef.current = queueScope;
  // The server admits a queued message only once the running turn is recorded,
  // and a send is recorded only after agent routing (several seconds). Queued
  // submissions wait behind the pending send, and behind each other to keep order.
  const queueSubmitGateRef = useRef(Promise.resolve());
  useEffect(() => {
    setQueueImageDraft(undefined);
    setQueueSubmitError(null);
    queueSubmitGateRef.current = Promise.resolve();
  }, [queueScope]);
  const afterQueueGate = useCallback((submit) => {
    const run = queueSubmitGateRef.current.then(submit);
    queueSubmitGateRef.current = run.catch(() => {});
    return run;
  }, []);

  const canQueueMessages = apiMode === 'investigate' && queueSupport.enabled && Boolean(conversationIdAtDb);

  const optimisticQueue = useOptimisticQueue(queueScope, maxQueuedMessages, queuedMessages.length);
  // A foreground send already shows as a question bubble; it only joins the waiting
  // list when its save can't be confirmed, so the user can recover the text.
  const displayedQueue = [...queuedMessages, ...optimisticQueue.entries.filter((entry) => !(entry.isForeground && entry.saving))];

  const isMaxQueueReached =
    isServerMaxQueueReached ||
    queuedMessages.length + optimisticQueue.entries.filter((entry) => entry.saving && !entry.isForeground).length >= maxQueuedMessages;

  const handleGenerateInvestigation = useCallback(
    async (text, images) => {
      if (!text || !text.trim()) {
        return;
      }

      // If an investigation is actively running, queue the message
      if (isConversationInProgress) {
        if (!canQueueMessages || isMaxQueueReached) {
          return false;
        }
        const scope = queueScopeRef.current;
        const accepted = optimisticQueue.submit(text, images, () =>
          afterQueueGate(async () => {
            // Switching conversations drops this pending row; never send it to the new one.
            if (scope !== queueScopeRef.current) return;
            await queueInvestigationMessage({ text, images });
            if (scope === queueScopeRef.current) setQueueSubmitError(null);
          })
        );
        if (accepted) setGenerateQuestionText('');
        return accepted;
      }

      // Existing conversations can accept follow-ups while this HTTP response is
      // outstanding. Keep the submitted draft in the pending list, not the composer.
      // A new conversation still needs its server identity before it can queue.
      if (canQueueMessages) {
        if (accountId && !canRunAI(accountId)) {
          snackbar.error('You do not have permission to perform this action');
          return false;
        }
        const scope = queueScopeRef.current;
        return optimisticQueue.submit(
          text,
          images,
          () => afterQueueGate(() => (scope === queueScopeRef.current ? executeInvestigation(text, images, true, true) : undefined)),
          true
        );
      }
      return await executeInvestigation(text, images, true);
    },
    [
      optimisticQueue.submit,
      afterQueueGate,
      accountId,
      isConversationInProgress,
      isMaxQueueReached,
      canQueueMessages,
      queueInvestigationMessage,
      executeInvestigation,
      fetchConversation,
      selectedSessionId,
      conversationIdAtDb,
    ]
  );

  useEffect(() => {
    if (previousAccountIdRef.current !== accountId) {
      previousAccountIdRef.current = accountId; // Handle Account Switching
      // Consumed on every switch, so a pending open that never landed can't
      // suppress a later manual switch.
      const pendingOpen = pendingCrossAccountOpenRef.current;
      pendingCrossAccountOpenRef.current = null;

      if (isPendingCrossAccountOpen(pendingOpen, accountId, selectedSessionId)) {
        // The list opened this chat on its own account: handleSelectConversation already
        // cleared the previous chat's state, so only the per-account state is left to
        // reset before falling through to load the conversation.
        resetInvestigationState();
      } else {
        // Full Reset
        uiDispatch({ type: 'NEW_CHAT' });
        resetTokenMetrics();
        clearSuggestions();
        clearQueuedMessages();
        resetInvestigationState();
        previousConversationStatusRef.current = '';

        if (!popup) {
          applyFiltersOnRouter(router, { session_id: '', conversation_id: '' });
        }
        return;
      }
    }

    // Update Ref for Polling safety (Prefer session ID if available, else conversation ID)
    currentSessionRef.current = selectedSessionId || selectedConversationId;

    if (selectedSessionId || selectedConversationId) {
      // Load Existing Chat
      const hasUrlId = router.query.session_id || router.query.conversation_id;

      if ((!popup && hasUrlId) || (popup && (selectedSessionId || selectedConversationId))) {
        if (!currentlyProcessingQuestion) {
          // Verify user has access to the account before loading conversation.
          // Mirror the backend gate for ai_get_conversation_v3 (CanReadAccountData
          // → HasAccountAccess OR an ai_conversations Read/Write custom grant, bare
          // or bound to this account): hasReadAccess only sees built-in-role
          // account lists, so without this a pure custom-role holder is falsely
          // blocked here before the fetch runs.
          if (
            accountId &&
            !hasReadAccess(accountId) &&
            !hasPermission('ai_conversations', 'Read') &&
            !hasPermission('ai_conversations', 'Write') &&
            !hasGrantOnAccount('ai_conversations', 'Read', accountId)
          ) {
            snackbar.error('You do not have permission to access this conversation');
            uiDispatch({ type: 'CLEAR_CONVERSATION' });
            if (!popup) {
              applyFiltersOnRouter(router, { session_id: '', conversation_id: '' });
            }
            return;
          }
          // Refreshing history must not erase an unsent or restored edit draft.
          // Pass both IDs to fetchConversation
          fetchConversation(selectedSessionId, selectedConversationId, 'selected', false);
        }
      }
    } else if (!currentlyProcessingQuestion) {
      setMessages([]);
      if (textareaRef.current) {
        textareaRef.current.focus();
      }
    }
  }, [
    accountId,
    router,
    popup,
    currentlyProcessingQuestion,
    selectedSessionId,
    selectedConversationId,
    router.query.session_id,
    router.query.conversation_id,
  ]);

  // Load conversation history in popup mode when sessionId or conversationId
  // is provided via props (e.g., from workflow AI generation where the
  // conversation already exists in the DB, or from a route that links to a
  // specific historical conversation via ?conversation_id=... — see #29511).
  // Skip when queryPrefix is provided — the session will be created on first
  // query submission. sessionId wins when both are present, since the chat
  // tracks live state by session id.
  useEffect(() => {
    if (!popup || currentlyProcessingQuestion) return;
    if (sessionId) {
      if (sessionId !== selectedSessionId) {
        setSelectedSessionId(sessionId);
      }
      fetchConversation(sessionId, '', 'selected', false);
    } else if (conversationId) {
      if (conversationId !== selectedConversationId) {
        setSelectedConversationId(conversationId);
      }
      fetchConversation('', conversationId, 'selected', false);
    }
  }, [popup, sessionId, conversationId, queryPrefix]);

  // Sync selectedConversation when conversationIdAtDb is populated by fetchConversation
  // This ensures Save/Like actions work when loading a conversation via URL redirect,
  // where selectedConversation is not set by ConversationListV2.
  useEffect(() => {
    if (conversationIdAtDb && !selectedConversation?.id) {
      setSelectedConversation({ id: conversationIdAtDb, sessionId: selectedSessionId });
    }
  }, [conversationIdAtDb]);

  // Handle browser back/forward navigation
  useEffect(() => {
    // Session ID Logic
    const prevSessionId = previousSessionIdRef.current;
    const currentSessionId = router.query.session_id;
    previousSessionIdRef.current = currentSessionId;

    // Conversation ID Logic
    const prevConversationId = previousConversationIdRef.current;
    const currentConversationId = router.query.conversation_id;
    previousConversationIdRef.current = currentConversationId;

    if (!popup) {
      // 1. Session ID Changed
      if (prevSessionId !== currentSessionId) {
        if (!currentSessionId) {
          // If session removed and no conversation ID, clear everything
          if (!currentConversationId) {
            // Both IDs gone — full reset to home
            uiDispatch({ type: 'CLEAR_CONVERSATION' });
            setMessages([]);
            clearSuggestions();
            setConversationStatus('');
            resetInvestigationState();
            previousConversationStatusRef.current = '';
          } else {
            setSelectedSessionId(''); // Just clear session, fallback to conversation if present
          }
        } else {
          setSelectedSessionId(currentSessionId);
          // If we switch to a session, we might want to ensure conversationId matches or is cleared,
          // but strict separate handling implies we just set what we have.
          if (prevSessionId) {
            // Navigating between sessions
            setMessages([]);
            clearSuggestions();
            setCollapsedObj({});
            setConversationStatus('');
            previousConversationStatusRef.current = '';
          }
        }
      }

      // 2. Conversation ID Changed
      if (prevConversationId !== currentConversationId) {
        if (!currentConversationId) {
          if (!currentSessionId) {
            uiDispatch({ type: 'CLEAR_CONVERSATION' });
            setMessages([]);
            clearSuggestions();
            setConversationStatus('');
            resetInvestigationState();
            previousConversationStatusRef.current = '';
          } else {
            setSelectedConversationId('');
          }
        } else {
          setSelectedConversationId(currentConversationId);
          if (prevConversationId) {
            setMessages([]);
            clearSuggestions();
            setCollapsedObj({});
            setConversationStatus('');
            previousConversationStatusRef.current = '';
          }
        }
      }
    }
  }, [router.query.session_id, router.query.conversation_id]);

  useEffect(() => {
    if (queryPrefix) {
      if (messages.length === 0) {
        setGenerateQuestionText(queryPrefix);
      } else {
        setGenerateQuestionText('');
      }
    }
  }, [queryPrefix, messages.length]);

  // The opener's prepared message goes into the composer; the person sends it.
  useEffect(() => {
    if (draft) setGenerateQuestionText(draft);
  }, [draft, sessionId, setGenerateQuestionText]);

  // Older runs go in above what the reader is looking at, so keep their place by the distance
  // from the bottom (Safari has no scroll anchoring). Full-page chat scrolls the window, a
  // popup scrolls the container — the same split as the jump to the latest message below.
  const earlierRunsScrollRef = useRef(null);
  const handleLoadEarlierRuns = useCallback(() => {
    const el = scrollContainerRef.current;
    const inContainer = Boolean(el && el.scrollHeight > el.clientHeight + 4);
    const height = inContainer ? el.scrollHeight : document.documentElement.scrollHeight;
    const top = inContainer ? el.scrollTop : window.scrollY;
    earlierRunsScrollRef.current = { inContainer, fromBottom: height - top };
    loadEarlierRuns();
  }, [loadEarlierRuns]);
  useLayoutEffect(() => {
    const saved = earlierRunsScrollRef.current;
    if (!saved || isLoadingEarlierRuns) {
      return;
    }
    earlierRunsScrollRef.current = null;
    const el = scrollContainerRef.current;
    if (saved.inContainer && el) {
      el.scrollTop = el.scrollHeight - saved.fromBottom;
    } else {
      window.scrollTo({ top: document.documentElement.scrollHeight - saved.fromBottom, behavior: 'auto' });
    }
  }, [messages, isLoadingEarlierRuns]);

  // Open an existing conversation already at the bottom: when its history finishes loading,
  // jump to the latest message instantly (behavior: 'auto'), once per session — so there's no
  // visible top-to-bottom scroll after the shimmer. Skipped for a brand-new first query (keep
  // the view on the user's question); the session is still marked handled so it won't snap to
  // the bottom when that run later completes.
  const autoScrolledSessionRef = useRef(null);
  useEffect(() => {
    if (messages.length === 0) {
      return;
    }
    const currentSessionKey = selectedSessionId || selectedConversationId || '';
    if (!currentSessionKey || autoScrolledSessionRef.current === currentSessionKey) {
      return;
    }
    autoScrolledSessionRef.current = currentSessionKey;
    if (currentlyProcessingQuestion) {
      return;
    }
    requestAnimationFrame(() => {
      const el = scrollContainerRef.current;
      if (el && el.scrollHeight > el.clientHeight + 4) {
        el.scrollTo({ top: el.scrollHeight, behavior: 'auto' });
      } else if (typeof window !== 'undefined') {
        window.scrollTo({ top: document.documentElement.scrollHeight, behavior: 'auto' });
      }
    });
  }, [messages.length, selectedSessionId, selectedConversationId, currentlyProcessingQuestion]);

  useEffect(() => {
    if (messages.length > 0) {
      const timeoutId = setTimeout(() => {
        if (messages[messages.length - 1]?.type === 'response' && followingLatestRef.current) {
          bottomRef.current?.scrollIntoView({ behavior: 'smooth' });
        }
      }, 1000);
      return () => {
        clearTimeout(timeoutId);
      };
    }
  }, [messages]);

  useEffect(() => {
    const runAutoCheck = async () => {
      // Check based on Session ID first, then Conversation ID
      const targetId = sessionId || conversationId;

      if (query && popup && generateQuestionText !== query && targetId && !processedSessionIds.current.has(targetId)) {
        processedSessionIds.current.add(targetId);
        const result = await checkConversationExists(targetId);
        if (result.error) {
          snackbar.error('Failed to load Conversation');
          setConversationStatus('FAILED');
          if (!popup) {
            applyFiltersOnRouter(router, { session_id: '', conversation_id: '' });
          }
          return;
        }
        // Regenerate when absent or a stale failure; served from cache otherwise.
        if (!result.exists || isFailedCachedConversation(result.data)) {
          handleGenerateInvestigation(query);
        }
      }
    };

    runAutoCheck();

    const shouldStopPolling = ['COMPLETED', 'FAILED', 'KILLED', 'TERMINATED'].includes(conversationStatus) && !serverQueuedMessages?.length;
    if (shouldStopPolling) {
      setAllowStop(false);

      // Fetch suggestions when status is terminal and we haven't fetched for this status yet
      const hasStatusChanged = previousConversationStatusRef.current !== conversationStatus;

      if (messages && messages.length > 0 && conversationStatus !== 'TERMINATED') {
        const lastMessageId = messages[messages.length - 1].id;
        if (conversationIdAtDb && lastMessageId && hasStatusChanged) {
          fetchSuggestions(conversationIdAtDb, lastMessageId);
          // Only update ref after successful fetch attempt
          previousConversationStatusRef.current = conversationStatus;
        }
      }
      // If no messages yet, don't update ref so we try again when messages load
      return;
    }
    // Update ref for non-terminal states
    previousConversationStatusRef.current = conversationStatus;
    if (source === 'prompt_test') {
      setAllowStop(false);
    } else {
      setAllowStop(true);
    }
  }, [
    popup,
    query,
    sessionId,
    conversationId,
    generateQuestionText,
    conversationStatus,
    selectedSessionId,
    selectedConversationId,
    isNewChat,
    messages,
    conversationIdAtDb,
    source,
    accountId,
    router,
    setAllowStop,
    fetchSuggestions,
    fetchConversation,
    handleGenerateInvestigation,
    setConversationStatus,
    checkConversationExists,
    serverQueuedMessages?.length,
  ]);

  // Keep the polling clock independent of message renders and draft edits.
  // Serialize requests so a slow poll cannot overlap and invalidate its predecessor.
  const shouldPollConversation =
    !!conversationStatus &&
    !isNewChat &&
    (needsConversationRefresh || !INVESTIGATION_TERMINAL_STATUSES.includes(conversationStatus) || !!serverQueuedMessages?.length);
  useEffect(() => {
    if (!shouldPollConversation || (!selectedSessionId && !selectedConversationId)) return;
    let cancelled = false;
    let timer;
    const poll = async () => {
      try {
        await fetchConversation(selectedSessionId, selectedConversationId, 'poll', false);
      } finally {
        if (!cancelled) timer = setTimeout(poll, 1000);
      }
    };
    timer = setTimeout(poll, needsConversationRefresh ? 0 : 1000);
    return () => {
      cancelled = true;
      clearTimeout(timer);
    };
  }, [shouldPollConversation, needsConversationRefresh, selectedSessionId, selectedConversationId, fetchConversation]);

  // The same conversation can be open in another surface — the Ask Nudgebee page in one tab
  // and the automation editor's Nubi panel in another (#30669). Polling above only runs while
  // this surface knows of an active turn, so an idle surface never sees a turn started
  // elsewhere: it keeps accepting prompts as if the conversation were free, and misses what
  // that turn changed. Re-read the conversation whenever the user comes back to this tab or
  // window; a turn running elsewhere then shows as in progress here (which starts polling and
  // gates the composer), and a turn that finished elsewhere appears in the thread.
  const canRefreshOnReturn =
    !shouldPollConversation &&
    !isNewChat &&
    !isConversationLoading &&
    !currentlyProcessingQuestion &&
    Boolean(selectedSessionId || selectedConversationId);
  useEffect(() => {
    if (!canRefreshOnReturn) return;
    let inFlight = false;
    const refresh = async () => {
      // Switching tabs fires both events; one read is enough.
      if (inFlight || document.visibilityState !== 'visible') return;
      inFlight = true;
      try {
        await fetchConversation(selectedSessionId, selectedConversationId, 'poll', false);
      } finally {
        inFlight = false;
      }
    };
    window.addEventListener('focus', refresh);
    document.addEventListener('visibilitychange', refresh);
    return () => {
      window.removeEventListener('focus', refresh);
      document.removeEventListener('visibilitychange', refresh);
    };
  }, [canRefreshOnReturn, selectedSessionId, selectedConversationId, fetchConversation]);

  useEffect(() => {
    if (conversationStatus === 'IN_PROGRESS') {
      const timeout = setTimeout(() => {
        console.warn('Investigation loading timeout - forcing reset after 5 minutes');
        setConversationStatus('TIMEOUT');
      }, 600000);

      return () => {
        clearTimeout(timeout);
      };
    }
  }, [conversationStatus, setConversationStatus]);

  // Auto-apply workflow to canvas when workflow generation completes via NubiChat sidebar
  const workflowAppliedRef = useRef(false);
  useEffect(() => {
    if (apiMode === 'workflow' && conversationStatus === 'COMPLETED' && onWorkflowGenerated && messages?.length > 0 && !workflowAppliedRef.current) {
      // Find the last message that contains a workflow JSON (look for definition/tasks keys)
      for (let i = messages.length - 1; i >= 0; i--) {
        const msg = messages[i];
        const text = msg?.text || msg?.response || '';
        if (!text || typeof text !== 'string') {
          continue;
        }

        // Try to extract JSON from the message text
        // Look for JSON that starts with { and contains "definition" or "tasks"
        const jsonMatch = text.match(/\{[\s\S]*"(?:definition|tasks)"[\s\S]*\}/);
        if (jsonMatch) {
          try {
            // Find the first complete JSON object
            let depth = 0;
            let start = text.indexOf('{');
            if (start === -1) {
              continue;
            }
            for (let j = start; j < text.length; j++) {
              if (text[j] === '{') {
                depth++;
              }
              if (text[j] === '}') {
                depth--;
              }
              if (depth === 0) {
                const jsonStr = text.substring(start, j + 1);
                const parsed = JSON.parse(jsonStr);
                // Only auto-apply a genuine, complete workflow — not a partial fragment a
                // read-only answer (issue #30825) might quote. See helper for the exact rule.
                if (isCompleteWorkflowDefinition(parsed)) {
                  workflowAppliedRef.current = true;
                  onWorkflowGenerated(jsonStr, selectedSessionId);
                  return;
                }
              }
            }
          } catch {
            // JSON parse failed, continue searching
          }
        }
      }
    }
    // Reset the ref when a new conversation starts
    if (conversationStatus === 'IN_PROGRESS') {
      workflowAppliedRef.current = false;
    }
  }, [conversationStatus, messages, apiMode, onWorkflowGenerated, selectedSessionId]);

  // Signal the parent when a workflow-mode turn finishes — independent of whether the
  // assistant's final message echoed a workflow JSON. The assistant frequently mutates
  // the workflow server-side (workflow_update tool) without restating the full definition,
  // so the JSON-gated onWorkflowGenerated path above misses those edits. The parent
  // reconciles by re-fetching and applying only if the server actually changed.
  //
  // Fire on the transition INTO COMPLETED *after* we observed the assistant actively
  // working (IN_PROGRESS or WAITING for a clarification/approval). The previous guard
  // required the immediately-preceding status to be exactly 'IN_PROGRESS', which silently
  // dropped the signal whenever the polled status passed through any other value (e.g. a
  // brief reset to '') before COMPLETED — leaving the editor canvas stale after an AI edit.
  // The active-latch is reset on a session switch so opening a historical (already-completed)
  // thread never fires this.
  //
  // A turn can also run in another surface on the same conversation (the Ask Nudgebee page in
  // another tab, #30669) and finish before this one ever saw it active. It is recognised by a
  // new last question: the last question is recorded whenever this surface sees a turn running
  // or completed (the first read of a session only records it), so a completed read showing a
  // question this surface never saw fires the same signal. A turn sent or watched here is
  // recorded while it runs and never counts as one from elsewhere.
  const lastQuestionId = useMemo(() => {
    if (!Array.isArray(messages)) {
      return null;
    }
    for (let i = messages.length - 1; i >= 0; i--) {
      if (messages[i]?.type === 'question' && !messages[i].isOptimistic && messages[i].messageId) {
        return messages[i].messageId;
      }
    }
    return null;
  }, [messages]);
  const assistantWasActiveRef = useRef(false);
  const seenQuestionIdRef = useRef(null);
  const completionSessionRef = useRef(selectedSessionId);
  useEffect(() => {
    if (apiMode !== 'workflow') {
      return;
    }
    if (completionSessionRef.current !== selectedSessionId) {
      completionSessionRef.current = selectedSessionId;
      assistantWasActiveRef.current = false;
      seenQuestionIdRef.current = null;
    }
    const isActive = isConversationActivelyExecuting(conversationStatus) || conversationStatus === 'WAITING';
    if (isActive) {
      assistantWasActiveRef.current = true;
    } else if (conversationStatus === 'COMPLETED') {
      const finishedElsewhere = seenQuestionIdRef.current !== null && lastQuestionId !== null && lastQuestionId !== seenQuestionIdRef.current;
      if ((assistantWasActiveRef.current || finishedElsewhere) && onConversationComplete) {
        assistantWasActiveRef.current = false;
        onConversationComplete(selectedSessionId);
      }
    }
    if ((isActive || conversationStatus === 'COMPLETED') && lastQuestionId !== null) {
      seenQuestionIdRef.current = lastQuestionId;
    }
  }, [conversationStatus, apiMode, onConversationComplete, selectedSessionId, lastQuestionId]);

  const handleDropdownChange = useCallback(
    (e) => {
      let cloud_provider = e.cloud_provider.toLowerCase();
      if (router.pathname.indexOf('/cloud-account/details/') > -1 && cloud_provider === 'k8s') {
        router.push(`/kubernetes/details/${e.value}`);
        return;
      } else if (
        e.value &&
        router.pathname.indexOf('/kubernetes/details/') > -1 &&
        (cloud_provider === 'aws' || cloud_provider === 'gcp' || cloud_provider === 'azure')
      ) {
        router.push(`/cloud-account/details/${e.value}`);
        return;
      }
      setSelectedCluster(e);
    },
    [router, setSelectedCluster]
  );

  const handleClusterData = useCallback(
    (clusterOption) => {
      if (clusterOption.length === 0 && !isAlertOpen.current) {
        isAlertOpen.current = true;
        snackbar.error('Currently No kubernetes cluster is configured, Please add a kubernetes cluster');
        router.push('/accounts/account-form?cloudProvider=K8S');
      }
    },
    [router]
  );

  const uniqueParticipantNames = useMemo(() => {
    const names = new Set();
    messages.forEach((msg) => {
      if (msg?.user && typeof msg?.user === 'string' && msg.user?.trim() !== '') {
        names.add(msg.user);
      }
    });
    return names;
  }, [messages]);

  const participantCount = useMemo(() => uniqueParticipantNames.size, [uniqueParticipantNames]);

  const queryCount = useMemo(() => messages?.filter((message) => message.type === 'question' || message.tool === 'question').length ?? 0, [messages]);

  const handleShare = useCallback(() => {
    // Determine share ID
    const shareId = selectedSessionId || selectedConversationId;
    const shareParam = selectedSessionId ? 'session_id' : 'conversation_id';

    navigator.clipboard.writeText(window.location.origin + window.location.pathname + `?accountId=${accountId}&${shareParam}=${shareId}`);
    snackbar.success('Link copied to clipboard');
  }, [selectedSessionId, selectedConversationId, accountId]);

  const handleToggle = useCallback(() => {
    setIsConversationListVisible((prevState) => !prevState);
  }, []);

  const handleNewChat = useCallback(() => {
    uiDispatch({ type: 'NEW_CHAT' });
    setMessages([]);
    setConversationStatus('');
    setCurrentlyProcessingQuestion(null);
    clearSuggestions();
    clearQueuedMessages();
    resetInvestigationState();
    previousConversationStatusRef.current = '';
    if (!popup) {
      applyFiltersOnRouter(router, { session_id: '', conversation_id: '' });
    } else if (persistLastSession) {
      clearNubiConversationPointer();
    }
    setTimeout(() => {
      textareaRef.current?.focus();
    }, 0);
  }, [
    popup,
    persistLastSession,
    router,
    setMessages,
    setConversationStatus,
    setCurrentlyProcessingQuestion,
    clearSuggestions,
    clearQueuedMessages,
    resetInvestigationState,
  ]);

  const prevNewChatSignalRef = useRef(newChatSignal);
  useEffect(() => {
    if (newChatSignal === undefined || prevNewChatSignalRef.current === newChatSignal) {
      return;
    }
    prevNewChatSignalRef.current = newChatSignal;
    handleNewChat();
  }, [newChatSignal, handleNewChat]);

  const prevHistorySignalRef = useRef(historySignal);
  useEffect(() => {
    if (historySignal === undefined || prevHistorySignalRef.current === historySignal) {
      return;
    }
    prevHistorySignalRef.current = historySignal;
    setIsConversationListVisible(true);
  }, [historySignal, setIsConversationListVisible]);

  useEffect(() => {
    if (popup && !drawerIsOpen) {
      setIsConversationListVisible(false);
    }
  }, [drawerIsOpen, popup, setIsConversationListVisible]);

  useEffect(() => {
    if (!popup || !drawerIsOpen || currentlyProcessingQuestion) {
      return;
    }
    const timer = setTimeout(() => {
      textareaRef.current?.focus();
    }, 300);
    return () => clearTimeout(timer);
  }, [popup, drawerIsOpen, currentlyProcessingQuestion]);

  const ConversationHeaderData = useMemo(
    () => ({
      title: conversationTitle || messages[0]?.text,
      queriesAsked: queryCount,
      participants: participantCount,
    }),
    [conversationTitle, messages, queryCount, participantCount]
  );

  const handleSelectConversation = useCallback(
    (index, _userName, conversationAccountId) => {
      if (index !== selectedSessionId) {
        uiDispatch({ type: 'SELECT_CONVERSATION', sessionId: index });
        setConversationStatus('');
        setCurrentlyProcessingQuestion(null);
        if (!popup) {
          // The list spans accounts: a chat from another account opens on that account,
          // so its agents, tools and follow-up questions run where it started.
          const opensOtherAccount = Boolean(conversationAccountId) && conversationAccountId !== accountId;
          if (opensOtherAccount) {
            pendingCrossAccountOpenRef.current = { accountId: conversationAccountId, sessionId: index };
          }
          applyFiltersOnRouter(router, {
            session_id: index,
            conversation_id: null,
            ...(opensOtherAccount && { accountId: conversationAccountId }),
          });
        } else if (persistLastSession) {
          writeNubiConversationPointer(accountId, index);
        }
        setMessages([]);
        clearSuggestions();
        clearQueuedMessages();
        resetTokenMetrics();
        previousConversationStatusRef.current = '';
      }
    },
    [
      accountId,
      selectedSessionId,
      popup,
      persistLastSession,
      router,
      setMessages,
      setConversationStatus,
      setCurrentlyProcessingQuestion,
      clearSuggestions,
      clearQueuedMessages,
      resetTokenMetrics,
    ]
  );

  const handleTokenUsageHover = useCallback(async () => {
    // Usage metrics resolve by conversation_id (the conversation's own id) when known, else by
    // session_id + account_id — never a conversation id passed off as a session id.
    const usageKey = selectedSessionId || selectedConversationId;
    // Re-read once the snapshot is older than the TTL. The first fetch fires the
    // moment the run settles, but post-response background calls (follow-up
    // suggestions, memory extraction, title generation) bill against this same
    // conversation and land seconds later — with a fetch-once latch the panel
    // under-reported calls/tokens/cost for the life of the page, and disagreed
    // with Optimize → LLM Analyser, which re-queries on every load.
    const isStale = Date.now() - tokenUsageFetchedAtRef.current > TOKEN_USAGE_TTL_MS;
    if ((!isTokenDataFetched || isStale) && !isFetchingTokenData && usageKey) {
      setIsFetchingTokenData(true);
      try {
        await fetchTokenUsage(selectedSessionId, selectedConversationId);
        tokenUsageFetchedAtRef.current = Date.now();
        setIsTokenDataFetched(true);
      } catch (error) {
        console.error('Failed to fetch token usage:', error);
      } finally {
        setIsFetchingTokenData(false);
      }
    }
  }, [isTokenDataFetched, isFetchingTokenData, selectedSessionId, selectedConversationId, fetchTokenUsage]);

  // For a conversation that isn't actively running, prefetch token usage (incl.
  // reasoning) up front so the reasoning rows are ready the instant a tool is opened —
  // no lazy hover/drawer-open wait. Gate on "not busy" (any settled state, not just an
  // enumerated terminal list) and a loaded status, so we don't fetch mid-run or before
  // the conversation has loaded. Runs once (same guard as the hover fetch).
  useEffect(() => {
    const isLoaded = conversationStatus && conversationStatus !== 'NOT_FOUND';
    const usageKey = selectedSessionId || selectedConversationId;
    if (!isSystemBusy && isLoaded && usageKey && !isTokenDataFetched && !isFetchingTokenData) {
      handleTokenUsageHover();
    }
  }, [isSystemBusy, conversationStatus, selectedSessionId, selectedConversationId, isTokenDataFetched, isFetchingTokenData, handleTokenUsageHover]);

  const clusterDropdownContent = (
    <ClusterDropDown
      showStatusIndicator={true}
      headerStyle={true}
      showIndicator={true}
      onChange={handleDropdownChange}
      noLabel
      onClusterDataLoaded={handleClusterData}
      clusterData={selectedCluster}
      minWidth='auto'
      groupByCloudProvider
      showPadding={true}
      showSmallTopPadding={false}
      openDirection='down'
      listboxHeight={ds.space.mul(0, 130)}
      // Popper is portaled, so its width can't come from the wrapper's sx.
      componentsProps={{ popper: { placement: 'bottom-start', style: { width: ds.space.mul(0, 126) } } }}
      // A chat stays on the account it started on; switching happens from a new chat.
      isDisabled={isChatScreen}
    />
  );

  // An <input> doesn't size to its text, so the chip's width is derived from the label.
  const accountLabelWidthCh = Math.max((selectedCluster?.label || '').length, 4) + 1;

  // Only while the account list itself is unfetched. Keying on "nothing selected" instead would hang
  // on a cross-tenant deep link, where ClusterDropDown deliberately never selects anything.
  const isAccountLoading = allCluster == null && !selectedCluster?.value;

  // The account a chat runs on is chosen where the question is typed, next to the model.
  const composerAccountChip = popup ? undefined : (
    <>
      {isAccountLoading && (
        <Skeleton
          shape='rect'
          width={ds.space.mul(0, 50)}
          height={ds.space.mul(0, 14)}
          ariaLabel='Loading accounts'
          sx={{ borderRadius: ds.radius.md, flexShrink: 0 }}
        />
      )}
      <Tooltip
        title={isChatScreen ? 'This chat stays on its account. Start a new chat to ask about another account.' : 'Account this chat runs on'}
        placement='top'
      >
        <Box
          data-testid='nubi-composer-account'
          sx={{
            // Kept mounted while loading: ClusterDropDown is what fetches and selects the account.
            display: isAccountLoading ? 'none' : 'flex',
            alignItems: 'center',
            flexShrink: 0,
            minWidth: ds.space.mul(0, 55),
            maxWidth: ds.space.mul(0, 110),
            minHeight: ds.space.mul(0, 14),
            // Mirrors ModelPickerPopover's trigger in TextAreaV2 so the footer controls read as one set.
            borderRadius: ds.radius.md,
            backgroundColor: 'transparent',
            '&:hover': isChatScreen ? {} : { backgroundColor: ds.gray[100] },
            '.MuiAutocomplete-root': { minHeight: 'auto !important', minWidth: 0, flex: '1 1 auto' },
            '& .MuiFormControl-root': { margin: '0 !important' },
            '& .MuiOutlinedInput-notchedOutline': { border: 'none !important' },
            '& .MuiInputAdornment-root': { ml: ds.space[0], mr: `${ds.space[0]} !important`, gap: ds.space[1] },
            // Health dot is shown per option in the list; the selected value shows only its cloud icon.
            '& .MuiInputAdornment-root > a': { display: 'none' },
            // The cloud icon carries 16px of left padding.
            '& .MuiInputAdornment-root > .MuiBox-root': { pl: '0 !important' },
            '& .MuiOutlinedInput-root': {
              padding: `0 ${ds.space.mul(1, 6)} 0 0 !important`,
              backgroundColor: 'transparent !important',
              flexWrap: 'nowrap !important',
            },
            '& .MuiAutocomplete-input': {
              width: `${accountLabelWidthCh}ch !important`,
              minWidth: '0 !important',
              flex: '0 1 auto !important',
              textOverflow: 'ellipsis',
              padding: `${ds.space[1]} 0 !important`,
              fontSize: 'var(--ds-text-caption) !important',
              fontWeight: 'var(--ds-font-weight-medium) !important',
              color: `${ds.gray[700]} !important`,
              WebkitTextFillColor: `${ds.gray[700]} !important`,
            },
            '& li': { paddingLeft: '0 !important' },
            // The dropdown's own spinner; loading is shown by the shimmer above instead.
            '& .MuiCircularProgress-root': { display: 'none' },
          }}
        >
          {clusterDropdownContent}
        </Box>
      </Tooltip>
    </>
  );

  const content = (
    <>
      <Box
        sx={{
          position: popup ? 'relative' : 'static',
          display: popup ? 'flex' : 'grid',
          // AskNudgebeeLayoutV2's `body` is a flex column with alignItems:
          // 'center', not 'stretch' — without an explicit width, this box
          // shrinks to fit its own content instead of filling the available
          // space, and every maxWidth inside it becomes a no-op.
          width: '100%',
          transition: 'grid-template-columns 0.3s ease-in-out',
          gridTemplateColumns: 'minmax(0, 1fr)',
          ...(popup && {
            height: '100%',
            overflow: 'hidden',
          }),
        }}
      >
        {popup ? (
          <ConversationListDrawer
            accountId={accountId}
            onSelectConversation={handleSelectConversation}
            selectedId={selectedSessionId || selectedConversationId}
            isVisible={isConversationListVisible}
            onClose={() => setIsConversationListVisible(false)}
            handleLike={(id, starred) => handleLike(id, starred, selectedConversationId)}
            likedConversations={likedConversations}
            setLikedConversations={setLikedConversations}
            triggerButtonRef={historyButtonRef}
          />
        ) : (
          <ConversationList
            onSelectConversation={handleSelectConversation}
            selectedId={selectedSessionId || selectedConversationId}
            isConversationListVisible={isConversationListVisible}
            triggerHandleNewChat={() => handleNewChat()}
            handleShare={handleShare}
            likedConversations={likedConversations}
            setLikedConversations={setLikedConversations}
            savingStates={savingStates}
            handleLike={(id, starred) => handleLike(id, starred, selectedConversationId)}
            activeFilter={activeFilter}
            setSelectedConversation={setSelectedConversation}
            rawConversations={rawConversations}
            setRawConversations={setRawConversations}
            onCollapseConversationList={() => setIsConversationListVisible(false)}
          />
        )}

        <Box
          sx={{
            position: 'relative',
            width: '100%',
            height: popup ? '100%' : 'auto',
            ...(popup && {
              display: 'flex',
              flexDirection: 'column',
              overflow: 'hidden',
              boxSizing: 'border-box',
            }),
            // The sticky "nubi" title bar below still takes its own flow height, so this
            // has to be a flex column capped at 100vh — scrollContainerRef then only gets
            // whatever height is left, however tall the title bar actually renders.
            ...(isEmptyLandingScreen && {
              display: 'flex',
              flexDirection: 'column',
              overflow: 'hidden',
              boxSizing: 'border-box',
              height: '100vh',
            }),
          }}
        >
          {!isChatScreen && !popup && (
            // Nubi is the default landing page now, so it carries the same
            // "finish setup" nudge /home shows on arrival. Only on the
            // pre-chat welcome screen — isChatScreen's header is fixed-position
            // and would sit over a banner stacked above the chat, same reason
            // PendingAgentInstallBanner is off on this route (layout/index.jsx).
            <Box sx={{ padding: `0 ${ds.space[5]}` }}>
              <SetupProgressBanner />
            </Box>
          )}
          {!isChatScreen && !popup && (
            <Box
              sx={{
                display: 'flex',
                alignItems: 'center',
                justifyContent: 'space-between',
                zIndex: 30,
                position: 'sticky',
                top: 0,
                padding: `${ds.space.mul(0, 5)} ${ds.space[5]}`,
              }}
            >
              <Box>
                <Box sx={{ display: 'flex', alignItems: 'center', height: '100%', gap: ds.space[2] }}>
                  <SafeIcon src={getNubiIconUrl()} alt={assistantName} width={40} height={40} />
                  <Typography
                    sx={{
                      fontSize: 'var(--ds-text-display)',
                      fontFamily: ds.font.sans,
                      fontWeight: 'var(--ds-font-weight-semibold)',
                      color: 'var(--ds-gray-700)',
                    }}
                  >
                    {assistantName}
                  </Typography>
                </Box>
              </Box>
            </Box>
          )}
          {isChatScreen && !popup && (
            <Box
              sx={{
                display: 'flex',
                alignItems: 'center',
                justifyContent: 'space-between',
                height: ds.space.mul(0, 26),
                position: 'fixed',
                zIndex: 20,
                top: 0,
                right: 0,
                left: `calc(${NUBI_NAV_WIDTH_PX}px + ${ds.space[2]})`,
                pr: ds.space[5],
                backgroundColor: 'var(--ds-background-100)',
              }}
            >
              <Box sx={{ display: 'flex', flexDirection: 'column', width: '100%', position: 'sticky', top: 0 }}>
                <Box sx={{ padding: `${ds.space.mul(0, 5)} ${ds.space[5]}` }}>
                  <Box sx={{ display: 'flex', alignItems: 'center', height: '100%', gap: ds.space[2] }}>
                    <SafeIcon src={getNubiIconUrl()} alt={assistantName} width={40} height={40} />
                    <Typography
                      sx={{
                        fontSize: 'var(--ds-text-display)',
                        fontFamily: ds.font.sans,
                        fontWeight: 'var(--ds-font-weight-semibold)',
                        color: 'var(--ds-gray-700)',
                      }}
                    >
                      {assistantName}
                    </Typography>
                  </Box>
                </Box>
              </Box>

              <Box sx={{ display: 'inline-flex', alignItems: 'center' }}>
                <Box sx={{ display: 'flex', alignItems: 'center', gap: ds.space.mul(1, 5) }}>
                  {ConversationHeaderData.queriesAsked > 0 && (
                    <Tooltip
                      placement='bottom'
                      title='Queries Asked'
                      tooltipStyle={{
                        backgroundColor: 'white',
                        color: 'var(--ds-gray-700)',
                        padding: `${ds.space[2]} ${ds.space[3]}`,
                        fontSize: 'var(--ds-text-small)',
                        borderRadius: ds.radius.sm,
                        boxShadow: `0 2px 4px ${ds.gray.alpha[300]}`,
                      }}
                    >
                      <Box sx={{ display: 'flex', alignItems: 'center', gap: ds.space.mul(0, 3) }}>
                        <SafeIcon src={ChatRoundedIcon} alt='chat icon' width={16} height={16} />
                        <Typography
                          sx={{
                            fontSize: 'var(--ds-text-small)',
                            fontWeight: 'var(--ds-font-weight-regular)',
                            color: 'var(--ds-gray-400)',
                            fontFamily: ds.font.sans,
                            span: {
                              color: 'var(--ds-gray-700)',
                              fontWeight: 'var(--ds-font-weight-medium)',
                              mr: ds.space.mul(0, 3),
                              mt: ds.space[0],
                            },
                          }}
                        >
                          <span>{ConversationHeaderData.queriesAsked}</span>
                        </Typography>
                      </Box>
                    </Tooltip>
                  )}
                  {ConversationHeaderData.participants > 0 && (
                    <Tooltip
                      tooltipStyle={{
                        backgroundColor: 'var(--ds-background-100)',
                        color: 'var(--ds-gray-700)',
                        boxShadow: 'var(--ds-overlay-shadow)',
                        padding: 0,
                        border: '1px solid var(--ds-gray-alpha-200)',
                        borderRadius: ds.radius.lg,
                      }}
                      title={
                        <Box
                          sx={{
                            display: 'flex',
                            flexDirection: 'column',
                            gap: ds.space[3],
                            padding: ds.space[4],
                          }}
                        >
                          <Typography
                            sx={{
                              fontSize: 'var(--ds-text-body-lg)',
                              fontWeight: 'var(--ds-font-weight-semibold)',
                              color: 'var(--ds-gray-700)',
                              borderBottom: `1px solid ${'var(--ds-background-200)'}`,
                              paddingBottom: ds.space[2],
                            }}
                          >
                            Participants
                          </Typography>
                          <Box sx={{ display: 'flex', flexDirection: 'column', flexWrap: 'wrap', gap: ds.space.mul(0, 5) }}>
                            {Array.from(uniqueParticipantNames).map((name, index) => (
                              <Box
                                key={index}
                                sx={{
                                  display: 'flex',
                                  alignItems: 'center',
                                  gap: ds.space[2],
                                  backgroundColor: 'var(--ds-background-200)',
                                  borderRadius: ds.space[4],
                                  padding: `${ds.space[1]} ${ds.space[3]} ${ds.space[1]} ${ds.space[1]}`,
                                  transition: 'all 0.2s ease',
                                  '&:hover': {
                                    backgroundColor: 'var(--ds-background-200)',
                                    transform: 'translateY(-1px)',
                                  },
                                }}
                              >
                                <Avatar
                                  sx={{
                                    bgcolor: 'var(--ds-gray-600)',
                                    height: ds.space.mul(1, 7),
                                    width: ds.space.mul(1, 7),
                                    fontSize: 'var(--ds-text-body-lg)',
                                    fontWeight: 'var(--ds-font-weight-regular)',
                                    fontFamily: ds.font.sans,
                                    cursor: 'pointer',
                                  }}
                                >
                                  {getInitials(name)}
                                </Avatar>
                                <Typography
                                  sx={{
                                    fontSize: 'var(--ds-text-body)',
                                    fontWeight: 'var(--ds-font-weight-medium)',
                                    color: 'var(--ds-gray-700)',
                                  }}
                                >
                                  {name}
                                </Typography>
                              </Box>
                            ))}
                          </Box>
                        </Box>
                      }
                    >
                      <Box sx={{ display: 'flex', alignItems: 'center', gap: ds.space.mul(0, 3) }}>
                        <SafeIcon src={UsersIcon} alt='users icon' width={16} height={16} />
                        <Typography
                          sx={{
                            fontSize: 'var(--ds-text-small)',
                            fontWeight: 'var(--ds-font-weight-regular)',
                            color: 'var(--ds-gray-400)',
                            fontFamily: ds.font.sans,
                            span: {
                              color: 'var(--ds-gray-700)',
                              fontWeight: 'var(--ds-font-weight-medium)',
                              mr: ds.space.mul(0, 3),
                            },
                          }}
                        >
                          <span>{ConversationHeaderData.participants}</span>
                        </Typography>
                      </Box>
                    </Tooltip>
                  )}
                  <Box onMouseEnter={handleTokenUsageHover}>
                    <ConversationTokenUsage
                      tokenUsageData={tokenUsageData}
                      isLoading={isFetchingTokenData}
                      followupWaitSeconds={followupWaitSeconds}
                    />
                  </Box>
                </Box>
                <Divider orientation='vertical' sx={{ height: ds.space.mul(1, 7), mx: ds.space.mul(0, 5), my: ds.space[2] }} />
                <Box sx={{ display: 'flex', alignItems: 'center', gap: ds.space[2] }}>
                  {selectedConversation?.id && (
                    <Button
                      tone='secondary'
                      size='md'
                      composition='icon-only'
                      aria-label='Save conversation'
                      icon={
                        savingStates[selectedConversation?.id] ? (
                          <CircularProgress size={20} />
                        ) : (
                          <SafeIcon
                            src={likedConversations.includes(selectedConversation?.id) ? SaveIconOutlineselect : SaveIconOutlinelight}
                            width={'24px'}
                            height={'24px'}
                            alt='save'
                          />
                        )
                      }
                      onClick={(e) => {
                        e.stopPropagation();
                        handleLike(selectedConversation?.id, likedConversations.includes(selectedConversation?.id));
                      }}
                      disabled={savingStates[selectedConversation?.id]}
                    />
                  )}
                  <Button
                    tone='secondary'
                    size='md'
                    composition='icon-only'
                    aria-label='Share'
                    icon={<SafeIcon src={ShareIconBlue} height={18} width={18} alt={'Share'} />}
                    onClick={handleShare}
                  />
                </Box>
              </Box>
            </Box>
          )}
          <Box
            ref={scrollContainerRef}
            sx={{
              overflowY: popup ? 'auto' : isChatScreen ? 'auto' : 'hidden',
              overflowX: 'hidden',
              position: 'relative',
              mx: popup ? 0 : 'auto',
              // On the landing view, the composer and the errors/optimize list below each cap
              // their own width already (flat px, not relative to this column) — an extra %-of-
              // viewport cap here just re-coupled both of them to the same shrinking number once
              // the viewport got narrow enough to bind. Left uncapped there; still capped for the
              // chat screen, where message bubbles need the narrower reading width.
              maxWidth: popup
                ? '100%'
                : isEmptyLandingScreen
                ? 'none'
                : isConversationListVisible
                ? `calc((100% - ${CONVERSATION_LIST_WIDTH_PX}px) * 0.85)`
                : '65%',
              mb: popup ? 0 : isChatScreen ? ds.space.mul(1, 40) : 0,
              px: popup ? ds.space.mul(1, 5) : 0,
              pb: popup && (selectedSessionId != '' || selectedConversationId != '') ? ds.space.mul(0, 75) : popup ? ds.space.mul(0, 5) : 0,
              ...(popup && {
                flex: 1,
                height: 0,
                boxSizing: 'border-box',
                display: 'flex',
                flexDirection: 'column',
              }),
              ...(!popup && {
                // On the landing view the parent is already capped at 100vh (title bar + this),
                // so this just takes whatever's left rather than claiming another full 100vh —
                // the errors/optimize list below scrolls internally instead of the whole page.
                // Explicit width: in the flex-column parent, `mx: auto` disables stretch, so without
                // it this shrank to its content — and its widest content is the cards below.
                ...(isEmptyLandingScreen ? { flex: 1, minHeight: 0, width: '50%' } : { minHeight: '100vh' }),
                // The panel is `position: absolute` and won't push this content itself. Half its
                // width re-centres the column in the space beside it; a full shift overflows the right edge.
                transform: isConversationListVisible ? `translateX(${CONVERSATION_LIST_WIDTH_PX / 2}px)` : 'translateX(0)',
                transition: 'transform 0.4s cubic-bezier(0.4, 0, 0.2, 1)',
              }),

              '&::-webkit-scrollbar': {
                display: isConversationInProgress ? 'none' : 'block',
                width: ds.space.mul(0, 3),
              },

              '&::-webkit-scrollbar-track': {
                background: 'transparent',
                marginRight: ds.space[1], // Additional spacing
              },

              '&::-webkit-scrollbar-thumb': {
                background: 'var(--ds-gray-400)',
                borderRadius: ds.space[0],
              },

              '&::-webkit-scrollbar-thumb:hover': {
                background: 'var(--ds-gray-500)',
              },
            }}
          >
            <Box
              sx={{
                display: 'flex',
                position: 'relative',
                flexDirection: 'column',
                ...(isEmptyLandingScreen && { height: '100%' }),
                ...(popup && selectedSessionId == '' && selectedConversationId == '' && !currentlyProcessingQuestion && { flex: 1 }),
              }}
            >
              <Box
                display={'flex'}
                flexDirection={'column'}
                position={'relative'}
                sx={{
                  mt: isEmptyLandingScreen ? ds.space.mul(1, 8) : 0,
                  ...(isEmptyLandingScreen && { flex: 1, minHeight: 0 }),
                  ...(popup &&
                    selectedSessionId == '' &&
                    selectedConversationId == '' &&
                    !currentlyProcessingQuestion && {
                      flex: 1,
                      pb: ds.space[1],
                    }),
                  '@media (max-width: 1280px)': {
                    mt: isEmptyLandingScreen ? ds.space.mul(1, 5) : 0,
                  },
                }}
              >
                {selectedSessionId == '' && selectedConversationId == '' && !currentlyProcessingQuestion && (
                  <Box
                    sx={{
                      display: 'flex',
                      flexDirection: 'column',
                      textAlign: 'center',
                      marginX: 'auto',
                      ...(popup && {
                        mb: ds.space[3],
                        mt: 'auto',
                      }),
                    }}
                  >
                    <DynamicGreeting
                      userName={getUserSession()?.user?.name || ''}
                      className={`poppins-font animated-box`}
                      style={{ animationDelay: '0.1s', letterSpacing: '-0.6px', fontWeight: 'var(--ds-font-weight-medium)' }}
                    />
                    {popup && <NubiWelcome assistantName={assistantName} />}
                  </Box>
                )}
                {selectedSessionId == '' && selectedConversationId == '' && !currentlyProcessingQuestion ? (
                  <Box
                    sx={{
                      // Wider than the errors/optimize list below (ds.space.mul(0, 400) = 800px).
                      // A flat px cap, not a %-of-container one — the % version recomputed against
                      // the column's width while it was still settling during hydration, so the
                      // composer visibly shrank then snapped wider once layout stabilized.
                      maxWidth: popup ? '100%' : ds.space.mul(0, 480),
                      mx: 'auto',
                      width: '100%',
                      mb: popup ? 0 : ds.space[3],
                      mt: popup ? 'auto' : 0,
                      '@media (max-width: 1300px)': {
                        maxWidth: popup ? '100%' : ds.space.mul(0, 420),
                      },
                    }}
                  >
                    <Box
                      className={popup ? '' : 'animated-box'}
                      style={popup ? {} : { animationDelay: '0.3s' }}
                      sx={{
                        p: popup ? 0 : ds.space.mul(0, 3),
                        borderRadius: '20px',
                        background: popup
                          ? 'transparent'
                          : 'linear-gradient(to right,rgb(96, 165, 250, 0.2), rgb(96, 165, 250, 0.1), rgb(96, 165, 250, 0.2))',
                        mt: popup ? 0 : ds.space.mul(1, 6),
                        mb: ds.space[6],
                        mx: 'auto',
                      }}
                    >
                      <SummaryBlock
                        hideTitle
                        sx={{
                          display: 'flex',
                          alignItems: 'flex-end',
                          gap: popup ? ds.space.mul(0, 5) : ds.space.mul(0, 15),
                          backgroundColor: 'var(--ds-background-100)',
                          borderRadius: '16px',
                          border: popup ? `1px solid var(--ds-blue-500) !important` : `0.75px solid ${'var(--ds-blue-300)'} !important`,
                          boxShadow: popup
                            ? '0px 2px 7px 0px #3B82F60F,0px 0px 10px -1px #3B82F638'
                            : '0px 2px 7px 0px #3B82F60F,0px 4px 6px -1px #3B82F61F',
                          padding: popup ? `${ds.space.mul(0, 5)} ${ds.space[4]}` : `${ds.space[4]} ${ds.space.mul(1, 5)}`,
                          '& textarea': {
                            width: '100%',
                            border: 0,
                            resize: 'none',
                            boxShadow: 'none',
                            backgroundColor: 'var(--ds-background-100)',
                            minHeight: popup ? ds.space[5] : ds.space.mul(1, 20),
                            px: 0,
                            '&:focus': {
                              boxShadow: 'none',
                            },
                            '&::placeholder': {
                              color: 'var(--ds-gray-400)',
                              fontSize: popup ? 'var(--ds-text-body-lg)' : 'inherit',
                              '@media (max-width: 1300px)': {
                                fontSize: 'var(--ds-text-body)',
                              },
                            },
                            '&::-webkit-scrollbar': {
                              display: 'none',
                            },
                          },
                          '& .MuiOutlinedInput-notchedOutline': {
                            border: '0 !important',
                          },
                          '& button': {
                            padding: `0 ${ds.space.mul(0, 5)} !important`,
                          },
                        }}
                      >
                        <AutoSuggestTextarea
                          skillSuggestions={allSkills}
                          ref={textareaRef}
                          onDraftChange={trackComposerDraft}
                          value={generateQuestionText}
                          fontSize='var(--ds-text-body-lg)'
                          fontWeight='var(--ds-font-weight-regular)'
                          placeholder={
                            isConversationInProgress && canQueueMessages
                              ? isMaxQueueReached
                                ? `Queue limit reached (max ${maxQueuedMessages}). Wait for tasks to complete or remove a queued message.`
                                : 'Queue a follow-up message...'
                              : popup
                              ? 'Ask a question...'
                              : 'Ask about troubleshooting, logs or optimizations'
                          }
                          maxRows={popup ? 4 : 3}
                          minRows={popup ? 1 : 3}
                          maxLength={500000}
                          suggestionsAt={enabledAgents}
                          showBorderleft={false}
                          disabled={isConversationLoading || (isConversationInProgress && (!canQueueMessages || isMaxQueueReached))}
                          credentials={availableCredentials}
                          models={availableModels}
                          defaultModel={defaultModel}
                          selectedModel={selectedModel}
                          onModelSelect={setSelectedModel}
                          selectedTierModels={selectedTierModels}
                          onTierModelsSelect={setSelectedTierModels}
                          selectedConfig={selectedConfig}
                          onConfigSelect={setSelectedConfig}
                          onConfigClear={clearModelConfig}
                          composerConfig={extraRequestConfig}
                          // Event conversations run on the event's settings, not per-turn picks.
                          onComposerConfigChange={eventId ? undefined : setExtraRequestConfig}
                          imageSupport={imageSupport}
                          modelsLoading={!modelsLoaded}
                          imageDraft={queueImageDraft}
                          onDraftSubmitted={(id) => setQueueImageDraft((current) => (current?.id === id ? undefined : current))}
                          isFollowUp={popup}
                          submitOnModEnter
                          leadingControls={composerAccountChip}
                          buttonProperties={{
                            show: true,
                            enable: !isConversationLoading && (!isConversationInProgress || (canQueueMessages && !isMaxQueueReached)),
                            onClick: (text, _config, images) => {
                              return handleGenerateInvestigation(text, images);
                            },
                          }}
                        />
                      </SummaryBlock>
                      {readOnlyNote}
                    </Box>
                  </Box>
                ) : null}

                {isEmptyLandingScreen && (
                  <Box
                    sx={{
                      mx: 'auto',
                      width: '100%',
                      // Without this the side padding is added on top of 100% and the right card is clipped.
                      boxSizing: 'border-box',
                      maxWidth: popup ? '95%' : ds.space.mul(0, 400),
                      px: ds.space.mul(0, 5),
                      mt: ds.space.mul(0, 5),
                      flex: 1,
                      minHeight: 0,
                      overflowY: 'auto',
                    }}
                  >
                    {/* Mounted only once the insights arrive, so the slide-up plays on the cards rather than on an empty box. */}
                    {(troubleShootData.length > 0 || optimizationData.length > 0) && (
                      <Box
                        className='animated-box'
                        style={{ animationDelay: '0.4s' }}
                        sx={{ display: 'flex', flexDirection: 'row', gap: ds.space.mul(1, 4), mb: ds.space.mul(1, 5) }}
                      >
                        {troubleShootData.length > 0 && (
                          <Box sx={{ flex: 1, minWidth: 0 }}>
                            <Text
                              value='Any Errors in the Past 24 Hours?'
                              sx={{ fontWeight: ds.weight.medium, fontFamily: ds.font.sans, mb: ds.space[3] }}
                            />
                            <Card size='sm' elevation='flat' sx={{ '& > div:last-child .MuiAccordion-root': { borderBottom: 'none' } }}>
                              {troubleShootData.map((data) => (
                                <Box key={data.id}>
                                  <TroubleshootList data={data} type='troubleshooting' accountId={accountId} />
                                </Box>
                              ))}
                            </Card>
                          </Box>
                        )}
                        {optimizationData.length > 0 && (
                          <Box sx={{ flex: 1, minWidth: 0 }}>
                            <Text value='What can we Optimize?' sx={{ fontWeight: ds.weight.medium, fontFamily: ds.font.sans, mb: ds.space[3] }} />
                            <Card size='sm' elevation='flat' sx={{ '& > div:last-child .MuiAccordion-root': { borderBottom: 'none' } }}>
                              {optimizationData.map((data) => (
                                <Box key={data.id}>
                                  <TroubleshootList data={data} type='optimization' accountId={accountId} />
                                </Box>
                              ))}
                            </Card>
                          </Box>
                        )}
                      </Box>
                    )}
                  </Box>
                )}
              </Box>
            </Box>
            {isConversationLoading && (selectedSessionId || selectedConversationId) && messages.length === 0 && <ConversationShimmer popup={popup} />}

            {isConversationInProgress && messages.length === 0 && !(isConversationLoading && (selectedSessionId || selectedConversationId)) && (
              <Box sx={{ mt: ds.space.mul(0, 5), width: '100%', minWidth: popup ? ds.space.mul(1, 100) : 0 }}>
                <ConversationLoader query={currentlyProcessingQuestion} />
              </Box>
            )}

            {/* Show not found message when conversation returns empty */}
            {conversationStatus === 'NOT_FOUND' && !isConversationLoading && messages.length === 0 && !queryPrefix && (
              <Box
                sx={{
                  display: 'flex',
                  flexDirection: 'column',
                  justifyContent: 'center',
                  alignItems: 'center',
                  py: ds.space.mul(1, 20),
                  gap: ds.space[3],
                }}
              >
                <Box
                  sx={{
                    width: ds.space[7],
                    height: ds.space[7],
                    borderRadius: '50%',
                    backgroundColor: 'var(--ds-background-200)',
                    display: 'flex',
                    alignItems: 'center',
                    justifyContent: 'center',
                  }}
                >
                  <SafeIcon src={ChatRoundedIcon} alt='not found' width={22} height={22} style={{ opacity: 0.5 }} />
                </Box>
                <Typography
                  sx={{
                    fontSize: 'var(--ds-text-title)',
                    fontWeight: 'var(--ds-font-weight-medium)',
                    color: 'var(--ds-gray-700)',
                    fontFamily: ds.font.sans,
                  }}
                >
                  Conversation not found
                </Typography>
                <Typography sx={{ fontSize: 'var(--ds-text-body)', color: 'var(--ds-gray-400)', fontFamily: ds.font.sans }}>
                  This conversation may have been deleted or is no longer available.
                </Typography>
                <Button tone='primary' size='md' sx={{ mt: ds.space[2] }} onClick={handleNewChat}>
                  Start New Conversation
                </Button>
              </Box>
            )}

            {/* Full-page chat: clear the fixed header (same height); the first question below keeps its own top margin. */}
            {hasEarlierRuns && messages.length > 0 && (
              <Box sx={{ display: 'flex', justifyContent: 'center', pt: isChatScreen && !popup ? ds.space.mul(0, 26) : 0 }}>
                <Button
                  tone='secondary'
                  size='sm'
                  loading={isLoadingEarlierRuns}
                  onClick={handleLoadEarlierRuns}
                  data-testid='conversation-load-earlier-runs'
                >
                  Load earlier runs
                </Button>
              </Box>
            )}

            <MessageStream
              messages={displayMessages}
              isProcessing={isConversationInProgress}
              isBusy={isSystemBusy}
              collapsedObj={collapsedObj}
              setCollapsedObj={setCollapsedObj}
              showFullText={showFullText}
              setShowFullText={setShowFullText}
              itemProps={{
                accountId,
                generateQuestionText,
                handleShare,
                sessionId: selectedSessionId || selectedConversationId,
                conversationId: conversationIdAtDb,
                conversationJson: rawConversation,
                getAgentTokenDataForMessage,
                getReasoningForTool,
                messageTokenData,
                handleTokenUsageHover,
                isFetchingTokenData,
                selectedModel,
                conversationStatus,
                // The bottom-anchored FollowupSheet is the primary interactive surface for the
                // active WAITING followup. The inline copy in the response body shows read-only
                // when the sheet is rendered so we don't have two interactive entry points for
                // the same question.
                followupReadOnlyKey: showFollowupSheet ? activeFollowupKey : null,
                // When a background watch reaches a terminal state, the responder
                // appends a markdown "Watch update" block to the parent message's
                // `response` column on the server. The watch poller in MessageStream
                // calls this until that block actually shows up, so we pull the fresh
                // message bodies — without it the block is in the DB but the UI keeps
                // showing the pre-terminal copy until a hard refresh.
                //
                // 'poll' rather than 'selected' deliberately. Both go through the same
                // ai_get_conversation_v3 delta fetcher, but 'selected' additionally
                // flips isLoading, clears the model picker and aborts in-flight
                // requests — a visible flash on an otherwise settled chat, and
                // self-cancelling once this runs more than once. 'poll' is inert here:
                // its one side effect, SET_ALLOW_STOP, is gated behind
                // conversationStatus === 'IN_PROGRESS' at the Stop button.
                onWatchTerminal: () => {
                  if (selectedSessionId || selectedConversationId) {
                    fetchConversation(selectedSessionId, selectedConversationId, 'poll', false);
                  }
                },
              }}
            />

            {!isSystemBusy && !popup && conversationSuggestions && conversationSuggestions.length > 0 && messages.length > 0 && (
              <Box sx={{ mb: ds.space[5], mt: ds.space[5] }}>
                <Box sx={{ display: 'flex', alignItems: 'center', mb: ds.space[2] }}>
                  <SafeIcon src={ListIcon} width={24} height={24} alt='list icon' />
                  <Typography
                    sx={{ fontSize: 'var(--ds-text-title)', color: 'var(--ds-gray-700)', fontWeight: 'var(--ds-font-weight-medium)', p: ds.space[2] }}
                  >
                    Related Questions
                  </Typography>
                </Box>
                <Box sx={{ display: 'flex', flexWrap: 'wrap' }}>
                  {conversationSuggestions.map((suggestion, idx) => {
                    const suggestionText = typeof suggestion === 'string' ? suggestion : suggestion?.message || '';
                    if (!suggestionText) {
                      return null;
                    }

                    return (
                      <Box
                        key={suggestion.id || idx}
                        sx={{
                          width: '100%',
                          p: `${ds.space[2]} 0`,
                          borderBottom: `0.5px solid ${'var(--ds-gray-200)'}`,
                          cursor: 'pointer',
                          display: 'flex',
                          alignItems: 'center',
                          justifyContent: 'space-between',
                          transition: 'all 0.3s ease',
                          animation: `fadeIn 0.6s ease ${idx * 0.15}s both`,
                          '@keyframes fadeIn': {
                            '0%': {
                              opacity: 0,
                              transform: 'translateY(4px)',
                            },
                            '100%': {
                              opacity: 1,
                              transform: 'translateY(0)',
                            },
                          },
                          '&:hover': {
                            backgroundColor: 'var(--ds-background-200)',
                          },
                        }}
                        onClick={() => {
                          setGenerateQuestionText(suggestionText);
                          setTimeout(() => {
                            handleGenerateInvestigation(suggestionText);
                          }, 100);
                        }}
                      >
                        <Text
                          value={suggestionText}
                          sx={{
                            fontSize: 'var(--ds-text-body)',
                            color: 'var(--ds-gray-700)',
                          }}
                        />
                        <SafeIcon src={ArrowRightYellowIcon} alt='arrow right icon' width={28} height={28} style={{ marginLeft: 'auto' }} />
                      </Box>
                    );
                  })}
                </Box>
              </Box>
            )}

            {(() => {
              if (!isSystemBusy || messages.length === 0 || showFollowupSheet) {
                return null;
              }
              if (!(selectedSessionId !== '' || selectedConversationId !== '' || !!currentlyProcessingQuestion)) {
                return null;
              }
              return (
                <Box
                  mb={popup ? ds.space.mul(1, 5) : ds.space.mul(0, 35)}
                  sx={{ width: '100%', minWidth: popup ? ds.space.mul(1, 100) : 0, boxSizing: 'border-box' }}
                >
                  <LiveStatusLoader liveStatus={runningLiveStatus} query={currentlyProcessingQuestion} startedAt={activeQuestionStartedAt} />
                </Box>
              );
            })()}
          </Box>
          <QuestionNavigator questions={navigatorQuestions} scrollContainerRef={scrollContainerRef} popup={popup} jumpOffset={popup ? 16 : 72} />
          {(selectedSessionId != '' || selectedConversationId != '' || !!currentlyProcessingQuestion) &&
          (conversationStatus !== 'NOT_FOUND' || queryPrefix) ? (
            <Box
              sx={{
                display: 'flex',
                flexDirection: 'column',
                ...(!popup && {
                  width: '100%',
                  // 70% of the area beside the nav, or 90% of what's left beside the history panel.
                  // This box is fixed, so its % is of the viewport and the nav width is taken out first.
                  maxWidth: isConversationListVisible
                    ? `calc((100% - ${NUBI_NAV_WIDTH_PX + CONVERSATION_LIST_WIDTH_PX}px) * 0.9)`
                    : `calc((100% - ${NUBI_NAV_WIDTH_PX}px) * 0.7)`,
                  mx: 'auto',
                  position: 'fixed',
                  bottom: 0,
                  // Starts where the message column's container starts, so both centre on the same line.
                  left: `${NUBI_NAV_WIDTH_PX}px`,
                  right: 0,
                  zIndex: 10,
                  backgroundColor: 'var(--ds-background-100)',
                  borderRadius: 'var(--ds-radius-lg) var(--ds-radius-lg) 0 0',
                  pt: ds.space[2],
                  px: 0,
                  // Same half-width shift as the scroll container above, so the two stay aligned.
                  transform: isConversationListVisible ? `translateX(${CONVERSATION_LIST_WIDTH_PX / 2}px)` : 'translateX(0)',
                  transition: 'transform 0.4s cubic-bezier(0.4, 0, 0.2, 1)',
                }),
                ...(popup && {
                  flexShrink: 0,
                  position: 'absolute',
                  bottom: 0,
                  left: ds.space.mul(1, 5),
                  right: ds.space.mul(1, 5),
                  backgroundColor: 'var(--ds-background-100)',
                  boxSizing: 'border-box',
                }),
                pb: popup ? ds.space.mul(0, 5) : 0,
              }}
            >
              {messages.length > 0 && <JumpToLatestPill scrollContainerRef={scrollContainerRef} />}
              {isConversationInProgress && messages.length > 0 && (
                <NotifyBanner visible={showNotifyBanner} onEnable={handleNotifyEnable} onDismiss={handleNotifyDismiss} />
              )}
              {showFollowupSheet && (
                <Box sx={{ pb: ds.space[2] }}>
                  <FollowupSheet
                    followup={activeWaitingFollowup}
                    accountId={accountId}
                    conversationId={conversationIdAtDb}
                    selectedModel={selectedModel}
                    selectedTierModels={selectedTierModels}
                    popup={popup}
                    onStop={handleStopInvestigation}
                    onOptimisticSubmit={(answer) => {
                      setOptimisticFollowupAnswer({ key: activeFollowupKey, answer });
                      announceFollowup('answered');
                    }}
                    onSubmitError={(message) => {
                      setOptimisticFollowupAnswer(null);
                      snackbar.error(message || 'Couldn’t submit your response. Please try again.');
                    }}
                  />
                </Box>
              )}
              {(queueSubmitError || queueActionError) && (
                <Box sx={{ mb: ds.space[2] }}>
                  <Callout tone='critical' message={queueSubmitError || queueActionError} />
                </Box>
              )}
              <QueuedMessagesBanner
                queuedMessages={displayedQueue}
                onRefresh={() => fetchConversation(selectedSessionId, conversationIdAtDb, 'poll', false)}
                onRestore={(id) => {
                  if (composerHasDraftRef.current || textareaRef.current?.value?.trim()) {
                    setQueueSubmitError('Send or clear your current draft before moving this message to the composer.');
                    return;
                  }
                  const msg = optimisticQueue.takeDraft(id);
                  if (msg) {
                    setGenerateQuestionText(msg.text);
                    setQueueImageDraft({ id: msg.id, text: msg.text, images: msg.images || [] });
                  }
                }}
                isExpanded={isQueueExpanded}
                maxQueuedMessages={maxQueuedMessages}
                // A failed turn advances the queue on the server; only a stop leaves it waiting.
                isPaused={!isConversationInProgress && ['KILLED', 'TERMINATED'].includes(conversationStatus)}
                onToggleExpanded={toggleQueueExpanded}
                onSendNow={sendNowQueuedMessage}
                onUpdate={updateQueuedMessage}
                onDelete={removeQueuedMessage}
              />
              {!showFollowupSheet && (
                <SummaryBlock
                  hideTitle
                  sx={{
                    display: 'flex',
                    alignItems: popup ? 'stretch' : 'flex-end',
                    flexDirection: popup ? 'column' : 'row',
                    backgroundColor: 'var(--ds-background-100)',
                    borderRadius: ds.radius.xl,
                    border: `1px solid var(--ds-blue-300) !important`,
                    boxShadow: '0px 2px 7px 0px #3B82F60F,0px 0px 10px -1px #3B82F638',
                    mt: 0,
                    padding: popup ? `${ds.space[3]} ${ds.space[4]}` : `${ds.space.mul(0, 5)} ${ds.space[4]}`,
                    width: '100%',
                    boxSizing: 'border-box',
                    mb: popup ? ds.space[2] : 0,
                    '& textarea': {
                      width: '100%',
                      border: 0,
                      resize: 'none',
                      boxShadow: 'none',
                      maxHeight: popup ? '30vh' : undefined,
                      '&:focus': {
                        boxShadow: 'none',
                      },
                      '&::placeholder': {
                        color: 'var(--ds-gray-400)',
                        fontSize: 'var(--ds-text-body-lg)',
                        fontWeight: 'var(--ds-font-weight-regular)',
                      },
                      '&::-webkit-scrollbar': {
                        display: 'none',
                      },
                    },
                    '& .MuiOutlinedInput-notchedOutline': {
                      border: '0 !important',
                    },
                    '& button': {
                      padding: `0 ${ds.space.mul(0, 5)} !important`,
                    },
                  }}
                >
                  <AutoSuggestTextarea
                    skillSuggestions={allSkills}
                    ref={textareaRef}
                    onDraftChange={trackComposerDraft}
                    fontSize='var(--ds-text-body)'
                    fontWeight='var(--ds-font-weight-regular)'
                    value={generateQuestionText}
                    placeholder={
                      isConversationInProgress && canQueueMessages
                        ? isMaxQueueReached
                          ? `Queue limit reached (max ${maxQueuedMessages}). Wait for tasks to complete or remove a queued message.`
                          : 'Queue a follow-up message...'
                        : 'Ask a question...'
                    }
                    maxRows={popup ? 20 : 8}
                    minRows={popup ? 1 : undefined}
                    maxLength={500000}
                    disabled={isConversationLoading || (isConversationInProgress && (!canQueueMessages || isMaxQueueReached))}
                    suggestionsAt={enabledAgents}
                    credentials={availableCredentials}
                    models={availableModels}
                    defaultModel={defaultModel}
                    selectedModel={selectedModel}
                    onModelSelect={setSelectedModel}
                    selectedTierModels={selectedTierModels}
                    onTierModelsSelect={setSelectedTierModels}
                    selectedConfig={selectedConfig}
                    onConfigSelect={setSelectedConfig}
                    onConfigClear={clearModelConfig}
                    composerConfig={extraRequestConfig}
                    // Event conversations run on the event's settings, not per-turn picks.
                    onComposerConfigChange={eventId ? undefined : setExtraRequestConfig}
                    imageSupport={imageSupport}
                    modelsLoading={!modelsLoaded}
                    imageDraft={queueImageDraft}
                    onDraftSubmitted={(id) => setQueueImageDraft((current) => (current?.id === id ? undefined : current))}
                    externalAgentsLoading={loadingAgents}
                    buttonProperties={{
                      show: true,
                      enable: !isConversationLoading && (!isConversationInProgress || (canQueueMessages && !isMaxQueueReached)),
                      onClick: (text, _config, images) => {
                        return handleGenerateInvestigation(text, images);
                      },
                      onClickStop: () => {
                        handleStopInvestigation();
                      },
                    }}
                    chatScreen={false}
                    popupInitial={popup && !!queryPrefix && messages.length === 0}
                    submitOnModEnter
                    isFollowUp={true}
                    leadingControls={composerAccountChip}
                    // Show Stop only when there's something genuinely actionable to stop:
                    // either the user has an in-flight question they initiated this session
                    // (currentlyProcessingQuestion), or the server-side conversation is
                    // strictly IN_PROGRESS (e.g. user refreshed mid-response and we want
                    // them to be able to abort). Excluding WAITING is deliberate — the
                    // useLLMInvestigationControl downgrade logic flips effectiveStatus to
                    // WAITING when a non-followup message is stuck waiting (workflow-
                    // builder leaves a scripting message like this after Approve and Build),
                    // and in that state there's no user-facing action to terminate.
                    // Also require conversationIdAtDb: the backend needs it to identify
                    // which conversation to terminate, and it lands only after the async
                    // POST → fetchConversation round-trip completes. Without it a click
                    // would fire an empty-id mutation and hit the 400 required-check.
                    allowStop={
                      allowStop &&
                      !!conversationIdAtDb &&
                      messages.length > 0 &&
                      (!!currentlyProcessingQuestion || conversationStatus === 'IN_PROGRESS')
                    }
                  />
                </SummaryBlock>
              )}
              {readOnlyNote && <Box sx={{ backgroundColor: 'var(--ds-background-100)' }}>{readOnlyNote}</Box>}
              {!popup && (
                <Box sx={{ backgroundColor: 'var(--ds-background-100)', pb: ds.space.mul(0, 3) }}>
                  <Typography
                    sx={{
                      textAlign: 'center',
                      fontSize: 'var(--ds-text-caption)',
                      fontFamily: ds.font.sans,
                      fontWeight: 'var(--ds-font-weight-regular)',
                      fontStyle: 'italic',
                      color: 'var(--ds-gray-500)',
                      pt: ds.space[1],
                    }}
                  >
                    AI-generated content may include hallucinations — double-check critical details
                  </Typography>
                </Box>
              )}
            </Box>
          ) : null}
        </Box>
        <div ref={bottomRef} />
      </Box>
    </>
  );

  return !popup ? (
    <AskNudgebeeLayout handleNewChat={() => handleNewChat()} handleToggle={handleToggle}>
      {content}
    </AskNudgebeeLayout>
  ) : (
    <Box sx={{ height: '100%', display: 'flex', flexDirection: 'column', overflow: 'hidden' }}>{content}</Box>
  );
};

KubernetesLLMResponseGenerator.propTypes = {
  accountId: PropTypes.string,
  sessionId: PropTypes.string,
  conversationId: PropTypes.string,
  eventId: PropTypes.string,
  source: PropTypes.string,
  categorySource: PropTypes.string,
  query: PropTypes.string,
  draft: PropTypes.string,
  queryPrefix: PropTypes.string,
  querySuffix: PropTypes.string,
  popup: PropTypes.bool,
  apiMode: PropTypes.oneOf(['investigate', 'workflow']),
  workflowId: PropTypes.string,
  workflowDefinition: PropTypes.object,
  newChatSignal: PropTypes.number,
  historySignal: PropTypes.number,
  historyButtonRef: PropTypes.object,
  drawerIsOpen: PropTypes.bool,
  persistLastSession: PropTypes.bool,
  onActiveSessionChange: PropTypes.func,
};

export default KubernetesLLMResponseGenerator;
