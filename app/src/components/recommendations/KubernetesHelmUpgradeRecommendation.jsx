import { Box, Stack, Typography } from '@mui/material';
import { useEffect, useState } from 'react';
import recommendationApi, { RECOMMENDATION_STATUS } from '@api1/recommendation';
import { ListingLayout } from '@ui/ListingLayout';
import FilterDropdown from '@ui/FilterDropdown';
import { Button as DsButton } from '@ui/Button';
import DownloadButton from '@shared/buttons/DownloadButton';
import CustomTable2 from '@shared/tables/CustomTable2';
import TicketsIcon from '@assets/sidebar-icon/tickets-icon.svg';
import TicketCreatePopupForm from '@components/tickets/TicketCreatePopupForm';
import ThreeDotsMenu from '@shared/ds/ThreeDotsMenu';
import Datetime from '@shared/format/Datetime';
import PropTypes from 'prop-types';
import RecommendationJobDetails from '@components/k8s/common/RecommendationJobDetails';
import { toast as snackbar } from '@ui/Toast';
import ClusterNameWithRegion from '@components/k8s/common/ClusterNameWithRegion';
import { action } from 'src/utils/actionStyles';
import { SeverityIcon } from '@ui/SeverityIcon';
import { titleCase } from '@lib/formatter';
import apiUser from '@api1/user';
import Text from '@shared/format/Text';
import CustomLink from '@shared/CustomLink';
import { Card } from '@ui/Card';
import { Stat } from '@ui/Stat';
import { ds } from 'src/utils/colors';
import RefreshButton from '@shared/buttons/RefreshButton';
import Divider from '@ui/Divider';

const SEVERITY_TO_DS_LEVEL = {
  critical: 'critical',
  high: 'high',
  medium: 'medium',
  low: 'low',
  info: 'info',
};
const toDsSeverityLevel = (s) => SEVERITY_TO_DS_LEVEL[String(s || '').toLowerCase()] || 'info';

const RECOMMENDATION_HEADER = ['Chart Name', 'Release Name', 'Severity', 'Issues', 'Installed', 'Latest', 'Updated At', ''];

const KubernetesHelmUpgradeRecommendation = ({ accountId, showUpdatedEmptyData = true }) => {
  const [kubernetesHelmUpgradeRecommendation, setKubernetesHelmUpgradeRecommendation] = useState([]);
  const [kubernetesHelmUpgradeRecommendationCount, setKubernetesHelmUpgradeRecommendationCount] = useState(10);
  const [totalKubernetesHelmUpgradeRecommendationCount, setTotalKubernetesHelmUpgradeRecommendationCount] = useState(0);
  const [isTicketCreateFormOpen, setIsTicketCreateFormOpen] = useState(false);
  const [ticketData, setTicketData] = useState({});
  const [page, setPage] = useState(0);
  const [loading, setLoading] = useState(false);
  const [recommendationStatus, setRecommendationStatus] = useState('Open');
  const [rowsPerPage, setRowsPerPage] = useState(apiUser.getUserPreferencesTablePageSize());

  const kubernetesHelmUpgradeTable = 'kubernetesHelmUpgradeTable';

  const changePage = (page, limit) => {
    setPage(page - 1);
    setRowsPerPage(limit);
  };

  const closeTicketCreateForm = () => {
    setIsTicketCreateFormOpen(false);
  };

  const getTicketDescription = (data) => {
    let description = '';
    description += '**Chart Name**: ' + data?.recommendation?.chartName + '\n';
    description += '**Release Name**: ' + data?.recommendation?.release + '\n';
    description += '**Namespace**: ' + data?.recommendation?.namespace + '\n';
    description += '**Installed Version**: ' + data?.recommendation?.Installed?.version + '\n';
    description += '**Latest Version**: ' + data?.recommendation?.Latest?.version + '\n';
    return description;
  };

  const onMenuClick = (menuItem, data) => {
    if (menuItem.id === 'create-ticket') {
      setTicketData(data);
      setIsTicketCreateFormOpen(true);
    }
  };

  const checkAndShowTitleCase = (data) => {
    const trueKeys = [];
    for (const key in data) {
      if (data[key] === true) {
        trueKeys.push(titleCase(key));
      }
    }
    return trueKeys.length > 0 ? <Text value={`${trueKeys.join(', ')}`} /> : null;
  };

  const buildRow = (item) => {
    let data = [];
    let MENU_ITEMS = [
      {
        icon: TicketsIcon,
        label: 'Create Ticket',
        id: 'create-ticket',
        disabled: item.ticket !== undefined,
      },
    ];
    data.push({
      component: ClusterNameWithRegion({
        name: item.recommendation?.chartName || '-',
        hideIcon: true,
        namespace: item.recommendation?.namespace ? 'ns:' + item.recommendation.namespace : '-',
        namespaceFont: ds.text.small,
        region:
          item.ticket !== undefined ? (
            <Stack>
              <Typography sx={{ fontSize: 'var(--ds-text-small)' }}>
                Ticket -{' '}
                <Link href={item.ticket?.url} style={{ fontSize: 'var(--ds-text-small)' }} target='_blank' rel='noreferrer'>
                  {item.ticket?.ticket_id}
                </Link>
              </Typography>
            </Stack>
          ) : null,
      }),
      drilldownQuery: item,
    });
    data.push({ component: <Text value={item.recommendation.release} /> });
    data.push({ component: <SeverityIcon level={toDsSeverityLevel(item.severity)} aria-label={item.severity || '-'} />, data: item.severity });
    data.push({
      text: (
        <>
          {checkAndShowTitleCase({
            outdated: item.recommendation?.outdated || false,
            deprecated: item.recommendation?.deprecated || false,
            overridden: item.recommendation?.overridden || false,
          })}
        </>
      ),
    });
    data.push({
      component: (
        <Stack>
          <Text value={item.recommendation.Installed?.version || '-'} />
          {item.recommendation.Installed?.date && item.recommendation.Installed.date != '0001-01-01T00:00:00Z' && (
            <Datetime value={item.recommendation.Installed.date} />
          )}
        </Stack>
      ),
    });
    data.push({
      component: (
        <Stack>
          <Text value={item.recommendation.Latest?.version || '-'} />
          {item.recommendation.Latest?.date && item.recommendation.Latest.date != '0001-01-01T00:00:00Z' && (
            <Datetime value={item.recommendation.Latest.date} />
          )}
        </Stack>
      ),
    });
    data.push({ component: <Datetime value={item.updated_at} /> });
    data.push({
      component: (
        <Box display={'flex'} flexDirection={'row'} alignItems={'space-between'} justifyContent={'flex-end'}>
          <ThreeDotsMenu sx={{ ...action.primary }} menuItems={MENU_ITEMS} data={item} onMenuClick={onMenuClick} />
        </Box>
      ),
    });
    return data;
  };

  useEffect(() => {
    if (!accountId) {
      return;
    }

    listHelmUpgradeRecommendation();
  }, [accountId, page, recommendationStatus, rowsPerPage]);

  const listHelmUpgradeRecommendation = () => {
    setLoading(true);
    setKubernetesHelmUpgradeRecommendation([]);
    setKubernetesHelmUpgradeRecommendationCount(0);
    let recommendation = null;
    recommendationApi
      .getK8sRecommendation({
        accountId: accountId,
        ruleName: 'helm_chart_upgrade',
        category: 'InfraUpgrade',
        status: recommendationStatus ? [recommendationStatus] : [],
        recommendation: recommendation,
        limit: rowsPerPage,
        offset: page * rowsPerPage,
        fetchTicket: true,
      })
      .then((res) => {
        setLoading(false);
        let k8sRecommendationData = res?.data?.recommendation.map((item) => {
          let data = [];
          let MENU_ITEMS = [
            {
              icon: TicketsIcon,
              label: 'Create Ticket',
              id: 'create-ticket',
              disabled: item.ticket !== undefined,
            },
          ];
          data.push({
            component: ClusterNameWithRegion({
              name: item.recommendation?.chartName || '-',
              hideIcon: true,
              namespace: 'ns:' + item.recommendation?.namespace || '-',
              namespaceFont: '12px',
              region:
                item.ticket !== undefined ? (
                  <Stack>
                    <Typography sx={{ fontSize: 'var(--ds-text-small)' }}>
                      Ticket -{' '}
                      <CustomLink href={item.ticket?.url} style={{ fontSize: 'var(--ds-text-small)' }} target='_blank' rel='noreferrer'>
                        {item.ticket?.ticket_id}
                      </CustomLink>
                    </Typography>
                  </Stack>
                ) : null,
            }),
            drilldownQuery: item,
          });
          data.push({ component: <Text value={item.recommendation.release} /> });
          data.push({ component: <SeverityIcon level={toDsSeverityLevel(item.severity)} aria-label={item.severity || '-'} />, data: item.severity });
          data.push({
            text: (
              <>
                {checkAndShowTitleCase({
                  outdated: item.recommendation?.outdated || false,
                  deprecated: item.recommendation?.deprecated || false,
                  overridden: item.recommendation?.overridden || false,
                })}
              </>
            ),
          });
          data.push({
            component: (
              <Stack>
                <Text value={item.recommendation.Installed?.version || '-'} />
                {item.recommendation.Installed?.date && item.recommendation.Installed.date != '0001-01-01T00:00:00Z' && (
                  <Datetime value={item.recommendation.Installed.date} />
                )}
              </Stack>
            ),
          });
          data.push({
            component: (
              <Stack>
                <Text value={item.recommendation.Latest?.version || '-'} />
                {item.recommendation.Latest?.date && item.recommendation.Latest.date != '0001-01-01T00:00:00Z' && (
                  <Datetime value={item.recommendation.Latest.date} />
                )}
              </Stack>
            ),
          });
          data.push({ component: <Datetime value={item.updated_at} /> });
          data.push({
            component: (
              <Box display={'flex'} flexDirection={'row'} alignItems={'space-between'} justifyContent={'flex-end'}>
                <ThreeDotsMenu sx={{ ...action.primary }} menuItems={MENU_ITEMS} data={item} onMenuClick={onMenuClick} />
              </Box>
            ),
          });
          return data;
        });
        setKubernetesHelmUpgradeRecommendation(k8sRecommendationData);
        const totalCount = res?.data?.recommendation_aggregate?.aggregate?.count || 0;
        setKubernetesHelmUpgradeRecommendationCount(totalCount);
        setTotalKubernetesHelmUpgradeRecommendationCount(totalCount);
      })
      .catch((error) => {
        console.error(error);
      });
  };

  const handleTicketSuccess = () => {
    listHelmUpgradeRecommendation();
  };

  const handleTicketFailure = (res) => {
    snackbar.error(`Failed! ${res}.`);
  };

  const triggerRecommendationJob = () => {
    recommendationApi
      .createRecommendationJob(accountId, 'helm_chart_upgrade')
      .then(() => {
        alert('Scan Triggered Successfully, Data will be updated in Sometime');
      })
      .catch((error) => {
        snackbar.error('Scan not started', { description: error.message });
      });
  };

  return (
    <>
      <TicketCreatePopupForm
        open={isTicketCreateFormOpen}
        handleClose={closeTicketCreateForm}
        onClose={closeTicketCreateForm}
        onSuccess={handleTicketSuccess}
        onFailure={handleTicketFailure}
        ticketData={{
          subject: 'K8s Cluster Version Upgrade Issue',
          description: getTicketDescription(ticketData),
          accountId: accountId,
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
            info={{ tooltip: 'Active Helm chart upgrade recommendations across the cluster' }}
            value={
              Number.isFinite(totalKubernetesHelmUpgradeRecommendationCount)
                ? totalKubernetesHelmUpgradeRecommendationCount.toLocaleString()
                : totalKubernetesHelmUpgradeRecommendationCount ?? '—'
            }
          />
        </Card>
      </Box>
      <ListingLayout id='cluster-upgrade-recommendation'>
        <ListingLayout.Toolbar
          actions={
            <>
              <RecommendationJobDetails jobName={'k8s_version_upgrade'} />
              <Divider orientation='vertical' color={'var(--ds-gray-200)'} sx={{ mx: 'var(--ds-space-2)', my: 1 }} />
              <DownloadButton onClick={() => ({ tableId: kubernetesHelmUpgradeTable })} />
              <RefreshButton id='helm-upgrade-refresh' size='md' onRefresh={listHelmUpgradeRecommendation} loading={loading} />
              <DsButton id='triggerRecommendation' tone='primary' size='md' onClick={triggerRecommendationJob}>
                Generate
              </DsButton>
            </>
          }
        >
          <FilterDropdown
            id='helm-upgrade-filter-status'
            label='Status'
            options={RECOMMENDATION_STATUS}
            value={recommendationStatus}
            onSelect={(e) => {
              setRecommendationStatus(e?.target?.value);
              setPage(0);
            }}
          />
        </ListingLayout.Toolbar>
        <ListingLayout.Body>
          <CustomTable2
            id={kubernetesHelmUpgradeTable}
            headers={RECOMMENDATION_HEADER}
            tableData={kubernetesHelmUpgradeRecommendation}
            rowsPerPage={rowsPerPage}
            totalRows={kubernetesHelmUpgradeRecommendationCount}
            onPageChange={changePage}
            showExpandable={false}
            loading={loading}
            stickyColumnIndex='8'
            showUpdatedEmptyData={showUpdatedEmptyData}
            pageNumber={page + 1}
          />
        </ListingLayout.Body>
      </ListingLayout>
    </>
  );
};

KubernetesHelmUpgradeRecommendation.propTypes = {
  accountId: PropTypes.string,
  showUpdatedEmptyData: PropTypes.bool,
};

export default KubernetesHelmUpgradeRecommendation;
