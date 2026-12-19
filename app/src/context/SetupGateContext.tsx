import * as React from 'react';
import { useRouter } from 'next/router';
import { useSession } from 'next-auth/react';
import apiAccount from '@api1/account';
import apiKubernetes1 from '@api1/kubernetes1';
import { fetchSetupCompleted } from '@lib/onboarding/setupCompleted';
import { AGENT_CONNECTED } from '@components/integrations/pendingAgentInstall';
import { accountRowState, type OnboardingAccount } from '@lib/onboardingReadiness';

/**
 * Holds a tenant that has not explicitly finished onboarding on the Setup
 * Center, and lets everyone else straight through. Mounted once in
 * `_app.tsx`, above `PageLayout`, so the lookup runs once per session
 * rather than once per page.
 *
 * **The rule: locked until the tenant attribute `setup_completed` reads
 * `'true'`, open forever after.** That attribute is set exactly once, by
 * `SetupCenter`'s "Go to dashboard" button, via the same
 * `tenant_attribute_upsert` RPC action `TenantSettings` already uses for
 * every other tenant-scoped setting — read back here through
 * `tenant_attributes_v2`, tenant-scoped automatically by the query engine
 * (no `tenant_id` passed from the client). Persisted server-side (not
 * component state, not the session) so the lock survives a reload, a new
 * tab, or the admin coming back three days later having connected one
 * account and nothing else — see #9.
 *
 * **One exception: a tenant that was set up before and has since lost a
 * connection is not locked (#44698).** If an account was added more than
 * `AGENT_GRACE_MS` ago and is not connected now, and its own status does not
 * say it is still connecting (its agent dropped, it was deactivated, it is
 * failing), the tenant counts as past onboarding even without
 * `setup_completed` — which a tenant can lack after finishing, e.g. one whose
 * "Go to dashboard" save failed back when that still let the user in for that
 * tab alone (it now waits for the save; see `SetupCenter`'s handler).
 * Locking it would be a dead end: "Go to dashboard" needs a connected
 * account, so the tenant could neither leave `/setup` nor use the product
 * until the account was fixed. The setup-progress banner on Nubi and Home
 * still flags the account to admins.
 *
 * **Update — this used to unlock the moment any account stopped being
 * `partial` (actively connecting).** `hasConnectedAccount`/`blocksGate`
 * below still compute exactly that signal — `accountRowState`'s own
 * per-row check, the same one `accountEvaluator` uses for the Setup Center
 * card and `Go to dashboard`'s own enabled state — but `locked` no longer
 * reads it. Reversed deliberately, from watching it live: connecting a
 * single account (e.g. one K8s cluster) unlocked the entire nav and sent
 * people wandering off before Telemetry, Notifications, or Alerts were
 * ever touched, then back-navigating into a half-finished `/setup` threw
 * "No integration selected" (`router.query` not yet hydrated). Locking on
 * an explicit, persisted "done" instead of a live, bouncing account count
 * closes both at once. `hasConnectedAccount` stays exposed and still feeds
 * `canGoToDashboard`-style "is there anything real to look at" checks —
 * only what unlocks the *nav* changed.
 *
 * **A pre-existing tenant is never retroactively locked by this.** The
 * migration that shipped alongside this change backfills `setup_completed
 * = 'true'` for every tenant that existed before it ran (see
 * `api-server/migrations/migrations/app/*_backfill_setup_completed_attr.up.sql`).
 * Only a tenant created after that backfill starts out genuinely locked.
 *
 * Two properties still matter most when editing this file:
 *
 * - **Locking requires positive evidence.** Anything unknown — a failed
 *   lookup, a session that has not resolved — leaves the product open.
 *   Wrongly unlocking shows someone an empty dashboard they can navigate
 *   out of; wrongly locking takes a paying customer's product away. An
 *   agent-health lookup that itself fails falls back to trusting `status`
 *   alone (`accountRowState`'s own contract), the same as everywhere else
 *   that lookup is used, rather than stranding every K8s or self-hosted row
 *   at `partial`.
 * - **A non-admin reaches a page here too now, but never a checklist.**
 *   `locked` used to also require `canManageSetup`, on the theory that
 *   holding someone on a page whose only exit is an action they lack
 *   permission for is a trap with no exit. Reversed after a live report: a
 *   non-admin on a genuinely unconfigured tenant landed on an ordinary page
 *   (the demo account's mock data, same as anyone else) with nothing telling
 *   them the tenant had never been set up, or who to ask. `SetupCenter`
 *   itself is what keeps the original trap concern from actually recurring —
 *   it branches on `canManageSetup` (still exposed below) and gives a
 *   non-admin one line saying to ask an admin, never the checklist an admin
 *   sees, so nothing here implies an action that isn't theirs to take.
 *   `hasConnectedAccount` is exposed for exactly that branch, so the page's
 *   content and the redirect that sent them there read the same signal.
 *   What this does not fix: once locked, a non-admin has no self-service way
 *   out, and nothing re-checks in the background — if an admin fixes the
 *   tenant a minute later, this non-admin's own tab won't notice until they
 *   reload. Accepted, not fixed here.
 *
 * **`UI_ENABLE_SETUP_CENTER` wraps all of it.** Off: `locked` is always
 * `false` — no redirect, no dimmed rail, no Home progress banner, no account
 * lookup even attempted (nothing to spend a request on). The feature is
 * inert, not merely hidden, so a deployment can run with it off exactly as
 * if it had never shipped. Read straight off the session
 * (`session.uiFeatures.setupCenter`), the same way `canManageSetup` reads
 * `session.roles` directly — not through `isUiFeatureEnabled()`, whose
 * `userData` dependency is populated by `withAuth`, which wraps neither
 * `/setup` nor `/home` (see `canManageSetup`'s own comment below for the
 * identical reasoning). The flag living on the session rather than behind
 * that helper is what makes it readable on the two pages this file actually
 * needs it to work on.
 */

/** The one route a gated tenant may open. */
export const SETUP_ROUTE = '/setup';

/**
 * Where to send a gated tenant who opened `pathname` + `search`. Always
 * `/setup`, except for Google Chat's Connect card link
 * (`/accounts/account-form?cloudProvider=google_chat&space_id=…`, built by
 * notifications-server's `create_gchat_connect_card`): bouncing that to bare
 * `/setup` would drop the space id, and the bind with it. Its query rides
 * along instead, and Setup Center finishes the bind in place.
 */
export const setupRedirectTarget = (pathname: string, search: string): string => {
  if (pathname !== '/accounts/account-form') return SETUP_ROUTE;
  const params = new URLSearchParams(search);
  const spaceId = params.get('space_id');
  if (params.get('cloudProvider') !== 'google_chat' || !spaceId) return SETUP_ROUTE;
  const carried = new URLSearchParams({ cloudProvider: 'google_chat', space_id: spaceId });
  const displayName = params.get('display_name');
  if (displayName) carried.set('display_name', displayName);
  return `${SETUP_ROUTE}?${carried.toString()}`;
};

interface SetupGateValue {
  /** True until the account lookup (and, when there is a K8s row to ask
   * about, the agent-health lookup too), the `setup_completed` tenant
   * attribute lookup, and the session have all resolved. `locked` stays
   * false meanwhile on every page but /setup, so a returning user never sees
   * a flash of locked nav before the far more common unlocked case confirms
   * itself. On /setup it reads true meanwhile — see `locked` below. */
  loading: boolean;
  locked: boolean;
  /** Whether this user may connect accounts and integrations. Read from the
   * session rather than `hasWriteAccess()`, which resolves against a module
   * global only `withAuth` populates — and `withAuth` wraps neither `/setup`
   * nor `/home`, so on the gated page it answers "not an admin" for everyone. */
  canManageSetup: boolean;
  /** `null` while unknown (never a confident zero). No longer what `locked`
   * is built from (see the file doc comment) — exposed so `/setup` can tell
   * a genuinely unconfigured tenant apart from a non-admin just read-only
   * browsing one that already has an account, without computing that a
   * second way. */
  hasConnectedAccount: boolean | null;
  /** The `UI_ENABLE_SETUP_CENTER` deployment flag — see the file doc comment.
   * Exposed so `/setup` and the Home progress banner can stay inert too, not
   * just the redirect. */
  setupCenterEnabled: boolean;
  /** Re-reads accounts (and agent health). Call it after connecting one, or
   * after an agent checks in, so the gate lifts without a page reload. */
  refresh: () => void;
  /** Opens the lock for this tenant right away, once "Go to dashboard" has
   * saved `setup_completed`. Without it the lock keeps its earlier "not
   * completed" read until a reload, so leaving /setup bounced straight back. */
  markSetupCompleted: () => void;
}

const SetupGateContext = React.createContext<SetupGateValue>({
  loading: false,
  locked: false,
  canManageSetup: false,
  hasConnectedAccount: null,
  setupCenterEnabled: false,
  refresh: () => {},
  markSetupCompleted: () => {},
});

type GateResult =
  | {
      data?: {
        all_accounts?: OnboardingAccount[];
      };
    }
  | Error
  | undefined;

type AgentHealthResult =
  | {
      data?: {
        data?: {
          agent?: Array<{ cloud_account_id?: string; status?: string }>;
        };
      };
    }
  | undefined;

/**
 * What counts as an account *row* worth asking about — deliberately more
 * permissive than the Setup Center's own `realAccounts` filter in
 * `onboardingReadiness.ts`, and it has to stay that way. If the card could
 * see an account the gate could not, it would offer a way out on a route
 * the guard bounces straight back — a trap. Keeping this a superset makes
 * that impossible by construction rather than by agreement. Whether a row
 * this admits is actually connecting, connected, or deactivated is
 * `accountRowState`'s question, not this one.
 *
 * - A *deactivated* account still counts as a row to ask about — see the
 *   file doc comment above for why that still opens the gate.
 * - The demo account cannot reach this list — it is a client-side mock
 *   appended by `apiHome.getCloudAccounts`, while these rows come from
 *   `cloud_accounts`, whose `id` is a uuid column. The check is cheap
 *   insurance, not the safeguard; drop it when the demo account goes.
 */
const countsAsAccountRow = (a?: OnboardingAccount | null): boolean => !!a && a.id !== 'demo' && a.status !== 'deleted';

/**
 * How long a K8s/self-hosted account gets the benefit of the doubt that its
 * agent is still mid-install, not actually down. Mayank Pande's review
 * finding: an *established* tenant whose only account is a cluster, hit by a
 * real agent outage later, used to get walled onto `/setup` for the
 * duration — exactly when they'd most want the rest of the app. An account
 * old enough that a normal install would long since have finished is far
 * more likely a working tenant hit by a live blip than one still being set
 * up, and the file's own rule is to lock only on positive evidence of
 * "still setting up" (see the doc comment above: wrongly locking costs more
 * than wrongly unlocking). A day is generous enough that a genuinely fresh,
 * still-in-progress install is never cut off early.
 */
const AGENT_GRACE_MS = 24 * 60 * 60 * 1000;

const isEstablished = (a: OnboardingAccount): boolean => {
  const createdAt = a.created_at ? Date.parse(a.created_at) : NaN;
  // Unknown age defaults to "just added", the safer side of this check —
  // a row with no (or unparseable) `created_at` still gates like it always
  // has, rather than a missing field being what unlocks the nav early.
  if (Number.isNaN(createdAt)) return false;
  return Date.now() - createdAt > AGENT_GRACE_MS;
};

/**
 * Whether this row's current state is actual evidence of "still connecting",
 * worth holding the gate shut for. `accountRowState` alone can't tell two
 * different `partial` causes apart: a row still `pending`/`connecting` on
 * `status` itself (always blocks, any age), versus a `done`-on-status row
 * the live agent-health check alone demoted (blocks only while the account
 * is still young enough to plausibly be mid-install — see `isEstablished`).
 * Calling `accountRowState` a second time with no agent-health input isolates
 * which case this is, without needing a second definition of either state.
 */
const blocksGate = (a: OnboardingAccount, agentConnected: Record<string, boolean> | undefined): boolean => {
  if (accountRowState(a, agentConnected) !== 'partial') return false;
  const demotedByAgentHealthAlone = accountRowState(a, null) !== 'partial';
  return !demotedByAgentHealthAlone || !isEstablished(a);
};

/**
 * An account that was set up and has since dropped, as opposed to one still
 * being installed: older than `AGENT_GRACE_MS`, not connected now, and not
 * still connecting by its own status. One of these keeps a tenant without
 * `setup_completed` unlocked — see the file doc comment's exception (#44698).
 */
const droppedAfterSetup = (a: OnboardingAccount, agentConnected: Record<string, boolean> | undefined): boolean =>
  isEstablished(a) && accountRowState(a, agentConnected) !== 'done' && !blocksGate(a, agentConnected);

export const SetupGateProvider = ({ children }: { children: React.ReactNode }): React.ReactElement => {
  const router = useRouter();
  const { data: session, status: sessionStatus } = useSession();
  const [accountsLoading, setAccountsLoading] = React.useState(true);
  /** `null` means "we do not know" — a failed lookup, never a confident zero. */
  const [hasConnectedAccount, setHasConnectedAccount] = React.useState<boolean | null>(null);
  /** `null` means "we do not know" (same contract as `hasConnectedAccount`) —
   * this is what `locked` is actually built from now, see the file doc
   * comment. Resolved in the same effect/request wave as the account lookup
   * below, under the same `accountsLoading` flag, rather than its own. */
  const [setupCompleted, setSetupCompleted] = React.useState<boolean | null>(null);
  /** Some account was set up and has since dropped (`droppedAfterSetup`), so
   * a missing `setup_completed` does not lock. False when unknown: a failed
   * account lookup leaves the lock as `setup_completed` alone decides it. */
  const [setUpBefore, setSetUpBefore] = React.useState(false);
  const [reloadToken, setReloadToken] = React.useState(0);
  /** The tenant "Go to dashboard" was pressed for in this session, so a
   * lookup already in flight when it was pressed can't read the old value
   * back and re-lock. */
  const completedHereFor = React.useRef<string | undefined>(undefined);

  const tenantId = (session as { tenant?: { id?: string } } | null)?.tenant?.id;
  const canManageSetup = Boolean((session as { roles?: string[] } | null)?.roles?.includes('tenant_admin'));
  const setupCenterEnabled = Boolean((session as { uiFeatures?: { setupCenter?: boolean } } | null)?.uiFeatures?.setupCenter);

  // Keyed on the tenant, so switching tenants re-reads rather than carrying the
  // previous tenant's answer across — which would drop an admin into a
  // brand-new tenant's empty product with no checklist and no explanation.
  React.useEffect(() => {
    // Wait for the session before issuing an authenticated query: `tenantId`
    // arrives with it, so firing early costs a second round trip for an answer
    // that is about to be re-fetched anyway.
    if (sessionStatus === 'loading') return undefined;

    // Off: `locked` (below) ignores both `hasConnectedAccount` and
    // `setupCompleted` entirely, so there is nothing to spend a request
    // finding out. Every page load for every user would otherwise cost a
    // real account (and possibly agent-health) lookup, plus the
    // setup-completed lookup, for an answer nothing reads.
    if (!setupCenterEnabled) {
      setHasConnectedAccount(null);
      setSetupCompleted(null);
      setAccountsLoading(false);
      return undefined;
    }

    let cancelled = false;

    // No session to scope the query to. Sign-in takes over from here, and
    // `locked` is already false, so nobody is held anywhere.
    if (sessionStatus === 'unauthenticated') {
      setHasConnectedAccount(null);
      setSetupCompleted(null);
      setAccountsLoading(false);
      return undefined;
    }

    setAccountsLoading(true);

    const evaluate = async () => {
      const [raw, saved] = await Promise.all([apiAccount.getAllAccount().catch((err: unknown) => err) as Promise<GateResult>, fetchSetupCompleted()]);
      if (cancelled) return;

      setSetupCompleted(saved === null ? null : saved || (tenantId !== undefined && completedHereFor.current === tenantId));

      // `getAllAccount` returns its error rather than rejecting, so `.catch`
      // alone would never fire. An unanswered query is unknown, not empty.
      if (raw instanceof Error || !raw?.data) {
        setHasConnectedAccount(null);
        setSetUpBefore(false);
        setAccountsLoading(false);
        return;
      }

      const rows = (raw.data.all_accounts || []).filter(countsAsAccountRow);

      // Only K8s and self-hosted rows have an agent-health concept — a
      // forager is self-hosted's own agent, same gap as K8s had (#41115) —
      // everyone else's status is the whole answer, so this is skipped
      // entirely (no added request) for a tenant with neither.
      const agentCheckedIds = rows
        .filter((a) => ['k8s', 'selfhosted'].includes((a.cloud_provider || '').toLowerCase()) && a.id)
        .map((a) => a.id as string);
      const agentHealthResult =
        agentCheckedIds.length > 0
          ? ((await apiKubernetes1.listK8sAccAgentHealth(agentCheckedIds, null).catch(() => undefined)) as AgentHealthResult)
          : undefined;
      if (cancelled) return;

      let k8sAgentConnected: Record<string, boolean> | undefined;
      const agentRows = agentHealthResult?.data?.data?.agent;
      if (Array.isArray(agentRows)) {
        k8sAgentConnected = {};
        agentRows.forEach((row) => {
          if (!row?.cloud_account_id) return;
          k8sAgentConnected![row.cloud_account_id] = k8sAgentConnected![row.cloud_account_id] || row.status === AGENT_CONNECTED;
        });
      }

      setHasConnectedAccount(rows.some((a) => !blocksGate(a, k8sAgentConnected)));
      setSetUpBefore(rows.some((a) => droppedAfterSetup(a, k8sAgentConnected)));
      setAccountsLoading(false);
    };

    evaluate().catch(() => {
      if (cancelled) return;
      setHasConnectedAccount(null);
      setSetUpBefore(false);
      setSetupCompleted(null);
      setAccountsLoading(false);
    });

    return () => {
      cancelled = true;
    };
  }, [sessionStatus, tenantId, reloadToken, setupCenterEnabled]);

  const refresh = React.useCallback(() => setReloadToken((n) => n + 1), []);
  const markSetupCompleted = React.useCallback(() => {
    completedHereFor.current = tenantId;
    setSetupCompleted(true);
  }, [tenantId]);

  const { pathname } = router;
  const loading = accountsLoading || sessionStatus === 'loading';
  // `setupCompleted === false` and not merely falsy: `null` is the unknown
  // case, and unknown must never lock. No longer keyed off
  // `hasConnectedAccount` — see the file doc comment's "Update" entry. No
  // `&& canManageSetup` here any more — a non-admin is locked too now, see
  // the file doc comment above for why that stopped being the trap it used
  // to be. `setupCenterEnabled` short-circuits everything else when the
  // deployment flag is off. `setUpBefore` is the doc comment's one exception
  // (#44698): a tenant with an account that dropped after setup is not locked.
  //
  // While the lookups run, every page assumes unlocked except /setup itself:
  // arriving there means the tenant almost certainly is locked, and assuming
  // otherwise showed the whole nav and header as usable for the seconds the
  // lookups take — on every refresh, and again on every `refresh()` after an
  // account connects. Nothing redirects on it: the effect below waits for
  // `loading` to clear, and never redirects away from /setup anyway.
  const locked = loading
    ? pathname === SETUP_ROUTE && sessionStatus !== 'unauthenticated'
    : setupCenterEnabled && setupCompleted === false && !setUpBefore;

  // Dimming the nav rail stops the rail and nothing else: a typed URL, a
  // bookmark or browser Back all reach the page regardless. This redirect is the
  // layer that actually enforces the gate.
  //
  // `replace`, not `push`: pushing would leave the blocked route in history, so
  // Back would land on it, redirect again, and trap the user in a loop.
  //
  // Auth routes (signin, signup, verify, no-tenant-access…) render outside this
  // provider in `_app.tsx`, so they can never be caught by it.
  //
  // `router.pathname` is the only part of the router this depends on. Next
  // rebuilds the public router instance on every render — including a fresh
  // closure for `replace` — so listing either the object or the method would
  // re-run this after every paint. Both proxy the same singleton, so holding
  // the method in a ref is safe and keeps the dependency list honest.
  const replaceRef = React.useRef(router.replace);
  replaceRef.current = router.replace;

  React.useEffect(() => {
    if (loading || !locked) return;
    if (pathname === SETUP_ROUTE) return;
    // Read from `window.location`, not `router.query`: the query of a
    // statically-optimised page is empty until hydration finishes, which this
    // effect doesn't wait for.
    replaceRef.current(setupRedirectTarget(pathname, window.location.search));
  }, [loading, locked, pathname]);

  const value = React.useMemo(
    () => ({ loading, locked, canManageSetup, hasConnectedAccount, setupCenterEnabled, refresh, markSetupCompleted }),
    [loading, locked, canManageSetup, hasConnectedAccount, setupCenterEnabled, refresh, markSetupCompleted]
  );

  return <SetupGateContext.Provider value={value}>{children}</SetupGateContext.Provider>;
};

export const useSetupGate = (): SetupGateValue => React.useContext(SetupGateContext);
