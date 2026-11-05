import React, { useCallback, useEffect, useMemo, useState } from 'react';
import { Box, Typography } from '@mui/material';
import Card from '@ui/Card';
import Banner from '@ui/Banner';
import { Button } from '@ui/Button';
import { Checkbox } from '@ui/Checkbox';
import { Input } from '@ui/Input';
import { Label, LabelTone } from '@ui/Label';
import CodeBlock from '@ui/CodeBlock';
import CollapsableCard from '@ui/CollapsableCard';
import CustomTable from '@shared/tables/CustomTable';
import Datetime from '@shared/format/Datetime';
import Text from '@shared/format/Text';
import { ds } from '@utils/colors';
import {
  DIAGNOSTICS_SECTIONS,
  DiagnosticsAgent,
  DiagnosticsAgentsResponse,
  DiagnosticsBundle,
  DiagnosticsSection,
  AgentVersionStatus,
  generateDiagnosticsBundle,
  listDiagnosticsAgents,
} from '@api1/diagnostics';
import { packageBundle, saveBlob } from '@lib/diagnosticsBundle';

const SECTION_INFO: Record<DiagnosticsSection, { title: string; description: string }> = {
  pods: {
    title: 'Pods and events',
    description: 'Status, restarts, last crash reason and image of every pod in this install, plus recent Kubernetes events.',
  },
  logs: { title: 'Logs', description: 'Error and warning lines from the last 6 hours and the last 50 lines of each container, with secrets masked.' },
  broker: { title: 'Message broker', description: 'Queue depths, consumers and memory/disk alarms.' },
  agents: { title: 'Agents', description: 'Every connected agent: version, connection status and last seen.' },
  agent_logs: {
    title: 'Agent pods and logs',
    description:
      "Each Kubernetes agent's own pods, their error lines from the last 6 hours, and the errors the agent last reported. Read through the agent, so it covers agents in other clusters.",
  },
  database: { title: 'Database migrations', description: 'Latest applied schema migration and any that failed.' },
};

const VERSION_STATUS: Record<AgentVersionStatus, { tone: LabelTone; text: string }> = {
  ok: { tone: 'success', text: 'Up to date' },
  below_minimum: { tone: 'critical', text: 'Upgrade needed' },
  not_reported: { tone: 'warning', text: 'Version not reported' },
  unknown: { tone: 'neutral', text: 'Development build' },
  no_minimum: { tone: 'neutral', text: 'No minimum set' },
};

const AGENT_HEADERS = ['Account', 'Type', 'Status', 'Version', 'Minimum', 'Version check', 'Last connected'];

function agentRows(agents: DiagnosticsAgent[]) {
  return agents.map((a) => {
    const vs = VERSION_STATUS[a.version_status] ?? VERSION_STATUS.no_minimum;
    return [
      { component: <Text value={a.account_name || '-'} /> },
      { component: <Text value={a.type} /> },
      { component: <Text value={a.status?.replace('_', ' ') || '-'} /> },
      { component: <Text value={a.version || '-'} /> },
      { component: <Text value={a.minimum_version || '-'} /> },
      { component: <Label tone={vs.tone} dot text={vs.text} /> },
      { component: a.last_connected_at ? <Datetime value={a.last_connected_at} /> : <Text value='-' /> },
    ];
  });
}

function bundleFiles(bundle: DiagnosticsBundle) {
  return [
    { name: 'manifest.json', content: JSON.stringify(bundle.manifest, null, 2) },
    ...Object.entries(bundle.sections).map(([name, result]) => ({ name: `${name}.json`, content: JSON.stringify(result, null, 2) })),
  ];
}

function AgentsCard() {
  const [data, setData] = useState<DiagnosticsAgentsResponse | null>(null);
  const [error, setError] = useState('');
  const [loading, setLoading] = useState(true);

  useEffect(() => {
    listDiagnosticsAgents()
      .then(setData)
      .catch((e: Error) => setError(e.message))
      .finally(() => setLoading(false));
  }, []);

  const belowMinimum = data?.agents.filter((a) => a.version_status === 'below_minimum').length ?? 0;
  const noMinimum = data && Object.keys(data.minimum_versions).length === 0;

  return (
    <Card
      variant='outlined'
      id='diagnostics-agents-card'
      header={
        <Box>
          <Typography sx={{ fontSize: ds.text.bodyLg, fontWeight: ds.weight.semibold, color: ds.gray[700] }}>Agent versions</Typography>
          <Typography sx={{ fontSize: ds.text.caption, color: ds.gray[600] }}>
            Agents older than the minimum for their type miss fixes and should be upgraded.
          </Typography>
        </Box>
      }
    >
      {error && <Banner tone='critical' surface='section' message={error} />}
      {noMinimum && (
        <Banner
          tone='info'
          surface='section'
          message='No minimum agent version is configured, so no agent is flagged. Set DIAGNOSTICS_MIN_AGENT_VERSIONS on the services server (for example k8s=0.1.27,proxy=0.1.4).'
        />
      )}
      {belowMinimum > 0 && (
        <Banner
          tone='warning'
          surface='section'
          message={`${belowMinimum} agent${belowMinimum === 1 ? ' is' : 's are'} below the minimum version.`}
        />
      )}
      <CustomTable id='diagnostics-agents-table' headers={AGENT_HEADERS} tableData={agentRows(data?.agents ?? [])} loading={loading} />
    </Card>
  );
}

function SectionPreview({ name, bundle }: { name: DiagnosticsSection; bundle: DiagnosticsBundle }) {
  const result = bundle.sections[name];
  if (!result) return null;
  const ok = result.status === 'ok';
  return (
    <Box data-testid={`diagnostics-preview-${name}`}>
      <CollapsableCard
        id={`diagnostics-preview-${name}`}
        defaultOpen={result.status !== 'ok'}
        elevation='flat'
        composition='header+meta+body'
        header={SECTION_INFO[name].title}
        meta={<Label tone={ok ? 'success' : 'critical'} dot text={ok ? `Collected in ${(result.duration_ms / 1000).toFixed(1)}s` : 'Failed'} />}
      >
        {!ok && <Banner tone='critical' surface='section' message={result.error || 'This section could not be collected.'} />}
        {ok && <CodeBlock code={JSON.stringify(result.data, null, 2)} language='json' maxHeight={360} />}
      </CollapsableCard>
    </Box>
  );
}

function BundleCard() {
  const [selected, setSelected] = useState<DiagnosticsSection[]>([...DIAGNOSTICS_SECTIONS]);
  const [caseId, setCaseId] = useState('');
  const [bundle, setBundle] = useState<DiagnosticsBundle | null>(null);
  const [generating, setGenerating] = useState(false);
  const [downloading, setDownloading] = useState(false);
  const [error, setError] = useState('');

  const toggle = useCallback((s: DiagnosticsSection, on: boolean) => {
    setSelected((prev) => (on ? DIAGNOSTICS_SECTIONS.filter((x) => x === s || prev.includes(x)) : prev.filter((x) => x !== s)));
  }, []);

  const generate = async () => {
    setGenerating(true);
    setError('');
    setBundle(null);
    try {
      setBundle(await generateDiagnosticsBundle(selected, caseId.trim()));
    } catch (e) {
      setError((e as Error).message);
    } finally {
      setGenerating(false);
    }
  };

  const download = async () => {
    if (!bundle) return;
    setDownloading(true);
    setError('');
    try {
      const stamp = bundle.manifest.generated_at.replace(/[:.]/g, '-');
      const pkg = await packageBundle(bundleFiles(bundle), bundle.support_public_key || '', stamp);
      saveBlob(pkg.blob, pkg.fileName);
    } catch (e) {
      setError(`Could not package the bundle: ${(e as Error).message}`);
    } finally {
      setDownloading(false);
    }
  };

  const failed = useMemo(() => (bundle ? Object.values(bundle.sections).filter((r) => r?.status !== 'ok').length : 0), [bundle]);

  return (
    <Card
      variant='outlined'
      id='diagnostics-bundle-card'
      header={
        <Box>
          <Typography sx={{ fontSize: ds.text.bodyLg, fontWeight: ds.weight.semibold, color: ds.gray[700] }}>Support bundle</Typography>
          <Typography sx={{ fontSize: ds.text.caption, color: ds.gray[600] }}>
            Collects this install&apos;s state into one file you can send to support. Nothing is sent anywhere; you download it and choose who gets
            it.
          </Typography>
        </Box>
      }
    >
      <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[2] }}>
        {DIAGNOSTICS_SECTIONS.map((s) => (
          <Checkbox
            key={s}
            id={`diagnostics-section-${s}`}
            checked={selected.includes(s)}
            onChange={(on) => toggle(s, on)}
            label={SECTION_INFO[s].title}
            description={SECTION_INFO[s].description}
          />
        ))}
        <Box sx={{ maxWidth: ds.space.mul(1, 80) }}>
          <Input
            id='diagnostics-case-id'
            value={caseId}
            onChange={setCaseId}
            label='Support ticket (optional)'
            placeholder='e.g. ticket number'
            help='Stored in the bundle so support can match it to your request.'
          />
        </Box>
        <Box>
          <Button tone='primary' id='diagnostics-generate-btn' onClick={generate} loading={generating} disabled={generating || selected.length === 0}>
            Generate bundle
          </Button>
        </Box>
      </Box>

      {error && (
        <Box sx={{ mt: ds.space[3] }}>
          <Banner tone='critical' surface='section' message={error} />
        </Box>
      )}

      {bundle && (
        <Box sx={{ mt: ds.space[4], display: 'flex', flexDirection: 'column', gap: ds.space[2] }}>
          <Banner
            tone='warning'
            surface='section'
            title='Review before sharing'
            message='Secrets are masked and logs hold only errors, warnings and a short tail, but masking cannot recognise every kind of customer data. Check the sections below before you send the file.'
          />
          {!bundle.support_public_key && (
            <Banner
              tone='warning'
              surface='section'
              message='No support encryption key is configured, so the file downloads unencrypted. Send it only over a channel you trust, or set DIAGNOSTICS_SUPPORT_PUBLIC_KEY on the services server.'
            />
          )}
          {failed > 0 && (
            <Banner
              tone='info'
              surface='section'
              message={`${failed} section${failed === 1 ? '' : 's'} could not be collected; the reason is included in the file.`}
            />
          )}
          {bundle.manifest.sections.map((s) => (
            <SectionPreview key={s} name={s} bundle={bundle} />
          ))}
          <Box>
            <Button tone='primary' id='diagnostics-download-btn' onClick={download} loading={downloading} disabled={downloading}>
              {bundle.support_public_key ? 'Download encrypted bundle' : 'Download bundle'}
            </Button>
          </Box>
        </Box>
      )}
    </Card>
  );
}

export default function Diagnostics() {
  return (
    <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[4] }}>
      <BundleCard />
      <AgentsCard />
    </Box>
  );
}
