import React, { useState, useEffect, useMemo, useRef } from 'react';
import { Box, Typography } from '@mui/material';
import { Add as AddIcon } from '@mui/icons-material';
import CustomTable from '@shared/tables/CustomTable';
import Text from '@shared/format/Text';
import Datetime from '@shared/format/Datetime';
import { Label } from '@ui/Label';
import { toast as snackbar } from '@ui/Toast';
import { Modal } from '@ui/Modal';
import { Button } from '@ui/Button';
import { Input } from '@ui/Input';
import { Select } from '@ui/Select';
import { ToggleGroup } from '@ui/ToggleGroup';
import { Banner } from '@ui/Banner';
import ThreeDotsMenu from '@ui/ThreeDotsMenu';
import apiWorkflow from '@api1/workflow';
import { hasPermission, hasWriteAccess, isTenantAdmin } from '@lib/auth';
import { parseHttpResponseBodyMessage } from 'src/utils/common';
import { DeleteIconRed, EditIcon } from '@assets';
import { ds } from 'src/utils/colors';
import CloudProviderIcon from '@shared/icons/CloudIcon';

const renderAccountGroupIcon = (provider: string) => <CloudProviderIcon cloud_provider={provider} width='14px' height='14px' />;

type Scope = 'tenant' | 'account';

interface ConfigurationManagerProps {
  /**
   * Accounts the user can write configs in. The Automations page is
   * tenant-level, so the account isn't implied by the route any more — this
   * modal picks its own, defaulting to the only one when there is only one.
   */
  accountOptions: Array<{ value: string; label: string; group?: string }>;
  /** The account the opening page has selected; the dialog starts on it when it is in accountOptions. */
  defaultAccountId?: string;
  open: boolean;
  onClose: () => void;
}

interface Config {
  id: string;
  key: string;
  value: string;
  type: string;
  labels?: any;
  metadata?: any;
  tenant_id?: string;
  account_id?: string | null;
  created_at: string;
  updated_at: string;
  created_by: string;
  updated_by: string;
}

// The account to start on: the page's account when the user can write configs in it, else the only option.
const startingAccount = (accountOptions: ConfigurationManagerProps['accountOptions'], defaultAccountId?: string) => {
  if (defaultAccountId && accountOptions.some((o) => o.value === defaultAccountId)) return defaultAccountId;
  return accountOptions.length === 1 ? accountOptions[0].value : '';
};

const ConfigurationManager: React.FC<ConfigurationManagerProps> = ({ accountOptions, defaultAccountId, open, onClose }) => {
  const [accountId, setAccountId] = useState<string>(() => startingAccount(accountOptions, defaultAccountId));
  // Each time the dialog opens it starts on the page's account (which may have changed
  // since the last open); the page's accounts can also load after it opens. A pick made
  // while it is open is kept.
  const wasOpenRef = useRef(false);
  useEffect(() => {
    const justOpened = open && !wasOpenRef.current;
    wasOpenRef.current = open;
    if (!open) return;
    const start = startingAccount(accountOptions, defaultAccountId);
    if (start && (justOpened || !accountId)) {
      setAccountId(start);
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open, accountOptions, defaultAccountId]);
  // Add/Edit/Delete: a built-in write role, or a dynamic-RBAC config:Write grant.
  // config:Read deliberately does NOT unlock these — it is read-only.
  const canEditAccount = (id: string) => hasWriteAccess(id) || hasPermission('config', 'Write');
  // No account picked means "all accounts": Add is offered when any of them is writable.
  const canEdit = accountId ? canEditAccount(accountId) : accountOptions.some((o) => canEditAccount(o.value));
  // Tenant scope: a built-in tenant admin, or a dynamic-RBAC config grant.
  // Mirrors runbook-server's canReadTenantConfigs — Write implies Read there,
  // so a config:Write holder must see the Tenant (shared) view too. Without
  // this a pure custom-role holder got the account-only toggle even though the
  // backend would have served them tenant rows.
  const canAccessTenantScope = isTenantAdmin() || hasPermission('config', 'Read') || hasPermission('config', 'Write');
  const [configs, setConfigs] = useState<Config[]>([]);
  const [loading, setLoading] = useState<boolean>(false);
  const [editFormOpen, setEditFormOpen] = useState<boolean>(false);
  const [deleteModalOpen, setDeleteModalOpen] = useState<boolean>(false);
  const [selectedConfig, setSelectedConfig] = useState<Config | null>(null);
  const [configToDelete, setConfigToDelete] = useState<Config | null>(null);
  // Which scope the list view is showing.
  const [viewScope, setViewScope] = useState<Scope>('account');
  // Which scope the form is writing to (defaults to current view scope).
  const [formScope, setFormScope] = useState<Scope>('account');
  const [formData, setFormData] = useState({
    key: '',
    value: '',
    type: 'config',
    labels: '',
    metadata: '',
  });

  // The account a form save targets: an edited row keeps its own account (the list
  // may be showing every account); a new config uses the picked one.
  const formAccountId = selectedConfig ? selectedConfig.account_id || '' : accountId;

  // Drops a response that a newer load has superseded (the all-accounts fan-out is
  // slower than a single-account load, so it can land after one).
  const loadSeqRef = useRef(0);

  // No account picked in the account view: list every account in the picker and
  // keep their account-scoped rows. The backend has no all-accounts list — an
  // empty account id there means tenant scope.
  const loadAllAccountConfigs = async (seq: number) => {
    const responses: any[] = await Promise.all(accountOptions.map((o) => apiWorkflow.listConfigs(o.value).catch((error) => ({ error }))));
    if (seq !== loadSeqRef.current) return;
    const failed = responses.filter((r) => parseHttpResponseBodyMessage(r) || !r?.data?.config_list).length;
    if (failed > 0) {
      snackbar.error(`Failed to load configurations for ${failed} of ${responses.length} accounts`);
    }
    setConfigs(responses.flatMap((r) => (r?.data?.config_list || []).filter((c: Config) => !!c.account_id)));
  };

  const loadConfigs = async () => {
    const seq = ++loadSeqRef.current;
    setLoading(true);
    try {
      if (viewScope === 'account' && !accountId) {
        await loadAllAccountConfigs(seq);
        return;
      }
      const response: any = await apiWorkflow.listConfigs(viewScope === 'tenant' ? '' : accountId);
      if (seq !== loadSeqRef.current) return;
      const errorMessage = parseHttpResponseBodyMessage(response);
      if (errorMessage) {
        snackbar.error(errorMessage);
        return;
      }

      // `data.config_list` absence means the proxy/backend failed (e.g.
      // {"error":"...","message":"fetch failed"}); surface the error rather
      // than silently rendering an empty list.
      if (response?.data?.config_list) {
        // Store the raw list; per-view scope filtering happens in `displayedConfigs`
        // via useMemo so re-toggling does not need to re-render via state writes.
        setConfigs(response.data.config_list);
      } else if (response?.error || response?.message) {
        snackbar.error(response?.message || 'Failed to load configurations');
        setConfigs([]);
      } else {
        setConfigs([]);
      }
    } catch (error) {
      console.error('Error loading configs:', error);
      snackbar.error('Failed to load configurations');
    } finally {
      if (seq === loadSeqRef.current) setLoading(false);
    }
  };

  useEffect(() => {
    if (open) {
      loadConfigs();
    }
    // viewScope intentionally included so toggling reloads; accountOptions so the
    // all-accounts view picks up accounts that load after the dialog opens.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open, accountId, viewScope, accountOptions]);

  const validateJsonString = (jsonString: string): boolean => {
    if (!jsonString.trim()) {
      return true;
    }
    try {
      JSON.parse(jsonString);
      return true;
    } catch {
      return false;
    }
  };

  const handleSaveConfig = async () => {
    if (!formData.key || !formData.value) {
      snackbar.error('Key and value are required');
      return;
    }
    // An empty account id is how the backend asks for tenant scope, so never send one here.
    if (formScope === 'account' && !formAccountId) {
      snackbar.error('Select an account for an account-scoped configuration');
      return;
    }

    // Check for duplicate key when creating a new config in the same scope.
    if (!selectedConfig) {
      const existingConfig = configs.find((c) => {
        const cIsTenant = !c.account_id;
        const formIsTenant = formScope === 'tenant';
        return c.key === formData.key && cIsTenant === formIsTenant && (formIsTenant || c.account_id === formAccountId);
      });
      if (existingConfig) {
        snackbar.error(`A ${formScope}-level configuration with key "${formData.key}" already exists`);
        return;
      }
    }

    setLoading(true);
    try {
      let parsedMetadata = {};
      if (formData.metadata) {
        try {
          parsedMetadata = JSON.parse(formData.metadata);
        } catch {
          snackbar.error('Invalid JSON format in metadata field. Please check your JSON syntax.');
          setLoading(false);
          return;
        }
      }

      const config = {
        id: selectedConfig?.id,
        key: formData.key,
        value: formData.value,
        type: formData.type,
        labels: formData.labels
          ? formData.labels.split(',').reduce((acc, label) => {
              const trimmed = label.trim();
              if (trimmed) {
                acc[trimmed] = trimmed;
              }
              return acc;
            }, {} as Record<string, string>)
          : {},
        metadata: parsedMetadata,
      };

      const response: any = await apiWorkflow.saveConfig(formScope === 'tenant' ? '' : formAccountId, config);
      const errorMessage = parseHttpResponseBodyMessage(response);
      if (errorMessage) {
        snackbar.error(errorMessage);
        return;
      }
      // Verify the action actually returned the expected payload — when the
      // upstream /api/graphql proxy returns {"error":"...","message":"fetch failed"},
      // both `data` and `errors` end up undefined and parseHttpResponseBodyMessage
      // returns ''. Without this check the UI would show success on failure.
      if (!response?.data?.config_save?.id) {
        snackbar.error(response?.message || 'Failed to save configuration');
        return;
      }

      snackbar.success(selectedConfig ? 'Configuration updated successfully' : 'Configuration created successfully');
      handleCloseForm();
      loadConfigs();
    } catch (error) {
      console.error('Error saving config:', error);
      snackbar.error('Failed to save configuration');
    } finally {
      setLoading(false);
    }
  };

  const handleEditConfig = (config: Config) => {
    setSelectedConfig(config);
    setFormScope(config.account_id ? 'account' : 'tenant');
    setFormData({
      key: config.key,
      value: config.value,
      type: config.type,
      labels:
        config.labels && typeof config.labels === 'object' && !Array.isArray(config.labels)
          ? Object.keys(config.labels).join(', ')
          : Array.isArray(config.labels)
          ? config.labels.join(', ')
          : '',
      metadata: config.metadata ? JSON.stringify(config.metadata, null, 2) : '',
    });
    setEditFormOpen(true);
  };

  const handleNewConfig = () => {
    setSelectedConfig(null);
    setFormScope(viewScope);
    setFormData({
      key: '',
      value: '',
      type: 'config',
      labels: '',
      metadata: '',
    });
    setEditFormOpen(true);
  };

  const handleCloseForm = () => {
    setEditFormOpen(false);
    setSelectedConfig(null);
    setFormData({
      key: '',
      value: '',
      type: 'config',
      labels: '',
      metadata: '',
    });
  };

  const handleCloseListModal = () => {
    setEditFormOpen(false);
    onClose();
  };

  const handleDeleteConfig = (config: Config) => {
    setConfigToDelete(config);
    setDeleteModalOpen(true);
  };

  const handleCloseDeleteModal = () => {
    setDeleteModalOpen(false);
    setConfigToDelete(null);
  };

  const handleConfirmDelete = async () => {
    if (!configToDelete) {
      return;
    }

    setLoading(true);
    try {
      // Delete must target the row's own scope and account, not the current
      // view's — the account view may be listing every account.
      const deleteAccountArg = configToDelete.account_id || '';
      const response: any = await apiWorkflow.deleteConfig(deleteAccountArg, configToDelete.key);
      const errorMessage = parseHttpResponseBodyMessage(response);
      if (errorMessage) {
        snackbar.error(errorMessage);
        return;
      }
      // See save handler — guard against the {error, message} proxy-failure
      // shape that bypasses parseHttpResponseBodyMessage.
      if (!response?.data?.config_delete?.message) {
        snackbar.error(response?.message || 'Failed to delete configuration');
        return;
      }

      snackbar.success('Configuration deleted successfully');
      handleCloseDeleteModal();
      loadConfigs();
    } catch (error) {
      console.error('Error deleting config:', error);
      snackbar.error('Failed to delete configuration');
    } finally {
      setLoading(false);
    }
  };

  const getMenuItems = (config: Config): { label: string; id: string; icon: any }[] => {
    // A tenant row needs tenant-level write (an empty id), as runbook-server's
    // canWriteTenantConfigs requires; write on some account is not enough.
    if (!canEditAccount(config.account_id || '')) {
      return [];
    }
    return [
      {
        label: 'Edit',
        id: 'edit',
        icon: EditIcon,
      },
      {
        label: 'Delete',
        id: 'delete',
        icon: DeleteIconRed,
      },
    ];
  };

  const onMenuClick = (menuItem: any, config: Config) => {
    if (menuItem.id === 'edit') {
      handleEditConfig(config);
    } else if (menuItem.id === 'delete') {
      handleDeleteConfig(config);
    }
  };

  const tableHeaders = [
    { name: 'Key', width: '15%' },
    { name: 'Account', width: '13%' },
    { name: 'Scope', width: '8%' },
    { name: 'Value', width: '18%' },
    { name: 'Type', width: '7%' },
    { name: 'Labels', width: '11%' },
    { name: 'Created At', width: '12%' },
    { name: 'Updated At', width: '11%' },
    { name: 'Actions', width: '5%' },
  ];

  const accountLabel = (id?: string | null) => (id ? accountOptions.find((o) => o.value === id)?.label || id : '-');

  // Account view shows only account-scoped rows; tenant view shows only
  // tenant-scoped rows. Backend already filters tenant rows out for
  // non-tenant-admin callers, but this keeps each view a single scope
  // regardless of the caller's role (e.g. tenant_admin viewing Account
  // scope still gets a merged list from the backend).
  const displayedConfigs = useMemo(
    () => (viewScope === 'account' ? configs.filter((c) => !!c.account_id) : configs.filter((c) => !c.account_id)),
    [configs, viewScope]
  );

  const tableData = displayedConfigs.map((config) => [
    { component: <Text value={config.key} /> },
    { component: <Text value={accountLabel(config.account_id)} /> },
    { component: <Label text={config.account_id ? 'Account' : 'Tenant'} /> },
    { component: <Text value={config.value.length > 50 ? config.value.substring(0, 50) + '...' : config.value} /> },
    { component: <Label text={config.type} /> },
    {
      component: (() => {
        const labels = config.labels;
        if (!labels) {
          return <Text value='-' />;
        }

        const labelArray = typeof labels === 'object' && !Array.isArray(labels) ? Object.keys(labels) : Array.isArray(labels) ? labels : [];

        return labelArray.length > 0 ? (
          <Box sx={{ display: 'flex', gap: 0.5, flexWrap: 'wrap' }}>
            {labelArray.slice(0, 2).map((label: string, index: number) => (
              <Label text={label} key={index} />
            ))}
            {labelArray.length > 2 && <Text value={`+${labelArray.length - 2} more`} />}
          </Box>
        ) : (
          <Text value='-' />
        );
      })(),
    },
    { component: <Datetime baseDate={new Date()} value={config.created_at} /> },
    { component: <Datetime baseDate={new Date()} value={config.updated_at} /> },
    {
      component: (
        <Box sx={{ display: 'flex', justifyContent: 'flex-end', mr: 'var(--ds-space-2)' }}>
          <ThreeDotsMenu menuItems={getMenuItems(config)} data={config} onMenuClick={onMenuClick} />
        </Box>
      ),
    },
  ]);

  const scopeOptions: { value: Scope; label: string }[] = canAccessTenantScope
    ? [
        { value: 'account', label: 'Account' },
        { value: 'tenant', label: 'Tenant (shared)' },
      ]
    : [{ value: 'account', label: 'Account' }];

  const metadataInvalid = !!formData.metadata && !validateJsonString(formData.metadata);
  const accountMissing = formScope === 'account' && !formAccountId;

  return (
    <>
      {/* Configuration List Modal */}
      <Modal open={open && !editFormOpen} handleClose={handleCloseListModal} width='lg' title='Automation Configurations'>
        <Box sx={{ p: 3 }}>
          <Box sx={{ width: '100%', display: 'flex', justifyContent: 'space-between', alignItems: 'flex-end', mb: 2, gap: 2 }}>
            <Box sx={{ flex: 1, minWidth: 0 }}>
              <ToggleGroup
                selection='single'
                options={scopeOptions}
                value={viewScope}
                onChange={(next) => setViewScope(next)}
                size='md'
                ariaLabel='Configuration scope'
              />
              <Typography variant='caption' sx={{ mt: 0.75, color: ds.gray[600], display: 'block' }}>
                {viewScope === 'tenant'
                  ? 'Tenant-shared configs visible to every account in this tenant.'
                  : accountId
                  ? 'Configs scoped to the selected account only.'
                  : 'Account-scoped configs across all your accounts. Pick an account to filter.'}
              </Typography>
            </Box>
            {viewScope === 'account' && (
              <Box sx={{ minWidth: 240 }}>
                <Select
                  id='config-account-select'
                  label='Account'
                  placeholder='All accounts'
                  options={accountOptions}
                  grouped
                  groupIcon={renderAccountGroupIcon}
                  value={accountId || null}
                  onChange={(next) => setAccountId(next || '')}
                  searchable
                />
              </Box>
            )}
            {canEdit && (
              <Button id='add-config-btn' tone='primary' size='md' icon={<AddIcon fontSize='small' />} onClick={handleNewConfig} disabled={loading}>
                Add Config
              </Button>
            )}
          </Box>
          <CustomTable
            tableData={tableData}
            headers={tableHeaders}
            loading={loading}
            rowsPerPage={10}
            totalRows={displayedConfigs.length}
            {...(viewScope === 'account'
              ? {
                  emptyHeading: accountId ? 'No configs in this account yet' : 'No account configs yet',
                  emptySubHeading: 'Use Add Config to create one',
                }
              : {})}
          />
        </Box>
      </Modal>

      {/* Add/Edit Configuration Modal */}
      <Modal
        open={editFormOpen}
        handleClose={handleCloseForm}
        width='sm'
        title={selectedConfig ? 'Edit Configuration' : 'Add New Configuration'}
        loader={loading}
      >
        <Box sx={{ pt: 3, pb: 1, display: 'flex', flexDirection: 'column', gap: 2.5 }}>
          <Select
            id='config-scope'
            label='Scope'
            instructionText={
              canAccessTenantScope
                ? 'Tenant configs are shared across all accounts; account configs override the tenant value for this account only.'
                : 'Configs you create are scoped to this account only.'
            }
            value={formScope}
            onChange={(next) => setFormScope(next as Scope)}
            options={
              canAccessTenantScope
                ? [
                    { value: 'account', label: 'Account (this account only)' },
                    { value: 'tenant', label: 'Tenant (shared across accounts)' },
                  ]
                : [{ value: 'account', label: 'Account (this account only)' }]
            }
            required
            disabled={loading || !!selectedConfig || !canAccessTenantScope}
            size='sm'
          />

          {formScope === 'account' && !selectedConfig && (
            <Select
              id='config-form-account-select'
              label='Account'
              placeholder='Select an account'
              options={accountOptions}
              grouped
              groupIcon={renderAccountGroupIcon}
              value={accountId || null}
              onChange={(next) => setAccountId(next || '')}
              required
              searchable
              disabled={loading}
              size='sm'
              error={accountMissing ? 'Account is required for an account-scoped configuration' : undefined}
            />
          )}

          <Input
            id='config-key'
            label='Key'
            instructionText={
              selectedConfig ? 'Key cannot be changed after creation. Delete and recreate to rename.' : 'Unique identifier for this configuration'
            }
            value={formData.key}
            onChange={(next) => setFormData({ ...formData, key: next })}
            placeholder='Enter configuration key'
            required
            disabled={loading || !!selectedConfig}
            size='sm'
            error={!formData.key ? 'Key is required' : undefined}
          />

          <Input
            id='config-value'
            label='Value'
            instructionText='The configuration value (supports multi-line text)'
            value={formData.value}
            onChange={(next) => setFormData({ ...formData, value: next })}
            placeholder='Enter configuration value'
            required
            disabled={loading}
            type='textarea'
            minRows={3}
            maxRows={6}
            size='sm'
            error={!formData.value ? 'Value is required' : undefined}
          />

          <Select
            id='config-type'
            label='Type'
            instructionText='Configuration type: config for regular values, secret for sensitive data'
            value={formData.type}
            onChange={(next) => setFormData({ ...formData, type: next })}
            options={[
              { value: 'config', label: 'Config' },
              { value: 'secret', label: 'Secret' },
            ]}
            disabled={loading}
            size='sm'
          />

          <Input
            id='config-labels'
            label='Labels'
            instructionText='Comma-separated labels for categorizing this configuration'
            value={formData.labels}
            onChange={(next) => setFormData({ ...formData, labels: next })}
            placeholder='label1, label2, label3'
            disabled={loading}
            size='sm'
          />

          <Input
            id='config-metadata'
            label='Metadata'
            instructionText='Additional metadata in JSON format'
            value={formData.metadata}
            onChange={(next) => setFormData({ ...formData, metadata: next })}
            placeholder='{"key": "value", "description": "Configuration metadata"}'
            disabled={loading}
            type='textarea'
            minRows={3}
            maxRows={6}
            size='sm'
            error={metadataInvalid ? 'Invalid JSON format' : undefined}
          />
        </Box>

        <Box sx={{ display: 'flex', gap: 1.5, mt: 3, mb: 3, justifyContent: 'flex-end' }}>
          <Button id='cancel-config' tone='secondary' size='md' onClick={handleCloseForm} disabled={loading}>
            Cancel
          </Button>
          <Button
            id='save-config'
            tone='primary'
            size='md'
            onClick={handleSaveConfig}
            loading={loading}
            disabled={loading || metadataInvalid || accountMissing || !formData.key || !formData.value}
          >
            {selectedConfig ? 'Update Configuration' : 'Save Configuration'}
          </Button>
        </Box>
      </Modal>

      {/* Delete Confirmation Modal */}
      <Modal open={deleteModalOpen} handleClose={handleCloseDeleteModal} width='sm' title='Delete Configuration' loader={loading}>
        <Box sx={{ pt: 3, pb: 1, display: 'flex', flexDirection: 'column', gap: 2 }}>
          {configToDelete && !configToDelete.account_id ? (
            <Banner
              tone='warning'
              title='Tenant-level configuration'
              message='This configuration is shared across all accounts in the tenant. Deleting it will affect every account.'
              surface='section'
            />
          ) : (
            <Banner tone='critical' message='This action cannot be undone. Are you sure you want to delete this configuration?' surface='section' />
          )}

          <Box sx={{ display: 'flex', flexDirection: 'column', gap: 1 }}>
            <Box sx={{ display: 'flex', gap: 1, alignItems: 'center' }}>
              <Text value='Key:' />
              <Text value={configToDelete?.key || ''} />
            </Box>
            <Box sx={{ display: 'flex', gap: 1, alignItems: 'center' }}>
              <Text value='Scope:' />
              <Label text={configToDelete?.account_id ? 'Account' : 'Tenant'} />
            </Box>
            {configToDelete?.account_id && (
              <Box sx={{ display: 'flex', gap: ds.space[2], alignItems: 'center' }}>
                <Text value='Account:' />
                <Text value={accountLabel(configToDelete.account_id)} />
              </Box>
            )}
            <Box sx={{ display: 'flex', gap: 1, alignItems: 'center' }}>
              <Text value='Type:' />
              <Label text={configToDelete?.type || ''} />
            </Box>
            <Box sx={{ display: 'flex', gap: 1, alignItems: 'center' }}>
              <Text value='Value:' />
              <Text
                value={
                  configToDelete?.value
                    ? configToDelete.value.length > 50
                      ? configToDelete.value.substring(0, 50) + '...'
                      : configToDelete.value
                    : ''
                }
              />
            </Box>
          </Box>
        </Box>

        <Box sx={{ display: 'flex', gap: 1.5, mt: 3, mb: 3, justifyContent: 'flex-end' }}>
          <Button id='cancel-delete-config' tone='secondary' size='md' onClick={handleCloseDeleteModal} disabled={loading}>
            Cancel
          </Button>
          <Button id='confirm-delete-config' tone='danger' size='md' onClick={handleConfirmDelete} loading={loading}>
            Delete Configuration
          </Button>
        </Box>
      </Modal>
    </>
  );
};

export default ConfigurationManager;
