import { act, fireEvent, render, screen } from '@testing-library/react';
import Tooltip from './Tooltip';

// Two passes: the open/close timer fires first, then the transition schedules its own.
const flushTimers = () => {
  act(() => {
    jest.runAllTimers();
  });
  act(() => {
    jest.runAllTimers();
  });
};

const hover = (el: Element) => {
  fireEvent.mouseOver(el);
  flushTimers();
};

const leave = (el: Element) => {
  fireEvent.mouseLeave(el);
  flushTimers();
};

describe('Tooltip', () => {
  beforeEach(() => jest.useFakeTimers());
  afterEach(() => jest.useRealTimers());

  // The popper is interactive (pointer-events: auto), so any margin on the bubble widens
  // the area that keeps the tooltip open beyond what the user can see.
  it('leaves no margin around the bubble on the non-arrow sides', () => {
    render(
      <Tooltip title='Explains the panel' open>
        <span>trigger</span>
      </Tooltip>
    );

    // Read the matching rules rather than getComputedStyle: jsdom does not resolve var(),
    // so a `margin: var(--ds-space-*)` would compute to 0px and the check would pass anyway.
    const bubble = document.querySelector('.MuiTooltip-tooltip')!;
    const margins = Array.from(document.styleSheets)
      .flatMap((sheet) => Array.from(sheet.cssRules))
      .filter((rule): rule is CSSStyleRule => rule instanceof CSSStyleRule && bubble.matches(rule.selectorText))
      .map((rule) => rule.style.getPropertyValue('margin'))
      .filter((margin) => margin && !/^0(px)?$/.test(margin));
    expect(margins).toEqual([]);
  });

  it('closes the default variant once the pointer leaves the trigger', () => {
    render(
      <Tooltip title='Explains the panel'>
        <span>trigger</span>
      </Tooltip>
    );

    const trigger = screen.getByText('trigger');
    hover(trigger);
    expect(screen.getByRole('tooltip')).toBeInTheDocument();

    leave(trigger);
    expect(screen.queryByRole('tooltip')).not.toBeInTheDocument();
  });

  it('keeps the interactive variant open while the pointer is on it, and closes it after', () => {
    render(
      <Tooltip variant='interactive' title='More selected' desc='3 hidden items' linkUrl='https://example.com' linkText='Open'>
        <span>+3</span>
      </Tooltip>
    );

    const trigger = screen.getByText('+3');
    hover(trigger);
    const popper = screen.getByRole('tooltip');

    fireEvent.mouseLeave(trigger);
    hover(popper);
    expect(screen.getByRole('tooltip')).toBeInTheDocument();

    leave(popper);
    expect(screen.queryByRole('tooltip')).not.toBeInTheDocument();
  });

  it("keeps the trigger's own mouse handlers on the interactive variant", () => {
    const onMouseEnter = jest.fn();
    const onMouseLeave = jest.fn();
    render(
      <Tooltip variant='interactive' title='More selected'>
        <span onMouseEnter={onMouseEnter} onMouseLeave={onMouseLeave}>
          +3
        </span>
      </Tooltip>
    );

    const trigger = screen.getByText('+3');
    fireEvent.mouseEnter(trigger);
    fireEvent.mouseLeave(trigger);
    expect(onMouseEnter).toHaveBeenCalledTimes(1);
    expect(onMouseLeave).toHaveBeenCalledTimes(1);
  });
});
