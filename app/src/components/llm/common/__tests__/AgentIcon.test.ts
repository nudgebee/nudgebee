import { getIcon } from '../AgentIcon';

// Every asset resolves to its own export name, so the test can tell icons apart
// (the shared SVG file mock would make them all the same object).
jest.mock('@assets', () => new Proxy({}, { get: (_target, key) => (key === '__esModule' ? true : `icon:${String(key)}`) }));
jest.mock('@hooks/useTenantBranding', () => ({ getNubiIconUrl: () => 'nubi' }));

describe('getIcon', () => {
  // Step names found in stored conversations, plus the SL1 agent.
  it.each([
    ['sciencelogic_metrics', 'icon:ScienceLogicIcon'],
    ['datadog_metrics', 'icon:DatadogIcon'],
    ['es_metrics_query', 'icon:ElasticSearchIcon'],
    ['solarwinds_metrics_query', 'icon:SolarWindsIcon'],
    ['elastic_search_metrics', 'icon:ElasticSearchIcon'],
    ['splunk_metrics_query', 'icon:SplunkIcon'],
  ])('shows the integrations-page logo for %s', (step, icon) => {
    expect(getIcon(step)).toBe(icon);
  });

  it('keeps the generic icons where the name names no store', () => {
    expect(getIcon('metrics')).toBe('icon:MarticsPromQLIcon');
    expect(getIcon('search_metrics')).toBe('icon:MarticsPromQLIcon');
    expect(getIcon('pod_metrics')).toBe('icon:MarticsPromQLIcon');
    expect(getIcon('prometheus_execute')).toBe('icon:PrometheusIcon');
  });

  // llm-server's MetricsProviderMetadataKey on the generic metrics step.
  it('shows the store recorded in the metrics step metadata', () => {
    expect(getIcon('metrics', { metrics_provider: 'sciencelogic' })).toBe('icon:ScienceLogicIcon');
    expect(getIcon('metrics', '{"metrics_provider":"cubeapm"}')).toBe('icon:CubeAPMIcon');
    expect(getIcon('metrics', { metrics_provider: 'no_such_store' })).toBe('icon:MarticsPromQLIcon');
    expect(getIcon('metrics', 'not json')).toBe('icon:MarticsPromQLIcon');
  });
});

describe('a prometheus_execute step that recorded its store', () => {
  it('shows that store’s logo', () => {
    expect(getIcon('prometheus_execute', { metrics_provider: 'sciencelogic' })).toBe('icon:ScienceLogicIcon');
    expect(getIcon('prometheus_execute', { metrics_provider: 'prometheus' })).toBe('icon:PrometheusIcon');
    expect(getIcon('prometheus_execute')).toBe('icon:PrometheusIcon');
  });
});
