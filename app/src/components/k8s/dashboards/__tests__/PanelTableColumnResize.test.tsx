import React from 'react';
import { act, fireEvent, render, screen } from '@testing-library/react';
import DashboardPanel from '../DashboardPanel';
import type { AccountOption, Panel } from '@api1/dashboards';
import type { PanelData } from '../usePanelData';

/*
 * #36170: a table panel's columns can be widened or narrowed by dragging the
 * edge of a column header, so a long column can be read without truncation.
 */

jest.mock('next/router', () => ({
  useRouter: () => ({ events: { on: jest.fn(), off: jest.fn() }, push: jest.fn(), replace: jest.fn(), asPath: '/x', query: {} }),
}));
jest.mock('@ui/Chart', () => ({ __esModule: true, default: { Line: () => null, Bar: () => null } }));

const accounts = [{ value: 'k8s-prod', label: 'k8s-prod', cloud_provider: 'K8s' }] as AccountOption[];
const PANEL_WIDTH = 900;

function tablePanel(extra: Partial<Panel> = {}): Panel {
  return {
    id: 7,
    title: 'Pods',
    type: 'table',
    datasource: 'kubectl',
    account_ids: ['k8s-prod'],
    grid_pos: { x: 0, y: 0, w: 6, h: 8 },
    targets: [],
    ...extra,
  } as unknown as Panel;
}

const commandTable: PanelData = {
  labels: [],
  series: [],
  table: {
    columns: ['name', 'namespace', 'status'],
    rows: [['checkout-7f9c-qx2lp-a-very-long-pod-name-that-gets-cut-off', 'payments', 'Running']],
  },
} as unknown as PanelData;

const seriesTable: PanelData = {
  labels: ['t0'],
  series: [{ label: 'container_memory_working_set_bytes{pod="checkout"}', values: [42] }],
};

const renderPanel = (sampleData: PanelData, onPanelClick = jest.fn()) =>
  render(
    // Stands in for an edit-mode panel, which opens the panel editor on click.
    <div onClick={onPanelClick} data-testid='panel-shell'>
      <DashboardPanel panel={tablePanel()} accounts={accounts} variables={{}} startTime={0} endTime={1} sampleData={sampleData} />
    </div>
  );

/** Press on a column's edge, move, release on the document, then the click the browser makes of it. */
function dragColumnEdge(index: number, toX: number) {
  const handle = screen.getByTestId(`column-resize-handle-${index}`);
  fireEvent.mouseDown(handle, { clientX: 300 });
  fireEvent.mouseMove(document, { clientX: toX });
  fireEvent.mouseUp(document, { clientX: toX });
  fireEvent.click(handle);
}

describe('table panels: resizable columns (#36170)', () => {
  let offsetWidth: jest.SpyInstance;

  beforeEach(() => {
    jest.useFakeTimers();
    // jsdom lays nothing out; the table sizes its columns from its container's width.
    offsetWidth = jest.spyOn(HTMLElement.prototype, 'offsetWidth', 'get').mockReturnValue(PANEL_WIDTH);
  });

  afterEach(() => {
    offsetWidth.mockRestore();
    jest.useRealTimers();
  });

  it('gives a command table a drag handle between columns, and starts it fitting the panel', () => {
    renderPanel(commandTable);

    expect(screen.getByTestId('column-resize-handle-0')).toBeInTheDocument();
    expect(screen.getByTestId('column-resize-handle-1')).toBeInTheDocument();
    // Every column but the last is fixed; the last fills what is left.
    const widths = Array.from(document.querySelectorAll('colgroup[data-resizable-colgroup="true"] > col'))
      .map((col) => (col as HTMLElement).style.width)
      .filter(Boolean);
    expect(widths).toEqual(['300px', '300px']);
  });

  // Equal shares are a third each here; rounded to the nearest pixel, three
  // 334px columns would overflow a 1001px panel and show a scrollbar at once.
  it('starts no wider than the panel when the shares do not divide it evenly', () => {
    offsetWidth.mockReturnValue(1001);
    renderPanel(commandTable);

    const widths = Array.from(document.querySelectorAll('colgroup[data-resizable-colgroup="true"] > col'))
      .map((col) => parseInt((col as HTMLElement).style.width, 10))
      .filter((w) => !Number.isNaN(w));
    expect(widths).toEqual([333, 333]);
  });

  it('gives a series table the same handle', () => {
    renderPanel(seriesTable);

    expect(screen.getByTestId('column-resize-handle-0')).toBeInTheDocument();
  });

  it('widens the dragged column', () => {
    renderPanel(commandTable);

    dragColumnEdge(0, 450);

    const firstCol = document.querySelector('colgroup[data-resizable-colgroup="true"] > col') as HTMLElement;
    expect(firstCol.style.width).toBe('450px');
  });

  it('does not take the end of a column drag as a click on the panel', () => {
    const onPanelClick = jest.fn();
    renderPanel(commandTable, onPanelClick);

    dragColumnEdge(0, 450);
    expect(onPanelClick).not.toHaveBeenCalled();

    // Only that one click: the next real one still reaches the panel.
    act(() => {
      jest.runOnlyPendingTimers();
    });
    fireEvent.click(screen.getByTestId('panel-shell'));
    expect(onPanelClick).toHaveBeenCalledTimes(1);
  });
});
