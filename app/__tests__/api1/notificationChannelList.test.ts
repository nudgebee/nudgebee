import apiAccount from '@api1/account';
import apiAutoPlaybook from '@api1/autoPlaybook';
import { queryGraphQL } from '@lib/HttpService';
import { snackbar } from '@shared/snackbarService';

jest.mock('@lib/HttpService', () => ({ queryGraphQL: jest.fn(), gqlStringify: jest.fn() }));
jest.mock('@shared/snackbarService', () => ({ snackbar: { error: jest.fn(), warning: jest.fn() } }));

const mockQuery = queryGraphQL as jest.Mock;
const list = (body: unknown) => ({ data: { data: { notifications_list_channels: body } } });

describe('getNotificationChannelList', () => {
  let now = 0;

  beforeEach(() => {
    jest.clearAllMocks();
    // Past the previous test's suppression window.
    now += 60_000;
    jest.spyOn(Date, 'now').mockReturnValue(now);
  });

  it('stays quiet on a normal list, and on an empty one', async () => {
    mockQuery.mockResolvedValueOnce(list({ data: [{ id: 'C1', name: 'ops' }] }));
    const res: any = await apiAccount.getNotificationChannelList('slack');
    expect(res.data.data).toEqual([{ id: 'C1', name: 'ops' }]);

    mockQuery.mockResolvedValueOnce(list({ data: [], hint: 'not_connected' }));
    await apiAccount.getNotificationChannelList('slack');

    expect(snackbar.error).not.toHaveBeenCalled();
    expect(snackbar.warning).not.toHaveBeenCalled();
  });

  it('shows the message the server sent for a failed list', async () => {
    mockQuery.mockResolvedValueOnce(list({ error: { code: 'reconnect_required', message: 'Reconnect Slack in Integrations.' } }));

    const res: any = await apiAccount.getNotificationChannelList('slack');

    expect(snackbar.error).toHaveBeenCalledWith('Reconnect Slack in Integrations.');
    expect(res.data.data).toBeUndefined();
  });

  it('falls back to a generic message when the error is a bare string', async () => {
    mockQuery.mockResolvedValueOnce(list({ data: [], error: 'Missing Access' }));

    await apiAccount.getNotificationChannelList('discord');

    expect(snackbar.error).toHaveBeenCalledWith('Unable to list channels. Try again in a minute.');
  });

  it('reports a gateway failure', async () => {
    mockQuery.mockResolvedValueOnce({ data: { data: { notifications_list_channels: null }, errors: [{ message: 'upstream 500' }] } });

    await apiAccount.getNotificationChannelList('slack');

    expect(snackbar.error).toHaveBeenCalledTimes(1);
  });

  it('leaves an access-denied result to the access-denied toast', async () => {
    mockQuery.mockResolvedValueOnce({ data: { data: null, errors: [{ extensions: { code: 'FORBIDDEN' } }] } });

    await apiAccount.getNotificationChannelList('slack');

    expect(snackbar.error).not.toHaveBeenCalled();
  });

  it('reports a request that rejects, and still resolves', async () => {
    const failure = new Error('network');
    mockQuery.mockRejectedValueOnce(failure);

    await expect(apiAccount.getNotificationChannelList('slack')).resolves.toBe(failure);

    expect(snackbar.error).toHaveBeenCalledTimes(1);
  });

  it('warns that a rate limited list is partial, and keeps its channels', async () => {
    mockQuery.mockResolvedValueOnce(list({ data: [{ id: 'C1', name: 'ops' }], hint: 'partial' }));

    const res: any = await apiAccount.getNotificationChannelList('slack');

    expect(snackbar.warning).toHaveBeenCalledTimes(1);
    expect(res.data.data).toHaveLength(1);
  });

  it.each(['listSlackChannels', 'listMSTeamsChannels'] as const)('reports a failed list through %s too', async (method) => {
    mockQuery.mockResolvedValueOnce(list({ error: { message: 'Reconnect Slack in Integrations.' } }));

    const res: any = await apiAutoPlaybook[method]('slack');

    expect(snackbar.error).toHaveBeenCalledWith('Reconnect Slack in Integrations.');
    expect(res?.data).toBeUndefined();
  });

  it('keeps the shape autoPlaybook callers read', async () => {
    mockQuery.mockResolvedValueOnce(list({ data: [{ id: 'C1', name: 'ops' }] }));

    const res: any = await apiAutoPlaybook.listSlackChannels('slack');

    expect(res.data).toEqual([{ id: 'C1', name: 'ops' }]);
  });

  it('shows one toast when a page lists several platforms at once', async () => {
    mockQuery.mockResolvedValue(list({ error: { message: 'Unable to list channels' } }));

    await Promise.all(['slack', 'ms_teams', 'google_chat'].map((p) => apiAccount.getNotificationChannelList(p)));

    expect(snackbar.error).toHaveBeenCalledTimes(1);
  });
});
