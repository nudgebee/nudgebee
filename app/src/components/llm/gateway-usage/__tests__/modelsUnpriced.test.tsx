import * as React from 'react';
import '@testing-library/jest-dom';
import { render, screen } from '@testing-library/react';
import { ModelsView } from '@components/llm/gateway-usage/views/ModelsView';
import type { GatewayGroupRow, GatewayUsageMetrics } from '@api1/gateway-usage';

const row = (key: string, cost_usd: number, unpriced_requests?: number): GatewayGroupRow => ({
  key,
  cost_usd,
  unpriced_requests,
  requests: 10,
  input_tokens: 1000,
  output_tokens: 100,
  cached_input_tokens: 0,
  cache_hit_rate_pct: 0,
  avg_latency_seconds: 1,
});

const metricsWith = (rows: GatewayGroupRow[]) => ({ breakdowns: { model: rows, provider: [], user: [] } } as unknown as GatewayUsageMetrics);

describe('AI Gateway Models tab — unpriced models (#40446)', () => {
  it('shows "No price" instead of $0.000 for a model whose requests had no price', () => {
    render(<ModelsView metrics={metricsWith([row('Qwen/Qwen3.6-35B-A3B-FP8', 0, 229)])} loading={false} error={null} />);
    expect(screen.getByText('No price')).toBeInTheDocument();
    // The only $0.000 left is the Saved (cache savings) column, not Cost.
    expect(screen.getAllByText('$0.000')).toHaveLength(1);
  });

  it('keeps the dollar cost for a priced model and for an older gateway without the field', () => {
    render(<ModelsView metrics={metricsWith([row('gemini-3.8-flash', 0.07, 0), row('old-gateway-model', 0)])} loading={false} error={null} />);
    expect(screen.queryByText('No price')).not.toBeInTheDocument();
    expect(screen.getByText('$0.070')).toBeInTheDocument();
  });
});
