import React, { useState, useEffect } from 'react';
import { Modal } from '@ui/Modal';
import { Typography, Box } from '@mui/material';
import { Input } from '@ui/Input';
import apiIntegrations from '@api1/integrations';
import { infoIcon } from '@assets';
import apiTicketIntegrations from '@api1/tickets';
import PropTypes from 'prop-types';
import { Button } from '@ui/Button';
import Tooltip from '@ui/Tooltip';
import SafeIcon from '@shared/icons/SafeIcon';
import { toast as snackbar } from '@ui/Toast';
import { ds } from 'src/utils/colors';
import { getIntegrationDescription } from '@lib/integrationDescriptions';

// Pure display placeholder shown in edit mode to indicate a token is stored.
// The real token is never sent to the client. A field still equal to this on
// submit/test is treated as "leave the stored value untouched".
const TOKEN_PLACEHOLDER = '••••••••';

const GitlabAccountModal = ({ openModal, handleClose, editConfig = null }) => {
  const isEdit = !!editConfig;
  const [name, setName] = useState('');
  const [url, setUrl] = useState('https://gitlab.com');
  const [username, setUsername] = useState('');
  const [group, setGroup] = useState('');
  const [token, setToken] = useState('');
  const [isSubmitting, setIsSubmitting] = useState(false);
  const [isTesting, setIsTesting] = useState(false);
  const [errors, setErrors] = useState({});

  // Prefill fields in edit mode
  useEffect(() => {
    if (isEdit && editConfig) {
      setName(editConfig.name || '');
      setUrl(editConfig.url || 'https://gitlab.com');
      setUsername(editConfig.username || '');
      setGroup(editConfig.group || '');
      setToken(TOKEN_PLACEHOLDER);
    } else {
      setName('');
      setUrl('https://gitlab.com');
      setUsername('');
      setGroup('');
      setToken('');
    }
    setErrors({});
    setIsSubmitting(false);
    setIsTesting(false);
  }, [isEdit, editConfig, openModal]);

  const handleCloseModal = (trigger = true) => {
    setName('');
    setUrl('https://gitlab.com');
    setUsername('');
    setGroup('');
    setToken('');
    setErrors({});
    setIsTesting(false);
    handleClose(trigger);
  };

  // Empty token, or unchanged placeholder in edit mode, both mean "keep stored value".
  const tokenForSubmit = () => (token && token !== TOKEN_PLACEHOLDER ? token.trim() : '');

  const handleTestConnection = async () => {
    if (!name.trim() || !username.trim()) {
      snackbar.error('Please fill name and username before testing');
      return;
    }
    setIsTesting(true);
    try {
      const result = await apiIntegrations.testTicketConnectionByConfig({
        ...(isEdit ? { id: editConfig.id } : {}),
        name: name.trim(),
        url: url.trim() || 'https://gitlab.com',
        username: username.trim(),
        password: tokenForSubmit(),
        tool: 'gitlab',
      });
      if (result?.success) {
        snackbar.success('GitLab connection successful');
      } else {
        snackbar.error(result?.error || 'GitLab connection test failed');
      }
    } catch {
      snackbar.error('Failed to test GitLab connection');
    } finally {
      setIsTesting(false);
    }
  };

  const validateFields = () => {
    const newErrors = {};
    const trimmedName = name.trim();
    const trimmedUsername = username.trim();
    const tokenEntered = tokenForSubmit();

    if (!trimmedName) {
      newErrors.name = 'Name is required';
    }
    if (!trimmedUsername) {
      newErrors.username = 'Username is required';
    }
    if (!isEdit && !tokenEntered) {
      newErrors.token = 'Token is required';
    } else if (isEdit && tokenEntered && tokenEntered.length < 8) {
      newErrors.token = 'Token must be at least 8 characters long.';
    }

    setErrors(newErrors);
    return Object.keys(newErrors).length === 0;
  };

  const submitForm = async () => {
    if (!validateFields()) {
      return;
    }

    setIsSubmitting(true);
    const bodyData = {
      name: name.trim(),
      password: tokenForSubmit(),
      url: url.trim() || 'https://gitlab.com',
      tool: 'gitlab',
      username: username.trim(),
      config_values: [{ name: 'group', value: group.trim() }],
    };

    try {
      // Check for duplicate names
      const res = await apiIntegrations.listTicketConfigurationsByTool({ tool: 'gitlab' });
      const configList = res?.data || [];
      let duplicateExists = false;

      if (isEdit) {
        duplicateExists = configList.some((config) => config.name === bodyData.name && config.id !== editConfig.id);
      } else {
        duplicateExists = configList.some((config) => config.name === bodyData.name);
      }

      if (duplicateExists) {
        setErrors({ name: `${bodyData.name} already exists. Please choose a different name.` });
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
          tool: 'gitlab',
          config_values: bodyData.config_values,
        });

        const { data } = updateRes;
        if (data?.data?.ticket_integration_create_config?.id) {
          await apiTicketIntegrations.listTicketConfigurations({ tool: 'gitlab' }, true);
          snackbar.success('GitLab account updated successfully.');
          handleCloseModal(true);
        } else if (data?.data?.errors?.length > 0) {
          snackbar.error(data.data.errors[0]?.message || 'Failed to update GitLab account');
        } else {
          snackbar.error('Failed to update GitLab account');
        }
      } else {
        // Add new account
        const response = await apiIntegrations.createTicketIntegration(bodyData);

        if (response?.data?.data?.ticket_integration_create_config?.id) {
          await apiTicketIntegrations.listTicketConfigurations({}, true);
          snackbar.success('GitLab account added successfully.');
          handleCloseModal(true);
        } else if (response?.data?.errors?.length > 0) {
          snackbar.error(response.data.errors[0]?.message || 'Failed to Add GitLab Account');
        } else {
          handleCloseModal();
        }
      }
    } catch (error) {
      console.error('Error:', error);
      snackbar.error(`Failed to ${isEdit ? 'Update' : 'Add'} GitLab Account`);
    } finally {
      setIsSubmitting(false);
    }
  };

  return (
    <Modal
      width='md'
      open={openModal}
      handleClose={() => handleCloseModal()}
      title={isEdit ? 'Edit GitLab Account' : 'Add GitLab Account'}
      subtitle={getIntegrationDescription('GITLAB')}
      loader={isSubmitting}
    >
      <Box sx={{ minHeight: ds.space.mul(0, 100), pt: ds.space[5], pb: ds.space[2] }}>
        <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[5] }}>
          {/* Name Field */}
          <Box sx={{ mb: ds.space[1] }}>
            <Typography
              variant='body2'
              sx={{
                color: ds.gray[400],
                fontSize: 'var(--ds-text-small)',
                lineHeight: 1.5,
                mb: ds.space[2],
                pl: ds.space[1],
              }}
            >
              A unique name to identify this GitLab account configuration
            </Typography>
            <Input
              value={name}
              size='sm'
              id='gitlabName'
              label='Name'
              required
              onChange={(value) => {
                setName(value);
                if (errors.name) {
                  setErrors((prev) => ({ ...prev, name: '' }));
                }
              }}
              disabled={isSubmitting}
              error={errors.name}
            />
          </Box>

          {/* URL Field */}
          <Box sx={{ mb: ds.space[1] }}>
            <Typography
              variant='body2'
              sx={{
                color: ds.gray[400],
                fontSize: 'var(--ds-text-small)',
                lineHeight: 1.5,
                mb: ds.space[2],
                pl: ds.space[1],
              }}
            >
              GitLab instance URL (use https://gitlab.com for GitLab.com, or your self-hosted URL)
            </Typography>
            <Input
              value={url}
              size='sm'
              id='gitlabUrl'
              label='GitLab URL'
              placeholder='https://gitlab.com'
              onChange={setUrl}
              disabled={isSubmitting}
            />
          </Box>

          {/* Username Field */}
          <Box sx={{ mb: ds.space[1] }}>
            <Typography
              variant='body2'
              sx={{
                color: ds.gray[400],
                fontSize: 'var(--ds-text-small)',
                lineHeight: 1.5,
                mb: ds.space[2],
                pl: ds.space[1],
              }}
            >
              Your GitLab username (not your email address)
            </Typography>
            <Input
              value={username}
              size='sm'
              id='gitlabUsername'
              label='Username'
              required
              onChange={(value) => {
                setUsername(value);
                if (errors.username) {
                  setErrors((prev) => ({ ...prev, username: '' }));
                }
              }}
              disabled={isSubmitting}
              error={errors.username}
            />
          </Box>

          {/* Group Field */}
          <Box sx={{ mb: ds.space[1] }}>
            <Typography
              variant='body2'
              sx={{ color: ds.gray[400], fontSize: 'var(--ds-text-small)', lineHeight: 1.5, mb: ds.space[2], pl: ds.space[1] }}
            >
              Group ID or full path whose members to sync as users. Needed on gitlab.com; leave empty on self-hosted GitLab to sync every user. Once
              saved, it can be changed but not cleared.
            </Typography>
            <Input value={group} size='sm' id='gitlabGroup' label='Group (optional)' onChange={(value) => setGroup(value)} disabled={isSubmitting} />
          </Box>

          {/* Token Field */}
          <Box sx={{ mb: ds.space[1] }}>
            <Box sx={{ display: 'flex', alignItems: 'center', mb: ds.space[2], pl: ds.space[1] }}>
              <Typography
                variant='body2'
                sx={{
                  color: ds.gray[400],
                  fontSize: 'var(--ds-text-small)',
                  lineHeight: 1.5,
                }}
              >
                {isEdit
                  ? 'A token is stored. Click the field to enter a new one, or leave unchanged to keep it.'
                  : 'Personal access token with api scope for authentication'}
              </Typography>
              {isEdit && (
                <Tooltip title='Stored token will be used if left unchanged'>
                  <Box sx={{ ml: ds.space[2], cursor: 'pointer', display: 'flex', alignItems: 'center' }}>
                    <SafeIcon src={infoIcon} alt='info' width={16} height={16} />
                  </Box>
                </Tooltip>
              )}
            </Box>
            <Input
              value={token}
              size='sm'
              id='gitlabToken'
              label='Personal Access Token'
              required={!isEdit}
              onFocus={() => {
                if (token === TOKEN_PLACEHOLDER) setToken('');
              }}
              onChange={(value) => {
                setToken(value);
                if (errors.token) {
                  setErrors((prev) => ({ ...prev, token: '' }));
                }
              }}
              type='password'
              disabled={isSubmitting || isTesting}
              error={errors.token}
            />
          </Box>
        </Box>
      </Box>
      <Box
        sx={{
          display: 'flex',
          gap: 'var(--ds-space-3)',
          justifyContent: 'flex-end',
          mt: ds.space[5],
          mb: ds.space[6],
          button: {
            minWidth: ds.space.mul(0, 70),
          },
        }}
      >
        <Button id='cancel-btn' tone='secondary' size='md' onClick={() => handleCloseModal()} disabled={isSubmitting || isTesting}>
          Cancel
        </Button>
        <Button
          id='test-gitlab-connection'
          tone='secondary'
          size='md'
          loading={isTesting}
          onClick={handleTestConnection}
          disabled={isSubmitting || isTesting}
        >
          Test Connection
        </Button>
        <Button
          id={isEdit ? 'update-gitlab-acc' : 'create-gitlab-acc'}
          tone='primary'
          size='md'
          loading={isSubmitting}
          disabled={isSubmitting || isTesting}
          onClick={submitForm}
        >
          {isEdit ? 'Update' : 'Save'}
        </Button>
      </Box>
    </Modal>
  );
};

GitlabAccountModal.propTypes = {
  openModal: PropTypes.bool,
  handleClose: PropTypes.func,
  editConfig: PropTypes.shape({
    id: PropTypes.string,
    name: PropTypes.string,
    url: PropTypes.string,
    username: PropTypes.string,
  }),
};

export default GitlabAccountModal;
