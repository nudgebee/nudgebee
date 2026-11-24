import { Grid, CircularProgress, Typography, RadioGroup, FormControlLabel, Radio, Box, IconButton } from '@mui/material';
import { Banner } from '@ui/Banner';
import { HelpOutline, InfoOutlined } from '@mui/icons-material';
import Tooltip from '@ui/Tooltip';
import { CollapsableCard } from '@ui/CollapsableCard';
import { getBrandTitle } from '@hooks/useTenantBranding';
import Tabs from '@shared/navigation/Tabs';
import { ds } from 'src/utils/colors';
import { Switch } from '@ui/Switch';
import { useState, useRef, useCallback, useEffect } from 'react';
import apiAccount from '@api1/account';
import { Modal } from '@shared/modal';
import { Input } from '@ui/Input';
import { isK8sAccountNameValid, parseAwsRegions } from 'src/utils/common';
import apiKubernetes1 from '@api1/kubernetes1';
import { Button } from '@ui/Button';
import { snackbar } from '@shared/snackbarService';
import MarkDowns from '@shared/viewers/MarkDowns';
import ValidationResultBanner from '@components/accounts/ValidationResultBanner';
import { ACCOUNT_ENV_PROD, ACCOUNT_ENV_NON_PROD, DEFAULT_ACCOUNT_ENV, accountEnvTooltip } from '@shared/forms/AccountEnvToggle';
import { getIntegrationDescription } from '@lib/integrationDescriptions';
import { CloudFirstSyncStatus, useCloudFirstSync } from '@components/integrations/CloudFirstSync';

const CF_INSTRUCTIONS = `### Step 1. Give Account Name
  ### Step 2. Click on Connect via AWS Console
     - It will get redirected to Cloud Formation link.
     - All the values are pre-filled. **DO NOT** change any value in the field.
     - Create the stack.
  ### Step 3. Wait for auto-detection
     - Once the CloudFormation stack is created, the account will be detected automatically.
     - No need to copy any values.`;

const roleInstructions = () => `### IAM Role ARN
  Use this flow if you already have a cross-account IAM role that ${getBrandTitle()} can assume.
  The role must allow \`sts:AssumeRole\`, \`cur:DescribeReportDefinitions\`, and \`s3:GetBucketLocation\` / \`s3:ListBucket\` on the CUR bucket.
  Click **Validate** before connecting — we will probe STS, Cost & Usage Report discovery, and CUR S3 access upfront.
  Only the STS check is required: without a usable CUR the account still connects, but cost data stays empty until you attach one via **Edit Billing Config**.`;

const KEYS_INSTRUCTIONS = `### Access Keys
  Use this flow when you cannot grant a cross-account role (segregated billing accounts, dev/test, etc.).
  Create an IAM user with the same CUR + read-only permissions as the CloudFormation template, then paste the **Access Key ID** and **Secret Access Key** below.
  Click **Validate** before connecting — we will probe STS, Cost & Usage Report discovery, and CUR S3 access upfront.
  Only the STS check is required: without a usable CUR the account still connects, but cost data stays empty until you attach one via **Edit Billing Config**.`;

const POLL_INTERVAL_MS = 7000;
// #41117: the backend only ever reports pending/completed for a CloudFormation
// stack — a failed, rolled-back or never-run stack just leaves the dialog
// polling forever with no error. Absent a real failure signal from the
// backend, stop auto-polling after a time limit and say so, rather than
// holding the user indefinitely — the same tradeoff CloudFirstSync already
// makes for the first-sync wait.
const CF_TIMEOUT_MS = 5 * 60 * 1000;
const ROLE_ARN_REGEX = /^arn:aws:iam::\d{12}:role\/.+$/;
const AWS_ACCESS_KEY_REGEX = /^[A-Z0-9]{16,128}$/;

const TAB_CLOUDFORMATION = 0;
const TAB_ROLE_ARN = 1;
const TAB_ACCESS_KEYS = 2;

const OPTION_ROW_SX = {
  display: 'flex',
  alignItems: 'center',
  justifyContent: 'space-between',
  gap: ds.space[4],
  px: ds.space[4],
  py: ds.space[3],
  '&:not(:first-of-type)': { borderTop: `1px solid ${ds.gray[200]}` },
};

const OPTION_DESC_SX = {
  fontSize: ds.text.small,
  color: ds.gray[500],
  lineHeight: 1.45,
  maxWidth: '46ch',
};

const AddAwsAccountModal = ({ open, onClose, onAccountCreated }) => {
  const [activeTab, setActiveTab] = useState(TAB_CLOUDFORMATION);
  const [accountNameValue, setAccountNameValue] = useState('');
  const [accountEnvValue, setAccountEnvValue] = useState(DEFAULT_ACCOUNT_ENV);
  const [validationError, setValidationError] = useState({});
  const [isFetchingCloudFormationUrl, setIsFetchingCloudFormationUrl] = useState(false);
  const [externalId, setExternalId] = useState('');
  const [isPolling, setIsPolling] = useState(false);
  const [cfTimedOut, setCfTimedOut] = useState(false);
  const pollStartRef = useRef(null);
  const [accessMode, setAccessMode] = useState('readwrite');
  const [ssmAccess, setSsmAccess] = useState(false);
  const [costReport, setCostReport] = useState(true);
  const [showManualInput, setShowManualInput] = useState(false);
  const [roleArn, setRoleArn] = useState('');
  const [externalIdInput, setExternalIdInput] = useState('');
  const [accessKeyId, setAccessKeyId] = useState('');
  const [secretAccessKey, setSecretAccessKey] = useState('');
  const [regionsInput, setRegionsInput] = useState('');
  const [isValidating, setIsValidating] = useState(false);
  const [validationResult, setValidationResult] = useState(null);
  const [isSubmitting, setIsSubmitting] = useState(false);
  // The account just created, held while its first data sync runs.
  const [syncAccount, setSyncAccount] = useState(null);
  const pollingRef = useRef(null);
  const syncAccountIds = syncAccount ? [syncAccount.id] : [];
  const firstSync = useCloudFirstSync(syncAccountIds, 'AWS');

  const stopPolling = useCallback(() => {
    if (pollingRef.current) {
      clearInterval(pollingRef.current);
      pollingRef.current = null;
    }
    setIsPolling(false);
  }, []);

  const resetForm = useCallback(() => {
    setAccountNameValue('');
    setAccountEnvValue(DEFAULT_ACCOUNT_ENV);
    setExternalId('');
    setValidationError({});
    setIsFetchingCloudFormationUrl(false);
    setAccessMode('readwrite');
    setSsmAccess(false);
    setCostReport(true);
    setShowManualInput(false);
    setRoleArn('');
    setExternalIdInput('');
    setAccessKeyId('');
    setSecretAccessKey('');
    setRegionsInput('');
    setIsSubmitting(false);
    setIsValidating(false);
    setValidationResult(null);
    setActiveTab(TAB_CLOUDFORMATION);
    setSyncAccount(null);
    setCfTimedOut(false);
    stopPolling();
  }, [stopPolling]);

  useEffect(() => {
    return () => {
      stopPolling();
    };
  }, [stopPolling]);

  // Invalidate prior validation result when inputs change. Prevents users
  // from changing credentials after a successful validate and slipping the
  // submit through unverified.
  useEffect(() => {
    setValidationResult(null);
  }, [activeTab, roleArn, externalIdInput, accessKeyId, secretAccessKey, regionsInput]);

  const handleCloseModal = (wasSuccessful = false) => {
    resetForm();
    onClose(wasSuccessful);
  };

  // The account exists from here on, so the list refreshes now rather than on
  // close; the modal stays open to show the first sync. Without an id there is
  // nothing to wait on, so close as before.
  const startFirstSyncWait = (accountId, accountName) => {
    if (!accountId) {
      handleCloseModal(true);
      return;
    }
    onAccountCreated?.();
    setSyncAccount({ id: accountId, name: accountName });
  };

  useEffect(() => {
    if (firstSync.phase !== 'done') {
      return;
    }
    snackbar.success(`First data sync from AWS account "${syncAccount?.name}" finished.`);
    handleCloseModal(true);
    // handleCloseModal is stable enough for this one-shot close.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [firstSync.phase]);

  const startPolling = (reqId) => {
    setIsPolling(true);
    setCfTimedOut(false);
    pollStartRef.current = Date.now();
    pollingRef.current = setInterval(async () => {
      try {
        const res = await apiAccount.awsOnboardStatus(reqId);
        const statusData = res?.data?.accounts_check_aws_onboarding;
        if (statusData && statusData.status === 'completed') {
          stopPolling();
          if (statusData.is_reconnected) {
            snackbar.success(`Existing AWS Account "${statusData.account_name}" reconnected successfully.`);
          } else {
            snackbar.success(`AWS Account "${statusData.account_name}" connected successfully.`);
          }
          startFirstSyncWait(statusData.account_id, statusData.account_name);
          return;
        }
        // #41117: the backend never reports a failure for this stack — a
        // failed, rolled-back or never-run one looks identical to a slow
        // one. With no failure signal to react to, give up waiting after a
        // time limit instead of holding the dialog open forever.
        if (Date.now() - pollStartRef.current >= CF_TIMEOUT_MS) {
          stopPolling();
          setCfTimedOut(true);
        }
      } catch {
        // Keep polling on transient errors
      }
    }, POLL_INTERVAL_MS);
  };

  const handleNavToAwsConsole = () => {
    setIsFetchingCloudFormationUrl(true);
    apiKubernetes1
      .getAWSCloudFormationURL({
        account_name: accountNameValue,
        account_type: 'cloud',
        cloud_provider: 'AWS',
        account_env: accountEnvValue,
        account_access: accessMode === 'readonly' ? 'readonly' : undefined,
        ssm_access: ssmAccess || undefined,
        skip_cost_report: costReport ? undefined : true,
      })
      .then((res) => {
        const cloudFormation = res?.data?.data?.aws_cloud_formation || {};
        if (cloudFormation?.url) {
          setExternalId(cloudFormation.external_id);
          window.open(cloudFormation.url, '_blank');
          if (cloudFormation.auto_detection_enabled) {
            startPolling(cloudFormation.external_id);
          } else {
            setShowManualInput(true);
          }
        } else {
          const error = res?.data?.message || res?.data?.errors?.[0]?.message || 'Failed to get Cloud Formation URL';
          snackbar.error(error);
        }
      })
      .catch((err) => {
        const errorMsg = err?.response?.data?.message || err?.response?.data?.errors?.[0]?.message || 'Failed to get Cloud Formation URL';
        snackbar.error(errorMsg);
      })
      .finally(() => {
        setIsFetchingCloudFormationUrl(false);
      });
  };

  // CreateAccount returns a non-fatal `warning` when the account was created
  // but something degraded — today, an AWS account with no usable CUR. Nothing
  // surfaced this field before, so the equivalent Azure cost-management warning
  // was silently dropped too.
  const notifyCreateResult = (res, accountName) => {
    const warning = res?.data?.data?.accounts_create?.warning;
    if (warning) {
      snackbar.warning(warning);
      return;
    }
    snackbar.success(`AWS Account "${accountName}" connected successfully.`);
  };

  const handleValidate = async () => {
    if (activeTab === TAB_ROLE_ARN) {
      if (!ROLE_ARN_REGEX.test(roleArn)) {
        snackbar.error('Please enter a valid IAM Role ARN (e.g. arn:aws:iam::123456789012:role/RoleName)');
        return;
      }
    } else if (activeTab === TAB_ACCESS_KEYS) {
      if (!AWS_ACCESS_KEY_REGEX.test(accessKeyId)) {
        snackbar.error('Please enter a valid AWS Access Key ID (16+ chars, uppercase / digits)');
        return;
      }
      if (!secretAccessKey || secretAccessKey.length < 20) {
        snackbar.error('Please enter the AWS Secret Access Key');
        return;
      }
    }

    setIsValidating(true);
    setValidationResult(null);
    try {
      const payload = { cloud_provider: 'AWS' };
      if (activeTab === TAB_ROLE_ARN) {
        payload.assume_role = roleArn;
        if (externalIdInput) {
          payload.external_id = externalIdInput;
        }
      } else if (activeTab === TAB_ACCESS_KEYS) {
        payload.access_key = accessKeyId;
        payload.access_secret = secretAccessKey;
      }
      // Validation must bootstrap inside the allowlist: a role scoped with an
      // aws:RequestedRegion condition denies every call made outside it, so
      // validating from the us-east-1 default would fail on a working role.
      const regions = parseAwsRegions(regionsInput);
      if (regions.length > 0) {
        payload.region = regions[0];
      }
      const result = await apiAccount.validateCloudCredentials(payload);
      setValidationResult(result || { success: false, errorMessage: 'Validation returned no result.' });
    } catch (err) {
      setValidationResult({
        success: false,
        errorMessage: err?.message || 'Failed to validate credentials. Please try again.',
      });
    } finally {
      setIsValidating(false);
    }
  };

  const handleConnect = () => {
    if (!validationResult?.success) {
      snackbar.error('Please validate credentials before connecting.');
      return;
    }
    setIsSubmitting(true);
    stopPolling();

    const payload = {
      account_name: accountNameValue,
      cloud_provider: 'AWS',
      account_type: 'cloud',
      account_env: accountEnvValue,
      account_access: accessMode === 'readonly' ? 'readonly' : undefined,
    };
    if (activeTab === TAB_ROLE_ARN) {
      payload.assume_role = roleArn;
      if (externalIdInput) {
        payload.external_id = externalIdInput;
      }
    } else if (activeTab === TAB_ACCESS_KEYS) {
      payload.access_key = accessKeyId;
      payload.access_secret = secretAccessKey;
    }
    const regions = parseAwsRegions(regionsInput);
    if (regions.length > 0) {
      payload.regions = regions;
    }

    apiAccount
      .createAccount(payload)
      .then((res) => {
        if (res?.data?.status === 'SUCCESS') {
          notifyCreateResult(res, accountNameValue);
          startFirstSyncWait(res?.data?.data?.accounts_create?.id, accountNameValue);
        } else {
          snackbar.error(res?.data?.message || 'Failed to connect account');
        }
      })
      .catch((err) => {
        snackbar.error(err?.message || 'Failed to connect account. Please verify the credentials and try again.');
      })
      .finally(() => {
        setIsSubmitting(false);
      });
  };

  const handleManualCfSubmit = () => {
    if (!roleArn || !ROLE_ARN_REGEX.test(roleArn)) {
      snackbar.error('Please enter a valid IAM Role ARN (e.g. arn:aws:iam::123456789012:role/RoleName)');
      return;
    }
    setIsSubmitting(true);
    stopPolling();
    apiAccount
      .createAccount({
        account_name: accountNameValue,
        cloud_provider: 'AWS',
        account_type: 'cloud',
        account_env: accountEnvValue,
        assume_role: roleArn,
        account_access: accessMode === 'readonly' ? 'readonly' : undefined,
      })
      .then((res) => {
        if (res?.data?.status === 'SUCCESS') {
          notifyCreateResult(res, accountNameValue);
          startFirstSyncWait(res?.data?.data?.accounts_create?.id, accountNameValue);
        } else {
          snackbar.error(res?.data?.message || 'Failed to connect account');
        }
      })
      .catch(() => {
        snackbar.error('Failed to connect account. Please verify the Role ARN and try again.');
      })
      .finally(() => {
        setIsSubmitting(false);
      });
  };

  const handleAWSAccountNameChange = (value) => {
    if (!isK8sAccountNameValid(value)) {
      setValidationError((prevState) => ({
        ...prevState,
        awsAccountName:
          'Minimum 4 and Maximum 50 Characters. Name accepts alphanumeric, space, hyphen and underscore. Name should not start or end with space, hyphen or underscore',
      }));
    } else {
      setValidationError((prevState) => {
        const newState = { ...prevState };
        delete newState.awsAccountName;
        return newState;
      });
    }
    setAccountNameValue(value);
  };

  const tabLocked = !!externalId || isSubmitting;
  const accountNameOk = accountNameValue && !validationError.awsAccountName;

  const getInstructionsData = () => {
    if (activeTab === TAB_CLOUDFORMATION) {
      return CF_INSTRUCTIONS;
    }
    if (activeTab === TAB_ROLE_ARN) {
      return roleInstructions();
    }
    return KEYS_INSTRUCTIONS;
  };

  const renderCloudFormationTab = () => (
    <Grid container direction='column'>
      {(isPolling || cfTimedOut || showManualInput) && (
        <Grid container direction='column' mt={2} mb={2}>
          {isPolling && !cfTimedOut && (
            <Grid container alignItems='center' spacing={1} mb={1}>
              <Grid item>
                <CircularProgress size={20} />
              </Grid>
              <Grid item>
                <Typography variant='body2' color='text.secondary'>
                  Waiting for CloudFormation stack to complete... The account will be detected automatically.
                </Typography>
              </Grid>
            </Grid>
          )}

          {cfTimedOut && !showManualInput && (
            <Grid item sx={{ mb: ds.space[2] }}>
              <Banner
                tone='warning'
                message="Still waiting after 5 minutes. The stack may have failed, rolled back, or never run — check its status in the AWS CloudFormation console, or connect manually below using the Role ARN from the stack's outputs. If it failed on CostandUsageReport with AccessDenied, this account can't create a cost report: start again with Cost data turned off. You can also close this window; a stack that does complete will still connect automatically."
              />
            </Grid>
          )}

          {!showManualInput && (isPolling || cfTimedOut) && (
            <Grid item sx={{ mt: 1 }}>
              <Button tone='link' size='sm' onClick={() => setShowManualInput(true)}>
                {cfTimedOut ? 'Connect manually using Role ARN' : 'Having trouble? Connect manually using Role ARN'}
              </Button>
            </Grid>
          )}

          {showManualInput && (
            <Grid container direction='column' sx={{ mt: 1 }}>
              <Typography variant='subtitle2' sx={{ mb: 0.5 }}>
                Enter the IAM Role ARN from the CloudFormation stack outputs
              </Typography>
              <Input
                value={roleArn}
                size='sm'
                id='cf-role-arn'
                label='IAM Role ARN'
                placeholder='arn:aws:iam::123456789012:role/NudgebeeRole'
                onChange={setRoleArn}
                disabled={isSubmitting}
              />
              <Grid container justifyContent='flex-start' sx={{ mt: 1 }}>
                <Button
                  id='manual-connect-btn'
                  tone='primary'
                  loading={isSubmitting}
                  size='md'
                  disabled={!roleArn || isSubmitting}
                  onClick={handleManualCfSubmit}
                >
                  Connect
                </Button>
              </Grid>
            </Grid>
          )}
        </Grid>
      )}
    </Grid>
  );

  const renderRoleArnTab = () => (
    <Grid container direction='column' spacing={1}>
      <Grid item>
        <Input
          value={roleArn}
          size='sm'
          id='aws-role-arn'
          label='IAM Role ARN'
          placeholder='arn:aws:iam::123456789012:role/NudgebeeRole'
          onChange={setRoleArn}
          disabled={isValidating || isSubmitting}
          required
        />
      </Grid>
      <Grid item>
        <Input
          value={externalIdInput}
          size='sm'
          id='aws-external-id'
          label='External ID (optional)'
          placeholder='Required only if the trust policy specifies an external ID'
          onChange={setExternalIdInput}
          disabled={isValidating || isSubmitting}
        />
      </Grid>
    </Grid>
  );

  const renderAccessKeysTab = () => (
    <Grid container direction='column' spacing={1}>
      <Grid item>
        <Input
          value={accessKeyId}
          size='sm'
          id='aws-access-key-id'
          label='AWS Access Key ID'
          placeholder='AKIAIOSFODNN7EXAMPLE'
          onChange={(value) => setAccessKeyId(value.trim())}
          disabled={isValidating || isSubmitting}
          required
        />
      </Grid>
      <Grid item>
        <Input
          value={secretAccessKey}
          size='sm'
          id='aws-secret-access-key'
          label='AWS Secret Access Key'
          placeholder='wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY'
          type='password'
          onChange={setSecretAccessKey}
          disabled={isValidating || isSubmitting}
          required
        />
      </Grid>
      <Grid item>
        <Box sx={{ mt: 1 }}>
          <Banner
            tone='info'
            message={
              <>
                Access keys are stored encrypted at rest. Prefer the CloudFormation flow when possible — keys grant broader access and rotation is
                your responsibility.
              </>
            }
          />
        </Box>
      </Grid>
    </Grid>
  );

  const renderValidationResults = () => (
    <Grid container direction='column' sx={{ mt: 1 }}>
      <ValidationResultBanner result={validationResult} />

      {validationResult?.success && validationResult?.cur?.reportName && (
        <Box sx={{ mt: 1 }}>
          <Banner
            tone='success'
            message={
              <Typography variant='body2'>
                Detected Cost &amp; Usage Report: <strong>{validationResult.cur.reportName}</strong> (bucket{' '}
                <code>{validationResult.cur.bucketName}</code>, region <code>{validationResult.cur.region}</code>).
              </Typography>
            }
          />
        </Box>
      )}
    </Grid>
  );

  // The account exists; the form is done. Show only the first sync.
  if (syncAccount) {
    return (
      <Modal
        width='md'
        open={open}
        handleClose={() => handleCloseModal(true)}
        // While the first sync is pending, only the explicit close gets out.
        backdropClickClose={firstSync.phase !== 'waiting'}
        title={'Add AWS Account'}
        subtitle={getIntegrationDescription('AWS')}
      >
        <CloudFirstSyncStatus
          phase={firstSync.phase}
          issues={firstSync.issues}
          providerLabel='AWS'
          accountNames={{ [syncAccount.id]: syncAccount.name }}
        />
        <Grid container spacing={2} mt={ds.space[2]} mb={ds.space[6]} justifyContent='flex-end' sx={{ button: { minWidth: '140px' } }}>
          <Grid item>
            <Button id='aws-first-sync-close-btn' tone='primary' size='md' onClick={() => handleCloseModal(true)}>
              Close
            </Button>
          </Grid>
        </Grid>
      </Modal>
    );
  }

  return (
    <Modal
      width='md'
      open={open}
      // #41117: Cancel already worked during polling — only X/backdrop were
      // trapped, the one way out the ticket's repro found. Now consistent.
      handleClose={isSubmitting ? () => {} : () => handleCloseModal(false)}
      title={'Add AWS Account'}
      subtitle={getIntegrationDescription('AWS')}
      loader={isSubmitting}
    >
      <Box sx={{ mb: 1, '& .MuiTab-root': { flex: 1, maxWidth: 'none' } }}>
        <Tabs
          value={activeTab}
          onChange={(newValue) => {
            if (tabLocked) {
              return;
            }
            setActiveTab(newValue);
          }}
          options={{
            tabOptions: [
              { value: TAB_CLOUDFORMATION, text: 'CloudFormation', id: 'aws-tab-cloudformation' },
              { value: TAB_ROLE_ARN, text: 'IAM Role ARN', id: 'aws-tab-role-arn' },
              { value: TAB_ACCESS_KEYS, text: 'Access Keys', id: 'aws-tab-access-keys' },
            ],
          }}
          variant='secondary'
          behavior='filter'
          ariaLabel='AWS onboarding method'
        />
      </Box>

      {/* Collapsible Setup Guide — mirrors AddAzureAccountModal / AddGcpAccountModal */}
      <CollapsableCard
        defaultOpen={false}
        elevation='flat'
        sx={{ mb: ds.space[2] }}
        header={
          <Box sx={{ display: 'flex', alignItems: 'center', gap: ds.space[1] }}>
            <HelpOutline sx={{ fontSize: 18, color: ds.gray[600] }} />
            <Typography sx={{ fontSize: ds.text.body, color: ds.gray[600], fontWeight: ds.weight.medium }}>
              Setup Guide — How to connect your AWS account
            </Typography>
          </Box>
        }
      >
        <MarkDowns
          data={getInstructionsData()}
          sx={{
            maxHeight: ds.space.mul(1, 75),
            overflowY: 'auto',
            padding: '0px',
            borderRadius: '0px',
          }}
        />
      </CollapsableCard>

      <Grid container>
        <Box sx={{ mt: 2, width: '100%' }}>
          <Input
            value={accountNameValue}
            size='sm'
            id='account-name'
            label='Display Name'
            required
            onChange={handleAWSAccountNameChange}
            error={validationError.awsAccountName || undefined}
            disabled={!!externalId}
          />
        </Box>

        {/* Not offered on the CloudFormation tab: that flow creates the account from the
            stack's callback rather than from this form, so a value typed here would be
            silently dropped. The template it deploys grants ReadOnlyAccess with no region
            condition anyway, which is the case this field exists to handle. */}
        {activeTab !== TAB_CLOUDFORMATION && (
          <Box sx={{ mt: 2, width: '100%' }}>
            <Input
              value={regionsInput}
              size='sm'
              id='aws-regions'
              label='AWS Regions (optional)'
              placeholder='ap-southeast-2, us-east-1'
              onChange={setRegionsInput}
              disabled={isValidating || isSubmitting}
              help='Leave blank to discover regions automatically. Set this only if the IAM role is restricted to specific regions — an unlisted region is not monitored, and resources already found there are marked deleted.'
            />
          </Box>
        )}

        <Grid item xs={12} sx={{ mt: 2, mb: 1 }}>
          <Box sx={{ border: `1px solid ${ds.gray[200]}`, borderRadius: ds.radius.lg, overflow: 'hidden' }}>
            <Box sx={OPTION_ROW_SX}>
              <Box>
                <Box sx={{ display: 'flex', alignItems: 'center' }}>
                  <Typography variant='subtitle2'>Account Type</Typography>
                  <Tooltip title={accountEnvTooltip()} placement='right'>
                    <IconButton id='aws-account-env-info-btn' size='small' sx={{ p: 0.5 }}>
                      <InfoOutlined fontSize='small' />
                    </IconButton>
                  </Tooltip>
                </Box>
                <Typography sx={OPTION_DESC_SX}>Production accounts score alerts at full weight in triage.</Typography>
              </Box>
              <RadioGroup row id='aws-account-env' value={accountEnvValue} onChange={(e) => setAccountEnvValue(e.target.value)}>
                <FormControlLabel
                  value={ACCOUNT_ENV_PROD}
                  control={<Radio size='small' />}
                  label='Production'
                  disabled={!!externalId || isSubmitting}
                />
                <FormControlLabel
                  value={ACCOUNT_ENV_NON_PROD}
                  control={<Radio size='small' />}
                  label='Non-production'
                  disabled={!!externalId || isSubmitting}
                />
              </RadioGroup>
            </Box>

            <Box sx={OPTION_ROW_SX} id='aws-access-mode'>
              <Box>
                <Typography variant='subtitle2'>Access Mode</Typography>
                <Typography sx={OPTION_DESC_SX}>Read-only skips write permissions; some remediation features stay unavailable.</Typography>
              </Box>
              <RadioGroup row value={accessMode} onChange={(e) => setAccessMode(e.target.value)}>
                <FormControlLabel value='readwrite' control={<Radio size='small' />} label='Standard' disabled={!!externalId} />
                <FormControlLabel value='readonly' control={<Radio size='small' />} label='Read-Only' disabled={!!externalId} />
              </RadioGroup>
            </Box>

            {activeTab === TAB_CLOUDFORMATION && (
              <Box sx={OPTION_ROW_SX}>
                <Box>
                  <Box sx={{ display: 'flex', alignItems: 'center' }}>
                    <Typography variant='subtitle2'>SSM Parameter Store access</Typography>
                    <Tooltip
                      title={`Allows ${getBrandTitle()} to read parameter values. Only enable if your parameters do not contain secrets.`}
                      placement='right'
                    >
                      <IconButton id='aws-ssm-info-btn' size='small' sx={{ p: 0.5 }}>
                        <InfoOutlined fontSize='small' />
                      </IconButton>
                    </Tooltip>
                  </Box>
                  <Typography sx={OPTION_DESC_SX}>
                    {`Allows ${getBrandTitle()} to read parameter values. Only enable if your parameters do not contain secrets.`}
                  </Typography>
                </Box>
                <Switch
                  id='aws-ssm-access'
                  checked={ssmAccess}
                  onChange={(_e, next) => setSsmAccess(next)}
                  disabled={!!externalId}
                  aria-label='Enable SSM Parameter Store access'
                />
              </Box>
            )}

            {activeTab === TAB_CLOUDFORMATION && (
              <Box sx={OPTION_ROW_SX}>
                <Box>
                  <Typography variant='subtitle2'>Cost data</Typography>
                  <Typography sx={OPTION_DESC_SX}>
                    Creates a Cost &amp; Usage Report in this account. Turn off if the account isn&apos;t allowed to create one (for example, billing
                    managed by a partner); it then connects without cost data.
                  </Typography>
                </Box>
                <Switch
                  id='aws-cost-report'
                  checked={costReport}
                  onChange={(_e, next) => setCostReport(next)}
                  disabled={!!externalId}
                  aria-label='Create a Cost and Usage Report'
                />
              </Box>
            )}
          </Box>

          {accessMode === 'readonly' && (
            <Box sx={{ mt: 1 }}>
              <Banner
                tone='info'
                message={
                  <>
                    Read-only mode does not grant write permissions to your AWS account. The following features will be unavailable: CloudWatch alarm
                    creation, EventBridge real-time event tracking, and automated recommendation actions.
                  </>
                }
              />
            </Box>
          )}
        </Grid>

        {activeTab === TAB_CLOUDFORMATION && renderCloudFormationTab()}
        {activeTab === TAB_ROLE_ARN && (
          <Grid item xs={12}>
            {renderRoleArnTab()}
            {renderValidationResults()}
          </Grid>
        )}
        {activeTab === TAB_ACCESS_KEYS && (
          <Grid item xs={12}>
            {renderAccessKeysTab()}
            {renderValidationResults()}
          </Grid>
        )}
      </Grid>

      <Grid container spacing={2} mt={1} mb={4} justifyContent='flex-end' sx={{ button: { minWidth: '140px' } }}>
        <Grid item>
          <Button id='cancel-btn' tone='secondary' size='md' onClick={() => handleCloseModal(false)} disabled={isSubmitting}>
            Cancel
          </Button>
        </Grid>
        {activeTab === TAB_CLOUDFORMATION ? (
          <Grid item>
            <Button
              id='connect-aws-console-btn'
              tone='primary'
              loading={isFetchingCloudFormationUrl}
              size='md'
              disabled={!!externalId || !accountNameOk || isSubmitting}
              onClick={handleNavToAwsConsole}
            >
              Connect via AWS Console
            </Button>
          </Grid>
        ) : (
          <>
            <Grid item>
              <Button
                id='aws-validate-btn'
                tone='secondary'
                loading={isValidating}
                size='md'
                disabled={!accountNameOk || isValidating || isSubmitting}
                onClick={handleValidate}
              >
                Validate
              </Button>
            </Grid>
            <Grid item>
              <Button
                id='aws-connect-btn'
                tone='primary'
                loading={isSubmitting}
                size='md'
                disabled={!accountNameOk || !validationResult?.success || isSubmitting || isValidating}
                onClick={handleConnect}
              >
                Connect
              </Button>
            </Grid>
          </>
        )}
      </Grid>
    </Modal>
  );
};

export default AddAwsAccountModal;
