import React, { useState } from 'react';
import { fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import LabelFilter from '../LabelFilter';

/*
 * The label/tag filter offered resource tag keys from the knowledge graph while
 * their values came from alerts, so most keys had no values (#44457). Keys now
 * come from the alerts in view, and every picked key gets its own values dropdown.
 */

const getEventLabelKeys = jest.fn();
const getEventLabelValueCounts = jest.fn();

jest.mock('@api1/kubernetes', () => ({
  __esModule: true,
  default: {
    getEventLabelKeys: (...args: any[]) => getEventLabelKeys(...args),
    getEventLabelValueCounts: (...args: any[]) => getEventLabelValueCounts(...args),
  },
}));
const toastError = jest.fn();
jest.mock('@ui/Toast', () => ({ toast: { error: (...args: any[]) => toastError(...args), success: jest.fn() } }));

const DAY = 24 * 60 * 60 * 1000;
const END = Date.UTC(2026, 10, 17, 12, 0, 0);

const onChangeSpy = jest.fn();

function Harness({ initial = '', startDate = END - DAY }: { initial?: string; startDate?: number }) {
  const [text, setText] = useState(initial);
  return (
    <LabelFilter
      idPrefix='t'
      accountIds={['acc-1']}
      startDate={startDate}
      endDate={END}
      labelFilter={text}
      onChange={(next) => {
        onChangeSpy(next);
        setText(next);
      }}
    />
  );
}

// The panel mounts inline (disablePortal), inside the subtree its modal marks aria-hidden.
const options = () => screen.getAllByRole('option', { hidden: true });
const optionTexts = () => options().map((o) => o.textContent);

beforeEach(() => {
  jest.clearAllMocks();
  getEventLabelKeys.mockResolvedValue([
    { key: 'alertname', count: 120 },
    { key: 'severity', count: 90 },
    { key: 'tag.owner', count: 12 },
    { key: 'tag.application-name', count: 30 },
  ]);
  getEventLabelValueCounts.mockResolvedValue([
    { value: 'team-a', count: 9 },
    { value: 'team-b', count: 3 },
  ]);
});

describe('LabelFilter', () => {
  it('offers resource tags first, then alert labels, each by how many alerts carry it', async () => {
    render(<Harness />);
    fireEvent.click(screen.getByText('Label or tag'));
    await screen.findByText('application-name');
    // Tag rows show the tag name with a "Tag" badge and their alert count.
    expect(optionTexts()).toEqual(['Tagapplication-name30', 'Tagowner12', 'alertname120', 'severity90']);
  });

  it('looks keys up over at most the last 7 days of a longer window', async () => {
    render(<Harness startDate={END - 30 * DAY} />);
    fireEvent.click(screen.getByText('Label or tag'));
    await waitFor(() => expect(getEventLabelKeys).toHaveBeenCalledTimes(1));
    const [{ account_id, start_date, end_date }] = getEventLabelKeys.mock.calls[0];
    expect(account_id).toEqual(['acc-1']);
    expect(end_date.getTime()).toBe(END);
    expect(start_date.getTime()).toBe(END - 7 * DAY);
  });

  it('picking a key and its values writes the filter', async () => {
    render(<Harness />);
    fireEvent.click(screen.getByText('Label or tag'));
    fireEvent.click(await screen.findByText('owner'));

    fireEvent.click(screen.getByText('owner (tag) is'));
    fireEvent.click(await screen.findByText('team-a'));
    expect(onChangeSpy).toHaveBeenLastCalledWith('tag.owner=team-a');
    expect(getEventLabelValueCounts).toHaveBeenCalledWith(
      expect.objectContaining({ account_id: ['acc-1'], labelKey: 'tag.owner', end_date: new Date(END) })
    );

    fireEvent.click(screen.getByText('team-b'));
    expect(onChangeSpy).toHaveBeenLastCalledWith('tag.owner=team-a, tag.owner=team-b');
  });

  it('shows one dropdown per key of a filter it is handed, and removes a key on its own', async () => {
    render(<Harness initial='alertname=KubePodCrashLooping, tag.owner=team-a' />);
    expect(screen.getByText('alertname is')).toBeInTheDocument();
    expect(screen.getByText('owner (tag) is')).toBeInTheDocument();

    // Keys already in the filter are not offered again.
    fireEvent.click(screen.getByText('Label or tag'));
    await screen.findByText('application-name');
    expect(optionTexts()).toEqual(['Tagapplication-name30', 'severity90']);
    fireEvent.keyDown(screen.getByPlaceholderText('Search, or type a key or key=value'), { key: 'Escape' });

    fireEvent.click(screen.getByText('owner (tag) is'));
    await screen.findByText('team-b');
    const selected = options().find((o) => o.getAttribute('aria-selected') === 'true')!;
    fireEvent.click(within(selected).getByText('team-a'));
    expect(onChangeSpy).toHaveBeenLastCalledWith('alertname=KubePodCrashLooping');
    await waitFor(() => expect(screen.queryByText('owner (tag) is')).not.toBeInTheDocument());
    expect(screen.getByText('alertname is')).toBeInTheDocument();
  });

  it('accepts a key and a value that are not listed', async () => {
    getEventLabelValueCounts.mockResolvedValue([]);
    render(<Harness />);
    fireEvent.click(screen.getByText('Label or tag'));
    await screen.findByText('application-name');
    fireEvent.change(screen.getByPlaceholderText('Search, or type a key or key=value'), { target: { value: 'cost-centre' } });
    fireEvent.click(screen.getByText(/Add .cost-centre./));

    fireEvent.click(screen.getByText('cost-centre is'));
    await waitFor(() => expect(getEventLabelValueCounts).toHaveBeenCalled());
    fireEvent.change(screen.getByPlaceholderText('Search values, or type one'), { target: { value: 'CC-42' } });
    fireEvent.click(screen.getByText(/Add .CC-42./));
    expect(onChangeSpy).toHaveBeenLastCalledWith('cost-centre=CC-42');
  });

  it('reads typed key=value text as a filter, warning about what it cannot read', async () => {
    render(<Harness initial='tag.owner=team-a' />);
    fireEvent.click(screen.getByText('Label or tag'));
    await screen.findByText('application-name');
    const search = screen.getByPlaceholderText('Search, or type a key or key=value');
    fireEvent.change(search, { target: { value: 'team=a, team=b, cost-centre' } });
    fireEvent.click(screen.getByText(/Add .team=a, team=b, cost-centre./));
    expect(onChangeSpy).toHaveBeenLastCalledWith('tag.owner=team-a, team=a, team=b');
    expect(toastError).toHaveBeenCalledWith(expect.stringContaining('Could not read: cost-centre'));
    expect(await screen.findByText('team is')).toBeInTheDocument();
  });

  it('shows a value repeated in the filter once', () => {
    render(<Harness initial='team=a, team=a' />);
    expect(screen.getByText('team is')).toBeInTheDocument();
    expect(screen.getAllByText('a')).toHaveLength(1);
  });

  it('a stale request that fails does not wipe the newer list', async () => {
    let failFirst: (e: Error) => void = () => {};
    getEventLabelKeys
      .mockImplementationOnce(() => new Promise((_resolve, reject) => (failFirst = reject)))
      .mockResolvedValueOnce([{ key: 'tag.owner', count: 4 }]);
    const { rerender } = render(<Harness />);
    fireEvent.click(screen.getByText('Label or tag'));
    fireEvent.keyDown(screen.getByPlaceholderText('Search, or type a key or key=value'), { key: 'Escape' });

    // The window changes while the first lookup is still out.
    rerender(<Harness startDate={END - 2 * DAY} />);
    fireEvent.click(screen.getByText('Label or tag'));
    await screen.findByText('owner');
    failFirst(new Error('boom'));
    await waitFor(() => expect(getEventLabelKeys).toHaveBeenCalledTimes(2));
    await new Promise((r) => setTimeout(r, 0));
    expect(screen.getByText('owner')).toBeInTheDocument();
    expect(toastError).not.toHaveBeenCalled();
  });
});
