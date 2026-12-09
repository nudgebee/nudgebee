import React, { useState, useEffect, useCallback, useMemo } from 'react';
import { Box, Stack } from '@mui/material';
import { ListingLayout } from '@ui/ListingLayout';
import { Chip } from '@ui/Chip';
import { Label } from '@ui/Label';
import { Button } from '@ui/Button';
import Tooltip from '@ui/Tooltip';
import { Modal } from '@ui/Modal';
import SafeIcon from '@shared/icons/SafeIcon';
import { EditIcon, DeleteIconRed, PlusIcon } from '@assets';
import CustomTable from '@shared/tables/CustomTable';
import { toast as snackbar } from '@ui/Toast';
import { ds } from '@utils/colors';
import apiIntegrations from '@api1/integrations';
import { parseIntegrationItem } from '@api1/integrations/helpers';
import AddLLMConfigModal from '@components/llm/AddLLMConfigModal';
import CustomProviderStepper from './CustomProviderStepper';
import { buildProviderRows, credentialModels, hasProviderSecret, isTenantDefault } from './providerRows';

const MAIN_HEADERS = ['Provider', 'Credentials'];
const CREDENTIAL_HEADERS = ['Credential', 'Accounts', 'Status', 'Actions'];
const MODEL_HEADERS = ['Model', 'Role'];

const EmptyDetail = ({ children }) => <Box sx={{ color: ds.gray[500], py: ds.space[2] }}>{children}</Box>;

// Innermost level: the models a single credential serves — its primary model
// first, then any fallbacks. Model-optional (Phase 1) means this can be empty.
const CredentialModels = ({ credential }) => {
  const models = credential ? credentialModels(credential) : [];
  if (models.length === 0) {
    return <EmptyDetail>No model set for this credential yet.</EmptyDetail>;
  }
  const rows = models.map((m) => [
    { text: m.name },
    { component: <Label text={m.role === 'primary' ? 'Primary' : 'Fallback'} tone={m.role === 'primary' ? 'info' : 'neutral'} /> },
  ]);
  // No onPageChange: CustomTable self-paginates client-side past its threshold
  // and renders no footer below it — a controlled handler would show an inert
  // Rows selector on the handful of models a credential has.
  return <CustomTable id={`llm-cred-models-${credential.id}`} tableData={rows} headers={MODEL_HEADERS} />;
};

// Edit / Delete for one credential. The cell stops click propagation so using
// an action never toggles the row's Models drilldown (CustomTable's row toggle
// otherwise fires on any click that bubbles up through the React tree, even
// from a portaled surface — see customtable-row-click-backdrop-bubble).
const CredentialActions = ({ credential, onEdit, onDelete }) => (
  <Box onClick={(e) => e.stopPropagation()} sx={{ display: 'inline-flex', alignItems: 'center', gap: ds.space[1] }}>
    <Tooltip title='Edit' placement='top'>
      <span>
        <Button
          tone='ghost'
          size='xs'
          composition='icon-only'
          icon={<SafeIcon src={EditIcon} alt='' width={16} height={16} />}
          aria-label={`Edit ${credential.name || 'credential'}`}
          onClick={() => onEdit(credential)}
        />
      </span>
    </Tooltip>
    <Tooltip title='Delete' placement='top'>
      <span>
        <Button
          tone='ghost'
          size='xs'
          composition='icon-only'
          icon={<SafeIcon src={DeleteIconRed} alt='' width={16} height={16} />}
          aria-label={`Delete ${credential.name || 'credential'}`}
          onClick={() => onDelete(credential)}
        />
      </span>
    </Tooltip>
  </Box>
);

// Middle level: the credentials under one provider. Each credential expands to
// the models it serves, and carries Edit / Delete actions.
const ProviderCredentials = ({ provider, onEdit, onDelete }) => {
  const credentials = provider?.credentials || [];
  if (credentials.length === 0) {
    return <EmptyDetail>No credentials configured yet.</EmptyDetail>;
  }

  const byId = new Map(credentials.map((c) => [c.id, c]));
  const rows = credentials.map((item) => [
    {
      component: (
        <Stack direction='row' spacing={0.5} alignItems='center' useFlexGap flexWrap='wrap'>
          <span>{item.name || '-'}</span>
          {isTenantDefault(item) && (
            <Chip size='sm' variant='tag' tone='success'>
              Default
            </Chip>
          )}
        </Stack>
      ),
      drilldownQuery: { data: { credentialId: item.id } },
    },
    {
      component: (
        <Stack direction='row' spacing={0.5} useFlexGap flexWrap='wrap'>
          {(Array.isArray(item?.integrations_cloud_accounts) ? item.integrations_cloud_accounts : [])
            .filter((d) => d?.cloud_account_name)
            .map((acc, i) => (
              <Chip key={`${acc.cloud_account_name}-${i}`} size='sm' variant='tag' tone='neutral'>
                {acc.cloud_account_name}
              </Chip>
            ))}
        </Stack>
      ),
    },
    { component: <Label text={hasProviderSecret(item) ? 'Configured' : 'Not configured'} tone={hasProviderSecret(item) ? 'success' : 'warning'} /> },
    { component: <CredentialActions credential={item} onEdit={onEdit} onDelete={onDelete} /> },
  ]);

  const expandable = {
    tabs: [{ text: 'Models', componentFn: (_option, query) => <CredentialModels credential={byId.get(query?.data?.credentialId)} /> }],
  };

  return <CustomTable id={`llm-provider-creds-${provider.key}`} tableData={rows} headers={CREDENTIAL_HEADERS} expandable={expandable} />;
};

/**
 * Read-only provider hierarchy for the v2 LLM configuration screen
 * (LLM_CONFIG_V2): Provider -> Credentials -> Models. The eight natively
 * supported providers are always listed (even with no credential yet); each
 * custom connection is its own row. Each credential can be edited (via the
 * existing AddLLMConfigModal) or deleted.
 *
 * Model pricing is not shown here — it lives on the dedicated Model Pricing
 * tab; this screen is about which providers, credentials and models a tenant
 * has, not their rates.
 */
const ProvidersTable = ({ stickyTable = false }) => {
  const [integrations, setIntegrations] = useState([]);
  const [loading, setLoading] = useState(true);
  const [editTarget, setEditTarget] = useState(null);
  const [deleteTarget, setDeleteTarget] = useState(null);
  const [deleting, setDeleting] = useState(false);
  const [addOpen, setAddOpen] = useState(false);

  const fetchAll = useCallback(async () => {
    setLoading(true);
    try {
      const intRes = await apiIntegrations.listIntegrations({ type: 'llm', limit: 200 });

      const gqlErrors = intRes?.data?.errors;
      if (Array.isArray(gqlErrors) && gqlErrors.length > 0) {
        snackbar.error(gqlErrors[0]?.message || 'Failed to load LLM configurations');
        return;
      }
      const rawRows = intRes?.data?.data?.integrations_list?.rows || [];
      setIntegrations(rawRows.map(parseIntegrationItem));
      const total = intRes?.data?.data?.integrations_aggregate?.rows?.[0]?.count || 0;
      if (total > rawRows.length) {
        snackbar.warning(`Showing ${rawRows.length} of ${total} LLM configurations.`);
      }
    } catch (err) {
      console.error('ProvidersTable: fetch threw', err);
      snackbar.error('Failed to load LLM configurations');
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    fetchAll();
  }, [fetchAll]);

  const onEdit = useCallback((credential) => setEditTarget(credential), []);
  const onDelete = useCallback((credential) => setDeleteTarget(credential), []);

  const handleDeleteConfirm = useCallback(() => {
    if (!deleteTarget?.name) {
      return;
    }
    setDeleting(true);
    apiIntegrations
      .deleteIntegrations({ integration_config_name: deleteTarget.name, integration_name: 'llm', source: 'user' })
      .then((res) => {
        if (res?.data?.data?.integrations_delete_config?.status === 'success') {
          snackbar.success(`Deleted "${deleteTarget.name}"`);
          setDeleteTarget(null);
          fetchAll();
        } else {
          snackbar.error(res?.data?.errors?.[0]?.message || `Failed to delete "${deleteTarget.name}"`);
        }
      })
      .catch(() => snackbar.error(`Failed to delete "${deleteTarget.name}"`))
      .finally(() => setDeleting(false));
  }, [deleteTarget, fetchAll]);

  const providerRows = useMemo(() => buildProviderRows(integrations), [integrations]);
  const byKey = useMemo(() => new Map(providerRows.map((p) => [p.key, p])), [providerRows]);

  const tableData = useMemo(
    () =>
      providerRows.map((group) => {
        const total = group.credentials.length;
        const configured = group.credentials.filter(hasProviderSecret).length;
        let credentialCell;
        if (total === 0) {
          credentialCell = <Box sx={{ color: ds.gray[500] }}>No credentials yet</Box>;
        } else {
          const tone = configured === total ? 'success' : configured === 0 ? 'warning' : 'info';
          const text = configured === total ? `${total} configured` : `${configured} of ${total} configured`;
          credentialCell = <Label text={text} tone={tone} />;
        }
        return [
          {
            component: (
              <Stack direction='row' spacing={0.5} alignItems='center' useFlexGap flexWrap='wrap'>
                <span>{group.label}</span>
                <Chip size='sm' variant='tag' tone={group.kind === 'custom' ? 'info' : 'neutral'}>
                  {group.type}
                </Chip>
              </Stack>
            ),
            drilldownQuery: { data: { providerKey: group.key } },
          },
          { component: credentialCell },
        ];
      }),
    [providerRows]
  );

  const expandable = useMemo(
    () => ({
      tabs: [
        {
          text: 'Credentials',
          componentFn: (_option, query) => <ProviderCredentials provider={byKey.get(query?.data?.providerKey)} onEdit={onEdit} onDelete={onDelete} />,
        },
      ],
    }),
    [byKey, onEdit, onDelete]
  );

  // AddLLMConfigModal takes an accountId as context for the per-agent tier
  // options it loads; the account *mapping* it writes comes from editData
  // itself (integrations_cloud_accounts), not this prop. Pass the credential's
  // first mapped account so that agent list is scoped to a relevant account.
  const editAccountId = editTarget?.integrations_cloud_accounts?.[0]?.cloud_account_id || '';

  return (
    <ListingLayout id='llm-providers-v2'>
      <ListingLayout.Body>
        <Stack direction='row' justifyContent='flex-end' sx={{ mt: ds.space[3], mb: ds.space[3] }}>
          <Button tone='primary' size='sm' icon={<SafeIcon src={PlusIcon} alt='' width={16} height={16} />} onClick={() => setAddOpen(true)}>
            Add provider
          </Button>
        </Stack>
        <CustomTable
          id='llm-providers-by-type'
          loading={loading}
          tableData={tableData}
          headers={MAIN_HEADERS}
          expandable={expandable}
          totalRows={providerRows.length}
          rowsPerPage={Math.max(providerRows.length, 10)}
          pageNumber={1}
          onPageChange={() => {}}
          stickyHeader={stickyTable}
          sx={stickyTable ? { maxHeight: 'calc(90vh - 340px)', overflowY: 'auto' } : undefined}
        />
      </ListingLayout.Body>

      {editTarget && (
        <AddLLMConfigModal
          open={!!editTarget}
          onClose={() => setEditTarget(null)}
          editData={editTarget}
          onSaved={() => {
            setEditTarget(null);
            fetchAll();
          }}
          accountId={editAccountId}
        />
      )}

      <Modal
        open={!!deleteTarget}
        handleClose={deleting ? () => {} : () => setDeleteTarget(null)}
        title='Delete LLM credential'
        width='md'
        loader={deleting}
        actionButtons={
          <>
            <Button tone='secondary' onClick={() => setDeleteTarget(null)} disabled={deleting}>
              Cancel
            </Button>
            <Button tone='danger' loading={deleting} onClick={handleDeleteConfirm}>
              Delete
            </Button>
          </>
        }
      >
        {`Are you sure you want to delete "${deleteTarget?.name || ''}"? This action cannot be undone.`}
        {deleteTarget && isTenantDefault(deleteTarget) && (
          <Box sx={{ mt: ds.space[2], color: ds.gray[600] }}>
            This credential is the tenant default — after deleting it, resolution falls back to the environment default until another is chosen.
          </Box>
        )}
      </Modal>

      <CustomProviderStepper open={addOpen} onClose={() => setAddOpen(false)} onCreated={fetchAll} />
    </ListingLayout>
  );
};

export default ProvidersTable;
