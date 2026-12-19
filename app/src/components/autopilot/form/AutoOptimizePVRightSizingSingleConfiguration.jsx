import React, { useEffect, useState } from 'react';
import AutoPilotHeaderCard from '@components/autopilot/card/AutoOptimizeHeaderCard';
import { Box, Typography } from '@mui/material';
import { Input } from '@ui/Input';
import { Select } from '@ui/Select';
import apiAutoPlaybook from '@api1/autoPlaybook';
import apiAccount from '@api1/account';
import k8sApi from '@api1/kubernetes';
import PropTypes from 'prop-types';
import ActionButtons from './AutoOptimizeActionButtons';
import NotificationForm from './AutoOptimizeNotificationForm';
import { toast as snackbar } from '@ui/Toast';
import { ds } from '@utils/colors';
import { Switch } from '@ui/Switch';
import { getPvcThresholdError } from './thresholdValidation';
import { isDryRun, needsApproval } from '@components/autopilot/dryRunStatus';

const NUMERIC_FIELD_WIDTH = 160;

const PVAutoOptimizeSingleConfiguration = ({
  autoOptimizeData,
  closeAutoPilotSingleConfigModal,
  msTeamsData,
  isMsTeamsLoading,
  googleChannelList,
  isGoogleChannelsLoading,
  listAutoPilot,
  _isLoading,
  setIsLoading,
  reviewAutoOptimize = false,
  accountOptions = [],
  defaultAccountId = '',
}) => {
  // Account picked in this modal only (K8s-only, matching the outer Auto
  // Optimize tab's own account filter) — fixed to the existing resource's
  // account when editing/reviewing, otherwise editable and defaulted from
  // the tab's currently resolved account.
  const isExistingConfig = Boolean(autoOptimizeData?.accountId || autoOptimizeData?.account_id);
  const [selectedAccountId, setSelectedAccountId] = useState(autoOptimizeData?.accountId || autoOptimizeData?.account_id || defaultAccountId || '');
  const selectedCluster = accountOptions.find((option) => option.value === selectedAccountId) || null;

  const [activeButton, setActiveButton] = useState('');
  const [requireApproval, setRequireApproval] = useState(needsApproval(autoOptimizeData));
  const [notificationData, setNotificationData] = useState({
    email: autoOptimizeData?.notification?.email?.enabled || false,
    slack: autoOptimizeData?.notification?.slack?.enabled || false,
    teams: autoOptimizeData?.notification?.ms_teams?.enabled || false,
    google_chat: autoOptimizeData?.notification?.google_chat?.enabled || false,
    channelId: autoOptimizeData?.notification?.slack?.channel_id || '',
    teamsId: autoOptimizeData?.notification?.ms_teams?.team_id || '',
    msChannelId: autoOptimizeData?.notification?.ms_teams?.channel_id || '',
    gChatChannelId: autoOptimizeData?.notification?.google_chat?.channel_id || '',
    gChatChannelName: autoOptimizeData?.notification?.google_chat?.channel_name || '',
  });
  const [slackChannelList, setSlackChannelList] = useState([]);
  const [slackChannelName, setSlackChannelName] = useState(autoOptimizeData?.notification?.slack?.channel_id || '');
  const [isLoadingSlackChannels, setIsLoadingSlackChannels] = useState(false);
  const [msTeamName, setMsTeamName] = useState(autoOptimizeData?.notification?.ms_teams?.team_id || '');
  const [msChannelListOption, setMsChannelListOption] = useState([]);
  const [msChannelName, setMSChannelName] = useState(autoOptimizeData?.notification?.ms_teams?.channel_id || '');
  const [googleChatChannelName, setGoogleChatChannelName] = useState(autoOptimizeData?.notification?.google_chat?.channel_id || '');
  const [displayErrorsDesc, setDisplayErrorsDesc] = useState({
    notification: {
      teams: '',
      slack: '',
      google_chat: '',
    },
    gitops: {
      message: '',
    },
  });
  const [resourceFilter, setResourceFilter] = useState(
    autoOptimizeData?.auto_optimize_resource_maps?.map((m) => m.resource_identifier) || autoOptimizeData?.resource_filter || []
  );
  const [thresholdPct, setThresholdPct] = useState(autoOptimizeData?.rule?.rightsize_threshold_pct ?? 80);
  const [increasePct, setIncreasePct] = useState(autoOptimizeData?.rule?.increase_by_pct ?? 10);
  const [showThresholdError, setShowThresholdError] = useState(false);
  const thresholdError = getPvcThresholdError(thresholdPct);

  useEffect(() => {
    if (msTeamName) {
      filterChannelsName(msTeamName);
    }
  }, [msTeamName, msChannelName, msTeamsData]);

  const filterChannelsName = (value) => {
    const channelValue = value;
    const selectedMsTeamsData = msTeamsData?.find((item) => item?.value === channelValue);
    if (selectedMsTeamsData) {
      setMsChannelListOption(selectedMsTeamsData?.channels?.map((channel) => ({ label: channel?.name, value: channel?.id })));
    } else {
      setMsChannelListOption([]);
    }
  };

  useEffect(() => {
    const fetchSlackChannels = async () => {
      setIsLoadingSlackChannels(true);
      try {
        const platforms = 'slack';
        const res = await apiAccount.getNotificationChannelList(platforms);
        const channelOptions = res?.data?.data?.map((item) => ({ label: item.name, value: item.id })) || [];
        setSlackChannelList(channelOptions);
      } finally {
        setIsLoadingSlackChannels(false);
      }
    };

    fetchSlackChannels();
  }, []);

  const handleCancel = () => {
    closeAutoPilotSingleConfigModal(false);
    setNotificationData({
      ...notificationData,
      slack: false,
      teams: false,
      google_chat: false,
    });
  };

  const validateAutoPilotRequest = () => {
    let valid = true;
    const validate = {
      notification: {
        teams: '',
        slack: '',
        google_chat: '',
      },
      gitops: {
        message: '',
      },
    };

    if (notificationData?.slack && !slackChannelName) {
      validate.notification.slack = 'Select Slack Channel';
    }

    if (notificationData?.teams) {
      if (!msTeamName && !msChannelName) {
        validate.notification.teams = 'Select Team and Channel';
        valid = false;
      }
      if (!msTeamName) {
        validate.notification.teams = 'Select atleast one team';
        valid = false;
      }
      if (msTeamName && !msChannelName) {
        validate.notification.teams = 'Select one Channel';
        valid = false;
      }
    }

    if (notificationData?.google_chat && !googleChatChannelName) {
      validate.notification.google_chat = 'Select Google Chat Channel';
      valid = false;
    }

    setDisplayErrorsDesc(validate);
    return valid;
  };

  const handleCreateAutoPilotRule = () => {
    if (!validateAutoPilotRequest()) {
      return;
    }

    setShowThresholdError(true);
    if (thresholdError) {
      snackbar.error(thresholdError);
      return;
    }

    if (resourceFilter?.length == 0) {
      snackbar.error('Please select Namespace & PVC');
      return;
    }

    if (setIsLoading) {
      setIsLoading(true);
    }

    // A cleared field falls back to the 80% default (the same default the optimizer uses).
    const parsedThreshold = parseInt(thresholdPct, 10);
    const data = {
      account_id: autoOptimizeData?.accountId ?? autoOptimizeData?.account_id ?? selectedCluster?.value,
      category: 'pvc_rightsize',
      resource_filter: resourceFilter,
      auto_optimize_config: {
        rightsize_threshold_pct: Number.isNaN(parsedThreshold) ? 80 : parsedThreshold,
        increase_by_pct: increasePct ? parseInt(increasePct) : 10,
      },
      schedule: {
        frequency: autoOptimizeData?.schedule_time || '0 * * * *',
        start_date: autoOptimizeData?.start_at || new Date().toISOString(),
        end_date: autoOptimizeData?.end_at || null,
      },
      notification: {
        slack: notificationData?.slack
          ? {
              enabled: notificationData?.slack,
              channel_id: slackChannelName,
            }
          : {
              enabled: notificationData?.slack,
            },
        ms_teams: notificationData?.teams
          ? { enabled: notificationData?.teams, team_id: msTeamName, channel_id: msChannelName }
          : {
              enabled: notificationData?.teams,
            },
        email: {
          enabled: notificationData?.email,
        },
        google_chat: notificationData?.google_chat
          ? {
              enabled: notificationData?.google_chat,
              channel_id: googleChatChannelName,
            }
          : {
              enabled: notificationData?.google_chat,
            },
      },
      ticket_config: autoOptimizeData?.attributes?.ticket_config || {},
      dryrun: isDryRun(autoOptimizeData),
      require_approval: requireApproval,
    };
    if (!autoOptimizeData.id) {
      k8sApi
        .singleConfigAuotPilot(data)
        .then((res) => {
          setIsLoading(false);
          if (res?.errors) {
            snackbar.error('Error - ' + res?.errors[0]?.message);
          } else {
            closeAutoPilotSingleConfigModal(true);
            setNotificationData({
              ...notificationData,
              slack: false,
              teams: false,
            });
            setDisplayErrorsDesc({
              notification: {
                teams: '',
                slack: '',
                google_chat: '',
              },
              gitops: {
                message: '',
              },
            });
            setMSChannelName('');
            setMsTeamName('');
            setSlackChannelName('');
            snackbar.success('Auto Optimize Rule created successfully');
            handleCancel();
          }
        })
        .finally(() => {
          setIsLoading(false);
        });
    } else {
      data.id = autoOptimizeData?.id;
      apiAutoPlaybook
        .singleConfigUpdateAuotPilot(data)
        .then((res) => {
          setIsLoading(false);
          if (res?.errors) {
            snackbar.error('Error - ' + res?.errors[0]?.message);
          } else {
            closeAutoPilotSingleConfigModal(true);
            if (listAutoPilot) {
              listAutoPilot();
            }
          }
        })
        .finally(() => {
          setIsLoading(false);
        });
    }
  };

  const autoPilotSingleConfigButton = [
    {
      label: 'Cancel',
      backgroundColor: ds.blue[500],
      onClick: handleCancel,
    },
  ];

  if (!reviewAutoOptimize) {
    autoPilotSingleConfigButton.push({
      label: !autoOptimizeData.id ? 'Create Auto Optimize Rule' : 'Update Auto Optimize Rule',
      backgroundColor: ds.blue[500],
      onClick: handleCreateAutoPilotRule,
    });
  }

  const handleSlackButtonClick = () => {
    const slackButtonState = !notificationData.slack;
    setNotificationData({
      ...notificationData,
      slack: slackButtonState,
    });
    if (!slackButtonState) {
      setSlackChannelName('');
    }
  };

  const handleTeamsButtonClick = () => {
    const teamsButtonState = !notificationData.teams;
    setNotificationData({
      ...notificationData,
      teams: teamsButtonState,
    });
    if (!teamsButtonState) {
      setMsTeamName('');
      setMSChannelName('');
    }
  };

  const handleGoogleChatButtonClick = () => {
    const googleChatButtonState = !notificationData.google_chat;
    setNotificationData({
      ...notificationData,
      google_chat: googleChatButtonState,
    });
    if (!googleChatButtonState) {
      setGoogleChatChannelName('');
    }
  };

  return (
    <Box>
      <Box sx={{ maxWidth: ds.space.mul(0, 115), mb: ds.space[4] }}>
        <Select
          id='auto-optimize-pvc-account'
          label='Account'
          required
          value={selectedAccountId}
          options={accountOptions}
          onChange={(next) => {
            setSelectedAccountId(next || '');
            setResourceFilter([]);
          }}
          disabled={isExistingConfig || reviewAutoOptimize}
          minWidth={ds.space.mul(0, 115)}
          placeholder='Select account'
        />
      </Box>
      <Box sx={{ marginTop: ds.space[5] }}>
        <AutoPilotHeaderCard
          header='Optimization Config'
          data={autoOptimizeData}
          setResourceFilter={setResourceFilter}
          isMultiSelect={false}
          reviewAutoOptimize={reviewAutoOptimize}
          type='pvc'
          accountOptions={accountOptions}
          defaultAccountId={selectedAccountId}
        />
      </Box>
      <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[5], marginTop: ds.space[4] }}>
        <Box sx={{ width: NUMERIC_FIELD_WIDTH }}>
          <Input
            id='increase-storage-size-by'
            label='Increase Storage Size By'
            suffix='%'
            size='sm'
            value={String(increasePct ?? '')}
            name='increaseSizeBy'
            type='number'
            onChange={(value) => setIncreasePct(value)}
            disabled={reviewAutoOptimize}
          />
        </Box>

        <Box
          sx={{
            borderRadius: ds.radius.sm,
            background: ds.blue[100],
            padding: `${ds.space[2]} ${ds.space[4]}`,
          }}
        >
          <Typography sx={{ color: ds.gray[700], fontSize: ds.text.title, fontWeight: ds.weight.semibold }}>Trigger Thresholds</Typography>
          <Typography sx={{ color: ds.gray[500], fontSize: ds.text.small, fontWeight: ds.weight.regular }}>
            <b>Trigger Threshold - </b>Do changes when Storage is greater than the configured value
          </Typography>
        </Box>

        <Box sx={{ width: NUMERIC_FIELD_WIDTH }}>
          <Input
            id='trigger-threshold-pct'
            label='Threshold'
            suffix='%'
            size='sm'
            value={String(thresholdPct ?? '')}
            error={showThresholdError ? thresholdError : undefined}
            name='thresholdPct'
            type='number'
            onChange={(value) => setThresholdPct(value)}
            disabled={reviewAutoOptimize}
          />
        </Box>

        <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[5] }}>
          <Box
            sx={{
              borderRadius: `${ds.radius.sm} ${ds.radius.sm} 0 0`,
              borderTop: `1px solid ${ds.blue[200]}`,
              background: ds.blue[100],
              padding: `${ds.space[2]} ${ds.space[4]}`,
            }}
          >
            <Box sx={{ display: 'flex', alignItems: 'center', gap: ds.space[3] }}>
              <Switch
                checked={requireApproval}
                onChange={(event) => setRequireApproval(event.target.checked)}
                name='requireApproval'
                size='md'
                disabled={reviewAutoOptimize || isDryRun(autoOptimizeData)}
                aria-label='Require approval'
              />
              <Typography sx={{ color: ds.brand[500], fontSize: 'var(--ds-text-title)', fontWeight: ds.weight.semibold }}>
                {'Require approval'}
              </Typography>
            </Box>
            <Typography sx={{ color: ds.gray[400], fontSize: 'var(--ds-text-small)', fontWeight: ds.weight.regular }}>
              {isDryRun(autoOptimizeData)
                ? 'Not needed for a dry run, which applies nothing.'
                : 'Each run lists its planned changes under Approvals and applies them only after an account editor approves.'}
            </Typography>
          </Box>
          <NotificationForm
            msTeamsData={msTeamsData}
            msChannelListOption={msChannelListOption}
            slackChannelList={slackChannelList}
            notificationData={notificationData}
            slackChannelName={slackChannelName}
            setSlackChannelName={setSlackChannelName}
            displayErrorsDesc={displayErrorsDesc}
            googleChannelList={googleChannelList}
            googleChatChannelName={googleChatChannelName}
            handleGoogleChatButtonClick={handleGoogleChatButtonClick}
            handleSlackButtonClick={handleSlackButtonClick}
            handleTeamsButtonClick={handleTeamsButtonClick}
            msChannelName={msChannelName}
            msTeamName={msTeamName}
            setMSChannelName={setMSChannelName}
            setMsTeamName={setMsTeamName}
            setNotificationData={setNotificationData}
            setGoogleChatChannelName={setGoogleChatChannelName}
            reviewAutoOptimize={reviewAutoOptimize}
            isLoadingSlackChannels={isLoadingSlackChannels}
            isMsTeamsLoading={isMsTeamsLoading}
            isGoogleChannelsLoading={isGoogleChannelsLoading}
          />
        </Box>
      </Box>
      <ActionButtons buttons={autoPilotSingleConfigButton} activeButton={activeButton} setActiveButton={setActiveButton} />
    </Box>
  );
};

PVAutoOptimizeSingleConfiguration.propTypes = {
  autoOptimizeData: PropTypes.object.isRequired,
  closeAutoPilotSingleConfigModal: PropTypes.func.isRequired,
  msTeamsData: PropTypes.array.isRequired,
  googleChannelList: PropTypes.array.isRequired,
  listAutoPilot: PropTypes.func,
  isLoading: PropTypes.bool,
  setIsLoading: PropTypes.func,
  isMsTeamsLoading: PropTypes.bool,
  isGoogleChannelsLoading: PropTypes.bool,
  accountOptions: PropTypes.array,
  defaultAccountId: PropTypes.string,
};

export default PVAutoOptimizeSingleConfiguration;
