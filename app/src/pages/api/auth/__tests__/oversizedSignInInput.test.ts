// Anyone can post up to 1 MB as the email of a sign-in. Unicode normalisation and
// the email pattern both take quadratic time, so one such request used to block the
// app process for seconds. Each path must refuse it before doing that work.
jest.mock('@lib/UserService', () => ({ getUserByUsername: jest.fn() }));
jest.mock('@lib/authHooks', () => ({}));
// next-auth core and jose ship ESM that jest does not transform.
jest.mock('next-auth', () => ({ __esModule: true, default: jest.fn() }));
jest.mock('jose', () => ({ createRemoteJWKSet: jest.fn(), jwtVerify: jest.fn() }));
jest.mock('@lib/authAudit', () => ({ withLoginFailureAudit: (_provider: string, fn: unknown) => fn }));

const OVERSIZED = 'a'.repeat(400) + '@example.com';

type Provider = { id: string; options: Record<string, any> };
let providers: Provider[];

beforeAll(async () => {
  jest.spyOn(console, 'warn').mockImplementation(() => {});
  process.env.EMAIL_SERVER_HOST = 'smtp.example.com';
  process.env.NEXTAUTH_DUMMY_CREDS_ENABLED = 'true';
  process.env.NEXTAUTH_DUMMY_CREDS_PASSWORD = 'right';
  const { authOptions } = await import('@pages/api/auth/[...nextauth]');
  providers = authOptions.providers as unknown as Provider[];
});

const options = (id: string) => providers.find((p) => p.id === id)!.options;

describe('magic-link provider', () => {
  it('gives NextAuth the same normaliser the throttle uses', () => {
    expect(options('email').normalizeIdentifier(' Ada@Example.com,x.com')).toBe('ada@example.com');
  });

  it.each([OVERSIZED, 'no-at-sign'])('refuses an address NextAuth must not process (%#)', (email) => {
    expect(() => options('email').normalizeIdentifier(email)).toThrow('Invalid email address format.');
  });
});

describe('shared-password provider', () => {
  const pattern = jest.spyOn(RegExp.prototype, 'test');

  afterAll(() => pattern.mockRestore());

  it.each([
    ['an oversized username', OVERSIZED],
    // A JSON body can carry an array, which the pattern would turn back into a long string.
    ['an oversized username inside an array', [OVERSIZED]],
  ])('refuses %s without running the email pattern', async (_name, username) => {
    pattern.mockClear();
    await expect(options('credentials').authorize({ username, password: 'wrong' }, {})).rejects.toThrow('Invalid Email format');
    const longest = Math.max(0, ...pattern.mock.calls.map(([text]) => String(text).length));
    expect(longest).toBeLessThanOrEqual(320);
  });

  it('still checks the password of a normal username', async () => {
    await expect(options('credentials').authorize({ username: 'ada@example.com', password: 'wrong' }, {})).rejects.toThrow('Invalid Passsword');
  });
});
