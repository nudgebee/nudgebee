import React from 'react';
import { render, screen, fireEvent } from '@testing-library/react';
import { CredentialAccountsCell, CredentialActions } from '../ProvidersTable';

const cred = (links) => ({ id: 'c1', name: 'my-cred', integration_config_values: [], integrations_cloud_accounts: links });

describe('CredentialAccountsCell', () => {
  it('reads "All accounts" for a credential with no links, judged by raw links not names', () => {
    render(<CredentialAccountsCell credential={cred([])} />);
    expect(screen.getByText('All accounts')).toBeInTheDocument();
    // A named entry without an account id is not a link.
    render(<CredentialAccountsCell credential={cred([{ cloud_account_name: 'ghost' }])} />);
    expect(screen.getAllByText('All accounts')).toHaveLength(2);
  });

  it('lists the linked accounts and marks the ones this credential is the default for', () => {
    render(
      <CredentialAccountsCell
        credential={cred([
          { cloud_account_id: 'a', cloud_account_name: 'dev', default_llm_provider: true },
          { cloud_account_id: 'b', cloud_account_name: 'prod' },
        ])}
      />
    );
    expect(screen.getByText('dev')).toBeInTheDocument();
    expect(screen.getByText('prod')).toBeInTheDocument();
    expect(screen.queryByText('All accounts')).not.toBeInTheDocument();
    expect(screen.getByLabelText('Default for this account')).toHaveTextContent('dev');
  });
});

describe('CredentialActions — Accounts affordance', () => {
  it('opens the accounts form for the credential when onAccounts is provided', () => {
    const onAccounts = jest.fn();
    render(<CredentialActions credential={cred([])} onEdit={() => {}} onDelete={() => {}} onAccounts={onAccounts} />);
    fireEvent.click(screen.getByRole('button', { name: /accounts for my-cred/i }));
    expect(onAccounts).toHaveBeenCalledWith(cred([]));
  });
});
