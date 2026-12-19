import React from 'react';
import { fireEvent, render, screen } from '@testing-library/react';
import ReferencesPopover from '../ReferencesModal';

jest.mock('@api1/ask-nudgebee', () => ({ __esModule: true, default: {} }));
jest.mock('@ui/Toast', () => ({ toast: { error: jest.fn() } }));

const refs = [
  { type: 'step', text: 'Query step', query: 'sl1{device="FL1-Linux-02", presentation="CPU Overall Usage %"}', rowId: 'row-1' },
  { type: '', text: 'Query Prometheus', url: 'https://x/kubernetes/details/a?query=up' },
];

const renderPopover = (props) => {
  const anchor = document.createElement('div');
  document.body.appendChild(anchor);
  return render(<ReferencesPopover anchorEl={anchor} open onClose={jest.fn()} references={refs} {...props} />);
};

describe('a query step in the sources popover', () => {
  it('shows the query and opens that step', () => {
    const onOpenStep = jest.fn();
    renderPopover({ onOpenStep });
    expect(screen.getByText('References (2)')).toBeTruthy();
    expect(screen.getByText(/FL1-Linux-02/)).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: /Query step/ }));
    expect(onOpenStep).toHaveBeenCalledWith('row-1');
  });

  it('is plain text where nothing can open a step', () => {
    renderPopover({});
    expect(screen.queryByRole('button', { name: /Query step/ })).toBeNull();
    expect(screen.getByText(/FL1-Linux-02/)).toBeTruthy();
  });
});
