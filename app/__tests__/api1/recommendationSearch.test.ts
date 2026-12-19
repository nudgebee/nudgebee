import apiRecommendations from '@api1/recommendation';
import { queryGraphQL } from '@lib/HttpService';

jest.mock('@lib/HttpService', () => ({
  queryGraphQL: jest.fn(),
  splitAndParallelQuery: jest.fn(),
  gqlStringify: jest.requireActual('@lib/HttpService').gqlStringify,
  escapeLikePattern: jest.requireActual('@lib/HttpService').escapeLikePattern,
}));

const mockQuery = queryGraphQL as jest.Mock;

const sentQuery = () => mockQuery.mock.calls.at(-1)[0] as string;

// The recommendations search box sends `search`, which the api-server turns into
// two indexed lookups (account_object_id, active resource name). The old
// `_or` on resource_name forced it to join every recommendation before
// filtering, and pushed the count query onto its slow windowed path (#43351).
describe('apiRecommendations search', () => {
  beforeEach(() => {
    mockQuery.mockReset();
    mockQuery.mockResolvedValue({ data: { data: { recommendation: { rows: [] }, recommendation_aggregate: { rows: [] } } } });
  });

  it('list sends search, not the resource_name OR', async () => {
    await apiRecommendations.getK8sRecommendation({ accountId: 'acc-1', search: ' pod ' } as any);

    expect(sentQuery()).toContain('search:{_ilike:"%pod%"}');
    expect(sentQuery()).not.toContain('resource_name:{_ilike');
  });

  it('matches a typed % or _ literally', async () => {
    await apiRecommendations.getK8sRecommendation({ accountId: 'acc-1', search: '50%_off' } as any);

    expect(sentQuery()).toContain(String.raw`"%50\\%\\_off%"`);
  });

  it('safety chips send the same search as the list', async () => {
    mockQuery.mockResolvedValue({ data: { data: { recommendation_aggregate: { rows: [] } } } });
    await apiRecommendations.getK8sRecommendationSafetyGroups({ accountId: 'acc-1', search: 'pod' } as any);

    expect(sentQuery()).toContain('search:{_ilike:"%pod%"}');
    expect(sentQuery()).not.toContain('resource_name:{_ilike');
  });

  it('sends no search when the box holds only spaces', async () => {
    await apiRecommendations.getK8sRecommendation({ accountId: 'acc-1', search: '   ' } as any);

    expect(sentQuery()).not.toContain('search:');
  });
});
