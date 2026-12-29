import React from 'react';
import { render, screen, fireEvent, act, waitFor } from '@testing-library/react';
import '@testing-library/jest-dom';
import VmAgentCredentialsDialog from '@components/integrations/modal/VmAgentCredentialsDialog';

const mockListK8sAccAgentHealth = jest.fn();
jest.mock('@api1/kubernetes1', () => ({
  __esModule: true,
  default: { listK8sAccAgentHealth: (...args) => mockListK8sAccAgentHealth(...args) },
}));

// Source now uses @ui/Modal (handleClose, title, open, children).
// Old NDialog mock is gone; mock the new Modal and expose a close button.
jest.mock('@ui/Modal', () => ({
  Modal: ({ open, handleClose, title, children }) =>
    open ? (
      <div data-testid='dialog'>
        <span data-testid='dialog-title'>{title}</span>
        <button data-testid='dialog-close' onClick={handleClose} />
        {children}
      </div>
    ) : null,
}));

// CopyButton moved from @components/integrations/modal/CopyButton to @shared/buttons/CopyButton
jest.mock('@shared/buttons/CopyButton', () => ({
  __esModule: true,
  default: ({ text }) => <button data-testid='copy-btn' data-text={text} />,
}));

jest.mock('@hooks/useTenantBranding', () => ({
  useBrandingConfig: jest.fn().mockReturnValue({ relayUrl: 'https://relay.example.com', signingPublicKey: '' }),
}));

jest.mock('@lib/externalUrls', () => ({
  docsUrl: jest.fn((path) => `https://docs.example.com${path}`),
}));

jest.mock('@utils/colors');

const baseProps = {
  open: true,
  onClose: jest.fn(),
  accessKey: 'test_access_key',
  accessSecret: 'test_access_secret',
};

describe('VmAgentCredentialsDialog', () => {
  describe('rendering', () => {
    it('renders nothing when accessKey is missing', () => {
      render(<VmAgentCredentialsDialog {...baseProps} accessKey={null} />);
      expect(screen.queryByTestId('dialog')).not.toBeInTheDocument();
    });

    it('renders nothing when accessSecret is missing', () => {
      render(<VmAgentCredentialsDialog {...baseProps} accessSecret={null} />);
      expect(screen.queryByTestId('dialog')).not.toBeInTheDocument();
    });

    it('renders dialog when both accessKey and accessSecret are provided', () => {
      render(<VmAgentCredentialsDialog {...baseProps} />);
      expect(screen.getByTestId('dialog')).toBeInTheDocument();
    });

    it('does not render when open=false', () => {
      render(<VmAgentCredentialsDialog {...baseProps} open={false} />);
      expect(screen.queryByTestId('dialog')).not.toBeInTheDocument();
    });

    it('shows accessKey value', () => {
      render(<VmAgentCredentialsDialog {...baseProps} />);
      expect(screen.getAllByText('test_access_key').length).toBeGreaterThan(0);
    });

    it('shows accessSecret value', () => {
      render(<VmAgentCredentialsDialog {...baseProps} />);
      expect(screen.getAllByText('test_access_secret').length).toBeGreaterThan(0);
    });

    it('shows "Save these credentials now" warning', () => {
      render(<VmAgentCredentialsDialog {...baseProps} />);
      expect(screen.getByText(/Save these credentials now/)).toBeInTheDocument();
    });
  });

  describe('deploy method tabs', () => {
    it('shows script deploy content by default', () => {
      render(<VmAgentCredentialsDialog {...baseProps} />);
      expect(screen.getByText(/curl.*install\.sh/s)).toBeInTheDocument();
    });
  });

  describe('install sources (#44151: installs that pull from their own registry)', () => {
    const { useBrandingConfig } = jest.requireMock('@hooks/useTenantBranding');
    const copiedFor = (label) => {
      fireEvent.click(screen.getByText(label));
      return screen.getAllByTestId('copy-btn').at(-1).getAttribute('data-text');
    };

    afterEach(() => {
      useBrandingConfig.mockReturnValue({ relayUrl: 'https://relay.example.com', signingPublicKey: '' });
    });

    it('keeps the public sources when the install sets none', () => {
      render(<VmAgentCredentialsDialog {...baseProps} />);
      const script = copiedFor('Linux');
      expect(script).toContain('curl -fsSL https://registry.nudgebee.com/downloads/forager/latest/install.sh |');
      expect(script).not.toContain('NB_DOWNLOAD_URL');
      expect(copiedFor('Docker')).toContain('registry.nudgebee.com/nudgebee-forager:latest');
      const helm = copiedFor('Helm');
      expect(helm).toContain('oci://registry.nudgebee.com/nudgebee-forager-chart');
      expect(helm).not.toContain('image.repository');
    });

    it('points every command at the configured mirror', () => {
      useBrandingConfig.mockReturnValue({
        relayUrl: 'https://relay.example.com',
        signingPublicKey: '',
        foragerDownloadUrl: 'https://files.example.com/forager/',
        foragerImage: 'registry.example.com:5000/nb/forager:0.1.5',
        foragerChart: 'oci://registry.example.com:5000/nb/charts/forager',
      });
      render(<VmAgentCredentialsDialog {...baseProps} />);

      const linux = copiedFor('Linux');
      expect(linux).toContain('curl -fsSL https://files.example.com/forager/latest/download/install.sh |');
      expect(linux).toContain('NB_DOWNLOAD_URL=https://files.example.com/forager \\\n  bash');
      expect(copiedFor('macOS')).toContain("NB_DOWNLOAD_URL='https://files.example.com/forager'");
      const windows = copiedFor('Windows');
      expect(windows).toContain("$env:NB_DOWNLOAD_URL='https://files.example.com/forager'");
      expect(windows).toContain('iwr -useb https://files.example.com/forager/latest/download/install.ps1 | iex');
      expect(copiedFor('Docker')).toMatch(/registry\.example\.com:5000\/nb\/forager:0\.1\.5$/);
      expect(copiedFor('Docker Compose')).toContain('image: registry.example.com:5000/nb/forager:0.1.5');
      const helm = copiedFor('Helm');
      expect(helm).toContain('oci://registry.example.com:5000/nb/charts/forager');
      expect(helm).toContain('--set image.repository=registry.example.com:5000/nb/forager');
      expect(helm).not.toContain('registry.nudgebee.com');
      // The command shown matches the one copied.
      expect(screen.getByText('registry.example.com:5000/nb/forager')).toBeInTheDocument();
    });
  });

  describe('close', () => {
    it('calls onClose when dialog is closed', () => {
      const onClose = jest.fn();
      render(<VmAgentCredentialsDialog {...baseProps} onClose={onClose} />);
      fireEvent.click(screen.getByTestId('dialog-close'));
      expect(onClose).toHaveBeenCalledTimes(1);
    });
  });

  describe('agent connection phases (#13 QA follow-up: proxy agent should auto-close like K8s)', () => {
    beforeEach(() => {
      jest.useFakeTimers();
      mockListK8sAccAgentHealth.mockReset();
    });

    afterEach(() => {
      jest.useRealTimers();
    });

    it('shows a waiting loader while no agent has reported in yet', async () => {
      mockListK8sAccAgentHealth.mockResolvedValue({ data: { data: { agent: [] } } });
      await act(async () => {
        render(<VmAgentCredentialsDialog {...baseProps} accountId='acc-1' />);
      });
      await waitFor(() => expect(screen.getByTestId('vm-agent-install-waiting')).toBeInTheDocument());
    });

    it("does not auto-close on the 'shared' phase — it cannot confirm the new agent connected", async () => {
      const onClose = jest.fn();
      mockListK8sAccAgentHealth.mockResolvedValue({ data: { data: { agent: [{ status: 'CONNECTED' }] } } });
      await act(async () => {
        render(<VmAgentCredentialsDialog {...baseProps} accountId='acc-1' onClose={onClose} />);
      });
      // First poll for a brand-new account reports the agent as already
      // connected, which the dialog can't attribute to *this* install — see
      // the 'shared' phase, not 'connected'.
      await waitFor(() => expect(screen.getByTestId('vm-agent-install-shared')).toBeInTheDocument());
      act(() => jest.advanceTimersByTime(10000));
      expect(onClose).not.toHaveBeenCalled();
    });

    it("auto-closes a short delay after this install's own agent reports in, so the user still sees the success banner", async () => {
      const onClose = jest.fn();
      mockListK8sAccAgentHealth
        .mockResolvedValueOnce({ data: { data: { agent: [] } } })
        .mockResolvedValue({ data: { data: { agent: [{ status: 'CONNECTED' }] } } });
      await act(async () => {
        render(<VmAgentCredentialsDialog {...baseProps} accountId='acc-1' onClose={onClose} />);
      });
      await waitFor(() => expect(screen.getByTestId('vm-agent-install-waiting')).toBeInTheDocument());
      await act(async () => {
        jest.advanceTimersByTime(10000);
      });
      await waitFor(() => expect(screen.getByTestId('vm-agent-install-connected')).toBeInTheDocument());
      expect(onClose).not.toHaveBeenCalled();
      act(() => jest.advanceTimersByTime(2500));
      expect(onClose).toHaveBeenCalledTimes(1);
    });

    it('does not auto-close while still waiting for the agent', async () => {
      const onClose = jest.fn();
      mockListK8sAccAgentHealth.mockResolvedValue({ data: { data: { agent: [] } } });
      render(<VmAgentCredentialsDialog {...baseProps} accountId='acc-1' onClose={onClose} />);
      await waitFor(() => expect(screen.getByTestId('vm-agent-install-waiting')).toBeInTheDocument());
      act(() => jest.advanceTimersByTime(10000));
      expect(onClose).not.toHaveBeenCalled();
    });
  });
});
