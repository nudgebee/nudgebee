import React, { Fragment, useState, useEffect, useCallback, useMemo, useRef } from 'react';
import { Box, Typography, Dialog, Tabs, Tab, Autocomplete, TextField } from '@mui/material';
import { Callout } from '@ui/Callout';
import { Chip } from '@ui/Chip';
import { Label } from '@ui/Label';
import { Switch } from '@ui/Switch';
import { Button } from '@ui/Button';
import { Modal } from '@ui/Modal';
import { PlayArrow, Timer, Storage, GridView, ErrorOutline, Close, AltRoute, Check } from '@mui/icons-material';
import { FormCard, FormField } from '@shared/forms/FormComponents';
import { ds } from 'src/utils/colors';
import JsonTreeView from '@shared/viewers/JsonTreeView';
import type { Node } from 'reactflow';
import { DraggableOutputField } from './components/action-modal';
import { useTaskFormData } from './hooks/data-fetchers/useTaskFormData';
import { useTicketDynamicFields } from './hooks/data-fetchers/useTicketDynamicFields';
import { getTicketProjectFieldLabel } from '@components/tickets/ticketProjectLabels';
import { useOptionsSource } from './hooks/data-fetchers/useOptionsSource';
import { useDmUserOptions } from './hooks/data-fetchers/useDmUserOptions';
import { useSelectedNodeConfig } from './hooks/useSelectedNodeConfig';
import { validateTaskData, TCP_PORT_ERROR } from './hooks/useTaskValidation';
import TemplateTextField, { TemplateSuggestion } from './components/TemplateTextField';
import PlatformFieldItem from './components/PlatformFieldItem';
import HybridField from './components/HybridField';
import AccountField from './components/AccountField';
import CallWorkflowFields from './components/CallWorkflowFields';
import SubTasksEditor from './components/subtasks/SubTasksEditor';
import { SUBTASK_BLOCKED_TYPES } from './constants/subtaskConstants';
import FilterDropdown from '@ui/FilterDropdown';
import { getPreviousTasksForNode, getSwitchChildNodeIds, getSwitchDryRunEligibility } from './utils/templateUtils';
import {
  DBMS_OPTIONS,
  formatFieldLabel,
  getCodeLanguage,
  getDropdownOptionsForField,
  getExamplePlaceholder,
  isWebhookProvider,
  notConnectedHint,
  notConnectedLabel,
  parseJsonExample,
  PROVIDER_LABELS,
  resolveFieldType,
  normalizeStoredObjectValue,
  resolveObjectFieldValue,
  type SchemaProperty,
} from './utils/fieldTypeUtils';
import { getUpstreamSuggestedValues } from './utils/getUpstreamSuggestedValues';
import { splitListInput } from './utils/splitListInput';
import { parseDurationToSeconds, sanitizeTaskId } from './utils/taskUtils';
import { describeScriptRunLocation, executorSupportsAccount, scriptLogin, ScriptAccountProvider } from './utils/scriptRunLocation';
import type { RunTaskOutcome } from './utils/runTaskResult';
import { EVENT_ACCOUNT_TEMPLATE, followPageAccount, listensToSeveralAccounts } from './utils/listenAccounts';
import { triggerInputFields } from './utils/triggerPayloadMock';
import { describeScriptRunLocation, executorSupportsAccount, scriptLogin, ScriptAccountProvider } from './utils/scriptRunLocation';
import type { RunTaskOutcome } from './utils/runTaskResult';
import apiWorkflow from '@api1/workflow';
import apiAccount from '@api1/account';
import apiIntegrations from '@api1/integrations';
import { isTenantAdmin } from '@lib/auth';
import { useBrandingConfig } from '@hooks/useTenantBranding';
import { isUrlFieldName, urlFieldStatus } from 'src/utils/url';
import { DurationField, TemplateExpressionField, FailurePolicyField, HooksField, KeyValueField, MatrixField } from './components/advanced-config';
import CollapsableCard from '@ui/CollapsableCard';
import {
  TimestampPicker,
  JsonEditor,
  ArrayEditor,
  PasswordField,
  DurationInput,
  KeyValueHybridField,
  MultiSelectChips,
  CodeEditorWithLanguage,
  NestedSchemaEditor,
} from './components/WorkflowFieldComponents';
import { StableTextField, StableTextarea, StableNumberField } from './components/StableFormFields';
import FieldGuidance from './components/FieldGuidance';
import ApprovalSkipPanel from './components/ApprovalSkipPanel';
import type { ApprovalSkip } from '@api1/workflow/types';

// Built-in dynamic variables exposed to subject/body of the workflow email action.
// Mirrors the keys added to the Gonja context in runbook-server templating.go so the
// frontend picker offers exactly what the backend can resolve at render time.
const EMAIL_BUILTIN_VARIABLES: TemplateSuggestion[] = [
  { type: 'builtin', text: 'date', description: 'Current date — DDMMYYYY (e.g. 14042026)', insertText: '{{ date }}' },
  { type: 'builtin', text: 'date_iso', description: 'Current date — YYYY-MM-DD (e.g. 2026-04-14)', insertText: '{{ date_iso }}' },
  { type: 'builtin', text: 'date_us', description: 'Current date — MM/DD/YYYY (e.g. 04/14/2026)', insertText: '{{ date_us }}' },
  { type: 'builtin', text: 'time', description: 'Current time — HHMM (e.g. 1530)', insertText: '{{ time }}' },
  { type: 'builtin', text: 'time_hms', description: 'Current time — HH:MM:SS (e.g. 15:30:45)', insertText: '{{ time_hms }}' },
  { type: 'builtin', text: 'datetime', description: 'Date + time — DDMMYYYY_HHMM (e.g. 14042026_1530)', insertText: '{{ datetime }}' },
  { type: 'builtin', text: 'timestamp_iso', description: 'Full ISO 8601 timestamp', insertText: '{{ timestamp_iso }}' },
  {
    type: 'builtin',
    text: 'local time (tz)',
    description: 'Current time in a timezone — IANA name + strftime codes (%Y-%m-%d %H:%M)',
    insertText: '{{ now() | tz("Asia/Kolkata") | strftime("%Y-%m-%d %H:%M %Z") }}',
  },
  {
    type: 'builtin',
    text: 'local time (date_format)',
    description: 'Current time in a timezone — Go reference layout (2006-01-02 15:04)',
    insertText: '{{ now() | tz("Asia/Kolkata") | date_format("2006-01-02 15:04") }}',
  },
];

// Task names whose subject/body fields should expose the email built-in variable picker.
const EMAIL_TASK_NAMES = new Set(['notifications.email']);

// Tasks that don't support individual task execution (task trigger)
const TASKS_WITHOUT_INDIVIDUAL_RUN = new Set([
  'core.group',
  'core.switch',
  'core.foreach',
  'core.call-workflow',
  'llm.router',
  'core.approval',
  'core.wait',
  'llm.event_investigate',
]);

// Tasks that don't support dry run (these skip execution during dry run)
const TASKS_WITHOUT_DRY_RUN = new Set(['k8s.vertical_rightsize', 'k8s.horizontal_rightsize', 'k8s.pv_rightsize']);

type DryRunEntry = { status: string; output: any; error?: string };

// Split a dry-run result's tasks into: the selected task's result, per-child-branch results (for
// switch tasks, keyed by original child id), and a map of other task outputs (previous tasks).
// Extracted from handleDryRunCurrentTask to keep its cognitive complexity under the SonarQube cap.
const splitDryRunResult = (
  result: any,
  selectedNodeId: string,
  selectedTaskConfigId: string | undefined,
  isSwitchTask: boolean,
  switchSanitizedId: string,
  switchChildTaskIds: string[]
): {
  current: DryRunEntry | null;
  children: Array<{ id: string } & DryRunEntry>;
  previous: Record<string, DryRunEntry>;
} => {
  const tasks: any[] = Array.isArray(result?.tasks) ? result.tasks : [];
  const isSelected = (taskId: string) => taskId === selectedTaskConfigId || taskId === selectedNodeId;

  const currentTask = tasks.find((t: any) => isSelected(t.id));
  const workflowFailed = result?.status === 'FAILED';
  let current: DryRunEntry | null;
  if (currentTask) {
    // If the workflow as a whole failed, surface the workflow error on the current task card
    // even when the task row itself came back as COMPLETED (e.g. the switch's output trace was
    // captured before the failure, or an inline task errored after writing partial output).
    const taskStatus = workflowFailed ? 'FAILED' : currentTask.status;
    const taskError = currentTask.error || (workflowFailed ? result?.error : undefined);
    current = { status: taskStatus, output: currentTask.output, error: taskError };
  } else if (isSwitchTask) {
    current = { status: result?.status || 'COMPLETED', output: null, error: result?.error };
  } else if (workflowFailed) {
    current = { status: 'FAILED', output: null, error: result?.error };
  } else {
    current = tasks.length > 0 ? { status: result?.status || 'UNKNOWN', output: result?.output, error: result?.error } : null;
  }

  const expectedChildRenamedIds = new Set(switchChildTaskIds.map((cid) => `${switchSanitizedId}-${cid}`));
  const previous: Record<string, DryRunEntry> = {};
  const childTraces: Record<string, any> = {};
  tasks.forEach((task: any) => {
    if (isSelected(task.id)) return;
    if (isSwitchTask && expectedChildRenamedIds.has(task.id)) {
      childTraces[task.id] = task;
      return;
    }
    previous[task.id] = { status: task.status, output: task.output, error: task.error };
  });

  const children: Array<{ id: string } & DryRunEntry> = [];
  if (isSwitchTask) {
    switchChildTaskIds.forEach((childId) => {
      const trace = childTraces[`${switchSanitizedId}-${childId}`];
      if (trace) children.push({ id: childId, status: trace.status, output: trace.output, error: trace.error });
    });
  }

  return { current, children, previous };
};

interface ActionDetailsSidebarProps {
  open: boolean;
  onClose: () => void;
  selectedActionType: string | null;
  nodes: Node[];
  edges?: any[];
  onTaskDataChange: (taskData: any) => void;
  onTaskConfigChange?: (field: string, value: any) => void;
  taskDefinitions: any[];
  taskData: any;
  validationErrors?: Record<string, string>;
  viewOnlyMode?: boolean;
  previousNodeOutputSchema?: any;
  accountId?: string;
  onRunPreviousSteps?: (taskId: string) => Promise<Record<string, any>>;
  onDryRunToTask?: (taskId: string, unsavedConfig?: any) => Promise<any>;
  onRunTask?: (taskType: string, params: any) => Promise<RunTaskOutcome>;
  // Title label when there is no canvas node (Task Runner); mirrors the builder's node label.
  actionLabel?: string;
  workflowInputs?: Array<{ id: string; type: string; description?: string; default?: any }>;
  workflowTimeout?: string;
  onToggleDisable?: (disable: boolean) => void;
  // Currently-edited workflow id. Used by the Call Workflow node editor to exclude
  // the current workflow from its picker (a workflow cannot recursively call itself).
  currentWorkflowId?: string;
  // Called when the user attempts to close the sidebar with unsaved edits. Parent
  // is expected to render a sibling Keep/Discard confirmation dialog and may pass
  // the in-flight pendingData back via the `pendingData` prop if the user cancels.
  onRequestCloseWithUnsaved?: (pendingData: any) => void;
  // In-flight edits to re-seed into the form on reopen (after user Cancelled the
  // close-confirmation dialog). Consumed once on open and then cleared by parent.
  pendingData?: any;
  onPendingDataConsumed?: () => void;
  // 'dialog' (default) renders the builder's full-screen modal. 'inline' renders
  // the same header + Config/Test columns as an embeddable panel that fills its
  // parent container (used by the standalone Task Runner page). Inline mode drops
  // the Previous Actions column — there is no surrounding workflow graph.
  variant?: 'dialog' | 'inline';
  // Error the last server validation reported for this step, if any.
  serverError?: string | null;
  // An approval step's "run without approval" mark (#44556), and the notebook
  // callback that keeps the workflow's marks in step with the panel.
  approvalSkip?: ApprovalSkip | null;
  onApprovalSkipChange?: (taskId: string, skip: ApprovalSkip | null) => void;
  // Changes on every save or publish, so the panel drops a check of an older definition.
  approvalSkipDefinitionVersion?: string;
}

const DEFAULT_FORM_FIELD_PROPS = {
  limitTags: 0,
  minWidth: '',
  onSelect: () => {},
  customRender: null,
  rows: 1,
  maxRows: 1,
  minRows: 1,
  maxLength: 500,
};

// Status color mapping for dry-run results
/** The same status axis as getStatusColor, expressed as a ds/Label tone. */
const getStatusTone = (status: string): 'success' | 'critical' | 'info' | 'neutral' => {
  switch (status?.toUpperCase()) {
    case 'COMPLETED':
      return 'success';
    case 'FAILED':
      return 'critical';
    case 'RUNNING':
    case 'IN_PROGRESS':
      return 'info';
    default:
      return 'neutral';
  }
};

const getStatusColor = (status: string) => {
  switch (status?.toUpperCase()) {
    case 'COMPLETED':
      return { bg: 'var(--ds-green-100)', text: 'var(--ds-green-700)', border: 'var(--ds-green-300)' };
    case 'FAILED':
      return { bg: 'var(--ds-red-200)', text: 'var(--ds-red-700)', border: 'var(--ds-red-300)' };
    case 'RUNNING':
    case 'IN_PROGRESS':
      return { bg: 'var(--ds-blue-200)', text: 'var(--ds-blue-700)', border: 'var(--ds-blue-300)' };
    case 'PENDING':
      return { bg: 'var(--ds-background-300)', text: 'var(--ds-brand-500)', border: 'var(--ds-brand-200)' };
    default:
      return { bg: 'var(--ds-background-300)', text: 'var(--ds-brand-500)', border: 'var(--ds-brand-200)' };
  }
};

/** Renders an Autocomplete option with a bold name and muted description line. */
const renderDescriptiveOption = (
  props: React.HTMLAttributes<HTMLLIElement>,
  option: string,
  options: Array<{ value: string; description?: string }>
) => {
  const found = options.find((o) => o.value === option);
  return (
    <li {...props} key={option}>
      <Box sx={{ py: ds.space[0] }}>
        <Typography
          component='span'
          sx={{ fontWeight: 'var(--ds-font-weight-semibold)', fontSize: 'var(--ds-text-body)', color: ds.blue[500], fontFamily: ds.font.mono }}
        >
          {option}
        </Typography>
        {found?.description && (
          <Typography component='p' sx={{ fontSize: 'var(--ds-text-small)', color: ds.gray[700], mt: ds.space[0], lineHeight: 1.3 }}>
            {found.description}
          </Typography>
        )}
      </Box>
    </li>
  );
};

const ActionDetailsSidebar: React.FC<ActionDetailsSidebarProps> = ({
  open,
  onClose,
  selectedActionType,
  nodes = [],
  edges = [],
  taskDefinitions = [],
  taskData,
  onTaskDataChange,
  onTaskConfigChange,
  validationErrors: committedValidationErrors = {},
  viewOnlyMode = false,
  previousNodeOutputSchema,
  accountId,
  onRunPreviousSteps: _onRunPreviousSteps,
  onDryRunToTask,
  onRunTask,
  actionLabel,
  workflowInputs = [],
  workflowTimeout,
  onToggleDisable,
  currentWorkflowId,
  onRequestCloseWithUnsaved,
  pendingData,
  onPendingDataConsumed,
  variant = 'dialog',
  serverError,
  approvalSkip,
  onApprovalSkipChange,
  approvalSkipDefinitionVersion,
}) => {
  const [localData, setLocalData] = useState(taskData || {});

  // Field-level validation errors shown inline must reflect the in-flight
  // `localData`, not the parent's committed errors. The parent only
  // re-validates on Save (handleSave → onTaskDataChange), so reading the
  // committed prop left a required-field error like "account id is required"
  // visible even after the user selected a value (#31887). Recomputing against
  // localData with the same validator the parent uses clears each field's error
  // the moment it becomes valid. When the task has no input schema (raw-JSON
  // config path), validateTaskData reports nothing, so fall back to the
  // committed prop and don't silently drop any node-level errors.
  const validationErrors = useMemo(() => {
    if (!selectedActionType) return committedValidationErrors;
    const schema = taskDefinitions.find((td: any) => td.name === selectedActionType);
    if (!schema?.input_schema) return committedValidationErrors;
    return validateTaskData(selectedActionType, localData, taskDefinitions).errors;
  }, [selectedActionType, localData, taskDefinitions, committedValidationErrors]);
  // A malformed TCP port can only fail the run, so block Run Task. Empty required
  // fields still reach the server on purpose: its message is the one users see.
  const hasInvalidPort = selectedActionType === 'network.tcp' && validationErrors.port === TCP_PORT_ERROR;
  // Non-blocking date-format lint warnings (e.g. mixing strftime %-codes with the Go
  // reference layout). Surfaced as an advisory banner, not per-field errors.
  const validationWarnings = useMemo(() => {
    if (!selectedActionType) return {} as Record<string, string>;
    const schema = taskDefinitions.find((td: any) => td.name === selectedActionType);
    if (!schema?.input_schema) return {} as Record<string, string>;
    return validateTaskData(selectedActionType, localData, taskDefinitions).warnings;
  }, [selectedActionType, localData, taskDefinitions]);
  // Snapshot of the last data committed to the parent (via Save or external sync).
  // Used to detect "is this edit dirty vs. what's persisted in workflow state?" so
  // the Save button can tick out only when there's something to save and the close
  // confirmation can ask Keep/Discard only when changes exist.
  const [committedSnapshot, setCommittedSnapshot] = useState<string>(() => JSON.stringify(taskData || {}));

  // Workflow configs state
  const [workflowConfigs, setWorkflowConfigs] = useState<Array<{ key: string; value: string; type: string }>>([]);
  const [showAllConfigs, setShowAllConfigs] = useState(false);
  const [showAllTriggerFields, setShowAllTriggerFields] = useState(false);

  // Default provider (logs / metrics / traces) for the currently selected
  // account, shown as a read-only chip below the account dropdown for any
  // observability task whose schema declares `account_provider_type`. The
  // resolved kind is driven by the selected action type so the Traces action
  // shows the trace provider, Metrics shows the metric provider, etc.
  const [defaultProvider, setDefaultProvider] = useState<string>('');

  // Use ref to track the latest localData for stable callbacks
  const localDataRef = useRef(localData);
  localDataRef.current = localData;

  // Refs for stable access in callbacks without adding to dependency arrays
  const taskDefinitionsRef = useRef(taskDefinitions);
  taskDefinitionsRef.current = taskDefinitions;
  const selectedActionTypeRef = useRef(selectedActionType);
  selectedActionTypeRef.current = selectedActionType;

  // Task capability checks
  const supportsIndividualRun = selectedActionType ? !TASKS_WITHOUT_INDIVIDUAL_RUN.has(selectedActionType) : false;

  // Previous tasks dry-run state (left column)
  const [previousDryRunLoading, setPreviousDryRunLoading] = useState(false);
  const [previousDryRunResults, setPreviousDryRunResults] = useState<Record<string, any> | null>(null);
  const [previousDryRunError, setPreviousDryRunError] = useState<string>('');

  // Current task dry-run state (right column)
  const [currentDryRunLoading, setCurrentDryRunLoading] = useState(false);
  const [currentTaskResult, setCurrentTaskResult] = useState<{ status: string; output: any; error?: string } | null>(null);
  // Switch-only: dry-run results for direct children so the user sees which branch ran + its output.
  const [switchChildrenResults, setSwitchChildrenResults] = useState<Array<{ id: string; status: string; output: any; error?: string }>>([]);

  // Run task state (isolated task execution)
  const [runTaskLoading, setRunTaskLoading] = useState(false);
  const [runTaskResult, setRunTaskResult] = useState<{ status: string; output: any; error?: string } | null>(null);

  // Drag state
  const [isDraggingOver, setIsDraggingOver] = useState<string | null>(null);

  // Tab state for middle column
  const [activeTab, setActiveTab] = useState<'parameters' | 'condition' | 'settings'>('parameters');

  // State for IM notification channel dropdown (notifications.im task)
  const [imChannelOptions, setImChannelOptions] = useState<{ label: string; value: string }[]>([]);
  const [imTeamOptions, setImTeamOptions] = useState<{ label: string; value: string; channels?: { label: string; value: string }[] }[]>([]);
  const [imChannelLoading, setImChannelLoading] = useState(false);
  const [imNotConnected, setImNotConnected] = useState(false);

  // State for Slack join_channel channel dropdown (slack.join_channel task)
  const [slackJoinChannelOptions, setSlackJoinChannelOptions] = useState<{ label: string; value: string }[]>([]);
  const [slackJoinChannelLoading, setSlackJoinChannelLoading] = useState(false);

  // State for Google Chat join_space space dropdown (google_chat.join_space task)
  const [googleChatJoinSpaceOptions, setGoogleChatJoinSpaceOptions] = useState<{ label: string; value: string }[]>([]);
  const [googleChatJoinSpaceLoading, setGoogleChatJoinSpaceLoading] = useState(false);

  // State for Approval task IM channel dropdown (core.approval task)
  const [approvalChannelOptions, setApprovalChannelOptions] = useState<{ label: string; value: string }[]>([]);
  const [approvalChannelLoading, setApprovalChannelLoading] = useState(false);
  const [approvalNotConnected, setApprovalNotConnected] = useState(false);
  const [approvalTeamOptions, setApprovalTeamOptions] = useState<{ label: string; value: string; channels?: { label: string; value: string }[] }[]>(
    []
  );

  // Time Range mode (Relative vs Absolute) for tasks exposing duration + start_time + end_time
  const [timeMode, setTimeMode] = useState<'relative' | 'absolute'>(() => {
    if (taskData?.duration) return 'relative';
    if (taskData?.start_time || taskData?.end_time) return 'absolute';
    return 'relative';
  });

  // Change mode (By percentage vs To absolute) for tasks exposing change_by + change_to
  const [changeMode, setChangeMode] = useState<'by' | 'to'>(() => {
    if (taskData?.change_to) return 'to';
    return 'by';
  });

  // Find the current task definition
  const currentTaskDefinition = taskDefinitions.find((def) => def.name === selectedActionType);
  // The server names the field when a multi-account automation leaves a step's account empty.
  const serverErrorNamesAccount = !!serverError && serverError.includes('account_id');
  // Task descriptions come from runbook-server, which has no tenant branding
  const { title: brandTitle } = useBrandingConfig();
  const currentTaskDescription = currentTaskDefinition?.description?.replace(/\bNudgebee\b/g, () => brandTitle);

  // Use centralized hook for node config access
  const { selectedNode: hookSelectedNode, taskConfig } = useSelectedNodeConfig(nodes);

  // Confirmation state for disabling a task that has downstream dependents
  const [disableConfirmOpen, setDisableConfirmOpen] = useState(false);

  const directDependentsCount = useMemo(() => {
    if (!hookSelectedNode) return 0;
    return (edges || []).filter((e: any) => e.source === hookSelectedNode.id).length;
  }, [edges, hookSelectedNode]);

  const handleDisableToggle = (nextChecked: boolean) => {
    if (!onToggleDisable) return;
    if (nextChecked && directDependentsCount > 0) {
      setDisableConfirmOpen(true);
      return;
    }
    onToggleDisable(nextChecked);
  };

  // Use custom hook for API data
  const {
    cloudAccounts,
    integrations,
    namespaces,
    namespacesLoading,
    notifications,
    ticketConfigurations,
    resourceTypes,
    resourceNames,
    resourceNamesLoading,
    workloadKinds,
    workloadKindsLoading,
    hasResourceNameField,
  } = useTaskFormData(currentTaskDefinition, selectedActionType, localData);

  // Stable ref for cloudAccounts so handleDataChange can resolve the cloud
  // provider type for the selected account without adding cloudAccounts to its
  // dep array (which would break callback identity on every fetch).
  const cloudAccountsRef = useRef(cloudAccounts);
  cloudAccountsRef.current = cloudAccounts;

  // Ticket create task - dynamic field support
  const isTicketCreateTask = selectedActionType === 'tickets.create';
  // Any ticket.* task; opts the hook into resolving the tool type from the
  // selected integration so VisibleWhen-driven fields can branch on it.
  const isTicketTask = !!selectedActionType?.startsWith('tickets.');
  const {
    ticketProjects,
    ticketProjectsLoading,
    ticketIssueTypes,
    ticketIssueTypesLoading,
    ticketDynamicFields,
    ticketFieldOptions,
    ticketFieldOptionsLoading,
    ticketTool,
    ticketSeverityField,
    searchTicketField,
  } = useTicketDynamicFields({
    isTicketCreateTask,
    isTicketTask,
    integrationId: localData?.integration_id || '',
    projectKey: localData?.project_key || '',
    ticketType: localData?.ticket_type || '',
  });

  // Generic options_source data fetching (e.g., onboarded_users for email recipients)
  // Enrich formValues with accountId so fetchers like mcp_tools can access it
  const enrichedFormValues = useMemo(() => ({ ...localData, _accountId: accountId }), [localData, accountId]);
  const optionsSourceData = useOptionsSource(currentTaskDefinition, enrichedFormValues);

  // Get selected node and previous tasks - memoized to prevent unnecessary re-renders
  const selectedNode = useMemo(() => nodes.find((node) => node.selected && (node.type === 'action' || node.type === 'switch')), [nodes]);

  const previousTasks = useMemo(
    () => (selectedNode ? getPreviousTasksForNode(selectedNode.id, nodes, edges, taskDefinitions) : []),
    [selectedNode, nodes, edges, taskDefinitions]
  );

  // Switch tasks need direct children connected and no chained switch as a child to be dry-runnable.
  const switchDryRunStatus = useMemo(() => {
    if (selectedActionType !== 'core.switch' || !selectedNode) {
      return { allowed: true, reason: '' };
    }
    const { allowed, reason } = getSwitchDryRunEligibility(selectedNode.id, nodes, edges ?? []);
    return { allowed, reason };
  }, [selectedActionType, selectedNode, nodes, edges]);

  const switchUpstreamValues = useMemo(() => {
    if (selectedActionType !== 'core.switch' || !selectedNode) {
      return null;
    }
    const expression = localData?.expression || '';
    return getUpstreamSuggestedValues(expression, nodes, edges ?? []);
  }, [selectedActionType, selectedNode, localData?.expression, nodes, edges]);

  const isTaskDisabled = selectedNode?.data?.taskConfig?.disabled === true;
  const supportsDryRun =
    (selectedActionType ? !TASKS_WITHOUT_DRY_RUN.has(selectedActionType) : false) && switchDryRunStatus.allowed && !isTaskDisabled;

  useEffect(() => {
    const next = taskData || {};
    const nextStr = JSON.stringify(next);
    // Adopt external parent updates into BOTH buffers (snapshot + localData) only
    // when the form is clean. If the user has in-flight edits, leave both
    // unchanged — otherwise a parent push (including our own applyAutoDefault
    // round-tripping through onTaskDataChange) would absorb the in-flight edits
    // into the baseline and silently hide the Save button.
    if (JSON.stringify(localData) === committedSnapshot) {
      setCommittedSnapshot(nextStr);
      setLocalData(next);
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [taskData]);

  // Re-seed the form with in-flight edits when the parent reopens the sidebar
  // after the user clicked Cancel on the close-confirmation dialog. Consumed once,
  // then parent clears it so subsequent renders do not overwrite live edits.
  useEffect(() => {
    if (open && pendingData) {
      setLocalData(pendingData);
      onPendingDataConsumed?.();
    }
  }, [open, pendingData, onPendingDataConsumed]);

  const isDirty = useMemo(() => {
    if (viewOnlyMode) return false;
    return JSON.stringify(localData) !== committedSnapshot;
  }, [localData, committedSnapshot, viewOnlyMode]);

  const handleSave = useCallback(() => {
    onTaskDataChange(localData);
    setCommittedSnapshot(JSON.stringify(localData));
  }, [localData, onTaskDataChange]);

  // Auto-populated changes (schema defaults, normalization, derived fields) are
  // not user edits — they update local state without immediately pushing
  // to parent, preventing the node from becoming dirty on mount/unmount.
  // Changes are committed to parent on explicit user save.
  // Also sync-writes localDataRef so sibling auto-default effects in the same
  // render tick build on the freshly merged object instead of clobbering each
  // other from the stale render-time ref value.
  const applyAutoDefault = useCallback((updated: any) => {
    const prevLocalStr = JSON.stringify(localDataRef.current);
    localDataRef.current = updated;
    setLocalData(updated);
    // Only refresh the committed baseline when the form was clean — otherwise
    // a derived auto-default (ticket_tool mirror, provider backfill, etc.)
    // firing AFTER the user has typed would absorb the in-flight edits into
    // the baseline and silently hide the Save button.
    setCommittedSnapshot((prev) => (prevLocalStr === prev ? JSON.stringify(updated) : prev));
  }, []);

  const requestClose = useCallback(() => {
    if (viewOnlyMode || !isDirty) {
      onClose();
      return;
    }
    // Don't call onClose() here — parent closes the sidebar without deselecting
    // the node, so Cancel→reopen preserves the selected node and its taskData.
    // Parents that don't render a Keep/Discard dialog fall back to a plain close
    // (otherwise the close button would be dead while the form is dirty).
    if (onRequestCloseWithUnsaved) {
      onRequestCloseWithUnsaved(localData);
    } else {
      onClose();
    }
  }, [viewOnlyMode, isDirty, onClose, onRequestCloseWithUnsaved, localData]);

  // Resync Time Range mode when switching to a different action node
  useEffect(() => {
    if (taskData?.duration) setTimeMode('relative');
    else if (taskData?.start_time || taskData?.end_time) setTimeMode('absolute');
    else setTimeMode('relative');
    if (taskData?.change_to) setChangeMode('to');
    else setChangeMode('by');
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [selectedActionType]);

  // Commit schema defaults to localData on task selection so values are
  // included in the trigger payload even when the user never touches the
  // field. Covers locked (read_only) defaults like
  // kind=PersistentVolumeClaim on PV Rightsize as well as any other
  // primitive default (e.g. boolean toggles, enum selectors).
  useEffect(() => {
    const schema = taskDefinitions.find((td: any) => td.name === selectedActionType);
    const inputSchema = schema?.input_schema;
    if (!inputSchema) return;
    const current = localDataRef.current || {};
    const updates: Record<string, any> = {};
    for (const [fieldName, fs] of Object.entries(inputSchema)) {
      const f = fs as SchemaProperty;
      if (f.default === undefined || f.default === null || f.default === '') continue;
      if (current[fieldName] !== undefined && current[fieldName] !== '') continue;
      updates[fieldName] = f.default;
    }
    if (Object.keys(updates).length === 0) return;
    const updated = { ...current, ...updates };

    applyAutoDefault(updated);
  }, [selectedActionType, taskDefinitions, applyAutoDefault]);

  // Ensure duration default is committed when Time Range group defaults to 'relative' but taskData is missing duration
  useEffect(() => {
    const schema = taskDefinitions.find((td: any) => td.name === selectedActionType);
    const inputSchema = schema?.input_schema || {};
    const hasAll = inputSchema.duration && inputSchema.start_time && inputSchema.end_time;
    if (!hasAll || timeMode !== 'relative') return;
    const current = localDataRef.current || {};
    if (current.duration || current.start_time || current.end_time) return;
    const defaultD = ((inputSchema.duration as SchemaProperty)?.default as string) ?? '1h';
    const updated = { ...current, duration: defaultD };

    applyAutoDefault(updated);
  }, [selectedActionType, timeMode, taskDefinitions, applyAutoDefault]);

  // Normalize object-type fields stored as a string (e.g., headers: "" → {}).
  // Unparseable text is left alone — it is a JsonEditor edit in progress, and
  // rewriting it mid-keystroke wiped what the user had typed.
  // Template strings like "{{workflow.secrets.mcp_headers}}" are preserved so the backend
  // can resolve them to a map at runtime via ProcessValue (runbook-server templating.go).
  useEffect(() => {
    const schema = taskDefinitions.find((td: any) => td.name === selectedActionType);
    if (!schema?.input_schema) {
      return;
    }

    let needsNormalize = false;
    const normalized = { ...localDataRef.current };

    for (const [key, fieldSchema] of Object.entries(schema.input_schema)) {
      const fs = fieldSchema as SchemaProperty;
      const isObjectType = fs.type === 'object' || fs.type === 'map[string]string' || fs.type === 'map[string]any';
      if (!isObjectType || !(key in normalized)) {
        continue;
      }
      // No opts needed: an object-typed field never resolves to resource_dropdown.
      const normalizedValue = normalizeStoredObjectValue(normalized[key], resolveFieldType(key, fs) === 'json');
      if (normalizedValue.changed) {
        normalized[key] = normalizedValue.value;
        needsNormalize = true;
      }
    }

    if (needsNormalize) {
      applyAutoDefault(normalized);
    }
  }, [selectedActionType, taskDefinitions, applyAutoDefault]);

  // Resolve a cloud account ID to a normalized provider type token for use in
  // the synthetic `account_provider_type` form field. Tasks use this to drive
  // VisibleWhen on provider-specific fields (e.g. region/log_group for AWS,
  // log_analytics_workspace for Azure) without baking the provider into the
  // form schema directly. Returns "" when the account is not in the dropdown
  // (which clears the field downstream).
  const resolveAccountProviderType = useCallback((accountId: string | undefined): string => {
    if (!accountId) return '';
    const account = cloudAccountsRef.current.find((a) => a.value === accountId);
    if (!account) return '';
    if (account.account_type?.toLowerCase() === 'kubernetes') return 'k8s';
    switch (account.cloud_provider) {
      case 'AWS':
        return 'aws';
      case 'Azure':
        return 'azure';
      case 'GCP':
        return 'gcp';
      default:
        return '';
    }
  }, []);

  // Resolve the chip text shown below the account dropdown that tells the
  // user which log provider their query will actually hit. For cloud accounts
  // we route through the cloud-collector regardless of any default override
  // configured on the account, so the chip is hardcoded per cloud type to
  // match the actual routing in Execute. For k8s accounts the agent picks
  // the provider, so we delegate to the existing observability_get_default_provider RPC
  // action.
  // Resolve which observability provider kind (logs / metrics / traces) the
  // currently selected task is asking about. Drives both the backend
  // observability_get_default_provider call and the chip label so the Traces action shows
  // the trace provider, not the log provider. Falls back to 'logs' to preserve
  // existing behavior for any future task whose name doesn't match.
  const defaultProviderKind: 'logs' | 'metrics' | 'traces' = useMemo(() => {
    if (selectedActionType === 'observability.traces') return 'traces';
    if (selectedActionType === 'observability.metrics') return 'metrics';
    return 'logs';
  }, [selectedActionType]);

  useEffect(() => {
    const schema = taskDefinitionsRef.current.find((td: any) => td.name === selectedActionTypeRef.current);
    if (!schema?.input_schema?.account_provider_type) {
      setDefaultProvider('');
      return;
    }
    const accountIdValue = localData?.account_id;
    if (!accountIdValue) {
      setDefaultProvider('');
      return;
    }
    const providerType = resolveAccountProviderType(accountIdValue);
    // Cloud account types: hardcoded display per (kind, cloud) matches the
    // cloud-collector routing in logs_task.go / metrics_task.go. Traces have
    // no cloud-specific routing — the agent's TraceProvider feature decides,
    // so we always fall through to the backend resolver for traces.
    const cloudChipText: Record<'logs' | 'metrics', Record<string, string>> = {
      logs: {
        aws: 'AWS CloudWatch Logs',
        azure: 'Azure Log Analytics',
        gcp: 'GCP Cloud Logging',
      },
      metrics: {
        // Note: metrics_task.go routes Azure through the aws_cloudwatch provider
        // key internally, but the user-facing label still names the actual cloud
        // service to avoid misbranding.
        aws: 'AWS CloudWatch Metrics',
        azure: 'Azure Monitor Metrics',
      },
    };
    const kindChips = defaultProviderKind === 'traces' ? undefined : cloudChipText[defaultProviderKind];
    if (providerType && kindChips && kindChips[providerType]) {
      setDefaultProvider(kindChips[providerType]);
      return;
    }
    // k8s accounts (or unknown / traces on any account): ask services-server
    // to resolve via the agent's default provider feature for this kind.
    let cancelled = false;
    apiAccount
      .getDefaultProvider({ account_id: accountIdValue, provider_type: defaultProviderKind })
      .then((res: any) => {
        if (cancelled) return;
        const provider = res?.data?.data?.observability_get_default_provider?.provider || '';
        setDefaultProvider(provider);
      })
      .catch(() => {
        if (!cancelled) setDefaultProvider('');
      });
    return () => {
      cancelled = true;
    };
  }, [localData?.account_id, selectedActionType, resolveAccountProviderType, defaultProviderKind]);

  // Single effect that resolves and writes account_provider_type.
  // Combines back-fill (for saved workflows) and ES refinement (k8s → k8s_es
  // when default log provider is ES) into one place so there is exactly one
  // writer and no effect loops. The ES refinement is logs-only — for traces
  // / metrics, `defaultProvider` reflects a different kind and must not flip
  // the k8s account type.
  useEffect(() => {
    if (cloudAccounts.length === 0) return;
    const schema = taskDefinitionsRef.current.find((td: any) => td.name === selectedActionTypeRef.current);
    if (!schema?.input_schema?.account_provider_type) return;
    const accountId = localDataRef.current?.account_id;
    if (!accountId) return;
    let expected = resolveAccountProviderType(accountId);
    if (!expected) return;
    if (expected === 'k8s' && defaultProviderKind === 'logs' && defaultProvider?.toLowerCase() === 'es') {
      expected = 'k8s_es';
    }
    if (localDataRef.current?.account_provider_type === expected) return;

    const updated = { ...localDataRef.current, account_provider_type: expected };
    applyAutoDefault(updated);
  }, [cloudAccounts, selectedActionType, resolveAccountProviderType, defaultProvider, defaultProviderKind, applyAutoDefault]);

  // Mirror the resolved ticket tool (from useTicketDynamicFields) into the
  // synthetic `ticket_tool` form field so VisibleWhen-driven fields on ticket
  // tasks can branch on it. Handles both initial open (back-fill from saved
  // integration_id) and user changes. When the tool changes, clear any now-
  // hidden fields so stale values are not submitted.
  useEffect(() => {
    const schema = taskDefinitionsRef.current.find((td: any) => td.name === selectedActionTypeRef.current);
    if (!schema?.input_schema?.ticket_tool) return;
    const current = localDataRef.current?.ticket_tool || '';
    const next = ticketTool || '';
    if (current === next) return;
    // On reopen, integration_id is restored from saved data but useTicketDynamicFields
    // hasn't loaded the integration configs yet, so `ticketTool` is transiently ''.
    // Don't treat that as the user clearing the integration — otherwise we'd wipe
    // `ticket_tool` and every visible_when-gated field (project_key, …) before the
    // config fetch completes, permanently losing the saved values.
    const integrationId = localDataRef.current?.integration_id || '';
    if (integrationId && !next && current) return;

    const updated = { ...localDataRef.current };
    if (next) {
      updated.ticket_tool = next;
    } else {
      delete updated.ticket_tool;
    }
    // Drop any field now hidden by the new ticket_tool value.
    for (const [fieldName, fieldSchema] of Object.entries(schema.input_schema)) {
      const fs = fieldSchema as SchemaProperty;
      if (fs.visible_when?.field === 'ticket_tool') {
        const isVisible = next && fs.visible_when.value.includes(next);
        if (!isVisible && fieldName in updated) delete updated[fieldName];
      }
    }
    applyAutoDefault(updated);
  }, [ticketTool, selectedActionType, applyAutoDefault]);

  // Reset state when action type changes or modal closes
  useEffect(() => {
    if (!open || !selectedActionType) {
      setPreviousDryRunResults(null);
      setPreviousDryRunError('');
      setCurrentTaskResult(null);
      setRunTaskResult(null);
    }
  }, [open, selectedActionType]);

  // Fetch workflow configs when sidebar opens
  useEffect(() => {
    const fetchConfigs = async () => {
      if (!open || !accountId) {
        return;
      }
      try {
        const response: any = await apiWorkflow.listConfigs(accountId);
        if (response?.data?.config_list) {
          // Drop tenant-scoped rows for users without tenant access. Defense-in-depth
          // — backend already filters, but this keeps the sidebar consistent with
          // what the workflow engine will resolve at execution time.
          const canUseTenantConfigs = isTenantAdmin();
          const rows = (response.data.config_list as any[]).filter((c) => (canUseTenantConfigs ? true : !!c.account_id));
          setWorkflowConfigs(
            rows.map((config: any) => ({
              key: config.key,
              value: config.value,
              type: config.type || 'config',
            }))
          );
        }
      } catch (error) {
        console.error('Failed to fetch workflow configs:', error);
      }
    };
    fetchConfigs();
  }, [open, accountId]);

  // Helper to map MS Teams channels to dropdown options
  const mapMsTeamsChannels = useCallback(
    (channels: any[]) =>
      channels?.map((ch: any) => ({
        label: ch.name,
        value: ch.id,
      })) || [],
    []
  );

  const isImNotificationTask =
    selectedActionType === 'notifications.im' ||
    selectedActionType === 'notifications.add_reaction' ||
    selectedActionType === 'notifications.read_thread';

  useEffect(() => {
    setImNotConnected(false);
    if (!isImNotificationTask) {
      setImChannelOptions([]);
      setImTeamOptions([]);
      return;
    }

    const provider = localData?.provider;
    if (!provider) {
      setImChannelOptions([]);
      setImTeamOptions([]);
      return;
    }

    let cancelled = false;
    setImChannelLoading(true);
    // A webhook provider's "channels" are its webhook integrations, picked by name.
    const request = isWebhookProvider(provider)
      ? apiIntegrations.listIntegrations({ type: provider, limit: 200 }).then((res: any) => ({
          data: {
            data: (res?.data?.data?.integrations_list?.rows || []).filter((row: any) => row.status !== 'disabled'),
          },
        }))
      : apiAccount.getNotificationChannelList(provider);
    request
      .then((res: any) => {
        if (cancelled) return;
        const response = res?.data?.data || [];
        setImNotConnected(res?.data?.hint === 'not_connected');

        if (provider === 'ms_teams') {
          // MS Teams has nested team/channel structure
          const teams = response.map((item: any) => ({
            label: item.name,
            value: item.id,
            channels: mapMsTeamsChannels(item.channels),
          }));
          setImTeamOptions(teams);
          setImChannelOptions([]); // Channels populated when team selected
        } else {
          // Slack and Google Chat have flat channel list
          const channels = response.map((item: any) => ({
            label: item.name,
            value: item.id,
          }));
          setImChannelOptions(channels);
          setImTeamOptions([]);
        }
      })
      .catch((error) => {
        if (cancelled) return;
        console.error('Failed to fetch IM channels:', error);
        setImChannelOptions([]);
        setImTeamOptions([]);
      })
      .finally(() => {
        if (cancelled) return;
        setImChannelLoading(false);
      });
    // Guard against out-of-order responses: a stale provider's list must not
    // overwrite the current provider's options when providers switch quickly.
    return () => {
      cancelled = true;
    };
  }, [selectedActionType, localData?.provider, mapMsTeamsChannels]);

  // Update channel options when MS Teams team is selected
  useEffect(() => {
    if (!isImNotificationTask || localData?.provider !== 'ms_teams') {
      return;
    }

    const selectedTeamId = localData?.team_id;
    if (!selectedTeamId) {
      setImChannelOptions([]);
      return;
    }

    const selectedTeam = imTeamOptions.find((t) => t.value === selectedTeamId);
    if (selectedTeam?.channels) {
      setImChannelOptions(selectedTeam.channels);
    } else {
      setImChannelOptions([]);
    }
  }, [selectedActionType, localData?.provider, localData?.team_id, imTeamOptions]);

  // Check if this is a DM notification task
  const isDmNotificationTask = selectedActionType === 'notifications.dm';
  const dmProvider = isDmNotificationTask && typeof localData?.provider === 'string' ? localData.provider : '';
  const {
    options: dmUserOptions,
    loading: dmUserLoading,
    error: dmUserError,
    retryable: dmUserRetryable,
    retry: retryDmUsers,
  } = useDmUserOptions(dmProvider);

  // Check if this is a Slack join_channel task
  const isSlackJoinChannelTask = selectedActionType === 'slack.join_channel';

  // Check if this is a Google Chat join_space task
  const isGoogleChatJoinSpaceTask = selectedActionType === 'google_chat.join_space';

  // Fetch channels for Slack join_channel task — provider is hardcoded to slack
  useEffect(() => {
    if (!isSlackJoinChannelTask) {
      setSlackJoinChannelOptions([]);
      return;
    }

    setSlackJoinChannelLoading(true);
    apiAccount
      .getNotificationChannelList('slack')
      .then((res: any) => {
        const response = res?.data?.data || [];
        const channels = response.map((item: any) => ({
          label: item.name,
          value: item.id,
        }));
        setSlackJoinChannelOptions(channels);
      })
      .catch((error) => {
        console.error('Failed to fetch Slack channels for join_channel:', error);
        setSlackJoinChannelOptions([]);
      })
      .finally(() => {
        setSlackJoinChannelLoading(false);
      });
  }, [selectedActionType]);

  // Fetch spaces for Google Chat join_space task — provider is hardcoded to google_chat.
  // The `active` flag drops a stale resolution if the user switches action type before the
  // fetch settles, so a previous task's spaces never land in this one's dropdown.
  useEffect(() => {
    let active = true;
    if (!isGoogleChatJoinSpaceTask) {
      setGoogleChatJoinSpaceOptions([]);
      return;
    }

    setGoogleChatJoinSpaceLoading(true);
    apiAccount
      .getNotificationChannelList('google_chat')
      .then((res: any) => {
        if (!active) return;
        const response = res?.data?.data || [];
        const spaces = response.map((item: any) => ({
          label: item.name,
          value: item.id,
        }));
        setGoogleChatJoinSpaceOptions(spaces);
      })
      .catch((error) => {
        if (!active) return;
        console.error('Failed to fetch Google Chat spaces for join_space:', error);
        setGoogleChatJoinSpaceOptions([]);
      })
      .finally(() => {
        if (!active) return;
        setGoogleChatJoinSpaceLoading(false);
      });

    return () => {
      active = false;
    };
  }, [isGoogleChatJoinSpaceTask]);

  // Check if this is an Approval task
  const isApprovalTask = selectedActionType === 'core.approval';

  // Fetch channels for Approval task IM notification
  useEffect(() => {
    setApprovalNotConnected(false);
    if (!isApprovalTask) {
      setApprovalChannelOptions([]);
      setApprovalTeamOptions([]);
      return;
    }

    const provider = localData?.im_provider;
    if (!provider) {
      setApprovalChannelOptions([]);
      setApprovalTeamOptions([]);
      return;
    }

    let cancelled = false;
    setApprovalChannelLoading(true);
    apiAccount
      .getNotificationChannelList(provider)
      .then((res: any) => {
        if (cancelled) return;
        const response = res?.data?.data || [];
        setApprovalNotConnected(res?.data?.hint === 'not_connected');
        if (provider === 'ms_teams') {
          // Teams lists teams, each with its channels; channels follow the picked team.
          setApprovalTeamOptions(response.map((item: any) => ({ label: item.name, value: item.id, channels: mapMsTeamsChannels(item.channels) })));
          setApprovalChannelOptions([]);
        } else {
          setApprovalChannelOptions(response.map((item: any) => ({ label: item.name, value: item.id })));
          setApprovalTeamOptions([]);
        }
      })
      .catch((error) => {
        if (cancelled) return;
        console.error('Failed to fetch approval channels:', error);
        setApprovalChannelOptions([]);
        setApprovalTeamOptions([]);
      })
      .finally(() => {
        if (cancelled) return;
        setApprovalChannelLoading(false);
      });
    return () => {
      cancelled = true;
    };
  }, [isApprovalTask, localData?.im_provider, mapMsTeamsChannels]);

  // Teams approval channels come from the picked team
  useEffect(() => {
    if (!isApprovalTask || localData?.im_provider !== 'ms_teams') {
      return;
    }
    const selectedTeam = approvalTeamOptions.find((t) => t.value === localData?.im_team_id);
    setApprovalChannelOptions(selectedTeam?.channels || []);
  }, [isApprovalTask, localData?.im_provider, localData?.im_team_id, approvalTeamOptions]);

  // Clean up dependent field values when a controlling field changes
  const cleanupDependentFields = useCallback((data: Record<string, any>, changedField: string, newValue: any) => {
    const schema = taskDefinitionsRef.current.find((td: any) => td.name === selectedActionTypeRef.current);
    if (!schema?.input_schema) return;

    for (const [fieldName, fieldSchema] of Object.entries(schema.input_schema)) {
      const fs = fieldSchema as SchemaProperty;
      // Clear fields hidden by visible_when
      if (fs.visible_when && fs.visible_when.field === changedField) {
        const isNowVisible = newValue && fs.visible_when.value.includes(newValue);
        if (!isNowVisible && fieldName in data) delete data[fieldName];
      }
      // Clear always-visible fields that depend on the changed field
      if (fs.depends_on?.includes(changedField) && !fs.visible_when && fieldName in data) {
        delete data[fieldName];
      }
    }
  }, []);

  // When an account-type field changes, derive the synthetic
  // `account_provider_type` field from the picked cloud account so that
  // VisibleWhen-driven provider-specific fields know which branch to show.
  // Schema declares `account_provider_type` with `Hidden: true` so it never
  // renders. Also force-clears any field whose depends_on includes the account
  // field — switching scope (e.g. AWS account A -> AWS account B) must drop
  // the previous account's region/log_group even though they stay visible.
  const applyAccountFieldChange = useCallback(
    (data: Record<string, any>, schema: any, field: string, value: any) => {
      const providerType = resolveAccountProviderType(value);
      if (providerType) {
        data.account_provider_type = providerType;
      } else {
        delete data.account_provider_type;
      }
      cleanupDependentFields(data, 'account_provider_type', data.account_provider_type);
      for (const [depFieldName, depFieldSchema] of Object.entries(schema.input_schema)) {
        const dfs = depFieldSchema as SchemaProperty;
        if (dfs.depends_on?.includes(field) && depFieldName in data) {
          delete data[depFieldName];
        }
      }
    },
    [cleanupDependentFields, resolveAccountProviderType]
  );

  // Stable callback for handling data changes - uses ref to avoid stale closures
  const handleDataChange = useCallback(
    (field: string, value: any) => {
      const updatedData = { ...localDataRef.current };
      if (value === undefined || value === null) {
        delete updatedData[field];
      } else {
        updatedData[field] = value;
      }

      const schema = taskDefinitionsRef.current.find((td: any) => td.name === selectedActionTypeRef.current);
      const fieldSchema = schema?.input_schema?.[field];
      const isAccountFieldWithProviderType = fieldSchema?.type === 'account' && !!schema?.input_schema?.account_provider_type;
      if (isAccountFieldWithProviderType) {
        applyAccountFieldChange(updatedData, schema, field, value);
      }

      cleanupDependentFields(updatedData, field, value);
      setLocalData(updatedData);
    },
    [cleanupDependentFields, applyAccountFieldChange]
  );

  // Set a field value WITHOUT running depends_on cascade or provider
  // resolution. Used by AccountField when toggling Select/Expression: a saved
  // template like `{{ Configs.k8s_dev_account_id }}` resolved to the underlying
  // UUID is logically the same account, so dependent fields (namespace/kind/
  // name/command) must not be cleared.
  const setFieldValueNoCascade = useCallback((field: string, value: any) => {
    const updatedData = { ...localDataRef.current };
    if (value === undefined || value === null || value === '') {
      delete updatedData[field];
    } else {
      updatedData[field] = value;
    }
    setLocalData(updatedData);
  }, []);

  // Once the filtered cloudAccounts list arrives, drop any saved account-type
  // value that isn't in it. Catches the case where a task previously stored an
  // account_id from a different provider (e.g. an AWS account on a k8s task)
  // and the dropdown would otherwise render the raw UUID. Clearing the value
  // also cascades to dependent namespace/kind/name fields via depends_on.
  //
  // Skip the clear when the saved value is a templating expression (Jinja
  // {{ ... }} or {% ... %}) — those resolve at runtime to a UUID and the
  // user explicitly authored them. Without this guard, opening a workflow
  // whose account_id is "{{ Configs.k8s_dev_account_id }}" wipes the
  // template AND every field that depends on account_id (e.g. k8s.cli's
  // command), so the form shows up empty when re-edited.
  useEffect(() => {
    if (cloudAccounts.length === 0) return;
    const inputSchema = currentTaskDefinition?.input_schema;
    if (!inputSchema) return;
    const validValues = new Set(cloudAccounts.map((a) => a.value));
    const data = localDataRef.current || {};
    for (const [fieldName, fs] of Object.entries(inputSchema)) {
      if ((fs as any).type !== 'account') continue;
      const current = data[fieldName];
      if (typeof current === 'string' && (current.includes('{{') || current.includes('{%'))) continue;
      if (current && !validValues.has(current)) {
        handleDataChange(fieldName, '');
      }
    }
  }, [cloudAccounts, currentTaskDefinition?.input_schema, handleDataChange]);

  // Prepopulate account_id from the page's accountId, and when that changes (Task Runner
  // picker) move a value prefilled from the old one too, so no stale account is sent (#44459).
  const prevAccountIdRef = useRef(accountId);
  useEffect(() => {
    if (!accountId || !open) return;
    const prevAccountId = prevAccountIdRef.current;
    prevAccountIdRef.current = accountId;
    const schema = taskDefinitions.find((td: any) => td.name === selectedActionType);
    if (!schema?.input_schema?.account_id) return;
    const current = localDataRef.current?.account_id;
    const next = followPageAccount(current, prevAccountId, accountId);
    if (!next) return;
    // Replacing a value goes through handleDataChange so the old account's dependent fields clear.
    if (current) handleDataChange('account_id', next);
    else applyAutoDefault({ ...localDataRef.current, account_id: next });
  }, [open, accountId, selectedActionType, taskDefinitions, applyAutoDefault, handleDataChange]);

  // Handle dry-run for previous tasks only (left column)
  const handleDryRunPreviousTasks = async () => {
    if (!selectedNode?.id || !onDryRunToTask || previousTasks.length === 0) {
      return;
    }

    setPreviousDryRunLoading(true);
    setPreviousDryRunError('');

    try {
      // Get the last previous task ID to run up to (not including current task)
      const lastPreviousTaskId = previousTasks[previousTasks.length - 1]?.id;
      if (!lastPreviousTaskId) {
        setPreviousDryRunError('No previous tasks to run');
        return;
      }

      const result = await onDryRunToTask(lastPreviousTaskId);

      if (result?.tasks && Array.isArray(result.tasks)) {
        const outputs: Record<string, any> = {};
        result.tasks.forEach((task: any) => {
          outputs[task.id] = {
            status: task.status,
            output: task.output,
            error: task.error,
          };
        });
        setPreviousDryRunResults(outputs);
      } else if (result?.error) {
        setPreviousDryRunError(result.error);
      }
    } catch (error: any) {
      console.error('Failed to dry-run previous tasks:', error);
      setPreviousDryRunError(error?.message || 'Failed to run previous tasks');
    } finally {
      setPreviousDryRunLoading(false);
    }
  };

  // Handle dry-run for current task (right column)
  const handleDryRunCurrentTask = async () => {
    if (!selectedNode?.id || !onDryRunToTask) {
      return;
    }

    setCurrentDryRunLoading(true);
    setCurrentTaskResult(null);
    setSwitchChildrenResults([]);

    // For switch tasks, collect the direct-child task IDs we asked the backend to include.
    // Children executed by the switch come back at the top level of `tasks` with renamed IDs
    // `{switchID}-{childID}` (see runbook-server executor.go:1142). The switch task itself is
    // not persisted in the execution trace, so we cannot show a "current task" result for it.
    const isSwitchTask = selectedNode.type === 'switch';
    const switchSanitizedId = isSwitchTask ? sanitizeTaskId(selectedNode.id) : '';
    const switchChildTaskIds = isSwitchTask ? getSwitchChildNodeIds(selectedNode.id, edges ?? []).map(sanitizeTaskId) : [];

    try {
      // Pass the sidebar's buffered form state so dry run uses unsaved edits.
      // When the form is clean this equals the committed config, so it's safe
      // to pass unconditionally.
      const result = await onDryRunToTask(selectedNode.id, localDataRef.current);

      if (result?.tasks && Array.isArray(result.tasks)) {
        const { current, children, previous } = splitDryRunResult(
          result,
          selectedNode.id,
          selectedNode.data?.taskConfig?.id,
          isSwitchTask,
          switchSanitizedId,
          switchChildTaskIds
        );
        if (current) setCurrentTaskResult(current);
        if (children.length > 0) setSwitchChildrenResults(children);
        if (Object.keys(previous).length > 0) setPreviousDryRunResults(previous);
      } else if (result?.error) {
        setCurrentTaskResult({ status: 'FAILED', output: null, error: result.error });
      }
    } catch (error: any) {
      console.error('Failed to dry-run current task:', error);
      setCurrentTaskResult({
        status: 'FAILED',
        output: null,
        error: error?.message || 'Failed to run current task',
      });
    } finally {
      setCurrentDryRunLoading(false);
    }
  };

  // Handle running the current task in isolation (real execution)
  const handleRunTask = async () => {
    if (!selectedActionType || !onRunTask) {
      return;
    }

    setRunTaskLoading(true);
    setRunTaskResult(null);

    try {
      // Use localData which contains the current task configuration
      const result = await onRunTask(selectedActionType, localData);

      // The status is the run's, set by the caller (see toRunTaskOutcome);
      // never guess it from the shape of the task's output.
      if ('status' in result) {
        setRunTaskResult({
          status: result.status,
          output: result.output,
          error: result.error,
        });
      } else {
        setRunTaskResult({
          status: 'FAILED',
          output: null,
          error: result.error,
        });
      }
    } catch (error: any) {
      console.error('Failed to run task:', error);
      setRunTaskResult({
        status: 'FAILED',
        output: null,
        error: error?.message || 'Failed to run task',
      });
    } finally {
      setRunTaskLoading(false);
    }
  };

  // Handle drop on input field
  const handleDrop = (e: React.DragEvent, fieldName: string, currentValue: string) => {
    e.preventDefault();
    setIsDraggingOver(null);

    const template = e.dataTransfer.getData('text/plain');
    if (template) {
      // Append or replace based on current value
      const newValue = currentValue ? `${currentValue} ${template}` : template;
      handleDataChange(fieldName, newValue);
    }
  };

  const handleDragOver = (e: React.DragEvent, fieldName: string) => {
    e.preventDefault();
    setIsDraggingOver(fieldName);
  };

  const handleDragLeave = () => {
    setIsDraggingOver(null);
  };

  // Render schema output fields for a task (for dragging)
  const renderTaskOutputFields = (task: any, taskOutput?: any) => {
    const outputSchema = task.outputSchema || {};
    const hasOutput = taskOutput?.output;

    return (
      <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[1], ml: ds.space[2] }}>
        {Object.entries(outputSchema).map(([fieldName, fieldSchema]: [string, any]) => (
          <DraggableOutputField
            key={`${task.id}-${fieldName}`}
            taskId={task.id}
            taskName={task.name || task.id}
            fieldName={fieldName}
            fieldType={fieldSchema.type || 'any'}
            value={hasOutput ? taskOutput.output[fieldName] : undefined}
          />
        ))}
        {/* If no schema, show generic output field */}
        {Object.keys(outputSchema).length === 0 && (
          <DraggableOutputField
            taskId={task.id}
            taskName={task.name || task.id}
            fieldName='output'
            fieldType='any'
            value={hasOutput ? taskOutput.output : undefined}
          />
        )}
      </Box>
    );
  };

  // Render workflow inputs as draggable fields
  const renderWorkflowInputFields = () => {
    if (!workflowInputs || workflowInputs.length === 0) {
      return (
        <Typography sx={{ fontSize: 'var(--ds-text-small)', color: ds.gray[400], fontStyle: 'italic' }}>No automation inputs defined</Typography>
      );
    }

    return (
      <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[1] }}>
        {workflowInputs.map((input) => (
          <DraggableOutputField
            key={input.id}
            taskId=''
            taskName='Automation'
            fieldName={input.id}
            fieldType={input.type || 'string'}
            isInput={true}
            value={input.default}
            description={input.description}
          />
        ))}
      </Box>
    );
  };

  // Render workflow configs as draggable fields
  const renderWorkflowConfigFields = () => {
    if (!workflowConfigs || workflowConfigs.length === 0) {
      return (
        <Typography sx={{ fontSize: 'var(--ds-text-small)', color: ds.gray[400], fontStyle: 'italic' }}>No automation configs defined</Typography>
      );
    }

    const INITIAL_CONFIGS_COUNT = 3;
    const displayedConfigs = showAllConfigs ? workflowConfigs : workflowConfigs.slice(0, INITIAL_CONFIGS_COUNT);
    const hasMoreConfigs = workflowConfigs.length > INITIAL_CONFIGS_COUNT;
    const remainingCount = workflowConfigs.length - INITIAL_CONFIGS_COUNT;

    return (
      <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[1] }}>
        {displayedConfigs.map((config) => (
          <DraggableOutputField
            key={config.key}
            taskId=''
            taskName={config.type === 'secret' ? 'Secret' : 'Config'}
            fieldName={config.key}
            fieldType={config.type === 'secret' ? 'secret' : 'string'}
            isConfig={config.type !== 'secret'}
            isSecret={config.type === 'secret'}
            value={config.type === 'secret' ? '••••••' : config.value}
            description={config.type === 'secret' ? 'Encrypted secret value' : undefined}
          />
        ))}
        {hasMoreConfigs && (
          <Button id='action-sidebar-toggle-configs-btn' tone='ghost' size='xs' onClick={() => setShowAllConfigs(!showAllConfigs)}>
            {showAllConfigs ? 'Show less' : `Show ${remainingCount} more`}
          </Button>
        )}
      </Box>
    );
  };

  // What the trigger delivers, as `Inputs.event.*` — every step can read it, not just the first.
  const triggerInputs = useMemo(() => triggerInputFields(nodes), [nodes]);

  const renderTriggerInputFields = () => {
    if (!triggerInputs) return null;
    const INITIAL_TRIGGER_FIELDS_COUNT = 8;
    const displayed = showAllTriggerFields ? triggerInputs.fields : triggerInputs.fields.slice(0, INITIAL_TRIGGER_FIELDS_COUNT);
    const remainingCount = triggerInputs.fields.length - INITIAL_TRIGGER_FIELDS_COUNT;

    return (
      <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[1] }}>
        {displayed.map((field) => (
          <DraggableOutputField
            key={field.path}
            taskId=''
            taskName='Trigger'
            fieldName={`event.${field.path}`}
            fieldType={field.type}
            template={`{{ Inputs.event.${field.path} }}`}
          />
        ))}
        {remainingCount > 0 && (
          <Button id='action-sidebar-toggle-trigger-fields-btn' tone='ghost' size='xs' onClick={() => setShowAllTriggerFields(!showAllTriggerFields)}>
            {showAllTriggerFields ? 'Show less' : `Show ${remainingCount} more`}
          </Button>
        )}
      </Box>
    );
  };

  // ===================
  // LEFT COLUMN: Previous Actions Section
  // ===================
  const renderPreviousActionsColumn = () => {
    const hasPreviousTasks = previousTasks.length > 0;

    return (
      <Box
        sx={{
          display: 'flex',
          flexDirection: 'column',
          height: '100%',
          borderRight: '1px solid var(--ds-brand-150)',
          overflow: 'hidden',
          bgcolor: 'var(--ds-background-200)',
        }}
      >
        {/* Header */}
        <Box
          sx={{
            px: ds.space[4],
            py: ds.space[3],
            borderBottom: '1px solid var(--ds-brand-150)',
            bgcolor: 'var(--ds-background-100)',
          }}
        >
          <Typography sx={{ fontSize: 'var(--ds-text-body)', fontWeight: 'var(--ds-font-weight-semibold)', color: ds.gray[700], mb: ds.space[1] }}>
            Available Data
          </Typography>
          <Typography sx={{ fontSize: 'var(--ds-text-caption)', color: ds.gray[400] }}>Drag fields to use in configuration</Typography>
        </Box>

        {/* Dry Run Button */}
        <Box sx={{ px: ds.space[4], py: ds.space[3], borderBottom: '1px solid var(--ds-brand-150)', bgcolor: 'var(--ds-background-100)' }}>
          <Button
            id='action-sidebar-test-prev-actions-btn'
            tone='secondary'
            size='sm'
            fullWidth
            icon={<PlayArrow sx={{ fontSize: ds.text.title }} />}
            loading={previousDryRunLoading}
            disabled={previousDryRunLoading || !hasPreviousTasks || viewOnlyMode}
            onClick={handleDryRunPreviousTasks}
          >
            {previousDryRunLoading ? 'Running...' : 'Test Previous Actions'}
          </Button>
          {previousDryRunError && (
            <Typography sx={{ fontSize: 'var(--ds-text-caption)', color: ds.red[500], mt: ds.space[1] }}>{previousDryRunError}</Typography>
          )}
        </Box>

        {/* Content - Full height scrollable area */}
        <Box
          sx={{
            flex: 1,
            overflow: 'auto',
            p: ds.space[4],
            display: 'flex',
            flexDirection: 'column',
            gap: ds.space[4],
          }}
        >
          {/* Trigger Section - the event or recommendation that started the run */}
          {triggerInputs && (
            <Box
              data-testid='action-sidebar-trigger-inputs'
              sx={{
                p: ds.space[3],
                bgcolor: 'var(--ds-background-100)',
                border: '1px solid var(--ds-amber-300)',
                borderRadius: ds.radius.sm,
              }}
            >
              <Typography
                sx={{ fontSize: 'var(--ds-text-small)', fontWeight: 'var(--ds-font-weight-semibold)', color: ds.gray[700], mb: ds.space[1] }}
              >
                {triggerInputs.triggerType === 'optimization' ? 'Trigger recommendation' : 'Trigger event'}
              </Typography>
              <Typography sx={{ fontSize: 'var(--ds-text-caption)', color: ds.gray[400], mb: ds.space[2] }}>
                Filled in from the trigger that starts each run.
              </Typography>
              {renderTriggerInputFields()}
            </Box>
          )}

          {/* Workflow Inputs Section - Always show if inputs exist */}
          {workflowInputs && workflowInputs.length > 0 && (
            <Box
              sx={{
                p: ds.space[3],
                bgcolor: 'var(--ds-background-100)',
                border: '1px solid var(--ds-blue-200)',
                borderRadius: ds.radius.sm,
              }}
            >
              <Typography
                sx={{ fontSize: 'var(--ds-text-small)', fontWeight: 'var(--ds-font-weight-semibold)', color: ds.gray[700], mb: ds.space[2] }}
              >
                Automation Inputs
              </Typography>
              {renderWorkflowInputFields()}
            </Box>
          )}

          {/* Workflow Configs Section - Always show if configs exist */}
          {workflowConfigs && workflowConfigs.length > 0 && (
            <Box
              sx={{
                p: ds.space[3],
                bgcolor: 'var(--ds-background-100)',
                border: '1px solid var(--ds-yellow-300)',
                borderRadius: ds.radius.sm,
              }}
            >
              <Typography
                sx={{ fontSize: 'var(--ds-text-small)', fontWeight: 'var(--ds-font-weight-semibold)', color: ds.gray[700], mb: ds.space[2] }}
              >
                Automation Configs
              </Typography>
              {renderWorkflowConfigFields()}
            </Box>
          )}

          {/* Previous Tasks Section */}
          {hasPreviousTasks && (
            <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[4], flex: 1 }}>
              {previousTasks.map((task) => {
                const taskOutput = previousDryRunResults?.[task.id];
                const statusColors = taskOutput ? getStatusColor(taskOutput.status) : null;

                return (
                  <Box
                    key={task.id}
                    sx={{
                      p: ds.space[3],
                      bgcolor: 'var(--ds-background-100)',
                      border: '1px solid var(--ds-brand-150)',
                      borderRadius: ds.radius.sm,
                    }}
                  >
                    <Box
                      sx={{
                        display: 'flex',
                        alignItems: 'center',
                        justifyContent: 'space-between',
                        mb: 0.75,
                      }}
                    >
                      <Typography sx={{ fontSize: 'var(--ds-text-small)', fontWeight: 'var(--ds-font-weight-semibold)', color: ds.gray[700] }}>
                        {task.name || task.id}
                      </Typography>
                      {statusColors && <Label tone={getStatusTone(taskOutput.status)}>{taskOutput.status}</Label>}
                    </Box>
                    <Typography sx={{ fontSize: 'var(--ds-text-caption)', color: ds.gray[400], mb: ds.space[2] }}>{task.type}</Typography>
                    {renderTaskOutputFields(task, taskOutput)}

                    {/* Show actual output after dry-run */}
                    {taskOutput?.output && (
                      <Box
                        sx={{
                          position: 'relative',
                          mt: ds.space[3],
                          p: ds.space[3],
                          bgcolor: 'var(--ds-green-100)',
                          border: '1px solid var(--ds-green-200)',
                          borderRadius: ds.radius.sm,
                          flex: 1,
                          minHeight: 0,
                          overflow: 'auto',
                        }}
                      >
                        <Typography
                          sx={{
                            fontSize: 'var(--ds-text-caption)',
                            color: 'var(--ds-green-700)',
                            mb: ds.space[1],
                            fontWeight: 'var(--ds-font-weight-semibold)',
                          }}
                        >
                          Actual Output:
                        </Typography>
                        <JsonTreeView
                          data={taskOutput.output}
                          defaultExpanded={2}
                          maxHeight='none'
                          fontSize={ds.text.caption}
                          bare
                          showCopy
                          templatePrefix={task.id ? `Tasks['${task.id}'].output` : undefined}
                        />
                      </Box>
                    )}

                    {taskOutput?.error && (
                      <Box
                        sx={{
                          mt: ds.space[3],
                          p: ds.space[3],
                          bgcolor: 'var(--ds-red-100)',
                          border: '1px solid var(--ds-red-200)',
                          borderRadius: ds.radius.sm,
                        }}
                      >
                        <Typography sx={{ fontSize: 'var(--ds-text-caption)', color: 'var(--ds-red-700)' }}>{taskOutput.error}</Typography>
                      </Box>
                    )}
                  </Box>
                );
              })}
            </Box>
          )}

          {/* Empty state - only show if no inputs, no configs and no previous tasks */}
          {!triggerInputs &&
            (!workflowInputs || workflowInputs.length === 0) &&
            (!workflowConfigs || workflowConfigs.length === 0) &&
            !hasPreviousTasks && (
              <Typography sx={{ fontSize: 'var(--ds-text-small)', color: ds.gray[400], fontStyle: 'italic' }}>
                No workflow inputs, configs or previous actions available
              </Typography>
            )}
        </Box>
      </Box>
    );
  };

  // ===================
  // RIGHT COLUMN: Test Current Action Section
  // ===================
  const renderTestCurrentActionColumn = () => {
    const dryRunStatusColors = currentTaskResult ? getStatusColor(currentTaskResult.status) : null;
    const runTaskStatusColors = runTaskResult ? getStatusColor(runTaskResult.status) : null;

    // Dry-run button helper text: prioritise specific disabled-reasons, else tailor copy per task type.
    let dryRunHelperText: string;
    if (isTaskDisabled) {
      dryRunHelperText = 'Dry run is not available for disabled tasks';
    } else if (!supportsDryRun) {
      dryRunHelperText = switchDryRunStatus.reason || 'Dry run is not supported for this task type';
    } else if (selectedActionType === 'core.switch') {
      dryRunHelperText = 'Simulates from start, through the switch and its direct children';
    } else {
      dryRunHelperText = 'Simulates automation from start to here';
    }

    // Helper to render result section
    const renderResultSection = (
      result: { status: string; output: any; error?: string } | null,
      statusColors: { bg: string; text: string; border: string } | null,
      title: string
    ) => {
      if (!result) {
        return null;
      }

      return (
        <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[3] }}>
          {/* Section Title & Status */}
          <Box sx={{ display: 'flex', alignItems: 'center', gap: ds.space[2] }}>
            <Typography sx={{ fontSize: 'var(--ds-text-caption)', fontWeight: 'var(--ds-font-weight-semibold)', color: ds.gray[700] }}>
              {title}:
            </Typography>
            {statusColors && <Label tone={getStatusTone(result.status)}>{result.status}</Label>}
          </Box>

          {/* Output */}
          {result.output && (
            <Box
              sx={{
                position: 'relative',
                p: ds.space[3],
                bgcolor: 'var(--ds-green-100)',
                border: '1px solid var(--ds-green-200)',
                borderRadius: ds.radius.sm,
                overflow: 'auto',
                maxHeight: '200px',
              }}
            >
              <Typography
                sx={{
                  fontSize: 'var(--ds-text-caption)',
                  color: 'var(--ds-green-700)',
                  mb: ds.space[1],
                  fontWeight: 'var(--ds-font-weight-semibold)',
                }}
              >
                Output:
              </Typography>
              <JsonTreeView
                data={result.output}
                defaultExpanded={2}
                maxHeight='none'
                fontSize={ds.text.caption}
                bare
                showCopy
                templatePrefix={selectedNode?.id ? `Tasks['${selectedNode.data?.taskConfig?.id || selectedNode.id}'].output` : undefined}
              />
            </Box>
          )}

          {/* Error */}
          {result.error && (
            <Box
              sx={{
                p: ds.space[3],
                bgcolor: 'var(--ds-red-100)',
                border: '1px solid var(--ds-red-200)',
                borderRadius: ds.radius.sm,
                overflow: 'auto',
                maxHeight: '200px',
              }}
            >
              <Typography
                sx={{ fontSize: 'var(--ds-text-caption)', color: 'var(--ds-red-700)', fontWeight: 'var(--ds-font-weight-semibold)', mb: ds.space[0] }}
              >
                Error:
              </Typography>
              <Typography
                component='pre'
                sx={{
                  fontSize: 'var(--ds-text-caption)',
                  fontFamily: ds.font.mono,
                  whiteSpace: 'pre-wrap',
                  wordBreak: 'break-word',
                  color: 'var(--ds-red-700)',
                  m: 0,
                  lineHeight: 1.4,
                }}
              >
                {result.error}
              </Typography>
            </Box>
          )}
        </Box>
      );
    };

    return (
      <Box
        sx={{
          display: 'flex',
          flexDirection: 'column',
          height: '100%',
          borderLeft: '1px solid var(--ds-brand-150)',
          overflow: 'hidden',
          bgcolor: 'var(--ds-background-200)',
        }}
      >
        {/* Header */}
        <Box
          sx={{
            px: ds.space[4],
            py: ds.space[3],
            borderBottom: '1px solid var(--ds-brand-150)',
            bgcolor: 'var(--ds-background-100)',
          }}
        >
          <Typography sx={{ fontSize: 'var(--ds-text-body)', fontWeight: 'var(--ds-font-weight-semibold)', color: ds.gray[700], mb: ds.space[1] }}>
            Test Action
          </Typography>
          <Typography sx={{ fontSize: 'var(--ds-text-caption)', color: ds.gray[400] }}>Test this action with dry run or live execution</Typography>
        </Box>

        {/* Buttons Section */}
        <Box
          sx={{
            px: ds.space[4],
            py: ds.space[3],
            borderBottom: '1px solid var(--ds-brand-150)',
            bgcolor: 'var(--ds-background-100)',
            display: 'flex',
            flexDirection: 'column',
            gap: ds.space[2],
          }}
        >
          {/* Dry Run Button — dialog only; dry run simulates the surrounding
              workflow up to this node, which doesn't exist in inline mode */}
          {variant === 'dialog' && (
            <Box>
              <Button
                tone='secondary'
                size='md'
                fullWidth
                icon={<PlayArrow sx={{ fontSize: ds.text.title }} />}
                loading={currentDryRunLoading}
                disabled={currentDryRunLoading || runTaskLoading || viewOnlyMode || !onDryRunToTask || !supportsDryRun}
                onClick={handleDryRunCurrentTask}
              >
                {currentDryRunLoading ? 'Running...' : 'Dry Run'}
              </Button>
              <Typography
                sx={{
                  fontSize: 'var(--ds-text-caption)',
                  color: !supportsDryRun ? ds.red[500] : ds.gray[400],
                  mt: ds.space[1],
                  textAlign: 'center',
                }}
              >
                {dryRunHelperText}
              </Typography>
            </Box>
          )}

          {/* Run Task Button */}
          <Box>
            <Button
              tone='primary'
              size='md'
              fullWidth
              icon={<PlayArrow sx={{ fontSize: ds.text.title }} />}
              loading={runTaskLoading}
              disabled={runTaskLoading || currentDryRunLoading || viewOnlyMode || !onRunTask || !supportsIndividualRun || hasInvalidPort}
              onClick={handleRunTask}
            >
              {runTaskLoading ? 'Executing...' : 'Run Task'}
            </Button>
            <Typography
              sx={{
                fontSize: 'var(--ds-text-caption)',
                color: !supportsIndividualRun || hasInvalidPort ? ds.red[500] : ds.gray[400],
                mt: ds.space[1],
                textAlign: 'center',
              }}
            >
              {!supportsIndividualRun
                ? 'Individual task execution is not supported for this task type'
                : hasInvalidPort
                ? 'Fix the port to run this task'
                : 'Executes only this task in isolation'}
            </Typography>
          </Box>
        </Box>

        {/* Content - Full height scrollable area */}
        <Box
          sx={{
            flex: 1,
            overflow: 'auto',
            p: ds.space[4],
            display: 'flex',
            flexDirection: 'column',
            gap: ds.space[4],
          }}
        >
          {/* Dry Run Result */}
          {renderResultSection(currentTaskResult, dryRunStatusColors, 'Dry Run Result')}

          {/* Switch children dry-run results — surfaced here so the user sees which branch ran + its output. */}
          {switchChildrenResults.map((child) => (
            <Fragment key={child.id}>
              {renderResultSection(
                { status: child.status, output: child.output, error: child.error },
                getStatusColor(child.status),
                `Branch: ${child.id}`
              )}
            </Fragment>
          ))}

          {/* Run Task Result */}
          {renderResultSection(runTaskResult, runTaskStatusColors, 'Run Task Result')}

          {/* Empty state */}
          {!currentTaskResult && !runTaskResult && switchChildrenResults.length === 0 && (
            <Box
              sx={{
                flex: 1,
                display: 'flex',
                alignItems: 'center',
                justifyContent: 'center',
                color: ds.gray[400],
              }}
            >
              <Typography sx={{ fontSize: 'var(--ds-text-small)', fontStyle: 'italic', textAlign: 'center' }}>
                {variant === 'dialog' ? (
                  <>
                    Use &quot;Dry Run&quot; to simulate the workflow
                    <br />
                    or &quot;Run Task&quot; to execute in isolation
                  </>
                ) : (
                  <>Use &quot;Run Task&quot; to execute this task in isolation</>
                )}
              </Typography>
            </Box>
          )}
        </Box>
      </Box>
    );
  };

  // Dynamic form generator based on schema
  const renderDynamicForm = (schema: any, _title: string, description: string) => {
    if (!schema?.input_schema) {
      return (
        <Box>
          <FormCard title={'Input'} description={description || 'No schema available for this task type'} icon={null} number={1} columns={1}>
            <FormField
              label='Raw Configuration'
              description='Edit task configuration manually as JSON'
              value={JSON.stringify(localData, null, 2)}
              onChange={(e: any) => {
                try {
                  const parsed = JSON.parse(e.target.value);
                  setLocalData(parsed);
                } catch (error) {
                  console.error('Invalid JSON:', error);
                }
              }}
              placeholder='{}'
              disabled={viewOnlyMode}
              fieldType='textarea'
              rows={8}
              maxRows={12}
              minRows={6}
              maxLength={500000}
              limitTags={0}
              minWidth=''
              onSelect={() => {}}
              customRender={null}
            />
          </FormCard>
        </Box>
      );
    }

    const inputSchema = schema.input_schema;
    const requiredFields = new Set(Object.keys(inputSchema).filter((key) => inputSchema[key].required));
    const isSwitchTask = selectedActionType === 'core.switch';

    const renderField = (fieldName: string, fieldSchema: SchemaProperty) => {
      // Tool-aware noun for the `project_key` field (GitHub → "Repository",
      // PagerDuty/ZenDuty → "Service", ServiceNow → "Table", …). Shared with the
      // create-ticket modal via getTicketProjectFieldLabel so they don't drift.
      const ticketProjectNoun = getTicketProjectFieldLabel(ticketTool);
      let isRequired = requiredFields.has(fieldName);
      if (!isRequired && fieldSchema.required_when) {
        const { field, value } = fieldSchema.required_when;
        const currentValue = localData?.[field] ?? inputSchema[field]?.default;
        if (currentValue !== undefined && currentValue !== null && value.includes(currentValue)) {
          isRequired = true;
        }
      }
      const isReadOnly = !!(fieldSchema as any).read_only;
      const isObjectType = fieldSchema.type === 'object' || fieldSchema.type === 'map[string]string' || fieldSchema.type === 'map[string]any';
      const defaultFallback = isObjectType ? {} : '';
      const rawValue = localData[fieldName] ?? fieldSchema.default ?? defaultFallback;
      // Determine field type based on schema (shared with the foreach sub-task form).
      // Resolved here because the object-value coercion below depends on it.
      const fieldType = resolveFieldType(fieldName, fieldSchema, { hasResourceNameField });
      // Coerce string values to empty objects for object-type fields (e.g., headers: "" → {}),
      // except where the editor holds raw JSON text. See resolveObjectFieldValue.
      const fieldValue = isObjectType ? resolveObjectFieldValue(rawValue, fieldType === 'json') : rawValue;
      const isDropTarget = isDraggingOver === fieldName;

      // Generic visible_when: hide fields when the condition is not met.
      // Runs before any task-specific rendering so per-task branches (e.g. approval
      // IM dropdowns) never render fields that should be hidden by the schema.
      if (fieldSchema.visible_when) {
        const { field, value } = fieldSchema.visible_when;
        const controllingFieldSchema = currentTaskDefinition?.input_schema?.[field] as SchemaProperty | undefined;
        const currentValue = localData?.[field] ?? controllingFieldSchema?.default;
        if (currentValue === undefined || currentValue === null || !value.includes(currentValue)) {
          return null;
        }
      }

      // Foreach sub-task builder replaces the raw-JSON tasks field. Other
      // foreach fields (items / item / concurrency / output) keep their
      // generic renderers below.
      if (selectedActionType === 'core.foreach' && fieldName === 'tasks') {
        const itemVarName = typeof localData?.item === 'string' && localData.item.trim() ? localData.item.trim() : 'item';
        const loopItemSuggestions: TemplateSuggestion[] = [
          {
            type: 'loop',
            text: `LoopItem.${itemVarName}`,
            description: 'Current loop item',
            insertText: `{{ LoopItem.${itemVarName} }}`,
          },
          {
            type: 'loop',
            text: `LoopItem.${itemVarName}.<field>`,
            description: 'A field of the current loop item (when items are objects)',
            insertText: `{{ LoopItem.${itemVarName}.field }}`,
          },
        ];
        return (
          <Box key={fieldName} sx={{ mb: ds.space[4] }}>
            {/* Keyed by node id: the sidebar stays mounted across node switches, so
                without a remount the editor's uid refs / expansion state would leak
                between different foreach nodes. */}
            <SubTasksEditor
              key={selectedNode?.id ?? 'foreach-tasks'}
              value={Array.isArray(fieldValue) ? fieldValue : []}
              onChange={(tasks) => handleDataChange(fieldName, tasks)}
              errors={validationErrors}
              taskDefinitions={taskDefinitions}
              viewOnlyMode={viewOnlyMode}
              previousTasks={previousTasks}
              workflowInputs={workflowInputs}
              workflowConfigs={workflowConfigs}
              blockedTypes={SUBTASK_BLOCKED_TYPES}
              extraSuggestions={loopItemSuggestions}
              testIdPrefix='foreach'
              accountId={accountId}
              copy={{
                helperText: (
                  <>Sub-tasks run sequentially for each item. Use {`{{ LoopItem.${itemVarName} }}`} in parameters to reference the current item.</>
                ),
                emptyStateText: 'No sub-tasks yet. Each item in the list will run these tasks in order.',
              }}
            />
          </Box>
        );
      }

      // Group sub-task builder replaces the raw-JSON tasks field. Group runs its
      // tasks once as a single step (no iteration / loop variable).
      if (selectedActionType === 'core.group' && fieldName === 'tasks') {
        return (
          <Box key={fieldName} sx={{ mb: ds.space[4] }}>
            {/* Keyed by node id — same remount rationale as foreach above. */}
            <SubTasksEditor
              key={selectedNode?.id ?? 'group-tasks'}
              value={Array.isArray(fieldValue) ? fieldValue : []}
              onChange={(tasks) => handleDataChange(fieldName, tasks)}
              errors={validationErrors}
              taskDefinitions={taskDefinitions}
              viewOnlyMode={viewOnlyMode}
              previousTasks={previousTasks}
              workflowInputs={workflowInputs}
              workflowConfigs={workflowConfigs}
              blockedTypes={SUBTASK_BLOCKED_TYPES}
              testIdPrefix='group'
              accountId={accountId}
              copy={{
                helperText: 'Tasks run together as a single step, in order.',
                emptyStateText: 'No tasks yet. Add the tasks that should run together as one step.',
              }}
            />
          </Box>
        );
      }

      // Special handling for the join tasks (slack.join_channel / google_chat.join_space)
      // — dynamic channel/space dropdown. HybridField auto-detects whether the saved
      // value is an id (Select mode, shows the name) or a {{ }} template (Expression
      // mode), so the field renders consistently when the task is closed and reopened.
      if ((isSlackJoinChannelTask || isGoogleChatJoinSpaceTask) && fieldName === 'channel_id') {
        const joinOptions = isGoogleChatJoinSpaceTask ? googleChatJoinSpaceOptions : slackJoinChannelOptions;
        const joinLoading = isGoogleChatJoinSpaceTask ? googleChatJoinSpaceLoading : slackJoinChannelLoading;
        const joinNoun = isGoogleChatJoinSpaceTask ? 'space' : 'channel';
        const getChannelPlaceholder = () => {
          if (joinLoading) return `Loading ${joinNoun}s...`;
          if (joinOptions.length === 0) return `No ${joinNoun}s available`;
          return `Select ${joinNoun}`;
        };

        return (
          <Box key={fieldName} sx={{ mb: ds.space[4], display: 'flex', alignItems: 'flex-start', gap: ds.space[4], flexWrap: 'wrap' }}>
            <Typography
              sx={{
                fontSize: 'var(--ds-text-body)',
                fontWeight: 'var(--ds-font-weight-medium)',
                color: ds.gray[700],
                minWidth: '120px',
                maxWidth: '120px',
                pt: ds.space[2],
              }}
            >
              {fieldSchema.title || formatFieldLabel(fieldName)}
              {isRequired && <span style={{ color: ds.red[500] }}> *</span>}
            </Typography>
            <Box sx={{ flex: '1 1 300px', minWidth: '200px' }}>
              <HybridField
                fieldName={fieldName}
                value={fieldValue}
                onChange={(newValue: string) => handleDataChange(fieldName, newValue)}
                placeholder={getChannelPlaceholder()}
                disabled={isReadOnly || viewOnlyMode}
                error={validationErrors[fieldName] || ''}
                required={isRequired}
                options={joinOptions}
                optionsLoading={joinLoading}
                previousTasks={previousTasks}
                workflowInputs={workflowInputs}
                workflowConfigs={workflowConfigs}
                onDrop={viewOnlyMode ? undefined : (e) => handleDrop(e, fieldName, fieldValue)}
                onDragOver={viewOnlyMode ? undefined : (e) => handleDragOver(e, fieldName)}
                onDragLeave={viewOnlyMode ? undefined : handleDragLeave}
                isDropTarget={isDraggingOver === fieldName}
              />
              {fieldSchema.description && (
                <Typography variant='caption' color='text.secondary' sx={{ mt: ds.space[1], display: 'block' }}>
                  {fieldSchema.description}
                </Typography>
              )}
            </Box>
          </Box>
        );
      }

      // Special handling for IM notification tasks - dynamic channel dropdown
      if (isImNotificationTask) {
        // Handle channel/channel_id field as dynamic dropdown based on provider
        if (fieldName === 'channel' || fieldName === 'channel_id') {
          const provider = localData?.provider;
          const isTeamsWithoutTeam = provider === 'ms_teams' && !localData?.team_id;
          const isWebhook = isWebhookProvider(provider);

          const getChannelPlaceholder = () => {
            if (!provider) return 'Select a provider first';
            if (isTeamsWithoutTeam) return 'Select a team first';
            if (isWebhook) {
              if (imChannelLoading) return 'Loading webhooks...';
              if (imChannelOptions.length === 0) return `No ${PROVIDER_LABELS[provider]} integrations`;
              return 'Select webhook';
            }
            if (imChannelLoading) return 'Loading channels...';
            if (imNotConnected) return notConnectedLabel(provider);
            if (imChannelOptions.length === 0) return 'No channels available';
            return 'Select channel';
          };
          const channelHint = isWebhook
            ? `Your ${PROVIDER_LABELS[provider]} integrations. Add one in Integrations.`
            : imNotConnected && !isTeamsWithoutTeam
            ? notConnectedHint(selectedActionType, provider)
            : fieldSchema.description;

          return (
            <Box key={fieldName} sx={{ mb: ds.space[4], display: 'flex', alignItems: 'flex-start', gap: ds.space[4], flexWrap: 'wrap' }}>
              <Typography
                sx={{
                  fontSize: 'var(--ds-text-body)',
                  fontWeight: 'var(--ds-font-weight-medium)',
                  color: ds.gray[700],
                  minWidth: '120px',
                  maxWidth: '120px',
                  pt: ds.space[2],
                }}
              >
                {isWebhook ? 'Webhook' : fieldSchema.title || formatFieldLabel(fieldName)}
                {isRequired && <span style={{ color: ds.red[500] }}> *</span>}
              </Typography>
              <Box sx={{ flex: '1 1 300px', minWidth: '200px' }}>
                <HybridField
                  fieldName={fieldName}
                  value={fieldValue}
                  onChange={(newValue: string) => handleDataChange(fieldName, newValue)}
                  placeholder={getChannelPlaceholder()}
                  disabled={isReadOnly || viewOnlyMode || !provider || isTeamsWithoutTeam}
                  error={validationErrors[fieldName] || ''}
                  required={isRequired}
                  options={imChannelOptions}
                  optionsLoading={imChannelLoading}
                  previousTasks={previousTasks}
                  workflowInputs={workflowInputs}
                  workflowConfigs={workflowConfigs}
                  onDrop={viewOnlyMode ? undefined : (e) => handleDrop(e, fieldName, fieldValue)}
                  onDragOver={viewOnlyMode ? undefined : (e) => handleDragOver(e, fieldName)}
                  onDragLeave={viewOnlyMode ? undefined : handleDragLeave}
                  isDropTarget={isDraggingOver === fieldName}
                />
                {channelHint && (
                  <Typography variant='caption' color='text.secondary' sx={{ mt: ds.space[1], display: 'block' }}>
                    {channelHint}
                  </Typography>
                )}
              </Box>
            </Box>
          );
        }

        // A webhook can't reply in a thread.
        if (fieldName === 'message_thread_id' && isWebhookProvider(localData?.provider)) {
          return null;
        }

        // Handle team_id field for MS Teams (only show when provider is ms_teams)
        if (fieldName === 'team_id') {
          const provider = localData?.provider;
          if (provider !== 'ms_teams') {
            return null; // Hide team_id field for non-MS Teams providers
          }

          const getTeamPlaceholder = () => {
            if (imChannelLoading) return 'Loading teams...';
            if (imNotConnected) return notConnectedLabel(provider);
            if (imTeamOptions.length === 0) return 'No teams available';
            return 'Select team';
          };

          return (
            <Box key={fieldName} sx={{ mb: ds.space[4], display: 'flex', alignItems: 'flex-start', gap: ds.space[4], flexWrap: 'wrap' }}>
              <Typography
                sx={{
                  fontSize: 'var(--ds-text-body)',
                  fontWeight: 'var(--ds-font-weight-medium)',
                  color: ds.gray[700],
                  minWidth: '120px',
                  maxWidth: '120px',
                  pt: ds.space[2],
                }}
              >
                Team<span style={{ color: ds.red[500] }}> *</span>
              </Typography>
              <Box sx={{ flex: '1 1 300px', minWidth: '200px' }}>
                <HybridField
                  fieldName={fieldName}
                  value={fieldValue}
                  onChange={(newValue: string) => {
                    // Batch update: clear channel and set team_id in single state update

                    const updatedData = { ...localDataRef.current, channel: '', [fieldName]: newValue };
                    setLocalData(updatedData);
                  }}
                  placeholder={getTeamPlaceholder()}
                  disabled={isReadOnly || viewOnlyMode || imChannelLoading}
                  error={validationErrors[fieldName] || ''}
                  required={true}
                  options={imTeamOptions.map((t) => ({ label: t.label, value: t.value }))}
                  optionsLoading={imChannelLoading}
                  previousTasks={previousTasks}
                  workflowInputs={workflowInputs}
                  workflowConfigs={workflowConfigs}
                  onDrop={viewOnlyMode ? undefined : (e) => handleDrop(e, fieldName, fieldValue)}
                  onDragOver={viewOnlyMode ? undefined : (e) => handleDragOver(e, fieldName)}
                  onDragLeave={viewOnlyMode ? undefined : handleDragLeave}
                  isDropTarget={isDraggingOver === fieldName}
                />
                <Typography variant='caption' color='text.secondary' sx={{ mt: ds.space[1], display: 'block' }}>
                  {imNotConnected ? notConnectedHint(selectedActionType, provider) : 'MS Teams Team'}
                </Typography>
              </Box>
            </Box>
          );
        }

        // Handle provider field - clear dependent fields when changed
        if (fieldName === 'provider') {
          const options = getDropdownOptionsForField(fieldName, fieldSchema, {
            cloudAccounts,
            integrations,
            notifications,
            ticketConfigurations,
            namespaces,
            resourceTypes,
            workloadKinds,
            dbmsOptions: DBMS_OPTIONS,
          });

          return (
            <Box key={fieldName} sx={{ mb: ds.space[4], display: 'flex', alignItems: 'flex-start', gap: ds.space[4], flexWrap: 'wrap' }}>
              <Typography
                sx={{
                  fontSize: 'var(--ds-text-body)',
                  fontWeight: 'var(--ds-font-weight-medium)',
                  color: ds.gray[700],
                  minWidth: '120px',
                  maxWidth: '120px',
                  pt: ds.space[2],
                }}
              >
                {fieldSchema.title || formatFieldLabel(fieldName)}
                {isRequired && <span style={{ color: ds.red[500] }}> *</span>}
              </Typography>
              <Box sx={{ flex: '1 1 300px', minWidth: '200px' }}>
                <HybridField
                  fieldName={fieldName}
                  value={fieldValue}
                  onChange={(newProvider: string) => {
                    // Batch update: clear team_id, channel and set provider in single state update

                    const updatedData = { ...localDataRef.current, team_id: '', channel: '', [fieldName]: newProvider };
                    // The thread field is hidden for a webhook; a leftover thread id would fail the run.
                    if (isWebhookProvider(newProvider)) updatedData.message_thread_id = '';
                    setLocalData(updatedData);
                  }}
                  placeholder={`Select ${fieldName.replace(/_/g, ' ')}`}
                  disabled={isReadOnly || viewOnlyMode}
                  error={validationErrors[fieldName] || ''}
                  required={isRequired}
                  options={options as any}
                  previousTasks={previousTasks}
                  workflowInputs={workflowInputs}
                  workflowConfigs={workflowConfigs}
                  onDrop={viewOnlyMode ? undefined : (e) => handleDrop(e, fieldName, fieldValue)}
                  onDragOver={viewOnlyMode ? undefined : (e) => handleDragOver(e, fieldName)}
                  onDragLeave={viewOnlyMode ? undefined : handleDragLeave}
                  isDropTarget={isDraggingOver === fieldName}
                />
                {fieldSchema.description && (
                  <Typography variant='caption' color='text.secondary' sx={{ mt: ds.space[1], display: 'block' }}>
                    {fieldSchema.description}
                  </Typography>
                )}
              </Box>
            </Box>
          );
        }
      }

      // Special handling for DM notification task - dynamic user dropdown
      if (isDmNotificationTask) {
        // Handle user_id field as dynamic dropdown based on provider
        if (fieldName === 'user_id') {
          const provider = localData?.provider;

          const getUserPlaceholder = () => {
            if (!provider) return 'Select a provider first';
            if (dmUserLoading) return 'Loading users...';
            if (dmUserError) return 'Could not load users';
            if (dmUserOptions.length === 0) return 'No users available';
            return 'Select user';
          };

          return (
            <Box key={fieldName} sx={{ mb: ds.space[4], display: 'flex', alignItems: 'flex-start', gap: ds.space[4], flexWrap: 'wrap' }}>
              <Typography
                sx={{
                  fontSize: 'var(--ds-text-body)',
                  fontWeight: 'var(--ds-font-weight-medium)',
                  color: ds.gray[700],
                  minWidth: '120px',
                  maxWidth: '120px',
                  pt: ds.space[2],
                }}
              >
                {fieldSchema.title || formatFieldLabel(fieldName)}
                {isRequired && <span style={{ color: ds.red[500] }}> *</span>}
              </Typography>
              <Box sx={{ flex: '1 1 300px', minWidth: '200px' }}>
                <HybridField
                  fieldName={fieldName}
                  value={fieldValue}
                  onChange={(newValue: string) => handleDataChange(fieldName, newValue)}
                  placeholder={getUserPlaceholder()}
                  disabled={isReadOnly || viewOnlyMode || !provider}
                  error={validationErrors[fieldName] || ''}
                  required={isRequired}
                  options={dmUserOptions}
                  optionsLoading={dmUserLoading}
                  previousTasks={previousTasks}
                  workflowInputs={workflowInputs}
                  workflowConfigs={workflowConfigs}
                  onDrop={viewOnlyMode ? undefined : (e) => handleDrop(e, fieldName, fieldValue)}
                  onDragOver={viewOnlyMode ? undefined : (e) => handleDragOver(e, fieldName)}
                  onDragLeave={viewOnlyMode ? undefined : handleDragLeave}
                  isDropTarget={isDraggingOver === fieldName}
                />
                {dmUserError && (
                  <Box sx={{ mt: ds.space[1] }}>
                    <Callout
                      tone='critical'
                      message={dmUserError}
                      action={dmUserRetryable ? { label: 'Retry', onClick: retryDmUsers, id: 'dm-user-list-retry-btn' } : undefined}
                    />
                  </Box>
                )}
                {fieldSchema.description && (
                  <Typography variant='caption' color='text.secondary' sx={{ mt: ds.space[1], display: 'block' }}>
                    {fieldSchema.description}
                  </Typography>
                )}
              </Box>
            </Box>
          );
        }

        // Handle team_id field for MS Teams in DM task (only show when provider is ms_teams)
        if (fieldName === 'team_id') {
          const provider = localData?.provider;
          if (provider !== 'ms_teams') {
            return null; // Hide team_id field for non-MS Teams providers
          }
        }

        // Handle provider field - clear user_id when changed
        if (fieldName === 'provider') {
          const options = getDropdownOptionsForField(fieldName, fieldSchema, {
            cloudAccounts,
            integrations,
            notifications,
            ticketConfigurations,
            namespaces,
            resourceTypes,
            workloadKinds,
            dbmsOptions: DBMS_OPTIONS,
          });

          return (
            <Box key={fieldName} sx={{ mb: ds.space[4], display: 'flex', alignItems: 'flex-start', gap: ds.space[4], flexWrap: 'wrap' }}>
              <Typography
                sx={{
                  fontSize: 'var(--ds-text-body)',
                  fontWeight: 'var(--ds-font-weight-medium)',
                  color: ds.gray[700],
                  minWidth: '120px',
                  maxWidth: '120px',
                  pt: ds.space[2],
                }}
              >
                {fieldSchema.title || formatFieldLabel(fieldName)}
                {isRequired && <span style={{ color: ds.red[500] }}> *</span>}
              </Typography>
              <Box sx={{ flex: '1 1 300px', minWidth: '200px' }}>
                <HybridField
                  fieldName={fieldName}
                  value={fieldValue}
                  onChange={(newProvider: string) => {
                    // Batch update: clear user_id and set provider

                    const updatedData = { ...localDataRef.current, user_id: '', [fieldName]: newProvider };
                    setLocalData(updatedData);
                  }}
                  placeholder={`Select ${fieldName.replace(/_/g, ' ')}`}
                  disabled={isReadOnly || viewOnlyMode}
                  error={validationErrors[fieldName] || ''}
                  required={isRequired}
                  options={options as any}
                  previousTasks={previousTasks}
                  workflowInputs={workflowInputs}
                  workflowConfigs={workflowConfigs}
                  onDrop={viewOnlyMode ? undefined : (e) => handleDrop(e, fieldName, fieldValue)}
                  onDragOver={viewOnlyMode ? undefined : (e) => handleDragOver(e, fieldName)}
                  onDragLeave={viewOnlyMode ? undefined : handleDragLeave}
                  isDropTarget={isDraggingOver === fieldName}
                />
                {fieldSchema.description && (
                  <Typography variant='caption' color='text.secondary' sx={{ mt: ds.space[1], display: 'block' }}>
                    {fieldSchema.description}
                  </Typography>
                )}
              </Box>
            </Box>
          );
        }
      }

      // Special handling for Approval task - dynamic channel dropdown for IM
      if (isApprovalTask) {
        // Handle im_channel field as dynamic dropdown based on im_provider
        if (fieldName === 'im_channel') {
          const provider = localData?.im_provider;

          const needsTeam = provider === 'ms_teams' && !localData?.im_team_id;

          const getChannelPlaceholder = () => {
            if (!provider) {
              return 'Select a provider first';
            }
            if (needsTeam) {
              return 'Select a team first';
            }
            if (approvalChannelLoading) {
              return 'Loading channels...';
            }
            if (approvalNotConnected) {
              return notConnectedLabel(provider);
            }
            if (approvalChannelOptions.length === 0) {
              return 'No channels available';
            }
            return 'Select channel';
          };

          return (
            <Box key={fieldName} sx={{ mb: ds.space[4], display: 'flex', alignItems: 'flex-start', gap: ds.space[4], flexWrap: 'wrap' }}>
              <Typography
                sx={{
                  fontSize: 'var(--ds-text-body)',
                  fontWeight: 'var(--ds-font-weight-medium)',
                  color: ds.gray[700],
                  minWidth: '120px',
                  maxWidth: '120px',
                  pt: ds.space[2],
                }}
              >
                {fieldSchema.title || formatFieldLabel(fieldName)}
                {isRequired && <span style={{ color: ds.red[500] }}> *</span>}
              </Typography>
              <Box sx={{ flex: '1 1 300px', minWidth: '200px' }}>
                <HybridField
                  fieldName={fieldName}
                  value={fieldValue}
                  onChange={(newValue: string) => handleDataChange(fieldName, newValue)}
                  placeholder={getChannelPlaceholder()}
                  disabled={isReadOnly || viewOnlyMode || !provider || needsTeam}
                  error={validationErrors[fieldName] || ''}
                  required={isRequired}
                  options={approvalChannelOptions}
                  optionsLoading={approvalChannelLoading}
                  previousTasks={previousTasks}
                  workflowInputs={workflowInputs}
                  workflowConfigs={workflowConfigs}
                  onDrop={viewOnlyMode ? undefined : (e) => handleDrop(e, fieldName, fieldValue)}
                  onDragOver={viewOnlyMode ? undefined : (e) => handleDragOver(e, fieldName)}
                  onDragLeave={viewOnlyMode ? undefined : handleDragLeave}
                  isDropTarget={isDraggingOver === fieldName}
                />
                {approvalNotConnected && !needsTeam ? (
                  <Typography variant='caption' color='text.secondary' sx={{ mt: ds.space[1], display: 'block' }}>
                    {notConnectedHint(selectedActionType, provider)}
                  </Typography>
                ) : (
                  fieldSchema.description && (
                    <Typography variant='caption' color='text.secondary' sx={{ mt: ds.space[1], display: 'block' }}>
                      {fieldSchema.description}
                    </Typography>
                  )
                )}
              </Box>
            </Box>
          );
        }

        // Handle im_team_id - a team dropdown for MS Teams, hidden for other providers
        if (fieldName === 'im_team_id') {
          const provider = localData?.im_provider;
          if (provider !== 'ms_teams') {
            return null;
          }

          const getApprovalTeamPlaceholder = () => {
            if (approvalChannelLoading) return 'Loading teams...';
            if (approvalNotConnected) return notConnectedLabel(provider);
            if (approvalTeamOptions.length === 0) return 'No teams available';
            return 'Select team';
          };

          return (
            <Box key={fieldName} sx={{ mb: ds.space[4], display: 'flex', alignItems: 'flex-start', gap: ds.space[4], flexWrap: 'wrap' }}>
              <Typography
                sx={{
                  fontSize: 'var(--ds-text-body)',
                  fontWeight: 'var(--ds-font-weight-medium)',
                  color: ds.gray[700],
                  minWidth: '120px',
                  maxWidth: '120px',
                  pt: ds.space[2],
                }}
              >
                Team<span style={{ color: ds.red[500] }}> *</span>
              </Typography>
              <Box sx={{ flex: '1 1 300px', minWidth: '200px' }}>
                <HybridField
                  fieldName={fieldName}
                  value={fieldValue}
                  onChange={(newValue: string) => {
                    // A channel belongs to one team, so picking a team clears the channel
                    const updatedData = { ...localDataRef.current, im_channel: '', [fieldName]: newValue };
                    setLocalData(updatedData);
                  }}
                  placeholder={getApprovalTeamPlaceholder()}
                  disabled={isReadOnly || viewOnlyMode || approvalChannelLoading}
                  error={validationErrors[fieldName] || ''}
                  required={true}
                  options={approvalTeamOptions.map((t) => ({ label: t.label, value: t.value }))}
                  optionsLoading={approvalChannelLoading}
                  previousTasks={previousTasks}
                  workflowInputs={workflowInputs}
                  workflowConfigs={workflowConfigs}
                  onDrop={viewOnlyMode ? undefined : (e) => handleDrop(e, fieldName, fieldValue)}
                  onDragOver={viewOnlyMode ? undefined : (e) => handleDragOver(e, fieldName)}
                  onDragLeave={viewOnlyMode ? undefined : handleDragLeave}
                  isDropTarget={isDraggingOver === fieldName}
                />
                {approvalNotConnected ? (
                  <Typography variant='caption' color='text.secondary' sx={{ mt: ds.space[1], display: 'block' }}>
                    {notConnectedHint(selectedActionType, provider)}
                  </Typography>
                ) : (
                  fieldSchema.description && (
                    <Typography variant='caption' color='text.secondary' sx={{ mt: ds.space[1], display: 'block' }}>
                      {fieldSchema.description}
                    </Typography>
                  )
                )}
              </Box>
            </Box>
          );
        }

        // Handle im_provider field - clear im_channel when changed
        if (fieldName === 'im_provider') {
          const options = getDropdownOptionsForField(fieldName, fieldSchema, {
            cloudAccounts,
            integrations,
            notifications,
            ticketConfigurations,
            namespaces,
            resourceTypes,
            workloadKinds,
            dbmsOptions: DBMS_OPTIONS,
          });

          return (
            <Box key={fieldName} sx={{ mb: ds.space[4], display: 'flex', alignItems: 'flex-start', gap: ds.space[4], flexWrap: 'wrap' }}>
              <Typography
                sx={{
                  fontSize: 'var(--ds-text-body)',
                  fontWeight: 'var(--ds-font-weight-medium)',
                  color: ds.gray[700],
                  minWidth: '120px',
                  maxWidth: '120px',
                  pt: ds.space[2],
                }}
              >
                {fieldSchema.title || formatFieldLabel(fieldName)}
                {isRequired && <span style={{ color: ds.red[500] }}> *</span>}
              </Typography>
              <Box sx={{ flex: '1 1 300px', minWidth: '200px' }}>
                <HybridField
                  fieldName={fieldName}
                  value={fieldValue}
                  onChange={(newProvider: string) => {
                    // Batch update: clear im_channel and im_team_id when provider changes

                    const updatedData = { ...localDataRef.current, im_channel: '', im_team_id: '', [fieldName]: newProvider };
                    setLocalData(updatedData);
                  }}
                  placeholder={`Select ${fieldName.replace(/_/g, ' ')}`}
                  disabled={isReadOnly || viewOnlyMode}
                  error={validationErrors[fieldName] || ''}
                  required={isRequired}
                  options={options as any}
                  previousTasks={previousTasks}
                  workflowInputs={workflowInputs}
                  workflowConfigs={workflowConfigs}
                  onDrop={viewOnlyMode ? undefined : (e) => handleDrop(e, fieldName, fieldValue)}
                  onDragOver={viewOnlyMode ? undefined : (e) => handleDragOver(e, fieldName)}
                  onDragLeave={viewOnlyMode ? undefined : handleDragLeave}
                  isDropTarget={isDraggingOver === fieldName}
                />
                {fieldSchema.description && (
                  <Typography variant='caption' color='text.secondary' sx={{ mt: ds.space[1], display: 'block' }}>
                    {fieldSchema.description}
                  </Typography>
                )}
              </Box>
            </Box>
          );
        }
      }

      // Special handling for ticket create task - dynamic cascading dropdowns
      if (isTicketCreateTask) {
        // Handle integration_id field - cascade clear dependent fields
        if (fieldName === 'integration_id') {
          const options = getDropdownOptionsForField(fieldName, fieldSchema, {
            cloudAccounts,
            integrations,
            notifications,
            ticketConfigurations,
            namespaces,
            resourceTypes,
            workloadKinds,
            dbmsOptions: DBMS_OPTIONS,
          });

          return (
            <Box key={fieldName} sx={{ mb: ds.space[4], display: 'flex', alignItems: 'flex-start', gap: ds.space[4], flexWrap: 'wrap' }}>
              <Typography
                sx={{
                  fontSize: 'var(--ds-text-body)',
                  fontWeight: 'var(--ds-font-weight-medium)',
                  color: ds.gray[700],
                  minWidth: '120px',
                  maxWidth: '120px',
                  pt: ds.space[2],
                }}
              >
                {fieldSchema.title || formatFieldLabel(fieldName)}
                {isRequired && <span style={{ color: ds.red[500] }}> *</span>}
              </Typography>
              <Box sx={{ flex: '1 1 300px', minWidth: '200px' }}>
                <HybridField
                  fieldName={fieldName}
                  value={fieldValue}
                  onChange={(newValue: string) => {
                    // Cascade clear: project_key, ticket_type, severity, additional_fields

                    const updatedData = {
                      ...localDataRef.current,
                      project_key: '',
                      ticket_type: '',
                      severity: '',
                      additional_fields: undefined,
                      [fieldName]: newValue,
                    };
                    setLocalData(updatedData);
                  }}
                  placeholder={`Select ${fieldName.replace(/_/g, ' ')}`}
                  disabled={isReadOnly || viewOnlyMode}
                  error={validationErrors[fieldName] || ''}
                  required={isRequired}
                  options={options}
                  previousTasks={previousTasks}
                  workflowInputs={workflowInputs}
                  workflowConfigs={workflowConfigs}
                  onDrop={viewOnlyMode ? undefined : (e) => handleDrop(e, fieldName, fieldValue)}
                  onDragOver={viewOnlyMode ? undefined : (e) => handleDragOver(e, fieldName)}
                  onDragLeave={viewOnlyMode ? undefined : handleDragLeave}
                  isDropTarget={isDraggingOver === fieldName}
                />
              </Box>
            </Box>
          );
        }

        // Handle project_key field - render as HybridField with dynamic options
        if (fieldName === 'project_key') {
          const dependenciesMet = !!localData?.integration_id;
          return (
            <Box key={fieldName} sx={{ mb: ds.space[4], display: 'flex', alignItems: 'flex-start', gap: ds.space[4], flexWrap: 'wrap' }}>
              <Typography
                sx={{
                  fontSize: 'var(--ds-text-body)',
                  fontWeight: 'var(--ds-font-weight-medium)',
                  color: ds.gray[700],
                  minWidth: '120px',
                  maxWidth: '120px',
                  pt: ds.space[2],
                }}
              >
                {ticketProjectNoun}
                {isRequired && <span style={{ color: ds.red[500] }}> *</span>}
              </Typography>
              <Box sx={{ flex: '1 1 300px', minWidth: '200px' }}>
                <HybridField
                  fieldName={fieldName}
                  value={fieldValue}
                  onChange={(newValue: string) => {
                    // Cascade clear: ticket_type, severity, additional_fields

                    const updatedData = {
                      ...localDataRef.current,
                      ticket_type: '',
                      severity: '',
                      additional_fields: undefined,
                      [fieldName]: newValue,
                    };
                    setLocalData(updatedData);
                  }}
                  placeholder={!dependenciesMet ? 'Select an integration first' : `Select ${ticketProjectNoun.toLowerCase()}`}
                  disabled={isReadOnly || viewOnlyMode || !dependenciesMet}
                  error={validationErrors[fieldName] || ''}
                  required={isRequired}
                  options={ticketProjects}
                  optionsLoading={ticketProjectsLoading}
                  previousTasks={previousTasks}
                  workflowInputs={workflowInputs}
                  workflowConfigs={workflowConfigs}
                  onDrop={viewOnlyMode ? undefined : (e) => handleDrop(e, fieldName, fieldValue)}
                  onDragOver={viewOnlyMode ? undefined : (e) => handleDragOver(e, fieldName)}
                  onDragLeave={viewOnlyMode ? undefined : handleDragLeave}
                  isDropTarget={isDropTarget}
                />
              </Box>
            </Box>
          );
        }

        // Handle ticket_type field - render as HybridField with dynamic options
        if (fieldName === 'ticket_type') {
          const dependenciesMet = !!localData?.integration_id && !!localData?.project_key;
          return (
            <Box key={fieldName} sx={{ mb: ds.space[4], display: 'flex', alignItems: 'flex-start', gap: ds.space[4], flexWrap: 'wrap' }}>
              <Typography
                sx={{
                  fontSize: 'var(--ds-text-body)',
                  fontWeight: 'var(--ds-font-weight-medium)',
                  color: ds.gray[700],
                  minWidth: '120px',
                  maxWidth: '120px',
                  pt: ds.space[2],
                }}
              >
                {fieldSchema.title || formatFieldLabel(fieldName)}
                {isRequired && <span style={{ color: ds.red[500] }}> *</span>}
              </Typography>
              <Box sx={{ flex: '1 1 300px', minWidth: '200px' }}>
                <HybridField
                  fieldName={fieldName}
                  value={fieldValue}
                  onChange={(newValue: string) => {
                    // Cascade clear: severity, additional_fields

                    const updatedData = {
                      ...localDataRef.current,
                      severity: '',
                      additional_fields: undefined,
                      [fieldName]: newValue,
                    };
                    setLocalData(updatedData);
                  }}
                  placeholder={!dependenciesMet ? `Select a ${ticketProjectNoun.toLowerCase()} first` : 'Select issue type'}
                  disabled={isReadOnly || viewOnlyMode || !dependenciesMet}
                  error={validationErrors[fieldName] || ''}
                  required={isRequired}
                  options={ticketIssueTypes}
                  optionsLoading={ticketIssueTypesLoading}
                  previousTasks={previousTasks}
                  workflowInputs={workflowInputs}
                  workflowConfigs={workflowConfigs}
                  onDrop={viewOnlyMode ? undefined : (e) => handleDrop(e, fieldName, fieldValue)}
                  onDragOver={viewOnlyMode ? undefined : (e) => handleDragOver(e, fieldName)}
                  onDragLeave={viewOnlyMode ? undefined : handleDragLeave}
                  isDropTarget={isDropTarget}
                />
              </Box>
            </Box>
          );
        }

        // Handle severity field - render with dynamic options from ticket metadata
        if (fieldName === 'severity') {
          const dependenciesMet = !!localData?.integration_id && !!localData?.project_key && !!localData?.ticket_type;
          // Once create-meta has resolved, hide Severity for tools that have no
          // severity source (e.g. GitHub/GitLab) instead of showing an empty
          // dropdown. While metadata is still loading we keep the field visible.
          const fieldsResolved = Object.keys(ticketDynamicFields).length > 0;
          if (dependenciesMet && fieldsResolved && !ticketSeverityField) {
            return null;
          }
          const severityOptions = ticketFieldOptions['priority'] || [];
          // Label the field with the platform's own term (Jira "Priority",
          // PagerDuty/ZenDuty/ServiceNow "Urgency") when known.
          const severityLabel = ticketSeverityField?.name || fieldSchema.title || formatFieldLabel(fieldName);
          return (
            <Box key={fieldName} sx={{ mb: ds.space[4], display: 'flex', alignItems: 'flex-start', gap: ds.space[4], flexWrap: 'wrap' }}>
              <Typography
                sx={{
                  fontSize: 'var(--ds-text-body)',
                  fontWeight: 'var(--ds-font-weight-medium)',
                  color: ds.gray[700],
                  minWidth: '120px',
                  maxWidth: '120px',
                  pt: ds.space[2],
                }}
              >
                {severityLabel}
                {isRequired && <span style={{ color: ds.red[500] }}> *</span>}
              </Typography>
              <Box sx={{ flex: '1 1 300px', minWidth: '200px' }}>
                <HybridField
                  fieldName={fieldName}
                  value={fieldValue}
                  onChange={(newValue: string) => handleDataChange(fieldName, newValue)}
                  placeholder={!dependenciesMet ? 'Select issue type first' : `Select ${severityLabel.toLowerCase()}`}
                  disabled={isReadOnly || viewOnlyMode || !dependenciesMet}
                  error={validationErrors[fieldName] || ''}
                  required={isRequired}
                  options={severityOptions}
                  optionsLoading={ticketFieldOptionsLoading['priority'] || false}
                  previousTasks={previousTasks}
                  workflowInputs={workflowInputs}
                  workflowConfigs={workflowConfigs}
                  onDrop={viewOnlyMode ? undefined : (e) => handleDrop(e, fieldName, fieldValue)}
                  onDragOver={viewOnlyMode ? undefined : (e) => handleDragOver(e, fieldName)}
                  onDragLeave={viewOnlyMode ? undefined : handleDragLeave}
                  isDropTarget={isDropTarget}
                />
              </Box>
            </Box>
          );
        }

        // Hide additional_fields from standard rendering - it's rendered separately as dynamic fields
        if (fieldName === 'additional_fields') {
          return null;
        }
      }

      // Non-create ticket tasks (add_comment, update, assign, transition, get,
      // get_comments) render project_key with HybridField so users get a real
      // dropdown affordance instead of the generic freeSolo Autocomplete that
      // looks like a plain text input.
      if (isTicketTask && !isTicketCreateTask && fieldName === 'project_key' && optionsSourceData[fieldName]) {
        const projectsSource = optionsSourceData[fieldName];
        const dependenciesMet = !!localData?.integration_id;
        return (
          <Box key={fieldName} sx={{ mb: ds.space[4], display: 'flex', alignItems: 'flex-start', gap: ds.space[4], flexWrap: 'wrap' }}>
            <Typography
              sx={{
                fontSize: 'var(--ds-text-body)',
                fontWeight: 'var(--ds-font-weight-medium)',
                color: ds.gray[700],
                minWidth: '120px',
                maxWidth: '120px',
                pt: ds.space[2],
              }}
            >
              {ticketProjectNoun}
              {isRequired && <span style={{ color: ds.red[500] }}> *</span>}
            </Typography>
            <Box sx={{ flex: '1 1 300px', minWidth: '200px' }}>
              <HybridField
                fieldName={fieldName}
                value={fieldValue}
                onChange={(newValue: string) => handleDataChange(fieldName, newValue)}
                placeholder={!dependenciesMet ? 'Select an integration first' : `Select ${ticketProjectNoun.toLowerCase()}`}
                disabled={isReadOnly || viewOnlyMode || !dependenciesMet}
                error={validationErrors[fieldName] || ''}
                required={isRequired}
                options={projectsSource.options}
                optionsLoading={projectsSource.loading}
                previousTasks={previousTasks}
                workflowInputs={workflowInputs}
                workflowConfigs={workflowConfigs}
                onDrop={viewOnlyMode ? undefined : (e) => handleDrop(e, fieldName, fieldValue)}
                onDragOver={viewOnlyMode ? undefined : (e) => handleDragOver(e, fieldName)}
                onDragLeave={viewOnlyMode ? undefined : handleDragLeave}
                isDropTarget={isDraggingOver === fieldName}
              />
            </Box>
          </Box>
        );
      }

      // Wrapper for droppable fields

      // Generic options_source rendering (e.g., onboarded_users for email recipients)
      const sourceData = optionsSourceData[fieldName];
      const emptyTicketStatuses =
        fieldSchema.options_source?.type === 'ticket_statuses' && !sourceData?.loading && !sourceData?.error && sourceData?.options.length === 0;
      if (sourceData && !emptyTicketStatuses) {
        const normalizedValue = fieldValue ? [fieldValue] : [];
        const currentValue = Array.isArray(fieldValue) ? fieldValue : normalizedValue;
        const isArray = fieldSchema.type === 'array';
        const optionValues = sourceData.options.map((o) => o.value);
        const getOptionLabel = (option: string) => {
          const found = sourceData.options.find((o) => o.value === option);
          return found ? found.label : option;
        };
        const placeholder = sourceData.loading ? 'Loading...' : `Select or type ${fieldName.replace(/_/g, ' ')} and press Enter`;

        // Rich option rendering for sources that provide descriptions (e.g. mcp_tools)
        const hasDescriptions = sourceData.options.some((o) => o.description);
        const renderOptionStyled = hasDescriptions
          ? (props: React.HTMLAttributes<HTMLLIElement>, option: string) => renderDescriptiveOption(props, option, sourceData.options)
          : undefined;

        if (isArray) {
          return (
            <Box key={fieldName} sx={{ mb: ds.space[4], display: 'flex', alignItems: 'flex-start', gap: ds.space[4], flexWrap: 'wrap' }}>
              <Typography
                sx={{
                  fontSize: 'var(--ds-text-body)',
                  fontWeight: 'var(--ds-font-weight-medium)',
                  color: ds.gray[700],
                  minWidth: '120px',
                  maxWidth: '120px',
                  pt: ds.space[2],
                }}
              >
                {fieldSchema.title || formatFieldLabel(fieldName)}
                {isRequired && <span style={{ color: ds.red[500] }}> *</span>}
              </Typography>
              <Box sx={{ flex: '1 1 300px', minWidth: '200px' }} data-testid={`options-source-${fieldName}`}>
                <FilterDropdown
                  id={fieldName}
                  multiple
                  freeSolo
                  options={sourceData.options}
                  value={currentValue}
                  onSelect={(_e: any, newValue: any) => {
                    const arr = Array.isArray(newValue) ? newValue : newValue ? [newValue] : [];
                    const stringified = arr
                      .map((v: any) => (typeof v === 'string' ? v : v?.value ?? v?.label ?? ''))
                      .filter((v: any) => typeof v === 'string' && v !== '');
                    const expanded = stringified.flatMap((v: string) => splitListInput(v));
                    handleDataChange(fieldName, Array.from(new Set(expanded)));
                  }}
                  disabled={isReadOnly || viewOnlyMode}
                  isOptionsLoading={sourceData.loading}
                  required={isRequired}
                  placeholder={
                    sourceData.loading
                      ? 'Loading...'
                      : /^(recipients|cc|bcc)$|email|recipient/i.test(fieldName)
                      ? 'Type or paste emails, separate with ; or ,'
                      : `Select or type ${fieldName.replace(/_/g, ' ')} and press Enter`
                  }
                  searchPlaceholder={`Search or type ${fieldName.replace(/_/g, ' ')}...`}
                  limitTag={3}
                  sx={{
                    width: '100%',
                    ...(validationErrors[fieldName] && {
                      border: `1px solid ${ds.red[500]}`,
                      boxShadow: 'none',
                    }),
                  }}
                />
                {validationErrors[fieldName] && (
                  <Typography variant='caption' sx={{ color: ds.red[500], mt: ds.space[1], display: 'block' }}>
                    {validationErrors[fieldName]}
                  </Typography>
                )}
                {fieldSchema.description && (
                  <Typography variant='caption' color='text.secondary' sx={{ mt: ds.space[1], display: 'block' }}>
                    {fieldSchema.description}
                  </Typography>
                )}
              </Box>
            </Box>
          );
        }

        // Strict-pick FilterDropdown for the per-node LLM model picker —
        // freeSolo is disabled so users can't type a model that isn't in the
        // ai_list_models registry. parseModelParam on the backend tolerates
        // legacy `"provider / model"` label-form values, but new edits go
        // through the dropdown's exact value (`provider/model`) only.
        if (fieldSchema.options_source?.type === 'llm_models') {
          return (
            <Box key={fieldName} sx={{ mb: ds.space[4], display: 'flex', alignItems: 'flex-start', gap: ds.space[4], flexWrap: 'wrap' }}>
              <Typography
                sx={{
                  fontSize: 'var(--ds-text-body)',
                  fontWeight: 'var(--ds-font-weight-medium)',
                  color: ds.gray[700],
                  minWidth: '120px',
                  maxWidth: '120px',
                  pt: ds.space[2],
                }}
              >
                {fieldSchema.title || formatFieldLabel(fieldName)}
                {isRequired && <span style={{ color: ds.red[500] }}> *</span>}
              </Typography>
              <Box sx={{ flex: '1 1 300px', minWidth: '200px' }} data-testid={`options-source-${fieldName}`}>
                <FilterDropdown
                  id={fieldName}
                  options={sourceData.options}
                  value={(fieldValue as string) || ''}
                  onSelect={(_e: any, newValue: any) => {
                    const v = typeof newValue === 'string' ? newValue : newValue?.value ?? '';
                    handleDataChange(fieldName, v || '');
                  }}
                  disabled={isReadOnly || viewOnlyMode}
                  isOptionsLoading={sourceData.loading}
                  required={isRequired}
                  placeholder={sourceData.loading ? 'Loading...' : 'Account default'}
                  searchPlaceholder='Search models...'
                  sx={{
                    width: '100%',
                    ...(validationErrors[fieldName] && {
                      border: `1px solid ${ds.red[500]}`,
                      boxShadow: 'none',
                    }),
                  }}
                />
                {validationErrors[fieldName] && (
                  <Typography variant='caption' sx={{ color: ds.red[500], mt: ds.space[1], display: 'block' }}>
                    {validationErrors[fieldName]}
                  </Typography>
                )}
                {fieldSchema.description && (
                  <Typography variant='caption' color='text.secondary' sx={{ mt: ds.space[1], display: 'block' }}>
                    {fieldSchema.description}
                  </Typography>
                )}
              </Box>
            </Box>
          );
        }

        // Single-select with freeSolo
        return (
          <Box key={fieldName} sx={{ mb: ds.space[4], display: 'flex', alignItems: 'flex-start', gap: ds.space[4], flexWrap: 'wrap' }}>
            <Typography
              sx={{
                fontSize: 'var(--ds-text-body)',
                fontWeight: 'var(--ds-font-weight-medium)',
                color: ds.gray[700],
                minWidth: '120px',
                maxWidth: '120px',
                pt: ds.space[2],
              }}
            >
              {fieldSchema.title || formatFieldLabel(fieldName)}
              {isRequired && <span style={{ color: ds.red[500] }}> *</span>}
            </Typography>
            <Box sx={{ flex: '1 1 300px', minWidth: '200px' }}>
              <Autocomplete
                freeSolo
                autoSelect
                options={optionValues}
                getOptionLabel={getOptionLabel}
                {...(renderOptionStyled && { renderOption: renderOptionStyled })}
                value={(fieldValue as string) || ''}
                onChange={(_e, newValue) => handleDataChange(fieldName, newValue || '')}
                loading={sourceData.loading}
                disabled={isReadOnly || viewOnlyMode}
                renderInput={(params) => (
                  <TextField
                    {...params}
                    id={`action-sidebar-options-source-${fieldName}-input`}
                    size='small'
                    placeholder={placeholder}
                    error={!!validationErrors[fieldName]}
                    helperText={validationErrors[fieldName] || ''}
                  />
                )}
                size='small'
                data-testid={`options-source-${fieldName}`}
              />
              {fieldSchema.description && (
                <Typography variant='caption' color='text.secondary' sx={{ mt: ds.space[1], display: 'block' }}>
                  {fieldSchema.description}
                </Typography>
              )}
            </Box>
          </Box>
        );
      }

      // Resource name dropdown with cascading filters and Select/Expression toggle
      if (fieldType === 'resource_dropdown') {
        const accountValue = localData?.account || localData?.account_id || localData?.cloud_account_id || '';
        const namespaceValue = localData?.namespace || '';
        const kindValue = localData?.kind || '';

        // Build context chips to show current filter state
        const contextChips: Array<{ label: string; value: string }> = [];
        const accountLabel = cloudAccounts.find((a) => a.value === accountValue)?.label;
        if (accountLabel) contextChips.push({ label: 'Account', value: accountLabel });
        if (namespaceValue) contextChips.push({ label: 'Namespace', value: namespaceValue });
        if (kindValue) contextChips.push({ label: 'Kind', value: kindValue });
        // PVC options carry their allocated storage, so the user can size the
        // resize against what the volume has today (#34688). Absent for
        // workload/node options and for expression-mode values, which match no
        // option — the chip just doesn't render then.
        const selectedResourceStorage = resourceNames.find((o) => o?.value === fieldValue)?.storage;
        if (selectedResourceStorage) contextChips.push({ label: 'Current Size', value: selectedResourceStorage });

        return (
          <Box key={fieldName} sx={{ mb: ds.space[4], display: 'flex', alignItems: 'flex-start', gap: ds.space[4], flexWrap: 'wrap' }}>
            <Typography
              sx={{
                fontSize: 'var(--ds-text-body)',
                fontWeight: 'var(--ds-font-weight-medium)',
                color: ds.gray[700],
                minWidth: '120px',
                maxWidth: '120px',
                pt: ds.space[2],
              }}
            >
              {fieldSchema.title || formatFieldLabel(fieldName)}
              {isRequired && <span style={{ color: ds.red[500] }}> *</span>}
            </Typography>
            <Box sx={{ flex: '1 1 400px', minWidth: '300px' }}>
              <HybridField
                fieldName={fieldName}
                value={fieldValue}
                onChange={(newValue: string) => handleDataChange(fieldName, newValue)}
                placeholder={fieldSchema.description || `Select or enter ${fieldName.replace(/_/g, ' ')}`}
                disabled={isReadOnly || viewOnlyMode}
                error={validationErrors[fieldName] || ''}
                required={isRequired}
                options={resourceNames}
                optionsLoading={resourceNamesLoading}
                previousTasks={previousTasks}
                workflowInputs={workflowInputs}
                workflowConfigs={workflowConfigs}
                contextChips={contextChips}
                onDrop={viewOnlyMode ? undefined : (e) => handleDrop(e, fieldName, fieldValue)}
                onDragOver={viewOnlyMode ? undefined : (e) => handleDragOver(e, fieldName)}
                onDragLeave={viewOnlyMode ? undefined : handleDragLeave}
                isDropTarget={isDraggingOver === fieldName}
              />
            </Box>
          </Box>
        );
      }

      // Handle different field types
      if (fieldType === 'switch') {
        return (
          <Box key={fieldName} sx={{ mb: ds.space[4], display: 'flex', alignItems: 'flex-start', gap: ds.space[4], flexWrap: 'wrap' }}>
            <Typography
              sx={{
                fontSize: 'var(--ds-text-body)',
                fontWeight: 'var(--ds-font-weight-medium)',
                color: ds.gray[700],
                minWidth: '120px',
                maxWidth: '120px',
                pt: ds.space[1],
              }}
            >
              {fieldSchema.title || formatFieldLabel(fieldName)}
              {isRequired && <span style={{ color: ds.red[500] }}> *</span>}
            </Typography>
            <Box sx={{ flex: '1 1 300px', minWidth: '200px', display: 'flex', flexDirection: 'column' }}>
              <Box sx={{ alignSelf: 'flex-start' }}>
                <Switch
                  id={`action-sidebar-bool-${fieldName}-switch`}
                  checked={fieldValue || false}
                  onChange={(e) => handleDataChange(fieldName, e.target.checked)}
                  disabled={isReadOnly || viewOnlyMode}
                />
              </Box>
              {fieldSchema.description && (
                <Typography
                  sx={{
                    fontSize: 'var(--ds-text-caption)',
                    color: ds.gray[400],
                    fontWeight: 'var(--ds-font-weight-regular)',
                    mt: ds.space[1],
                  }}
                >
                  {fieldSchema.description}
                </Typography>
              )}
            </Box>
          </Box>
        );
      }

      // Password field for encrypted/sensitive values
      if (fieldType === 'password') {
        return (
          <Box key={fieldName} sx={{ mb: ds.space[4], display: 'flex', alignItems: 'flex-start', gap: ds.space[4], flexWrap: 'wrap' }}>
            <Typography
              sx={{
                fontSize: 'var(--ds-text-body)',
                fontWeight: 'var(--ds-font-weight-medium)',
                color: ds.gray[700],
                minWidth: '120px',
                maxWidth: '120px',
                pt: ds.space[2],
              }}
            >
              {fieldSchema.title || formatFieldLabel(fieldName)}
              {isRequired && <span style={{ color: ds.red[500] }}> *</span>}
            </Typography>
            <Box sx={{ flex: '1 1 300px', minWidth: '200px' }}>
              <PasswordField
                value={fieldValue}
                onChange={(value) => handleDataChange(fieldName, value)}
                error={validationErrors[fieldName]}
                disabled={isReadOnly || viewOnlyMode}
                placeholder={fieldSchema.description || `Enter ${fieldName.replace(/_/g, ' ')}`}
              />
              {fieldSchema.description && (
                <Typography variant='caption' color='text.secondary' sx={{ mt: ds.space[1], display: 'block' }}>
                  {fieldSchema.description}
                </Typography>
              )}
            </Box>
          </Box>
        );
      }

      // Duration field for timeout/duration values
      if (fieldType === 'duration') {
        return (
          <Box key={fieldName} sx={{ mb: ds.space[4], display: 'flex', alignItems: 'flex-start', gap: ds.space[4], flexWrap: 'wrap' }}>
            <Typography
              sx={{
                fontSize: 'var(--ds-text-body)',
                fontWeight: 'var(--ds-font-weight-medium)',
                color: ds.gray[700],
                minWidth: '120px',
                maxWidth: '120px',
                pt: ds.space[2],
              }}
            >
              {fieldSchema.title || formatFieldLabel(fieldName)}
              {isRequired && <span style={{ color: ds.red[500] }}> *</span>}
            </Typography>
            <Box sx={{ flex: '1 1 300px', minWidth: '200px' }}>
              <DurationInput
                value={fieldValue}
                onChange={(value) => handleDataChange(fieldName, value)}
                error={validationErrors[fieldName]}
                disabled={isReadOnly || viewOnlyMode}
              />
              {fieldSchema.description && (
                <Typography variant='caption' color='text.secondary' sx={{ mt: ds.space[1], display: 'block' }}>
                  {fieldSchema.description}
                </Typography>
              )}
            </Box>
          </Box>
        );
      }

      // Key-value editor for headers, env, etc.
      if (fieldType === 'keyvalue') {
        return (
          <Box key={fieldName} sx={{ mb: ds.space[4], display: 'flex', alignItems: 'flex-start', gap: ds.space[4], flexWrap: 'wrap' }}>
            <Typography
              sx={{
                fontSize: 'var(--ds-text-body)',
                fontWeight: 'var(--ds-font-weight-medium)',
                color: ds.gray[700],
                minWidth: '120px',
                maxWidth: '120px',
                pt: ds.space[2],
              }}
            >
              {fieldSchema.title || formatFieldLabel(fieldName)}
              {isRequired && <span style={{ color: ds.red[500] }}> *</span>}
            </Typography>
            <Box sx={{ flex: '1 1 400px', minWidth: '300px' }}>
              {fieldSchema.description && (
                <Typography variant='caption' color='text.secondary' sx={{ mb: ds.space[2], display: 'block' }}>
                  {fieldSchema.description}
                </Typography>
              )}
              <KeyValueHybridField
                value={fieldValue as Record<string, string> | string}
                onChange={(value) => handleDataChange(fieldName, value)}
                error={validationErrors[fieldName]}
                disabled={isReadOnly || viewOnlyMode}
                previousTasks={previousTasks}
                workflowInputs={workflowInputs}
                workflowConfigs={workflowConfigs}
              />
            </Box>
          </Box>
        );
      }

      // Multi-select chips for arrays with options
      if (fieldType === 'multiselect') {
        const options = fieldSchema.options || fieldSchema.enum || [];
        return (
          <Box key={fieldName} sx={{ mb: ds.space[4], display: 'flex', alignItems: 'flex-start', gap: ds.space[4], flexWrap: 'wrap' }}>
            <Typography
              sx={{
                fontSize: 'var(--ds-text-body)',
                fontWeight: 'var(--ds-font-weight-medium)',
                color: ds.gray[700],
                minWidth: '120px',
                maxWidth: '120px',
                pt: ds.space[2],
              }}
            >
              {fieldSchema.title || formatFieldLabel(fieldName)}
              {isRequired && <span style={{ color: ds.red[500] }}> *</span>}
            </Typography>
            <Box sx={{ flex: '1 1 400px', minWidth: '300px' }}>
              {fieldSchema.description && (
                <Typography variant='caption' color='text.secondary' sx={{ mb: ds.space[2], display: 'block' }}>
                  {fieldSchema.description}
                </Typography>
              )}
              <MultiSelectChips
                value={Array.isArray(fieldValue) ? fieldValue : []}
                options={options}
                onChange={(value) => handleDataChange(fieldName, value)}
                error={validationErrors[fieldName]}
                disabled={isReadOnly || viewOnlyMode}
              />
            </Box>
          </Box>
        );
      }

      // Nested schema editor for complex objects with defined properties
      if (fieldType === 'nested_schema' && fieldSchema.schema) {
        // Schema can have properties directly or wrapped in 'properties' key
        const schemaProperties = (fieldSchema.schema.properties || fieldSchema.schema) as Record<string, any>;
        return (
          <Box key={fieldName} sx={{ mb: ds.space[4], display: 'flex', alignItems: 'flex-start', gap: ds.space[4], flexWrap: 'wrap' }}>
            <Typography
              sx={{
                fontSize: 'var(--ds-text-body)',
                fontWeight: 'var(--ds-font-weight-medium)',
                color: ds.gray[700],
                minWidth: '120px',
                maxWidth: '120px',
                pt: ds.space[2],
              }}
            >
              {fieldSchema.title || formatFieldLabel(fieldName)}
              {isRequired && <span style={{ color: ds.red[500] }}> *</span>}
            </Typography>
            <Box sx={{ flex: '1 1 400px', minWidth: '300px' }}>
              {fieldSchema.description && (
                <Typography variant='caption' color='text.secondary' sx={{ mb: ds.space[2], display: 'block' }}>
                  {fieldSchema.description}
                </Typography>
              )}
              <NestedSchemaEditor
                value={typeof fieldValue === 'object' ? fieldValue : {}}
                schema={schemaProperties}
                onChange={(value) => handleDataChange(fieldName, value)}
                error={validationErrors[fieldName]}
                disabled={isReadOnly || viewOnlyMode}
                title={formatFieldLabel(fieldName)}
                flat={selectedActionType === 'events.store'}
                cloudAccounts={cloudAccounts}
                ticketConfigurations={ticketConfigurations}
              />
            </Box>
          </Box>
        );
      }

      if (fieldType === 'dropdown') {
        const allOptions = getDropdownOptionsForField(fieldName, fieldSchema, {
          cloudAccounts,
          integrations,
          notifications,
          ticketConfigurations,
          namespaces,
          resourceTypes,
          workloadKinds,
          dbmsOptions: DBMS_OPTIONS,
        });
        // Run Script: offer only executors the step's account can run on. The
        // current value stays listed so a pair saved before this check is
        // visible next to its warning rather than silently blank.
        const isScriptExecutorField = fieldName === 'executor_type' && selectedActionType === 'scripting.run_script';
        const scriptAccountId = localData?.account_id || accountId;
        const scriptProvider = isScriptExecutorField ? (resolveAccountProviderType(scriptAccountId) as ScriptAccountProvider) : '';
        const options = scriptProvider
          ? (allOptions as any[]).filter((o) => o?.value === localData?.executor_type || executorSupportsAccount(o?.value, scriptProvider))
          : allOptions;
        const scriptRunLocation = isScriptExecutorField
          ? describeScriptRunLocation(
              localData?.executor_type,
              scriptProvider,
              cloudAccounts.find((a: any) => a.value === scriptAccountId)?.label || 'this account',
              brandTitle
            )
          : null;
        // Same rule validation flags: the step already runs as its account, so a
        // script that signs itself in either fails or swaps identity.
        const scriptLoginWarning = isScriptExecutorField ? scriptLogin(localData?.script, localData?.env) : '';

        // Use HybridField for dropdowns that could also accept template expressions
        const fieldNameLower = fieldName.toLowerCase();
        const isTemplateEligibleDropdown =
          ((fieldNameLower === 'namespace' || fieldNameLower === 'kind') && fieldSchema.type === 'string') ||
          fieldSchema.type === 'integration' ||
          fieldName === 'integration_id';

        if (isTemplateEligibleDropdown) {
          const showMcpGuidance = fieldName === 'integration_id' && selectedActionType === 'llm.mcp_call';
          return (
            <React.Fragment key={fieldName}>
              <Box sx={{ mb: ds.space[4], display: 'flex', alignItems: 'flex-start', gap: ds.space[4], flexWrap: 'wrap' }}>
                <Typography
                  sx={{
                    fontSize: 'var(--ds-text-body)',
                    fontWeight: 'var(--ds-font-weight-medium)',
                    color: ds.gray[700],
                    minWidth: '120px',
                    maxWidth: '120px',
                    pt: ds.space[2],
                  }}
                >
                  {fieldSchema.title || formatFieldLabel(fieldName)}
                  {isRequired && <span style={{ color: ds.red[500] }}> *</span>}
                </Typography>
                <Box sx={{ flex: '1 1 300px', minWidth: '200px' }}>
                  <HybridField
                    fieldName={fieldName}
                    value={fieldValue}
                    onChange={(newValue: string) => handleDataChange(fieldName, newValue)}
                    placeholder={fieldSchema.description || `Select ${fieldName.replace(/_/g, ' ')}`}
                    disabled={isReadOnly || viewOnlyMode}
                    error={validationErrors[fieldName] || ''}
                    required={isRequired}
                    options={options}
                    optionsLoading={fieldNameLower === 'namespace' ? namespacesLoading : fieldNameLower === 'kind' ? workloadKindsLoading : undefined}
                    previousTasks={previousTasks}
                    workflowInputs={workflowInputs}
                    workflowConfigs={workflowConfigs}
                    onDrop={viewOnlyMode ? undefined : (e) => handleDrop(e, fieldName, fieldValue)}
                    onDragOver={viewOnlyMode ? undefined : (e) => handleDragOver(e, fieldName)}
                    onDragLeave={viewOnlyMode ? undefined : handleDragLeave}
                    isDropTarget={isDraggingOver === fieldName}
                  />
                </Box>
              </Box>
              {showMcpGuidance && (
                <Box sx={{ display: 'flex', gap: ds.space[4], mb: ds.space[4] }}>
                  <Box sx={{ minWidth: '120px', flexShrink: 0 }} />
                  <Box sx={{ flex: 1 }}>
                    <Callout
                      tone='info'
                      data-testid='mcp-integration-alert'
                      message='To add an MCP integration, go to Admin > Integrations > MCP.'
                      action={{
                        id: 'action-sidebar-mcp-manage-integrations-btn',
                        label: <>Manage MCP Integrations &rarr;</>,
                        onClick: () => window.open('/accounts/account-form?cloudProvider=mcp', '_blank', 'noopener,noreferrer'),
                      }}
                    />
                  </Box>
                </Box>
              )}
            </React.Fragment>
          );
        }

        const isAccountField = fieldSchema.type === 'account';
        // Defensive sanitization for non-account autocompletes: drop a saved
        // value that's no longer in the filtered options list. The Account
        // branch handles its own sanitization inside AccountField.
        const renderedValue =
          !isAccountField && fieldValue && options.length > 0 && !(options as any[]).some((o) => o?.value === fieldValue) ? '' : fieldValue;
        // Show the resolved default provider (logs / metrics / traces) next
        // to the account field for tasks whose schema declares the synthetic
        // account_provider_type field.
        const showDefaultProviderChip = isAccountField && !!inputSchema.account_provider_type && !!fieldValue && !!defaultProvider;
        const defaultProviderChipLabel =
          defaultProviderKind === 'metrics'
            ? 'Default metric provider'
            : defaultProviderKind === 'traces'
            ? 'Default trace provider'
            : 'Default log provider';

        return (
          <React.Fragment key={fieldName}>
            <Box sx={{ mb: ds.space[4], display: 'flex', alignItems: 'flex-start', gap: ds.space[4], flexWrap: 'wrap' }}>
              <Typography
                sx={{
                  fontSize: 'var(--ds-text-body)',
                  fontWeight: 'var(--ds-font-weight-medium)',
                  color: ds.gray[700],
                  minWidth: '120px',
                  maxWidth: '120px',
                  pt: ds.space[2],
                }}
              >
                {fieldSchema.title || formatFieldLabel(fieldName)}
                {isRequired && <span style={{ color: ds.red[500] }}> *</span>}
              </Typography>
              <Box sx={{ flex: '1 1 300px', minWidth: '200px' }}>
                {isAccountField ? (
                  <AccountField
                    fieldName={fieldName}
                    value={fieldValue}
                    options={options as any[]}
                    description={fieldSchema.description}
                    placeholder={`Select ${fieldName.replace(/_/g, ' ')}`}
                    disabled={isReadOnly || viewOnlyMode}
                    error={validationErrors[fieldName] || ''}
                    required={isRequired}
                    defaultFormFieldProps={DEFAULT_FORM_FIELD_PROPS}
                    onChange={(v: string) => handleDataChange(fieldName, v)}
                    onResolveTemplate={(v: string) => setFieldValueNoCascade(fieldName, v)}
                    previousTasks={previousTasks}
                    workflowInputs={workflowInputs}
                    workflowConfigs={workflowConfigs}
                  />
                ) : (options as any[]).some((o) => o?.icon) ? (
                  <FilterDropdown
                    id={fieldName}
                    options={options as any[]}
                    value={(options as any[]).find((o) => o?.value === renderedValue) ?? null}
                    onSelect={(_e: any, selected: any) => handleDataChange(fieldName, selected?.value ?? '')}
                    disabled={isReadOnly || viewOnlyMode}
                    required={isRequired}
                    placeholder={`Select ${fieldName.replace(/_/g, ' ')}`}
                    searchPlaceholder={`Search ${fieldName.replace(/_/g, ' ')}`}
                    sx={{
                      width: '100%',
                      ...(validationErrors[fieldName] && {
                        border: `1px solid ${ds.red[500]}`,
                        boxShadow: 'none',
                      }),
                    }}
                  />
                ) : (
                  <>
                    <HybridField
                      fieldName={fieldName}
                      value={fieldValue}
                      onChange={(newValue: string) => handleDataChange(fieldName, newValue)}
                      placeholder={`Select ${fieldName.replace(/_/g, ' ')}`}
                      disabled={isReadOnly || viewOnlyMode}
                      error={validationErrors[fieldName] || ''}
                      required={isRequired}
                      options={options as any}
                      previousTasks={previousTasks}
                      workflowInputs={workflowInputs}
                      workflowConfigs={workflowConfigs}
                      onDrop={viewOnlyMode ? undefined : (e) => handleDrop(e, fieldName, fieldValue)}
                      onDragOver={viewOnlyMode ? undefined : (e) => handleDragOver(e, fieldName)}
                      onDragLeave={viewOnlyMode ? undefined : handleDragLeave}
                      isDropTarget={isDraggingOver === fieldName}
                    />
                    {fieldSchema.description && (
                      <Typography variant='caption' color='text.secondary' sx={{ mt: ds.space[1], display: 'block' }}>
                        {fieldSchema.description}
                      </Typography>
                    )}
                  </>
                )}
                {!isAccountField && (options as any[]).some((o) => o?.icon) && validationErrors[fieldName] && (
                  <Typography sx={{ mt: ds.space[1], fontSize: 'var(--ds-text-small)', color: ds.red[500] }}>
                    {validationErrors[fieldName]}
                  </Typography>
                )}
                {showDefaultProviderChip && (
                  <Box sx={{ mt: 0.75 }}>
                    <Chip tone='success'>{`${defaultProviderChipLabel}: ${defaultProvider}`}</Chip>
                  </Box>
                )}
              </Box>
            </Box>
            {/* A trigger listening to several accounts leaves no default target for the step */}
            {fieldName === 'account_id' && isAccountField && (listensToSeveralAccounts(nodes) || serverErrorNamesAccount) && (
              <Box sx={{ display: 'flex', gap: ds.space[4], mb: ds.space[4] }}>
                <Box sx={{ minWidth: '120px', flexShrink: 0 }} />
                <Box sx={{ flex: 1 }}>
                  <Callout
                    tone={serverErrorNamesAccount ? 'critical' : 'info'}
                    data-testid='action-sidebar-event-account-hint'
                    message={
                      serverErrorNamesAccount
                        ? serverError
                        : "This automation listens to several accounts, so this step must name the account it acts on. Use the event's account to act wherever the event came from."
                    }
                    action={
                      fieldValue === EVENT_ACCOUNT_TEMPLATE || isReadOnly || viewOnlyMode
                        ? undefined
                        : {
                            id: 'action-sidebar-use-event-account-btn',
                            label: "Use the event's account",
                            onClick: () => handleDataChange(fieldName, EVENT_ACCOUNT_TEMPLATE),
                          }
                    }
                  />
                </Box>
              </Box>
            )}
            {/* SSM permission guidance — shown directly below the executor_type dropdown */}
            {fieldName === 'executor_type' && selectedActionType === 'scripting.run_script' && localData?.executor_type === 'aws_ssm' && (
              <Box sx={{ display: 'flex', gap: ds.space[4], mb: ds.space[4] }}>
                <Box sx={{ minWidth: '120px', flexShrink: 0 }} />
                <Box sx={{ flex: 1 }}>
                  <Callout
                    tone='info'
                    data-testid='ssm-permission-alert'
                    message='Ensure SSM access is enabled for the selected AWS account. If you encounter permission errors, update the account permissions to enable SSM access via CloudFormation. Ignore if already done.'
                    action={{
                      id: 'action-sidebar-ssm-manage-permissions-btn',
                      label: <>Manage AWS Integrations &rarr;</>,
                      onClick: () => window.open('/accounts/account-form?cloudProvider=AWS', '_blank', 'noopener,noreferrer'),
                    }}
                  />
                </Box>
              </Box>
            )}
            {/* Where a Run Script step runs and as whom — or why it cannot run */}
            {scriptRunLocation && (
              <Box sx={{ display: 'flex', gap: ds.space[4], mb: ds.space[4] }}>
                <Box sx={{ minWidth: '120px', flexShrink: 0 }} />
                <Box sx={{ flex: 1 }}>
                  <Callout tone={scriptRunLocation.tone} data-testid='script-run-location-hint' message={scriptRunLocation.message} />
                </Box>
              </Box>
            )}
            {scriptLoginWarning && (
              <Box sx={{ display: 'flex', gap: ds.space[4], mb: ds.space[4] }}>
                <Box sx={{ minWidth: '120px', flexShrink: 0 }} />
                <Box sx={{ flex: 1 }}>
                  <Callout
                    tone='warning'
                    data-testid='script-login-code-hint'
                    message={`This script signs itself in (${scriptLoginWarning}). The step already runs as the account it names — remove the login, or use a built-in action such as AWS CLI or Kubectl.`}
                  />
                </Box>
              </Box>
            )}
          </React.Fragment>
        );
      }

      if (fieldType === 'textarea') {
        const isJsonField = fieldSchema.type === 'object' || fieldSchema.type === 'array';

        // Use StableTextarea to prevent focus loss on re-renders
        return (
          <StableTextarea
            key={fieldName}
            fieldName={fieldName}
            value={fieldValue}
            onChange={handleDataChange}
            label={fieldSchema.title || formatFieldLabel(fieldName)}
            isRequired={isRequired}
            description={fieldSchema.description || ''}
            placeholder={getExamplePlaceholder(fieldName, fieldSchema) || fieldSchema.description || `Enter ${fieldName.replace(/_/g, ' ')}`}
            disabled={isReadOnly || viewOnlyMode}
            error={validationErrors[fieldName] || ''}
            rows={8}
            maxRows={20}
            minRows={6}
            maxLength={150000}
            isJsonField={isJsonField}
          />
        );
      }

      if (fieldType === 'number') {
        // Use StableNumberField to prevent focus loss on re-renders
        return (
          <StableNumberField
            key={fieldName}
            fieldName={fieldName}
            value={fieldValue}
            onChange={handleDataChange}
            label={fieldSchema.title || formatFieldLabel(fieldName)}
            isRequired={isRequired}
            description={fieldSchema.description || ''}
            disabled={isReadOnly || viewOnlyMode}
            error={validationErrors[fieldName] || ''}
            isInteger={fieldSchema.type === 'integer'}
          />
        );
      }

      if (fieldType === 'timestamp') {
        return (
          <Box key={fieldName} sx={{ mb: ds.space[4], display: 'flex', alignItems: 'flex-start', gap: ds.space[4], flexWrap: 'wrap' }}>
            <Typography
              sx={{
                fontSize: 'var(--ds-text-body)',
                fontWeight: 'var(--ds-font-weight-medium)',
                color: ds.gray[700],
                minWidth: '120px',
                maxWidth: '120px',
                pt: ds.space[2],
              }}
            >
              {fieldSchema.title || formatFieldLabel(fieldName)}
              {isRequired && <span style={{ color: ds.red[500] }}> *</span>}
            </Typography>
            <Box sx={{ flex: '1 1 300px', minWidth: '200px' }}>
              <TimestampPicker
                value={fieldValue}
                onChange={(value) => handleDataChange(fieldName, value)}
                error={validationErrors[fieldName]}
                disabled={isReadOnly || viewOnlyMode}
                includeTime={true}
                label={fieldSchema.title || formatFieldLabel(fieldName)}
              />
              {fieldSchema.description && (
                <Typography variant='caption' color='text.secondary' sx={{ mt: ds.space[1], display: 'block' }}>
                  {fieldSchema.description}
                </Typography>
              )}
            </Box>
          </Box>
        );
      }

      if (fieldType === 'array') {
        return (
          <Box key={fieldName} sx={{ mb: ds.space[4], display: 'flex', alignItems: 'flex-start', gap: ds.space[4], flexWrap: 'wrap' }}>
            <Typography
              sx={{
                fontSize: 'var(--ds-text-body)',
                fontWeight: 'var(--ds-font-weight-medium)',
                color: ds.gray[700],
                minWidth: '120px',
                maxWidth: '120px',
                pt: ds.space[2],
              }}
            >
              {fieldSchema.title || formatFieldLabel(fieldName)}
              {isRequired && <span style={{ color: ds.red[500] }}> *</span>}
            </Typography>
            <Box sx={{ flex: '1 1 400px', minWidth: '300px' }}>
              {fieldSchema.description && (
                <Typography variant='caption' color='text.secondary' sx={{ mb: ds.space[2], display: 'block' }}>
                  {fieldSchema.description}
                </Typography>
              )}
              <ArrayEditor
                value={Array.isArray(fieldValue) ? fieldValue : []}
                onChange={(value) => handleDataChange(fieldName, value)}
                error={validationErrors[fieldName]}
                suggestedValues={isSwitchTask && fieldName === 'cases' ? switchUpstreamValues?.values : undefined}
                upstreamTaskInfo={
                  isSwitchTask && fieldName === 'cases'
                    ? { taskId: switchUpstreamValues?.taskId, taskName: switchUpstreamValues?.taskName }
                    : undefined
                }
                isComplexExpression={isSwitchTask && fieldName === 'cases' ? switchUpstreamValues?.isComplexExpression : undefined}
                itemSchema={(() => {
                  const raw = (fieldSchema.schema?.properties || fieldSchema.schema) as Record<string, any> | undefined;
                  if (!raw) return undefined;
                  // For switch cases, hide edge-derived fields (next, tasks, default)
                  if (isSwitchTask && fieldName === 'cases') {
                    const { next: _n, tasks: _t, ...rest } = raw;
                    return Object.keys(rest).length > 0 ? rest : undefined;
                  }
                  return raw;
                })()}
              />
            </Box>
          </Box>
        );
      }

      if (fieldType === 'json') {
        return (
          <Box key={fieldName} sx={{ mb: ds.space[4], display: 'flex', alignItems: 'flex-start', gap: ds.space[4], flexWrap: 'wrap' }}>
            <Typography
              sx={{
                fontSize: 'var(--ds-text-body)',
                fontWeight: 'var(--ds-font-weight-medium)',
                color: ds.gray[700],
                minWidth: '120px',
                maxWidth: '120px',
                pt: ds.space[2],
              }}
            >
              {fieldSchema.title || formatFieldLabel(fieldName)}
              {isRequired && <span style={{ color: ds.red[500] }}> *</span>}
            </Typography>
            <Box sx={{ flex: '1 1 400px', minWidth: '300px' }}>
              {fieldSchema.description && (
                <Typography variant='caption' color='text.secondary' sx={{ mb: ds.space[2], display: 'block' }}>
                  {fieldSchema.description}
                </Typography>
              )}
              <JsonEditor
                value={fieldValue}
                onChange={(value) => handleDataChange(fieldName, value)}
                error={validationErrors[fieldName]}
                placeholder={getExamplePlaceholder(fieldName, fieldSchema)}
              />
              <FieldGuidance
                fieldName={fieldName}
                help={fieldSchema.help}
                examples={fieldSchema.examples}
                disabled={isReadOnly || viewOnlyMode}
                onApply={(value) => handleDataChange(fieldName, parseJsonExample(value))}
              />
            </Box>
          </Box>
        );
      }

      if (fieldType === 'script') {
        const getScriptPlaceholder = () => {
          return getExamplePlaceholder(fieldName, fieldSchema) || fieldSchema.description || `Enter ${fieldName.replace(/_/g, ' ')}`;
        };

        const isScriptField = fieldName === 'script';
        const scriptHeight = isScriptField ? '300px' : '200px';
        const language = getCodeLanguage(fieldName, fieldSchema.sub_type);

        return (
          <Box key={fieldName} sx={{ mb: ds.space[4], display: 'flex', alignItems: 'flex-start', gap: ds.space[4], flexWrap: 'wrap' }}>
            <Typography
              sx={{
                fontSize: 'var(--ds-text-body)',
                fontWeight: 'var(--ds-font-weight-medium)',
                color: ds.gray[700],
                minWidth: '120px',
                maxWidth: '120px',
                pt: ds.space[2],
              }}
            >
              {fieldSchema.title || formatFieldLabel(fieldName)}
              {isRequired && <span style={{ color: ds.red[500] }}> *</span>}
            </Typography>
            <Box sx={{ flex: '1 1 400px', minWidth: '300px' }}>
              {fieldSchema.description && (
                <Typography variant='caption' color='text.secondary' sx={{ mb: ds.space[2], display: 'block' }}>
                  {fieldSchema.description}
                </Typography>
              )}
              <CodeEditorWithLanguage
                value={fieldValue}
                onChange={(value) => handleDataChange(fieldName, value)}
                language={language}
                error={validationErrors[fieldName]}
                disabled={isReadOnly || viewOnlyMode}
                placeholder={getScriptPlaceholder()}
                height={scriptHeight}
              />
              <FieldGuidance
                fieldName={fieldName}
                help={fieldSchema.help}
                examples={fieldSchema.examples}
                disabled={isReadOnly || viewOnlyMode}
                onApply={(value) => handleDataChange(fieldName, value)}
              />
            </Box>
          </Box>
        );
      }

      // Check if this field should use template-aware text field
      const shouldUseTemplateField = () => {
        // Use template field for string fields that commonly reference other task outputs
        const templateSuggestedFields = [
          'message',
          'content',
          'text',
          'body',
          'description',
          'prompt',
          'query',
          'command',
          'script',
          'payload',
          'data',
          'input',
          'subject',
          'title',
          'name',
          'path',
          'url',
          'endpoint',
        ];

        const fieldNameLower = fieldName.toLowerCase();
        return templateSuggestedFields.some((field) => fieldNameLower.includes(field)) && fieldSchema.type === 'string';
      };

      // Get previous tasks for template suggestions
      const getPreviousTasks = () => {
        const selectedNode = nodes.find((node) => node.selected && node.type === 'action');
        if (!selectedNode) {
          return [];
        }

        return getPreviousTasksForNode(selectedNode.id, nodes, edges, taskDefinitions);
      };

      // Use TemplateTextField for template-aware fields
      if (shouldUseTemplateField()) {
        const prevTasks = getPreviousTasks();

        // Check if field should be multiline (textarea) - exclude _id fields
        const fieldNameLower = fieldName.toLowerCase();
        const isMultilineField =
          (fieldNameLower.includes('message') || fieldNameLower.includes('summary') || fieldNameLower.includes('body')) &&
          !fieldNameLower.endsWith('_id');

        // Expose date/time built-in variables on the email action's subject and body
        // fields so users can compose dynamic subjects without learning template syntax.
        const fieldBuiltins =
          selectedActionType && EMAIL_TASK_NAMES.has(selectedActionType) && (fieldNameLower === 'subject' || fieldNameLower === 'body')
            ? EMAIL_BUILTIN_VARIABLES
            : undefined;

        // A tool-list fetch that failed for this URL (MCP direct mode) is shown here, not on the dropdown it feeds.
        const urlFetchError =
          fieldName === 'url'
            ? Object.entries(inputSchema)
                .filter(([, def]) => Object.values((def as SchemaProperty).options_source?.dependency_mapping ?? {}).includes('url'))
                .map(([name]) => optionsSourceData[name]?.error)
                .find(Boolean)
            : undefined;

        // Don't use DroppableWrapper here - it causes component remounting and focus loss
        // Instead, apply drop handlers directly to the outer Box
        const dropHandlers = !viewOnlyMode
          ? {
              onDrop: (e: React.DragEvent) => handleDrop(e, fieldName, fieldValue),
              onDragOver: (e: React.DragEvent) => handleDragOver(e, fieldName),
              onDragLeave: handleDragLeave,
            }
          : {};

        return (
          <Box
            key={fieldName}
            {...dropHandlers}
            sx={{
              transition: 'all 0.2s ease',
              borderRadius: ds.radius.sm,
              ...(isDropTarget && {
                outline: '2px dashed var(--ds-blue-400)',
                outlineOffset: 2,
                backgroundColor: 'var(--ds-blue-100)',
              }),
            }}
          >
            <Box sx={{ mb: ds.space[4], display: 'flex', alignItems: 'flex-start', gap: ds.space[4], flexWrap: 'wrap' }}>
              <Typography
                sx={{
                  fontSize: 'var(--ds-text-body)',
                  fontWeight: 'var(--ds-font-weight-medium)',
                  color: ds.gray[700],
                  minWidth: '120px',
                  maxWidth: '120px',
                  pt: ds.space[2],
                }}
              >
                {fieldSchema.title || formatFieldLabel(fieldName)}
                {isRequired && <span style={{ color: ds.red[500] }}> *</span>}
              </Typography>
              <Box sx={{ flex: '1 1 400px', minWidth: '300px' }}>
                <TemplateTextField
                  value={fieldValue}
                  onChange={(newValue: string) => handleDataChange(fieldName, newValue)}
                  placeholder={fieldSchema.description || `Enter ${fieldName.replace(/_/g, ' ')}`}
                  disabled={isReadOnly || viewOnlyMode}
                  error={validationErrors[fieldName] || urlFetchError || ''}
                  required={isRequired}
                  previousTasks={prevTasks}
                  workflowInputs={workflowInputs}
                  workflowConfigs={workflowConfigs}
                  builtinVariables={fieldBuiltins}
                  multiline={isMultilineField}
                  rows={isMultilineField ? 6 : undefined}
                  maxRows={isMultilineField ? 10 : undefined}
                  validationStatus={isUrlFieldName(fieldName) ? urlFieldStatus(fieldValue) : undefined}
                  fullWidth={true}
                />
                <FieldGuidance
                  fieldName={fieldName}
                  help={fieldSchema.help}
                  examples={fieldSchema.examples}
                  disabled={isReadOnly || viewOnlyMode}
                  onApply={(value) => handleDataChange(fieldName, value)}
                />
              </Box>
            </Box>
          </Box>
        );
      }

      // Use StableTextField to prevent focus loss on re-renders
      return (
        <StableTextField
          key={fieldName}
          fieldName={fieldName}
          value={fieldValue}
          onChange={handleDataChange}
          label={fieldSchema.title || formatFieldLabel(fieldName)}
          isRequired={isRequired}
          description={fieldSchema.description || ''}
          placeholder={fieldSchema.description || `Enter ${fieldName.replace(/_/g, ' ')}`}
          disabled={isReadOnly || viewOnlyMode}
          error={validationErrors[fieldName] || ''}
          isDropTarget={isDropTarget}
          onDrop={viewOnlyMode ? undefined : (e) => handleDrop(e, fieldName, fieldValue)}
          onDragOver={viewOnlyMode ? undefined : (e) => handleDragOver(e, fieldName)}
          onDragLeave={viewOnlyMode ? undefined : handleDragLeave}
          guidance={
            <FieldGuidance
              fieldName={fieldName}
              help={fieldSchema.help}
              examples={fieldSchema.examples}
              disabled={isReadOnly || viewOnlyMode}
              onApply={(value) => handleDataChange(fieldName, value)}
            />
          }
        />
      );
    };

    // Combined function to render schema information (inputs from previous node or outputs from current task)
    const renderSchemaInfo = (
      schemaData: any,
      config: { title: string; description: string; number?: string | number; formatFieldName?: boolean }
    ) => {
      if (!schemaData || Object.keys(schemaData).length === 0) {
        return null;
      }

      return (
        <FormCard title={config.title} description={config.description} icon={null} number={config.number || ''} columns={1}>
          <Box sx={{ display: 'flex', flexDirection: 'column', gap: 'var(--ds-space-1)', width: '100%' }}>
            {Object.entries(schemaData)
              .filter(([, fieldSchema]: [string, any]) => !fieldSchema?.hidden)
              .map(([fieldName, fieldSchema]: [string, any]) => (
                <Box
                  key={fieldName}
                  sx={{
                    display: 'flex',
                    alignItems: 'center',
                    gap: ds.space[2],
                    p: 'var(--ds-space-2)',
                    border: '1px solid',
                    borderColor: ds.green[200],
                    borderRadius: 0.5,
                  }}
                >
                  <Box
                    sx={{
                      bgcolor: ds.brand[500],
                      color: 'white',
                      px: 0.75,
                      py: 0.125,
                      borderRadius: 0.25,
                      fontSize: '0.675rem',
                      fontWeight: 'var(--ds-font-weight-medium)',
                      minWidth: 40,
                      textAlign: 'center',
                      textTransform: 'lowercase',
                    }}
                  >
                    {fieldSchema.type || 'any'}
                  </Box>

                  <Box sx={{ flex: 1, minHeight: 0 }}>
                    <Box
                      sx={{
                        display: 'flex',
                        alignItems: 'center',
                        gap: ds.space[0],
                        fontWeight: 'var(--ds-font-weight-semibold)',
                        color: ds.gray[700],
                        fontSize: '0.8rem',
                        lineHeight: 1.2,
                      }}
                    >
                      {config.formatFieldName ? formatFieldLabel(fieldName) : fieldName}
                      {fieldSchema.required && (
                        <Box
                          component='span'
                          sx={{
                            color: 'warning.main',
                            fontSize: '0.675rem',
                            fontWeight: 'var(--ds-font-weight-semibold)',
                          }}
                        >
                          required
                        </Box>
                      )}
                    </Box>

                    {fieldSchema.description && (
                      <Box
                        sx={{
                          color: ds.gray[700],
                          fontSize: '0.675rem',
                          mt: 0.125,
                          lineHeight: 1.2,
                          overflow: 'hidden',
                          textOverflow: 'ellipsis',
                          display: '-webkit-box',
                          WebkitLineClamp: 2,
                          WebkitBoxOrient: 'vertical',
                        }}
                      >
                        {fieldSchema.description}
                      </Box>
                    )}

                    {fieldSchema.default !== null && fieldSchema.default !== undefined && (
                      <Box
                        sx={{
                          fontSize: '0.625rem',
                          mt: 0.125,
                          fontFamily: ds.font.mono,
                          bgcolor: ds.brand[500],
                          color: 'white',
                          px: 0.375,
                          py: 0.0625,
                          borderRadius: 0.125,
                          display: 'inline-block',
                        }}
                      >
                        default: {typeof fieldSchema.default === 'object' ? JSON.stringify(fieldSchema.default) : String(fieldSchema.default)}
                      </Box>
                    )}
                  </Box>
                </Box>
              ))}
          </Box>
        </FormCard>
      );
    };

    // Render Parameters tab content
    const renderParametersTab = () => {
      // Call Workflow is a special inline node — backend resolves the child workflow at execute
      // time by name, so the generic schema-driven form is replaced with a workflow picker that
      // surfaces the called workflow's declared inputs as a typed sub-form.
      if (selectedActionType === 'core.call-workflow') {
        return (
          <CallWorkflowFields
            accountId={accountId}
            taskData={localData}
            onTaskDataChange={(next) => {
              setLocalData(next);
            }}
            viewOnlyMode={viewOnlyMode}
            validationErrors={validationErrors}
            previousTasks={previousTasks}
            workflowInputs={workflowInputs}
            workflowConfigs={workflowConfigs}
            currentWorkflowId={currentWorkflowId}
          />
        );
      }

      // For switch tasks, hide fields that are derived from canvas edges (not user-editable)
      const hiddenFields = isSwitchTask ? new Set(['default_next', 'default']) : new Set<string>();

      // Sort fields based on order and required status
      const fields = Object.entries(inputSchema)
        .filter(([fieldName, fieldSchema]) => !hiddenFields.has(fieldName) && !(fieldSchema as SchemaProperty).hidden)
        .sort(([, schemaA], [, schemaB]) => {
          const sA = schemaA as SchemaProperty;
          const sB = schemaB as SchemaProperty;

          // Primary sort: Order (ascending)
          const orderA = sA.order ?? 0;
          const orderB = sB.order ?? 0;
          if (orderA !== orderB) {
            return orderA - orderB;
          }

          // Secondary sort: Required (true first)
          const requiredA = sA.required === true;
          const requiredB = sB.required === true;
          if (requiredA !== requiredB) {
            return requiredA ? -1 : 1;
          }

          return 0;
        });

      // Detect paired timestamp fields (start_time + end_time) to render them together
      const hasDuration = fields.some(([name]) => name === 'duration');
      const hasStartTime = fields.some(([name]) => name === 'start_time');
      const hasEndTime = fields.some(([name]) => name === 'end_time');
      const hasFullTimeGroup = hasDuration && hasStartTime && hasEndTime;
      const hasTimePair = !hasFullTimeGroup && hasStartTime && hasEndTime;
      const timeFieldNames = new Set(hasFullTimeGroup ? ['duration', 'start_time', 'end_time'] : ['start_time', 'end_time']);
      const fullTimeGroupTrigger = hasFullTimeGroup ? fields.find(([n]) => timeFieldNames.has(n))?.[0] : null;

      // Detect paired resize fields (change_by + change_to) — only one is meaningful at a time.
      // Suppressed when the task also exposes a `scaling_mode` selector (e.g. horizontal_rightsize):
      // there the backend already gates change_by/change_to via visible_when, so this synthetic
      // "Resize" dropdown would duplicate the schema's "Scaling Mode" dropdown (issue #32725).
      const hasScalingMode = fields.some(([name]) => name === 'scaling_mode');
      const hasChangeBy = fields.some(([name]) => name === 'change_by');
      const hasChangeTo = fields.some(([name]) => name === 'change_to');
      const hasChangeGroup = hasChangeBy && hasChangeTo && !hasScalingMode;
      const changeFieldNames = new Set(['change_by', 'change_to']);
      const changeGroupTrigger = hasChangeGroup ? fields.find(([n]) => changeFieldNames.has(n))?.[0] : null;

      const handleChangeModeChange = (newMode: 'by' | 'to') => {
        if (newMode === changeMode) return;
        setChangeMode(newMode);
        const { change_by: _cb, change_to: _ct, ...rest } = localDataRef.current;
        const updated = { ...rest };

        setLocalData(updated);
      };

      const handleTimeModeChange = (newMode: 'relative' | 'absolute') => {
        if (newMode === timeMode) return;
        setTimeMode(newMode);
        const durationSchema = inputSchema['duration'] as SchemaProperty | undefined;
        const defaultDuration = (durationSchema?.default as string) || '1h';
        const { duration: _d, start_time: _st, end_time: _et, ...rest } = localDataRef.current;
        const updated = newMode === 'relative' ? { ...rest, duration: defaultDuration } : { ...rest };

        setLocalData(updated);
      };

      return (
        <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[4] }}>
          {/* Form Description */}
          <Typography sx={{ fontSize: 'var(--ds-text-small)', color: ds.gray[400], mb: ds.space[2] }}>{description}</Typography>

          {/* Advisory date-format lint warnings (non-blocking) */}
          {Object.keys(validationWarnings).length > 0 && (
            <Box
              sx={{
                mb: ds.space[2],
                p: ds.space[2],
                borderRadius: 'var(--ds-radius-md)',
                backgroundColor: ds.amber[100],
                border: `1px solid ${ds.amber[200]}`,
              }}
            >
              {Array.from(new Set(Object.values(validationWarnings))).map((warning, i) => (
                <Typography key={i} sx={{ fontSize: 'var(--ds-text-small)', color: ds.amber[700] }}>
                  ⚠ {warning}
                </Typography>
              ))}
            </Box>
          )}

          {/* Input Fields */}
          {fields.map(([fieldName, fieldSchema], _index) => {
            // Unified Time Range group: mode dropdown + either duration or absolute pickers
            if (hasFullTimeGroup && timeFieldNames.has(fieldName)) {
              if (fieldName !== fullTimeGroupTrigger) return null;
              const durationSchema = inputSchema['duration'] as SchemaProperty;
              const startSchema = inputSchema['start_time'] as SchemaProperty;
              const endSchema = inputSchema['end_time'] as SchemaProperty;
              const durationOptionsRaw = (durationSchema?.options as string[]) || (durationSchema?.enum as string[]) || [];
              const durationOptions = durationOptionsRaw.map((v: string) => ({ label: v, value: v }));
              const modeOptions = [
                { label: 'Relative Range', value: 'relative' },
                { label: 'Absolute Range', value: 'absolute' },
              ];
              return (
                <Box key='time-range-group' sx={{ mb: ds.space[4], display: 'flex', alignItems: 'flex-start', gap: ds.space[4] }}>
                  <Typography
                    sx={{
                      fontSize: 'var(--ds-text-body)',
                      fontWeight: 'var(--ds-font-weight-medium)',
                      color: ds.gray[700],
                      minWidth: '120px',
                      maxWidth: '120px',
                      pt: ds.space[2],
                    }}
                  >
                    Time Range
                  </Typography>
                  <Box sx={{ flex: '1 1 300px', minWidth: '200px', display: 'flex', flexDirection: 'column', gap: ds.space[4] }}>
                    <FormField
                      {...DEFAULT_FORM_FIELD_PROPS}
                      fieldType='select'
                      value={timeMode}
                      onChange={(e: any) => handleTimeModeChange(e?.target?.value === 'absolute' ? 'absolute' : 'relative')}
                      options={modeOptions as any}
                      placeholder='Select time range type'
                      disabled={viewOnlyMode}
                      minWidth='100%'
                    />
                    {timeMode === 'relative' ? (
                      <FormField
                        {...DEFAULT_FORM_FIELD_PROPS}
                        fieldType='select'
                        value={localData?.['duration'] ?? (durationSchema?.default as string) ?? '1h'}
                        onChange={(e: any) => handleDataChange('duration', e?.target?.value)}
                        options={durationOptions as any}
                        placeholder='Select duration'
                        description={durationSchema?.description || ''}
                        disabled={viewOnlyMode}
                        minWidth='100%'
                      />
                    ) : (
                      <>
                        <TimestampPicker
                          value={localData?.['start_time'] ?? ''}
                          onChange={(value: string) => handleDataChange('start_time', value)}
                          error={validationErrors['start_time']}
                          disabled={viewOnlyMode}
                          includeTime={true}
                          label={startSchema?.title || 'Start Time'}
                        />
                        <TimestampPicker
                          value={localData?.['end_time'] ?? ''}
                          onChange={(value: string) => handleDataChange('end_time', value)}
                          error={validationErrors['end_time']}
                          disabled={viewOnlyMode}
                          includeTime={true}
                          label={endSchema?.title || 'End Time'}
                        />
                      </>
                    )}
                  </Box>
                </Box>
              );
            }
            // Change group: change_by + change_to are exclusive; render mode dropdown + single input
            if (hasChangeGroup && changeFieldNames.has(fieldName)) {
              if (fieldName !== changeGroupTrigger) return null;
              const changeBySchema = inputSchema['change_by'] as SchemaProperty;
              const changeToSchema = inputSchema['change_to'] as SchemaProperty;
              const activeSchema = changeMode === 'by' ? changeBySchema : changeToSchema;
              const activeFieldName = changeMode === 'by' ? 'change_by' : 'change_to';
              // Some tasks (e.g. k8s.horizontal_rightsize) declare change_by/change_to as
              // numbers (replica counts); others (e.g. k8s.pv_rightsize) as strings ('10%',
              // '20Gi'). Coerce and label per the active field's schema type so we never send
              // a string for a number-typed param (which fails task parameter validation).
              const isNumericChange = activeSchema?.type === 'number' || activeSchema?.type === 'integer';
              // Label the "by" option from change_by's own schema (not the active one,
              // which follows changeMode) so the "(%)" suffix is correct regardless of mode.
              const isByNumeric = changeBySchema?.type === 'number' || changeBySchema?.type === 'integer';
              const modeOptions = [
                { label: isByNumeric ? 'Change By' : 'Change By (%)', value: 'by' },
                { label: 'Change To (absolute)', value: 'to' },
              ];
              const activePlaceholder = isNumericChange ? "e.g. '2'" : changeMode === 'by' ? "e.g. '10%'" : "e.g. '20Gi'";
              return (
                <Box key='change-group' sx={{ mb: ds.space[4], display: 'flex', alignItems: 'flex-start', gap: ds.space[4] }}>
                  <Typography
                    sx={{
                      fontSize: 'var(--ds-text-body)',
                      fontWeight: 'var(--ds-font-weight-medium)',
                      color: ds.gray[700],
                      minWidth: '120px',
                      maxWidth: '120px',
                      pt: ds.space[2],
                    }}
                  >
                    Resize<span style={{ color: ds.red[500] }}> *</span>
                  </Typography>
                  <Box sx={{ flex: '1 1 300px', minWidth: '200px', display: 'flex', flexDirection: 'column', gap: ds.space[4] }}>
                    <FormField
                      {...DEFAULT_FORM_FIELD_PROPS}
                      fieldType='select'
                      value={changeMode}
                      onChange={(e: any) => handleChangeModeChange(e?.target?.value === 'to' ? 'to' : 'by')}
                      options={modeOptions as any}
                      placeholder='Select resize mode'
                      disabled={viewOnlyMode}
                      minWidth='100%'
                    />
                    <FormField
                      {...DEFAULT_FORM_FIELD_PROPS}
                      fieldType='textfield'
                      value={localData?.[activeFieldName] ?? ''}
                      onChange={(e: any) => {
                        const raw = e.target.value;
                        if (!isNumericChange) {
                          handleDataChange(activeFieldName, raw);
                          return;
                        }
                        if (raw === '') {
                          handleDataChange(activeFieldName, undefined);
                          return;
                        }
                        // Strip a stray '%' (the legacy "(%)" label) before coercing.
                        const clean = String(raw).replace('%', '').trim();
                        // Keep in-progress inputs ('-', '1.', '1.0') as strings so the user
                        // can finish typing negatives/decimals; they coerce once complete.
                        if (clean === '-' || clean.endsWith('.') || clean.endsWith('.0')) {
                          handleDataChange(activeFieldName, clean);
                          return;
                        }
                        const numeric = Number(clean);
                        if (!Number.isNaN(numeric)) {
                          handleDataChange(activeFieldName, numeric);
                        }
                      }}
                      placeholder={activePlaceholder}
                      description={activeSchema?.description || ''}
                      error={validationErrors[activeFieldName] || ''}
                      required={true}
                      disabled={viewOnlyMode}
                      minWidth='100%'
                    />
                  </Box>
                </Box>
              );
            }
            // Legacy: only start_time + end_time (no duration field)
            if (hasTimePair && timeFieldNames.has(fieldName)) {
              if (fieldName === 'end_time') return null;
              const startSchema = inputSchema['start_time'] as SchemaProperty;
              const endSchema = inputSchema['end_time'] as SchemaProperty;
              return (
                <Box key='time-range-group' sx={{ mb: ds.space[4], display: 'flex', alignItems: 'flex-start', gap: ds.space[4] }}>
                  <Typography
                    sx={{
                      fontSize: 'var(--ds-text-body)',
                      fontWeight: 'var(--ds-font-weight-medium)',
                      color: ds.gray[700],
                      minWidth: '120px',
                      maxWidth: '120px',
                      pt: ds.space[2],
                    }}
                  >
                    Time Range
                  </Typography>
                  <Box sx={{ flex: '1 1 300px', minWidth: '200px', display: 'flex', flexDirection: 'column', gap: ds.space[4] }}>
                    <TimestampPicker
                      value={localData?.['start_time'] ?? ''}
                      onChange={(value: string) => handleDataChange('start_time', value)}
                      error={validationErrors['start_time']}
                      disabled={viewOnlyMode}
                      includeTime={true}
                      label={startSchema?.title || 'Start Time'}
                    />
                    <TimestampPicker
                      value={localData?.['end_time'] ?? ''}
                      onChange={(value: string) => handleDataChange('end_time', value)}
                      error={validationErrors['end_time']}
                      disabled={viewOnlyMode}
                      includeTime={true}
                      label={endSchema?.title || 'End Time'}
                    />
                  </Box>
                </Box>
              );
            }
            return renderField(fieldName, fieldSchema as SchemaProperty);
          })}

          {/* Dynamic ticket fields from DynamicFieldsSource */}
          {isTicketCreateTask &&
            (() => {
              // Platform Fields = create-meta fields the backend did NOT tag as a basic
              // field. Fields with a group ('severity'/'title'/'description') are surfaced
              // by their static control (Severity/Title/Description), so excluding them
              // here guarantees no field renders twice — regardless of tool or key.
              const platformFields = Object.entries(ticketDynamicFields).filter(([, fieldMeta]) => !fieldMeta?.group);
              if (platformFields.length === 0) return null;
              return (
                <Box sx={{ mt: ds.space[2] }}>
                  <Typography
                    sx={{ fontSize: 'var(--ds-text-body)', fontWeight: 'var(--ds-font-weight-semibold)', color: ds.gray[700], mb: ds.space[2] }}
                  >
                    Platform Fields
                  </Typography>
                  {platformFields.map(([fieldKey, fieldMeta]) => (
                    <PlatformFieldItem
                      key={fieldKey}
                      fieldKey={fieldKey}
                      fieldMeta={fieldMeta}
                      localData={localData}
                      dynamicOptions={ticketFieldOptions[fieldKey] || []}
                      dynamicLoading={ticketFieldOptionsLoading[fieldKey] || false}
                      viewOnlyMode={viewOnlyMode}
                      previousTasks={previousTasks}
                      workflowInputs={workflowInputs}
                      workflowConfigs={workflowConfigs}
                      onDataChange={handleDataChange}
                      onSearchField={searchTicketField}
                    />
                  ))}
                </Box>
              );
            })()}
        </Box>
      );
    };

    // Render Condition tab content
    const renderConditionTab = () => {
      const hasCondition = !!taskConfig.if;

      return (
        <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[4] }}>
          <Box sx={{ display: 'flex', alignItems: 'center', gap: ds.space[2], mb: ds.space[1] }}>
            <AltRoute sx={{ fontSize: 18, color: ds.gray[700] }} />
            <Typography sx={{ fontSize: 'var(--ds-text-body)', fontWeight: 'var(--ds-font-weight-semibold)', color: ds.gray[700] }}>
              {'Conditional Execution'}
            </Typography>
            {hasCondition && (
              <Box
                sx={{
                  width: 6,
                  height: 6,
                  borderRadius: '50%',
                  bgcolor: 'primary.main',
                }}
              />
            )}
          </Box>
          <Typography sx={{ fontSize: 'var(--ds-text-small)', color: ds.gray[700], mb: ds.space[2] }}>
            {'Define a condition to control whether this task executes. The task runs only when the condition evaluates to true.'}
          </Typography>
          <TemplateExpressionField
            label='Condition'
            value={taskConfig.if}
            onChange={(value) => onTaskConfigChange?.('if', value || undefined)}
            disabled={viewOnlyMode}
            previousTasks={previousTasks}
          />
        </Box>
      );
    };

    // Render Settings tab content
    const renderSettingsTab = () => {
      const hasExecutionControl = !!taskConfig.timeout;
      const hasDataManagement = !!(taskConfig.set_state || taskConfig.set_vars);
      const hasParallelExecution = !!taskConfig.matrix;
      const hasErrorHandling = !!(taskConfig.hooks || taskConfig.failure_policy);

      return (
        <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[2] }}>
          {/* Disable Task — disconnects the node from the DAG so it's skipped at runtime */}
          <Box
            sx={{
              display: 'flex',
              alignItems: 'flex-start',
              justifyContent: 'space-between',
              gap: ds.space[3],
              px: ds.space[3],
              py: 1.25,
              border: `1px solid ${ds.green[200]}`,
              borderRadius: ds.radius.sm,
              bgcolor: taskConfig.disabled ? ds.background[200] : 'transparent',
            }}
          >
            <Box sx={{ flex: 1, minWidth: 0 }}>
              <Typography sx={{ fontSize: 'var(--ds-text-body)', fontWeight: 'var(--ds-font-weight-semibold)', color: ds.blue[500] }}>
                Disable task
              </Typography>
              <Typography sx={{ fontSize: 'var(--ds-text-caption)', color: ds.gray[700], mt: ds.space[0] }}>
                {taskConfig.disabled
                  ? 'Task is muted. The workflow has been rerouted around it. Toggle off to restore its original connections.'
                  : 'Skip this task without deleting it. The workflow will be rerouted: predecessors connect directly to successors. Re-enable to restore the original chain.'}
              </Typography>
            </Box>
            <Switch
              data-testid='task-disable-switch'
              aria-label='Disable task'
              checked={!!taskConfig.disabled}
              onChange={(e) => handleDisableToggle(e.target.checked)}
              disabled={viewOnlyMode || !onToggleDisable}
              size='sm'
            />
          </Box>

          {/* Execution Control Group */}
          <Box id='execution-control' sx={{ mb: ds.space[4], scrollMarginTop: ds.space[4] }}>
            <CollapsableCard
              composition='header+meta+body'
              elevation='flat'
              defaultOpen={hasExecutionControl}
              header={
                <Box sx={{ display: 'flex', alignItems: 'center', gap: ds.space[2] }}>
                  <Timer sx={{ fontSize: ds.text.title, color: ds.gray[700] }} />
                  <Typography
                    sx={{
                      fontSize: 'var(--ds-text-small)',
                      fontWeight: 'var(--ds-font-weight-semibold)',
                      color: ds.gray[700],
                      textTransform: 'uppercase',
                      letterSpacing: '0.5px',
                    }}
                  >
                    Execution Control
                  </Typography>
                </Box>
              }
              meta={hasExecutionControl ? <Box sx={{ width: 6, height: 6, borderRadius: '50%', bgcolor: 'primary.main' }} /> : undefined}
            >
              <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[4] }}>
                <DurationField
                  label='Task Timeout'
                  value={taskConfig.timeout}
                  onChange={(value) => onTaskConfigChange?.('timeout', value || undefined)}
                  disabled={viewOnlyMode}
                  warningMessage={(() => {
                    if (!taskConfig.timeout || !workflowTimeout) return undefined;
                    const taskSec = parseDurationToSeconds(taskConfig.timeout);
                    const workflowSec = parseDurationToSeconds(workflowTimeout);
                    if (!isNaN(taskSec) && !isNaN(workflowSec) && taskSec > workflowSec) {
                      return `Task timeout (${taskConfig.timeout}) exceeds workflow timeout (${workflowTimeout}). The workflow will terminate before this task completes.`;
                    }
                    return undefined;
                  })()}
                />
              </Box>
            </CollapsableCard>
          </Box>

          {/* Data Management Group */}
          <Box id='data-management' sx={{ mb: ds.space[4], scrollMarginTop: ds.space[4] }}>
            <CollapsableCard
              composition='header+meta+body'
              elevation='flat'
              defaultOpen={hasDataManagement}
              header={
                <Box sx={{ display: 'flex', alignItems: 'center', gap: ds.space[2] }}>
                  <Storage sx={{ fontSize: ds.text.title, color: ds.gray[700] }} />
                  <Typography
                    sx={{
                      fontSize: 'var(--ds-text-small)',
                      fontWeight: 'var(--ds-font-weight-semibold)',
                      color: ds.gray[700],
                      textTransform: 'uppercase',
                      letterSpacing: '0.5px',
                    }}
                  >
                    Data Management
                  </Typography>
                </Box>
              }
              meta={hasDataManagement ? <Box sx={{ width: 6, height: 6, borderRadius: '50%', bgcolor: 'primary.main' }} /> : undefined}
            >
              <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[4] }}>
                <KeyValueField
                  label='Set State (Persistent)'
                  field='set_state'
                  value={taskConfig.set_state}
                  onChange={(value) => onTaskConfigChange?.('set_state', value)}
                  disabled={viewOnlyMode}
                  showTtl={true}
                />
                <KeyValueField
                  label='Set Variables (Automation Scope)'
                  field='set_vars'
                  value={taskConfig.set_vars}
                  onChange={(value) => onTaskConfigChange?.('set_vars', value)}
                  disabled={viewOnlyMode}
                  showTtl={false}
                />
              </Box>
            </CollapsableCard>
          </Box>

          {/* Parallel Execution Group */}
          <Box id='parallel-execution' sx={{ mb: ds.space[4], scrollMarginTop: ds.space[4] }}>
            <CollapsableCard
              composition='header+meta+body'
              elevation='flat'
              defaultOpen={hasParallelExecution}
              header={
                <Box sx={{ display: 'flex', alignItems: 'center', gap: ds.space[2] }}>
                  <GridView sx={{ fontSize: ds.text.title, color: ds.gray[700] }} />
                  <Typography
                    sx={{
                      fontSize: 'var(--ds-text-small)',
                      fontWeight: 'var(--ds-font-weight-semibold)',
                      color: ds.gray[700],
                      textTransform: 'uppercase',
                      letterSpacing: '0.5px',
                    }}
                  >
                    Parallel Execution
                  </Typography>
                </Box>
              }
              meta={hasParallelExecution ? <Box sx={{ width: 6, height: 6, borderRadius: '50%', bgcolor: 'primary.main' }} /> : undefined}
            >
              <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[4] }}>
                <MatrixField value={taskConfig.matrix} onChange={(value) => onTaskConfigChange?.('matrix', value)} disabled={viewOnlyMode} />
              </Box>
            </CollapsableCard>
          </Box>

          {/* Error Handling Group */}
          <Box id='error-handling' sx={{ mb: ds.space[4], scrollMarginTop: ds.space[4] }}>
            <CollapsableCard
              composition='header+meta+body'
              elevation='flat'
              defaultOpen={hasErrorHandling}
              header={
                <Box sx={{ display: 'flex', alignItems: 'center', gap: ds.space[2] }}>
                  <ErrorOutline sx={{ fontSize: ds.text.title, color: ds.gray[700] }} />
                  <Typography
                    sx={{
                      fontSize: 'var(--ds-text-small)',
                      fontWeight: 'var(--ds-font-weight-semibold)',
                      color: ds.gray[700],
                      textTransform: 'uppercase',
                      letterSpacing: '0.5px',
                    }}
                  >
                    Error Handling
                  </Typography>
                </Box>
              }
              meta={hasErrorHandling ? <Box sx={{ width: 6, height: 6, borderRadius: '50%', bgcolor: 'primary.main' }} /> : undefined}
            >
              <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[4] }}>
                <FailurePolicyField
                  value={taskConfig.failure_policy}
                  onChange={(value) => onTaskConfigChange?.('failure_policy', value)}
                  disabled={viewOnlyMode}
                />
                <HooksField value={taskConfig.hooks} onChange={(value) => onTaskConfigChange?.('hooks', value)} disabled={viewOnlyMode} />
              </Box>
            </CollapsableCard>
          </Box>

          {/* Schema Information */}
          <Box sx={{ mt: ds.space[4], pt: ds.space[4], borderTop: `1px solid ${ds.green[200]}` }}>
            <Typography
              variant='subtitle2'
              sx={{ mb: ds.space[2], fontSize: 'var(--ds-text-body-lg)', fontWeight: 'var(--ds-font-weight-semibold)', color: ds.gray[700] }}
            >
              Schema Information
            </Typography>
            {renderSchemaInfo(previousNodeOutputSchema, {
              title: 'Available Inputs',
              description: 'Output from previous node',
              formatFieldName: false,
            })}
            {renderSchemaInfo(schema?.output_schema, {
              title: 'Expected Output',
              description: 'Output fields from this task',
              number: '',
              formatFieldName: true,
            })}
          </Box>
        </Box>
      );
    };

    if (variant === 'inline') {
      // Standalone runner: Condition and Settings (failure policy, hooks, …)
      // only apply to a task inside a workflow — show Parameters directly.
      return (
        <Box sx={{ display: 'flex', flexDirection: 'column', height: '100%' }}>
          <Box sx={{ flex: 1, overflow: 'auto', p: ds.space[4] }}>{renderParametersTab()}</Box>
        </Box>
      );
    }

    return (
      <Box sx={{ display: 'flex', flexDirection: 'column', height: '100%' }}>
        {/* Tabs Header */}
        <Box sx={{ borderBottom: '1px solid var(--ds-brand-150)', px: ds.space[2], bgcolor: 'var(--ds-background-200)' }}>
          <Tabs
            id='action-sidebar-tabs'
            value={activeTab}
            onChange={(_, newValue) => setActiveTab(newValue)}
            sx={{
              minHeight: 40,
              '& .MuiTabs-indicator': {
                backgroundColor: ds.blue[500],
                height: 2,
              },
            }}
          >
            <Tab
              id='action-sidebar-parameters-tab'
              value='parameters'
              label='Parameters'
              sx={{
                textTransform: 'none',
                fontSize: 'var(--ds-text-body)',
                fontWeight: activeTab === 'parameters' ? 600 : 400,
                color: activeTab === 'parameters' ? ds.blue[500] : ds.gray[700],
                minHeight: 40,
                py: ds.space[2],
                px: ds.space[4],
                '&.Mui-selected': {
                  color: ds.blue[500],
                },
              }}
            />
            <Tab
              id='action-sidebar-condition-tab'
              value='condition'
              label={
                <Box sx={{ display: 'flex', alignItems: 'center', gap: ds.space[1] }}>
                  {'Condition'}
                  {taskConfig.if && (
                    <Box
                      sx={{
                        width: 6,
                        height: 6,
                        borderRadius: '50%',
                        bgcolor: ds.blue[500],
                      }}
                    />
                  )}
                </Box>
              }
              data-testid='condition-tab'
              sx={{
                textTransform: 'none',
                fontSize: 'var(--ds-text-body)',
                fontWeight: activeTab === 'condition' ? 600 : 400,
                color: activeTab === 'condition' ? ds.blue[500] : ds.gray[700],
                minHeight: 40,
                py: ds.space[2],
                px: ds.space[4],
                '&.Mui-selected': {
                  color: ds.blue[500],
                },
              }}
            />
            <Tab
              id='action-sidebar-settings-tab'
              value='settings'
              label='Settings'
              sx={{
                textTransform: 'none',
                fontSize: 'var(--ds-text-body)',
                fontWeight: activeTab === 'settings' ? 600 : 400,
                color: activeTab === 'settings' ? ds.blue[500] : ds.gray[700],
                minHeight: 40,
                py: ds.space[2],
                px: ds.space[4],
                '&.Mui-selected': {
                  color: ds.blue[500],
                },
              }}
            />
          </Tabs>
        </Box>

        {/* Tab Content */}
        <Box sx={{ flex: 1, overflow: 'auto', p: ds.space[4] }}>
          {activeTab === 'parameters' && renderParametersTab()}
          {activeTab === 'parameters' && isApprovalTask && currentWorkflowId && accountId && selectedNode && (
            <ApprovalSkipPanel
              key={selectedNode.id}
              accountId={accountId}
              workflowId={currentWorkflowId}
              taskId={selectedNode.id}
              skip={approvalSkip}
              onSkipChange={onApprovalSkipChange}
              definitionVersion={approvalSkipDefinitionVersion}
            />
          )}
          {activeTab === 'condition' && renderConditionTab()}
          {activeTab === 'settings' && renderSettingsTab()}
        </Box>
      </Box>
    );
  };

  const renderWorkflowActionContent = () => {
    // Use currentTaskDefinition if available, otherwise create a minimal title/description from selectedActionType
    const description = currentTaskDescription || `Configure ${selectedActionType} task parameters`;

    return renderDynamicForm(currentTaskDefinition, '', description);
  };

  if (!open) {
    return null;
  }

  const panelContent = (
    <>
      {/* Header */}
      <Box
        sx={{
          display: 'flex',
          justifyContent: 'space-between',
          alignItems: 'center',
          px: ds.space[5],
          py: ds.space[3],
          borderBottom: '1px solid var(--ds-brand-150)',
          background: 'var(--ds-background-100)',
          flexShrink: 0,
        }}
      >
        <Box>
          <Typography sx={{ fontSize: 'var(--ds-text-title)', fontWeight: 'var(--ds-font-weight-semibold)', color: 'var(--ds-foreground)' }}>
            {`Action Details - ${
              selectedNode?.data?.label || actionLabel || currentTaskDefinition?.display_name || currentTaskDescription || selectedActionType
            }`}
          </Typography>
          <Typography sx={{ fontSize: 'var(--ds-text-small)', color: 'var(--ds-gray-600)', mt: ds.space[0] }}>
            {'Configure and test this automation action'}
          </Typography>
        </Box>
        {/* Save/Close are dialog-only: inline mode has nothing to save into
            (no workflow node) and is dismissed by selecting another task */}
        {variant === 'dialog' && (
          <Box sx={{ display: 'flex', alignItems: 'center', gap: ds.space[2] }}>
            {!viewOnlyMode && isDirty && (
              <Button id='action-sidebar-save-btn' tone='primary' size='sm' icon={<Check sx={{ fontSize: ds.text.title }} />} onClick={handleSave}>
                Save
              </Button>
            )}
            <Button
              id='action-sidebar-close-btn'
              composition='icon-only'
              tone='ghost'
              size='sm'
              aria-label='Close'
              icon={<Close sx={{ fontSize: ds.text.heading, color: 'var(--ds-gray-600)' }} />}
              onClick={requestClose}
            />
          </Box>
        )}
      </Box>

      {/* Content - 3 columns in dialog mode, 2 columns inline (no workflow graph → no Previous Actions) */}
      <Box sx={{ p: 0, display: 'flex', flex: 1, minHeight: 0 }}>
        {variant === 'dialog' && (
          /* Left Column - Previous Actions (25%) */
          <Box sx={{ width: '25%', minWidth: 280 }}>{renderPreviousActionsColumn()}</Box>
        )}

        {/* Middle Column - Configuration */}
        <Box
          sx={{
            width: variant === 'dialog' ? '50%' : '60%',
            overflow: 'hidden',
            bgcolor: 'var(--ds-background-100)',
            display: 'flex',
            flexDirection: 'column',
          }}
        >
          {renderWorkflowActionContent()}
        </Box>

        {/* Right Column - Test Current Action */}
        <Box sx={{ width: variant === 'dialog' ? '25%' : '40%', minWidth: 280 }}>{renderTestCurrentActionColumn()}</Box>
      </Box>

      {/* Confirm before disabling a task with downstream dependents */}
      <Modal
        open={disableConfirmOpen}
        handleClose={() => setDisableConfirmOpen(false)}
        width='xs'
        title='Disable this task?'
        actionButtons={
          <Box sx={{ display: 'flex', justifyContent: 'flex-end', gap: ds.space[2], p: ds.space[4] }}>
            <Button id='action-sidebar-disable-cancel-btn' tone='secondary' size='sm' onClick={() => setDisableConfirmOpen(false)}>
              Cancel
            </Button>
            <Button
              id='action-sidebar-disable-confirm-btn'
              tone='primary'
              size='sm'
              onClick={() => {
                setDisableConfirmOpen(false);
                onToggleDisable?.(true);
              }}
            >
              Disable
            </Button>
          </Box>
        }
      >
        <Box sx={{ p: 'var(--ds-space-4) 0' }}>
          <Typography sx={{ fontSize: 'var(--ds-text-body)', color: ds.gray[700] }}>
            {directDependentsCount === 1
              ? '1 task currently depends on this one. Disabling will reroute the workflow to skip this task — its predecessors will connect directly to its successor.'
              : `${directDependentsCount} tasks currently depend on this one. Disabling will reroute the workflow to skip this task — its predecessors will connect directly to its successors.`}
          </Typography>
        </Box>
      </Modal>
    </>
  );

  if (variant === 'inline') {
    return (
      <Box
        sx={{
          height: '100%',
          display: 'flex',
          flexDirection: 'column',
          overflow: 'hidden',
          backgroundColor: 'white',
          border: '1px solid var(--ds-brand-150)',
          borderRadius: 'var(--ds-radius-lg)',
        }}
      >
        {panelContent}
      </Box>
    );
  }

  return (
    <Dialog
      open={open}
      onClose={requestClose}
      fullWidth
      maxWidth={false}
      PaperProps={{
        sx: {
          width: '95vw',
          height: '90vh',
          maxWidth: '1600px',
          maxHeight: '900px',
          borderRadius: 'var(--ds-radius-lg)',
          border: '1px solid var(--ds-brand-150)',
          overflow: 'hidden',
          boxShadow: '0 25px 50px -12px rgba(0, 0, 0, 0.25)',
        },
      }}
    >
      {panelContent}
    </Dialog>
  );
};

export default ActionDetailsSidebar;
