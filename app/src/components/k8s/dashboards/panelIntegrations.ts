/**
 * Which of an account's integrations a redis / rabbitmq / postgresql panel runs
 * against.
 *
 * An account can hold several integrations of one type — a hand-added
 * Kubernetes-secret connection beside the databases its VM agent registered,
 * say. Unpinned, the server picks one (Kubernetes secret first, then hand-added,
 * then agent-registered, oldest first); this module lets the editor name that
 * choice and pin another. A pin only means something on a panel scoped to one
 * account — an integration is linked to specific accounts — so the backend
 * refuses it anywhere else, and the editor offers it nowhere else.
 */
import { useEffect, useState } from 'react';
import apiDashboards, { isIntegrationDatasource, type PanelDatasource, type PanelIntegrationOption } from '@api1/dashboards';
import type { PanelScope } from './panelAccounts';

/** The one account a panel's integration can be pinned for, or '' when it cannot be pinned. */
export function pinnableAccount(scope: PanelScope, datasource: PanelDatasource | undefined): string {
  if (!datasource || !isIntegrationDatasource(datasource)) return '';
  if (scope.account_type) return '';
  const ids = (scope.account_ids || []).filter(Boolean);
  return ids.length === 1 ? ids[0] : '';
}

/** How an integration is named in the picker: its name, and how it is reached. */
export function integrationLabel(option: PanelIntegrationOption): string {
  return `${option.name} · ${option.connection_mode === 'vm_agent' ? 'VM agent' : 'Kubernetes secret'}`;
}

/** The picker's placeholder, which is what an unpinned panel runs against. */
export function automaticLabel(options: PanelIntegrationOption[]): string {
  const auto = options.find((o) => o.automatic);
  return auto ? `Automatic — ${integrationLabel(auto)}` : 'Automatic';
}

export interface PanelIntegrationsState {
  loading: boolean;
  integrations: PanelIntegrationOption[];
}

/**
 * Lists the integrations for one account and datasource. Guarded against a
 * superseded account's answer landing after the current one's, as the provider
 * row is.
 */
export function usePanelIntegrations(accountId: string, datasource: PanelDatasource | undefined): PanelIntegrationsState {
  const [state, setState] = useState<PanelIntegrationsState>({ loading: false, integrations: [] });
  useEffect(() => {
    if (!accountId || !datasource) {
      setState({ loading: false, integrations: [] });
      return;
    }
    let cancelled = false;
    setState({ loading: true, integrations: [] });
    apiDashboards
      .listPanelIntegrations({ account_id: accountId, datasource })
      .then((res) => {
        if (cancelled) return;
        setState({ loading: false, integrations: res.errors ? [] : res.data || [] });
      })
      .catch(() => {
        if (!cancelled) setState({ loading: false, integrations: [] });
      });
    return () => {
      cancelled = true;
    };
  }, [accountId, datasource]);
  return state;
}
