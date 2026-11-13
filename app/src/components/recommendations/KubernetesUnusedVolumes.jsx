import { Box } from '@mui/material';
import React, { useEffect, useRef, useState } from 'react';
import { useRouter } from 'next/router';
import recommendationApi, { RECOMMENDATION_STATUS } from '@api1/recommendation';
import Currency from '@shared/format/Currency';
import Datetime from '@shared/format/Datetime';
import KubernetesUnusedVolumeUpdatePopupForm from './KubernetesUnusedVolumeUpdateForm';
import TicketCreatePopupForm from '@components/tickets/TicketCreatePopupForm';
import { hasWriteAccess } from '@lib/auth';
import PropTypes from 'prop-types';
import { useData } from '@context/DataContext';
import RecommendationResolution from '@components/k8s/common/RecommendationResolution';
import apiUser from '@api1/user';
import Text from '@shared/format/Text';
import { ds } from 'src/utils/colors';
import { toast as snackbar } from '@ui/Toast';
import apiHome from '@api1/home';
import { applyFiltersOnRouter } from '@lib/router';
import TicketLink from '@shared/links/TicketLink';
import { Link as CustomLink } from '@ui/Link';
import { useNubiGlobalChat } from '@context/NubiGlobalChatContext';
import { buildNubiOptimizePrompt } from 'src/utils/nubiPromptBuilder';
import { latestUpdatedAt } from 'src/utils/common';
import { getNubiIconUrl, useTenantBranding } from '@hooks/useTenantBranding';
import CustomTooltip from '@ui/Tooltip';
import SafeIcon from '@shared/icons/SafeIcon';
import useRecommendationExport from '@hooks/useRecommendationExport';

// DS V2 primitives — phased in alongside the legacy components. Visual swap only;
// API calls, handlers, and modal forms are untouched.
import { Card } from '@ui/Card';
import { ListingLayout } from '@ui/ListingLayout';
import { Stat } from '@ui/Stat';
import { CostCallout } from '@ui/CostCallout';
import CustomTable from '@shared/tables/CustomTable';
import { Button as DsButton } from '@ui/Button';
import { DropdownMenu as DsDropdownMenu } from '@ui/DropdownMenu';
import { ScanRefreshButton } from './ScanRefreshButton';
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

const UNUSED_VOLUME_HEADER = [
  { name: 'Name', width: '30%' },
  { name: 'Last Namespace', width: '20%' },
  { name: 'Last Claim', width: '15%' },
  { name: 'Size', width: '5%' },
  { name: 'Savings/mo', width: '5%' },
  { name: 'Created At', width: '5%' },
  { name: 'Updated At', width: '5%' },
  { name: '', width: '5%' },
];

const KubernetesUnusedVolumes = ({ isOptimisePage = false, resourceIds, groupName, ...props }) => {
  const router = useRouter();
  const { assistantName } = useTenantBranding();
  const [kubernetesUnusedVolume, setKubernetesUnusedVolume] = useState([]);
  const [kubernetesUnusedVolumeCount, setKubernetesUnusedVolumeCount] = useState(0);
  const [lastRefreshed, setLastRefreshed] = useState(null);
  const [totalRecommendationsCount, setTotalRecommendationsCount] = useState(0);
  const [kubernetesUnusedVolumeEstimatedSaving, setKubernetesUnusedVolumeEstimatedSaving] = useState(0);
  const [openKubernetesUnusedVolumeUpdatePopupForm, setOpenKubernetesUnusedVolumeUpdatePopupForm] = useState(false);
  const [kubernetesUnusedVolumeUpdatePopupFormData, setKubernetesUnusedVolumeUpdatePopupFormData] = useState({});
  const [isTicketCreateFormOpen, setIsTicketCreateFormOpen] = useState(false);
  const [ticketData, setTicketData] = useState({});
  const [page, setPage] = useState(0);
  const [loading, setLoading] = useState(false);
  // In-progress rows stay listed (marked with the fix that is running), as on the Optimize page.
  const [recommendationStatus, setRecommendationStatus] = useState(['Open', 'InProgress']);
  const fixesRef = useRef(new Map());
  const [accounts, setAccounts] = useState([]);
  const [selectedAccountId, setSelectedAccountId] = useState(props?.kubernetes?.id);
  const { openWithContext: openNubiChat } = useNubiGlobalChat();

  useEffect(() => {
    setSelectedAccountId(props?.kubernetes?.id);
  }, [props?.kubernetes?.id]);

  const kubernetesUnusedVolumeTable = 'kubernetesUnusedVolumeTable';
  const { allCluster } = useData();
  const accountsRef = useRef(accounts);
  const rawUnusedVolumesRef = useRef([]);

  const { handleExportDownload } = useRecommendationExport({
    accountId: selectedAccountId,
    category: 'RightSizing',
    ruleName: 'unused_pvc',
    status: recommendationStatus,
  });

  useEffect(() => {
    accountsRef.current = accounts;
  }, [accounts]);

  const [rowsPerPage, setRowsPerPage] = useState(apiUser.getUserPreferencesTablePageSize());

  const changePage = (page, limit) => {
    setPage(page - 1);
    setRowsPerPage(limit);
  };

  const resolveUnusedVolume = (row) => {
    setKubernetesUnusedVolumeUpdatePopupFormData({
      id: row.id,
      name: row.recommendation?.metadata?.name,
      accountId: props.kubernetes?.id || row?.account_id,
    });
    setOpenKubernetesUnusedVolumeUpdatePopupForm(true);
  };

  const closeTicketCreateForm = () => {
    setIsTicketCreateFormOpen(false);
  };

  const getTicketDescription = (data) => {
    let description = '';
    description += '**Name**: ' + data?.recommendation?.metadata?.name + '\n';
    description += '**Size**: ' + data?.recommendation?.spec?.capacity?.storage + '\n';
    description += '**Last Namespace**: ' + data?.recommendation?.spec?.claimRef?.namespace + '\n';
    description += '**Last Claim**: ' + data?.recommendation?.spec?.claimRef?.name + '\n';
    description += '**Age**: ' + data?.recommendation?.metadata?.creationTimestamp + '\n';
    return description;
  };

  const openTicketForData = (data) => {
    setTicketData(data);
    setIsTicketCreateFormOpen(true);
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

  useEffect(() => {
    listUnusedVolumes();
  }, [selectedAccountId, page, recommendationStatus, rowsPerPage, accounts.length, resourceIds]);

  const tableHeaders = React.useMemo(() => {
    if (!groupName) {
      return UNUSED_VOLUME_HEADER;
    }
    const newHeaders = [...UNUSED_VOLUME_HEADER];
    newHeaders[0] = `Name (${groupName} Group)`;
    return newHeaders;
  }, [groupName]);

  const getAccountName = (id) => {
    const filteredAcc = accountsRef.current?.find((ac) => ac.id == id);
    return filteredAcc?.account_name || id || '-';
  };

  const buildRow = (item) => {
    let data = [];

    data.push({
      component: (
        <>
          <Text value={item.recommendation?.metadata?.name} sx={{ color: ds.blue[500] }} />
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
          {item.ticket && <TicketLink ticketURL={item.ticket?.url} ticketID={item.ticket?.ticket_id} />}
        </>
      ),
      drilldownQuery: {
        recommendation: item,
      },
    });
    data.push({
      component: <Text value={item.recommendation?.spec?.claimRef?.namespace} showAutoEllipsis />,
    });
    data.push({
      component: <Text value={item.recommendation?.spec?.claimRef?.name} showAutoEllipsis />,
    });
    data.push({
      component: <Text value={item.recommendation?.spec?.capacity?.storage} />,
    });
    data.push({ component: <Currency value={item.estimated_savings} precison={1} /> });
    data.push({
      component: <Datetime value={item.recommendation?.metadata?.creationTimestamp} />,
    });
    data.push({ component: <Datetime value={item.updated_at} /> });
    data.push({
      component: (
        <Box
          onClick={(e) => e.stopPropagation()}
          sx={{ display: 'inline-flex', alignItems: 'center', justifyContent: 'flex-end', gap: 'var(--ds-space-1)' }}
        >
          {fixesRef.current.has(item.id) && <FixInProgressChip fix={fixesRef.current.get(item.id)} id={`uv-fix-in-progress-${item.id}`} />}
          {!fixesRef.current.has(item.id) && hasWriteAccess(item.account_id || selectedAccountId) && (
            <DsButton
              tone='secondary'
              size='xs'
              id={`uv-resolve-${item.id}`}
              trailingAccent={<ArrowForwardIcon />}
              onClick={() => resolveUnusedVolume(item)}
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
                id={`unused-vol-ask-nubi-${item.id}`}
                icon={<SafeIcon src={getNubiIconUrl()} alt='' width={16} height={16} />}
                onClick={() => {
                  const prompt = buildNubiOptimizePrompt({
                    ruleName: 'Unused PVC',
                    category: 'RightSizing',
                    severity: item.severity || 'Info',
                    resourceName: item.recommendation?.metadata?.name || '',
                    resourceType: 'PersistentVolume',
                    namespace: item.recommendation?.spec?.claimRef?.namespace || '',
                    accountName: isOptimisePage ? getAccountName(item.account_id) : undefined,
                    estimatedSavings: item.estimated_savings || undefined,
                    brief: `Volume ${item.recommendation?.metadata?.name} appears unused. Last claim: ${
                      item.recommendation?.spec?.claimRef?.name || 'N/A'
                    }, Size: ${item.recommendation?.spec?.capacity?.storage || 'N/A'}.`,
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
                id: `uv-action-ticket-${item.id}`,
                label: item.ticket?.ticket_id ? `Ticket: ${item.ticket.ticket_id}` : 'Create ticket',
                icon: <ConfirmationNumberOutlinedIcon sx={{ fontSize: ds.text.title }} />,
                disabled: !!item.ticket?.ticket_id,
                onSelect: () => openTicketForData(item),
              },
            ]}
            trigger={
              <DsButton
                tone='ghost'
                size='xs'
                composition='icon-only'
                icon={<MoreVertIcon />}
                aria-label='More actions'
                id={`uv-action-menu-${item.id}`}
              />
            }
          />
        </Box>
      ),
    });
    return data;
  };

  const listUnusedVolumes = () => {
    if (!selectedAccountId && !isOptimisePage) {
      return;
    }
    if (isOptimisePage && accounts.length === 0) {
      return;
    }
    setLoading(true);
    setKubernetesUnusedVolume([]);
    recommendationApi
      .getK8sRecommendation({
        accountId: selectedAccountId,
        category: 'RightSizing',
        ruleName: 'unused_pvc',
        status: recommendationStatus,
        limit: rowsPerPage,
        offset: page * rowsPerPage,
        fetchTicket: true,
        resource_ids: resourceIds,
      })
      .then(async (res) => {
        const rawItems = res?.data?.recommendation || [];
        fixesRef.current = await loadFixesInProgress(rawItems);
        setLoading(false);
        setLastRefreshed(latestUpdatedAt(rawItems));
        rawUnusedVolumesRef.current = rawItems;
        setKubernetesUnusedVolume(rawItems.map(buildRow));
        setKubernetesUnusedVolumeCount(res?.data?.recommendation_aggregate?.aggregate?.count || 0);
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
        ruleName: 'unused_pvc',
        status: ['Open', 'InProgress'],
        resource_ids: resourceIds,
      })
      .then((res) => {
        setTotalRecommendationsCount(res?.data?.recommendation_aggregate?.aggregate?.count || 0);
        setKubernetesUnusedVolumeEstimatedSaving(res?.data?.recommendation_aggregate.aggregate.sum.estimated_savings);
      })
      .catch((error) => {
        console.error(error);
      });
  }, [selectedAccountId, resourceIds]);

  const handleTicketSuccess = ({ ticketId, url } = {}) => {
    const idx = rawUnusedVolumesRef.current.findIndex((item) => item.id === ticketData.id);
    if (idx === -1) return;
    const updatedItem = { ...rawUnusedVolumesRef.current[idx], ticket: { ticket_id: ticketId, url } };
    rawUnusedVolumesRef.current[idx] = updatedItem;
    setKubernetesUnusedVolume((prev) => {
      const next = [...prev];
      next[idx] = buildRow(updatedItem);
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

  const heading = props.heading === undefined ? 'Unused Volumes' : props.heading;

  return (
    <>
      <TicketCreatePopupForm
        open={isTicketCreateFormOpen}
        handleClose={closeTicketCreateForm}
        onClose={closeTicketCreateForm}
        onSuccess={handleTicketSuccess}
        onFailure={handleTicketFailure}
        ticketData={{
          subject: 'Remove Unused Volume - ' + ticketData?.recommendation?.metadata?.name,
          description: getTicketDescription(ticketData),
          accountId: ticketData?.account_id || selectedAccountId,
        }}
        ticketUrl={{}}
        reference={{
          id: ticketData?.id,
          type: 'kubernetes',
        }}
      />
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
            info={{ tooltip: 'Active unused-volume recommendations across the selected scope' }}
            value={Number.isFinite(totalRecommendationsCount) ? totalRecommendationsCount.toLocaleString() : totalRecommendationsCount ?? '—'}
          />
        </Card>
        <Card size='sm' sx={{ flex: 1, minWidth: 0 }}>
          <Stat
            size='md'
            label='Total Cost'
            info={{ tooltip: 'Current monthly spend across the unused volumes listed below' }}
            value={
              kubernetesUnusedVolumeEstimatedSaving == null ? (
                '—'
              ) : (
                <CostCallout size='lg' tone='neutral' value={Number(kubernetesUnusedVolumeEstimatedSaving) || 0} period='/ mo' />
              )
            }
          />
        </Card>
        <Card size='sm' sx={{ flex: 1, minWidth: 0 }}>
          <Stat
            size='md'
            label='Savings Potential'
            info={{ tooltip: 'Estimated yearly savings if every unused volume is removed' }}
            value={<CostCallout size='lg' tone='high-savings' value={(Number(kubernetesUnusedVolumeEstimatedSaving) || 0) * 12} period='/ yr' />}
          />
        </Card>
      </Box>

      <KubernetesUnusedVolumeUpdatePopupForm
        open={openKubernetesUnusedVolumeUpdatePopupForm}
        onClose={() => setOpenKubernetesUnusedVolumeUpdatePopupForm(false)}
        onSuccess={() => {
          setOpenKubernetesUnusedVolumeUpdatePopupForm(false);
          snackbar.success('Volume Deleted Successfully ');
          listUnusedVolumes();
        }}
        onFailure={() => {
          setOpenKubernetesUnusedVolumeUpdatePopupForm(false);
          snackbar.error(`Failed to delete Volume ${kubernetesUnusedVolumeUpdatePopupFormData.name}`);
        }}
        data={kubernetesUnusedVolumeUpdatePopupFormData}
      />

      <ListingLayout id='unused-volume'>
        <ListingLayout.Toolbar
          title={heading || undefined}
          data-testid='uv-filter-toolbar'
          actions={
            <>
              {!isOptimisePage && <ScanRefreshButton accountId={selectedAccountId} jobName='unused_pv' idPrefix='uv' lastRefreshed={lastRefreshed} />}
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
                    id='uv-download'
                  />
                }
              />
              {!isOptimisePage && <RefreshButton id='uv-refresh' onRefresh={listUnusedVolumes} loading={loading} />}
            </>
          }
        >
          {isOptimisePage && (
            <FilterDropdown
              id='uv-filter-account'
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
            id='uv-filter-status'
            label='Status'
            multiple
            options={RECOMMENDATION_STATUS.map((s) => ({ label: s === 'InProgress' ? 'In Progress' : s, value: s }))}
            value={recommendationStatus.map((s) => ({ label: s === 'InProgress' ? 'In Progress' : s, value: s }))}
            onSelect={(_e, items) => {
              setRecommendationStatus((Array.isArray(items) ? items : []).map((it) => it.value));
              setPage(0);
            }}
          />
        </ListingLayout.Toolbar>

        <ListingLayout.Body>
          <CustomTable
            id={kubernetesUnusedVolumeTable}
            headers={tableHeaders}
            tableData={kubernetesUnusedVolume}
            rowsPerPage={rowsPerPage}
            totalRows={kubernetesUnusedVolumeCount}
            onPageChange={changePage}
            pageNumber={page + 1}
            loading={loading}
            showUpdatedEmptyData={props.showUpdatedEmptyData}
            showExpandable={true}
            expandable={{
              tabs: [
                {
                  text: 'Resolutions',
                  componentFn: (_option, drilldownQuery) => <RecommendationResolution recommendation={drilldownQuery.recommendation} />,
                },
              ],
            }}
          />
        </ListingLayout.Body>
      </ListingLayout>
    </>
  );
};

KubernetesUnusedVolumes.propTypes = {
  kubernetes: PropTypes.object,
  heading: PropTypes.string,
  showUpdatedEmptyData: PropTypes.bool,
  resourceIds: PropTypes.arrayOf(PropTypes.string),
  groupName: PropTypes.string,
  isOptimisePage: PropTypes.bool,
};

export default KubernetesUnusedVolumes;
