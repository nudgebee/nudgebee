import React, { useState, useEffect } from 'react';
import { ListingLayout } from '@ui/ListingLayout';
import FilterDropdown from '@ui/FilterDropdown';
import DownloadButton from '@shared/buttons/DownloadButton';
import KubernetesTable from '@components/k8s/common/KubernetesTable';
import k8sApi from '@api1/kubernetes';
import { Label } from '@ui/Label';
import { Box, Grid, Typography } from '@mui/material';
import { Modal } from '@ui/Modal';
import Datetime from '@shared/format/Datetime';
import PropTypes from 'prop-types';
import { canOnAccount, getAllowedNamespaces, hasWriteAccess } from '@lib/auth';
import { useRouter } from 'next/router';
import { applyFiltersOnRouter } from '@lib/router';
import recommendationApi from '@api1/recommendation';
import AutoOptimizePVRightSizingSingleConfiguration from '@components/autopilot/form/AutoOptimizePVRightSizingSingleConfiguration';
import Text from '@shared/format/Text';
import ThreeDotsMenu from '@ui/ThreeDotsMenu';
import { ds } from 'src/utils/colors';
import { safeJSONParse } from 'src/utils/common';
import { action } from 'src/utils/actionStyles';
import AutoPilotSettingIcon from '@assets/application/auto-pilot-new.svg';
import { DeleteIconRed as DeleteIcon } from '@assets';
import EditFileIcon from '@assets/application/edit-new.svg';
import SLOInspectionIcon from '@assets/kubernetes/slo-inspection.svg';
import SLOConfigDialog from '@components/k8s/common/SLOConfigDialog';

const NAMESPACE_HEADERS = [
  { name: 'Name', width: '22%' },
  { name: 'Namespace', width: '14%' },
  { name: 'Status', width: '10%' },
  { name: 'Capacity', width: '10%' },
  { name: 'StorageClass', width: '16%' },
  { name: 'AccessMode', width: '12%' },
  { name: 'Age', width: '12%' },
  { name: '', width: '4%' },
];

function parseK8sDate(date) {
  return new Date(date?.replace(' ', 'T'));
}

const KubernetesPVCTable = ({ accountId }) => {
  const router = useRouter();

  const [data, setData] = useState([]);
  const [totalCount, setTotalCount] = useState(0);
  const [loading, setLoading] = useState(false);
  const [namespaceFilter, setNamespaceFilter] = useState([]);
  const [selectedNamespace, setSelectedNamespace] = useState(router.query.namespace || '');
  const [filteredData, setFilteredData] = useState([]);
  const [isAutoPilotModalOpen, setIsAutoPilotModalOpen] = useState(false);
  const [autoPilotModalData, setAutoPilotModalData] = useState({});
  const [fetchRecommendationAutoPilot, setFetchRecommendationAutoPilot] = useState(false);
  // The claim whose disk SLO dialog is open.
  const [sloPvc, setSloPvc] = useState(null);

  const kubernetesPVCTable = 'kubernetesPVCTable';

  const closeAutoPilotModal = () => {
    setIsAutoPilotModalOpen(false);
  };

  const onMenuClick = (item) => {
    if (item.id === 'auto-optimize') {
      setAutoPilotModalData(data);
      setIsAutoPilotModalOpen(true);
    }
  };

  // ThreeDotsMenu hands the clicked row's data as the second argument.
  const onRowMenuClick = (item, row) => {
    if (item.id === 'disk-slo') {
      setSloPvc({ name: row.metadata.name, namespace: row.metadata.namespace, cloud_resource_id: row.metadata.uid ?? '' });
      return;
    }
    onMenuClick(item);
  };

  function getMenuItems(item, rightSizeCounts) {
    // A disk SLO is saved by namespace admins too, as a workload's SLO is.
    const sloMenu = canOnAccount('slo', 'Write', accountId, item.metadata.namespace)
      ? [{ icon: SLOInspectionIcon, label: 'Disk SLO', id: 'disk-slo' }]
      : [];
    if (!hasWriteAccess(accountId, item.metadata.namespace)) {
      return sloMenu;
    }

    let menus = [
      ...sloMenu,
      {
        icon: AutoPilotSettingIcon,
        label: 'Auto Optimize',
        id: 'auto-optimize',
        disabled: rightSizeCounts > 0,
      },
      {
        icon: DeleteIcon,
        label: 'Delete',
        disabled: true,
        id: 'delete',
      },
      {
        icon: EditFileIcon,
        label: 'Edit',
        disabled: true,
        id: 'edit',
      },
    ];
    return menus;
  }

  useEffect(() => {
    if (!accountId) {
      return;
    }
    setLoading(true);
    k8sApi
      .relayForwardRequest({
        no_sinks: true,
        cache: false,
        body: {
          account_id: accountId,
          action_name: 'get_resource',
          action_params: {
            group: '',
            version: 'v1',
            resource_type: 'persistentvolumeclaims',
            all_namespaces: true,
          },
        },
      })
      .then((res) => {
        let data = res?.data?.findings?.[0]?.evidence?.[0]?.data;
        if (data) {
          try {
            let parsedData = JSON.parse(data);
            data = parsedData[0].data;
          } catch (e) {
            console.error('Error parsing data', e);
          }
        }
        if (typeof data === 'string') {
          data = safeJSONParse(data) || [];
        }
        let allowedNamespace = getAllowedNamespaces(accountId);
        if (allowedNamespace != null && allowedNamespace.length > 0) {
          data = data.filter((item) => allowedNamespace.includes(item.metadata.namespace));
        }
        let namespaces = data?.map((item) => item.metadata.namespace);
        setNamespaceFilter([...new Set(namespaces)]);

        const tableData = data?.map((item) => {
          return [
            {
              component: <Text value={item.metadata.name} showAutoEllipsis />,
              drilldownQuery: {
                data: item,
                pvcName: item.metadata.name,
                pvName: item.spec.volume_name,
                namespaceName: item.metadata.namespace,
              },
            },
            {
              component: <Text value={item.metadata.namespace} />,
            },
            {
              component: <Text value={item.status.phase} />,
            },
            {
              component: <Text value={item.status.capacity?.storage ?? '-'} />,
            },
            {
              component: <Text value={item.spec.storage_class_name} />,
            },
            {
              component: <Text value={item.spec.access_modes?.join(',')} />,
            },
            {
              component: <Datetime value={parseK8sDate(item.metadata.creation_timestamp)} />,
            },
            {
              component: (
                <Box display={'flex'} justifyContent={'flex-end'} alignItems={'center'}>
                  <ThreeDotsMenu sx={{ ...action.primary }} menuItems={getMenuItems(item, 0)} data={item} onMenuClick={onRowMenuClick} />
                </Box>
              ),
            },
          ];
        });
        setData(tableData ?? []);
        setFetchRecommendationAutoPilot(true);
      })
      .finally(() => {
        setLoading(false);
      });
  }, [accountId]);

  // Client-side namespace filtering — no API call needed
  useEffect(() => {
    if (!data.length) return;
    const ns = router.query.namespace;
    if (ns) {
      const newData = data.filter((item) => item[0].drilldownQuery.data.metadata.namespace === ns);
      setFilteredData(newData);
      setTotalCount(newData.length);
    } else {
      setFilteredData([...data]);
      setTotalCount(data.length);
    }
  }, [router.query.namespace, data]);

  useEffect(() => {
    if (!accountId) {
      return;
    }
    if (fetchRecommendationAutoPilot) {
      recommendationApi
        .getAutoOptimize({ accountId: accountId, category: ['pvc_rightsize'], status: 'Active' })
        .then((res) => {
          const listAutoPilots = res?.data?.auto_pilot ?? [];
          if (listAutoPilots.length > 0) {
            for (let i = 0; i < data.length; i++) {
              let count = 0;
              for (let a of listAutoPilots) {
                let hasAutopilotConfigured = false;
                for (let r of a.auto_optimize_resource_maps) {
                  if (
                    r?.resource_identifier?.name == data[i][0].drilldownQuery.data.metadata.name &&
                    r?.resource_identifier?.namespace == data[i][0].drilldownQuery.data.metadata.namespace
                  ) {
                    hasAutopilotConfigured = true;
                    break;
                  }
                  if (
                    r?.resource_identifier?.name == null &&
                    r?.resource_identifier?.namespace == data[i][0].drilldownQuery.data.metadata.namespace
                  ) {
                    hasAutopilotConfigured = true;
                    break;
                  }
                }
                if (hasAutopilotConfigured) {
                  count += 1;
                }
              }
              data[i][7].component = (
                <Box display={'flex'} justifyContent={'flex-end'} alignItems={'center'}>
                  <ThreeDotsMenu
                    sx={{ ...action.primary }}
                    menuItems={getMenuItems(data[i][0].drilldownQuery.data, count)}
                    data={data[i][0].drilldownQuery.data}
                    onMenuClick={onRowMenuClick}
                  />
                </Box>
              );
            }
            setData([...data]);
          }
        })
        .finally(() => {
          setFetchRecommendationAutoPilot(false);
        });
    }
  }, [fetchRecommendationAutoPilot]);

  const onNamespaceFilterChange = (e) => {
    setSelectedNamespace(e?.target?.value);
    applyFiltersOnRouter(router, { namespace: e?.target?.value });
    if (e?.target?.value) {
      let newData = data.filter((item) => item[0].drilldownQuery.data.metadata.namespace === e?.target?.value);
      setFilteredData(newData);
      setTotalCount(newData?.length);
    } else {
      setFilteredData([...data]);
      setTotalCount(data?.length);
    }
  };

  return (
    <ListingLayout id='all-namespaces'>
      <ListingLayout.Toolbar
        actions={
          <>
            <DownloadButton onClick={() => ({ tableId: kubernetesPVCTable })} />
          </>
        }
      >
        <FilterDropdown
          label='Namespace'
          options={namespaceFilter.map((o) => ({ value: o, label: o }))}
          value={selectedNamespace}
          onSelect={onNamespaceFilterChange}
        />
      </ListingLayout.Toolbar>
      <ListingLayout.Body>
        <KubernetesTable
          id={kubernetesPVCTable}
          headers={NAMESPACE_HEADERS}
          data={filteredData}
          expandable={{
            tabs: [
              {
                text: 'Details',
                value: 0,
                key: 'WorkloadDetails',
                componentFn: pvDetailsFn,
              },
              { text: 'Utilization Trends', value: 2, key: 'pvc_utilization' },
            ],
          }}
          rowsPerPage={totalCount}
          totalRows={totalCount}
          showExpandable
          loading={loading}
          stickyColumnIndex='8'
        />
        <Modal width='md' open={isAutoPilotModalOpen} handleClose={closeAutoPilotModal} title={'Auto Optimize - PV Rightsizing'}>
          <AutoOptimizePVRightSizingSingleConfiguration
            autoOptimizeData={{
              auto_optimize_resource_maps: [
                {
                  resource_identifier: {
                    namespace: autoPilotModalData?.metadata?.namespace,
                    name: autoPilotModalData?.metadata?.name,
                    type: 'PersistenceVolumeClaim',
                  },
                },
              ],
            }}
            closeAutoPilotSingleConfigModal={closeAutoPilotModal}
            msTeamsData={[]}
            googleChannelList={[]}
            listAutoPilot={[]}
            setIsLoading={setLoading}
            currentData={{}}
          />
        </Modal>
        <SLOConfigDialog open={sloPvc !== null} onClose={() => setSloPvc(null)} accountId={accountId} pvc={sloPvc} />
      </ListingLayout.Body>
    </ListingLayout>
  );
};

function pvDetailsFn(accountId, drilldownQuery) {
  const mapLabels = (label) => {
    if (!label) {
      return [];
    }
    const labelArray = [];

    for (let [k, v] of Object.entries(label)) {
      let name = k + '=' + v;
      labelArray.push(<Label height='auto' margin='0px' wordBreak={''} displayTooltip key={k} text={name} variant={'grey'} />);
    }
    return labelArray;
  };

  return (
    <Box
      sx={{
        backgroundColor: ds.background[100],
        padding: 'var(--ds-space-4) var(--ds-space-4)',
        borderRadius: 'var(--ds-radius-lg)',
        border: `1px solid ${ds.blue[300]}`,
      }}
    >
      <Grid container sx={{ marginBottom: 'var(--ds-space-2)' }}>
        <Grid item md={3}>
          <Typography
            width={ds.space.mul(0, 75)}
            sx={{
              fontSize: 'var(--ds-text-body-lg)',
              fontWeight: 'var(--ds-font-weight-medium)',
              lineHeight: '20px',
              color: 'var(--ds-brand-500)',
            }}
          >
            Labels:
          </Typography>
        </Grid>
        <Grid
          item
          md={9}
          sx={{
            display: 'flex',
            flexDirection: 'row',
            flexWrap: 'wrap',
            gap: 'var(--ds-space-3)',
            fontSize: 'var(--ds-text-body-lg)',
            fontWeight: 'var(--ds-font-weight-medium)',
            lineHeight: '20px',
            color: 'var(--ds-blue-500)',
            maxWidth: ds.space.mul(0, 180),
          }}
        >
          {mapLabels(drilldownQuery?.data?.metadata?.labels) ?? []}
        </Grid>
      </Grid>
      <Grid container sx={{ marginBottom: 'var(--ds-space-2)' }}>
        <Grid item md={3}>
          <Typography
            width={ds.space.mul(0, 75)}
            sx={{
              fontSize: 'var(--ds-text-body-lg)',
              fontWeight: 'var(--ds-font-weight-medium)',
              lineHeight: '20px',
              color: 'var(--ds-brand-500)',
            }}
          >
            Annotations:
          </Typography>
        </Grid>
        <Grid
          item
          md={9}
          sx={{
            display: 'flex',
            flexDirection: 'row',
            flexWrap: 'wrap',
            gap: 'var(--ds-space-3)',
            fontSize: 'var(--ds-text-body-lg)',
            fontWeight: 'var(--ds-font-weight-medium)',
            lineHeight: '20px',
            color: 'var(--ds-blue-500)',
            maxWidth: ds.space.mul(0, 180),
          }}
        >
          {mapLabels(drilldownQuery?.data?.metadata?.annotations) ?? []}
        </Grid>
      </Grid>
      <Grid container sx={{ marginBottom: 'var(--ds-space-2)' }}>
        <Grid item md={3}>
          <Typography
            width={ds.space.mul(0, 75)}
            sx={{
              fontSize: 'var(--ds-text-body-lg)',
              fontWeight: 'var(--ds-font-weight-medium)',
              lineHeight: '20px',
              color: 'var(--ds-brand-500)',
            }}
          >
            Finalizers:
          </Typography>
        </Grid>
        <Grid
          item
          md={9}
          sx={{
            display: 'flex',
            flexDirection: 'row',
            flexWrap: 'wrap',
            gap: 'var(--ds-space-3)',
            fontSize: 'var(--ds-text-body-lg)',
            fontWeight: 'var(--ds-font-weight-medium)',
            lineHeight: '20px',
            color: 'var(--ds-blue-500)',
            maxWidth: ds.space.mul(0, 180),
          }}
        >
          {drilldownQuery?.data?.metadata?.finalizers?.join(',')}
        </Grid>
      </Grid>{' '}
      <Grid container sx={{ marginBottom: 'var(--ds-space-2)' }}>
        <Grid item md={3}>
          <Typography
            width={ds.space.mul(0, 75)}
            sx={{
              fontSize: 'var(--ds-text-body-lg)',
              fontWeight: 'var(--ds-font-weight-medium)',
              lineHeight: '20px',
              color: 'var(--ds-brand-500)',
            }}
          >
            Volume Name:
          </Typography>
        </Grid>
        <Grid
          item
          md={9}
          sx={{
            display: 'flex',
            flexDirection: 'row',
            flexWrap: 'wrap',
            gap: 'var(--ds-space-3)',
            fontSize: 'var(--ds-text-body-lg)',
            fontWeight: 'var(--ds-font-weight-medium)',
            lineHeight: '20px',
            color: 'var(--ds-blue-500)',
            maxWidth: ds.space.mul(0, 180),
          }}
        >
          {drilldownQuery?.data?.spec?.volume_name}
        </Grid>
      </Grid>
      <Grid container sx={{ marginBottom: 'var(--ds-space-2)' }}>
        <Grid item md={3}>
          <Typography
            width={ds.space.mul(0, 75)}
            sx={{
              fontSize: 'var(--ds-text-body-lg)',
              fontWeight: 'var(--ds-font-weight-medium)',
              lineHeight: '20px',
              color: 'var(--ds-brand-500)',
            }}
          >
            Volume Mode:
          </Typography>
        </Grid>
        <Grid
          item
          md={9}
          sx={{
            display: 'flex',
            flexDirection: 'row',
            flexWrap: 'wrap',
            gap: 'var(--ds-space-3)',
            fontSize: 'var(--ds-text-body-lg)',
            fontWeight: 'var(--ds-font-weight-medium)',
            lineHeight: '20px',
            color: 'var(--ds-blue-500)',
            maxWidth: ds.space.mul(0, 180),
          }}
        >
          {drilldownQuery?.data?.spec?.volume_mode}
        </Grid>
      </Grid>
    </Box>
  );
}

KubernetesPVCTable.propTypes = {
  accountId: PropTypes.string.isRequired,
};

export default KubernetesPVCTable;
