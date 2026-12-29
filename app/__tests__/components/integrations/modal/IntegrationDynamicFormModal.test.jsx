import React from 'react';
import { render, screen, fireEvent, waitFor, act } from '@testing-library/react';
import '@testing-library/jest-dom';
import IntegrationDynamicFormModal, { fieldHelpText, groupFormFields } from '@components/integrations/modal/IntegrationDynamicFormModal';

jest.mock('@utils/colors');

jest.mock('@ui/Modal', () => ({
  Modal: ({ open, handleClose, title, children, loader }) =>
    open ? (
      <div data-testid='modal'>
        <h2>{title}</h2>
        {loader && <div data-testid='modal-loader'>Loading...</div>}
        <div data-testid='modal-content'>{children}</div>
        <button data-testid='modal-close-btn' onClick={handleClose}>
          Close Modal
        </button>
      </div>
    ) : null,
}));

jest.mock('@ui/Button', () => ({
  Button: ({ children, onClick, id, disabled, loading }) => (
    <button data-testid={id || `btn-${children}`} onClick={onClick} disabled={disabled || loading}>
      {children}
    </button>
  ),
}));

jest.mock('@ui/Input', () => ({
  Input: ({ label, value, onChange, placeholder, id }) => (
    <input
      id={id}
      aria-label={label || placeholder || 'text-field'}
      value={value || ''}
      onChange={(e) => onChange?.(e.target.value)}
      placeholder={placeholder}
    />
  ),
}));

jest.mock('@ui/Checkbox', () => ({
  Checkbox: ({ id, checked, onChange, label }) => (
    <label>
      <input id={id} type='checkbox' checked={!!checked} onChange={(e) => onChange?.(e.target.checked)} />
      {label}
    </label>
  ),
}));

jest.mock('@ui/Switch', () => ({
  Switch: ({ id, checked, onChange }) => (
    <input id={id} type='checkbox' role='switch' checked={!!checked} onChange={(e) => onChange?.(e.target.checked)} />
  ),
}));

jest.mock('@ui/FilterDropdown', () => ({
  __esModule: true,
  default: ({ label, options = [], value, onSelect }) => {
    const opts = (Array.isArray(options) ? options : []).map((o) => (typeof o === 'string' ? { value: o, label: o } : o));
    // freeSolo: the real control displays a value that is not in the option list —
    // a saved filter column the backend probe did not return, which is exactly the
    // state an edit form opens in. A <select> can only show what it has an option
    // for, so give it one. Primitives only: this same component is used multi-select
    // with an array value, and unshifting that would render an array as an <option>.
    const isPrimitive = typeof value === 'string' || typeof value === 'number';
    if (isPrimitive && value !== '' && !opts.some((o) => o.value === value)) {
      opts.unshift({ value, label: value });
    }
    // Multi-select with saved values the option list doesn't carry yet (e.g.
    // page IDs before the backend picker answers) — same reason as above.
    const isMulti = Array.isArray(value);
    // The account picker passes its selection as option objects, not ids.
    const multiValue = isMulti ? value.map((v) => (v && typeof v === 'object' ? v.value : v)) : [];
    if (isMulti) {
      multiValue.filter((v) => !opts.some((o) => o.value === v)).forEach((v) => opts.unshift({ value: v, label: v }));
    }
    return (
      <select
        aria-label={label || 'dropdown'}
        multiple={isMulti}
        value={isMulti ? multiValue : value || ''}
        onChange={(e) =>
          isMulti
            ? onSelect?.(
                e,
                Array.from(e.target.selectedOptions).map((o) => o.value)
              )
            : onSelect?.(e, { value: e.target.value, label: e.target.value })
        }
      >
        <option value=''>Select</option>
        {opts.map((o) => (
          <option key={o.value} value={o.value}>
            {o.label}
          </option>
        ))}
      </select>
    );
  },
}));

jest.mock('@shared/buttons/CopyButton', () => ({
  __esModule: true,
  default: ({ text }) => <button data-testid='copy-btn' data-text={text} />,
}));

jest.mock('@shared/icons/SafeIcon', () => ({
  __esModule: true,
  default: ({ alt }) => React.createElement('img', { alt }),
}));

jest.mock('@ui/Toast', () => ({
  toast: { success: jest.fn(), error: jest.fn() },
}));

jest.mock('@api1/integrations/helpers', () => ({
  ENCRYPTED_MASK: '••••••••',
}));

jest.mock('@lib/cache', () => ({
  __esModule: true,
  default: { get: jest.fn(), set: jest.fn(), clear: jest.fn() },
}));

jest.mock('@lib/externalUrls', () => ({
  docsUrl: jest.fn((p) => `https://docs.example.com${p}`),
}));

// Mock the sibling VmAgent dialog so its internal rendering doesn't interfere.
jest.mock('@components/integrations/modal/VmAgentCredentialsDialog', () => ({
  __esModule: true,
  default: ({ open }) => (open ? <div data-testid='vm-agent-dialog' /> : null),
}));

const mockListIntegrationSchema = jest.fn();
const mockAddIntegrations = jest.fn();
const mockCreateTicketIntegration = jest.fn();
const mockListTicketConfigurations = jest.fn();
const mockGetAutogenOptions = jest.fn();

const mockListIntegrations = jest.fn();
jest.mock('@api1/integrations', () => ({
  __esModule: true,
  default: {
    listIntegrations: (...args) => mockListIntegrations(...args),
    listIntegrationSchema: (...args) => mockListIntegrationSchema(...args),
    addIntegrations: (...args) => mockAddIntegrations(...args),
    createTicketIntegration: (...args) => mockCreateTicketIntegration(...args),
    listESIndexes: jest.fn().mockResolvedValue({ indexes: [] }),
    getAutogenOptions: (...args) => mockGetAutogenOptions(...args),
  },
}));

jest.mock('@api1/tickets', () => ({
  __esModule: true,
  default: {
    listTicketConfigurations: (...args) => mockListTicketConfigurations(...args),
  },
}));

jest.mock('@api1/user', () => ({
  __esModule: true,
  default: {
    listAccounts: jest.fn().mockResolvedValue([]),
  },
}));

jest.mock('@assets', () => ({
  PlusIcon: '/plus.svg',
  DeleteIconRed: '/delete.svg',
  infoIcon: '/info.svg',
}));

jest.mock('@lib/formatter', () => ({
  titleCase: (s) => (s ? s.charAt(0).toUpperCase() + s.slice(1) : s),
}));

jest.mock('src/utils/common', () => ({
  ...jest.requireActual('src/utils/common'),
  getAccountCreationSuccessMsg: (name) => `${name} account created successfully`,
  parseHttpResponseBodyMessage: () => 'Error occurred',
  safeJSONParse: (s) => {
    try {
      return JSON.parse(s);
    } catch {
      return null;
    }
  },
  snakeToTitleCase: (s) => s.replace(/_/g, ' '),
  toKebabCase: (s) => (s || '').toLowerCase().replace(/\s+/g, '-'),
}));

jest.mock('@hooks/useTenantBranding', () => ({
  useBrandingConfig: () => ({
    relayUrl: 'https://relay.example.com',
    signingPublicKey: '',
  }),
  // The modal white-labels its help text through this. The mock predates the export,
  // and only started biting once a section the suite renders began calling it.
  getBrandTitle: () => 'Nudgebee',
  getAssistantName: () => 'nubi',
}));

const defaultSchemaResponse = {
  data: {
    data: {
      integrations_get_schema: {
        data: {
          properties: {
            integration_config_name: {
              type: 'string',
              display_name: 'Integration Config Name',
              description: 'Name for this integration configuration',
              required: true,
            },
            api_token: {
              type: 'string',
              display_name: 'API Token',
              description: 'The API token for authentication',
              is_encrypted: true,
            },
          },
          required: ['integration_config_name'],
        },
      },
    },
  },
};

const renderModal = (props = {}) =>
  render(
    <IntegrationDynamicFormModal
      integrationName='datadog'
      openModal={false}
      handleClose={jest.fn()}
      title='Add Datadog Integration'
      integrationData={[]}
      editData={null}
      {...props}
    />
  );

describe('IntegrationDynamicFormModal', () => {
  beforeEach(() => {
    jest.clearAllMocks();
    mockListIntegrationSchema.mockResolvedValue(defaultSchemaResponse);
    mockAddIntegrations.mockResolvedValue({
      data: {
        data: {
          integrations_create_config: { configs: [{ name: 'id', value: 'abc123' }] },
        },
      },
    });
    mockListTicketConfigurations.mockResolvedValue({ data: [] });
    mockCreateTicketIntegration.mockResolvedValue({
      data: { data: { ticket_integration_create_config: { id: 'ticket-1' } } },
    });
  });

  test('renders null (no modal) when openModal=false', () => {
    renderModal({ openModal: false });
    expect(screen.queryByTestId('modal')).not.toBeInTheDocument();
  });

  test('renders modal with title when openModal=true', async () => {
    await act(async () => {
      renderModal({ openModal: true, title: 'Add Datadog Integration' });
    });

    await waitFor(() => {
      expect(screen.getByTestId('modal')).toBeInTheDocument();
    });
    expect(screen.getByText('Add Datadog Integration')).toBeInTheDocument();
  });

  test('renders the form fields after schema loads', async () => {
    await act(async () => {
      renderModal({ openModal: true });
    });

    await waitFor(() => {
      expect(mockListIntegrationSchema).toHaveBeenCalledWith({
        integration_name: 'datadog',
        source: 'user',
      });
    });
  });

  test('cancel button calls handleClose', async () => {
    const handleClose = jest.fn();

    await act(async () => {
      renderModal({ openModal: true, handleClose });
    });

    await waitFor(() => {
      expect(screen.getByTestId('modal')).toBeInTheDocument();
    });

    const cancelBtn = screen.queryByText('Cancel');
    if (cancelBtn) {
      fireEvent.click(cancelBtn);
      await waitFor(() => {
        expect(handleClose).toHaveBeenCalled();
      });
    } else {
      fireEvent.click(screen.getByTestId('modal-close-btn'));
      await waitFor(() => {
        expect(handleClose).toHaveBeenCalled();
      });
    }
  });

  test('submit button is present when modal is open', async () => {
    await act(async () => {
      renderModal({ openModal: true });
    });

    await waitFor(() => {
      expect(screen.getByTestId('modal')).toBeInTheDocument();
    });

    const saveBtn = screen.queryByText('Save') || screen.queryByText('Update');
    expect(saveBtn).toBeTruthy();
  });

  test('shows loading state (loader) while schema is being fetched', async () => {
    let resolveSchema;
    mockListIntegrationSchema.mockReturnValue(
      new Promise((resolve) => {
        resolveSchema = resolve;
      })
    );

    await act(async () => {
      renderModal({ openModal: true });
    });

    await waitFor(() => {
      expect(screen.getByTestId('modal')).toBeInTheDocument();
    });

    expect(screen.getByTestId('modal-loader')).toBeInTheDocument();

    await act(async () => {
      resolveSchema(defaultSchemaResponse);
    });
  });

  test('renders without crashing on API failure during submit', async () => {
    mockListIntegrationSchema.mockResolvedValue(defaultSchemaResponse);
    mockAddIntegrations.mockRejectedValue(new Error('Network error'));

    await act(async () => {
      renderModal({ openModal: true });
    });

    await waitFor(() => {
      expect(screen.getByTestId('modal')).toBeInTheDocument();
    });

    const saveBtn = screen.queryByText('Save');
    if (saveBtn) {
      await act(async () => {
        fireEvent.click(saveBtn);
      });
      expect(screen.getByTestId('modal')).toBeInTheDocument();
    }
  });

  test('renders in edit mode with Update button when editData is provided', async () => {
    const editData = {
      id: 'existing-id',
      name: 'existing-config',
      source: 'user',
      integration_config_values: {
        integration_config_name: 'existing-config',
        api_token: 'secret',
      },
    };

    await act(async () => {
      renderModal({ openModal: true, editData });
    });

    await waitFor(() => {
      expect(screen.getByTestId('modal')).toBeInTheDocument();
    });

    const updateBtn = screen.queryByText('Update');
    expect(updateBtn).toBeTruthy();
  });

  // ----- alert delivery for a directly connected Prometheus -------------------

  const webhookRows = (rows) => ({ data: { data: { integrations_list: { rows } } } });
  const directPrometheusEdit = {
    id: 'prom-1',
    name: 'grafana-cloud',
    source: 'user',
    integrations_cloud_accounts: [{ cloud_account_id: 'acc-1', cloud_account_name: 'acme-prod' }],
    integration_config_values: { integration_config_name: 'grafana-cloud' },
  };

  // Without an agent in the cluster, alerts reach Nudgebee only through the public
  // Alertmanager webhook. The receiver URL is the one thing the operator cannot
  // work out from this form, so the edit view shows it — with the account name
  // pinned as the cluster, the value an agent-delivered alert would carry.
  test('shows the Alertmanager receiver URL for a directly connected Prometheus', async () => {
    mockListIntegrations.mockResolvedValue(
      webhookRows([
        {
          id: 'wh-1',
          name: 'prod-alertmanager',
          type: 'prometheus_alertmanager_webhook',
          integrations_cloud_accounts: JSON.stringify([{ cloud_account_id: 'acc-1', cloud_account_name: 'acme-prod' }]),
          integration_config_values: JSON.stringify([{ name: 'token', value: 'tok-123' }]),
        },
        {
          id: 'wh-2',
          name: 'other-account-webhook',
          type: 'prometheus_alertmanager_webhook',
          integrations_cloud_accounts: JSON.stringify([{ cloud_account_id: 'acc-9', cloud_account_name: 'other' }]),
          integration_config_values: JSON.stringify([{ name: 'token', value: 'tok-999' }]),
        },
      ])
    );

    await act(async () => {
      renderModal({ openModal: true, integrationName: 'prometheus', title: 'Edit Prometheus', editData: directPrometheusEdit });
    });

    await waitFor(() => {
      expect(screen.getByTestId('prometheus-alert-delivery-url')).toBeInTheDocument();
    });
    expect(mockListIntegrations).toHaveBeenCalledWith(expect.objectContaining({ type: 'prometheus_alertmanager_webhook' }));
    expect(screen.getAllByTestId('prometheus-alert-delivery-url')).toHaveLength(1);
    expect(screen.getByTestId('prometheus-alert-delivery-url')).toHaveTextContent(
      '/api/webhooks/prometheus-alertmanager?token=tok-123&cluster=acme-prod'
    );
    const snippet = screen.getByTestId('prometheus-alert-delivery-snippet').textContent;
    expect(snippet).toContain("url: 'http://localhost/api/webhooks/prometheus-alertmanager?cluster=acme-prod'");
    expect(snippet).toContain("credentials: 'tok-123'");
    expect(snippet).not.toContain('token=');
  });

  test('points at creating the webhook integration when none is linked to the account', async () => {
    mockListIntegrations.mockResolvedValue(webhookRows([]));

    await act(async () => {
      renderModal({ openModal: true, integrationName: 'prometheus', title: 'Edit Prometheus', editData: directPrometheusEdit });
    });

    await waitFor(() => {
      expect(screen.getByTestId('prometheus-alert-delivery-missing')).toBeInTheDocument();
    });
    expect(screen.queryByTestId('prometheus-alert-delivery-url')).not.toBeInTheDocument();
  });

  // The agent-created prometheus row has a runner receiving Alertmanager in-cluster;
  // the webhook URL would be wrong advice there.
  test('does not show alert delivery for the agent-created Prometheus row', async () => {
    await act(async () => {
      renderModal({
        openModal: true,
        integrationName: 'prometheus',
        title: 'Edit Prometheus',
        editData: { ...directPrometheusEdit, source: 'agent' },
      });
    });

    await waitFor(() => {
      expect(screen.getByTestId('modal')).toBeInTheDocument();
    });
    expect(screen.queryByTestId('prometheus-alert-delivery')).not.toBeInTheDocument();
    expect(mockListIntegrations).not.toHaveBeenCalled();
  });

  // The one-time "here's your token" screen (handleSubmit's `isNewCreation`
  // branch) only ever fires right after creation — reopening an existing
  // webhook integration later has to surface its URL some other way, or it's
  // gone for good from this form's point of view (the value is still sitting
  // in integration_config_values; nothing else here ever shows it again).
  test('shows the webhook URL again when reopening an existing webhook integration', async () => {
    const editData = {
      id: 'pd-1',
      name: 'My PagerDuty',
      source: 'user',
      integration_config_values: { integration_config_name: 'My PagerDuty', token: 'secret-token' },
    };

    await act(async () => {
      renderModal({ openModal: true, integrationName: 'pagerduty_webhook', title: 'Edit PagerDuty', editData });
    });

    await waitFor(() => {
      expect(screen.getByTestId('existing-webhook-url')).toBeInTheDocument();
    });
    expect(screen.getByTestId('existing-webhook-url')).toHaveTextContent('/api/webhooks/pagerduty?token=secret-token');
    // PagerDuty has no header-auth snippet, and cannot send the token in a header.
    expect(screen.queryByTestId('existing-webhook-template')).not.toBeInTheDocument();
    expect(screen.queryByTestId('existing-webhook-header-auth')).not.toBeInTheDocument();
  });

  // Senders that can set headers get a token-free URL and what to put in the
  // header, in the shape each tool's form takes.
  test.each([
    ['grafana_webhook', 'grafana', 'tok-1', 'Credentials'],
    ['newrelic_webhook', 'newrelic', 'tok-1', 'Bearer Token'],
    ['dynatrace_webhook', 'dynatrace', 'Bearer tok-1', 'Additional HTTP headers'],
    ['elasticsearch_webhook', 'elasticsearch', 'Bearer tok-1', 'HTTP headers'],
    ['openobserve_webhook', 'openobserve', 'Bearer tok-1', 'Headers'],
    ['servicenow_webhook', 'servicenow', 'Bearer tok-1', 'HTTP header'],
    ['datadog_webhook', 'datadog', '{"Authorization":"Bearer tok-1"}', 'Custom Headers'],
    ['workflow_webhook', 'workflow', 'Bearer tok-1', 'Authorization header'],
    ['event_webhook', 'event', 'Bearer tok-1', 'Authorization header'],
  ])('offers header auth when reopening %s', async (integrationName, endpoint, value, field) => {
    const editData = {
      id: 'wh-1',
      name: 'My webhook',
      source: 'user',
      integration_config_values: { integration_config_name: 'My webhook', token: 'tok-1' },
    };

    await act(async () => {
      renderModal({ openModal: true, integrationName, title: 'Edit webhook', editData });
    });

    await waitFor(() => {
      expect(screen.getByTestId('existing-webhook-header-auth')).toBeInTheDocument();
    });
    expect(screen.getByTestId('existing-webhook-header-auth')).toHaveTextContent(field);
    expect(screen.getByTestId('existing-webhook-header-auth-url').textContent).toBe(`http://localhost/api/webhooks/${endpoint}`);
    expect(screen.getByTestId('existing-webhook-header-auth-value').textContent).toBe(value);
    // The token URL stays for existing setups.
    expect(screen.getByTestId('existing-webhook-url')).toHaveTextContent(`/api/webhooks/${endpoint}?token=tok-1`);
  });

  // Reopening is how most users get the setup again, so the edit view must offer
  // the receiver that keeps the token out of the URL Alertmanager logs.
  test('offers the header-auth Alertmanager receiver when reopening an Alertmanager webhook', async () => {
    const editData = {
      id: 'am-1',
      name: 'My Alertmanager',
      source: 'user',
      integration_config_values: { integration_config_name: 'My Alertmanager', token: 'am-token' },
    };

    await act(async () => {
      renderModal({ openModal: true, integrationName: 'prometheus_alertmanager_webhook', title: 'Edit Alertmanager', editData });
    });

    await waitFor(() => {
      expect(screen.getByTestId('existing-webhook-template')).toBeInTheDocument();
    });
    const snippet = screen.getByTestId('existing-webhook-template').textContent;
    expect(snippet).toContain("url: 'http://localhost/api/webhooks/prometheus-alertmanager'");
    expect(snippet).toContain('type: Bearer');
    expect(snippet).toContain("credentials: 'am-token'");
    expect(snippet).toContain("- receiver: 'nudgebee'");
    expect(snippet).not.toContain('token=');
    // The token URL stays for senders and existing receivers that use it.
    expect(screen.getByTestId('existing-webhook-url')).toHaveTextContent('/api/webhooks/prometheus-alertmanager?token=am-token');
  });

  test('does not show a webhook URL box for a brand-new webhook integration', async () => {
    await act(async () => {
      renderModal({ openModal: true, integrationName: 'pagerduty_webhook', title: 'Add PagerDuty', editData: null });
    });

    await waitFor(() => {
      expect(screen.getByTestId('modal')).toBeInTheDocument();
    });
    expect(screen.queryByTestId('existing-webhook-url')).not.toBeInTheDocument();
  });

  test('does not show a webhook URL box for a non-webhook integration being edited', async () => {
    const editData = {
      id: 'dd-1',
      name: 'existing-config',
      source: 'user',
      integration_config_values: { integration_config_name: 'existing-config', api_token: 'secret' },
    };

    await act(async () => {
      renderModal({ openModal: true, editData });
    });

    await waitFor(() => {
      expect(screen.getByTestId('modal')).toBeInTheDocument();
    });
    expect(screen.queryByTestId('existing-webhook-url')).not.toBeInTheDocument();
  });

  // Advanced Settings used to show Per-Account Index but NOT Default Log Filters for
  // Elasticsearch, while every other log integration showed the filter editor. The
  // backend applies a saved default_filters value provider-agnostically in FetchLogs,
  // so an ES filter was enforced but uneditable. Both names the modal treats as the
  // ES log integration are covered.
  test.each(['ES', 'elasticsearch'])('shows Default Log Filters alongside Per-Account Index for %s', async (integrationName) => {
    await act(async () => {
      renderModal({ openModal: true, integrationName, title: 'Add ES Integration' });
    });

    await waitFor(() => {
      expect(screen.getByTestId('modal')).toBeInTheDocument();
    });

    await act(async () => {
      fireEvent.click(screen.getByTestId('advanced-settings-toggle'));
    });

    expect(screen.getByText('Default Log Filters (Optional)')).toBeInTheDocument();
    expect(screen.getByText('Per-Account Index (Optional)')).toBeInTheDocument();
  });

  test('hydrates a saved ES default_filters config into the filter editor', async () => {
    const editData = {
      id: 'es-1',
      name: 'es-config',
      source: 'user',
      integration_config_values: {
        integration_config_name: 'es-config',
        default_filters: JSON.stringify([{ accountId: 'acc-1', filters: [{ key: 'cluster_id', op: '_eq', value: 'nudgebee' }] }]),
      },
    };

    await act(async () => {
      renderModal({ openModal: true, integrationName: 'ES', editData });
    });

    await waitFor(() => {
      expect(screen.getByTestId('modal')).toBeInTheDocument();
    });

    await act(async () => {
      fireEvent.click(screen.getByTestId('advanced-settings-toggle'));
    });

    expect(screen.getByDisplayValue('cluster_id')).toBeInTheDocument();
    expect(screen.getByDisplayValue('nudgebee')).toBeInTheDocument();
  });

  // --- Default Trace Filters (#37403) ---
  // The trace card is a SEPARATE config value from the log one on purpose: datadog,
  // dynatrace, chronosphere and ES are each one integration record serving both logs
  // and traces, so a shared list would apply log filters to trace queries.
  test('shows Default Trace Filters for a trace integration, alongside the log card', async () => {
    await act(async () => {
      renderModal({ openModal: true, integrationName: 'datadog', title: 'Add Datadog Integration' });
    });
    await waitFor(() => expect(screen.getByTestId('modal')).toBeInTheDocument());

    await act(async () => {
      fireEvent.click(screen.getByTestId('advanced-settings-toggle'));
    });

    expect(screen.getByText('Default Log Filters (Optional)')).toBeInTheDocument();
    expect(screen.getByText('Default Trace Filters (Optional)')).toBeInTheDocument();
  });

  // signoz has no trace source in getTraceSource, so offering a trace filter there
  // would save a config nothing ever reads.
  test('hides Default Trace Filters for a log-only integration (signoz)', async () => {
    await act(async () => {
      renderModal({ openModal: true, integrationName: 'signoz', title: 'Add Signoz Integration' });
    });
    await waitFor(() => expect(screen.getByTestId('modal')).toBeInTheDocument());

    await act(async () => {
      fireEvent.click(screen.getByTestId('advanced-settings-toggle'));
    });

    expect(screen.getByText('Default Log Filters (Optional)')).toBeInTheDocument();
    expect(screen.queryByText('Default Trace Filters (Optional)')).not.toBeInTheDocument();
  });

  // otel_clickhouse is trace-only — and is the agent trace provider, NOT the
  // unrelated 'clickhouse' database integration.
  test('shows only Default Trace Filters for otel_clickhouse', async () => {
    await act(async () => {
      renderModal({ openModal: true, integrationName: 'otel_clickhouse', title: 'Add ClickHouse Traces' });
    });
    await waitFor(() => expect(screen.getByTestId('modal')).toBeInTheDocument());

    await act(async () => {
      fireEvent.click(screen.getByTestId('advanced-settings-toggle'));
    });

    expect(screen.getByText('Default Trace Filters (Optional)')).toBeInTheDocument();
    expect(screen.queryByText('Default Log Filters (Optional)')).not.toBeInTheDocument();
  });

  test('hydrates a saved default_trace_filters config into the trace editor', async () => {
    const editData = {
      id: 'dd-1',
      name: 'dd-config',
      source: 'user',
      integration_config_values: {
        integration_config_name: 'dd-config',
        default_trace_filters: JSON.stringify([{ accountId: 'acc-1', filters: [{ key: 'workload_namespace', op: '_eq', value: 'production' }] }]),
      },
    };

    await act(async () => {
      renderModal({ openModal: true, integrationName: 'datadog', editData });
    });
    await waitFor(() => expect(screen.getByTestId('modal')).toBeInTheDocument());

    await act(async () => {
      fireEvent.click(screen.getByTestId('advanced-settings-toggle'));
    });

    expect(screen.getByDisplayValue('workload_namespace')).toBeInTheDocument();
    expect(screen.getByDisplayValue('production')).toBeInTheDocument();
  });

  // The two configs are independent: a record carrying only log filters must not
  // spill them into the trace card, which is what a shared config name would do.
  test('a saved default_filters value does not populate the trace card', async () => {
    const editData = {
      id: 'dd-2',
      name: 'dd-config',
      source: 'user',
      integration_config_values: {
        integration_config_name: 'dd-config',
        default_filters: JSON.stringify([{ accountId: 'acc-1', filters: [{ key: 'cluster_id', op: '_eq', value: 'nudgebee' }] }]),
      },
    };

    await act(async () => {
      renderModal({ openModal: true, integrationName: 'datadog', editData });
    });
    await waitFor(() => expect(screen.getByTestId('modal')).toBeInTheDocument());

    await act(async () => {
      fireEvent.click(screen.getByTestId('advanced-settings-toggle'));
    });

    // The log card holds it...
    expect(screen.getByDisplayValue('cluster_id')).toBeInTheDocument();
    // ...and the trace card is untouched: exactly one blank card, no rows carried over.
    expect(screen.getByTestId('default-trace-filter-card-0')).toBeInTheDocument();
    expect(screen.queryByTestId('default-trace-filter-card-1')).not.toBeInTheDocument();
    expect(screen.queryAllByDisplayValue('cluster_id')).toHaveLength(1);
  });
});

// A schema property flagged `advanced` is rendered by the same picker branch as
// any other autogen field, but inside the collapsed Advanced Settings section;
// an array-typed one collects chips and round-trips as a comma-joined string.
describe('schema-driven advanced fields', () => {
  const confluenceSchema = {
    data: {
      data: {
        integrations_get_schema: {
          data: {
            properties: {
              integration_config_name: { type: 'string', display_name: 'Integration Config Name', description: 'Name', required: true },
              host: { type: 'string', description: 'Confluence base URL' },
              namespace: { type: 'string', description: 'Confluence namespace' },
              page_trees: {
                type: 'array',
                description: 'Index only these pages and everything beneath them.',
                auto_generate_func: 'listConfluencePages',
                depends_on: ['host', 'namespace', 'page_trees'],
                advanced: true,
              },
            },
            required: ['integration_config_name'],
          },
        },
      },
    },
  };

  beforeEach(() => {
    jest.clearAllMocks();
    mockListIntegrationSchema.mockResolvedValue(confluenceSchema);
    mockGetAutogenOptions.mockResolvedValue({ options: [], message: '' });
    mockAddIntegrations.mockResolvedValue({
      data: { data: { integrations_create_config: { configs: [{ name: 'id', value: 'conf-1' }] } } },
    });
  });

  test('renders an advanced array field under the Advanced Settings toggle, with its description kept for the tooltip', async () => {
    await act(async () => {
      renderModal({ openModal: true, integrationName: 'confluence', title: 'Add Confluence Integration' });
    });
    await waitFor(() => {
      expect(screen.getByTestId('modal')).toBeInTheDocument();
    });

    expect(screen.getByLabelText('host')).toBeInTheDocument();
    expect(screen.getByTestId('advanced-settings-toggle')).toBeInTheDocument();
    expect(screen.getByLabelText('page trees')).toBeInTheDocument();
    expect(screen.queryByText('Index only these pages and everything beneath them.')).not.toBeInTheDocument();
  });

  test('hydrates a saved comma-joined value into chips and submits it re-joined', async () => {
    const editData = {
      id: 'conf-1',
      name: 'conf',
      source: 'user',
      integration_config_values: { integration_config_name: 'conf', host: 'https://wiki.example.com', page_trees: '100,200' },
    };
    await act(async () => {
      renderModal({ openModal: true, integrationName: 'confluence', editData });
    });
    await waitFor(() => {
      expect(screen.getByTestId('modal')).toBeInTheDocument();
    });

    const picker = screen.getByLabelText('page trees');
    expect(
      Array.from(picker.selectedOptions)
        .map((o) => o.value)
        .sort()
    ).toEqual(['100', '200']);

    await act(async () => {
      fireEvent.click(screen.getByText('Update'));
    });

    await waitFor(() => {
      expect(mockAddIntegrations).toHaveBeenCalled();
    });
    const payload = mockAddIntegrations.mock.calls[0][0];
    expect(payload.integration_id).toBe('conf-1');
    expect(payload.integration_config_values).toContainEqual({ name: 'page_trees', value: '100,200', is_encrypted: false });
  });

  // The picker returns no suggestions here, which is what an edit form does
  // when its secret was not re-typed. Removal must not depend on the dropdown
  // being able to list the entry, or the only way out is clearing them all.
  test('removes one saved entry without dropping the rest, even with no suggestions loaded', async () => {
    const editData = {
      id: 'conf-1',
      name: 'conf',
      source: 'user',
      integration_config_values: { integration_config_name: 'conf', host: 'https://wiki.example.com', page_trees: '100,200' },
    };
    await act(async () => {
      renderModal({ openModal: true, integrationName: 'confluence', editData });
    });
    await waitFor(() => {
      expect(screen.getByTestId('modal')).toBeInTheDocument();
    });

    expect(screen.getByTestId('page_trees-remove-100')).toBeInTheDocument();
    await act(async () => {
      fireEvent.click(screen.getByTestId('page_trees-remove-100'));
    });

    expect(screen.queryByTestId('page_trees-remove-100')).not.toBeInTheDocument();
    expect(screen.getByTestId('page_trees-remove-200')).toBeInTheDocument();

    await act(async () => {
      fireEvent.click(screen.getByText('Update'));
    });
    await waitFor(() => {
      expect(mockAddIntegrations).toHaveBeenCalled();
    });
    const payload = mockAddIntegrations.mock.calls[0][0];
    expect(payload.integration_config_values).toContainEqual({ name: 'page_trees', value: '200', is_encrypted: false });
  });
});

// A schema property flagged `advanced` is rendered by the same picker branch as
// any other autogen field, but inside the collapsed Advanced Settings section;
// an array-typed one collects chips and round-trips as a comma-joined string.
describe('schema-driven advanced fields', () => {
  const confluenceSchema = {
    data: {
      data: {
        integrations_get_schema: {
          data: {
            properties: {
              integration_config_name: { type: 'string', display_name: 'Integration Config Name', description: 'Name', required: true },
              host: { type: 'string', description: 'Confluence base URL' },
              namespace: { type: 'string', description: 'Confluence namespace' },
              page_trees: {
                type: 'array',
                description: 'Index only these pages and everything beneath them.',
                auto_generate_func: 'listConfluencePages',
                depends_on: ['host', 'namespace', 'page_trees'],
                advanced: true,
              },
            },
            required: ['integration_config_name'],
          },
        },
      },
    },
  };

  beforeEach(() => {
    jest.clearAllMocks();
    mockListIntegrationSchema.mockResolvedValue(confluenceSchema);
    mockGetAutogenOptions.mockResolvedValue({ options: [], message: '' });
    mockAddIntegrations.mockResolvedValue({
      data: { data: { integrations_create_config: { configs: [{ name: 'id', value: 'conf-1' }] } } },
    });
  });

  test('renders an advanced array field under the Advanced Settings toggle, with its description kept for the tooltip', async () => {
    await act(async () => {
      renderModal({ openModal: true, integrationName: 'confluence', title: 'Add Confluence Integration' });
    });
    await waitFor(() => {
      expect(screen.getByTestId('modal')).toBeInTheDocument();
    });

    expect(screen.getByLabelText('host')).toBeInTheDocument();
    expect(screen.getByTestId('advanced-settings-toggle')).toBeInTheDocument();
    expect(screen.getByLabelText('page trees')).toBeInTheDocument();
    expect(screen.queryByText('Index only these pages and everything beneath them.')).not.toBeInTheDocument();
  });

  test('hydrates a saved comma-joined value into chips and submits it re-joined', async () => {
    const editData = {
      id: 'conf-1',
      name: 'conf',
      source: 'user',
      integration_config_values: { integration_config_name: 'conf', host: 'https://wiki.example.com', page_trees: '100,200' },
    };
    await act(async () => {
      renderModal({ openModal: true, integrationName: 'confluence', editData });
    });
    await waitFor(() => {
      expect(screen.getByTestId('modal')).toBeInTheDocument();
    });

    const picker = screen.getByLabelText('page trees');
    expect(
      Array.from(picker.selectedOptions)
        .map((o) => o.value)
        .sort()
    ).toEqual(['100', '200']);

    await act(async () => {
      fireEvent.click(screen.getByText('Update'));
    });

    await waitFor(() => {
      expect(mockAddIntegrations).toHaveBeenCalled();
    });
    const payload = mockAddIntegrations.mock.calls[0][0];
    expect(payload.integration_id).toBe('conf-1');
    expect(payload.integration_config_values).toContainEqual({ name: 'page_trees', value: '100,200', is_encrypted: false });
  });

  // --- Default Trace Filters (#37403) ---
  // The trace card is a SEPARATE config value from the log one on purpose: datadog,
  // dynatrace, chronosphere and ES are each one integration record serving both logs
  // and traces, so a shared list would apply log filters to trace queries.
  test('shows Default Trace Filters for a trace integration, alongside the log card', async () => {
    await act(async () => {
      renderModal({ openModal: true, integrationName: 'datadog', title: 'Add Datadog Integration' });
    });
    await waitFor(() => expect(screen.getByTestId('modal')).toBeInTheDocument());

    await act(async () => {
      // OSS renders the shared Advanced Settings toggle in more than one section;
      // all of them drive the same collapse.
      fireEvent.click(screen.getAllByTestId('advanced-settings-toggle')[0]);
    });

    expect(screen.getByText('Default Log Filters (Optional)')).toBeInTheDocument();
    expect(screen.getByText('Default Trace Filters (Optional)')).toBeInTheDocument();
  });

  // signoz has no trace source in getTraceSource, so offering a trace filter there
  // would save a config nothing ever reads.
  test('hides Default Trace Filters for a log-only integration (signoz)', async () => {
    await act(async () => {
      renderModal({ openModal: true, integrationName: 'signoz', title: 'Add Signoz Integration' });
    });
    await waitFor(() => expect(screen.getByTestId('modal')).toBeInTheDocument());

    await act(async () => {
      // OSS renders the shared Advanced Settings toggle in more than one section;
      // all of them drive the same collapse.
      fireEvent.click(screen.getAllByTestId('advanced-settings-toggle')[0]);
    });

    expect(screen.getByText('Default Log Filters (Optional)')).toBeInTheDocument();
    expect(screen.queryByText('Default Trace Filters (Optional)')).not.toBeInTheDocument();
  });

  // otel_clickhouse is trace-only — and is the agent trace provider, NOT the
  // unrelated 'clickhouse' database integration.
  test('shows only Default Trace Filters for otel_clickhouse', async () => {
    await act(async () => {
      renderModal({ openModal: true, integrationName: 'otel_clickhouse', title: 'Add ClickHouse Traces' });
    });
    await waitFor(() => expect(screen.getByTestId('modal')).toBeInTheDocument());

    await act(async () => {
      // OSS renders the shared Advanced Settings toggle in more than one section;
      // all of them drive the same collapse.
      fireEvent.click(screen.getAllByTestId('advanced-settings-toggle')[0]);
    });

    expect(screen.getByText('Default Trace Filters (Optional)')).toBeInTheDocument();
    expect(screen.queryByText('Default Log Filters (Optional)')).not.toBeInTheDocument();
  });

  test('hydrates a saved default_trace_filters config into the trace editor', async () => {
    const editData = {
      id: 'dd-1',
      name: 'dd-config',
      source: 'user',
      integration_config_values: {
        integration_config_name: 'dd-config',
        default_trace_filters: JSON.stringify([{ accountId: 'acc-1', filters: [{ key: 'workload_namespace', op: '_eq', value: 'production' }] }]),
      },
    };

    await act(async () => {
      renderModal({ openModal: true, integrationName: 'datadog', editData });
    });
    await waitFor(() => expect(screen.getByTestId('modal')).toBeInTheDocument());

    await act(async () => {
      // OSS renders the shared Advanced Settings toggle in more than one section;
      // all of them drive the same collapse.
      fireEvent.click(screen.getAllByTestId('advanced-settings-toggle')[0]);
    });

    expect(screen.getByDisplayValue('workload_namespace')).toBeInTheDocument();
    expect(screen.getByDisplayValue('production')).toBeInTheDocument();
  });

  // The two configs are independent: a record carrying only log filters must not
  // spill them into the trace card, which is what a shared config name would do.
  test('a saved default_filters value does not populate the trace card', async () => {
    const editData = {
      id: 'dd-2',
      name: 'dd-config',
      source: 'user',
      integration_config_values: {
        integration_config_name: 'dd-config',
        default_filters: JSON.stringify([{ accountId: 'acc-1', filters: [{ key: 'cluster_id', op: '_eq', value: 'nudgebee' }] }]),
      },
    };

    await act(async () => {
      renderModal({ openModal: true, integrationName: 'datadog', editData });
    });
    await waitFor(() => expect(screen.getByTestId('modal')).toBeInTheDocument());

    await act(async () => {
      // OSS renders the shared Advanced Settings toggle in more than one section;
      // all of them drive the same collapse.
      fireEvent.click(screen.getAllByTestId('advanced-settings-toggle')[0]);
    });

    // The log card holds it...
    expect(screen.getByDisplayValue('cluster_id')).toBeInTheDocument();
    // ...and the trace card is untouched: exactly one blank card, no rows carried over.
    expect(screen.getByTestId('default-trace-filter-card-0')).toBeInTheDocument();
    expect(screen.queryByTestId('default-trace-filter-card-1')).not.toBeInTheDocument();
    expect(screen.queryAllByDisplayValue('cluster_id')).toHaveLength(1);
  });
});

describe('form layout', () => {
  test('drops a description that only restates the label, keeps one that adds something', () => {
    expect(fieldHelpText('Datadog API Key', 'API Key')).toBeUndefined();
    expect(fieldHelpText('Make Datadog default Trace Provider', 'Default Traces Provider')).toBeUndefined();
    expect(fieldHelpText('Select Accounts', 'Accounts')).toBeUndefined();
    expect(fieldHelpText('Comma-separated labels added to every query', 'Additional Labels')).toBe('Comma-separated labels added to every query');
    expect(fieldHelpText('', 'Site')).toBeUndefined();
  });

  test('keeps a long or guiding description even when it mentions every word of the label', () => {
    const envWarning =
      'Traces REQUIRE one — the search API rejects a request without it. Set it if your collectors tag a real environment, or traces will come back empty.';
    expect(fieldHelpText(envWarning, 'Cubeapm Env')).toBe(envWarning);
    expect(fieldHelpText('Jaeger Query URL, e.g., https://jaeger.example.com:16686', 'Jaeger Query Url')).toBe(
      'Jaeger Query URL, e.g., https://jaeger.example.com:16686'
    );
    expect(fieldHelpText('Token, leave empty when the port is open', 'Token')).toBe('Token, leave empty when the port is open');
    expect(fieldHelpText('Required API key', 'Api Key')).toBe('Required API key');
  });

  test('sorts fields into connection, name and accounts, and default-source sections in schema order', () => {
    const properties = {
      site: { type: 'string' },
      api_key: { type: 'string' },
      integration_config_name: { type: 'string' },
      account_id: { type: 'array' },
      default_log_provider: { type: 'boolean' },
      default_metrics_provider: { type: 'boolean' },
    };
    expect(groupFormFields(Object.keys(properties), properties)).toEqual({
      connection: ['site', 'api_key'],
      identity: ['integration_config_name', 'account_id'],
      defaults: ['default_log_provider', 'default_metrics_provider'],
    });
  });

  test('a default_*_provider key that is not a switch stays a connection field', () => {
    const properties = { default_log_provider: { type: 'string' } };
    expect(groupFormFields(['default_log_provider'], properties).connection).toEqual(['default_log_provider']);
  });

  test('renders each field with one label, in titled sections', async () => {
    mockListIntegrationSchema.mockResolvedValue({
      data: {
        data: {
          integrations_get_schema: {
            data: {
              properties: {
                integration_config_name: { type: 'string', description: 'Name to Datadog Integration', priority: 100 },
                api_key: { type: 'string', display_name: 'API Key', description: 'Datadog API Key', is_encrypted: true, priority: 70 },
                default_log_provider: { type: 'boolean', description: 'Make Datadog default Log Provider', priority: 15 },
              },
              required: ['integration_config_name', 'api_key'],
            },
          },
        },
      },
    });

    await act(async () => {
      renderModal({ openModal: true });
    });

    await waitFor(() => expect(screen.getByTestId('integration-form-section-connection')).toBeInTheDocument());
    expect(screen.getByText('Connection')).toBeInTheDocument();
    expect(screen.getByText('Name and accounts')).toBeInTheDocument();
    expect(screen.getByText('Use as the default source')).toBeInTheDocument();
    expect(screen.getByTestId('integration-form-section-defaults')).toHaveTextContent('default log provider');
    // The restating descriptions are gone; the labels the tests and users rely on remain.
    expect(screen.queryByText('Datadog API Key')).not.toBeInTheDocument();
    expect(screen.queryByText('Make Datadog default Log Provider')).not.toBeInTheDocument();
    expect(screen.getByLabelText('API Key')).toBeInTheDocument();
  });

  test('shows no section titles when the form has a single section', async () => {
    mockListIntegrationSchema.mockResolvedValue({
      data: {
        data: {
          integrations_get_schema: {
            data: { properties: { api_token: { type: 'string', display_name: 'API Token', description: 'The API token for authentication' } } },
          },
        },
      },
    });
    await act(async () => {
      renderModal({ openModal: true });
    });
    await waitFor(() => expect(screen.getByTestId('integration-form-section-connection')).toBeInTheDocument());
    expect(screen.queryByText('Connection')).not.toBeInTheDocument();
  });
});

// #43986: a database connection reached through a forager (connection_mode vm_agent)
// may sit on a cloud account; one reached through the cluster's relay agent may not.
describe('database connection account picker', () => {
  const apiUser = jest.requireMock('@api1/user').default;
  const accounts = [
    { id: 'k8s-1', account_name: 'k8s-dev', cloud_provider: 'K8S' },
    { id: 'gcp-1', account_name: 'gcp-dev', cloud_provider: 'GCP' },
  ];
  const dbSchema = (connectionMode) => ({
    data: {
      data: {
        integrations_get_schema: {
          data: {
            category: 'database',
            properties: {
              integration_config_name: { type: 'string', description: 'Integration name', required: true },
              connection_mode: { type: 'string', description: 'Connection mode', ...connectionMode },
              account_id: { type: 'array', description: 'Select Account', auto_generate_func: 'listAccounts' },
            },
            required: ['integration_config_name'],
          },
        },
      },
    },
  });
  const offeredAccounts = () =>
    Array.from(screen.getByLabelText('account id').options)
      .map((o) => o.value)
      .filter(Boolean);

  beforeEach(() => {
    jest.clearAllMocks();
    apiUser.listAccounts.mockResolvedValue(accounts);
  });
  afterEach(() => {
    apiUser.listAccounts.mockResolvedValue([]);
  });

  const openPostgres = async () => {
    mockListIntegrationSchema.mockResolvedValue(dbSchema({ default: 'k8s', enum: ['k8s', 'vm_agent'] }));
    await act(async () => {
      renderModal({ openModal: true, integrationName: 'postgres', title: 'Add PostgreSQL' });
    });
    await waitFor(() => expect(offeredAccounts()).toEqual(['k8s-1']));
  };

  test('offers cloud accounts only once the connection goes through a forager', async () => {
    await openPostgres();

    fireEvent.change(screen.getByLabelText('connection mode'), { target: { value: 'vm_agent' } });

    await waitFor(() => expect(offeredAccounts()).toEqual(['k8s-1', 'gcp-1']));
  });

  test('drops a picked cloud account when the connection switches back to the cluster agent', async () => {
    await openPostgres();
    fireEvent.change(screen.getByLabelText('connection mode'), { target: { value: 'vm_agent' } });
    await waitFor(() => expect(offeredAccounts()).toContain('gcp-1'));

    const picker = screen.getByLabelText('account id');
    Array.from(picker.options).forEach((o) => {
      o.selected = o.value !== '';
    });
    fireEvent.change(picker);
    fireEvent.change(screen.getByLabelText('connection mode'), { target: { value: 'k8s' } });

    await waitFor(() => expect(offeredAccounts()).toEqual(['k8s-1']));
    expect(Array.from(screen.getByLabelText('account id').selectedOptions).map((o) => o.value)).toEqual(['k8s-1']);
  });

  test('offers cloud accounts to a forager-only database (SQL Server, Oracle) from the start', async () => {
    mockListIntegrationSchema.mockResolvedValue(dbSchema({ default: 'vm_agent', hidden: true, description: undefined }));
    await act(async () => {
      renderModal({ openModal: true, integrationName: 'mssql', title: 'Add SQL Server' });
    });

    await waitFor(() => expect(offeredAccounts()).toEqual(['k8s-1', 'gcp-1']));
  });
});
