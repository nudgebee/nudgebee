import { act, fireEvent, render, screen } from '@testing-library/react';
import { generateSimilarIncidents, getSimilarIncidents } from '@api1/similarIncidents';
import SimilarIncidents, { SIMILAR_POLL_MS } from '../SimilarIncidents';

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
