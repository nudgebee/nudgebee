import React, { useState } from 'react';
import { act, fireEvent, render, screen } from '@testing-library/react';
import { SessionProvider, useSession } from 'next-auth/react';

// Runs withAuth inside next-auth's real <SessionProvider>, so the in-place
// recovery (reviveSession) is checked against the next-auth this app ships,
// not a mock of it. withAuth.test.tsx covers the decision logic.
jest.mock('@lib/HttpService', () => ({ queryGraphQL: jest.fn() }));
jest.mock('@shared/Loader', () => () => <div data-testid='loader' />);

import { withAuth } from '@lib/auth';

const SESSION_RECOVERY_FLAG = 'nb.session-recovery';
const LIVE_SESSION = { user: { email: 'a@b.com' }, expires: '2099-01-01T00:00:00Z' };

const sessionResponse = (body: unknown): { ok: boolean; status: number; json: () => Promise<unknown> } => ({
  ok: true,
  status: 200,
  json: (): Promise<unknown> => Promise.resolve(body),
});
// What dev's gateway answered /api/auth/session with during a deploy (#41918).
// next-auth fails to parse it and treats the user as signed out.
const gatewayTimeout = (): { ok: boolean; status: number; json: () => Promise<unknown> } => ({
  ok: false,
  status: 504,
  json: (): Promise<unknown> => Promise.reject(new SyntaxError(`Unexpected token 'G', "Gateway Timeout" is not valid JSON`)),
});

// Scripted /api/auth/session answers, in order. next-auth also posts its own
// client errors to /api/auth/_log; that is answered separately so it doesn't
// use one up.
const mockFetch = jest.fn();
global.fetch = jest.fn((url: string, init?: RequestInit) =>
  String(url).endsWith('/api/auth/_log') ? Promise.resolve(sessionResponse({})) : mockFetch(url, init)
) as unknown as typeof fetch;

// Stands in for the dashboard editor: an unsaved draft held in component
// state, plus a nested useSession({ required: true }) as Header1 has.
let editorStatuses: string[] = [];
function Editor(): React.ReactElement {
  const [draft, setDraft] = useState('');
  const { status } = useSession({ required: true });
  editorStatuses.push(status);
  return <input aria-label='draft' value={draft} onChange={(e) => setDraft(e.target.value)} />;
}
const Page = withAuth(Editor);

// jsdom can't navigate, so it reports a reload or a sign-in redirect as a
// "Not implemented: navigation" error on the console. That is the only trace
// either leaves.
const navigations = (spy: jest.SpyInstance): number =>
  spy.mock.calls.filter((args) => args.some((arg) => String(arg?.message ?? arg).includes('Not implemented: navigation'))).length;

const flush = (ms = 0): Promise<void> => act(() => jest.advanceTimersByTimeAsync(ms));

// next-auth re-reads the session whenever the tab becomes visible again.
const pollSession = (): Promise<void> =>
  act(async () => {
    document.dispatchEvent(new Event('visibilitychange'));
    await jest.advanceTimersByTimeAsync(0);
  });

let consoleError: jest.SpyInstance;

beforeEach(() => {
  jest.useFakeTimers();
  mockFetch.mockReset();
  window.sessionStorage.clear();
  editorStatuses = [];
  // next-auth logs CLIENT_FETCH_ERROR for the 504; jsdom logs navigations.
  consoleError = jest.spyOn(console, 'error').mockImplementation(() => undefined);
});

afterEach(() => {
  consoleError.mockRestore();
  jest.useRealTimers();
});

async function openEditorWithDraft(): Promise<HTMLElement> {
  render(
    <SessionProvider>
      <Page />
    </SessionProvider>
  );
  await flush();
  const input = screen.getByLabelText('draft');
  fireEvent.change(input, { target: { value: 'unsaved panel' } });
  return input;
}

describe('withAuth — a session poll that fails mid-edit keeps unsaved work (#41918)', () => {
  it('keeps the page and its draft on screen and recovers the session without reloading', async () => {
    mockFetch
      .mockResolvedValueOnce(sessionResponse(LIVE_SESSION)) // first load
      .mockResolvedValueOnce(gatewayTimeout()) // the poll that fails
      .mockResolvedValue(sessionResponse(LIVE_SESSION)); // the re-check, then the in-place refresh
    const input = await openEditorWithDraft();

    await pollSession();
    // Mid-recovery: the editor was never swapped for the loader.
    expect(screen.queryByTestId('loader')).toBeNull();
    expect(screen.getByLabelText('draft')).toBe(input);

    await flush();
    // First load, the failed poll, withAuth's re-check, the in-place refresh.
    expect(mockFetch).toHaveBeenCalledTimes(4);
    expect(window.sessionStorage.getItem(SESSION_RECOVERY_FLAG)).toBeNull();

    // Well past the fallback: nothing reloads once the session is back.
    await flush(60_000);
    expect(navigations(consoleError)).toBe(0);
    expect(screen.getByLabelText('draft')).toBe(input);
    expect(input).toHaveValue('unsaved panel');
    // The nested required consumer never saw the session as lost, so it never
    // tried to send the user to sign-in.
    expect(editorStatuses.every((s) => s === 'authenticated')).toBe(true);
  });

  it('recovers again on a later blip in the same tab', async () => {
    mockFetch
      .mockResolvedValueOnce(sessionResponse(LIVE_SESSION))
      .mockResolvedValueOnce(gatewayTimeout())
      .mockResolvedValueOnce(sessionResponse(LIVE_SESSION))
      .mockResolvedValueOnce(sessionResponse(LIVE_SESSION))
      .mockResolvedValueOnce(gatewayTimeout())
      .mockResolvedValue(sessionResponse(LIVE_SESSION));
    const input = await openEditorWithDraft();

    await pollSession();
    await flush();
    await pollSession();
    await flush();

    expect(mockFetch).toHaveBeenCalledTimes(7);
    await flush(60_000);
    expect(navigations(consoleError)).toBe(0);
    expect(input).toHaveValue('unsaved panel');
  });

  it('falls back to a reload, with the page still on screen, when the refresh never lands', async () => {
    mockFetch
      .mockResolvedValueOnce(sessionResponse(LIVE_SESSION))
      .mockResolvedValueOnce(gatewayTimeout())
      .mockResolvedValueOnce(sessionResponse(LIVE_SESSION)) // the re-check finds the session
      .mockResolvedValue(gatewayTimeout()); // but the in-place refresh fails
    const input = await openEditorWithDraft();

    await pollSession();
    await flush();
    expect(navigations(consoleError)).toBe(0);

    await flush(10_000);
    // The reload runs with the editor still mounted, so its beforeunload
    // guard gets to ask before the draft goes.
    expect(navigations(consoleError)).toBe(1);
    expect(screen.getByLabelText('draft')).toBe(input);
  });

  it('does not reload a page that left the screen while the session was being re-checked', async () => {
    let answerRecheck: (value: unknown) => void = () => undefined;
    mockFetch
      .mockResolvedValueOnce(sessionResponse(LIVE_SESSION))
      .mockResolvedValueOnce(gatewayTimeout())
      .mockImplementationOnce(() => new Promise((resolve) => (answerRecheck = resolve))) // the re-check, held open
      .mockResolvedValue(sessionResponse(LIVE_SESSION));
    const { unmount } = render(
      <SessionProvider>
        <Page />
      </SessionProvider>
    );
    await flush();

    await pollSession();
    unmount();
    answerRecheck(sessionResponse(LIVE_SESSION));
    await flush(60_000);

    expect(navigations(consoleError)).toBe(0);
  });

  it('still signs the user out when the server says the session is gone', async () => {
    mockFetch
      .mockResolvedValueOnce(sessionResponse(LIVE_SESSION))
      .mockResolvedValueOnce(sessionResponse({})) // the poll: signed out
      .mockResolvedValue(sessionResponse({})); // the re-check agrees
    await openEditorWithDraft();

    await pollSession();
    await flush();

    expect(mockFetch).toHaveBeenCalledTimes(3);
    expect(navigations(consoleError)).toBe(1);
  });
});
