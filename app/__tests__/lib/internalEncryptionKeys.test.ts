/**
 * @jest-environment node
 */
// NUDGEBEE_ENCRYPTION_KEY rotation: decrypt() also tries
// NUDGEBEE_ENCRYPTION_KEY_PREVIOUS, encrypt() uses only the primary key, and a
// malformed PREVIOUS stops the module (and so the server) from loading.
//
// jose is ESM, which Jest's Babel transform doesn't handle, and the session
// helpers aren't under test here, so their dependencies are stubbed.
jest.mock('jose', () => ({}));
jest.mock('bcrypt', () => ({}));
jest.mock('@lib/rolePriority', () => ({ pickDefaultRole: jest.fn() }));
jest.mock('@lib/sessionRevocation', () => ({ isSessionRevoked: jest.fn() }));
jest.mock('@lib/authSecret', () => ({ resolveNextAuthSecret: () => 'test-secret' }));

// Golden vectors shared by every NUDGEBEE_ENCRYPTION_KEY helper's tests.
const KEY_A = '11'.repeat(32);
const KEY_B = '22'.repeat(32);
const CT_A = 'a1a1a1a1a1a1a1a1a1a1a1a16fa5f4e19c470579a69deba0456236d652def77a138a07a7984c87f615231ed0c7554f';
const CT_B = 'b2b2b2b2b2b2b2b2b2b2b2b2da4708344b05defb161487a18eb4015de6db6fc25f5092f6268385f283c0c8e665fcdd';

type Internal = typeof import('@lib/internal');

function loadInternal(key: string, previous?: string): Internal {
  process.env.NUDGEBEE_ENCRYPTION_KEY = key;
  if (previous === undefined) delete process.env.NUDGEBEE_ENCRYPTION_KEY_PREVIOUS;
  else process.env.NUDGEBEE_ENCRYPTION_KEY_PREVIOUS = previous;
  let mod: Internal | undefined;
  jest.isolateModules(() => {
    mod = require('@lib/internal');
  });
  return mod as Internal;
}

describe('internal encryption key rotation', () => {
  const env = { ...process.env };
  let info: jest.SpyInstance;

  beforeEach(() => {
    info = jest.spyOn(console, 'info').mockImplementation(() => {});
    jest.spyOn(console, 'error').mockImplementation(() => {});
  });
  afterEach(() => {
    process.env = { ...env };
    jest.restoreAllMocks();
  });

  it('decrypts ciphertext under either key when KEY=B and PREVIOUS=A', async () => {
    const { decrypt } = loadInternal(KEY_B, KEY_A);
    await expect(decrypt(CT_A)).resolves.toBe('rotation-vector-old');
    await expect(decrypt(CT_B)).resolves.toBe('rotation-vector-new');
  });

  it('rejects old ciphertext when PREVIOUS is unset', async () => {
    const { decrypt } = loadInternal(KEY_B);
    await expect(decrypt(CT_A)).rejects.toThrow();
  });

  it('rejects input shorter than IV plus auth tag', async () => {
    const { decrypt } = loadInternal(KEY_B, KEY_A);
    await expect(decrypt(CT_A.slice(0, 40))).rejects.toThrow('too short');
  });

  it('encrypts under the primary key only', async () => {
    const rotated = loadInternal(KEY_B, KEY_A);
    const blob = await rotated.encrypt('rotated');
    await expect(rotated.decrypt(blob)).resolves.toBe('rotated');
    await expect(loadInternal(KEY_A).decrypt(blob)).rejects.toThrow();
  });

  it.each(['zz', KEY_A.slice(0, 62), KEY_A + '11', 'g' + KEY_A.slice(1)])('fails to load with PREVIOUS=%s', (bad) => {
    expect(() => loadInternal(KEY_B, bad)).toThrow(/NUDGEBEE_ENCRYPTION_KEY_PREVIOUS/);
  });

  it('logs key fingerprints, never keys', () => {
    loadInternal(KEY_B, KEY_A);
    const logged = info.mock.calls.flat().join(' ');
    expect(logged).toContain('encryption_key_fp=9f72ea0c');
    expect(logged).toContain('encryption_key_previous_fp=02d449a3');
    expect(logged).not.toContain(KEY_A);
    expect(logged).not.toContain(KEY_B);
  });
});
