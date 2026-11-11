import crypto from 'crypto';
import NextAuth, { type NextAuthOptions, type Account, type Session } from 'next-auth';
import type { AdapterUser, AdapterSession, VerificationToken, AdapterAccount } from 'next-auth/adapters';
import type { JWT } from 'next-auth/jwt';
import GoogleProvider from 'next-auth/providers/google';
import EmailProvider from 'next-auth/providers/email';
import OktaProvider from 'next-auth/providers/okta';
import Credentials from 'next-auth/providers/credentials';
import OneLoginProvider from 'next-auth/providers/onelogin';
import AzureADProvider from 'next-auth/providers/azure-ad';
import AzureADB2CProvider from 'next-auth/providers/azure-ad-b2c';
import Auth0Provider from 'next-auth/providers/auth0';
import { Client } from 'ldapts';
import axios from 'axios';
import { isSessionRevoked, logRevokeFailed, revokeAllUserSessions } from '@lib/sessionRevocation';

import {
  updateUserAccountAccessed,
  getUserById,
  getUserByUsername,
  getUserByAccountIdAndAccountProvider,
  getUserByUsernameAndAccountProviderAndCredential,
  createUserAuthAccount,
  listUserTenantRoles,
  deleteUserAuth,
  updateUserStatus,
  getAccountByTenant,
  resolveUserCustomPermissions,
  onboardUser,
  updateUserAccountAccessedByUsername,
  updateTenantUser,
  getTenantAttributes,
  upsertTenantAttributes,
  getUserSuperAdminRole,
  getTenantIdByName,
} from '@lib/UserService';
import { isBeeAccount } from '@lib/userKind';

async function isBeeUsername(username: string | null | undefined): Promise<boolean> {
  if (!username) {
    return false;
  }
  const found = await getUserByUsername({ username });
  return isBeeAccount(found?.data?.users?.[0]);
}
import { adapterUserUpdateDataOnUserRoles, groupBelongsToTenant } from '@lib/userPermissionMapper';
import { pickDefaultTenant } from '@lib/defaultTenant';
import { findTenantByDomain } from '@lib/tenantLookup';
import { shouldRejectUnverifiedOAuthEmail } from '@lib/oauthEmailVerification';
import { dummyCredsAdminEmail } from '@lib/dummyCredsAdmin';
import { ldapBindName, ldapSearchFilter } from '@lib/ldapUsername';
import { getLicenseDetails, SERVICES_SERVER_UNREACHABLE_MSG, type LicenseTier } from '@lib/license';
import { enrichAuthToken, enrichSession, onReturningOAuthSignIn, onUnknownOAuthSignIn, resolveLicensedTenantUser } from '@lib/authHooks';
import { recordLoginAudit, recordTenantSwitchAudit, runWithAuthRequest, withLoginFailureAudit } from '@lib/authAudit';
import { isSuperAdminAccessEnabled, restrictSuperAdmin } from '@lib/superAdminAccess';

import { createRemoteJWKSet, jwtVerify, type JWTPayload } from 'jose';
import type { NextApiRequest, NextApiResponse } from 'next';

export interface NudgebeeUser extends AdapterUser {
  roles: string[];
  tenant: any;
  userAccountId?: string;
  status: string;
  accountIds?: string[];
  readOnlyAccountIds?: string[];
  namespacedAccountIds?: string[];
  namespacedReadOnlyAccountIds?: string[];
  k8sNamespaces?: any;
  hasMultipleTenantAccess?: boolean;
  // Dynamic-RBAC custom-role grants ("<module>:<class>"). Additive to roles.
  permissions?: string[];
}

export interface NudgebeeSession extends Session {
  roles?: string[];
  tenant?: { name?: string; id?: string };
  error?: string;
  accountIds?: string[];
  readOnlyAccountIds?: string[];
  namespacedAccountIds?: string[];
  namespacedReadOnlyAccountIds?: string[];
  k8sNamespaces?: any;
  appVersion?: string;
  hasMultipleTenantAccess?: boolean;
  isSuperAdmin?: boolean;
  isSuperAdminReadonly?: boolean;
  // Set when the identity provider must also be told about a logout: the
  // route that returns its logout URL. Read by logout().
  idpLogoutPath?: string;
  // Dynamic-RBAC custom-role grants ("<module>:<class>"). Read by hasPermission().
  permissions?: string[];
  // Whether the tenant has the CUSTOM_ROLES feature enabled. False means the
  // whole dynamic-RBAC layer is off and every UI gate must behave exactly as it
  // did before the feature existed. Read by isCustomRolesEnabled().
  customRolesEnabled?: boolean;
  // Account-bound grants per account ({account id: ["<module>:<class>"]}), for
  // users holding any `scoped:` key. Served per session fetch, never stored in
  // the token. Read by hasGrantOnAccount().
  boundGrants?: Record<string, string[]>;
  // License tier from services-server. Used by EE-bundle components to
  // self-gate at render time — needed when the EE bundle is present in
  // the monorepo build but the deployment is configured as a non-saas tier.
  tier?: LicenseTier;
  // True for a short window right after a real sign-in (token.signedInAt,
  // set only in the jwt callback's `if (user)` branch). Lets the
  // account-tenant gate auto-switch tenants silently only immediately after
  // login — any later read (refresh, a new tab, a stale session) is false,
  // so a mismatched accountId always prompts instead of switching unasked.
  justSignedIn?: boolean;
  // Deployment-level UI toggles (UI_ENABLE_*), surfaced so client code that
  // isn't a page can gate on them. The pages that own these surfaces read the
  // same env vars in their own getServerSideProps; this carries the values to
  // components mounted elsewhere — the guided-tour catalog in the header has to
  // know whether /optimise will render the AI Gateway tab before offering its
  // guide.
  //
  // Deliberately NOT promoted via next.config.js `env:` (which inlines at BUILD
  // time and would freeze the value into the image): these arrive at runtime
  // from the pod's secret, so they must be read per request. Same pattern as
  // `appVersion` below.
  uiFeatures?: UiFeatureFlags;
}

/** Deployment-level UI toggles read from the pod environment at request time. */
export interface UiFeatureFlags {
  llmGateway: boolean;
  /** UI_ENABLE_SETUP_CENTER — whether a tenant with no connected account gets
   * walled onto /setup at all. Off: SetupGateContext never locks, the Home
   * progress banner never renders, /setup redirects away if visited directly
   * — the feature is inert, as if it had never shipped. On for `test` while
   * it's still being validated; left off on `prod` until that's done. */
  setupCenter: boolean;
  /** DIAGNOSTICS_ENABLED — the Admin > Diagnostics tab. Set only by the
   * self-hosted install chart; services-server refuses the bundle without it. */
  diagnostics: boolean;
}

const _userAccessUpdateCache = new Map<string, number>();
const USER_ACCESS_THROTTLE_MS = 5 * 60 * 1000;
// How long after a real sign-in session.justSignedIn stays true. Generous
// enough to cover redirect + first page load + the account-tenant gate's own
// lookup, short enough that a refresh or a new tab minutes later reads false.
const JUST_SIGNED_IN_WINDOW_MS = 15 * 1000;

function cleanupUserAccessCache() {
  if (_userAccessUpdateCache.size < 1000) return;
  const now = Date.now();
  for (const [key, timestamp] of _userAccessUpdateCache) {
    if (now - timestamp > USER_ACCESS_THROTTLE_MS * 2) {
      _userAccessUpdateCache.delete(key);
    }
  }
}

export async function adapterUser(user: any): Promise<NudgebeeUser> {
  let tenant: any = {};
  let roles: string[] = [];
  let accountIds: string[] = [];
  let readonlyAccountIds: string[] = [];
  let namespacedAccountIds: string[] = [];
  let namespacedReadOnlyAccountIds: string[] = [];
  const k8sNamespaces: any = {};
  // Select the tenant the session opens in. Prefer the `is_default` tenant,
  // but only when the user actually has a role there — otherwise land them in a
  // tenant where they have access instead of logging in roleless (issue #32594).
  const selectedTenant = pickDefaultTenant(user);
  if (selectedTenant) {
    tenant = selectedTenant;
  }
  // pickDefaultTenant is synchronous and only sees built-in role rows
  // (user_roles / group tenant roles). Dynamic-RBAC custom-role grants live on a
  // separate async path (resolveUserCustomPermissions), so a user whose ONLY
  // access to their explicit default tenant is a custom role reads as "no access"
  // there and gets skipped into whichever tenant carries a built-in role (issue
  // #36117). When the marked default was skipped for exactly that reason, resolve
  // its custom grants and honor the default if the user holds any — one extra
  // resolve, only on the path that would otherwise discard the explicit default.
  const markedDefault = (user.tenants ?? []).find((t: any) => t.is_default);
  if (markedDefault && selectedTenant && markedDefault.id !== selectedTenant.id) {
    const resolved = await resolveUserCustomPermissions(user.id, markedDefault.id);
    if (resolved.permissions.length > 0) {
      tenant = markedDefault;
    }
  }
  //filter roles based on tenant
  user.user_roles = user.user_roles ?? [];

  adapterUserUpdateDataOnUserRoles(
    user.user_roles,
    roles,
    accountIds,
    readonlyAccountIds,
    namespacedAccountIds,
    namespacedReadOnlyAccountIds,
    k8sNamespaces,
    tenant.id
  );

  const groups = user.groups ?? [];
  for (const group of groups) {
    if (!groupBelongsToTenant(group, tenant.id)) {
      continue;
    }
    const groupRoles = group.user_group.group_roles ?? [];
    adapterUserUpdateDataOnUserRoles(
      groupRoles,
      roles,
      accountIds,
      readonlyAccountIds,
      namespacedAccountIds,
      namespacedReadOnlyAccountIds,
      k8sNamespaces,
      tenant.id
    );
  }

  roles = [...new Set(roles)];
  accountIds = [...new Set(accountIds)];
  readonlyAccountIds = [...new Set(readonlyAccountIds)];
  namespacedAccountIds = [...new Set(namespacedAccountIds)];
  namespacedReadOnlyAccountIds = [...new Set(namespacedReadOnlyAccountIds)];

  if (accountIds.length > 0 || readonlyAccountIds.length > 0 || namespacedAccountIds.length > 0 || namespacedReadOnlyAccountIds.length > 0) {
    // Narrow role-granted account ids to those that belong to the selected tenant.
    const resp = await getAccountByTenant(tenant.id);
    const tenantAccounts: string[] = resp.data?.cloud_accounts?.map((a: any) => a.id) ?? [];
    if (tenantAccounts.length > 0) {
      accountIds = accountIds.filter((a) => tenantAccounts.includes(a));
      readonlyAccountIds = readonlyAccountIds.filter((a) => tenantAccounts.includes(a));
      namespacedAccountIds = namespacedAccountIds.filter((a) => tenantAccounts.includes(a));
      namespacedReadOnlyAccountIds = namespacedReadOnlyAccountIds.filter((a) => tenantAccounts.includes(a));
      // k8sNamespaces is keyed by account id — prune it alongside the id lists, or a
      // namespace grant on another tenant's account stays visible in the session.
      for (const accountId of Object.keys(k8sNamespaces)) {
        if (!tenantAccounts.includes(accountId)) {
          delete k8sNamespaces[accountId];
        }
      }
    } else {
      // No tenant accounts resolved. This session scope is ADVISORY — the backend
      // re-authorizes every request — so we deliberately keep the user's explicit role
      // grants rather than fail closed: silently stripping them locked account-scoped
      // admins out of features the backend still authorizes (#32887), and throwing here
      // would escalate a transient lookup blip into a full login outage for every
      // account-scoped user. Log loudly, distinguishing a failed lookup from an empty one.
      console.warn(
        resp.errored
          ? 'tenant-account lookup failed; preserving role-granted account access for tenant'
          : 'no tenant accounts resolved; preserving role-granted account access for tenant',
        tenant.id
      );
    }
  }

  let authAccountId;
  if (user.user_auths?.length > 0) {
    authAccountId = user.user_auths?.[0].id;
  }
  return {
    id: user.id,
    emailVerified: user.status != 'suspended' ? new Date(Date.parse(user.created_at)) : null,
    email: user.username,
    name: user.display_name,
    image: null,
    roles: roles,
    tenant: tenant,
    userAccountId: authAccountId,
    status: user.status,
    accountIds: accountIds,
    readOnlyAccountIds: readonlyAccountIds,
    namespacedAccountIds: namespacedAccountIds,
    namespacedReadOnlyAccountIds: namespacedReadOnlyAccountIds,
    k8sNamespaces: k8sNamespaces,
    hasMultipleTenantAccess: user?.tenants?.length > 1,
  };
}

export function GQLAdapter() {
  async function getUser(id: string) {
    const response = await getUserById({ id: id, fetchRoles: true, fetchGroups: true });
    if (response.data && response.data.users && response.data.users.length > 0) {
      const user = response.data.users[0];
      return await adapterUser(user);
    }
    return null;
  }

  async function getUserByEmail(email: string) {
    const response = await getUserByUsername({ username: email, fetchRoles: true, fetchAccounts: true, fetchGroups: true });
    if (response.data && response.data.users.length > 0) {
      const user = response.data.users[0];
      if (user.status == 'suspended') {
        return null;
      }
      return await adapterUser(user);
    }
    if (response.errors) {
      console.log('getUserByEmail Error', JSON.stringify(response));
    }
    return null;
  }

  async function getUserByAccount(providerAccountId: Pick<Account, 'provider' | 'providerAccountId'>) {
    const response = await getUserByAccountIdAndAccountProvider({
      accountId: providerAccountId.providerAccountId,
      accountProvider: providerAccountId.provider?.replaceAll('-', '_'),
      fetchRoles: true,
      fetchAccounts: true,
      fetchGroups: true,
    });
    if (response.data && response.data.user_auths.length > 0) {
      const accountsData = response.data.user_auths[0];
      // A suspended user is returned, not refused here: NextAuth calls signIn
      // right after this lookup, and signIn refuses it, records the refusal in
      // the Audit Log and shows "Account suspended" (#43412).
      if (accountsData.user.status === 'inactive') {
        //first time login flow
        console.log('getUserByAccount: user is inactive, first time login', { userId: accountsData.user.id });
        return null;
      }
      const transformedUser = await adapterUser(accountsData.user);
      transformedUser.userAccountId = accountsData.user.user_auths[0].id;
      return transformedUser;
    }

    return null;
  }

  async function linkAccount(account: AdapterAccount) {
    const response = await createUserAuthAccount({
      user: account.userId || '',
      provider: account.provider?.replaceAll('-', '_') || '',
      provider_type: account.type || '',
      account_id: account.providerAccountId || '',
      name: account.provider?.replaceAll('-', '_') || '',
      status: 'active',
      accessed_at: new Date().toISOString(),
    });
    if (response.errors) {
      console.log('unable to link account', response.errors);
      throw Error('Unable to Link User');
    }
    account.id = response.data.id;
    if (response.data.userByUser.status === 'inactive') {
      await updateUserStatus(response.data.userByUser.id, 'active');
    }
    return account;
  }

  async function updateUser(user: Partial<AdapterUser>) {
    if (!user.id) {
      throw Error('Unable to find User');
    }
    const adapterUser = await getUser(user.id);
    if (!adapterUser) {
      throw Error('Unable to find User');
    }
    return adapterUser;
  }

  async function createSession(session: { sessionToken: string; userId: string; expires: Date }) {
    return {
      id: '',
      sessionToken: session.sessionToken,
      expires: session.expires,
      userId: session.userId,
    };
  }

  async function getSessionAndUser(sessionToken: string) {
    console.log('getSessionAndUser', sessionToken);
    return null;
  }

  async function updateSession(session: Partial<AdapterSession> & Pick<AdapterSession, 'sessionToken'>) {
    console.log('updateSession', session);
    return null;
  }

  async function deleteSession(sessionToken: string) {
    console.log('deleteSession', sessionToken);
    return null;
  }

  async function createVerificationToken(verificationToken: VerificationToken) {
    console.log('createVerificationToken called for:', verificationToken.identifier);
    const user = await getUserByUsername({ username: verificationToken.identifier, fetchRoles: false, fetchAccounts: true, fetchGroups: true });
    let userAccount = null;
    if (user.data && user.data.users.length > 0) {
      userAccount = user.data.users[0];
      if (userAccount.status === 'suspended') {
        return verificationToken;
      }
    } else {
      return verificationToken;
    }

    console.log(
      'createVerificationToken: user found, id:',
      userAccount.id,
      'email auths:',
      userAccount.user_auths.filter((f: any) => f.provider_type === 'email' && f.provider === 'email').length
    );

    if (userAccount.user_auths.length > 0) {
      const userAuth = userAccount.user_auths.filter((f: any) => f.provider_type === 'email' && f.provider === 'email')[0];
      if (userAuth) {
        //delete existing auth
        console.log('createVerificationToken: deleting old auth entry:', userAuth.id);
        await deleteUserAuth(userAuth.id);
      }
    }

    const response = await createUserAuthAccount({
      user: userAccount.id,
      provider: 'email',
      provider_type: 'email',
      account_id: verificationToken.identifier,
      name: 'email',
      status: 'active',
      accessed_at: new Date().toISOString(),
      expires_at: verificationToken.expires.toISOString(),
      credential: verificationToken.token,
    });

    if (response.errors) {
      console.log('unable to store tokens', response.errors);
      throw Error('Unable to Generate Verification Token');
    }
    console.log('createVerificationToken: auth entry created successfully, id:', response.data?.id);
    return verificationToken;
  }

  async function useVerificationToken(params: { identifier: string; token: string }) {
    console.log('useVerificationToken called for identifier:', params.identifier);
    const credResp = await getUserByUsernameAndAccountProviderAndCredential({
      userName: params.identifier,
      accountProvider: 'email',
      fetchAccounts: true,
    });
    if (!credResp?.data?.user_auths || credResp.data.user_auths.length === 0) {
      console.log('useVerificationToken: no user_auths found for', params.identifier, 'raw response:', JSON.stringify(credResp));
      return null;
    }

    const authEntry = credResp.data.user_auths[0];
    const userAccount = authEntry.user;
    if (!userAccount) {
      console.log('useVerificationToken: user not found for', params.identifier);
      return null;
    }

    const credBuf = Buffer.from(authEntry.credential ?? '');
    const tokenBuf = Buffer.from(params.token ?? '');
    if (credBuf.length === tokenBuf.length && crypto.timingSafeEqual(credBuf, tokenBuf)) {
      //delete existing auth (remove one-time token for security)
      await deleteUserAuth(authEntry.id);

      // A suspended user's valid link goes on to signIn, which refuses it and
      // records the refusal (#43412). Nothing marks it as a sign-in.
      if (userAccount.status === 'suspended') {
        return {
          identifier: params.identifier,
          token: params.token,
          expires: new Date(authEntry.expires_at),
        };
      }

      // Re-create a persistent auth record without credential for last-login tracking.
      // This record will be cleaned up when the next magic link is requested (createVerificationToken).
      await createUserAuthAccount({
        user: userAccount.id,
        provider: 'email',
        provider_type: 'email',
        account_id: params.identifier,
        name: 'email',
        status: 'active',
        accessed_at: new Date().toISOString(),
      });

      //mark user as active and update accessed_at with tenant_id
      await updateUserAccountAccessedByUsername(params.identifier, userAccount.tenants[0].id);

      if (userAccount.status === 'inactive') {
        await updateUserStatus(userAccount.id, 'active');
      }

      return {
        identifier: params.identifier,
        token: params.token,
        expires: new Date(authEntry.expires_at),
      };
    }

    console.log(
      'useVerificationToken: credential mismatch for',
      params.identifier,
      'hasCredential:',
      !!authEntry.credential,
      'hasExpiry:',
      !!authEntry.expires_at
    );
    return null;
  }

  return {
    getUser: getUser,
    getUserByEmail: getUserByEmail,
    /** Using the provider id and the id of the user for a specific account, get the user. */
    getUserByAccount: getUserByAccount,
    updateUser: updateUser,
    linkAccount: linkAccount,
    /** Creates a session for the user and returns it. */
    createSession: createSession,
    getSessionAndUser: getSessionAndUser,
    updateSession: updateSession,
    /**
     * Deletes a session from the database.
     * It is preferred that this method also returns the session
     * that is being deleted for logging purposes.
     */
    deleteSession: deleteSession,
    createVerificationToken: createVerificationToken,
    /**
     * Return verification token from the database
     * and delete it so it cannot be used again.
     */
    useVerificationToken: useVerificationToken,
  };
}

const providers = [];
if (process.env.GOOGLE_CLIENT_ID) {
  providers.push(
    GoogleProvider({
      allowDangerousEmailAccountLinking: true,
      clientId: process.env.GOOGLE_CLIENT_ID ?? '',
      clientSecret: process.env.GOOGLE_CLIENT_SECRET ?? '',
      authorization: {
        params: {
          prompt: 'consent',
          access_type: 'offline',
          response_type: 'code',
        },
      },
    })
  );
}

if (process.env.OKTA_CLIENT_ID) {
  providers.push(
    OktaProvider({
      allowDangerousEmailAccountLinking: true,
      clientId: process.env.OKTA_CLIENT_ID,
      clientSecret: process.env.OKTA_CLIENT_SECRET ?? '',
      issuer: process.env.OKTA_ISSUER,
    })
  );
}

if (process.env.ONELOGIN_CLIENT_ID) {
  providers.push(
    OneLoginProvider({
      allowDangerousEmailAccountLinking: true,
      clientId: process.env.ONELOGIN_CLIENT_ID,
      clientSecret: process.env.ONELOGIN_CLIENT_SECRET,
      issuer: process.env.ONELOGIN_ISSUER,
    })
  );
}

if (process.env.AZURE_AD_CLIENT_ID) {
  providers.push(
    AzureADProvider({
      allowDangerousEmailAccountLinking: true,
      clientId: process.env.AZURE_AD_CLIENT_ID,
      clientSecret: process.env.AZURE_AD_CLIENT_SECRET ?? '',
      tenantId: process.env.AZURE_AD_TENANT_ID ?? '',
    })
  );
}

if (process.env.AZURE_AD_B2C_CLIENT_ID) {
  providers.push(
    AzureADB2CProvider({
      allowDangerousEmailAccountLinking: true,
      tenantId: process.env.AZURE_AD_B2C_TENANT_NAME,
      clientId: process.env.AZURE_AD_B2C_CLIENT_ID,
      clientSecret: process.env.AZURE_AD_B2C_CLIENT_SECRET ?? '',
      primaryUserFlow: process.env.AZURE_AD_B2C_PRIMARY_USER_FLOW,
      authorization: { params: { scope: 'offline_access openid' } },
    })
  );
}

if (process.env.AUTH0_CLIENT_ID) {
  providers.push(
    Auth0Provider({
      allowDangerousEmailAccountLinking: true,
      clientId: process.env.AUTH0_CLIENT_ID,
      clientSecret: process.env.AUTH0_CLIENT_SECRET ?? '',
      issuer: process.env.AUTH0_ISSUER,
    })
  );
}

if (process.env.EMAIL_SERVER_HOST && (process.env.NEXTAUTH_MAGICLINK_CREDS_ENABLED ?? 'true') == 'true') {
  providers.push(
    EmailProvider({
      maxAge: 10 * 60,
      server: {
        host: process.env.EMAIL_SERVER_HOST,
        port: parseInt(process.env.EMAIL_SERVER_PORT ?? '465'),
        auth: {
          user: process.env.EMAIL_SERVER_USER,
          pass: process.env.EMAIL_SERVER_PASSWORD,
        },
      },
      from: process.env.EMAIL_FROM ?? process.env.EMAIL_SERVER_USER,
      sendVerificationRequest: async ({ identifier: email, url }) => {
        // NextAuth catches any throw from here and redirects the browser to
        // /api/auth/error?error=EmailSignin. The thrown message is not shown
        // to the end user — keep the diagnostic detail in server logs and the
        // outward-facing copy comes from app/src/pages/auth/error.tsx.
        const notificationServiceUrl = process.env.NOTIFICATION_SERVICE_URL ?? 'http://notifications:80';
        const notificationToken = process.env.NOTIFICATION_SERVER_TOKEN;
        try {
          await axios.post(
            `${notificationServiceUrl}/api/emails/send`,
            {
              recipients: email,
              subject: "Here's your sign-in link",
              template: 'magic_link',
              template_params: { magic_link_url: url, email },
            },
            notificationToken ? { headers: { 'X-ACTION-TOKEN': notificationToken } } : undefined
          );
        } catch (err: any) {
          // axios throws on non-2xx by default. Capture status + body when
          // available, plus the raw error code for network failures
          // (ECONNREFUSED, ETIMEDOUT) so operators can tell "service down"
          // apart from "service rejected this payload".
          const status = err?.response?.status;
          const body = err?.response?.data;
          const code = err?.code;
          console.error('magic-link send failed', {
            email,
            notificationServiceUrl,
            status,
            code,
            body: typeof body === 'string' ? body.slice(0, 500) : body,
            message: err?.message,
          });
          throw new Error(`Failed to send magic link email (status=${status ?? 'n/a'}, code=${code ?? 'n/a'})`);
        }
      },
    })
  );
}

interface BootstrapCheckResponse {
  allowed: boolean;
  tenant_id: string;
  role: string;
}

/**
 * Asks services-server whether the given email can bootstrap (or login as)
 * the admin user for this deployment. License email-allowlist + tier
 * decisions live in services-server; the frontend just consults them.
 *
 * Throws when services-server is unreachable or `SERVICE_API_SERVER_URL`
 * is unset — services-server gates every API path, so a missing/down
 * services-server means the system isn't usable; failing the auth flow
 * surfaces the misconfiguration rather than bypassing the email
 * allowlist silently.
 *
 * Cached per email for 5 minutes since bootstrap eligibility is essentially
 * static for the license lifetime — concurrent signins share one fetch.
 */
// Cache is keyed by (email + license fingerprint) so a license rotation
// (email-allowlist change, tier change, tenant change) implicitly
// invalidates stale entries — the new fingerprint won't hit the old key,
// and old entries get LRU-evicted below.
const _bootstrapCache = new Map<string, { value: BootstrapCheckResponse; insertedAt: number; expiresAt: number }>();
const _bootstrapInflight = new Map<string, Promise<BootstrapCheckResponse>>();
const _bootstrapTTLSec = 300;
const _bootstrapCacheMaxEntries = 1000;

// Sweep when full: drop expired entries first, then oldest insertions if
// still over the cap. Mirrors the pattern in cleanupUserAccessCache above.
function _evictBootstrapCacheIfFull(now: number): void {
  if (_bootstrapCache.size < _bootstrapCacheMaxEntries) return;
  for (const [k, entry] of _bootstrapCache) {
    if (entry.expiresAt <= now) {
      _bootstrapCache.delete(k);
    }
  }
  if (_bootstrapCache.size < _bootstrapCacheMaxEntries) return;
  // Still over cap — drop the oldest 10% by insertion time.
  const entries = Array.from(_bootstrapCache.entries()).sort((a, b) => a[1].insertedAt - b[1].insertedAt);
  const drop = Math.ceil(_bootstrapCacheMaxEntries * 0.1);
  for (let i = 0; i < drop && i < entries.length; i++) {
    _bootstrapCache.delete(entries[i][0]);
  }
}

async function _bootstrapCacheKey(email: string): Promise<string> {
  // getLicenseDetails is itself cached in @lib/license; this is cheap.
  // Falls soft to email-only key on license-fetch failure so we don't
  // cascade a services-server blip into a bootstrap-check storm.
  try {
    const lic = await getLicenseDetails();
    return `${email}|${lic.tier ?? ''}|${lic.tenantId ?? ''}|${lic.email ?? ''}`;
  } catch {
    return `${email}|`;
  }
}

export async function checkBootstrapAccess(email: string): Promise<BootstrapCheckResponse> {
  const now = Math.floor(Date.now() / 1000);
  const key = await _bootstrapCacheKey(email);
  const cached = _bootstrapCache.get(key);
  if (cached && cached.expiresAt > now) return cached.value;
  const inflight = _bootstrapInflight.get(key);
  if (inflight) return inflight;

  const base = process.env.SERVICE_API_SERVER_URL;
  if (!base) {
    throw new Error(SERVICES_SERVER_UNREACHABLE_MSG);
  }
  const url = base.replace(/\/+$/, '') + '/v1/license/bootstrap-check?email=' + encodeURIComponent(email);
  const headers: Record<string, string> = { Accept: 'application/json' };
  if (process.env.ACTION_API_SERVER_TOKEN) {
    headers['X-ACTION-TOKEN'] = process.env.ACTION_API_SERVER_TOKEN;
  }
  const promise = (async () => {
    try {
      const resp = await fetch(url, { headers });
      if (!resp.ok) {
        throw new Error(`license: /v1/license/bootstrap-check returned ${resp.status}`);
      }
      const value = (await resp.json()) as BootstrapCheckResponse;
      _evictBootstrapCacheIfFull(now);
      _bootstrapCache.set(key, { value, insertedAt: now, expiresAt: now + _bootstrapTTLSec });
      return value;
    } finally {
      _bootstrapInflight.delete(key);
    }
  })();
  _bootstrapInflight.set(key, promise);
  return promise;
}

/**
 * Ensures the admin's email domain is registered as an allowed_domain for the tenant.
 * This enables other users from the same domain to log in via LDAP/OAuth/SAML.
 */
export async function ensureAllowedDomainsSet(email: string, tenantId?: string) {
  if (!tenantId) return;
  const domain = email?.split('@')?.[1];
  if (!domain) return;

  try {
    const { tenantId: existingDomainTenant } = await findTenantByDomain(domain);
    if (!existingDomainTenant) {
      await upsertTenantAttributes(
        [{ name: 'allowed_domains', value: JSON.stringify([domain]) }],
        { 'x-tenant-id': tenantId },
        // Server-side bootstrap: the bypass path's SERVER_ADMIN_JWT has no
        // tenant binding, so without this trusted override the upstream
        // builds a super-admin context (roles=[], tenantId="") that fails
        // IsTenantAdmin() AND would write tenant_id="" into tenant_attrs
        // (uuid NOT NULL + FK). The override flips the actions.go bridge
        // to NewSecurityContextForTenantAdmin(tenantId).
        tenantId
      );
      await getTenantAttributes(true); // refresh cache
      console.log('Set allowed_domains for tenant', { tenantId, domain });
    }
  } catch (e) {
    console.log('Failed to set allowed_domains for tenant', e);
  }
}

async function getOrCreateBootstrapAdminUser(email: string) {
  // Existing users bypass the bootstrap gate — their per-login permission
  // lives in the user record (tenants, status). Gating returning users on
  // `checkBootstrapAccess` would reject them whenever tier-detection is
  // ambiguous (e.g. NUDGEBEE_LICENSE unset → deploymentModeLicense default
  // to TierSaaS → licensedBootstrapCheck returns Allowed:false). Matches the
  // pre-refactor behavior where existing on-prem/SaaS users could re-auth
  // without re-passing the license/tier gate.
  const nbUser = await getUserByUsername({ username: email, fetchRoles: true, fetchAccounts: true, fetchGroups: true });
  if (nbUser.data && nbUser.data.users.length > 0) {
    return adapterUser(nbUser.data.users[0]);
  }

  // New users: bootstrap gate enforces licensing / SaaS-disabled / email
  // allowlist. SaaS-tier rejects all bootstrap (users must self-signup).
  const access = await checkBootstrapAccess(email);
  if (!access.allowed) {
    throw Error('NO_TENANT_ACCESS');
  }
  console.log('user not found, bootstrapping first admin', email);

  // When bootstrap-check returns tenant_id="" (no pre-provisioned tenant
  // for this deployment), the backend OnboardUser auto-creates a tenant.
  // Licensed deployments pass their license tenant_id through.
  const response = await onboardUser({
    username: email,
    display_name: 'admin',
    status: 'active',
    ...(access.tenant_id ? { tenant_id: access.tenant_id } : {}),
    role: access.role || 'tenant_admin',
  });
  if (response.errors) {
    console.log('unable to create user', response.errors);
    throw Error('Unable to Create User');
  }

  const created = await getUserByUsername({ username: email, fetchRoles: true, fetchAccounts: true, fetchGroups: true });
  if (!created.data || created.data.users.length === 0) {
    throw Error('Invalid Username');
  }

  // allowed_domains is a multi-tenant domain-routing feature (decides which
  // tenant a returning OAuth user belongs to). Skip it for singleton-tenant
  // deployments where access.tenant_id is empty — there is nothing to
  // route, and it avoids the 400 from the server-side gateway not forwarding
  // the x-tenant-id override header to the backend.
  if (access.tenant_id) {
    await ensureAllowedDomainsSet(email, access.tenant_id);
  }

  return await adapterUser(created.data.users[0]);
}

if (process.env.NEXTAUTH_DUMMY_CREDS_ENABLED == 'true') {
  // The dummy-credentials provider is required to bootstrap the very first
  // tenant admin (no other login method works before the admin exists).
  // It MUST be turned off as soon as that bootstrap is done — otherwise
  // anyone who learns the configured NEXTAUTH_DUMMY_CREDS_PASSWORD can sign
  // in as ANY email address, bypassing OAuth / LDAP / SSO and impersonating
  // any user. Make the configuration loud so a forgotten flag shows up in
  // pod logs at every boot.
  console.warn(
    '[Security] NEXTAUTH_DUMMY_CREDS_ENABLED=true. The any-email/password provider is active. ' +
      'Anyone who knows the configured NEXTAUTH_DUMMY_CREDS_PASSWORD can sign in as ANY email, bypassing OAuth / LDAP / SSO. ' +
      'Disable this immediately after creating your first admin user.'
  );
  providers.push(
    Credentials({
      credentials: {
        username: { label: 'Username', type: 'text', placeholder: 'Username' },
        password: { label: 'Password', type: 'password' },
      },
      authorize: withLoginFailureAudit('credentials', async (credentials, _req) => {
        const emailPattern = new RegExp('[a-zA-Z0-9._%+-]+@[a-zA-Z0-9.-]+.[a-zA-Z]{2,4}$');
        if (!credentials?.username) {
          throw Error('Invalid Username');
        }
        if (!emailPattern.test(credentials?.username as string)) {
          throw Error('Invalid Email format');
        }
        if (!credentials?.username) {
          throw Error('Invalid Username');
        }
        const normalizedUsername = credentials.username.trim().toLowerCase();
        // Refuse to authenticate when the configured password is empty or
        // still the .env.example placeholder — otherwise a fresh `cp
        // .env.example .env` would silently authenticate anyone typing the
        // literal `__REPLACE__…` string. Distinct error so the operator
        // knows what to fix (vs the generic "Invalid Password").
        const configured = process.env.NEXTAUTH_DUMMY_CREDS_PASSWORD || '';
        if (!configured || configured.startsWith('__REPLACE__')) {
          throw Error(
            'Dummy creds password is not configured. Set NEXTAUTH_DUMMY_CREDS_PASSWORD in app/.env (openssl rand -base64 16) before signing in.'
          );
        }
        // Constant-time compare to defeat timing oracles.
        const pwdBuf = Buffer.from(credentials?.password ?? '');
        const expectedBuf = Buffer.from(configured);
        if (pwdBuf.length !== expectedBuf.length || !crypto.timingSafeEqual(pwdBuf, expectedBuf)) {
          throw Error('Invalid Passsword');
        }
        // Pin the provider to the deployment's admin when it names one. Checked
        // after the password so a wrong guess cannot probe for the address.
        // Fail closed when the licence is unreadable: its fallback carries no
        // address, which would leave the provider unpinned or pinned to the
        // wrong one.
        const license = await getLicenseDetails();
        if (license.error) {
          throw Error('Unable to verify the admin address: services-server is unreachable. Try again shortly.');
        }
        const adminEmail = dummyCredsAdminEmail(license.email);
        if (adminEmail && normalizedUsername !== adminEmail) {
          console.warn('[Security] dummy-creds login refused for', normalizedUsername, '— only the configured admin address may use this provider.');
          throw Error('NO_TENANT_ACCESS');
        }
        console.warn(
          '[Security] dummy-creds login succeeded for',
          normalizedUsername,
          adminEmail
            ? '— this provider is pinned to the admin address and bypasses OAuth / LDAP / SSO.'
            : '— this provider accepts ANY email with the configured password and bypasses OAuth / LDAP / SSO. Set admin.email (ADMIN_EMAIL) to pin it, or disable NEXTAUTH_DUMMY_CREDS_ENABLED if this is a production deployment.'
        );
        return await getOrCreateBootstrapAdminUser(normalizedUsername);
      }),
    })
  );
}

if (process.env.NEXTAUTH_LDAP_URI) {
  // Operators configure the LDAP URI themselves; `ldap://` is sometimes
  // acceptable on a private VPC where the app pod and LDAP server share a
  // trusted network. On SaaS or anywhere the connection crosses a public /
  // peered boundary, the bind credentials and every user's password travel
  // in cleartext. Log a warning if `ldap://` is used so the choice is
  // visible at boot; we don't block it because some legitimate corporate
  // deployments still use it.
  if (process.env.NEXTAUTH_LDAP_URI.startsWith('ldap://')) {
    console.warn(
      '[Security] NEXTAUTH_LDAP_URI uses unencrypted ldap://. Bind credentials and end-user passwords will travel in cleartext between the app pod and the LDAP server. ' +
        'Switch to ldaps:// unless the LDAP server is reachable only over a trusted private network.'
    );
  }
  providers.push(
    Credentials({
      id: 'ldap',
      name: 'LDAP',
      credentials: {
        username: { label: 'Username', type: 'text', placeholder: 'LDAP Username' },
        password: { label: 'Password', type: 'password' },
      },
      authorize: withLoginFailureAudit('ldap', async (credentials, _req) => {
        // LDAP availability is gated by NEXTAUTH_LDAP_URI on provider registration
        // above — no further license check needed. Self-hosted deployments
        // (OSS or licensed) configure LDAP via env vars; SaaS deployments don't.
        const license = await getLicenseDetails();
        const ldapUri = process.env.NEXTAUTH_LDAP_URI ?? 'ldap://localhost:389';

        let client = new Client({
          url: ldapUri,
        });
        if (!credentials?.username) {
          throw Error('Invalid Username');
        }
        if (!credentials?.password) {
          throw Error('Invalid Password');
        }
        try {
          const searchFilter = process.env.NEXTAUTH_LDAP_LOGIN_FILTER ?? '(uid=%s)';
          const searchDn = ldapBindName(searchFilter, credentials.username);
          await client.bind(searchDn, credentials.password);
        } catch (e) {
          console.log('LDAP Auth Error', e);
          throw Error('Invalid Credentials');
        } finally {
          await client.unbind();
        }

        client = new Client({
          url: ldapUri,
        });
        const ldapAttributeEmail = process.env.NEXTAUTH_LDAP_ATTRIBUTE_EMAIL ?? 'mail';
        const ldapAttributeGroup = process.env.NEXTAUTH_LDAP_ATTRIBUTE_GROUP ?? 'memberOf';
        const ldapAttributeName = process.env.NEXTAUTH_LDAP_ATTRIBUTE_NAME ?? 'name';
        const ldapAttributeFirstName = process.env.NEXTAUTH_LDAP_ATTRIBUTE_FIRSTNAME ?? 'gn';
        const ldapAttributeLastName = process.env.NEXTAUTH_LDAP_ATTRIBUTE_LASTNAME ?? 'sn';

        try {
          if (process.env.NEXTAUTH_LDAP_BIND_DN && process.env.NEXTAUTH_LDAP_BIND_PASSWORD) {
            await client.bind(process.env.NEXTAUTH_LDAP_BIND_DN, process.env.NEXTAUTH_LDAP_BIND_PASSWORD);
          } else {
            throw Error('Unable to bind to search user');
          }
          let searchFilter = process.env.NEXTAUTH_LDAP_SEARCH_FILTER ?? '(uid=%s)';
          searchFilter = ldapSearchFilter(searchFilter, credentials.username);
          const searchOptions = {
            filter: searchFilter,
            attributes: [ldapAttributeEmail, ldapAttributeGroup, ldapAttributeName, ldapAttributeFirstName, ldapAttributeLastName],
          };

          console.log('searchOptions', searchOptions, process.env.NEXTAUTH_LDAP_SEARCH_DN);

          const { searchEntries } = await client.search(process.env.NEXTAUTH_LDAP_SEARCH_DN ?? '', searchOptions);
          if (searchEntries.length > 0) {
            // get email
            let email = searchEntries[0][ldapAttributeEmail];
            if (!email) {
              throw Error('Unable to find email');
            }
            if (Array.isArray(email)) {
              email = email[0];
            }

            // get name
            let name: any = searchEntries[0][ldapAttributeName];
            if (name && Array.isArray(name)) {
              if (name.length > 0) {
                name = name[0]?.toString();
              } else {
                name = null;
              }
            }

            if (!name) {
              let firstName = searchEntries[0][ldapAttributeFirstName];
              if (firstName && Array.isArray(firstName) && firstName.length > 0) {
                firstName = firstName[0]?.toString();
              }

              let lastName = searchEntries[0][ldapAttributeLastName];
              if (lastName && Array.isArray(lastName) && lastName.length > 0) {
                lastName = lastName[0]?.toString();
              }
              if (firstName && lastName) {
                name = `${firstName} ${lastName}`;
              }
            }

            if (!name) {
              name = credentials.username;
            }

            const nameStr = name?.toString() || credentials.username;

            // get user groups
            const groupMappingstr = process.env.NEXTAUTH_LDAP_GROUP_MAPPING;
            let groupMapping: Record<string, string> = {};
            if (groupMappingstr) {
              groupMapping = JSON.parse(groupMappingstr);
            }

            let groups = searchEntries[0][ldapAttributeGroup];
            if (!groups) {
              groups = [];
            }
            if (!Array.isArray(groups)) {
              groups = [groups.toString()];
            } else {
              groups = groups.map((r) => r.toString());
            }
            console.log('userLdapDetails Groups', groups);
            const groupUpdated: string[] = groups
              .filter((r) => r != '' && groupMapping[r])
              .map((r) => {
                return groupMapping[r];
              });

            console.log('userLdapDetails', email, credentials.username, nameStr, groupUpdated, groupMapping);

            // License-bound deployments (tenantId set by a real license) go
            // through the registered tenant-user resolver. Singleton-tenant
            // deployments without a license-bound tenant route through the
            // bootstrap path — first LDAP login creates the tenant + admin user.
            const normalizedEmail = email.toString().toLowerCase();
            if (license.tenantId) {
              return (await resolveLicensedTenantUser({
                email: normalizedEmail,
                provider: 'ldap',
                providerId: credentials.username,
                name: nameStr,
                groups: groupUpdated ?? [],
              })) as unknown as NudgebeeUser;
            }
            return await getOrCreateBootstrapAdminUser(normalizedEmail);
          }
        } catch (e: any) {
          console.log('Unable to search attributes', e);
          // Re-throw NO_TENANT_ACCESS error specifically
          if (e?.message === 'NO_TENANT_ACCESS') {
            throw e;
          }
          throw Error('Unable to search user attributes');
        } finally {
          await client.unbind();
        }

        throw Error('Unable to search user attributes');
      }),
    })
  );
}

if (process.env.TELEPORT_ENABLED == 'true') {
  // Verify Teleport JWT signatures against the cluster's JWKS endpoint.
  // If TELEPORT_JWKS_URL is missing/malformed, skip provider registration
  // entirely — accepting unsigned tokens would allow any caller to forge an
  // assertion and sign in as any user. The pod still boots so non-Teleport
  // auth methods keep working; ops will see the error log and users will
  // see the Teleport button disappear from the signin page.
  const teleportJwksUrl = process.env.TELEPORT_JWKS_URL;
  let teleportJwks: ReturnType<typeof createRemoteJWKSet> | null = null;
  if (!teleportJwksUrl) {
    console.error(
      '[Teleport] TELEPORT_ENABLED=true but TELEPORT_JWKS_URL is unset — Teleport SSO provider will NOT be registered. ' +
        "Set TELEPORT_JWKS_URL to the Teleport proxy's JWKS endpoint, e.g. https://<teleport-proxy>/.well-known/jwks.json"
    );
  } else {
    try {
      teleportJwks = createRemoteJWKSet(new URL(teleportJwksUrl));
    } catch (err) {
      console.error(
        '[Teleport] failed to initialize JWKS set — Teleport SSO provider will NOT be registered. ' +
          'Check that TELEPORT_JWKS_URL is a valid URL pointing at the Teleport proxy JWKS endpoint.',
        { teleportJwksUrl, err }
      );
      teleportJwks = null;
    }
  }

  if (teleportJwks) {
    const verifiedJwks = teleportJwks;
    const teleportIssuer = process.env.TELEPORT_ISSUER || undefined;
    const teleportAudience = process.env.TELEPORT_AUDIENCE || undefined;

    providers.push(
      Credentials({
        id: 'teleport',
        name: 'Teleport',
        credentials: {
          username: { label: 'Username', type: 'text', placeholder: 'Teleport Username' },
          password: { label: 'Password', type: 'password' },
        },
        authorize: withLoginFailureAudit('teleport', async (_credentials, _req) => {
          const teleportJwt = _req?.headers?.['teleport-jwt-assertion'];
          if (!teleportJwt || typeof teleportJwt !== 'string') {
            throw Error('Unable to find teleport jwt assertion');
          }

          let jwtPayload: JWTPayload;
          try {
            const verifyOpts: Parameters<typeof jwtVerify>[2] = {};
            if (teleportIssuer) verifyOpts.issuer = teleportIssuer;
            if (teleportAudience) verifyOpts.audience = teleportAudience;
            const verified = await jwtVerify(teleportJwt, verifiedJwks, verifyOpts);
            jwtPayload = verified.payload;
          } catch (err) {
            console.error('teleport jwt verification failed', { err });
            throw Error('Unable to verify teleport jwt assertion');
          }

          const traits = (jwtPayload['traits'] ?? {}) as Record<string, string[]>;

          // Teleport availability is gated by TELEPORT_ENABLED on provider
          // registration above — no further license check needed.
          const license = await getLicenseDetails();
          const userNameKey = process.env.TELEPORT_ATTRIBUTE_USERNAME ?? 'sub';

          const username = jwtPayload[userNameKey] ?? traits[userNameKey]?.[0];
          if (!username) {
            throw Error('Unable to search user attribute' + userNameKey);
          }

          const displayNameKey = process.env.TELEPORT_ATTRIBUTE_NAME ?? 'sub';

          let name = (jwtPayload[displayNameKey] ?? traits[displayNameKey]?.[0]) as string;
          if (!name) {
            name = username as string;
          }

          const groupsKey = process.env.TELEPORT_ATTRIBUTE_GROUPS ?? 'groups';

          let groups = (jwtPayload[groupsKey] ?? traits[groupsKey]) as string[];
          if (!groups) {
            groups = [];
          }
          // License-bound deployments use the registered tenant-user resolver;
          // otherwise bootstrap (see LDAP authorize above for rationale).
          const normalizedUsername = (username as string).toLowerCase();
          if (license.tenantId) {
            return (await resolveLicensedTenantUser({
              email: normalizedUsername,
              provider: 'teleport',
              providerId: username as string,
              name,
              groups,
            })) as unknown as NudgebeeUser;
          }
          return await getOrCreateBootstrapAdminUser(normalizedUsername);
        }),
      })
    );
  }
}

async function jwtUpdateTokenForCredentialToken(token: any, user: any, oauthAccount: any, _trigger: any, _session: any) {
  token.email = oauthAccount.providerAccountId?.toLowerCase();
  if (user.email) {
    token.email = user.email.toLowerCase();
  }
  token.email_verified = true;
  const nbUser = await getUserByUsername({ username: token.email ?? '', fetchRoles: true, fetchAccounts: true, fetchGroups: true });
  if (nbUser.data && nbUser.data.users.length > 0) {
    const finalUser = await adapterUser(nbUser.data.users[0]);
    token.id = finalUser.id;
    token.sub = finalUser.id;
    token.roles = finalUser.roles;
    token.tenant = finalUser.tenant;
    oauthAccount.expires_at = 60 * 60;
  }
}

async function jwtUpdateTokenForOAuth(token: any, user: any, oauthAccount: any, _trigger: any, _session: any) {
  token.accessToken = oauthAccount.access_token;
  token.idToken = oauthAccount.id_token;
  token.refreshToken = oauthAccount.refresh_token;
  token.expiresAt = oauthAccount.expires_at;
  token.email_verified = true;
  const nudgebeeUser = user as NudgebeeUser;
  token.roles = nudgebeeUser?.roles;
  token.tenant = token?.tenant ?? nudgebeeUser?.tenant;
}

async function jwtUpdateTokenOnUpdateTrigger(token: any, session: any, trigger: string | undefined) {
  console.log(
    'jwtUpdateTokenOnUpdateTrigger:',
    JSON.stringify({
      trigger,
      tenantName: session?.tenantName,
      tenantId: session?.tenantId,
      userEmail: session?.user?.email,
      tokenTenant: token?.tenant,
    })
  );
  if (trigger === 'update' && (session.tenantId || session.tenantName)) {
    // `session` is the payload the browser sent to update(); only the signed
    // token says who is switching.
    const userEmail = (token.email as string | undefined) ?? '';
    if (!userEmail) {
      console.warn('jwtUpdateTokenOnUpdateTrigger: token has no email, aborting switch');
      return;
    }
    let tenantId = session.tenantId;
    if (!tenantId && session.tenantName) {
      const isSuperAdmin = !!(token.isSuperAdmin || token.isSuperAdminReadonly);
      tenantId = await getTenantIdByName(session.tenantName, userEmail, isSuperAdmin);
      console.log('getTenantIdByName result:', JSON.stringify({ tenantName: session.tenantName, userEmail, isSuperAdmin, tenantId }));
    }
    const currentTenantId = typeof token.tenant === 'object' ? token.tenant?.id : token.tenant;
    const fromTenant = { id: currentTenantId, name: typeof token.tenant === 'object' ? token.tenant?.name : undefined };
    const actorIsSuperAdmin = token.isSuperAdmin || token.isSuperAdminReadonly ? true : undefined;
    const auditSwitch = (status: 'SUCCESS' | 'FAILURE', toTenant: { id?: string; name?: string }, reason?: string) =>
      recordTenantSwitchAudit({ status, userId: token.id, email: userEmail, fromTenant, toTenant, reason, isSuperAdmin: actorIsSuperAdmin });
    if (!tenantId) {
      console.log('jwtUpdateTokenOnUpdateTrigger: tenantId is null, aborting switch');
      auditSwitch('FAILURE', { name: session.tenantName }, 'tenant_not_accessible');
      return;
    }
    const response = await listUserTenantRoles(userEmail, tenantId);
    const tenantName = response.tenantName;
    console.log(
      'jwtUpdateTokenOnUpdateTrigger: tenant comparison:',
      JSON.stringify({ newTenantId: tenantId, currentTenantId, newTenantName: tenantName, rolesCount: response?.data?.length })
    );
    if (response.errored) {
      // Empty roles from a *failed* lookup are indistinguishable from "holds no
      // roles"; switching on them would move the default tenant in the database
      // while leaving the token on the old one.
      console.warn('jwtUpdateTokenOnUpdateTrigger: tenant-roles lookup failed, aborting switch');
      auditSwitch('FAILURE', { id: tenantId, name: session.tenantName }, 'role_lookup_failed');
      return;
    }

    if (tenantId && tenantId !== currentTenantId) {
      // `updated` counts the tenant_users rows flipped to is_default; the upstream
      // handler refuses (0 rows / error) for a user who is not a member of the
      // tenant, so this doubles as the membership check below. Role rows alone
      // are not membership: rows written into a tenant the user never joined
      // must not switch them into it.
      const update = await updateTenantUser(tenantId, userEmail);
      const isTenantMember = (update?.data?.data?.users_update_default_tenant?.updated ?? 0) > 0;
      if (isTenantMember && response?.data?.length > 0) {
        token.tenant = { id: tenantId, name: tenantName };
        const roles = [];
        const accountIds = [];
        const readOnlyAccountIds = [];
        const namespacedAccountIds = [];
        const namespacedReadOnlyAccountIds = [];
        const k8sNamespaces: any = {};
        for (const role of response.data) {
          if (role.entity_type === 'tenant') {
            roles.push(role.role);
          } else if (role.entity_type === 'account' && role.role === 'account_admin') {
            accountIds.push(role.entity_id);
            roles.push(role.role);
          } else if (role.entity_type === 'account' && role.role === 'account_admin_readonly') {
            readOnlyAccountIds.push(role.entity_id);
            roles.push(role.role);
          } else if (role.entity_type === 'k8s_namespace' && role.role === 'k8s_namespace_admin') {
            const entity = role.entity_id?.split(':');
            if (!k8sNamespaces[entity[0]]) {
              k8sNamespaces[entity[0]] = [entity[1]];
            } else {
              k8sNamespaces[entity[0]].push(entity[1]);
            }
            namespacedAccountIds.push(entity[0]);
            roles.push(role.role);
          } else if (role.entity_type === 'k8s_namespace' && role.role === 'k8s_namespace_admin_readonly') {
            const entity = role.entity_id?.split(':');
            if (!k8sNamespaces[entity[0]]) {
              k8sNamespaces[entity[0]] = [entity[1]];
            } else {
              k8sNamespaces[entity[0]].push(entity[1]);
            }
            namespacedReadOnlyAccountIds.push(entity[0]);
            roles.push(role.role);
          }
        }
        token.roles = [...new Set(roles)];
        token.accountIds = [...new Set(accountIds)];
        token.readOnlyAccountIds = [...new Set(readOnlyAccountIds)];
        token.namespacedAccountIds = [...new Set(namespacedAccountIds)];
        token.namespacedReadOnlyAccountIds = [...new Set(namespacedReadOnlyAccountIds)];
        token.k8sNamespaces = k8sNamespaces;
      } else if (token.isSuperAdmin || token.isSuperAdminReadonly) {
        // Super admin with no direct access to this tenant → readonly
        token.tenant = { id: tenantId, name: tenantName };
        token.roles = ['tenant_admin_readonly'];
        token.accountIds = [];
        token.readOnlyAccountIds = [];
        token.namespacedAccountIds = [];
        token.namespacedReadOnlyAccountIds = [];
        token.k8sNamespaces = {};
      } else if (isTenantMember) {
        // Member of the tenant holding no built-in role rows — the normal shape
        // for dynamic-RBAC access, whose grants live in custom_role_assignments
        // and are invisible to users_list_tenant_roles. Without this the switch
        // silently no-ops: the default tenant moves in the database while the
        // token stays on the old one. Grants for the new tenant are resolved by
        // the custom-permission pass that runs right after this function.
        token.tenant = { id: tenantId, name: tenantName };
        token.roles = [];
        token.accountIds = [];
        token.readOnlyAccountIds = [];
        token.namespacedAccountIds = [];
        token.namespacedReadOnlyAccountIds = [];
        token.k8sNamespaces = {};
      }
      const switched = (typeof token.tenant === 'object' ? token.tenant?.id : token.tenant) === tenantId;
      auditSwitch(switched ? 'SUCCESS' : 'FAILURE', { id: tenantId, name: tenantName }, switched ? undefined : 'not_a_member');
    }
  }
}

function getSessionExpirationSeconds() {
  // 1-hour default chosen as part of the F03 logout-fix work: bounds the
  // replay window for a captured NextAuth cookie even when the user never
  // explicitly logs out (signOut clears the session immediately via the
  // sessionRevocation denylist). Session is sliding — every request
  // rewrites the cookie with a fresh maxAge — so active users stay
  // logged in. Bump via NEXTAUTH_SESSION_EXPIRATION_HOURS / _DAYS for
  // deployments that want a longer idle window.
  let expiration = 60 * 60;
  if (process.env.NEXTAUTH_SESSION_EXPIRATION_DAYS) {
    expiration = parseInt(process.env.NEXTAUTH_SESSION_EXPIRATION_DAYS) * 24 * 60 * 60;
  } else if (process.env.NEXTAUTH_SESSION_EXPIRATION_HOURS) {
    expiration = parseInt(process.env.NEXTAUTH_SESSION_EXPIRATION_HOURS) * 60 * 60;
  }
  return expiration;
}

function getSessionUpdateSeconds() {
  // updateAge is the sliding-window rotation threshold — NextAuth re-issues
  // the JWT (fresh iat, exp = now + maxAge) whenever /api/auth/session sees
  // a token older than this. MUST be strictly less than maxAge or rotation
  // never fires before the cookie dies. The prior 1h/1h pairing (updateAge
  // equal to the F03 maxAge=1h default) was the "logged out after 1h even
  // while active" bug: no /api/auth/session hit ever satisfied `age >
  // updateAge` before the cookie's own exp caught up. 15 min pairs with
  // the 1h maxAge from getSessionExpirationSeconds() — useSession polls
  // faster than that, so active users effectively never expire.
  let expiration = 15 * 60;
  if (process.env.NEXTAUTH_SESSION_UPDATE_MINUTES) {
    expiration = parseInt(process.env.NEXTAUTH_SESSION_UPDATE_MINUTES) * 60;
  } else if (process.env.NEXTAUTH_SESSION_UPDATE_HOURS) {
    expiration = parseInt(process.env.NEXTAUTH_SESSION_UPDATE_HOURS) * 60 * 60;
  } else if (process.env.NEXTAUTH_SESSION_UPDATE_DAYS) {
    expiration = parseInt(process.env.NEXTAUTH_SESSION_UPDATE_DAYS) * 24 * 60 * 60;
  }
  return expiration;
}

// How stale a session's baked-in dynamic-RBAC grant set may get before the jwt
// callback re-resolves it from the database. Bounds two things: how long a
// revoked grant (or a CUSTOM_ROLES switch flipped off) keeps being honored by the
// gateway, and how long a newly granted permission takes to appear without a
// re-login. Small enough to be operationally sane, large enough that the
// /api/auth/session poll doesn't turn into a per-minute RPC per tab.
const PERMISSIONS_REFRESH_MS = 5 * 60 * 1000;

// Built-in roles are baked into the token at sign-in and on a tenant switch, and
// were never read again, so a demoted or removed admin kept the old roles for as
// long as the session lived — and sessions slide. The gateway admits on them, and
// so do services that take the forwarded x-user-roles without asking the database
// (the AI Gateway's settings and request-body reads, ticket-server's integration
// settings, notifications-server's rules). Re-read them on the grants' cadence,
// with the lookup and row mapping a tenant switch uses. A failed lookup keeps the
// current roles: an outage must not strip everyone's access, and a throw here
// would reach the callback's catch, which ends the session. A super-admin session
// is left as it is: its tenant roles were synthesized on the switch.
async function refreshTenantRoles(token: JWT): Promise<void> {
  const email = token.email as string | undefined;
  const tenantId = (token.tenant as { id?: string } | undefined)?.id;
  if (!email || !tenantId || token.isSuperAdmin || token.isSuperAdminReadonly) return;
  try {
    const response = await listUserTenantRoles(email, tenantId);
    if (!response || response.errored) return;
    const roles: string[] = [];
    const accountIds: string[] = [];
    const readOnlyAccountIds: string[] = [];
    const namespacedAccountIds: string[] = [];
    const namespacedReadOnlyAccountIds: string[] = [];
    const k8sNamespaces: Record<string, string[]> = {};
    // No tenant filter: the lookup already returns only this tenant's rows, and
    // blanks entity_id on tenant rows, which the filter would then drop.
    adapterUserUpdateDataOnUserRoles(
      response.data,
      roles,
      accountIds,
      readOnlyAccountIds,
      namespacedAccountIds,
      namespacedReadOnlyAccountIds,
      k8sNamespaces
    );
    token.roles = [...new Set(roles)];
    token.accountIds = [...new Set(accountIds)];
    token.readOnlyAccountIds = [...new Set(readOnlyAccountIds)];
    token.namespacedAccountIds = [...new Set(namespacedAccountIds)];
    token.namespacedReadOnlyAccountIds = [...new Set(namespacedReadOnlyAccountIds)];
    token.k8sNamespaces = k8sNamespaces;
  } catch (err) {
    console.error('refreshTenantRoles: keeping the current roles', err);
  }
}

// Account-bound grants per account for users holding any `scoped:` key, for the
// UI's per-account gates (hasGrantOnAccount in @lib/auth). Served in the session
// JSON, never stored in the token: a role bound to many accounts would otherwise
// grow the cookie with every account. Cached per (user, tenant) for
// PERMISSIONS_REFRESH_MS, the same staleness the token's own keys have. A failed
// lookup serves an empty map, so per-account gates answer false, and is cached
// for BOUND_GRANTS_FAILURE_TTL_MS so an outage doesn't add a failing call to
// every session poll.
const BOUND_GRANTS_FAILURE_TTL_MS = 30 * 1000;
const BOUND_GRANTS_CACHE_MAX = 1000;
const _boundGrantsCache = new Map<string, { expires: number; grants: Record<string, string[]> }>();

async function boundGrantsFor(userId: string, tenantId: string): Promise<Record<string, string[]>> {
  const key = `${userId}:${tenantId}`;
  const now = Date.now();
  const hit = _boundGrantsCache.get(key);
  if (hit && now < hit.expires) return hit.grants;
  const resolved = await resolveUserCustomPermissions(userId, tenantId);
  const grants = resolved.enabled ? resolved.boundGrants : {};
  if (_boundGrantsCache.size >= BOUND_GRANTS_CACHE_MAX) {
    for (const [k, v] of _boundGrantsCache) {
      if (now >= v.expires) _boundGrantsCache.delete(k);
    }
    // Still full: drop the oldest insertion so the map stays bounded.
    if (_boundGrantsCache.size >= BOUND_GRANTS_CACHE_MAX) _boundGrantsCache.delete(_boundGrantsCache.keys().next().value!);
  }
  _boundGrantsCache.delete(key);
  _boundGrantsCache.set(key, { expires: now + (resolved.enabled ? PERMISSIONS_REFRESH_MS : BOUND_GRANTS_FAILURE_TTL_MS), grants });
  return grants;
}

export const authOptions: NextAuthOptions = {
  adapter: GQLAdapter(),
  session: {
    strategy: 'jwt',
    maxAge: getSessionExpirationSeconds(),
    updateAge: getSessionUpdateSeconds(),
  },
  providers: providers,
  callbacks: {
    async jwt({ token, user, account: oauthAccount, trigger, session }) {
      // With super admin off, a session minted as super admin is ended
      // before anything runs for it. Thrown outside the try below so NextAuth
      // clears the cookie and answers with no session, which sends the browser to
      // sign-in; returning {} would leave an empty session the client still
      // treats as signed in. Sign-in never carries the claim: the enricher is off.
      if (restrictSuperAdmin(token) === null) {
        throw new Error('super admin is disabled: ending a super-admin session');
      }
      try {
        // Server-side revocation gate. NextAuth's stateless JWT strategy
        // means a captured cookie survives logout until natural expiry on
        // its own; this hook reads the sessionRevocation denylist and
        // wipes the token if the user signed out (or their session was
        // revoked) after this cookie was issued. Runs only on subsequent
        // requests (not on signIn — `user` / `oauthAccount` populated
        // means a fresh login that creates a brand-new iat anyway).
        // Returning {} on a hit means NextAuth re-encodes the cookie with
        // an empty payload, so even subsequent /api/auth/session refreshes
        // can't restore claims from the revoked cookie.
        if (!user && !oauthAccount && token?.id && typeof token.iat === 'number') {
          const revoked = await isSessionRevoked(String(token.id), null, token.iat);
          if (revoked) {
            return {};
          }
        }

        // A bee account (an AI worker) never gets a session, whichever provider
        // asserted it. This is the one place every NextAuth sign-in passes before
        // a token exists; SAML and API keys mint theirs elsewhere and check there.
        if (user && (await isBeeUsername(user.email))) {
          console.warn('[auth] refusing a session for a bee account');
          recordLoginAudit({
            status: 'FAILURE',
            userId: user.id,
            email: user.email ?? undefined,
            provider: oauthAccount?.provider,
            reason: 'bee_account',
          });
          return {};
        }

        //firsttime login flow for email
        if (oauthAccount?.provider === 'email' || oauthAccount?.provider === 'credentials' || oauthAccount?.provider === 'ldap') {
          await jwtUpdateTokenForCredentialToken(token, user, oauthAccount, trigger, session);
        }
        if (oauthAccount) {
          await jwtUpdateTokenForOAuth(token, user, oauthAccount, trigger, session);
        }

        if (user) {
          token.id = user.id;
          token.accountIds = token.accountIds ?? (user as NudgebeeUser).accountIds;
          token.readOnlyAccountIds = token.readOnlyAccountIds ?? (user as NudgebeeUser).readOnlyAccountIds;
          token.namespacedAccountIds = token.namespacedAccountIds ?? (user as NudgebeeUser).namespacedAccountIds;
          token.namespacedReadOnlyAccountIds = token.namespacedReadOnlyAccountIds ?? (user as NudgebeeUser).namespacedReadOnlyAccountIds;
          token.k8sNamespaces = token.k8sNamespaces ?? (user as NudgebeeUser).k8sNamespaces;
          token.hasMultipleTenantAccess = (user as NudgebeeUser).hasMultipleTenantAccess;
          // `user` is only set on the request that completes a sign-in (see
          // the audit-log comment below), so this timestamp marks a real,
          // server-verified authentication — not a client-supplied flag.
          // session()'s justSignedIn exposes a short window after it, read
          // once by the account-tenant gate to allow a silent tenant switch
          // only right after login, never for an already-open session.
          token.signedInAt = Date.now();

          // Optional deployment-side token enrichment (registered via
          // registerTokenEnricher; default is a no-op).
          const userId = (user?.id || token?.id || token?.sub) as string;
          await enrichAuthToken(token as Record<string, unknown>, userId);

          // Dynamic-RBAC: resolve the user's custom-role grants for the active
          // tenant and bake them into the token so the gateway gate can check
          // them without a per-request DB hit. token.tenant is set by the
          // jwtUpdateTokenFor* helpers above. `customRolesEnabled` carries the
          // tenant's CUSTOM_ROLES feature state so the UI can tell "feature off"
          // (keep the built-in-role behavior untouched) from "no grants held".
          const resolved = await resolveUserCustomPermissions(userId, (token.tenant as any)?.id);
          token.permissions = resolved.permissions;
          token.customRolesEnabled = resolved.enabled;
          token.permissionsResolvedAt = Date.now();
        }
        await jwtUpdateTokenOnUpdateTrigger(token, session, trigger);
        // Tenant switch changes the effective grant set — re-resolve.
        if (trigger === 'update' && token.id && (token.tenant as any)?.id) {
          const reresolved = await resolveUserCustomPermissions(token.id as string, (token.tenant as any).id);
          token.permissions = reresolved.permissions;
          token.customRolesEnabled = reresolved.enabled;
          token.permissionsResolvedAt = Date.now();
        } else if (!user && token.id && (token.tenant as any)?.id) {
          // Bounded refresh on an existing session. Grants and the CUSTOM_ROLES
          // switch itself live in the database, but the gateway reads them off the
          // JWT — without this they would be frozen at login, so a revoked grant
          // (or the whole feature being turned off) would keep working for as long
          // as the user stayed signed in, and a newly granted one would need a
          // re-login. Rate-limited to PERMISSIONS_REFRESH_MS because this callback
          // also runs on every /api/auth/session poll.
          const resolvedAt = typeof token.permissionsResolvedAt === 'number' ? token.permissionsResolvedAt : 0;
          if (Date.now() - resolvedAt > PERMISSIONS_REFRESH_MS) {
            const refreshed = await resolveUserCustomPermissions(token.id as string, (token.tenant as any).id);
            token.permissions = refreshed.permissions;
            token.customRolesEnabled = refreshed.enabled;
            await refreshTenantRoles(token);
            token.permissionsResolvedAt = Date.now();
          }
        }
        // With super admin off, drop super-admin role strings.
        const restricted = restrictSuperAdmin(token);
        if (user && restricted) {
          // `user` is only set on the request that completes a sign-in, after the
          // tenant and grants above are final.
          const tenant = token.tenant as { id?: string; name?: string } | undefined;
          recordLoginAudit({
            status: 'SUCCESS',
            userId: token.id as string,
            email: (token.email as string) ?? user.email ?? undefined,
            tenantId: tenant?.id,
            tenantName: tenant?.name,
            provider: oauthAccount?.provider,
            isSuperAdmin: token.isSuperAdmin || token.isSuperAdminReadonly ? true : undefined,
          });
        }
        return restricted ?? {};
      } catch (error) {
        console.log('jwt, unable to handle jwt token ', error);
      }
      return {};
    },
    async session({ session, token }) {
      // this will expose tokens on session api causing possible security issue, for now disablig it
      try {
        const nudgeBeeSession = session as NudgebeeSession;
        if (token) {
          nudgeBeeSession.roles = (token.roles as string[]) ?? [];
          nudgeBeeSession.tenant = { name: (token.tenant as any)?.name, id: (token.tenant as any)?.id };
          nudgeBeeSession.accountIds = [];
          if (token.accountIds) {
            nudgeBeeSession.accountIds = token.accountIds as string[];
          }
          nudgeBeeSession.readOnlyAccountIds = [];
          if (token.readOnlyAccountIds) {
            nudgeBeeSession.readOnlyAccountIds = token.readOnlyAccountIds as string[];
          }
          nudgeBeeSession.namespacedAccountIds = [];
          if (token.namespacedAccountIds) {
            nudgeBeeSession.namespacedAccountIds = token.namespacedAccountIds as string[];
          }
          nudgeBeeSession.namespacedReadOnlyAccountIds = [];
          if (token.namespacedReadOnlyAccountIds) {
            nudgeBeeSession.namespacedReadOnlyAccountIds = token.namespacedReadOnlyAccountIds as string[];
          }
          nudgeBeeSession.k8sNamespaces = {};
          if (token.k8sNamespaces) {
            nudgeBeeSession.k8sNamespaces = token.k8sNamespaces;
          }
          nudgeBeeSession.hasMultipleTenantAccess = !!token.hasMultipleTenantAccess;
          nudgeBeeSession.justSignedIn = typeof token.signedInAt === 'number' && Date.now() - token.signedInAt < JUST_SIGNED_IN_WINDOW_MS;
          nudgeBeeSession.permissions = (token.permissions as string[]) ?? [];
          nudgeBeeSession.customRolesEnabled = !!token.customRolesEnabled;
          nudgeBeeSession.boundGrants = {};
          if (token.id && (token.tenant as any)?.id && nudgeBeeSession.permissions.some((p) => p.startsWith('scoped:'))) {
            nudgeBeeSession.boundGrants = await boundGrantsFor(token.id as string, (token.tenant as any).id);
          }
        }
        const licenseDetails = await getLicenseDetails();
        nudgeBeeSession.tier = licenseDetails.tier;

        nudgeBeeSession.error = token.error as string;
        nudgeBeeSession.appVersion = process.env.NEXT_PUBLIC_APP_VERSION;
        // Read per request (this callback runs server-side on every session
        // fetch), so flipping the pod's env takes effect without a rebuild or a
        // re-login. Mirrors how /optimise reads the same var.
        nudgeBeeSession.uiFeatures = {
          llmGateway: process.env.UI_ENABLE_LLM_GATEWAY === 'true',
          setupCenter: process.env.UI_ENABLE_SETUP_CENTER === 'true',
          diagnostics: process.env.DIAGNOSTICS_ENABLED === 'true',
        };
        nudgeBeeSession.isSuperAdmin = !!token.isSuperAdmin;
        nudgeBeeSession.isSuperAdminReadonly = !!token.isSuperAdminReadonly;
        if (typeof token.idpLogoutPath === 'string') {
          nudgeBeeSession.idpLogoutPath = token.idpLogoutPath;
        }

        // EE bundles attach their session-only fields via this hook.
        // No-op in OSS extractions where the EE init-server is stripped.
        await enrichSession(nudgeBeeSession as unknown as Record<string, unknown>, token as unknown as Record<string, unknown>);

        // update user access time (skip for super admin - no trace, throttle to once per 5 min per user)
        if (!token.isSuperAdmin && !token.isSuperAdminReadonly) {
          cleanupUserAccessCache();
          const userKey = `${nudgeBeeSession.user?.email}:${(token.tenant as any)?.id}`;
          const now = Date.now();
          const lastUpdate = _userAccessUpdateCache.get(userKey) ?? 0;
          if (now - lastUpdate > USER_ACCESS_THROTTLE_MS) {
            _userAccessUpdateCache.set(userKey, now);
            try {
              await updateUserAccountAccessedByUsername(nudgeBeeSession.user?.email ?? '', (token.tenant as any)?.id);
            } catch (err) {
              // Roll back throttle entry so the write is retried next session
              if (lastUpdate > 0) {
                _userAccessUpdateCache.set(userKey, lastUpdate);
              } else {
                _userAccessUpdateCache.delete(userKey);
              }
              console.log('unable to update user access time ', err);
            }
          }
        }
        return nudgeBeeSession;
      } catch (error) {
        console.log('session, unable to get session ', error);
      }
      return { expires: new Date(1970, 1, 1).toISOString() };
    },
    async redirect({ url, baseUrl }) {
      if (url.startsWith('/')) {
        // Allows relative callback URLs
        return `${baseUrl}${url}`;
      } else if (url == baseUrl + '/') {
        return baseUrl;
      }
      try {
        const parsedUrl = new URL(url);
        if (parsedUrl.searchParams.has('callbackUrl')) {
          let callbackUrl = parsedUrl.searchParams.get('callbackUrl') as string;
          callbackUrl = decodeURIComponent(callbackUrl);
          if (callbackUrl.startsWith('/')) {
            // Allows relative callback URLs
            return `${baseUrl}${callbackUrl}`;
          }
          // Reject fully-qualified callbackUrls whose origin does not match
          // baseUrl — otherwise an attacker can craft a signin URL that
          // bounces the victim to an external host after authentication
          // (phishing or, depending on OAuth response_mode, leak of code
          // / id_token to the attacker host).
          try {
            const parsedCallback = new URL(callbackUrl);
            if (parsedCallback.origin === baseUrl) {
              return callbackUrl;
            }
          } catch {
            // fall through to baseUrl below
          }
          return baseUrl;
        }
        if (parsedUrl.origin === baseUrl && !url.endsWith('/signin')) {
          return url;
        }
      } catch {
        console.log('redirect called, invalid url', url);
        return baseUrl;
      }
      return baseUrl;
    },
    async signIn({ user, account, email, profile }) {
      console.log('signIn called', user, account, email);
      if (user?.email) {
        user.email = user.email.toLowerCase();
      }
      const refuse = (reason: string) => {
        recordLoginAudit({
          status: 'FAILURE',
          email: user?.email ?? undefined,
          provider: account?.provider,
          reason,
          emailUnverified: reason === 'email_unverified',
        });
        return false;
      };
      // Recorded like any refusal, then thrown so NextAuth sends the user to
      // the "Account suspended" page instead of a generic "Access denied".
      const refuseSuspended = (): never => {
        refuse('user_suspended');
        throw new Error('User Account is suspended');
      };
      if (shouldRejectUnverifiedOAuthEmail({ user, account, profile })) {
        console.warn('Refusing OAuth sign-in: IdP reports the email as unverified and the IdP account is not linked yet', {
          provider: account?.provider,
        });
        return refuse('email_unverified');
      }
      if (
        (account?.provider === 'email' || account?.provider === 'credentials' || account?.provider === 'ldap' || account?.provider === 'teleport') &&
        user?.email
      ) {
        const userList = await getUserByUsername({ username: user?.email, fetchRoles: false, fetchAccounts: true, fetchGroups: true });
        let userAccount = null;
        if (userList.data && userList.data.users.length > 0) {
          userAccount = userList.data.users[0];
          if (userAccount.status !== 'suspended') {
            return true;
          }
          return refuseSuspended();
        }
        return refuse('user_not_found');
      } else if (account?.type === 'oauth' && user?.email) {
        // The linked account already says suspended: refuse before the lookup below,
        // which can fail and fall through to tenant onboarding.
        if ((user as NudgebeeUser).status === 'suspended') {
          return refuseSuspended();
        }
        const userList = await getUserByUsername({ username: user?.email, fetchRoles: false, fetchAccounts: false, fetchGroups: true });
        const domainOfUser = user?.email?.split('@')?.[1] || '';
        let tenantId = '';
        let tenantAttrs = [];
        if (domainOfUser) {
          tenantAttrs = await getTenantAttributes();
          if (tenantAttrs && tenantAttrs?.length > 0) {
            const allowedDomainsArr = tenantAttrs.filter((f: any) => f.name === 'allowed_domains');
            for (const allowedDomains of allowedDomainsArr) {
              if (allowedDomains.value) {
                try {
                  const allowedDomainsList = JSON.parse(allowedDomains.value);
                  if (Array.isArray(allowedDomainsList) && allowedDomainsList.includes(domainOfUser)) {
                    tenantId = allowedDomains.tenant_id;
                    break; // stop at the first match
                  }
                } catch (e) {
                  console.log('Failed to parse allowedDomain -', e, allowedDomains);
                }
              }
            }
          }
        }
        if (userList?.data?.users?.length > 0) {
          const userAccount = userList.data.users[0];
          if (userAccount.status !== 'suspended') {
            await onReturningOAuthSignIn(user);
            return true;
          }
          // If user is suspended, sign in should fail.
          return refuseSuspended();
        }
        const unknownHandled = await onUnknownOAuthSignIn({ user, account });
        if (unknownHandled) {
          return true;
        }
        if (tenantId) {
          try {
            const defaultRole = tenantAttrs.find((f: any) => f.name == 'auth_default_role' && f.tenant_id == tenantId);
            const newUser = await onboardUser({
              username: user.email,
              display_name: user.name || user.email.split('@')[0],
              status: 'active',
              ...(defaultRole?.value && { role: defaultRole.value }),
              tenant_id: tenantId,
            });

            if (newUser.errors) {
              console.error('Error onboarding new user via tenant routing:', newUser.errors);
              return refuse('onboarding_failed');
            }

            if (newUser.data?.id && account) {
              const linkResponse = await createUserAuthAccount({
                user: newUser.data.id,
                provider: account.provider?.replaceAll('-', '_') || '',
                provider_type: account.type || '',
                account_id: account.providerAccountId || '',
                name: account.provider?.replaceAll('-', '_') || '',
                status: 'active',
                accessed_at: new Date().toISOString(),
              });

              if (linkResponse.errors) {
                console.error('Error linking OAuth account to new saas user:', linkResponse.errors);
                return refuse('onboarding_failed');
              }
              user.id = newUser.data.id;
              console.log('Successfully onboarded and linked saas account', { email: user.email });
              return true; // Successfully onboarded and linked
            }
            console.error('Failed to get new user ID or account details after saas onboarding.');
            return refuse('onboarding_failed');
          } catch (e) {
            console.error('Exception during new user onboarding or account linking:', e);
            return refuse('onboarding_failed');
          }
        } else {
          console.log('User not found and no tenant routing matched. Self-onboarding via OAuth is disabled.', { email: user.email });
          return refuse('user_not_allowed');
        }
      }
      return refuse('sign_in_refused');
    },
  },
  events: {
    signIn: async (message) => {
      if (message.user) {
        const nudgeBeeUser = message.user as NudgebeeUser;
        // Skip login tracking for super admin (no trace), only while super admin is on
        const superAdminRole = nudgeBeeUser.id && isSuperAdminAccessEnabled() ? await getUserSuperAdminRole(nudgeBeeUser.id) : null;
        if (!superAdminRole && nudgeBeeUser.userAccountId) {
          await updateUserAccountAccessed(nudgeBeeUser.userAccountId, nudgeBeeUser.tenant?.id);
        }
      }
    },
    signOut: async (message) => {
      // Insert a user-wide row in the sessionRevocation denylist so every
      // JWT for this user with iat < now is rejected on its next replay.
      // Covers the captured-cookie / captured-Bearer attack the F03 pentest
      // exposed.
      //
      // jti-less (user-wide) is the right shape here: it kills every
      // outstanding cookie/Bearer for this user in one row, including
      // tokens this user holds on other devices. expires_at = now + max
      // NextAuth session lifetime — by then any in-flight token is dead.
      const tokenLike = (message as { token?: { id?: unknown; sub?: unknown } }).token;
      const userId = (tokenLike?.id ?? tokenLike?.sub) as string | undefined;
      if (userId) {
        const expiresAtSec = Math.floor(Date.now() / 1000) + getSessionExpirationSeconds();
        try {
          await revokeAllUserSessions(userId, expiresAtSec);
        } catch (err) {
          console.error('signOut: failed to revoke sessions for', userId, err);
          logRevokeFailed('threw');
        }
      } else {
        console.log('signOut called without resolvable user id', message);
      }
    },
  },
  pages: {
    signIn: '/signin',
    verifyRequest: '/auth/verify-request',
    error: '/auth/error',
  },
};

export default (req: NextApiRequest, res: NextApiResponse) => {
  // Protect magic link tokens from email security scanners (SafeLinks, Proofpoint, etc.)
  // Scanners first send HEAD, then follow up with GET using a spoofed browser user-agent.
  // The HEAD guard alone is insufficient — scanners consume the one-time token via GET
  // before the real user clicks. Solution: serve an intermediate HTML page that requires
  // JavaScript execution (which scanners don't do) to proceed to the actual verification.
  if (req.url?.includes('/api/auth/callback/email')) {
    if (req.method === 'HEAD') {
      res.status(200).end();
      return;
    }
    if (req.method === 'GET') {
      const reqUrl = new URL(req.url, `https://${req.headers.host || 'localhost'}`);
      if (!reqUrl.searchParams.has('confirm')) {
        reqUrl.searchParams.set('confirm', '1');
        const confirmUrl = reqUrl.pathname + reqUrl.search;
        res
          .status(200)
          .setHeader('Content-Type', 'text/html')
          .setHeader('Cache-Control', 'no-store, no-cache, must-revalidate, private')
          .setHeader('Pragma', 'no-cache').send(`<!DOCTYPE html>
<html><head><meta charset="utf-8"><title>Verifying...</title></head>
<body><p>Verifying your login...</p>
<script>window.location.replace("${confirmUrl}");</script>
<noscript><p><a href="${confirmUrl}">Click here to continue login</a></p></noscript>
</body></html>`);
        return;
      }
    }
  }

  // special handling for teleport self login
  if (req.url && req.headers?.['teleport-jwt-assertion'] && process.env.TELEPORT_ENABLED == 'true' && process.env.TELEPORT_SSO_ENABLED == 'true') {
    let pathname = req.url;
    if (pathname.startsWith('http://') || pathname.startsWith('https://')) {
      const url = new URL(pathname);
      pathname = url.pathname;
    } else {
      pathname = pathname.split('?')[0];
    }
    if (pathname === '/api/auth/signin') {
      res.redirect('/api/auth/signin/teleport');
      return;
    }
  }
  // Audit events raised in the NextAuth callbacks read the client address from here.
  return runWithAuthRequest(req, () => NextAuth(req, res, authOptions));
};
