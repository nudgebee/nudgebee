import React, { useEffect, useRef, useState } from 'react';
import k8sApi from '@api1/kubernetes';
import ticketsApi from '@api1/tickets';
import KubernetesTable2 from '@components/k8s/common/KubernetesTable2';
import { ListingLayout } from '@ui/ListingLayout';
import FilterDropdown from '@ui/FilterDropdown';
import CustomDateTimeRangePicker from '@shared/widgets/CustomDateTimeRangePicker';
import DownloadButton from '@shared/buttons/DownloadButton';
import { type WorkloadObject, extractNamespaceAndApplication, extractWorkloadName, parseHttpResponseBodyMessage } from 'src/utils/common';
import ErrorOutlineRoundedIcon from '@mui/icons-material/ErrorOutlineRounded';
import Text from '@shared/format/Text';
import ThreeDotsMenu from '@shared/ds/ThreeDotsMenu';
import TicketCreatePopupForm from '@components/tickets/TicketCreatePopupForm';
import { TicketsIcon } from '@assets';
import { DEFAULT_TITLE, getNubiIconUrl } from '@hooks/useTenantBranding';
import { getAllowedNamespaces } from '@lib/auth';
import { Box } from '@mui/material';
import { Switch } from '@ui/Switch';
import { Chip } from '@ui/Chip';
import { EmptyState } from '@ui/EmptyState';
import { useData } from '@context/DataContext';
import { action } from 'src/utils/actionStyles';
import KubernetesTracesListing from './KubernetesTracesListing';
import { useRouter } from 'next/router';
import { applyFiltersOnRouter } from '@lib/router';
import { Link } from '@ui/Link';
import { toast as snackbar } from '@ui/Toast';
import Datetime from '@shared/format/Datetime';
import { Button as DsButton } from '@ui/Button';
import CopyButton from '@shared/buttons/CopyButton';
import SafeIcon from '@shared/icons/SafeIcon';
import { useNubiGlobalChat } from '@context/NubiGlobalChatContext';
import apiKubernetes1 from '@api1/kubernetes1';
import observability from '@api1/observability';
import { md5 } from '@lib/encode';

// Parse namespace and workload from container_id, handling both 3-segment (/k8s/ns/workload)
// and 4-segment (/k8s/ns/workload/container) formats, with fallback to item-level fields.
function parseLogGroupItem(item: any) {
  const containerId = item?.container_id ?? '';
  const segments = containerId ? containerId.split('/').filter((s: string) => s !== '') : [];
  const isStandard = segments.length === 4;
  const namespace = isStandard
    ? extractNamespaceAndApplication(containerId, 'namespace') ?? segments[1]
    : segments.length >= 2
    ? segments[1]
    : item?.namespace ?? '';
  const workload = isStandard
    ? extractNamespaceAndApplication(containerId, 'application') ?? segments[2]
    : segments.length >= 3
    ? segments[2]
    : item?.workload ?? item?.container ?? '';
  return { namespace, workload };
}

interface TracesComponentProps {
  drilldownQuery: any;
  row: any;
  accountId: string;
}

const TracesComponent: React.FC<TracesComponentProps> = ({ drilldownQuery, accountId }) => {
  const timestamps = drilldownQuery?.timestamps ?? [];
  let minTime = timestamps.length > 0 ? Math.min(...timestamps) * 1000 : Date.now() - 10 * 60 * 1000;
  const maxTime = timestamps.length > 0 ? Math.max(...timestamps) * 1000 : Date.now() + 10 * 60 * 1000;
  if (minTime === maxTime) {
    minTime = maxTime - 5 * 60 * 1000;
  }

  return (
    <KubernetesTracesListing
      showNamespaceFilter={false}
      showWorkloadFilter={false}
      destinationNamespace={''}
      destinationWorkload={''}
      namespace={parseLogGroupItem(drilldownQuery).namespace}
      workloadName={parseLogGroupItem(drilldownQuery).workload}
      accountId={accountId}
      passedSelectedTimestamp={{
        startTimestamp: minTime,
        endTimestamp: maxTime,
      }}
      destinationName={''}
      showTimeFilter={false}
      httpStatus={''}
    />
  );
};

interface KubernetesLogsPatternProps {
  accountId: string;
  workloadName?: string;
  workloadNamespace?: string;
  // Set when this component is rendered inside a MUI Dialog (Node Details modal),
  // so the Ask-Nubi overlay stacks above the dialog instead of behind it.
  nubiAboveModal?: boolean;
}

const KubernetesLogsPattern: React.FC<KubernetesLogsPatternProps> = ({
  accountId,
  workloadName = '',
  workloadNamespace = '',
  nubiAboveModal = false,
}) => {
  const router = useRouter();
  const k8sGroupingLogs = 'k8sGroupingLogs';

  const [groupingLogLoading, setGroupingLogLoading] = useState(false);
  const [groupingLogErrorMsg, setGroupingLogErrorMsg] = useState('');
  const [groupingLogData, setGroupingLogData] = useState<any[][]>([]);

  const rawGroupDataRef = useRef<any[]>([]);
  const ticketReferenceMapRef = useRef<Map<string, any>>(new Map());
  const buildRowDataRef = useRef<((items: any[], map: Map<string, any>) => any[][]) | null>(null);
  const [selectedDateRange, setSelectedDateRange] = useState<any>({
    startDate: new Date().getTime() - 3600 * 12 * 1000,
    endDate: new Date().getTime(),
  });
  const [namespaceFilter, setNamespaceFilter] = useState<string[]>([]);
  const [selectedNamespace, setSelectedNamespace] = useState<string>(
    ((router.query?.namespace ?? router.query?.workloadNamespace) as string) ?? workloadNamespace ?? ''
  );
  const [allWorkload, setAllWorkload] = useState<WorkloadObject[]>([]);
  const [workloadFilter, setWorkloadFilter] = useState<string[]>([]);
  const [selectedWorkload, setSelectedWorkload] = useState<string>((router.query?.workloadName as string) ?? workloadName ?? '');
  const [isTicketCreateFormOpen, setIsTicketCreateFormOpen] = useState(false);
  const [ticketData, setTicketData] = useState({});
  const [count, setCount] = useState(0);
  const [allowInActivePod, setAllowInActivePod] = useState(false);
  const { openWithContext: openNubiChat } = useNubiGlobalChat();
  const { providerCapabilities, ensureProviderCapabilities } = useData();
  useEffect(() => {
    ensureProviderCapabilities(accountId);
  }, [accountId, ensureProviderCapabilities]);
  const logsProviderEntry = providerCapabilities.find((e: any) => e.provider_type === 'logs');
  const logsCaps = logsProviderEntry?.capabilities;
  // Mirror the backend's own resolution order (getLogGroupSourceForAccount): the log
  // provider gets first refusal, and when it can't group — Pinot, CloudWatch, Observe,
  // Azure App Insights and Splunk have no QueryLogGroup — the metrics provider serves
  // the groups instead. Gating on the logs entry alone made this tab claim "not
  // supported" for accounts the log_group API would have answered, and left them worse
  // off than accounts with no log provider at all (no logs entry → null → we fetch).
  const metricsProviderEntry = providerCapabilities.find((e: any) => e.provider_type === 'metrics');
  const metricsCaps = metricsProviderEntry?.capabilities;
  const supportsFeature = logsCaps?.supports_log_groups || metricsCaps?.supports_log_groups ? true : logsCaps || metricsCaps ? false : null;
  // Which provider actually answers, by the same order. Surfaced in the toolbar because
  // the two are not interchangeable reads: Prometheus groups are counted from the
  // container_log_messages_total metric, not from log lines, so their counts and time
  // buckets behave differently from a Loki/ES-grouped result.
  const logGroupsProvider = logsCaps?.supports_log_groups
    ? logsProviderEntry?.provider
    : metricsCaps?.supports_log_groups
    ? metricsProviderEntry?.provider
    : null;
  // Elasticsearch stores logs in indices; unlike label-based providers there is
  // no fixed index to query, so expose a freeSolo Index picker (mirrors the ES
  // index selector in the log-query builder) and thread the chosen index through
  // the log_group request. Non-ES providers ignore `index`.
  const isESLogProvider = logsProviderEntry?.provider === 'ES';
  const [indexFilter, setIndexFilter] = useState<string[]>([]);
  const [selectedIndex, setSelectedIndex] = useState<string>('');

  useEffect(() => {
    if (supportsFeature === false) return;
    let cancelled = false;
    handleSubmit(() => cancelled);
    return () => {
      cancelled = true;
    };
  }, [accountId, selectedNamespace, selectedDateRange.startDate, selectedDateRange.endDate, selectedWorkload, selectedIndex]);

  // Load the available Elasticsearch indices for the freeSolo Index picker.
  // Reuse the shared, provider-agnostic ES index-list API (logs_list_labels),
  // which resolves indices for both agent and direct/SaaS ES — unlike a raw
  // query_es_indices relay call, which only works for the agent variant. Mirrors
  // the traces group listing's index picker.
  useEffect(() => {
    // Clear any index carried over from a previous account/provider context so a
    // stale index isn't queried (or shown) against the new account.
    setSelectedIndex('');
    setIndexFilter([]);
    if (supportsFeature === false || !accountId || !isESLogProvider) {
      return;
    }
    let isMounted = true;
    observability
      .logIndexList(accountId, 'ES')
      .then((res: any) => {
        if (!isMounted) return;
        const indices = (res?.data?.data?.logs_list_labels || [])
          .map((l: any) => l?.label)
          .filter(Boolean)
          .sort();
        setIndexFilter(indices);
      })
      .catch((err: any) => {
        if (!isMounted) return;
        console.error('Failed to load ES indices:', err);
        setIndexFilter([]);
      });
    return () => {
      isMounted = false;
    };
  }, [accountId, isESLogProvider, supportsFeature]);

  useEffect(() => {
    if (supportsFeature === false) return;
    if (!accountId || workloadName) {
      return;
    }
    let cancelled = false;
    k8sApi.getK8sNamespaceNames(accountId).then((res) => {
      if (cancelled) {
        return;
      }
      const namespaces = res.data.namespaces as string[];
      setNamespaceFilter(namespaces);
    });
    return () => {
      cancelled = true;
    };
  }, [accountId]);

  useEffect(() => {
    if (supportsFeature === false) return;
    if (!accountId || workloadNamespace) {
      return;
    }
    let cancelled = false;
    const query = {
      accountId: accountId,
      allow_in_active_pod: allowInActivePod,
    };
    k8sApi.getAllK8sWorkload(query).then((res) => {
      if (cancelled) {
        return;
      }
      const data = res?.data as any[];
      const workloadNames = data.map((e: any) => e.name) as string[];
      setWorkloadFilter([...new Set(workloadNames)]);
      setAllWorkload(data);
      setAllWorkload(res?.data);
    });
    return () => {
      cancelled = true;
    };
  }, [accountId, allowInActivePod]);

  const handleDateRangeChange = (passedSelectedDateTime: any) => {
    setSelectedDateRange({
      startDate: passedSelectedDateTime.startTime,
      endDate: passedSelectedDateTime.endTime,
    });
  };

  const onNamespaceFilterChange = (e: React.ChangeEvent<HTMLSelectElement>) => {
    if (e?.target?.value) {
      setSelectedNamespace(e.target.value);
      applyFiltersOnRouter(router, { namespace: e.target.value, workloadName: '' });
      const filterWorkloads = allWorkload.filter((f) => f.namespace == e.target.value).map((d) => d.name);
      setWorkloadFilter(filterWorkloads);
    } else {
      setWorkloadFilter(allWorkload.map((e: WorkloadObject) => e.name));
      setSelectedNamespace('');
      applyFiltersOnRouter(router, { namespace: '', workloadName: '' });
    }
    setSelectedWorkload('');
  };

  const onWorkloadFilterChange = (e: React.ChangeEvent<HTMLSelectElement>) => {
    applyFiltersOnRouter(router, { workloadName: e.target.value || '' });
    setSelectedWorkload(e.target.value || '');
  };

  const onToggleChangeAllowInActivePod = (e: boolean) => {
    setAllowInActivePod(e);
  };

  const onIndexFilterChange = (value: string) => {
    setSelectedIndex(value || '');
  };

  const onMenuClick = (menuItems: any, data: any) => {
    const c = data?.values?.reduce((accumulator: number, currentValue: string) => accumulator + parseInt(currentValue), 0);
    setCount(c);
    if (menuItems.id === 'create-ticket') {
      setTicketData(data);
      setIsTicketCreateFormOpen(true);
    }
  };

  const handleGenerateLogAnalysis = (item: any) => {
    const containerIds = item?.container_id?.split('/');
    const namespace = containerIds?.[2] ?? item?.namespace ?? '';
    const pod = containerIds?.[3] ?? item?.workload ?? item?.container ?? '';
    const workloadName = extractWorkloadName(pod);

    openNubiChat({
      accountId,
      sessionId: md5([item?.pattern_hash ?? item?.sample ?? '']),
      query: `@loganalysis analyse the following log and provide the root cause and possible actions to resolve the issue.\n namespace: ${namespace}, pod - ${pod}, workload - ${workloadName}  \n\n Log - ${item.sample}`,
      source: 'log_pattern_analysis',
      aboveModal: nubiAboveModal,
    });
  };

  const handleSubmit = (isCancelled: () => boolean = () => false) => {
    setGroupingLogLoading(true);
    setGroupingLogErrorMsg('');
    apiKubernetes1
      .logGroup({
        account_id: accountId,
        end_time: selectedDateRange.endDate,
        start_time: selectedDateRange.startDate,
        request: {
          ...(selectedNamespace && { selectedNamespace }),
          ...(selectedWorkload && { selectedWorkload }),
          ...(isESLogProvider && selectedIndex && { index: selectedIndex }),
        },
      })
      .then((res) => {
        if (isCancelled()) {
          return;
        }
        // The gateway answers a failed log_group request with HTTP 200 and a GraphQL-style
        // `errors` array, `data.log_group` left null — that reads as zero groups below, so
        // check for it explicitly instead of letting it fall through to the empty branch.
        if (res?.data?.errors?.length) {
          setGroupingLogData([]);
          setGroupingLogErrorMsg(parseHttpResponseBodyMessage(res.data) || 'Failed to fetch the Log Group');
          setGroupingLogLoading(false);
          return;
        }
        const evidence = Array.isArray(res?.data?.data?.log_group?.groups) ? res.data.data.log_group.groups : [];
        if (evidence.length > 0) {
          const uniqueReferenceIds = new Set<string>();
          evidence?.forEach((item: any) => {
            uniqueReferenceIds.add(item.pattern_hash);
          });
          const references = Array.from(uniqueReferenceIds);
          return ticketsApi.listTicketsSummary({ reference_id: references }).then((res: any) => {
            if (isCancelled()) {
              return;
            }
            const ticketReferenceMap = new Map<string, any>();
            const tickets = Array.isArray(res?.data?.tickets) ? res.data.tickets : [];
            tickets.forEach((element: any) => {
              ticketReferenceMap.set(element.reference_id, element);
            });
            let data = evidence;
            const allowedNamespace = getAllowedNamespaces(accountId);
            if (allowedNamespace != null && allowedNamespace.length > 0) {
              data = data.filter((item: any) => {
                const { namespace } = parseLogGroupItem(item);
                return allowedNamespace.includes(namespace);
              });
            }
            let filteredData = data?.filter((g: any) =>
              Array.isArray(g.values) ? g.values.reduce((sum: number, v: number) => sum + (v || 0), 0) > 0 : parseFloat(g.values) > 0
            );
            let isFiltered = false;
            if (filteredData?.length > 500) {
              filteredData = filteredData.slice(0, 500);
              isFiltered = true;
            }
            const buildRowData = (items: any[], ticketMap: Map<string, any>): any[][] =>
              items.map((item: any) => {
                const logReferenceId = item.pattern_hash;
                const existingTicket = ticketMap.get(logReferenceId);
                const MENU_ITEMS: any = [{ icon: TicketsIcon, label: 'Create Ticket', id: 'create-ticket', disabled: !!existingTicket }];
                const { namespace: namespaceName, workload: app } = parseLogGroupItem(item);
                const logQuery = `{"namespaceName": "${namespaceName}", "workloadName": "${app}"}`;
                return [
                  {
                    component: (
                      <Box sx={{ display: 'flex', alignItems: 'center', gap: 'var(--ds-space-1)', minWidth: 0 }}>
                        <Box sx={{ flexShrink: 0 }}>
                          <CopyButton text={item?.sample ?? ''} size='sm' />
                        </Box>
                        <Box sx={{ flex: 1, minWidth: 0 }}>
                          <Text value={item?.sample ?? ''} showAutoEllipsis />
                        </Box>
                      </Box>
                    ),
                    drilldownQuery: { ...item, logQuery, data: { timestamp: Math.max(...(item?.timestamps ?? [])) * 1000 } },
                  },
                  {
                    component: (
                      <Box>
                        <Text showAutoEllipsis value={app || ''} />
                        <Text secondaryText value={`ns: ${namespaceName}`} />
                      </Box>
                    ),
                  },
                  {
                    component: item?.timestamps ? <Datetime value={Math.max(...(item?.timestamps ?? [])) * 1000} /> : '-',
                  },
                  {
                    component: (
                      <Text
                        value={
                          Array.isArray(item?.values) && item?.values.length > 0
                            ? item.values.reduce((accumulator: number, currentValue: number) => accumulator + (currentValue || 0), 0).toFixed()
                            : '-'
                        }
                      />
                    ),
                  },
                  {
                    component: existingTicket ? (
                      <Link target='_blank' href={`${existingTicket?.url}`}>
                        {existingTicket?.ticket_id}
                      </Link>
                    ) : (
                      '-'
                    ),
                  },
                  {
                    component: (
                      <Box sx={{ display: 'flex', justifyContent: 'flex-end', gap: 'var(--ds-space-1)' }}>
                        <DsButton
                          tone='secondary'
                          size='xs'
                          composition='icon-only'
                          aria-label={`Ask ${DEFAULT_TITLE}`}
                          tooltip={`Ask ${DEFAULT_TITLE}`}
                          icon={<SafeIcon src={getNubiIconUrl()} width={20} height={20} alt={`Ask ${DEFAULT_TITLE}`} />}
                          onClick={(e) => {
                            e.stopPropagation();
                            handleGenerateLogAnalysis(item);
                          }}
                        />
                        <ThreeDotsMenu sx={{ ...action.primary }} menuItems={MENU_ITEMS} data={item} onMenuClick={onMenuClick} />
                      </Box>
                    ),
                  },
                ];
              });

            rawGroupDataRef.current = filteredData;
            ticketReferenceMapRef.current = ticketReferenceMap;
            buildRowDataRef.current = buildRowData;
            setGroupingLogData(buildRowData(filteredData, ticketReferenceMap));
            if (isFiltered) {
              snackbar.info('Showing first 500 records. Use filters to view specific data.');
            }
          });
        } else {
          setGroupingLogData([]);
        }
      })
      .catch((_error) => {
        if (isCancelled()) {
          return;
        }
        setGroupingLogData([]);
        setGroupingLogErrorMsg(`Failed to fetch the Log Group`);
      })
      .finally(() => {
        if (!isCancelled()) {
          setGroupingLogLoading(false);
        }
      });
  };

  const getTicketDescription = (data: any) => {
    let description = '';
    const { namespace: ticketNs, workload: ticketApp } = parseLogGroupItem(data);
    description += '**Namespace**: ' + ticketNs + '\n';
    description += '**Application**: ' + ticketApp + '\n';
    description += '**Count**: ' + count + '\n';
    description += '**Sample**: ' + data?.sample + '\n';
    return description;
  };

  const getTicketId = (data: any) => {
    let id = '';
    id += data?.pattern_hash;
    return id;
  };

  const closeTicketCreateForm = () => {
    setIsTicketCreateFormOpen(false);
  };

  const handleTicketSuccess = ({ ticketId, url }: { ticketId?: string; url?: string } = {}) => {
    const referenceId = (ticketData as any)?.pattern_hash;
    if (!referenceId || !buildRowDataRef.current) return;
    ticketReferenceMapRef.current.set(referenceId, { ticket_id: ticketId, url });
    const idx = rawGroupDataRef.current.findIndex((item: any) => item.pattern_hash === referenceId);
    if (idx === -1) return;
    setGroupingLogData((prev) => {
      const next = [...prev];
      next[idx] = buildRowDataRef.current!([rawGroupDataRef.current[idx]], ticketReferenceMapRef.current)[0];
      return next;
    });
  };

  const handleTicketFailure = (res: string) => {
    snackbar.error(`Failed! ${res}.`);
  };

  if (supportsFeature === false) {
    return (
      <Box
        sx={{
          border: '1px solid var(--ds-gray-300)',
          borderRadius: 'var(--ds-radius-lg)',
          bgcolor: 'var(--ds-background-100)',
        }}
      >
        <EmptyState
          id='log-grouping-unsupported'
          size='page'
          illustration='no-permissions'
          title='Log Grouping not supported'
          description='Neither your log provider nor your metrics provider supports log grouping.'
          sx={{ minHeight: '400px' }}
        />
      </Box>
    );
  }

  return (
    <div>
      <TicketCreatePopupForm
        open={isTicketCreateFormOpen}
        handleClose={closeTicketCreateForm}
        onClose={closeTicketCreateForm}
        onSuccess={handleTicketSuccess}
        onFailure={handleTicketFailure}
        ticketData={{
          subject: 'Investigate Log Group',
          description: getTicketDescription(ticketData),
          accountId: accountId,
        }}
        ticketUrl={{}}
        reference={{
          id: getTicketId(ticketData),
          type: 'kubernetes',
        }}
      />
      <ListingLayout id='logs-pattern'>
        <ListingLayout.Toolbar
          actions={
            <>
              {logGroupsProvider && (
                <Chip id='log-group-source' variant='tag' size='xs' tone='subtle'>
                  {`Source: ${logGroupsProvider}`}
                </Chip>
              )}
              <CustomDateTimeRangePicker
                passedSelectedDateTime={{
                  startTime: selectedDateRange.startDate,
                  endTime: selectedDateRange.endDate,
                  shortcutClickTime: 0,
                }}
                onChange={({ selection }) => handleDateRangeChange(selection)}
              />
              <DownloadButton onClick={() => ({ tableId: k8sGroupingLogs })} />
            </>
          }
        >
          {!workloadNamespace && (
            <FilterDropdown
              label='Namespace'
              options={namespaceFilter.map((o) => ({ value: o, label: o }))}
              value={selectedNamespace}
              onSelect={(e: React.ChangeEvent<HTMLInputElement>) => onNamespaceFilterChange(e as any)}
            />
          )}
          {!workloadName && (
            <FilterDropdown
              label='Application'
              options={workloadFilter.map((o) => ({ value: o, label: o }))}
              value={selectedWorkload}
              onSelect={(e: React.ChangeEvent<HTMLInputElement>) => onWorkloadFilterChange(e as any)}
            />
          )}
          {isESLogProvider && (
            <FilterDropdown
              id='log-group-es-index'
              label='Index'
              options={indexFilter}
              value={selectedIndex}
              onSelect={(e: any) => onIndexFilterChange(e?.target?.value)}
              freeSolo={true}
            />
          )}
          <Switch
            id='in-active-workloads'
            checked={allowInActivePod}
            onChange={(_e: React.ChangeEvent<HTMLInputElement>, checked: boolean) => onToggleChangeAllowInActivePod(checked)}
            label='Include In-Active Workloads'
          />
        </ListingLayout.Toolbar>
        <ListingLayout.Body>
          {groupingLogErrorMsg && !groupingLogLoading ? (
            <EmptyState
              id='k8s-log-group-load-error'
              title='Could not load the Log Group'
              description={groupingLogErrorMsg}
              icon={<ErrorOutlineRoundedIcon sx={{ fontSize: 20, color: 'var(--ds-red-500)' }} />}
              action={{ label: 'Retry', onClick: () => handleSubmit(), id: 'k8s-log-group-retry-btn' }}
            />
          ) : (
            <KubernetesTable2
              id={k8sGroupingLogs}
              totalRows={groupingLogData.length}
              data={groupingLogData}
              headers={[
                {
                  name: 'Sample',
                  width: '50%',
                },
                {
                  name: 'Application',
                  width: '20%',
                },
                {
                  name: 'Last Time',
                  width: '10%',
                },
                {
                  name: 'Count',
                  width: '5%',
                },
                {
                  name: 'Ticket',
                  width: '10%',
                },
                {
                  name: '',
                  width: '10%',
                },
              ]}
              rowsPerPage={groupingLogData.length}
              showExpandable={true}
              expandable={{
                tabs: [
                  { text: 'Sample Details', value: 0, key: 'log-group-detail' },
                  {
                    text: '+/- Logs',
                    value: 1,
                    key: 'log-plus-minus',
                  },
                  {
                    componentFn: (_opt: any, drilldownQuery: any, row: any) => (
                      <TracesComponent drilldownQuery={drilldownQuery} row={row} accountId={accountId} />
                    ),
                    text: 'Traces',
                    value: 2,
                    key: 'traces',
                  },
                ],
              }}
              loading={groupingLogLoading}
              errorMessage={groupingLogErrorMsg}
              onPageChange={undefined}
              onSortChange={undefined}
            />
          )}
        </ListingLayout.Body>
      </ListingLayout>
    </div>
  );
};

export default KubernetesLogsPattern;
