import React from 'react';
import { render, screen } from '@testing-library/react';
import QueryMetrics, { evidenceChartTitle, formatPercent, isPercentSeries } from '../QueryMetrics';

/*
 * Charts drawn from stored evidence (a metrics card on an event). A host's CPU, memory and
 * disk series all carry the same label (the host), so each chart is headed by its series
 * name, and a percentage series is drawn as one on a 0–100 axis.
 */

const mockLine = jest.fn();

jest.mock('next/router', () => ({ useRouter: () => ({ isReady: true, query: {} }) }));
jest.mock('@context/DataContext', () => ({ useData: () => ({ selectedCluster: null }) }));
jest.mock('@api1/account', () => ({ __esModule: true, default: { getDefaultProvider: jest.fn() } }));
jest.mock('@api1/observability', () => ({
  __esModule: true,
  default: { metricsQuery: jest.fn(), metricsList: jest.fn(), metricsLabelList: jest.fn(), getMetricsQuery: jest.fn() },
}));
jest.mock('@api1/kubernetes1', () => ({ __esModule: true, default: {} }));
jest.mock('@api1/ask-nudgebee', () => ({ __esModule: true, default: {} }));
jest.mock('@ui/Toast', () => {
  const api = { success: jest.fn(), error: jest.fn(), warning: jest.fn() };
  return { toast: api, snackbar: api };
});
jest.mock('@ui/Chart', () => ({
  __esModule: true,
  default: {
    Line: (props: any) => {
      mockLine(props);
      return null;
    },
  },
}));
jest.mock('@components/k8s/common/KubernetesTable', () => () => null);
// OSS's QueryMetrics still draws through LineCharts and KubernetesTable2, not
// Chart.Line and KubernetesTable as in EE; the props are the same.
jest.mock('@shared/charts/LineCharts', () => ({
  __esModule: true,
  default: (props: any) => {
    mockLine(props);
    return null;
  },
}));
jest.mock('@components/k8s/common/KubernetesTable2', () => () => null);
jest.mock('@components/k8s/KubernetesClusterSummary', () => ({ SummaryBlock: () => null }));
jest.mock('@shared/widgets/CustomDateTimeRangePicker', () => () => null);
jest.mock('@shared/widgets/UserHistory', () => () => null);
jest.mock('@shared/buttons/DownloadButton', () => () => null);
jest.mock('@shared/icons/CloudIcon', () => () => null);
jest.mock('@hooks/useLlmAsyncPolling', () => ({
  useLlmAsyncPolling: () => ({ startPolling: jest.fn() }),
  extractQueryResultFromConversation: jest.fn(),
}));

const series = (key: string, values: number[], metric: Record<string, string> = { host: 'web-01' }) => ({
  query_key: key,
  payload: [{ metric, timestamps: values.map((_, i) => 1700000000 + i * 60), values }],
});

const renderEvidence = (preparedEvidences: any[]) =>
  render(
    <QueryMetrics
      accountId='acc'
      showDrilldown={false}
      chartView
      showExtraOptions={false}
      showQueryBox={false}
      showDateTime={false}
      preparedEvidences={preparedEvidences}
      formatValue={(v) => `${v} raw`}
    />
  );

describe('charts drawn from stored evidence', () => {
  beforeEach(() => mockLine.mockClear());

  it('heads each chart with its series name', () => {
    renderEvidence([series('CPU used (%)', [2, 76]), series('Memory used (%)', [13, 96]), series('Disk used (%)', [12.6, 12.6])]);
    expect(screen.getByText('CPU used (%)')).toBeInTheDocument();
    expect(screen.getByText('Memory used (%)')).toBeInTheDocument();
    expect(screen.getByText('Disk used (%)')).toBeInTheDocument();
  });

  it('draws a percentage series as a percentage on a 0–100 axis', () => {
    renderEvidence([series('CPU used (%)', [2, 76]), series('cpu_usage', [0.2, 0.5])]);
    const charts = mockLine.mock.calls.map(([props]) => props).filter((p) => p.dataset?.length);
    const percent = charts.find((p) => p.yAxisRange);
    expect(percent.yAxisRange).toEqual({ min: 0, suggestedMax: 100 });
    expect(percent.formatValue(95.94)).toBe('95.9%');
    // Any other series keeps the caller's formatter and the data's own bounds.
    const other = charts.find((p) => !p.yAxisRange);
    expect(other.formatValue(0.5)).toBe('0.5 raw');
  });
});

describe('evidenceChartTitle', () => {
  it('names a chart by a readable key and leaves a one-letter key unnamed', () => {
    expect(evidenceChartTitle('Memory used (%)')).toBe('Memory used (%)');
    expect(evidenceChartTitle('cpu_usage')).toBe('cpu_usage');
    expect(evidenceChartTitle('A')).toBe('');
    expect(evidenceChartTitle('')).toBe('');
  });
});

describe('isPercentSeries / formatPercent', () => {
  it('treats only a "(%)" name as a percentage', () => {
    expect(isPercentSeries('Disk used (%)')).toBe(true);
    expect(isPercentSeries('cpu_usage')).toBe(false);
    expect(isPercentSeries(undefined)).toBe(false);
  });

  it('prints one decimal at most, with the sign', () => {
    expect(formatPercent(95.94)).toBe('95.9%');
    expect(formatPercent(12)).toBe('12%');
  });
});
