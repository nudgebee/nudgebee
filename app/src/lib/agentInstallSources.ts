/**
 * Where the agent install commands shown in the UI fetch from.
 *
 * Each value comes from /api/public/app_config, which reads it from the app's
 * environment at request time (FORAGER_DOWNLOAD_URL, FORAGER_IMAGE,
 * FORAGER_CHART, AGENT_CHART). An install that pulls from its own
 * registry sets them — scripts/registry_overlay.py writes them into the app's
 * extraEnvVarsCM — and every other install leaves them empty and gets the
 * public defaults below.
 *
 * Not NEXT_PUBLIC_*: those are inlined into the browser bundle when the image
 * is built, so a value set at install time would never reach the page.
 */
export const DEFAULT_FORAGER_SCRIPT_BASE = 'https://registry.nudgebee.com/downloads/forager/latest';
export const DEFAULT_FORAGER_IMAGE = 'registry.nudgebee.com/nudgebee-forager:latest';
export const DEFAULT_FORAGER_CHART = 'oci://registry.nudgebee.com/nudgebee-forager-chart';
export const DEFAULT_AGENT_CHART = 'oci://ghcr.io/nudgebee/charts/nudgebee-agent';

export interface InstallSourceConfig {
  foragerDownloadUrl?: string;
  foragerImage?: string;
  foragerChart?: string;
  agentChart?: string;
}

export interface InstallSources {
  /** Directory holding install.sh, install-macos.sh and install.ps1. */
  foragerScriptBase: string;
  /** NB_DOWNLOAD_URL for the install scripts; empty keeps their own default. */
  foragerDownloadUrl: string;
  foragerImage: string;
  foragerChart: string;
  /** Image repository the forager chart should pull; empty keeps the chart's own. */
  foragerChartImageRepository: string;
  /** OCI ref of the K8s agent chart; helm installs it directly (Helm 3.8+), with no repo to add. */
  agentChart: string;
}

const trimSlash = (value: string): string => value.replace(/\/+$/, '');

/** Strips the tag (and digest) from an image ref, keeping a registry port. */
export const imageRepository = (ref: string): string => {
  const withoutDigest = ref.split('@')[0];
  const lastSlash = withoutDigest.lastIndexOf('/');
  const lastColon = withoutDigest.lastIndexOf(':');
  return lastColon > lastSlash ? withoutDigest.slice(0, lastColon) : withoutDigest;
};

export const resolveInstallSources = (config: InstallSourceConfig = {}): InstallSources => {
  const downloadUrl = trimSlash((config.foragerDownloadUrl || '').trim());
  const image = (config.foragerImage || '').trim();
  return {
    // install.sh reads binaries from <NB_DOWNLOAD_URL>/latest/download/<file>
    // (the GitHub releases layout), so the scripts sit in the same directory.
    foragerScriptBase: downloadUrl ? `${downloadUrl}/latest/download` : DEFAULT_FORAGER_SCRIPT_BASE,
    foragerDownloadUrl: downloadUrl,
    foragerImage: image || DEFAULT_FORAGER_IMAGE,
    foragerChart: (config.foragerChart || '').trim() || DEFAULT_FORAGER_CHART,
    // The chart's tag follows its appVersion, so a chart mirrored at the same
    // version as the image needs only the repository moved.
    foragerChartImageRepository: image ? imageRepository(image) : '',
    agentChart: (config.agentChart || '').trim() || DEFAULT_AGENT_CHART,
  };
};
