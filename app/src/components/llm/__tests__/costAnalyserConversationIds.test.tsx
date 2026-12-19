import * as React from 'react';
import { render, screen, fireEvent, waitFor } from '@testing-library/react';
import { TextEncoder, TextDecoder } from 'util';

Object.assign(global, { TextEncoder, TextDecoder });
/* eslint-disable @typescript-eslint/no-require-imports */
const { ConversationsTable } = require('../cost-analyser/components/ConversationsTable');
const { AgentsView } = require('../cost-analyser/views/AgentsView');
const { rowToRun, treeToRun } = require('../cost-analyser/adapt');
const { conversationChatUrl, runsToCsv } = require('../cost-analyser/format');
const { agentDetailKey } = require('../cost-analyser/views/ConversationDetailView');
const { listAgentCosts } = require('@api1/ai-cost');
/* eslint-enable @typescript-eslint/no-require-imports */

jest.mock('@ui/Chart', () => {
  const Chart = () => null;
  Chart.TimeSeries = () => null;
  return { __esModule: true, default: Chart };
});
jest.mock('@api1/ai-cost', () => ({
  ...jest.requireActual('@api1/ai-cost'),
  listAgentCosts: jest.fn(),
}));

const listRow = (over: Record<string, unknown> = {}) => ({
  conversation_id: 'conv-1',
  session_id: 'sess-1',
  account_id: 'acct-1',
  title: 'Investigate pod crash',
  source: 'Investigation',
  status: 'COMPLETED',
  cost_usd: 0.5,
  models_used: ['m1'],
  started_at: '2026-10-20T10:00:00Z',
  ended_at: '2026-10-20T10:05:00Z',
  ...over,
});

describe('run keys keep conversation ids and session ids apart', () => {
  it('rowToRun keys the run by the conversation id and keeps the session separate', () => {
    const a = rowToRun(listRow());
    const b = rowToRun(listRow({ conversation_id: 'conv-2' })); // same session id, different conversation
    expect(a).toMatchObject({ runId: 'conv-1', sessionId: 'sess-1', conversationId: 'conv-1' });
    expect(b.runId).not.toBe(a.runId);
  });

  it('an empty session id never gets a conversation id substituted into sessionId', () => {
    const run = rowToRun(listRow({ session_id: '' }));
    expect(run).toMatchObject({ runId: 'conv-1', sessionId: '', conversationId: 'conv-1' });
  });

  it('treeToRun keys by the conversation id', () => {
    const run = treeToRun({
      conversation: { conversation_id: 'conv-1', session_id: 'sess-1', title: '', status: 'COMPLETED' },
      messages: [],
      agents: [],
      tool_calls: [],
    });
    expect(run).toMatchObject({ runId: 'conv-1', sessionId: 'sess-1', conversationId: 'conv-1' });
  });

  it('CSV keeps run_id as the session and appends the conversation id as conversation_id', () => {
    const [head, line] = runsToCsv([rowToRun(listRow())]).split('\n');
    expect(head.startsWith('run_id,title,')).toBe(true);
    expect(head.endsWith(',conversation_id')).toBe(true);
    expect(line.startsWith('"sess-1"')).toBe(true);
    expect(line.endsWith('"conv-1"')).toBe(true);
  });

  it('agent-detail cache keys are prefixed by id kind', () => {
    expect(agentDetailKey('x', 'ignored', 'acct', 'ag')).toBe('conv:x|ag');
    expect(agentDetailKey(undefined, 'x', 'acct', 'ag')).toBe('sess:x|acct|ag');
    expect(agentDetailKey('x', undefined, undefined, 'ag')).not.toBe(agentDetailKey(undefined, 'x', undefined, 'ag'));
  });
});

describe('conversationChatUrl', () => {
  it('uses session_id when there is a session', () => {
    expect(conversationChatUrl('acct-1', 'sess-1', 'conv-1')).toBe('/ask-nudgebee?accountId=acct-1&session_id=sess-1');
  });
  it('falls back to conversation_id=<conversation id> for an empty or missing session', () => {
    expect(conversationChatUrl('acct-1', '', 'conv-1')).toBe('/ask-nudgebee?accountId=acct-1&conversation_id=conv-1');
    expect(conversationChatUrl('acct-1', undefined, 'conv-1')).toBe('/ask-nudgebee?accountId=acct-1&conversation_id=conv-1');
  });
});

describe('conversations table clicks', () => {
  it('opens the detail with session, account and conversation id, and links by conversation id when there is no session', () => {
    const onSelectRun = jest.fn();
    const open = jest.spyOn(window, 'open').mockImplementation(() => null);
    render(<ConversationsTable runs={[rowToRun(listRow({ session_id: '' }))]} onSelectRun={onSelectRun} />);
    fireEvent.click(document.getElementById('view-run-conv-1')!);
    expect(onSelectRun).toHaveBeenCalledWith('', 'acct-1', 'conv-1');
    fireEvent.click(document.getElementById('goto-run-conv-1')!);
    expect(open).toHaveBeenCalledWith('/ask-nudgebee?accountId=acct-1&conversation_id=conv-1', '_blank', 'noopener,noreferrer');
    open.mockRestore();
  });
});

describe('agent leaderboard click', () => {
  it('passes the session id and the conversation id (conversation_id) separately', async () => {
    (listAgentCosts as jest.Mock).mockResolvedValue({
      sort_by: 'cost',
      limit: 100,
      latency_percentile: 0,
      latency_threshold_seconds: 0,
      latency_by_agent: [],
      rows: [
        {
          agent_id: 'agent-1',
          agent_name: 'planner',
          conversation_id: 'conv-1',
          session_id: 'sess-1',
          conversation_title: 'Investigate pod crash',
          account_id: 'acct-1',
          status: 'COMPLETED',
          started_at: '2026-10-20T10:00:00Z',
          cost_usd: 1,
          latency_sum_seconds: 1,
          latency_max_seconds: 1,
          latency_median_seconds: 1,
          llm_call_count: 1,
          error_count: 0,
          input_tokens: 1,
          output_tokens: 1,
          models_used: ['m1'],
        },
      ],
    });
    const onSelectRun = jest.fn();
    const filters = { startDate: '2026-10-19', endDate: '2026-10-26', models: [], providers: [], statuses: [], sources: [] };
    render(<AgentsView accountId='acct-1' filters={filters} onSelectRun={onSelectRun} />);
    const link = await waitFor(() => {
      const el = document.getElementById('agent-link-agent-1');
      expect(el).toBeTruthy();
      return el!;
    });
    fireEvent.click(link);
    expect(onSelectRun).toHaveBeenCalledWith('sess-1', 'acct-1', 'agent-1', 'conv-1');
    expect(screen.getByText('Investigate pod crash')).toBeTruthy();
  });
});
