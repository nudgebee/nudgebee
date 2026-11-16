import { Box } from '@mui/material';
import { useEffect, useRef, useState, type ReactNode } from 'react';
import { useRouter } from 'next/router';
import { applyFiltersOnRouter } from '@lib/router';
import apiCloudAccount from '@api1/cloud-account';
import { ListingLayout } from '@ui/ListingLayout';
import FilterDropdown from '@ui/FilterDropdown';
import SearchInput from '@ui/SearchInput';
import CustomDateTimeRangePicker from '@shared/widgets/CustomDateTimeRangePicker';
import DownloadButton from '@shared/buttons/DownloadButton';
import CustomTable from '@shared/tables/CustomTable';
import { Button as DsButton } from '@ui/Button';
import { DropdownMenu as DsDropdownMenu } from '@ui/DropdownMenu';
import { SeverityIcon as DsSeverityIcon } from '@ui/SeverityIcon';
import { ds } from 'src/utils/colors';
import MoreVertIcon from '@mui/icons-material/MoreVert';
import HelpBeeModal from '@components/helpbee';
import { getLast7Days } from '@lib/datetime';
import type { ICustomTableRow } from './ec2/types';
import ClusterNameWithRegion from '@components/k8s/common/ClusterNameWithRegion';
import Text from '@shared/format/Text';
import Datetime from '@shared/format/Datetime';
import { useEventCloudFilter } from '@hooks/useCloudFilters';
import { syncFilterFromQuery, toSeverityLevel } from '@utils/common';
import { FiArrowRight } from 'react-icons/fi';
import { MdOutlineCategory } from 'react-icons/md';
import NBStatusBadge from '@shared/widgets/NBStatusBadge';
import AlertStatusBadge from '@shared/widgets/AlertStatusBadge';
import k8sApi from '@api1/kubernetes';
import { usePagination } from '@hooks/usePagination';
import { canCreateTicket, hasWriteAccess, getUserSession } from '@lib/auth';
import { TicketsIcon, infoIcon } from '@assets';
import ticketsApi from '@api1/tickets';
import TicketCreatePopupForm from '@components/tickets/TicketCreatePopupForm';
import EventClassifyModal, { type ClassifyUpdate } from '@components/events/EventClassifyModal';
import RecordOnlyChip from '@components/events/RecordOnlyChip';
import { toast as snackbar } from '@ui/Toast';
import TriageScore from '@shared/widgets/TriageScore';
import NotificationsPausedBadge from '@shared/widgets/NotificationsPausedBadge';
import WorkflowIcon from '@assets/WorkflowIcon';
import Tooltip from '@ui/Tooltip';
import TicketLink from '@shared/links/TicketLink';
import { TRIAGE_SCORE_INFO, getTriageStatusTooltip } from '@api1/triage';
import SafeIcon from '@shared/icons/SafeIcon';

// The Triage Status tooltip links to this account's own Triage Rules tab (where Create Rule lives).
const getTableColumns = (accountId?: string) => [
  {
    name: 'Triage Score',
    width: '9%',
    info: TRIAGE_SCORE_INFO,
  },
  {
    name: 'Source Severity',
    width: '9%',
    info: "The original urgency level assigned by the source monitoring/alerting system, based on that tool's built-in rules or your configured thresholds",
  },
  {
    name: 'Application',
    width: '14%',
    info: 'The resource or workload this event belongs to.',
  },
  {
    name: 'Event',
    width: '28%',
    info: 'The type of alert or event reported by the source system.',
  },
  {
    name: 'Alert Status',
    width: '10%',
    info: 'Current alert state from your source system. Reflects whether the alert is still firing.',
  },
  {
    name: 'Triage Status',
    width: '9%',
    component: (
      <Tooltip
        variant='interactive'
        title='Triage Status'
        desc="Your team's response to this issue. Update it as you investigate, escalate, or resolve. To handle matching issues automatically, go to"
        linkText='Triage Rules →'
        linkUrl={accountId ? `/cloud-account/details/${accountId}#events/triage-rules` : '/troubleshoot#all-events/triage-rules'}
        placement='top'
      >
        <Box component='span' sx={{ cursor: 'default', display: 'inline-flex', alignItems: 'center', gap: ds.space[1] }}>
          Triage Status
          <Box component='span' sx={{ position: 'relative', top: ds.space[0], opacity: '50%' }}>
            <SafeIcon src={infoIcon} alt='info' width={12} height={14} />
          </Box>
        </Box>
      </Tooltip>
    ),
  },
  { name: '', width: '11%' },
];

const getValidParam = (param: any, defaultValue = ''): string => {
  if (!param || param === 'undefined' || param === 'null' || param === '') {
    return defaultValue;
  }
  return String(param);
};

const parseSubjectName = (item: any): string | undefined => {
  if (item.subject_name) return item.subject_name;

  let evidence = item.evidences;
  if (typeof evidence !== 'string') return undefined;

  try {
    evidence = JSON.parse(evidence);
    if (evidence?.length > 0 && evidence[0].type === 'json') {
      const evidenceData = JSON.parse(evidence[0].data);
      let name = evidenceData?.resources?.[0]?.['ARN'];
      if (name?.startsWith('arn:aws')) {
        const parts = name.split(':');
        name = parts[parts.length - 1];
      }
      return name;
    }
  } catch (error) {
    console.error(error);
  }

  return undefined;
};

const isCrashMessage = (msg: string): boolean => msg.includes('CRASHED') || msg.includes('crash') || msg.includes('DOWN');

const extractCFCrashFromEvidences = (evidences: any[]): string => {
  // Check process_stats evidence for crash insights (e.g. "WARNING: 2 instances in CRASHED state")
  const processStats = evidences.find((e: any) => e?.additional_info?.action_type === 'process_stats');
  const insights = Array.isArray(processStats?.insight) ? processStats.insight : [];
  for (const ins of insights) {
    const msg = typeof ins === 'string' ? ins : ins?.message;
    if (msg && isCrashMessage(msg)) return msg;
  }

  // Fall back to raw event for exit_description/reason
  if (evidences[0]?.type === 'json') {
    const rawData = typeof evidences[0].data === 'string' ? JSON.parse(evidences[0].data) : evidences[0].data;
    return rawData?.exit_description || rawData?.reason || '';
  }
  return '';
};

const CloudAccountEvents = (props: {
  accountId: string | undefined;
  serviceName: string | undefined;
  subjectName: string | undefined;
  subjectType?: string | string[];
  stickyColumnIndex?: any;
  tableHeadingCenter?: any;
  heading?: string;
}) => {
  const router = useRouter();
  const [events, setEvents] = useState<ICustomTableRow[][]>([]);
  const [eventsCount, setEventsCount] = useState(0);
  const [selectedSeverity, setSelectedSeverity] = useState(() => getValidParam(router?.query?.eventPriority));
  const [selectedEventName, setSelectedEventName] = useState(() => getValidParam(router?.query?.eventAggregationKey));
  const [selectedSource, setSelectedSource] = useState<{ label: string; value: string }[]>([]);
  const [selectedStatus, setSelectedStatus] = useState(() => getValidParam(router?.query?.eventStatus));
  const [selectedNbPriority, setSelectedNbPriority] = useState(() => getValidParam(router?.query?.eventNbPriority));
  // Free-text message search. Raw input vs the applied value that actually drives
  // the refetch (the listEvents dep), seeded from the URL so the filter survives
  // reload / share.
  // router.query value can be an array when the URL carries duplicate keys
  // (?messageSearch=a&messageSearch=b); normalize to the first entry so a later
  // `.trim()` can't throw.
  const messageSearchParam = router?.query?.messageSearch;
  const initialMessageSearch = getValidParam(Array.isArray(messageSearchParam) ? messageSearchParam[0] : messageSearchParam);
  const [searchByMessage, setSearchByMessage] = useState<string>(initialMessageSearch);
  const [appliedSearchByMessage, setAppliedSearchByMessage] = useState<string>(initialMessageSearch);
  const [selectedDateRange, setSelectedDateRange] = useState<any>(() => {
    const startParam = Number(router?.query?.start_time);
    const endParam = Number(router?.query?.end_time);
    return {
      startDate: startParam || getLast7Days().getTime(),
      endDate: endParam || new Date().getTime(),
    };
  });

  const [isHelpBeeOpen, setIsHelpBeeOpen] = useState(false);
  const [loading, setLoading] = useState(false);
  const { page, rowsPerPage, changePage, setPage } = usePagination(10);
  const [_isSnackBarOpen, _setIsSnackBarOpen] = useState(false);
  const [isTicketCreateFormOpen, setIsTicketCreateFormOpen] = useState(false);
  const [ticketData, setTicketData] = useState<any>({});
  const [isClassifyModalOpen, setIsClassifyModalOpen] = useState(false);
  const [selectedEvent, setSelectedEvent] = useState<any>(null);

  const rawEventsRef = useRef<any[]>([]);
  const ticketReferenceMapRef = useRef<Map<string, any>>(new Map());
  const buildRowDataRef = useRef<((evts: any[], map: Map<string, any>) => ICustomTableRow[][]) | null>(null);
  // event id -> who manually closed it and why, prefetched below alongside
  // the ticket badges. Read directly by mapEventToRow's Alert Status cell
  // (see KubernetesEvents.jsx's identical pattern).
  const closedByMapRef = useRef<Map<string, { name: string; reasonCode?: string; reasonText?: string; evidenceUrl?: string }>>(new Map());

  const cloudAccountEventsTable = 'cloudaccount-events';
  const _showEllipsis = true;

  const { severityFilterType, eventNamesFilter, sourceFilter, statusFilter, nbStatusFilter } = useEventCloudFilter(
    props.accountId as string,
    { subjectNamespace: props?.serviceName },
    {
      startTime: new Date(selectedDateRange.startDate).toISOString(),
      endTime: new Date(selectedDateRange.endDate).toISOString(),
      timeColumn: 'starts_at',
    }
  );

  const [selectedNbStatus, setSelectedNbStatus] = useState<Array<{ value: string }>>([]);

  // Intentionally depends only on sourceFilter (not router?.query?.source).
  // Purpose: initialize selectedSource once from the URL query when filter options first load.
  // Omitting router?.query?.source from deps prevents a re-run loop:
  // onSourceFilterChange → applyFiltersOnRouter updates the query → useEffect would fire again
  // even though state is already correct. After initialization, the handler owns the state.
  useEffect(() => {
    setSelectedSource((prev) => {
      const next = syncFilterFromQuery(sourceFilter, router?.query?.source, (f) => f.value);
      if (prev.length === next.length && prev.every((item, i) => item?.value === next[i]?.value)) return prev;
      return next;
    });
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [sourceFilter]);

  const onNbStatusFilterChange = (e: React.ChangeEvent<HTMLInputElement>) => {
    const value = e?.target?.value as unknown as Array<{ value: string }> | null;
    setSelectedNbStatus(value || []);
    setPage(0);
  };

  const onMenuClick = (menuItem: { id: number }, data: any) => {
    if (menuItem.id === 0) {
      setTicketData(data);
      setIsTicketCreateFormOpen(true);
    } else if (menuItem.id === 1) {
      setSelectedEvent({
        id: data.id,
        title: data.title,
        fingerprint: data.fingerprint,
        accountId: data.account_id || props.accountId,
      });
      setIsClassifyModalOpen(true);
    } else if (menuItem.id === 2) {
      const accountId = data.account_id || props.accountId;
      const params = new URLSearchParams({ accountId, returnUrl: router.asPath });
      if (data.aggregation_key) params.set('eventType', data.aggregation_key);
      if (data.priority) params.set('eventPriority', data.priority);
      if (data.source) params.set('eventSource', data.source);
      if (accountId) params.set('eventCluster', accountId);
      if (data.subject_namespace) params.set('eventNamespace', data.subject_namespace);
      router.push(`/automation/new?${params.toString()}`);
    }
  };

  const onSeverityFilterChange = (e: React.ChangeEvent<HTMLInputElement>) => {
    setSelectedSeverity(e?.target?.value || '');
    applyFiltersOnRouter(router, { eventPriority: e?.target?.value });
    setPage(0);
  };

  const onSourceFilterChange = (e: any) => {
    const value: { label: string; value: string }[] = e?.target?.value ?? [];
    setSelectedSource(value);
    applyFiltersOnRouter(router, { source: value.map((s) => s.value).join(',') });
    setPage(0);
  };

  const onEventNamesFilterChange = (e: React.ChangeEvent<HTMLInputElement>) => {
    setSelectedEventName(e?.target?.value || '');
    applyFiltersOnRouter(router, { eventAggregationKey: e?.target?.value });
    setPage(0);
  };

  const onStatusFilterChange = (e: React.ChangeEvent<HTMLInputElement>) => {
    setSelectedStatus(e?.target?.value || '');
    applyFiltersOnRouter(router, { eventStatus: e?.target?.value });
    setPage(0);
  };

  const onNbPriorityFilterChange = (value: string) => {
    setSelectedNbPriority(value);
    applyFiltersOnRouter(router, { eventNbPriority: value || undefined });
    setPage(0);
  };

  const onSearchMessageChange = (next: string) => {
    // Clearing the field by hand (not via the X) should drop the applied filter
    // and the URL param so it doesn't re-apply on reload.
    if (searchByMessage.trim() !== '' && next.trim() === '') {
      setAppliedSearchByMessage('');
      applyFiltersOnRouter(router, { messageSearch: '' });
      setPage(0);
    }
    setSearchByMessage(next);
  };

  const onSearchMessageEnter = () => {
    setAppliedSearchByMessage(searchByMessage);
    applyFiltersOnRouter(router, { messageSearch: searchByMessage || '' });
    setPage(0);
  };

  const onSearchMessageClear = () => {
    setSearchByMessage('');
    setAppliedSearchByMessage('');
    applyFiltersOnRouter(router, { messageSearch: '' });
    setPage(0);
  };

  const getMenuItems = (item: any, disableTicket: boolean) => {
    const accountId = item.account_id || props.accountId;
    const MENU_ITEMS: Array<{ icon?: any; reactIcon?: ReactNode; label: string; id: number; disabled?: boolean }> = [];
    // Create Ticket is allowed for read-only roles too — the backend `tickets_create`
    // action authorizes *_readonly roles, so this is gated on read access, not write
    // (@lib/auth#canCreateTicket, #40211). Classify / Create Automation are genuine
    // mutations and stay write-gated.
    if (canCreateTicket(accountId)) {
      MENU_ITEMS.push({
        icon: TicketsIcon,
        label: 'Create Ticket',
        id: 0,
        disabled: disableTicket,
      });
    }
    if (hasWriteAccess(accountId)) {
      MENU_ITEMS.push(
        {
          reactIcon: <MdOutlineCategory color={ds.gray[600]} size={14} />,
          label: 'Classify',
          id: 1,
        },
        {
          icon: WorkflowIcon,
          label: 'Create Automation',
          id: 2,
        }
      );
    }
    return MENU_ITEMS;
  };

  const extractCrashDetail = (item: any): string => {
    if (item.source !== 'cloudfoundry' || !item.evidences) return '';
    try {
      const evidences = typeof item.evidences === 'string' ? JSON.parse(item.evidences) : item.evidences;
      if (!Array.isArray(evidences) || !evidences.length) return '';
      return extractCFCrashFromEvidences(evidences);
    } catch (e) {
      console.error('Error parsing evidences: ', e);
      return '';
    }
  };

  const handlePriorityChange = (eventId: string, newPriority: string | null, newScore?: number | null, newFactors?: unknown) => {
    rawEventsRef.current = rawEventsRef.current.map((e: any) =>
      e.id === eventId
        ? {
            ...e,
            computed_priority: newPriority,
            ...(newScore !== undefined ? { computed_score: newScore } : {}),
            ...(newFactors !== undefined ? { score_factors: newFactors } : {}),
          }
        : e
    );
    setEvents(rawEventsRef.current.map((item: any) => mapEventToRow(item, ticketReferenceMapRef.current)));
  };

  const handleToggleEventStatus = async (
    eventId: string,
    newStatus: string,
    details: { reasonCode: string; reasonText?: string; evidenceUrl?: string }
  ) => {
    try {
      await k8sApi.updateEventStatus(eventId, newStatus, details);
      rawEventsRef.current = rawEventsRef.current.map((e: any) => (e.id === eventId ? { ...e, status: newStatus } : e));
      if (newStatus === 'CLOSED') {
        const closerName = getUserSession()?.user?.name || getUserSession()?.user?.email;
        if (closerName) {
          closedByMapRef.current.set(eventId, {
            name: closerName,
            reasonCode: details?.reasonCode,
            reasonText: details?.reasonText,
            evidenceUrl: details?.evidenceUrl,
          });
        }
      } else {
        closedByMapRef.current.delete(eventId);
      }
      setEvents(rawEventsRef.current.map((item: any) => mapEventToRow(item, ticketReferenceMapRef.current)));
      snackbar.success(newStatus === 'CLOSED' ? 'Event closed' : 'Event opened');
    } catch (_error) {
      snackbar.error(newStatus === 'CLOSED' ? 'Failed to close event' : 'Failed to open event');
    }
  };

  const mapEventToRow = (item: any, ticketReferenceMap: Map<string, any>): ICustomTableRow[] => {
    const subjectName = parseSubjectName(item);
    const rowData: ICustomTableRow[] = [];

    rowData.push({
      component: (
        <Box sx={{ display: 'flex', flexDirection: 'column', alignItems: 'flex-start', gap: ds.space[1] }}>
          <TriageScore
            score={item.computed_score}
            priority={item.computed_priority}
            scoreFactors={item.score_factors}
            confidence={item.score_confidence != null ? parseFloat(item.score_confidence) : undefined}
            eventId={item.id}
            accountId={item.account_id || props.accountId}
            canWrite={hasWriteAccess(item.account_id || props.accountId)}
            onChanged={(newPriority, newScore, newFactors) => handlePriorityChange(item.id, newPriority, newScore, newFactors)}
          />
          <NotificationsPausedBadge scoreFactors={item.score_factors} size='compact' />
        </Box>
      ),
      data: item.computed_priority,
    });

    // Severity + Occurrence time merged
    rowData.push({
      component: (
        <Box sx={{ display: 'flex', flexDirection: 'column', alignItems: 'center', gap: 0 }}>
          <DsSeverityIcon level={toSeverityLevel(item.priority)} aria-label={`Severity: ${item.priority || 'unknown'}`} />
          <Datetime value={item.starts_at} sx={{ fontSize: ds.text.caption }} />
        </Box>
      ),
      data: item.priority,
    });

    rowData.push({
      component: (
        <Box sx={{ minWidth: ds.space.mul(0, 60) }}>
          <Box sx={{ display: 'flex', alignItems: 'center', gap: ds.space[2] }}>
            <Text showAutoEllipsis value={subjectName} />
            <RecordOnlyChip event={item} />
          </Box>
          {item.subject_namespace && <Text value={`service: ${item.subject_namespace}`} secondaryText />}
        </Box>
      ),
    });

    const crashDetail = extractCrashDetail(item);

    // Event + Message merged (Event as primary, Message as sub-text)
    rowData.push({
      component: (
        <Box sx={{ minWidth: ds.space.mul(0, 60) }}>
          <Text showAutoEllipsis value={item.aggregation_key} />
          {ClusterNameWithRegion({
            name: item.title,
            showAutoEllipsis: true,
            maxWidth: '100%',
            hideIcon: true,
            font: ds.text.caption,
            sx: { fontStyle: 'italic', color: ds.gray[600] },
          })}
          {crashDetail && <Text value={crashDetail} secondaryText sx={{ fontSize: ds.text.caption, color: ds.red[600], mt: 'var(--ds-space-1)' }} />}
          {ticketReferenceMap.has(item.fingerprint) && (
            <TicketLink
              ticketURL={ticketReferenceMap.get(item.fingerprint)?.url || ''}
              ticketID={ticketReferenceMap.get(item.fingerprint)?.ticket_id || ''}
            />
          )}
        </Box>
      ),
      drilldownQuery: { event: item },
      data: item.aggregation_key,
    });

    // Alert Status + Source merged (Status as primary, Source as secondary)
    rowData.push({
      component: (
        <Box sx={{ display: 'flex', flexDirection: 'column', alignItems: 'center' }}>
          <AlertStatusBadge
            eventId={item.id}
            status={item?.status}
            canToggle={hasWriteAccess(item.account_id || props.accountId)}
            closedByName={closedByMapRef.current.get(item.id)?.name}
            closedReasonCode={closedByMapRef.current.get(item.id)?.reasonCode}
            closedReasonText={closedByMapRef.current.get(item.id)?.reasonText}
            closedEvidenceUrl={closedByMapRef.current.get(item.id)?.evidenceUrl}
            onToggle={handleToggleEventStatus}
          />
          <Text value={item.source?.replace('AWS_', '')} secondaryText sx={{ fontSize: ds.text.caption, mt: 'var(--ds-space-1)' }} />
        </Box>
      ),
    });

    rowData.push({
      component: (
        <NBStatusBadge
          eventId={item.id}
          currentStatus={item?.nb_status || 'OPEN'}
          snoozedUntil={item?.snoozed_until}
          onStatusChange={() => listCloudAccountEvents()}
          onCreateTicket={() => {
            setTicketData(item);
            setIsTicketCreateFormOpen(true);
          }}
          disableSnoozeTooltip
          tooltipTitle={getTriageStatusTooltip(item?.nb_status || 'OPEN', item?.snoozed_until)}
        />
      ),
      data: item?.nb_status,
    });

    const menuItemsConfig = getMenuItems(item, ticketReferenceMap.has(item.fingerprint));
    rowData.push({
      component: (
        <Box display={'flex'} flexDirection={'row'} alignItems={'center'} gap={ds.space[1]} justifyContent={'flex-start'}>
          <DsButton
            tone='secondary'
            size='xs'
            trailingAccent={<FiArrowRight />}
            href={`/investigate?id=${item.id}&accountId=${props?.accountId}`}
            data-testid={item.is_investigated ? 'view-analysis-btn' : 'investigate-btn'}
          >
            {item.is_investigated ? 'View Analysis' : 'Investigate'}
          </DsButton>
          {menuItemsConfig && menuItemsConfig.length > 0 && (
            <DsDropdownMenu
              align='end'
              size='sm'
              disablePortal={false}
              items={menuItemsConfig.map((m) => ({
                id: `events-action-${item.id}-${m.id}`,
                label: m.label,
                icon: m.reactIcon ?? (m.icon ? <SafeIcon src={m.icon} alt='' width={14} height={14} /> : undefined),
                disabled: m.disabled,
                onSelect: () => onMenuClick({ id: m.id }, item),
              }))}
              trigger={<DsButton tone='ghost' size='xs' composition='icon-only' aria-label='More actions' icon={<MoreVertIcon />} />}
            />
          )}
        </Box>
      ),
    });

    return rowData;
  };

  const listCloudAccountEvents = (isCancelled: () => boolean = () => false) => {
    setLoading(true);

    apiCloudAccount
      .listEvents(
        {
          accountId: props?.accountId as string,
          subjectNamespace: props?.serviceName,
          startDate: new Date(selectedDateRange.startDate),
          endDate: new Date(selectedDateRange.endDate),
          aggregationKey: selectedEventName,
          subjectName: props?.subjectName,
          subjectType: props?.subjectType,
          priority: selectedSeverity,
          source: selectedSource.map((s) => s.value),
          status: selectedStatus,
          nbPriority: selectedNbPriority || undefined,
          nbStatus: selectedNbStatus.length > 0 ? selectedNbStatus.map((s) => s?.value) : undefined,
          messageSearch: appliedSearchByMessage || undefined,
        },
        rowsPerPage,
        page * rowsPerPage
      )
      .then(async (res: any) => {
        if (isCancelled()) return;
        const events = res.data?.events || [];
        const totalCount = res.data?.events_aggregate?.aggregate?.count ?? 0;

        if (events.length === 0) {
          setEvents([]);
          setEventsCount(0);
          setLoading(false);
          return;
        }

        // Render rows now; ticket badges and "Closed by" data are non-blocking
        // second passes below.
        rawEventsRef.current = events;
        ticketReferenceMapRef.current = new Map();
        closedByMapRef.current = new Map();
        buildRowDataRef.current = (evts: any[], map: Map<string, any>) => evts.map((item: any) => mapEventToRow(item, map));
        setEvents(events.map((item: any) => mapEventToRow(item, ticketReferenceMapRef.current)));
        setEventsCount(totalCount);
        setLoading(false);

        const closedEventIds = events.filter((item: any) => item.status === 'CLOSED').map((item: any) => item.id);
        if (closedEventIds.length) {
          k8sApi
            .getEventStatusChanges(closedEventIds)
            .then((changes: any[]) => {
              if (isCancelled()) return;
              const closedByMap = new Map<string, { name: string; reasonCode?: string; reasonText?: string; evidenceUrl?: string }>();
              (changes || []).forEach((change) => {
                if (change.event_id && change.changed_by_name) {
                  closedByMap.set(change.event_id, {
                    name: change.changed_by_name,
                    reasonCode: change.reason_code,
                    reasonText: change.reason_text,
                    evidenceUrl: change.evidence_url,
                  });
                }
              });
              closedByMapRef.current = closedByMap;
              setEvents(events.map((item: any) => mapEventToRow(item, ticketReferenceMapRef.current)));
            })
            .catch(() => {
              // Non-critical: the badge just falls back to no reopen option.
            });
        }

        const uniqueReferenceIds = new Set();
        events.forEach((item: any) => {
          if (item.fingerprint) {
            uniqueReferenceIds.add(item.fingerprint);
          }
        });
        const references: any = Array.from(uniqueReferenceIds);
        if (references.length === 0) return;

        try {
          const ticketRes: any = await ticketsApi.listTicketsSummary({ reference_id: references });
          if (isCancelled()) return;

          const ticketReferenceMap = new Map();
          ticketRes?.data?.tickets?.forEach((element: any) => {
            ticketReferenceMap.set(element.reference_id, element);
          });
          ticketReferenceMapRef.current = ticketReferenceMap;
          setEvents(events.map((item: any) => mapEventToRow(item, ticketReferenceMap)));
        } catch (err) {
          console.error('Error fetching ticket summaries', err);
        }
      })
      .catch(() => {
        if (!isCancelled()) setLoading(false);
      });
  };

  useEffect(() => {
    if (!props?.accountId) {
      return;
    }
    let cancelled = false;
    listCloudAccountEvents(() => cancelled);
    return () => {
      cancelled = true;
    };
  }, [
    props?.accountId,
    page,
    rowsPerPage,
    selectedSeverity,
    selectedDateRange,
    selectedEventName,
    selectedSource,
    selectedStatus,
    selectedNbPriority,
    selectedNbStatus,
    appliedSearchByMessage,
    props?.subjectName,
    props.subjectType,
    props?.serviceName,
  ]);

  const handleDateRangeChange = (passedSelectedDateTime: any) => {
    setSelectedDateRange({
      startDate: passedSelectedDateTime.startTime,
      endDate: passedSelectedDateTime.endTime,
    });
    setPage(0);
    applyFiltersOnRouter(router, {
      start_time: passedSelectedDateTime.startTime,
      end_time: passedSelectedDateTime.endTime,
    });
  };

  const closeTicketCreateForm = () => {
    setIsTicketCreateFormOpen(false);
  };

  const getTicketDescription = (data: any) => {
    return `**Title**: ${data?.title ?? 'N/A'}
      **Priority**: ${data?.priority ?? 'N/A'}
      **Aggregation Key**: ${data?.aggregation_key ?? 'N/A'}
      **Subject Type**: ${data?.subject_type ?? 'N/A'}
      **Subject Name**: ${data?.subject_name ?? 'N/A'}
      **Subject Namespace**: ${data?.subject_namespace ?? 'N/A'}
      `;
  };

  const handleTicketSuccess = ({ ticketId, url }: { ticketId?: string; url?: string } = {}) => {
    const fingerprint = ticketData?.fingerprint;
    if (!fingerprint || !buildRowDataRef.current) return;
    ticketReferenceMapRef.current.set(fingerprint, { ticket_id: ticketId, url });
    setEvents((prev) => {
      const next = [...prev];
      rawEventsRef.current.forEach((e: any, idx: number) => {
        if (e.fingerprint === fingerprint) {
          next[idx] = buildRowDataRef.current!([rawEventsRef.current[idx]], ticketReferenceMapRef.current)[0];
        }
      });
      return next;
    });
  };

  const handleTicketFailure = (res: any) => {
    snackbar.error(`Failed! ${res}`);
  };

  return (
    <>
      <HelpBeeModal isModalVisible={isHelpBeeOpen} onClose={() => setIsHelpBeeOpen(false)} />
      <TicketCreatePopupForm
        open={isTicketCreateFormOpen}
        handleClose={closeTicketCreateForm}
        onClose={closeTicketCreateForm}
        onSuccess={handleTicketSuccess}
        onFailure={handleTicketFailure}
        ticketData={{
          subject: 'Investigate Event - ' + ticketData?.title,
          description: getTicketDescription(ticketData),
          accountId: ticketData?.account_id,
        }}
        ticketUrl={{ url: `/investigate?id=${ticketData?.id}&accountId=${ticketData?.account_id}` }}
        reference={{
          id: ticketData?.fingerprint,
          type: 'event',
        }}
      />
      {selectedEvent && (
        <EventClassifyModal
          open={isClassifyModalOpen}
          handleClose={() => {
            setIsClassifyModalOpen(false);
            setSelectedEvent(null);
          }}
          event={selectedEvent}
          onSuccess={(update: ClassifyUpdate) => {
            setIsClassifyModalOpen(false);
            setSelectedEvent(null);
            rawEventsRef.current = rawEventsRef.current.map((e: any) =>
              e.id === update.eventId
                ? {
                    ...e,
                    ...(update.newStatus != null ? { nb_status: update.newStatus } : {}),
                    ...(update.newPriority != null ? { computed_priority: update.newPriority } : {}),
                    ...(update.snoozedUntil != null ? { snoozed_until: update.snoozedUntil } : {}),
                  }
                : e
            );
            if (buildRowDataRef.current) {
              setEvents(buildRowDataRef.current(rawEventsRef.current, ticketReferenceMapRef.current));
            }
          }}
        />
      )}
      <ListingLayout id='cloudaccount-events'>
        <ListingLayout.Toolbar
          data-testid={`${cloudAccountEventsTable}-filter-toolbar`}
          actions={
            <>
              <CustomDateTimeRangePicker
                passedSelectedDateTime={{
                  startTime: selectedDateRange.startDate,
                  endTime: selectedDateRange.endDate,
                  shortcutClickTime: 0,
                }}
                onChange={(result: any) => {
                  const val = result?.selection ?? result;
                  if (val) handleDateRangeChange(val);
                }}
              />
              <DownloadButton id={`${cloudAccountEventsTable}-download`} onClick={() => ({ tableId: cloudAccountEventsTable })} />
            </>
          }
        >
          <SearchInput
            id={`${cloudAccountEventsTable}-filter-search-message`}
            label='Search by event'
            value={searchByMessage}
            onChange={onSearchMessageChange}
            onEnterPress={onSearchMessageEnter}
            onClear={onSearchMessageClear}
          />
          <FilterDropdown
            id={`${cloudAccountEventsTable}-filter-event-name`}
            label='Event Name'
            options={eventNamesFilter}
            value={(eventNamesFilter || []).find((o: any) => o.value === selectedEventName) ?? null}
            onSelect={(_e: any, item: any) => onEventNamesFilterChange({ target: { value: item?.value || '' } } as any)}
          />
          <FilterDropdown
            id={`${cloudAccountEventsTable}-filter-severity`}
            label='Source Severity'
            options={(severityFilterType || []).map((s: string) => ({ label: s, value: s }))}
            value={selectedSeverity ? { label: selectedSeverity, value: selectedSeverity } : null}
            onSelect={(_e: any, item: any) => onSeverityFilterChange({ target: { value: item?.value || '' } } as any)}
          />
          <FilterDropdown
            id={`${cloudAccountEventsTable}-filter-triage-priority`}
            label='Triage Priority'
            options={[
              { label: 'P0', value: 'P0' },
              { label: 'P1', value: 'P1' },
              { label: 'P2', value: 'P2' },
              { label: 'P3', value: 'P3' },
            ]}
            value={selectedNbPriority ? { label: selectedNbPriority, value: selectedNbPriority } : null}
            onSelect={(_e: any, item: any) => onNbPriorityFilterChange(item?.value || '')}
          />
          <FilterDropdown
            id={`${cloudAccountEventsTable}-filter-source`}
            label='Source'
            multiple
            options={sourceFilter}
            value={selectedSource}
            onSelect={(_e: any, items: any) => onSourceFilterChange({ target: { value: Array.isArray(items) ? items : [] } })}
          />
          <FilterDropdown
            id={`${cloudAccountEventsTable}-filter-status`}
            label='Status'
            options={statusFilter}
            value={(statusFilter || []).find((o: any) => o.value === selectedStatus) ?? null}
            onSelect={(_e: any, item: any) => onStatusFilterChange({ target: { value: item?.value || '' } } as any)}
          />
          <FilterDropdown
            id={`${cloudAccountEventsTable}-filter-triage-status`}
            label='Triage Status'
            multiple
            options={nbStatusFilter}
            value={selectedNbStatus}
            onSelect={(_e: any, items: any) => onNbStatusFilterChange({ target: { value: Array.isArray(items) ? items : [] } } as any)}
          />
        </ListingLayout.Toolbar>
        <ListingLayout.Body>
          <CustomTable
            id={cloudAccountEventsTable}
            headers={getTableColumns(props.accountId)}
            tableData={events}
            rowsPerPage={rowsPerPage}
            onPageChange={changePage}
            totalRows={eventsCount}
            loading={loading}
            showExpandable={false}
            pageNumber={page + 1}
            tableHeadingCenter={props.tableHeadingCenter || ['Source Severity', 'Alert Status']}
            stickyColumnIndex={props.stickyColumnIndex}
          />
        </ListingLayout.Body>
      </ListingLayout>
    </>
  );
};
export default CloudAccountEvents;
