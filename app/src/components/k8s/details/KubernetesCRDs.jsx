import React, { useState, useEffect } from 'react';
import PropTypes from 'prop-types';
import { get } from 'lodash';
import { Box, Grid, Typography } from '@mui/material';
import { ListingLayout } from '@ui/ListingLayout';
import { Banner } from '@ui/Banner';
import { Label } from '@ui/Label';
import Text from '@shared/format/Text';
import Datetime from '@shared/format/Datetime';
import KubernetesTable from '@components/k8s/common/KubernetesTable';
import k8sApi from '@api1/kubernetes';
import { getAllowedNamespaces } from '@lib/auth';
import { ds } from 'src/utils/colors';
import { safeJSONParse } from 'src/utils/common';

const TABLE_ID = 'kubernetesCRDsTable';

// Holds the whole object again; it only repeats what the Details tab already shows.
const LAST_APPLIED = 'kubectl.kubernetes.io/last-applied-configuration';

const CRD_HEADERS = [
  { name: 'Kind', width: '26%' },
  { name: 'Group', width: '34%' },
  { name: 'Version', width: '12%' },
  { name: 'Scope', width: '12%' },
  { name: 'Created', width: '16%' },
];

/** The agent may return objects in snake_case or as stored, so accept both spellings. */
const field = (obj, camel, snake) => obj?.[camel] ?? obj?.[snake];

/** The version to query: the one the API server stores, else the first it serves. */
export const toCrdRow = (crd) => {
  const versions = crd.spec?.versions ?? [];
  const version = versions.find((v) => v.storage) ?? versions.find((v) => v.served) ?? versions[0];
  return {
    name: crd.metadata?.name,
    kind: crd.spec?.names?.kind,
    plural: crd.spec?.names?.plural,
    group: crd.spec?.group,
    version: version?.name,
    scope: crd.spec?.scope,
    created: field(crd.metadata, 'creationTimestamp', 'creation_timestamp'),
    columns: (field(version, 'additionalPrinterColumns', 'additional_printer_columns') ?? [])
      .filter((c) => c.name !== 'Age' && !c.priority)
      .map((c) => ({ name: c.name, path: field(c, 'jsonPath', 'json_path')?.replace(/^\./, '') })),
  };
};

const snakeCasePath = (path) => path?.replace(/[A-Z]/g, (c) => `_${c.toLowerCase()}`);

/** A value shown by a CRD's own printer column; `-` when the object has none. */
export const columnValue = (item, path) => {
  // Column paths are camelCase as the CRD declares them; the agent returns objects in snake_case.
  const value = get(item, path) ?? get(item, snakeCasePath(path));
  if (value === undefined || value === null) {
    return '-';
  }
  return typeof value === 'object' ? JSON.stringify(value) : String(value);
};

/** Returns `{ items }`, or `{ error }` when the agent could not read the resource. */
export const parseRelayList = (res) => {
  if (res?.errors) {
    return { error: 'The request failed.' };
  }
  if (res?.data?.error) {
    return { error: res.data.error };
  }
  let data = res?.data?.findings?.[0]?.evidence?.[0]?.data;
  if (typeof data === 'string') {
    const parsed = safeJSONParse(data);
    data = parsed?.[0]?.data ?? parsed;
  }
  if (typeof data === 'string') {
    data = safeJSONParse(data);
  }
  return Array.isArray(data) ? { items: data } : { error: 'The agent returned no readable list.' };
};

const listResource = (accountId, group, version, resourceType) =>
  k8sApi
    .relayForwardRequest({
      no_sinks: true,
      cache: false,
      body: {
        account_id: accountId,
        action_name: 'get_resource',
        action_params: { group, version, resource_type: resourceType, all_namespaces: true },
      },
    })
    .then(parseRelayList)
    .catch(() => ({ error: 'The request failed.' }));

/**
 * The banner text for a failed read. A Kubernetes RBAC refusal says what to grant
 * instead of echoing the API server's message.
 */
export const readErrorText = (what, group, error) => {
  if (/\bis forbidden\b/.test(error)) {
    return {
      title: `The agent is not allowed to read ${what}`,
      message: `Its service account has no list access to ${what} (API group ${group}). Set runner.customResourceRead.enabled: true in the agent's Helm values, or grant it with runner.customClusterRoleRules.`,
    };
  }
  return { title: `Could not read ${what}`, message: error };
};

const ReadError = ({ what, group, error }) => {
  const { title, message } = readErrorText(what, group, error);
  // Both the listing body and the drilldown panel pad horizontally only, so the
  // banner has to carry its own vertical gap or it sits flush against an edge.
  return (
    <Box sx={{ margin: 'var(--ds-space-3) 0' }}>
      <Banner tone='warning' surface='section' data-testid='crds-error' title={title} message={message} />
    </Box>
  );
};

ReadError.propTypes = {
  what: PropTypes.string.isRequired,
  group: PropTypes.string.isRequired,
  error: PropTypes.string.isRequired,
};

/** Each drilldown tab draws its own white surface over the expanded row's grey panel. */
const panelSurfaceSx = {
  backgroundColor: ds.background[100],
  borderRadius: 'var(--ds-radius-lg)',
  border: `1px solid ${ds.blue[300]}`,
};

const CRDResources = ({ accountId, crd }) => {
  const [result, setResult] = useState(null);

  useEffect(() => {
    let active = true;
    listResource(accountId, crd.group, crd.version, crd.plural).then((r) => active && setResult(r));
    return () => {
      active = false;
    };
  }, [accountId, crd]);

  if (result?.error) {
    return <ReadError what={crd.plural} group={crd.group} error={result.error} />;
  }

  const allowed = getAllowedNamespaces(accountId);
  const items = (result?.items ?? []).filter((i) => !allowed?.length || allowed.includes(i.metadata?.namespace));
  const headers = [{ name: 'Name' }, { name: 'Namespace' }, ...crd.columns.map((c) => ({ name: c.name })), { name: 'Created' }];
  const rows = items.map((item) => [
    { component: <Text value={item.metadata?.name} showAutoEllipsis /> },
    { component: <Text value={item.metadata?.namespace || '-'} /> },
    ...crd.columns.map((c) => ({ component: <Text value={columnValue(item, c.path)} /> })),
    { component: <Datetime value={field(item.metadata, 'creationTimestamp', 'creation_timestamp')} /> },
  ]);

  return (
    <Box data-testid='crd-resources' sx={{ ...panelSurfaceSx, padding: '0 var(--ds-space-4) var(--ds-space-4)' }}>
      <KubernetesTable
        id={`${TABLE_ID}-${crd.plural}`}
        headers={headers}
        data={rows}
        rowsPerPage={rows.length}
        totalRows={rows.length}
        loading={!result}
      />
    </Box>
  );
};

CRDResources.propTypes = {
  accountId: PropTypes.string.isRequired,
  crd: PropTypes.object.isRequired,
};

/** The rows of a CRD's Details tab: text values, plus `labels` for key=value chips. */
export const toCrdDetails = (crd) => {
  const names = crd.spec?.names ?? {};
  const list = (values) => (values?.length ? values.join(', ') : '-');
  const entries = (map) =>
    Object.entries(map ?? {})
      .filter(([k]) => k !== LAST_APPLIED)
      .map(([k, v]) => `${k}=${v}`);
  return [
    { name: 'Name', value: crd.metadata?.name },
    { name: 'Plural', value: names.plural },
    { name: 'Singular', value: names.singular ?? '-' },
    { name: 'Short Names', value: list(field(names, 'shortNames', 'short_names')) },
    { name: 'Categories', value: list(names.categories) },
    { name: 'Versions', value: list(crd.spec?.versions?.filter((v) => v.served).map((v) => v.name)) },
    { name: 'Labels', labels: entries(crd.metadata?.labels) },
    { name: 'Annotations', labels: entries(crd.metadata?.annotations) },
  ];
};

const detailLabelSx = {
  fontSize: 'var(--ds-text-body-lg)',
  fontWeight: 'var(--ds-font-weight-medium)',
  lineHeight: '20px',
  color: 'var(--ds-brand-500)',
};

const CRDDetails = ({ crd }) => (
  <Box data-testid='crd-details' sx={{ ...panelSurfaceSx, padding: 'var(--ds-space-4)' }}>
    {toCrdDetails(crd).map(({ name, value, labels }) => (
      <Grid container key={name} sx={{ marginBottom: 'var(--ds-space-2)' }}>
        <Grid item md={3}>
          <Typography sx={detailLabelSx}>{name}:</Typography>
        </Grid>
        <Grid item md={9} sx={{ ...detailLabelSx, display: 'flex', flexWrap: 'wrap', gap: 'var(--ds-space-3)', color: 'var(--ds-blue-500)' }}>
          {labels
            ? labels.map((text) => <Label key={text} height='auto' margin='0px' wordBreak='' displayTooltip text={text} variant='grey' />)
            : value}
        </Grid>
      </Grid>
    ))}
  </Box>
);

CRDDetails.propTypes = {
  crd: PropTypes.object.isRequired,
};

const detailsFn = (_accountId, drilldownQuery) => <CRDDetails crd={drilldownQuery.data} />;

const resourcesFn = (accountId, drilldownQuery) => <CRDResources accountId={accountId} crd={drilldownQuery.crd} />;

const KubernetesCRDs = ({ accountId }) => {
  const [result, setResult] = useState(null);

  useEffect(() => {
    if (!accountId) {
      return undefined;
    }
    let active = true;
    listResource(accountId, 'apiextensions.k8s.io', 'v1', 'customresourcedefinitions').then((r) => active && setResult(r));
    return () => {
      active = false;
    };
  }, [accountId]);

  const crds = (result?.items ?? []).map((item) => ({ ...toCrdRow(item), data: item })).sort((a, b) => String(a.kind).localeCompare(String(b.kind)));
  const rows = crds.map((crd) => [
    { component: <Text value={crd.kind} showAutoEllipsis />, drilldownQuery: { crd, data: crd.data } },
    { component: <Text value={crd.group} showAutoEllipsis /> },
    { component: <Text value={crd.version} /> },
    { component: <Text value={crd.scope} /> },
    { component: <Datetime value={crd.created} /> },
  ]);

  return (
    <ListingLayout id='crds'>
      <ListingLayout.Body>
        {result?.error ? (
          <ReadError what='CRDs' group='apiextensions.k8s.io' error={result.error} />
        ) : (
          <KubernetesTable
            id={TABLE_ID}
            headers={CRD_HEADERS}
            data={rows}
            expandable={{
              tabs: [
                { text: 'Details', value: 0, key: 'crd_details', componentFn: detailsFn },
                { text: 'Resources', value: 1, key: 'crd_resources', componentFn: resourcesFn },
              ],
            }}
            rowsPerPage={rows.length}
            totalRows={rows.length}
            showExpandable
            loading={!result}
          />
        )}
      </ListingLayout.Body>
    </ListingLayout>
  );
};

KubernetesCRDs.propTypes = {
  accountId: PropTypes.string.isRequired,
};

export default KubernetesCRDs;
