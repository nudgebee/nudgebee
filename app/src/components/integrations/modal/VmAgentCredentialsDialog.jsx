import React, { useEffect, useState } from 'react';
import { Box, Typography, Grid } from '@mui/material';
import { Modal } from '@ui/Modal';
import { Chip } from '@ui/Chip';
import { Banner } from '@ui/Banner';
import { Link } from '@ui/Link';
import { ds } from 'src/utils/colors';
import CopyButton from '@shared/buttons/CopyButton';
import { useBrandingConfig } from '@hooks/useTenantBranding';
import { docsUrl } from '@lib/externalUrls';
import { resolveInstallSources } from '@lib/agentInstallSources';
import { ProgressLinear } from '@ui/ProgressLinear';
import apiKubernetes1 from '@api1/kubernetes1';
import { AGENT_CONNECTED } from '@components/integrations/pendingAgentInstall';

const AGENT_POLL_MS = 10000;
// Long enough to read the "Agent connected" banner before the dialog closes
// itself — matches the K8s install dialog, which gets the same treatment.
const CONNECTED_AUTO_CLOSE_MS = 2500;

const VmAgentCredentialsDialog = ({ open, onClose, accessKey, accessSecret, accountId }) => {
  const brandingConfig = useBrandingConfig();
  const { relayUrl, signingPublicKey } = brandingConfig;
  const { foragerScriptBase, foragerDownloadUrl, foragerImage, foragerChart, foragerChartImageRepository } = resolveInstallSources(brandingConfig);
  const [deployMethod, setDeployMethod] = useState('script');
  // 'checking' → 'waiting' → 'connected', or 'shared' when the account already
  // had a connected agent. The relay records one connection status per account
  // and agent type, not per agent, so once any forager on the account is
  // connected this dialog cannot tell whether the new one is too.
  const [agentPhase, setAgentPhase] = useState('checking');

  useEffect(() => {
    if (!open || !accountId || !accessKey || !accessSecret) {
      setAgentPhase('checking');
      return undefined;
    }
    let cancelled = false;
    let timer;
    let isFirstCheck = true;
    setAgentPhase('checking');
    const check = async () => {
      const res = await apiKubernetes1.listK8sAccAgentHealth(accountId, 'proxy');
      if (cancelled) {
        return;
      }
      // The client resolves failures instead of throwing. A failed read says
      // nothing about the agent, so retry without spending the first check —
      // otherwise an agent that was already connected would read as the new one.
      const agents = res?.data?.data?.agent;
      if (!Array.isArray(agents) || res?.data?.errors?.length) {
        console.error('VmAgentCredentialsDialog: agent health check failed', { accountId, errors: res?.data?.errors || res?.message });
        timer = setTimeout(check, AGENT_POLL_MS);
        return;
      }
      const connected = agents.some((row) => row?.status === AGENT_CONNECTED);
      if (connected) {
        setAgentPhase(isFirstCheck ? 'shared' : 'connected');
        return;
      }
      isFirstCheck = false;
      setAgentPhase('waiting');
      timer = setTimeout(check, AGENT_POLL_MS);
    };
    check();
    return () => {
      cancelled = true;
      clearTimeout(timer);
    };
  }, [open, accountId, accessKey, accessSecret]);

  // Not 'shared': that phase can't confirm the *new* agent connected, so it
  // stays open for the user to check the agent list themselves.
  useEffect(() => {
    if (!open || agentPhase !== 'connected') {
      return undefined;
    }
    const timer = setTimeout(onClose, CONNECTED_AUTO_CLOSE_MS);
    return () => clearTimeout(timer);
  }, [open, agentPhase, onClose]);

  if (!accessKey || !accessSecret) {
    return null;
  }

  const deployScript =
    deployMethod === 'script'
      ? `curl -fsSL ${foragerScriptBase}/install.sh | \\\n  sudo NB_ACCESS_KEY=${accessKey} \\\n  NB_ACCESS_SECRET=${accessSecret} \\\n  NB_RELAY_URL=${relayUrl} \\\n${
          signingPublicKey ? `  NB_SIGNING_PUBLIC_KEY=${signingPublicKey} \\\n` : ''
        }${foragerDownloadUrl ? `  NB_DOWNLOAD_URL=${foragerDownloadUrl} \\\n` : ''}  bash`
      : deployMethod === 'macos'
      ? `curl -fsSL ${foragerScriptBase}/install-macos.sh | \\\n  sudo NB_ACCESS_KEY='${accessKey}' \\\n  NB_ACCESS_SECRET='${accessSecret}' \\\n  NB_RELAY_URL='${relayUrl}' \\\n${
          signingPublicKey ? `  NB_SIGNING_PUBLIC_KEY='${signingPublicKey}' \\\n` : ''
        }${foragerDownloadUrl ? `  NB_DOWNLOAD_URL='${foragerDownloadUrl}' \\\n` : ''}  bash`
      : deployMethod === 'windows'
      ? `powershell -ExecutionPolicy Bypass -Command "& { $env:NB_ACCESS_KEY='${accessKey}'; $env:NB_ACCESS_SECRET='${accessSecret}'; $env:NB_RELAY_URL='${relayUrl}'${
          signingPublicKey ? `; $env:NB_SIGNING_PUBLIC_KEY='${signingPublicKey}'` : ''
        }${foragerDownloadUrl ? `; $env:NB_DOWNLOAD_URL='${foragerDownloadUrl}'` : ''}; iwr -useb ${foragerScriptBase}/install.ps1 | iex }"`
      : deployMethod === 'docker'
      ? `docker run -d --name nudgebee-forager \\\n  -e NB_ACCESS_KEY=${accessKey} \\\n  -e NB_ACCESS_SECRET=${accessSecret} \\\n  -e NB_RELAY_URL=${relayUrl} \\\n${
          signingPublicKey ? `  -e NB_SIGNING_PUBLIC_KEY=${signingPublicKey} \\\n` : ''
        }  -v forager-data:/data \\\n  --restart unless-stopped \\\n  ${foragerImage}`
      : deployMethod === 'compose'
      ? `# docker-compose.yaml\nservices:\n  forager:\n    image: ${foragerImage}\n    restart: unless-stopped\n    environment:\n      - NB_ACCESS_KEY=${accessKey}\n      - NB_ACCESS_SECRET=${accessSecret}\n      - NB_RELAY_URL=${relayUrl}${
          signingPublicKey ? `\n      - NB_SIGNING_PUBLIC_KEY=${signingPublicKey}` : ''
        }\n      - NB_DATA_DIR=/data\n    volumes:\n      - forager-data:/data\n\nvolumes:\n  forager-data:`
      : deployMethod === 'helm'
      ? `helm install nudgebee-forager \\\n  ${foragerChart} \\\n  --set forager.accessKey=${accessKey} \\\n  --set forager.accessSecret=${accessSecret} \\\n  --set forager.relayURL=${relayUrl}${
          signingPublicKey ? ` \\\n  --set forager.signingPublicKey=${signingPublicKey}` : ''
        }${foragerChartImageRepository ? ` \\\n  --set image.repository=${foragerChartImageRepository}` : ''}`
      : '';

  const credentials = (
    <Grid container sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[4], mt: ds.space[2], mb: ds.space[2] }}>
      <Banner tone='warning' surface='section' message='Save these credentials now. The secret will not be shown again.' />
      {[
        { label: 'Access Key', value: accessKey },
        { label: 'Access Secret', value: accessSecret },
      ].map(({ label, value }) => (
        <Box key={label}>
          <Typography
            variant='body2'
            sx={{ fontSize: 'var(--ds-text-small)', color: ds.brand[500], mb: ds.space[1], fontWeight: 'var(--ds-font-weight-medium)' }}
          >
            {label}
          </Typography>
          <Box
            sx={{
              display: 'flex',
              alignItems: 'center',
              gap: ds.space[2],
              border: `1px solid ${ds.brand[200]}`,
              borderRadius: ds.radius.lg,
              p: ds.space[4],
            }}
          >
            <Typography sx={{ color: ds.brand[500], fontSize: 'var(--ds-text-body-lg)', wordBreak: 'break-all' }} variant='body1'>
              {value}
            </Typography>
            <CopyButton text={value} size='sm' />
          </Box>
        </Box>
      ))}
      <Box sx={{ mt: ds.space[2] }}>
        <Typography
          variant='body2'
          sx={{ fontSize: 'var(--ds-text-body)', color: ds.brand[500], fontWeight: 'var(--ds-font-weight-semibold)', mb: ds.space[2] }}
        >
          Deploy the Forager Agent
        </Typography>
        <Box sx={{ display: 'flex', gap: ds.space[1], mb: ds.space[3], flexWrap: 'wrap' }}>
          {[
            { key: 'script', label: 'Linux' },
            { key: 'macos', label: 'macOS' },
            { key: 'windows', label: 'Windows' },
            { key: 'docker', label: 'Docker' },
            { key: 'compose', label: 'Docker Compose' },
            { key: 'helm', label: 'Helm' },
          ].map(({ key, label }) => (
            <Chip key={key} variant='filter' size='sm' selected={deployMethod === key} onClick={() => setDeployMethod(key)}>
              {label}
            </Chip>
          ))}
        </Box>
        <Box sx={{ backgroundColor: 'var(--ds-gray-700)', borderRadius: ds.radius.sm, position: 'relative' }}>
          <Box sx={{ position: 'absolute', top: ds.space[1], right: ds.space[1] }}>
            <CopyButton text={deployScript} />
          </Box>
          <Box sx={{ p: ds.space[4], pr: ds.space.mul(0, 20), maxHeight: ds.space.mul(0, 110), overflowY: 'auto' }}>
            <Typography
              component='pre'
              sx={{
                color: 'var(--ds-brand-200)',
                fontSize: 'var(--ds-text-small)',
                fontFamily: ds.font.mono,
                whiteSpace: 'pre-wrap',
                wordBreak: 'break-all',
                m: 0,
                lineHeight: 1.6,
              }}
            >
              {deployMethod === 'script' && (
                <>
                  {`curl -fsSL ${foragerScriptBase}/install.sh | \\\n`}
                  {'  sudo '}
                  <span style={{ color: 'var(--ds-blue-300)' }}>{'NB_ACCESS_KEY'}</span>
                  {'='}
                  <span style={{ color: 'var(--ds-red-400)' }}>{accessKey}</span>
                  {' \\\n'}
                  <span style={{ color: 'var(--ds-blue-300)' }}>{'  NB_ACCESS_SECRET'}</span>
                  {'='}
                  <span style={{ color: 'var(--ds-red-400)' }}>{accessSecret}</span>
                  {' \\\n'}
                  <span style={{ color: 'var(--ds-blue-300)' }}>{'  NB_RELAY_URL'}</span>
                  {'='}
                  <span style={{ color: 'var(--ds-red-400)' }}>{relayUrl}</span>
                  {' \\\n'}
                  {signingPublicKey && (
                    <>
                      <span style={{ color: 'var(--ds-blue-300)' }}>{'  NB_SIGNING_PUBLIC_KEY'}</span>
                      {'='}
                      <span style={{ color: 'var(--ds-red-400)' }}>{signingPublicKey}</span>
                      {' \\\n'}
                    </>
                  )}
                  {foragerDownloadUrl && (
                    <>
                      <span style={{ color: 'var(--ds-blue-300)' }}>{'  NB_DOWNLOAD_URL'}</span>
                      {'='}
                      <span style={{ color: 'var(--ds-red-400)' }}>{foragerDownloadUrl}</span>
                      {' \\\n'}
                    </>
                  )}
                  {'  bash'}
                </>
              )}
              {deployMethod === 'macos' && (
                <>
                  {`curl -fsSL ${foragerScriptBase}/install-macos.sh | \\\n`}
                  {'  sudo '}
                  <span style={{ color: 'var(--ds-blue-300)' }}>{'NB_ACCESS_KEY'}</span>
                  {"='"}
                  <span style={{ color: 'var(--ds-red-400)' }}>{accessKey}</span>
                  {"' \\\n"}
                  <span style={{ color: 'var(--ds-blue-300)' }}>{'  NB_ACCESS_SECRET'}</span>
                  {"='"}
                  <span style={{ color: 'var(--ds-red-400)' }}>{accessSecret}</span>
                  {"' \\\n"}
                  <span style={{ color: 'var(--ds-blue-300)' }}>{'  NB_RELAY_URL'}</span>
                  {"='"}
                  <span style={{ color: 'var(--ds-red-400)' }}>{relayUrl}</span>
                  {"' \\\n"}
                  {signingPublicKey && (
                    <>
                      <span style={{ color: 'var(--ds-blue-300)' }}>{'  NB_SIGNING_PUBLIC_KEY'}</span>
                      {"='"}
                      <span style={{ color: 'var(--ds-red-400)' }}>{signingPublicKey}</span>
                      {"' \\\n"}
                    </>
                  )}
                  {foragerDownloadUrl && (
                    <>
                      <span style={{ color: 'var(--ds-blue-300)' }}>{'  NB_DOWNLOAD_URL'}</span>
                      {"='"}
                      <span style={{ color: 'var(--ds-red-400)' }}>{foragerDownloadUrl}</span>
                      {"' \\\n"}
                    </>
                  )}
                  {'  bash'}
                </>
              )}
              {deployMethod === 'windows' && (
                <>
                  {'powershell -ExecutionPolicy Bypass -Command '}
                  <span style={{ color: 'var(--ds-red-400)' }}>{'"& { '}</span>
                  {'\n'}
                  <span style={{ color: 'var(--ds-blue-300)' }}>{'  $env:NB_ACCESS_KEY'}</span>
                  {"='"}
                  <span style={{ color: 'var(--ds-red-400)' }}>{accessKey}</span>
                  {"';\n"}
                  <span style={{ color: 'var(--ds-blue-300)' }}>{'  $env:NB_ACCESS_SECRET'}</span>
                  {"='"}
                  <span style={{ color: 'var(--ds-red-400)' }}>{accessSecret}</span>
                  {"';\n"}
                  <span style={{ color: 'var(--ds-blue-300)' }}>{'  $env:NB_RELAY_URL'}</span>
                  {"='"}
                  <span style={{ color: 'var(--ds-red-400)' }}>{relayUrl}</span>
                  {"';\n"}
                  {signingPublicKey && (
                    <>
                      <span style={{ color: 'var(--ds-blue-300)' }}>{'  $env:NB_SIGNING_PUBLIC_KEY'}</span>
                      {"='"}
                      <span style={{ color: 'var(--ds-red-400)' }}>{signingPublicKey}</span>
                      {"';\n"}
                    </>
                  )}
                  {foragerDownloadUrl && (
                    <>
                      <span style={{ color: 'var(--ds-blue-300)' }}>{'  $env:NB_DOWNLOAD_URL'}</span>
                      {"='"}
                      <span style={{ color: 'var(--ds-red-400)' }}>{foragerDownloadUrl}</span>
                      {"';\n"}
                    </>
                  )}
                  {'  iwr -useb '}
                  <span style={{ color: 'var(--ds-teal-400)' }}>{`${foragerScriptBase}/install.ps1`}</span>
                  {' | iex'}
                  <span style={{ color: 'var(--ds-red-400)' }}>{' }"'}</span>
                </>
              )}
              {deployMethod === 'docker' && (
                <>
                  {'docker run -d --name nudgebee-forager \\\n'}
                  <span style={{ color: 'var(--ds-blue-300)' }}>{'  -e '}</span>
                  {'NB_ACCESS_KEY='}
                  <span style={{ color: 'var(--ds-red-400)' }}>{accessKey}</span>
                  {' \\\n'}
                  <span style={{ color: 'var(--ds-blue-300)' }}>{'  -e '}</span>
                  {'NB_ACCESS_SECRET='}
                  <span style={{ color: 'var(--ds-red-400)' }}>{accessSecret}</span>
                  {' \\\n'}
                  <span style={{ color: 'var(--ds-blue-300)' }}>{'  -e '}</span>
                  {'NB_RELAY_URL='}
                  <span style={{ color: 'var(--ds-red-400)' }}>{relayUrl}</span>
                  {' \\\n'}
                  {signingPublicKey && (
                    <>
                      <span style={{ color: 'var(--ds-blue-300)' }}>{'  -e '}</span>
                      {'NB_SIGNING_PUBLIC_KEY='}
                      <span style={{ color: 'var(--ds-red-400)' }}>{signingPublicKey}</span>
                      {' \\\n'}
                    </>
                  )}
                  {'  -v forager-data:/data \\\n'}
                  {'  --restart unless-stopped \\\n'}
                  <span style={{ color: 'var(--ds-teal-400)' }}>{`  ${foragerImage}`}</span>
                </>
              )}
              {deployMethod === 'compose' && (
                <>
                  <span style={{ color: 'var(--ds-gray-600)' }}>{'# docker-compose.yaml'}</span>
                  {'\n'}
                  <span style={{ color: 'var(--ds-blue-400)' }}>{'services'}</span>
                  {':\n'}
                  {'  '}
                  <span style={{ color: 'var(--ds-blue-400)' }}>{'forager'}</span>
                  {':\n'}
                  {'    image: '}
                  <span style={{ color: 'var(--ds-teal-400)' }}>{foragerImage}</span>
                  {'\n'}
                  {'    restart: unless-stopped\n'}
                  {'    environment:\n'}
                  {'      - NB_ACCESS_KEY='}
                  <span style={{ color: 'var(--ds-red-400)' }}>{accessKey}</span>
                  {'\n'}
                  {'      - NB_ACCESS_SECRET='}
                  <span style={{ color: 'var(--ds-red-400)' }}>{accessSecret}</span>
                  {'\n'}
                  {'      - NB_RELAY_URL='}
                  <span style={{ color: 'var(--ds-red-400)' }}>{relayUrl}</span>
                  {'\n'}
                  {signingPublicKey && (
                    <>
                      {'      - NB_SIGNING_PUBLIC_KEY='}
                      <span style={{ color: 'var(--ds-red-400)' }}>{signingPublicKey}</span>
                      {'\n'}
                    </>
                  )}
                  {'      - NB_DATA_DIR=/data\n'}
                  {'    volumes:\n'}
                  {'      - forager-data:/data\n\n'}
                  <span style={{ color: 'var(--ds-blue-400)' }}>{'volumes'}</span>
                  {':\n'}
                  {'  forager-data:'}
                </>
              )}
              {deployMethod === 'helm' && (
                <>
                  {'helm install nudgebee-forager \\\n'}
                  {'  '}
                  <span style={{ color: 'var(--ds-teal-400)' }}>{foragerChart}</span>
                  {' \\\n'}
                  {'  --set '}
                  <span style={{ color: 'var(--ds-blue-300)' }}>{'forager.accessKey'}</span>
                  {'='}
                  <span style={{ color: 'var(--ds-red-400)' }}>{accessKey}</span>
                  {' \\\n'}
                  {'  --set '}
                  <span style={{ color: 'var(--ds-blue-300)' }}>{'forager.accessSecret'}</span>
                  {'='}
                  <span style={{ color: 'var(--ds-red-400)' }}>{accessSecret}</span>
                  {' \\\n'}
                  {'  --set '}
                  <span style={{ color: 'var(--ds-blue-300)' }}>{'forager.relayURL'}</span>
                  {'='}
                  <span style={{ color: 'var(--ds-red-400)' }}>{relayUrl}</span>
                  {signingPublicKey && (
                    <>
                      {' \\\n'}
                      {'  --set '}
                      <span style={{ color: 'var(--ds-blue-300)' }}>{'forager.signingPublicKey'}</span>
                      {'='}
                      <span style={{ color: 'var(--ds-red-400)' }}>{signingPublicKey}</span>
                    </>
                  )}
                  {foragerChartImageRepository && (
                    <>
                      {' \\\n'}
                      {'  --set '}
                      <span style={{ color: 'var(--ds-blue-300)' }}>{'image.repository'}</span>
                      {'='}
                      <span style={{ color: 'var(--ds-red-400)' }}>{foragerChartImageRepository}</span>
                    </>
                  )}
                </>
              )}
            </Typography>
          </Box>
        </Box>
        <Typography variant='body2' sx={{ fontSize: 'var(--ds-text-small)', color: ds.gray[600], mt: ds.space[3] }}>
          Learn more about{' '}
          <Link href={docsUrl('/docs/installation/proxy-agent/')} openInNew secondaryText>
            agent deployment options
          </Link>
        </Typography>
      </Box>
      {accountId && agentPhase === 'checking' && (
        <Box data-testid='vm-agent-install-checking'>
          <ProgressLinear surface='section' tone='info' aria-label='Checking for an existing connection' />
          <Box sx={{ mt: ds.space[2] }}>
            <Banner tone='info' surface='section' message='Checking whether an agent has already reported in…' />
          </Box>
        </Box>
      )}
      {accountId && agentPhase === 'waiting' && (
        <Box data-testid='vm-agent-install-waiting'>
          <ProgressLinear surface='section' tone='info' aria-label='Waiting for the agent to connect' />
          <Box sx={{ mt: ds.space[2] }}>
            <Banner
              tone='info'
              surface='section'
              title='Waiting for the agent to connect from your machine'
              message='Run the command above. This window stays open so you can still copy the secret; close it when you are done. The agent list for this account shows when it connects.'
            />
          </Box>
        </Box>
      )}
      {accountId && agentPhase === 'connected' && (
        <Box data-testid='vm-agent-install-connected'>
          <Banner
            tone='success'
            surface='section'
            title='Agent connected'
            message='The agent reported in. Save the secret now if you have not already; it will not be shown again.'
          />
        </Box>
      )}
      {accountId && agentPhase === 'shared' && (
        <Box data-testid='vm-agent-install-shared'>
          <Banner
            tone='info'
            surface='section'
            title='This account already has a connected agent'
            message='Agent status is tracked per account, so this window cannot confirm the new agent on its own. After running the command, check the agent list for this account.'
          />
        </Box>
      )}
    </Grid>
  );

  return (
    <Modal
      handleClose={onClose}
      title={
        <Box sx={{ display: 'flex', alignItems: 'center', gap: 'var(--ds-space-1)' }}>
          <Typography component='h2' variant='h6' fontWeight={ds.weight.semibold}>
            Proxy Agent Credentials
          </Typography>
        </Box>
      }
      open={open}
      width='md'
      isConfirmRequired={false}
      // While waiting on the agent, only the explicit close gets out, so a stray
      // click cannot drop a secret that is shown only once.
      backdropClickClose={!(accountId && agentPhase === 'waiting')}
    >
      {credentials}
    </Modal>
  );
};

export default VmAgentCredentialsDialog;
