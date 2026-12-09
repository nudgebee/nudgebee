import * as React from 'react';
import { render, screen } from '@testing-library/react';
import { TextEncoder, TextDecoder } from 'util';

Object.assign(global, { TextEncoder, TextDecoder });
/* eslint-disable @typescript-eslint/no-require-imports */
const { ConversationsTable } = require('../cost-analyser/components/ConversationsTable');
const { ModelsView } = require('../cost-analyser/views/ModelsView');
const { rowToRun } = require('../cost-analyser/adapt');
/* eslint-enable @typescript-eslint/no-require-imports */

jest.mock('@ui/Chart', () => {
  const Chart = () => null;
  Chart.TimeSeries = () => null;
  return { __esModule: true, default: Chart };
});

// A range with no usage after one that had some (e.g. Last Month picked from
// Current Week) re-renders the same mounted component with no rows. It used to
// throw "Rendered fewer hooks than expected" and show the error boundary.
describe('LLM Analyser tables going from rows to an empty range', () => {
  const run = rowToRun({
    conversation_id: 'c1',
    session_id: 's1',
    account_id: 'a1',
    title: 'Investigate pod crash',
    source: 'Investigation',
    status: 'COMPLETED',
    cost_usd: 0.5,
    models_used: ['m1'],
    started_at: '2026-10-20T10:00:00Z',
    ended_at: '2026-10-20T10:05:00Z',
  });

  it('ConversationsTable shows the empty state instead of throwing', () => {
    const props = { onSelectRun: jest.fn(), onAnalyse: jest.fn() };
    const { rerender } = render(<ConversationsTable {...props} runs={[run]} />);
    expect(screen.queryByText('No conversations match these filters')).toBeNull();
    rerender(<ConversationsTable {...props} runs={[]} />);
    expect(screen.getByText('No conversations match these filters')).toBeTruthy();
  });

  it('ModelsView shows the empty state instead of throwing', () => {
    const filters = { granularity: 'day', startDate: '2026-10-19', endDate: '2026-10-26', models: [] };
    const withModels = {
      breakdowns: {
        model: [
          {
            key: 'm1',
            cost_usd: 1,
            input_tokens: 10,
            output_tokens: 5,
            cached_input_tokens: 0,
            cache_hit_rate_pct: 0,
            requests: 2,
            conversations: 1,
            avg_latency_seconds: 1,
          },
        ],
      },
      time_series: null,
    };
    const { rerender } = render(<ModelsView metrics={withModels} filters={filters} />);
    expect(screen.queryByText('No model activity for these filters')).toBeNull();
    rerender(<ModelsView metrics={{ breakdowns: { model: [] }, time_series: null }} filters={filters} />);
    expect(screen.getByText('No model activity for these filters')).toBeTruthy();
  });
});
