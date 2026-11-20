import { act, renderHook } from '@testing-library/react';
import useAutoRefresh from '../useAutoRefresh';

/*
 * Timer behaviour, on fake timers. The two properties worth protecting are the
 * spacing (each tick is scheduled only once the last one has run) and the
 * hidden-tab hold, because both are the reason this is a hook rather than a
 * setInterval at the call site.
 */

const MINUTE = 60 * 1000;

/** Replaces `document.hidden`, which jsdom exposes as a getter. Does not fire the event. */
const setHidden = (hidden: boolean) => {
  Object.defineProperty(document, 'hidden', { configurable: true, get: () => hidden });
};

const fireVisibilityChange = () => act(() => void document.dispatchEvent(new Event('visibilitychange')));

const advance = (ms: number) => act(() => void jest.advanceTimersByTime(ms));

describe('useAutoRefresh', () => {
  beforeEach(() => {
    jest.useFakeTimers();
    setHidden(false);
  });

  afterEach(() => {
    jest.useRealTimers();
  });

  it('calls onTick once per interval', () => {
    const onTick = jest.fn();
    renderHook(() => useAutoRefresh(MINUTE, onTick));

    advance(MINUTE);
    expect(onTick).toHaveBeenCalledTimes(1);
    advance(MINUTE);
    expect(onTick).toHaveBeenCalledTimes(2);
  });

  it('schedules the next tick only after the last one ran, so ticks cannot stack', () => {
    const onTick = jest.fn();
    renderHook(() => useAutoRefresh(MINUTE, onTick));

    advance(MINUTE);
    advance(MINUTE - 1);
    expect(onTick).toHaveBeenCalledTimes(1);
    advance(1);
    expect(onTick).toHaveBeenCalledTimes(2);
  });

  it('does nothing when the interval is null', () => {
    const onTick = jest.fn();
    renderHook(() => useAutoRefresh(null, onTick));

    advance(10 * MINUTE);
    expect(onTick).not.toHaveBeenCalled();
  });

  it('does nothing while disabled, and starts once enabled', () => {
    const onTick = jest.fn();
    const { rerender } = renderHook(({ enabled }: { enabled: boolean }) => useAutoRefresh(MINUTE, onTick, { enabled }), {
      initialProps: { enabled: false },
    });

    advance(2 * MINUTE);
    expect(onTick).not.toHaveBeenCalled();

    rerender({ enabled: true });
    advance(MINUTE);
    expect(onTick).toHaveBeenCalledTimes(1);
  });

  it('holds while the tab is hidden', () => {
    const onTick = jest.fn();
    renderHook(() => useAutoRefresh(MINUTE, onTick));

    setHidden(true);
    fireVisibilityChange();
    advance(5 * MINUTE);

    expect(onTick).not.toHaveBeenCalled();
  });

  it('refreshes on return when a whole interval passed while hidden', () => {
    const onTick = jest.fn();
    renderHook(() => useAutoRefresh(MINUTE, onTick));

    setHidden(true);
    fireVisibilityChange();
    advance(5 * MINUTE);
    setHidden(false);
    fireVisibilityChange();

    expect(onTick).toHaveBeenCalledTimes(1);
    // And back on the normal cadence from that tick.
    advance(MINUTE);
    expect(onTick).toHaveBeenCalledTimes(2);
  });

  it('waits out the remainder on return when less than an interval passed', () => {
    const onTick = jest.fn();
    renderHook(() => useAutoRefresh(MINUTE, onTick));

    advance(MINUTE / 4);
    setHidden(true);
    fireVisibilityChange();
    advance(MINUTE / 4);
    setHidden(false);
    fireVisibilityChange();

    expect(onTick).not.toHaveBeenCalled();
    advance(MINUTE / 2);
    expect(onTick).toHaveBeenCalledTimes(1);
  });

  it('still fires on time after being hidden and shown twice inside one interval', () => {
    /*
     * Each return re-arms for whatever is left of the interval. Measuring that
     * remainder from the last arm rather than from when the tick is due pushes
     * it further out on every cycle, so the tick lands late by however long the
     * tab was away — the single-cycle test above cannot see it.
     */
    const onTick = jest.fn();
    renderHook(() => useAutoRefresh(MINUTE, onTick));

    advance(MINUTE / 4); // 15s in
    setHidden(true);
    fireVisibilityChange();
    advance(MINUTE / 4); // 30s
    setHidden(false);
    fireVisibilityChange();

    advance(MINUTE / 6); // 40s
    setHidden(true);
    fireVisibilityChange();
    advance(MINUTE / 6); // 50s
    setHidden(false);
    fireVisibilityChange();

    expect(onTick).not.toHaveBeenCalled();
    advance(MINUTE / 6); // 60s — one whole interval since the hook mounted
    expect(onTick).toHaveBeenCalledTimes(1);
  });

  it('uses the latest onTick without restarting the timer', () => {
    const first = jest.fn();
    const second = jest.fn();
    const { rerender } = renderHook(({ onTick }: { onTick: () => void }) => useAutoRefresh(MINUTE, onTick), {
      initialProps: { onTick: first },
    });

    advance(MINUTE / 2);
    rerender({ onTick: second });
    // Half an interval is all that is left: a re-armed timer would need a full one.
    advance(MINUTE / 2);

    expect(first).not.toHaveBeenCalled();
    expect(second).toHaveBeenCalledTimes(1);
  });

  it('stops on unmount', () => {
    const onTick = jest.fn();
    const { unmount } = renderHook(() => useAutoRefresh(MINUTE, onTick));

    unmount();
    advance(5 * MINUTE);

    expect(onTick).not.toHaveBeenCalled();
  });
});
