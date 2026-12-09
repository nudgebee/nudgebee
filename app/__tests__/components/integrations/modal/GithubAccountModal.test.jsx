import React from 'react';
import { render, screen, fireEvent, waitFor } from '@testing-library/react';
import '@testing-library/jest-dom';
import GithubAccountModal from '@components/integrations/modal/GithubAccountModal';
import apiIntegrations from '@api1/integrations';

jest.mock('@utils/colors');

// Modal → @ui/Modal (named export)
jest.mock('@ui/Modal', () => ({
  Modal: ({ open, title, children }) =>
    open ? (
      <div data-testid='modal'>
        <h2>{title}</h2>
        {children}
      </div>
    ) : null,
}));

// Button → @ui/Button (named, children → testid `btn-${children}`)
jest.mock('@ui/Button', () => ({
  Button: ({ children, onClick, id, disabled, loading }) => (
    <button data-testid={id || `btn-${children}`} onClick={onClick} disabled={disabled || loading}>
      {children}
    </button>
  ),
}));

// Input → @ui/Input (named, label + onChange(value))
jest.mock('@ui/Input', () => ({
  Input: ({ id, label, value, onChange, error, required }) => (
    <div>
      {label && (
        <label htmlFor={id}>
          {label}
          {required && '*'}
        </label>
      )}
      <input id={id} data-testid={id} value={value || ''} onChange={(e) => onChange?.(e.target.value)} />
      {error && <span>{error}</span>}
    </div>
  ),
}));

// ToggleGroup → @ui/ToggleGroup (named, options=[{value,label}], onChange(value))
jest.mock('@ui/ToggleGroup', () => ({
  ToggleGroup: ({ options = [], value: activeValue, onChange }) => (
    <div data-testid='toggle-group'>
      {options.map((opt) => (
        <button key={opt.value} data-active={activeValue === opt.value} disabled={opt.disabled} onClick={() => onChange?.(opt.value)}>
          {opt.label}
        </button>
      ))}
    </div>
  ),
}));

jest.mock('@ui/Tooltip', () => ({
  __esModule: true,
  default: ({ children }) => <div>{children}</div>,
}));

jest.mock('@shared/icons/SafeIcon', () => ({
  __esModule: true,
  default: ({ alt }) => <span data-testid={`icon-${alt}`}>icon</span>,
}));

jest.mock('@ui/Toast', () => ({
  toast: { success: jest.fn(), error: jest.fn() },
}));

jest.mock('next/image', () => ({
  __esModule: true,
  default: ({ alt }) => React.createElement('img', { alt }),
}));

jest.mock('@assets', () => ({ infoIcon: 'info-icon.svg' }));

jest.mock('@api1/integrations', () => ({
  __esModule: true,
  default: {
    listTicketConfigurationsByTool: jest.fn().mockResolvedValue({ data: [] }),
    createTicketIntegration: jest.fn().mockResolvedValue({
      data: { data: { ticket_integration_create_config: { id: 'new-id-123' } } },
    }),
    testTicketConnectionByConfig: jest.fn().mockResolvedValue({ success: true }),
  },
}));

jest.mock('@api1/tickets', () => ({
  __esModule: true,
  default: {
    listTicketConfigurations: jest.fn().mockResolvedValue({ data: [] }),
  },
}));

jest.mock('src/utils/common', () => ({
  getAccountCreationSuccessMsg: jest.fn().mockReturnValue('Account created successfully!'),
}));

global.fetch = jest.fn().mockResolvedValue({
  json: jest.fn().mockResolvedValue({ githubAppName: 'nudgebee' }),
});

describe('GithubAccountModal', () => {
  const defaultProps = {
    openModal: true,
    handleClose: jest.fn(),
  };

  beforeEach(() => {
    jest.clearAllMocks();
    global.fetch = jest.fn().mockResolvedValue({
      json: jest.fn().mockResolvedValue({ githubAppName: 'nudgebee' }),
    });
  });

  it('renders modal when open is true', () => {
    render(<GithubAccountModal {...defaultProps} />);
    expect(screen.getByTestId('modal')).toBeInTheDocument();
    expect(screen.getByText('Add Github Account')).toBeInTheDocument();
  });

  it('does not render modal when open is false', () => {
    render(<GithubAccountModal {...defaultProps} openModal={false} />);
    expect(screen.queryByTestId('modal')).not.toBeInTheDocument();
  });

  it('renders auth type selection in add mode', () => {
    render(<GithubAccountModal {...defaultProps} />);
    expect(screen.getByText('Application')).toBeInTheDocument();
    expect(screen.getByText('User Token')).toBeInTheDocument();
  });

  it('shows github-app auth content by default', () => {
    render(<GithubAccountModal {...defaultProps} />);
    expect(screen.getByTestId('authenticate-btn')).toBeInTheDocument();
  });

  it('shows user token fields when User Token toggle is selected', () => {
    render(<GithubAccountModal {...defaultProps} />);
    fireEvent.click(screen.getByText('User Token'));
    expect(screen.getByLabelText(/^Name/)).toBeInTheDocument();
    expect(screen.getByLabelText(/^Username/)).toBeInTheDocument();
    expect(screen.getByLabelText(/^Token/)).toBeInTheDocument();
  });

  it('shows Edit Github Account title and Update button in edit mode', () => {
    const editConfig = { id: 'edit-123', name: 'My Github', url: 'api.github.com', username: 'testuser' };
    render(<GithubAccountModal {...defaultProps} editConfig={editConfig} />);
    expect(screen.getByText('Edit Github Account')).toBeInTheDocument();
    expect(screen.getByTestId('update-github-acc')).toBeInTheDocument();
  });

  it('prefills fields in edit mode', () => {
    const editConfig = { id: 'edit-123', name: 'My Github', url: 'api.github.com', username: 'testuser' };
    render(<GithubAccountModal {...defaultProps} editConfig={editConfig} />);
    expect(screen.getByLabelText(/^Name/)).toHaveValue('My Github');
  });

  it('calls handleClose when Cancel button is clicked', () => {
    render(<GithubAccountModal {...defaultProps} />);
    fireEvent.click(screen.getByTestId('cancel-btn'));
    expect(defaultProps.handleClose).toHaveBeenCalled();
  });

  it('shows validation errors when saving empty user-token form', async () => {
    render(<GithubAccountModal {...defaultProps} />);
    fireEvent.click(screen.getByText('User Token'));
    fireEvent.click(screen.getByTestId('create-github-acc'));
    await waitFor(() => {
      expect(screen.getByText('Name is required')).toBeInTheDocument();
    });
  });

  describe('GitHub URL', () => {
    const fill = (id, value) => fireEvent.change(screen.getByTestId(id), { target: { value } });
    const fillTokenForm = () => {
      fill('githubName', 'my-github');
      fill('githubUserName', 'octo');
      fill('githubToken', 'ghp_example_token');
    };

    it('defaults to api.github.com and saves it unchanged', async () => {
      render(<GithubAccountModal {...defaultProps} />);
      fireEvent.click(screen.getByText('User Token'));
      expect(screen.getByTestId('githubUrl')).toHaveValue('api.github.com');

      fillTokenForm();
      fireEvent.click(screen.getByTestId('create-github-acc'));
      await waitFor(() => expect(apiIntegrations.createTicketIntegration).toHaveBeenCalled());
      expect(apiIntegrations.createTicketIntegration.mock.calls[0][0].url).toBe('api.github.com');
    });

    it('tests and saves an Enterprise Server URL', async () => {
      render(<GithubAccountModal {...defaultProps} />);
      fireEvent.click(screen.getByText('User Token'));
      fill('githubUrl', 'https://github.example.com');
      fillTokenForm();

      fireEvent.click(screen.getByTestId('test-github-connection'));
      await waitFor(() => expect(apiIntegrations.testTicketConnectionByConfig).toHaveBeenCalled());
      expect(apiIntegrations.testTicketConnectionByConfig.mock.calls[0][0].url).toBe('https://github.example.com');

      fireEvent.click(screen.getByTestId('create-github-acc'));
      await waitFor(() => expect(apiIntegrations.createTicketIntegration).toHaveBeenCalled());
      expect(apiIntegrations.createTicketIntegration.mock.calls[0][0].url).toBe('https://github.example.com');
    });

    // Update used to send api.github.com, turning an Enterprise integration back into a github.com one.
    it('keeps a stored Enterprise URL when editing', async () => {
      const editConfig = { id: 'cfg-1', name: 'enterprise', username: 'octo', url: 'https://github.example.com', auth_type: 'token' };
      render(<GithubAccountModal {...defaultProps} editConfig={editConfig} />);
      expect(screen.getByTestId('githubUrl')).toHaveValue('https://github.example.com');

      fireEvent.click(screen.getByTestId('update-github-acc'));
      await waitFor(() => expect(apiIntegrations.createTicketIntegration).toHaveBeenCalled());
      expect(apiIntegrations.createTicketIntegration.mock.calls[0][0]).toMatchObject({ id: 'cfg-1', url: 'https://github.example.com' });
    });

    it('falls back to api.github.com when the field is emptied', async () => {
      render(<GithubAccountModal {...defaultProps} />);
      fireEvent.click(screen.getByText('User Token'));
      fill('githubUrl', '');
      fillTokenForm();
      fireEvent.click(screen.getByTestId('create-github-acc'));
      await waitFor(() => expect(apiIntegrations.createTicketIntegration).toHaveBeenCalled());
      expect(apiIntegrations.createTicketIntegration.mock.calls[0][0].url).toBe('api.github.com');
    });

    it('saves a customer-owned GitHub App with its key, and no token', async () => {
      render(<GithubAccountModal {...defaultProps} />);
      fireEvent.click(screen.getByText('Own GitHub App'));
      fill('githubName', 'acme-ghes-app');
      fill('githubUrl', 'https://github.example.com');
      fill('githubUserName', 'acme');
      fill('githubAppId', '4242');
      fill('githubAppKey', 'test-private-key-pem');
      expect(screen.queryByTestId('githubToken')).not.toBeInTheDocument();

      fireEvent.click(screen.getByTestId('create-github-acc'));
      await waitFor(() => expect(apiIntegrations.createTicketIntegration).toHaveBeenCalled());
      expect(apiIntegrations.createTicketIntegration.mock.calls[0][0]).toMatchObject({
        url: 'https://github.example.com',
        username: 'acme',
        auth_type: 'application',
        app_id: '4242',
        private_key: 'test-private-key-pem',
        password: '',
      });
    });

    it('requires a numeric App ID and a private key for an own GitHub App', async () => {
      render(<GithubAccountModal {...defaultProps} />);
      fireEvent.click(screen.getByText('Own GitHub App'));
      fill('githubName', 'acme-ghes-app');
      fill('githubUserName', 'acme');
      fill('githubAppId', 'abc');
      fireEvent.click(screen.getByTestId('create-github-acc'));
      await waitFor(() => expect(screen.getByText('Enter the numeric App ID from your GitHub App settings')).toBeInTheDocument());
      expect(screen.getByText('Private key is required')).toBeInTheDocument();
      expect(apiIntegrations.createTicketIntegration).not.toHaveBeenCalled();
    });

    // The key is never sent to the browser; an edit that leaves it blank keeps the stored one.
    it('edits an own GitHub App without resending its key', async () => {
      const editConfig = {
        id: 'cfg-2',
        name: 'acme-ghes-app',
        username: 'acme',
        url: 'https://github.example.com',
        auth_type: 'application',
        app_id: '4242',
      };
      render(<GithubAccountModal {...defaultProps} editConfig={editConfig} />);
      expect(screen.getByTestId('githubAppId')).toHaveValue('4242');
      expect(screen.getByTestId('githubAppKey')).toHaveValue('');

      fireEvent.click(screen.getByTestId('update-github-acc'));
      await waitFor(() => expect(apiIntegrations.createTicketIntegration).toHaveBeenCalled());
      const sent = apiIntegrations.createTicketIntegration.mock.calls[0][0];
      expect(sent).toMatchObject({ id: 'cfg-2', auth_type: 'application', app_id: '4242', url: 'https://github.example.com' });
      expect(sent).not.toHaveProperty('private_key');
    });
  });
});
