import React from 'react';
import { render, screen } from '@testing-library/react';

jest.mock('@pages/api/auth/[...nextauth]', () => ({ authOptions: { providers: [] } }));
jest.mock('next-auth/react', () => ({ getProviders: jest.fn(), signIn: jest.fn() }));
jest.mock('next/router', () => ({ useRouter: () => ({ query: {}, push: jest.fn(), replace: jest.fn(), isReady: true }) }));
jest.mock('next/head', () => ({ __esModule: true, default: ({ children }: any) => <>{children}</> }));
jest.mock('@hooks/useTenantBranding', () => ({ useBrandingConfig: () => ({ loading: false }) }));
jest.mock('@lib/license', () => ({ getLicenseDetails: jest.fn() }));
jest.mock('@lib/selfSignup', () => ({ HOUSE_SIGNUP_CONTACT_EMAIL: '', isSelfSignupAllowed: jest.fn() }));
jest.mock('@lib/serverBranding', () => ({ awaitServerBrandingReady: jest.fn(), brandHostFromHeaders: jest.fn(), resolveServerBranding: jest.fn() }));
jest.mock('@shared/auth/SignInProviderExtraSlot', () => ({ SignInProviderExtraSlot: () => <button>Sign in with SSO</button> }));
jest.mock('@components/auth/AuthTemplateV2', () => ({ AuthTemplateV2: ({ children }: any) => <div>{children}</div> }));

import SignInV2 from '@pages/signin';

const EMPTY_STATE = /No authentication providers are enabled/;

describe('signin page with no NextAuth providers', () => {
  it('shows the SSO button when SAML is the only sign-in method', () => {
    render(<SignInV2 providers={{}} samlEnabled={true} />);
    expect(screen.queryByText(EMPTY_STATE)).toBeNull();
    expect(screen.getByText('Sign in with SSO')).toBeTruthy();
  });

  it('tolerates a null providers map when SAML is on', () => {
    render(<SignInV2 providers={null} samlEnabled={true} />);
    expect(screen.getByText('Sign in with SSO')).toBeTruthy();
  });

  it('still shows the empty state when nothing at all is enabled', () => {
    render(<SignInV2 providers={{}} samlEnabled={false} />);
    expect(screen.getByText(EMPTY_STATE)).toBeTruthy();
  });
});
