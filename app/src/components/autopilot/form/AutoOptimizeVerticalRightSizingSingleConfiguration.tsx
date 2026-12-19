import React, { useEffect, useState } from 'react';
import { Box, Grid, Typography } from '@mui/material';
import { Input } from '@ui/Input';
import { Select } from '@ui/Select';
import { Switch } from '@ui/Switch';
import { ToggleGroup } from '@ui/ToggleGroup';
import Tooltip from '@ui/Tooltip';
import VerticalAutopPilotForm from './AutoOptimizeVerticalRightSizingForm';
import { formatMemory } from '@lib/formatter';
import apiAutoPlaybook from '@api1/autoPlaybook';
import apiAccount from '@api1/account';
import { CI_PREFIX, CI_REQUEST_ANNOTATIONS } from '@lib/annotationKeys';
import CustomDateTimePicker from '@shared/widgets/CustomDateTimePicker';
import dayjs, { type Dayjs } from 'dayjs';
import apiIntegrations from '@api1/integrations';
import k8sApi from '@api1/kubernetes';
import PropTypes from 'prop-types';
import buttonConfiguration from '@lib/buttonConfiguration';
import ActionButtons from './AutoOptimizeActionButtons';
import { getCronError, normalizeCron } from './cronValidation';
import { getMaxChangeError, getMinChangeError } from './thresholdValidation';
import NotificationForm from './AutoOptimizeNotificationForm';
import { ds } from 'src/utils/colors';
import RunbookTargetResource from '@components/runbooks/RunbookTargetResource';
import { toast as snackbar } from '@ui/Toast';
import { infoIcon } from '@assets';
import TicketFormSection from '@components/tickets/TicketFormSection';
import SafeIcon from '@shared/icons/SafeIcon';
import { autoOptimizeNotice } from '@components/optimise-new/applyReadiness';
import { getEndDateError } from './endDateValidation';
import { goLiveNotice, isDryRun, needsApproval } from '@components/autopilot/dryRunStatus';
import { Banner } from '@ui/Banner';

interface TimeHeaderProps {
  title: string;
  subtitle: string;
}

const TimeHeader = ({ title, subtitle }: TimeHeaderProps) => (
  <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[2] }}>
    <Typography sx={{ color: ds.brand[500], fontSize: 'var(--ds-text-body-lg)', fontWeight: ds.weight.regular }}>{title}</Typography>
    <Typography sx={{ color: ds.gray[400], fontSize: 'var(--ds-text-small)', fontWeight: ds.weight.regular }}>{subtitle}</Typography>
  </Box>
);

// Cron day-of-week numbers for the Weekly picker's ids (buttonConfiguration.timeButtonConfigs.weekly).
const WEEKDAY_CRON: Record<string, number> = { sun: 0, mon: 1, tue: 2, wed: 3, thu: 4, fri: 5, sat: 6 };

// The schedule is stored only as a cron expression (schedule.frequency), so the Daily/Weekly pickers
// write one: the chosen hours (ids "hour0".."hour23", midnight if none) on the chosen days.
const buildScheduleCron = (hourIds: string[], dayIds: string[]): string => {
  // Nothing picked: back to an empty cron, which saves as the hourly default.
  if (!hourIds.length && !dayIds.length) return '';
  const hours = hourIds.map((id) => Number(id.replace('hour', ''))).sort((a, b) => a - b);
  const days = dayIds.map((id) => WEEKDAY_CRON[id]).sort((a, b) => a - b);
  return `0 ${hours.length ? hours.join(',') : '0'} * * ${days.length ? days.join(',') : '*'}`;
};

TimeHeader.propTypes = {
  title: PropTypes.string.isRequired,
  subtitle: PropTypes.string.isRequired,
};

interface UpdatedDataType {
  cpu: {
    request: string | null;
    limit: string | null;
  };
  memory: {
    request: string | null;
    limit: string | null;
  };
}

const VerticalAutoOptimizeSingleConfiguration = ({
  autoOptimizeData,
  closeAutoPilotSingleConfigModal,
  msTeamsData,
  isMsTeamsLoading,
  googleChannelList,
  isGoogleChannelsLoading,
  listAutoPilot,
  data,
  currentData,
  additionalInfoCPUAndMem = {},
  _isLoading,
  setIsLoading,
  reviewAutoOptimize = false,
  accountOptions = [],
  defaultAccountId = '',
}: {
  autoOptimizeData: any;
  closeAutoPilotSingleConfigModal: (success: boolean, status?: string) => void;
  msTeamsData: { label: string; value: string; channels?: { name: string; id: string }[] }[];
  isMsTeamsLoading: boolean;
  googleChannelList: { label: string; value: string }[];
  isGoogleChannelsLoading: boolean;
  listAutoPilot?: () => void;
  data?: any;
  currentData: any;
  additionalInfoCPUAndMem?: any;
  _isLoading?: boolean;
  setIsLoading: (loading: boolean) => void;
  reviewAutoOptimize?: boolean;
  accountOptions?: { label: string; value: string }[];
  defaultAccountId?: string;
}) => {
  const [updatedData, setUpdatedData] = useState(data || { cpu: {}, memory: {} });
  const [allocatedData, setAllocatedData] = useState(
    currentData ?? {
      cpu: {
        request: '',
        limit: '',
      },
      memory: {
        request: '',
        limit: '',
      },
    }
  );
  const [isDailyTimeFrameOpen, setIsDailyTimeFrameOpen] = useState(false);
  const [isWeeklyTimeFrameOpen, setIsWeeklyTimeFrameOpen] = useState(false);
  const [selectedTimeFrame, setSelectedTimeFrame] = useState<string>('Cron Expression');
  const [cronExpression, setCronExpression] = useState(autoOptimizeData?.schedule_time || '');
  const [showCronError, setShowCronError] = useState(false);
  const cronError = getCronError(cronExpression);
  const [scheduleHours, setScheduleHours] = useState<string[]>([]);
  const [endDateError, setEndDateError] = useState('');
  const [scheduleDays, setScheduleDays] = useState<string[]>([]);
  const [algo, setAlgo] = useState(autoOptimizeData?.rule?.cpu?.algo ?? 'NBALGO');
  const [buffer, setBuffer] = useState(autoOptimizeData?.rule?.cpu?.buffer_pct ?? 0);
  const [memAlgo, setMemAlgo] = useState(autoOptimizeData?.rule?.memory?.algo ?? 'max');
  const [memBuffer, setMemBuffer] = useState(autoOptimizeData?.rule?.memory?.buffer_pct ?? 0);
  const [activeButton, setActiveButton] = useState<string | number>('');
  const [selectedButtons, setSelectedButtons] = useState<{
    algo: string | number | undefined;
    buffer: string | number | undefined;
    memory: string | number | undefined;
    memBuffer: string | number | undefined;
  }>({
    algo: buttonConfiguration?.buttonConfigs?.buttonsAlgo.find((button) => button.value === autoOptimizeData?.rule?.cpu?.algo)?.id || 0,
    buffer: buttonConfiguration?.buttonConfigs?.buttonsBuffer.find((button) => button.value === autoOptimizeData?.rule?.cpu?.buffer_pct)?.id || 0,
    memory: buttonConfiguration?.buttonConfigs?.buttonMemoryAlgo.find((button) => button.value === autoOptimizeData?.rule?.memory?.algo)?.id || 0,
    memBuffer:
      buttonConfiguration?.buttonConfigs?.buttonMemoryBuffer.find((button) => button.value === autoOptimizeData?.rule?.memory?.buffer_pct)?.id || 0,
  });
  const [selectedDate, setSelectedDate] = useState<{
    startDate: Dayjs | null;
    endDate: Dayjs | null;
  }>({
    startDate: autoOptimizeData?.start_at ? dayjs(autoOptimizeData?.start_at) : dayjs(),
    endDate: autoOptimizeData?.end_at ? dayjs(autoOptimizeData?.end_at) : null,
  });
  const [dryRunData, setDryRunData] = useState(isDryRun(autoOptimizeData));
  const [requireApproval, setRequireApproval] = useState(needsApproval(autoOptimizeData));
  const [githubRepoName, setGithubRepoName] = useState(autoOptimizeData?.attributes?.git_ops_config?.repository_name ?? '');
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
  const [additionalCpuInfo, setAdditionalCpuInfo] = useState(additionalInfoCPUAndMem?.cpuInfo ?? {});
  const [additionalMemInfo, setAdditionalMemInfo] = useState(additionalInfoCPUAndMem?.memInfo ?? {});
  const [autoPilotData, setAutoPilotData] = useState(autoOptimizeData);
  const [githubRepos, setGithubRepos] = useState([]);
  const [msTeamName, setMsTeamName] = useState(autoOptimizeData?.notification?.ms_teams?.team_id || '');
  const [msChannelListOption, setMsChannelListOption] = useState<{ label: string; value: string }[]>([]);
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
    jira: {
      formErrors: {},
    },
  });
  const [selectedWorkloadAnnotations, setSelectedWorkloadAnnotations] = useState({});
  const [minCPU, setMinCPU] = useState(autoOptimizeData?.rule?.cpu?.trigger?.change_pct ?? 10);
  const [maxCPU, setMaxCPU] = useState(autoOptimizeData?.rule?.cpu?.trigger?.max_change_pct ?? 100);
  const [minMemory, setMinMemory] = useState(autoOptimizeData?.rule?.memory?.trigger?.change_pct ?? 10);
  const [maxMemory, setMaxMemory] = useState(autoOptimizeData?.rule?.memory?.trigger?.max_change_pct ?? 100);
  const [showThresholdErrors, setShowThresholdErrors] = useState(false);
  const thresholdErrors = {
    minCPU: getMinChangeError('CPU', minCPU),
    maxCPU: getMaxChangeError('CPU', maxCPU, minCPU),
    minMemory: getMinChangeError('Memory', minMemory),
    maxMemory: getMaxChangeError('Memory', maxMemory, minMemory),
  };
  const [raisePullRequest, setRaisePullRequest] = useState(autoOptimizeData?.attributes?.git_ops_config?.enabled || false);
  // Zero-downtime in-place apply (KEP-1287). in_place governs direct (deploy)
  // apply; resizePolicyMode is written into the PR (GitOps). Both take effect
  // only on Kubernetes 1.35+; older clusters fall back to a rolling restart.
  const [inPlace, setInPlace] = useState<boolean>(autoOptimizeData?.rule?.in_place ?? true);
  const [resizePolicyMode, setResizePolicyMode] = useState<string>(autoOptimizeData?.attributes?.git_ops_config?.resize_policy ?? 'in-place');
  // Account picked in this modal only (K8s-only, matching the outer Auto
  // Optimize tab's own account filter) — fixed to the existing resource's
  // account when editing/reviewing, otherwise editable and defaulted from
  // the tab's currently resolved account.
  const isExistingConfig = Boolean(autoOptimizeData?.accountId ?? autoOptimizeData?.account_id);
  const [selectedAccountId, setSelectedAccountId] = useState<string>(
    autoOptimizeData?.accountId ?? autoOptimizeData?.account_id ?? defaultAccountId ?? ''
  );
  const selectedCluster = accountOptions.find((option) => option.value === selectedAccountId) || null;
  const requestAnnotations = CI_REQUEST_ANNOTATIONS;
  const [selectedApplications, setSelectedApplications] = useState<any[]>([]);
  const [selectedNamespaces, setSelectedNamespaces] = useState([]);
  const [createTicketData, setCreateTicketData] = useState<any>({});
  const [createTicket, setCreateTicket] = useState(false);

  useEffect(() => {
    const allAppsFromProps =
      autoOptimizeData?.auto_optimize_resource_maps?.map((m: any) => m.resource_identifier) || autoOptimizeData?.resource_filter || [];
    setSelectedApplications(allAppsFromProps);

    const distinctNamespaces = allAppsFromProps.reduce((acc: string[], app: any) => {
      if (!acc.includes(app.namespace)) {
        acc.push(app.namespace);
      }
      return acc;
    }, []);
    setSelectedNamespaces(distinctNamespaces);
    setCreateTicketData(autoOptimizeData?.attributes?.ticket_config || {});
    setCreateTicket(autoOptimizeData?.attributes?.ticket_config?.enabled);
    // Depend on id so user edits to selectedApplications / selectedNamespaces aren't
    // clobbered by a re-render in which the parent recreates the prop object.
  }, [autoOptimizeData?.id]);

  useEffect(() => {
    if (msTeamName) {
      filterChannelsName(msTeamName);
    }
  }, [msTeamName, msChannelName, msTeamsData]);

  const filterChannelsName = (_value: any) => {
    const channelValue = _value;
    const selectedMsTeamsData = msTeamsData?.find((item) => item?.value === channelValue);
    if (selectedMsTeamsData) {
      setMsChannelListOption(
        selectedMsTeamsData?.channels?.map((channel: { name: string; id: string }) => ({ label: channel?.name, value: channel?.id })) || []
      );
    } else {
      setMsChannelListOption([]);
    }
  };

  useEffect(() => {
    if (!autoOptimizeData?.id) {
      return;
    }

    const item = autoOptimizeData.data;

    if (!item) {
      return;
    }

    let cpuRecommLimit = '-';
    let cpuRecommReq = '-';
    let memoryRecommReq = '-';
    let memoryRecommLimit = '-';
    let cpuAllocatedReq = '-';
    let cpuAllocatedLimit = '-';
    let memoAllocatedReq = '-';
    let memoAllocatedLimit = '-';
    const containerName = Object.keys(item.recommendation)[0];
    for (const r of item.recommendation[containerName]) {
      if (r.resource === 'cpu') {
        cpuRecommReq = r.recommended?.request;
        cpuRecommLimit = r.recommended?.limit;
        cpuAllocatedReq = r.allocated?.request;
        cpuAllocatedLimit = r.allocated?.limit;
        data['cpuDesc'] = r.description;
      } else if (r.resource === 'memory') {
        memoryRecommReq = formatMemory(r.recommended?.request, 'bytes', 'mb', false);
        memoryRecommLimit = formatMemory(r.recommended?.limit, 'bytes', 'mb', false);
        memoAllocatedReq = formatMemory(r.allocated?.request, 'bytes', 'mb', false);
        memoAllocatedLimit = formatMemory(r.allocated?.limit, 'bytes', 'mb', false);
        data['memoryDesc'] = r.description;
      }
    }
    const addinfoCpu = item?.recommendation[containerName][0]?.add_info;
    const nbalgocpu = item?.recommendation[containerName][0]?.recommended;
    const addinfoMemo = item?.recommendation[containerName][1]?.add_info;
    const nbalgoMemo = item?.recommendation[containerName][1]?.recommended;
    setAdditionalCpuInfo({
      p99: addinfoCpu?.cpu_percentile_99,
      p97: addinfoCpu?.cpu_percentile_97,
      p95: addinfoCpu?.cpu_percentile_95,
      nbalgo: nbalgocpu?.request,
    });
    setAdditionalMemInfo({
      limit: addinfoMemo?.actual_recommended_limit,
      req: addinfoMemo?.actual_recommended_request,
      nbalgoReq: nbalgoMemo?.request,
      nbalgoLimit: nbalgoMemo?.limit,
    });
    setAllocatedData({
      cpu: {
        request: cpuAllocatedReq,
        limit: cpuAllocatedLimit,
      },
      memory: {
        request: memoAllocatedReq,
        limit: memoAllocatedLimit,
      },
    });
    setUpdatedData({
      cpu: {
        request: cpuRecommReq,
        limit: cpuRecommLimit,
      },
      memory: {
        request: memoryRecommReq,
        limit: memoryRecommLimit,
      },
    });
    setAutoPilotData({
      ...autoOptimizeData,
    });
  }, [autoOptimizeData?.id]);

  useEffect(() => {
    const fetchSlackChannels = async () => {
      setIsLoadingSlackChannels(true);
      try {
        const platforms = 'slack';
        const res: any = await apiAccount.getNotificationChannelList(platforms);
        const channelOptions = res?.data?.data?.map((_item: any) => ({ label: _item.name, value: _item.id })) || [];
        setSlackChannelList(channelOptions);
      } finally {
        setIsLoadingSlackChannels(false);
      }
    };

    fetchSlackChannels();
    listGithubConfigurations();
  }, []);

  useEffect(() => {
    getWorkloadDeploymentForSelectedRightSize(autoPilotData);
  }, [autoPilotData]);

  // Also check when selectedApplications changes (for Auto Optimize page)
  useEffect(() => {
    if (selectedApplications && selectedApplications.length > 0) {
      const firstApp = selectedApplications[0];
      if (firstApp?.namespace && firstApp?.name) {
        fetchWorkloadAnnotations(firstApp.namespace, firstApp.name, firstApp.kind || 'Deployment');
      }
    }
  }, [selectedApplications]);

  const fetchWorkloadAnnotations = async (namespace: string, name: string, kind: string) => {
    try {
      const res = await k8sApi.getK8sWorkload(1, 0, {
        accountId: selectedCluster?.value,
        namespaceName: namespace,
        workloadName: name,
        workloadType: kind,
      });

      const workloads = res?.data?.k8s_workloads || [];
      if (workloads && workloads.length == 1) {
        const workload = workloads[0];
        const annotations = workload.meta?.config?.annotations || {};

        // Check k8s annotations first
        const filteredKeys = Object.keys(annotations).filter((_key) => _key.startsWith(CI_PREFIX));
        if (filteredKeys && filteredKeys.length > 0) {
          const filteredObject: { [key: string]: any } = {};
          filteredKeys.forEach((_key) => {
            filteredObject[_key] = annotations[_key];
          });
          setSelectedWorkloadAnnotations(filteredObject);
          return;
        }

        // Fallback to cloud_resource_attributes for manual CI configuration
        if (workload.cloud_resource_id) {
          const attributes = await k8sApi.getResourceAttributes(workload.cloud_resource_id);
          const manualConfig: { [key: string]: any } = {};
          attributes.forEach((attr: { name: string; value: string }) => {
            if (attr.name.startsWith(CI_PREFIX)) {
              manualConfig[attr.name] = attr.value;
            }
          });
          if (Object.keys(manualConfig).length > 0) {
            setSelectedWorkloadAnnotations(manualConfig);
            return;
          }
        }

        setSelectedWorkloadAnnotations({});
      }
    } catch (error) {
      console.error('Error fetching workload annotations:', error);
    }
  };

  const getWorkloadDeploymentForSelectedRightSize = (_data: any) => {
    if (_data?.data?.cloud_resourse?.meta?.namespace && _data?.data?.cloud_resourse?.meta?.controller) {
      k8sApi
        .getK8sWorkload(1, 0, {
          accountId: _data?.accountId ?? _data?.account_id ?? selectedCluster?.value,
          namespaceName: _data?.data?.cloud_resourse?.meta?.namespace,
          workloadName: _data?.data?.cloud_resourse?.meta?.controller,
          workloadType: _data?.data?.cloud_resourse?.meta?.controllerKind || 'Deployment',
        })
        .then(async (res) => {
          const workloads = res?.data?.k8s_workloads || [];
          if (workloads && workloads.length == 1) {
            const workload = workloads[0];
            const annotations = workload.meta?.config?.annotations || {};

            // Check k8s annotations first
            const filteredKeys = Object.keys(annotations).filter((_key) => _key.startsWith(CI_PREFIX));
            if (filteredKeys && filteredKeys.length > 0) {
              const filteredObject: { [key: string]: any } = {};
              filteredKeys.forEach((_key) => {
                filteredObject[_key] = annotations[_key];
              });
              setSelectedWorkloadAnnotations(filteredObject);
              return;
            }

            // Fallback to cloud_resource_attributes for manual CI configuration
            if (workload.cloud_resource_id) {
              try {
                const attributes = await k8sApi.getResourceAttributes(workload.cloud_resource_id);
                const manualConfig: { [key: string]: any } = {};
                attributes.forEach((attr: { name: string; value: string }) => {
                  if (attr.name.startsWith(CI_PREFIX)) {
                    manualConfig[attr.name] = attr.value;
                  }
                });
                if (Object.keys(manualConfig).length > 0) {
                  setSelectedWorkloadAnnotations(manualConfig);
                  return;
                }
              } catch (error) {
                console.error('Error fetching resource attributes:', error);
              }
            }

            setGithubRepoName('');
            setSelectedWorkloadAnnotations({});
          }
        })
        .catch((err) => {
          console.error(err);
        });
    }
  };

  const listGithubConfigurations = () => {
    apiIntegrations
      .listTicketConfigurationsByTool({
        status: 'enabled',
        tool: 'github',
      })
      .then((res: any) => {
        if (res && res?.data?.length > 0) {
          setGithubRepos(res?.data.map((g: { name: string }) => g.name));
        }
      })
      .catch((err) => {
        console.error(err);
      });
  };

  const handleSelectedAlgo = (buttonId: any, buttonValue: any) => {
    setSelectedButtons((prevSelectedButtons) => ({
      ...prevSelectedButtons,
      algo: buttonId,
    }));
    setAlgo(buttonValue || algo);
    updateDataBasedOnButtonValueForCpu(buttonValue);
  };

  const handleSelectedBuffer = (buttonId: any, buttonValue: any) => {
    setSelectedButtons((prevSelectedButtons) => ({
      ...prevSelectedButtons,
      buffer: buttonId,
    }));
    setBuffer(buttonValue || buffer);
    updateDataBasedOnButtonValueForCpu(buttonValue);
  };

  const handleSelectedMemoryBuffer = (buttonId: any, buttonValue: any) => {
    setSelectedButtons(buttonId);
    setSelectedButtons((prevSelectedButtons) => ({
      ...prevSelectedButtons,
      memBuffer: buttonId,
    }));
    setMemBuffer(buttonValue);
    updateDataBasedOnButtonValueForMemory(buttonValue);
  };

  const handleSelectedMemoryAlgo = (buttonId: any, buttonValue: any) => {
    setSelectedButtons(buttonId);
    setSelectedButtons((prevSelectedButtons) => ({
      ...prevSelectedButtons,
      memory: buttonId,
    }));
    setMemAlgo(buttonValue || memAlgo);
    updateDataBasedOnButtonValueForMemory(buttonValue);
  };
  const updateDataBasedOnButtonValueForCpu = (_value: any) => {
    const selectedKey = algo?.toLowerCase();

    switch (_value) {
      case 'NBALGO': {
        const parsedNbalgo = parseFloat(additionalCpuInfo.nbalgo);
        setUpdatedData((prevData: UpdatedDataType) => ({
          ...prevData,
          cpu: {
            ...prevData.cpu,
            request: !isNaN(parsedNbalgo) ? parsedNbalgo.toFixed(2) : '0.00',
            limit: null,
          },
        }));
        break;
      }
      case 'P99': {
        const parsedP99 = parseFloat(additionalCpuInfo.p99);
        setUpdatedData((prevData: UpdatedDataType) => ({
          ...prevData,
          cpu: {
            ...prevData.cpu,
            request: !isNaN(parsedP99) ? parsedP99.toFixed(2) : '0.00',
            limit: null,
          },
        }));
        break;
      }
      case 'P97': {
        const parsedP97 = parseFloat(additionalCpuInfo.p97);
        setUpdatedData((prevData: UpdatedDataType) => ({
          ...prevData,
          cpu: {
            ...prevData.cpu,
            request: !isNaN(parsedP97) ? parsedP97.toFixed(2) : '0.00',
            limit: null,
          },
        }));
        break;
      }
      case 'P95': {
        const parsedP95 = parseFloat(additionalCpuInfo.p95);
        setUpdatedData((prevData: UpdatedDataType) => ({
          ...prevData,
          cpu: {
            ...prevData.cpu,
            request: !isNaN(parsedP95) ? parsedP95.toFixed(2) : '0.00',
            limit: null,
          },
        }));
        break;
      }
      case 5: {
        const parsedSelectedKey = parseFloat(additionalCpuInfo[selectedKey]);
        setUpdatedData((prevData: UpdatedDataType) => ({
          ...prevData,
          cpu: {
            ...prevData.cpu,
            request: !isNaN(parsedSelectedKey) ? (parsedSelectedKey * 1.05).toFixed(2) : '0.00',
            limit: null,
          },
        }));
        break;
      }
      case 10: {
        const parsedSelectedKey = parseFloat(additionalCpuInfo[selectedKey]);
        setUpdatedData((prevData: UpdatedDataType) => ({
          ...prevData,
          cpu: {
            ...prevData.cpu,
            request: !isNaN(parsedSelectedKey) ? (parsedSelectedKey * 1.1).toFixed(2) : '0.00',
            limit: null,
          },
        }));
        break;
      }
      case 15: {
        const parsedSelectedKey = parseFloat(additionalCpuInfo[selectedKey]);
        setUpdatedData((prevData: UpdatedDataType) => ({
          ...prevData,
          cpu: {
            ...prevData.cpu,
            request: !isNaN(parsedSelectedKey) ? (parsedSelectedKey * 1.15).toFixed(2) : '0.00',
            limit: null,
          },
        }));
        break;
      }
      default:
        break;
    }
  };

  const updateDataBasedOnButtonValueForMemory = (_value: any) => {
    switch (_value) {
      case 0:
        setUpdatedData((prevData: UpdatedDataType) => ({
          ...prevData,
          memory: {
            ...prevData.memory,
            request: formatMemory(parseInt(additionalMemInfo.nbalgoReq), 'bytes', 'mb', false),
            limit: formatMemory(parseInt(additionalMemInfo.nbalgoLimit), 'bytes', 'mb', false),
          },
        }));
        break;
      case 5:
        setUpdatedData((prevData: UpdatedDataType) => ({
          ...prevData,
          memory: {
            ...prevData.memory,
            request: formatMemory(parseInt(additionalMemInfo.nbalgoReq) * 1.05, 'bytes', 'mb', false),
            limit: formatMemory(parseInt(additionalMemInfo.nbalgoLimit) * 1.05, 'bytes', 'mb', false),
          },
        }));
        break;
      case 10:
        setUpdatedData((prevData: UpdatedDataType) => ({
          ...prevData,
          memory: {
            ...prevData.memory,
            request: formatMemory(parseInt(additionalMemInfo.nbalgoReq) * 1.1, 'bytes', 'mb', false),
            limit: formatMemory(parseInt(additionalMemInfo.nbalgoLimit) * 1.1, 'bytes', 'mb', false),
          },
        }));
        break;
      case 15:
        setUpdatedData((prevData: UpdatedDataType) => ({
          ...prevData,
          memory: {
            ...prevData.memory,
            request: formatMemory(parseInt(additionalMemInfo.nbalgoReq) * 1.15, 'bytes', 'mb', false),
            limit: formatMemory(parseInt(additionalMemInfo.nbalgoLimit) * 1.15, 'bytes', 'mb', false),
          },
        }));
        break;
      case 20:
        setUpdatedData((prevData: UpdatedDataType) => ({
          ...prevData,
          memory: {
            ...prevData.memory,
            request: formatMemory(parseInt(additionalMemInfo.nbalgoReq) * 1.2, 'bytes', 'mb', false),
            limit: formatMemory(parseInt(additionalMemInfo.nbalgoLimit) * 1.2, 'bytes', 'mb', false),
          },
        }));
        break;
      default:
        break;
    }
  };

  const handleUpdateData = (data: any) => {
    const data1 = data;
    setUpdatedData(data1);
  };

  const handleTimeFrame = (next: string) => {
    setSelectedTimeFrame(next);
    if (next === 'Daily') {
      setIsDailyTimeFrameOpen(true);
      setIsWeeklyTimeFrameOpen(false);
      if (scheduleHours.length) setCronExpression(buildScheduleCron(scheduleHours, []));
    } else if (next === 'Weekly') {
      setIsWeeklyTimeFrameOpen(true);
      setIsDailyTimeFrameOpen(true);
      if (scheduleHours.length || scheduleDays.length) setCronExpression(buildScheduleCron(scheduleHours, scheduleDays));
    } else if (next === 'Cron Expression') {
      setIsWeeklyTimeFrameOpen(false);
      setIsDailyTimeFrameOpen(false);
    }
  };

  const updateCronJob = (value: string) => {
    setCronExpression(value);
  };

  const handleScheduleHours = (next: string[]) => {
    setScheduleHours(next);
    setCronExpression(buildScheduleCron(next, selectedTimeFrame === 'Weekly' ? scheduleDays : []));
  };

  const handleScheduleDays = (next: string[]) => {
    setScheduleDays(next);
    setCronExpression(buildScheduleCron(scheduleHours, next));
  };

  const handleCancel = () => {
    closeAutoPilotSingleConfigModal(false);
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
      jira: {
        formErrors: {},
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

    if (raisePullRequest && githubRepoName == '') {
      validate.gitops.message = 'Please select Github Repo name';
      valid = false;
    } else if (githubRepoName && Object.keys(selectedWorkloadAnnotations).length == 0) {
      validate.gitops.message = 'Please configure the annotation at Deployment';
      valid = false;
    }

    if (notificationData?.google_chat && !googleChatChannelName) {
      validate.notification.google_chat = 'Select Google Chat Channel';
      valid = false;
    }

    setDisplayErrorsDesc(validate);
    return valid;
  };

  const cleanupDateFormat = (date: Date | string | null | undefined) => {
    if (date == null || date == undefined) {
      return null;
    }

    let s = date;
    if (s instanceof Date) {
      s = s.toISOString();
    }

    if (s.includes('.')) {
      if (s.endsWith('Z')) {
        return s;
      }
      return s + 'Z';
    }

    if (s.endsWith('Z')) {
      return s.replaceAll('Z', '.000Z');
    }
    return s + '.000Z';
  };

  const handleCreateAutoPilotRule = () => {
    const endError = getEndDateError(selectedDate?.endDate, selectedDate?.startDate, autoOptimizeData?.id ? autoOptimizeData?.end_at : null);
    setEndDateError(endError);
    if (endError) {
      snackbar.error(endError);
      return;
    }

    setShowCronError(true);
    if (cronError) {
      snackbar.error(cronError);
      return;
    }

    if (!validateAutoPilotRequest()) {
      return;
    }

    if (createTicket) {
      if (Object.keys(displayErrorsDesc.jira.formErrors).length > 0) {
        snackbar.error(`Fill the required fields to create Jira ticket- ${Object.keys(displayErrorsDesc.jira.formErrors)}`);
        return;
      }
    }

    setShowThresholdErrors(true);
    const thresholdError = Object.values(thresholdErrors).find(Boolean);
    if (thresholdError) {
      snackbar.error(thresholdError);
      return;
    }

    if (selectedApplications?.length == 0) {
      snackbar.error('Please select Namespace & Application');
      return;
    }

    if (setIsLoading) {
      setIsLoading(true);
    }
    const data: any = {
      account_id: autoPilotData?.accountId ?? autoPilotData?.account_id ?? selectedCluster?.value,
      category: 'vertical_rightsize',
      resource_filter: selectedApplications,
      auto_optimize_config: {
        cpu: {
          algo: algo,
          buffer_pct: buffer,
          trigger: {
            change_pct: minCPU,
            max_change_pct: maxCPU,
          },
        },
        memory: {
          algo: memAlgo,
          unit: 'GB',
          buffer_pct: memBuffer,
          trigger: {
            change_pct: minMemory,
            max_change_pct: maxMemory,
          },
        },
        in_place: inPlace,
      },
      schedule: {
        frequency: normalizeCron(cronExpression) || '0 * * * *',
        start_date: cleanupDateFormat(selectedDate?.startDate?.toISOString() ?? new Date()),
        end_date: cleanupDateFormat(selectedDate?.endDate?.toISOString() ?? null),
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
      dryrun: dryRunData,
      require_approval: requireApproval,
      gitops: {
        enabled: githubRepoName != '',
        repository_name: githubRepoName,
        resize_policy: resizePolicyMode,
      },
      ticket_config: createTicketData,
    };
    if (!autoOptimizeData.id) {
      k8sApi
        .singleConfigAuotPilot(data)
        .then((res) => {
          setIsLoading(false);
          if (res?.errors) {
            snackbar.error('Error - ' + res?.errors[0]?.message);
          } else {
            snackbar.success('Auto Optimize Rule Created Successfully');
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
              jira: {
                formErrors: {},
              },
            });
            setMSChannelName('');
            setMsTeamName('');
            setSlackChannelName('');
            handleCancel();
          }
        })
        .catch((error) => {
          console.error('Error in singleConfigAuotPilot:', error);
        })
        .finally(() => {
          setIsLoading(false);
        });
    } else {
      data.id = autoOptimizeData.id;
      apiAutoPlaybook
        .singleConfigUpdateAuotPilot(data)
        .then((res) => {
          setIsLoading(false);
          if (res?.errors) {
            snackbar.error('Error - ' + res?.errors[0]?.message);
          } else {
            snackbar.success('Auto Optimize Rule Updated Successfully');
            closeAutoPilotSingleConfigModal(true);
            if (listAutoPilot) {
              listAutoPilot();
            }
          }
        })
        .catch((error) => {
          console.error('Error in singleConfigUpdateAuotPilot:', error);
        })
        .finally(() => {
          setIsLoading(false);
        });
    }
  };

  interface AutoPilotButton {
    label: string;
    backgroundColor: string;
    onClick: () => void;
    isDisabled?: boolean;
  }

  const autoPilotSingleConfigButton: AutoPilotButton[] = [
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

  const handleStartDateEndDate = (type: string, date: Dayjs | null) => {
    if (type == 'start') {
      setSelectedDate((prevState) => ({
        endDate: prevState.endDate,
        startDate: date,
      }));
    } else if (type == 'end') {
      setEndDateError('');
      setSelectedDate((prevState) => ({
        startDate: prevState.startDate,
        endDate: date,
      }));
    }
  };

  const afterGoLive = goLiveNotice({ ...autoOptimizeData, status: 'Active', attributes: { require_approval: requireApproval } });

  const handleChildComponentChange = (value: any, type: string) => {
    switch (type) {
      case 'applications':
        setSelectedApplications(JSON.parse(value));
        break;
      case 'all-applications-check':
        setSelectedApplications(JSON.parse(value));
        break;
      case 'all-applications-uncheck':
        setSelectedApplications([]);
        break;
      case 'namespace':
        setSelectedApplications(selectedApplications.filter((app: any) => value.includes(app.namespace)));
        setSelectedNamespaces(value);
        break;
      case 'cluster':
        setSelectedAccountId(value);
        setSelectedNamespaces([]);
        setSelectedApplications([]);
        break;
    }
  };

  const filterDataFromTicketForm = (data: any) => {
    const cloneObj: any = JSON.parse(JSON.stringify(data.formData));
    delete cloneObj.assignee;

    const fields = data.selectedIssueTypeTicketMetadata?.[0]?.fields;

    if (fields) {
      Object.entries(fields).forEach(([key, value]: [string, any]) => {
        if (value && value.type === 'datepicker') {
          cloneObj[key] = cloneObj[key] ? new Date(cloneObj[key]).toISOString().split('T')[0] : new Date().toISOString().split('T')[0];
        } else if (value && value.type === 'datetime') {
          cloneObj[key] = cloneObj[key] ? new Date(cloneObj[key]).toISOString() : new Date().toISOString();
        }
      });
    }

    setCreateTicketData((prev: any) => ({
      ...prev, // Best practice: keep other fields safe

      // FIX 1: Add fallback for configuration_id
      configuration_id: data?.selectedConfig?.id ?? prev?.configuration_id,

      // FIX 2: Fix casing (project_key) and keep fallback
      project_key: data?.selectedProject?.key ?? prev?.project_key,

      source: 'kubernetes',

      // FIX 3: Ensure fallback uses the correct casing used in state
      ticket_type: data?.selectedIssueType ?? prev?.ticket_type,
      severity: data?.formData?.severity ?? prev?.severity,
      description: data?.ticketDetails?.description ?? prev?.description,
      assignee: data?.formData?.assignee ?? prev?.assignee,

      platform: 'jira',
      additional_fields: cloneObj,
      enabled: true,
    }));
    setDisplayErrorsDesc((prev: any) => ({
      ...prev,
      jira: {
        formErrors: data.formErrors,
      },
    }));
  };

  return (
    <Box>
      <RunbookTargetResource
        selectedCluster={selectedCluster}
        selectedApplications={selectedApplications}
        selectedNamespace={selectedNamespaces}
        multipleNamespace
        reviewRunbook={reviewAutoOptimize}
        handleChildComponentChange={handleChildComponentChange}
        hideTabs
        clusterOptions={isExistingConfig ? undefined : accountOptions}
      />
      {autoOptimizeNotice(autoOptimizeData?.data) && (
        <Box sx={{ mt: ds.space[4] }}>
          <Banner id='auto-optimize-prod-dependents' surface='section' tone='info' message={autoOptimizeNotice(autoOptimizeData?.data)} />
        </Box>
      )}
      <Box sx={{ display: 'flex', gap: ds.space[4], marginTop: ds.space[4] }}>
        <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[5] }}>
          <VerticalAutopPilotForm
            handleUpdateData={handleUpdateData}
            handleSelectedAlgo={handleSelectedAlgo}
            handleSelectedBuffer={handleSelectedBuffer}
            handleSelectedMemoryBuffer={handleSelectedMemoryBuffer}
            handleSelectedMemoryAlgo={handleSelectedMemoryAlgo}
            data={updatedData}
            currentData={allocatedData}
            activeButton={selectedButtons}
            additionalInfoCPUAndMem={{ cpuInfo: additionalCpuInfo, memInfo: additionalMemInfo }}
            isDisable={true}
            reviewAutoOptimize={reviewAutoOptimize}
            handleInputChange={() => {}}
          />
          <Box
            sx={{
              borderRadius: ds.radius.sm,
              borderTop: `1px solid ${ds.blue[200]}`,
              background: ds.blue[100],
              padding: `${ds.space[2]} ${ds.space[4]}`,
              marginTop: ds.space.mul(0, 15),
            }}
          >
            <Box>
              <Typography sx={{ color: ds.brand[500], fontSize: 'var(--ds-text-title)', fontWeight: ds.weight.semibold }}>
                {'Trigger Thresholds'}
              </Typography>
              <Typography sx={{ color: ds.gray[400], fontSize: 'var(--ds-text-small)', fontWeight: ds.weight.regular }}>
                <b>Minimum Change - </b> Do not trigger Change if the percent difference is less than the Minimum Change
                <br />
              </Typography>
              <Typography sx={{ color: ds.gray[400], fontSize: 'var(--ds-text-small)', fontWeight: ds.weight.regular }}>
                <b>Maximum Change - </b> Do not trigger Change if the percent difference is more than the Maximum Change
                <br />
              </Typography>
            </Box>
          </Box>
          <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[4], my: ds.space.mul(0, 15) }}>
            <Box sx={{ display: 'flex', gap: ds.space[4], flexDirection: 'row' }}>
              <Box sx={{ flex: 1 }}>
                <Box sx={{ mb: ds.space.mul(0, 5), borderLeft: `2px solid ${ds.yellow[500]}`, padding: `0 ${ds.space.mul(0, 5)}` }}>
                  <Typography sx={{ fontSize: 'var(--ds-text-body-lg)', color: ds.brand[500], fontWeight: ds.weight.semibold }}>CPU</Typography>
                </Box>
                <Box
                  sx={{
                    borderRadius: ds.radius.lg,
                    border: `1px solid ${ds.gray[200]}`,
                    padding: ds.space[4],
                    gap: ds.space.mul(0, 5),
                  }}
                >
                  <Grid container spacing={2}>
                    <Grid item xs={6}>
                      <Box sx={{ maxWidth: ds.space.mul(0, 55) }}>
                        <Typography
                          sx={{ color: ds.gray[600], fontSize: 'var(--ds-text-small)', fontWeight: ds.weight.regular, mb: ds.space.mul(0, 3) }}
                        >
                          Minimum Change
                        </Typography>
                        <Input
                          suffix='%'
                          size='sm'
                          value={isNaN(minCPU) ? '' : String(minCPU)}
                          error={showThresholdErrors ? thresholdErrors.minCPU : undefined}
                          type='number'
                          onChange={(value) => {
                            if (value != null && value != undefined && !isNaN(Number(value))) {
                              setMinCPU(parseInt(value));
                            }
                          }}
                          onKeyDown={(e) => {
                            if (e.key === '-') {
                              e.preventDefault();
                            }
                          }}
                          disabled={reviewAutoOptimize}
                        />
                      </Box>
                    </Grid>
                    <Grid item xs={6}>
                      <Box sx={{ maxWidth: ds.space.mul(0, 55) }}>
                        <Typography
                          sx={{ color: ds.gray[600], fontSize: 'var(--ds-text-small)', fontWeight: ds.weight.regular, mb: ds.space.mul(0, 3) }}
                        >
                          Maximum Change
                        </Typography>
                        <Input
                          suffix='%'
                          size='sm'
                          value={isNaN(maxCPU) ? '' : String(maxCPU)}
                          error={showThresholdErrors ? thresholdErrors.maxCPU : undefined}
                          type='number'
                          onChange={(value) => {
                            if (value != null && value != undefined && !isNaN(Number(value))) {
                              setMaxCPU(parseInt(value));
                            }
                          }}
                          onKeyDown={(e) => {
                            if (e.key === '-') {
                              e.preventDefault();
                            }
                          }}
                          disabled={reviewAutoOptimize}
                        />
                      </Box>
                    </Grid>
                  </Grid>
                </Box>
              </Box>
              <Box sx={{ flex: 1 }}>
                <Box sx={{ mb: ds.space.mul(0, 5), borderLeft: `2px solid ${ds.yellow[500]}`, padding: `0 ${ds.space.mul(0, 5)}` }}>
                  <Typography sx={{ fontSize: 'var(--ds-text-body-lg)', color: ds.brand[500], fontWeight: ds.weight.semibold }}>Memory</Typography>
                </Box>
                <Box
                  sx={{
                    borderRadius: ds.radius.lg,
                    border: `1px solid ${ds.gray[200]}`,
                    padding: ds.space[4],
                    gap: ds.space.mul(0, 5),
                  }}
                >
                  <Grid container spacing={2}>
                    <Grid item xs={6}>
                      <Box sx={{ maxWidth: ds.space.mul(0, 55) }}>
                        <Typography
                          sx={{ color: ds.gray[600], fontSize: 'var(--ds-text-small)', fontWeight: ds.weight.regular, mb: ds.space.mul(0, 3) }}
                        >
                          Minimum Change
                        </Typography>
                        <Input
                          suffix='%'
                          size='sm'
                          value={isNaN(minMemory) ? '' : String(minMemory)}
                          error={showThresholdErrors ? thresholdErrors.minMemory : undefined}
                          type='number'
                          onChange={(value) => {
                            if (value != null && value != undefined && !isNaN(Number(value))) {
                              setMinMemory(parseInt(value));
                            }
                          }}
                          onKeyDown={(e) => {
                            if (e.key === '-') {
                              e.preventDefault();
                            }
                          }}
                          disabled={reviewAutoOptimize}
                        />
                      </Box>
                    </Grid>
                    <Grid item xs={6}>
                      <Box sx={{ maxWidth: ds.space.mul(0, 55) }}>
                        <Typography
                          sx={{ color: ds.gray[600], fontSize: 'var(--ds-text-small)', fontWeight: ds.weight.regular, mb: ds.space.mul(0, 3) }}
                        >
                          Maximum Change
                        </Typography>
                        <Input
                          suffix='%'
                          size='sm'
                          value={isNaN(maxMemory) ? '' : String(maxMemory)}
                          error={showThresholdErrors ? thresholdErrors.maxMemory : undefined}
                          type='number'
                          onChange={(value) => {
                            if (value != null && value != undefined) {
                              setMaxMemory(parseInt(value));
                            }
                          }}
                          onKeyDown={(e) => {
                            if (e.key === '-') {
                              e.preventDefault();
                            }
                          }}
                          disabled={reviewAutoOptimize}
                        />
                      </Box>
                    </Grid>
                  </Grid>
                </Box>
              </Box>
            </Box>
          </Box>
          <Box
            sx={{
              borderRadius: `${ds.radius.sm} ${ds.radius.sm} 0 0`,
              borderTop: `1px solid ${ds.blue[200]}`,
              background: ds.blue[100],
              padding: `${ds.space[2]} ${ds.space[4]}`,
              marginTop: ds.space.mul(0, 10),
            }}
          >
            <Typography sx={{ color: ds.brand[500], fontSize: 'var(--ds-text-title)', fontWeight: ds.weight.semibold }}>
              {'Schedule Optimization'}
            </Typography>
            <Typography sx={{ color: ds.gray[400], fontSize: 'var(--ds-text-small)', fontWeight: ds.weight.regular }}>
              Cron Schedule follow UTC timezone
            </Typography>
          </Box>
          <Box sx={{ display: 'flex', justifyContent: 'space-between', marginTop: ds.space.mul(0, 5) }}>
            <Box sx={{ display: 'flex', gap: ds.space[3], alignItems: 'end' }}>
              <ToggleGroup
                selection='single'
                size='md'
                ariaLabel='Schedule timeframe'
                value={selectedTimeFrame}
                onChange={handleTimeFrame}
                options={buttonConfiguration.timeButtonConfigs.timeFrame.map((b) => ({
                  value: b.label,
                  label: b.label,
                  disabled: reviewAutoOptimize,
                }))}
              />
            </Box>
          </Box>
          <Box>
            <TimeHeader title='Cron Expression' subtitle='Leave empty to run every hour.' />
            <Box sx={{ width: ds.space.mul(0, 75) }}>
              <Input
                size='sm'
                value={cronExpression}
                name='updateCron'
                onChange={updateCronJob}
                error={showCronError ? cronError : undefined}
                disabled={reviewAutoOptimize}
              />
            </Box>
          </Box>
          <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[5], marginTop: ds.space.mul(0, 5) }}>
            {isDailyTimeFrameOpen && (
              <Box>
                <TimeHeader title='Daily' subtitle=' Actions can be scheduled for one or more hours each day' />
                <Box sx={{ width: ds.space.mul(0, 115) }}>
                  <Select
                    id='auto-optimize-schedule-hours'
                    multiple
                    size='sm'
                    popoverWidth={ds.space.mul(0, 130)}
                    placeholder='Select hours'
                    value={scheduleHours}
                    onChange={handleScheduleHours}
                    options={buttonConfiguration.timeButtonConfigs.daily.map((b) => ({ value: b.id, label: b.label }))}
                    disabled={reviewAutoOptimize}
                  />
                </Box>
              </Box>
            )}
            {isWeeklyTimeFrameOpen && (
              <Box>
                <TimeHeader title='Weekly' subtitle='Which day of the week' />
                <ToggleGroup
                  selection='multiple'
                  size='sm'
                  ariaLabel='Weekly days'
                  value={scheduleDays}
                  onChange={handleScheduleDays}
                  options={buttonConfiguration.timeButtonConfigs.weekly.map((b) => ({
                    value: b.id,
                    label: b.label,
                    disabled: reviewAutoOptimize,
                  }))}
                />
              </Box>
            )}
            <Box sx={{ display: 'flex', gap: ds.space[3] }}>
              <Box sx={{ flex: 1 }}>
                <CustomDateTimePicker
                  id='auto-optimize-start-date'
                  label='Start Date'
                  value={selectedDate?.startDate || dayjs()}
                  onChange={(next: Dayjs | null) => handleStartDateEndDate('start', next)}
                  views={['day', 'hours', 'minutes']}
                  minDate={dayjs(new Date())}
                  minDateTime={undefined}
                  maxDateTime={undefined}
                  componentsProps={undefined}
                  disabled
                  size='sm'
                />
              </Box>
              <Box sx={{ flex: 1 }}>
                <CustomDateTimePicker
                  id='auto-optimize-end-date'
                  label='End Date'
                  value={selectedDate?.endDate}
                  onChange={(next: Dayjs | null) => handleStartDateEndDate('end', next)}
                  error={endDateError}
                  views={['day', 'hours', 'minutes']}
                  minDate={dayjs(new Date())}
                  minDateTime={undefined}
                  maxDateTime={undefined}
                  componentsProps={undefined}
                  disabled={reviewAutoOptimize}
                  size='sm'
                />
              </Box>
            </Box>
          </Box>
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
                checked={raisePullRequest}
                onChange={(event) => setRaisePullRequest(event.target.checked)}
                name='raisePullRequest'
                size='md'
                disabled={Object.keys(selectedWorkloadAnnotations).length === 0 || reviewAutoOptimize}
                aria-label='Raise Git Pull Request'
              />
              <Typography sx={{ color: ds.brand[500], fontSize: 'var(--ds-text-title)', fontWeight: ds.weight.semibold }}>
                {'Raise Git Pull Request'}
              </Typography>
              {Object.keys(selectedWorkloadAnnotations).length == 0 && (
                <Tooltip title='Cannot enable Raise Git Pull Request. Please configure the required annotations at Deployment.'>
                  <Box sx={{ cursor: 'pointer', display: 'flex', alignItems: 'center' }}>
                    <SafeIcon src={infoIcon} alt='info' width={20} height={20} />
                  </Box>
                </Tooltip>
              )}
            </Box>
            {Object.keys(selectedWorkloadAnnotations).length === 0 && (
              <Box sx={{ marginTop: ds.space[2] }}>
                <Typography sx={{ color: ds.brand[500], fontSize: 'var(--ds-text-small)', fontWeight: ds.weight.regular }}>
                  The following annotations are required at Deployment:
                </Typography>
                <ul>
                  {requestAnnotations.map((_value) => (
                    <li key={_value}>
                      <Typography sx={{ fontSize: 'var(--ds-text-small)', fontWeight: ds.weight.semibold }}>{_value}</Typography>
                    </li>
                  ))}
                </ul>
              </Box>
            )}
          </Box>
          {raisePullRequest && selectedWorkloadAnnotations && Object.keys(selectedWorkloadAnnotations).length > 0 ? (
            <ul>
              {Object.entries(selectedWorkloadAnnotations).map(([_key, value]) => (
                <li key={_key}>
                  <span>{`${_key}: ${value}`}</span>
                </li>
              ))}
            </ul>
          ) : null}
          {raisePullRequest && Object.keys(selectedWorkloadAnnotations).length > 0 ? (
            <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space.mul(0, 5) }}>
              <Box sx={{ display: 'flex', alignItems: 'center', gap: ds.space[4], minWidth: ds.space.mul(0, 115) }}>
                <Select
                  id='github-repo-name'
                  label='Repo Name'
                  value={githubRepoName}
                  options={(githubRepos || []).map((name: string) => ({ value: name, label: name }))}
                  onChange={(next) => {
                    setGithubRepoName(next ?? '');
                    setDisplayErrorsDesc((prev) => ({
                      ...prev,
                      gitops: {
                        message: '',
                      },
                    }));
                  }}
                  disabled={reviewAutoOptimize}
                  error={displayErrorsDesc.gitops.message || undefined}
                  minWidth={ds.space.mul(0, 115)}
                  placeholder='Select repo'
                />
              </Box>
              <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[1], minWidth: ds.space.mul(0, 115) }}>
                <Select
                  id='resize-policy'
                  label='In-place resize policy'
                  value={resizePolicyMode}
                  options={[
                    { value: 'in-place', label: 'In-place — resize without restart (CPU & memory)' },
                    { value: 'restart-memory', label: 'Restart container on memory change' },
                    { value: 'disabled', label: "Don't configure (apply on next rollout)" },
                  ]}
                  onChange={(next) => setResizePolicyMode(next ?? 'in-place')}
                  disabled={reviewAutoOptimize}
                  minWidth={ds.space.mul(0, 115)}
                />
                <Typography sx={{ color: ds.gray[400], fontSize: 'var(--ds-text-small)', fontWeight: ds.weight.regular }}>
                  Adds a resizePolicy to the PR so future pods resize without a restart on Kubernetes 1.35+.
                </Typography>
              </Box>
            </Box>
          ) : null}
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
                checked={dryRunData}
                onChange={(event) => {
                  setDryRunData(event.target.checked);
                  if (event.target.checked) {
                    setRequireApproval(false);
                  }
                }}
                name='dryRun'
                size='md'
                disabled={reviewAutoOptimize}
                aria-label='Dry Run'
              />
              <Typography sx={{ color: ds.brand[500], fontSize: 'var(--ds-text-title)', fontWeight: ds.weight.semibold }}>{'Dry Run'}</Typography>
            </Box>
            <Typography sx={{ color: ds.gray[400], fontSize: 'var(--ds-text-small)', fontWeight: ds.weight.regular }}>
              Instead of applying Recommendations, Log changes
            </Typography>
            {autoOptimizeData?.status === 'Dryrun' && !dryRunData && (
              <Banner tone={afterGoLive.tone as 'info' | 'warning'} message={afterGoLive.message} surface='section' />
            )}
          </Box>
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
                disabled={reviewAutoOptimize || dryRunData}
                aria-label='Require approval'
              />
              <Typography sx={{ color: ds.brand[500], fontSize: 'var(--ds-text-title)', fontWeight: ds.weight.semibold }}>
                {'Require approval'}
              </Typography>
            </Box>
            <Typography sx={{ color: ds.gray[400], fontSize: 'var(--ds-text-small)', fontWeight: ds.weight.regular }}>
              {dryRunData
                ? 'Not needed for a dry run, which applies nothing.'
                : 'Each run lists its planned changes under Approvals and applies them only after an account editor approves.'}
            </Typography>
          </Box>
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
                checked={inPlace}
                onChange={(event) => setInPlace(event.target.checked)}
                name='inPlaceResize'
                size='md'
                disabled={reviewAutoOptimize}
                aria-label='In-place resize'
              />
              <Typography sx={{ color: ds.brand[500], fontSize: 'var(--ds-text-title)', fontWeight: ds.weight.semibold }}>
                {'In-place resize (zero-downtime)'}
              </Typography>
            </Box>
            <Typography sx={{ color: ds.gray[400], fontSize: 'var(--ds-text-small)', fontWeight: ds.weight.regular }}>
              When applying directly, resize pods without a restart on Kubernetes 1.35+. Older clusters automatically fall back to a rolling restart.
            </Typography>
          </Box>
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
                checked={createTicket}
                onChange={(event) => {
                  setCreateTicket(event.target.checked);
                  if (!event.target.checked) {
                    setCreateTicketData({});
                  }
                }}
                name='createJiraTicket'
                size='md'
                disabled={reviewAutoOptimize}
                aria-label='Create Jira Ticket'
              />
              <Typography sx={{ color: ds.brand[500], fontSize: 'var(--ds-text-title)', fontWeight: ds.weight.semibold }}>
                {'Create Jira Ticket'}
              </Typography>
            </Box>
            {createTicket && (
              <TicketFormSection
                ticketData={{
                  ...createTicketData,
                  // Helper to ensure child finds the ID if it looks for selectedConfig.id
                  selectedConfig: { id: createTicketData?.configuration_id },
                  projectKey: createTicketData?.project_key,
                  ticketType: createTicketData?.ticket_type,
                  // Pass the raw fields for the child to run reverseProcessing
                  additionalFields: createTicketData?.additional_fields,
                }}
                error={createTicketData?.error}
                onStateChange={(newState: any) => filterDataFromTicketForm(newState)}
                ignoreFields={['subject', 'description']}
                isEdit={true}
                forceValidate={true}
                viewOnlyMode={false}
                toolName={'jira'}
              />
            )}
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

VerticalAutoOptimizeSingleConfiguration.propTypes = {
  autoOptimizeData: PropTypes.object.isRequired,
  closeAutoPilotSingleConfigModal: PropTypes.func.isRequired,
  msTeamsData: PropTypes.array.isRequired,
  googleChannelList: PropTypes.array.isRequired,
  listAutoPilot: PropTypes.func,
  data: PropTypes.object,
  currentData: PropTypes.object.isRequired,
  additionalInfoCPUAndMem: PropTypes.object,
  isLoading: PropTypes.bool,
  setIsLoading: PropTypes.func,
  reviewAutoOptimize: PropTypes.bool,
  isMsTeamsLoading: PropTypes.bool,
  isGoogleChannelsLoading: PropTypes.bool,
};

export default VerticalAutoOptimizeSingleConfiguration;
