import React, { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { Box, Typography } from '@mui/material';
import { Button } from '@ui/Button';
import { CodeBlock } from '@ui/CodeBlock';
import { Link } from '@ui/Link';
import { Callout } from '@ui/Callout';
import CheckIcon from '@mui/icons-material/Check';
import { FormCard, FormField } from '@shared/forms/FormComponents';
import type { Node } from 'reactflow';
import { ds } from 'src/utils/colors';
import CloseIcon from '@mui/icons-material/Close';
import k8sApi from '@api1/kubernetes';
import apiKubernetes1 from '@api1/kubernetes1';
import apiIntegrations from '@api1/integrations';
import recommendationApi from '@api1/recommendation';
import { formatRuleName } from '@components/optimise-new/utils';
import { buildHeaderAuthValue, buildWebhookBaseUrl, buildWebhookCurlExample, buildWebhookUrl } from '@lib/webhookUrl';
import {
  STRUCTURED_FILTER_FIELDS,
  buildFilterExpression,
  parseFilterExpression,
  mergeLegacyEventType,
  migrateLegacyAccountFilter,
  structuredCoversFilter,
  type FilterValues,
} from '../utils/eventFilter';
import { EVENT_ACCOUNT_TEMPLATE, listenAccountPickerOptions, triggerListenAccounts } from '../utils/listenAccounts';
import { isOptimizationCategoryAllowedFor, optimizationCategoryOptionsFor } from '../utils/optimizationCategories';
import {
  type AccountFilterValues,
  type FilterValuesByAccount,
  type ScopeAccount,
  accountsSilencedByFilter,
  eventTypeLabel,
  mergeFilterOptions,
  namespaceFieldCopy,
  silencedAccountsMessage,
} from '../utils/eventFilterOptions';
import { useAccountOptions } from '../hooks/useAccountOptions';
import { DEFAULT_LIFECYCLE_PHASE, buildTriggerMock, eventAccountOverrides } from '../utils/triggerPayloadMock';
import { useFilterLiveValidation } from '../hooks/useFilterLiveValidation';
import { sameProviderAccountIds } from '../utils/optimizationRules';
import { useLatestRequest } from '@components/vm/common';
import TriggerSimulatorPanel from './TriggerSimulatorPanel';
import { DOCS_BASE_URL, docsUrl } from '@lib/externalUrls';
import { validateCron } from '@utils/cron';
import ScheduleBuilder from './ScheduleBuilder';
import CloudProviderIcon from '@shared/icons/CloudIcon';

const renderAccountGroupIcon = (provider: string) => <CloudProviderIcon cloud_provider={provider} width='14px' height='14px' />;

interface IntegrationConfigValue {
  name: string;
  value: string;
}

interface Integration {
  id: string;
  name: string;
  integration_config_values: IntegrationConfigValue[];
}

interface WebhookIntegrationInfo {
  token: string;
  integrationName: string;
}

interface TriggerConfigSidebarProps {
  open: boolean;
  selectedNode: Node | null;
  onClose: () => void;
  onSave: (nodeId: string, triggerConfig: { type: string; params: any }) => void;
  accountId?: string;
  workflowData: any;
  // Called when the user attempts to close the sidebar with unsaved edits. Parent
  // is expected to render a sibling Keep/Discard confirmation dialog and may pass
  // the in-flight `pendingConfig` back via the `pendingConfig` prop if the user cancels.
  onRequestCloseWithUnsaved?: (pendingConfig: { type: string; params: any }) => void;
  // In-flight trigger config to re-seed when the parent reopens the sidebar
  // after the user clicked Cancel on the close-confirmation dialog. Consumed once on
  // open and then cleared by parent.
  pendingConfig?: { type: string; params: any } | null;
  onPendingConfigConsumed?: () => void;
  // Runs the automation as a dry run against a payload the user assembled in the
  // trigger simulator. Omitted when the host has no run surface.
  onSimulateRun?: (inputs: Record<string, any>) => void;
}

// Params as an event trigger saves them. Listening to only the workflow's own account is the
// default, so `accounts` is left out then. The UI doesn't edit `on`, so a saved phase is kept.
const buildEventParams = (
  filter: string,
  accounts: string[],
  ownAccountId: string,
  on?: string
): { filter: string; accounts?: string[]; on?: string } => {
  const isDefault = accounts.length === 0 || (accounts.length === 1 && accounts[0] === ownAccountId);
  return { ...(on ? { on } : {}), filter, ...(isDefault ? {} : { accounts }) };
};

const WORKFLOW_WEBHOOK_INTEGRATIONS_URL = '/accounts/account-form?cloudProvider=workflow_webhook';

const PRIORITY_OPTIONS = [
  { label: 'HIGH', value: 'HIGH' },
  { label: 'MEDIUM', value: 'MEDIUM' },
  { label: 'LOW', value: 'LOW' },
  { label: 'INFO', value: 'INFO' },
  { label: 'DEBUG', value: 'DEBUG' },
];

const EVENT_FILTER_EXAMPLE = '{{ event.event_type == "KubePodCrashLooping" and event.cluster == "prod-us-east-1" }}';

const EVENT_PAYLOAD_DOCS_URL = docsUrl('/docs/features/workflow-builder/triggers/#event-payload-schema');
const DOCS_HOSTNAME = (() => {
  try {
    return new URL(DOCS_BASE_URL).hostname;
  } catch {
    return 'docs';
  }
})();

const validateEventFilter = (filter: string, setError: (msg: string) => void): boolean => {
  if (!filter.trim()) {
    setError('');
    return true;
  }

  if (filter.includes('{{') && filter.includes('}}')) {
    const openBraces = (filter.match(/\{\{/g) || []).length;
    const closeBraces = (filter.match(/\}\}/g) || []).length;

    if (openBraces !== closeBraces) {
      setError('Filter expression has unmatched template braces {{ }}');
      return false;
    }
  } else if (filter.trim().length > 0) {
    setError('Filter expression should use template syntax like {{ event.property == "value" }}');
    return false;
  }

  setError('');
  return true;
};

const validateCatchupWindow = (window: string, setError: (msg: string) => void): boolean => {
  if (!window.trim()) {
    setError('');
    return true;
  }

  const durationRegex = /^\d+[smhd]$/;
  if (!durationRegex.test(window.trim())) {
    setError('Duration must be in Go format (e.g., "10m", "1h", "24h")');
    return false;
  }

  setError('');
  return true;
};

const validateIntegrationName = (name: string, setError: (msg: string) => void): boolean => {
  if (!name.trim()) {
    setError('Integration name is required for webhook triggers');
    return false;
  }

  setError('');
  return true;
};

// Accounts whose filter values load at once.
const FILTER_VALUES_CONCURRENCY = 4;

const filterValuesToOptions = (filters: any[], filterType: string): { label: string; value: string }[] => {
  const result = filters.find((f: any) => f.filter_type === filterType);
  const values = result?.values || [];
  return values.map((item: any) => ({ label: item.value, value: item.value }));
};

const validateManualInputs = (inputs: string, setError: (msg: string) => void): boolean => {
  if (!inputs.trim()) {
    setError('');
    return true;
  }

  try {
    const parsed = JSON.parse(inputs);
    if (typeof parsed !== 'object' || Array.isArray(parsed)) {
      setError('Inputs must be a valid JSON object');
      return false;
    }
    setError('');
    return true;
  } catch (_error) {
    console.error(_error);
    setError('Invalid JSON format. Please provide a valid JSON object.');
    return false;
  }
};

const TriggerConfigSidebar: React.FC<TriggerConfigSidebarProps> = ({
  open,
  selectedNode,
  onClose,
  onSave,
  accountId,
  workflowData,
  onRequestCloseWithUnsaved,
  pendingConfig,
  onPendingConfigConsumed,
  onSimulateRun,
}) => {
  const [cronExpression, setCronExpression] = useState('');
  const [cronError, setCronError] = useState('');
  const [overlapPolicy, setOverlapPolicy] = useState('Skip');
  const [overlapPolicyError, setOverlapPolicyError] = useState('');
  const [catchupWindow, setCatchupWindow] = useState('60s');
  const [catchupWindowError, setCatchupWindowError] = useState('');
  const [integrationName, setIntegrationName] = useState('');
  const [integrationNameError, setIntegrationNameError] = useState('');
  const [eventFilter, setEventFilter] = useState('');
  const [eventFilterError, setEventFilterError] = useState('');
  // Event type, namespace/service and source values seen per listened account, merged for the pickers.
  const [filterValuesByAccount, setFilterValuesByAccount] = useState<FilterValuesByAccount>({});
  const [isLoadingEventTypes, setIsLoadingEventTypes] = useState(false);
  const [filterEventType, setFilterEventType] = useState<string[]>([]);
  const [filterNamespace, setFilterNamespace] = useState<string[]>([]);
  const [filterSource, setFilterSource] = useState<string[]>([]);
  const [filterPriority, setFilterPriority] = useState<string[]>([]);
  // Accounts the event trigger listens to, as saved: empty means the workflow's own account.
  const [listenAccounts, setListenAccounts] = useState<string[]>([]);
  const [isAdvancedFilter, setIsAdvancedFilter] = useState(false);
  // Set when the user asks for the pickers but the expression is more than they can show.
  const [confirmClearExpression, setConfirmClearExpression] = useState(false);
  const [manualInputs, setManualInputs] = useState<string>('');
  const [manualInputsError, setManualInputsError] = useState('');
  const [webhookIntegrationInfo, setWebhookIntegrationInfo] = useState<WebhookIntegrationInfo | null>(null);
  const [isLoadingWebhookInfo, setIsLoadingWebhookInfo] = useState(false);
  const [webhookIntegrationOptions, setWebhookIntegrationOptions] = useState<{ label: string; value: string }[]>([]);
  const [isLoadingWebhookOptions, setIsLoadingWebhookOptions] = useState(false);
  const [webhookTokenByName, setWebhookTokenByName] = useState<Record<string, string>>({});
  const [webhookFilter, setWebhookFilter] = useState('');
  const [webhookFilterError, setWebhookFilterError] = useState('');

  // Optimization trigger state
  const [optimizationCategories, setOptimizationCategories] = useState<string[]>([]);
  const [optimizationRuleNames, setOptimizationRuleNames] = useState<string[]>([]);
  const [optimizationClusters, setOptimizationClusters] = useState<string[]>([]);
  // Distinct (category, rule_name) pairs sourced from the tenant's actual optimization
  // recommendations, so the Rule Name dropdown always matches what Optimize Recommendations shows.
  const [optimizationRulePairs, setOptimizationRulePairs] = useState<{ category: string; rule_name: string }[]>([]);
  const [isLoadingOptimizationRules, setIsLoadingOptimizationRules] = useState(false);

  // Buffered trigger-config state. Edits go into `pendingTriggerConfig` instead
  // of straight to the parent; the header Save button flushes pending → parent and
  // refreshes `committedSnapshot`. Close-with-unsaved hands the in-flight buffer
  // up to the parent for the Keep/Discard confirmation modal.
  const [pendingTriggerConfig, setPendingTriggerConfig] = useState<{ type: string; params: any } | null>(null);
  const [committedSnapshot, setCommittedSnapshot] = useState<string>('');

  const commitTriggerConfig = useCallback((config: { type: string; params: any }) => {
    setPendingTriggerConfig(config);
  }, []);

  const triggerType = selectedNode?.data?.trigger?.type;
  const workflowId = workflowData?.id;

  const {
    options: accountOptions,
    isLoading: isLoadingAccounts,
    providerOf,
  } = useAccountOptions(open && (triggerType === 'event' || triggerType === 'optimization'));

  // Last-resort account fallback, read after mount rather than during render: the render pass
  // also runs on the server, where localStorage doesn't exist and a value read on the client
  // would produce a hydration mismatch. Storage can also throw when the browser blocks it.
  const [storedAccountId, setStoredAccountId] = useState('');
  useEffect(() => {
    try {
      setStoredAccountId(localStorage.getItem('selectedAccountId') || '');
    } catch (error) {
      console.error('Failed to read selectedAccountId from localStorage:', error);
    }
  }, []);

  // Use the passed accountId prop first, then fall back to other sources.
  const workflowAccountId = accountId || selectedNode?.data?.accountId || selectedNode?.data?.account_id || storedAccountId;
  // What the picker shows: with nothing saved the trigger listens to the workflow's own account.
  const shownListenAccounts = listenAccounts.length > 0 ? listenAccounts : workflowAccountId ? [workflowAccountId] : [];
  // Only accounts the user can access are offered. One already saved but out of reach stays
  // visible so it can be removed — the server refuses to save it.
  const listenAccountOptions = useMemo(
    () => listenAccountPickerOptions(accountOptions, shownListenAccounts, workflowAccountId, isLoadingAccounts),
    [accountOptions, shownListenAccounts.join(','), workflowAccountId, isLoadingAccounts]
  );
  // Filter options come from every listened account the user can reach. Without an account list
  // there is nothing to check reach against, so every listened account counts.
  const filterScopeAccounts: ScopeAccount[] = useMemo(() => {
    if (isLoadingAccounts) return [];
    const known = accountOptions.length > 0 ? shownListenAccounts.filter((id) => accountOptions.some((o) => o.value === id)) : shownListenAccounts;
    const ids = known.length > 0 ? known : workflowAccountId ? [workflowAccountId] : [];
    return ids.map((id) => ({ id, label: accountOptions.find((o) => o.value === id)?.label || id }));
  }, [shownListenAccounts.join(','), accountOptions, workflowAccountId, isLoadingAccounts]);
  const filterScopeKey = filterScopeAccounts.map((a) => a.id).join(',');
  const namespaceCopy = namespaceFieldCopy(filterScopeAccounts.map((a) => providerOf(a.id) || ''));
  const mergedFilterOptions = useMemo(
    () => ({
      event_type: mergeFilterOptions('event_type', filterScopeAccounts, filterValuesByAccount, filterEventType, eventTypeLabel),
      namespace: mergeFilterOptions('namespace', filterScopeAccounts, filterValuesByAccount, filterNamespace),
      source: mergeFilterOptions('source', filterScopeAccounts, filterValuesByAccount, filterSource),
    }),
    [filterScopeAccounts, filterValuesByAccount, filterEventType, filterNamespace, filterSource]
  );
  // The filter applies to every listened account, so a pick no event of an account carries
  // quietly stops that account from triggering anything.
  const silencedAccounts =
    filterScopeAccounts.length > 1
      ? accountsSilencedByFilter(
          { event_type: filterEventType, namespace: filterNamespace, source: filterSource },
          filterScopeAccounts,
          filterValuesByAccount
        )
      : [];

  // Lifecycle phase this event trigger fires at. The builder doesn't set params.on
  // yet, so UI-built triggers are all event.created; YAML-authored ones may declare
  // another phase, and the simulated payload has to match whichever it is.
  const lifecyclePhase: string = selectedNode?.data?.trigger?.params?.on || DEFAULT_LIFECYCLE_PHASE;

  // A sample event from a listened account at this phase, so the live check reaches the filter
  // instead of stopping at the account or phase gate. Memoized: the mock stamps fresh timestamps.
  const filterSampleAccount = shownListenAccounts[0] || '';
  const filterSamplePayload = useMemo(
    () => buildTriggerMock('event', lifecyclePhase, eventAccountOverrides(filterSampleAccount, accountOptions)),
    [lifecyclePhase, filterSampleAccount, accountOptions]
  );
  const { error: liveFilterError } = useFilterLiveValidation({
    enabled: open && triggerType === 'event' && isAdvancedFilter,
    filter: eventFilter,
    accountId,
    triggerType: 'event',
    params: { on: lifecyclePhase, accounts: listenAccounts },
    samplePayload: filterSamplePayload,
  });

  const filterStateMap: Record<string, { value: string[]; setter: (v: string[]) => void }> = {
    event_type: { value: filterEventType, setter: setFilterEventType },
    namespace: { value: filterNamespace, setter: setFilterNamespace },
    source: { value: filterSource, setter: setFilterSource },
    priority: { value: filterPriority, setter: setFilterPriority },
  };

  const getFilterValues = (): FilterValues => {
    const values: FilterValues = {};
    for (const field of STRUCTURED_FILTER_FIELDS) {
      values[field.filterType] = filterStateMap[field.filterType].value;
    }
    return values;
  };

  const lastLoadedNodeIdRef = useRef<string | null>(null);

  const buildWorkflowInputDefaults = (): Record<string, any> => {
    const inputs = workflowData?.definition?.inputs;
    if (!Array.isArray(inputs)) return {};
    return inputs.reduce((acc: Record<string, any>, input: any) => {
      acc[input.id] = input.default;
      return acc;
    }, {});
  };

  useEffect(() => {
    // Adopt external selectedNode / workflowData updates into UI state only when
    // the form is clean. If the user has unsaved edits, parent prop churn (e.g.
    // an unrelated setNodes update that produced a new selectedNode reference)
    // should not clobber the in-flight buffer. Matches ActionDetailsSidebar.
    //
    // EXCEPTION: when the user clicks a different node in the canvas, the
    // selectedNode id itself changes. Honoring the dirty-gate there would leave
    // UI state from the previous node displayed against the new selectedNode,
    // and a subsequent Save would write the old buffer onto the new node. So
    // when the node id changes we always re-seed and discard the prior buffer.
    const nodeId = selectedNode?.id ?? null;
    const nodeIdChanged = nodeId !== lastLoadedNodeIdRef.current;
    const currentPendingStr = pendingTriggerConfig ? JSON.stringify(pendingTriggerConfig) : '';
    if (!nodeIdChanged && currentPendingStr && currentPendingStr !== committedSnapshot) {
      return;
    }
    // Our own Save coming back on the node: the form already shows it, so don't reset mode or errors.
    const incoming = JSON.stringify({ type: triggerType || '', params: { ...(selectedNode?.data?.trigger?.params || {}) } });
    if (!nodeIdChanged && incoming === committedSnapshot) {
      return;
    }
    lastLoadedNodeIdRef.current = nodeId;

    const params = selectedNode?.data?.trigger?.params || {};

    // Schedule trigger fields
    setCronExpression(params.cron || '');
    setOverlapPolicy(params.overlap_policy || 'Skip');
    setCatchupWindow(params.catchup_window || '60s');

    // Webhook trigger fields
    setIntegrationName(params.integration_name || '');
    // params.filter is shared with the event trigger; the webhook UI only
    // renders when triggerType === 'webhook' so the state can't bleed.
    setWebhookFilter(triggerType === 'webhook' ? params.filter || '' : '');

    // Event trigger fields — fold legacy params.event_type into the filter expression so it
    // surfaces inside the structured-filter UI alongside namespace/source/priority, and move
    // a legacy account clause out of the filter into the listened accounts.
    const savedListenAccounts = triggerListenAccounts({ type: 'event', params });
    const legacyAccounts = migrateLegacyAccountFilter(
      mergeLegacyEventType(params.event_type, params.filter || ''),
      savedListenAccounts,
      workflowAccountId
    );
    const mergedFilter = legacyAccounts.filter;
    setEventFilter(mergedFilter);
    setListenAccounts(legacyAccounts.accounts);

    // Parse existing filter expression into structured fields
    const parsed = parseFilterExpression(mergedFilter);
    setFilterEventType(parsed.event_type || []);
    setFilterNamespace(parsed.namespace || []);
    setFilterSource(parsed.source || []);
    setFilterPriority(parsed.priority || []);

    // If the filter has content that can't be fully represented by structured dropdowns, use advanced mode
    setIsAdvancedFilter(!!mergedFilter.trim() && !structuredCoversFilter(mergedFilter, parsed));
    setConfirmClearExpression(false);

    // Optimization trigger fields
    setOptimizationCategories(Array.isArray(params.categories) ? params.categories : []);
    setOptimizationRuleNames(Array.isArray(params.rule_names) ? params.rule_names : []);
    setOptimizationClusters(Array.isArray(params.clusters) ? params.clusters : []);

    // Manual trigger fields — prefer saved params.inputs; fall back to workflow
    // input schema defaults so a fresh manual trigger gets a useful template.
    // typeof null === 'object' and arrays are objects too, so reject both
    // explicitly even though validateManualInputs blocks them on the way in.
    if (params.inputs && typeof params.inputs === 'object' && !Array.isArray(params.inputs)) {
      setManualInputs(JSON.stringify(params.inputs, null, 2));
    } else {
      setManualInputs(JSON.stringify(buildWorkflowInputDefaults(), null, 2));
    }

    // Clear all errors. Cron is the exception: a stored expression can be
    // invalid (workflows saved before cron was validated), so surface it now
    // rather than waiting for the user to touch the field.
    setCronError(triggerType === 'schedule' && params.cron ? validateCron(params.cron).error || '' : '');
    setOverlapPolicyError('');
    setCatchupWindowError('');
    setIntegrationNameError('');
    setWebhookFilterError('');
    setEventFilterError('');
    setManualInputsError('');

    // Seed buffered trigger-config snapshot from the node's current trigger so
    // dirty-detection compares user edits against the persisted state, not against
    // a stale baseline from the previously-selected node.
    const baseConfig: { type: string; params: any } = {
      type: triggerType || '',
      params: { ...(selectedNode?.data?.trigger?.params || {}) },
    };
    setCommittedSnapshot(JSON.stringify(baseConfig));
    // A migrated legacy filter is a real change to what gets saved, so it shows as unsaved.
    setPendingTriggerConfig(
      triggerType === 'event' && legacyAccounts.migrated
        ? { type: 'event', params: buildEventParams(mergedFilter, legacyAccounts.accounts, workflowAccountId, params.on) }
        : baseConfig
    );
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [selectedNode, workflowData]);

  // Re-seed the form with in-flight edits when the parent reopens the sidebar
  // after the user clicked Cancel on the close-confirmation dialog. Consumed once,
  // then parent clears it so subsequent renders do not overwrite live edits.
  useEffect(() => {
    if (open && pendingConfig) {
      setPendingTriggerConfig(pendingConfig);
      onPendingConfigConsumed?.();
    }
  }, [open, pendingConfig, onPendingConfigConsumed]);

  const isDirty = useMemo(() => {
    if (!pendingTriggerConfig) return false;
    return JSON.stringify(pendingTriggerConfig) !== committedSnapshot;
  }, [pendingTriggerConfig, committedSnapshot]);

  const handleSave = useCallback(() => {
    if (!selectedNode || !pendingTriggerConfig) return;
    // An invalid cron used to reach the API, which persisted the workflow and
    // only then failed registering the Temporal schedule (#34996). Stop it here
    // as well as server-side so the user gets the error inline.
    if (triggerType === 'schedule') {
      const { valid, error } = validateCron(cronExpression);
      if (!valid) {
        setCronError(error || 'Invalid cron expression');
        return;
      }
    }
    onSave(selectedNode.id, pendingTriggerConfig);
    setCommittedSnapshot(JSON.stringify(pendingTriggerConfig));
  }, [selectedNode, pendingTriggerConfig, onSave, triggerType, cronExpression]);

  const requestClose = useCallback(() => {
    if (!isDirty || !pendingTriggerConfig) {
      onClose();
      return;
    }
    // Don't call onClose() here — parent closes the sidebar without dropping the
    // selected node, so Cancel→reopen preserves the in-flight buffer.
    onRequestCloseWithUnsaved?.(pendingTriggerConfig);
  }, [isDirty, onClose, onRequestCloseWithUnsaved, pendingTriggerConfig]);

  // Values cached per account for the sidebar's lifetime, so adding an account fetches only that one.
  const fetchedFilterAccountsRef = useRef<Set<string>>(new Set());
  const pendingFilterFetchesRef = useRef(0);

  const fetchAccountFilterValues = async (id: string): Promise<AccountFilterValues | null> => {
    try {
      const [filterValues, eventRules]: any[] = await Promise.all([
        k8sApi.getEventFilterValues({ accountId: id, filterTypes: ['namespace', 'source'] }),
        apiKubernetes1.getAllEventRuleNames({ accountId: id }),
      ]);
      // getAllEventRuleNames returns [] on failure instead of throwing. A half-loaded account would
      // look like it has no event types, so it counts as not loaded.
      if (!eventRules?.data) throw new Error('event rule names unavailable');
      const filters = filterValues?.data?.filters || [];
      const rows = eventRules.data.event_rules || [];
      return {
        event_type: Array.from(new Set<string>(rows.map((r: any) => r?.alert).filter((a: any) => typeof a === 'string' && a))),
        namespace: filterValuesToOptions(filters, 'namespace').map((o) => o.value),
        source: filterValuesToOptions(filters, 'source').map((o) => o.value),
      };
    } catch (error) {
      console.error(`Failed to fetch event filter values for account ${id}:`, error);
      return null;
    }
  };

  const fetchEventFilterOptions = async () => {
    const missing = filterScopeAccounts.map((a) => a.id).filter((id) => id !== 'demo' && !fetchedFilterAccountsRef.current.has(id));
    if (missing.length === 0) return;
    missing.forEach((id) => fetchedFilterAccountsRef.current.add(id));
    pendingFilterFetchesRef.current += 1;
    setIsLoadingEventTypes(true);
    try {
      // A few accounts at a time, so "select all" on a large tenant doesn't fire every request at once.
      for (let i = 0; i < missing.length; i += FILTER_VALUES_CONCURRENCY) {
        const batch = missing.slice(i, i + FILTER_VALUES_CONCURRENCY);
        const results = await Promise.all(batch.map(fetchAccountFilterValues));
        setFilterValuesByAccount((prev) => {
          const next = { ...prev };
          batch.forEach((id, j) => {
            const values = results[j];
            if (values) next[id] = values;
            else fetchedFilterAccountsRef.current.delete(id);
          });
          return next;
        });
      }
    } finally {
      pendingFilterFetchesRef.current -= 1;
      if (pendingFilterFetchesRef.current === 0) setIsLoadingEventTypes(false);
    }
  };

  // Rules are offered per provider: with an account picked, only rules seen on accounts of
  // that provider (an AWS account is never offered GCP rules, a cluster only Kubernetes ones).
  const optimizationRuleAccountIds = useMemo(
    () => sameProviderAccountIds(optimizationClusters[0] || '', accountOptions),
    [optimizationClusters, accountOptions]
  );
  const optimizationRuleScopeKey = optimizationRuleAccountIds.join(',');
  const beginOptimizationRulesRequest = useLatestRequest();

  const fetchOptimizationRuleOptions = async (accountIds: string[]) => {
    // The scope changes while an earlier request is still in flight (the account list
    // resolves after the sidebar opens, or the user picks another account), so only the
    // latest response may land. Drop the previous scope's rules while this one loads.
    const isLatest = beginOptimizationRulesRequest();
    setIsLoadingOptimizationRules(true);
    setOptimizationRulePairs([]);
    try {
      const pairs = await recommendationApi.getDistinctOptimizationRules(accountIds);
      if (isLatest()) {
        setOptimizationRulePairs(pairs || []);
      }
    } catch (error) {
      console.error('Failed to fetch optimization rule options:', error);
    } finally {
      if (isLatest()) {
        setIsLoadingOptimizationRules(false);
      }
    }
  };

  useEffect(() => {
    if (open && triggerType === 'event') {
      fetchEventFilterOptions();
    }
    // filterScopeKey is in the deps so switching the Cluster picker re-scopes the
    // namespace/service and event-type lists to that account.
  }, [open, triggerType, filterScopeKey]);

  useEffect(() => {
    if (open && triggerType === 'optimization') {
      fetchOptimizationRuleOptions(optimizationRuleAccountIds);
    }
  }, [open, triggerType, optimizationRuleScopeKey]);

  const fetchWebhookIntegrationInfo = async () => {
    if (!workflowId) {
      setWebhookIntegrationInfo(null);
      return;
    }

    setIsLoadingWebhookInfo(true);
    try {
      const response: any = await apiIntegrations.getWebhookIntegrationByWorkflowId(workflowId);
      const integrations: Integration[] = response?.data?.data?.integrations || [];
      const matchingIntegration = integrations[0];

      if (matchingIntegration) {
        const token = matchingIntegration.integration_config_values?.find((v) => v.name === 'token')?.value || '';
        setWebhookIntegrationInfo({
          token,
          integrationName: matchingIntegration.name,
        });
      } else {
        setWebhookIntegrationInfo(null);
      }
    } catch (error) {
      console.error('Failed to fetch webhook integration info:', error);
      setWebhookIntegrationInfo(null);
    } finally {
      setIsLoadingWebhookInfo(false);
    }
  };

  useEffect(() => {
    if (open && triggerType === 'webhook' && workflowId) {
      fetchWebhookIntegrationInfo();
    }
  }, [open, triggerType, workflowId]);

  // Surface the webhook URL as soon as the user picks an integration from the
  // dropdown, not just for already-bound integrations on edit.
  useEffect(() => {
    if (triggerType !== 'webhook') return;
    if (!integrationName) {
      setWebhookIntegrationInfo(null);
      return;
    }
    const token = webhookTokenByName[integrationName];
    if (token) {
      setWebhookIntegrationInfo({ token, integrationName });
    }
  }, [integrationName, webhookTokenByName, triggerType]);

  const fetchWebhookIntegrationOptions = async () => {
    setIsLoadingWebhookOptions(true);
    try {
      const currentAccountId =
        accountId ||
        selectedNode?.data?.accountId ||
        selectedNode?.data?.account_id ||
        (typeof window !== 'undefined' ? localStorage.getItem('selectedAccountId') : null);
      // Server-side cloud_account_id pushdown — integrations_list now
      // restricts to integrations wired to this account via the
      // integrations_cloud_accounts join table. Skipped in demo mode.
      const scopedAccountId = currentAccountId && currentAccountId !== 'demo' ? currentAccountId : undefined;
      const response: any = await apiIntegrations.listIntegrations({
        type: 'workflow_webhook',
        status: 'enabled',
        limit: 100,
        offset: 0,
        cloudAccountId: scopedAccountId,
      });
      const rows = response?.data?.data?.integrations_list?.rows || [];
      // Cache token-by-name so the dropdown can render the webhook URL for
      // the currently selected integration in the trigger sidebar.
      const tokenMap: Record<string, string> = {};
      for (const row of rows) {
        const rawConfig = row?.integration_config_values;
        const configValues = Array.isArray(rawConfig) ? rawConfig : typeof rawConfig === 'string' ? JSON.parse(rawConfig || '[]') : [];
        const token = configValues.find((c: any) => c?.name === 'token')?.value || '';
        if (token) {
          tokenMap[row.name] = token;
        }
      }
      setWebhookTokenByName(tokenMap);
      const options = rows.map((row: any) => ({ label: row.name, value: row.name }));
      setWebhookIntegrationOptions(options);
    } catch (error) {
      console.error('Failed to fetch workflow_webhook integrations:', error);
      setWebhookIntegrationOptions([]);
    } finally {
      setIsLoadingWebhookOptions(false);
    }
  };

  useEffect(() => {
    if (open && triggerType === 'webhook') {
      fetchWebhookIntegrationOptions();
    }
  }, [open, triggerType, accountId]);

  // Rule Name options are derived from the tenant's real recommendation data (not a
  // hardcoded list that silently misses new rules like `unused_pvc`). When a category is
  // selected, scope the options to that category; otherwise show every distinct rule.
  // Memoized because this component re-renders on every keystroke of its text fields.
  const selectedOptimizationCategory = optimizationCategories[0] || '';
  const selectedOptimizationRule = optimizationRuleNames[0] || '';
  // The selected Cluster's provider decides which recommendation sources apply: a Kubernetes
  // account also sees Spot Instance, a cloud account doesn't. Unknown provider (nothing picked
  // or the account list hasn't loaded) keeps every option, matching the pre-filter behavior.
  const selectedOptimizationClusterProvider = providerOf(optimizationClusters[0]);
  const optimizationCategoryOptions = useMemo(
    () => optimizationCategoryOptionsFor(selectedOptimizationClusterProvider, selectedOptimizationCategory),
    [selectedOptimizationClusterProvider, selectedOptimizationCategory]
  );
  const optimizationRuleOptions = useMemo(() => {
    const seen = new Set<string>();
    const options = optimizationRulePairs
      .filter((pair) => !selectedOptimizationCategory || pair.category === selectedOptimizationCategory)
      .filter((pair) => {
        if (!pair.rule_name || seen.has(pair.rule_name)) {
          return false;
        }
        seen.add(pair.rule_name);
        return true;
      })
      .map((pair) => ({ label: formatRuleName(pair.rule_name), value: pair.rule_name }))
      .sort((a, b) => a.label.localeCompare(b.label));
    // Preserve an already-saved rule when editing a trigger, even if it isn't in the
    // freshly fetched/filtered set, so the select doesn't render blank.
    if (selectedOptimizationRule && !seen.has(selectedOptimizationRule)) {
      options.push({ label: formatRuleName(selectedOptimizationRule), value: selectedOptimizationRule });
    }
    return options;
  }, [optimizationRulePairs, selectedOptimizationCategory, selectedOptimizationRule]);

  if (!open || !selectedNode) {
    return null;
  }

  const renderWebhookInfoSection = () => {
    if (isLoadingWebhookInfo) {
      return (
        <Box sx={{ mt: 2, p: 2, textAlign: 'center' }}>
          <Typography sx={{ fontSize: 'var(--ds-text-small)', color: ds.gray[400] }}>Loading webhook information...</Typography>
        </Box>
      );
    }

    if (webhookIntegrationInfo?.token) {
      // Recommend the token in the Authorization header: senders and proxies log
      // the URL they post to, but not its headers. The URL with the token stays
      // for senders that can't set headers; the receiver accepts both.
      const { token } = webhookIntegrationInfo;
      const baseUrl = buildWebhookBaseUrl('workflow_webhook');
      return (
        <Box
          data-testid='webhook-trigger-setup'
          sx={{
            mt: 2,
            p: 2,
            backgroundColor: ds.blue[100],
            borderRadius: ds.radius.sm,
            border: `1px solid ${ds.gray[200]}`,
            display: 'flex',
            flexDirection: 'column',
            gap: ds.space[2],
          }}
        >
          <Typography
            sx={{
              fontSize: 'var(--ds-text-body)',
              fontWeight: 'var(--ds-font-weight-medium)',
              color: ds.gray[700],
            }}
          >
            Send a POST request to this URL, with the token in the Authorization header (recommended):
          </Typography>
          <CodeBlock title='URL' code={baseUrl} wrap data-testid='webhook-trigger-url' />
          <CodeBlock title='Authorization header value' code={buildHeaderAuthValue('header', token)} wrap data-testid='webhook-trigger-header' />
          <CodeBlock
            title='Example'
            language='bash'
            code={buildWebhookCurlExample(baseUrl, token, '{"action": "opened"}')}
            data-testid='webhook-trigger-curl'
          />
          <Typography sx={{ fontSize: 'var(--ds-text-small)', color: ds.gray[600] }}>
            If your sender can&apos;t set headers, use this URL instead. It carries the token, and senders and proxies often write URLs to their logs.
          </Typography>
          <CodeBlock title='URL with token' code={buildWebhookUrl('workflow_webhook', token)} wrap data-testid='webhook-trigger-token-url' />
          <Typography sx={{ fontSize: 'var(--ds-text-caption)', color: ds.gray[400] }}>
            Integration: <strong>{webhookIntegrationInfo.integrationName}</strong>
          </Typography>
        </Box>
      );
    }

    return null;
  };

  const renderEventInfoSection = () => {
    return (
      <Box
        data-testid='event-payload-helper'
        sx={{
          mt: 2,
          p: 2,
          backgroundColor: ds.blue[100],
          borderRadius: ds.radius.sm,
          border: `1px solid ${ds.gray[200]}`,
        }}
      >
        <Typography
          sx={{
            fontSize: 'var(--ds-text-body)',
            fontWeight: 'var(--ds-font-weight-medium)',
            color: ds.gray[700],
            mb: 1,
          }}
        >
          Event payload reference
        </Typography>
        <Typography
          sx={{
            fontSize: 'var(--ds-text-small)',
            color: ds.gray[400],
            lineHeight: 1.5,
            mb: 1,
          }}
        >
          The matched event is available as <strong>Inputs.event.*</strong> in your tasks and as <strong>event.*</strong> in filter expressions. A
          trigger needs at least one Event Type selected, or a filter expression. See the simulator below for the full payload.
        </Typography>
        <Typography
          sx={{
            fontSize: 'var(--ds-text-small)',
            color: ds.gray[400],
            lineHeight: 1.5,
            mb: 1,
          }}
        >
          Filter example:{' '}
          <Box component='span' sx={{ fontFamily: ds.font.mono, fontSize: 'var(--ds-text-caption)', wordBreak: 'break-all' }}>
            {EVENT_FILTER_EXAMPLE}
          </Box>
        </Typography>
        <Typography sx={{ fontSize: 'var(--ds-text-small)' }}>
          <a
            data-testid='event-payload-helper-docs-link'
            href={EVENT_PAYLOAD_DOCS_URL}
            target='_blank'
            rel='noopener noreferrer'
            style={{ textDecoration: 'none', color: ds.blue[500], fontWeight: 'var(--ds-font-weight-medium)' }}
          >
            Full schema → {DOCS_HOSTNAME}
          </a>
        </Typography>
      </Box>
    );
  };

  const updateScheduleTrigger = (updates: any) => {
    const triggerConfig = {
      type: triggerType,
      params: {
        ...(cronExpression?.trim() ? { cron: cronExpression.trim() } : {}),
        ...(overlapPolicy && overlapPolicy !== 'Skip' ? { overlap_policy: overlapPolicy } : {}),
        ...(catchupWindow && catchupWindow !== '60s' ? { catchup_window: catchupWindow } : {}),
        ...updates,
      },
    };
    commitTriggerConfig(triggerConfig);
  };

  const updateWebhookTrigger = (updates: any) => {
    const triggerConfig = {
      type: triggerType,
      params: {
        ...(integrationName?.trim() ? { integration_name: integrationName.trim() } : {}),
        ...(webhookFilter?.trim() ? { filter: webhookFilter.trim() } : {}),
        ...updates,
      },
    };
    commitTriggerConfig(triggerConfig);
  };

  const validateWebhookFilter = (filter: string): boolean => {
    if (!filter.trim()) {
      setWebhookFilterError('');
      return true;
    }
    if (filter.includes('{{') && filter.includes('}}')) {
      const openBraces = (filter.match(/\{\{/g) || []).length;
      const closeBraces = (filter.match(/\}\}/g) || []).length;
      if (openBraces !== closeBraces) {
        setWebhookFilterError('Filter expression has unmatched template braces {{ }}');
        return false;
      }
    } else {
      setWebhookFilterError('Filter expression should use template syntax like {{ webhook_payload.property == "value" }}');
      return false;
    }
    setWebhookFilterError('');
    return true;
  };

  const handleWebhookFilterChange = (value: string) => {
    const safeValue = value || '';
    setWebhookFilter(safeValue);
    if (webhookFilterError) {
      setWebhookFilterError('');
    }
    if (triggerType !== 'webhook') return;
    if (!validateWebhookFilter(safeValue)) return;
    const triggerConfig = {
      type: triggerType,
      params: {
        ...(integrationName?.trim() ? { integration_name: integrationName.trim() } : {}),
        ...(safeValue.trim() ? { filter: safeValue.trim() } : {}),
      },
    };
    commitTriggerConfig(triggerConfig);
  };

  const updateManualTrigger = (updates: any) => {
    const triggerConfig = {
      type: triggerType,
      params: {
        ...updates,
      },
    };
    commitTriggerConfig(triggerConfig);
  };

  const handleCronChange = (value: string) => {
    setCronExpression(value);
    const { valid, error } = validateCron(value);
    setCronError(valid ? '' : error || 'Invalid cron expression');
    if (triggerType === 'schedule') {
      updateScheduleTrigger({ cron: value.trim() });
    }
  };

  const AT_LEAST_ONE_FILTER_MSG = `Set at least one filter (event type, ${namespaceCopy.label.toLowerCase()}, source, priority, or advanced expression), or listen to another account`;

  const saveEventTrigger = (filter: string, accounts: string[] = listenAccounts): boolean => {
    const trimmedFilter = filter?.trim() || '';
    const params = buildEventParams(trimmedFilter, accounts, workflowAccountId, selectedNode?.data?.trigger?.params?.on);
    if (!trimmedFilter && !params.accounts) {
      setEventFilterError(AT_LEAST_ONE_FILTER_MSG);
      return false;
    }
    setEventFilterError('');
    commitTriggerConfig({ type: 'event', params });
    return true;
  };

  const handleListenAccountsChange = (picked: string[]) => {
    // Picking only the workflow's own account (or nothing) is the default, so nothing is saved.
    const next = picked.length === 1 && picked[0] === workflowAccountId ? [] : picked;
    setListenAccounts(next);
    if (triggerType !== 'event') return;
    // Picks are kept: one no account has seen shows as "not seen" rather than vanishing.
    // A half-typed advanced expression was never committed; don't commit it now either.
    if (validateEventFilter(eventFilter, setEventFilterError)) {
      saveEventTrigger(eventFilter, next);
    }
  };

  const handleEventFilterChange = (value: string) => {
    const safeValue = value || '';
    setEventFilter(safeValue);
    setEventFilterError('');
    setConfirmClearExpression(false);

    if (triggerType === 'event' && validateEventFilter(safeValue, setEventFilterError)) {
      saveEventTrigger(safeValue);
    }
  };

  // The pickers show exactly what gets saved: they load the expression when they can represent
  // it, and otherwise switching waits for the user to agree to clear it.
  const switchToStructuredFilter = () => {
    const parsed = parseFilterExpression(eventFilter);
    if (eventFilter.trim() && !structuredCoversFilter(eventFilter, parsed)) {
      setConfirmClearExpression(true);
      return;
    }
    for (const field of STRUCTURED_FILTER_FIELDS) {
      filterStateMap[field.filterType].setter(parsed[field.filterType] || []);
    }
    setIsAdvancedFilter(false);
  };

  const clearExpressionAndSwitch = () => {
    for (const field of STRUCTURED_FILTER_FIELDS) {
      filterStateMap[field.filterType].setter([]);
    }
    setEventFilter('');
    setConfirmClearExpression(false);
    setIsAdvancedFilter(false);
    // An empty filter is only valid with other accounts; commit it anyway so the buffer matches the screen.
    if (!saveEventTrigger('')) {
      commitTriggerConfig({
        type: 'event',
        params: buildEventParams('', listenAccounts, workflowAccountId, selectedNode?.data?.trigger?.params?.on),
      });
    }
  };

  const toggleFilterMode = () => (isAdvancedFilter ? switchToStructuredFilter() : setIsAdvancedFilter(true));

  const handleStructuredFilterChange = (filterType: string, value: string[]) => {
    filterStateMap[filterType].setter(value);

    const overrides: FilterValues = { [filterType]: value };
    const newFilter = buildFilterExpression(getFilterValues(), overrides);
    setEventFilter(newFilter);

    if (triggerType === 'event') {
      saveEventTrigger(newFilter);
    }
  };

  // Params as they are persisted on the trigger. Shared with the simulator, which
  // has to check the payload against exactly what will be saved.
  const buildOptimizationParams = (categories: string[], ruleNames: string[], clusters: string[]): Record<string, string[]> => {
    const params: Record<string, string[]> = {};
    if (categories.length > 0) {
      params.categories = categories;
    }
    if (ruleNames.length > 0) {
      params.rule_names = ruleNames;
    }
    if (clusters.length > 0) {
      params.clusters = clusters;
    }
    return params;
  };

  const updateOptimizationTrigger = (updates: Partial<{ categories: string[]; rule_names: string[]; clusters: string[] }>) => {
    const triggerConfig = {
      type: 'optimization',
      params: buildOptimizationParams(
        updates.categories ?? optimizationCategories,
        updates.rule_names ?? optimizationRuleNames,
        updates.clusters ?? optimizationClusters
      ),
    };
    commitTriggerConfig(triggerConfig);
  };

  const renderOptimizationConfig = () => (
    <FormCard
      title='Optimization Trigger Configuration'
      description='Pick at least one filter: Cluster, Category or Rule Name'
      icon={null}
      number={1}
      columns={1}
    >
      <FormField
        label='Cluster'
        description='Filter by cluster or cloud account'
        value={optimizationClusters[0] || ''}
        onChange={(e: React.ChangeEvent<HTMLInputElement>) => {
          const value = e.target.value || '';
          const newClusters = value ? [value] : [];
          setOptimizationClusters(newClusters);
          // Rule options follow the account's provider, so a rule picked for another
          // provider would save and never fire. Same-provider switches keep the rule.
          const newProvider = providerOf(value);
          const dropRule = !!newProvider && newProvider !== providerOf(optimizationClusters[0]);
          const selectedCategory = optimizationCategories[0] || '';
          const dropCategory = !isOptimizationCategoryAllowedFor(newProvider, selectedCategory);
          if (dropRule) {
            setOptimizationRuleNames([]);
          }
          if (dropCategory) {
            setOptimizationCategories([]);
          }
          updateOptimizationTrigger({
            clusters: newClusters,
            ...(dropCategory ? { categories: [] } : {}),
            ...(dropRule ? { rule_names: [] } : {}),
          });
        }}
        placeholder='Select cluster'
        required={false}
        error=''
        fieldType='select'
        options={accountOptions}
        grouped
        groupIcon={renderAccountGroupIcon}
        onSelect={() => {}}
        customRender={null}
        limitTags={0}
        minWidth='100%'
        maxRows={1}
        minRows={1}
        maxLength={200}
        isOptionsLoading={isLoadingAccounts}
      />

      <FormField
        label='Category'
        description='Filter by recommendation category'
        value={optimizationCategories[0] || ''}
        onChange={(e: React.ChangeEvent<HTMLInputElement>) => {
          const value = e.target.value || '';
          const newCategories = value ? [value] : [];
          setOptimizationCategories(newCategories);
          // Rule options are scoped to the selected category, so clear any stale rule
          // selection that no longer belongs to the newly chosen category.
          setOptimizationRuleNames([]);
          updateOptimizationTrigger({ categories: newCategories, rule_names: [] });
        }}
        placeholder='Select category'
        required={false}
        error=''
        fieldType='select'
        options={optimizationCategoryOptions}
        onSelect={() => {}}
        customRender={null}
        limitTags={0}
        minWidth='100%'
        maxRows={1}
        minRows={1}
        maxLength={200}
      />

      <FormField
        label='Rule Name'
        description='Filter by specific optimization rule'
        value={optimizationRuleNames[0] || ''}
        onChange={(e: React.ChangeEvent<HTMLInputElement>) => {
          const value = e.target.value || '';
          const newRuleNames = value ? [value] : [];
          setOptimizationRuleNames(newRuleNames);
          updateOptimizationTrigger({ rule_names: newRuleNames });
        }}
        placeholder='Select rule name'
        required={false}
        error=''
        fieldType='select'
        options={optimizationRuleOptions}
        onSelect={() => {}}
        customRender={null}
        limitTags={0}
        minWidth='100%'
        maxRows={1}
        minRows={1}
        maxLength={200}
        isOptionsLoading={isLoadingOptimizationRules}
      />

      <Box
        sx={{
          mt: 2,
          p: 2,
          backgroundColor: ds.blue[100],
          borderRadius: ds.radius.sm,
          border: `1px solid ${ds.gray[200]}`,
        }}
      >
        <Typography
          sx={{
            fontSize: 'var(--ds-text-body)',
            fontWeight: 'var(--ds-font-weight-medium)',
            color: ds.gray[700],
            mb: 1,
          }}
        >
          How it works:
        </Typography>
        <Typography
          sx={{
            fontSize: 'var(--ds-text-small)',
            color: ds.gray[400],
            lineHeight: 1.5,
          }}
          component='div'
        >
          • This workflow triggers when a new optimization recommendation is created
          <br />• Use the filters above to narrow which recommendations trigger this workflow
          <br />• The recommendation data is available in the workflow as <CodeBlock inline code='event' />
        </Typography>
      </Box>

      <TriggerSimulatorPanel
        // Remount per trigger node so an edited payload doesn't follow the user
        // to a different trigger.
        key={selectedNode?.id}
        triggerType='optimization'
        optimizationOverrides={{
          category: optimizationCategories[0],
          rule_name: optimizationRuleNames[0],
          cloud_account_id: optimizationClusters[0],
        }}
        accountId={accountId}
        triggerParams={buildOptimizationParams(optimizationCategories, optimizationRuleNames, optimizationClusters)}
        onSimulateRun={onSimulateRun}
      />
    </FormCard>
  );

  const handleManualInputsChange = (value: string) => {
    setManualInputs(value);
    setManualInputsError('');

    if (triggerType === 'manual' && validateManualInputs(value, setManualInputsError)) {
      try {
        const inputsObject = value.trim() ? JSON.parse(value) : {};
        updateManualTrigger({ inputs: inputsObject });
      } catch (_error) {
        console.error(_error);
        updateManualTrigger({ inputs: {} });
      }
    }
  };

  return (
    <Box
      sx={{
        position: 'absolute',
        top: ds.space[6],
        right: ds.space[4],
        width: '580px',
        height: 'calc(100vh - 110px)',
        backgroundColor: 'white',
        zIndex: 150,
        border: '3px solid var(--ds-purple-300)',
        borderRadius: 'var(--ds-radius-xl)',
        display: 'flex',
        flexDirection: 'column',
      }}
    >
      {/* Header */}
      <Box
        sx={{
          padding: 'var(--ds-space-4) var(--ds-space-4)',
          borderBottom: '1px solid var(--ds-brand-150)',
          borderTop: '1px solid var(--ds-brand-150)',
          borderRadius: 'var(--ds-radius-xl) var(--ds-radius-xl) 0 0',
          backgroundColor: ds.blue[100],
          display: 'flex',
          flexDirection: 'row',
          justifyContent: 'space-between',
          alignItems: 'center',
        }}
      >
        <Typography sx={{ fontSize: 'var(--ds-text-title)', fontWeight: 'var(--ds-font-weight-semibold)', color: ds.gray[700] }}>
          Trigger Configuration - {triggerType?.charAt(0).toUpperCase() + triggerType?.slice(1)}
        </Typography>
        <Box sx={{ display: 'flex', alignItems: 'center', gap: 1 }}>
          {isDirty && (
            <Button
              id='trigger-sidebar-save-btn'
              data-testid='trigger-sidebar-save-btn'
              tone='primary'
              size='sm'
              composition='text+icon'
              icon={<CheckIcon sx={{ fontSize: ds.text.title }} />}
              onClick={handleSave}
            >
              Save
            </Button>
          )}
          <Button
            id='wf-trigger-cfg-close-btn'
            composition='icon-only'
            tone='ghost'
            size='sm'
            aria-label='Close'
            icon={<CloseIcon sx={{ fontSize: 'var(--ds-text-title)', color: 'var(--ds-gray-600)' }} />}
            onClick={requestClose}
          />
        </Box>
      </Box>

      {/* Content */}
      <Box sx={{ flex: 1, overflowY: 'auto', padding: 'var(--ds-space-5)' }}>
        {triggerType === 'schedule' ? (
          <FormCard
            title='Schedule Configuration'
            description='Configure when this automation should run automatically'
            icon={null}
            number={1}
            columns={1}
          >
            <ScheduleBuilder value={cronExpression} onChange={handleCronChange} error={cronError} />

            <Box
              sx={{
                p: 0.5,
                backgroundColor: 'var(--ds-yellow-200)',
                borderRadius: ds.radius.sm,
                border: '1px solid var(--ds-amber-400)',
                display: 'flex',
                alignItems: 'flex-start',
                gap: 1,
              }}
            >
              <Typography
                sx={{
                  fontSize: 'var(--ds-text-caption)',
                  color: 'var(--ds-amber-700)',
                  lineHeight: 1.5,
                }}
              >
                <strong>Note:</strong> All scheduled times are calculated in UTC timezone. Please adjust your cron expression accordingly.
              </Typography>
            </Box>

            <FormField
              label='Overlap Policy'
              description='Behavior when a new schedule run is due while previous run is still active'
              value={overlapPolicy}
              onChange={(e: React.ChangeEvent<HTMLInputElement>) => {
                const value = e.target.value || 'Skip';
                setOverlapPolicy(value);
                if (triggerType === 'schedule') {
                  updateScheduleTrigger({ overlap_policy: value });
                }
              }}
              placeholder='Skip'
              required={false}
              error={overlapPolicyError}
              fieldType='select'
              options={[
                { label: 'Skip (Default)', value: 'Skip' },
                { label: 'Buffer One', value: 'BufferOne' },
                { label: 'Buffer All', value: 'BufferAll' },
                { label: 'Allow All', value: 'AllowAll' },
                { label: 'Cancel Other', value: 'CancelOther' },
                { label: 'Terminate Other', value: 'TerminateOther' },
              ]}
              onSelect={() => {}}
              customRender={null}
              limitTags={0}
              minWidth='50%'
              maxRows={1}
              minRows={1}
              maxLength={100}
            />

            <FormField
              label='Catchup Window'
              description='Duration to look back for missed schedule runs after outage (Go format)'
              value={catchupWindow}
              onChange={(e: React.ChangeEvent<HTMLInputElement>) => {
                const value = e.target.value || '60s';
                setCatchupWindow(value);
                if (validateCatchupWindow(value, setCatchupWindowError) && triggerType === 'schedule') {
                  updateScheduleTrigger({ catchup_window: value });
                }
              }}
              placeholder='60s'
              required={false}
              error={catchupWindowError}
              fieldType='textfield'
              maxRows={1}
              minRows={1}
              maxLength={50}
              onSelect={() => {}}
              customRender={null}
              limitTags={0}
              minWidth='50%'
            />
          </FormCard>
        ) : triggerType === 'webhook' ? (
          <FormCard title='Webhook Configuration' description='Configure webhook integration for this automation' icon={null} number={1} columns={1}>
            <FormField
              label='Webhook Integration'
              description='Pick an existing workflow webhook integration'
              value={integrationName}
              onChange={(e: any) => {
                const selected = e?.target?.value ?? '';
                setIntegrationName(selected);
                setIntegrationNameError('');
                if (selected && validateIntegrationName(selected, setIntegrationNameError)) {
                  updateWebhookTrigger({ integration_name: selected.trim() });
                }
              }}
              placeholder={isLoadingWebhookOptions ? 'Loading…' : 'Select a workflow webhook'}
              required={true}
              error={integrationNameError}
              fieldType='select'
              options={webhookIntegrationOptions}
              minWidth='50%'
              isOptionsLoading={isLoadingWebhookOptions}
            />

            {renderWebhookInfoSection()}

            <FormField
              label='Filter Expression (Optional)'
              description='Jinja2 expression evaluated against webhook_payload. Workflow runs only when the result is "true".'
              value={webhookFilter}
              onChange={(e: React.ChangeEvent<HTMLInputElement>) => handleWebhookFilterChange(e.target.value)}
              placeholder='{{ webhook_payload.action == "opened" }}'
              required={false}
              error={webhookFilterError}
              fieldType='textarea'
              maxRows={3}
              minRows={2}
              maxLength={500}
              onSelect={() => {}}
              customRender={null}
              limitTags={0}
              minWidth='50%'
            />

            <Box
              sx={{
                mt: 1,
                p: 1.5,
                backgroundColor: ds.blue[100],
                borderRadius: ds.radius.sm,
                border: `1px solid ${ds.gray[200]}`,
              }}
            >
              <Typography sx={{ fontSize: 'var(--ds-text-small)', color: ds.gray[400], lineHeight: 1.5, mb: ds.space[1] }}>
                In steps, read JSON fields with {'{{ Inputs.webhook_json.<field> }}'}. The raw body is {'{{ Inputs.webhook_payload }}'}.
              </Typography>
              <Typography sx={{ fontSize: 'var(--ds-text-small)', color: ds.gray[400], lineHeight: 1.5 }}>
                Need a new webhook? Create one in the{' '}
                <Link href={WORKFLOW_WEBHOOK_INTEGRATIONS_URL} openInNew>
                  Integrations tab → Workflow Webhook
                </Link>
              </Typography>
            </Box>
          </FormCard>
        ) : triggerType === 'event' ? (
          <FormCard
            title='Event Configuration'
            description='Configure which events should trigger this automation'
            icon={null}
            number={1}
            columns={1}
          >
            <FormField
              id='wf-trigger-cfg-listen-accounts'
              label='Listen to accounts'
              description='Events from these clusters and cloud accounts trigger this automation'
              value={shownListenAccounts}
              onChange={(e: React.ChangeEvent<HTMLInputElement>) => handleListenAccountsChange((e.target.value as unknown as string[]) || [])}
              placeholder='Select accounts'
              required={false}
              error=''
              fieldType='select'
              multiple
              options={listenAccountOptions}
              grouped
              groupIcon={renderAccountGroupIcon}
              onSelect={() => {}}
              customRender={null}
              limitTags={0}
              minWidth='100%'
              maxRows={1}
              minRows={1}
              maxLength={200}
              isOptionsLoading={isLoadingAccounts}
            />
            {shownListenAccounts.length > 1 && (
              <Callout
                tone='info'
                data-testid='wf-trigger-cfg-multi-account-hint'
                message={
                  <>
                    Events now come from several accounts. Every step that acts on infrastructure must name its target account — set its account to{' '}
                    <CodeBlock inline code={EVENT_ACCOUNT_TEMPLATE} /> to act on the account the event came from.
                  </>
                }
              />
            )}

            {!isAdvancedFilter ? (
              <>
                {/* minWidth 0 lets a long picked value truncate instead of widening its column; narrow
                    sidebars drop to one column. */}
                <Box
                  sx={{
                    display: 'grid',
                    gridTemplateColumns: 'repeat(auto-fit, minmax(min(100%, 240px), 1fr))',
                    gap: 'var(--ds-space-4)',
                    '& > *': { minWidth: 0 },
                  }}
                >
                  <FormField
                    label='Event Type'
                    description='Alert name from the event rules catalog. Cloud alarms are listed per resource; picking one matches only that resource'
                    value={filterEventType}
                    onChange={(e: React.ChangeEvent<HTMLInputElement>) =>
                      handleStructuredFilterChange('event_type', (e.target.value as unknown as string[]) || [])
                    }
                    multiple
                    placeholder='Select event type'
                    required={false}
                    error={eventFilterError}
                    fieldType='select'
                    options={mergedFilterOptions.event_type}
                    onSelect={() => {}}
                    customRender={null}
                    limitTags={0}
                    minWidth='100%'
                    maxRows={1}
                    minRows={1}
                    maxLength={200}
                    isOptionsLoading={isLoadingEventTypes}
                  />

                  <FormField
                    label={namespaceCopy.label}
                    description={namespaceCopy.description}
                    value={filterNamespace}
                    onChange={(e: React.ChangeEvent<HTMLInputElement>) =>
                      handleStructuredFilterChange('namespace', (e.target.value as unknown as string[]) || [])
                    }
                    multiple
                    placeholder={`Select ${namespaceCopy.label.toLowerCase()}`}
                    required={false}
                    error=''
                    fieldType='select'
                    options={mergedFilterOptions.namespace}
                    onSelect={() => {}}
                    customRender={null}
                    limitTags={0}
                    minWidth='100%'
                    maxRows={1}
                    minRows={1}
                    maxLength={200}
                    isOptionsLoading={isLoadingEventTypes}
                  />

                  <FormField
                    label='Source'
                    description='Event source system'
                    value={filterSource}
                    onChange={(e: React.ChangeEvent<HTMLInputElement>) =>
                      handleStructuredFilterChange('source', (e.target.value as unknown as string[]) || [])
                    }
                    multiple
                    placeholder='Select source'
                    required={false}
                    error=''
                    fieldType='select'
                    options={mergedFilterOptions.source}
                    onSelect={() => {}}
                    customRender={null}
                    limitTags={0}
                    minWidth='100%'
                    maxRows={1}
                    minRows={1}
                    maxLength={200}
                    isOptionsLoading={isLoadingEventTypes}
                  />

                  <FormField
                    label='Priority'
                    description='Severity level'
                    value={filterPriority}
                    onChange={(e: React.ChangeEvent<HTMLInputElement>) =>
                      handleStructuredFilterChange('priority', (e.target.value as unknown as string[]) || [])
                    }
                    multiple
                    placeholder='Select priority'
                    required={false}
                    error=''
                    fieldType='select'
                    options={PRIORITY_OPTIONS}
                    onSelect={() => {}}
                    customRender={null}
                    limitTags={0}
                    minWidth='100%'
                    maxRows={1}
                    minRows={1}
                    maxLength={200}
                  />
                </Box>

                {silencedAccounts.length > 0 && (
                  <Callout
                    tone='warning'
                    data-testid='wf-trigger-cfg-silenced-accounts'
                    message={silencedAccountsMessage(silencedAccounts, filterScopeAccounts.length, (type) =>
                      type === 'namespace' ? namespaceCopy.label : type === 'event_type' ? 'Event Type' : 'Source'
                    )}
                  />
                )}
              </>
            ) : (
              <FormField
                label='Filter Expression'
                description='Use template syntax to filter events (e.g., {{ event.source == "integration-test" }})'
                value={eventFilter}
                onChange={(e: React.ChangeEvent<HTMLInputElement>) => handleEventFilterChange(e.target.value)}
                placeholder='{{ event.source == "my-source" }}'
                required={false}
                error={eventFilterError || (liveFilterError ? `This expression can't be evaluated: ${liveFilterError}` : '')}
                fieldType='textarea'
                maxRows={3}
                minRows={2}
                maxLength={500}
                onSelect={() => {}}
                customRender={null}
                limitTags={0}
                minWidth='50%'
              />
            )}

            {isAdvancedFilter && confirmClearExpression && (
              <Callout
                tone='warning'
                data-testid='wf-trigger-cfg-clear-expression-confirm'
                message='The simple filters can’t show this expression. Switching clears it.'
                action={{ label: 'Clear expression and switch', onClick: clearExpressionAndSwitch, id: 'wf-trigger-cfg-clear-expression-btn' }}
              />
            )}

            <Typography
              id='wf-trigger-cfg-filter-mode-toggle-btn'
              role='button'
              tabIndex={0}
              onClick={toggleFilterMode}
              onKeyDown={(e) => {
                if (e.key === 'Enter' || e.key === ' ') {
                  e.preventDefault();
                  toggleFilterMode();
                }
              }}
              sx={{
                fontSize: 'var(--ds-text-small)',
                color: ds.blue[500],
                cursor: 'pointer',
                mt: 1,
                '&:hover': { textDecoration: 'underline' },
              }}
            >
              {isAdvancedFilter ? 'Switch to structured filters' : 'Switch to advanced filter expression'}
            </Typography>

            {renderEventInfoSection()}

            <TriggerSimulatorPanel
              // Remount per trigger node so an edited payload doesn't follow the
              // user to a different trigger.
              key={selectedNode?.id}
              triggerType='event'
              lifecyclePhase={lifecyclePhase}
              // Only structured values are trustworthy — parseFilterExpression recovers
              // simple equality clauses only, so in advanced mode they can contradict
              // what the user wrote. The match verdict covers that case instead.
              // The sample comes from a listened account, so by default it passes the account gate.
              eventOverrides={
                isAdvancedFilter
                  ? eventAccountOverrides(shownListenAccounts[0] || '', accountOptions)
                  : {
                      event_type: filterEventType[0],
                      ...eventAccountOverrides(shownListenAccounts[0] || '', accountOptions),
                      subject_namespace: filterNamespace[0],
                      source: filterSource[0],
                      priority: filterPriority[0],
                    }
              }
              accountId={accountId}
              triggerParams={{
                filter: eventFilter,
                on: lifecyclePhase,
                event_type: selectedNode?.data?.trigger?.params?.event_type,
                // The server gates on the accounts the trigger listens to, so the check must see them.
                accounts: listenAccounts,
              }}
              onSimulateRun={onSimulateRun}
            />
          </FormCard>
        ) : triggerType === 'optimization' ? (
          renderOptimizationConfig()
        ) : triggerType === 'manual' ? (
          <FormCard
            title='Manual Trigger Configuration'
            description='Configure inputs that will be provided when manually triggering this automation'
            icon={null}
            number={1}
            columns={1}
          >
            <FormField
              label='Input Parameters (JSON)'
              description='JSON object containing parameters to pass when triggering the automation manually'
              value={manualInputs}
              onChange={(e: React.ChangeEvent<HTMLInputElement>) => handleManualInputsChange(e.target.value)}
              placeholder='{"param1": "value1", "param2": 42}'
              required={false}
              error={manualInputsError}
              fieldType='textarea'
              maxRows={8}
              minRows={3}
              maxLength={2000}
              onSelect={() => {}}
              customRender={null}
              limitTags={0}
              minWidth='50%'
            />

            <Box
              sx={{
                mt: 2,
                p: 2,
                backgroundColor: ds.blue[100],
                borderRadius: ds.radius.sm,
                border: `1px solid ${ds.gray[200]}`,
              }}
            >
              <Typography
                sx={{
                  fontSize: 'var(--ds-text-body)',
                  fontWeight: 'var(--ds-font-weight-medium)',
                  color: ds.gray[700],
                  mb: 1,
                }}
              >
                Manual Trigger Configuration:
              </Typography>
              <Typography
                sx={{
                  fontSize: 'var(--ds-text-small)',
                  color: ds.gray[400],
                  lineHeight: 1.5,
                }}
                component='div'
              >
                • Define JSON inputs that will be passed to the workflow when triggered manually
                <br />• These inputs will be available to workflow tasks as variables
                <br />• Example: <CodeBlock inline code={`{"param": "value", "count": 10}`} />
                <br />• Leave empty <CodeBlock inline code='{}' /> for no inputs
              </Typography>
            </Box>
          </FormCard>
        ) : (
          <FormCard
            title={`${triggerType?.charAt(0).toUpperCase() + triggerType?.slice(1)} Trigger`}
            description='This trigger type does not require additional configuration'
            icon={null}
            number={1}
            columns={1}
          >
            <Typography
              sx={{
                fontSize: 'var(--ds-text-body-lg)',
                color: ds.gray[400],
                fontStyle: 'italic',
              }}
            >
              No additional parameters required for this trigger type.
            </Typography>
          </FormCard>
        )}
      </Box>
    </Box>
  );
};

export default TriggerConfigSidebar;
