import React, { useEffect, useRef, useState } from 'react';
import { ListingLayout } from '@ui/ListingLayout';
import FilterDropdown from '@ui/FilterDropdown';
import CustomSearch from '@shared/CustomSearch';
import DownloadButton from '@shared/buttons/DownloadButton';
import apiAutoPilot from '@api1/autoPilot';
import ThreeDotsMenu from '@shared/ds/ThreeDotsMenu';
import { Label } from '@ui/Label';
import DateTime from '@shared/format/Datetime';
import { useRouter } from 'next/router';
import { Modal } from '@ui/Modal';
import { Button } from '@ui/Button';
import { Banner } from '@ui/Banner';
import { Box } from '@mui/material';
import { hasWriteAccess } from '@lib/auth';
import { useData } from '@context/DataContext';
import { action } from 'src/utils/actionStyles';
import apiUser from '@api1/user';
import PropTypes from 'prop-types';
import Text from '@shared/format/Text';
import CustomLink from '@shared/CustomLink';
import { validate as isValidUUID } from 'uuid';
import CustomTable from '@shared/tables/CustomTable2';
import AutoPilotApprovalStatusListingModal from '@components/autopilot/AutoPilotApprovalStatusListingModal';
import { RESUMES_IN_DRY_RUN_TEXT, displayStatus, isDryRun, isRunning } from '@components/autopilot/dryRunStatus';
import { toast as snackbar } from '@ui/Toast';
import { ds } from '@utils/colors';
import CloudProviderIcon from '@shared/icons/CloudIcon';
import LastExecutedTime from '@components/autopilot/LastExecutedTime';

const renderAccountGroupIcon = (provider) => <CloudProviderIcon cloud_provider={provider} width='14px' height='14px' />;

const LISTING_HEADER = [
  { name: 'Name', width: '17%' },
  { name: 'Status', width: '10%' },
  { name: 'Category', width: '13%' },
  { name: 'Resource', width: '15%' },
  { name: 'Account', width: '9%' },
  { name: 'Last Executed Time', width: '8%' },
  { name: 'Next Scheduled', width: '7%' },
  { name: 'Created At', width: '6%' },
  { name: 'Created By', width: '6%' },
  { name: 'Updated By', width: '6%' },
  { name: '', width: '3%' },
];

const STATUS_OPTIONS = [
  { label: 'Active', value: 'Active' },
  { label: 'Disabled', value: 'Disabled' },
  { label: 'Draft', value: 'DRAFT' },
];

const DRY_RUN_OPTIONS = [
  { label: 'Yes', value: 'true' },
  { label: 'No', value: 'false' },
];

const CATEGORY_OPTIONS = [
  { label: 'Vertical RightSizing', value: 'continuous_rightsize' },
  { label: 'Scheduled Vertical RightSizing', value: 'vertical_rightsize' },
  { label: 'Horizontal RightSizing', value: 'horizontal_rightsize' },
  { label: 'PVC RightSizing', value: 'pvc_rightsize' },
];

const AutoOptimizeListingTable = ({
  defaultQuery = {},
  handleOpenCreateAutoOptimize,
  setAutoOptimizeData,
  refresh,
  autoOptimizeData,
  accountOptions = [],
  selectedAccountIds,
  isAccountsLoading = false,
  onAccountChange,
}) => {
  const router = useRouter();
  const autoPilotListId = 'auto-pilot';
  const fallbackAccountId = selectedAccountIds[0] ?? '';
  const latestListRequest = useRef(0);
  const { setAutoOptimizeNameRequest } = useData();
  const categoryMap = {
    vertical_rightsize: 'Scheduled Vertical RightSizing',
    continuous_rightsize: 'Continuous Vertical RightSizing',
    horizontal_rightsize: 'Horizontal RightSizing',
    pvc_rightsize: 'PVC RightSizing',
  };

  const [data, setData] = useState([]);
  const [totalCount, setTotalCount] = useState(0);
  const [currentPage, setCurrentPage] = useState(0);
  const [selectedStatus, setSelectedStatus] = useState('Active');
  const [selectedDryRun, setSelectedDryRun] = useState('');
  const [selectedName, setSelectedName] = useState('');
  const [appliedName, setAppliedName] = useState('');
  const [loading, setLoading] = useState(false);
  const [activeToggleMenuOpen, setActiveToggleMenuOpen] = useState(false);
  const [selectedAutopilot, setSelectedAutopilot] = useState({ name: '', status: '', id: '', account_id: '' });
  const [recordsPerPage, setRecordsPerPage] = useState(apiUser.getUserPreferencesTablePageSize());
  const [selectedCategory, setSelectedCategory] = useState('');
  const [approvalStatusModalOpen, setApprovalStatusModalOpen] = useState(false);
  const [waitingForApprovalIds, setWaitingForApprovalIds] = useState(new Set());

  const getMenuItems = (item) => {
    if (!hasWriteAccess(item?.account_id || fallbackAccountId || router.query?.KubernetesDetails)) {
      return [];
    }

    let menuItems = [];
    menuItems.push({
      label: 'Edit',
      id: 'edit',
    });
    if (isRunning(item)) {
      menuItems.push({
        label: 'Disable',
        id: 'toggle-enabled',
      });
    } else if (item?.status != 'DRAFT') {
      menuItems.push({
        label: 'Enable',
        id: 'toggle-enabled',
      });
    } else if (item?.status == 'DRAFT') {
      menuItems.push({
        label: 'Check Status',
        id: 'check-status',
      });
    }

    return menuItems;
  };

  const listAutoPilot = () => {
    let query = {};
    setData([]);
    setTotalCount(0);

    if (selectedAccountIds.length === 1) {
      query['accountId'] = selectedAccountIds[0];
    } else if (selectedAccountIds.length > 1) {
      query['accountIds'] = selectedAccountIds;
    }
    if (defaultQuery) {
      query = { ...query, ...defaultQuery };
    }
    if (selectedStatus) {
      query['status'] = selectedStatus;
    }
    if (selectedDryRun) {
      query['dryRun'] = selectedDryRun;
    }
    const nameToUse = appliedName || router.query?.name;
    if (nameToUse) {
      if (isValidUUID(nameToUse)) {
        query['id'] = nameToUse;
      } else {
        query['name'] = nameToUse.length > 2 ? nameToUse : null;
      }
    }
    if (selectedCategory) {
      query['category'] = selectedCategory;
    }
    const setAutoOptimizeName = (item) => {
      setAutoOptimizeNameRequest(item?.name);
    };

    const requestId = ++latestListRequest.current;
    setLoading(true);
    apiAutoPilot
      .listAutoPilot(recordsPerPage, currentPage * recordsPerPage, query)
      .then(async (res) => {
        const ids = (res?.data?.auto_pilot_listing ?? []).map((item) => item.id);
        const waitingForApproval = await apiAutoPilot.getAutoPilotIdsWaitingForApproval(ids).catch(() => new Set());
        if (requestId !== latestListRequest.current) {
          return;
        }
        setWaitingForApprovalIds(waitingForApproval);
        let data = res?.data?.auto_pilot_listing?.map((item) => {
          return [
            {
              component: (
                <CustomLink onClick={() => setAutoOptimizeName(item)} href={`/auto-pilot/task/${item?.id}?accountId=${item.account_id}`}>
                  {item?.name}
                </CustomLink>
              ),
              drilldownQuery: {
                rule: item.rule,
              },
            },
            {
              component: (
                <Box sx={{ display: 'flex', flexDirection: 'column', alignItems: 'center', gap: ds.space[1] }}>
                  <Label text={displayStatus(item)} />
                  {isDryRun(item) && <Label tone='info'>Dry Run</Label>}
                  {waitingForApproval.has(item?.id) && <Label tone='warning'>Waiting for approval</Label>}
                </Box>
              ),
            },
            { component: <Text value={categoryMap[item?.category] ?? item?.category} /> },
            {
              component: (
                <CustomLink
                  href={
                    item.category == 'pvc_rightsize'
                      ? `/kubernetes/details/${item?.account_id}?pvName=${
                          item?.auto_optimize_resource_maps?.[0]?.resource_identifier?.name ?? ''
                        }#kubernetes/pvc`
                      : `/kubernetes/details/${item?.account_id}?namespace=${
                          item?.auto_optimize_resource_maps?.[0]?.resource_identifier?.namespace ?? ''
                        }&workloadName=${item?.auto_optimize_resource_maps?.[0]?.resource_identifier?.name ?? ''}#kubernetes/applications`
                  }
                  passHref={true}
                >
                  <Text
                    showAutoEllipsis
                    sx={{
                      textDecoration: 'underline',
                      textDecorationColor: 'lightgray',
                    }}
                    value={item?.auto_optimize_resource_maps
                      ?.map((m) => {
                        let r = m.resource_identifier?.namespace;
                        if (r == null) {
                          r = '';
                        } else {
                          r = '/' + r;
                        }
                        if (m.resource_identifier?.type) {
                          r += '/' + m.resource_identifier?.type;
                        }
                        if (m.resource_identifier?.name) {
                          r += '/' + m.resource_identifier?.name;
                        }
                        return r;
                      })
                      ?.join(',')}
                  />
                </CustomLink>
              ),
            },
            { component: <Text value={item?.account_name ?? '-'} /> },
            { component: <LastExecutedTime lastExecutedTime={item?.last_executed_time} lastScheduleTime={item?.last_schedule_time} /> },
            {
              component:
                item?.next_schedule_time && item?.status != 'Disabled' ? <DateTime value={item.next_schedule_time + 'Z'} type='future' /> : '-',
            },
            { component: <DateTime value={item.creation_date} /> },
            { component: <Text value={item?.user?.display_name} /> },
            { component: <Text value={item?.user_updated_by ? item?.user_updated_by?.display_name : '-'} /> },

            {
              component: hasWriteAccess(item.account_id || fallbackAccountId || defaultQuery?.accountId) ? (
                <ThreeDotsMenu sx={{ ...action.primary }} menuItems={getMenuItems(item)} data={item} onMenuClick={onMenuClick} />
              ) : (
                <></>
              ),
            },
          ];
        });

        let totalCount = res?.data?.auto_pilot_aggregate?.aggregate?.count;
        setData(data);
        setTotalCount(totalCount);
        setLoading(false);
      })
      .catch(() => {
        if (requestId === latestListRequest.current) {
          setLoading(false);
        }
      });
  };

  useEffect(() => {
    listAutoPilot();
  }, [
    currentPage,
    recordsPerPage,
    selectedStatus,
    selectedDryRun,
    selectedAccountIds.join(','),
    router.query?.name,
    selectedCategory,
    refresh,
    appliedName,
  ]);

  const onMenuClick = (menuItem, data) => {
    if (menuItem.id === 'toggle-enabled') {
      setActiveToggleMenuOpen(true);
      setSelectedAutopilot(data);
    } else {
      if (
        data?.category === 'pvc_rightsize' ||
        data?.category === 'vertical_rightsize' ||
        data?.category === 'horizontal_rightsize' ||
        data?.category === 'continuous_rightsize'
      ) {
        setAutoOptimizeData(data);
        if (menuItem.id === 'edit') {
          handleOpenCreateAutoOptimize(data?.category);
        } else if (menuItem.id === 'check-status') {
          setApprovalStatusModalOpen(true);
        }
      }
    }
  };

  const onPageChange = (page, limit) => {
    setCurrentPage(page - 1);
    setRecordsPerPage(limit);
  };

  const selectedRunning = isRunning(selectedAutopilot);
  const selectedDryRunResume = !selectedRunning && isDryRun(selectedAutopilot);

  const handleSubmit = () => {
    const nextStatus = selectedRunning ? 'Disabled' : 'Active';
    apiAutoPilot
      .updateAutoPilotStatus(selectedAutopilot.id, selectedAutopilot?.account_id || fallbackAccountId, nextStatus)
      .then((res) => {
        if (res?.data.errors) {
          snackbar.error(`Failed to update ${nextStatus} status on autopilot "${selectedAutopilot.name}"`);
        } else {
          snackbar.success(
            `Autopilot "${selectedAutopilot.name}" ${
              selectedRunning ? 'disabled' : selectedDryRunResume ? 'enabled in Dry Run' : 'enabled'
            } Successfully`
          );
          listAutoPilot();
          setActiveToggleMenuOpen(false);
        }
      })
      .catch(() => {
        snackbar.error(`Failed to update ${nextStatus} status on autopilot "${selectedAutopilot.name}"`);
      });
  };
  return (
    <>
      <AutoPilotApprovalStatusListingModal
        id={autoOptimizeData?.id}
        name={autoOptimizeData?.name}
        open={approvalStatusModalOpen}
        handleClose={() => {
          setApprovalStatusModalOpen(false);
          setAutoOptimizeData();
        }}
      />
      <Modal
        open={activeToggleMenuOpen}
        handleClose={() => setActiveToggleMenuOpen(false)}
        width='sm'
        title={`${selectedRunning ? 'Disable' : 'Enable'} Auto Optimize`}
      >
        <Box sx={{ pt: 3, pb: 1, display: 'flex', flexDirection: 'column', gap: 2 }}>
          {selectedRunning ? (
            <Banner
              tone='warning'
              title={`Disable "${selectedAutopilot.name}"?`}
              message={`This will stop the schedule from running. Existing recommendations are not reverted. You can re-enable any time.${
                waitingForApprovalIds.has(selectedAutopilot.id)
                  ? ' Its run waiting for approval will be cancelled, so none of its planned changes will be applied.'
                  : ''
              }`}
              surface='section'
            />
          ) : (
            <Banner
              tone='info'
              title={`Enable "${selectedAutopilot.name}"?`}
              message={selectedDryRunResume ? RESUMES_IN_DRY_RUN_TEXT : 'Schedule will resume on its next configured tick.'}
              surface='section'
            />
          )}
        </Box>
        <Box sx={{ display: 'flex', gap: 1.5, mt: 3, mb: 3, justifyContent: 'flex-end' }}>
          <Button id='cancel-toggle-autopilot' tone='secondary' size='md' onClick={() => setActiveToggleMenuOpen(false)}>
            Cancel
          </Button>
          <Button id='confirm-toggle-autopilot' tone={selectedRunning ? 'danger' : 'primary'} size='md' onClick={handleSubmit}>
            {selectedRunning ? 'Disable' : 'Enable'}
          </Button>
        </Box>
      </Modal>
      <ListingLayout id='box-layout-auto-pilot'>
        <ListingLayout.Toolbar actions={<DownloadButton onClick={() => ({ tableId: autoPilotListId })} />}>
          <FilterDropdown
            id='auto-pilot-filter-account'
            label='Account'
            multiple
            grouped
            groupIcon={renderAccountGroupIcon}
            options={accountOptions}
            value={accountOptions.filter((option) => selectedAccountIds.includes(option.value))}
            isOptionsLoading={isAccountsLoading}
            onSelect={(_e, items) => {
              onAccountChange((Array.isArray(items) ? items : []).map((item) => item.value));
              setCurrentPage(0);
            }}
          />
          <FilterDropdown
            id='auto-pilot-filter-status'
            label='Status'
            options={STATUS_OPTIONS}
            value={selectedStatus}
            onSelect={(e) => {
              setSelectedStatus(e?.target?.value);
              setCurrentPage(0);
            }}
          />
          <FilterDropdown
            id='auto-pilot-filter-dry-run'
            label='Dry Run'
            options={DRY_RUN_OPTIONS}
            value={selectedDryRun}
            onSelect={(e) => {
              setSelectedDryRun(e?.target?.value);
              setCurrentPage(0);
            }}
          />
          <FilterDropdown
            id='auto-pilot-filter-category'
            label='Category'
            options={CATEGORY_OPTIONS}
            value={selectedCategory}
            onSelect={(e) => {
              setSelectedCategory(e?.target?.value);
              setCurrentPage(0);
            }}
          />
          <CustomSearch
            id='auto-pilot-name-search'
            value={selectedName}
            label='Search by name or id'
            onChange={(next) => {
              setSelectedName((prev) => {
                if (prev.trim() !== '' && next.trim() === '') {
                  setAppliedName('');
                  setCurrentPage(0);
                }
                return next;
              });
            }}
            onEnterPress={() => {
              setAppliedName(selectedName);
              setCurrentPage(0);
            }}
            onClear={() => {
              setSelectedName('');
              setAppliedName('');
              setCurrentPage(0);
            }}
          />
        </ListingLayout.Toolbar>
        <ListingLayout.Body>
          <CustomTable
            id={autoPilotListId}
            headers={LISTING_HEADER}
            rowsPerPage={recordsPerPage}
            tableData={data}
            onPageChange={onPageChange}
            totalRows={totalCount}
            loading={loading}
            tableHeadingCenter={['Status']}
            stickyColumnIndex='11'
            pageNumber={currentPage + 1}
          />
        </ListingLayout.Body>
      </ListingLayout>
    </>
  );
};

export default AutoOptimizeListingTable;

AutoOptimizeListingTable.propTypes = {
  defaultQuery: PropTypes.object,
  handleOpenCreateAutoOptimize: PropTypes.func,
  setAutoOptimizeData: PropTypes.func,
  refresh: PropTypes.bool,
  autoOptimizeData: PropTypes.object,
  accountOptions: PropTypes.array,
  selectedAccountIds: PropTypes.arrayOf(PropTypes.string).isRequired,
  isAccountsLoading: PropTypes.bool,
  onAccountChange: PropTypes.func,
};
