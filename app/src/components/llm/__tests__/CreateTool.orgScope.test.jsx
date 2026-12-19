import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import CreateTool from '@components/llm/CreateTool';
import apiAskNudgebee from '@api1/ask-nudgebee';
import { toast as snackbar } from '@ui/Toast';
import { isTenantAdmin } from '@lib/auth';

jest.mock('@api1/ask-nudgebee', () => ({
  __esModule: true,
  default: { createTool: jest.fn(), updateTool: jest.fn() },
}));
jest.mock('@api1/user', () => ({
  __esModule: true,
  default: { listAccounts: jest.fn(() => Promise.resolve([{ id: 'acct-2', account_name: 'Staging', cloud_provider: 'AWS' }])) },
}));
jest.mock('@ui/Toast', () => ({ toast: { success: jest.fn(), error: jest.fn() } }));
jest.mock('@lib/auth', () => ({ ...jest.requireActual('@lib/auth'), isTenantAdmin: jest.fn(() => false), isSuperAdmin: jest.fn(() => false) }));

const TENANT_ADMIN_SCOPES = [
  { value: 'account', label: 'This account' },
  { value: 'organisation', label: 'Organisation' },
  { value: 'selected_accounts', label: 'Selected accounts' },
];

const fill = () => {
  fireEvent.change(screen.getByPlaceholderText('Enter tool name'), { target: { value: 'shared_tool' } });
  fireEvent.change(screen.getByPlaceholderText('Describe what this tool does'), { target: { value: 'A shared tool' } });
  fireEvent.change(screen.getByPlaceholderText('e.g., alpine:latest or myrepo/myimage:tag'), { target: { value: 'alpine:latest' } });
};

const renderForm = (props = {}) => render(<CreateTool accountId='acct-1' handleClose={jest.fn()} allTools={[]} {...props} />);

beforeEach(() => {
  jest.clearAllMocks();
  isTenantAdmin.mockReturnValue(false);
  apiAskNudgebee.updateTool.mockResolvedValue({ data: { data: { ai_update_tool: { data: { id: 'tool-1' } } } } });
  apiAskNudgebee.createTool.mockResolvedValue({ data: { data: { ai_create_tool: { data: { id: 'tool-1' } } } } });
});

describe('CreateTool "Who can use it" (#41073)', () => {
  it('has no scope field without scope options (account admins)', () => {
    renderForm();
    expect(screen.queryByTestId('org-scope-field')).not.toBeInTheDocument();
  });

  it('creates an organisation tool with no account and visibility in the tool', async () => {
    renderForm({ scopeOptions: TENANT_ADMIN_SCOPES });
    fill();
    fireEvent.click(screen.getByRole('radio', { name: 'Organisation' }));
    fireEvent.click(screen.getByRole('button', { name: 'Submit' }));

    await waitFor(() => expect(apiAskNudgebee.createTool).toHaveBeenCalled());
    const payload = apiAskNudgebee.createTool.mock.calls[0][0];
    expect(payload.account_id).toBe('');
    expect(payload.tool).toEqual(expect.objectContaining({ name: 'shared_tool', visibility: 'organisation', account_ids: [] }));
  });

  it('keeps an account tool in its account', async () => {
    renderForm({ scopeOptions: TENANT_ADMIN_SCOPES });
    fill();
    fireEvent.click(screen.getByRole('button', { name: 'Submit' }));

    await waitFor(() => expect(apiAskNudgebee.createTool).toHaveBeenCalled());
    const payload = apiAskNudgebee.createTool.mock.calls[0][0];
    expect(payload.account_id).toBe('acct-1');
    expect(payload.tool.visibility).toBe('account');
  });

  it('asks for at least one account for "Selected accounts"', async () => {
    renderForm({ scopeOptions: TENANT_ADMIN_SCOPES });
    fill();
    fireEvent.click(screen.getByRole('radio', { name: 'Selected accounts' }));
    fireEvent.click(screen.getByRole('button', { name: 'Submit' }));

    expect(snackbar.error).toHaveBeenCalledWith('Pick at least one account to share this tool with');
    expect(apiAskNudgebee.createTool).not.toHaveBeenCalled();
  });

  it("surfaces the backend's reason when the name is taken in another account", async () => {
    apiAskNudgebee.createTool.mockResolvedValue({
      data: { errors: [{ message: 'tool "shared_tool" already exists in account Prod; rename it first' }] },
    });
    renderForm({ scopeOptions: TENANT_ADMIN_SCOPES, initialVisibility: 'organisation' });
    fill();
    fireEvent.click(screen.getByRole('button', { name: 'Submit' }));

    await waitFor(() =>
      expect(snackbar.error).toHaveBeenCalledWith('Failed to create tool - tool "shared_tool" already exists in account Prod; rename it first')
    );
  });
});

describe('CreateTool environment variables and Kubernetes secret', () => {
  const savedTool = {
    id: 'tool-1',
    name: 'report',
    description: 'Builds a report',
    executor_type: 'container',
    status: 'enabled',
    config: { image: 'report:1', command: ['report'], read_only: true, env_vars: { REGION: 'us-east-1' }, timeout: 30 },
  };

  it('shows saved env vars and sends them back on an unrelated edit', async () => {
    renderForm({ editMode: true, toolData: savedTool });
    expect(screen.getByDisplayValue('REGION')).toBeInTheDocument();
    expect(screen.getByDisplayValue('us-east-1')).toBeInTheDocument();

    fireEvent.change(screen.getByPlaceholderText('Describe what this tool does'), { target: { value: 'Builds the daily report' } });
    fireEvent.click(screen.getByRole('button', { name: 'Update' }));

    await waitFor(() => expect(apiAskNudgebee.updateTool).toHaveBeenCalled());
    const { config } = apiAskNudgebee.updateTool.mock.calls[0][0].tool;
    expect(config.env_vars).toEqual({ REGION: 'us-east-1' });
    // A setting the form doesn't show survives too.
    expect(config.timeout).toBe(30);
    expect(config).not.toHaveProperty('k8s_secret');
  });

  it("sends added env vars and a tenant admin's secret", async () => {
    isTenantAdmin.mockReturnValue(true);
    renderForm();
    fill();
    fireEvent.click(screen.getByRole('button', { name: 'Add variable' }));
    fireEvent.change(screen.getByPlaceholderText('key'), { target: { value: 'REGION' } });
    fireEvent.change(screen.getByPlaceholderText('value'), { target: { value: 'eu-west-1' } });
    fireEvent.change(screen.getByPlaceholderText('e.g., my-secret or my-namespace/my-secret'), { target: { value: ' reports/creds ' } });
    fireEvent.click(screen.getByRole('button', { name: 'Submit' }));

    await waitFor(() => expect(apiAskNudgebee.createTool).toHaveBeenCalled());
    const { config } = apiAskNudgebee.createTool.mock.calls[0][0].tool;
    expect(config.env_vars).toEqual({ REGION: 'eu-west-1' });
    expect(config.k8s_secret).toBe('reports/creds');
  });

  it('locks the secret, and the image and command of a tool that mounts one, for an account admin', () => {
    renderForm({ editMode: true, toolData: { ...savedTool, config: { ...savedTool.config, k8s_secret: 'creds' } } });
    expect(screen.getByPlaceholderText('e.g., my-secret or my-namespace/my-secret')).toBeDisabled();
    expect(screen.getByPlaceholderText('e.g., alpine:latest or myrepo/myimage:tag')).toBeDisabled();
    expect(screen.getByText('Only a tenant admin can set the Kubernetes secret.')).toBeInTheDocument();
  });

  it("saves an account admin's description edit of a secret-mounting tool with its image, command, env and secret unchanged", async () => {
    const mounted = {
      ...savedTool,
      config: { ...savedTool.config, command: ['sh', '-c', 'report --daily'], env_vars: { RETRIES: 3 }, k8s_secret: 'creds' },
    };
    renderForm({ editMode: true, toolData: mounted });
    expect(screen.getByDisplayValue('RETRIES')).toBeDisabled();
    expect(screen.getByRole('button', { name: 'Add variable' })).toBeDisabled();

    fireEvent.change(screen.getByPlaceholderText('Describe what this tool does'), { target: { value: 'Builds the daily report' } });
    fireEvent.click(screen.getByRole('button', { name: 'Update' }));

    await waitFor(() => expect(apiAskNudgebee.updateTool).toHaveBeenCalled());
    const { config } = apiAskNudgebee.updateTool.mock.calls[0][0].tool;
    expect(config.command).toEqual(['sh', '-c', 'report --daily']);
    expect(config.env_vars).toEqual({ RETRIES: 3 });
    expect(config.k8s_secret).toBe('creds');
    expect(config.image).toBe('report:1');
  });
});
