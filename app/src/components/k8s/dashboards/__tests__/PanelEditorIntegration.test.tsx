import React from 'react';
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import PanelEditorModal from '../PanelEditorModal';
import apiDashboards, { type AccountOption, type Panel } from '@api1/dashboards';
import { automaticLabel, pinnableAccount } from '../panelIntegrations';

/*
 * An account can hold several integrations of one type — a hand-added
 * Kubernetes-secret connection beside the databases its VM agent registered.
 * The editor names the one an unpinned panel runs against and lets the author
 * pin another, but only on a panel scoped to ONE account: an integration is
 * linked to specific accounts, and the backend refuses a pin anywhere else.
 */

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
  missingDatasourceGrant: () => null,
  grantTooltip: () => '',
  queryableTables: (tables: unknown[]) => tables,
}));

jest.mock('@hooks/useTenantBranding', () => ({
  useBrandingConfig: () => ({ title: 'Brand' }),
  fillBrandTokens: (s: string) => s,
}));

const accounts = [
  { value: 'acc-1', label: 'prod-cluster', cloud_provider: 'K8s', kind: 'kubernetes' },
  { value: 'acc-2', label: 'staging-cluster', cloud_provider: 'K8s', kind: 'kubernetes' },
] as AccountOption[];

const integrations = [
  { id: 'int-k8s', name: 'orders', source: 'user', connection_mode: 'k8s', automatic: true },
  { id: 'int-vm', name: 'ledger', source: 'agent', connection_mode: 'vm_agent', automatic: false },
];

const postgresPanel = (over: Partial<Panel> = {}): Panel =>
  ({
    id: 1,
    title: 'Connections',
    type: 'table',
    datasource: 'postgresql',
    account_ids: ['acc-1'],
    grid_pos: { x: 0, y: 0, w: 6, h: 8 },
    targets: [{ ref_id: 'A', expr: 'SELECT count(*) FROM pg_stat_activity' }],
    ...over,
  } as Panel);

const renderEditor = (p: Panel) => {
  const onSave = jest.fn();
  render(<PanelEditorModal open panel={p} isEdit accountOptions={accounts} onClose={jest.fn()} onSave={onSave} />);
  return onSave;
};

const openSelect = (id: string): HTMLElement => {
  const trigger = document.querySelector(`#${id}`) as HTMLElement;
  expect(trigger).toBeTruthy();
  fireEvent.click(trigger);
  const listboxes = screen.getAllByRole('listbox', { hidden: true });
  return listboxes[listboxes.length - 1];
};

const save = async () => {
  await act(async () => {
    fireEvent.click(screen.getByTestId('panel-save-btn'));
  });
};

let listSpy: jest.SpyInstance;
beforeEach(() => {
  listSpy = jest.spyOn(apiDashboards, 'listPanelIntegrations').mockResolvedValue({ data: integrations as any, errors: undefined });
});
afterEach(() => listSpy.mockRestore());

describe('PanelEditorModal — integration picker', () => {
  it('names the automatic choice and saves a pinned integration', async () => {
    const onSave = renderEditor(postgresPanel());

    await waitFor(() => expect(listSpy).toHaveBeenCalledWith({ account_id: 'acc-1', datasource: 'postgresql' }));
    await waitFor(() => expect(document.body.textContent).toContain('Automatic — orders · Kubernetes secret'));

    fireEvent.click(within(openSelect('panel-integration-select')).getByText('ledger · VM agent'));
    await save();

    expect(onSave.mock.calls[0][0].integration_id).toBe('int-vm');
  });

  it('cannot pin on a panel spanning several accounts, and drops a stale pin on save', async () => {
    const onSave = renderEditor(postgresPanel({ account_ids: ['acc-1', 'acc-2'], integration_id: 'int-vm' }));

    expect(document.body.textContent).toContain('Select a single account to choose one.');
    expect(listSpy).not.toHaveBeenCalled();
    await save();

    // The backend refuses a pin on a multi-account panel, so it is never sent.
    expect(onSave.mock.calls[0][0].integration_id).toBeUndefined();
  });

  it('keeps a pin that is no longer connected visible rather than blank', async () => {
    renderEditor(postgresPanel({ integration_id: 'int-gone' }));
    await waitFor(() => expect(document.body.textContent).toContain('No longer connected to this account'));
  });

  it('is not offered on datasources without an integration', () => {
    renderEditor(postgresPanel({ datasource: 'kubectl', account_type: 'K8s', account_ids: [], targets: [{ ref_id: 'A', expr: 'get pods' }] }));
    expect(document.querySelector('#panel-integration-select')).toBeNull();
  });
});

describe('panelIntegrations helpers', () => {
  it('pins only on an id-scoped panel with exactly one account and an integration datasource', () => {
    expect(pinnableAccount({ account_ids: ['acc-1'] }, 'redis')).toBe('acc-1');
    expect(pinnableAccount({ account_ids: ['acc-1', 'acc-2'] }, 'redis')).toBe('');
    expect(pinnableAccount({ account_type: 'K8s', account_ids: [] }, 'postgresql')).toBe('');
    expect(pinnableAccount({ account_ids: ['acc-1'] }, 'kubectl')).toBe('');
    expect(pinnableAccount({ account_ids: ['acc-1'] }, 'metrics')).toBe('');
  });

  it('labels the automatic choice, or says only Automatic when there is none', () => {
    expect(automaticLabel(integrations)).toBe('Automatic — orders · Kubernetes secret');
    expect(automaticLabel([])).toBe('Automatic');
  });
});
