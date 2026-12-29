import React from 'react';
import { fireEvent, render, screen } from '@testing-library/react';
import ApiTokens from '../ApiTokens';

// The "How to use" help differs by where the modal opens: the AI Gateway uses the token
// directly against the gateway endpoints; everywhere else against the app's JSON-RPC API.

jest.mock('@api1/user/', () => ({ __esModule: true, default: { listUserTokens: jest.fn().mockResolvedValue({ data: [] }) } }));
jest.mock('@hooks/useTenantBranding', () => ({ useBrandingConfig: () => ({ title: 'Brand' }) }));
jest.mock('@lib/externalUrls', () => ({ getAppBaseUrl: () => 'https://app.example.com' }));
jest.mock('../TokenList', () => ({ __esModule: true, default: () => null }));
jest.mock('../CreateTokenDialog', () => ({ __esModule: true, default: ({ open }) => (open ? <div>create-form-open</div> : null) }));

const openHelp = (props) => {
  render(<ApiTokens open title='API Tokens' onClose={jest.fn()} {...props} />);
  fireEvent.click(screen.getByText('How to use'));
  return document.body.textContent;
};

describe('ApiTokens — How to use', () => {
  it('describes a direct bearer call to the app API by default', () => {
    const text = openHelp();
    expect(text).toContain('https://app.example.com/api/rpc');
    expect(text).not.toContain('/api/auth/token');
  });

  it('describes direct bearer use against the gateway in the gateway variant', () => {
    const text = openHelp({ variant: 'gateway', gatewayBaseUrl: 'https://gw.example.com', defaultKind: 'gateway' });
    expect(text).toContain('curl https://gw.example.com/anthropic/v1/messages');
    expect(text).toContain('Authorization: Bearer <YOUR_NB_API_TOKEN>');
    ['/anthropic', '/openai', '/genai', '/v1'].forEach((p) => expect(text).toContain(`https://gw.example.com${p}`));
    expect(text).not.toContain('/api/graphql');
    expect(text).not.toContain('/api/auth/token');
  });
});

// Ticket #37959: "Generate token" opened the same list as "Manage tokens".
describe('ApiTokens — startWithCreate', () => {
  it('opens the Create form straight away only when asked', async () => {
    const { unmount } = render(<ApiTokens open title='API Tokens' onClose={jest.fn()} startWithCreate />);
    expect(await screen.findByText('create-form-open')).toBeInTheDocument();
    unmount();

    render(<ApiTokens open title='API Tokens' onClose={jest.fn()} />);
    expect(screen.queryByText('create-form-open')).not.toBeInTheDocument();
  });
});
