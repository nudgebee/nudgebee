import { act, render, screen } from '@testing-library/react';
import LogQueryBuilderAutocomplete from '../LogQueryBuilderAutocomplete';

jest.mock('@api1/kubernetes1', () => ({ __esModule: true, default: { knowledgeGraphFilterOptionLabelValues: jest.fn() } }));
jest.mock('@api1/observability', () => ({ __esModule: true, default: { fetchLogLabels: jest.fn(), fetchLogLabelValues: jest.fn() } }));
jest.mock('@ui/Toast', () => {
  const api = { success: jest.fn(), error: jest.fn(), warning: jest.fn() };
  return { toast: api, snackbar: api };
});

// Labels already loaded when the builder mounts — as after the KG filters remount it (#42911).
const LABELS = [{ label: 'region' }, { label: 'app' }];

it.each(['knowledge_graph', 'service_map'])('%s: focusing offers labels that were passed at mount', (logProvider) => {
  render(
    <LogQueryBuilderAutocomplete
      logProvider={logProvider}
      accountId=''
      queryItems={[]}
      onQueryItemsChange={() => {}}
      getLabelsFromProps={LABELS}
      allowMultipleQueries={false}
      height='auto'
      width='100%'
    />
  );
  act(() => screen.getByRole('textbox').focus());
  expect(screen.getByText('region')).toBeInTheDocument();
});
