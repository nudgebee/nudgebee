import apiUser from '@api1/user';
import { queryGraphQL } from '@lib/HttpService';

jest.mock('@lib/HttpService', () => ({
  queryGraphQL: jest.fn(),
  unwrapGraphQL: jest.requireActual('@lib/HttpService').unwrapGraphQL,
}));
jest.mock('@lib/UserService', () => ({}));
jest.mock('@lib/cache', () => ({ __esModule: true, default: { delWithSuffix: jest.fn() } }));

const edit = { username: 'vanshika', display_name: 'Vanshika K', status: 'suspended', role: '' };

describe('updateUser', () => {
  it("rejects with the backend's own message when the gateway answers 200 + errors", async () => {
    const message = "This person also belongs to another organisation, and their status applies there too, so it can't be changed from here.";
    (queryGraphQL as jest.Mock).mockResolvedValue({ status: 200, data: { data: null, errors: [{ message }] } });

    await expect(apiUser.updateUser(edit)).rejects.toThrow(message);
  });

  it('resolves with the response body so the caller can read users_update_profile', async () => {
    const body = { data: { users_update_profile: { status: 'success' } } };
    (queryGraphQL as jest.Mock).mockResolvedValue({ status: 200, data: body });

    await expect(apiUser.updateUser(edit)).resolves.toEqual(body);
  });
});
