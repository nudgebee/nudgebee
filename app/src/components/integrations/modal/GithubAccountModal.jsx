import React, { useState, useEffect, useRef } from 'react';
import { Modal } from '@ui/Modal';
import { useBrandingConfig } from '@hooks/useTenantBranding';
import { Typography, Box } from '@mui/material';
import { Input } from '@ui/Input';
import { Button } from '@ui/Button';
import { ToggleGroup } from '@ui/ToggleGroup';
import apiIntegrations from '@api1/integrations';
import { infoIcon } from '@assets';
import { getAccountCreationSuccessMsg } from 'src/utils/common';
import apiTicketIntegrations from '@api1/tickets';
import PropTypes from 'prop-types';
import Tooltip from '@ui/Tooltip';
import SafeIcon from '@shared/icons/SafeIcon';
import { toast as snackbar } from '@ui/Toast';
import { ds } from 'src/utils/colors';
import { getIntegrationDescription } from '@lib/integrationDescriptions';

const HELPER_TEXT_SX = {
  color: 'var(--ds-gray-500)',
  fontSize: 'var(--ds-text-caption)',
  lineHeight: 1.5,
};

// Pure display placeholder shown in edit mode to indicate a token is stored.
// The real token is never sent to the client. A field still equal to this on
// submit/test is treated as "leave the stored value untouched".
const TOKEN_PLACEHOLDER = '••••••••';

const DEFAULT_GITHUB_URL = 'api.github.com';

// Messages for the error codes the GitHub App callback posts back.
const GITHUB_CONNECT_ERRORS = {
  github_app_oauth_not_configured:
    'GitHub App sign-in is not set up on this server. An administrator must set GITHUB_APP_CLIENT_ID and GITHUB_APP_CLIENT_SECRET.',
  github_installation_not_accessible: 'Your GitHub account has no access to that GitHub App installation.',
  github_install_pending_approval: 'The GitHub App install was requested. Connect again after an organization owner approves it on GitHub.',
};

const GithubAccountModal = ({ openModal, handleClose, editConfig = null }) => {
  const { title: baseTitle } = useBrandingConfig();
  const isEdit = !!editConfig;
  const [githubName, setGithubName] = useState('');
  const [githubToken, setGithubToken] = useState('');
  const [githubUserName, setGithubUserName] = useState('');
  const [githubUrl, setGithubUrl] = useState(DEFAULT_GITHUB_URL);
  const [githubAppId, setGithubAppId] = useState('');
  const [githubAppKey, setGithubAppKey] = useState('');
  const [isSubmitting, setIsSubmitting] = useState(false);
  const [isTesting, setIsTesting] = useState(false);
  const [errors, setErrors] = useState({});
  const [authType, setAuthType] = useState('github-app');
  const popupCheckIntervalRef = useRef(null);
  const successTimeoutRef = useRef(null);

  // Prefill fields in edit mode
  useEffect(() => {
    if (isEdit && editConfig) {
      setGithubName(editConfig.name || '');
      setGithubToken(TOKEN_PLACEHOLDER);
      setGithubUserName(editConfig.username || '');
      setGithubUrl(editConfig.url || DEFAULT_GITHUB_URL);
      setGithubAppId(editConfig.app_id || '');
      setGithubAppKey('');
      if (editConfig.auth_type === 'application') {
        setAuthType(editConfig.app_id ? 'own-app' : 'github-app');
      } else {
        setAuthType('user-token');
      }
    } else {
      setGithubName('');
      setGithubToken('');
      setGithubUserName('');
      setGithubUrl(DEFAULT_GITHUB_URL);
      setGithubAppId('');
      setGithubAppKey('');
    }
    setErrors({});
    setIsSubmitting(false);
    setIsTesting(false);
  }, [isEdit, editConfig, openModal]);

  // Empty token, or unchanged placeholder in edit mode, both mean "keep stored value".
  // Trim guards against pasted tokens with leading/trailing whitespace.
  const tokenForSubmit = () => {
    const trimmed = githubToken.trim();
    return trimmed && trimmed !== TOKEN_PLACEHOLDER ? trimmed : '';
  };

  const isOwnApp = authType === 'own-app';
  // Nudgebee's GitHub App lives on github.com only; an emptied field keeps the default.
  const urlForSubmit = () => (authType === 'github-app' ? editConfig?.url || DEFAULT_GITHUB_URL : githubUrl.trim() || DEFAULT_GITHUB_URL);

  // A customer's own GitHub App: the server looks the installation up from the
  // App and the org, and keeps a stored private key when this one is blank.
  const ownAppFields = () =>
    isOwnApp ? { auth_type: 'application', app_id: githubAppId.trim(), ...(githubAppKey.trim() ? { private_key: githubAppKey.trim() } : {}) } : {};

  const handleTestConnection = async () => {
    if (!githubName.trim() || !githubUserName.trim()) {
      snackbar.error('Please fill name and username before testing');
      return;
    }
    setIsTesting(true);
    try {
      const result = await apiIntegrations.testTicketConnectionByConfig({
        ...(isEdit ? { id: editConfig.id } : {}),
        name: githubName.trim(),
        url: urlForSubmit(),
        username: githubUserName.trim(),
        password: isOwnApp ? '' : tokenForSubmit(),
        tool: 'github',
        ...ownAppFields(),
      });
      if (result?.success) {
        snackbar.success('Github connection successful');
      } else {
        snackbar.error(result?.error || 'Github connection test failed');
      }
    } catch {
      snackbar.error('Failed to test Github connection');
    } finally {
      setIsTesting(false);
    }
  };

  // Listen for popup messages
  useEffect(() => {
    const handleMessage = (event) => {
      if (event.origin !== window.location.origin) {
        return;
      }

      if (!openModal) {
        return;
      }

      if (event.data?.type === 'GITHUB_AUTH_SUCCESS') {
        // Clear the popup check interval to prevent race condition
        if (popupCheckIntervalRef.current) {
          clearInterval(popupCheckIntervalRef.current);
          popupCheckIntervalRef.current = null;
        }
        setIsSubmitting(false);

        // Refresh the listing
        apiTicketIntegrations.listTicketConfigurations({ tool: 'github' }, true);

        // Clear any existing success timeout
        if (successTimeoutRef.current) {
          clearTimeout(successTimeoutRef.current);
        }

        // Close modal and show success snackbar
        successTimeoutRef.current = setTimeout(() => {
          handleCloseGithubModal(true);
          snackbar.success('Github account added successfully.');
          successTimeoutRef.current = null;
        }, 1000);
      } else if (event.data?.type === 'GITHUB_AUTH_ERROR') {
        // Clear the popup check interval to prevent race condition
        if (popupCheckIntervalRef.current) {
          clearInterval(popupCheckIntervalRef.current);
          popupCheckIntervalRef.current = null;
        }
        setIsSubmitting(false);
        snackbar.error(GITHUB_CONNECT_ERRORS[event.data?.error] || 'Failed to add Github account');
        handleCloseGithubModal();
      }
    };

    window.addEventListener('message', handleMessage);
    return () => {
      window.removeEventListener('message', handleMessage);
      // Clean up any pending timeouts/intervals on unmount
      if (successTimeoutRef.current) {
        clearTimeout(successTimeoutRef.current);
        successTimeoutRef.current = null;
      }
      if (popupCheckIntervalRef.current) {
        clearInterval(popupCheckIntervalRef.current);
        popupCheckIntervalRef.current = null;
      }
    };
  }, [openModal]);

  const handleCloseGithubModal = (trigger = true) => {
    setGithubName('');
    setGithubToken('');
    setGithubUserName('');
    setGithubUrl(DEFAULT_GITHUB_URL);
    setGithubAppId('');
    setGithubAppKey('');
    setAuthType('github-app');
    setErrors({});
    handleClose(trigger);
  };

  const validateFields = () => {
    const newErrors = {};

    if (authType === 'user-token' || isOwnApp) {
      const trimmedName = githubName.trim();
      const tokenEntered = githubToken.trim() === TOKEN_PLACEHOLDER ? '' : githubToken.trim();
      const trimmedUserName = githubUserName.trim();

      if (!trimmedName) {
        newErrors.githubName = 'Name is required';
      }

      if (isOwnApp) {
        if (!/^\d+$/.test(githubAppId.trim())) {
          newErrors.githubAppId = 'Enter the numeric App ID from your GitHub App settings';
        }
        if (!isEdit && !githubAppKey.trim()) {
          newErrors.githubAppKey = 'Private key is required';
        }
      } else if (!isEdit && !tokenEntered) {
        newErrors.githubToken = 'Token is required';
      } else if (isEdit && tokenEntered && tokenEntered.length < 8) {
        newErrors.githubToken = 'Token must be at least 8 characters long.';
      }
      if (!trimmedUserName) {
        newErrors.githubUserName = 'User Name is required';
      }
      if (/\s/.test(githubUrl.trim())) {
        newErrors.githubUrl = 'Enter a server address without spaces, e.g. https://github.example.com';
      }
    }

    setErrors(newErrors);
    return Object.keys(newErrors).length === 0;
  };

  const submitForm = async (data, cloud_provider) => {
    if (!validateFields()) {
      return;
    }

    setIsSubmitting(true);
    const bodyData = {
      name: data.name,
      password: isOwnApp ? '' : tokenForSubmit(),
      url: data.url,
      tool: 'github',
      username: data.username,
      ...ownAppFields(),
    };

    try {
      // Scope by name and lift the default 10-row limit so a same-named integration
      // (e.g. an existing GitHub App one) is reliably found, not silently overwritten.
      const res = await apiIntegrations.listTicketConfigurationsByTool({ tool: 'github', name: bodyData.name, limit: 100 });
      const githubConfList = res?.data || [];
      let duplicateExists = false;

      if (isEdit) {
        duplicateExists = githubConfList.some((config) => config.name === bodyData.name && config.id !== editConfig.id);
      } else {
        duplicateExists = githubConfList.some((config) => config.name === bodyData.name);
      }

      if (duplicateExists) {
        setErrors({ githubName: `${bodyData.name} already exists. Please choose a different name.` });
        setIsSubmitting(false);
        return;
      }

      if (isEdit) {
        // Update existing account
        const updateRes = await apiIntegrations.createTicketIntegration({
          id: editConfig.id,
          name: bodyData.name,
          url: bodyData.url,
          username: bodyData.username,
          password: bodyData.password || undefined,
          tool: 'github',
          ...ownAppFields(),
        });

        const { data } = updateRes;
        if (data?.data?.ticket_integration_create_config?.id) {
          await apiTicketIntegrations.listTicketConfigurations({ tool: 'github' }, true);
          snackbar.success('Github account updated successfully.');
          handleCloseGithubModal(true);
        } else if (data?.data?.errors?.length > 0) {
          snackbar.error(data.data.errors[0]?.message || 'Failed to update Github account');
        } else {
          snackbar.error('Failed to update Github account');
        }
      } else {
        // Add new account
        const response = await apiIntegrations.createTicketIntegration(bodyData);

        if (response?.data?.data?.ticket_integration_create_config?.id) {
          const message = getAccountCreationSuccessMsg(cloud_provider);
          await apiTicketIntegrations.listTicketConfigurations({}, true);
          snackbar.success(message);
          handleCloseGithubModal(true);
        } else if (response?.data?.errors?.length > 0) {
          snackbar.error(response.data.errors[0]?.message || 'Failed to Add Github Account');
        } else {
          handleCloseGithubModal();
        }
      }
    } catch (error) {
      console.error('Error:', error);
      snackbar.error(`Failed to ${isEdit ? 'Update' : 'Add'} Github Account`);
    } finally {
      setIsSubmitting(false);
    }
  };

  return (
    <Modal
      width='md'
      open={openModal}
      handleClose={() => handleCloseGithubModal()}
      title={isEdit ? 'Edit Github Account' : 'Add Github Account'}
      subtitle={getIntegrationDescription('GITHUB')}
      loader={isSubmitting}
    >
      <Box sx={{ minHeight: ds.space.mul(0, 100), pt: ds.space[5], pb: ds.space[2] }}>
        <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[5] }}>
          {/* Auth Type Selection */}
          {!isEdit && (
            <Box sx={{ display: 'flex', flexDirection: 'column', gap: 'var(--ds-space-1)' }}>
              <Typography component='span' sx={{ ...HELPER_TEXT_SX, color: 'var(--ds-gray-700)', fontWeight: 'var(--ds-font-weight-medium)' }}>
                Authentication method
              </Typography>
              <Typography component='span' sx={HELPER_TEXT_SX}>
                Choose authentication method for connecting to GitHub
              </Typography>
              <Box sx={{ alignSelf: 'flex-start' }}>
                <ToggleGroup
                  id='github-auth-type'
                  ariaLabel='Authentication method'
                  selection='single'
                  size='md'
                  value={authType}
                  onChange={setAuthType}
                  options={[
                    { value: 'github-app', label: 'Application', disabled: isSubmitting },
                    { value: 'user-token', label: 'User Token', disabled: isSubmitting },
                    { value: 'own-app', label: 'Own GitHub App', disabled: isSubmitting },
                  ]}
                />
              </Box>
            </Box>
          )}

          {/* Github App Authentication */}
          {authType === 'github-app' && !isEdit && (
            <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[4] }}>
              <Typography component='span' sx={HELPER_TEXT_SX}>
                {`Click the button below to authenticate with the ${baseTitle} GitHub App. This will open a popup window to complete the authentication process.`}
              </Typography>
              <Box
                sx={{
                  display: 'flex',
                  alignItems: 'flex-start',
                  gap: ds.space[2],
                  p: ds.space.mul(0, 5),
                  borderRadius: 'var(--ds-radius-md)',
                  backgroundColor: ds.blue[100],
                  border: `1px solid ${ds.blue[300]}`,
                }}
              >
                <Typography component='span' sx={HELPER_TEXT_SX}>
                  <strong>Note:</strong> GitHub App integration supports only organization-level repositories. Personal repositories are not
                  supported.
                </Typography>
              </Box>
              <Button
                id='authenticate-btn'
                tone='primary'
                size='md'
                loading={isSubmitting}
                disabled={isSubmitting}
                onClick={() => {
                  setIsSubmitting(true);
                  // Open our own install endpoint (same-origin, so the session
                  // cookie is present); it signs the user's identity into the
                  // OAuth `state` and redirects the popup to GitHub. The
                  // callback then identifies the user from `state`, not the
                  // cookie — which GitHub's cross-site redirect would drop.
                  const popup = window.open('/api/integrations/github/install', 'github-auth', 'width=600,height=700,scrollbars=yes,resizable=yes');

                  // Store interval ID in ref so it can be cleared by message handler
                  popupCheckIntervalRef.current = setInterval(() => {
                    if (popup?.closed) {
                      clearInterval(popupCheckIntervalRef.current);
                      popupCheckIntervalRef.current = null;
                      setIsSubmitting(false);
                      handleCloseGithubModal();
                    }
                  }, 1000);
                }}
              >
                Authenticate with Github App
              </Button>
            </Box>
          )}

          {isOwnApp && !isEdit && (
            <Typography component='span' sx={HELPER_TEXT_SX}>
              Use a GitHub App you created on your own GitHub (for example GitHub Enterprise Server) and installed on your organization. Give it
              Contents, Pull requests and Actions access.
            </Typography>
          )}

          {/* User Token / Own App Fields */}
          {(authType !== 'github-app' || isEdit) && (
            <>
              <Input
                value={githubName}
                size='sm'
                id='githubName'
                label='Name'
                instructionText='A unique name to identify this GitHub account configuration'
                required
                onChange={(value) => {
                  setGithubName(value);
                  if (errors.githubName) {
                    setErrors((prev) => ({ ...prev, githubName: '' }));
                  }
                }}
                disabled={isSubmitting}
                error={errors.githubName}
              />

              {authType !== 'github-app' && (
                <Input
                  value={githubUrl}
                  size='sm'
                  id='githubUrl'
                  label='GitHub URL'
                  instructionText='Keep api.github.com for github.com. For GitHub Enterprise Server, enter your server address, e.g. https://github.example.com'
                  onChange={(value) => {
                    setGithubUrl(value);
                    if (errors.githubUrl) {
                      setErrors((prev) => ({ ...prev, githubUrl: '' }));
                    }
                  }}
                  disabled={isSubmitting}
                  error={errors.githubUrl}
                />
              )}

              {authType !== 'github-app' && (
                <Input
                  value={githubUserName}
                  size='sm'
                  id='githubUserName'
                  label={isOwnApp ? 'Organization or user' : 'Username'}
                  instructionText={isOwnApp ? 'Where your GitHub App is installed' : 'Your GitHub username'}
                  required
                  onChange={(value) => {
                    setGithubUserName(value);
                    if (errors.githubUserName) {
                      setErrors((prev) => ({ ...prev, githubUserName: '' }));
                    }
                  }}
                  disabled={isSubmitting}
                  error={errors.githubUserName}
                />
              )}

              {isOwnApp && (
                <Input
                  value={githubAppId}
                  size='sm'
                  id='githubAppId'
                  label='App ID'
                  instructionText='Shown on your GitHub App settings page'
                  required
                  onChange={(value) => {
                    setGithubAppId(value);
                    if (errors.githubAppId) {
                      setErrors((prev) => ({ ...prev, githubAppId: '' }));
                    }
                  }}
                  disabled={isSubmitting}
                  error={errors.githubAppId}
                />
              )}

              {isOwnApp && (
                <Input
                  value={githubAppKey}
                  size='sm'
                  id='githubAppKey'
                  label='Private key'
                  instructionText={
                    isEdit
                      ? 'A private key is stored. Paste a new one to replace it, or leave empty to keep it.'
                      : 'Paste the .pem private key generated for your GitHub App. It is stored encrypted and never shown again.'
                  }
                  type='textarea'
                  minRows={4}
                  required={!isEdit}
                  onChange={(value) => {
                    setGithubAppKey(value);
                    if (errors.githubAppKey) {
                      setErrors((prev) => ({ ...prev, githubAppKey: '' }));
                    }
                  }}
                  disabled={isSubmitting || isTesting}
                  error={errors.githubAppKey}
                />
              )}

              {authType === 'user-token' && (
                <Input
                  value={githubToken}
                  size='sm'
                  id='githubToken'
                  label='Token'
                  instructionText={
                    isEdit ? (
                      <Box component='span' sx={{ display: 'inline-flex', alignItems: 'center', gap: ds.space[1] }}>
                        A token is stored. Click the field to enter a new one, or leave unchanged to keep it.
                        <Tooltip title='Stored token will be used if left unchanged'>
                          <Box component='span' sx={{ cursor: 'pointer', display: 'inline-flex', alignItems: 'center' }}>
                            <SafeIcon src={infoIcon} alt='info' width={14} height={14} />
                          </Box>
                        </Tooltip>
                      </Box>
                    ) : (
                      'Classic token with repo, read:org and workflow scopes, or a fine-grained token with Contents, Pull requests and Actions access'
                    )
                  }
                  required={!isEdit}
                  onFocus={() => {
                    if (githubToken === TOKEN_PLACEHOLDER) setGithubToken('');
                  }}
                  onChange={(value) => {
                    setGithubToken(value);
                    if (errors.githubToken) {
                      setErrors((prev) => ({ ...prev, githubToken: '' }));
                    }
                  }}
                  type='password'
                  disabled={isSubmitting || isTesting}
                  error={errors.githubToken}
                />
              )}
            </>
          )}
        </Box>
      </Box>
      <Box
        sx={{
          display: 'flex',
          gap: 'var(--ds-space-3)',
          justifyContent: 'flex-end',
          mt: ds.space[5],
          mb: ds.space[6],
        }}
      >
        <Button id='cancel-btn' tone='secondary' size='md' onClick={() => handleCloseGithubModal()} disabled={isSubmitting || isTesting}>
          Cancel
        </Button>
        {(authType !== 'github-app' || isEdit) && (
          <Button
            id='test-github-connection'
            tone='secondary'
            size='md'
            loading={isTesting}
            onClick={handleTestConnection}
            disabled={isSubmitting || isTesting}
          >
            Test Connection
          </Button>
        )}
        {(authType !== 'github-app' || isEdit) && (
          <Button
            id={isEdit ? 'update-github-acc' : 'create-github-acc'}
            tone='primary'
            size='md'
            loading={isSubmitting}
            disabled={isSubmitting || isTesting}
            onClick={() => {
              submitForm(
                {
                  name: githubName,
                  password: githubToken,
                  url: urlForSubmit(),
                  username: githubUserName,
                },
                'GITHUB'
              );
            }}
          >
            {isEdit ? 'Update' : 'Save'}
          </Button>
        )}
      </Box>
    </Modal>
  );
};

GithubAccountModal.propTypes = {
  openModal: PropTypes.bool,
  handleClose: PropTypes.func,
  editConfig: PropTypes.shape({
    id: PropTypes.string,
    name: PropTypes.string,
    url: PropTypes.string,
    username: PropTypes.string,
    auth_type: PropTypes.string,
    app_id: PropTypes.string,
  }),
};

export default GithubAccountModal;
