import { act, renderHook } from '@testing-library/react';
import useRefresh from '../useRefresh';

describe('useRefresh', () => {
  it('starts at 0 and increments refreshKey on each refresh', () => {
    const { result } = renderHook(() => useRefresh());

    expect(result.current.refreshKey).toBe(0);
    act(() => result.current.refresh());
    expect(result.current.refreshKey).toBe(1);
    act(() => result.current.refresh());
    expect(result.current.refreshKey).toBe(2);
  });

  it('leaves the only in-flight request current', () => {
    const { result } = renderHook(() => useRefresh());

    const req = result.current.beginRequest('rows');

    expect(req.superseded).toBe(false);
  });

  it('supersedes an earlier request once a later one claims the same scope', () => {
    const { result } = renderHook(() => useRefresh());

    const first = result.current.beginRequest('rows');
    const second = result.current.beginRequest('rows');

    expect(first.superseded).toBe(true);
    expect(second.superseded).toBe(false);
  });

  it('keeps scopes independent so sibling fetches do not supersede each other', () => {
    const { result } = renderHook(() => useRefresh());

    const rows = result.current.beginRequest('rows');
    const filterOptions = result.current.beginRequest('filterOptions');

    expect(rows.superseded).toBe(false);
    expect(filterOptions.superseded).toBe(false);
  });

  it('supersedes every in-flight request after unmount', () => {
    const { result, unmount } = renderHook(() => useRefresh());

    const rows = result.current.beginRequest('rows');
    const counts = result.current.beginRequest('counts');
    expect(rows.superseded).toBe(false);

    unmount();

    expect(rows.superseded).toBe(true);
    expect(counts.superseded).toBe(true);
  });

  // The guard is read just before writing state, which can be long after the
  // request started — so it has to reflect the state at read time.
  it('evaluates superseded at read time, not when the request was claimed', () => {
    const { result } = renderHook(() => useRefresh());

    const req = result.current.beginRequest('rows');
    expect(req.superseded).toBe(false);

    result.current.beginRequest('rows');

    expect(req.superseded).toBe(true);
  });

  // Both go into useEffect dep arrays and RefreshButton props; a new identity
  // each render would re-fire every dependent effect.
  it('keeps refresh and beginRequest stable across re-renders', () => {
    const { result, rerender } = renderHook(() => useRefresh());

    const { refresh, beginRequest } = result.current;
    act(() => result.current.refresh());
    rerender();

    expect(result.current.refresh).toBe(refresh);
    expect(result.current.beginRequest).toBe(beginRequest);
  });
});
