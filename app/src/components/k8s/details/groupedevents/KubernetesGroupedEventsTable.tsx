import React, { useState, useEffect, useMemo, useCallback, useRef } from 'react';
import { useRouter } from 'next/router';
import SafeIcon from '@shared/icons/SafeIcon';
import CloudProviderIcon from '@shared/icons/CloudIcon';

// Components
import KubernetesTable from '@components/k8s/common/KubernetesTable';
import IncidentGroupDrilldown from '@components/events/IncidentGroupDrilldown';
import Datetime from '@shared/format/Datetime';
import SeverityIcon from '@ui/SeverityIcon';
import ListingLayout from '@ui/ListingLayout';
import FilterDropdown from '@ui/FilterDropdown';
import SearchInput from '@ui/SearchInput';
import CustomDateTimeRangePicker from '@shared/widgets/CustomDateTimeRangePicker';
import DownloadButton from '@shared/buttons/DownloadButton';
import { ds } from 'src/utils/colors';
import Text from '@shared/format/Text';
import Tooltip from '@ui/Tooltip';

// DS v2 / component-new
import NBStatusBadge from '@shared/widgets/NBStatusBadge';
import Chip from '@ui/Chip';
import TriageScore from '@shared/widgets/TriageScore';
import NotificationsPausedBadge from '@shared/widgets/NotificationsPausedBadge';
import TicketLink from '@shared/links/TicketLink';
import ThreeDotsMenu from '@ui/ThreeDotsMenu';
import { snackbar } from '@shared/snackbarService';
import { Button as DsButton } from '@ui/Button';
import { DropdownMenu } from '@ui/DropdownMenu';
import { Label } from '@ui/Label';
import ToggleGroup from '@ui/ToggleGroup';
import { FiArrowRight } from 'react-icons/fi';

// APIs & Utils
import k8sApi from '@api1/kubernetes';
import apiUser from '@api1/user';
import ticketsApi from '@api1/tickets';
import { applyFiltersOnRouter } from '@lib/router';
import { hasWriteAccess, canCreateTicket, getCurrentTenant } from '@lib/auth';
import {
  titleCaseForAggregationKey,
  syncFilterFromQuery,
  toSeverityLevel,
  EXCLUDED_TRIAGE_AGGREGATION_KEYS,
  ALERT_STATUS_OPTIONS,
  getAlertStatusLabel,
  getAlertStatusTone,
  deriveGroupAlertStatus,
} from 'src/utils/common';
import { Box, Typography } from '@mui/material';
import useKubernetesEventFilters from '@hooks/useKubernetesEventFilters';
import { useEventCloudFilter } from '@hooks/useCloudFilters';
import { readPersistedFilters, writePersistedFilters } from '@hooks/usePersistedFilters';
import EventClassifyModal, { type ClassifyUpdate } from '@components/events/EventClassifyModal';
import { CLASSIFICATION_OPTIONS, TRIAGE_SCORE_INFO, getTriageStatusTooltip } from '@api1/triage';
import InboxRowPanel from './InboxRowPanel';
import TicketCreatePopupForm from '@components/tickets/TicketCreatePopupForm';
import { action } from 'src/utils/actionStyles';
import CategoryOutlinedIcon from '@mui/icons-material/CategoryOutlined';
import MoreVertIcon from '@mui/icons-material/MoreVert';
import { infoIcon, TicketsIcon } from '@assets';
import WorkflowIcon from '@assets/WorkflowIcon';
import LabelFilter from '@components/events/LabelFilter';

// "3 ALERTS", "1 ALERT": the count on an incident or group chip.
const plural = (n: number, word: string) => `${n} ${word}${n === 1 ? '' : 'S'}`;

const INCIDENT_ROW_ACTION_TOOLTIP = 'Acts on one alert — open the row to triage each alert in this incident';
// An alert of the row is in line for its automatic investigation (#37948).
const INVESTIGATION_QUEUED_TOOLTIP = 'Waiting to investigate: it starts automatically when a slot is free. Open it to investigate now.';

const INBOX_VIEW_OPTIONS = [
  { value: 'grouped', label: 'Grouped', tooltip: 'One row per incident, and alerts filed under another alert shown inside it.' },
  { value: 'flat', label: 'Flat', tooltip: 'One row per alert.' },
];

// Incident lifecycle as the Incidents tab names it.
const INCIDENT_STATUS: Record<string, { label: string; variant: string }> = {
  active: { label: 'Active', variant: 'red' },
  quiet: { label: 'Quiet', variant: 'yellow' },
  recovered: { label: 'Quiet', variant: 'yellow' },
  closed: { label: 'Closed', variant: 'grey' },
};

// --- Types & Interfaces ---
interface KubernetesGroupedEventsTableProps {
  accountId?: string;
  groupEventType: string;
  isTroubleshootPage: boolean;
  hideScopeFilters?: boolean;
  /** Narrow to one cloud resource (a VM), by its cloud_resourses id. */
  cloudResourceId?: string;
  /** Drop the Namespace / Workload dropdowns, which mean nothing outside Kubernetes. */
  hideK8sFilters?: boolean;
  /** Rows per page, overriding the user's saved page size (for an embedded preview). */
  pageSize?: number;
  /** Omit the search and filter toolbar (for an embedded preview). */
  hideToolbar?: boolean;
  /** Fold the alerts of one incident into one row (Triage Inbox, tenant incidents flag on).
   *  null while the flag is still loading: the list waits, so it does not render unfolded first. */
  foldIncidents?: boolean | null;
  /** List only the alerts of this incident (an incident row, expanded). */
  incidentId?: string;
}

interface DateRange {
  startDate: number;
  endDate: number;
  key: string;
}

// --- Helper Functions (Pure Logic) ---

// NB Status display helper
const getNBStatusDisplay = (nbStatus: string) => {
  const statusMap: Record<string, { label: string; variant: string }> = {
    OPEN: { label: 'Open', variant: 'blue' },
    ACTION_REQUIRED: { label: 'Action Required', variant: 'red' },
    ACKNOWLEDGED: { label: 'Acknowledged', variant: 'purple' }, // Deprecated, kept for backwards compatibility
    INVESTIGATING: { label: 'Investigating', variant: 'yellow' }, // Deprecated, kept for backwards compatibility
    SNOOZED: { label: 'Snoozed', variant: 'grey' },
    SUPPRESSED: { label: 'Suppressed', variant: 'grey' },
    DROPPED: { label: 'Dropped', variant: 'grey' },
    DUPLICATE: { label: 'Duplicate', variant: 'grey' },
    RESOLVED: { label: 'Resolved', variant: 'green' },
  };
  return statusMap[nbStatus] || { label: nbStatus || '-', variant: '' };
};

// Menu items for ThreeDotsMenu — disableTicket flips when a ticket already
// exists for this fingerprint; canWrite gates the other modification actions for
// read-only users (e.g. tenant_admin_readonly); ticketAllowed gates Create
// Ticket specifically (account read access OR the tickets:Write grant —
// @lib/auth#canCreateTicket, #40211). ThreeDotsMenu items can't show a hover
// tooltip when disabled, so the required grant is named inline in the label
// instead.
const getMenuItems = (disableTicket: boolean, canWrite: boolean, ticketAllowed: boolean) => [
  {
    icon: TicketsIcon,
    label: ticketAllowed ? 'Create Ticket' : 'Create Ticket · requires account access',
    id: 'create-ticket',
    disabled: disableTicket || !ticketAllowed,
    iconBlack: true,
  },
  {
    icon: WorkflowIcon,
    label: 'Create Automation',
    id: 'create-automation',
    disabled: !canWrite,
    iconBlack: true,
  },
];

/**
 * Transforms raw API data into Table Row format.
 * Extracted to prevent recreation on every render.
 */
const transformTableData = (
  eventGroupings: any[],
  groupEventType: string,
  isTroubleshootPage: boolean,
  accounts: any[],
  accountType: string,
  dateRange: DateRange,
  onMenuClick: (menuItem: any, data: any) => void,
  onStatusChange?: (eventId: string, newStatus: string, snoozedUntil?: string) => void,
  onPriorityChange?: (eventId: string, newPriority: string | null, newScore?: number | null, newFactors?: unknown) => void,
  onCreateTicket?: (item: any) => void,
  onClassify?: (item: any, classificationType: string) => void,
  ticketMap?: Map<string, any>,
  nbStatus?: string[],
  cloudResourceId?: string
) => {
  if (!eventGroupings || !Array.isArray(eventGroupings)) {
    return [];
  }

  return eventGroupings.map((item) => {
    // Determine Severity
    let severity = 'INFO';
    if (item.distinct_priority?.includes('HIGH')) {
      severity = 'HIGH';
    } else if (item.distinct_priority?.includes('MEDIUM')) {
      severity = 'MEDIUM';
    } else if (item.distinct_priority?.includes('LOW')) {
      severity = 'LOW';
    } else if (item.distinct_priority?.includes('DEBUG')) {
      severity = 'DEBUG';
    }

    // Determine Status
    const status = deriveGroupAlertStatus(item.distinct_status);

    // Resolve account name for the Alert cell
    const account = isTroubleshootPage ? accounts.find((acc: any) => (acc.id || acc.value) === item.account_id) : null;
    const accountName = account?.label || account?.account_name || item.account_id;
    const cloudProvider = account?.cloud_provider || accountType;
    const namespaceLabel = cloudProvider && cloudProvider !== 'K8s' ? 'service' : 'ns';
    // How many distinct subjects (pod replicas, cloud resources) the row's workload collapses
    // (#37273) — shown so the grouping is visible rather than silently hiding replicas.
    const subjectLabel = cloudProvider && cloudProvider !== 'K8s' ? 'resources' : 'pods';
    const collapsedSubjectCount = Number(item.count_subject_name) || 0;
    // event_count is the events inside the selected range. fingerprint_event_count is the
    // position in the fingerprint's occurrence run, which can begin before the range (#38458).
    const runCount = Number(item.fingerprint_event_count) || 0;

    // Common Drilldown Props
    const commonDrilldown = {
      fingerprint: [item.fingerprint],
      finding_type: '',
      startTime: dateRange.startDate,
      endTime: dateRange.endDate,
      accountId: item.account_id,
      // For the Grouped Alerts drill-down tab (#34655). The group anchor is
      // the latest event's own group — the latest event when it leads, else
      // the leader it is filed under; the drill-down falls back to the latest
      // event when it is in no group.
      latestEventId: item.latest_event_id,
      groupLeaderId: item.incident_group_leader_id,
      aggregationKey: item.aggregation_key,
      hasAlertGroup: Boolean((item.incident_group_size ?? 0) > 0 || item.is_incident_child),
      incidentId: item.fold_incident_id,
      ...(nbStatus && nbStatus.length > 0 ? { nb_status: nbStatus } : {}),
      ...(cloudResourceId ? { resource_ids: [cloudResourceId] } : {}),
    };

    const existingTicket = ticketMap?.get(item.fingerprint);
    const hasExistingTicket = Boolean(existingTicket);

    // Modification actions (classify, change status, create ticket/automation)
    // require write access on the row's account. Read-only users
    // (tenant_admin_readonly, account_admin_readonly) see them disabled.
    const canWrite = hasWriteAccess(item.account_id);
    const ticketAllowed = canCreateTicket(item.account_id);

    // Columns based on type
    if (groupEventType === 'fingerprint') {
      return [
        {
          component: (
            <Box sx={{ display: 'flex', flexDirection: 'column', alignItems: 'flex-start', gap: ds.space[1] }}>
              <TriageScore
                score={item.latest_computed_score}
                priority={item.latest_computed_priority}
                scoreFactors={item.latest_score_factors}
                confidence={item.latest_score_confidence}
                eventId={item.latest_event_id}
                accountId={item.account_id}
                canWrite={canWrite && !item.fold_incident_id}
                onChanged={(newPriority, newScore, newFactors) => onPriorityChange?.(item.latest_event_id, newPriority, newScore, newFactors)}
              />
              <NotificationsPausedBadge scoreFactors={item.latest_score_factors} size='compact' />
            </Box>
          ),
        },
        {
          component: (
            <Box sx={{ display: 'flex', flexDirection: 'column', alignItems: 'center', gap: '0px' }}>
              <SeverityIcon level={toSeverityLevel(severity)} aria-label={`${severity || 'unknown'}`} />
              <Datetime value={item.max_created_at} sx={{ fontSize: 'var(--ds-text-caption)' }} />
            </Box>
          ),
          data: severity,
        },
        {
          component: (
            <Box>
              <Box sx={{ display: 'flex', alignItems: 'center', gap: 'var(--ds-space-1)' }}>
                <Text showAutoEllipsis value={item.subject_owner} style={{ fontWeight: 'var(--ds-font-weight-medium)' }} />
                {item.fold_incident_id && (
                  <Tooltip
                    title={`${item.incident_title} (${(INCIDENT_STATUS[item.incident_status] ?? { label: item.incident_status }).label}): ${
                      item.incident_proven_count ?? 0
                    } proven part of it, ${item.incident_possibly_count ?? 0} possibly related — expand for the incident`}
                  >
                    <span>
                      <Chip variant='tag' tone='info' size='xs' data-testid='inbox-incident-chip'>
                        INCIDENT · {plural((item.incident_proven_count ?? 0) + (item.incident_possibly_count ?? 0), 'ALERT')}
                      </Chip>
                    </span>
                  </Tooltip>
                )}
                {item.is_new_issue && (
                  <Tooltip
                    title={`First seen: ${
                      item.fingerprint_first_seen_at ? new Date(item.fingerprint_first_seen_at).toLocaleString() : 'within 7 days'
                    }`}
                  >
                    <span>
                      <Chip variant='tag' tone='success' size='xs' data-testid='new-issue-chip'>
                        NEW
                      </Chip>
                    </span>
                  </Tooltip>
                )}
                {item.incident_group_size > 0 && (
                  <Tooltip
                    title={`This alert and ${item.incident_group_size} related firing${
                      item.incident_group_size > 1 ? 's' : ''
                    } grouped under it — expand for the group`}
                  >
                    <span>
                      <Chip variant='tag' tone='info' size='xs' data-testid='inbox-group-leader-chip'>
                        GROUP · {plural(item.incident_group_size + 1, 'FIRING')}
                      </Chip>
                    </span>
                  </Tooltip>
                )}
                {!item.incident_group_size && item.is_incident_child && (
                  <Tooltip title='Part of an alert group — click to open the leading alert'>
                    <span
                      style={{ cursor: 'pointer' }}
                      onClick={(e) => {
                        e.stopPropagation();
                        window.open(`/investigate?id=${item.incident_group_leader_id}&accountId=${item.account_id}`, '_blank');
                      }}
                    >
                      <Chip variant='tag' tone='neutral' size='xs' data-testid='inbox-group-child-chip'>
                        GROUPED
                      </Chip>
                    </span>
                  </Tooltip>
                )}
              </Box>
              {isTroubleshootPage && <Text value={`acc: ${accountName}`} secondaryText showAutoEllipsis />}
              {item.subject_namespace && <Text value={`${namespaceLabel}: ${item.subject_namespace}`} secondaryText showAutoEllipsis />}
              {collapsedSubjectCount > 1 && <Text value={`${collapsedSubjectCount} ${subjectLabel} affected`} secondaryText showAutoEllipsis />}
              {hasExistingTicket && <TicketLink ticketURL={existingTicket?.url} ticketID={existingTicket?.ticket_id} />}
            </Box>
          ),
          drilldownQuery: commonDrilldown,
        },
        { component: <Text showAutoEllipsis value={titleCaseForAggregationKey(item.aggregation_key)} /> },
        {
          component: (
            <Box>
              <Text showAutoEllipsis value={item.event_count ?? item.fingerprint_event_count} data-testid='inbox-event-count' />
              {/* A run of 1 is just this firing, so it adds nothing to the Count; shown from 2 up. */}
              {runCount >= 2 && <Text secondaryText showAutoEllipsis value={`run of ${runCount}`} data-testid='inbox-run-count' />}
            </Box>
          ),
        },
        {
          // Triage actions act on one event; on an incident row that would change one alert of
          // many, so they live on each alert in the opened row instead.
          component: item.fold_incident_id ? (
            // Triage status is set per alert; the incident row says how many still wait on the team.
            <Tooltip title='Triage status is set on each alert — expand the row to triage them'>
              <span data-testid='inbox-incident-open-count'>
                {Number(item.open_alert_count) > 0 ? (
                  <Label tone='warning' text={`${item.open_alert_count} open`} />
                ) : (
                  <Label tone='success' text='All triaged' />
                )}
              </span>
            </Tooltip>
          ) : (
            <NBStatusBadge
              eventId={item.latest_event_id}
              currentStatus={item.latest_nb_status}
              onStatusChange={(newStatus, snoozedUntil) => onStatusChange?.(item.latest_event_id, newStatus, snoozedUntil)}
              onCreateTicket={!hasExistingTicket ? () => onCreateTicket?.(item) : undefined}
              disabled={!canWrite}
              disableSnoozeTooltip
              tooltipTitle={getTriageStatusTooltip(item.latest_nb_status, item.latest_snoozed_until)}
            />
          ),
        },
        {
          component: <Label margin='auto' text={getAlertStatusLabel(status)} variant={getAlertStatusTone(status)} />,
        },
        {
          component: (
            <Box display={'flex'} flexDirection={'row'} alignItems={'center'} gap={ds.space[1]} justifyContent={'flex-end'}>
              <DsButton
                tone='secondary'
                size='xs'
                trailingAccent={<FiArrowRight />}
                href={`/investigate?id=${item.latest_event_id}&accountId=${item.account_id}`}
                data-testid={item.is_investigated ? 'view-analysis-btn' : 'investigate-btn'}
                tooltip={!item.is_investigated && item.investigation_queued ? INVESTIGATION_QUEUED_TOOLTIP : undefined}
              >
                {item.is_investigated ? 'View Analysis' : item.investigation_queued ? 'Waiting' : 'Investigate'}
              </DsButton>
              {item.fold_incident_id ? (
                // Same footprint as an alert row so the analysis button lines up across rows;
                // disabled because classify/menu act on one alert, not the whole incident.
                <>
                  <DsButton
                    tone='secondary'
                    size='xs'
                    composition='icon-only'
                    icon={<CategoryOutlinedIcon />}
                    aria-label='Classify'
                    tooltip={INCIDENT_ROW_ACTION_TOOLTIP}
                    disabled
                    data-testid='inbox-incident-classify-disabled'
                  />
                  <DsButton
                    tone='secondary'
                    size='xs'
                    composition='icon-only'
                    icon={<MoreVertIcon />}
                    aria-label='More actions'
                    tooltip={INCIDENT_ROW_ACTION_TOOLTIP}
                    disabled
                    data-testid='inbox-incident-menu-disabled'
                  />
                </>
              ) : (
                <DropdownMenu
                  align='end'
                  minWidth={300}
                  trigger={
                    <DsButton
                      tone='secondary'
                      size='xs'
                      composition='icon-only'
                      icon={<CategoryOutlinedIcon />}
                      aria-label='Classify'
                      tooltip={canWrite ? 'Classify' : 'You do not have permission to classify'}
                      disabled={!canWrite}
                      onClick={(e) => e.stopPropagation()}
                    />
                  }
                  items={CLASSIFICATION_OPTIONS.map((option) => ({
                    id: option.value,
                    label: (
                      <Box sx={{ display: 'flex', flexDirection: 'column', gap: 'var(--ds-space-1)', whiteSpace: 'normal' }}>
                        <Typography sx={{ fontWeight: ds.weight.medium, fontSize: ds.text.small, lineHeight: '16px', color: ds.gray[700] }}>
                          {option.label}
                        </Typography>
                        <Typography sx={{ fontSize: ds.text.caption, lineHeight: '14px', color: ds.gray[500] }}>{option.description}</Typography>
                      </Box>
                    ),
                    onSelect: () => onClassify?.(item, option.value),
                  }))}
                />
              )}
              {!item.fold_incident_id && (
                <ThreeDotsMenu
                  sx={{ ...action.primary }}
                  menuItems={getMenuItems(hasExistingTicket, canWrite, ticketAllowed)}
                  data={item}
                  onMenuClick={onMenuClick}
                />
              )}
            </Box>
          ),
        },
      ];
    }

    // App (group-by-application) Columns
    if (groupEventType === 'app') {
      const appNbStatus = getNBStatusDisplay(item.latest_nb_status);
      const appDrilldown = {
        subject_name: [item.subject_name],
        subject_namespace: item.subject_namespace,
        finding_type: '',
        startTime: dateRange.startDate,
        endTime: dateRange.endDate,
        accountId: item.account_id,
        ...(nbStatus && nbStatus.length > 0 ? { nb_status: nbStatus } : {}),
        ...(cloudResourceId ? { resource_ids: [cloudResourceId] } : {}),
      };
      return [
        {
          component: <SeverityIcon level={toSeverityLevel(severity)} aria-label={`${severity || 'unknown'}`} />,
          data: severity,
        },
        {
          component: (
            <Box>
              <Text showAutoEllipsis value={item.subject_name || '-'} style={{ fontWeight: 'var(--ds-font-weight-medium)' }} />
              {isTroubleshootPage && <Text value={`acc: ${accountName}`} secondaryText showAutoEllipsis />}
              {item.subject_namespace && <Text value={`${namespaceLabel}: ${item.subject_namespace}`} secondaryText showAutoEllipsis />}
            </Box>
          ),
          drilldownQuery: appDrilldown,
        },
        { component: <Datetime baseDate={new Date()} value={item.max_created_at} /> },
        { component: <Text showAutoEllipsis value={item.event_count} /> },
        { component: <Text value={item.count_aggregation_key ?? '-'} /> },
        {
          component: (
            <Tooltip variant='default' title={getTriageStatusTooltip(item.latest_nb_status, item.latest_snoozed_until)} placement='top'>
              <Box>
                <Label margin='auto' text={appNbStatus.label} variant={appNbStatus.variant} />
              </Box>
            </Tooltip>
          ),
        },
      ];
    }

    // Event Type Columns
    const eventTypeNbStatus = getNBStatusDisplay(item.latest_nb_status);
    const eventTypeDrilldown = {
      aggregation_key: item.aggregation_key,
      finding_type: '',
      startTime: dateRange.startDate,
      endTime: dateRange.endDate,
      accountId: item.account_id,
      ...(nbStatus && nbStatus.length > 0 ? { nb_status: nbStatus } : {}),
      ...(cloudResourceId ? { resource_ids: [cloudResourceId] } : {}),
    };
    return [
      {
        component: <SeverityIcon level={toSeverityLevel(severity)} aria-label={`${severity || 'unknown'}`} />,
        data: severity,
      },
      {
        component: (
          <Box>
            <Text showAutoEllipsis value={titleCaseForAggregationKey(item.aggregation_key)} style={{ fontWeight: 'var(--ds-font-weight-regular)' }} />
            {isTroubleshootPage && <Text value={`acc: ${accountName}`} secondaryText showAutoEllipsis />}
          </Box>
        ),
        drilldownQuery: eventTypeDrilldown,
      },
      { component: <Datetime baseDate={new Date()} value={item.max_created_at} /> },
      { component: <Text showAutoEllipsis value={item.event_count} /> },
      { component: <Text value={item.count_subject_name ?? '-'} /> },
      {
        component: (
          <Tooltip variant='default' title={getTriageStatusTooltip(item.latest_nb_status, item.latest_snoozed_until)} placement='top'>
            <Box>
              <Label margin='auto' text={eventTypeNbStatus.label} variant={eventTypeNbStatus.variant} />
            </Box>
          </Tooltip>
        ),
      },
    ];
  });
};

const renderAccountGroupIcon = (provider: string) => <CloudProviderIcon cloud_provider={provider} width='14px' height='14px' />;

const normalizeOptionValue = (entry: any) => {
  if (entry == null) return null;
  if (typeof entry === 'string' || typeof entry === 'number' || typeof entry === 'boolean') return entry;
  return entry.value ?? entry.label ?? null;
};

// Seeds a multi-select filter's state directly from a raw query/persisted value, before its
// option list (loaded async via useKubernetesEventFilters) has arrived. FilterDropdown resolves
// the display label from its `options` prop by value, not from this placeholder, so a bare
// `{ value }` renders correctly once options load — this just avoids an initial fetch with the
// filter empty, followed by a second fetch once the matching option object resolves (#40107).
const toPlaceholderOptions = (raw: string | string[] | undefined | null): Array<{ value: string }> => {
  if (!raw) return [];
  const values = Array.isArray(raw) ? raw : raw.split(',');
  return values.filter(Boolean).map((value) => ({ value }));
};

// localStorage key for the grouped-events sub-tabs (Triage Inbox, Events by Type, Events by
// App). They already share one router query-string on Troubleshoot, so the localStorage
// fallback is shared too, matching KubernetesEvents.jsx's TROUBLESHOOT_EVENTS_FILTER_STORAGE_KEY.
const TROUBLESHOOT_GROUPED_EVENTS_FILTER_STORAGE_KEY = 'troubleshoot:grouped-events:filters:v1';

const ensureSelectedInOptions = (options: any[] = [], selectedValue: any) => {
  if (selectedValue == null || selectedValue === '') return options;
  const selectedValues = (Array.isArray(selectedValue) ? selectedValue : [selectedValue])
    .map(normalizeOptionValue)
    .filter((v: any) => v != null && v !== '');
  if (selectedValues.length === 0) return options;

  const existingValues = new Set(options.map(normalizeOptionValue).filter((v: any) => v != null && v !== ''));
  const missing = selectedValues.filter((v: any) => !existingValues.has(v));
  if (missing.length === 0) return options;

  const isStringArray = options.length === 0 || options.every((o) => typeof o === 'string');
  return [...options, ...missing.map((v: any) => (isStringArray ? v : { label: String(v), value: v }))];
};

const KubernetesGroupedEventsTable: React.FC<KubernetesGroupedEventsTableProps> = ({
  accountId = '',
  groupEventType = 'fingerprint',
  isTroubleshootPage = false,
  // Account + date live in the page-level scope bar on Troubleshoot.
  hideScopeFilters = false,
  cloudResourceId,
  hideK8sFilters = false,
  pageSize,
  hideToolbar = false,
  foldIncidents = false,
  incidentId,
}) => {
  const componentId = 'Grouped Events';
  const router = useRouter();

  // Persist filters that the URL alone can't survive (#40107): layout/index.jsx strips query
  // params on sidebar nav to /troubleshoot#all-events, so localStorage is what survives a
  // "leave + come back" round-trip — same pattern as the sibling Events tab (KubernetesEvents.jsx).
  const tenantId = getCurrentTenant()?.id;
  const persistKey = isTroubleshootPage && tenantId ? `${TROUBLESHOOT_GROUPED_EVENTS_FILTER_STORAGE_KEY}:${tenantId}` : null;
  const persisted = useMemo(() => readPersistedFilters(persistKey), [persistKey]);

  // Triage Inbox view: Grouped (default) folds each incident into one row and hides alerts
  // filed under another alert's group; Flat is one row per alert, as before.
  const canGroup = isTroubleshootPage && groupEventType === 'fingerprint' && !incidentId;
  const [inboxView, setInboxView] = useState<'grouped' | 'flat'>('grouped');
  const grouped = canGroup && inboxView === 'grouped';
  const foldMode = grouped && Boolean(foldIncidents);
  const fetchSeqRef = useRef(0);

  // --- State Management ---
  const [currentPage, setCurrentPage] = useState<number>(1);
  const [totalRows, setTotalRows] = useState<number>(0);
  const [rawEventGroupings, setRawEventGroupings] = useState<any[]>([]);
  const [ticketReferenceMap, setTicketReferenceMap] = useState<Map<string, any>>(new Map());
  const [loading, setLoading] = useState<boolean>(false);
  const [perPage, setPerPage] = useState(pageSize ?? apiUser.getUserPreferencesTablePageSize() ?? 10);

  // Filters
  const [selectedDateRange, setSelectedDateRange] = useState<DateRange>(() => {
    const startTime = router?.query?.start_time;
    const endTime = router?.query?.end_time;
    if (startTime && endTime) {
      return { startDate: parseInt(startTime as string), endDate: parseInt(endTime as string), key: 'selection' };
    }
    return { startDate: new Date().getTime() - 60 * 60 * 24 * 1000, endDate: new Date().getTime(), key: 'selection' };
  });

  const [selectedNamespace, setSelectedNamespace] = useState(router?.query?.namespace ?? router?.query?.eventNamespace ?? null);
  const [selectedWorkload, setSelectedWorkload] = useState<string>(() => {
    const param = router?.query?.eventSubjectName;
    return (Array.isArray(param) ? param[0] : param) ?? '';
  });
  const [selectedAggregationKey, setSelectedAggregationKey] = useState<any[]>(() =>
    toPlaceholderOptions(router?.query?.eventAggregationKey as string | string[] | undefined)
  );
  const [selectedAccountId, setSelectedAccountId] = useState<string[]>(() => {
    const raw = accountId || (router.query.accountIds as string);
    return raw ? raw.split(',').filter(Boolean) : [];
  });
  const [selectedStatus, setSelectedStatus] = useState<string>(() => (router?.query?.eventStatus as string) || (persisted?.status as string) || '');
  const [selectedPriority, setSelectedPriority] = useState(() => (router?.query?.eventPriority as string) || (persisted?.priority as string) || '');
  const [selectedNbPriority, setSelectedNbPriority] = useState(
    () => (router?.query?.eventComputedPriority as string) || (persisted?.computedPriority as string) || ''
  );

  const [selectedSource, setSelectedSource] = useState<any[]>(() => toPlaceholderOptions(router?.query?.source as string | string[] | undefined));
  const [selectedNBStatus, setSelectedNBStatus] = useState<Array<{ value: string }>>(() =>
    toPlaceholderOptions((router?.query?.nbStatus as string | string[] | undefined) ?? (persisted?.nbStatus as string[] | undefined))
  );
  const [selectedServiceName, setSelectedServiceName] = useState('');
  const [selectedIssueType, setSelectedIssueType] = useState<string>((router?.query?.issueType as string) || 'all');
  // Typed text vs the text the list is filtered by (applied on Enter). Same URL
  // param as the Events tab's search, so the text carries across the tabs.
  const [searchText, setSearchText] = useState<string>(() => {
    const param = router?.query?.messageSearch;
    return (Array.isArray(param) ? param[0] : param) ?? '';
  });
  const [appliedSearchText, setAppliedSearchText] = useState<string>(searchText);
  // Label / resource-tag filter ("application-name=Citrix"), kept in the URL.
  const [appliedLabelText, setAppliedLabelText] = useState<string>(() => {
    const param = router?.query?.labelFilter;
    return (Array.isArray(param) ? param[0] : param) ?? '';
  });

  const sortByOptions = useMemo(() => {
    if (groupEventType === 'fingerprint') {
      return [
        { value: 'Priority', label: 'Triage Score' },
        { value: 'Last Occurred', label: 'Last Occurred' },
        { value: 'Count', label: 'Event Count' },
      ];
    }
    return [
      { value: 'Priority', label: 'Triage Score' },
      { value: 'Last Occurred', label: 'Last Occurred' },
      { value: 'Event Count', label: 'Event Count' },
    ];
  }, [groupEventType]);

  const { accounts, accountType, workloadFilter, namespaceFilter, aggregationKeyFilter, sourceFilter, nbStatusFilter, isOptionsLoading } =
    useKubernetesEventFilters({
      selectedAccountId,
      isTroubleshootPage,
      enableFilters: true,
      disabledFilters: ['subjectType', ...(isTroubleshootPage && !selectedAccountId.length ? ['workload', 'namespace'] : [])],
      resource_ids: cloudResourceId ? [cloudResourceId] : [],
      selectedNamespace,
      selectedWorkload,
      startTime: new Date(selectedDateRange.startDate).toISOString(),
      endTime: new Date(selectedDateRange.endDate).toISOString(),
    });

  const { serviceNamesFilter, isOptionsLoading: cloudOptionsLoading } = useEventCloudFilter(
    selectedAccountId,
    { subjectNamespace: selectedServiceName },
    { startTime: new Date(selectedDateRange.startDate).toISOString(), endTime: new Date(selectedDateRange.endDate).toISOString() }
  );

  // Derive account type synchronously from the accounts list — same race-free
  // pattern as KubernetesEvents: accountType state lags one render behind when
  // accounts load, so we compute directly from the array.
  const resolvedAccountType = useMemo(() => {
    if (!accounts?.length || !selectedAccountId?.length) return accountType;
    const id = selectedAccountId[0];
    const account: any = accounts.find((acc: any) => (acc.id || acc.value) === id);
    return account?.cloud_provider ?? accountType;
  }, [accounts, selectedAccountId, accountType]);

  const isK8sFilterVisible = !hideK8sFilters && resolvedAccountType === 'K8s' && (!isTroubleshootPage || selectedAccountId.length > 0);
  const isCloudFilterVisible = ['AWS', 'GCP', 'Azure'].includes(resolvedAccountType) && (!isTroubleshootPage || selectedAccountId.length > 0);
  // Workload filter is only rendered on non-troubleshoot pages.
  const isWorkloadFilterVisible = !isTroubleshootPage && !hideK8sFilters;

  useEffect(() => {
    const raw = accountId || (router.query.accountIds as string);
    const next = raw ? raw.split(',').filter(Boolean) : [];
    setSelectedAccountId((prev) => {
      if (prev.length === next.length && prev.every((id, i) => id === next[i])) return prev;
      return next;
    });
  }, [accountId, router.query.accountIds]);

  useEffect(() => {
    // Options load async — until they do, keep the placeholder the state was seeded with
    // (from the URL/persisted value) rather than clobbering it back to empty, which would
    // cause an extra fetch once the real options resolve a moment later (#40107).
    if (!aggregationKeyFilter?.length) return;
    setSelectedAggregationKey((prev) => {
      const next = syncFilterFromQuery(aggregationKeyFilter, router?.query?.eventAggregationKey, (f: any) => f.value);
      if (prev.length === next.length && prev.every((item, i) => item?.value === next[i]?.value)) return prev;
      return next;
    });
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [aggregationKeyFilter]);

  useEffect(() => {
    if (!sourceFilter?.length) return;
    setSelectedSource((prev) => {
      const next = syncFilterFromQuery(sourceFilter, router?.query?.source, (f: any) => f.value);
      if (prev.length === next.length && prev.every((item, i) => item?.value === next[i]?.value)) return prev;
      return next;
    });
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [sourceFilter]);

  useEffect(() => {
    if (!nbStatusFilter?.length) return;
    setSelectedNBStatus((prev) => {
      const queryValue = router?.query?.nbStatus as string | string[] | undefined;
      const persistedValue = Array.isArray(persisted?.nbStatus) ? (persisted.nbStatus as string[]).join(',') : undefined;
      const next = syncFilterFromQuery(nbStatusFilter, queryValue ?? persistedValue, (f: any) => f.value);
      if (prev.length === next.length && prev.every((item, i) => item?.value === next[i]?.value)) return prev;
      return next;
    });
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [nbStatusFilter]);

  // Sort state
  const [sortConfig, setSortConfig] = useState<{ name: string; order: 'asc' | 'desc' }>(() => {
    const defaultSort =
      groupEventType === 'app' || groupEventType === 'event_type'
        ? { name: 'Event Count', order: 'desc' as const }
        : { name: 'Priority', order: 'desc' as const };
    const validNames = sortByOptions.map((o) => o.value);
    const queryName = router?.query?.sortBy as string;
    const persistedName = persisted?.sortBy as string;
    const name = [queryName, persistedName].find((n) => n && validNames.includes(n)) || defaultSort.name;
    return { name, order: defaultSort.order };
  });

  // Classify Modal State
  const [classifyModalOpen, setClassifyModalOpen] = useState(false);
  const [selectedEventForClassify, setSelectedEventForClassify] = useState<any>(null);
  const [defaultClassification, setDefaultClassification] = useState<string>('');

  // Ticket Modal State
  const [isTicketCreateFormOpen, setIsTicketCreateFormOpen] = useState(false);
  const [ticketData, setTicketData] = useState<any>(null);

  // Menu Click Handler - handles Create Ticket, Classify, and Create Workflow
  const onMenuClick = useCallback(
    (menuItem: { id: string }, data: any) => {
      if (menuItem.id === 'create-ticket') {
        // Create Ticket
        setTicketData(data);
        setIsTicketCreateFormOpen(true);
      } else if (menuItem.id === 'create-automation') {
        // Create Workflow — prefill Event Trigger with row's identifying fields.
        // distinct_priority is an array on grouped rows, so skip eventPriority here
        // to keep the trigger broad (workflow fires for all severities of this event).
        const accountId = data.account_id || router.query.accountId;
        const params = new URLSearchParams({ accountId, returnUrl: router.asPath });
        if (data.aggregation_key) params.set('eventType', data.aggregation_key);
        if (accountId) params.set('eventCluster', accountId);
        if (data.subject_namespace) params.set('eventNamespace', data.subject_namespace);
        router.push(`/automation/new?${params.toString()}`);
      }
    },
    [router]
  );

  const handleClassifySelect = useCallback((item: any, classificationType: string) => {
    setSelectedEventForClassify({
      id: item.latest_event_id,
      title: item.latest_title || item.aggregation_key,
      fingerprint: item.fingerprint,
      accountId: item.account_id,
    });
    setDefaultClassification(classificationType);
    setClassifyModalOpen(true);
  }, []);

  const handleClassifyClose = useCallback(() => {
    setClassifyModalOpen(false);
    setSelectedEventForClassify(null);
    setDefaultClassification('');
  }, []);

  const handleClassifySuccess = useCallback(
    (update: ClassifyUpdate) => {
      handleClassifyClose();
      setRawEventGroupings((prev) =>
        prev.map((row) => {
          if (row.latest_event_id !== update.eventId) return row;
          return {
            ...row,
            ...(update.newStatus != null ? { latest_nb_status: update.newStatus } : {}),
            ...(update.newPriority != null ? { latest_computed_priority: update.newPriority } : {}),
            ...(update.snoozedUntil != null ? { latest_snoozed_until: update.snoozedUntil } : {}),
          };
        })
      );
    },
    [handleClassifyClose]
  );

  const handlePriorityChange = useCallback((eventId: string, newPriority: string | null, newScore?: number | null, newFactors?: unknown) => {
    setRawEventGroupings((prev) =>
      prev.map((row) =>
        row.latest_event_id === eventId
          ? {
              ...row,
              latest_computed_priority: newPriority,
              ...(newScore !== undefined ? { latest_computed_score: newScore } : {}),
              ...(newFactors !== undefined ? { latest_score_factors: newFactors } : {}),
            }
          : row
      )
    );
  }, []);

  const handleNBStatusChange = useCallback((eventId: string, newStatus: string, snoozedUntil?: string) => {
    setRawEventGroupings((prev) =>
      prev.map((row) => (row.latest_event_id === eventId ? { ...row, latest_nb_status: newStatus, latest_snoozed_until: snoozedUntil ?? null } : row))
    );
  }, []);

  const closeTicketCreateForm = useCallback(() => {
    setIsTicketCreateFormOpen(false);
    setTicketData(null);
  }, []);

  const handleTicketSuccess = useCallback(
    ({ ticketId, url }: { ticketId?: string; url?: string } = {}) => {
      closeTicketCreateForm();
      const fingerprint = ticketData?.fingerprint;
      if (!fingerprint) return;
      setTicketReferenceMap((prev) => {
        const next = new Map(prev);
        next.set(fingerprint, { ticket_id: ticketId, url });
        return next;
      });
    },
    [closeTicketCreateForm, ticketData]
  );

  const handleTicketFailure = useCallback((res: string) => {
    snackbar.error(`Failed! ${res}`);
  }, []);

  const getTicketDescription = (data: any) => {
    const investigateUrl = `${window.location.origin}/investigate?id=${data?.latest_event_id}&accountId=${data?.account_id}`;
    const firstOccurred = data?.min_created_at ? new Date(data.min_created_at).toLocaleString() : '';
    const lastOccurred = data?.max_created_at ? new Date(data.max_created_at).toLocaleString() : '';

    return [
      `Event: ${data?.aggregation_key || ''}`,
      // Fingerprint rows carry the owning workload (subject_owner); the app/event_type
      // variants still group on subject_name.
      `Subject: ${data?.subject_owner || data?.subject_name || ''}`,
      `Namespace: ${data?.subject_namespace || ''}`,
      `Occurrences: ${data?.fingerprint_event_count ?? data?.event_count ?? ''}`,
      firstOccurred ? `Happening Since: ${firstOccurred}` : '',
      lastOccurred ? `Last Occurred: ${lastOccurred}` : '',
      `Fingerprint: ${data?.fingerprint || ''}`,
      '',
      `Investigation Link: ${investigateUrl}`,
    ]
      .filter(Boolean)
      .join('\n');
  };

  // --- Configuration ---

  const headers = useMemo(() => {
    const triageStatusHeader = {
      name: 'Triage Status',
      width: '14%',
      component: (
        <Tooltip
          variant='interactive'
          title='Triage Status'
          desc="Your team's response to this issue. Update it as you investigate, escalate, or resolve. To handle matching issues automatically, go to"
          linkText='Triage Rules →'
          // On a cluster page, open that cluster's own Triage Rules tab (where Create Rule lives).
          linkUrl={
            accountId && !isTroubleshootPage && resolvedAccountType === 'K8s'
              ? `/kubernetes/details/${accountId}#events/triage-rules`
              : '/troubleshoot#all-events/triage-rules'
          }
          placement='top'
        >
          <Box component='span' sx={{ cursor: 'default', display: 'inline-flex', alignItems: 'center', gap: 'var(--ds-space-1)' }}>
            Triage Status
            <Box component='span' sx={{ position: 'relative', top: ds.space[1], opacity: '50%' }}>
              <SafeIcon src={infoIcon} alt='info' width={12} height={14} />
            </Box>
          </Box>
        </Tooltip>
      ),
    };

    if (groupEventType === 'fingerprint') {
      return [
        {
          name: 'Triage Score',
          width: '10%',
          sortable: true,
          info: TRIAGE_SCORE_INFO,
        },
        {
          name: 'Source Severity',
          width: '10%',
          info: "The original urgency level assigned by the source monitoring/alerting system, based on that tool's built-in rules or your configured thresholds",
          infoPlacement: 'top',
        },
        {
          name: 'Application',
          width: '30%',
          info: 'The workload or service where this issue was detected.',
        },
        {
          name: 'Event Type',
          width: '16%',
          info: 'The type of alert or event reported by the source system.',
        },
        {
          name: 'Count',
          width: '8%',
          sortable: true,
          info: 'Number of events in the selected time range. The "run of N" line is how many times this issue has fired in its current run, which continues while it re-fires within 24 hours of the previous firing and so can begin before the selected range.',
        },
        triageStatusHeader,
        {
          name: 'Alert Status',
          width: '16%',
          info: 'Current alert state from your source system (e.g. Prometheus, Datadog). Reflects whether the alert is still firing.',
        },
        { name: 'Action', width: '12%', size: 'sm', align: 'right' as const, exportEnabled: false },
      ];
    }

    if (groupEventType === 'app') {
      return [
        {
          name: 'Source Severity',
          width: '12%',
          info: "The original urgency level assigned by the source monitoring/alerting system, based on that tool's built-in rules or your configured thresholds",
          infoPlacement: 'top-start',
        },
        {
          name: 'Application',
          width: '30%',
          info: 'The workload or resource the events are associated with.',
        },
        {
          name: 'Last Occurred',
          width: '14%',
          info: 'The most recent time an event was reported for this application.',
          sortEnabled: true,
        },
        {
          name: 'Event Count',
          width: '12%',
          info: 'Total number of events reported for this application in the selected time range.',
          sortEnabled: true,
        },
        {
          name: 'Event Types',
          width: '10%',
          info: 'Number of distinct event types reported for this application.',
        },
        triageStatusHeader,
      ];
    }

    if (groupEventType === 'event_type') {
      return [
        {
          name: 'Source Severity',
          width: '12%',
          info: "The original urgency level assigned by the source monitoring/alerting system, based on that tool's built-in rules or your configured thresholds",
          infoPlacement: 'top',
        },
        {
          name: 'Event Type',
          width: '30%',
          info: 'The type of alert or event reported by the source system.',
        },
        {
          name: 'Last Occurred',
          width: '14%',
          info: 'The most recent time this event type was reported.',
          sortEnabled: true,
        },
        {
          name: 'Event Count',
          width: '12%',
          info: 'Number of times this event has fired in the selected time range.',
          sortEnabled: true,
        },
        {
          name: 'Subject',
          width: '10%',
          info: 'Number of distinct workloads or resources affected by this event type.',
        },
        triageStatusHeader,
      ];
    }
    return [];
  }, [groupEventType, isTroubleshootPage, accountId, resolvedAccountType]);

  // 3. Main Data Fetching
  const fetchTableData = useCallback(async () => {
    if (!selectedAccountId.length && !isTroubleshootPage) {
      return;
    }
    if (foldIncidents === null) {
      setLoading(true); // the flag decides the query; show loading, not an empty list
      return;
    }
    // A slower response from an earlier request must not overwrite a newer one.
    const seq = ++fetchSeqRef.current;

    setLoading(true);

    const query: any = {
      account_id: selectedAccountId.length ? selectedAccountId : undefined,
      resource_ids: cloudResourceId ? [cloudResourceId] : undefined,
      start_date: new Date(selectedDateRange.startDate),
      end_date: new Date(selectedDateRange.endDate),
      // An alert firing since before the range is part of it (#44760).
      active_in_range: true,
      aggregation_key: selectedAggregationKey?.map((e: any) => e.value) || [],
      // Dashboard-only: hide low-signal config-change records from every grouped list.
      aggregation_key_nin: isTroubleshootPage ? EXCLUDED_TRIAGE_AGGREGATION_KEYS : undefined,
      status: selectedStatus,
      priority: selectedPriority,
      priority_nin: !selectedPriority ? ['DEBUG', 'INFO'] : undefined,
      source: selectedSource?.map((f: any) => f.value) || [],
      // Only the fingerprint view renders the Triage Priority filter. The value
      // also arrives from the URL and from saved filters, and in the other views
      // it would filter the list with nothing on screen to show or clear it.
      nb_priority: groupEventType === 'fingerprint' ? selectedNbPriority : undefined,
      nb_status: selectedNBStatus.length > 0 ? selectedNBStatus.map((s) => s?.value || s) : undefined,
      is_new_issue: selectedIssueType === 'new' ? true : selectedIssueType === 'recurring' ? false : undefined,
      search: appliedSearchText || undefined,
      labelFilter: appliedLabelText || undefined,
    };

    if (isK8sFilterVisible) {
      if (selectedNamespace) query.subject_namespace = selectedNamespace;
    }
    if (isCloudFilterVisible) {
      if (selectedServiceName) query.subject_namespace = selectedServiceName;
    }
    if (isWorkloadFilterVisible) {
      if (selectedWorkload) query.subject_name = selectedWorkload;
    }

    let cols: string[] = [];
    let groupCols: string[] = [];

    if (groupEventType === 'fingerprint') {
      cols = [
        'max_created_at',
        'event_count',
        'subject_owner',
        'count_subject_name',
        'subject_namespace',
        'aggregation_key',
        'distinct_priority',
        'distinct_status',
        'fingerprint',
        'min_created_at',
        'account_id',
        'latest_event_id',
        'latest_computed_priority',
        'latest_score_confidence',
        'latest_score_factors',
        'latest_computed_score',
        'latest_nb_status',
        'latest_snoozed_until',
        'latest_title',
        'is_new_issue',
        'fingerprint_first_seen_at',
        'fingerprint_event_count',
        'incident_group_size',
        'is_incident_child',
        'incident_group_leader_id',
        'is_investigated',
        'investigation_queued',
      ];
      // Grouped by the workload, not by the pod (#37273). A fingerprint resolves to the
      // owning workload, so grouping on subject_name split one deployment's replicas into
      // separate rows that shared a fingerprint — and therefore shared a Count and a
      // drill-down, since both are fingerprint-scoped. subject_owner falls back to
      // subject_name for events with no owner, so those keep a row each.
      groupCols = ['tenant_id', 'account_id', 'subject_owner', 'subject_namespace', 'aggregation_key', 'fingerprint'];
      if (foldMode) {
        // One row per incident: every column must be an aggregate, because the query engine
        // adds any plain column to the GROUP BY and would split the incident again.
        const perAlert = new Set(['subject_owner', 'subject_namespace', 'aggregation_key', 'fingerprint', 'is_new_issue']);
        cols = [
          ...cols.filter((c) => !perAlert.has(c)),
          'fold_key',
          'fold_incident_id',
          'incident_title',
          'incident_status',
          'incident_cause',
          'incident_proven_count',
          'incident_possibly_count',
          'open_alert_count',
          'row_score',
          'row_priority',
          'row_subject_owner',
          'row_subject_namespace',
          'row_aggregation_key',
          'row_fingerprint',
          'row_event_id',
          'row_title',
        ];
        groupCols = ['tenant_id', 'account_id', 'fold_key'];
      }
      if (incidentId) {
        query.incident_id = incidentId;
      }
      if (grouped) {
        query.hide_grouped_children = foldMode ? 'fold' : 'group';
      }
      if (foldMode) {
        query.priority_by_row = true;
      }
    } else if (groupEventType === 'app') {
      cols = [
        'max_created_at',
        'event_count',
        'subject_name',
        'subject_namespace',
        'count_aggregation_key',
        'distinct_priority',
        'distinct_status',
        'account_id',
        'latest_nb_status',
        'latest_snoozed_until',
        'latest_computed_score',
      ];
      groupCols = ['tenant_id', 'account_id', 'subject_name', 'subject_namespace'];
    } else {
      cols = [
        'max_created_at',
        'event_count',
        'aggregation_key',
        'distinct_priority',
        'distinct_status',
        'count_subject_name',
        'account_id',
        'latest_nb_status',
        'latest_snoozed_until',
        'latest_computed_score',
      ];
      groupCols = ['tenant_id', 'account_id', 'aggregation_key'];
    }

    const SORT_COLUMN_MAP: Record<string, string> = {
      Count: 'event_count',
      'Event Count': 'event_count',
      Priority: foldMode ? 'row_score' : 'latest_computed_score',
      'Last Occurred': 'max_created_at',
    };
    const apiSortConfig = {
      name: SORT_COLUMN_MAP[sortConfig.name] || sortConfig.name,
      order: sortConfig.order,
    };

    try {
      const res: any = await k8sApi.getK8sEventGroupings(perPage, (currentPage - 1) * perPage, query, groupCols, cols, apiSortConfig);
      if (seq !== fetchSeqRef.current) return;
      const rows = res?.data?.event_groupings ?? [];
      // A folded row carries its alert identity as latest_* aggregates; give it the plain
      // names the row renderer and actions read. An incident row ranks by its most urgent alert.
      const groupings = foldMode
        ? rows.map((r: any) => ({
            ...r,
            subject_owner: r.row_subject_owner,
            subject_namespace: r.row_subject_namespace,
            aggregation_key: r.row_aggregation_key,
            fingerprint: r.row_fingerprint,
            // An incident row reads as its lead alert, the one that sets its priority.
            ...(r.fold_incident_id
              ? {
                  latest_computed_score: r.row_score,
                  latest_computed_priority: r.row_priority,
                  latest_event_id: r.row_event_id,
                  latest_title: r.row_title,
                  incident_group_size: 0,
                  is_incident_child: false,
                }
              : {}),
          }))
        : rows;
      setRawEventGroupings(groupings);
      setTotalRows(res.data.event_groupings_aggregate.aggregate.count);
      // Table can render now; ticket badges repopulate as a non-blocking second pass.
      setTicketReferenceMap(new Map());
      setLoading(false);

      // Only the fingerprint variant has a Create Ticket action keyed off fingerprint
      if (groupEventType === 'fingerprint') {
        const fingerprints = Array.from(new Set(groupings.map((g: any) => g.fingerprint).filter(Boolean))) as string[];
        if (fingerprints.length > 0) {
          try {
            const ticketRes: any = await ticketsApi.listTicketsSummary({ reference_id: fingerprints });
            const map = new Map<string, any>();
            ticketRes?.data?.tickets?.forEach((t: any) => {
              map.set(t.reference_id, t);
            });
            if (seq === fetchSeqRef.current) setTicketReferenceMap(map);
          } catch (err) {
            console.error('Failed to fetch ticket summaries', err);
          }
        }
      }
    } catch (e) {
      console.error(e);
      if (seq === fetchSeqRef.current) setLoading(false);
    }
  }, [
    selectedAccountId,
    currentPage,
    perPage,
    groupEventType,
    isTroubleshootPage,
    selectedDateRange,
    selectedNamespace,
    selectedWorkload,
    selectedAggregationKey,
    selectedStatus,
    selectedPriority,
    selectedNbPriority,

    selectedSource,
    selectedNBStatus,
    selectedIssueType,
    selectedServiceName,
    appliedSearchText,
    appliedLabelText,
    resolvedAccountType,
    isK8sFilterVisible,
    isCloudFilterVisible,
    isWorkloadFilterVisible,
    sortConfig,
    cloudResourceId,
    foldMode,
    grouped,
    incidentId,
    foldIncidents,
  ]);

  useEffect(() => {
    fetchTableData();
  }, [fetchTableData]);

  // Derive table data from raw API response + display dependencies (no API call)
  const tableData = useMemo(
    () =>
      transformTableData(
        rawEventGroupings,
        groupEventType,
        isTroubleshootPage,
        accounts,
        resolvedAccountType,
        selectedDateRange,
        onMenuClick,
        handleNBStatusChange,
        handlePriorityChange,
        (item: any) => {
          setTicketData(item);
          setIsTicketCreateFormOpen(true);
        },
        handleClassifySelect,
        ticketReferenceMap,
        selectedNBStatus.length > 0 ? selectedNBStatus.map((s) => s.value) : undefined,
        cloudResourceId
      ),
    [
      rawEventGroupings,
      groupEventType,
      isTroubleshootPage,
      accounts,
      resolvedAccountType,
      selectedDateRange,
      onMenuClick,
      handleNBStatusChange,
      handlePriorityChange,
      handleClassifySelect,
      ticketReferenceMap,
      selectedNBStatus,
      cloudResourceId,
    ]
  );

  // --- Event Handlers ---

  const handleDateRangeChange = (passedSelectedDateTime: any) => {
    setSelectedDateRange({
      startDate: passedSelectedDateTime.startTime,
      endDate: passedSelectedDateTime.endTime,
      key: 'selection',
    });
    setCurrentPage(1);
    applyFiltersOnRouter(router, { start_time: passedSelectedDateTime.startTime, end_time: passedSelectedDateTime.endTime });
  };

  const onNamespaceFilterChange = (e: any) => {
    const val = e?.target?.value;
    setSelectedNamespace(val);
    setCurrentPage(1);
    applyFiltersOnRouter(router, { eventNamespace: val });
  };

  const onWorkloadFilterChange = (e: any) => {
    setSelectedWorkload(e?.target.value);
    setCurrentPage(1);
    applyFiltersOnRouter(router, { eventSubjectName: e?.target?.value });
  };

  const onAggregationKeyFilterChange = (_e: any, p: any) => {
    const newVal = p && p.length > 0 ? p : [];
    setSelectedAggregationKey(newVal);
    setCurrentPage(1); // Fixed: Reset to 1, not 0
    applyFiltersOnRouter(router, { eventAggregationKey: newVal?.map((v: any) => v.value) });
  };

  const onAccountFilterChange = (_e: any, value: any[]) => {
    const ids = (value || []).map((v: any) => v.value);
    setSelectedAccountId(ids);
    setCurrentPage(1);
    applyFiltersOnRouter(router, { accountIds: ids.join(',') });
  };

  const onSourceFilterChange = (_e: any, value: any[]) => {
    const newValues = value && value.length > 0 ? value : [];
    setSelectedSource(newValues);
    setCurrentPage(1);
    applyFiltersOnRouter(router, { source: newValues.map((v) => v.value) });
  };

  const handleSortChange = (sort: { name: string; order: string }) => {
    const next = { name: sort.name, order: sort.order as 'asc' | 'desc' };
    setSortConfig(next);
    setCurrentPage(1);
    applyFiltersOnRouter(router, { sortBy: next.name });
    writePersistedFilters(persistKey, { sortBy: next.name });
  };

  const onSortByChange = (e: any) => {
    const next = { name: e.target.value, order: 'desc' as const };
    setSortConfig(next);
    setCurrentPage(1);
    applyFiltersOnRouter(router, { sortBy: next.name });
    writePersistedFilters(persistKey, { sortBy: next.name });
  };

  const applySearch = (text: string) => {
    setAppliedSearchText(text);
    setCurrentPage(1);
    applyFiltersOnRouter(router, { messageSearch: text });
  };

  const applyLabelFilter = (text: string) => {
    setAppliedLabelText(text);
    setCurrentPage(1);
    applyFiltersOnRouter(router, { labelFilter: text });
  };

  const onServiceNamesFilterChange = (e: any) => {
    setSelectedServiceName(e?.target?.value || '');
    setCurrentPage(1);
  };

  /**
   * Whole-row option-to-JSX recipe. Each FilterDropdown is rendered in the
   * Toolbar's children slot; conditionals mirror the original filterOptions[]
   * array shape so the visible set is identical to the BoxLayout2 path.
   */
  const filterDropdownsLegacyShape = [
    ...(isTroubleshootPage && !hideScopeFilters
      ? [
          {
            type: 'multi-dropdown',
            enabled: true,
            grouped: true,
            groupIcon: renderAccountGroupIcon,
            selectionWithinGroup: true,
            options: accounts.map((acc: any) => ({
              label: acc.label || acc.account_name,
              value: acc.id || acc.value,
              group: acc.cloud_provider || 'Other',
            })),
            onSelect: onAccountFilterChange,
            label: 'Account',
            value: accounts
              .filter((acc: any) => selectedAccountId.includes(acc.id || acc.value))
              .map((acc: any) => ({
                label: acc.label || acc.account_name,
                value: acc.id || acc.value,
                group: acc.cloud_provider || 'Other',
              })),
          },
        ]
      : []),

    ...(!isTroubleshootPage && !hideK8sFilters
      ? [
          {
            type: 'dropdown',
            options: namespaceFilter,
            onSelect: onNamespaceFilterChange,
            label: 'Namespace',
            value: selectedNamespace,
          },
          {
            type: 'dropdown',
            options: workloadFilter,
            onSelect: onWorkloadFilterChange,
            label: 'Workload',
            value: selectedWorkload,
          },
        ]
      : isK8sFilterVisible
      ? [
          {
            type: 'dropdown',
            options: namespaceFilter,
            onSelect: onNamespaceFilterChange,
            label: 'Namespace',
            value: selectedNamespace,
            isOptionsLoading: isOptionsLoading.namespace,
          },
        ]
      : isCloudFilterVisible
      ? [
          {
            type: 'dropdown',
            enabled: true,
            options: ensureSelectedInOptions(serviceNamesFilter, selectedServiceName),
            onSelect: onServiceNamesFilterChange,
            label: 'Service Name',
            value: selectedServiceName,
            isOptionsLoading: cloudOptionsLoading.namespace,
          },
        ]
      : []),
    {
      type: 'multi-dropdown',
      options: aggregationKeyFilter,
      onSelect: onAggregationKeyFilterChange,
      label: 'Event Type',
      value: selectedAggregationKey,
      isOptionsLoading: isOptionsLoading.aggregationKey,
    },
    {
      type: 'multi-dropdown',
      enabled: true,
      options: sourceFilter,
      onSelect: onSourceFilterChange,
      label: 'Source',
      value: selectedSource,
      isOptionsLoading: isOptionsLoading.source,
    },
    ...(groupEventType === 'event_type' || groupEventType === 'fingerprint' || groupEventType === 'app'
      ? [
          {
            type: 'dropdown',
            enabled: true,
            options: [
              { value: 'HIGH', label: 'High' },
              { value: 'MEDIUM', label: 'Medium' },
              { value: 'DEBUG', label: 'Debug' },
              { value: 'LOW', label: 'Low' },
              { value: 'INFO', label: 'Info' },
            ],
            onSelect: (e: any) => {
              setSelectedPriority(e.target.value);
              setCurrentPage(1);
              applyFiltersOnRouter(router, { eventPriority: e.target.value });
              writePersistedFilters(persistKey, { priority: e.target.value });
            },
            label: 'Source Severity',
            value: selectedPriority,
          },
          {
            type: 'dropdown',
            enabled: true,
            options: ALERT_STATUS_OPTIONS.map(({ value, label }) => ({ value, label })),
            onSelect: (e: any) => {
              setSelectedStatus(e.target.value);
              setCurrentPage(1);
              applyFiltersOnRouter(router, { eventStatus: e.target.value });
              writePersistedFilters(persistKey, { status: e.target.value });
            },
            label: 'Status',
            value: selectedStatus,
          },
        ]
      : []),
    ...(groupEventType === 'fingerprint'
      ? [
          {
            type: 'dropdown',
            enabled: true,
            options: [
              { value: 'P0', label: 'P0' },
              { value: 'P1', label: 'P1' },
              { value: 'P2', label: 'P2' },
              { value: 'P3', label: 'P3' },
              { value: 'P0,P1', label: 'P0–P1 (urgent)' },
            ],
            onSelect: (e: any) => {
              const next = e?.target?.value || '';
              setSelectedNbPriority(next);
              setCurrentPage(1);
              applyFiltersOnRouter(router, { eventComputedPriority: next });
              writePersistedFilters(persistKey, { computedPriority: next });
            },
            label: 'Triage Priority',
            value: selectedNbPriority,
          },
          {
            type: 'dropdown',
            enabled: true,
            options: [
              { value: 'all', label: 'All Issues' },
              { value: 'new', label: 'New Issues' },
              { value: 'recurring', label: 'Recurring Issues' },
            ],
            onSelect: (e: any) => {
              setSelectedIssueType(e.target.value);
              setCurrentPage(1);
              applyFiltersOnRouter(router, { issueType: e.target.value === 'all' ? '' : e.target.value });
            },
            label: 'Issue Type',
            value: selectedIssueType,
          },
        ]
      : []),
    {
      type: 'dropdown',
      enabled: true,
      options: sortByOptions,
      onSelect: onSortByChange,
      label: 'Sort By',
      value: sortConfig.name,
    },
    {
      type: 'multi-dropdown',
      enabled: true,
      options: nbStatusFilter,
      onSelect: (_e: any, value: any) => {
        const next = value || [];
        setSelectedNBStatus(next);
        setCurrentPage(1);
        applyFiltersOnRouter(router, { nbStatus: next.map((v: any) => v.value).join(',') });
        writePersistedFilters(persistKey, { nbStatus: next.map((v: any) => v.value) });
      },
      label: 'Triage Status',
      value: selectedNBStatus,
      isOptionsLoading: isOptionsLoading.nbStatus,
    },
  ];

  return (
    <>
      <ListingLayout id='Grouped Applications'>
        {!hideToolbar && (
          <ListingLayout.Toolbar
            actions={
              <Box sx={{ display: 'flex', alignItems: 'center', gap: ds.space[2] }}>
                {!hideScopeFilters && (
                  <CustomDateTimeRangePicker
                    passedSelectedDateTime={{
                      startTime: selectedDateRange.startDate,
                      endTime: selectedDateRange.endDate,
                      shortcutClickTime: 0,
                    }}
                    onChange={({ selection }: { selection: { startTime: number; endTime: number; shortcutClickTime: number } }) =>
                      handleDateRangeChange(selection)
                    }
                  />
                )}
                {canGroup && (
                  <ToggleGroup
                    id='triage-inbox-view'
                    selection='single'
                    size='sm'
                    ariaLabel='Triage Inbox view'
                    value={inboxView}
                    onChange={(v: string) => {
                      setInboxView(v === 'flat' ? 'flat' : 'grouped');
                      setCurrentPage(1);
                    }}
                    options={INBOX_VIEW_OPTIONS}
                  />
                )}
                <DownloadButton id='triage-inbox-download' size='sm' onClick={() => ({ tableId: componentId, fileName: `${componentId}.csv` })} />
              </Box>
            }
          >
            <SearchInput
              id='filter-search-grouped-events'
              label='Search alert, resource or message'
              value={searchText}
              onChange={(next: string) => {
                // Clearing the field by hand (not via the X) should drop the applied filter.
                if (searchText.trim() !== '' && next.trim() === '') {
                  applySearch('');
                }
                setSearchText(next);
              }}
              onEnterPress={() => applySearch(searchText.trim())}
              // SearchInput's X calls onChange('') first, which already drops the applied filter.
              onClear={() => setSearchText('')}
            />
            <LabelFilter
              idPrefix='filter-grouped-events'
              accountIds={selectedAccountId}
              startDate={selectedDateRange.startDate}
              endDate={selectedDateRange.endDate}
              labelFilter={appliedLabelText}
              onChange={applyLabelFilter}
            />
            {filterDropdownsLegacyShape.map((opt: any, idx: number) => (
              <FilterDropdown
                key={`${opt.label || 'filter'}-${idx}`}
                id={`filter-${(opt.label || `filter-${idx}`).toString().replace(/\s+/g, '-').toLowerCase()}`}
                label={opt.label}
                multiple={opt.type === 'multi-dropdown'}
                grouped={!!opt.grouped}
                groupIcon={opt.groupIcon}
                selectionWithinGroup={!!opt.selectionWithinGroup}
                options={opt.options || []}
                value={opt.value}
                onSelect={opt.onSelect}
                isOptionsLoading={opt.isOptionsLoading}
              />
            ))}
          </ListingLayout.Toolbar>
        )}
        <ListingLayout.Body>
          <KubernetesTable
            id={componentId}
            headers={headers}
            loading={loading}
            data={tableData}
            rowsPerPage={perPage}
            totalRows={totalRows}
            onPageChange={(e: number, limit: number) => {
              setCurrentPage(e);
              setPerPage(limit);
            }}
            pageNumber={currentPage}
            sort={sortConfig}
            onSortChange={handleSortChange}
            tableHeadingCenter={['Source Severity']}
            showExpandable
            expandable={{
              // Per-row tab order: rows in an alert group open on Grouped
              // Alerts; ungrouped rows open on their occurrences instead of an
              // empty group message (#34655).
              tabs: (dq: any) => {
                // The table passes the row's merged drilldownQuery here.
                if (groupEventType !== 'fingerprint') {
                  return [{ text: 'Events', key: 'events' }];
                }
                // Triage Inbox: every row opens the same way (cause line + compact alert rows),
                // whether it is an incident, an alert group or one alert; all events stay a tab away.
                if (isTroubleshootPage && !incidentId) {
                  return [
                    {
                      text: dq?.incidentId ? 'Incident' : dq?.hasAlertGroup ? 'Alert group' : 'Alert',
                      key: 'inbox-row',
                      componentFn: (_opt: any, q: any) => (
                        <InboxRowPanel
                          incidentId={q.incidentId}
                          groupEventId={q.groupLeaderId || q.latestEventId}
                          hasAlertGroup={q.hasAlertGroup}
                          fingerprint={q.fingerprint?.[0]}
                          accountId={q.accountId}
                          startTime={q.startTime}
                          endTime={q.endTime}
                        />
                      ),
                    },
                    { text: 'All events', key: 'events' },
                  ];
                }
                const eventsTab = { text: 'Events', key: 'events' };
                const groupedTab = {
                  text: 'Grouped Alerts',
                  key: 'incident-members',
                  componentFn: (_opt: any, q: any) => <IncidentGroupDrilldown eventId={q.groupLeaderId || q.latestEventId} accountId={q.accountId} />,
                };
                return dq?.hasAlertGroup ? [groupedTab, eventsTab] : [eventsTab, groupedTab];
              },
            }}
          />
        </ListingLayout.Body>
      </ListingLayout>

      {/* Event Classify Modal */}
      {selectedEventForClassify && (
        <EventClassifyModal
          open={classifyModalOpen}
          handleClose={handleClassifyClose}
          event={selectedEventForClassify}
          onSuccess={handleClassifySuccess}
          defaultClassification={defaultClassification}
        />
      )}

      {/* Ticket Create Modal */}
      <TicketCreatePopupForm
        open={isTicketCreateFormOpen}
        handleClose={closeTicketCreateForm}
        onClose={closeTicketCreateForm}
        onSuccess={handleTicketSuccess}
        onFailure={handleTicketFailure}
        ticketData={{
          subject: 'Investigate Event - ' + (ticketData?.latest_title || ticketData?.aggregation_key || ''),
          description: getTicketDescription(ticketData),
          accountId: ticketData?.account_id,
        }}
        ticketUrl={{ url: `/investigate?id=${ticketData?.latest_event_id}&accountId=${ticketData?.account_id}` }}
        reference={{
          id: ticketData?.fingerprint,
          type: 'kubernetes',
        }}
      />
    </>
  );
};

export default KubernetesGroupedEventsTable;
