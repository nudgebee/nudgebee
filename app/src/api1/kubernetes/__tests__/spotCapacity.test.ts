import { queryGraphQL } from '@lib/HttpService';
import { getSpotCapacity } from '../spotCapacity';

jest.mock('@lib/HttpService', () => ({
  queryGraphQL: jest.fn(),
  gqlStringify: (o: unknown) => JSON.stringify(o),
}));

const query = queryGraphQL as jest.Mock;
const ok = (count: number) => ({ data: { data: { k8s_nodes: { rows: [] }, k8s_nodes_aggregate: { rows: [{ count }] } } } });

it('shares one read per account, and a late failed read does not evict a newer one', async () => {
  const now = jest.spyOn(Date, 'now').mockReturnValue(0);
  let failFirst: (v: unknown) => void = () => undefined;
  query.mockReturnValueOnce(new Promise((resolve) => (failFirst = resolve)));
  const first = getSpotCapacity('acct-race');
  expect(getSpotCapacity('acct-race')).toBe(first);

  // The first read outlives the cache window, so a newer read replaces it.
  now.mockReturnValue(10 * 60 * 1000);
  query.mockResolvedValueOnce(ok(3));
  const second = getSpotCapacity('acct-race');
  expect(await second).toMatchObject({ spotNodes: 3 });

  failFirst({ data: { errors: [{ message: 'boom' }] } });
  expect(await first).toBeNull();
  expect(getSpotCapacity('acct-race')).toBe(second);
  expect(query).toHaveBeenCalledTimes(2);
  now.mockRestore();
});

it('never queries for the demo account or an empty id', async () => {
  query.mockClear();
  expect(await getSpotCapacity('demo')).toBeNull();
  expect(await getSpotCapacity('')).toBeNull();
  expect(query).not.toHaveBeenCalled();
});
