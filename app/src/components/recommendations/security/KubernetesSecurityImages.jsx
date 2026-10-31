import { useState, useEffect } from 'react';
import apiRecommendations from '@api1/recommendation';
import Datetime from '@shared/format/Datetime';
import Text from '@shared/format/Text';
import { Box } from '@mui/material';
import SeverityInfographics from '@components/k8s/common/SeverityInfographic';
import { Label } from '@ui/Label';
import KubernetesSecurityDetails from './KubernetesSecurityDetails';
import InfographicList from '@shared/widgets/InfographicList';
import PropTypes from 'prop-types';
import CustomTable from '@shared/tables/CustomTable2';

const KubernetesSecurityImages = (props) => {
  const [loading, setLoading] = useState(false);
  const [tableData, setTableData] = useState([]);
  const [severityData, setSeverityData] = useState([]);
  const [dataCounts, setDataCounts] = useState([
    { text: 'Images', value: 0 },
    { text: 'Apps', value: 0 },
  ]);

  const listImagesSecurityData = () => {
    const query = {};
    if (props?.query.workload_name) {
      query.workload_name = props?.query.workload_name;
    }
    if (props?.query?.namespace) {
      query.namespace = props?.query.namespace;
    }
    if (props?.query?.severity) {
      query.severity = props?.query.severity;
    }
    if (props?.query?.status) {
      query.status = props?.query.status;
    }
    if (props?.query?.image) {
      query.image = props.query.image;
    }

    setLoading(true);
    setTableData([]);
    apiRecommendations
      .listImageSecurityRecommendation(props?.kubernetes?.id, query)
      .then((res) => {
        const securityAppsTableData = res?.recommendation_security_groupings_v2?.rows?.map((item) => {
          const data = [];
          // Cross-account mode (the /optimise Security tab): rows span clusters,
          // so lead with the cluster and scope the drill-down to the row's account.
          if (props?.accountsById) {
            data.push({
              component: <Text value={props.accountsById[item.account_id] || item.account_id} showAutoEllipsis />,
              drilldownQuery: { account_id: item.account_id },
            });
          }
          // An image with no CVEs comes back with every severity count at 0. Such a
          // row is flagged by its scan outcome (max_scan_status from the
          // image_scan_summary row) instead of a blank 0/0/0/0 row: "Clean" when it
          // scanned cleanly, "Unscannable" when the image couldn't be pulled (e.g. a
          // private registry the scanner has no credentials for), or "Scan failed"
          // for a genuine scan error. Images with CVEs show their counts as before.
          const hasCves =
            (Number(item?.count_severity_critical) || 0) +
              (Number(item?.count_severity_high) || 0) +
              (Number(item?.count_severity_medium) || 0) +
              (Number(item?.count_severity_low) || 0) +
              (Number(item?.count_severity_info) || 0) >
            0;
          let scanStatusLabel = null;
          if (!hasCves) {
            if (item?.max_scan_status === 'unscannable') {
              scanStatusLabel = (
                <span title='This image could not be pulled for scanning — e.g. a private registry the scanner has no credentials for.'>
                  <Label tone='warning' text='Unscannable' size='sm' />
                </span>
              );
            } else if (item?.max_scan_status === 'failed') {
              scanStatusLabel = <Label tone='critical' text='Scan failed' size='sm' />;
            } else {
              scanStatusLabel = <Label tone='success' text='Clean' size='sm' />;
            }
          }
          data.push({
            component: (
              <Box sx={{ display: 'flex', alignItems: 'center', gap: 'var(--ds-space-2)' }}>
                <Text value={item?.image} showAutoEllipsis />
                {scanStatusLabel}
              </Box>
            ),
            drilldownQuery: { image: item?.image, package_id: item?.package_id },
          });
          data.push({
            component: <Text value={item?.package_id} />,
          });
          data.push({
            component: <Text value={item?.count_severity_critical} sx={{ textAlign: 'center' }} />,
          });
          data.push({
            component: <Text value={item?.count_severity_high} sx={{ textAlign: 'center' }} />,
          });
          data.push({
            component: <Text value={item?.count_severity_medium} sx={{ textAlign: 'center' }} />,
          });
          data.push({
            component: <Text value={item?.count_severity_low} sx={{ textAlign: 'center' }} />,
          });
          data.push({
            component: <Datetime baseDate={new Date()} value={item?.created_at} />,
          });
          return data;
        });
        setTableData(securityAppsTableData);
        setLoading(false);
      })
      .catch(() => {
        setLoading(false);
      });
  };

  const listSeverityInfographics = () => {
    const query = { accountId: props.kubernetes.id };
    if (props?.query.workload_name) {
      query.workload = props?.query.workload_name;
    }
    if (props?.query?.namespace) {
      query.namespace = props?.query.namespace;
    }
    if (props?.query?.status) {
      query.status = props?.query.status;
    }
    if (props?.query?.severity) {
      query.severity = props?.query.severity;
    }
    setSeverityData([
      { label: 'Critical', value: '-' },
      { label: 'High', value: '-' },
      { label: 'Medium', value: '-' },
      { label: 'Low', value: '-' },
    ]);
    setDataCounts([
      { text: 'Images', value: '-' },
      { text: 'Apps', value: '-' },
    ]);
    apiRecommendations
      .getSecuritySeverityGrouping(query)
      .then((res) => {
        const severityResponseData = res?.recommendation_security_groupings_v2?.rows[0];
        setSeverityData([
          { label: 'Critical', value: severityResponseData?.count_severity_critical },
          { label: 'High', value: severityResponseData?.count_severity_high },
          { label: 'Medium', value: severityResponseData?.count_severity_medium },
          { label: 'Low', value: severityResponseData?.count_severity_low },
        ]);
        setDataCounts([
          { text: 'Images', value: severityResponseData?.count_image },
          { text: 'Apps', value: severityResponseData?.count_workload_name },
        ]);
      })
      .catch((err) => {
        console.error(err);
      });
  };

  useEffect(() => {
    if (!props?.disableInfographic) {
      listSeverityInfographics();
    }
  }, [props.kubernetes.id, JSON.stringify(props.query)]);

  useEffect(() => {
    listImagesSecurityData();
  }, [props.kubernetes.id, JSON.stringify(props.query)]);
  return (
    <>
      {!props?.disableInfographic && (
        <Box sx={{ display: 'flex', justifyContent: 'space-between', mt: 'var(--ds-space-3)' }}>
          <InfographicList sequence={dataCounts} />
          {severityData.length > 0 && <SeverityInfographics severityData={severityData} />}
        </Box>
      )}
      <CustomTable
        id={props.tableId}
        loading={loading}
        headers={[
          ...(props?.accountsById ? [{ name: 'Cluster', width: '12%' }] : []),
          'Image',
          'Package ID',
          {
            component: (
              <Box display={'flex'} justifyContent={'center'}>
                <Label text={'Critical'} />{' '}
              </Box>
            ),
            width: '10%',
          },
          {
            component: (
              <Box display={'flex'} justifyContent={'center'}>
                <Label text={'High'} />
              </Box>
            ),
            width: '10%',
          },
          {
            component: (
              <Box display={'flex'} justifyContent={'center'}>
                <Label text={'Medium'} />
              </Box>
            ),
            width: '10%',
          },
          {
            component: (
              <Box display={'flex'} justifyContent={'center'}>
                <Label text={'Low'} />
              </Box>
            ),
            width: '10%',
          },
          'Created at',
        ]}
        tableData={tableData}
        totalRows={tableData?.length ?? 0}
        rowsPerPage={tableData?.length}
        resetPage={props?.resetPage || ''}
        showUpdatedEmptyData={tableData?.length == 0}
        showExpandable
        tableHeadingCenter={[]}
        expandable={{
          tabs: [
            {
              text: 'Details',
              value: 0,
              componentFn: function (e, drilldownQuery) {
                return (
                  <KubernetesSecurityDetails
                    kubernetes={drilldownQuery?.account_id ? { id: drilldownQuery.account_id } : props?.kubernetes}
                    query={{
                      workload_name: drilldownQuery?.workload_name,
                      namespace: drilldownQuery?.namespace,
                      image: drilldownQuery?.image,
                      package_id: drilldownQuery.package_id,
                      status: props?.query.status,
                    }}
                    disableInfographic
                    embeddedInAggregateView
                  />
                );
              },
            },
          ],
        }}
      />
    </>
  );
};

export default KubernetesSecurityImages;

KubernetesSecurityImages.propTypes = {
  kubernetes: PropTypes.object,
  accountsById: PropTypes.object,
  query: PropTypes.object,
  tableId: PropTypes.string,
  disableInfographic: PropTypes.bool,
  resetPage: PropTypes.string,
};
