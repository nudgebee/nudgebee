import * as crypto from 'crypto';
import * as jose from 'jose';
import * as bcrypt from 'bcrypt';
import { pickDefaultRole } from '@lib/rolePriority';
import { stripSuperAdminRoles } from '@lib/superAdminRoles';
import { isSessionRevoked } from '@lib/sessionRevocation';

const NUDGEBEE_ENCRYPTION_KEY_HEX = process.env.NUDGEBEE_ENCRYPTION_KEY || '';
let ENCRYPTION_KEY: Buffer;

try {
  ENCRYPTION_KEY = Buffer.from(NUDGEBEE_ENCRYPTION_KEY_HEX, 'hex');
  if (ENCRYPTION_KEY.length !== 32) {
    throw new Error('NUDGEBEE_ENCRYPTION_KEY must be a 64-character hex string (32 bytes for AES-256).');
  }
} catch (e: any) {
  console.error('Encryption key error:', e.message);
  throw new Error('Invalid NUDGEBEE_ENCRYPTION_KEY provided. Please ensure it is a 64-character hex string.');
}

// Optional second key decrypt() tries during key rotation; encrypt() never uses it.
const NUDGEBEE_ENCRYPTION_KEY_PREVIOUS_HEX = process.env.NUDGEBEE_ENCRYPTION_KEY_PREVIOUS || '';
let ENCRYPTION_KEY_PREVIOUS: Buffer | null = null;
if (NUDGEBEE_ENCRYPTION_KEY_PREVIOUS_HEX) {
  if (!/^[0-9a-fA-F]{64}$/.test(NUDGEBEE_ENCRYPTION_KEY_PREVIOUS_HEX)) {
    throw new Error('Invalid NUDGEBEE_ENCRYPTION_KEY_PREVIOUS provided. Please ensure it is a 64-character hex string.');
  }
  ENCRYPTION_KEY_PREVIOUS = Buffer.from(NUDGEBEE_ENCRYPTION_KEY_PREVIOUS_HEX, 'hex');
}

// First 8 hex chars of sha256 over the key bytes: identifies a key in logs without revealing it.
const keyFingerprint = (key: Buffer) => crypto.createHash('sha256').update(key).digest('hex').slice(0, 8);
console.info(
  `encryption keys loaded encryption_key_fp=${keyFingerprint(ENCRYPTION_KEY)}` +
    (ENCRYPTION_KEY_PREVIOUS ? ` encryption_key_previous_fp=${keyFingerprint(ENCRYPTION_KEY_PREVIOUS)}` : '')
);

const ENCRYPTION_ALGO = 'aes-256-gcm';

// Session JWT signing key. HMAC-SHA256 with NEXTAUTH_SECRET — the same
// secret NextAuth uses for its own session token, kept in a single env
// var. RSA/RS256 was historically required by RPC to verify the JWT
// out-of-process; with RPC gone, sign and verify both happen inside
// the same Next.js process so a symmetric MAC is sufficient (and the
// AES-GCM wrapper applied at the transport layer already provides
// authenticated encryption — the inner MAC is the second layer).
//
// Resolve at module load via the shared helper — fails fast in production
// on empty / dev-sentinel values, warns and falls back in dev so first-time
// contributors get a working app without a manual `openssl rand` step.
import { resolveNextAuthSecret } from '@lib/authSecret';
const JWT_SECRET = new TextEncoder().encode(resolveNextAuthSecret());

export async function encodeSessionJWT(
  user: any,
  claims: any,
  exp: number,
  iat: number,
  // false for a session whose roles came from the api-server (#44141): a user
  // holding no role there holds none here either, as in the browser.
  opts: { usageMarker?: boolean } = {}
): Promise<string> {
  // The allowed_roles claim below never carries a super-admin role read from a
  // tenant-scoped row (see @lib/superAdminRoles). Reassigned on `user`
  // because callers read user.roles back (the tenant_usage marker below).
  if (user?.roles) user.roles = stripSuperAdminRoles(user.roles);
  const roles = user?.roles ?? [];
  if (user) {
    //marker role, for sceanrio where user has no roles
    if (roles.length === 0 && opts.usageMarker !== false) {
      roles.push('tenant_usage');
    }
    const defaultRole = pickDefaultRole(roles, 'tenant_usage');

    // Session claims at JWT root.
    claims.default_role = defaultRole;
    claims.user_id = user?.id;
    claims.tenant_id = user?.tenant?.id || user?.tenant?.tenant;
    claims.account_ids = user?.accountIds ?? [];
    claims.readonly_account_ids = user?.readOnlyAccountIds ?? [];
    claims.namespaced_account_ids = user?.namespacedAccountIds ?? [];
    claims.namespaced_readonly_account_ids = user?.namespacedReadOnlyAccountIds ?? [];
    claims.allowed_roles = roles;
  }
  // jti is the per-token identifier the server-side denylist
  // (sessionRevocation) keys on for per-jti revocations from
  // the relay proxy. User-wide revocations (NextAuth signOut event) ignore
  // jti and key on user_id + revoked_at vs iat, so old tokens minted before
  // this field existed remain checkable too.
  const jti = crypto.randomUUID();
  const jwt = await new jose.SignJWT(claims)
    .setProtectedHeader({ alg: 'HS256' })
    .setJti(jti)
    .setIssuedAt(iat)
    .setIssuer('urn:nudgebee:issuer')
    .setAudience('urn:nudgebee:app')
    .setExpirationTime(exp || '1h')
    .sign(JWT_SECRET);

  return jwt;
}

export async function decodeSessionJWT(token: string): Promise<jose.JWTVerifyResult> {
  // Verify issuer + audience too, not just signature. Closes a theoretical
  // cross-token-reuse vector where a token signed by NEXTAUTH_SECRET for a
  // different purpose (e.g. a future API token) would otherwise be accepted
  // here. Both values must match what encodeSessionJWT() sets above.
  const result = await jose.jwtVerify(token, JWT_SECRET, {
    algorithms: ['HS256'],
    issuer: 'urn:nudgebee:issuer',
    audience: 'urn:nudgebee:app',
  });
  // Server-side revocation check. NextAuth uses a stateless JWT strategy,
  // so a captured token outlives logout without this hook. Runs after
  // signature+expiry+iss+aud verification (so we never query the cache for
  // a token jose already rejected). Old (pre-jti) tokens still get the
  // user-wide revoked_at > iat check; only per-jti revocations are
  // skipped for them.
  const userId = typeof result.payload.sub === 'string' ? result.payload.sub : undefined;
  const tokenJti = typeof result.payload.jti === 'string' ? result.payload.jti : null;
  const tokenIat = typeof result.payload.iat === 'number' ? result.payload.iat : undefined;
  if (userId && tokenIat !== undefined) {
    const revoked = await isSessionRevoked(userId, tokenJti, tokenIat);
    if (revoked) {
      throw new jose.errors.JWTInvalid('Session has been revoked');
    }
  }
  return result;
}

export async function encrypt(message: string): Promise<string> {
  const iv = crypto.randomBytes(12); // GCM recommended IV size is 12 bytes
  const cipher = crypto.createCipheriv(ENCRYPTION_ALGO, ENCRYPTION_KEY, iv);

  const encrypted = Buffer.concat([cipher.update(message, 'utf8'), cipher.final()]);
  const authTag = cipher.getAuthTag();

  // Concatenate IV, encrypted data, and auth tag, then hex encode
  const fullCiphertext = Buffer.concat([iv, encrypted, authTag]);
  return fullCiphertext.toString('hex');
}

// Tries NUDGEBEE_ENCRYPTION_KEY, then NUDGEBEE_ENCRYPTION_KEY_PREVIOUS when set, so
// values stay readable while the key is rotated. GCM authenticates, so a wrong key
// fails cleanly; on failure the primary key's error is thrown.
export async function decrypt(encryptedHex: string): Promise<string> {
  const fullCiphertext = Buffer.from(encryptedHex, 'hex');
  // 12-byte IV + 16-byte tag. Shorter input would slice a short auth tag,
  // which Node's GCM accepts.
  if (fullCiphertext.length < 28) {
    throw new Error('Invalid encrypted value: too short');
  }

  const iv = fullCiphertext.subarray(0, 12);
  const ciphertext = fullCiphertext.subarray(12, fullCiphertext.length - 16);
  const authTag = fullCiphertext.subarray(fullCiphertext.length - 16);

  const open = (key: Buffer) => {
    const decipher = crypto.createDecipheriv(ENCRYPTION_ALGO, key, iv);
    decipher.setAuthTag(authTag);
    return Buffer.concat([decipher.update(ciphertext), decipher.final()]).toString('utf8');
  };

  try {
    return open(ENCRYPTION_KEY);
  } catch (e) {
    if (!ENCRYPTION_KEY_PREVIOUS) throw e;
    try {
      return open(ENCRYPTION_KEY_PREVIOUS);
    } catch {
      throw e;
    }
  }
}

// uses sha256 for hashing
export async function hashTextFast(data: string): Promise<string> {
  const hash = crypto.createHash('sha256');
  hash.update(data);
  return hash.digest('hex');
}

export async function hashPassword(password: string): Promise<string> {
  const saltRounds = 10;
  return bcrypt.hash(password, saltRounds);
}

export async function validateHashedPassword(password: string, hash: string): Promise<boolean> {
  return bcrypt.compare(password, hash);
}
