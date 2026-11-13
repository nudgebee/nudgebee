import {
  cloudBlackIcon,
  ouAws,
  ouAzure,
  AWSIcon,
  ouGoogle,
  ouK8s,
  ouSnowFlake,
  ouOpenAi,
  ouRelic,
  jiraIcon as JiraIcon,
  slackIcon as SlackIcon,
  SplunkIcon,
  SelfHostedIcon,
} from '@assets';

import { Box } from '@mui/material';
import PropTypes from 'prop-types';
import { ds } from '@utils/colors';

const PROVIDER_NAMES = {
  AWS: 'AWS',
  AZURE: 'Azure',
  GCP: 'GCP',
  K8S: 'Kubernetes',
  SELFHOSTED: 'Self-hosted',
};

const resolveIcon = (icon) => {
  if (typeof icon === 'function' || (typeof icon === 'object' && icon?.$$typeof)) return { src: icon, isComponent: true };
  if (icon?.default?.src) return { src: icon.default.src, isComponent: false };
  if (typeof icon === 'string') return { src: icon, isComponent: false };
  return null;
};

const CloudProviderIcon = ({ cloud_provider, height = ds.space.mul(0, 14), width = ds.space.mul(0, 14), sx = {} }) => {
  let resolved = null;

  const provider = cloud_provider?.toUpperCase();

  if (provider === 'AWS') {
    resolved = resolveIcon(AWSIcon) || resolveIcon(ouAws);
  } else if (provider === 'GCP') {
    resolved = resolveIcon(ouGoogle);
  } else if (provider === 'AZURE') {
    resolved = resolveIcon(ouAzure);
  } else if (provider === 'K8S') {
    resolved = resolveIcon(ouK8s);
  } else if (provider === 'SELFHOSTED') {
    resolved = resolveIcon(SelfHostedIcon);
  } else if (provider === 'SNOWFLAKE') {
    resolved = resolveIcon(ouSnowFlake);
  } else if (provider === 'OPENAI') {
    resolved = resolveIcon(ouOpenAi);
  } else if (provider === 'NEWRELIC') {
    resolved = resolveIcon(ouRelic);
  } else if (provider === 'JIRA') {
    resolved = resolveIcon(JiraIcon);
  } else if (provider === 'SLACK') {
    resolved = resolveIcon(SlackIcon);
  } else if (provider === 'SPLUNK_WEBHOOK' || provider === 'SPLUNK_OBSERVABILITY_PLATFORM') {
    resolved = resolveIcon(SplunkIcon);
  }

  if (!resolved) {
    resolved = resolveIcon(cloudBlackIcon);
  }

  const { src: Icon, isComponent } = resolved;

  if (isComponent) {
    return <Box component={Icon} sx={{ height, width, ...sx }} />;
  }

  return (
    <Box
      component='img'
      sx={{
        height,
        width,
        ...sx,
      }}
      alt={PROVIDER_NAMES[provider] || cloud_provider || 'cloud'}
      src={Icon}
    />
  );
};

CloudProviderIcon.propTypes = {
  cloud_provider: PropTypes.string.isRequired,
  height: PropTypes.string,
  width: PropTypes.string,
  sx: PropTypes.object,
};

export default CloudProviderIcon;
