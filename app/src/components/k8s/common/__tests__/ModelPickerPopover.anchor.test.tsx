import React from 'react';
import { render, screen, fireEvent, waitFor } from '@testing-library/react';
import { ModelPickerPopover } from '@components/k8s/common/TextAreaV2';

// The picker's Popper anchors to the trigger element. Anything that destroys
// and recreates that element while opening leaves the Popper pinned to a
// detached node, which measures 0x0 at the document origin — the popover then
// opens in the top-left corner of the screen instead of beside the button.
describe('ModelPickerPopover anchoring', () => {
  const models = [{ configSource: 'direct-openai:all', configName: 'direct-openai', provider: 'openai', model: 'gpt-5' }] as any;

  it('keeps the Popper anchor alive when the popover opens', () => {
    render(<ModelPickerPopover credentials={[]} models={models} />);

    const anchor = screen.getByTestId('model-picker-trigger');
    fireEvent.click(anchor);

    expect(screen.getByTestId('model-picker-popover')).toBeInTheDocument();
    // Same node, still in the document — not a replacement mounted alongside
    // the detached one the Popper is holding.
    expect(screen.getByTestId('model-picker-trigger')).toBe(anchor);
    expect(anchor.isConnected).toBe(true);
  });

  // The tooltip is matched by its text, not by role: MUI's Popper — which the
  // picker itself renders — also carries role='tooltip'.
  it('shows the trigger tooltip on hover and suppresses it while the popover is open', async () => {
    render(<ModelPickerPopover credentials={[]} models={models} />);
    const trigger = screen.getByTestId('model-picker-trigger');

    fireEvent.mouseOver(trigger);
    await waitFor(() => expect(screen.getByText('Model this chat uses')).toBeInTheDocument());

    fireEvent.click(trigger);
    await waitFor(() => expect(screen.queryByText('Model this chat uses')).not.toBeInTheDocument());
    expect(screen.getByTestId('model-picker-popover')).toBeInTheDocument();
  });
});
