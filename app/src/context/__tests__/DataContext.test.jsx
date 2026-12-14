import React, { useEffect } from 'react';
import { render, screen, waitFor } from '@testing-library/react';
import apiAccount from '@api1/account';
import { DataProvider, useData } from '@context/DataContext';

jest.mock('@api1/account', () => ({ __esModule: true, default: { listProviderCapabilities: jest.fn() } }));

const capabilitiesOf = (entries) => ({ data: { data: { observability_list_provider_capabilities: entries } } });

// Reads capabilities the way the Log Groups, service map and trace tabs do.
const CapabilityReader = ({ accountId }) => {
  const { providerCapabilities, ensureProviderCapabilities } = useData();
  useEffect(() => {
    ensureProviderCapabilities(accountId);
  }, [accountId, ensureProviderCapabilities]);
  return <div data-testid='providers'>{providerCapabilities.map((e) => e.provider_type).join(',')}</div>;
};

describe('DataContext ensureProviderCapabilities', () => {
  beforeEach(() => {
    apiAccount.listProviderCapabilities.mockReset();
  });

  it('loads the capabilities for the account a tab asks for', async () => {
    apiAccount.listProviderCapabilities.mockResolvedValue(capabilitiesOf([{ provider_type: 'logs' }, { provider_type: 'traces' }]));

    render(
      <DataProvider>
        <CapabilityReader accountId='acc-1' />
      </DataProvider>
    );

    await waitFor(() => expect(screen.getByTestId('providers').textContent).toBe('logs,traces'));
    expect(apiAccount.listProviderCapabilities).toHaveBeenCalledWith({ account_id: 'acc-1' });
  });

  it('fetches once per account when several tabs ask for it', async () => {
    apiAccount.listProviderCapabilities.mockResolvedValue(capabilitiesOf([{ provider_type: 'logs' }]));

    render(
      <DataProvider>
        <CapabilityReader accountId='acc-1' />
        <CapabilityReader accountId='acc-1' />
      </DataProvider>
    );

    await waitFor(() => expect(screen.getAllByTestId('providers')[0].textContent).toBe('logs'));
    expect(apiAccount.listProviderCapabilities).toHaveBeenCalledTimes(1);
  });
});
