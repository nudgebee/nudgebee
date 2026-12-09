import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import CreateAgentNew from '@components/llm/CreateAgentNew';
import apiAskNudgebee from '@api1/ask-nudgebee';
import apiKnowledgeBase from '@api1/knowledge-base';

jest.mock('@api1/ask-nudgebee', () => ({
  __esModule: true,
  default: { listTools: jest.fn(), createAgent: jest.fn(), updateAgent: jest.fn(), getAgentDefaults: jest.fn() },
}));
jest.mock('@api1/knowledge-base', () => ({
  __esModule: true,
  KB_AGENT_WILDCARD: '*',
  ALWAYS_LOAD_MAX_CHARS: 4000,
  default: {
    getKnowledgeBases: jest.fn(),
    getAgentKnowledgeBases: jest.fn(),
    mapKnowledgeBaseToAgent: jest.fn(),
    unmapKnowledgeBaseFromAgent: jest.fn(),
  },
}));
jest.mock('@api1/user', () => ({
  __esModule: true,
  default: { listAccounts: jest.fn(() => Promise.resolve([])), getUserPreferencesTablePageSize: jest.fn(() => 10) },
}));
jest.mock('@ui/Toast', () => ({ toast: { success: jest.fn(), error: jest.fn() } }));

const TENANT_ADMIN_SCOPES = [
  { value: 'account', label: 'This account' },
  { value: 'organisation', label: 'Organisation' },
  { value: 'selected_accounts', label: 'Selected accounts' },
];

const baseProps = {
  handleClose: jest.fn(),
  allAgents: [],
  editMode: false,
  customizeMode: false,
  agentData: null,
  onSubmitStart: jest.fn(),
  onSubmitEnd: jest.fn(),
};

const fillAndSubmit = (rerender, props) => {
  fireEvent.change(screen.getByPlaceholderText('Enter agent name'), { target: { value: 'shared_agent' } });
  fireEvent.change(screen.getByPlaceholderText('Describe what this agent does'), { target: { value: 'Shared agent' } });
  fireEvent.change(screen.getByPlaceholderText(/^## Role/), { target: { value: 'Help' } });
  rerender(<CreateAgentNew {...baseProps} {...props} triggerSubmit />);
};

beforeAll(() => {
  global.IntersectionObserver = class {
    observe() {}
    disconnect() {}
  };
});

beforeEach(() => {
  jest.clearAllMocks();
  apiAskNudgebee.listTools.mockResolvedValue({ data: { data: { ai_list_tools: { data: [] } } } });
  apiAskNudgebee.createAgent.mockResolvedValue({ data: { data: { ai_create_agent: { data: { id: 'a-1' } } } } });
  apiAskNudgebee.updateAgent.mockResolvedValue({ data: { data: { ai_update_agent: { data: { id: 'a-1' } } } } });
  apiAskNudgebee.getAgentDefaults.mockResolvedValue({ max_turns: 50, sub_agent_max_turns: 10 });
  apiKnowledgeBase.getKnowledgeBases.mockResolvedValue({ data: [{ id: 'kb-1', name: 'runbook', kb_type: 'manual', content: 'short' }] });
  apiKnowledgeBase.getAgentKnowledgeBases.mockResolvedValue({ data: [] });
  apiKnowledgeBase.mapKnowledgeBaseToAgent.mockResolvedValue({});
});

describe('CreateAgentNew "Who can use it" (#41073)', () => {
  it('creates an organisation agent from the tenant-wide view with no account and visibility in the agent', async () => {
    const props = { accountId: '', scopeOptions: TENANT_ADMIN_SCOPES.slice(1), initialVisibility: 'organisation' };
    const { rerender } = render(<CreateAgentNew {...baseProps} {...props} triggerSubmit={false} />);

    await waitFor(() => expect(apiAskNudgebee.listTools).toHaveBeenCalledWith({ accountId: '' }));
    fillAndSubmit(rerender, props);

    await waitFor(() => expect(apiAskNudgebee.createAgent).toHaveBeenCalled());
    const payload = apiAskNudgebee.createAgent.mock.calls[0][0];
    expect(payload.account_id).toBe('');
    expect(payload.agent).toEqual(expect.objectContaining({ name: 'shared_agent', visibility: 'organisation', account_ids: [] }));
  });

  it("keeps the account's tool list (so MCP tools stay pickable) when an agent from an account is made organisation-wide", async () => {
    const props = { accountId: 'acct-1', scopeOptions: TENANT_ADMIN_SCOPES, initialVisibility: 'account' };
    const { rerender } = render(<CreateAgentNew {...baseProps} {...props} triggerSubmit={false} />);

    await waitFor(() => expect(apiAskNudgebee.listTools).toHaveBeenCalledWith({ accountId: 'acct-1' }));
    fireEvent.click(screen.getByRole('radio', { name: 'Organisation' }));
    await waitFor(() => expect(apiAskNudgebee.listTools).toHaveBeenLastCalledWith({ accountId: 'acct-1' }));

    fillAndSubmit(rerender, props);
    await waitFor(() => expect(apiAskNudgebee.createAgent).toHaveBeenCalled());
    expect(apiAskNudgebee.createAgent.mock.calls[0][0].account_id).toBe('');
  });

  it('keeps an account agent in its account', async () => {
    const props = { accountId: 'acct-1', scopeOptions: TENANT_ADMIN_SCOPES, initialVisibility: 'account' };
    const { rerender } = render(<CreateAgentNew {...baseProps} {...props} triggerSubmit={false} />);

    fillAndSubmit(rerender, props);
    await waitFor(() => expect(apiAskNudgebee.createAgent).toHaveBeenCalled());
    const payload = apiAskNudgebee.createAgent.mock.calls[0][0];
    expect(payload.account_id).toBe('acct-1');
    expect(payload.agent.visibility).toBe('account');
  });

  it('edits an organisation agent through its owner with the tenant-wide tool list', async () => {
    const agentData = {
      id: 'agent-org',
      name: 'org_agent',
      description: 'Organisation agent',
      status: 'enabled',
      tools: [],
      account_id: '',
      visibility: 'organisation',
      system_prompt: JSON.stringify({ role: '', instructions: ['Help'], constraints: [''], tool_usage: { toolUsage: '' }, examples: '' }),
    };
    const props = { accountId: '', editMode: true, agentData, scopeOptions: TENANT_ADMIN_SCOPES };
    const { rerender } = render(<CreateAgentNew {...baseProps} {...props} triggerSubmit={false} />);

    await waitFor(() => expect(apiAskNudgebee.listTools).toHaveBeenCalledWith({ accountId: '' }));
    expect(screen.queryByTestId('org-scope-field')).not.toBeInTheDocument();
    rerender(<CreateAgentNew {...baseProps} {...props} triggerSubmit />);

    await waitFor(() => expect(apiAskNudgebee.updateAgent).toHaveBeenCalled());
    expect(apiAskNudgebee.updateAgent.mock.calls[0][0].account_id).toBe('');
    // Saved without touching the instructions: the older-format prompt is sent back as stored.
    expect(apiAskNudgebee.updateAgent.mock.calls[0][0].agent.system_prompt).toBe(agentData.system_prompt);
    expect(apiAskNudgebee.updateAgent.mock.calls[0][0].agent.config).toEqual({});
  });

  it('links the skills picked in the form to a new account agent after it is created', async () => {
    const props = { accountId: 'acct-1', scopeOptions: TENANT_ADMIN_SCOPES, initialVisibility: 'account' };
    const { rerender } = render(<CreateAgentNew {...baseProps} {...props} triggerSubmit={false} />);

    fireEvent.click(await screen.findByRole('checkbox', { name: 'Select runbook' }));
    fillAndSubmit(rerender, props);
    await waitFor(() => expect(apiKnowledgeBase.mapKnowledgeBaseToAgent).toHaveBeenCalledWith('acct-1', 'kb-1', 'shared_agent'));
    expect(apiAskNudgebee.createAgent).toHaveBeenCalled();
  });

  it('keeps the skills ticked when visibility goes to Organisation and back', async () => {
    const props = { accountId: 'acct-1', scopeOptions: TENANT_ADMIN_SCOPES, initialVisibility: 'account' };
    const { rerender } = render(<CreateAgentNew {...baseProps} {...props} triggerSubmit={false} />);

    fireEvent.click(await screen.findByRole('checkbox', { name: 'Select runbook' }));
    fireEvent.click(screen.getByRole('radio', { name: 'Organisation' }));
    fireEvent.click(screen.getByRole('radio', { name: 'This account' }));
    expect(await screen.findByRole('checkbox', { name: 'Select runbook' })).toBeChecked();
    expect(apiKnowledgeBase.getKnowledgeBases).toHaveBeenCalledTimes(1);

    fillAndSubmit(rerender, props);
    await waitFor(() => expect(apiKnowledgeBase.mapKnowledgeBaseToAgent).toHaveBeenCalledWith('acct-1', 'kb-1', 'shared_agent'));
  });

  it('offers no Skills step for an organisation agent', async () => {
    const props = { accountId: '', scopeOptions: TENANT_ADMIN_SCOPES.slice(1), initialVisibility: 'organisation' };
    render(<CreateAgentNew {...baseProps} {...props} triggerSubmit={false} />);
    await waitFor(() => expect(apiAskNudgebee.listTools).toHaveBeenCalled());
    expect(screen.queryByText('Knowledge This Agent Prioritizes Or Always Loads')).not.toBeInTheDocument();
    expect(apiKnowledgeBase.getKnowledgeBases).not.toHaveBeenCalled();
  });

  it('saves max steps in the config and refuses a value above the server limit', async () => {
    const props = { accountId: 'acct-1', scopeOptions: TENANT_ADMIN_SCOPES, initialVisibility: 'account' };
    const { rerender } = render(<CreateAgentNew {...baseProps} {...props} triggerSubmit={false} />);
    const maxSteps = await screen.findByPlaceholderText('Server default: 50, or 10 when another agent calls it');

    fireEvent.change(maxSteps, { target: { value: '80' } });
    fillAndSubmit(rerender, props);
    expect(await screen.findByText('Max steps can only lower the server limit of 50.')).toBeInTheDocument();
    expect(apiAskNudgebee.createAgent).not.toHaveBeenCalled();

    fireEvent.change(maxSteps, { target: { value: '12' } });
    rerender(<CreateAgentNew {...baseProps} {...props} triggerSubmit={false} />);
    rerender(<CreateAgentNew {...baseProps} {...props} triggerSubmit />);
    await waitFor(() => expect(apiAskNudgebee.createAgent).toHaveBeenCalled());
    expect(apiAskNudgebee.createAgent.mock.calls[0][0].agent.config).toEqual({ max_turns: 12 });
  });

  it('saves memory and read-only in the config', async () => {
    const props = { accountId: 'acct-1', scopeOptions: TENANT_ADMIN_SCOPES, initialVisibility: 'account' };
    const { rerender } = render(<CreateAgentNew {...baseProps} {...props} triggerSubmit={false} />);
    fireEvent.click(await screen.findByLabelText(/^Use memory/));
    fireEvent.click(screen.getByLabelText(/^Read-only/));
    fillAndSubmit(rerender, props);
    await waitFor(() => expect(apiAskNudgebee.createAgent).toHaveBeenCalled());
    expect(apiAskNudgebee.createAgent.mock.calls[0][0].agent.config).toEqual({ memory: true, read_only: true });
  });

  it('refuses a variable that has no value', async () => {
    const props = { accountId: 'acct-1', scopeOptions: TENANT_ADMIN_SCOPES, initialVisibility: 'account' };
    const { rerender } = render(<CreateAgentNew {...baseProps} {...props} triggerSubmit={false} />);

    fireEvent.change(screen.getByPlaceholderText('Enter agent name'), { target: { value: 'shared_agent' } });
    fireEvent.change(screen.getByPlaceholderText('Describe what this agent does'), { target: { value: 'Shared agent' } });
    fireEvent.change(screen.getByPlaceholderText(/^## Role/), { target: { value: 'Namespace {{.namespace}} for {{.account_id}}' } });
    rerender(<CreateAgentNew {...baseProps} {...props} triggerSubmit />);
    expect(await screen.findByText(/{{.namespace}} has no value/)).toBeInTheDocument();
    expect(apiAskNudgebee.createAgent).not.toHaveBeenCalled();
  });
});
