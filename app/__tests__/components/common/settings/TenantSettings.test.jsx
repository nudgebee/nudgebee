import React from 'react';
import { act, render, screen, fireEvent, waitFor } from '@testing-library/react';
import TenantSettings from '@shared/settings/TenantSettings';

jest.mock('@utils/colors');

jest.mock('next-auth/react', () => ({
  useSession: () => ({
    data: {
      user: { email: 'admin@example.com' },
      tenant: { name: 'TestTenant' },
    },
  }),
}));

jest.mock('@lib/UserService', () => ({
  getTenantAttributes: jest.fn().mockResolvedValue([]),
  getFeatures: jest.fn().mockResolvedValue([]),
  upsertTenantAttributes: jest.fn().mockResolvedValue({ data: {} }),
  deleteTenantAttributes: jest.fn().mockResolvedValue({ data: {} }),
  updateTenantFeatureFlag: jest.fn().mockResolvedValue({ data: {} }),
  updateTenantName: jest.fn().mockResolvedValue({ data: {} }),
}));

jest.mock('@lib/auth', () => ({
  fetchFeatureFlagsForTenant: jest.fn().mockResolvedValue([]),
  // Default to the editable persona so the existing assertions (Save button,
  // enabled fields) keep describing a tenant admin. The read-only persona is
  // covered by its own describe block below.
  canEditTenantSettings: jest.fn(() => true),
  canEditSignInSettings: jest.fn(() => true),
  missingPermissionMessage: jest.fn((perm) => `You need the "${perm}" permission. Ask an admin to grant it.`),
}));

jest.mock('@api1/user', () => ({
  __esModule: true,
  default: {
    listUserTenants: jest.fn().mockResolvedValue({ data: [{ name: 'TestTenant' }] }),
    // Read during useState initialisation by CustomTable, which the Features tab renders.
    getUserPreferencesTablePageSize: jest.fn(() => 10),
  },
}));

jest.mock('@hooks/useTenantBranding', () => ({
  useBrandingConfig: () => ({ title: 'Nudgebee', assistantName: 'nubi' }),
  toAssistantLabel: (name) => (name ? name.charAt(0).toUpperCase() + name.slice(1) : name),
  fillBrandTokens: (text) =>
    String(text)
      .replace(/\{Assistant\}/g, 'Nubi')
      .replace(/\{brand\}/g, 'Nudgebee'),
}));

jest.mock('@ui/Toast', () => ({
  toast: { success: jest.fn(), error: jest.fn() },
  snackbar: { success: jest.fn(), error: jest.fn() },
}));

jest.mock('src/utils/common', () => ({
  parseHttpResponseBodyMessage: jest.fn((e) => String(e)),
  safeJSONParse: jest.fn((val) => {
    try {
      return JSON.parse(val);
    } catch {
      return null;
    }
  }),
}));

// Props-driven stub, keyed on idPrefix: the tab renders this component twice
// (logs and traces), so a single fixed data-testid would be ambiguous. It renders
// one input per supplied field — flat, no disclosure, which is the real component's own
// test's job — so the hydrate and save-payload tests can drive the trace mapper without
// mounting the real grid. @shared/settings/labelMapperFields is deliberately NOT mocked,
// so the payload assertions run the real serialiser.
jest.mock('@shared/settings/TenantAccountCommonSettings', () => ({
  __esModule: true,
  default: ({ idPrefix = 'log-label', title, fields = [], advancedFields = [], settings = {}, setSettings, disabled }) => (
    <div data-testid={`common-settings-${idPrefix}`}>
      <span>{title}</span>
      {[...fields, ...advancedFields].map(({ field, label }) => (
        <input
          key={field}
          aria-label={label}
          data-testid={`${idPrefix}-${field}`}
          value={settings[field] || ''}
          disabled={disabled}
          onChange={(e) => {
            const next = e.target.value;
            setSettings((prev) => ({ ...prev, [field]: next }));
          }}
        />
      ))}
    </div>
  ),
}));

jest.mock('@ui/Input', () => ({
  __esModule: true,
  Input: ({ label, value, onChange, disabled, placeholder }) => (
    <div>
      <label htmlFor={`field-${label}`}>{label}</label>
      <input
        id={`field-${label}`}
        data-testid={`field-${label}`}
        value={value || ''}
        onChange={(e) => onChange(e.target.value)}
        disabled={disabled}
        placeholder={placeholder}
      />
    </div>
  ),
}));

jest.mock('@ui/Checkbox', () => ({
  __esModule: true,
  Checkbox: ({ label, checked, onChange, disabled }) => (
    <label>
      <input type='checkbox' checked={checked} onChange={onChange} disabled={disabled} />
      {label}
    </label>
  ),
}));

jest.mock('@ui/Button', () => ({
  __esModule: true,
  Button: ({ children, onClick, disabled }) => (
    <button onClick={onClick} disabled={disabled} data-testid={`btn-${children}`}>
      {children}
    </button>
  ),
}));

jest.mock('@ui/Card', () => ({
  __esModule: true,
  Card: ({ children, header }) => (
    <div>
      {header}
      {children}
    </div>
  ),
}));

jest.mock('@ui/FilterDropdown', () => ({
  __esModule: true,
  default: ({ label }) => <div data-testid={`autocomplete-${label}`}>{label}</div>,
}));

global.fetch = jest.fn().mockResolvedValue({
  ok: true,
  json: jest.fn().mockResolvedValue({}),
});

// TenantSettings is a plain Admin page-tab body now (relocated from an
// avatar-menu modal — see docs/ia-consolidation-plan.md): no open/onClose
// props, no Modal wrapper, no Cancel/Close button to dismiss.
describe('TenantSettings', () => {
  beforeEach(() => {
    jest.clearAllMocks();
  });

  // Tabbed: General / Label Mapping / Features, with Logs / Traces / Webhook
  // alerts nested under Label Mapping. Anything below the General tab has to
  // be navigated to before it exists in the DOM.
  const openTab = async (...tabNames) => {
    await act(async () => {
      render(<TenantSettings />);
    });
    for (const name of tabNames) {
      fireEvent.click(screen.getByRole('tab', { name }));
    }
  };

  it('renders the General tab by default', async () => {
    await act(async () => {
      render(<TenantSettings />);
    });
    expect(screen.getByTestId('field-Tenant Name')).toBeInTheDocument();
  });

  it('renders Tenant Name field', async () => {
    render(<TenantSettings />);
    await waitFor(() => {
      expect(screen.getByTestId('field-Tenant Name')).toBeInTheDocument();
    });
  });

  it('renders the Save button', async () => {
    await act(async () => {
      render(<TenantSettings />);
    });
    expect(screen.getByTestId('btn-Save')).toBeInTheDocument();
  });

  it('renders domain login checkbox', async () => {
    await act(async () => {
      render(<TenantSettings />);
    });
    expect(screen.getByText('Allow self-onboarding via domain login')).toBeInTheDocument();
  });

  it('renders Allowed Domains field (disabled by default)', async () => {
    await act(async () => {
      render(<TenantSettings />);
    });
    expect(screen.getByTestId('field-Allowed Domains')).toBeDisabled();
  });

  it('renders Default Auth Role field (disabled by default)', async () => {
    await act(async () => {
      render(<TenantSettings />);
    });
    expect(screen.getByTestId('field-Default Auth Role')).toBeDisabled();
  });

  it('enables Allowed Domains field after checking the checkbox', async () => {
    await act(async () => {
      render(<TenantSettings />);
    });
    fireEvent.click(screen.getByRole('checkbox'));
    expect(screen.getByTestId('field-Allowed Domains')).not.toBeDisabled();
  });

  it('shows error snackbar when empty allowed domains with checkbox enabled', async () => {
    const { toast } = require('@ui/Toast');
    render(<TenantSettings />);

    await waitFor(() => {
      expect(screen.getByTestId('btn-Save')).not.toBeDisabled();
    });

    fireEvent.click(screen.getByRole('checkbox'));
    fireEvent.click(screen.getByTestId('btn-Save'));

    await waitFor(() => {
      expect(toast.error).toHaveBeenCalledWith('Allowed Domains field cannot be empty when domain login is enabled.');
    });
  });

  describe('Label Mapping tab', () => {
    it('renders the log label mapper on the Logs sub-tab (default)', async () => {
      await openTab('Label Mapping');
      expect(screen.getByTestId('common-settings-log-label')).toBeInTheDocument();
    });

    it('renders webhook autocomplete fields on the Webhook alerts sub-tab', async () => {
      await openTab('Label Mapping', 'Webhook alerts');
      expect(screen.getByTestId('autocomplete-Subject Name Labels')).toBeInTheDocument();
      expect(screen.getByTestId('autocomplete-Namespace Labels')).toBeInTheDocument();
      expect(screen.getByTestId('autocomplete-Severity Labels')).toBeInTheDocument();
    });
  });

  // The log mapper's inputs come from the real LOG_LABEL_FIELDS, which the component mock
  // does not render, so these drive the save through the hydrate path instead. That is the
  // path that matters: the risk in removing the "Default query" box (#37402) was mangling
  // the log_labels JSON, not the input itself.
  describe('log label mapping', () => {
    const { getTenantAttributes, upsertTenantAttributes } = require('@lib/UserService');

    const saveAndParseLogLabels = async () => {
      fireEvent.click(screen.getByTestId('btn-Save'));
      await waitFor(() => expect(upsertTenantAttributes).toHaveBeenCalled());
      const attr = upsertTenantAttributes.mock.calls[0][0].find(({ name }) => name === 'log_labels');
      expect(attr).toBeDefined();
      return JSON.parse(attr.value);
    };

    it('round-trips the three label mappings through hydrate and save', async () => {
      getTenantAttributes.mockResolvedValueOnce([{ name: 'log_labels', value: '{"pod":"pod_name","namespace":"ns_name","app":"app_name"}' }]);
      await openTab('Label Mapping');
      expect(await saveAndParseLogLabels()).toEqual({ pod: 'pod_name', namespace: 'ns_name', app: 'app_name' });
    });

    // A stored blob from before the box was removed still carries the key. Saving must drop
    // it rather than write it back — nothing reads it, and keeping it alive is what made the
    // setting look configured in the first place.
    it('never writes the dead defaultQuery key, even from a stored blob that had one', async () => {
      getTenantAttributes.mockResolvedValueOnce([
        { name: 'log_labels', value: '{"pod":"pod_name","namespace":"ns_name","app":"app_name","defaultQuery":"level=error"}' },
      ]);
      await openTab('Label Mapping');
      const saved = await saveAndParseLogLabels();
      expect(saved).not.toHaveProperty('defaultQuery');
      expect(saved.pod).toBe('pod_name');
    });

    // The Cluster Label box was the card's other write-only field: stored as the
    // tenant_attrs row `log_cluster_label` and never referenced by any backend file, in
    // any commit, since it shipped. Removed with the same reasoning as defaultQuery, and
    // pinned here because a save is the only place its absence is observable.
    it('no longer writes the dead log_cluster_label attribute', async () => {
      getTenantAttributes.mockResolvedValueOnce([{ name: 'log_cluster_label', value: '{cluster_name="k8s-cluster"}' }]);
      await openTab('Label Mapping');
      fireEvent.click(screen.getByTestId('btn-Save'));
      await waitFor(() => expect(upsertTenantAttributes).toHaveBeenCalled());
      const names = upsertTenantAttributes.mock.calls[0][0].map(({ name }) => name);
      expect(names).not.toContain('log_cluster_label');
      expect(names).toContain('log_labels');
    });
  });

  describe('trace label mapping', () => {
    const { getTenantAttributes, upsertTenantAttributes } = require('@lib/UserService');

    const openTraceTab = () => openTab('Label Mapping', 'Traces');

    const savedAttr = (name) => {
      const call = upsertTenantAttributes.mock.calls[0];
      expect(call).toBeDefined();
      return call[0].find((attr) => attr.name === name);
    };

    const saveAndParseTraceLabels = async () => {
      fireEvent.click(screen.getByTestId('btn-Save'));
      await waitFor(() => expect(upsertTenantAttributes).toHaveBeenCalled());
      const attr = savedAttr('trace_labels');
      expect(attr).toBeDefined();
      return JSON.parse(attr.value);
    };

    it('renders the trace mapper on its own sub-tab', async () => {
      await openTraceTab();
      expect(screen.getByTestId('common-settings-trace-label')).toBeInTheDocument();
      expect(screen.getByText('Trace Label Mapper')).toBeInTheDocument();
    });

    it('hydrates the inputs from a stored trace_labels blob', async () => {
      getTenantAttributes.mockResolvedValueOnce([{ name: 'trace_labels', value: '{"service_name":"k8s.service","trace_id":"traceID"}' }]);
      await openTraceTab();
      expect(screen.getByTestId('trace-label-service_name')).toHaveValue('k8s.service');
      expect(screen.getByTestId('trace-label-trace_id')).toHaveValue('traceID');
    });

    it('saves the edited mapping under the trace_labels attribute', async () => {
      await openTraceTab();
      fireEvent.change(screen.getByTestId('trace-label-service_name'), { target: { value: 'k8s.service' } });
      const saved = await saveAndParseTraceLabels();
      expect(saved.service_name).toBe('k8s.service');
      expect(Object.keys(saved)).toHaveLength(11);
    });

    // Pins the unconditional write. Gating it on "has the operator typed anything" would
    // make clearing the last override a silent no-op.
    it('writes an all-empty mapping from an untouched form', async () => {
      await openTraceTab();
      const saved = await saveAndParseTraceLabels();
      expect(Object.values(saved).every((v) => v === '')).toBe(true);
    });

    it('writes an empty string when a configured field is cleared', async () => {
      getTenantAttributes.mockResolvedValueOnce([{ name: 'trace_labels', value: '{"service_name":"k8s.service"}' }]);
      await openTraceTab();
      fireEvent.change(screen.getByTestId('trace-label-service_name'), { target: { value: '' } });
      expect(await saveAndParseTraceLabels()).toHaveProperty('service_name', '');
    });

    // The SQL-era overrides this screen replaces may carry keys the form does not render.
    // They are working mapping entries, so a save must not silently delete them.
    it('preserves a non-canonical key the form never renders', async () => {
      getTenantAttributes.mockResolvedValueOnce([{ name: 'trace_labels', value: '{"service_name":"k8s.service","my_custom_field":"x"}' }]);
      await openTraceTab();
      const saved = await saveAndParseTraceLabels();
      expect(saved.my_custom_field).toBe('x');
      expect(saved.service_name).toBe('k8s.service');
    });

    it('never writes the dead defaultQuery key', async () => {
      await openTraceTab();
      expect(await saveAndParseTraceLabels()).not.toHaveProperty('defaultQuery');
    });
  });

  it('renders the Feature Flags section on the Features tab', async () => {
    await openTab('Features');
    expect(screen.getByText('Feature Flags')).toBeInTheDocument();
  });

  describe('read-only viewer (tenants:Read, no write grant)', () => {
    const { canEditTenantSettings } = require('@lib/auth');

    beforeEach(() => canEditTenantSettings.mockReturnValue(false));
    afterEach(() => canEditTenantSettings.mockReturnValue(true));

    it('drops the Save button', async () => {
      await act(async () => {
        render(<TenantSettings />);
      });
      expect(screen.queryByTestId('btn-Save')).not.toBeInTheDocument();
    });

    it('explains why, naming the grant to ask for', async () => {
      await act(async () => {
        render(<TenantSettings />);
      });
      expect(screen.getByText(/You need the "tenants:Write" permission/)).toBeInTheDocument();
    });

    it('renders the tenant name field read-only', async () => {
      await act(async () => {
        render(<TenantSettings />);
      });
      // The whole form is inert for a viewer, so the backend write gate is never
      // reached from the UI — Tenant Name stands in for every field here.
      const input = screen.getByLabelText(/Tenant Name/i);
      expect(input).toBeDisabled();
    });

    it('renders the trace label inputs read-only', async () => {
      await openTab('Label Mapping', 'Traces');
      expect(screen.getByTestId('trace-label-service_name')).toBeDisabled();
    });
  });

  // #44752: allowed_domains and auth_default_role decide which tenant a new sign-in
  // joins and its role, so the backend refuses them to anyone but a tenant admin.
  describe('self-onboarding (tenant admin only)', () => {
    const { canEditSignInSettings } = require('@lib/auth');
    const { getTenantAttributes, upsertTenantAttributes, deleteTenantAttributes } = require('@lib/UserService');
    const storedSignIn = [
      { name: 'allowed_domains', value: '["example.com"]' },
      { name: 'auth_default_role', value: 'tenant_admin_readonly' },
    ];
    const sentSignInKeys = () =>
      upsertTenantAttributes.mock.calls
        .flatMap(([attrs]) => attrs.map(({ name }) => name))
        .filter((n) => n === 'allowed_domains' || n === 'auth_default_role');

    const renameAndSave = async () => {
      await waitFor(() => expect(screen.getByTestId('field-Tenant Name')).toBeInTheDocument());
      fireEvent.change(screen.getByTestId('field-Tenant Name'), { target: { value: 'Renamed' } });
      fireEvent.click(screen.getByTestId('btn-Save'));
      // The finally block refreshes attributes with force=true once every write is done.
      await waitFor(() => expect(getTenantAttributes).toHaveBeenCalledWith(true));
    };

    describe('for a tenants:Write holder who is not a tenant admin', () => {
      beforeEach(() => canEditSignInSettings.mockReturnValue(false));
      afterEach(() => canEditSignInSettings.mockReturnValue(true));

      it('locks the section and says only a tenant admin can change it', async () => {
        getTenantAttributes.mockResolvedValueOnce(storedSignIn);
        await act(async () => {
          render(<TenantSettings />);
        });
        expect(screen.getByRole('checkbox')).toBeDisabled();
        expect(screen.getByTestId('field-Allowed Domains')).toBeDisabled();
        expect(screen.getByTestId('field-Default Auth Role')).toBeDisabled();
        expect(screen.getByText(/Only a tenant admin can change them/)).toBeInTheDocument();
        expect(screen.getByTestId('field-Tenant Name')).not.toBeDisabled();
      });

      it('saves other settings without sending the sign-in keys', async () => {
        getTenantAttributes.mockResolvedValueOnce(storedSignIn);
        await act(async () => {
          render(<TenantSettings />);
        });
        await renameAndSave();
        expect(upsertTenantAttributes).toHaveBeenCalled();
        expect(sentSignInKeys()).toEqual([]);
        expect(deleteTenantAttributes).not.toHaveBeenCalled();
      });

      it('does not delete the sign-in keys when self-onboarding is off', async () => {
        await act(async () => {
          render(<TenantSettings />);
        });
        await renameAndSave();
        expect(deleteTenantAttributes).not.toHaveBeenCalled();
      });
    });

    describe('for a tenant admin', () => {
      it('leaves unchanged sign-in settings alone', async () => {
        getTenantAttributes.mockResolvedValueOnce(storedSignIn);
        await act(async () => {
          render(<TenantSettings />);
        });
        expect(screen.queryByText(/Only a tenant admin can change them/)).not.toBeInTheDocument();
        await renameAndSave();
        expect(sentSignInKeys()).toEqual([]);
        expect(deleteTenantAttributes).not.toHaveBeenCalled();
      });

      it('writes them when changed', async () => {
        await act(async () => {
          render(<TenantSettings />);
        });
        await waitFor(() => expect(screen.getByTestId('btn-Save')).toBeInTheDocument());
        fireEvent.click(screen.getByRole('checkbox'));
        fireEvent.change(screen.getByTestId('field-Allowed Domains'), { target: { value: 'example.com' } });
        fireEvent.click(screen.getByTestId('btn-Save'));
        await waitFor(() => expect(sentSignInKeys()).toEqual(['allowed_domains', 'auth_default_role']));
        const domains = upsertTenantAttributes.mock.calls.flatMap(([attrs]) => attrs).find(({ name }) => name === 'allowed_domains');
        expect(JSON.parse(domains.value)).toEqual(['example.com']);
      });

      it('deletes them when self-onboarding is switched off', async () => {
        getTenantAttributes.mockResolvedValueOnce(storedSignIn);
        await act(async () => {
          render(<TenantSettings />);
        });
        await waitFor(() => expect(screen.getByRole('checkbox')).toBeChecked());
        fireEvent.click(screen.getByRole('checkbox'));
        fireEvent.click(screen.getByTestId('btn-Save'));
        await waitFor(() => expect(deleteTenantAttributes).toHaveBeenCalledWith(['allowed_domains', 'auth_default_role']));
      });
    });
  });
});
