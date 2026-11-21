import { act, fireEvent, render, screen } from '@testing-library/react';
import { generateSimilarIncidents, getSimilarIncidents } from '@api1/similarIncidents';
import { PastFixes, SIMILAR_POLL_MS, SimilarIncidentsPanel, pastFixesOf, similarMatchCount, useSimilarIncidents, viewOf } from '../SimilarIncidents';

jest.mock('@api1/similarIncidents', () => ({ getSimilarIncidents: jest.fn(), generateSimilarIncidents: jest.fn() }));
jest.mock('@shared/viewers/MarkDowns', () => ({ __esModule: true, default: ({ data }: { data: string }) => <div data-testid='md'>{data}</div> }));
jest.mock('@ui/Toast', () => ({ toast: { error: jest.fn() } }));

const mockGet = getSimilarIncidents as jest.Mock;
const mockGenerate = generateSimilarIncidents as jest.Mock;

const ok = (data: unknown) => Promise.resolve({ data, errors: [] });
const match = (over = {}) => ({
  kind: 'event',
  date: '2026-10-02T09:15:00Z',
  title: 'Consumer lag on orders-consumer',
  cause: 'Hot partition on the consumer group',
  fix: 'Ran kubectl rollout restart deploy/orders-consumer',
  url: 'https://app.example/investigate?id=e1&accountId=a1',
  ...over,
});
const done = (result: unknown, over = {}) => ({
  event_id: 'e',
  analysis_id: 'inv',
  status: 'done',
  started_at: '2026-11-13T09:00:00Z',
  computed_at: '2026-11-13T09:01:00Z',
  result,
  ...over,
});
const matched = { verdict: 'matched', sources: { events: 'ok', rca_pages: 'not_configured' }, matches: [match()] };
const none = (rca = 'not_configured') => ({ verdict: 'none', sources: { events: 'ok', rca_pages: rca }, matches: [] });

// The page's wiring: the hook owns the search, the panel shows it.
function SimilarIncidents({ accountId, eventId, investigationKey = '', canSearch = true }: Record<string, any>) {
  const state = useSimilarIncidents(accountId, eventId, investigationKey);
  return <SimilarIncidentsPanel state={state} canSearch={canSearch} />;
}

const mount = async () => {
  const utils = render(<SimilarIncidents accountId='a1' eventId='e1' />);
  await act(async () => {});
  return utils;
};

beforeEach(() => {
  jest.useRealTimers();
  mockGet.mockReset();
  mockGenerate.mockReset();
});

describe('SimilarIncidents states', () => {
  it('renders nothing while the flag is off', async () => {
    mockGet.mockReturnValue(ok({ enabled: false }));
    const { container } = await mount();
    expect(container).toBeEmptyDOMElement();
    expect(mockGet).toHaveBeenCalledWith({ accountId: 'a1', eventId: 'e1' });
  });

  it('renders nothing when the read fails', async () => {
    mockGet.mockReturnValue(Promise.resolve({ data: null, errors: [{ message: 'boom' }] }));
    const { container } = await mount();
    expect(container).toBeEmptyDOMElement();
  });

  it('offers the button when there is no row', async () => {
    mockGet.mockReturnValue(ok({ enabled: true, row: null, stale: false }));
    await mount();
    expect(screen.getByTestId('similar-incidents-find')).toHaveTextContent('Find similar past incidents');
  });

  it('shows a live run as searching', async () => {
    mockGet.mockReturnValue(ok({ enabled: true, row: { status: 'running', started_at: 'x' }, stale: false }));
    await mount();
    expect(screen.getByTestId('similar-incidents-running')).toHaveTextContent('Searching past incidents…');
  });

  it('lists matches with date, title link, cause and fix', async () => {
    mockGet.mockReturnValue(ok({ enabled: true, row: done(matched), stale: false }));
    await mount();
    const row = screen.getByTestId('similar-incident-0');
    expect(row).toHaveTextContent('Consumer lag on orders-consumer');
    expect(row).toHaveTextContent('Hot partition on the consumer group');
    expect(row).toHaveTextContent('Ran kubectl rollout restart deploy/orders-consumer');
    expect(screen.getByRole('link', { name: /Consumer lag on orders-consumer/ })).toHaveAttribute(
      'href',
      'https://app.example/investigate?id=e1&accountId=a1'
    );
    expect(screen.getByTestId('similar-incidents-note-fresh')).toHaveTextContent(/^Searched /);
    expect(row).not.toHaveTextContent('from the RCA page');
  });

  it('marks page rows as from the RCA page and keeps their quoted date', async () => {
    const page = match({ kind: 'page', date: '3 Mar 2026', title: 'RCA: orders-db connection pool exhausted', page_scope: 'document' });
    mockGet.mockReturnValue(ok({ enabled: true, row: done({ ...matched, matches: [page] }), stale: false }));
    await mount();
    const row = screen.getByTestId('similar-incident-0');
    expect(row).toHaveTextContent('from the RCA page');
    expect(row).toHaveTextContent('3 Mar 2026');
  });

  it('shows at most three matches', async () => {
    const four = { ...matched, matches: [match(), match({ url: 'b' }), match({ url: 'c' }), match({ url: 'd' })] };
    mockGet.mockReturnValue(ok({ enabled: true, row: done(four), stale: false }));
    await mount();
    expect(screen.queryByTestId('similar-incident-3')).toBeNull();
    expect(screen.getByTestId('similar-incident-2')).toBeInTheDocument();
  });

  it.each([
    ['not_configured', "No similar past incident found in this account's past alerts."],
    ['ok', "No similar past incident found in this account's past alerts or in the marked RCA pages."],
    ['failed', "No similar past incident found in this account's past alerts (RCA pages could not be searched)."],
  ])('says none was found and names the sources searched (rca_pages=%s)', async (rca, text) => {
    mockGet.mockReturnValue(ok({ enabled: true, row: done(none(rca)), stale: false }));
    await mount();
    expect(screen.getByTestId('similar-incidents-none')).toHaveTextContent(text);
  });

  it('says a failed search with no previous result did not finish, with Retry', async () => {
    mockGet.mockReturnValue(ok({ enabled: true, row: { status: 'failed', started_at: 'x' }, stale: true, stale_reason: 'failed' }));
    await mount();
    expect(screen.getByTestId('similar-incidents-unfinished')).toHaveTextContent('The search did not finish.');
    expect(screen.getByTestId('similar-incidents-retry')).toHaveTextContent('Retry');
  });

  it('treats an abandoned run as unfinished, without polling', async () => {
    jest.useFakeTimers();
    mockGet.mockReturnValue(ok({ enabled: true, row: { status: 'running', started_at: 'x' }, stale: true, stale_reason: 'abandoned' }));
    await mount();
    expect(screen.getByTestId('similar-incidents-unfinished')).toBeInTheDocument();
    await act(async () => {
      jest.advanceTimersByTime(SIMILAR_POLL_MS * 3);
    });
    expect(mockGet).toHaveBeenCalledTimes(1);
  });

  it('keeps the previous result when a refresh failed, with Retry', async () => {
    mockGet.mockReturnValue(ok({ enabled: true, row: done(matched, { status: 'failed' }), stale: true, stale_reason: 'failed' }));
    await mount();
    expect(screen.getByTestId('similar-incidents-note-refresh_failed')).toHaveTextContent('Refresh did not finish.');
    expect(screen.getByTestId('similar-incident-0')).toBeInTheDocument();
    expect(screen.getByTestId('similar-incidents-retry')).toBeInTheDocument();
  });

  it('labels a result judged against an earlier root cause, with Refresh', async () => {
    mockGet.mockReturnValue(ok({ enabled: true, row: done(matched), stale: true, stale_reason: 'investigation_changed' }));
    await mount();
    expect(screen.getByTestId('similar-incidents-note-earlier_cause')).toHaveTextContent(/^From .*, for an earlier root cause/);
    expect(screen.getByTestId('similar-incidents-refresh')).toHaveTextContent('Refresh');
    expect(screen.getByTestId('similar-incident-0')).toBeInTheDocument();
  });

  it('shows a result older than 7 days with its date and Refresh', async () => {
    mockGet.mockReturnValue(ok({ enabled: true, row: done(none()), stale: true, stale_reason: 'expired' }));
    await mount();
    expect(screen.getByTestId('similar-incidents-note-expired')).toHaveTextContent(/^From /);
    expect(screen.getByTestId('similar-incidents-refresh')).toBeInTheDocument();
  });
});

describe('SimilarIncidents polling', () => {
  it('starts a run on click, polls every 5 s until it ends, then stops', async () => {
    jest.useFakeTimers();
    mockGet
      .mockReturnValueOnce(ok({ enabled: true, row: null, stale: false }))
      .mockReturnValueOnce(ok({ enabled: true, row: { status: 'running', started_at: 'x' }, stale: false }))
      .mockReturnValue(ok({ enabled: true, row: done(matched), stale: false }));
    mockGenerate.mockReturnValue(ok({ enabled: true, row: { status: 'running', started_at: 'x' }, stale: false }));
    await mount();

    await act(async () => {
      fireEvent.click(screen.getByTestId('similar-incidents-find'));
    });
    expect(mockGenerate).toHaveBeenCalledWith({ accountId: 'a1', eventId: 'e1' });
    expect(screen.getByTestId('similar-incidents-running')).toBeInTheDocument();

    await act(async () => {
      jest.advanceTimersByTime(SIMILAR_POLL_MS);
    });
    expect(mockGet).toHaveBeenCalledTimes(2);
    expect(screen.getByTestId('similar-incidents-running')).toBeInTheDocument();

    await act(async () => {
      jest.advanceTimersByTime(SIMILAR_POLL_MS);
    });
    expect(mockGet).toHaveBeenCalledTimes(3);
    expect(screen.getByTestId('similar-incident-0')).toBeInTheDocument();

    await act(async () => {
      jest.advanceTimersByTime(SIMILAR_POLL_MS * 4);
    });
    expect(mockGet).toHaveBeenCalledTimes(3);
  });

  it('polls a run another viewer started, and stops on unmount', async () => {
    jest.useFakeTimers();
    mockGet.mockReturnValue(ok({ enabled: true, row: { status: 'running', started_at: 'x' }, stale: false }));
    const { unmount } = await mount();
    await act(async () => {
      jest.advanceTimersByTime(SIMILAR_POLL_MS * 2);
    });
    expect(mockGet).toHaveBeenCalledTimes(3);
    unmount();
    await act(async () => {
      jest.advanceTimersByTime(SIMILAR_POLL_MS * 4);
    });
    expect(mockGet).toHaveBeenCalledTimes(3);
  });

  it('renders a fresh result returned by generate without polling', async () => {
    jest.useFakeTimers();
    mockGet.mockReturnValueOnce(ok({ enabled: true, row: null, stale: false }));
    mockGenerate.mockReturnValue(ok({ enabled: true, row: done(none()), stale: false }));
    await mount();
    await act(async () => {
      fireEvent.click(screen.getByTestId('similar-incidents-find'));
    });
    expect(screen.getByTestId('similar-incidents-none')).toBeInTheDocument();
    await act(async () => {
      jest.advanceTimersByTime(SIMILAR_POLL_MS * 2);
    });
    expect(mockGet).toHaveBeenCalledTimes(1);
  });

  it('keeps the button and reports a refused start', async () => {
    const { toast } = jest.requireMock('@ui/Toast');
    mockGet.mockReturnValue(ok({ enabled: true, row: null, stale: false }));
    mockGenerate.mockReturnValue(
      Promise.resolve({ data: null, errors: [{ message: 'similar incidents: the investigation of this event has not completed' }] })
    );
    await mount();
    await act(async () => {
      fireEvent.click(screen.getByTestId('similar-incidents-find'));
    });
    expect(toast.error).toHaveBeenCalledWith('Could not start the search for similar past incidents.', {
      description: 'similar incidents: the investigation of this event has not completed',
    });
    expect(screen.getByTestId('similar-incidents-find')).toBeInTheDocument();
  });

  it('starts no poll when unmounted while the first read is in flight', async () => {
    jest.useFakeTimers();
    let resolve: (v: unknown) => void = () => {};
    mockGet.mockReturnValueOnce(new Promise((r) => (resolve = r)));
    mockGet.mockReturnValue(ok({ enabled: true, row: { status: 'running', started_at: 'x' }, stale: false }));
    const { unmount } = render(<SimilarIncidents accountId='a1' eventId='e1' />);
    unmount();
    await act(async () => {
      resolve({ data: { enabled: true, row: { status: 'running', started_at: 'x' }, stale: false }, errors: [] });
    });
    await act(async () => {
      jest.advanceTimersByTime(SIMILAR_POLL_MS * 4);
    });
    expect(mockGet).toHaveBeenCalledTimes(1);
  });

  it('ignores a slow answer for the previous event after the event changes', async () => {
    let resolveOld: (v: unknown) => void = () => {};
    mockGet.mockImplementation(({ eventId }: { eventId: string }) =>
      eventId === 'old' ? new Promise((r) => (resolveOld = r)) : ok({ enabled: true, row: null, stale: false })
    );
    const { rerender } = render(<SimilarIncidents accountId='a1' eventId='old' />);
    rerender(<SimilarIncidents accountId='a1' eventId='new' />);
    await act(async () => {});
    expect(screen.getByTestId('similar-incidents-find')).toBeInTheDocument();
    await act(async () => {
      resolveOld({ data: { enabled: true, row: done(matched), stale: false }, errors: [] });
    });
    expect(screen.queryByTestId('similar-incident-0')).toBeNull();
    expect(screen.getByTestId('similar-incidents-find')).toBeInTheDocument();
  });

  it('clears a start still in flight when the event changes', async () => {
    mockGet.mockReturnValue(ok({ enabled: true, row: null, stale: false }));
    mockGenerate.mockReturnValue(new Promise(() => {}));
    const { rerender } = render(<SimilarIncidents accountId='a1' eventId='old' />);
    await act(async () => {});
    await act(async () => {
      fireEvent.click(screen.getByTestId('similar-incidents-find'));
    });
    expect(screen.getByTestId('similar-incidents-find')).toHaveAttribute('aria-busy', 'true');
    rerender(<SimilarIncidents accountId='a1' eventId='new' />);
    await act(async () => {});
    expect(screen.getByTestId('similar-incidents-find')).not.toHaveAttribute('aria-busy');
  });

  it('offers Retry instead of a stuck spinner when every poll read fails', async () => {
    jest.useFakeTimers();
    mockGet
      .mockReturnValueOnce(ok({ enabled: true, row: { status: 'running', started_at: 'x' }, stale: false }))
      .mockReturnValue(Promise.resolve({ data: null, errors: [{ message: 'gateway timeout' }] }));
    await mount();
    expect(screen.getByTestId('similar-incidents-running')).toBeInTheDocument();
    for (let i = 0; i < 80; i++) {
      await act(async () => {
        jest.advanceTimersByTime(SIMILAR_POLL_MS);
      });
    }
    expect(screen.getByTestId('similar-incidents-unfinished')).toBeInTheDocument();
    const calls = mockGet.mock.calls.length;
    await act(async () => {
      jest.advanceTimersByTime(SIMILAR_POLL_MS * 4);
    });
    expect(mockGet).toHaveBeenCalledTimes(calls);
  });
});

describe('SimilarIncidents before the investigation completes', () => {
  it('waits for the investigation instead of offering the search', async () => {
    mockGet.mockReturnValue(ok({ enabled: true, row: null, stale: false }));
    render(<SimilarIncidents accountId='a1' eventId='e1' canSearch={false} />);
    await act(async () => {});
    expect(screen.getByTestId('similar-incidents-waiting')).toHaveTextContent('The search can run once the investigation has finished.');
    expect(screen.queryByTestId('similar-incidents-find')).toBeNull();
  });

  it('shows a stored result without Refresh or Retry', async () => {
    mockGet.mockReturnValue(ok({ enabled: true, row: done(matched), stale: true, stale_reason: 'investigation_changed' }));
    render(<SimilarIncidents accountId='a1' eventId='e1' canSearch={false} />);
    await act(async () => {});
    expect(screen.getByTestId('similar-incident-0')).toBeInTheDocument();
    expect(screen.queryByTestId('similar-incidents-refresh')).toBeNull();
  });

  it('reads again when the investigation is re-run, showing the kept result as for an earlier cause meanwhile', async () => {
    let resolveSecond: (v: unknown) => void = () => {};
    mockGet.mockReturnValueOnce(ok({ enabled: true, row: done(matched), stale: false })).mockReturnValueOnce(new Promise((r) => (resolveSecond = r)));
    const { rerender } = render(<SimilarIncidents accountId='a1' eventId='e1' investigationKey='e1-0' />);
    await act(async () => {});
    expect(screen.getByTestId('similar-incidents-note-fresh')).toBeInTheDocument();
    rerender(<SimilarIncidents accountId='a1' eventId='e1' investigationKey='e1-1' />);
    await act(async () => {});
    expect(mockGet).toHaveBeenCalledTimes(2);
    expect(screen.getByTestId('similar-incidents-note-earlier_cause')).toBeInTheDocument();
    expect(screen.getByTestId('similar-incident-0')).toBeInTheDocument();
    // The read is the authority: here the server still counts the result as current.
    await act(async () => {
      resolveSecond({ data: { enabled: true, row: done(matched), stale: false }, errors: [] });
    });
    expect(screen.getByTestId('similar-incidents-note-fresh')).toBeInTheDocument();
  });

  it('keeps the earlier-cause label when the re-read fails', async () => {
    mockGet
      .mockReturnValueOnce(ok({ enabled: true, row: done(matched), stale: false }))
      .mockReturnValueOnce(Promise.resolve({ data: null, errors: [{ message: 'gateway timeout' }] }));
    const { rerender } = render(<SimilarIncidents accountId='a1' eventId='e1' investigationKey='e1-0' />);
    await act(async () => {});
    rerender(<SimilarIncidents accountId='a1' eventId='e1' investigationKey='' />);
    await act(async () => {});
    expect(screen.getByTestId('similar-incidents-note-earlier_cause')).toBeInTheDocument();
  });

  it('does not label the result stale when the first completed investigation arrives', async () => {
    mockGet.mockReturnValueOnce(ok({ enabled: true, row: done(matched), stale: false })).mockReturnValueOnce(new Promise(() => {}));
    const { rerender } = render(<SimilarIncidents accountId='a1' eventId='e1' investigationKey='' />);
    await act(async () => {});
    rerender(<SimilarIncidents accountId='a1' eventId='e1' investigationKey='e1-0' />);
    await act(async () => {});
    expect(screen.getByTestId('similar-incidents-note-fresh')).toBeInTheDocument();
  });

  it('keeps a start that outlives a re-read of the same event, and polls its run', async () => {
    jest.useFakeTimers();
    let resolveStart: (v: unknown) => void = () => {};
    mockGet.mockReturnValue(ok({ enabled: true, row: null, stale: false }));
    mockGenerate.mockReturnValue(new Promise((r) => (resolveStart = r)));
    const { rerender } = render(<SimilarIncidents accountId='a1' eventId='e1' investigationKey='e1-0' />);
    await act(async () => {});
    await act(async () => {
      fireEvent.click(screen.getByTestId('similar-incidents-find'));
    });
    rerender(<SimilarIncidents accountId='a1' eventId='e1' investigationKey='e1-1' />);
    await act(async () => {});
    const reads = mockGet.mock.calls.length;
    mockGet.mockReturnValue(ok({ enabled: true, row: { status: 'running', started_at: 'x' }, stale: false }));
    await act(async () => {
      resolveStart({ data: { enabled: true, row: { status: 'running', started_at: 'x' }, stale: false }, errors: [] });
    });
    // The start re-read once, since a re-read ran while it was in flight, then polls the run.
    expect(mockGet.mock.calls.length).toBe(reads + 1);
    expect(screen.getByTestId('similar-incidents-running')).toBeInTheDocument();
    await act(async () => {
      jest.advanceTimersByTime(SIMILAR_POLL_MS);
    });
    expect(mockGet.mock.calls.length).toBe(reads + 2);
  });

  it('does not let a late start answer overwrite a newer finished result', async () => {
    jest.useFakeTimers();
    let resolveStart: (v: unknown) => void = () => {};
    mockGet.mockReturnValueOnce(ok({ enabled: true, row: null, stale: false }));
    mockGenerate.mockReturnValue(new Promise((r) => (resolveStart = r)));
    const { rerender } = render(<SimilarIncidents accountId='a1' eventId='e1' investigationKey='e1-0' />);
    await act(async () => {});
    await act(async () => {
      fireEvent.click(screen.getByTestId('similar-incidents-find'));
    });
    // The re-read after the key change, and the start's own re-read, both see the run already finished.
    mockGet.mockReturnValue(ok({ enabled: true, row: done(matched), stale: false }));
    rerender(<SimilarIncidents accountId='a1' eventId='e1' investigationKey='e1-1' />);
    await act(async () => {});
    expect(screen.getByTestId('similar-incident-0')).toBeInTheDocument();
    await act(async () => {
      resolveStart({ data: { enabled: true, row: { status: 'running', started_at: 'x' }, stale: false }, errors: [] });
    });
    expect(screen.queryByTestId('similar-incidents-running')).toBeNull();
    expect(screen.getByTestId('similar-incident-0')).toBeInTheDocument();
    const reads = mockGet.mock.calls.length;
    await act(async () => {
      jest.advanceTimersByTime(SIMILAR_POLL_MS * 2);
    });
    expect(mockGet.mock.calls.length).toBe(reads);
  });
});

describe('similar incidents beside the tabs', () => {
  const resp = (result: unknown, over = {}) => ({ enabled: true, row: done(result), stale: false, ...over });
  const noFix = match({ url: 'n', fix: 'not recorded' });

  it('counts matches for the tab only once there is a result', () => {
    expect(similarMatchCount(viewOf({ enabled: true, row: null } as any))).toBeNull();
    expect(similarMatchCount(viewOf(resp(none()) as any))).toBe(0);
    expect(similarMatchCount(viewOf(resp({ ...matched, matches: [match(), noFix] }) as any))).toBe(2);
  });

  it('lists only recorded fixes from a result judged against the current cause', () => {
    const both = { ...matched, matches: [noFix, match()] };
    expect(pastFixesOf(viewOf(resp(both) as any)).map((m) => m.url)).toEqual([match().url]);
    expect(pastFixesOf(viewOf(resp(both, { stale: true, stale_reason: 'expired' }) as any))).toHaveLength(1);
    expect(pastFixesOf(viewOf(resp(both, { stale: true, stale_reason: 'investigation_changed' }) as any))).toEqual([]);
    expect(pastFixesOf(viewOf(resp({ ...both }, { stale: true, stale_reason: 'failed', row: done(both, { status: 'failed' }) }) as any))).toEqual([]);
    expect(pastFixesOf(viewOf(resp(none()) as any))).toEqual([]);
    expect(pastFixesOf(viewOf(resp({ ...matched, matches: [match({ fix: '' })] }) as any))).toEqual([]);
    // An RCA page whose fix could not be quoted from it.
    expect(pastFixesOf(viewOf(resp({ ...matched, matches: [match({ kind: 'page', fix: 'see page' })] }) as any))).toEqual([]);
    expect(pastFixesOf(viewOf(resp({ ...matched, matches: [match({ kind: 'page', fix: 'Rolled back to v1.4.2' })] }) as any))).toHaveLength(1);
  });

  it('shows past fixes under "Fixed before", and nothing without one', () => {
    const { rerender, container } = render(<PastFixes fixes={[match() as any]} headingSx={{}} />);
    expect(screen.getByTestId('similar-past-fixes')).toHaveTextContent('Fixed before');
    const row = screen.getByTestId('similar-past-fix-0');
    expect(row).toHaveTextContent('Consumer lag on orders-consumer');
    expect(row).toHaveTextContent('Ran kubectl rollout restart deploy/orders-consumer');
    expect(row).not.toHaveTextContent('Hot partition on the consumer group');
    rerender(<PastFixes fixes={[]} headingSx={{}} />);
    expect(container).toBeEmptyDOMElement();
  });
});
