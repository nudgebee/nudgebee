import apiResources from '@api1/resources';
import { queryGraphQL } from '@lib/HttpService';

jest.mock('@lib/HttpService', () => ({
  ...jest.requireActual('@lib/HttpService'),
  queryGraphQL: jest.fn(),
}));

const mockQuery = queryGraphQL as jest.Mock;
const sentQuery = (): string => mockQuery.mock.calls[0][0];

// The Services tab used to read its Recommendations and Estimated Savings from
// resource_groupings_v2, which re-approximates recommendation_groupings_v2 and
// disagreed with every other screen showing the same service (#39707): EC2 read
// 168 / $78.56 on the tab against 177 / $147.70 on EC2 -> Summary. These pin the
// three properties of the replacement query that make the two agree.
describe('apiResources.getServiceRecommendationGroupings query shape', () => {
  beforeEach(() => {
    mockQuery.mockReset();
    mockQuery.mockResolvedValue({ data: { data: { service_recommendations: { rows: [] } } } });
  });

  it('reads recommendation_groupings_v2 grouped by the service the Summary groups by', async () => {
    await apiResources.getServiceRecommendationGroupings('acc-1');

    expect(sentQuery()).toContain('recommendation_groupings_v2');
    expect(sentQuery()).toContain('group_by: ["resource_cloud_service"]');
    expect(sentQuery()).not.toContain('resource_groupings_v2');
    expect(sentQuery()).not.toContain('__WHERE__');
  });

  it('counts Assigned recommendations, not Open alone', async () => {
    await apiResources.getServiceRecommendationGroupings('acc-1');

    expect(sentQuery()).toContain('status:{_in:["Open","Assigned"]}');
    expect(sentQuery()).toContain('account_id:{_eq:"acc-1"}');
  });

  it('does not period-scope recommendations', async () => {
    await apiResources.getServiceRecommendationGroupings('acc-1');

    expect(sentQuery()).not.toContain('spend_date');
    expect(sentQuery()).not.toContain('resource_status');
  });

  it('narrows by region only when one is selected', async () => {
    await apiResources.getServiceRecommendationGroupings('acc-1', 'us-east-1');
    expect(sentQuery()).toContain('resource_region:{_eq:"us-east-1"}');

    mockQuery.mockClear();
    await apiResources.getServiceRecommendationGroupings('acc-1', null);
    expect(sentQuery()).not.toContain('resource_region');
  });

  it('issues no query for the demo account', async () => {
    const totals = await apiResources.getServiceRecommendationGroupings('demo');

    expect(mockQuery).not.toHaveBeenCalled();
    expect(totals).toEqual({});
  });
});

// The tab merges these totals into its rows by service name, so a row that loses
// its key silently shows '-' instead of a number — the failure mode the old
// INNER JOIN produced in SQL. Keep the mapping honest about nulls.
describe('apiResources.getServiceRecommendationGroupings row mapping', () => {
  beforeEach(() => {
    mockQuery.mockReset();
  });

  it('keys totals by service name', async () => {
    mockQuery.mockResolvedValue({
      data: {
        data: {
          service_recommendations: {
            rows: [
              { resource_cloud_service: 'AmazonEC2', count: 177, sum_estimated_savings: 147.7 },
              { resource_cloud_service: 'AmazonRDS', count: 27, sum_estimated_savings: 9.47 },
            ],
          },
        },
      },
    });

    const totals = await apiResources.getServiceRecommendationGroupings('acc-1');

    expect(totals).toEqual({
      AmazonEC2: { count: 177, savings: 147.7 },
      AmazonRDS: { count: 27, savings: 9.47 },
    });
  });

  it('reads a missing count or savings as zero, not undefined', async () => {
    mockQuery.mockResolvedValue({
      data: { data: { service_recommendations: { rows: [{ resource_cloud_service: 'AWSLambda', count: 3 }] } } },
    });

    const totals = await apiResources.getServiceRecommendationGroupings('acc-1');

    expect(totals).toEqual({ AWSLambda: { count: 3, savings: 0 } });
  });

  // resource_cloud_service is COALESCE(cloud_resourses.service_name,
  // recommendation->>'service_name'); both can be null. Such a row belongs to no
  // service row on the tab, so it must not land under an "undefined" key.
  it('drops rows that name no service', async () => {
    mockQuery.mockResolvedValue({
      data: {
        data: {
          service_recommendations: {
            rows: [
              { resource_cloud_service: null, count: 12, sum_estimated_savings: 40 },
              { resource_cloud_service: 'AmazonS3', count: 4, sum_estimated_savings: 1.5 },
            ],
          },
        },
      },
    });

    const totals = await apiResources.getServiceRecommendationGroupings('acc-1');

    expect(Object.keys(totals)).toEqual(['AmazonS3']);
  });

  it('returns an empty map when the view has no rows', async () => {
    mockQuery.mockResolvedValue({ data: { data: {} } });

    await expect(apiResources.getServiceRecommendationGroupings('acc-1')).resolves.toEqual({});
  });
});
