import * as React from 'react';
import '@testing-library/jest-dom';
import { fireEvent, render, screen } from '@testing-library/react';
import { OverviewView } from '@components/llm/gateway-usage/views/OverviewView';

let chartProps: any;
jest.mock('@lib/auth', () => ({ __esModule: true, canViewGatewayUserAccess: () => true }));
jest.mock('@ui/Chart', () => ({
  __esModule: true,
  default: {
    TimeSeries: (props: any) => {
      chartProps = props;
      return null;
    },
  },
}));
jest.mock('@shared/tables/CustomTable', () => ({ __esModule: true, default: () => null }));

const filters = { granularity: 'day' } as React.ComponentProps<typeof OverviewView>['filters'];

describe('AI Gateway overview chart legend (#40915)', () => {
  it('shows the token total in short form with one decimal (15,302,648 → 15.3M)', () => {
    render(<OverviewView metrics={null} filters={filters} loading={false} error={null} />);
    fireEvent.click(screen.getByText('Tokens'));
    expect(chartProps.legendFormat(15_302_648)).toBe('15.3M');
    expect(chartProps.format(15_302_648)).toBe('15,302,648');
  });

  it('keeps the full cost total on the cost metric', () => {
    render(<OverviewView metrics={null} filters={filters} loading={false} error={null} />);
    expect(chartProps.legendFormat).toBeUndefined();
  });
});

describe('AI Gateway tokens-over-time split (#40390)', () => {
  const row = (bucket: string, input?: number, output?: number) => ({
    bucket,
    key: 'overall',
    cost_usd: 0,
    requests: 1,
    tokens: (input ?? 0) + (output ?? 0) || 500,
    input_tokens: input,
    output_tokens: output,
  });
  const withRows = (rows: ReturnType<typeof row>[]) =>
    ({ time_series: { granularity: 'day', by_dimension: { overall: rows } } } as unknown as React.ComponentProps<typeof OverviewView>['metrics']);

  it('stacks input and output tokens as two series', () => {
    const metrics = withRows([row('2026-10-08T00:00:00Z', 900, 100), row('2026-10-07T00:00:00Z', 352_200, 29_127)]);
    render(<OverviewView metrics={metrics} filters={filters} loading={false} error={null} />);
    fireEvent.click(screen.getByText('Tokens'));
    expect(chartProps.series).toEqual([
      { key: 'Input tokens', data: [352_200, 900] },
      { key: 'Output tokens', data: [29_127, 100] },
    ]);
  });

  it('falls back to the single total when the gateway sends no split', () => {
    render(<OverviewView metrics={withRows([row('2026-10-07T00:00:00Z')])} filters={filters} loading={false} error={null} />);
    fireEvent.click(screen.getByText('Tokens'));
    expect(chartProps.series).toEqual([{ key: 'Tokens', data: [500] }]);
  });
});
