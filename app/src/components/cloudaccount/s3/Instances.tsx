import { Box } from '@mui/material';
import React, { useEffect, useState, type JSX } from 'react';
import MoreVertIcon from '@mui/icons-material/MoreVert';
import apiCloudAccount from '@api1/cloud-account';
import CloudAccountTable from '@components/cloudaccount/CloudAccountTable';
import Currency from '@shared/format/Currency';
import { hasWriteAccess } from '@lib/auth';
import { Label } from '@ui/Label';
import OptimizeSummary from '@components/cloudaccount/ec2/Summary';
import CloudAccountEvents from '@components/cloudaccount/CloudAccountEvents';
import Datetime from '@shared/format/Datetime';
import TagsCell from '@components/cloudaccount/TagsCell';
import { buildStateApiParams, getStateDropdownOptions } from '@components/cloudaccount/stateFilter';
import { usePagination } from '@hooks/usePagination';
import { useCurrencySymbol } from '@hooks/useCurrencySymbol';
import { ListingLayout } from '@ui/ListingLayout';
import FilterDropdown from '@ui/FilterDropdown';
import SearchInput from '@ui/SearchInput';
import { Button as DsButton } from '@ui/Button';
import { DropdownMenu as DsDropdownMenu } from '@ui/DropdownMenu';
import DownloadButton from '@shared/buttons/DownloadButton';
import ServiceRefreshButton from '@components/cloudaccount/ServiceRefreshButton';
import { CustomText } from '@components/cloudaccount/common';
import { resourceCreatedAt } from '@components/cloudaccount/resourceCreatedAt';
import { ds } from '@utils/colors';

const INSTANCE_HEADER = [
  { name: 'Bucket Name', width: '28%' },
  { name: 'State', width: '10%' },
  { name: 'Tags', width: '38%' },
  { name: 'Created At', width: '10%' },
  { name: 'Cost', width: '8%' },
  { name: '', width: '6%' },
];

export interface ICustomTableRow {
  component?: JSX.Element;
  drilldownQuery?: {
    podName?: any;
    workloadName?: any;
    namespaceName?: any;
    cpuRecc?: string;
    cpuReq?: string;
    memoryReq?: string;
    memoryRecc?: string;
    resourceId?: any;
    memLimit?: string | undefined;
    cpuLimit?: any;
    recommendation?: any;
    event?: any;
  };
  text?: any;
  data?: any;
}

const InstancesView = (props: {
  accountId: string | undefined;
  heading: string | undefined;
  serviceName: string;
  stickyColumnIndex?: any;
  tableHeadingCenter?: any;
}) => {
  const [s3Instances, setS3Instances] = useState([]);
  const [s3InstancesCount, setS3InstancesCount] = useState(0);
  const [loading, setLoading] = useState(false);
  // Two-state pattern matches ManualInvestigated.jsx: `selectedInstanceName`
  // is what the user is typing; `appliedInstanceName` is what the API actually
  // filters by. The fetch only fires when the user presses Enter or clears
  // the input — avoids API spam while typing.
  const [selectedInstanceName, setSelectedInstanceName] = useState('');
  const [appliedInstanceName, setAppliedInstanceName] = useState('');
  const [selectedTagKey, setSelectedTagKey] = useState<string | null>(null);
  const [selectedTagValue, setSelectedTagValue] = useState<string | null>(null);
  const [availableTagKeys, setAvailableTagKeys] = useState<{ label: string; value: string }[]>([]);
  const [availableTagValues, setAvailableTagValues] = useState<{ label: string; value: string }[]>([]);
  const [selectedState, setSelectedState] = useState<string>('all');
  const [selectedRegion, setSelectedRegion] = useState<string | null>(null);
  const [availableRegions, setAvailableRegions] = useState<{ label: string; value: string }[]>([]);
  const stateOptions = getStateDropdownOptions(props?.serviceName);

  const currencySymbol = useCurrencySymbol(props?.accountId);

  const { page, rowsPerPage, changePage, setPage } = usePagination(10);
  const s3OptimizeInstancesTable = 's3OptimizeInstancesTable';
  const s3TypeMap: Record<string, string> = { AmazonS3: 'storage', 'Cloud Storage': 'storage.googleapis.com/Bucket' };
  const s3Type = s3TypeMap[props.serviceName] || 'storageaccounts';

  const onSearchEnter = () => {
    setAppliedInstanceName(selectedInstanceName);
    setPage(0);
  };

  const onSearchClear = () => {
    setSelectedInstanceName('');
    setAppliedInstanceName('');
    setPage(0);
  };

  const listS3Instances = (isStale: () => boolean = () => false) => {
    if (!props?.accountId) {
      return;
    }
    setLoading(true);
    apiCloudAccount
      .getCloudResource(
        {
          account_id: props?.accountId,
          serviceName: props.serviceName,
          type: s3Type,
          nameFilter: appliedInstanceName,
          tagFilterKey: selectedTagKey || undefined,
          tagFilterValue: selectedTagValue || undefined,
          region: selectedRegion || undefined,
          ...buildStateApiParams(props?.serviceName, selectedState),
        },
        rowsPerPage,
        page * rowsPerPage
      )
      .then((res: any) => {
        // Ignore a response whose request was superseded (deps changed / unmount)
        // so a stale page/filter can't overwrite the current rows.
        if (isStale()) {
          return;
        }
        setLoading(false);
        const cloudResourceCount = res.data?.data?.cloud_resourses_aggregate?.aggregate?.count || 0;
        const cloudResourceData = res.data?.data?.cloud_resourses?.map((item: any) => {
          const data: ICustomTableRow[] = [];
          const writeAccess = hasWriteAccess(props?.accountId);

          data.push({
            component: <CustomText text1={item.resourse_id} subtext1={item.region} />,
            drilldownQuery: item,
          });
          data.push({
            component: <Label text={item.status} />,
          });
          data.push({ component: <TagsCell tags={item.tags} /> });
          data.push({
            component: <Datetime value={resourceCreatedAt(item)} />,
          });
          data.push({ component: <Currency value={item?.spends_aggregate?.aggregate?.sum?.amount} precison={1} prefix={currencySymbol} /> });
          data.push({
            component: writeAccess ? (
              <Box display={'flex'} justifyContent={'flex-end'} gap={ds.space[1]}>
                <DsDropdownMenu
                  align='end'
                  size='sm'
                  disablePortal={false}
                  items={[
                    {
                      id: `s3-delete-${item.resourse_id}`,
                      label: 'Delete',
                      tone: 'danger',
                      disabled: true,
                      onSelect: () => undefined,
                    },
                  ]}
                  trigger={
                    <DsButton tone='ghost' size='xs' composition='icon-only' aria-label='More actions' icon={<MoreVertIcon fontSize='small' />} />
                  }
                />
              </Box>
            ) : undefined,
          });

          return data;
        });
        setS3Instances(cloudResourceData);

        setS3InstancesCount(cloudResourceCount);
      })
      .catch(() => {
        if (isStale()) {
          return;
        }
        setLoading(false);
      });
  };

  useEffect(() => {
    if (props?.accountId) {
      apiCloudAccount.getDistinctTagKeys(props.accountId, props.serviceName, s3Type).then(setAvailableTagKeys);
      apiCloudAccount.getInstanceRegions(props.accountId, props.serviceName, s3Type).then(setAvailableRegions);
    }
  }, [props?.accountId, props.serviceName]);

  useEffect(() => {
    if (props?.accountId && selectedTagKey) {
      apiCloudAccount.getDistinctTagValues(props.accountId, selectedTagKey, props.serviceName, s3Type).then(setAvailableTagValues);
    } else {
      setAvailableTagValues([]);
    }
  }, [props?.accountId, selectedTagKey]);

  useEffect(() => {
    let stale = false;
    listS3Instances(() => stale);
    return () => {
      stale = true;
    };
  }, [
    props?.accountId,
    props?.serviceName,
    page,
    rowsPerPage,
    selectedTagKey,
    selectedTagValue,
    selectedState,
    selectedRegion,
    appliedInstanceName,
    currencySymbol,
  ]);

  return (
    <ListingLayout id='right-sizing'>
      <ListingLayout.Toolbar
        title={props.heading || undefined}
        actions={
          <>
            <ServiceRefreshButton
              id={s3OptimizeInstancesTable}
              accountId={props.accountId}
              serviceName={props.serviceName}
              region={selectedRegion || undefined}
              onDone={() => listS3Instances()}
            />
            <DownloadButton id={`${s3OptimizeInstancesTable}-download`} onClick={() => ({ tableId: s3OptimizeInstancesTable })} />
          </>
        }
      >
        <SearchInput
          id='s3-instances-search'
          label='Search By Bucket Name'
          value={selectedInstanceName}
          onChange={(next) => {
            // Auto-clear the applied filter (and reset page) when the user
            // backspaces the input to empty — restores legacy "clear to
            // re-fetch unfiltered" behaviour.
            if (selectedInstanceName !== '' && next === '') {
              setAppliedInstanceName('');
              setPage(0);
            }
            setSelectedInstanceName(next);
          }}
          onEnterPress={onSearchEnter}
          onClear={onSearchClear}
        />
        <FilterDropdown
          id='s3-filter-state'
          label='State'
          value={selectedState}
          options={stateOptions}
          onSelect={(e: any) => {
            setPage(0);
            setSelectedState(e.target.value || 'all');
          }}
        />
        <FilterDropdown
          id='s3-filter-region'
          label='Region'
          value={selectedRegion}
          options={availableRegions}
          onSelect={(e: any) => {
            setPage(0);
            setSelectedRegion(e.target.value || null);
          }}
        />
        <FilterDropdown
          id='s3-filter-tag-key'
          label='Tag Key'
          value={selectedTagKey}
          options={availableTagKeys}
          onSelect={(e: any) => {
            const nextKey = e.target.value || null;
            if (nextKey !== selectedTagKey) {
              setPage(0);
              setSelectedTagKey(nextKey);
              setSelectedTagValue(null);
            }
          }}
        />
        <FilterDropdown
          id='s3-filter-tag-value'
          label='Tag Value'
          value={selectedTagValue}
          options={availableTagValues}
          disabled={!selectedTagKey}
          onSelect={(e: any) => {
            setPage(0);
            setSelectedTagValue(e.target.value || null);
          }}
        />
      </ListingLayout.Toolbar>

      <ListingLayout.Body>
        <CloudAccountTable
          id={s3OptimizeInstancesTable}
          headers={INSTANCE_HEADER}
          data={s3Instances}
          rowsPerPage={rowsPerPage}
          onPageChange={changePage}
          totalRows={s3InstancesCount}
          loading={loading}
          showExpandable={true}
          pageNumber={page + 1}
          expandable={{
            tabs: [
              {
                text: 'Monitoring',
                value: 1,
                key: 's3-monitoring',
                componentFn: function (opt: any, drilldownQuery: any, _row: any) {
                  return (
                    <OptimizeSummary
                      accountId={props?.accountId}
                      resourceId={drilldownQuery.resourse_id}
                      region={drilldownQuery.region}
                      resourceType={drilldownQuery.type}
                      resourceName={drilldownQuery.name}
                      serviceName={props.serviceName}
                    />
                  );
                },
              },
              {
                text: 'Events',
                value: 2,
                key: 's3-events',
                componentFn: function (opt: any, drilldownQuery: any, _row: any) {
                  return <CloudAccountEvents accountId={props?.accountId} serviceName={props.serviceName} subjectName={drilldownQuery.resourse_id} />;
                },
              },
            ],
          }}
          stickyColumnIndex={props.stickyColumnIndex}
          tableHeadingCenter={props.tableHeadingCenter}
        />
      </ListingLayout.Body>
    </ListingLayout>
  );
};
export default InstancesView;
