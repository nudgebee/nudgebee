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
import AddCredentialsModal from './AddCredentialsModal';
import AddModelModal from './AddModelModal';
import {
  buildProviderRows,
  credentialModels,
  modelsAfterRemoval,
  modelUpdatePayload,
  hasProviderSecret,
  isTenantDefault,
  configValue,
  PROVIDER_LABELS,
} from './providerRows';

// Credentials takes the slack so the (headerless) Add credentials action sits
// at the row's right edge, next to the expand chevron.
const MAIN_HEADERS = [
  { name: 'Provider', width: '28%' },
  { name: 'Credentials', width: '52%' },
  { name: '', align: 'right' },
];
const CREDENTIAL_HEADERS = ['Credential', 'Models', 'Accounts', 'Status', 'Actions'];

const EmptyDetail = ({ children }) => <Box sx={{ color: ds.gray[500], py: ds.space[2] }}>{children}</Box>;

// Copy for the remove-model confirmation — spells out what the credential's
// models become, since removing the primary reconfigures it.
const removeModelCopy = (credential, model) => {
  const after = modelsAfterRemoval(credential, model);
  const cred = credential.name || 'this credential';
  if (model.role === 'fallback') {
    return `Remove fallback model "${model.name}" from ${cred}?`;
  }
  if (after.primary) {
    return `Remove "${model.name}" from ${cred}? "${after.primary}" becomes the primary model.`;
  }
  return `Remove "${model.name}" from ${cred}? It will have no model and won't be used until one is added.`;
};

// The models a credential serves, shown inline on its row: the primary first
// (info chip), then any fallbacks (neutral chips). Empty means model-less —
// the credential exists but the resolver won't use it until a model is added,
// so it reads "No model yet" (warning) rather than looking silently fine.
export const CredentialModelsCell = ({ credential, onRemoveModel }) => {
  const models = credential ? credentialModels(credential) : [];
  if (models.length === 0) {
    return <Label text='No model yet' tone='warning' />;
  }
  return (
    <Stack direction='row' spacing={0.5} useFlexGap flexWrap='wrap'>
      {models.map((m) => (
        <Chip
          key={`${m.role}-${m.name}`}
          size='sm'
          variant='tag'
          tone={m.role === 'primary' ? 'info' : 'neutral'}
          onDismiss={onRemoveModel ? () => onRemoveModel(credential, m) : undefined}
        >
          {m.role === 'primary' ? `${m.name} · primary` : m.name}
        </Chip>
      ))}
    </Stack>
  );
};

// Add model / Edit / Delete for one credential. Add model is passed only for
// known providers (a custom provider carries a single model and no fallbacks).
// Exported for render tests (the Add model affordance is internal to the table).
export const CredentialActions = ({ credential, onEdit, onDelete, onAddModel }) => {
  const addModelLabel = credentialModels(credential).some((m) => m.role === 'primary') ? 'Add fallback model' : 'Add model';
  return (
    <Box onClick={(e) => e.stopPropagation()} sx={{ display: 'inline-flex', alignItems: 'center', gap: ds.space[1] }}>
      {onAddModel && (
        <Button
          tone='secondary'
          size='xs'
          onClick={() => onAddModel(credential)}
          aria-label={`${addModelLabel} to ${credential.name || 'credential'}`}
        >
          {addModelLabel}
        </Button>
      )}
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
};

// Middle level: the credentials under one provider. Each row shows its models
// inline and carries Add model (known providers only) / Edit / Delete actions.
// Add credentials lives on the provider row in the main table, not here.
export const ProviderCredentials = ({ provider, onEdit, onDelete, onAddModel, onRemoveModel }) => {
  const credentials = provider?.credentials || [];
  const isKnown = provider?.kind === 'known';

  if (credentials.length === 0) {
    return <EmptyDetail>No credentials configured yet.</EmptyDetail>;
  }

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
    },
    { component: <CredentialModelsCell credential={item} onRemoveModel={isKnown ? onRemoveModel : undefined} /> },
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
    {
      component: <CredentialActions credential={item} onEdit={onEdit} onDelete={onDelete} onAddModel={isKnown ? onAddModel : undefined} />,
    },
  ]);

  return <CustomTable id={`llm-provider-creds-${provider.key}`} tableData={rows} headers={CREDENTIAL_HEADERS} />;
};

/**
 * Provider hierarchy for the v2 LLM configuration screen (LLM_CONFIG_V2):
 * Provider -> Credentials, with each credential's models shown inline. The
 * eight natively supported providers are always listed (even with no
 * credential yet) and get "Add credentials" (a model-less credential — relies
 * on #42075; Test verifies the credential alone) plus "Add model" (picked from
 * the eval-tested catalog or typed, with its own Test) / remove-model on their
 * credentials; each custom connection is its own row, created whole by the
 * stepper. Edit opens the credentials form (connection + auth; a custom
 * provider's model too); its "Advanced…" hands off to the classic
 * AddLLMConfigModal, which remains the only editor for account mapping, the
 * tenant default and tier/agent/fallback routing until the mapping editor
 * ships.
 *
 * Model pricing is not shown here — it lives on the dedicated Model Pricing
 * tab; this screen is about which providers, credentials and models a tenant
 * has, not their rates.
 */
const ProvidersTable = ({ stickyTable = false }) => {
  const [integrations, setIntegrations] = useState([]);
  const [loading, setLoading] = useState(true);
  const [editTarget, setEditTarget] = useState(null);
  // The classic modal, reached from the credentials form's "Advanced…".
  const [advancedTarget, setAdvancedTarget] = useState(null);
  const [deleteTarget, setDeleteTarget] = useState(null);
  const [deleting, setDeleting] = useState(false);
  const [addOpen, setAddOpen] = useState(false);
  const [addCredsProvider, setAddCredsProvider] = useState(null);
  const [addModelCredential, setAddModelCredential] = useState(null);
  const [removeModelTarget, setRemoveModelTarget] = useState(null);
  const [removingModel, setRemovingModel] = useState(false);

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
  const onAddCredentials = useCallback((provider) => setAddCredsProvider(provider), []);
  const onAddModel = useCallback((credential) => setAddModelCredential(credential), []);

  // Removing a model asks for confirmation first — removing the primary
  // reconfigures the credential (first fallback promoted, or model-less). The
  // update goes through modelUpdatePayload (model rows only, validation of the
  // untouched credential skipped); the backend still rejects making a default
  // credential model-less, surfaced as an error.
  const onRemoveModel = useCallback((credential, model) => setRemoveModelTarget({ credential, model }), []);

  const handleRemoveModelConfirm = useCallback(() => {
    if (!removeModelTarget) {
      return;
    }
    const { credential, model } = removeModelTarget;
    const after = modelsAfterRemoval(credential, model);
    setRemovingModel(true);
    apiIntegrations
      .addIntegrations(
        modelUpdatePayload(credential, [
          { name: 'llm_model_name', value: after.primary },
          { name: 'llm_model_fallbacks', value: after.fallbacks.join(',') },
        ])
      )
      .then((res) => {
        if (res?.data?.data?.integrations_create_config?.id) {
          snackbar.success(`Removed "${model.name}"`);
          setRemoveModelTarget(null);
          fetchAll();
        } else {
          snackbar.error(res?.data?.errors?.[0]?.message || `Failed to remove "${model.name}"`);
        }
      })
      .catch(() => snackbar.error(`Failed to remove "${model.name}"`))
      .finally(() => setRemovingModel(false));
  }, [removeModelTarget, fetchAll]);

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
          {
            // Add credentials lives on the row (known providers only); a custom
            // provider is its own single credential, added via "+ Add provider".
            component:
              group.kind === 'known' ? (
                <Box onClick={(e) => e.stopPropagation()} sx={{ display: 'flex', justifyContent: 'flex-end' }}>
                  <Button tone='secondary' size='sm' onClick={() => onAddCredentials(group)}>
                    Add credentials
                  </Button>
                </Box>
              ) : null,
            align: 'right',
          },
        ];
      }),
    [providerRows, onAddCredentials]
  );

  const expandable = useMemo(
    () => ({
      tabs: [
        {
          text: 'Credentials',
          componentFn: (_option, query) => (
            <ProviderCredentials
              provider={byKey.get(query?.data?.providerKey)}
              onEdit={onEdit}
              onDelete={onDelete}
              onAddModel={onAddModel}
              onRemoveModel={onRemoveModel}
            />
          ),
        },
      ],
    }),
    [byKey, onEdit, onDelete, onAddModel, onRemoveModel]
  );

  // AddLLMConfigModal takes an accountId as context for the per-agent tier
  // options it loads; the account *mapping* it writes comes from editData
  // itself (integrations_cloud_accounts), not this prop. Pass the credential's
  // first mapped account so that agent list is scoped to a relevant account.
  const advancedAccountId = advancedTarget?.integrations_cloud_accounts?.[0]?.cloud_account_id || '';
  const editProviderType = editTarget ? configValue(editTarget, 'llm_provider') || 'custom' : '';

  return (
    <ListingLayout id='llm-providers-v2'>
      <ListingLayout.Body>
        <Stack direction='row' justifyContent='flex-end' sx={{ mt: ds.space[3], mb: ds.space[3] }}>
          <Button tone='primary' size='sm' icon={<SafeIcon src={PlusIcon} alt='' width={16} height={16} />} onClick={() => setAddOpen(true)}>
            Add custom provider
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

      <AddCredentialsModal
        open={!!editTarget}
        credential={editTarget}
        providerType={editProviderType}
        providerLabel={PROVIDER_LABELS[editProviderType] || editProviderType}
        onClose={() => setEditTarget(null)}
        onSaved={() => {
          setEditTarget(null);
          fetchAll();
        }}
        onOpenAdvanced={(credential) => {
          setEditTarget(null);
          setAdvancedTarget(credential);
        }}
      />

      {advancedTarget && (
        <AddLLMConfigModal
          open={!!advancedTarget}
          onClose={() => setAdvancedTarget(null)}
          editData={advancedTarget}
          onSaved={() => {
            setAdvancedTarget(null);
            fetchAll();
          }}
          accountId={advancedAccountId}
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

      <AddCredentialsModal
        open={!!addCredsProvider}
        providerType={addCredsProvider?.type}
        providerLabel={addCredsProvider?.label}
        onClose={() => setAddCredsProvider(null)}
        onSaved={() => {
          setAddCredsProvider(null);
          fetchAll();
        }}
      />

      <AddModelModal
        open={!!addModelCredential}
        credential={addModelCredential}
        onClose={() => setAddModelCredential(null)}
        onSaved={() => {
          setAddModelCredential(null);
          fetchAll();
        }}
      />

      <Modal
        open={!!removeModelTarget}
        handleClose={removingModel ? () => {} : () => setRemoveModelTarget(null)}
        title='Remove model'
        width='md'
        loader={removingModel}
        actionButtons={
          <>
            <Button tone='secondary' onClick={() => setRemoveModelTarget(null)} disabled={removingModel}>
              Cancel
            </Button>
            <Button tone='danger' loading={removingModel} onClick={handleRemoveModelConfirm}>
              Remove
            </Button>
          </>
        }
      >
        {removeModelTarget && removeModelCopy(removeModelTarget.credential, removeModelTarget.model)}
      </Modal>
    </ListingLayout>
  );
};

export default ProvidersTable;
