import apiCloudAccount from '@api1/cloud-account';
import { queryGraphQL } from '@lib/HttpService';

jest.mock('@lib/HttpService', () => ({
  queryGraphQL: jest.fn(),
  gqlStringify: jest.requireActual('@lib/HttpService').gqlStringify,
  escapeLikePattern: jest.requireActual('@lib/HttpService').escapeLikePattern,
}));

const mockQuery = queryGraphQL as jest.Mock;

const summaryCall = () => mockQuery.mock.calls.find((c) => c[1] === 'CloudAccS3Summary');

// The S3 Summary "Fired Alarm Count" tile reads `events_aggregate.aggregate.count`,
// but CloudAccS3Summary never selected it — so the `?? 0` fallback in
// s3/Summary.tsx rendered 0 for every account, however many S3 alarms had fired
// (#39706). The same resolver serves Azure Blob and GCP Cloud Storage.
describe('apiCloudAccount.cloudAccountS3Summary fired alarm count', () => {
  beforeEach(() => {
    mockQuery.mockReset();
    mockQuery.mockResolvedValue({
      data: {
        data: {
          s3_count: { rows: [{ count: 4 }] },
          recommendation_aggregate: { rows: [{ count: 36 }] },
          events_aggregate: { rows: [{ event_count: 7 }] },
        },
      },
    });
  });

  it('requests the alarm aggregate scoped to the service and the last 7 days', async () => {
    const res: any = await apiCloudAccount.cloudAccountS3Summary('acc-1', { serviceName: 'AmazonS3', storageType: 'storage' });

    const { eventsWhere } = summaryCall()[2];
    expect(eventsWhere.account_id).toEqual({ _eq: 'acc-1' });
    expect(eventsWhere.subject_namespace).toEqual({ _eq: 'AmazonS3' });
    expect(eventsWhere._and).toHaveLength(2);
    expect(eventsWhere._and[0]).toHaveProperty('starts_at._gte');
    expect(eventsWhere._and[1]).toHaveProperty('starts_at._lte');
    expect(res.events_aggregate.aggregate.count).toBe(7);
  });

  // The tile links to the Events tab, which applies no source filter by default.
  // Narrowing by source here is what makes the two disagree (#38364).
  it('applies no source filter, so the tile matches its Events tab drill-down', async () => {
    await apiCloudAccount.cloudAccountS3Summary('acc-1', { serviceName: 'AmazonS3', storageType: 'storage' });

    expect(summaryCall()[2].eventsWhere).not.toHaveProperty('source');
  });

  it('scopes the aggregate to GCP Cloud Storage on a GCP account', async () => {
    await apiCloudAccount.cloudAccountS3Summary('acc-2', { serviceName: 'Cloud Storage', storageType: 'storage.googleapis.com/Bucket' });

    expect(summaryCall()[2].eventsWhere.subject_namespace).toEqual({ _eq: 'Cloud Storage' });
  });

  it('falls back to 0 when the service reports no alarm rows', async () => {
    mockQuery.mockResolvedValue({
      data: { data: { s3_count: { rows: [] }, recommendation_aggregate: { rows: [] }, events_aggregate: { rows: [] } } },
    });

    const res: any = await apiCloudAccount.cloudAccountS3Summary('acc-1', { serviceName: 'AmazonS3', storageType: 'storage' });

    expect(res.events_aggregate.aggregate.count).toBe(0);
  });
});
