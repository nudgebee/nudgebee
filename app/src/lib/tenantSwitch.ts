// Shared by SwitchTenant.jsx's manual modal and the automatic account-tenant
// gate (useAccountTenantAccess.ts) — both end a tenant switch the same way:
// update the session, then a hard reload (required by tabTenant.ts's tab-pin
// invariant — nothing in React state survives it).
import { announceTenantSwitch, beginTenantSwitch, type TenantRef } from '@lib/tabTenant';
import { TENANT_SWITCH_FLAG } from '@lib/tenantSwitchOverlay';
import cache from '@lib/cache';

// Where the post-switch hard reload should land — the current page's own
// canonical URL, not a fixed route.
//
// Deliberately NOT derived by reading window.location at switch time: /vm,
// /cloud-account/details/*, and /kubernetes/details/* all sync their own
// `accountId` into the visible URL via shallow routing (router.replace with
// shallow: true), so a live window.location read can reflect query state
// accumulated across earlier shallow updates rather than the page's current
// canonical identity — the previously-unexplained "adding previous
// accountIds" bug SwitchTenant.jsx used to dodge with a fixed-route redirect.
// Those pages call setTenantSwitchRedirectTarget with their own known,
// authoritative URL instead of leaving it to be inferred here.
let _redirectTarget: string | null = null;

export function setTenantSwitchRedirectTarget(url: string | null) {
  _redirectTarget = url;
}

export function getTenantSwitchRedirectTarget(): string {
  if (_redirectTarget) {
    return _redirectTarget;
  }
  if (typeof window !== 'undefined') {
    return window.location.pathname + window.location.search + window.location.hash;
  }
  return '/ask-nudgebee';
}

// Loosely typed on purpose: `update` is next-auth/react's useSession().update,
// whose return type is the library's own Session — narrowing the signature
// to just the field this function reads would hit TS's "no properties in
// common" weak-type check, so `unknown` it is (see authHooks.ts's SessionLike
// for the same avoid-importing-NudgebeeSession reasoning, same conclusion).
type SessionUpdateFn = (data?: unknown) => Promise<unknown>;

// Performs the switch (session update + reload). Throws on failure, leaving
// UI state/loading flags to the caller — only the sessionStorage flag (which
// a never-fired reload would otherwise leave stuck for an unrelated future
// page load) is this function's own responsibility to unwind.
//
// `redirectTo`, when passed, overrides getTenantSwitchRedirectTarget()
// entirely. Callers that have VERIFIED the target tenant actually owns the
// account on the current page (the post-login auto-switch and the
// AccountGuard banner's own "Switch Tenant" button — both via
// accounts_check_tenant_access) can omit it and keep landing on the current
// URL. A caller that can't make that guarantee — the plain header-menu
// "Switch Tenant" picker, which lets you pick ANY tenant — must pass an
// explicit neutral target instead: preserving the URL there would carry a
// foreign account into a tenant that may not own it either, reproducing the
// very "account isn't in your tenant" banner the switch was meant to escape.
export async function performTenantSwitch(update: SessionUpdateFn, sessionData: unknown, tenantName: string, redirectTo?: string): Promise<void> {
  // Before the session changes: this tab's in-flight requests must not be
  // refused as stale, and it must not raise the other-tab banner on itself.
  beginTenantSwitch();
  // Read by `TenantSwitchOverlay` on the page the reload below lands on —
  // nothing in this function's own state survives a hard navigation. Set it
  // before the session update starts, not just before the reload, so a slow
  // `update()` is covered too, not only the reload itself.
  try {
    sessionStorage.setItem(TENANT_SWITCH_FLAG, '1');
  } catch {
    // Storage blocked (private mode, locked-down browser): the switch still
    // works, it just won't get the masking overlay on the other side.
  }
  try {
    const next = (await update({ ...(sessionData as object), tenantName })) as { tenant?: TenantRef } | null | undefined;
    announceTenantSwitch(next?.tenant);
    cache.clear();
    const target = redirectTo ?? getTenantSwitchRedirectTarget();
    // Assigning location.href to the URL that's ALREADY current is not
    // guaranteed to force a real navigation — some browsers treat it as a
    // no-op, unlike location.reload(). Landing back on the same page (our
    // whole reason for not using a fixed route like /ask-nudgebee anymore)
    // makes that the common case, not an edge case: silently not reloading
    // here leaves the pre-switch page (and its already-populated account
    // list / React state) mounted, showing the old tenant's data under the
    // new tenant's cookie until a manual refresh.
    if (target === window.location.pathname + window.location.search + window.location.hash) {
      window.location.reload();
    } else {
      window.location.href = target;
    }
  } catch (err) {
    // The reload above never fires, so nothing will ever read (and clear)
    // the flag — leaving it set would mask a future, unrelated page load.
    try {
      sessionStorage.removeItem(TENANT_SWITCH_FLAG);
    } catch {
      // ignore
    }
    throw err;
  }
}
