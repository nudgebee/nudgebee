import { Grid, Typography, Box } from '@mui/material';
import Tabs from '@shared/navigation/Tabs';
import { CollapsableCard } from '@ui/CollapsableCard';
import { Chip } from '@ui/Chip';
import { Stepper } from '@ui/Stepper';
import { Checkbox } from '@ui/Checkbox';
import { Input } from '@ui/Input';
import { getBrandTitle } from '@hooks/useTenantBranding';
import { ContentCopy, CheckCircleOutline, HelpOutline, Search } from '@mui/icons-material';
import { useState, useMemo, useEffect, useRef } from 'react';
import apiAccount from '@api1/account';
import apiIntegrations from '@api1/integrations';
import { Banner } from '@ui/Banner';
import { useTour } from '@components/common/tour';
// TODO: Re-enable after Pub/Sub testing
// import apiKubernetes1 from '@api1/kubernetes1';
import { Modal } from '@ui/Modal';
import { isK8sAccountNameValid, parseHttpResponseBodyMessage } from 'src/utils/common';
import { Button } from '@ui/Button';
import { toast as snackbar } from '@ui/Toast';
import MarkDowns from '@shared/viewers/MarkDowns';
import ValidationResultBanner from '@components/accounts/ValidationResultBanner';
import AccountEnvToggle, { DEFAULT_ACCOUNT_ENV } from '@shared/forms/AccountEnvToggle';
import { ds } from 'src/utils/colors';
import { getIntegrationDescription } from '@lib/integrationDescriptions';
import { CloudFirstSyncStatus, useCloudFirstSync } from '@components/integrations/CloudFirstSync';

const SETUP_GUIDE_CONTENT = `### Prerequisites

Your GCP service account needs appropriate IAM permissions to monitor the resources in your project.

### Step 1. Create a Service Account

Go to **IAM & Admin** → **Service Accounts** → **Create Service Account** in the GCP Console.

### Step 2. Assign Permissions

Grant the service account the **Viewer** role (or a custom role with read permissions for the resources you want to monitor).

### Step 3. Download the JSON Key

1. Click the service account → **Keys** → **Add Key** → **Create new key**
2. Choose **JSON** format and download the file
3. Copy the entire content of the JSON key file and paste it below

[Open GCP Service Accounts Console](https://console.cloud.google.com/iam-admin/serviceaccounts)
`;

const webhookManualInstructions = () => `### Manual Webhook Setup
1. Copy the **Webhook URL** below
2. Go to **GCP Console** → **Monitoring** → **Notification channels**
3. Click **Add new** → **Webhook** → paste the URL
4. Attach the notification channel to your alert policies
5. Alerts will be delivered to ${getBrandTitle()} in real-time`;

const STEPS = ['Service Account', 'Projects', 'Billing'];

const PROJECT_TAB_OPTIONS = {
  tabOptions: [
    { value: 0, text: 'Auto-Discover' },
    { value: 1, text: 'Manual Entry' },
  ],
};

const AddGcpAccountModal = ({ open, onClose, onAccountCreated }) => {
  // Step 1: Service Account
  const [accountNameValue, setAccountNameValue] = useState('');
  const [accountEnvValue, setAccountEnvValue] = useState(DEFAULT_ACCOUNT_ENV);
  const [serviceAccountKey, setServiceAccountKey] = useState('');
  const [serviceAccountData, setServiceAccountData] = useState(null);
  const [validationError, setValidationError] = useState({});
  const [isValidating, setIsValidating] = useState(false);
  const [validationResult, setValidationResult] = useState(null);

  // Step 2: Projects
  const [projectTab, setProjectTab] = useState(0);
  const [discoveredProjects, setDiscoveredProjects] = useState([]);
  const [selectedProjectIds, setSelectedProjectIds] = useState(new Set());
  const [isDiscovering, setIsDiscovering] = useState(false);
  const [discoveryError, setDiscoveryError] = useState('');
  const [manualProjectIds, setManualProjectIds] = useState('');
  const [projectSearchFilter, setProjectSearchFilter] = useState('');

  // Step 3: Billing
  const [billingProjectId, setBillingProjectId] = useState('');
  const [billingDatasetName, setBillingDatasetName] = useState('');
  const [billingTableName, setBillingTableName] = useState('');
  const [billingValidationResult, setBillingValidationResult] = useState(null);
  const [isValidatingBilling, setIsValidatingBilling] = useState(false);

  // Step 4: Real-Time Alerts (Webhook)
  const [webhookUrl, setWebhookUrl] = useState('');
  const [hasMonitoringPermission, setHasMonitoringPermission] = useState(false);
  const [isSettingUpWebhook, setIsSettingUpWebhook] = useState(false);
  const [webhookSetupResult, setWebhookSetupResult] = useState(null); // { succeeded: [...], failed: [...] }
  const [copied, setCopied] = useState({});

  // General
  const [step, setStep] = useState(0);
  const [isSubmitting, setIsSubmitting] = useState(false);
  const [onboardResults, setOnboardResults] = useState(null);
  // Projects created by the onboard, held while their first data sync runs.
  const [syncAccounts, setSyncAccounts] = useState([]);
  const firstSync = useCloudFirstSync(
    syncAccounts.map((a) => a.id),
    'GCP'
  );

  const isLoading = isSubmitting || isSettingUpWebhook || isDiscovering || isValidating || isValidatingBilling;

  const clearForm = () => {
    setAccountNameValue('');
    setAccountEnvValue(DEFAULT_ACCOUNT_ENV);
    setServiceAccountKey('');
    setServiceAccountData(null);
    setValidationError({});
    setIsValidating(false);
    setValidationResult(null);
    setProjectTab(0);
    setDiscoveredProjects([]);
    setSelectedProjectIds(new Set());
    setIsDiscovering(false);
    setDiscoveryError('');
    setManualProjectIds('');
    setProjectSearchFilter('');
    setBillingProjectId('');
    setBillingDatasetName('');
    setBillingTableName('');
    setBillingValidationResult(null);
    setIsValidatingBilling(false);
    setWebhookUrl('');
    setHasMonitoringPermission(false);
    setIsSettingUpWebhook(false);
    setWebhookSetupResult(null);
    setCopied({});
    setStep(0);
    setIsSubmitting(false);
    setOnboardResults(null);
    setSyncAccounts([]);
  };

  const handleCloseModal = (wasSuccessful = false) => {
    clearForm();
    onClose(wasSuccessful);
  };

  // Close on its own only when every project onboarded and synced cleanly; a
  // failed project is something the user still needs to read.
  useEffect(() => {
    if (firstSync.phase !== 'done') {
      return;
    }
    if (onboardResults?.accounts?.some((a) => a.status !== 'created')) {
      return;
    }
    snackbar.success('First data sync from GCP finished.');
    handleCloseModal(true);
    // handleCloseModal is stable enough for this one-shot close.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [firstSync.phase]);

  // The connect-gcp guided tour drives this modal to preview the Projects and
  // Billing steps without real data (see the Next buttons + banner below).
  // isActive is false outside any tour, so normal onboarding is unaffected.
  const { isActive, activeTourId } = useTour();
  const isTourDemo = isActive && activeTourId === 'connect-gcp';

  // Close the whole modal when the guide ends — whether it finished or was
  // closed part-way — since the user was following the tour, not filling the
  // form in for real. Fires only after the tour was actually active.
  const wasTourDemoRef = useRef(false);
  useEffect(() => {
    if (wasTourDemoRef.current && !isTourDemo && open) {
      handleCloseModal(false);
    }
    wasTourDemoRef.current = isTourDemo;
    // handleCloseModal is stable enough for this one-shot cleanup.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [isTourDemo, open]);

  // ──── Step 1 Handlers ────

  const handleServiceAccountKeyChange = (value) => {
    setServiceAccountKey(value);
    setValidationResult(null);

    if (!value.trim()) {
      setServiceAccountData(null);
      setValidationError((prev) => {
        const next = { ...prev };
        delete next.serviceAccountKey;
        return next;
      });
      return;
    }

    try {
      const parsed = JSON.parse(value);
      if (!parsed.type || parsed.type !== 'service_account') {
        setServiceAccountData(null);
        setValidationError({ ...validationError, serviceAccountKey: 'Invalid service account key. Must be a valid GCP service account JSON.' });
        return;
      }
      if (!parsed.project_id || !parsed.private_key || !parsed.client_email) {
        setServiceAccountData(null);
        setValidationError({
          ...validationError,
          serviceAccountKey: 'Service account key is missing required fields (project_id, private_key, client_email).',
        });
        return;
      }
      setServiceAccountData(parsed);
      setValidationError((prev) => {
        const next = { ...prev };
        delete next.serviceAccountKey;
        return next;
      });
    } catch {
      setServiceAccountData(null);
      setValidationError({ ...validationError, serviceAccountKey: 'Invalid JSON format. Please paste a valid service account key.' });
    }
  };

  const handleAccountNameChange = (value) => {
    if (!isK8sAccountNameValid(value)) {
      setValidationError({
        ...validationError,
        gcpAccountName:
          'Minimum 4 and Maximum 50 Characters. Name accepts alphanumeric, space, hyphen and underscore. Name should not start or end with space, hyphen or underscore',
      });
    } else {
      setValidationError((prev) => {
        const next = { ...prev };
        delete next.gcpAccountName;
        return next;
      });
    }
    setAccountNameValue(value);
  };

  const handleValidateCredentials = async () => {
    if (!serviceAccountData) {
      return;
    }
    setIsValidating(true);
    setValidationResult(null);
    try {
      const payload = {
        cloud_provider: 'GCP',
        credentials_json: serviceAccountKey,
        project_id: serviceAccountData?.project_id,
      };
      const result = await apiAccount.validateCloudCredentials(payload);
      setValidationResult(result);
    } catch {
      setValidationResult({ success: false, errorMessage: 'Failed to validate credentials. Please try again.' });
    } finally {
      setIsValidating(false);
    }
  };

  const canProceedStep1 = accountNameValue && serviceAccountData && !validationError.serviceAccountKey && !validationError.gcpAccountName;

  // ──── Step 2 Handlers ────

  const handleDiscoverProjects = async () => {
    setIsDiscovering(true);
    setDiscoveryError('');
    try {
      const projects = await apiAccount.listGcpProjects(serviceAccountKey);
      setDiscoveredProjects(projects || []);
      if (projects?.length > 0) {
        setSelectedProjectIds(new Set(projects.map((p) => p.project_id)));
      } else {
        setDiscoveryError('No accessible projects found. The service account may only have access to its own project.');
      }
    } catch (err) {
      setDiscoveryError(err?.message || 'Failed to discover projects. You can enter project IDs manually instead.');
    } finally {
      setIsDiscovering(false);
    }
  };

  const toggleProject = (projectId) => {
    setSelectedProjectIds((prev) => {
      const next = new Set(prev);
      if (next.has(projectId)) {
        next.delete(projectId);
      } else {
        next.add(projectId);
      }
      return next;
    });
  };

  const toggleAllProjects = () => {
    if (selectedProjectIds.size === filteredProjects.length) {
      setSelectedProjectIds(new Set());
    } else {
      setSelectedProjectIds(new Set(filteredProjects.map((p) => p.project_id)));
    }
  };

  const filteredProjects = useMemo(() => {
    if (!projectSearchFilter) {
      return discoveredProjects;
    }
    const filter = projectSearchFilter.toLowerCase();
    return discoveredProjects.filter((p) => p.project_id.toLowerCase().includes(filter) || p.name.toLowerCase().includes(filter));
  }, [discoveredProjects, projectSearchFilter]);

  const getSelectedProjectIdList = () => {
    if (projectTab === 0) {
      return [...selectedProjectIds];
    }
    return manualProjectIds
      .split(',')
      .map((id) => id.trim())
      .filter(Boolean);
  };

  const canProceedStep2 = getSelectedProjectIdList().length > 0;

  // Billing is optional, but the dataset and table only work as a pair: the
  // backend ignores one without the other.
  const billingIncomplete = !billingDatasetName.trim() !== !billingTableName.trim();

  // ──── Step 3 Handlers ────

  const handleValidateBilling = async () => {
    if (!billingDatasetName || !billingTableName) {
      return;
    }
    setIsValidatingBilling(true);
    setBillingValidationResult(null);
    try {
      const payload = {
        cloud_provider: 'GCP',
        credentials_json: serviceAccountKey,
        project_id: serviceAccountData?.project_id,
        billing_project_id: billingProjectId || undefined,
        billing_dataset_id: billingDatasetName,
        billing_table_id: billingTableName,
      };
      const result = await apiAccount.validateCloudCredentials(payload);
      const bqDetail = result?.permissionDetails?.find((d) => d.permission === 'BigQuery Billing Data');
      setBillingValidationResult(bqDetail || null);
    } catch {
      setBillingValidationResult({ hasAccess: false, errorDetail: 'Failed to validate billing access.' });
    } finally {
      setIsValidatingBilling(false);
    }
  };

  // ──── Submit (creates accounts + transitions to step 4) ────

  const handleBulkOnboard = async () => {
    const projectIds = getSelectedProjectIdList();
    if (projectIds.length === 0) {
      return;
    }

    setIsSubmitting(true);
    try {
      const payload = {
        account_name: accountNameValue,
        account_env: accountEnvValue,
        credentials_json: serviceAccountKey,
        project_ids: projectIds,
        billing_project_id: billingProjectId.trim(),
        billing_dataset_id: billingDatasetName.trim(),
        billing_table_id: billingTableName.trim(),
      };

      const response = await apiAccount.gcpBulkOnboard(payload);
      const errMsg = parseHttpResponseBodyMessage(response);
      if (errMsg) {
        snackbar.error(errMsg);
        return;
      }
      const result = response.data;
      setOnboardResults(result);

      const created = result?.accounts?.filter((a) => a.status === 'created') || [];
      const failed = result?.accounts?.filter((a) => a.status === 'error') || [];

      if (created.length > 0) {
        snackbar.success(`${created.length} GCP project(s) onboarded successfully.`);
      }
      if (failed.length > 0) {
        snackbar.error(`${failed.length} project(s) failed to onboard.`);
      }

      // Check if Cloud Monitoring permission is available from Step 1 validation
      const monitoringPerm = validationResult?.permissionDetails?.find((d) => d.permission === 'Cloud Monitoring (Alerts Webhook)');
      setHasMonitoringPermission(monitoringPerm?.hasAccess === true);

      // Auto-create the webhook integration config to get a real token
      const createdAccountIds = created.map((a) => a.account_id).filter(Boolean);
      if (createdAccountIds.length > 0) {
        try {
          // Name the integration by the (immutable) parent account ID rather
          // than the user-typed name. Keeps detection stable across account
          // renames; legacy rows still use the name pattern and are recovered
          // by orphan-recovery logic in CloudAccountTile.
          const integrationPayload = {
            integration_name: 'gcp_monitoring_webhook',
            integration_config_name: `GCP Monitoring - ${createdAccountIds[0]}`,
            account_ids: createdAccountIds,
            integration_config_values: [],
          };
          const integrationResp = await apiIntegrations.addIntegrations(integrationPayload);
          const respErrors = integrationResp?.data?.errors;
          if (respErrors?.length) {
            const msg = respErrors[0]?.message || 'Failed to create webhook integration config.';
            console.error('Failed to create webhook integration config:', msg);
            snackbar.error(`Real-time alerts setup failed: ${msg}. You can re-run setup from Manage Real-Time Alerts.`);
          } else {
            const integrationData = integrationResp?.data?.data?.integrations_create_config;
            const tokenConfig = integrationData?.configs?.find((c) => c.name === 'token');
            if (tokenConfig?.value) {
              const baseUrl = window.location.origin;
              setWebhookUrl(`${baseUrl}/api/webhooks/gcp-monitoring?token=${tokenConfig.value}`);
            } else {
              snackbar.error('Real-time alerts setup did not return a webhook token. You can re-run setup from Manage Real-Time Alerts.');
            }
          }
        } catch (integrationErr) {
          console.error('Failed to create webhook integration config:', integrationErr);
          snackbar.error(
            `Real-time alerts setup failed: ${integrationErr?.message || 'unknown error'}. You can re-run setup from Manage Real-Time Alerts.`
          );
        }
      }

      // The projects exist now: refresh the list and stay open for their first
      // sync. With nothing created there is nothing to wait on.
      const createdWithIds = created.filter((a) => a.account_id);
      if (createdWithIds.length === 0) {
        handleCloseModal(true);
        return;
      }
      onAccountCreated?.();
      setSyncAccounts(createdWithIds.map((a) => ({ id: a.account_id, name: a.project_id })));
    } catch (error) {
      snackbar.error('Failed to onboard GCP projects.');
      console.error('Failed to onboard GCP projects:', error);
    } finally {
      setIsSubmitting(false);
    }
  };

  const handleCopyToClipboard = (value, field) => {
    navigator.clipboard.writeText(value);
    setCopied((prev) => ({ ...prev, [field]: true }));
    snackbar.success('Copied to clipboard.');
    setTimeout(() => setCopied((prev) => ({ ...prev, [field]: false })), 3000);
  };

  // ──── Render ────

  // The projects exist; the form is done. Show only the first sync.
  if (syncAccounts.length > 0) {
    return (
      <Modal
        width='md'
        open={open}
        handleClose={() => handleCloseModal(true)}
        // While the first sync is pending, only the explicit close gets out.
        backdropClickClose={firstSync.phase !== 'waiting'}
        title='Add GCP Account'
        subtitle={getIntegrationDescription('GCP')}
      >
        <Typography sx={{ fontSize: ds.text.bodyLg, fontWeight: ds.weight.medium, color: ds.green[600], mt: ds.space[4] }}>
          {syncAccounts.length} GCP project(s) onboarded successfully.
        </Typography>
        {onboardResults?.accounts?.some((a) => a.status === 'error') && (
          <Box sx={{ mt: ds.space[2] }}>
            <Banner
              tone='warning'
              message={
                <>
                  {onboardResults.accounts
                    .filter((a) => a.status === 'error')
                    .map((a) => (
                      <Typography key={a.project_id} variant='caption' display='block'>
                        {a.project_id}: {a.error}
                      </Typography>
                    ))}
                </>
              }
            />
          </Box>
        )}
        <CloudFirstSyncStatus
          phase={firstSync.phase}
          issues={firstSync.issues}
          providerLabel='GCP'
          accountNames={Object.fromEntries(syncAccounts.map((a) => [a.id, a.name]))}
        />
        <Box sx={{ display: 'flex', justifyContent: 'flex-end', mt: ds.space[4], mb: ds.space[6], '& button': { minWidth: ds.space.mul(1, 35) } }}>
          <Button id='gcp-first-sync-close-btn' size='md' tone='primary' onClick={() => handleCloseModal(true)}>
            Close
          </Button>
        </Box>
      </Modal>
    );
  }

  return (
    <Modal
      width='md'
      open={open}
      handleClose={isLoading ? () => {} : () => handleCloseModal(step === 3)}
      title='Add GCP Account'
      subtitle={getIntegrationDescription('GCP')}
      loader={isLoading}
    >
      <Box sx={{ mb: ds.space[5], mt: ds.space[4] }}>
        <Stepper steps={STEPS.map((label) => ({ id: label, label }))} current={step} orientation='horizontal' />
      </Box>

      {isTourDemo && step > 0 && (
        <Banner
          tone='info'
          title='Guided tour preview'
          message='This is a demo of the Projects and Billing steps — no account is created and the data here isn’t real. Close this window when you’re done exploring.'
        />
      )}

      {/* ──── Step 1: Service Account ──── */}
      {step === 0 && (
        <>
          <CollapsableCard
            defaultOpen={false}
            elevation='flat'
            sx={{ mb: ds.space[2] }}
            header={
              <Box sx={{ display: 'flex', alignItems: 'center', gap: ds.space[1] }}>
                <HelpOutline sx={{ fontSize: 18, color: ds.gray[600] }} />
                <Typography sx={{ fontSize: ds.text.body, color: ds.gray[600], fontWeight: ds.weight.medium }}>
                  Setup Guide — How to create a GCP service account
                </Typography>
              </Box>
            }
          >
            <MarkDowns data={SETUP_GUIDE_CONTENT} sx={{ maxHeight: ds.space.mul(1, 75), overflowY: 'auto', padding: '0px', borderRadius: '0px' }} />
          </CollapsableCard>

          <Grid container>
            <Box sx={{ mt: ds.space[4], width: '100%' }}>
              <Input
                value={accountNameValue}
                size='sm'
                id='account-name'
                label='Display Name'
                required
                onChange={handleAccountNameChange}
                error={validationError.gcpAccountName || undefined}
              />
            </Box>
            <Box sx={{ mt: ds.space[4], width: '100%' }}>
              <AccountEnvToggle id='gcp-account-env' value={accountEnvValue} onChange={setAccountEnvValue} disabled={isSubmitting} />
            </Box>
            <Box sx={{ mt: ds.space[4], width: '100%' }}>
              <Input
                value={serviceAccountKey}
                size='sm'
                id='service-account-key'
                label='Service Account Key (JSON)'
                required
                type='textarea'
                rows={8}
                onChange={handleServiceAccountKeyChange}
                error={validationError.serviceAccountKey || undefined}
                placeholder='Paste the entire service account JSON key here'
              />
            </Box>
          </Grid>

          <ValidationResultBanner result={validationResult} />

          <Box
            sx={{
              display: 'flex',
              justifyContent: 'flex-end',
              gap: ds.space[4],
              mt: ds.space[2],
              mb: ds.space[6],
              '& button': { minWidth: ds.space.mul(1, 35) },
            }}
          >
            <Button id='cancel-btn' size='md' tone='secondary' onClick={() => handleCloseModal(false)}>
              Cancel
            </Button>
            <Button
              id='check-permissions-btn'
              size='md'
              tone='secondary'
              disabled={!serviceAccountData || isValidating}
              loading={isValidating}
              onClick={handleValidateCredentials}
            >
              Check Permissions
            </Button>
            <Button size='md' tone='primary' id='next-step1' disabled={!isTourDemo && !canProceedStep1} onClick={() => setStep(1)}>
              Next
            </Button>
          </Box>
        </>
      )}

      {/* ──── Step 2: Projects ──── */}
      {step === 1 && (
        <>
          <Typography sx={{ fontSize: ds.text.bodyLg, color: ds.brand[500], mb: ds.space[4] }}>
            Select which GCP projects to monitor. You can auto-discover accessible projects or enter project IDs manually.
          </Typography>

          <Tabs
            value={projectTab}
            onChange={setProjectTab}
            behavior='filter'
            variant='secondary'
            ariaLabel='Project selection method'
            options={PROJECT_TAB_OPTIONS}
          />

          {projectTab === 0 && (
            <>
              <Box sx={{ display: 'flex', gap: ds.space[2], mb: ds.space[4], alignItems: 'center' }}>
                <Button
                  id='discover-projects-btn'
                  size='md'
                  tone='primary'
                  loading={isDiscovering}
                  disabled={isDiscovering}
                  onClick={handleDiscoverProjects}
                >
                  Discover Projects
                </Button>
                {discoveredProjects.length > 0 && (
                  <Typography sx={{ fontSize: ds.text.body, color: ds.gray[600] }}>{discoveredProjects.length} project(s) found</Typography>
                )}
              </Box>

              {discoveryError && (
                <Box sx={{ mb: ds.space[4] }}>
                  <Banner tone='warning' message={discoveryError} />
                </Box>
              )}

              {discoveredProjects.length > 0 && (
                <>
                  <Box sx={{ mb: ds.space[2] }}>
                    <Input
                      size='sm'
                      placeholder='Search projects...'
                      value={projectSearchFilter}
                      onChange={setProjectSearchFilter}
                      leadingIcon={<Search sx={{ fontSize: 18, color: ds.gray[400] }} />}
                    />
                  </Box>
                  <Box sx={{ display: 'flex', alignItems: 'center', gap: ds.space[2], mb: ds.space[1] }}>
                    <Checkbox
                      size='sm'
                      aria-label='Select all projects'
                      checked={selectedProjectIds.size === filteredProjects.length && filteredProjects.length > 0}
                      indeterminate={selectedProjectIds.size > 0 && selectedProjectIds.size < filteredProjects.length}
                      onChange={toggleAllProjects}
                    />
                    <Typography sx={{ fontSize: ds.text.body, fontWeight: ds.weight.medium }}>
                      Select All ({selectedProjectIds.size}/{filteredProjects.length})
                    </Typography>
                  </Box>
                  <Box sx={{ maxHeight: ds.space.mul(1, 62), overflowY: 'auto', border: `1px solid ${ds.brand[150]}`, borderRadius: ds.radius.md }}>
                    {filteredProjects.map((project) => (
                      <Box
                        key={project.project_id}
                        sx={{
                          display: 'flex',
                          alignItems: 'center',
                          px: ds.space[2],
                          py: ds.space[1],
                          borderBottom: `1px solid ${ds.background[300]}`,
                          '&:hover': { bgcolor: ds.background[200] },
                          cursor: 'pointer',
                        }}
                        onClick={() => toggleProject(project.project_id)}
                      >
                        <Box component='span' onClick={(e) => e.stopPropagation()}>
                          <Checkbox
                            size='sm'
                            aria-label={`Select ${project.project_id}`}
                            checked={selectedProjectIds.has(project.project_id)}
                            onChange={() => toggleProject(project.project_id)}
                          />
                        </Box>
                        <Box sx={{ ml: ds.space[1] }}>
                          <Typography sx={{ fontSize: ds.text.body, fontWeight: ds.weight.medium }}>{project.project_id}</Typography>
                          {project.name && project.name !== project.project_id && (
                            <Typography sx={{ fontSize: ds.text.small, color: ds.gray[600] }}>{project.name}</Typography>
                          )}
                        </Box>
                      </Box>
                    ))}
                  </Box>
                </>
              )}
            </>
          )}

          {projectTab === 1 && (
            <>
              <Box sx={{ mt: ds.space[4], width: '100%' }}>
                <Input
                  value={manualProjectIds}
                  size='sm'
                  id='manual-project-ids'
                  label='Project IDs (comma-separated)'
                  type='textarea'
                  rows={4}
                  onChange={setManualProjectIds}
                  placeholder='e.g., my-project-1, my-project-2, my-project-3'
                  help='Enter one or more GCP project IDs separated by commas.'
                />
              </Box>
              {manualProjectIds && (
                <Box sx={{ display: 'flex', flexWrap: 'wrap', gap: ds.space[1], mt: ds.space[2] }}>
                  {manualProjectIds
                    .split(',')
                    .map((id) => id.trim())
                    .filter(Boolean)
                    .map((id) => (
                      <Chip key={id} size='sm' tone='neutral'>
                        {id}
                      </Chip>
                    ))}
                </Box>
              )}
            </>
          )}

          <Box
            sx={{
              display: 'flex',
              justifyContent: 'flex-end',
              gap: ds.space[4],
              mt: ds.space[4],
              mb: ds.space[6],
              '& button': { minWidth: ds.space.mul(1, 35) },
            }}
          >
            <Button id='back-step2' size='md' tone='secondary' onClick={() => setStep(0)}>
              Back
            </Button>
            <Button size='md' tone='primary' id='next-step2' disabled={!isTourDemo && !canProceedStep2} onClick={() => setStep(2)}>
              Next
            </Button>
          </Box>
        </>
      )}

      {/* ──── Step 3: Billing ──── */}
      {step === 2 && (
        <>
          <Box sx={{ mb: ds.space[4] }}>
            <Banner
              tone='info'
              message={
                <>
                  Billing is optional. Leave the dataset and table empty to connect without cost data, and add them later from Edit Billing Config.
                  Billing data is typically exported to a central BigQuery table, which may be in a different project than your resource projects.
                  Configure this in GCP Console under Billing &rarr; Billing export.
                </>
              }
            />
          </Box>

          <Grid container>
            <Box sx={{ mt: ds.space[4], width: '100%' }}>
              <Input
                value={billingProjectId}
                size='sm'
                id='billing-project-id'
                label='Billing Project ID'
                onChange={(value) => {
                  setBillingProjectId(value);
                  setBillingValidationResult(null);
                }}
                placeholder='e.g., my-billing-project (leave empty to use service account project)'
                help='The GCP project containing the BigQuery billing export. Leave empty if same as service account project.'
              />
            </Box>
            <Box sx={{ mt: ds.space[4], width: '100%' }}>
              <Input
                value={billingDatasetName}
                size='sm'
                id='billing-dataset-name'
                label='BigQuery Dataset Name (optional)'
                onChange={(value) => {
                  setBillingDatasetName(value);
                  setBillingValidationResult(null);
                }}
                placeholder='e.g., billing_export'
              />
            </Box>
            <Box sx={{ mt: ds.space[4], width: '100%' }}>
              <Input
                value={billingTableName}
                size='sm'
                id='billing-table-name'
                label='BigQuery Table Name (optional)'
                onChange={(value) => {
                  setBillingTableName(value);
                  setBillingValidationResult(null);
                }}
                placeholder='e.g., gcp_billing_export_v1_XXXXX'
              />
            </Box>
          </Grid>

          {billingValidationResult && (
            <Box sx={{ mt: ds.space[2], mb: ds.space[2] }}>
              <Banner
                tone={billingValidationResult.hasAccess ? 'success' : 'warning'}
                message={
                  billingValidationResult.hasAccess
                    ? 'BigQuery billing table accessible.'
                    : `${
                        billingValidationResult.errorDetail || 'Unable to access BigQuery billing data.'
                      } You can still save: the projects connect without cost data until access is granted.`
                }
              />
            </Box>
          )}

          <Box
            sx={{
              display: 'flex',
              justifyContent: 'flex-end',
              gap: ds.space[4],
              mt: ds.space[4],
              mb: ds.space[6],
              '& button': { minWidth: ds.space.mul(1, 35) },
            }}
          >
            <Button id='back-step3' size='md' tone='secondary' onClick={() => setStep(1)}>
              Back
            </Button>
            <Button
              id='validate-billing-btn'
              size='md'
              tone='secondary'
              disabled={!billingDatasetName || !billingTableName || isValidatingBilling}
              loading={isValidatingBilling}
              onClick={handleValidateBilling}
            >
              Validate Billing
            </Button>
            <Button
              size='md'
              tone='primary'
              id='save-and-continue-btn'
              disabled={isSubmitting || billingIncomplete}
              loading={isSubmitting}
              onClick={handleBulkOnboard}
            >
              Save &amp; Continue
            </Button>
          </Box>
        </>
      )}

      {/* ──── Step 4: Real-Time Alerts ──── */}
      {step === 3 && (
        <>
          <Box
            sx={{
              display: 'flex',
              alignItems: 'center',
              gap: ds.space[3],
              mb: ds.space[2],
              px: ds.space[4],
              py: ds.space[3],
              backgroundColor: ds.green[100],
              borderRadius: ds.radius.lg,
              border: `1px solid ${ds.green[200]}`,
            }}
          >
            <CheckCircleOutline sx={{ color: ds.green[500], fontSize: 22 }} />
            <Typography sx={{ fontSize: ds.text.bodyLg, fontWeight: ds.weight.medium, color: ds.green[600] }}>
              {onboardResults?.accounts?.filter((a) => a.status === 'created').length || 0} GCP project(s) onboarded successfully.
            </Typography>
          </Box>

          {onboardResults?.accounts?.some((a) => a.status === 'error') && (
            <Box sx={{ mt: ds.space[2], mb: ds.space[2] }}>
              <Banner
                tone='warning'
                message={
                  <>
                    <Typography variant='body2' sx={{ fontWeight: ds.weight.medium, mb: ds.space[1] }}>
                      Some projects failed:
                    </Typography>
                    {onboardResults.accounts
                      .filter((a) => a.status === 'error')
                      .map((a) => (
                        <Typography key={a.project_id} variant='caption' display='block'>
                          {a.project_id}: {a.error}
                        </Typography>
                      ))}
                  </>
                }
              />
            </Box>
          )}

          {webhookSetupResult?.succeeded?.length > 0 && webhookSetupResult?.failed?.length === 0 && (
            <Box sx={{ mt: ds.space[2], mb: ds.space[4] }}>
              <Banner
                tone='success'
                message={
                  <>Real-time alerts enabled for {webhookSetupResult.succeeded.length} project(s). Webhook notification channels have been created.</>
                }
              />
            </Box>
          )}

          {webhookSetupResult?.failed?.length > 0 && (
            <Box sx={{ mt: ds.space[2], mb: ds.space[4] }}>
              <Banner
                tone='warning'
                message={
                  <>
                    {webhookSetupResult?.succeeded?.length > 0 ? `Alerts enabled for ${webhookSetupResult.succeeded.length} project(s). ` : ''}
                    Failed for {webhookSetupResult.failed.length}: {webhookSetupResult.failed.join(', ')}. You can set them up manually below or
                    enable later from the account menu.
                  </>
                }
              />
            </Box>
          )}

          {!webhookSetupResult && (
            <>
              {hasMonitoringPermission && (
                <Box sx={{ mt: ds.space[4], mb: ds.space[4] }}>
                  <Typography sx={{ fontSize: ds.text.bodyLg, fontWeight: ds.weight.medium, mb: ds.space[2] }}>Auto-Setup (Recommended)</Typography>
                  <Typography sx={{ fontSize: ds.text.body, color: ds.gray[600], mb: ds.space[3] }}>
                    Your service account has the required Cloud Monitoring permissions. Click below to automatically create a webhook notification
                    channel and attach it to all alert policies.
                  </Typography>
                  <Button
                    id='auto-setup-webhook-btn'
                    size='md'
                    tone='primary'
                    loading={isSettingUpWebhook}
                    disabled={isSettingUpWebhook || !webhookUrl}
                    onClick={async () => {
                      const created = onboardResults?.accounts?.filter((a) => a.status === 'created') || [];
                      if (created.length === 0) {
                        return;
                      }
                      setIsSettingUpWebhook(true);
                      const succeeded = [];
                      const failed = [];
                      for (const account of created) {
                        try {
                          await apiAccount.setupGcpMonitoringWebhook(account.account_id, webhookUrl);
                          succeeded.push(account.project_id);
                        } catch (err) {
                          failed.push(account.project_id);
                          console.error('Webhook setup failed', { projectId: account.project_id, err });
                        }
                      }
                      setWebhookSetupResult({ succeeded, failed });
                      if (succeeded.length > 0 && failed.length === 0) {
                        snackbar.success(`Real-time alerts enabled for all ${succeeded.length} project(s).`);
                      } else if (succeeded.length > 0) {
                        snackbar.warning(`Alerts enabled for ${succeeded.length} project(s), failed for ${failed.length}.`);
                      } else {
                        snackbar.error('Failed to enable alerts for all projects. You can configure them manually below.');
                      }
                      setIsSettingUpWebhook(false);
                    }}
                  >
                    Enable Real-Time Alerts
                  </Button>
                </Box>
              )}

              {!webhookUrl && (
                <Box sx={{ mt: ds.space[2], mb: ds.space[4] }}>
                  <Banner
                    tone='info'
                    message={
                      <>
                        Real-time alerts are not configured. Your account will use polling mode to detect alert changes. You can enable real-time
                        alerts later from the account settings.
                      </>
                    }
                  />
                </Box>
              )}
            </>
          )}

          {webhookUrl && (!webhookSetupResult || webhookSetupResult?.failed?.length > 0) && (
            <Box sx={{ mt: ds.space[2] }}>
              {webhookSetupResult?.failed?.length > 0 && (
                <Typography sx={{ fontSize: ds.text.bodyLg, fontWeight: ds.weight.medium, mb: ds.space[2] }}>
                  Manual Setup for Failed Projects
                </Typography>
              )}
              {!webhookSetupResult && hasMonitoringPermission && (
                <Typography
                  sx={{
                    fontSize: ds.text.bodyLg,
                    fontWeight: ds.weight.medium,
                    mb: ds.space[2],
                    pt: ds.space[2],
                    borderTop: `1px solid ${ds.brand[150]}`,
                  }}
                >
                  Manual Setup
                </Typography>
              )}
              <MarkDowns data={webhookManualInstructions()} sx={{ width: 'auto' }} />

              <Grid container mt={ds.space[2]} mb={ds.space[4]} spacing={ds.space[4]}>
                <Grid item xs={12}>
                  <Box sx={{ display: 'flex', alignItems: 'flex-start', gap: ds.space[2] }}>
                    <Box sx={{ flex: 1 }}>
                      <Input
                        value={webhookUrl}
                        size='sm'
                        id='webhook-url'
                        label='Webhook URL'
                        readOnly
                        onChange={() => {}}
                        help={copied.webhookUrl ? 'Copied!' : 'Copy this URL and create a webhook notification channel in GCP Console.'}
                      />
                    </Box>
                    <Box sx={{ mt: ds.space[5] }}>
                      <Button
                        tone='ghost'
                        composition='icon-only'
                        aria-label='copy webhook url'
                        onClick={() => handleCopyToClipboard(webhookUrl, 'webhookUrl')}
                        icon={<ContentCopy fontSize='small' />}
                      />
                    </Box>
                  </Box>
                </Grid>
              </Grid>
            </Box>
          )}

          <Box
            sx={{
              display: 'flex',
              justifyContent: 'flex-end',
              gap: ds.space[4],
              mt: ds.space[2],
              mb: ds.space[6],
              '& button': { minWidth: ds.space.mul(1, 35) },
            }}
          >
            <Button id='close-webhook-btn' size='md' tone='primary' onClick={() => handleCloseModal(true)}>
              {webhookSetupResult?.succeeded?.length > 0 ? 'Close' : 'Skip for now'}
            </Button>
          </Box>
        </>
      )}
    </Modal>
  );
};

export default AddGcpAccountModal;
