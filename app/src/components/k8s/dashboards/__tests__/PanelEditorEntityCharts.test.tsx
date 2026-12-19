import React from 'react';
import { act, fireEvent, render, screen } from '@testing-library/react';
import PanelEditorModal from '../PanelEditorModal';
import type { AccountOption, Panel } from '@api1/dashboards';

/*
 * A platform-data panel can be a stat or a chart. Switching a table panel to a
 * chart drops the table's column settings (save refuses them on anything else),
 * and the Bucket choice is written into the saved query.
 */

const readable = jest.fn((tables: { value: string }[]) => tables);

jest.mock('../PanelPreview', () => ({
  __esModule: true,
  default: () => <div data-testid='panel-preview' />,
  PREVIEW_RAIL_WIDTH: 400,
  usePreviewRange: () => ({ start: 0, end: 1 }),
}));

jest.mock('../PanelProviderRow', () => ({ __esModule: true, default: () => null }));

jest.mock('../panelProviders', () => ({
  ...jest.requireActual('../panelProviders'),
  usePanelProviders: () => ({ loading: false, entries: [], total: 0 }),
  useEsIndexes: () => ({ loading: false, indexes: [] }),
}));

jest.mock('../panelAccess', () => ({
  ...jest.requireActual('../panelAccess'),
  missingDatasourceGrant: () => null,
  missingTableGrant: () => null,
  grantTooltip: () => '',
  queryableTables: (tables: { value: string }[]) => readable(tables),
}));

jest.mock('@hooks/useTenantBranding', () => ({
  useBrandingConfig: () => ({ title: 'Brand' }),
  fillBrandTokens: (s: string) => s,
}));

// A native <select> stands in for the DS one: its own behaviour is its own tests' business.
jest.mock('@ui/Select', () => ({
  __esModule: true,
  Select: (props: {
    id?: string;
    multiple?: boolean;
    value: unknown;
    options?: { label: string; value: string }[];
    onChange: (v: unknown) => void;
  }) => (
    <select
      data-testid={props.id || `select-${(props.options || []).map((o) => o.value).join('|')}`}
      multiple={props.multiple}
      value={(props.multiple ? props.value || [] : props.value ?? '') as never}
      onChange={(e) => props.onChange(props.multiple ? [...e.target.selectedOptions].map((o) => o.value) : e.target.value)}
    >
      {(props.options || []).map((o) => (
        <option key={o.value} value={o.value}>
          {o.label}
        </option>
      ))}
    </select>
  ),
}));

const accounts = [{ value: 'acc-1', label: 'k8s-dev', cloud_provider: 'K8S' }] as AccountOption[];

const tablePanel = {
  id: 1,
  title: 'Event groups',
  type: 'table',
  datasource: 'nudgebee',
  account_ids: ['acc-1'],
  grid_pos: { x: 0, y: 0, w: 6, h: 8 },
  options: { columns: [{ name: 'title', link: { url: 'https://example.com/{{title}}' } }] },
  targets: [
    {
      ref_id: 'A',
      time_column: 'starts_at',
      query: { table: 'event_groupings_v2', columns: [{ name: 'priority' }, { name: 'event_count' }], limit: 100 },
    },
  ],
} as unknown as Panel;

function visualisation(): HTMLSelectElement {
  return screen.getAllByRole('combobox').find((el) => [...(el as HTMLSelectElement).options].some((o) => o.value === 'stat')) as HTMLSelectElement;
}

describe('PanelEditorModal — a platform-data panel as a chart', () => {
  it('offers stat and charts but not pie or histogram, drops table settings, and saves the bucket', async () => {
    const onSave = jest.fn();
    render(<PanelEditorModal open panel={tablePanel} isEdit accountOptions={accounts} onClose={jest.fn()} onSave={onSave} />);

    const types = [...visualisation().options].map((o) => o.value);
    expect(types).toEqual(expect.arrayContaining(['table', 'stat', 'gauge', 'timeseries', 'bar']));
    expect(types).not.toContain('pie');
    expect(types).not.toContain('histogram');

    fireEvent.change(visualisation(), { target: { value: 'timeseries' } });
    fireEvent.change(screen.getByTestId('entity-bucket-select'), { target: { value: 'day' } });
    await act(async () => {
      fireEvent.click(screen.getByTestId('panel-save-btn'));
    });

    const saved = onSave.mock.calls[0][0];
    expect(saved.type).toBe('timeseries');
    expect(saved.options?.columns).toBeUndefined();
    expect(saved.targets[0].query.columns[0]).toEqual({ name: 'starts_at', expr: 'date_unit', args: ['day'] });
    expect(saved.targets[0].query.order_by).toEqual([{ column: 'starts_at', order: 'desc' }]);
  });
});
