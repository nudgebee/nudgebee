import React, { useState, useEffect, useMemo, useCallback, useRef } from 'react';
import Link from 'next/link';
import { useRouter } from 'next/router';
import { Box, Typography } from '@mui/material';
import { Select } from '@ui/Select';
import { Banner } from '@ui/Banner';
import { Callout } from '@ui/Callout';
import { Button } from '@ui/Button';
import {
  ContentCopy,
  Refresh,
  ExpandMore,
  ExpandLess,
  Input as InputIcon,
  Output as OutputIcon,
  DragIndicator,
  ErrorOutline,
  AccessTime,
  Schedule,
  PlaylistPlay,
  Replay,
  StopCircleOutlined,
} from '@mui/icons-material';
import { ReactFlow, Background, Controls, MiniMap, PanOnScrollMode, type Node, type Edge, type ReactFlowInstance } from 'reactflow';
import 'reactflow/dist/style.css';
import { ds } from 'src/utils/colors';
import apiWorkflow from '@api1/workflow';
import { hasWriteAccess } from '@lib/auth';
import { parseHttpResponseBodyMessage } from 'src/utils/common';
import { Label } from '@ui/Label';
import FailedStepsMark, { type FailedStepsInfo } from './components/FailedStepsMark';
import Datetime from '@shared/format/Datetime';
import FieldRenderer from '@shared/forms/FieldRenderer';
import { Accordion } from '@ui/Accordion';
import { FormCard } from '@shared/forms/FormComponents';
import { toast as snackbar } from '@ui/Toast';
import type { WorkflowExecutionTaskResponse } from '@api1/workflow/types';
import CallWorkflowChildren from './components/CallWorkflowChildren';
import ForeachIterationChildren from './components/ForeachIterationChildren';
import { summarizeForeachIterations } from './utils/foreachIterations';
import { foldMatrixTasks } from './utils/matrixExecution';
import { sanitizeTaskId } from './utils/taskUtils';
import {
  workflowMessagingIcon,
  workflowSubWorkflowIcon,
  workflowFormatterIcon,
  workflowDatabaseIcon,
  workflowWebhookIcon,
  aiAgentIcon,
  TicketBlueIcon,
  coreOpsIcon,
  CloudUploadIcon,
  BarsBlueOutlineIcon,
  NotificationIcon1,
  PlayCircleIcon,
  IntegrationsIcon,
  LLMFunctionIcon,
  RabbitmqIcon,
  RedisLogoIcon,
  GithubIcon,
  ArgocdIcon,
  K8sIcon,
  newAwsLogo,
  ouAzure,
  ouGoogle,
} from '@assets';
import SafeIcon from '@shared/icons/SafeIcon';
import { ActionNode, TriggerNode, SwitchNode } from './nodes';
import DeletableEdge from './components/DeletableEdge';
import { convertWorkflowToReactFlow } from './utils/workflowLayoutEngine';
import ConditionalEdge from './components/ConditionalEdge';
import TriggerDetailsPanel from './components/TriggerDetailsPanel';
import ExecutionStatusBar, { type PendingApproval } from './components/ExecutionStatusBar';
import { findExecutionTaskForNode, getSwitchAncestorChain, getSwitchChildNodeIds } from './utils/templateUtils';
import { getDuration, getStatusColor, getStatusTone, isExecutionCompleted } from './utils/executionStatus';
import { getLlmSessionId, getLlmAccountId, buildAskNudgebeeHref } from './utils/llmChat';
import { resolveApprovalOptions, describePendingApproval } from './utils/approvalOptions';
import { ranWithoutApprovalText } from './components/ApprovalSkipPanel';
import { useTenantBranding } from '@hooks/useTenantBranding';

// Function to get appropriate icon based on task type (matches ActionNode.tsx exactly)
const getTaskIcon = (taskType: string) => {
  if (!taskType) {
    return workflowSubWorkflowIcon?.default || workflowSubWorkflowIcon;
  } // Default fallback

  // First, check for specific task icons
  const specificTaskIcons: { [key: string]: any } = {
    // Cloud providers
    'cloud.aws.cli': newAwsLogo,
    'cloud.azure.cli': ouAzure,
    'cloud.gcp.cli': ouGoogle,
    'cloud.k8s.cli': K8sIcon,

    // Message queues
    'mq.rabbitmqadmin.cli': RabbitmqIcon,

    // Databases
    'dbms.redis.cli': RedisLogoIcon,

    // Source control
    'scm.github.cli': GithubIcon,

    // CI/CD
    'cicd.argocd.cli': ArgocdIcon,
  };

  // Return specific task icon if available
  if (specificTaskIcons[taskType]) {
    return specificTaskIcons[taskType];
  }

  // Fall back to category-based icons
  const prefix = taskType.split('.')[0];
  const categoryMap: { [key: string]: any } = {
    cloud: CloudUploadIcon,
    dbms: workflowDatabaseIcon?.default || workflowDatabaseIcon,
    notifications: NotificationIcon1,
    observability: BarsBlueOutlineIcon,
    scripting: PlayCircleIcon,
    integrations: workflowWebhookIcon?.default || workflowWebhookIcon,
    tickets: TicketBlueIcon,
    llm: aiAgentIcon,
    data: workflowFormatterIcon?.default || workflowFormatterIcon,
    core: coreOpsIcon,
    cicd: IntegrationsIcon,
    mq: workflowMessagingIcon?.default || workflowMessagingIcon,
    scm: LLMFunctionIcon,
  };

  return categoryMap[prefix] || '📦'; // Default for 'Other' operations (matches nodeCategories.ts line 48)
};

// Utility to generate a unique, stable key for each execution task.
// Consolidates task identification logic into a single function to avoid
// inconsistent keying across taskMap, ghost nodes, selection, and auto-select.
const getTaskKey = (task: WorkflowExecutionTaskResponse, index: number): string => {
  return task.id || `${task.type || 'task'}-${index}`;
};

interface ExecutionData extends FailedStepsInfo {
  id: string;
  status: 'COMPLETE' | 'COMPLETE_WITH_ERROR' | 'SCHEDULED' | 'IN_PROGRESS' | 'FAILED' | 'SKIPPED' | 'RUNNING' | 'COMPLETED';
  close_time?: string;
  start_time?: string;
  parent_workflow_id?: string;
  trigger_type?: string;
  triggered_by?: string;
  workflow_id?: string;
  error?: string;
  version?: number;
  version_number?: number;
}

interface ExecutionsViewProps {
  workflowId: string;
  accountId: string;
  executions: ExecutionData[];
  loading: boolean;
  onRefresh: (reset?: boolean) => void;
  taskDefinitions: any[];
  // Canvas props
  editorNodes: Node[];
  editorEdges: Edge[];
  // Optional pagination props
  hasMore?: boolean;
  hasPrevious?: boolean;
  loadingMore?: boolean;
  onNext?: () => void;
  onPrevious?: () => void;
  // Optional filter props
  selectedStatus?: string;
  onStatusChange?: (status: string) => void;
  // When the parent (e.g. Run-live flow) wants this view to auto-select a
  // specific execution as soon as the next refresh lands. Same plumbing as
  // the Retry flow: the value is pushed into pendingSelectionRef and the
  // existing execution-list effect picks it up on the next refresh.
  pendingExecutionId?: string;
  onPendingExecutionConsumed?: () => void;
}

// Node types for the execution canvas (read-only, same as editor)
const executionNodeTypes = {
  trigger: TriggerNode,
  action: ActionNode,
  switch: SwitchNode,
};

const executionEdgeTypes = {
  smoothstep: DeletableEdge,
  conditional: ConditionalEdge,
};

const ExecutionsView: React.FC<ExecutionsViewProps> = ({
  workflowId,
  accountId,
  executions: executionsFromList,
  loading,
  onRefresh,
  taskDefinitions,
  editorNodes,
  editorEdges,
  hasMore = false,
  hasPrevious = false,
  loadingMore = false,
  onNext,
  onPrevious,
  selectedStatus = 'All',
  onStatusChange,
  pendingExecutionId,
  onPendingExecutionConsumed,
}) => {
  const router = useRouter();
  // One-shot consumer of `?executionId=…` deep-link. `router.query` is empty on
  // first render in Next.js (hydration / static optimization), so we track the
  // id in state and capture it via effect once the query is populated. Cleared
  // after we consume it so later list refreshes don't override manual clicks.
  const [deepLinkExecutionId, setDeepLinkExecutionId] = useState<string | null>(null);
  useEffect(() => {
    if (typeof router.query.executionId === 'string' && router.query.executionId) {
      setDeepLinkExecutionId(router.query.executionId);
    }
  }, [router.query.executionId]);
  // A deep-linked execution can be older than the newest page the list hook
  // fetched (it pages 10 at a time), in which case it simply isn't in the
  // list and the deep link would silently resolve to the newest run instead.
  // Such an execution is fetched standalone and pinned to the top of the list.
  const [pinnedExecution, setPinnedExecution] = useState<ExecutionData | null>(null);
  const executions = useMemo(
    () =>
      pinnedExecution && !executionsFromList.some((exec) => exec.id === pinnedExecution.id)
        ? [pinnedExecution, ...executionsFromList]
        : executionsFromList,
    [executionsFromList, pinnedExecution]
  );
  const [selectedExecution, setSelectedExecution] = useState<ExecutionData | null>(null);
  const [selectedTask, setSelectedTask] = useState<string | null>(null);
  const [executionTasks, setExecutionTasks] = useState<WorkflowExecutionTaskResponse[]>([]);
  // Tracks which execution's tasks are currently in `executionTasks`. Used to gate
  // rendering so we never show one execution's tasks on another's canvas during
  // switch/refresh (prevents the appear/disappear bug without eagerly clearing).
  const [loadedExecutionId, setLoadedExecutionId] = useState<string | null>(null);
  const [tasksLoading, setTasksLoading] = useState(false);
  const [retriggerLoading, setRetriggerLoading] = useState(false);
  const [cancelLoading, setCancelLoading] = useState(false);
  const [approvalLoading, setApprovalLoading] = useState<string | null>(null);
  const pendingSelectionRef = useRef<string | null>(null);
  // Set when the user applies a status/version filter, which deselects everything.
  // Without it the auto-select effect below re-picks executions[0] on the very next
  // list refresh (status refetch, or the 4s poll) and the deselection never sticks.
  const skipAutoSelectRef = useRef(false);
  const [highlightedExecutionId, setHighlightedExecutionId] = useState<string | null>(null);
  const [inlineOutputViewMode, setInlineOutputViewMode] = useState<'json' | 'formatted'>('formatted');
  const [inlineInputViewMode, setInlineInputViewMode] = useState<'json' | 'formatted'>('formatted');
  const [loadedExecutionData, setLoadedExecutionData] = useState<any>(null);
  // Same guard as `effectiveTasks`, one level up: the detail payload is only ever
  // read when it belongs to the execution currently selected. Switching executions
  // leaves the previous payload in state until the new fetch lands, and every
  // consumer below (canvas, version strip, provenance banners, inputs/outputs,
  // error panels) would otherwise render the previous run's data in the meantime.
  const executionData = loadedExecutionData?.id === selectedExecution?.id ? loadedExecutionData : null;
  const [logsExpanded, setLogsExpanded] = useState(false);
  const reactFlowInstanceRef = useRef<ReactFlowInstance | null>(null);
  const canvasContainerRef = useRef<HTMLDivElement | null>(null);
  const [rightPanelWidth, setRightPanelWidth] = useState(700);
  const isResizingRef = useRef(false);
  // Mirrors selectedExecution.id so async fetches can detect if the user switched
  // executions mid-flight and drop the stale response.
  const selectedExecutionIdRef = useRef<string | null>(null);
  const isMountedRef = useRef(true);

  useEffect(() => {
    selectedExecutionIdRef.current = selectedExecution?.id || null;
  }, [selectedExecution?.id]);

  useEffect(() => {
    isMountedRef.current = true;
    return () => {
      isMountedRef.current = false;
    };
  }, []);

  const RIGHT_PANEL_MIN_WIDTH = 400;
  const RIGHT_PANEL_MAX_WIDTH = 900;

  const handleResizeMouseDown = useCallback(
    (e: React.MouseEvent) => {
      e.preventDefault();
      isResizingRef.current = true;
      const startX = e.clientX;
      const startWidth = rightPanelWidth;

      const onMouseMove = (moveEvent: MouseEvent) => {
        if (!isResizingRef.current) return;
        const delta = startX - moveEvent.clientX;
        const newWidth = Math.min(RIGHT_PANEL_MAX_WIDTH, Math.max(RIGHT_PANEL_MIN_WIDTH, startWidth + delta));
        setRightPanelWidth(newWidth);
      };

      const onMouseUp = () => {
        isResizingRef.current = false;
        document.removeEventListener('mousemove', onMouseMove);
        document.removeEventListener('mouseup', onMouseUp);
        document.body.style.cursor = '';
        document.body.style.userSelect = '';
        // Auto-adjust ReactFlow viewport after resize completes
        if (reactFlowInstanceRef.current) {
          setTimeout(() => {
            reactFlowInstanceRef.current?.fitView({
              padding: 0.15,
              maxZoom: 0.9,
              minZoom: 0.75,
              duration: 300,
            });
          }, 50);
        }
      };

      document.body.style.cursor = 'col-resize';
      document.body.style.userSelect = 'none';
      document.addEventListener('mousemove', onMouseMove);
      document.addEventListener('mouseup', onMouseUp);
    },
    [rightPanelWidth]
  );

  const { assistantName, nubiIconUrl } = useTenantBranding();

  // When the parent passes a new pendingExecutionId, queue it for the next
  // refresh. The existing executions-list effect at line ~275 already drains
  // pendingSelectionRef for the Retry flow; we just feed it.
  useEffect(() => {
    if (pendingExecutionId) {
      pendingSelectionRef.current = pendingExecutionId;
    }
  }, [pendingExecutionId]);

  // Resolve a deep-linked execution that isn't on the currently loaded page.
  // Attempted once per id — a miss (deleted / retention-expired run) must not
  // retry on every list refresh.
  const deepLinkFetchAttemptedRef = useRef<string | null>(null);
  useEffect(() => {
    if (!deepLinkExecutionId || !workflowId || !accountId) return;
    if (executions.some((exec) => exec.id === deepLinkExecutionId)) return;
    if (deepLinkFetchAttemptedRef.current === deepLinkExecutionId) return;
    deepLinkFetchAttemptedRef.current = deepLinkExecutionId;

    (async () => {
      try {
        const response: any = await apiWorkflow.getWorkflowExecution(accountId, workflowId, deepLinkExecutionId);
        if (!isMountedRef.current) return;
        const execution = response?.data?.workflow_get_execution;
        if (!execution?.id) return;
        setPinnedExecution({
          id: execution.id,
          status: execution.status,
          start_time: execution.start_time,
          close_time: execution.close_time,
          parent_workflow_id: execution.parent_workflow_id,
          triggered_by: execution.triggered_by,
          workflow_id: execution.workflow_id,
          error: execution.error,
          version_number: execution.version_number,
          version: execution.version_number,
          failed_step_count: execution.failed_step_count,
          first_failed_step: execution.first_failed_step,
          first_failed_step_error: execution.first_failed_step_error,
        });
      } catch (error) {
        console.error('Error resolving deep-linked execution:', error);
      }
    })();
  }, [deepLinkExecutionId, executions, workflowId, accountId]);

  // Track previous execution list identity to detect actual data refreshes (not just reference changes)
  const prevExecutionIdsRef = useRef<string>('');

  // Auto-select first execution on mount or when executions change
  useEffect(() => {
    prevExecutionIdsRef.current = executions.map((e) => e.id).join(',');

    if (executions.length > 0) {
      // Check if we have a pending execution to select (from retry or Run live)
      if (pendingSelectionRef.current) {
        const targetExecution = executions.find((exec) => exec.id === pendingSelectionRef.current);
        if (targetExecution) {
          skipAutoSelectRef.current = false;
          setSelectedExecution(targetExecution);
          setHighlightedExecutionId(targetExecution.id);
          setSelectedTask(null);
          pendingSelectionRef.current = null;
          onPendingExecutionConsumed?.();
          return;
        }
        // Not found (filters/pagination) - clear and fall through to default
        pendingSelectionRef.current = null;
        onPendingExecutionConsumed?.();
      }

      // One-shot deep-link via `?executionId=...` from the Investigate page.
      if (deepLinkExecutionId) {
        const target = executions.find((exec) => exec.id === deepLinkExecutionId);
        if (target) {
          skipAutoSelectRef.current = false;
          setDeepLinkExecutionId(null);
          setSelectedExecution(target);
          setHighlightedExecutionId(target.id);
          setSelectedTask(null);
          return;
        }
      }

      // A filter was just applied: stay deselected until the user picks a row.
      if (skipAutoSelectRef.current) return;

      // Default: select first if none selected or current not in list
      if (!selectedExecution || !executions.find((exec) => exec.id === selectedExecution.id)) {
        setSelectedExecution(executions[0]);
        setSelectedTask(null);
      }
    } else {
      setSelectedExecution(null);
      setSelectedTask(null);
      setExecutionTasks([]);
      setLoadedExecutionData(null);
      setLoadedExecutionId(null);
      pendingSelectionRef.current = null;
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [executions, deepLinkExecutionId]);

  // Clear highlight animation after 2.5 seconds
  useEffect(() => {
    if (highlightedExecutionId) {
      const timer = setTimeout(() => {
        setHighlightedExecutionId(null);
      }, 2500);
      return () => clearTimeout(timer);
    }
  }, [highlightedExecutionId]);

  // Fetch tasks when execution is selected
  useEffect(() => {
    if (selectedExecution && workflowId && accountId) {
      fetchExecutionTasks(selectedExecution.id);
    }
  }, [selectedExecution?.id, workflowId, accountId]);

  // Poll execution list when any execution is in a running state
  const hasRunningExecution = executions.some((e) => !isExecutionCompleted(e.status));
  const listPollingRef = useRef<ReturnType<typeof setInterval> | null>(null);
  useEffect(() => {
    if (listPollingRef.current) {
      clearInterval(listPollingRef.current);
      listPollingRef.current = null;
    }

    if (!hasRunningExecution) return;

    listPollingRef.current = setInterval(() => {
      onRefresh(false);
    }, 4000);

    return () => {
      if (listPollingRef.current) {
        clearInterval(listPollingRef.current);
        listPollingRef.current = null;
      }
    };
  }, [hasRunningExecution]);

  // Poll execution tasks when the selected execution is running
  const taskPollingRef = useRef<ReturnType<typeof setInterval> | null>(null);
  // Execution we were polling as a live run — tells "this run just finished" apart from
  // "the user selected a run that was already finished".
  const wasLivePollingRef = useRef<string | null>(null);
  useEffect(() => {
    if (taskPollingRef.current) {
      clearInterval(taskPollingRef.current);
      taskPollingRef.current = null;
    }

    if (!selectedExecution || !workflowId || !accountId) {
      // Deselecting drops the live run: keeping its id would fire a redundant fetch if the
      // user re-selects it after it finished.
      wasLivePollingRef.current = null;
      return;
    }
    if (isExecutionCompleted(selectedExecution.status)) {
      // Polling stops here, so a run that just went terminal (e.g. cancelled) would keep
      // its pre-cancel tasks — including an approval still badged SCHEDULED (#36358).
      if (wasLivePollingRef.current === selectedExecution.id) {
        fetchExecutionTasks(selectedExecution.id, true);
      }
      wasLivePollingRef.current = null;
      return;
    }
    wasLivePollingRef.current = selectedExecution.id;

    taskPollingRef.current = setInterval(() => {
      fetchExecutionTasks(selectedExecution.id, true);
    }, 4000);

    return () => {
      if (taskPollingRef.current) {
        clearInterval(taskPollingRef.current);
        taskPollingRef.current = null;
      }
    };
  }, [selectedExecution?.id, selectedExecution?.status]);

  const fetchExecutionTasks = async (executionId: string, isPolling = false) => {
    try {
      if (!isPolling) setTasksLoading(true);

      const response: any = await apiWorkflow.getWorkflowExecution(accountId, workflowId, executionId);

      // Drop stale responses: the user switched execution (or unmounted) mid-flight.
      // Rendering is gated by `loadedExecutionId` so we don't need to clear state.
      if (!isMountedRef.current || selectedExecutionIdRef.current !== executionId) return;

      const errorMessage = parseHttpResponseBodyMessage(response);
      if (errorMessage) {
        console.error('Failed to fetch execution tasks:', errorMessage);
        return;
      }

      const execution = response.data?.workflow_get_execution;
      const tasks = execution?.tasks || [];
      setLoadedExecutionData(execution);
      setExecutionTasks(tasks);
      setLoadedExecutionId(executionId);

      // Update the selected execution's status from the API response
      if (execution?.status) {
        setSelectedExecution((prev) =>
          prev && prev.id === executionId ? { ...prev, status: execution.status, close_time: execution.close_time } : prev
        );
      }
    } catch (error) {
      console.error('Error fetching execution tasks:', error);
    } finally {
      if (!isPolling && isMountedRef.current) setTasksLoading(false);
    }
  };

  // Applying a filter invalidates whatever run is on screen: the selected execution
  // may not even be in the filtered list, and its loaded definition/tasks would keep
  // rendering on the canvas under a version label that no longer matches. Drop all of
  // it and stay deselected until the user picks a row.
  const clearExecutionSelection = useCallback(() => {
    setSelectedExecution(null);
    // Set directly rather than waiting on the syncing effect, so an in-flight
    // fetchExecutionTasks response is dropped by its stale-response guard.
    selectedExecutionIdRef.current = null;
    setSelectedTask(null);
    setExecutionTasks([]);
    setLoadedExecutionData(null);
    setLoadedExecutionId(null);
    setTasksLoading(false);
    setHighlightedExecutionId(null);
    pendingSelectionRef.current = null;
    // A pinned deep-link is prepended to the list regardless of the status filter,
    // and its id would be re-selected by the deep-link branch on the next refresh.
    setPinnedExecution(null);
    setDeepLinkExecutionId(null);
    skipAutoSelectRef.current = true;
  }, []);

  const copyToClipboard = (text: string, label: string) => {
    navigator.clipboard.writeText(text).then(() => {
      snackbar.success(`${label} copied to clipboard`);
    });
  };

  const [selectedVersion, setSelectedVersion] = useState<string>('All');

  const distinctVersions = useMemo(() => {
    const versions = new Set<string>();
    executions.forEach((execution: any) => {
      const v = execution.version_number ?? execution.version;
      if (v != null) {
        versions.add(v.toString());
      }
    });
    return Array.from(versions).sort((a, b) => Number(b) - Number(a));
  }, [executions]);

  useEffect(() => {
    if (selectedVersion !== 'All' && !distinctVersions.includes(selectedVersion)) {
      setSelectedVersion('All');
    }
  }, [distinctVersions, selectedVersion]);

  const filteredExecutions = useMemo(() => {
    return executions.filter((execution: any) => {
      if (selectedVersion === 'All') return true;
      const v = execution.version_number ?? execution.version;
      return v?.toString() === selectedVersion;
    });
  }, [executions, selectedVersion]);

  const handleRefresh = () => {
    pendingSelectionRef.current = null;
    skipAutoSelectRef.current = false;
    setSelectedTask(null);
    onRefresh();
  };

  const handleRetrigger = async () => {
    if (!selectedExecution || !workflowId || !accountId) {
      return;
    }

    try {
      setRetriggerLoading(true);
      const response: any = await apiWorkflow.retriggerExecution({
        account_id: accountId,
        workflow_id: workflowId,
        execution_id: selectedExecution.id,
      });

      const errorMessage = parseHttpResponseBodyMessage(response);
      if (errorMessage) {
        snackbar.error(`Failed to retry execution: ${errorMessage}`);
        return;
      }

      const newExecutionId = response.data?.workflow_replay_execution?.execution_id;
      if (newExecutionId) {
        snackbar.success(`Execution restarted successfully`);
        // Store the new execution ID for auto-selection after refresh
        pendingSelectionRef.current = newExecutionId;
        // Refresh the executions list to show the new execution
        onRefresh();
      } else {
        snackbar.error('Failed to retry execution');
      }
    } catch (error) {
      console.error('Error retriggering execution:', error);
      snackbar.error('Failed to retry execution');
    } finally {
      setRetriggerLoading(false);
    }
  };

  // Helper to check if execution can be cancelled (still in progress)
  const isExecutionCancellable = (status: string) => {
    const cancellableStatuses = ['RUNNING', 'IN_PROGRESS', 'SCHEDULED', 'QUEUED'];
    return cancellableStatuses.includes(status.toUpperCase());
  };

  const handleCancel = async () => {
    if (!selectedExecution || !workflowId || !accountId) return;
    try {
      setCancelLoading(true);
      const response: any = await apiWorkflow.cancelExecution({
        account_id: accountId,
        id: workflowId,
        execution_id: selectedExecution.id,
      });
      const errorMessage = parseHttpResponseBodyMessage(response);
      if (errorMessage) {
        snackbar.error(`Failed to cancel execution: ${errorMessage}`);
        return;
      }
      const cancelMsg = response?.data?.workflow_cancel_execution?.message;
      if (cancelMsg?.toLowerCase().includes('workflow execution canceled successfully')) {
        snackbar.success(cancelMsg);
      } else {
        snackbar.error(cancelMsg || 'Failed to cancel execution');
      }
      onRefresh();
    } catch {
      snackbar.error('Failed to cancel execution');
    } finally {
      setCancelLoading(false);
    }
  };

  const handleCompleteApproval = async (taskId: string, status: string, comments?: string) => {
    if (!selectedExecution || !workflowId || !accountId || !taskId) return;
    const loadingKey = `${taskId}:${status}`;
    try {
      setApprovalLoading(loadingKey);
      const response: any = await apiWorkflow.completeApproval({
        account_id: accountId,
        workflow_id: workflowId,
        execution_id: selectedExecution.id,
        task_id: taskId,
        status,
        comments,
      });
      const errorMessage = parseHttpResponseBodyMessage(response);
      if (errorMessage) {
        snackbar.error(`Failed to record approval: ${errorMessage}`);
        return;
      }
      snackbar.success(`Approval recorded as "${status}"`);
      onRefresh();
    } catch (error) {
      console.error('Error completing approval:', error);
      snackbar.error('Failed to record approval');
    } finally {
      setApprovalLoading(null);
    }
  };

  // Helper function to map execution status
  const mapExecutionStatus = (status: string | undefined) => {
    const statusUpper = status?.toUpperCase() || '';
    if (statusUpper === 'COMPLETED' || statusUpper === 'COMPLETE') {
      return 'COMPLETED';
    } else if (statusUpper === 'FAILED' || statusUpper === 'ERROR' || statusUpper === 'TIMED_OUT') {
      return 'FAILED';
    } else if (statusUpper === 'RUNNING' || statusUpper === 'IN_PROGRESS') {
      return 'RUNNING';
    } else if (statusUpper === 'SKIPPED') {
      return 'SKIPPED';
    } else if (statusUpper === 'SCHEDULED' || statusUpper === 'QUEUED') {
      return 'PENDING';
    } else if (statusUpper === 'CANCELED' || statusUpper === 'CANCELLED') {
      return 'CANCELED';
    }
    return statusUpper || undefined;
  };

  // A terminal run has nothing in progress and nothing awaiting a human — it gates both
  // the progress pill and the approval form (#36358).
  const isSelectedExecutionLive = !!selectedExecution && !isExecutionCompleted(selectedExecution.status);

  // Only use tasks when they belong to the currently selected execution.
  // Prevents stale tasks of a previous execution from overlaying the canvas
  // while a new execution's tasks are still loading.
  const effectiveTasks = useMemo(
    () => (loadedExecutionId && loadedExecutionId === selectedExecution?.id ? executionTasks : []),
    [loadedExecutionId, selectedExecution?.id, executionTasks]
  );

  // Render against the execution's own definition whenever the backend
  // returned one — never the parent's draft. `version` = exact published
  // snapshot, `draft_run` = exact draft that ran via "Run current" (recovered
  // from Temporal history), `legacy_live_snapshot` = best-effort for pre-V741
  // executions (the live snapshot at backfill time). Only fall back to
  // editorNodes when even the live snapshot is unavailable (`live_fallback`).
  const executionDefinitionGraph = useMemo<{ nodes: Node[]; edges: Edge[] }>(() => {
    // Nothing selected (right after a filter was applied), or the selected
    // execution's detail hasn't landed yet (switching executions): render an
    // empty canvas. The editor fallback below would otherwise paint the current
    // draft, which reads as "this is the execution's graph" when it isn't.
    if (!selectedExecution?.id || !executionData) return { nodes: [], edges: [] };
    const usableSnapshot =
      executionData?.definition &&
      (executionData.definition_source === 'version' ||
        executionData.definition_source === 'draft_run' ||
        executionData.definition_source === 'legacy_live_snapshot');
    if (usableSnapshot) {
      try {
        const { nodes, edges } = convertWorkflowToReactFlow(executionData.definition, {}, taskDefinitions);
        return { nodes, edges };
      } catch (err) {
        console.error('Failed to convert execution definition to ReactFlow:', err);
      }
    }
    return { nodes: editorNodes, edges: editorEdges };
  }, [
    selectedExecution?.id,
    executionData?.id,
    executionData?.definition,
    executionData?.definition_source,
    editorNodes,
    editorEdges,
    taskDefinitions,
  ]);

  const overlayBaseNodes = executionDefinitionGraph.nodes;
  const overlayBaseEdges = executionDefinitionGraph.edges;

  // When the selected execution changes, re-fit the viewport so the (possibly
  // historical) definition layout is visible. The instance ref already exists
  // for the editor canvas. fitView with a small delay lets ReactFlow finish
  // measuring the newly-injected nodes.
  useEffect(() => {
    if (!selectedExecution?.id || !reactFlowInstanceRef.current) return;
    const tid = setTimeout(() => {
      reactFlowInstanceRef.current?.fitView({ padding: 0.15, maxZoom: 0.9, minZoom: 0.5, duration: 250 });
    }, 80);
    return () => clearTimeout(tid);
  }, [selectedExecution?.id, executionDefinitionGraph.nodes.length]);

  // Matrix tasks run as `<id>-<n>` children; fold them under the node's own id (#43784).
  const displayTasks = useMemo(
    () =>
      foldMatrixTasks(
        effectiveTasks,
        overlayBaseNodes.map((n) => ({ id: n.data?.taskConfig?.id || sanitizeTaskId(n.id), matrix: n.data?.taskConfig?.matrix }))
      ),
    [effectiveTasks, overlayBaseNodes]
  );

  const executionOverlayNodes: Node[] = useMemo(() => {
    const taskMap = new Map<string, WorkflowExecutionTaskResponse>();
    displayTasks.forEach((task) => {
      if (task.id) {
        // Primary: use task.id (unique per task, matches editor node IDs)
        taskMap.set(task.id, task);
      } else if (task.type && !taskMap.has(task.type)) {
        // Fallback: use task.type only for the first task with this type
        // to avoid overwriting when multiple tasks share the same type
        taskMap.set(task.type, task);
      }
    });

    // If no base nodes but we have execution tasks, create ghost nodes for all tasks
    if (!overlayBaseNodes || overlayBaseNodes.length === 0) {
      if (displayTasks.length === 0) return [];

      // Create ghost nodes for all execution tasks when workflow is empty
      return displayTasks.map((task, index) => {
        const taskId = getTaskKey(task, index);
        return {
          id: taskId,
          type: 'action',
          position: { x: 400, y: 150 + index * 180 },
          data: {
            description: task.type || 'Deleted Task',
            taskConfig: { type: task.type },
            executionStatus: mapExecutionStatus(task.status),
            executionDuration: getDuration(task.start_time, task.end_time),
            isDeleted: true, // Mark as deleted for visual styling
          },
          selected: taskId === selectedTask,
        };
      });
    }

    // Track which base node IDs exist
    const baseNodeIds = new Set(overlayBaseNodes.map((n) => n.id));
    // Also track base node task types for fallback matching (e.g., core.switch → switch node)
    const baseNodeTaskTypes = new Set(overlayBaseNodes.filter((n) => n.data?.taskConfig?.type).map((n) => n.data.taskConfig.type));

    // Collect IDs of tasks that were successfully matched to a base node (direct or via switch
    // rename). These must NOT be emitted as "deleted task" ghost nodes later — that's what caused
    // switch children to appear as deleted tasks when the base node was actually present.
    const matchedExecutionTaskIds = new Set<string>();

    // Map existing base nodes with execution data.
    // Triggers are workflow definition, not tasks — they never get execution overlays.
    // When nothing about a node changes we return the original reference so ReactFlow
    // can skip re-rendering it (fixes the trigger flicker during polling).
    const mappedNodes = overlayBaseNodes.map((node) => {
      const isSelected = node.id === selectedTask;

      if (node.type === 'trigger') {
        // Editor trigger nodes from convertWorkflowToReactFlow never set `selected`, so
        // `node.selected` is `undefined` on every render. Strict-equality with a boolean
        // always fails, causing this pass-through to produce a new object reference on
        // every overlay recomputation. ReactFlow treats the new ref as a changed node,
        // wipes its measured width/height, and renders it with `visibility: hidden` until
        // the ResizeObserver re-measures. When overlay recomputes faster than measurement
        // completes (execution switch + auto-select + task click in quick succession),
        // the trigger stays hidden. Normalize with `!!` so unchanged selection returns
        // the stable ref.
        const currentSelected = !!node.selected;
        return currentSelected === isSelected ? node : { ...node, selected: isSelected };
      }

      const match = findExecutionTaskForNode(node, overlayBaseNodes, overlayBaseEdges, taskMap);
      const execTask = match?.task;
      if (match) matchedExecutionTaskIds.add(match.matchedId);
      const hasAnyTasks = displayTasks.length > 0;
      const nextStatus = execTask ? mapExecutionStatus(execTask.status) : hasAnyTasks ? 'PENDING' : undefined;
      const nextDuration = execTask ? getDuration(execTask.start_time, execTask.end_time) : undefined;

      // Stable-reference short-circuit: no execution data and selection unchanged.
      // `!!` normalizes undefined -> false so the compare actually short-circuits
      // (see the trigger branch above for the same rationale).
      if (!execTask && !hasAnyTasks && !!node.selected === isSelected && !node.data?.executionStatus) {
        return node;
      }

      const newData = { ...node.data };
      if (nextStatus !== undefined) {
        newData.executionStatus = nextStatus;
      } else {
        delete newData.executionStatus;
      }
      if (nextDuration !== undefined) {
        newData.executionDuration = nextDuration;
      } else {
        delete newData.executionDuration;
      }

      // Foreach iteration progress ("{done}/{total} iterations" pill on the
      // canvas node). Suppressed for skipped runs — no iterations happened.
      const iterationSummary =
        execTask && (node.data?.taskConfig?.type === 'core.foreach' || (execTask as any).isMatrix) && nextStatus !== 'SKIPPED'
          ? summarizeForeachIterations((execTask as any).children)
          : null;
      if (iterationSummary) {
        newData.executionIterations = iterationSummary;
      } else {
        delete newData.executionIterations;
      }

      return {
        ...node,
        data: newData,
        selected: isSelected,
      };
    });

    // Find execution tasks that don't have a corresponding base node (deleted nodes)
    const deletedTaskNodes: Node[] = [];
    const maxY = Math.max(...overlayBaseNodes.map((n) => n.position.y), 0);

    displayTasks.forEach((task, index) => {
      // A task that was already matched to a base node (possibly via switch rename) is NOT deleted.
      if (task.id && matchedExecutionTaskIds.has(task.id)) return;
      // Check if this task matches any base node by id, or by task type as fallback
      const matchesBaseNode =
        (task.id && baseNodeIds.has(task.id)) || (task.type && baseNodeIds.has(task.type)) || (task.type && baseNodeTaskTypes.has(task.type));
      if (!matchesBaseNode) {
        // This task was deleted from the workflow - create a ghost node
        const taskId = getTaskKey(task, index);
        deletedTaskNodes.push({
          id: taskId,
          type: 'action',
          position: { x: 400, y: maxY + 180 + deletedTaskNodes.length * 180 },
          data: {
            description: task.type || 'Deleted Task',
            taskConfig: { type: task.type },
            executionStatus: mapExecutionStatus(task.status),
            executionDuration: getDuration(task.start_time, task.end_time),
            isDeleted: true, // Mark as deleted for visual styling
          },
          selected: taskId === selectedTask,
        });
      }
    });

    return [...mappedNodes, ...deletedTaskNodes];
  }, [overlayBaseNodes, overlayBaseEdges, displayTasks, selectedTask]);

  // Handle node click on canvas
  const onNodeClick = useCallback((_event: any, node: Node) => {
    setSelectedTask(node.id);
    setInlineInputViewMode('formatted');
    setInlineOutputViewMode('formatted');
    setLogsExpanded(false);
  }, []);

  const onPaneClick = useCallback(() => {
    setSelectedTask(null);
  }, []);

  // Get selected task data (cast to any for dynamic fields like input).
  // selectedTask is an editor node id when the user clicked a canvas node, so resolve through
  // findExecutionTaskForNode to pick up switch-renamed children and switch parents. For ghost
  // (deleted) nodes there is no editor node — fall back to a raw task-key lookup.
  const selectedTaskData: any = useMemo(() => {
    if (!selectedTask) return null;
    const editorNode = overlayBaseNodes.find((n) => n.id === selectedTask);
    if (editorNode) {
      const taskMap = new Map<string, WorkflowExecutionTaskResponse>();
      displayTasks.forEach((task) => {
        if (task.id) {
          taskMap.set(task.id, task);
        } else if (task.type && !taskMap.has(task.type)) {
          taskMap.set(task.type, task);
        }
      });
      return findExecutionTaskForNode(editorNode, overlayBaseNodes, overlayBaseEdges, taskMap)?.task ?? null;
    }
    return displayTasks.find((t, i) => getTaskKey(t, i) === selectedTask) || null;
  }, [selectedTask, displayTasks, overlayBaseNodes, overlayBaseEdges]);

  // Detect when a trigger node is selected (trigger nodes don't have execution tasks)
  const selectedTriggerNode: Node | null = useMemo(() => {
    if (!selectedTask || selectedTaskData) return null;
    const node = executionOverlayNodes.find((n) => n.id === selectedTask);
    return node?.type === 'trigger' ? node : null;
  }, [selectedTask, selectedTaskData, executionOverlayNodes]);

  // Context for the detail-panel header: when the matched task was renamed by a switch ancestor
  // (or is inherited by the switch parent), the raw task.id from the executor is opaque
  // (e.g. "core_switch-core_print-1-1"). Show the editor-node id the user actually clicked, plus
  // a small label explaining the relationship, so the Executions view reads naturally.
  const selectedTaskContext = useMemo<{ displayId: string; contextLabel?: string } | null>(() => {
    if (!selectedTask || !selectedTaskData) return null;
    const editorNode = overlayBaseNodes.find((n) => n.id === selectedTask);
    if (!editorNode) return null;

    if (editorNode.type === 'switch') {
      const taskMap = new Map<string, WorkflowExecutionTaskResponse>();
      displayTasks.forEach((task) => {
        if (task.id) {
          taskMap.set(task.id, task);
        } else if (task.type && !taskMap.has(task.type)) {
          taskMap.set(task.type, task);
        }
      });
      const takenChildId = getSwitchChildNodeIds(editorNode.id, overlayBaseEdges).find((cid) => {
        const childNode = overlayBaseNodes.find((n) => n.id === cid);
        return childNode
          ? findExecutionTaskForNode(childNode, overlayBaseNodes, overlayBaseEdges, taskMap)?.matchedId === selectedTaskData.id
          : false;
      });
      return { displayId: editorNode.id, contextLabel: takenChildId ? `Showing branch: ${takenChildId}` : undefined };
    }

    const ancestors = getSwitchAncestorChain(editorNode.id, overlayBaseNodes, overlayBaseEdges);
    if (ancestors.length > 0) {
      return { displayId: editorNode.id, contextLabel: `Branch of switch: ${ancestors[ancestors.length - 1]}` };
    }
    return { displayId: editorNode.id };
  }, [selectedTask, selectedTaskData, displayTasks, overlayBaseNodes, overlayBaseEdges]);

  // Renders formatted field content or falls back to raw JSON
  // Renders trigger panel or empty placeholder when no task is selected
  const renderDetailPanelFallback = () => {
    if (selectedTriggerNode) {
      return (
        <TriggerDetailsPanel
          triggerNode={selectedTriggerNode}
          executionData={executionData}
          selectedExecution={selectedExecution}
          getDuration={getDuration}
          copyToClipboard={copyToClipboard}
          accountId={accountId}
        />
      );
    }
    return (
      <Box sx={{ display: 'flex', justifyContent: 'center', alignItems: 'center', height: '100%', color: ds.gray[600] }}>
        <Typography sx={{ fontSize: 'var(--ds-text-body-lg)' }}>{tasksLoading ? 'Loading tasks...' : 'Select a node to view details'}</Typography>
      </Box>
    );
  };

  const renderFormattedField = (data: any, fieldType: 'input' | 'output') => {
    const schemaKey = fieldType === 'input' ? 'input_schema' : 'output_schema';
    const hasSchema = selectedTaskData?.type && taskDefinitions.find((def: any) => def.name === selectedTaskData.type)?.[schemaKey];

    if (hasSchema) {
      return (
        <FieldRenderer
          data={data}
          schema={null}
          taskType={selectedTaskData.type}
          fieldType={fieldType}
          taskDefinitions={taskDefinitions}
          copyToClipboard={copyToClipboard}
        />
      );
    }

    return (
      <Box sx={{ fontFamily: ds.font.mono, fontSize: 'var(--ds-text-body)', color: ds.gray[700] }}>
        {typeof data === 'string' ? data : JSON.stringify(data, null, 2)}
      </Box>
    );
  };

  // Fit the viewport when execution overlay nodes first become available.
  // ReactFlow's `fitView` prop only fires on initial mount, but nodes load
  // asynchronously (both editorNodes and executionTasks arrive after mount),
  // so the initial fitView runs against an empty canvas. This effect
  // re-fits once nodes actually appear.
  const prevOverlayCountRef = useRef(0);
  useEffect(() => {
    let timer: ReturnType<typeof setTimeout> | undefined;
    if (prevOverlayCountRef.current === 0 && executionOverlayNodes.length > 0 && reactFlowInstanceRef.current) {
      timer = setTimeout(() => {
        reactFlowInstanceRef.current?.fitView({
          padding: 0.15,
          maxZoom: 0.9,
          minZoom: 0.75,
          duration: 300,
        });
      }, 50);
    }
    prevOverlayCountRef.current = executionOverlayNodes.length;
    return () => {
      if (timer) {
        clearTimeout(timer);
      }
    };
  }, [executionOverlayNodes]);

  // Re-fit viewport when the canvas container resizes. Selecting a task expands
  // the right panel (Input/Output grid), shrinking the canvas — without this,
  // nodes that were visible fall outside the new viewport (trigger/untriggered
  // tasks appear to vanish). Skipped during manual drag; the drag handler
  // fits on mouseup to avoid jitter during drag.
  useEffect(() => {
    const el = canvasContainerRef.current;
    if (!el || typeof ResizeObserver === 'undefined') return;

    let rafId: number | null = null;
    let prevWidth = el.clientWidth;
    let prevHeight = el.clientHeight;
    const observer = new ResizeObserver((entries) => {
      if (isResizingRef.current) return;
      const entry = entries[0];
      if (!entry) return;
      const { width, height } = entry.contentRect;
      if (width === 0 || height === 0) return;
      if (width === prevWidth && height === prevHeight) return;
      prevWidth = width;
      prevHeight = height;
      if (rafId !== null) cancelAnimationFrame(rafId);
      rafId = requestAnimationFrame(() => {
        reactFlowInstanceRef.current?.fitView({
          padding: 0.15,
          maxZoom: 0.9,
          minZoom: 0.75,
          duration: 300,
        });
      });
    });
    observer.observe(el);
    return () => {
      observer.disconnect();
      if (rafId !== null) cancelAnimationFrame(rafId);
    };
  }, []);

  // Auto-select first task when execution tasks load (prefer existing nodes over deleted ones).
  // Gated on effectiveTasks so we only auto-select once the tasks match the selected execution.
  // Prefer an editor node id (via findExecutionTaskForNode) so selection highlights the canvas node
  // even when the task was renamed by a switch parent; fall back to a raw task key for deleted tasks.
  useEffect(() => {
    if (effectiveTasks.length > 0 && !selectedTask) {
      const taskMap = new Map<string, WorkflowExecutionTaskResponse>();
      effectiveTasks.forEach((task) => {
        if (task.id) {
          taskMap.set(task.id, task);
        } else if (task.type && !taskMap.has(task.type)) {
          taskMap.set(task.type, task);
        }
      });

      const matchedNode = overlayBaseNodes.find(
        (node) => node.type !== 'trigger' && findExecutionTaskForNode(node, overlayBaseNodes, overlayBaseEdges, taskMap)
      );

      if (matchedNode) {
        setSelectedTask(matchedNode.id);
      } else {
        setSelectedTask(getTaskKey(effectiveTasks[0], 0));
      }
    }
  }, [effectiveTasks, overlayBaseNodes, overlayBaseEdges, selectedTask]);

  return (
    <Box
      sx={{
        width: '100%',
        height: '100%',
        backgroundColor: 'var(--ds-background-200)',
        overflow: 'hidden',
        display: 'flex',
        flexDirection: 'column',
      }}
    >
      {/* Three Column Body */}
      <Box sx={{ flex: 1, display: 'flex', overflow: 'hidden' }}>
        {/* LEFT PANEL - Execution List */}
        <Box
          sx={{
            width: '320px',
            minWidth: '320px',
            height: '100%',
            borderRight: `1px solid ${ds.gray[200]}`,
            backgroundColor: ds.background[100],
            display: 'flex',
            flexDirection: 'column',
          }}
        >
          {/* Section 1 - Panel Header */}
          <Box sx={{ padding: 'var(--ds-space-3) var(--ds-space-4)', borderBottom: `1px solid ${ds.gray[200]}` }}>
            <Box sx={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', mb: onStatusChange ? 1 : 0 }}>
              <Box sx={{ display: 'flex', alignItems: 'center', gap: 'var(--ds-space-2)' }}>
                <PlaylistPlay sx={{ fontSize: 'var(--ds-text-heading)', color: ds.gray[600] }} />
                <Typography
                  sx={{
                    fontSize: 'var(--ds-text-title)',
                    fontWeight: 'var(--ds-font-weight-semibold)',
                    color: ds.gray[700],
                    fontFamily: ds.font.display,
                    letterSpacing: '-0.2px',
                  }}
                >
                  Executions
                </Typography>
              </Box>
              <Button
                composition='icon-only'
                tone='ghost'
                size='sm'
                aria-label='Refresh executions'
                icon={<Refresh sx={{ fontSize: 'var(--ds-text-title)' }} />}
                disabled={loading}
                onClick={handleRefresh}
              />
            </Box>
            {onStatusChange && (
              <Box sx={{ display: 'flex', flexWrap: 'wrap', gap: 'var(--ds-space-3)', alignItems: 'center' }}>
                <Box sx={{ display: 'flex', alignItems: 'center', gap: 'var(--ds-space-1)' }}>
                  <Typography sx={{ fontSize: 'var(--ds-text-small)', color: ds.gray[600], fontWeight: 'var(--ds-font-weight-medium)' }}>
                    Status:
                  </Typography>
                  <Select
                    size='sm'
                    minWidth={90}
                    popoverWidth={180}
                    clearable={false}
                    value={selectedStatus}
                    options={['All', 'Running', 'Completed', 'Failed', 'Canceled', 'Terminated', 'Timed Out', 'Continued As New', 'Unspecified']}
                    onChange={(next) => {
                      if (next === selectedStatus) return;
                      clearExecutionSelection();
                      onStatusChange(next);
                    }}
                  />
                </Box>
                <Box sx={{ display: 'flex', alignItems: 'center', gap: 'var(--ds-space-1)' }}>
                  <Typography sx={{ fontSize: 'var(--ds-text-small)', color: ds.gray[600], fontWeight: 'var(--ds-font-weight-medium)' }}>
                    Ver:
                  </Typography>
                  <Select
                    size='sm'
                    minWidth={80}
                    clearable={false}
                    value={selectedVersion}
                    options={['All', ...distinctVersions.map((v) => ({ value: v, label: `v${v}` }))]}
                    onChange={(next) => {
                      if (next === selectedVersion) return;
                      clearExecutionSelection();
                      setSelectedVersion(next);
                    }}
                  />
                </Box>
              </Box>
            )}
          </Box>

          {/* Section 2 - Execution List (scrollable) */}
          <Box className='custom-scrollbar' sx={{ flex: 1, overflowY: 'auto' }}>
            {loading ? (
              <Box sx={{ textAlign: 'center', padding: 'var(--ds-space-6) var(--ds-space-4)', color: ds.gray[600] }}>Loading executions...</Box>
            ) : filteredExecutions.length === 0 ? (
              <Box sx={{ textAlign: 'center', padding: 'var(--ds-space-6) var(--ds-space-4)', color: ds.gray[600] }}>
                <Typography sx={{ fontSize: 'var(--ds-text-body-lg)', marginBottom: 'var(--ds-space-2)' }}>No executions found</Typography>
                <Typography sx={{ fontSize: 'var(--ds-text-small)' }}>{"This automation hasn't been executed yet."}</Typography>
              </Box>
            ) : (
              <Box sx={{ display: 'flex', flexDirection: 'column', gap: '0px' }}>
                {filteredExecutions.map((execution: any) => {
                  const isSelected = selectedExecution?.id === execution.id;
                  const executionVer = execution.version_number ?? execution.version;

                  return (
                    <Box
                      key={execution.id}
                      onClick={() => {
                        skipAutoSelectRef.current = false;
                        setSelectedExecution(execution);
                        setSelectedTask(null);
                      }}
                      sx={{
                        padding: 'var(--ds-space-2) var(--ds-space-4)',
                        cursor: 'pointer',
                        backgroundColor: isSelected ? ds.blue[100] : ds.background[100],
                        borderBottom: `1px solid ${ds.gray[200]}`,
                        borderLeft: isSelected ? `5px solid ${ds.blue[500]}` : '3px solid transparent',
                        transition: 'all 0.15s ease',
                        // Highlight animation for newly retried execution
                        ...(highlightedExecutionId === execution.id && {
                          animation: 'highlightPulse 2.5s ease-out',
                          '@keyframes highlightPulse': {
                            '0%': {
                              boxShadow: `0 0 0 0 color-mix(in srgb, ${ds.green[500]} 70%, transparent)`,
                              borderColor: 'var(--ds-green-500)',
                            },
                            '30%': {
                              boxShadow: `0 0 0 ${ds.space[2]} transparent`,
                              borderColor: 'var(--ds-green-500)',
                            },
                            '100%': {
                              boxShadow: '0 0 0 0 transparent',
                              borderColor: ds.blue[500],
                            },
                          },
                        }),
                        '&:hover': {
                          backgroundColor: isSelected ? ds.blue[100] : ds.background[200],
                        },
                      }}
                    >
                      {/* Primary row: dot + relative time + badge */}
                      <Box sx={{ display: 'flex', alignItems: 'center', gap: 'var(--ds-space-2)' }}>
                        {/* Status dot */}
                        <Box
                          sx={{
                            width: '8px',
                            height: '8px',
                            borderRadius: '50%',
                            backgroundColor: getStatusColor(execution.status),
                            flexShrink: 0,
                          }}
                        />
                        {/* Relative timestamp */}
                        <Box sx={{ flex: 1 }}>
                          <Datetime
                            value={execution.start_time}
                            maxLevel={1}
                            sx={{
                              fontSize: 'var(--ds-text-body)',
                              fontWeight: isSelected ? '600' : '500',
                              color: ds.gray[700],
                              marginRight: 'var(--ds-space-1)',
                            }}
                            sxSuffix={{ fontSize: 'var(--ds-text-small)', fontWeight: isSelected ? '500' : '400', color: ds.gray[700] }}
                            sxSecondary={false}
                            sxSuffixSecondary={false}
                          />
                        </Box>
                        {/* Status badge - using existing CustomLabels */}
                        <Box sx={{ flexShrink: 0, display: 'flex', alignItems: 'center', gap: 'var(--ds-space-1)' }}>
                          <Label text={execution.status.toLowerCase()} />
                          <FailedStepsMark info={execution} testId={`execution-failed-steps-mark-${execution.id}`} />
                        </Box>
                      </Box>
                      {/* Secondary row: trigger type + duration with icons */}
                      <Box sx={{ display: 'flex', alignItems: 'center', gap: 'var(--ds-space-3)', mt: 'var(--ds-space-1)', ml: 'var(--ds-space-4)' }}>
                        <Box sx={{ display: 'flex', alignItems: 'center', gap: 'var(--ds-space-1)' }}>
                          <SafeIcon src={PlayCircleIcon} alt='trigger' width={12} height={12} style={{ opacity: 0.6 }} />
                          <Typography sx={{ fontSize: 'var(--ds-text-caption)', color: ds.gray[600] }}>
                            {execution.trigger_type || 'manual'}
                          </Typography>
                        </Box>
                        <Box sx={{ display: 'flex', alignItems: 'center', gap: 'var(--ds-space-1)' }}>
                          <Schedule sx={{ fontSize: 'var(--ds-text-small)', color: ds.gray[400] }} />
                          <Typography sx={{ fontSize: 'var(--ds-text-caption)', color: ds.gray[600] }}>
                            {getDuration(execution?.start_time as string, execution.close_time)}
                          </Typography>
                        </Box>
                        {executionVer != null && (
                          <Box sx={{ display: 'flex', alignItems: 'center', gap: 'var(--ds-space-1)' }}>
                            <Typography
                              sx={{
                                fontSize: 'var(--ds-text-caption)',
                                color: ds.gray[600],
                                fontFamily: ds.font.mono,
                                backgroundColor: 'var(--ds-gray-100)',
                                border: '1px solid var(--ds-gray-200)',
                                borderRadius: 'var(--ds-radius-sm)',
                                px: 0.6,
                                py: 0.1,
                                fontWeight: 'var(--ds-font-weight-medium)',
                                lineHeight: 1,
                              }}
                            >
                              v{executionVer}
                            </Typography>
                          </Box>
                        )}
                      </Box>
                    </Box>
                  );
                })}

                {(hasMore || hasPrevious) && (
                  <Box sx={{ display: 'flex', justifyContent: 'center', gap: 1, padding: 'var(--ds-space-3) var(--ds-space-4)' }}>
                    <Button
                      tone='secondary'
                      size='sm'
                      onClick={() => {
                        skipAutoSelectRef.current = false;
                        onPrevious?.();
                      }}
                      disabled={!hasPrevious || loadingMore}
                    >
                      Previous
                    </Button>
                    <Button
                      tone='secondary'
                      size='sm'
                      onClick={() => {
                        skipAutoSelectRef.current = false;
                        onNext?.();
                      }}
                      disabled={!hasMore || loadingMore}
                      loading={loadingMore}
                    >
                      {loadingMore ? 'Loading...' : 'Next'}
                    </Button>
                  </Box>
                )}
              </Box>
            )}
          </Box>
        </Box>

        {/* CENTER PANEL - Visual Workflow Canvas */}
        <Box
          ref={canvasContainerRef}
          sx={{
            flex: 1,
            height: '100%',
            position: 'relative',
            overflow: 'hidden',
            // ReactFlow sets `visibility: hidden` until it has measured a node's
            // width/height via ResizeObserver. In the execution view, overlay
            // recomputations (selection change, exec switch, auto-select) rebuild
            // `nodeInternals` and wipe width/height before measurement completes,
            // so trigger nodes can end up stuck hidden. Positions come from
            // `node.position` (set by convertWorkflowToReactFlow), not from
            // measurements, so nodes render at the correct spot even before
            // measurement. Force visible to short-circuit that race.
            '& .react-flow__node': {
              visibility: 'visible !important',
            },
          }}
        >
          {/* Execution Summary Strip - floating over the canvas top */}
          {selectedExecution && (
            <Box
              sx={{
                position: 'absolute',
                top: 0,
                left: 0,
                right: 0,
                zIndex: 5,
                backgroundColor: ds.background[100],
                backdropFilter: 'blur(4px)',
                borderBottom: '1px solid var(--ds-brand-150)',
                padding: 'var(--ds-space-4) var(--ds-space-4)',
              }}
            >
              <Box sx={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center' }}>
                <Box sx={{ display: 'flex', alignItems: 'center', gap: 'var(--ds-space-5)' }}>
                  <Box>
                    <Typography sx={{ fontSize: 'var(--ds-text-small)', color: 'var(--ds-gray-600)', fontWeight: 'var(--ds-font-weight-medium)' }}>
                      Started
                    </Typography>
                    <Typography sx={{ fontSize: 'var(--ds-text-body)', color: ds.gray[700] }}>
                      <Datetime value={selectedExecution.start_time} />
                    </Typography>
                  </Box>
                  <Box>
                    <Typography sx={{ fontSize: 'var(--ds-text-small)', color: 'var(--ds-gray-600)', fontWeight: 'var(--ds-font-weight-medium)' }}>
                      Duration
                    </Typography>
                    <Typography sx={{ fontSize: 'var(--ds-text-body)', color: ds.gray[700] }}>
                      {getDuration(selectedExecution.start_time as string, selectedExecution.close_time)}
                    </Typography>
                  </Box>
                  <Box>
                    <Typography sx={{ fontSize: 'var(--ds-text-small)', color: 'var(--ds-gray-600)', fontWeight: 'var(--ds-font-weight-medium)' }}>
                      Trigger
                    </Typography>
                    {/* A run started by another automation's Call Workflow step shows the
                        link back instead of the raw "called" value: the link already says
                        the run was called, and stacking both wraps this narrow field onto
                        two lines. Without it the run is orphaned — nothing on this page
                        says which automation asked for it. */}
                    {selectedExecution.trigger_type === 'called' && selectedExecution.parent_workflow_id ? (
                      <Link
                        href={`/automation/${selectedExecution.parent_workflow_id}?accountId=${accountId}#executions`}
                        target='_blank'
                        rel='noopener noreferrer'
                        data-testid='view-caller-link'
                        style={{ fontSize: 'var(--ds-text-body)', color: ds.blue[600], whiteSpace: 'nowrap' }}
                      >
                        View caller
                      </Link>
                    ) : (
                      <Typography sx={{ fontSize: 'var(--ds-text-body)', color: ds.gray[700] }}>
                        {selectedExecution.trigger_type || 'Manual'}
                      </Typography>
                    )}
                  </Box>
                  {executionData?.version_number != null && (
                    <Box>
                      <Typography sx={{ fontSize: 'var(--ds-text-small)', color: 'var(--ds-gray-600)', fontWeight: 'var(--ds-font-weight-medium)' }}>
                        Version
                      </Typography>
                      <Typography sx={{ fontSize: 'var(--ds-text-body)', color: ds.gray[700] }}>
                        v{executionData.version_number}
                        {executionData.version_name ? ` · ${executionData.version_name}` : ''}
                      </Typography>
                    </Box>
                  )}
                  <Box>
                    <Typography sx={{ fontSize: 'var(--ds-text-small)', color: 'var(--ds-gray-600)', fontWeight: 'var(--ds-font-weight-medium)' }}>
                      Tasks
                    </Typography>
                    <Typography sx={{ fontSize: 'var(--ds-text-body)', color: ds.gray[700] }}>{effectiveTasks.length}</Typography>
                  </Box>
                </Box>
                <Box sx={{ display: 'flex', alignItems: 'center', gap: 'var(--ds-space-3)' }}>
                  {isExecutionCompleted(selectedExecution.status) && hasWriteAccess(accountId) && (
                    <Button
                      tone='secondary'
                      size='sm'
                      icon={<Replay sx={{ fontSize: 'var(--ds-text-body-lg)' }} />}
                      onClick={handleRetrigger}
                      disabled={retriggerLoading}
                      loading={retriggerLoading}
                    >
                      {retriggerLoading ? 'Retrying...' : 'Retry'}
                    </Button>
                  )}
                  {isExecutionCancellable(selectedExecution.status) && hasWriteAccess(accountId) && (
                    <Button
                      id='execution-cancel-btn'
                      tone='danger'
                      size='sm'
                      icon={<StopCircleOutlined sx={{ fontSize: 'var(--ds-text-body-lg)' }} />}
                      onClick={handleCancel}
                      disabled={cancelLoading}
                      loading={cancelLoading}
                    >
                      {cancelLoading ? 'Cancelling...' : 'Cancel'}
                    </Button>
                  )}
                  {/* Overall status lives at the top of the right pane (see
                      execution-overall-status-header) so it isn't mistaken for
                      the selected task's status. Don't re-add it here. */}
                </Box>
              </Box>

              {executionData?.error && (
                <Box sx={{ mt: 0.5 }}>
                  <Accordion
                    density='sm'
                    items={[
                      {
                        id: 'execution-error',
                        label: (
                          <Box sx={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', width: '100%' }}>
                            <Typography
                              sx={{ fontSize: 'var(--ds-text-small)', fontWeight: 'var(--ds-font-weight-semibold)', color: 'var(--ds-red-600)' }}
                            >
                              Execution Error
                            </Typography>
                            <Button
                              composition='icon-only'
                              tone='ghost'
                              size='xs'
                              aria-label='Copy execution error'
                              icon={<ContentCopy sx={{ fontSize: 'var(--ds-text-small)', color: 'var(--ds-red-600)' }} />}
                              onClick={(e) => {
                                e.stopPropagation();
                                copyToClipboard(executionData?.error || '', 'Execution Error');
                              }}
                            />
                          </Box>
                        ),
                        meta: <Label text='FAILED' />,
                        body: (
                          <Box
                            sx={{
                              fontFamily: ds.font.mono,
                              fontSize: 'var(--ds-text-caption)',
                              color: 'var(--ds-red-600)',
                              wordBreak: 'break-word',
                              backgroundColor: 'var(--ds-red-100)',
                              padding: 'var(--ds-space-2)',
                              borderRadius: 'var(--ds-radius-sm)',
                              border: '1px solid var(--ds-red-200)',
                            }}
                          >
                            {executionData?.error}
                          </Box>
                        ),
                      },
                    ]}
                  />
                </Box>
              )}

              {(executionData?.inputs || executionData?.workflow_result) && (
                <Box sx={{ mt: 1.5 }}>
                  <Accordion
                    density='sm'
                    items={[
                      {
                        id: 'execution-io',
                        label: (
                          <Typography sx={{ fontSize: 'var(--ds-text-small)', fontWeight: 'var(--ds-font-weight-semibold)', color: ds.gray[700] }}>
                            Execution Input/Output
                          </Typography>
                        ),
                        body: (
                          <Box sx={{ display: 'flex', gap: 'var(--ds-space-3)', flexDirection: 'column' }}>
                            {executionData?.inputs && (
                              <Box sx={{ flex: 1 }}>
                                <FormCard title='Inputs' description={''} icon={null} number={''} columns={1}>
                                  <Box
                                    sx={{
                                      fontFamily: ds.font.mono,
                                      fontSize: 'var(--ds-text-caption)',
                                      color: ds.gray[700],
                                      wordBreak: 'break-word',
                                      backgroundColor: 'var(--ds-background-200)',
                                      padding: 'var(--ds-space-2)',
                                      borderRadius: 'var(--ds-radius-sm)',
                                      border: '1px solid var(--ds-brand-150)',
                                      maxHeight: '200px',
                                      overflowY: 'auto',
                                    }}
                                  >
                                    <Box sx={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', mb: 1 }}>
                                      <Typography
                                        sx={{
                                          fontSize: 'var(--ds-text-caption)',
                                          fontWeight: 'var(--ds-font-weight-medium)',
                                          color: 'var(--ds-gray-600)',
                                        }}
                                      >
                                        JSON Data
                                      </Typography>
                                      <Button
                                        composition='icon-only'
                                        tone='ghost'
                                        size='xs'
                                        aria-label='Copy automation inputs'
                                        icon={<ContentCopy sx={{ fontSize: 'var(--ds-text-small)' }} />}
                                        onClick={() => copyToClipboard(JSON.stringify(executionData?.inputs, null, 2), 'Automation Inputs')}
                                      />
                                    </Box>
                                    {JSON.stringify(executionData?.inputs, null, 2)}
                                  </Box>
                                </FormCard>
                              </Box>
                            )}
                            {executionData?.workflow_result && (
                              <Box sx={{ flex: 1 }}>
                                <FormCard title='Result' description={''} icon={null} number={''} columns={1}>
                                  <Box
                                    sx={{
                                      fontFamily: ds.font.mono,
                                      fontSize: 'var(--ds-text-caption)',
                                      color: ds.gray[700],
                                      wordBreak: 'break-word',
                                      backgroundColor: 'var(--ds-blue-100)',
                                      padding: 'var(--ds-space-2)',
                                      borderRadius: 'var(--ds-radius-sm)',
                                      border: '1px solid var(--ds-teal-200)',
                                      maxHeight: '200px',
                                      overflowY: 'auto',
                                    }}
                                  >
                                    <Box sx={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', mb: 1 }}>
                                      <Typography
                                        sx={{
                                          fontSize: 'var(--ds-text-caption)',
                                          fontWeight: 'var(--ds-font-weight-medium)',
                                          color: 'var(--ds-gray-600)',
                                        }}
                                      >
                                        JSON Data
                                      </Typography>
                                      <Button
                                        composition='icon-only'
                                        tone='ghost'
                                        size='xs'
                                        aria-label='Copy automation result'
                                        icon={<ContentCopy sx={{ fontSize: 'var(--ds-text-small)' }} />}
                                        onClick={() => copyToClipboard(JSON.stringify(executionData?.workflow_result, null, 2), 'Automation Result')}
                                      />
                                    </Box>
                                    {JSON.stringify(executionData?.workflow_result, null, 2)}
                                  </Box>
                                </FormCard>
                              </Box>
                            )}
                          </Box>
                        ),
                      },
                    ]}
                  />
                </Box>
              )}
            </Box>
          )}

          {/* Execution Status Bar - floating pill with approval prompt when an approval task is waiting */}
          <ExecutionStatusBar
            top={140}
            visible={isSelectedExecutionLive}
            completedTasks={
              effectiveTasks.filter((t) => {
                const s = String(t.status ?? '').toUpperCase();
                return s === 'COMPLETED' || s === 'COMPLETE' || s === 'COMPLETE_WITH_ERROR' || s === 'FAILED';
              }).length
            }
            totalTasks={effectiveTasks.length}
            pendingApprovals={
              isSelectedExecutionLive && hasWriteAccess(accountId)
                ? effectiveTasks
                    .filter((t) => t.type === 'core.approval' && String(t.status ?? '').toUpperCase() === 'SCHEDULED' && !!t.id)
                    .map<PendingApproval>((t) => ({
                      taskId: t.id as string,
                      options: resolveApprovalOptions((t as any).input, undefined),
                      ...describePendingApproval((t as any).input, undefined),
                    }))
                : []
            }
            onApprove={handleCompleteApproval}
            approvalLoading={approvalLoading}
          />

          {/* Banner for executions whose exact ran definition can't be
              guaranteed.
                - `legacy_live_snapshot`: pre-V741 execution, no Memo keys.
                  We're showing the live-version snapshot taken at backfill,
                  which is a close proxy but not the exact ran graph.
                - `live_fallback`: even the live snapshot is missing; canvas
                  falls back to the current draft and may differ from what
                  actually ran. */}
          {executionData?.definition_source === 'draft_run' && (
            <Box sx={{ margin: 'var(--ds-space-2) var(--ds-space-4)' }}>
              <Banner
                tone='info'
                surface='section'
                message='This was a draft run (“Run current”) of an unpublished definition. The canvas shows the exact draft that ran, not the live version.'
              />
            </Box>
          )}
          {executionData?.definition_source === 'legacy_live_snapshot' && (
            <Box sx={{ margin: 'var(--ds-space-2) var(--ds-space-4)' }}>
              <Banner
                tone='info'
                surface='section'
                message='This execution predates version tracking — showing the live version snapshot taken at backfill time, which may differ from the exact definition that ran.'
              />
            </Box>
          )}
          {executionData?.definition_source === 'live_fallback' && (
            <Box sx={{ margin: 'var(--ds-space-2) var(--ds-space-4)' }}>
              <Banner
                tone='warning'
                surface='section'
                message='This execution predates version tracking and the live snapshot is unavailable — the canvas below reflects the current workflow draft and may differ from what actually ran.'
              />
            </Box>
          )}

          {/* Canvas has nothing to draw: either no execution is selected (most
              commonly right after a status/version filter was applied), or the
              selected one's definition is still in flight. */}
          {(!selectedExecution || !executionData) && !loading && (
            <Box
              data-testid='execution-no-selection'
              sx={{
                position: 'absolute',
                inset: 0,
                zIndex: 4,
                display: 'flex',
                alignItems: 'center',
                justifyContent: 'center',
                pointerEvents: 'none',
              }}
            >
              <Typography sx={{ fontSize: 'var(--ds-text-body-lg)', color: ds.gray[600] }}>
                {selectedExecution
                  ? 'Loading execution…'
                  : filteredExecutions.length === 0
                  ? 'No executions match the selected filters.'
                  : 'Select an execution to view its run.'}
              </Typography>
            </Box>
          )}

          {/* ReactFlow Canvas */}
          <ReactFlow
            nodes={executionOverlayNodes}
            edges={overlayBaseEdges}
            nodeTypes={executionNodeTypes}
            edgeTypes={executionEdgeTypes}
            onNodeClick={onNodeClick}
            onPaneClick={onPaneClick}
            onInit={(instance) => {
              reactFlowInstanceRef.current = instance;
            }}
            defaultEdgeOptions={{
              type: 'smoothstep',
              style: { strokeWidth: 1, stroke: 'var(--ds-gray-400)' },
            }}
            connectionLineType={'smoothstep' as any}
            fitView
            fitViewOptions={{ padding: 0.15, maxZoom: 0.9, minZoom: 0.75 }}
            snapToGrid={true}
            snapGrid={[19, 15]}
            nodesDraggable={false}
            nodesConnectable={false}
            elementsSelectable={true}
            panOnDrag={true}
            panOnScroll
            panOnScrollMode={PanOnScrollMode.Vertical}
            panOnScrollSpeed={0.8}
            zoomOnScroll={false}
            zoomOnPinch
            proOptions={{ hideAttribution: true }}
          >
            <MiniMap
              nodeStrokeWidth={2}
              position='bottom-right'
              style={{
                width: 50,
                height: 100,
                backgroundColor: 'white',
                border: '1px solid var(--ds-gray-400)',
                borderRadius: 'var(--ds-radius-sm)',
                margin: '0px var(--ds-space-3) var(--ds-space-4) 0px',
              }}
            />
            <Background color={`color-mix(in srgb, ${ds.gray[700]} 42%, transparent)`} />
            <Controls />
          </ReactFlow>
        </Box>

        {/* RIGHT PANEL - Input & Output (resizable) */}
        <Box sx={{ position: 'relative', display: 'flex', height: '100%' }}>
          {/* Resize handle */}
          <Box
            onMouseDown={handleResizeMouseDown}
            sx={{
              width: '14px',
              cursor: 'col-resize',
              backgroundColor: ds.background[100],
              borderLeft: '1px solid var(--ds-brand-150)',
              flexShrink: 0,
              display: 'flex',
              alignItems: 'center',
              justifyContent: 'center',
              '&:hover': { backgroundColor: 'var(--ds-brand-150)' },
              transition: 'background-color 0.15s',
            }}
          >
            <DragIndicator sx={{ fontSize: 'var(--ds-text-title)', color: 'var(--ds-gray-400)' }} />
          </Box>
          <Box
            sx={{
              width: `${rightPanelWidth}px`,
              minWidth: `${RIGHT_PANEL_MIN_WIDTH}px`,
              maxWidth: `${RIGHT_PANEL_MAX_WIDTH}px`,
              height: '100%',
              backgroundColor: 'white',
              display: 'flex',
              flexDirection: 'column',
            }}
          >
            {/* Overall execution status - pinned above the task detail. Rendered
                even when no task is selected, because that is exactly the state
                where the user needs to know whether the run passed. */}
            {selectedExecution && (
              <Box
                data-testid='execution-overall-status-header'
                sx={{
                  padding: 'var(--ds-space-3) var(--ds-space-4)',
                  borderBottom: '1px solid var(--ds-brand-150)',
                  backgroundColor: ds.background[100],
                  flexShrink: 0,
                }}
              >
                <Box sx={{ display: 'flex', alignItems: 'center', gap: 'var(--ds-space-2)', minWidth: 0 }}>
                  <Label
                    size='md'
                    dot
                    text={selectedExecution.status.toUpperCase()}
                    tone={getStatusTone(selectedExecution.status)}
                    id='execution-overall-status-label'
                  />
                  <FailedStepsMark size='md' info={executionData || selectedExecution} testId='execution-overall-failed-steps-mark' />
                  <Typography
                    sx={{
                      fontSize: 'var(--ds-text-small)',
                      color: 'var(--ds-gray-600)',
                      whiteSpace: 'nowrap',
                      overflow: 'hidden',
                      textOverflow: 'ellipsis',
                    }}
                  >
                    <Datetime value={selectedExecution.start_time} /> · {getDuration(selectedExecution.start_time, selectedExecution.close_time)}
                  </Typography>
                </Box>
                {executionData?.error && (
                  <Box sx={{ display: 'flex', alignItems: 'center', gap: 'var(--ds-space-1)', mt: 'var(--ds-space-1)', minWidth: 0 }}>
                    <ErrorOutline sx={{ fontSize: 'var(--ds-text-body)', color: 'var(--ds-red-600)', flexShrink: 0 }} />
                    <Typography
                      title={executionData.error}
                      sx={{
                        fontSize: 'var(--ds-text-caption)',
                        color: 'var(--ds-red-600)',
                        whiteSpace: 'nowrap',
                        overflow: 'hidden',
                        textOverflow: 'ellipsis',
                      }}
                    >
                      {executionData.error}
                    </Typography>
                    <Button
                      composition='icon-only'
                      tone='ghost'
                      size='xs'
                      aria-label='Copy execution error'
                      data-testid='execution-overall-status-copy-error-btn'
                      icon={<ContentCopy sx={{ fontSize: 'var(--ds-text-small)', color: 'var(--ds-red-600)' }} />}
                      onClick={() => copyToClipboard(executionData?.error || '', 'Execution Error')}
                    />
                  </Box>
                )}
              </Box>
            )}
            {selectedTaskData ? (
              <>
                {/* Node Header - pinned */}
                <Box
                  sx={{
                    padding: 'var(--ds-space-3) var(--ds-space-4) var(--ds-space-3) var(--ds-space-2)',
                    borderBottom: '1px solid var(--ds-brand-150)',
                    flexShrink: 0,
                  }}
                >
                  <Box sx={{ display: 'flex', alignItems: 'center', gap: 'var(--ds-space-2)' }}>
                    <Box
                      sx={{
                        width: '32px',
                        height: '32px',
                        borderRadius: 'var(--ds-radius-md)',
                        backgroundColor: 'var(--ds-blue-500)',
                        color: 'white',
                        display: 'flex',
                        alignItems: 'center',
                        justifyContent: 'center',
                      }}
                    >
                      {(() => {
                        const icon = getTaskIcon(selectedTaskData.type);
                        if (typeof icon === 'string' && !icon.includes('/') && !icon.includes('.')) {
                          return <span style={{ fontSize: 'var(--ds-text-small)' }}>{icon}</span>;
                        }
                        const providerLogos = [newAwsLogo, ouAzure, ouGoogle, K8sIcon, RabbitmqIcon, RedisLogoIcon, GithubIcon, ArgocdIcon];
                        const shouldKeepColors = providerLogos.includes(icon);
                        return (
                          <SafeIcon
                            src={icon}
                            alt='task-icon'
                            width={20}
                            height={20}
                            style={{ filter: shouldKeepColors ? 'none' : 'brightness(0) invert(1)' }}
                          />
                        );
                      })()}
                    </Box>
                    <Box sx={{ flex: 1, minWidth: 0 }}>
                      {/* Eyebrow so this header reads as the *task's* status,
                          subordinate to the execution status pinned above. */}
                      <Typography
                        sx={{
                          fontSize: 'var(--ds-text-caption)',
                          fontWeight: 'var(--ds-font-weight-semibold)',
                          color: 'var(--ds-gray-500)',
                          letterSpacing: '0.06em',
                        }}
                      >
                        TASK
                      </Typography>
                      <Typography
                        sx={{
                          fontWeight: 'bold',
                          fontSize: 'var(--ds-text-body-lg)',
                          color: ds.gray[700],
                          overflow: 'hidden',
                          textOverflow: 'ellipsis',
                          whiteSpace: 'nowrap',
                        }}
                        title={
                          selectedTaskContext?.displayId && selectedTaskData.id && selectedTaskContext.displayId !== selectedTaskData.id
                            ? `Runtime task id: ${selectedTaskData.id}`
                            : undefined
                        }
                      >
                        {selectedTaskContext?.displayId || selectedTaskData.id || 'Unknown Task'}
                      </Typography>
                      <Box sx={{ display: 'flex', alignItems: 'center', gap: 'var(--ds-space-1)', flexWrap: 'wrap' }}>
                        <Typography sx={{ fontSize: 'var(--ds-text-caption)', color: ds.gray[400] }}>
                          {selectedTaskData.type || 'No type specified'}
                        </Typography>
                        {selectedTaskContext?.contextLabel && (
                          <Box
                            sx={{
                              fontSize: 'var(--ds-text-caption)',
                              fontWeight: 'var(--ds-font-weight-medium)',
                              color: ds.gray[700],
                              backgroundColor: 'var(--ds-blue-100)',
                              border: '1px solid var(--ds-blue-300)',
                              borderRadius: 'var(--ds-radius-lg)',
                              padding: 'var(--ds-space-1) var(--ds-space-2)',
                              lineHeight: '16px',
                              whiteSpace: 'nowrap',
                            }}
                          >
                            {selectedTaskContext.contextLabel}
                          </Box>
                        )}
                      </Box>
                    </Box>
                    <Box sx={{ display: 'flex', alignItems: 'center', gap: 'var(--ds-space-3)', flexShrink: 0 }}>
                      <Box
                        sx={{
                          display: 'flex',
                          alignItems: 'center',
                          gap: 'var(--ds-space-1)',
                          backgroundColor: ds.background[200],
                          padding: 'var(--ds-space-1) var(--ds-space-2)',
                          borderRadius: 'var(--ds-radius-sm)',
                        }}
                      >
                        <AccessTime sx={{ fontSize: 'var(--ds-text-body-lg)', color: ds.gray[400] }} />
                        <Typography sx={{ fontSize: 'var(--ds-text-small)', fontWeight: 'var(--ds-font-weight-medium)', color: ds.gray[700] }}>
                          {getDuration(selectedTaskData.start_time, selectedTaskData.end_time)}
                        </Typography>
                      </Box>
                      {(() => {
                        const sid = getLlmSessionId(selectedTaskData);
                        if (!sid) return null;
                        const href = buildAskNudgebeeHref(getLlmAccountId(selectedTaskData, accountId), sid);
                        return (
                          <Button
                            size='xs'
                            tone='secondary'
                            icon={<SafeIcon alt={`Ask ${assistantName}`} src={nubiIconUrl} height={22} width={22} />}
                            data-testid='workflow-execution-go-to-chat-btn'
                            onClick={() => window.open(href, '_blank', 'noopener,noreferrer')}
                          >
                            Go to chat
                          </Button>
                        );
                      })()}
                      <Label text={selectedTaskData.status.toUpperCase()} />
                    </Box>
                  </Box>
                </Box>

                {/* An approval step that answered from an admin's mark instead of asking (#44556) */}
                {selectedTaskData.type === 'core.approval' && ranWithoutApprovalText(selectedTaskData.output) && (
                  <Box sx={{ mt: ds.space[3] }}>
                    <Callout
                      tone='info'
                      data-testid='execution-task-ran-without-approval'
                      message={ranWithoutApprovalText(selectedTaskData.output)}
                    />
                  </Box>
                )}

                {/* Input & Output side by side with independent scroll */}
                <Box sx={{ flex: 1, display: 'flex', overflow: 'hidden', marginTop: 'var(--ds-space-3)' }}>
                  {/* Input column */}
                  <Box sx={{ flex: 1, display: 'flex', flexDirection: 'column', minWidth: 0 }}>
                    {/* Pinned header */}
                    <Box
                      sx={{
                        flexShrink: 0,
                        padding: 'var(--ds-space-2) var(--ds-space-4)',
                        backgroundColor: 'color-mix(in srgb, var(--ds-amber-100) 60%, transparent)',
                        borderRadius: 'var(--ds-radius-lg) 0px 0px var(--ds-radius-lg)',
                      }}
                    >
                      <Box sx={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center' }}>
                        <Box sx={{ display: 'flex', alignItems: 'center', gap: 'var(--ds-space-1)' }}>
                          <InputIcon sx={{ fontSize: 'var(--ds-text-title)', color: ds.gray[700] }} />
                          <Typography
                            sx={{
                              fontSize: 'var(--ds-text-small)',
                              fontWeight: 'var(--ds-font-weight-semibold)',
                              color: ds.gray[700],
                              fontFamily: ds.font.display,
                            }}
                          >
                            Input
                          </Typography>
                        </Box>
                        <Box sx={{ display: 'flex', alignItems: 'center', gap: 'var(--ds-space-2)' }}>
                          <Box
                            sx={{
                              display: 'flex',
                              backgroundColor: ds.background[100],
                              borderRadius: 'var(--ds-radius-md)',
                              padding: 'var(--ds-space-1)',
                            }}
                          >
                            <Button
                              tone={inlineInputViewMode === 'formatted' ? 'secondary' : 'ghost'}
                              size='xs'
                              onClick={() => setInlineInputViewMode('formatted')}
                            >
                              Formatted
                            </Button>
                            <Button
                              tone={inlineInputViewMode === 'json' ? 'secondary' : 'ghost'}
                              size='xs'
                              onClick={() => setInlineInputViewMode('json')}
                            >
                              JSON
                            </Button>
                          </Box>
                          <Button
                            composition='icon-only'
                            tone='ghost'
                            size='xs'
                            aria-label='Copy input'
                            icon={<ContentCopy sx={{ fontSize: 'var(--ds-text-body-lg)' }} />}
                            onClick={() => copyToClipboard(JSON.stringify(selectedTaskData.rendered_params ?? {}, null, 2), 'Input')}
                          />
                        </Box>
                      </Box>
                    </Box>
                    {/* Scrollable content */}
                    <Box
                      className='custom-scrollbar'
                      sx={{
                        flex: 1,
                        overflowY: 'auto',
                        padding: 'var(--ds-space-4) var(--ds-space-2)',
                        borderRight: '1px solid var(--ds-gray-300)',
                      }}
                    >
                      <Box
                        sx={{
                          backgroundColor: ds.background[200],
                          border: `1px solid ${ds.gray[200]}`,
                          borderRadius: 'var(--ds-radius-md)',
                          padding: 'var(--ds-space-3)',
                          wordBreak: 'break-word',
                        }}
                      >
                        {/* Synthesized containers (foreach/group) never ran as an activity, so they
                            carry definition params as `input` and no rendered_params — fall back. */}
                        {inlineInputViewMode === 'formatted' ? (
                          renderFormattedField(selectedTaskData.rendered_params ?? selectedTaskData.input ?? {}, 'input')
                        ) : (
                          <Box sx={{ fontFamily: ds.font.mono, fontSize: 'var(--ds-text-body)', color: ds.gray[700], whiteSpace: 'pre-wrap' }}>
                            {JSON.stringify(selectedTaskData.rendered_params ?? selectedTaskData.input ?? {}, null, 2)}
                          </Box>
                        )}
                      </Box>
                    </Box>
                  </Box>

                  {/* Output column */}
                  <Box sx={{ flex: 1, display: 'flex', flexDirection: 'column', minWidth: 0, marginRight: 'var(--ds-space-3)' }}>
                    {/* Pinned header */}
                    <Box
                      sx={{
                        flexShrink: 0,
                        padding: 'var(--ds-space-2) var(--ds-space-4)',
                        backgroundColor: 'color-mix(in srgb, var(--ds-amber-100) 60%, transparent)',
                        borderRadius: '0px var(--ds-radius-lg) var(--ds-radius-lg) 0px',
                      }}
                    >
                      <Box sx={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center' }}>
                        <Box sx={{ display: 'flex', alignItems: 'center', gap: 'var(--ds-space-1)' }}>
                          <OutputIcon sx={{ fontSize: 'var(--ds-text-title)', color: ds.gray[700] }} />
                          <Typography
                            sx={{
                              fontSize: 'var(--ds-text-small)',
                              fontWeight: 'var(--ds-font-weight-semibold)',
                              color: ds.gray[700],
                              fontFamily: ds.font.display,
                            }}
                          >
                            Output
                          </Typography>
                        </Box>
                        <Box sx={{ display: 'flex', alignItems: 'center', gap: 'var(--ds-space-2)' }}>
                          <Box
                            sx={{
                              display: 'flex',
                              backgroundColor: ds.background[100],
                              borderRadius: 'var(--ds-radius-md)',
                              padding: 'var(--ds-space-1)',
                            }}
                          >
                            <Button
                              tone={inlineOutputViewMode === 'formatted' ? 'secondary' : 'ghost'}
                              size='xs'
                              onClick={() => setInlineOutputViewMode('formatted')}
                            >
                              Formatted
                            </Button>
                            <Button
                              tone={inlineOutputViewMode === 'json' ? 'secondary' : 'ghost'}
                              size='xs'
                              onClick={() => setInlineOutputViewMode('json')}
                            >
                              JSON
                            </Button>
                          </Box>
                          <Button
                            composition='icon-only'
                            tone='ghost'
                            size='xs'
                            aria-label='Copy output'
                            icon={<ContentCopy sx={{ fontSize: 'var(--ds-text-body-lg)' }} />}
                            onClick={() =>
                              copyToClipboard(
                                typeof selectedTaskData.output === 'string'
                                  ? selectedTaskData.output
                                  : JSON.stringify(selectedTaskData.output, null, 2),
                                'Output'
                              )
                            }
                          />
                        </Box>
                      </Box>
                    </Box>
                    {/* Scrollable content */}
                    <Box
                      className='custom-scrollbar'
                      sx={{
                        flex: 1,
                        overflowY: 'auto',
                        padding: 'var(--ds-space-4) var(--ds-space-2) var(--ds-space-4) var(--ds-space-3)',
                      }}
                    >
                      {selectedTaskData.output ? (
                        <Box
                          sx={{
                            backgroundColor: ds.blue[100],
                            border: `1px solid ${ds.blue[300]}`,
                            borderRadius: 'var(--ds-radius-md)',
                            padding: 'var(--ds-space-3)',
                            wordBreak: 'break-word',
                          }}
                        >
                          {inlineOutputViewMode === 'formatted' ? (
                            renderFormattedField(selectedTaskData.output, 'output')
                          ) : (
                            <Box sx={{ fontFamily: ds.font.mono, fontSize: 'var(--ds-text-body)', color: ds.gray[700], whiteSpace: 'pre-wrap' }}>
                              {typeof selectedTaskData.output === 'string'
                                ? selectedTaskData.output
                                : JSON.stringify(selectedTaskData.output, null, 2)}
                            </Box>
                          )}
                        </Box>
                      ) : (
                        <Box sx={{ textAlign: 'center', color: ds.gray[400], py: 4 }}>
                          <Typography sx={{ fontSize: 'var(--ds-text-small)' }}>No output data</Typography>
                        </Box>
                      )}

                      {/* Error section within Output column */}
                      {selectedTaskData.error && (
                        <Box sx={{ mt: 2 }}>
                          <Box
                            role='button'
                            tabIndex={0}
                            onClick={() => setLogsExpanded(!logsExpanded)}
                            onKeyDown={(e) => {
                              if (e.key === 'Enter' || e.key === ' ') {
                                e.preventDefault();
                                setLogsExpanded(!logsExpanded);
                              }
                            }}
                            sx={{
                              display: 'flex',
                              justifyContent: 'space-between',
                              alignItems: 'center',
                              cursor: 'pointer',
                              mb: logsExpanded ? 1 : 0,
                              '&:hover': { opacity: 0.8 },
                            }}
                          >
                            <Typography
                              sx={{
                                fontSize: 'var(--ds-text-small)',
                                fontWeight: 'var(--ds-font-weight-semibold)',
                                color: ds.red[600],
                                fontFamily: ds.font.display,
                              }}
                            >
                              Error
                            </Typography>
                            <Box sx={{ display: 'flex', alignItems: 'center', gap: 'var(--ds-space-1)' }}>
                              <Button
                                composition='icon-only'
                                tone='ghost'
                                size='xs'
                                aria-label='Copy error'
                                icon={<ContentCopy sx={{ fontSize: 'var(--ds-text-small)', color: ds.red[600] }} />}
                                onClick={(e) => {
                                  e.stopPropagation();
                                  copyToClipboard(selectedTaskData.error || '', 'Error');
                                }}
                              />
                              {logsExpanded ? (
                                <ExpandLess sx={{ fontSize: 'var(--ds-text-title)', color: ds.red[600] }} />
                              ) : (
                                <ExpandMore sx={{ fontSize: 'var(--ds-text-title)', color: ds.red[600] }} />
                              )}
                            </Box>
                          </Box>
                          {logsExpanded && (
                            <Box
                              sx={{
                                backgroundColor: ds.red[100],
                                border: `1px solid ${ds.red[200]}`,
                                borderRadius: 'var(--ds-radius-md)',
                                padding: 'var(--ds-space-3)',
                                fontFamily: ds.font.mono,
                                fontSize: 'var(--ds-text-body)',
                                wordBreak: 'break-word',
                                whiteSpace: 'pre-wrap',
                                color: ds.red[600],
                              }}
                            >
                              {selectedTaskData.error}
                            </Box>
                          )}
                        </Box>
                      )}
                    </Box>
                  </Box>
                </Box>
                {/* Called Workflow Tasks — surfaces the called workflow's nested tasks
                    (populated by backend processWorkflowHistory) so users can see each
                    step's Input/Output without leaving the parent run. */}
                {selectedTaskData.type === 'core.call-workflow' &&
                  Array.isArray(selectedTaskData.children) &&
                  selectedTaskData.children.length > 0 && (
                    <CallWorkflowChildren tasks={selectedTaskData.children} copyToClipboard={copyToClipboard} />
                  )}

                {/* Group tasks — a group runs its tasks once as a single step, so
                    its children are a flat task list (same synthesized-container
                    shape as call-workflow, no per-iteration wrapper). */}
                {selectedTaskData.type === 'core.group' && Array.isArray(selectedTaskData.children) && selectedTaskData.children.length > 0 && (
                  <CallWorkflowChildren tasks={selectedTaskData.children} copyToClipboard={copyToClipboard} />
                )}

                {/* Matrix tasks — one entry per `<id>-<n>` child, folded by foldMatrixTasks. */}
                {selectedTaskData.isMatrix && Array.isArray(selectedTaskData.children) && (
                  <ForeachIterationChildren entries={selectedTaskData.children} copyToClipboard={copyToClipboard} />
                )}

                {/* Foreach iterations — per-iteration drill-down (populated by backend
                    processWorkflowHistory, which groups loop children into synthetic
                    "Iteration N" containers). */}
                {selectedTaskData.type === 'core.foreach' &&
                  (Array.isArray(selectedTaskData.children) && selectedTaskData.children.length > 0 ? (
                    <ForeachIterationChildren entries={selectedTaskData.children} copyToClipboard={copyToClipboard} />
                  ) : (
                    String(selectedTaskData.status ?? '').toUpperCase() === 'COMPLETED' && (
                      <Typography sx={{ mt: 2, fontSize: 'var(--ds-text-caption)', color: ds.gray[600], fontStyle: 'italic' }}>
                        0 iterations — the items list was empty
                      </Typography>
                    )
                  ))}
              </>
            ) : (
              renderDetailPanelFallback()
            )}
          </Box>
        </Box>
      </Box>
    </Box>
  );
};

export default ExecutionsView;
