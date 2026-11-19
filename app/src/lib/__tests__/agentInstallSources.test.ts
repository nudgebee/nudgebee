import { DEFAULT_AGENT_CHART, imageRepository, resolveInstallSources } from '@lib/agentInstallSources';
import { buildK8sInstallCommand, buildK8sTokenRenewCommand } from '@components/integrations/k8sInstallCommand';

describe('resolveInstallSources', () => {
  it('falls back to the public sources for empty or missing values', () => {
    const sources = resolveInstallSources({ foragerDownloadUrl: ' ', foragerImage: '' });
    expect(sources).toEqual({
      foragerScriptBase: 'https://registry.nudgebee.com/downloads/forager/latest',
      foragerDownloadUrl: '',
      foragerImage: 'registry.nudgebee.com/nudgebee-forager:latest',
      foragerChart: 'oci://registry.nudgebee.com/nudgebee-forager-chart',
      foragerChartImageRepository: '',
      agentChart: DEFAULT_AGENT_CHART,
    });
  });

  it('serves the scripts from the download mirror, in the GitHub releases layout install.sh expects', () => {
    const sources = resolveInstallSources({ foragerDownloadUrl: 'https://files.example.com/forager//' });
    expect(sources.foragerDownloadUrl).toBe('https://files.example.com/forager');
    expect(sources.foragerScriptBase).toBe('https://files.example.com/forager/latest/download');
  });

  it('moves the helm chart image along with the docker image', () => {
    const sources = resolveInstallSources({ foragerImage: 'registry.example.com/nb/forager:0.1.5' });
    expect(sources.foragerChartImageRepository).toBe('registry.example.com/nb/forager');
  });
});

describe('imageRepository', () => {
  it.each([
    ['registry.example.com:5000/nb/forager:0.1.5', 'registry.example.com:5000/nb/forager'],
    ['registry.example.com:5000/nb/forager', 'registry.example.com:5000/nb/forager'],
    ['registry.example.com/nb/forager@sha256:abc', 'registry.example.com/nb/forager'],
    ['forager:0.1.5', 'forager'],
  ])('%s -> %s', (ref, repository) => {
    expect(imageRepository(ref)).toBe(repository);
  });
});

const OCI_CHART = 'oci://registry.example.com/nb/charts/nudgebee-agent';

describe('agent chart', () => {
  it('defaults to the public OCI chart and takes a mirrored one', () => {
    expect(resolveInstallSources({}).agentChart).toBe(DEFAULT_AGENT_CHART);
    expect(resolveInstallSources({ agentChart: ` ${OCI_CHART} ` }).agentChart).toBe(OCI_CHART);
  });
});

describe('buildK8sTokenRenewCommand', () => {
  it('upgrades straight from the OCI chart, with no repo to add', () => {
    expect(buildK8sTokenRenewCommand('k', 's')).toBe(
      `helm upgrade nudgebee-agent ${DEFAULT_AGENT_CHART} --namespace nudgebee-agent --reset-then-reuse-values --set runner.nudgebee.auth_secret_key="k:s"`
    );
    expect(buildK8sTokenRenewCommand('k', 's', OCI_CHART)).toBe(
      `helm upgrade nudgebee-agent ${OCI_CHART} --namespace nudgebee-agent --reset-then-reuse-values --set runner.nudgebee.auth_secret_key="k:s"`
    );
  });
});

describe('buildK8sInstallCommand', () => {
  it('passes the OCI chart to the install script with -R', () => {
    expect(buildK8sInstallCommand('k', 's')).toMatch(new RegExp(`bash installation\\.sh -a "k:s" -R "${DEFAULT_AGENT_CHART}"$`));
    expect(buildK8sInstallCommand('k', 's', OCI_CHART)).toMatch(new RegExp(`bash installation\\.sh -a "k:s" -R "${OCI_CHART}"$`));
  });
});
