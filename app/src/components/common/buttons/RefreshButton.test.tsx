import { act, fireEvent, render, screen } from '@testing-library/react';
import RefreshButton from './RefreshButton';

const button = () => screen.getByRole('button', { name: 'Refresh' });
const MIN_SPIN_MS = 400;

describe('RefreshButton', () => {
  afterEach(() => {
    jest.useRealTimers();
  });

  it('renders an accessible button carrying the id as a test hook', () => {
    render(<RefreshButton id='events-refresh' onRefresh={jest.fn()} />);

    expect(button()).toHaveAttribute('id', 'events-refresh');
    expect(screen.getByTestId('events-refresh')).toBe(button());
  });

  it('calls onRefresh when clicked', async () => {
    const onRefresh = jest.fn();
    render(<RefreshButton id='r' onRefresh={onRefresh} />);

    fireEvent.click(button());
    await act(async () => {});

    expect(onRefresh).toHaveBeenCalledTimes(1);
  });

  // Two in-flight requests race, and the slower one can land last.
  it('ignores further clicks while a refresh is still in flight', async () => {
    const onRefresh = jest.fn(() => new Promise(() => {}));
    render(<RefreshButton id='r' onRefresh={onRefresh} />);

    fireEvent.click(button());
    await act(async () => {});
    fireEvent.click(button());
    fireEvent.click(button());

    expect(onRefresh).toHaveBeenCalledTimes(1);
  });

  it('spins while the screen reports loading, and stops once it clears', () => {
    jest.useFakeTimers();
    const { rerender } = render(<RefreshButton id='r' onRefresh={jest.fn()} loading />);

    expect(button()).toHaveAttribute('aria-busy', 'true');

    rerender(<RefreshButton id='r' onRefresh={jest.fn()} loading={false} />);
    act(() => {
      jest.advanceTimersByTime(MIN_SPIN_MS);
    });

    expect(button()).not.toHaveAttribute('aria-busy');
  });

  it('does not call onRefresh while the screen reports loading', () => {
    const onRefresh = jest.fn();
    render(<RefreshButton id='r' onRefresh={onRefresh} loading />);

    fireEvent.click(button());

    expect(onRefresh).not.toHaveBeenCalled();
  });

  // A cached response resolves in a few ms; without a floor the spinner
  // flashes and the click reads as having done nothing.
  it('holds the spinner for the minimum duration after a fast refresh', async () => {
    jest.useFakeTimers();
    render(<RefreshButton id='r' onRefresh={jest.fn().mockResolvedValue(undefined)} />);

    fireEvent.click(button());
    await act(async () => {});
    expect(button()).toHaveAttribute('aria-busy', 'true');

    act(() => {
      jest.advanceTimersByTime(MIN_SPIN_MS - 1);
    });
    expect(button()).toHaveAttribute('aria-busy', 'true');

    act(() => {
      jest.advanceTimersByTime(1);
    });
    expect(button()).not.toHaveAttribute('aria-busy');
  });

  // A sync handler (KubernetesEvents' is one) still commits a visible spinner:
  // `await onRefresh()` yields a microtask either way, so the true and false
  // writes land in separate renders rather than batching into nothing.
  it('shows the spinner even when onRefresh is fully synchronous', async () => {
    jest.useFakeTimers();
    render(<RefreshButton id='r' onRefresh={jest.fn(() => {})} />);

    fireEvent.click(button());
    await act(async () => {});
    expect(button()).toHaveAttribute('aria-busy', 'true');

    act(() => {
      jest.advanceTimersByTime(MIN_SPIN_MS);
    });
    expect(button()).not.toHaveAttribute('aria-busy');
  });

  // Many screens hold a `loading` that only marks the first load and never goes
  // true again. Trusting it alone left refresh with no spinner at all.
  it('still spins when the screen passes a loading flag that never goes true', async () => {
    jest.useFakeTimers();
    let settle: () => void = () => {};
    const onRefresh = jest.fn(() => new Promise<void>((res) => (settle = res)));
    render(<RefreshButton id='r' onRefresh={onRefresh} loading={false} />);

    fireEvent.click(button());
    await act(async () => {});
    expect(button()).toHaveAttribute('aria-busy', 'true');

    await act(async () => {
      settle();
    });
    act(() => {
      jest.advanceTimersByTime(MIN_SPIN_MS);
    });
    expect(button()).not.toHaveAttribute('aria-busy');
  });

  it('survives a refresh that resolves after the screen unmounted', async () => {
    let settle: () => void = () => {};
    const onRefresh = jest.fn(() => new Promise<void>((res) => (settle = res)));
    const { unmount } = render(<RefreshButton id='r' onRefresh={onRefresh} />);

    fireEvent.click(button());
    await act(async () => {});
    unmount();

    await act(async () => {
      settle();
    });
  });
});
