import React, { useEffect, useState } from 'react';
import { ListingLayout } from '@ui/ListingLayout';
import FilterDropdown from '@ui/FilterDropdown';
import CustomDateTimeRangePicker from '@shared/widgets/CustomDateTimeRangePicker';
import DownloadButton from '@shared/buttons/DownloadButton';
import KubernetesTable2 from '@components/k8s/common/KubernetesTable2';
import { useRouter } from 'next/router';
import { formatDateForTrace } from 'src/utils/common';
import apiTrace from '@api1/kubernetes/trace';
import Text from '@shared/format/Text';
import apiUser from '@api1/user';
import { useData } from '@context/DataContext';
import KubernetesTracesListing from './KubernetesTracesListing';
import { Box } from '@mui/material';
import { EmptyState } from '@ui/EmptyState';
import { ds } from '@utils/colors';

interface PassedTimestamp {
  startTimestamp: number;
  endTimestamp: number;
}

interface KubernetesTracesCrossZoneListingProps {
  namespace: string;
  workloadName: string;
  destinationWorkload: string;
  destinationNamespace: string;
  destinationName: string;
  showNamespaceFilter: boolean;
  showWorkloadFilter: boolean;
  showTimeFilter: boolean;
  passedSelectedTimestamp: PassedTimestamp;
}

const KubernetesTracesCrossZoneListing: React.FC<KubernetesTracesCrossZoneListingProps> = ({
  namespace = '',
  workloadName = '',
  destinationNamespace = '',
  destinationWorkload = '',
  destinationName = '',
  showNamespaceFilter = true,
  showWorkloadFilter = true,
  showTimeFilter = true,
  passedSelectedTimestamp = {
    startTimestamp: new Date().getTime() - 24 * 3600 * 1000,
    endTimestamp: new Date().getTime(),
  },
}) => {
  const router = useRouter();
  const [data, setData] = useState([]);
  const [loading, setLoading] = useState<boolean>(false);
  const [totalCount, setTotalCount] = useState<number>(0);
  const [currentPage, setCurrentPage] = useState<number>(0);
  const [namespaces, setNamespaces] = useState<string[]>([]);
  const [allWorkloads, _setAllWorkloads] = useState<string[]>([]);
  const [workloads, setWorkloads] = useState<string[]>([]);
  const [selectedNamespace, setSelectedNamespace] = useState<string>(namespace);
  const [selectedWorkload, setSelectedWorkload] = useState<string>(workloadName);
  const [errorMsg, setErrorMsg] = useState('');
  const [time, setTime] = useState({
    startTime: passedSelectedTimestamp.startTimestamp,
    endTime: passedSelectedTimestamp.endTimestamp,
    shortcutClickTime: 0,
  });

  const selectedK8sAccount = router.query?.KubernetesDetails;
  const { providerCapabilities, ensureProviderCapabilities } = useData();
  useEffect(() => {
    ensureProviderCapabilities(selectedK8sAccount as string);
  }, [selectedK8sAccount, ensureProviderCapabilities]);
  const tracesProvider = providerCapabilities.find((e: any) => e.provider_type === 'traces');
  const tracesCaps = tracesProvider?.capabilities;
  const tracesProviderName = tracesProvider?.provider;
  const supportsFeature = tracesCaps?.supports_cross_zone_communication ?? null;
  // ES-only: the account's resolved default trace index (from the shared provider
  // capabilities). Empty until it resolves; trace APIs are gated on it below.
  const esIndex = tracesProviderName === 'ES' ? tracesCaps?.default_index || '' : '';
  const LISTING_HEADER = [
    { name: 'Source', width: '30%' },
    { name: 'Source Zone', width: '10%' },
    { name: 'Target', width: '30%' },
    { name: 'Target Zone', width: '15%' },
    'Count',
  ];
  const [recordsPerPage, setRecordsPerPage] = useState(apiUser.getUserPreferencesTablePageSize());

  const listTraces = () => {
    setLoading(true);
    setErrorMsg('');
    apiTrace
      .traceGroupZones({
        accountId: selectedK8sAccount as string,
        namespace: selectedNamespace,
        workload: selectedWorkload,
        destinationNamespace,
        destinationWorkload,
        destinationName,
        limit: 10,
        offset: currentPage * recordsPerPage,
        startDate: formatDateForTrace(time.startTime),
        endDate: formatDateForTrace(time.endTime),
      })
      .then((res: any) => {
        setLoading(false);
        if (res) {
          const showData = res?.traces_groupings?.rows?.map((item: any) => {
            return [
              {
                component: <Text showAutoEllipsis value={(item?.workload_namespace || '-') + '/' + item.workload_name} />,
                drilldownQuery: {
                  workloadName: item.workload_name,
                  workloadNamespace: item.workload_namespace,
                  destinationWorkload: item.destination_workload_name,
                  destinationNamespace: item.destination_workload_namespace,
                  sourceZone: item.workload_zone,
                  targetZone: item.destination_workload_zone,
                },
              },
              {
                component: <Text value={item.workload_zone || '-'} />,
              },
              {
                component: <Text showAutoEllipsis value={(item?.destination_workload_namespace || '-') + '/' + item.destination_workload_name} />,
              },
              {
                component: <Text value={item.destination_workload_zone} />,
              },
              {
                component: <Text value={item.count} />,
              },
            ];
          });
          setData(showData);
          setTotalCount(res?.traces_groupings_v2_aggregate?.rows?.[0]?.count ?? 0);
        } else {
          setData([]);
          setTotalCount(0);
        }
      })
      .catch(() => {
        setLoading(false);
        setData([]);
        setTotalCount(0);
        setErrorMsg('Failed to traces');
      });
  };

  useEffect(() => {
    if (supportsFeature === false) return;
    // ES: don't hit any trace API until an index is selected (or resolved as default).
    if (tracesProviderName === 'ES' && !esIndex) return;
    if (showNamespaceFilter && showWorkloadFilter) {
      apiTrace
        .traceDistinctWorloadAndNamespace(selectedK8sAccount as string, {
          startDate: formatDateForTrace(time.startTime),
          endDate: formatDateForTrace(time.endTime),
          destinationNamespace,
          destinationWorkload,
          showNamespaceFilter,
          showWorkloadFilter,
          esIndex: tracesProviderName === 'ES' ? esIndex : undefined,
        })
        .then((res) => {
          if (res && Object.keys(res).length > 0) {
            const workload_name = res?.workload_name?.values || [];
            const workload_namespace = res?.workload_namespace?.values || [];
            setWorkloads(workload_name.sort((a: string, b: string) => a.localeCompare(b)));
            setNamespaces(workload_namespace.sort((a: string, b: string) => a.localeCompare(b)));
          }
        });
    }
  }, [time, router.query?.KubernetesDetails, esIndex]);

  useEffect(() => {
    if (supportsFeature === false) return;
    // ES: don't hit any trace API until an index is selected (or resolved as default).
    if (tracesProviderName === 'ES' && !esIndex) return;
    listTraces();
  }, [currentPage, recordsPerPage, selectedNamespace, selectedWorkload, time, router.query?.KubernetesDetails, esIndex]);

  const filterWorkloadOnSelectedNamespace = (value: string) => {
    if (value) {
      const filteredWorkloads = allWorkloads
        .filter((m) => m.split('|')[1] == value)
        .map((g) => g.split('|')[0])
        .sort((a, b) => a.localeCompare(b));

      setWorkloads(filteredWorkloads);
    } else {
      setWorkloads(allWorkloads.map((g) => g.split('|')[0]).sort((a, b) => a.localeCompare(b)));
    }
  };

  const onDateTimeRangeChange = (selectedDateTime: any) => {
    setTime(selectedDateTime);
    setData([]);
    setTotalCount(0);
  };

  const renderKubernetesTracesListing = (opt: any, drilldownQuery: any, _row: any) => (
    <KubernetesTracesListing
      namespace={drilldownQuery.workloadNamespace}
      workloadName={drilldownQuery.workloadName}
      destinationNamespace={drilldownQuery.destinationNamespace}
      destinationWorkload={drilldownQuery.destinationWorkload}
      destinationName={''}
      showNamespaceFilter={false}
      showWorkloadFilter={false}
      showStatusFilter={true}
      showTimeFilter={false}
      passedSelectedTimestamp={{
        startTimestamp: time.startTime,
        endTimestamp: time.endTime,
      }}
      fixedTrace={false}
      httpStatus={''}
      accountId={router.query?.KubernetesDetails as string}
      duration={null}
      apiOrQuery={''}
    />
  );

  if (supportsFeature === false) {
    return (
      <Box sx={{ border: '1px solid', borderColor: 'divider', borderRadius: 'var(--ds-radius-lg)', bgcolor: ds.background[100] }}>
        <EmptyState
          id='cross-zone-unsupported'
          size='page'
          illustration='no-permissions'
          title='Cross-Zone Communication not supported'
          description={`Your current trace provider ${
            tracesProviderName ? `(${tracesProviderName}) ` : ''
          }does not support cross-zone communication metrics.`}
          sx={{ minHeight: '400px' }}
        />
      </Box>
    );
  }

  return (
    <ListingLayout id='k8s-traces-group-box'>
      <ListingLayout.Toolbar
        actions={
          <>
            {showTimeFilter && (
              <CustomDateTimeRangePicker onChange={({ selection }) => onDateTimeRangeChange(selection)} passedSelectedDateTime={time} />
            )}
            <DownloadButton onClick={() => ({ tableId: 'k8s-trace-group-listing' })} />
          </>
        }
      >
        {showNamespaceFilter && (
          <FilterDropdown
            label='Namespace'
            options={namespaces.map((o) => ({ value: o, label: o }))}
            value={selectedNamespace}
            onSelect={(e: React.ChangeEvent<HTMLInputElement>) => {
              setSelectedNamespace(e?.target?.value);
              filterWorkloadOnSelectedNamespace(e?.target?.value);
              setCurrentPage(0);
            }}
          />
        )}
        {showWorkloadFilter && (
          <FilterDropdown
            label='Workload'
            options={workloads.map((o) => ({ value: o, label: o }))}
            value={selectedWorkload}
            onSelect={(e: React.ChangeEvent<HTMLInputElement>) => {
              setSelectedWorkload(e?.target?.value);
              setCurrentPage(0);
            }}
          />
        )}
      </ListingLayout.Toolbar>
      <ListingLayout.Body>
        <KubernetesTable2
          id='k8s-trace-group-listing'
          headers={LISTING_HEADER}
          rowsPerPage={recordsPerPage}
          data={data}
          onPageChange={(page: number, limit: number) => {
            setCurrentPage(page - 1);
            setRecordsPerPage(limit);
          }}
          totalRows={totalCount}
          loading={loading}
          onSortChange={{}}
          pageNumber={currentPage + 1}
          errorMessage={errorMsg}
          showExpandable={true}
          expandable={{
            tabs: [
              {
                componentFn: renderKubernetesTracesListing,
                text: 'Traces',
                value: 0,
                key: 'traces',
              },
            ],
          }}
        />
      </ListingLayout.Body>
    </ListingLayout>
  );
};

export default KubernetesTracesCrossZoneListing;
