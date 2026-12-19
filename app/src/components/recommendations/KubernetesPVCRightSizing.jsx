import React, { useEffect, useRef, useState } from 'react';
import { Box, Stack, Typography } from '@mui/material';
import { Input } from '@ui/Input';
import recommendationApi, { RECOMMENDATION_STATUS } from '@api1/recommendation';
import TicketCreatePopupForm from '@components/tickets/TicketCreatePopupForm';
import Currency from '@shared/format/Currency';
import Memory from '@shared/format/Memory';
import { formatMemory } from '@lib/formatter';
import Datetime from '@shared/format/Datetime';
import { hasWriteAccess } from '@lib/auth';
import PropTypes from 'prop-types';
import { useData } from '@context/DataContext';
import { useRouter } from 'next/router';
import { applyFiltersOnRouter } from '@lib/router';
import apiUser from '@api1/user';
import RecommendationResolution from '@components/k8s/common/RecommendationResolution';
import { KubernetesPVCUtilization } from '@components/k8s/common/KubernetesTable';
import Text from '@shared/format/Text';
import { ds } from 'src/utils/colors';
import { toast as snackbar } from '@ui/Toast';
import { Modal } from '@ui/Modal';
import apiHome from '@api1/home';
import TicketLink from '@shared/links/TicketLink';
import { Link as CustomLink } from '@ui/Link';
import { EmptyState } from '@ui/EmptyState';
import Link from 'next/link';
import { useNubiGlobalChat } from '@context/NubiGlobalChatContext';
import { buildNubiOptimizePrompt } from 'src/utils/nubiPromptBuilder';
import { latestUpdatedAt } from 'src/utils/common';
import { getNubiIconUrl, useTenantBranding } from '@hooks/useTenantBranding';
import CustomTooltip from '@ui/Tooltip';
import SafeIcon from '@shared/icons/SafeIcon';

import { Card } from '@ui/Card';
import { ListingLayout } from '@ui/ListingLayout';
import { Stat } from '@ui/Stat';
import { CostCallout } from '@ui/CostCallout';
import CustomTable from '@shared/tables/CustomTable';
import { Button as DsButton } from '@ui/Button';
import { DropdownMenu as DsDropdownMenu } from '@ui/DropdownMenu';
import { ScanRefreshButton } from './ScanRefreshButton';
import RightsizingScanStatus from './RightsizingScanStatus';
import RefreshButton from '@shared/buttons/RefreshButton';
import FilterDropdown from '@ui/FilterDropdown';
import CloudProviderIcon from '@shared/icons/CloudIcon';
import MoreVertIcon from '@mui/icons-material/MoreVert';
import ConfirmationNumberOutlinedIcon from '@mui/icons-material/ConfirmationNumberOutlined';
import FileDownloadOutlinedIcon from '@mui/icons-material/FileDownloadOutlined';
import ArrowForwardIcon from '@mui/icons-material/ArrowForward';
import { FixInProgressChip } from '@components/optimise-new/FixInProgressMarker';
import { loadFixesInProgress } from '@components/optimise-new/fixInProgress';

// Leading provider icon for each cloud-provider group header in the Account filter.
const renderAccountGroupIcon = (provider) => <CloudProviderIcon cloud_provider={provider} width='14px' height='14px' />;

const KubernetesPVCRightSizingPopupForm = ({
  open,
  title = 'Kindly confirm if you wish to update the volume size?',
  onClose,
  onFailure,
  onSuccess,
  data = {},
}) => {
  const [loading, setLoading] = useState(false);
  const [updatedData, setUpdatedData] = useState({
    ...data?.recommendation?.recommendation,
    recommendedSize: data?.recommendation?.recommendation?.recommend_size,
  });

  useEffect(() => {
    setUpdatedData({
      ...data?.recommendation?.recommendation,
      recommendedSize: data?.recommendation?.recommendation?.recommend_size,
    });
  }, [data]);

  const updateVolumeRequest = (value) => {
    updatedData.recommendedSize = value;
    setUpdatedData({ ...updatedData });
  };

  const submitRecommendation = () => {
    try {
      let parsedData = Number(updatedData.recommendedSize);
      if (isNaN(parsedData)) {
        throw new Error('Invalid Volume Size');
      }
      if (parsedData <= 0) {
        throw new Error('Invalid Volume Size');
      }
      updatedData.recommendedSize = parsedData;
    } catch {
      snackbar.error('Invalid Volume Size');
      return;
    }
    setLoading(true);
    recommendationApi
      .applyRecommendation(data.account_id, data.id, updatedData)
      .then((res) => {
        if (res?.errors) {
          snackbar.error('Failed to update volume size');
          onFailure(false);
        } else {
          snackbar.success('Volume Size Updated Successfully');
          onSuccess(true);
        }
      })
      .catch(() => {
        snackbar.error('Failed to update volume size');
        onFailure(false);
      })
      .finally(() => {
        setLoading(false);
      });
  };

  return (
    <>
      <Modal open={open} handleClose={() => (loading ? undefined : onClose(false))} title={title} loader={loading}>
        <Box display='flex' justifyContent='end' />
        <Box
          display='flex'
          flexDirection='column'
          justifyContent='space-between'
          alignItems='left'
          m={`0px ${ds.space[3]} ${ds.space.mul(0, 10)} ${ds.space[3]}`}
        >
          <Box sx={{ mt: 2 }}>
            <Input
              size='sm'
              value={String(updatedData?.recommendedSize ?? '')}
              id='volume-size'
              label='New Volume Size (GB)'
              type='number'
              onChange={updateVolumeRequest}
            />
          </Box>
        </Box>
        <Stack spacing={1} direction='row' sx={{ float: 'right', '& button': { minWidth: '140px' } }} mb={2} mx={ds.space.mul(0, 10)}>
          <DsButton size='md' tone='secondary' onClick={() => onClose(false)} disabled={loading}>
            Cancel
          </DsButton>
          <DsButton size='md' onClick={() => submitRecommendation()} disabled={!updatedData.recommendedSize || loading} loading={loading}>
            Update Resource
          </DsButton>
        </Stack>
      </Modal>
    </>
  );
};

KubernetesPVCRightSizingPopupForm.propTypes = {
  open: PropTypes.bool,
  title: PropTypes.string,
  onClose: PropTypes.func,
  onSuccess: PropTypes.func,
  onFailure: PropTypes.func,
  data: PropTypes.object,
};

const KubernetesPVCRightSizing = ({ enabledSummary = true, enabledFilters = true, isOptimisePage = false, ...props }) => {
  const router = useRouter();
  const { assistantName } = useTenantBranding();
  const kubernetesPvcRightSizingTable = 'kubernetesPvcRightSizingTable';
  const { selectedCluster, allCluster } = useData();
  // In-progress rows stay listed (marked with the fix that is running), as on the Optimize page.
  const [recommendationStatus, setRecommendationStatus] = useState(['Open', 'InProgress']);
  const fixesRef = useRef(new Map());
  const [selectedNamespace, setSelectedNamespace] = useState(router?.query?.namespace || '');
  const [selectedAccountId, setSelectedAccountId] = useState(props?.kubernetes?.id);
  const { openWithContext: openNubiChat } = useNubiGlobalChat();

  useEffect(() => {
    setSelectedAccountId(props?.kubernetes?.id);
  }, [props?.kubernetes?.id]);

  const handleExportDownload = async (format) => {
    try {
      const exportFormat = format === 'xlsx' ? 'xlsx' : 'csv';
      const response = await recommendationApi.exportRecommendations({
        accountId: selectedAccountId,
        category: 'RightSizing',
        ruleName: 'pv_rightsize',
        namespace: selectedNamespace || undefined,
        status: recommendationStatus.length > 0 ? recommendationStatus : undefined,
        format: exportFormat,
      });

      if (response?.data?.data?.recommendation_export) {
        const { file_data, filename, content_type } = response.data.data.recommendation_export;
        const byteCharacters = atob(file_data);
        const byteNumbers = new Array(byteCharacters.length);
        for (let i = 0; i < byteCharacters.length; i++) {
          byteNumbers[i] = byteCharacters.charCodeAt(i);
        }
        const byteArray = new Uint8Array(byteNumbers);
        const blob = new Blob([byteArray], { type: content_type });
        const url = window.URL.createObjectURL(blob);
        const link = document.createElement('a');
        link.href = url;
        link.download = filename;
        document.body.appendChild(link);
        link.click();
        document.body.removeChild(link);
        window.URL.revokeObjectURL(url);
        snackbar.success('Export downloaded successfully');
      } else {
        snackbar.error('Export failed: No data received');
      }
    } catch (error) {
      console.error('Export error:', error);
      snackbar.error(`Export failed: ${error.message}`);
    }
  };

  const [kubernetesAbandonedWorkloads, setKubernetesAbandonedWorkloads] = useState([]);
  const [kubernetesAbandonedWorkloadsCount, setKubernetesAbandonedWorkloadsCount] = useState(0);
  const [lastRefreshed, setLastRefreshed] = useState(null);
  const scanStatusRef = useRef(null);
  const [totalRecommendationsCount, setTotalRecommendationsCount] = useState(0);
  const [totalEstimatedSavings, setTotalEstimatedSavings] = useState(0);
  const [isTicketCreateFormOpen, setIsTicketCreateFormOpen] = useState(false);
  const [ticketData, setTicketData] = useState({});
  const [page, setPage] = useState(0);
  const [rowsPerPage, setRowsPerPage] = useState(apiUser.getUserPreferencesTablePageSize());
  const [namespaces, setNamespaces] = useState([]);
  const [accounts, setAccounts] = useState([]);
  const rawPVCRef = useRef([]);

  useEffect(() => {
    if (router.isReady && router.query.namespace) {
      if (namespaces && namespaces.length > 0) {
        const namespaceExists = namespaces.find((ns) => ns === router.query.namespace);
        if (namespaceExists) {
          setSelectedNamespace(router.query.namespace);
        } else {
          setSelectedNamespace('');
          applyFiltersOnRouter(router, { namespace: '' });
        }
      }
    } else {
      setSelectedNamespace('');
    }
  }, [router.isReady, router.query.namespace, namespaces]);
  const [loading, setLoading] = useState(false);
  const [openKubernetesPVRightSizingUpdatePopupForm, setOpenKubernetesPVRightSizingUpdatePopupForm] = useState(false);
  const [kubernetesPVRightSizingUpdatePopupFormFormData, setKubernetesPVRightSizingUpdatePopupFormFormData] = useState({});

  const changePage = (page, limit) => {
    setPage(page - 1);
    setRowsPerPage(limit);
  };

  const closeTicketCreateForm = () => {
    setIsTicketCreateFormOpen(false);
  };

  const getTicketDescription = (data) => {
    let description = '';
    description += '**Name**: ' + data?.recommendation?.spec?.claimRef?.name + '\n';
    description += '**Namespaces**: ' + data?.recommendation?.spec?.claimRef?.namespace + '\n';
    description += '**Current Capacity**: ' + formatMemory(data?.recommendation?.recommendation?.capacity) + '\n';
    description += '**Current Usage**: ' + formatMemory(data?.recommendation?.recommendation?.usage?.current) + '\n';
    description += '**Recommended Capacity**: ' + formatMemory(data?.recommendation?.recommendation?.recommend_size, 'gb') + '\n';
    return description;
  };

  useEffect(() => {
    listPVCRightSizingRecommendations();
  }, [selectedAccountId, page, recommendationStatus, selectedNamespace, rowsPerPage, accounts.length]);

  const buildRow = (item) => {
    let data = [];
    let name = item?.recommendation?.spec?.claimRef?.name;
    let nameSpace = item?.recommendation?.spec?.claimRef?.namespace;

    data.push({
      component: (
        <>
          <Text value={name} showAutoEllipsis />
          {nameSpace && <Text value={nameSpace} secondaryText />}
          {isOptimisePage && (
            <Box sx={{ display: 'flex', gap: 'var(--ds-space-1)' }}>
              <Text value={'acc: '} secondaryText />
              <CustomLink
                href={{
                  pathname: `/kubernetes/details/${item.account_id}`,
                }}
                target='_blank'
                secondaryText
              >
                {getAccountName(item.account_id)}
              </CustomLink>
            </Box>
          )}
          {item.ticket !== undefined ? <TicketLink ticketURL={item.ticket?.url} ticketID={item.ticket?.ticket_id} /> : ''}
        </>
      ),
      drilldownQuery: {
        data: item,
        pvcName: item?.recommendation?.spec?.claimRef?.name,
        namespaceName: nameSpace,
        recommendation: item,
      },
    });
    data.push({
      component: <Memory value={item?.recommendation?.recommendation?.capacity || null} />,
    });
    data.push({
      component: <Memory value={item?.recommendation?.recommendation?.usage?.current || null} />,
    });
    data.push({
      component: <Memory value={item?.recommendation?.recommendation?.recommend_size || null} sourceUnit='gb' />,
    });
    data.push({
      component: <Text value={(item?.recommendation?.duration || '7') + ' D'} />,
    });
    data.push({
      component: <Currency value={item?.estimated_savings} precison={1} />,
    });
    data.push({ component: <Datetime value={item.updated_at} /> });
    data.push({
      component: (
        <Box
          onClick={(e) => e.stopPropagation()}
          sx={{ display: 'inline-flex', alignItems: 'center', justifyContent: 'flex-end', gap: 'var(--ds-space-1)' }}
        >
          {fixesRef.current.has(item.id) && <FixInProgressChip fix={fixesRef.current.get(item.id)} id={`pvc-rs-fix-in-progress-${item.id}`} />}
          {!fixesRef.current.has(item.id) && hasWriteAccess(item.account_id || selectedAccountId) && (
            <DsButton
              tone='secondary'
              size='xs'
              id={`pvc-rs-resolve-${item.id}`}
              trailingAccent={<ArrowForwardIcon />}
              onClick={(e) => {
                e.stopPropagation();
                resolvePVRightSizing(item);
              }}
            >
              Optimize
            </DsButton>
          )}
          <CustomTooltip title={`Ask ${assistantName}`} placement='top'>
            <span>
              <DsButton
                tone='ghost'
                size='xs'
                composition='icon-only'
                aria-label={`Ask ${assistantName}`}
                id={`pvc-rs-ask-nubi-${item.id}`}
                icon={<SafeIcon src={getNubiIconUrl()} alt='' width={16} height={16} />}
                onClick={() => {
                  const prompt = buildNubiOptimizePrompt({
                    ruleName: 'PVC Right Sizing',
                    category: 'RightSizing',
                    severity: item.severity || 'Info',
                    resourceName: name || '',
                    resourceType: 'PersistentVolumeClaim',
                    namespace: nameSpace || '',
                    accountName: isOptimisePage ? getAccountName(item.account_id) : undefined,
                    estimatedSavings: item.estimated_savings || undefined,
                    brief: `PVC ${name} current allocation: ${formatMemory(item?.recommendation?.recommendation?.capacity)}, usage: ${formatMemory(
                      item?.recommendation?.recommendation?.usage?.current
                    )}, recommended: ${formatMemory(item?.recommendation?.recommendation?.recommend_size, 'gb')}.`,
                  });
                  openNubiChat({
                    accountId: item.account_id || selectedAccountId,
                    sessionId: `recom_${item.id}`,
                    query: prompt,
                    categorySource: 'Optimize',
                  });
                }}
              />
            </span>
          </CustomTooltip>
          <DsDropdownMenu
            align='end'
            size='sm'
            items={[
              {
                id: `pvc-action-ticket-${item.id}`,
                label: item.ticket?.ticket_id ? `Ticket: ${item.ticket.ticket_id}` : 'Create ticket',
                icon: <ConfirmationNumberOutlinedIcon sx={{ fontSize: ds.text.title }} />,
                disabled: !!item.ticket?.ticket_id,
                onSelect: () => {
                  setTicketData(item);
                  setIsTicketCreateFormOpen(true);
                },
              },
            ]}
            trigger={
              <DsButton
                tone='ghost'
                size='xs'
                composition='icon-only'
                icon={<MoreVertIcon />}
                aria-label='More actions'
                id={`pvc-action-menu-${item.id}`}
              />
            }
          />
        </Box>
      ),
    });

    return data;
  };

  const listPVCRightSizingRecommendations = () => {
    if (!selectedAccountId && !isOptimisePage) {
      return;
    }
    if (isOptimisePage && accounts.length === 0) {
      return;
    }
    setLoading(true);
    setKubernetesAbandonedWorkloads([]);
    recommendationApi
      .getK8sRecommendation({
        accountId: selectedAccountId,
        category: 'RightSizing',
        ruleName: 'pv_rightsize',
        resourceNamespace: selectedNamespace,
        status: recommendationStatus,
        limit: rowsPerPage,
        offset: page * rowsPerPage,
        fetchTicket: true,
      })
      .then(async (res) => {
        const rawItems = res?.data?.recommendation || [];
        fixesRef.current = await loadFixesInProgress(rawItems);
        setLoading(false);
        rawPVCRef.current = rawItems;
        setLastRefreshed(latestUpdatedAt(rawItems));
        setKubernetesAbandonedWorkloadsCount(res?.data?.recommendation_aggregate?.aggregate?.count || 0);
        setKubernetesAbandonedWorkloads(rawItems.map(buildRow));
      })
      .catch(() => {
        setLoading(false);
      });
  };

  useEffect(() => {
    if (!selectedAccountId && !isOptimisePage) {
      return;
    }
    recommendationApi
      .getK8sRecommendationSummary({
        accountId: selectedAccountId,
        category: 'RightSizing',
        ruleName: 'pv_rightsize',
        status: ['Open', 'InProgress'],
      })
      .then((res) => {
        setTotalRecommendationsCount(res?.data?.recommendation_aggregate.aggregate.count);
        setTotalEstimatedSavings(res?.data?.recommendation_aggregate.aggregate.sum?.estimated_savings);
      })
      .catch((error) => {
        console.error(error);
      });
  }, [selectedAccountId]);

  useEffect(() => {
    if (!selectedAccountId && !isOptimisePage) {
      return;
    }
    recommendationApi
      .listRecommendationNamesapces({
        accountId: selectedAccountId,
        category: 'RightSizing',
        ruleName: 'pv_rightsize',
        status: recommendationStatus,
      })
      .then((res) => {
        setNamespaces(res);
      });
  }, [selectedAccountId, recommendationStatus]);

  const getAccountName = (id) => {
    const filteredAcc = accounts.find((ac) => ac.id == id);
    return filteredAcc?.account_name || id || '-';
  };

  useEffect(() => {
    if (isOptimisePage) {
      if (allCluster?.length) {
        setAccounts(allCluster);
      } else {
        apiHome.getCloudAccounts('K8s').then((res) => {
          setAccounts(res);
        });
      }
    }
  }, [isOptimisePage, allCluster]);

  const handleTicketSuccess = ({ ticketId, url } = {}) => {
    const idx = rawPVCRef.current.findIndex((item) => item.id === ticketData.id);
    if (idx === -1) return;
    rawPVCRef.current[idx] = { ...rawPVCRef.current[idx], ticket: { ticket_id: ticketId, url } };
    setKubernetesAbandonedWorkloads((prev) => {
      const next = [...prev];
      next[idx] = buildRow(rawPVCRef.current[idx]);
      return next;
    });
  };

  const handleTicketFailure = (res) => {
    snackbar.error(`Failed! ${res}.`);
  };

  const onAccountFilterChange = (e) => {
    setSelectedAccountId(e.target.value);
    setPage(0);
    applyFiltersOnRouter(router, { accountIds: e.target.value });
  };

  const closePVRightSizingUpdatePopupForm = (isSuccess) => {
    setOpenKubernetesPVRightSizingUpdatePopupForm(false);
    if (isSuccess) {
      listPVCRightSizingRecommendations();
    }
  };

  const resolvePVRightSizing = (row) => {
    setKubernetesPVRightSizingUpdatePopupFormFormData(row);
    setOpenKubernetesPVRightSizingUpdatePopupForm(true);
  };

  const tableHeaders = [
    'PVC Name',
    'Current Allocation',
    'Current Usage',
    'Recommended Allocation',
    'Observation Duration',
    'Savings/mo',
    'Updated At',
    '',
  ];

  if (!isOptimisePage && !selectedCluster?.agent?.connection_status?.prometheusConnection) {
    return (
      <Card id='pvc-right-sizing' sx={{ padding: 'var(--ds-space-4) var(--ds-space-5)' }}>
        <EmptyState
          illustration='first-time'
          title='Agent Not Connected'
          description='Prometheus is not connected for this cluster. Connect an agent to start monitoring.'
        >
          <Typography sx={{ fontSize: 'var(--ds-text-body)', color: ds.gray[600], mt: 'var(--ds-space-2)' }}>
            Check the{' '}
            <Link href={`/agentHealth?accountId=${selectedAccountId}#agent`} style={{ color: ds.blue[500] }}>
              Agent Health
            </Link>{' '}
            page for connection details.
          </Typography>
        </EmptyState>
      </Card>
    );
  }

  const heading = props.heading === undefined ? 'PVC Right Sizing' : props.heading;

  return (
    <>
      <TicketCreatePopupForm
        open={isTicketCreateFormOpen}
        handleClose={closeTicketCreateForm}
        onClose={closeTicketCreateForm}
        onSuccess={handleTicketSuccess}
        onFailure={handleTicketFailure}
        ticketData={{
          subject: 'Update PVC Size - ' + ticketData.recommendation?.spec?.claimRef?.name,
          description: getTicketDescription(ticketData),
          accountId: ticketData.account_id || selectedAccountId,
        }}
        ticketUrl={{}}
        reference={{
          id: ticketData?.id,
          type: 'kubernetes',
        }}
      />
      {enabledSummary && (
        <Box
          sx={{
            display: 'flex',
            flex: 1,
            flexDirection: 'row',
            gap: ds.space[3],
            '& > *': { maxWidth: `calc((100% - 3 * ${ds.space[3]}) / 4)` },
          }}
          mt={2}
          mb={2}
        >
          <Card size='sm' sx={{ flex: 1, minWidth: 0 }}>
            <Stat
              size='md'
              label='Total Recommendations'
              info={{ tooltip: 'Active PVC right-sizing recommendations across all namespaces' }}
              value={Number.isFinite(totalRecommendationsCount) ? totalRecommendationsCount.toLocaleString() : totalRecommendationsCount ?? '—'}
            />
          </Card>
          <Card size='sm' sx={{ flex: 1, minWidth: 0 }}>
            <Stat
              size='md'
              label='Savings Potential'
              info={{ tooltip: 'Estimated monthly savings if every PVC recommendation is applied' }}
              value={
                totalEstimatedSavings == null || totalEstimatedSavings === '-' ? (
                  '—'
                ) : (
                  <CostCallout size='lg' tone='high-savings' value={Number(totalEstimatedSavings) || 0} period='/ mo' />
                )
              }
            />
          </Card>
        </Box>
      )}

      <ListingLayout id='pvc-rightsizing'>
        <ListingLayout.Toolbar
          title={heading || undefined}
          data-testid='pvc-rs-filter-toolbar'
          actions={
            <>
              {!isOptimisePage && (
                <ScanRefreshButton
                  accountId={selectedAccountId}
                  jobName='volume_analyzer'
                  idPrefix='pvc'
                  beforeQueue={() => scanStatusRef.current?.beforeQueue()}
                  onQueued={() => scanStatusRef.current?.queued()}
                />
              )}
              {!isOptimisePage && (
                <RightsizingScanStatus
                  ref={scanStatusRef}
                  accountId={selectedAccountId}
                  kind='volume'
                  idPrefix='pvc'
                  fallbackLastScan={lastRefreshed}
                  onFinished={listPVCRightSizingRecommendations}
                />
              )}
              <DsDropdownMenu
                align='end'
                size='sm'
                items={[
                  { id: 'export-csv', label: 'Download CSV', onSelect: () => handleExportDownload('csv') },
                  { id: 'export-xlsx', label: 'Download Excel (XLSX)', onSelect: () => handleExportDownload('xlsx') },
                ]}
                trigger={
                  <DsButton
                    tone='secondary'
                    size='sm'
                    composition='icon-only'
                    icon={<FileDownloadOutlinedIcon />}
                    aria-label='Download'
                    id='pvc-download'
                  />
                }
              />
              {!isOptimisePage && <RefreshButton id='pvc-refresh' onRefresh={listPVCRightSizingRecommendations} loading={loading} />}
            </>
          }
        >
          {enabledFilters && (
            <>
              {isOptimisePage && (
                <FilterDropdown
                  id='pvc-filter-account'
                  label='Account'
                  grouped
                  groupIcon={renderAccountGroupIcon}
                  options={accounts.map((acc) => ({
                    label: acc.label || acc.account_name,
                    value: acc.id || acc.value,
                    group: acc.cloud_provider || 'Other',
                  }))}
                  value={
                    accounts
                      .map((acc) => ({ label: acc.label || acc.account_name, value: acc.id || acc.value, group: acc.cloud_provider || 'Other' }))
                      .find((o) => o.value === selectedAccountId) ?? null
                  }
                  onSelect={(_e, item) => onAccountFilterChange({ target: { value: item?.value || '' } })}
                />
              )}
              <FilterDropdown
                id='pvc-filter-status'
                label='Status'
                multiple
                options={RECOMMENDATION_STATUS.map((s) => ({ label: s === 'InProgress' ? 'In Progress' : s, value: s }))}
                value={recommendationStatus.map((s) => ({ label: s === 'InProgress' ? 'In Progress' : s, value: s }))}
                onSelect={(_e, items) => {
                  setRecommendationStatus((Array.isArray(items) ? items : []).map((it) => it.value));
                  setPage(0);
                }}
              />
              <FilterDropdown
                id='pvc-filter-namespace'
                label='Namespace'
                options={(namespaces || []).map((n) => ({ label: n, value: n }))}
                value={selectedNamespace ? { label: selectedNamespace, value: selectedNamespace } : null}
                onSelect={(_e, item) => {
                  const value = item?.value || '';
                  setSelectedNamespace(value);
                  applyFiltersOnRouter(router, { namespace: value });
                  setPage(0);
                }}
              />
            </>
          )}
        </ListingLayout.Toolbar>

        <ListingLayout.Body>
          <CustomTable
            id={kubernetesPvcRightSizingTable}
            headers={tableHeaders}
            tableData={kubernetesAbandonedWorkloads}
            rowsPerPage={rowsPerPage}
            totalRows={kubernetesAbandonedWorkloadsCount}
            onPageChange={changePage}
            pageNumber={page + 1}
            loading={loading}
            showUpdatedEmptyData={props.showUpdatedEmptyData}
            showExpandable={true}
            expandable={{
              tabs: [
                {
                  text: 'Utilization Trends',
                  componentFn: (_option, drilldownQuery) => (
                    <KubernetesPVCUtilization accountId={drilldownQuery?.recommendation?.account_id} query={drilldownQuery} />
                  ),
                },
                {
                  text: 'Resolutions',
                  componentFn: (_option, drilldownQuery) => <RecommendationResolution recommendation={drilldownQuery?.recommendation} />,
                },
              ],
            }}
          />
        </ListingLayout.Body>

        <KubernetesPVCRightSizingPopupForm
          open={openKubernetesPVRightSizingUpdatePopupForm}
          onClose={(isSuccess) => closePVRightSizingUpdatePopupForm(isSuccess)}
          onSuccess={(isSuccess) => closePVRightSizingUpdatePopupForm(isSuccess)}
          onFailure={(isSuccess) => closePVRightSizingUpdatePopupForm(isSuccess)}
          data={kubernetesPVRightSizingUpdatePopupFormFormData}
        />
      </ListingLayout>
    </>
  );
};

KubernetesPVCRightSizing.propTypes = {
  heading: PropTypes.string,
  kubernetes: PropTypes.object,
  showUpdatedEmptyData: PropTypes.bool,
  enabledSummary: PropTypes.bool,
  enabledFilters: PropTypes.bool,
  isOptimisePage: PropTypes.bool,
};

export default KubernetesPVCRightSizing;
