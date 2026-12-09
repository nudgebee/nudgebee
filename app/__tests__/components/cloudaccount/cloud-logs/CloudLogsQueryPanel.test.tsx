import React from 'react';
import { render, screen, waitFor, fireEvent } from '@testing-library/react';
import '@testing-library/jest-dom';

jest.mock('@api1/cloud-account', () => ({
  __esModule: true,
  default: {
    getCloudResource: jest.fn().mockResolvedValue({ data: { data: { cloud_resourses: [] } } }),
  },
}));

jest.mock('@ui/FilterDropdown', () => ({
  __esModule: true,
  default: () => null,
}));

jest.mock('@ui/Input', () => ({
  __esModule: true,
  Input: ({ value, onChange }: any) => <textarea data-testid='query-textarea' value={value} onChange={(e) => onChange(e.target.value)} />,
}));

import { useCloudLogsQueryPanel } from '@components/cloudaccount/cloud-logs/CloudLogsQueryPanel';

function Harness({ provider }: { provider: 'AWS' | 'Azure' | 'GCP' }) {
  const { textarea } = useCloudLogsQueryPanel({ provider, accountId: 'acc-1', onChange: () => {} });
  return <>{textarea}</>;
}

function HarnessWithToggle() {
  const [provider, setProvider] = React.useState<'AWS' | 'GCP'>('AWS');
  const { textarea } = useCloudLogsQueryPanel({ provider, accountId: 'acc-1', onChange: () => {} });
  return (
    <>
      <button data-testid='flip-to-gcp' onClick={() => setProvider('GCP')}>
        flip
      </button>
      {textarea}
    </>
  );
}

// Regression for #40335: on a cold deep-link load, CloudAccountDetails renders
// this hook with provider='AWS' (its fallback for an unresolved selectedCluster)
// before selectedCluster.cloud_provider arrives. The query box must not keep
// showing the AWS default once the real provider shows up.
describe('useCloudLogsQueryPanel - provider resolving after mount', () => {
  it('reseeds the default query when provider changes from the AWS fallback to GCP', async () => {
    const { rerender } = render(<Harness provider='AWS' />);
    await waitFor(() => expect(screen.getByTestId('query-textarea')).toHaveValue('fields @timestamp, @message | sort @timestamp desc'));

    rerender(<Harness provider='GCP' />);

    await waitFor(() => expect(screen.getByTestId('query-textarea')).toHaveValue(''));
  });

  it('does not clobber a query the user already typed before provider resolves', async () => {
    render(<HarnessWithToggle />);
    const box = await screen.findByTestId('query-textarea');
    fireEvent.change(box, { target: { value: 'my custom query' } });
    expect(box).toHaveValue('my custom query');

    fireEvent.click(screen.getByTestId('flip-to-gcp'));

    await waitFor(() => expect(screen.getByTestId('query-textarea')).toHaveValue('my custom query'));
  });
});
