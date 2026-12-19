import React from 'react';
import { act, render, screen, waitFor } from '@testing-library/react';
import '@testing-library/jest-dom';
import { SetupGateProvider, setupRedirectTarget, useSetupGate } from '@context/SetupGateContext';
import { evaluateOnboarding } from '@lib/onboardingReadiness';

jest.mock('src/utils/colors');

const mockReplace = jest.fn();
let pathname = '/home';
jest.mock('next/router', () => ({ useRouter: () => ({ replace: mockReplace, pathname }) }));

let session: unknown = { roles: ['tenant_admin'], tenant: { id: 't1' }, uiFeatures: { setupCenter: true } };
let sessionStatus = 'authenticated';
jest.mock('next-auth/react', () => ({ useSession: () => ({ data: session, status: sessionStatus }) }));

const mockGetAllAccount = jest.fn();
jest.mock('@api1/account', () => ({ __esModule: true, default: { getAllAccount: () => mockGetAllAccount() } }));

const mockListK8sAccAgentHealth = jest.fn();
jest.mock('@api1/kubernetes1', () => ({ __esModule: true, default: { listK8sAccAgentHealth: (ids: string[]) => mockListK8sAccAgentHealth(ids) } }));
// Defaults every requested id to CONNECTED, so existing tests that never asked
// about agent health keep seeing a K8s row resolve to `done`.
const agentHealth = (ids: string[], status = 'CONNECTED') => ({ data: { data: { agent: ids.map((id) => ({ cloud_account_id: id, status })) } } });

// `locked` is built from this now (#9), not from the account lookup — see the
// file's own doc comment. Mocked directly rather than through `@lib/UserService`'s
// `getTenantAttributes`, the same reason the context itself avoids that helper
// (its cache key carries no tenant id).
const mockQueryGraphQL = jest.fn();
jest.mock('@lib/HttpService', () => ({ __esModule: true, queryGraphQL: (...args: unknown[]) => mockQueryGraphQL(...args) }));
const setupCompletedResponse = (completed: boolean) => ({
  data: { data: { tenant_attributes_v2: { rows: completed ? [{ name: 'setup_completed', value: 'true' }] : [] } } },
});

// `toHaveTextContent` substring-matches. A probe rendering 'locked'/'unlocked'
// therefore made every `toHaveTextContent('locked')` pass in *both* states,
// because 'unlocked' contains 'locked' — assertions that read fine and tested
// nothing. These tokens share no substring, so they mean what they say.
const state = (loading: boolean, locked: boolean) => (loading ? 'PENDING' : locked ? 'GATED' : 'OPEN');

const Probe = () => {
  const { loading, locked } = useSetupGate();
  return <div data-testid='probe'>{state(loading, locked)}</div>;
};

const renderGate = () =>
  render(
    <SetupGateProvider>
      <Probe />
    </SetupGateProvider>
  );

// For the tests below that are really about `hasConnectedAccount` (account-row
// filtering, agent health, the established-tenant grace period) rather than
// about `locked` — that signal no longer drives the gate, but it's still
// computed and exposed, and still worth getting right on its own terms.
const HasAccountProbe = () => {
  const { loading, hasConnectedAccount } = useSetupGate();
  return <div data-testid='has-account'>{loading ? 'PENDING' : String(hasConnectedAccount)}</div>;
};

const renderHasAccountProbe = () =>
  render(
    <SetupGateProvider>
      <HasAccountProbe />
    </SetupGateProvider>
  );

const accounts = (all: unknown[]) => ({ data: { all_accounts: all } });
const account = (over: Record<string, unknown> = {}) => ({ id: 'a1', status: 'active', ...over });

beforeEach(() => {
  jest.clearAllMocks();
  pathname = '/home';
  session = { roles: ['tenant_admin'], tenant: { id: 't1' }, uiFeatures: { setupCenter: true } };
  sessionStatus = 'authenticated';
  mockGetAllAccount.mockResolvedValue(accounts([]));
  mockListK8sAccAgentHealth.mockResolvedValue(agentHealth([]));
  mockQueryGraphQL.mockResolvedValue(setupCompletedResponse(false));
});

describe('the context default (no provider ancestor)', () => {
  it('is not loading', () => {
    render(<Probe />);
    expect(screen.getByTestId('probe')).toHaveTextContent('OPEN');
  });
});

describe('the rule', () => {
  it('gates a tenant that has not completed setup', async () => {
    renderGate();
    await waitFor(() => expect(screen.getByTestId('probe')).toHaveTextContent('GATED'));
  });

  it('lets a tenant that has completed setup through', async () => {
    mockQueryGraphQL.mockResolvedValue(setupCompletedResponse(true));
    renderGate();
    await waitFor(() => expect(screen.getByTestId('probe')).toHaveTextContent('OPEN'));
  });

  // The whole point of persisting it server-side: setup state belongs to the
  // tenant, so a second admin on a first login inherits it rather than
  // starting over, and it is never embedded in the session/JWT.
  it('does not care which browser or which user is asking', async () => {
    mockQueryGraphQL.mockResolvedValue(setupCompletedResponse(true));
    session = { roles: ['tenant_admin'], tenant: { id: 't1' }, email: 'second.admin@example.com', uiFeatures: { setupCenter: true } };
    renderGate();
    await waitFor(() => expect(screen.getByTestId('probe')).toHaveTextContent('OPEN'));
  });

  it('stays locked regardless of how many accounts are connected — that no longer unlocks it', async () => {
    mockGetAllAccount.mockResolvedValue(accounts([account(), account({ id: 'a2', cloud_provider: 'AWS' })]));
    renderGate();
    await waitFor(() => expect(screen.getByTestId('probe')).toHaveTextContent('GATED'));
  });
});

describe('what counts as an account (hasConnectedAccount, no longer what unlocks the gate)', () => {
  // Deliberately a superset of the Setup Center's own filter. If the card could
  // see an account the gate could not, it would offer a way out on a route the
  // guard bounces straight back.
  it('counts a deactivated account — a paused tenant is not a new one', async () => {
    mockGetAllAccount.mockResolvedValue(accounts([account({ status: 'inactive' })]));
    renderHasAccountProbe();
    await waitFor(() => expect(screen.getByTestId('has-account')).toHaveTextContent('true'));
  });

  it('does not count a deleted account', async () => {
    mockGetAllAccount.mockResolvedValue(accounts([account({ status: 'deleted' })]));
    renderHasAccountProbe();
    await waitFor(() => expect(screen.getByTestId('has-account')).toHaveTextContent('false'));
  });

  it('does not count the demo account', async () => {
    mockGetAllAccount.mockResolvedValue(accounts([account({ id: 'demo' })]));
    renderHasAccountProbe();
    await waitFor(() => expect(screen.getByTestId('has-account')).toHaveTextContent('false'));
  });
});

// A K8s row used to unlock the whole nav the instant it existed, before its
// agent ever checked in — seeing that live is what reversed the original
// existence-only rule for `hasConnectedAccount`. That signal still keys on
// `partial` specifically (still connecting), not on anything short of `done`
// — it just no longer drives `locked` itself (see the file's own doc comment).
describe('hasConnectedAccount stays false while an account is still connecting, not merely added', () => {
  const k8s = (over: Record<string, unknown> = {}) => account({ cloud_provider: 'k8s', ...over });

  it('stays false for a K8s account whose agent has not checked in yet', async () => {
    mockGetAllAccount.mockResolvedValue(accounts([k8s()]));
    mockListK8sAccAgentHealth.mockResolvedValue(agentHealth(['a1'], 'PENDING'));
    renderHasAccountProbe();
    await waitFor(() => expect(screen.getByTestId('has-account')).toHaveTextContent('false'));
  });

  it('is true once that same account finishes connecting', async () => {
    mockGetAllAccount.mockResolvedValue(accounts([k8s()]));
    mockListK8sAccAgentHealth.mockResolvedValue(agentHealth(['a1'], 'CONNECTED'));
    renderHasAccountProbe();
    await waitFor(() => expect(screen.getByTestId('has-account')).toHaveTextContent('true'));
  });

  it('is true for a second, fully-connected account even while the first is still connecting', async () => {
    const aws = account({ id: 'a2', cloud_provider: 'AWS' });
    mockGetAllAccount.mockResolvedValue(accounts([k8s(), aws]));
    mockListK8sAccAgentHealth.mockResolvedValue(agentHealth(['a1'], 'PENDING'));
    renderHasAccountProbe();
    await waitFor(() => expect(screen.getByTestId('has-account')).toHaveTextContent('true'));
  });

  it('does not need to ask about agent health at all for a non-K8s account', async () => {
    mockGetAllAccount.mockResolvedValue(accounts([account({ cloud_provider: 'AWS' })]));
    renderHasAccountProbe();
    await waitFor(() => expect(screen.getByTestId('has-account')).toHaveTextContent('true'));
    expect(mockListK8sAccAgentHealth).not.toHaveBeenCalled();
  });

  it('falls back to trusting status alone when the agent-health lookup itself fails', async () => {
    // Same principle as issue #24: a lookup that cannot answer must not
    // strand every K8s account at partial forever.
    mockGetAllAccount.mockResolvedValue(accounts([k8s()]));
    mockListK8sAccAgentHealth.mockRejectedValue(new Error('network'));
    renderHasAccountProbe();
    await waitFor(() => expect(screen.getByTestId('has-account')).toHaveTextContent('true'));
  });

  it('is true for a K8s account whose install failed outright — error is not "still connecting"', async () => {
    mockGetAllAccount.mockResolvedValue(accounts([k8s({ status: 'error' })]));
    renderHasAccountProbe();
    await waitFor(() => expect(screen.getByTestId('has-account')).toHaveTextContent('true'));
  });
});

// #41115: a self-hosted account used to unlock the whole nav the instant it
// was created, with no forager ever started — the same gap K8s had above,
// now closed the same way for `hasConnectedAccount`.
describe('hasConnectedAccount stays false while a self-hosted fleet is still connecting, not merely added', () => {
  const selfHosted = (over: Record<string, unknown> = {}) => account({ cloud_provider: 'SelfHosted', ...over });

  it('stays false for a self-hosted account whose forager has not checked in yet', async () => {
    mockGetAllAccount.mockResolvedValue(accounts([selfHosted()]));
    mockListK8sAccAgentHealth.mockResolvedValue(agentHealth(['a1'], 'PENDING'));
    renderHasAccountProbe();
    await waitFor(() => expect(screen.getByTestId('has-account')).toHaveTextContent('false'));
  });

  it('is true once that same fleet finishes connecting', async () => {
    mockGetAllAccount.mockResolvedValue(accounts([selfHosted()]));
    mockListK8sAccAgentHealth.mockResolvedValue(agentHealth(['a1'], 'CONNECTED'));
    renderHasAccountProbe();
    await waitFor(() => expect(screen.getByTestId('has-account')).toHaveTextContent('true'));
  });

  // One batched call covers both kinds (`agentType: null`) — a K8s cluster and
  // a self-hosted fleet in the same tenant must not be asked about twice.
  it('asks about a K8s cluster and a self-hosted fleet in the same batched call', async () => {
    const k8s = account({ id: 'a1', cloud_provider: 'k8s' });
    mockGetAllAccount.mockResolvedValue(accounts([k8s, selfHosted({ id: 'a2' })]));
    mockListK8sAccAgentHealth.mockResolvedValue(agentHealth(['a1', 'a2'], 'CONNECTED'));
    renderHasAccountProbe();
    await waitFor(() => expect(screen.getByTestId('has-account')).toHaveTextContent('true'));
    expect(mockListK8sAccAgentHealth).toHaveBeenCalledTimes(1);
    expect(mockListK8sAccAgentHealth).toHaveBeenCalledWith(expect.arrayContaining(['a1', 'a2']));
  });
});

// Review finding (Mayank Pande): an established tenant whose only account is
// a K8s cluster used to get walled onto /setup the moment its agent dropped —
// a real outage, not a stalled install — exactly when the rest of the app
// mattered most. `hasConnectedAccount` only reads that as "still connecting"
// while the account is still young enough to plausibly be mid-install.
describe('an agent outage on an established account is not "still connecting" (hasConnectedAccount)', () => {
  const dayAgo = (n: number) => new Date(Date.now() - n * 24 * 60 * 60 * 1000).toISOString();

  it('does not read an established K8s account whose agent later drops as disconnected', async () => {
    mockGetAllAccount.mockResolvedValue(accounts([account({ cloud_provider: 'k8s', created_at: dayAgo(30) })]));
    mockListK8sAccAgentHealth.mockResolvedValue(agentHealth(['a1'], 'PENDING'));
    renderHasAccountProbe();
    await waitFor(() => expect(screen.getByTestId('has-account')).toHaveTextContent('true'));
  });

  it('still reads a brand-new K8s account whose agent has not checked in yet as disconnected', async () => {
    mockGetAllAccount.mockResolvedValue(accounts([account({ cloud_provider: 'k8s', created_at: dayAgo(0) })]));
    mockListK8sAccAgentHealth.mockResolvedValue(agentHealth(['a1'], 'PENDING'));
    renderHasAccountProbe();
    await waitFor(() => expect(screen.getByTestId('has-account')).toHaveTextContent('false'));
  });

  it('still reads an established K8s account whose status itself says still connecting as disconnected', async () => {
    mockGetAllAccount.mockResolvedValue(accounts([account({ cloud_provider: 'k8s', status: 'connecting', created_at: dayAgo(30) })]));
    mockListK8sAccAgentHealth.mockResolvedValue(agentHealth([]));
    renderHasAccountProbe();
    await waitFor(() => expect(screen.getByTestId('has-account')).toHaveTextContent('false'));
  });
});

// #44698: a tenant that finished onboarding but has no `setup_completed` (e.g.
// the save behind "Go to dashboard" failed) was locked on /setup the moment its
// only account dropped — and "Go to dashboard" needs a connected account, so
// there was no way out. An account that was set up and has since dropped now
// keeps the tenant open; one still being installed does not.
describe('a tenant whose account dropped after setup is not locked (#44698)', () => {
  const dayAgo = (n: number) => new Date(Date.now() - n * 24 * 60 * 60 * 1000).toISOString();

  it('does not lock or redirect a tenant whose established K8s account lost its agent', async () => {
    mockGetAllAccount.mockResolvedValue(accounts([account({ cloud_provider: 'k8s', created_at: dayAgo(5) })]));
    mockListK8sAccAgentHealth.mockResolvedValue(agentHealth(['a1'], 'DISCONNECTED'));
    renderGate();
    await waitFor(() => expect(screen.getByTestId('probe')).toHaveTextContent('OPEN'));
    expect(mockReplace).not.toHaveBeenCalled();
  });

  it('does not lock a tenant whose established account was deactivated', async () => {
    mockGetAllAccount.mockResolvedValue(accounts([account({ cloud_provider: 'AWS', status: 'inactive', created_at: dayAgo(5) })]));
    renderGate();
    await waitFor(() => expect(screen.getByTestId('probe')).toHaveTextContent('OPEN'));
  });

  it('does not lock when one account dropped even though another is connected', async () => {
    mockGetAllAccount.mockResolvedValue(
      accounts([account({ cloud_provider: 'k8s', created_at: dayAgo(5) }), account({ id: 'a2', cloud_provider: 'AWS', created_at: dayAgo(0) })])
    );
    mockListK8sAccAgentHealth.mockResolvedValue(agentHealth(['a1'], 'DISCONNECTED'));
    renderGate();
    await waitFor(() => expect(screen.getByTestId('probe')).toHaveTextContent('OPEN'));
  });

  it('still locks a tenant whose account was added under a day ago and is still installing', async () => {
    mockGetAllAccount.mockResolvedValue(accounts([account({ cloud_provider: 'k8s', created_at: dayAgo(0) })]));
    mockListK8sAccAgentHealth.mockResolvedValue(agentHealth(['a1'], 'PENDING'));
    renderGate();
    await waitFor(() => expect(screen.getByTestId('probe')).toHaveTextContent('GATED'));
  });

  it('still locks a tenant whose established account says by its own status it is still connecting', async () => {
    mockGetAllAccount.mockResolvedValue(accounts([account({ cloud_provider: 'k8s', status: 'connecting', created_at: dayAgo(5) })]));
    mockListK8sAccAgentHealth.mockResolvedValue(agentHealth([]));
    renderGate();
    await waitFor(() => expect(screen.getByTestId('probe')).toHaveTextContent('GATED'));
  });

  // #9 is unchanged: a connected account the admin never pressed "Go to
  // dashboard" for still lands on /setup, where that button works.
  it('still locks a tenant whose established account is connected', async () => {
    mockGetAllAccount.mockResolvedValue(accounts([account({ cloud_provider: 'k8s', created_at: dayAgo(5) })]));
    mockListK8sAccAgentHealth.mockResolvedValue(agentHealth(['a1'], 'CONNECTED'));
    renderGate();
    await waitFor(() => expect(screen.getByTestId('probe')).toHaveTextContent('GATED'));
  });

  it('still locks when the account lookup itself fails — unknown is not evidence of a past setup', async () => {
    mockGetAllAccount.mockResolvedValue(new Error('boom'));
    renderGate();
    await waitFor(() => expect(screen.getByTestId('probe')).toHaveTextContent('GATED'));
  });
});

describe('locking requires positive evidence', () => {
  // An incorrect unlock shows someone an empty dashboard they can navigate out
  // of. An incorrect lock takes a paying customer's product away.
  it('does not lock when the setup_completed lookup returns an error', async () => {
    mockQueryGraphQL.mockResolvedValue(new Error('upstream exploded'));
    renderGate();
    await waitFor(() => expect(screen.getByTestId('probe')).toHaveTextContent('OPEN'));
    expect(mockReplace).not.toHaveBeenCalled();
  });

  it('does not lock when the setup_completed read is refused (account-only user, #44157)', async () => {
    mockQueryGraphQL.mockResolvedValue({
      data: {
        data: { tenant_attributes_v2: null },
        errors: [{ message: 'query execution errors: [account id column not found in table tenant_attributes_v2]', path: ['tenant_attributes_v2'] }],
      },
    });
    renderGate();
    await waitFor(() => expect(screen.getByTestId('probe')).toHaveTextContent('OPEN'));
    expect(mockReplace).not.toHaveBeenCalled();
  });

  it('does not lock when the setup_completed lookup returns no payload', async () => {
    mockQueryGraphQL.mockResolvedValue(undefined);
    renderGate();
    await waitFor(() => expect(screen.getByTestId('probe')).toHaveTextContent('OPEN'));
    expect(mockReplace).not.toHaveBeenCalled();
  });

  it('does not lock when the setup_completed lookup rejects', async () => {
    mockQueryGraphQL.mockRejectedValue(new Error('network'));
    renderGate();
    await waitFor(() => expect(screen.getByTestId('probe')).toHaveTextContent('OPEN'));
  });

  it('does not lock while the setup_completed lookup is still resolving', () => {
    mockQueryGraphQL.mockReturnValue(new Promise(() => {}));
    renderGate();
    expect(screen.getByTestId('probe')).toHaveTextContent('PENDING');
    expect(mockReplace).not.toHaveBeenCalled();
  });

  it('does not lock, or even ask, while the session is still resolving', () => {
    sessionStatus = 'loading';
    session = undefined;
    renderGate();
    expect(screen.getByTestId('probe')).toHaveTextContent('PENDING');
    // The tenant id arrives with the session, so querying first would only buy
    // an answer that is immediately re-fetched.
    expect(mockGetAllAccount).not.toHaveBeenCalled();
    expect(mockQueryGraphQL).not.toHaveBeenCalled();
    expect(mockReplace).not.toHaveBeenCalled();
  });

  it('does not lock a signed-out visitor', async () => {
    sessionStatus = 'unauthenticated';
    session = null;
    renderGate();
    await waitFor(() => expect(screen.getByTestId('probe')).toHaveTextContent('OPEN'));
    expect(mockGetAllAccount).not.toHaveBeenCalled();
    expect(mockQueryGraphQL).not.toHaveBeenCalled();
    expect(mockReplace).not.toHaveBeenCalled();
  });
});

describe('a non-admin is gated too now, but never onto a checklist', () => {
  // Used to also require canManageSetup, on the theory that holding someone on
  // a page whose only exit is an action they lack permission for is a trap
  // with no exit. Reversed after a live report — see the file's own doc
  // comment for why. SetupCenter is what keeps the trap from recurring: it
  // reads `hasConnectedAccount` off this same context and shows a non-admin
  // one line, never the checklist. This file only pins `locked` itself.
  it('gates a read-only user whose tenant has not completed setup', async () => {
    session = { roles: ['tenant_admin_readonly'], tenant: { id: 't1' }, uiFeatures: { setupCenter: true } };
    renderGate();
    await waitFor(() => expect(screen.getByTestId('probe')).toHaveTextContent('GATED'));
    expect(mockReplace).toHaveBeenCalledWith('/setup');
  });

  it('gates a user with no roles at all whose tenant has not completed setup', async () => {
    session = { roles: [], tenant: { id: 't1' }, uiFeatures: { setupCenter: true } };
    renderGate();
    await waitFor(() => expect(screen.getByTestId('probe')).toHaveTextContent('GATED'));
  });

  it('never gates a non-admin once the tenant has completed setup — role and setup state are independent', async () => {
    session = { roles: [], tenant: { id: 't1' }, uiFeatures: { setupCenter: true } };
    mockQueryGraphQL.mockResolvedValue(setupCompletedResponse(true));
    renderGate();
    await waitFor(() => expect(screen.getByTestId('probe')).toHaveTextContent('OPEN'));
    expect(mockReplace).not.toHaveBeenCalled();
  });

  it('reports who may act, so the card does not have to ask twice', async () => {
    const Roles = () => {
      const { canManageSetup } = useSetupGate();
      return <div data-testid='roles'>{String(canManageSetup)}</div>;
    };
    render(
      <SetupGateProvider>
        <Roles />
      </SetupGateProvider>
    );
    await waitFor(() => expect(screen.getByTestId('roles')).toHaveTextContent('true'));
  });

  it('reports hasConnectedAccount too, so the page can tell "unconfigured" apart from "just not an admin"', async () => {
    const Signal = () => {
      const { hasConnectedAccount } = useSetupGate();
      return <div data-testid='signal'>{String(hasConnectedAccount)}</div>;
    };
    render(
      <SetupGateProvider>
        <Signal />
      </SetupGateProvider>
    );
    await waitFor(() => expect(screen.getByTestId('signal')).toHaveTextContent('false'));
  });
});

// The nav rail, header search and menu all read `locked`. Reading false while
// the lookups ran made them flash usable for a few seconds on every /setup
// refresh, before greying out.
describe('while the lookups are still running', () => {
  const RawProbe = () => {
    const { loading, locked } = useSetupGate();
    return <div data-testid='raw'>{`${loading ? 'loading' : 'settled'}:${locked ? 'GATED' : 'OPEN'}`}</div>;
  };
  const renderRaw = () =>
    render(
      <SetupGateProvider>
        <RawProbe />
      </SetupGateProvider>
    );

  it('reads locked on /setup, so the nav never flashes usable there', () => {
    pathname = '/setup';
    mockQueryGraphQL.mockReturnValue(new Promise(() => {}));
    renderRaw();
    expect(screen.getByTestId('raw')).toHaveTextContent('loading:GATED');
  });

  it('reads unlocked on every other page, so a returning user never sees a flash of locked nav', () => {
    pathname = '/home';
    mockQueryGraphQL.mockReturnValue(new Promise(() => {}));
    renderRaw();
    expect(screen.getByTestId('raw')).toHaveTextContent('loading:OPEN');
  });
});

// "Go to dashboard" saves setup_completed, then navigates. Before this the gate
// kept its earlier "not completed" read, so its redirect sent the user straight
// back to /setup and the button looked dead.
describe('markSetupCompleted', () => {
  let markSetupCompleted: () => void = () => {};
  const MarkProbe = () => {
    const gate = useSetupGate();
    markSetupCompleted = gate.markSetupCompleted;
    return <div data-testid='probe'>{state(gate.loading, gate.locked)}</div>;
  };
  const renderMark = () =>
    render(
      <SetupGateProvider>
        <MarkProbe />
      </SetupGateProvider>
    );

  it('opens the gate at once, with no reload, so leaving /setup is not bounced back', async () => {
    pathname = '/setup';
    const { rerender } = renderMark();
    await waitFor(() => expect(screen.getByTestId('probe')).toHaveTextContent('GATED'));

    act(() => markSetupCompleted());
    pathname = '/ask-nudgebee';
    rerender(
      <SetupGateProvider>
        <MarkProbe />
      </SetupGateProvider>
    );

    expect(screen.getByTestId('probe')).toHaveTextContent('OPEN');
    expect(mockReplace).not.toHaveBeenCalled();
    expect(mockQueryGraphQL).toHaveBeenCalledTimes(1);
  });

  it('is not undone by a lookup that started before it and reads the old value', async () => {
    pathname = '/setup';
    let resolveLookup: (v: unknown) => void = () => {};
    mockQueryGraphQL.mockReturnValue(new Promise((resolve) => (resolveLookup = resolve)));
    renderMark();

    act(() => markSetupCompleted());
    await act(async () => resolveLookup(setupCompletedResponse(false)));

    await waitFor(() => expect(screen.getByTestId('probe')).toHaveTextContent('OPEN'));
  });
});

describe('the route guard', () => {
  it('sends a gated tenant to /setup from anywhere else', async () => {
    pathname = '/kubernetes';
    renderGate();
    await waitFor(() => expect(mockReplace).toHaveBeenCalledWith('/setup'));
  });

  // `replace`, not `push`: pushing would leave the blocked route in history, so
  // Back would land on it, redirect again, and trap the user in a loop.
  it('replaces rather than pushes, so Back cannot loop', async () => {
    pathname = '/kubernetes';
    renderGate();
    await waitFor(() => expect(mockReplace).toHaveBeenCalled());
    expect(mockReplace).toHaveBeenCalledTimes(1);
  });

  it('leaves a gated tenant alone once they are on /setup', async () => {
    pathname = '/setup';
    renderGate();
    await waitFor(() => expect(screen.getByTestId('probe')).toHaveTextContent('GATED'));
    expect(mockReplace).not.toHaveBeenCalled();
  });

  it('never redirects a tenant that has completed setup', async () => {
    mockQueryGraphQL.mockResolvedValue(setupCompletedResponse(true));
    pathname = '/kubernetes';
    renderGate();
    await waitFor(() => expect(screen.getByTestId('probe')).toHaveTextContent('OPEN'));
    expect(mockReplace).not.toHaveBeenCalled();
  });

  // Google Chat's Connect card links to the account page with the space id.
  // Dropping that on the bounce would lose the bind; it rides along instead.
  describe('a Google Chat Connect card link', () => {
    afterEach(() => window.history.replaceState(null, '', '/'));

    it('carries the space to /setup', async () => {
      pathname = '/accounts/account-form';
      window.history.replaceState(null, '', '/accounts/account-form?cloudProvider=google_chat&space_id=spaces%2FAAA111&display_name=Ops%20room');
      renderGate();
      await waitFor(() =>
        expect(mockReplace).toHaveBeenCalledWith('/setup?cloudProvider=google_chat&space_id=spaces%2FAAA111&display_name=Ops+room')
      );
    });

    it('carries nothing for any other account-form link', async () => {
      pathname = '/accounts/account-form';
      window.history.replaceState(null, '', '/accounts/account-form?cloudProvider=slack');
      renderGate();
      await waitFor(() => expect(mockReplace).toHaveBeenCalledWith('/setup'));
    });
  });
});

describe('setupRedirectTarget', () => {
  it.each([
    ['/kubernetes', '?space_id=spaces%2FA&cloudProvider=google_chat', '/setup'],
    ['/accounts/account-form', '?cloudProvider=google_chat', '/setup'],
    ['/accounts/account-form', '?cloudProvider=google_chat&space_id=spaces%2FA', '/setup?cloudProvider=google_chat&space_id=spaces%2FA'],
  ])('%s%s → %s', (path, search, expected) => {
    expect(setupRedirectTarget(path, search)).toBe(expected);
  });
});

describe('re-evaluation', () => {
  // Carrying tenant A's answer into tenant B drops an admin into a brand-new
  // tenant's empty product with no checklist and no explanation.
  it('re-reads when the tenant changes', async () => {
    mockQueryGraphQL.mockResolvedValue(setupCompletedResponse(true));
    const { rerender } = renderGate();
    await waitFor(() => expect(screen.getByTestId('probe')).toHaveTextContent('OPEN'));

    mockQueryGraphQL.mockResolvedValue(setupCompletedResponse(false));
    session = { roles: ['tenant_admin'], tenant: { id: 't2' }, uiFeatures: { setupCenter: true } };
    rerender(
      <SetupGateProvider>
        <Probe />
      </SetupGateProvider>
    );
    await waitFor(() => expect(screen.getByTestId('probe')).toHaveTextContent('GATED'));
    expect(mockQueryGraphQL).toHaveBeenCalledTimes(2);
  });

  // Without this, finishing setup leaves the user gated until they reload the
  // page — the "Go to dashboard" write succeeded, the product still says no.
  it('re-reads on demand, so the gate lifts once setup_completed is persisted', async () => {
    const Refresher = () => {
      const { locked, loading, refresh } = useSetupGate();
      return (
        <>
          <div data-testid='probe'>{state(loading, locked)}</div>
          <button type='button' onClick={refresh} data-testid='refresh'>
            refresh
          </button>
        </>
      );
    };
    render(
      <SetupGateProvider>
        <Refresher />
      </SetupGateProvider>
    );
    await waitFor(() => expect(screen.getByTestId('probe')).toHaveTextContent('GATED'));

    mockQueryGraphQL.mockResolvedValue(setupCompletedResponse(true));
    screen.getByTestId('refresh').click();
    await waitFor(() => expect(screen.getByTestId('probe')).toHaveTextContent('OPEN'));
  });
});

// `readiness` used to live on this context — a cheaper, accounts-only
// snapshot for `SetupProgressBanner`. It moved to `useOnboardingReadiness`
// (shared with `SetupCenter`, so the two banner/card numbers can never
// disagree — see that hook's doc comment), so this context is back to just
// deciding the lock. Its own tests moved with it (SetupProgressBanner.test.tsx,
// SetupCenter.test.tsx). What stays worth testing here is the invariant the
// old snapshot used to double as a proof of: `hasConnectedAccount` must never
// be *stricter* than whatever the readiness model counts.
describe('the readiness model can disagree with hasConnectedAccount, in only one direction', () => {
  // Deliberate, and already true of SetupCenter today (known issues #10,
  // MITIGATED): `hasConnectedAccount` is a superset of the readiness model's
  // own count — a deactivated account still counts here, but the model's
  // stricter filter does not count it as connected. If it were the other way
  // round, the card could show an exit action the guard's own redirect would
  // immediately bounce right back — see `countsAsAccount`'s doc comment.
  it('stays true for an account the stricter readiness model would not count as connected', async () => {
    const inactiveAccount = account({ status: 'inactive' });
    mockGetAllAccount.mockResolvedValue(accounts([inactiveAccount]));
    renderHasAccountProbe();
    await waitFor(() => expect(screen.getByTestId('has-account')).toHaveTextContent('true'));
    expect(evaluateOnboarding({ accounts: [inactiveAccount] }).hasCloudAccount).toBe(false);
  });
});

// `UI_ENABLE_SETUP_CENTER` wraps all of it — see the file's own doc comment.
// Off is meant to be indistinguishable from the feature never having shipped,
// not just a hidden lock.
describe('UI_ENABLE_SETUP_CENTER', () => {
  it('never locks a tenant that has not completed setup while the flag is off', async () => {
    session = { roles: ['tenant_admin'], tenant: { id: 't1' }, uiFeatures: { setupCenter: false } };
    renderGate();
    await waitFor(() => expect(screen.getByTestId('probe')).toHaveTextContent('OPEN'));
    expect(mockReplace).not.toHaveBeenCalled();
  });

  it('never locks a non-admin either, while the flag is off', async () => {
    session = { roles: [], tenant: { id: 't1' }, uiFeatures: { setupCenter: false } };
    renderGate();
    await waitFor(() => expect(screen.getByTestId('probe')).toHaveTextContent('OPEN'));
  });

  it('does not spend a request on the account or setup_completed lookup while the flag is off', async () => {
    session = { roles: ['tenant_admin'], tenant: { id: 't1' }, uiFeatures: { setupCenter: false } };
    renderGate();
    await waitFor(() => expect(screen.getByTestId('probe')).toHaveTextContent('OPEN'));
    expect(mockGetAllAccount).not.toHaveBeenCalled();
    expect(mockQueryGraphQL).not.toHaveBeenCalled();
  });

  it('exposes false through the context so /setup and the banner can stay inert too', async () => {
    const Flag = () => {
      const { setupCenterEnabled } = useSetupGate();
      return <div data-testid='flag'>{String(setupCenterEnabled)}</div>;
    };
    session = { roles: ['tenant_admin'], tenant: { id: 't1' }, uiFeatures: { setupCenter: false } };
    render(
      <SetupGateProvider>
        <Flag />
      </SetupGateProvider>
    );
    await waitFor(() => expect(screen.getByTestId('flag')).toHaveTextContent('false'));
  });

  it('exposes true once the session says so', async () => {
    const Flag = () => {
      const { setupCenterEnabled } = useSetupGate();
      return <div data-testid='flag'>{String(setupCenterEnabled)}</div>;
    };
    render(
      <SetupGateProvider>
        <Flag />
      </SetupGateProvider>
    );
    await waitFor(() => expect(screen.getByTestId('flag')).toHaveTextContent('true'));
  });
});
