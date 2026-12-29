/**
 * SetupCenter — the guided first-run surface on the home page.
 *
 * Six outcome-named panels, one card each, stacked. Accounts rides in the top
 * card alongside the heading and the progress bar because it is the only thing
 * that gates finishing: everything else can be added later from the
 * integrations page, and the card says so rather than implying a wall.
 *
 * Three rules the layout exists to enforce, each a fix for something the
 * earlier single-card version got wrong:
 *
 *   1. **Nobody leaves setup.** Long provider lists resolve to a few tiles plus
 *      one dropdown, never a link to the 13-tab Integrations catalog. The
 *      earlier design sent people there with a return banner; the trip was the
 *      problem, not the banner.
 *   2. **Four states, not five.** An agent-detected signal is `done` carrying a
 *      chip. A fifth glyph would make the legend unlearnable.
 *   3. **Only required items are scored.** An optional extra must never drag a
 *      panel backwards, or the bar can never fill.
 *
 * Everything shown is derived from `apiAccount.getAllAccount()` plus the
 * agent's own telemetry detection, via `evaluateOnboarding`
 * (@lib/onboardingReadiness), so the checklist reflects real state and every
 * action deep-links to that provider's own form.
 */
import * as React from 'react';
import { Box, Typography } from '@mui/material';
import { useRouter } from 'next/router';
import ExpandMoreIcon from '@mui/icons-material/ExpandMore';
import ArrowForwardIcon from '@mui/icons-material/ArrowForward';
import InfoOutlinedIcon from '@mui/icons-material/InfoOutlined';
import LockOutlinedIcon from '@mui/icons-material/LockOutlined';
import CelebrationOutlinedIcon from '@mui/icons-material/CelebrationOutlined';
import SyncProblemOutlinedIcon from '@mui/icons-material/SyncProblemOutlined';
import apiIntegrations from '@api1/integrations';
import { parseIntegrationItem } from '@api1/integrations/helpers';
import { ALERT_PROVIDERS } from '@lib/onboarding/setupRegistry';
import apiKnowledgeBase from '@api1/knowledge-base';
import CloudProviderIcon from '@shared/icons/CloudIcon';
import IntegrationDynamicFormModal from '@components/integrations/modal/IntegrationDynamicFormModal';
import { savedConfigFlags } from '@components/integrations/form/schemaForm';
import K8sAccountModal from '@components/integrations/modal/K8sAccountModal';
import K8sAgentInstallDialog from '@components/integrations/modal/K8sAgentInstallDialog';
import TeamsDefaultChannelDialog from '@components/integrations/modal/TeamsDefaultChannelDialog';
import ChatDefaultChannelDialog from '@components/integrations/modal/ChatDefaultChannelDialog';
import GoogleChatSetupDialog from '@components/integrations/modal/GoogleChatSetupDialog';
import JiraAccountModal from '@components/integrations/modal/JiraAccountModal';
import ServiceNowAccountModal from '@components/integrations/modal/ServiceNowAccountModal';
import FreshdeskAccountModal from '@components/integrations/modal/FreshdeskAccountModal';
import PagerDutyAccountModal from '@components/integrations/modal/PagerDutyAccountModal';
import ZenDutyAccountModal from '@components/integrations/modal/ZenDutyAccountModal';
import GithubAccountModal from '@components/integrations/modal/GithubAccountModal';
import GitlabAccountModal from '@components/integrations/modal/GitlabAccountModal';
import DiscordInstallModal from '@components/integrations/modal/DiscordInstallModal';
import { openChatOAuthInstall } from '@components/integrations/chatOAuthInstall';
import AddLLMConfigModal from '@components/llm/AddLLMConfigModal';
import AddAwsAccountModal from '@pages/accounts/AddAwsAccountModal';
import AddGcpAccountModal from '@pages/accounts/AddGcpAccountModal';
import AddAzureAccountModal from '@pages/accounts/AddAzureAccountModal';
import AddSelfHostedAccountModal from '@pages/accounts/AddSelfHostedAccountModal';
import KnowledgeBaseFormModal from '@components/llm/KnowledgeBaseFormModal';
import useKnowledgeBaseForm from '@components/llm/useKnowledgeBaseForm';
import { getIntegrationDescription } from '@lib/integrationDescriptions';
import { upsertTenantAttributes } from '@lib/UserService';
import apiUser from '@api1/user';
import { getCurrentTenant, getUserSession } from '@lib/auth';
import { docsUrl } from '@lib/externalUrls';
import { Link } from '@ui/Link';
import SetupSummary from './SetupSummary';
import { toast as snackbar } from '@ui/Toast';
import { snakeToTitleCase } from '@utils/common';
import { accountHealthHref } from '@utils/accountHealthReason';
import { Card } from '@ui/Card';
import Tooltip, { OverflowTooltip } from '@ui/Tooltip';
import { Callout } from '@ui/Callout';
import { Button } from '@ui/Button';
import { Banner } from '@ui/Banner';
import { Chip } from '@ui/Chip';
import { Label } from '@ui/Label';
import { Select } from '@ui/Select';
import { Modal } from '@ui/Modal';
import { CodeBlock } from '@ui/CodeBlock';
import { ProgressBar } from '@ui/ProgressBar';
import { Skeleton } from '@ui/Skeleton';
import { EmptyState } from '@ui/EmptyState';
import { fillBrandTokens, useBrandingConfig } from '@hooks/useTenantBranding';
import { resolveInstallSources } from '@lib/agentInstallSources';
import { useSetupGate } from '@context/SetupGateContext';
import { useOnboardingReadiness } from '@hooks/useOnboardingReadiness';
import {
  PROVIDER_FOLLOW_UPS,
  MODULES,
  ONBOARDING_CLOUD_PROVIDERS,
  type OnboardingAccount,
  type OnboardingItemStatus,
  type OnboardingPanelStatus,
  type OnboardingState,
  type ItemAccountRow,
} from '@lib/onboardingReadiness';

/**
 * The four product modules an item can be required by — display-only chips
 * behind the disclosure. Hues follow the design system's own semantics:
 * purple for agents/automations, green for savings, blue for info, teal for
 * secondary positive. Ported from the reference prototype (docs/prototypes/
 * setup-center-prototype.html), not invented here.
 */
const MODULE_META: Record<string, { name: string; bg: string; ink: string; border: string }> = {
  ts: { name: 'Troubleshooting', bg: 'var(--ds-blue-100)', ink: 'var(--ds-blue-700)', border: 'var(--ds-blue-200)' },
  cost: { name: 'Cost optimisation', bg: 'var(--ds-green-100)', ink: 'var(--ds-green-700)', border: 'var(--ds-green-200)' },
  ops: { name: 'Ops automation', bg: 'var(--ds-purple-100)', ink: 'var(--ds-purple-700)', border: 'var(--ds-purple-200)' },
  k8s: { name: 'Kubernetes ops', bg: 'var(--ds-teal-100)', ink: 'var(--ds-teal-700)', border: 'var(--ds-teal-200)' },
};

/**
 * Names the modules an `na` item is being hidden for, e.g. "Optimize" or
 * "Optimize, Automation" — using `MODULES`' own display order, not the
 * selection's toggle history, so the wording never depends on the order the
 * chips happened to be clicked in.
 *
 * Returns `null` at the filter's default "every module" state (nothing
 * selected, or all four are) — naming every module a truly optional item
 * skips would just repeat "not needed" in longer words, so the caller falls
 * back to the plain label there.
 *
 * Safe to name every currently-selected module by name: `need` is the
 * *strongest* level across them (`needOf` in onboardingReadiness.ts), so
 * `need === 'na'` only happens when every one of them agrees — unlike the
 * `req` case elsewhere on this card, where naming one selected module could
 * name the wrong one.
 */
const notNeededFor = (selectedModules: string[]): string | null => {
  if (selectedModules.length === 0 || selectedModules.length === MODULES.length) return null;
  return MODULES.filter((m) => selectedModules.includes(m.id))
    .map((m) => m.label)
    .join(', ');
};

const CARD_ID = 'home-setup-center';

/** Tiles are capped at this many; above it, the rest move to the dropdown. */
const SHORTLIST = 8;

/**
 * A connected `llm` / `llm_gateway` / `mcp` integration row, as returned by
 * `apiIntegrations.listIntegrations()` and parsed by `parseIntegrationItem`.
 * Fetched separately from the readiness model, which only needs to know a
 * row of one of these types *exists* (via `stateByType`) — this is the one
 * place the AI panel needs to name what was actually configured, not just
 * that something was, and to hand that row back to its own edit modal.
 */
interface ConnectedAiIntegration {
  id: string;
  type: string;
  name?: string;
  integration_config_values: Array<{ name?: string; value?: unknown; has_value?: boolean }>;
  integrations_cloud_accounts: unknown[];
  // The real row carries more (source, status, timestamps, …) — this modal's
  // `editData` contract is `Record<string, unknown>`, not this narrower shape.
  [key: string]: unknown;
}

/**
 * `llm_model_name` is the one extra field worth surfacing today. Same field
 * name, same array-of-`{name,value}` shape `AddLLMConfigModal` itself reads
 * to hydrate its edit form — that modal is this chip's own "click to reopen"
 * target, so the two have to agree on how the config is shaped.
 */
const describeConnectedIntegration = (row: ConnectedAiIntegration): string => {
  const name = row.name || 'Untitled';
  if (row.type !== 'llm') return name;
  const model = row.integration_config_values.find((v) => v?.name === 'llm_model_name')?.value;
  return typeof model === 'string' && model ? `${name} · ${model}` : name;
};

/**
 * `IntegrationDynamicFormModal` — unlike `AddLLMConfigModal`, which reads
 * `integration_config_values` as the array it actually is — expects that
 * field as an object map keyed by field name (`editData?.integration_config_values?.[key]`,
 * `IntegrationDynamicFormModal.jsx:464` and repeated throughout). Passing the
 * raw array-shaped row straight through silently pre-fills every field blank.
 * `ListIntegrations.jsx`'s own "Edit" menu item already does this exact
 * flatten for this exact modal; mirrored here rather than invented fresh.
 */
/**
 * Fetches every connected integration of the given types and groups the rows
 * by their own `type` — shared by the AI panel's fetch and the alerts panel's
 * (below), since both just want "what's really connected, by type" rather
 * than the readiness model's plain `connectedBy` labels.
 */
const fetchIntegrationsByType = async (types: string[]): Promise<Record<string, ConnectedAiIntegration[]>> => {
  const res = await apiIntegrations.listIntegrations({ type: types, limit: 50 }).catch(() => undefined);
  const rows = (res as { data?: { data?: { integrations_list?: { rows?: unknown[] } } } })?.data?.data?.integrations_list?.rows;
  if (!Array.isArray(rows)) return {};
  const byType: Record<string, ConnectedAiIntegration[]> = {};
  rows.forEach((row) => {
    const parsed = parseIntegrationItem(row as Record<string, unknown>) as unknown as ConnectedAiIntegration;
    if (typeof parsed?.type !== 'string') return;
    (byType[parsed.type] ||= []).push(parsed);
  });
  return byType;
};

const toDynamicFormEditData = (row: ConnectedAiIntegration): Record<string, unknown> => ({
  ...row,
  integration_config_values: {
    ...row.integration_config_values.reduce<Record<string, unknown>>((acc, entry) => {
      if (entry?.name) acc[entry.name] = entry.value;
      return acc;
    }, {}),
    account_id: (row.integrations_cloud_accounts as Array<{ cloud_account_id?: string }> | undefined)?.map((a) => a?.cloud_account_id),
    integration_config_name: row.name,
  },
  // Secret values arrive blank; the form masks and keeps them by these flags.
  integration_config_has_value: savedConfigFlags(row.integration_config_values),
});

/**
 * Webhook types take the Integrations page's own title ("Add Datadog Webhook
 * Account", from `ListIntegrations.jsx`'s `getDisplayName`) — the registry
 * label alone ("Datadog") reads the same as the Telemetry panel's Datadog
 * source. Every other type keeps its registry label.
 */
const integrationModalTitle = ({ type, label, editData }: { type: string; label: string; editData: Record<string, unknown> | null }): string => {
  // Same test as the modal's own `hasEditData` — `{}` is Add, not Edit.
  const verb = editData && Object.keys(editData).length > 0 ? 'Edit' : 'Add';
  return type.endsWith('_webhook') ? `${verb} ${snakeToTitleCase(type)} Account` : `${verb} ${label}`;
};

/**
 * Types that need a real, dedicated "Add" modal instead of the generic
 * schema-driven form every other route falls through to
 * (`IntegrationDynamicFormModal`) — the 7 ticketing types because their
 * backend schema has no user-facing name field at all (every save failed
 * with "name is required"), Discord because connecting one needs a bot-token
 * input the generic form has no field for. `account-form.jsx`'s own switch
 * never routes any of these through that generic form either — it opens one
 * of these same dedicated modals, which is what their real "Add" button on
 * the Integrations page actually mounts (#41112). Keyed by the registry's own
 * `types[0]` value, the same string `openIntegration` resolves a route to.
 * `DiscordInstallModal` ignores the `tool`/`editConfig` props the ticketing
 * ones use — same call site, ignored rather than branched around.
 */
const DEDICATED_ACCOUNT_MODALS: Record<string, React.ComponentType<any>> = {
  jira: JiraAccountModal,
  servicenow: ServiceNowAccountModal,
  freshdesk: FreshdeskAccountModal,
  pagerduty: PagerDutyAccountModal,
  zenduty: ZenDutyAccountModal,
  github: GithubAccountModal,
  gitlab: GitlabAccountModal,
  discord: DiscordInstallModal,
};

/**
 * Slack connects via a single "open this OAuth URL" action
 * (`account-form.jsx`'s own `installUrl`) — no form, so no modal to show at
 * all. `openIntegration` special-cases it before ever touching
 * `integrationModal` state; see its own comment.
 */
const CHAT_OAUTH_INSTALL_URLS: Record<string, string> = {
  SLACK: '/api/integrations/slack/install',
};

/**
 * OpenTelemetry (`otel_clickhouse`) is agent-only: its schema holds just the
 * two default-provider flags, which is why the Integrations page offers no Add
 * for it (`ListIntegrations.jsx`'s `canAddAccount`). The agent creates the row
 * itself once it reports traces, so Setup shows how to turn that on (#41895).
 * The install commands (`K8sAccountModal`, `K8sAgentInstallDialog`) set both
 * values to false in their minimal install; this turns them back on. `agentChart`
 * is the install's OCI agent chart (@lib/agentInstallSources), pulled directly.
 */
const otelAgentEnableCommand = (agentChart: string): string => `helm upgrade nudgebee-agent ${agentChart} \\
  --namespace nudgebee-agent --reuse-values \\
  --set opentelemetry-collector.enabled=true \\
  --set clickhouse.enabled=true`;

/**
 * A knowledge base row, as `apiKnowledgeBase.getKnowledgeBases('')` (the same
 * tenant-wide mode `KnowledgeBaseTab.jsx` itself uses when it has no single
 * account in scope) returns it. Skills has no `integrations_list` row and no
 * `types` to match against (`itemEvaluators.ts`'s `skillsEvaluator` reads
 * `hasKnowledgeBase` alone), so this is a parallel, Skills-only enrichment —
 * not the `ConnectedAiIntegration` path above.
 */
interface ConnectedKnowledgeBase {
  id: string;
  name?: string;
  account_name?: string;
  account_id?: string;
  document_count?: number;
}

/**
 * Same "— account" suffix `KnowledgeBaseTab.jsx` itself falls back to in
 * tenant-wide mode (`TestRetrievalPanel`'s own option labels), so a
 * multi-account tenant can tell entries apart the same way that surface
 * already does.
 */
const describeKnowledgeBase = (kb: ConnectedKnowledgeBase): string => {
  const name = kb.name || 'Untitled';
  const account = kb.account_name || kb.account_id;
  return account ? `${name} - ${account}` : name;
};

/** A row rendered as a chip in `ItemRow` — the shape every enrichment source
 * (AI integrations, knowledge bases, accounts, matched providers) reduces
 * down to, so there is one chip-rendering path instead of one per source. */
interface ConnectedChip {
  key: string;
  label: string;
  onClick?: () => void;
  /** Leading provider/account glyph. Omitted where there is nothing to key
   *  an icon off (the raw auto-detected-provider fallback, see `ItemRow`). */
  icon?: React.ReactNode;
  /** Per-chip tone override — one account or provider can be mid-flight
   *  while its siblings are healthy. Falls back to the item's own state
   *  (existing AI/KB chip behaviour) when omitted. */
  tone?: 'success' | 'warning' | 'critical' | 'neutral';
  /** A knowledge base chip's own edit fetch (name/content/agent mappings)
   *  is async, unlike every other chip's onClick — see known issue #22. */
  loading?: boolean;
}

/** `OnboardingState` → the tone its chip renders in. `blank` is unreachable in
 * practice (a connected chip only ever renders for a non-blank row) but kept
 * for a total, honest mapping rather than a cast. */
const STATE_TONE: Record<OnboardingState, 'success' | 'warning' | 'critical' | 'neutral'> = {
  done: 'success',
  partial: 'warning',
  error: 'critical',
  blank: 'neutral',
};

/**
 * A small trailing status glyph for a connected chip — an explicit signal on
 * top of the chip's own background tint, which alone reads too subtly to
 * scan at a glance across a row of several similarly-coloured chips.
 * Deliberately not `StatusGlyph` at a smaller size: that one is a 20px badge
 * meant to stand alone as an item's whole status; this rides inside an
 * already-labelled 18px chip, and `blank` never reaches a connected chip.
 */
const ChipStatusGlyph = ({ tone }: { tone: 'success' | 'warning' | 'critical' | 'neutral' }) => {
  if (tone === 'success') {
    return (
      <svg width={10} height={10} viewBox='0 0 24 24' aria-hidden='true'>
        <circle cx='12' cy='12' r='10' fill='none' stroke='var(--ds-green-500)' strokeWidth='2.5' />
        <path d='M7 12.5l3.2 3.2L17.5 8' fill='none' stroke='var(--ds-green-500)' strokeWidth='2.5' strokeLinecap='round' strokeLinejoin='round' />
      </svg>
    );
  }
  if (tone === 'warning') {
    return (
      <svg width={10} height={10} viewBox='0 0 24 24' aria-hidden='true'>
        <circle cx='12' cy='12' r='7' fill='var(--ds-amber-500)' />
      </svg>
    );
  }
  if (tone === 'critical') {
    return (
      <svg width={10} height={10} viewBox='0 0 24 24' aria-hidden='true'>
        <circle cx='12' cy='12' r='7' fill='var(--ds-red-500)' />
      </svg>
    );
  }
  return null;
};

/** Chips beyond this many collapse into a single "+N more" chip — a
 * potentially long, live-fetched list (many MCP servers, many knowledge
 * bases on an established tenant) must not overrun the row indefinitely. */
const CONNECTED_CHIP_CAP = 6;

/* ------------------------------------------------------------------ *
 * Status glyphs. Four, and only four.                                *
 * ------------------------------------------------------------------ */

const GLYPH_LABEL: Record<OnboardingState, string> = {
  done: 'Connected',
  partial: 'In progress',
  error: 'Needs attention',
  blank: 'Not connected',
};

/**
 * Known issue #34. `accountEvaluator`'s aggregate reads done the moment any
 * one account works (issue #30); `providerMatchEvaluator`'s reads the worst
 * across every match (issue #20). Both rules are individually correct for
 * what each one answers — a milestone vs. a signal's health — and changing
 * either would reopen the issue the other one fixed. But a healthy chip
 * sitting right next to a broken or pending one, under a glyph that
 * disagrees with one of them, reads as a mistake rather than two different
 * questions. This names the rule in plain terms for exactly the case that's
 * ambiguous — not a redesign of the chips, which already show, in their own
 * color, which specific connection is which.
 */
const mixedStateNote = (item: OnboardingItemStatus): string | undefined => {
  // `chatEvaluator`'s own downgrade: installed, but no default channel to post to.
  if (item.missingDefaultChannel?.length) {
    const names = item.missingDefaultChannel.join(' and ');
    return `${names} ${
      item.missingDefaultChannel.length > 1 ? 'have' : 'has'
    } no default channel yet, so notifications that don't match a rule have nowhere to go.`;
  }
  // `alertsEvaluator`'s own downgrade, now per-provider (#41114 follow-up):
  // a webhook exists and is itself healthy, but nothing has posted to it
  // yet — a different reason than a sibling provider's row still genuinely
  // connecting, which also reads `partial` but never lands here.
  if (item.waitingForFirstAlert?.length) {
    // The common case — one provider total, and it's the one waiting — keeps
    // the plain copy; naming it would be naming the only chip on the row.
    // Once a sibling provider is also connected, "Connected" alone no longer
    // says which one, so the message names the specific providers instead,
    // same as `missingDefaultChannel` above always does.
    if (item.connectedBy.length === 1) {
      return 'Connected - waiting for the first alert to arrive.';
    }
    const names = item.waitingForFirstAlert.join(' and ');
    return item.waitingForFirstAlert.length === 1
      ? `${names} is connected - waiting for its first alert to arrive.`
      : `${names} are connected - waiting for their first alert to arrive.`;
  }
  if (item.accounts) {
    return item.state === 'done' && item.accounts.some((a) => a.state !== 'done')
      ? 'Marked connected once any one account works - chips above show which are still pending.'
      : undefined;
  }
  if (item.connectedByState && item.state !== 'done') {
    const states = Object.values(item.connectedByState);
    if (states.some((s) => s === 'done') && states.some((s) => s !== 'done')) {
      return 'Flags if any connection needs attention, even while another works fine.';
    }
  }
  return undefined;
};

/**
 * Drawn inline rather than composed from icon-font glyphs: the four need to
 * read as one family at 18px, and the amber ring has to be able to spin while
 * something is genuinely mid-flight.
 */
const StatusGlyph = ({ state, size = 20, spin = false, fraction }: { state: OnboardingState; size?: number; spin?: boolean; fraction?: number }) => {
  const common = { width: size, height: size, viewBox: '0 0 24 24', 'aria-hidden': true as const, style: { flexShrink: 0 } };
  if (state === 'done') {
    return (
      <svg {...common}>
        <circle cx='12' cy='12' r='9.4' fill='var(--ds-green-500)' />
        <path
          d='M7.7 12.4l2.9 2.9 5.7-6.2'
          stroke='var(--ds-background-100)'
          strokeWidth='2.1'
          fill='none'
          strokeLinecap='round'
          strokeLinejoin='round'
        />
      </svg>
    );
  }
  if (state === 'partial') {
    if (!spin && fraction !== undefined) {
      const r = 9.4;
      const circumference = 2 * Math.PI * r;
      const filled = Math.max(0, Math.min(1, fraction)) * circumference;
      return (
        <svg {...common}>
          <circle cx='12' cy='12' r={r} fill='none' stroke='var(--ds-amber-200)' strokeWidth='2.3' />
          <circle
            cx='12'
            cy='12'
            r={r}
            fill='none'
            stroke='var(--ds-amber-500)'
            strokeWidth='2.3'
            strokeLinecap='round'
            strokeDasharray={`${filled} ${circumference}`}
            transform='rotate(-90 12 12)'
          />
        </svg>
      );
    }
    return (
      <svg {...common}>
        <circle cx='12' cy='12' r='9.4' fill='none' stroke='var(--ds-amber-200)' strokeWidth='2.3' />
        <path d='M12 2.6a9.4 9.4 0 019.4 9.4' fill='none' stroke='var(--ds-amber-500)' strokeWidth='2.3' strokeLinecap='round'>
          {spin && <animateTransform attributeName='transform' type='rotate' from='0 12 12' to='360 12 12' dur='1.1s' repeatCount='indefinite' />}
        </path>
      </svg>
    );
  }
  if (state === 'error') {
    return (
      <svg {...common}>
        <path d='M12 3.2l9.6 16.6H2.4z' fill='var(--ds-red-500)' />
        <path d='M12 9.2v4.4' stroke='var(--ds-background-100)' strokeWidth='1.9' strokeLinecap='round' />
        <circle cx='12' cy='16.6' r='1.05' fill='var(--ds-background-100)' />
      </svg>
    );
  }
  return (
    <svg {...common}>
      <circle cx='12' cy='12' r='9.2' fill='none' stroke='var(--ds-gray-400)' strokeWidth='1.7' strokeDasharray='2.6 3.3' />
    </svg>
  );
};

/* ------------------------------------------------------------------ *
 * Provider picker — tiles, then one dropdown for the long tail.       *
 * ------------------------------------------------------------------ */

/** How a provider's own state reads, in words, on its tile and in the picker
 *  dropdown. `blank` (never added) has none. */
const PROVIDER_STATE_TEXT: Partial<Record<OnboardingState, string>> = {
  done: 'connected',
  partial: 'in progress',
  error: 'needs attention',
};

/** One clickable provider tile — compact: a monogram-sized icon, a name, and
 *  (once added) a small status glyph. Deliberately not the same full text
 *  pill the chips elsewhere use: at this tile's width, the pill's own padding
 *  and word left barely any room for the provider's own name, which is the
 *  one thing the tile actually exists to show. The glyph is `ChipStatusGlyph`
 *  in the same tone as that provider's own chip above, so the two always
 *  agree — a green check only once the provider is actually done, amber while
 *  it is still in progress (an alert webhook waiting for its first alert, a
 *  chat app with no default channel), red when it is failing. A bare "added"
 *  check used to sit beside an amber chip and read as "connected". The
 *  accessible name says the state in full for anyone not reading the glyph. */
const ProviderTile = ({
  route,
  label,
  state,
  onSelect,
}: {
  route: string;
  label: string;
  state?: OnboardingState;
  onSelect: (route: string) => void;
}) => (
  <Card
    id={`setup-provider-${route.toLowerCase()}`}
    data-testid={`setup-provider-${route.toLowerCase()}`}
    variant='outlined'
    size='sm'
    elevation='flat'
    interactive
    aria-label={state && PROVIDER_STATE_TEXT[state] ? `${label} - ${PROVIDER_STATE_TEXT[state]}. Add another` : `Connect ${label}`}
    onClick={() => onSelect(route)}
  >
    <Box sx={{ display: 'flex', alignItems: 'center', gap: 'var(--ds-space-2)', width: '100%', minWidth: 0 }}>
      <Box sx={{ width: 20, height: 20, display: 'flex', alignItems: 'center', justifyContent: 'center', flexShrink: 0 }}>
        <CloudProviderIcon cloud_provider={route} width='16px' height='16px' />
      </Box>
      <Typography
        component='div'
        sx={{
          fontFamily: 'var(--ds-font-display)',
          fontSize: 'var(--ds-text-caption)',
          fontWeight: 'var(--ds-font-weight-medium)',
          color: 'var(--ds-gray-700)',
          flexGrow: 1,
          minWidth: 0,
        }}
      >
        <OverflowTooltip text={label} />
      </Typography>
      {state && state !== 'blank' && (
        <Box sx={{ display: 'flex', alignItems: 'center', flexShrink: 0 }} aria-hidden='true' data-state={state}>
          <ChipStatusGlyph tone={STATE_TONE[state]} />
        </Box>
      )}
    </Box>
  </Card>
);

/**
 * Tiles for the providers most tenants pick, and one dropdown holding the rest.
 *
 * A full grid of every provider stops being a menu and becomes a wall, so tiles
 * are always cut to `SHORTLIST` and everything — shown tiles included — stays
 * reachable from the dropdown. Nothing here navigates out of setup.
 *
 * Tile slots favour providers the tenant can actually use today: cloud-capable
 * ones (`cloudCapable: true` — works on any account type) always qualify;
 * everything else only qualifies once the tenant has a Kubernetes or
 * Self-hosted account, since those are the only account types a non-cloud-
 * capable provider's account picker ever offers. A provider that loses the
 * tile-slot race this way is never hidden — it still sits in the dropdown,
 * this only decides who gets the front row.
 */
const ProviderPicker = ({
  itemId,
  providers,
  stateByLabel,
  connectedProviders,
  onSelect,
}: {
  itemId: string;
  providers: Array<{ route: string; label: string; blurb?: string; cloudCapable?: boolean }>;
  /** Each added provider's own state, keyed by label — absent means never added. */
  stateByLabel: Record<string, OnboardingState>;
  connectedProviders: string[];
  onSelect: (route: string) => void;
}) => {
  const hasK8sOrSelfHosted = connectedProviders.includes('K8s') || connectedProviders.includes('SelfHosted');
  const usableNow = providers.filter((p) => p.cloudCapable || hasK8sOrSelfHosted);
  const usableLater = providers.filter((p) => !(p.cloudCapable || hasK8sOrSelfHosted));
  const long = providers.length > SHORTLIST;
  const tiles = [...usableNow, ...usableLater].slice(0, SHORTLIST);
  const stateText = (label: string): string | undefined => {
    const state = stateByLabel[label];
    return state ? PROVIDER_STATE_TEXT[state] : undefined;
  };
  const added = (label: string) => Boolean(stateText(label));
  // Already-added providers float to the top, grouped together — a long
  // flat list used to interleave them with the ones actually worth picking.
  // Only a fully connected one is disabled: an in-progress or failing one is
  // still worth reopening.
  const options = [...providers]
    .sort((a, b) => Number(added(b.label)) - Number(added(a.label)))
    .map((p) => {
      const done = stateByLabel[p.label] === 'done';
      const text = stateText(p.label);
      return {
        value: p.route,
        label: done ? `${p.label} - already connected` : text ? `${p.label} - ${text}` : p.label,
        disabled: done,
      };
    });

  return (
    <Box data-testid={`setup-picker-${itemId}`}>
      <Box
        sx={{
          display: 'grid',
          gap: 'var(--ds-space-2)',
          gridTemplateColumns: { xs: 'repeat(2, minmax(0, 1fr))', md: `repeat(${itemId === 'account' ? 5 : 4}, minmax(0, 1fr))` },
        }}
      >
        {tiles.map((p) => (
          <ProviderTile key={`${itemId}-${p.route}`} route={p.route} label={p.label} state={stateByLabel[p.label]} onSelect={onSelect} />
        ))}
      </Box>
      {long && (
        <Box sx={{ mt: 'var(--ds-space-2)', maxWidth: 320 }}>
          <Select
            id={`setup-more-${itemId}`}
            size='sm'
            value={null}
            options={options}
            placeholder={`All ${providers.length} providers`}
            onChange={onSelect}
          />
        </Box>
      )}
    </Box>
  );
};

/** Loading placeholder shaped like the loaded page: header card, panel cards, and the summary column. */
const SetupCenterSkeleton = () => (
  <Box
    id={`${CARD_ID}-loading`}
    data-testid={`${CARD_ID}-loading`}
    aria-busy='true'
    sx={{ mb: 'var(--ds-space-4)', display: 'flex', gap: 'var(--ds-space-4)', alignItems: 'flex-start' }}
  >
    <Box sx={{ flex: 1, minWidth: 0, display: 'flex', flexDirection: 'column', gap: 'var(--ds-space-3)' }}>
      <Card size='md' elevation='flat'>
        <Skeleton shape='text' size='heading' width='55%' />
        <Skeleton shape='text' size='text' width='40%' sx={{ mt: 'var(--ds-space-2)' }} />
        <Box sx={{ display: 'flex', gap: 'var(--ds-space-2)', mt: 'var(--ds-space-4)' }}>
          {[72, 64, 80, 84].map((w) => (
            <Skeleton key={w} shape='rect' width={w} height={22} sx={{ borderRadius: 'var(--ds-radius-pill)' }} />
          ))}
        </Box>
        <Box sx={{ display: 'flex', alignItems: 'center', gap: 'var(--ds-space-3)', mt: 'var(--ds-space-5)' }}>
          <Skeleton shape='circle' width={22} height={22} />
          <Box sx={{ flex: 1 }}>
            <Skeleton shape='text' size='title' width='30%' />
            <Skeleton shape='text' size='caption' width='50%' sx={{ mt: 'var(--ds-space-1)' }} />
          </Box>
          <Skeleton shape='rect' width={80} height={22} sx={{ borderRadius: 'var(--ds-radius-pill)' }} />
        </Box>
      </Card>
      {['45%', '35%', '50%', '40%'].map((w) => (
        <Card key={w} size='md' elevation='flat'>
          <Box sx={{ display: 'flex', alignItems: 'center', gap: 'var(--ds-space-3)' }}>
            <Skeleton shape='circle' width={22} height={22} />
            <Box sx={{ flex: 1 }}>
              <Skeleton shape='text' size='title' width='25%' />
              <Skeleton shape='text' size='caption' width={w} sx={{ mt: 'var(--ds-space-1)' }} />
            </Box>
            <Skeleton shape='rect' width={44} height={22} sx={{ borderRadius: 'var(--ds-radius-pill)' }} />
          </Box>
        </Card>
      ))}
    </Box>
    <Box sx={{ display: { xs: 'none', lg: 'block' }, width: 300, flexShrink: 0 }}>
      <Card size='sm' elevation='flat'>
        <Skeleton shape='text' size='title' width='50%' />
        <Box sx={{ display: 'flex', alignItems: 'center', gap: 'var(--ds-space-3)', mt: 'var(--ds-space-3)' }}>
          <Skeleton shape='circle' width={72} height={72} />
          <Box sx={{ flex: 1 }}>
            <Skeleton shape='text' size='heading' width='45%' />
            <Skeleton shape='text' size='caption' width='75%' sx={{ mt: 'var(--ds-space-1)' }} />
          </Box>
        </Box>
        <Box sx={{ mt: 'var(--ds-space-4)', pt: 'var(--ds-space-3)', borderTop: '1px solid var(--ds-gray-200)' }}>
          {['70%', '55%', '65%', '50%'].map((w) => (
            <Box key={w} sx={{ display: 'flex', gap: 'var(--ds-space-3)', py: 'var(--ds-space-1)' }}>
              <Skeleton shape='text' size='caption' width={80} />
              <Skeleton shape='text' size='caption' width={w} />
            </Box>
          ))}
        </Box>
      </Card>
    </Box>
  </Box>
);

/* ------------------------------------------------------------------ *
 * One item row.                                                      *
 * ------------------------------------------------------------------ */

/**
 * Always visible: glyph, name, the one-line purpose, what is connected, one
 * action. Everything else — the longer why, When and Effort, and the impact
 * table — sits behind a single disclosure, closed by default.
 */
const ItemRow = ({
  item,
  first,
  compact,
  open,
  showPicker,
  canWrite,
  onToggleWhy,
  onTogglePicker,
  onSelect,
  connectedProviders,
  connectedIntegrations,
  onOpenConnectedIntegration,
  alertIntegrationsByType,
  connectedKnowledgeBases,
  onOpenKnowledgeBase,
  pendingKnowledgeBaseId,
  selectedModules,
  onReopenAgentInstall,
  onSetDefaultChannel,
  canOpenAccountHealth = false,
}: {
  item: OnboardingItemStatus;
  first: boolean;
  /** True when this is the only item in its panel (accounts): the panel's own
   * header already names it, so repeating the item's name would say the same
   * thing twice — skip straight to purpose, connected accounts and the action. */
  compact?: boolean;
  open: boolean;
  showPicker: boolean;
  canWrite: boolean;
  onToggleWhy: (id: string) => void;
  onTogglePicker: (id: string) => void;
  onSelect: (route: string) => void;
  /** The tenant's own connected cloud/account types, e.g. ['AWS', 'K8s'] —
   * passed straight through to `ProviderPicker`. See its own doc comment. */
  connectedProviders: string[];
  /** The real, named rows behind this item's `connectedBy` count — only ever
   * populated for the AI panel's three items (`SetupCenter`'s own fetch, kept
   * out of the shared readiness model since nothing else needs it). Absent
   * for every other item, which keeps showing its plain provider-label chips. */
  connectedIntegrations?: ConnectedAiIntegration[];
  onOpenConnectedIntegration?: (row: ConnectedAiIntegration) => void;
  /** Full dict (not one item's slice, unlike `connectedIntegrations` above) —
   * the alerts item has 13 providers, not one, so its chip loop below looks
   * up each provider's own row by type itself rather than taking a
   * pre-sliced list the way the AI panel's single-provider items do. */
  alertIntegrationsByType?: Record<string, ConnectedAiIntegration[]>;
  /** Same idea as the pair above, for Skills specifically — see
   * `ConnectedKnowledgeBase`'s own doc comment for why it's a separate pair
   * rather than reusing `connectedIntegrations`. */
  connectedKnowledgeBases?: ConnectedKnowledgeBase[];
  onOpenKnowledgeBase?: (kb: ConnectedKnowledgeBase) => void;
  /** The knowledge base whose edit fetch is currently in flight (known issue
   *  #22) — the fetch is per-row, so this names the one row to show busy,
   *  not the whole item. */
  pendingKnowledgeBaseId?: string | null;
  /** The card's own module filter, for naming which of them an `na` item's
   *  "Not needed" tag refers to. See `notNeededFor`. */
  selectedModules: string[];
  /** Reopens the install command for a K8s/self-hosted account row stuck
   *  `partial` on its agent — see the account-chip `onClick` below for why. */
  onReopenAgentInstall?: (account: ItemAccountRow) => void;
  /** Opens where a chat app's default channel is picked — see
   *  `openDefaultChannelSetup`. Takes the provider's registry `route`. */
  onSetDefaultChannel?: (route: string) => void;
  /** Whether a not-done account's reason links to its health page. False while
   *  the tenant is locked to /setup — the gate would bounce the link straight back. */
  canOpenAccountHealth?: boolean;
}) => {
  const connected = item.connectedBy.length > 0;
  // A row with no alternatives to choose between opens its form directly — the
  // AI panel's items *are* the catalog entries, so a picker there would list
  // its own siblings.
  const direct = item.direct && item.providers.length === 1;
  const notNeededForModules = notNeededFor(selectedModules);
  // The picker and the disclosure read as a child of the item's own name
  // line, so they sit one step further in. Not meaningful in compact mode:
  // there is no name line to nest under. Connected chips used to share this
  // indent too, but a chip row already reads as "what's under this item"
  // without it — the extra 32px just pushed a short row of pills in from
  // the left for no legibility gain, worse the narrower the card.
  const nestedIndent = compact ? 0 : '32px';

  // Each provider tile shows that provider's own state — the same state its
  // chip above is drawn from — so a tile can never read "connected" beside an
  // amber or red chip. Before, a tile checked off once a row merely existed:
  // a webhook still waiting for its first alert, a chat app with no default
  // channel (#12) or a failing integration all showed a green check. For
  // accounts, a provider counts as done once any of its accounts is (a K8s
  // account still waiting on its agent is not); otherwise the worst of its
  // unfinished rows shows. Elsewhere it is `connectedByState`, falling back
  // to done for an evaluator that reports no per-provider state.
  const tileStateByLabel: Record<string, OnboardingState> = {};
  if (item.accounts) {
    ONBOARDING_CLOUD_PROVIDERS.forEach((p) => {
      const rows = item.accounts!.filter((a) => a.cloudProvider === p.provider);
      if (rows.some((a) => a.state === 'done')) tileStateByLabel[p.label] = 'done';
      else if (rows.some((a) => a.state === 'error')) tileStateByLabel[p.label] = 'error';
      else if (rows.some((a) => a.state === 'partial')) tileStateByLabel[p.label] = 'partial';
    });
  } else {
    item.connectedBy.forEach((label) => {
      tileStateByLabel[label] = item.connectedByState?.[label] ?? 'done';
    });
  }

  // Every enrichment source reduces to the same chip shape, so there is one
  // render path below rather than one per source — no item is ever fed more
  // than one of these at once.
  const enrichedChips: ConnectedChip[] =
    connectedIntegrations && connectedIntegrations.length > 0
      ? connectedIntegrations.map((row) => ({
          key: row.id,
          label: describeConnectedIntegration(row),
          onClick: () => onOpenConnectedIntegration?.(row),
        }))
      : connectedKnowledgeBases && connectedKnowledgeBases.length > 0
      ? connectedKnowledgeBases.map((kb) => ({
          key: kb.id,
          label: describeKnowledgeBase(kb),
          onClick: () => onOpenKnowledgeBase?.(kb),
          loading: kb.id === pendingKnowledgeBaseId,
        }))
      : item.accounts && item.accounts.length > 0
      ? // Mostly static tags — an account row has no in-card form to reopen,
        // it's managed from the Accounts page. The one exception: a K8s/
        // self-hosted row stuck `partial` on its agent gets a click target
        // that reopens the install command, since that's the one thing a
        // locked-to-/setup first-time user has no other way to reach (the
        // app-wide reminder banner for exactly this is suppressed on this
        // route — see `PendingAgentInstallBanner`'s own comment for why).
        item.accounts.map((a) => ({
          key: a.id,
          label: a.label,
          icon: <CloudProviderIcon cloud_provider={a.cloudProvider} width='12px' height='12px' />,
          tone: STATE_TONE[a.state],
          onClick:
            a.state === 'partial' && ['k8s', 'selfhosted'].includes((a.cloudProvider || '').toLowerCase())
              ? () => onReopenAgentInstall?.(a)
              : undefined,
        }))
      : [];

  // Keyed for the fallback chip path below — a leading icon for a
  // provider-label chip when the label resolves back to this item's own
  // registry entry (it always does, except the one auto-detected-but-not-done
  // corner case in `providerMatchEvaluator`, which appends a raw signal name
  // that never matches a registered `label` — that chip just renders without
  // an icon, same as before this lookup existed).
  const providerByLabel = new Map(item.providers.map((p): [string, (typeof item.providers)[number]] => [p.label, p]));
  const note = mixedStateNote(item);

  return (
    <Box
      data-testid={`setup-item-${item.id}`}
      sx={{
        display: 'flex',
        gap: 'var(--ds-space-2)',
        py: compact ? 0 : 'var(--ds-space-3)',
        borderTop: first || compact ? 'none' : '1px solid var(--ds-gray-200)',
        ...(first && !compact ? { pt: 'var(--ds-space-3)' } : {}),
        ...(item.need === 'na' && !item.planned ? { opacity: 0.55 } : {}),
      }}
    >
      {!compact && (
        <Box sx={{ mt: 'var(--ds-space-0)', flexShrink: 0 }}>
          <StatusGlyph state={item.state} size={16} spin={item.state === 'partial'} />
        </Box>
      )}

      <Box sx={{ flexGrow: 1, minWidth: 0 }}>
        {!compact && (
          <Box sx={{ display: 'flex', alignItems: 'center', gap: 'var(--ds-space-2)', flexWrap: 'wrap', justifyContent: 'space-between' }}>
            <Box sx={{ display: 'flex', alignItems: 'center', gap: 'var(--ds-space-2)', flexWrap: 'wrap', minWidth: 0 }}>
              <Typography sx={{ fontSize: 'var(--ds-text-body)', fontWeight: 'var(--ds-font-weight-medium)', color: 'var(--ds-gray-700)' }}>
                {item.name}
              </Typography>
              {item.planned && (
                <Label tone='neutral' size='sm'>
                  Planned
                </Label>
              )}
              {/* Three tones, driven by what the selected modules need — not by
                  the item's structural `optional` flag, which answers a
                  different question (see OnboardingItemStatus.need). `req`
                  carries no tag at all: tagging the majority case is noise. */}
              {!item.planned && item.need === 'opt' && (
                <Label tone='neutral' size='sm'>
                  Optional
                </Label>
              )}
              {!item.planned && item.need === 'na' && (
                <Label tone='neutral' size='sm'>
                  {notNeededForModules ? `Not needed for ${notNeededForModules}` : 'Not needed'}
                </Label>
              )}
              {item.autoDetected && (
                <Chip size='xs' tone='success' dot>
                  Auto-detected · nothing to configure
                </Chip>
              )}
              <Typography component='span' sx={{ fontSize: 'var(--ds-text-caption)', color: 'var(--ds-gray-500)' }}>
                ({GLYPH_LABEL[item.state]})
              </Typography>
            </Box>
            {canWrite && !item.planned && item.providers.length > 0 && (
              <Box sx={{ flexShrink: 0 }}>
                <Button
                  tone={connected ? 'ghost' : 'secondary'}
                  size='xs'
                  data-testid={`setup-add-${item.id}`}
                  onClick={() => (direct ? onSelect(item.providers[0].route) : onTogglePicker(item.id))}
                >
                  {/* "Add" promises a one-click add, which is true right up until the
                      picker is actually open — at that point the provider tiles are
                      already the way to add one, and this button's only job left is to
                      collapse them back (#41900). */}
                  {!direct && showPicker ? 'Hide options' : connected ? 'Add more' : 'Add'}
                </Button>
              </Box>
            )}
          </Box>
        )}

        {/* A panel's only item shares the panel's header, whose subtitle already
            describes it — its purpose moves into "Why this matters" there. */}
        {!compact && (
          <Typography sx={{ fontSize: 'var(--ds-text-small)', color: 'var(--ds-gray-600)', mt: 'var(--ds-space-0)' }}>
            {fillBrandTokens(item.purpose)}
          </Typography>
        )}

        {connected && !item.autoDetected && (
          <Box sx={{ display: 'flex', gap: 'var(--ds-space-1)', flexWrap: 'wrap', mt: 'var(--ds-space-2)' }}>
            {enrichedChips.length > 0
              ? enrichedChips.slice(0, CONNECTED_CHIP_CAP).map((chip) => {
                  const tone = chip.tone ?? (item.state === 'error' ? 'critical' : 'success');
                  return (
                    <Chip
                      key={chip.key}
                      size='xs'
                      tone={tone}
                      shape='rect'
                      // Clickable chips default to the outlined 'action' style; keep every
                      // connected chip on this page the same filled tag look.
                      variant='tag'
                      icon={chip.icon}
                      trailingIcon={<ChipStatusGlyph tone={tone} />}
                      onClick={chip.onClick}
                      loading={chip.loading}
                    >
                      {chip.label}
                    </Chip>
                  );
                })
              : item.connectedBy.map((label) => {
                  const provider = providerByLabel.get(label);
                  // Known issue #23: color this chip by its own provider's
                  // state where the evaluator can tell them apart, not by the
                  // item's aggregate — a healthy provider must not read
                  // critical just because a sibling on the same item is
                  // broken. Falls back to the aggregate where it can't
                  // (`connectedByState` is undefined for evaluators — Skills,
                  // Accounts — that only ever have one state to give).
                  const labelState = item.connectedByState?.[label];
                  // `alertsEvaluator`'s own downgrade already lands directly
                  // in `connectedByState` per provider (#41114 follow-up), so
                  // a webhook that is itself healthy but still waiting for
                  // its first alert reads `partial` → `STATE_TONE.partial`
                  // ('warning') here with no special case — and a sibling
                  // provider that has actually received something stays
                  // 'success', instead of every chip in the item going amber
                  // together the way one item-wide downgrade used to force.
                  const tone = labelState ? STATE_TONE[labelState] : item.state === 'error' ? 'critical' : 'success';
                  // Alerts only, today: its webhook URL is the one thing on
                  // this item a user might reasonably need to see again (a
                  // locked first-time user has no other way back to it — see
                  // the account-chip comment above for the same shape of
                  // problem). Not every provider here has a fetched row
                  // (`alertIntegrationsByType` is empty for anything that
                  // isn't a webhook type), so this is a no-op, inert chip for
                  // everything else — same as before this existed.
                  const alertRow = alertIntegrationsByType?.[provider?.types?.[0] || '']?.[0];
                  return (
                    <Chip
                      key={`${item.id}-${label}`}
                      size='xs'
                      tone={tone}
                      shape='rect'
                      // Clickable chips default to the outlined 'action' style; keep every
                      // connected chip on this page the same filled tag look.
                      variant='tag'
                      icon={provider && <CloudProviderIcon cloud_provider={provider.route} width='12px' height='12px' />}
                      trailingIcon={<ChipStatusGlyph tone={tone} />}
                      onClick={alertRow ? () => onOpenConnectedIntegration?.(alertRow) : undefined}
                    >
                      {item.missingDefaultChannel?.includes(label)
                        ? `${label} · No default channel`
                        : item.defaultBy?.includes(label)
                        ? `${label} · Default`
                        : label}
                    </Chip>
                  );
                })}
            {enrichedChips.length > CONNECTED_CHIP_CAP && (
              <Chip size='xs' tone={item.state === 'error' ? 'critical' : 'success'} shape='rect'>
                +{enrichedChips.length - CONNECTED_CHIP_CAP} more
              </Chip>
            )}
          </Box>
        )}

        {/* Why each unfinished account isn't done — the same reason its health page
            and Admin → Connections show (#41126) — so an amber or red chip is never
            a bare color to guess at. */}
        {item.accounts?.some((a) => a.reason) && (
          <Box sx={{ display: 'flex', flexDirection: 'column', gap: 'var(--ds-space-1)', mt: 'var(--ds-space-2)' }}>
            {item.accounts
              .filter((a) => a.reason)
              .map((a) => (
                <Box
                  key={`${a.id}-reason`}
                  data-testid={`setup-account-reason-${a.id}`}
                  sx={{ display: 'flex', alignItems: 'baseline', gap: 'var(--ds-space-2)', minWidth: 0 }}
                >
                  <Typography
                    title={a.reason}
                    sx={{
                      fontSize: 'var(--ds-text-small)',
                      color: 'var(--ds-gray-600)',
                      minWidth: 0,
                      overflow: 'hidden',
                      textOverflow: 'ellipsis',
                      whiteSpace: 'nowrap',
                    }}
                  >
                    <Box component='span' sx={{ fontWeight: 'var(--ds-font-weight-medium)', color: 'var(--ds-gray-700)' }}>
                      {a.label}:
                    </Box>{' '}
                    {a.reason}
                  </Typography>
                  {canOpenAccountHealth && (
                    <Box component='span' data-testid={`setup-account-health-link-${a.id}`} sx={{ flexShrink: 0 }}>
                      <Link href={accountHealthHref(a.id, a.cloudProvider)} secondaryText>
                        View health
                      </Link>
                    </Box>
                  )}
                </Box>
              ))}
          </Box>
        )}

        {(() => {
          const showNote = connected && !item.autoDetected && !!note;
          const channelButtons = canWrite && onSetDefaultChannel ? item.missingDefaultChannel ?? [] : [];
          const waitingAlerts = item.id === 'alerts' && item.waitingForFirstAlert?.length ? item.waitingForFirstAlert : [];
          if (!showNote && channelButtons.length === 0 && waitingAlerts.length === 0) return null;
          return (
            <Box sx={{ mt: 'var(--ds-space-2)' }}>
              <Callout tone='info' data-testid={`setup-item-${item.id}-hint`}>
                {showNote && <Box data-testid={`setup-item-${item.id}-mixed-state-note`}>{note}</Box>}
                {/* "Waiting for the first alert" otherwise leaves the reader with
                nothing to actually do (#3 QA follow-up) — a webhook created
                automatically (GCP creates one with zero user action the moment
                its account connects) is weaker proof of working than a
                manually-added one, not stronger, so this stays a real wait, not
                a copy fix alone. GCP's own Alerting console has a direct way to
                send one; nothing here fires a test alert itself — unlike a
                default channel, a vendor's own test notification isn't an
                action this app can safely take on the user's behalf (see the
                Zenduty test-incident finding: creating a fake event in a live
                vendor account risks a real page). No per-vendor console link for
                every other alert provider — guessing the other twelve vendors'
                console URLs risks a dead link; the generic line still tells the
                reader what to go do. */}
                {waitingAlerts.length > 0 && (
                  <Box>{fillBrandTokens("Trigger a test alert from each provider's own console to confirm it reaches {brand}.")}</Box>
                )}
                {(channelButtons.length > 0 || waitingAlerts.includes('Cloud Monitoring')) && (
                  <Box
                    sx={{ display: 'flex', gap: 'var(--ds-space-1)', flexWrap: 'wrap', mt: 'var(--ds-space-1)', ml: 'calc(-1 * var(--ds-space-2))' }}
                  >
                    {channelButtons.map((label) => {
                      const provider = providerByLabel.get(label);
                      if (!provider || !onSetDefaultChannel) return null;
                      return (
                        <Button
                          key={`${item.id}-default-channel-${provider.route}`}
                          tone='ghost'
                          size='xs'
                          data-testid={`setup-default-channel-${provider.route.toLowerCase()}`}
                          onClick={() => onSetDefaultChannel(provider.route)}
                        >
                          Set {label} default channel
                        </Button>
                      );
                    })}
                    {waitingAlerts.includes('Cloud Monitoring') && (
                      <Button
                        tone='ghost'
                        size='xs'
                        data-testid='setup-alerts-gcp-console-link'
                        onClick={() => window.open('https://console.cloud.google.com/monitoring/alerting', '_blank', 'noopener')}
                      >
                        Open GCP Alerting console
                      </Button>
                    )}
                  </Box>
                )}
              </Callout>
            </Box>
          );
        })()}

        {showPicker && canWrite && !direct && item.providers.length > 0 && (
          <Box sx={{ mt: 'var(--ds-space-3)', pr: nestedIndent }}>
            <ProviderPicker
              itemId={item.id}
              providers={item.providers}
              stateByLabel={tileStateByLabel}
              connectedProviders={connectedProviders}
              onSelect={onSelect}
            />
          </Box>
        )}

        <Box sx={{ mt: 'var(--ds-space-2)', ml: 'calc(var(--ds-space-2) * -1)' }}>
          <Button
            tone='ghost'
            size='xs'
            data-testid={`setup-why-${item.id}`}
            aria-expanded={open}
            onClick={() => onToggleWhy(item.id)}
            icon={<ExpandMoreIcon sx={{ transform: open ? 'rotate(180deg)' : 'none', transition: 'transform 150ms ease' }} />}
            iconPlacement='end'
          >
            Why this matters
          </Button>
        </Box>

        {open && (
          <Box
            sx={{
              mt: 'var(--ds-space-3)',
              p: 'var(--ds-space-3)',
              background: 'var(--ds-background-200)',
              border: '1px solid var(--ds-gray-200)',
              borderRadius: 'var(--ds-radius-md)',
            }}
          >
            {compact && (
              <Typography sx={{ fontSize: 'var(--ds-text-small)', color: 'var(--ds-gray-600)', mb: 'var(--ds-space-2)' }}>
                {fillBrandTokens(item.purpose)}
              </Typography>
            )}
            <Typography sx={{ fontSize: 'var(--ds-text-small)', color: 'var(--ds-gray-600)', mb: 'var(--ds-space-2)' }}>
              {fillBrandTokens(item.why)}
            </Typography>

            {item.meta.length > 0 && (
              <Box sx={{ display: 'grid', gridTemplateColumns: '96px 1fr', columnGap: 'var(--ds-space-3)', rowGap: '3px', mb: 'var(--ds-space-2)' }}>
                {item.meta.map(([label, value]) => (
                  <React.Fragment key={`${item.id}-${label}`}>
                    <Typography
                      sx={{
                        fontSize: '10px',
                        fontWeight: 'var(--ds-font-weight-medium)',
                        color: 'var(--ds-gray-500)',
                        textTransform: 'uppercase',
                        letterSpacing: '0.06em',
                      }}
                    >
                      {label}
                    </Typography>
                    <Typography sx={{ fontSize: 'var(--ds-text-caption)', color: 'var(--ds-gray-600)' }}>{fillBrandTokens(value)}</Typography>
                  </React.Fragment>
                ))}
              </Box>
            )}

            {item.modules && item.modules.length > 0 && (
              <Box sx={{ display: 'flex', alignItems: 'center', gap: '5px', flexWrap: 'wrap', mb: 'var(--ds-space-2)' }}>
                <Typography
                  component='span'
                  sx={{
                    fontSize: '10px',
                    fontWeight: 'var(--ds-font-weight-medium)',
                    color: 'var(--ds-gray-500)',
                    textTransform: 'uppercase',
                    letterSpacing: '0.06em',
                    mr: '1px',
                  }}
                >
                  Used by
                </Typography>
                {item.modules.map((key) => {
                  const m = MODULE_META[key];
                  if (!m) return null;
                  return (
                    <Box
                      key={`${item.id}-${key}`}
                      component='span'
                      sx={{
                        display: 'inline-flex',
                        alignItems: 'center',
                        height: '17px',
                        px: '7px',
                        borderRadius: 'var(--ds-radius-sm)',
                        border: `1px solid ${m.border}`,
                        background: m.bg,
                        color: m.ink,
                        fontFamily: 'var(--ds-font-display)',
                        fontWeight: 'var(--ds-font-weight-medium)',
                        fontSize: '9.5px',
                        whiteSpace: 'nowrap',
                      }}
                    >
                      {m.name}
                    </Box>
                  );
                })}
              </Box>
            )}

            {item.unlocks && item.unlocks.length > 0 && (
              <>
                <Typography
                  sx={{
                    fontSize: 'var(--ds-text-caption)',
                    fontWeight: 'var(--ds-font-weight-medium)',
                    color: 'var(--ds-gray-700)',
                  }}
                >
                  Unlocks
                </Typography>
                <Box component='ul' sx={{ m: 0, mb: 'var(--ds-space-1)', pl: 'var(--ds-space-4)' }}>
                  {item.unlocks.map((u) => (
                    <Typography key={`${item.id}-${u}`} component='li' sx={{ fontSize: 'var(--ds-text-caption)', color: 'var(--ds-gray-600)' }}>
                      {fillBrandTokens(u)}
                    </Typography>
                  ))}
                </Box>
              </>
            )}

            {item.state !== 'done' && (
              <Box
                sx={{
                  mt: 'var(--ds-space-2)',
                  p: 'var(--ds-space-2) var(--ds-space-3)',
                  background: 'var(--ds-amber-100)',
                  border: '1px solid var(--ds-amber-200)',
                  borderRadius: 'var(--ds-radius-md)',
                }}
              >
                <Box sx={{ display: 'flex', alignItems: 'center', gap: '6px' }}>
                  <InfoOutlinedIcon sx={{ fontSize: 14, color: 'var(--ds-amber-500)', flexShrink: 0 }} />
                  <Typography
                    sx={{ fontFamily: 'var(--ds-font-display)', fontWeight: 'var(--ds-font-weight-semibold)', fontSize: 'var(--ds-text-caption)' }}
                  >
                    Skip this and these stay empty
                  </Typography>
                </Box>
                {item.impact.map(([surface, cost]) => (
                  <Box
                    key={`${item.id}-${surface}`}
                    sx={{
                      display: 'grid',
                      gridTemplateColumns: '150px 1fr',
                      gap: 'var(--ds-space-3)',
                      py: 'var(--ds-space-2)',
                      borderTop: '1px solid var(--ds-amber-200)',
                      fontSize: 'var(--ds-text-caption)',
                    }}
                  >
                    <Typography
                      sx={{
                        fontFamily: 'var(--ds-font-display)',
                        fontWeight: 'var(--ds-font-weight-medium)',
                        fontSize: 'var(--ds-text-caption)',
                        color: 'var(--ds-amber-700)',
                      }}
                    >
                      {fillBrandTokens(surface)}
                    </Typography>
                    <Typography sx={{ fontSize: 'var(--ds-text-caption)', color: 'var(--ds-gray-600)' }}>{fillBrandTokens(cost)}</Typography>
                  </Box>
                ))}
              </Box>
            )}
          </Box>
        )}
      </Box>
    </Box>
  );
};

/* ------------------------------------------------------------------ *
 * One panel, rendered as its own card.                                *
 * ------------------------------------------------------------------ */

const PanelBody = ({
  panel,
  expanded,
  onToggle,
  openWhy,
  openPicker,
  canWrite,
  onToggleWhy,
  onTogglePicker,
  onSelect,
  connectedProviders,
  connectedIntegrationsByType,
  onOpenConnectedIntegration,
  alertIntegrationsByType,
  connectedKnowledgeBases,
  onOpenKnowledgeBase,
  pendingKnowledgeBaseId,
  selectedModules,
  onReopenAgentInstall,
  onSetDefaultChannel,
  canOpenAccountHealth = false,
}: {
  panel: OnboardingPanelStatus;
  /** Single-open accordion: only the expanded panel renders its items. */
  expanded: boolean;
  onToggle: () => void;
  openWhy: Record<string, boolean>;
  openPicker: Record<string, boolean>;
  canWrite: boolean;
  onToggleWhy: (id: string) => void;
  onTogglePicker: (id: string) => void;
  onSelect: (route: string) => void;
  /** Passed straight through to `ItemRow` → `ProviderPicker`. */
  connectedProviders: string[];
  /** Both pairs below are passed straight through to `ItemRow` — see its own
   * doc comment. Only the AI panel's and Skills' items actually use either. */
  connectedIntegrationsByType?: Record<string, ConnectedAiIntegration[]>;
  onOpenConnectedIntegration?: (row: ConnectedAiIntegration) => void;
  /** Passed straight through to `ItemRow` — see its own doc comment. Only the
   * alerts item actually uses it. */
  alertIntegrationsByType?: Record<string, ConnectedAiIntegration[]>;
  connectedKnowledgeBases?: ConnectedKnowledgeBase[];
  onOpenKnowledgeBase?: (kb: ConnectedKnowledgeBase) => void;
  pendingKnowledgeBaseId?: string | null;
  /** Passed straight through to `ItemRow` — see its own doc comment. */
  selectedModules: string[];
  /** Passed straight through to `ItemRow` — see its own doc comment. */
  onReopenAgentInstall?: (account: ItemAccountRow) => void;
  /** Passed straight through to `ItemRow` — see its own doc comment. */
  onSetDefaultChannel?: (route: string) => void;
  /** Passed straight through to `ItemRow` — see its own doc comment. */
  canOpenAccountHealth?: boolean;
}) => {
  // Accounts is the one panel where the item *is* the panel — its own name
  // would just repeat "Accounts and clusters" a second time. An explicit
  // registry flag, not inferred from `items.length === 1`: `smarter` can
  // reach one visible item too (Skills, once Preferences/Rules are hidden),
  // and its panel title doesn't name Skills the way Accounts' does.
  const compact = panel.compact === true;

  // Telemetry is `anyOf`: metrics or logs alone is enough to read `done`.
  // Traces is `req` for two modules (build-spec §9, "Green Telemetry while
  // the banner still asks for traces"), so a tenant can see this panel done
  // and still be missing something Troubleshoot/Automation actually needs.
  // Both facts are true and contradict on screen without this line. Generic
  // wording on purpose — `need` is the strongest level across every selected
  // module, not which one specifically, so naming one module by name here
  // could name the wrong one.
  const tracesGap =
    panel.id === 'telemetry' && panel.state === 'done'
      ? panel.items.find((i) => i.id === 'traces' && i.need === 'req' && i.state !== 'done')
      : undefined;

  const scorable = panel.items.filter((i) => !i.planned);
  const anyItemPending = panel.items.some((i) => i.state === 'partial');
  // `connectedBy` names every provider *type* with a real, non-disabled
  // account row — a K8s cluster still waiting on its agent is in there too,
  // and so is a second AWS account that's still mid-sync. The badge says
  // "connected", so it must count accounts whose own row state is `done`,
  // not provider types that merely have a row — `item.accounts` (one entry
  // per real account, each carrying its own `rowState`) is what can tell
  // "exists" from "done" apart; `connectedBy.length` can't.
  const doneAccountsCount = panel.id === 'accounts' ? panel.items[0]?.accounts?.filter((a) => a.state === 'done').length ?? 0 : 0;
  const countLabel =
    panel.id === 'accounts'
      ? doneAccountsCount > 0
        ? `${doneAccountsCount} connected`
        : ''
      : scorable.length > 0
      ? `${scorable.filter((i) => i.state === 'done').length} of ${scorable.length}`
      : '';

  // Accounts has no item name row to carry its Add action (see `compact`), so
  // it sits on the panel's own header row instead — the same place, relative
  // to its heading, as every other panel's item-level Add button.
  const headerItem = compact ? panel.items[0] : undefined;
  const headerAdd =
    headerItem && canWrite && !headerItem.planned && headerItem.providers.length > 0
      ? (() => {
          const direct = headerItem.direct && headerItem.providers.length === 1;
          const pickerOpen = openPicker[headerItem.id] ?? headerItem.connectedBy.length <= 1;
          const connected = headerItem.connectedBy.length > 0;
          const handleAdd = () => {
            if (direct) {
              onSelect(headerItem.providers[0].route);
            } else if (!expanded) {
              onToggle();
              if (!pickerOpen) onTogglePicker(headerItem.id);
            } else {
              onTogglePicker(headerItem.id);
            }
          };
          return (
            <Box sx={{ flexShrink: 0 }}>
              <Button
                tone={connected ? 'ghost' : 'secondary'}
                size='xs'
                data-testid={`setup-add-${headerItem.id}`}
                onClick={(e) => {
                  e.stopPropagation();
                  handleAdd();
                }}
              >
                {/* Same rule as `ItemRow`'s own Add button (#41900). */}
                {!direct && expanded && pickerOpen ? 'Hide options' : connected ? 'Add more' : 'Add'}
              </Button>
            </Box>
          );
        })()
      : null;

  return (
    <>
      <Box onClick={onToggle} sx={{ display: 'flex', alignItems: 'flex-start', gap: 'var(--ds-space-2)', cursor: 'pointer' }}>
        <Box
          component='button'
          type='button'
          data-testid={`setup-panel-toggle-${panel.id}`}
          aria-expanded={expanded}
          sx={{
            display: 'flex',
            alignItems: 'flex-start',
            gap: 'var(--ds-space-3)',
            flexGrow: 1,
            minWidth: 0,
            border: 'none',
            background: 'none',
            padding: 0,
            font: 'inherit',
            textAlign: 'left',
            cursor: 'pointer',
          }}
        >
          <StatusGlyph
            state={panel.state}
            size={22}
            spin={anyItemPending}
            fraction={!anyItemPending && panel.requiredTotal > 0 ? panel.requiredDone / panel.requiredTotal : undefined}
          />
          <Box sx={{ flexGrow: 1, minWidth: 0 }}>
            <Box sx={{ display: 'flex', alignItems: 'center', gap: 'var(--ds-space-2)', flexWrap: 'wrap' }}>
              <Typography
                className='setup-panel-title'
                sx={{
                  fontFamily: 'var(--ds-font-display)',
                  fontSize: 'var(--ds-text-body)',
                  fontWeight: 'var(--ds-font-weight-semibold)',
                  color: 'var(--ds-gray-700)',
                }}
              >
                {panel.title}
              </Typography>
            </Box>
            <Typography sx={{ fontSize: 'var(--ds-text-small)', color: 'var(--ds-gray-600)' }}>{fillBrandTokens(panel.sub)}</Typography>
            {tracesGap && (
              <Typography
                data-testid='setup-telemetry-traces-gap'
                sx={{ fontSize: 'var(--ds-text-caption)', color: 'var(--ds-gray-500)', mt: 'var(--ds-space-0)' }}
              >
                Metrics or logs is enough to get started. Your selected modules also use traces.
              </Typography>
            )}
          </Box>
        </Box>
        {countLabel && (
          <Chip size='xs' tone='neutral' shape='pill' sx={{ flexShrink: 0, mt: 'var(--ds-space-0)' }}>
            {countLabel}
          </Chip>
        )}
        {headerAdd}
        <ExpandMoreIcon
          aria-hidden='true'
          sx={{
            fontSize: 20,
            color: 'var(--ds-gray-500)',
            flexShrink: 0,
            mt: '1px',
            transform: expanded ? 'rotate(180deg)' : 'none',
            transition: 'transform 150ms ease',
          }}
        />
      </Box>

      {expanded && (
        <>
          {panel.blocked && (
            <Typography sx={{ fontSize: 'var(--ds-text-caption)', color: 'var(--ds-gray-600)', fontStyle: 'italic', mt: 'var(--ds-space-2)' }}>
              Connect a model above first - there is nothing to teach until your agents can think.
            </Typography>
          )}
          <Box sx={{ mt: 'var(--ds-space-2)', pl: compact ? '34px' : '10px' }}>
            {panel.items.map((item, idx) => (
              <ItemRow
                key={item.id}
                item={item}
                first={idx === 0}
                compact={compact}
                open={!!openWhy[item.id]}
                // Open by default while there's little to lose by showing the
                // catalog (nothing connected yet, or exactly one thing — the
                // tenant may still be choosing). Past that, the catalog is
                // redundant with the connected-chips row above it and just
                // adds noise; "Add more" reveals it on demand instead.
                showPicker={openPicker[item.id] ?? item.connectedBy.length <= 1}
                canWrite={canWrite}
                onToggleWhy={onToggleWhy}
                onTogglePicker={onTogglePicker}
                onSelect={onSelect}
                connectedProviders={connectedProviders}
                connectedIntegrations={connectedIntegrationsByType?.[item.providers[0]?.types?.[0] || '']}
                onOpenConnectedIntegration={onOpenConnectedIntegration}
                alertIntegrationsByType={item.id === 'alerts' ? alertIntegrationsByType : undefined}
                connectedKnowledgeBases={item.id === 'skills' ? connectedKnowledgeBases : undefined}
                onOpenKnowledgeBase={onOpenKnowledgeBase}
                pendingKnowledgeBaseId={item.id === 'skills' ? pendingKnowledgeBaseId : undefined}
                selectedModules={selectedModules}
                onReopenAgentInstall={onReopenAgentInstall}
                onSetDefaultChannel={item.id === 'chat' ? onSetDefaultChannel : undefined}
                canOpenAccountHealth={canOpenAccountHealth}
              />
            ))}
          </Box>
        </>
      )}
    </>
  );
};

/* ------------------------------------------------------------------ *
 * The account gate. No account, no integration — every form needs an  *
 * account_id, so there is nothing any other panel could actually do.  *
 * ------------------------------------------------------------------ */

/**
 * A panel with nothing to open yet: no glyph, no chevron, no items, not
 * clickable. Distinct from `panel.blocked` (panel 4 before AI is done), which
 * stays expandable and only disables its action — this one can't be browsed
 * at all, because every row inside it would need an account it doesn't have.
 */
const LockedPanelRow = ({ panel, first }: { panel: OnboardingPanelStatus; first: boolean }) => (
  <Box
    data-testid={`setup-locked-${panel.id}`}
    sx={{
      display: 'flex',
      alignItems: 'flex-start',
      gap: 'var(--ds-space-3)',
      py: 'var(--ds-space-3)',
      borderTop: first ? 'none' : '1px solid var(--ds-gray-200)',
    }}
  >
    <LockOutlinedIcon sx={{ fontSize: 18, color: 'var(--ds-gray-400)', flexShrink: 0, mt: '1px' }} />
    <Box sx={{ minWidth: 0 }}>
      <Box sx={{ display: 'flex', alignItems: 'center', gap: 'var(--ds-space-2)', flexWrap: 'wrap' }}>
        <Typography sx={{ fontSize: 'var(--ds-text-body)', fontWeight: 'var(--ds-font-weight-medium)', color: 'var(--ds-gray-500)' }}>
          {panel.title}
        </Typography>
      </Box>
      <Typography sx={{ fontSize: 'var(--ds-text-small)', color: 'var(--ds-gray-500)' }}>{fillBrandTokens(panel.sub)}</Typography>
    </Box>
  </Box>
);

/* ------------------------------------------------------------------ *
 * The card stack.                                                     *
 * ------------------------------------------------------------------ */

const SETUP_SAVE_ATTEMPTS = 3;
const SETUP_SAVE_RETRY_MS = 500;

/** Saves setup_completed='true', retrying so a passing blip doesn't fail the
 *  exit. True once saved. The save reports a backend error in its response
 *  rather than throwing, so a missing result counts as a failure too. */
const saveSetupCompleted = async (): Promise<boolean> => {
  for (let attempt = 1; attempt <= SETUP_SAVE_ATTEMPTS; attempt += 1) {
    try {
      const res = await upsertTenantAttributes([{ name: 'setup_completed', value: 'true' }]);
      if (res?.data?.data?.tenant_attribute_upsert) return true;
    } catch {
      // Retried below like a rejected save.
    }
    if (attempt < SETUP_SAVE_ATTEMPTS) await new Promise((resolve) => setTimeout(resolve, SETUP_SAVE_RETRY_MS * attempt));
  }
  return false;
};

const SetupCenter = () => {
  const router = useRouter();

  // Whether the setup_completed write below (handleGoToDashboard) is in
  // flight — just enough to stop a double-click firing two writes; the
  // button's own visible state is the toast on failure and the navigation
  // that follows a save. Declared here, before any early return below
  // (`if (loading)`, `if (!readiness)`), so this hook always runs in the
  // same order every render — Rules of Hooks.
  const [markingSetupComplete, setMarkingSetupComplete] = React.useState(false);

  // Both come from the session, by way of the gate. `hasWriteAccess()` resolves
  // against a module global that only `withAuth` populates, and `withAuth` wraps
  // neither `/setup` nor `/home` — so on this page it answered "not an admin"
  // for everyone, real admins included, and the card rendered with nothing the
  // user could act on and no way out.
  const { canManageSetup: canWrite, hasConnectedAccount, refresh: refreshGate, markSetupCompleted, locked } = useSetupGate();

  // Persists setup_completed='true' (SetupGateContext's own new "locked
  // until this is true" signal — see its doc comment) before leaving
  // /setup, so the gate never comes back once this is pressed, regardless
  // of how many — or how few — accounts got connected along the way.
  // Leaves only once the save is confirmed (#44698). It used to navigate
  // either way and open the gate for this tab alone, on the theory that a
  // failed write at worst meant pressing this again on the next visit. That
  // broke once the account dropped in between: the next visit locked the
  // tenant here with this button disabled (it needs a connected account) and
  // no way out. Now a save that still fails after retrying keeps the user
  // here, button enabled, to press again.
  // `markSetupCompleted` opens the gate before navigating: without it the
  // gate still held its earlier "not completed" read, and its redirect sent
  // the user straight back to /setup — the button looked dead.
  const handleGoToDashboard = React.useCallback(async () => {
    setMarkingSetupComplete(true);
    const saved = await saveSetupCompleted();
    setMarkingSetupComplete(false);
    if (!saved) {
      snackbar.error("Couldn't save that setup is complete. Please try again.");
      return;
    }
    markSetupCompleted();
    router.push('/ask-nudgebee');
  }, [router, markSetupCompleted]);

  // Module chips. All on by default: a customer who has expressed no preference
  // should see the fullest view, not an arbitrary subset. Held locally for now;
  // it moves onto the onboard_step record with the rest of the state in Phase 3.
  const [selectedModules, setSelectedModules] = React.useState<string[]>(() => MODULES.map((m) => m.id));
  // Both disclosures are per-item, so two panels can sit open at different
  // depths without fighting each other.
  const [openWhy, setOpenWhy] = React.useState<Record<string, boolean>>({});
  const [openPicker, setOpenPicker] = React.useState<Record<string, boolean>>({});
  const [retrying, setRetrying] = React.useState(false);

  // Read the brand where it renders: /api/public/app_config is a real round trip,
  // so a value snapshotted into state would keep the house name on a partner tenant.
  const brandingConfig = useBrandingConfig();
  const { title: brandTitle } = brandingConfig;
  const { agentChart } = resolveInstallSources(brandingConfig);
  // Shared with `SetupProgressBanner` (see the hook's own doc comment) so the
  // two can never disagree on "X of N connected" for the same tenant.
  const { readiness, loading, refresh: refreshReadinessInputs, accounts } = useOnboardingReadiness(selectedModules);

  // Which integration modal is open, if any — every non-account provider opens
  // its integration modal in place, over the card, never a trip to the
  // integrations catalog. Keyed by the real backend `type` (lowercase), not
  // the model's display `route`. `editData` is null for "Add" (a fresh form)
  // and the real row for a chip click on an already-connected AI integration
  // (a pre-filled form, same modal).
  // `editData`'s shape depends on the destination modal, not just on whether
  // it's editing — see `toDynamicFormEditData`'s own doc comment.
  const [integrationModal, setIntegrationModal] = React.useState<{ type: string; label: string; editData: Record<string, unknown> | null } | null>(
    null
  );
  // "Worth checking" notes this user has already read, per tenant. Kept in this
  // browser's preferences: it only decides whether a reminder shows again.
  const followUpTenantId = getCurrentTenant()?.id || '';
  const [acknowledgedFollowUps, setAcknowledgedFollowUps] = React.useState<string[]>(() => apiUser.getSetupFollowUpsAcknowledged(followUpTenantId));
  // Which cloud/K8s account modal is open, if any. Accounts get the same
  // in-place treatment as every other provider — none of the five routes
  // through /accounts/account-form's own listing page, which is what
  // rendered when a tile only deep-linked there.
  const [accountModal, setAccountModal] = React.useState<string | null>(null);
  // The K8s account whose install command is being re-shown — see
  // `reopenAgentInstall` below. Self-hosted's equivalent reuses
  // `integrationModal` (the same `vm_agent` form Setup already opens right
  // after creating the account), so it needs no state of its own here.
  const [k8sAgentInstallAccount, setK8sAgentInstallAccount] = React.useState<ItemAccountRow | null>(null);
  // Whether the Microsoft Teams default-channel picker is open — see
  // `openDefaultChannelSetup` below (#13).
  const [teamsDefaultChannelOpen, setTeamsDefaultChannelOpen] = React.useState(false);
  // The Slack/Discord counterpart: which app's default-channel picker is open.
  const [chatDefaultChannelFor, setChatDefaultChannelFor] = React.useState<{ provider: string; label: string } | null>(null);
  // A Google Chat space carried here from the bot's Connect card link by the
  // setup gate (see `setupRedirectTarget`), waiting to be bound.
  const [pendingGoogleChatSpace, setPendingGoogleChatSpace] = React.useState<{ spaceId: string; displayName: string } | null>(null);
  // Single-open accordion across all six panels. Accounts starts open since
  // it is the one panel every fresh tenant has to act on first.
  const [expandedPanel, setExpandedPanel] = React.useState('accounts');

  // route -> {label, types} across every non-account panel, built from live
  // readiness rather than re-importing PANELS, so it always matches what is
  // actually rendered.
  const providerIndex = React.useMemo(() => {
    const map: Record<string, { label: string; types?: string[] }> = {};
    (readiness?.panels || []).forEach((panel) => {
      if (panel.id === 'accounts') return;
      panel.items.forEach((item) => {
        item.providers.forEach((p) => {
          if (!map[p.route]) map[p.route] = { label: p.label, types: p.types };
        });
      });
    });
    return map;
  }, [readiness]);

  // The real, named LLM/AI-gateway/MCP rows behind the AI panel's chips —
  // fetched separately from readiness (which only needs to know a row of one
  // of these types exists), keyed by backend `type` so `ItemRow` can look up
  // its own item's rows via `item.providers[0].types[0]`. Silent failure is
  // fine: the panel still works from `connectedBy`'s plain provider labels,
  // same as before this existed.
  const [aiIntegrations, setAiIntegrations] = React.useState<Record<string, ConnectedAiIntegration[]>>({});
  // Called from both the mount effect below and `closeIntegrationModal` on
  // save, so a slower mount-time fetch could otherwise resolve after — and
  // overwrite — a faster post-save one. Same request-sequence discipline as
  // `useOnboardingReadiness`'s own mount effect: only the most-recently
  // *started* call is ever allowed to write state.
  const aiIntegrationsRequestId = React.useRef(0);
  const fetchAiIntegrations = React.useCallback(async () => {
    const requestId = (aiIntegrationsRequestId.current += 1);
    const byType = await fetchIntegrationsByType(['llm', 'llm_gateway', 'mcp']);
    if (requestId !== aiIntegrationsRequestId.current) return;
    setAiIntegrations(byType);
  }, []);

  // Same idea, for the alerts panel's 13 webhook providers: lets a connected
  // provider's chip reopen its own edit form (see `onReopenAlertIntegration`
  // below) instead of just naming it. Separate from `aiIntegrations` rather
  // than merged into one fetch — different domain, and merging would mean a
  // misleadingly-named `aiIntegrations` dict carrying alert rows too.
  const [alertIntegrations, setAlertIntegrations] = React.useState<Record<string, ConnectedAiIntegration[]>>({});
  const alertIntegrationsRequestId = React.useRef(0);
  const fetchAlertIntegrations = React.useCallback(async () => {
    const requestId = (alertIntegrationsRequestId.current += 1);
    const byType = await fetchIntegrationsByType(ALERT_PROVIDERS.flatMap((p) => p.types || []));
    if (requestId !== alertIntegrationsRequestId.current) return;
    setAlertIntegrations(byType);
  }, []);

  React.useEffect(() => {
    fetchAiIntegrations();
    fetchAlertIntegrations();
  }, [fetchAiIntegrations, fetchAlertIntegrations]);

  // The real, named knowledge bases behind the Skills chip — same reasoning
  // as `aiIntegrations` above, parallel rather than shared because Skills
  // isn't type-keyed the way the AI panel's three items are (see
  // `ConnectedKnowledgeBase`'s own doc comment). An empty `accountId` is
  // `KnowledgeBaseTab.jsx`'s own tenant-wide mode — one call for every
  // account's knowledge bases, not one call per account.
  const [knowledgeBases, setKnowledgeBases] = React.useState<ConnectedKnowledgeBase[]>([]);
  const knowledgeBasesRequestId = React.useRef(0);
  const fetchKnowledgeBases = React.useCallback(async () => {
    const requestId = (knowledgeBasesRequestId.current += 1);
    const res = await apiKnowledgeBase.getKnowledgeBases('').catch(() => undefined);
    if (requestId !== knowledgeBasesRequestId.current) return;
    if (!Array.isArray(res?.data)) return;
    setKnowledgeBases(res.data as ConnectedKnowledgeBase[]);
  }, []);

  React.useEffect(() => {
    fetchKnowledgeBases();
  }, [fetchKnowledgeBases]);

  const openAccountModal = React.useCallback((route: string) => {
    setAccountModal(route);
  }, []);

  // A chip click on an already-connected integration — originally just the AI
  // panel's three items, now also an alerts provider — same modal as "Add",
  // pre-filled. The label still comes from the registry (via `providerIndex`,
  // matched on the row's own `type`) rather than a second hardcoded copy of it.
  const openConnectedIntegration = React.useCallback(
    (row: ConnectedAiIntegration) => {
      const label = Object.values(providerIndex).find((p) => p.types?.includes(row.type))?.label || row.type;
      setIntegrationModal({ type: row.type, label, editData: row.type === 'llm' ? row : toDynamicFormEditData(row) });
    },
    [providerIndex]
  );

  // Refreshes readiness without touching `accountModal`. K8s's wizard calls
  // this the moment step 1 creates the account row, well before it is done —
  // step 2 (the install command, the wait-for-agent poll) still has to render,
  // so the modal must stay mounted. Wiring this to the same function that
  // closes the modal was the bug: it tore the wizard down right after step 1,
  // before the user ever saw the install command.
  const refreshReadiness = React.useCallback(() => {
    refreshReadinessInputs();
    // The gate reads accounts separately, so it has to be told too — otherwise
    // connecting the first account leaves the user gated until a page reload.
    refreshGate();
  }, [refreshReadinessInputs, refreshGate]);

  // Some connections have no in-app moment to hook a refresh onto at all —
  // an Alertmanager webhook's first test alert, or a cloud account's first
  // cost sync, both happen entirely outside this tab, on whatever schedule
  // the other system fires on. Nothing short of polling can catch those the
  // instant they happen; refetching whenever the user comes back to this tab
  // is the cheap version of the same idea `openDefaultChannelSetup` already
  // uses for its own one popup, generalised to the whole page (#41892).
  React.useEffect(() => {
    window.addEventListener('focus', refreshReadinessInputs);
    return () => window.removeEventListener('focus', refreshReadinessInputs);
  }, [refreshReadinessInputs]);

  // Arrived from a Google Chat Connect card while gated: open the Google Chat
  // dialog on that space. The query is dropped from the address bar straight
  // away so a reload doesn't reopen it; the space lives on in state until the
  // dialog closes.
  React.useEffect(() => {
    const params = new URLSearchParams(window.location.search);
    const spaceId = params.get('space_id');
    if (params.get('cloudProvider') !== 'google_chat' || !spaceId) return;
    setPendingGoogleChatSpace({ spaceId, displayName: params.get('display_name') || '' });
    setIntegrationModal({ type: 'google_chat_space', label: 'Google Chat', editData: null });
    window.history.replaceState(window.history.state, '', window.location.pathname);
  }, []);

  // Accounts a knowledge base can actually be created under — real (non-demo)
  // rows only. Reuses the account list this page already fetched for
  // readiness rather than triggering a second listAccounts request.
  const eligibleKbAccounts = React.useMemo(
    () => (accounts || []).filter((a): a is OnboardingAccount & { id: string } => typeof a?.id === 'string' && a.id.length > 0 && a.id !== 'demo'),
    [accounts]
  );

  const kbForm = useKnowledgeBaseForm({
    onSaved: () => {
      fetchKnowledgeBases();
      refreshReadiness();
    },
  });

  // Shown only when there is more than one account to choose from — see
  // handleAddKnowledgeBase.
  const [kbAccountPickerOpen, setKbAccountPickerOpen] = React.useState(false);

  // The one chip whose edit fetch (name/content/agent mappings) is in
  // flight — known issue #22: unlike every other item, opening this one
  // isn't instant, and nothing said so. `kbForm.submitting` already tracks
  // "a request is in flight" but not which row, so this is scoped to the
  // clicked chip's id specifically rather than reusing that shared flag.
  const [pendingKnowledgeBaseId, setPendingKnowledgeBaseId] = React.useState<string | null>(null);

  // "Add" on the Skills item used to hand off to the b-Cortex modal's
  // Knowledge Base tab via the `?bcortex=` deep link — but nothing upstream
  // of /setup resolves a selected account into that link, so it always opens
  // tenant-wide, and tenant-wide mode hides every write affordance including
  // "+ Create". The button looked live and did nothing. Opening the create
  // form directly, scoped to a real account, actually lets the user add one.
  const handleAddKnowledgeBase = React.useCallback(() => {
    if (eligibleKbAccounts.length === 1) {
      kbForm.openCreate(eligibleKbAccounts[0].id);
    } else if (eligibleKbAccounts.length > 1) {
      setKbAccountPickerOpen(true);
    }
    // Zero eligible accounts: nothing to scope the create to. Not reachable
    // in practice — the accounts panel gates the rest of the card — so this
    // is a silent no-op rather than a dead-end error state.
  }, [eligibleKbAccounts, kbForm]);

  const handlePickKbAccount = React.useCallback(
    (accountId: string) => {
      setKbAccountPickerOpen(false);
      kbForm.openCreate(accountId);
    },
    [kbForm]
  );

  // A chip click already knows which account it belongs to — the row itself
  // carries it — so unlike Add, it never needs the picker.
  const handleOpenKnowledgeBase = React.useCallback(
    (kb: ConnectedKnowledgeBase) => {
      if (!kb.account_id) return;
      setPendingKnowledgeBaseId(kb.id);
      // `openEdit` always resolves (it catches its own errors, see the hook)
      // — clearing here on either outcome is what stops the chip's busy
      // state outliving the fetch it names.
      kbForm.openEdit(kb.account_id, kb).finally(() => setPendingKnowledgeBaseId(null));
    },
    [kbForm]
  );

  // Turning the last chip off would leave a card with nothing required and no
  // way to read it, so the model treats an empty selection as every module
  // selected. Toggling is therefore always safe — there is no dead end.
  const onToggleModule = React.useCallback((id: string) => {
    setSelectedModules((prev) => (prev.includes(id) ? prev.filter((m) => m !== id) : [...prev, id]));
  }, []);

  const closeAccountModal = React.useCallback(
    (saved?: boolean) => {
      setAccountModal(null);
      if (saved) {
        refreshReadiness();
      }
    },
    [refreshReadiness]
  );

  // #41115: a self-hosted account alone collects nothing — it needs a VM
  // Agent integration before any forager exists, and that step lives on a
  // different route entirely (not a registry-resolvable `openIntegration`
  // target), easy to leave for later and forget. Opens the same generic,
  // schema-driven form the real Integrations page uses for `vm_agent` (its
  // own account picker handles scoping to the one just created), mirroring
  // how Kubernetes's own wizard shows its install step right after step 1 —
  // just as a second modal rather than a second step of the same one, since
  // AddSelfHostedAccountModal is shared with pages outside Setup and isn't
  // built as an inline two-step wizard.
  const closeSelfHostedAccountModal = React.useCallback(
    (saved?: boolean) => {
      closeAccountModal(saved);
      if (saved) setIntegrationModal({ type: 'vm_agent', label: 'Proxy Agent', editData: null });
    },
    [closeAccountModal]
  );

  // The install step for a K8s/self-hosted account that's still `partial` on
  // its agent — reached by clicking that account's own chip. A locked-to-
  // /setup first-time user has no other way back to it: the credentials are
  // shown once at creation and never stored, and the app-wide reminder that
  // would normally point this out (`PendingAgentInstallBanner`) is
  // deliberately suppressed on this exact route (see its own comment) to
  // avoid duplicating this row's state. Self-hosted reuses the same `vm_agent`
  // form the account-create flow already opens — safe to reopen even if a
  // Proxy Agent integration exists from an earlier, abandoned attempt, since
  // the generic form's own account picker just lets the user pick this
  // account again. K8s has no such form to reopen, so it gets its own small
  // dialog that fetches a fresh install command on demand.
  const reopenAgentInstall = React.useCallback((account: ItemAccountRow) => {
    if (account.cloudProvider?.toLowerCase() === 'selfhosted') {
      setIntegrationModal({ type: 'vm_agent', label: 'Proxy Agent', editData: null });
    } else {
      setK8sAgentInstallAccount(account);
    }
  }, []);

  // The dialog polls agent health on its own, entirely separate from this
  // page's own readiness fetch — closing it after it reports "connected"
  // used to leave the account chip showing stale `partial` state until a
  // full reload (#41892). Always refresh on close, not only once connected:
  // the dialog has no success signal to key off either way, same reasoning
  // as `openIntegration`'s chat OAuth popup handling above.
  const closeK8sAgentInstall = React.useCallback(() => {
    setK8sAgentInstallAccount(null);
    refreshReadinessInputs();
  }, [refreshReadinessInputs]);

  const closeIntegrationModal = React.useCallback(
    (saved?: boolean) => {
      setIntegrationModal(null);
      if (saved) {
        refreshReadinessInputs();
        // The AI/alerts panels' chip labels are a separate fetch from
        // readiness (see `fetchAiIntegrations`/`fetchAlertIntegrations`), so a
        // just-saved name/token change needs its own refresh too —
        // `refreshReadinessInputs` alone would leave the chip showing the
        // pre-edit detail until the next full reload.
        fetchAiIntegrations();
        fetchAlertIntegrations();
      }
    },
    [refreshReadinessInputs, fetchAiIntegrations, fetchAlertIntegrations]
  );

  const openIntegration = React.useCallback(
    (route: string) => {
      // Skills has no integration form of its own — its Add opens the
      // Knowledge Base create form directly (see handleAddKnowledgeBase):
      // the account-scoped popup, not the tenant-wide b-Cortex modal this
      // used to hand off to.
      if (route === 'KNOWLEDGE_BASE') {
        handleAddKnowledgeBase();
        return;
      }
      // A Teams team is connected from Teams itself, so there is nothing to
      // open — only instructions to show (rendered for `ms_teams` below).
      if (route === 'MSTEAMS') {
        setIntegrationModal({ type: 'ms_teams', label: 'Microsoft Teams', editData: null });
        return;
      }
      // Slack has no form of its own to show — connecting is a single "open
      // this OAuth URL, wait for the popup to close" action (see
      // chatOAuthInstall.ts's own doc comment). There's nothing to put in the
      // modal slot; just start it, and refresh once the popup closes the same
      // way the real Integrations page does — it has no success/failure signal
      // either, only the close itself.
      const chatInstallUrl = CHAT_OAUTH_INSTALL_URLS[route];
      if (chatInstallUrl) {
        openChatOAuthInstall(route.toLowerCase(), chatInstallUrl, () => closeIntegrationModal(true));
        return;
      }
      const info = providerIndex[route];
      setIntegrationModal({ type: info?.types?.[0] || route.toLowerCase(), label: info?.label || route, editData: null });
    },
    [providerIndex, handleAddKnowledgeBase, closeIntegrationModal]
  );

  // A chat app's default channel is picked here, in place — a locked
  // first-time user can only ever be on /setup, so a hand-off to its
  // Integrations page reads as broken (#13). Each dialog makes the same save
  // that page's own "Map Channel" / "Set as default" does.
  const openDefaultChannelSetup = React.useCallback(
    (route: string) => {
      if (route === 'MSTEAMS') {
        setTeamsDefaultChannelOpen(true);
        return;
      }
      if (route === 'GOOGLE_CHAT') {
        setIntegrationModal({ type: 'google_chat_space', label: 'Google Chat', editData: null });
        return;
      }
      setChatDefaultChannelFor({ provider: route.toLowerCase(), label: providerIndex[route]?.label || route });
    },
    [providerIndex]
  );

  const closeGoogleChatSetup = React.useCallback(() => {
    setPendingGoogleChatSpace(null);
    closeIntegrationModal(false);
  }, [closeIntegrationModal]);

  const togglePanel = React.useCallback((id: string) => setExpandedPanel((prev) => (prev === id ? '' : id)), []);
  // A summary row opens its panel in the checklist and brings it into view.
  const openPanelFromSummary = React.useCallback((id: string) => {
    setExpandedPanel(id);
    const card = document.getElementById(`${CARD_ID}-${id}`) || document.getElementById(CARD_ID);
    card?.scrollIntoView?.({ behavior: 'smooth', block: 'start' });
  }, []);
  const toggleWhy = React.useCallback((id: string) => setOpenWhy((prev) => ({ ...prev, [id]: !prev[id] })), []);
  const togglePicker = React.useCallback((id: string) => setOpenPicker((prev) => ({ ...prev, [id]: !prev[id] })), []);

  if (loading) {
    return <SetupCenterSkeleton />;
  }

  // The card lives on its own route now, so there is no "stop nagging" case to
  // handle: a complete tenant that opens /setup sees every panel green, which is
  // the honest answer. The old `done === total` early return existed only
  // because the card squatted on the home page, and it was what left a gated
  // user with no Finish button on screen and no way to unlock the product.
  //
  // A failed lookup is different: with no readiness there is nothing truthful to
  // draw, and guessing "nothing is connected" would be worse than saying so.
  if (!readiness) {
    const retry = () => {
      setRetrying(true);
      refreshGate();
      Promise.resolve(refreshReadinessInputs())
        .then((next) => {
          if (!next) snackbar.error("Still couldn't load your setup. Try again in a moment.");
        })
        .finally(() => setRetrying(false));
    };
    return (
      <Card id={`${CARD_ID}-unavailable`} data-testid={`${CARD_ID}-unavailable`} size='md' elevation='flat'>
        <EmptyState
          size='page'
          icon={<SyncProblemOutlinedIcon />}
          title="We couldn't load your setup"
          description={
            <>
              The checklist didn&apos;t load, but nothing you&apos;ve already connected is affected. Your accounts and integrations keep running as
              normal.
              <br />
              Try again, and if it keeps failing, reload the page.
            </>
          }
        >
          <Button tone='primary' size='md' data-testid='setup-retry' loading={retrying} onClick={retry}>
            Try again
          </Button>
        </EmptyState>
      </Card>
    );
  }

  const { panels, percent, done, total, essentialDone, essentialTotal, connectedProviders, isFreshTenant } = readiness;
  const essentialsLeft = essentialTotal - essentialDone;
  // The user's first screen in the app, seen until they leave for the
  // dashboard: one welcoming line, the same welcome in every state, with
  // what is left said in the line under it.
  const sessionName = String(getUserSession()?.user?.name ?? '').trim();
  const firstName = sessionName && !sessionName.includes('@') ? sessionName.split(/\s+/)[0] : '';
  const welcome = `Welcome to ${brandTitle}${firstName ? `, ${firstName}` : ''}!`;
  const setupHeading = isFreshTenant
    ? `${welcome} Let's get you set up.`
    : essentialsLeft > 0
    ? `${welcome} Let's finish setting up.`
    : done < total
    ? `${welcome} You're ready to go.`
    : `${welcome} You're all set.`;
  const followUps = connectedProviders
    .flatMap((p) => (PROVIDER_FOLLOW_UPS[p] || []).map((f) => ({ provider: p, ...f })))
    .filter((f) => !acknowledgedFollowUps.includes(`${f.provider}:${f.text}`));
  const acknowledgeFollowUps = () => {
    const keys = followUps.map((f) => `${f.provider}:${f.text}`);
    apiUser.acknowledgeSetupFollowUps(keys, followUpTenantId);
    setAcknowledgedFollowUps((prev) => [...prev, ...keys]);
  };
  const [accountsPanel, ...rest] = panels;
  // `hasCloudAccount` is existence, which is no longer the gate's own
  // threshold either — SetupGateContext now keys on the same per-row
  // "actually connecting or connected" check this exit row always has.
  // Kept separate from `SetupGateContext` regardless: the exit
  // row asks "is there somewhere real to send them", answered from the
  // panel's own already-fetched rows, not a second read of the gate's own
  // (differently-scoped) account lookup. A bare row that exists but hasn't
  // actually connected (a K8s account still `partial`, agent not checked in
  // yet) must not count here either.
  //
  // That's a per-account question, not the panel's own aggregate: with two
  // accounts, one done and one still installing, `accountsPanel.state` is
  // `partial` (worst-wins — correct, and left alone, for the progress bar and
  // this card's own status glyph, which must keep saying something here is
  // unfinished). But the exit button asks "is there anywhere real to send
  // them", and there already is — so it reads the per-account rows directly
  // instead, and unlocks the moment any one of them is actually done.
  const canGoToDashboard = (accountsPanel.items.find((i) => i.id === 'account')?.accounts ?? []).some((a) => a.state === 'done');
  // Same condition the exit bar itself renders on, below — kept as one flag
  // so the two can't drift apart. Reserves room at the foot of the panel
  // stack so its last card is never hidden behind the fixed bar sitting on
  // top of it; generous on purpose, since the bar's own text can wrap to two
  // lines on a narrow viewport.
  const exitBarVisible = canWrite;

  // A non-admin who reaches here on a tenant with no connected account (see
  // SetupGateContext's own doc comment for why they're sent here at all now)
  // has nothing below they could act on — showing the checklist, even
  // read-only the way the `!canWrite` notes further down do once an account
  // exists, would just tease actions that aren't theirs to take. One line
  // instead. `hasConnectedAccount` is the exact signal that sent them here,
  // not a second, possibly-disagreeing computation of the same question.
  if (!canWrite && hasConnectedAccount === false) {
    return (
      <Box data-testid='setup-ask-admin'>
        {/* `no-permissions` over `first-time`: what's special about this render
            path isn't that the tenant is new (an admin on the same tenant sees
            the full checklist instead) — it's that this viewer specifically
            can't act on it. `surface`, since this replaces the page's entire
            content rather than sitting inside one of the bordered Cards below. */}
        <EmptyState
          size='page'
          surface
          illustration='no-permissions'
          title={`${brandTitle} hasn't been set up yet`}
          description="Ask a tenant administrator to connect an account. There's nothing to do here until then."
        />
      </Box>
    );
  }

  const DedicatedAccountModal = integrationModal ? DEDICATED_ACCOUNT_MODALS[integrationModal.type] : undefined;

  return (
    <Box
      data-testid={CARD_ID}
      sx={{ mb: 'var(--ds-space-4)', display: 'flex', flexDirection: 'column', gap: 'var(--ds-space-3)', pb: exitBarVisible ? '104px' : 0 }}
    >
      {/* Two columns on wide screens: the checklist, and beside it a summary
          of what is connected that also carries the overall progress. */}
      <Box sx={{ display: 'flex', gap: 'var(--ds-space-4)', alignItems: 'flex-start' }}>
        <Box sx={{ flex: 1, minWidth: 0, display: 'flex', flexDirection: 'column', gap: 'var(--ds-space-3)' }}>
          {/* Accounts rides with the heading and the bar: it is the only panel that
          gates finishing, so separating it from the progress it drives would
          break the one causal link on the screen. */}
          <Card id={CARD_ID} size='md' elevation='flat'>
            <Box sx={{ display: 'flex', alignItems: 'flex-start', justifyContent: 'space-between', gap: 'var(--ds-space-3)' }}>
              <Typography
                sx={{
                  fontFamily: 'var(--ds-font-display)',
                  fontSize: 'var(--ds-text-heading)',
                  fontWeight: 'var(--ds-font-weight-semibold)',
                  color: 'var(--ds-brand-600)',
                }}
              >
                {setupHeading}
              </Typography>
              {/* The page has no top bar: this is what its Help menu offered here. */}
              <Box data-testid='setup-docs-link' sx={{ flexShrink: 0 }}>
                <Link href={docsUrl('/docs/features/')} openInNew>
                  Documentation
                </Link>
              </Box>
            </Box>
            <Typography data-testid='setup-heading-sub' sx={{ fontSize: 'var(--ds-text-small)', color: 'var(--ds-gray-600)' }}>
              {isFreshTenant
                ? 'Connect a cluster or cloud account to begin. Everything else builds on it.'
                : essentialsLeft > 0
                ? `${essentialsLeft} essential ${essentialsLeft === 1 ? 'panel' : 'panels'} left before the core workflow works end to end.`
                : `Essentials are done. The panels below widen what ${brandTitle} can do.`}
            </Typography>

            {/* Module chips. Changing them changes what is required, never what is
            shown — an item no selected module needs fades rather than
            disappearing, so nobody is quietly cut off from a capability.
            Gated on `!isFreshTenant`: with zero accounts there is nothing
            below yet for the filter to apply to. */}
            {canWrite && !isFreshTenant && (
              <Box
                sx={{
                  display: 'flex',
                  alignItems: 'center',
                  gap: 'var(--ds-space-2)',
                  flexWrap: 'wrap',
                  mt: 'var(--ds-space-2)',
                  mb: 'var(--ds-space-5)',
                }}
              >
                <Typography
                  sx={{
                    fontSize: 'var(--ds-text-caption)',
                    fontWeight: 'var(--ds-font-weight-medium)',
                    color: 'var(--ds-gray-600)',
                    textTransform: 'uppercase',
                    letterSpacing: '0.04em',
                  }}
                >
                  Set up for
                </Typography>
                <Tooltip
                  placement='top'
                  title='Pick the modules you plan to use. Each item below is then shown as used by them, optional, or not needed, and the progress count only includes what they use. Nothing is hidden: items you do not need fade out, but you can still connect them.'
                >
                  <Box
                    component='span'
                    tabIndex={0}
                    aria-label='What Set up for does'
                    data-testid='setup-modules-info'
                    sx={{ display: 'inline-flex', color: 'var(--ds-gray-500)', cursor: 'help', ml: 'calc(-1 * var(--ds-space-1))' }}
                  >
                    <InfoOutlinedIcon sx={{ fontSize: 14 }} />
                  </Box>
                </Tooltip>
                {MODULES.map((m) => {
                  const on = selectedModules.includes(m.id);
                  return (
                    <Chip
                      key={m.id}
                      size='xs'
                      // `pressed` is the DS's own toggle API — it resolves the chip
                      // to the filter variant and carries the aria state, which a
                      // raw aria-pressed on a chip would not.
                      pressed={on}
                      data-testid={`setup-module-${m.id}`}
                      onClick={() => onToggleModule(m.id)}
                    >
                      {m.label}
                    </Chip>
                  );
                })}
              </Box>
            )}

            {/* On wide screens the summary beside the checklist shows progress. */}
            <Box sx={{ mt: 'var(--ds-space-3)', mb: 'var(--ds-space-2)', display: { xs: 'block', lg: 'none' } }}>
              <ProgressBar
                id={`${CARD_ID}-progress`}
                value={percent}
                size='md'
                tone={essentialsLeft === 0 ? 'success' : 'info'}
                // ProgressBar reserves a fixed 80px label column with no overflow
                // handling, so anything longer than about 'N of N' wraps to a second
                // line and knocks the bar out of alignment — the unit can't be
                // spelled out here, which is why it is spelled out just below instead.
                label={`${done} of ${total}`}
                showValue
              />
              {/* Two denominators in two units, one above the other: the subtitle
              counts essential *panels*, this bar counts required *items* across
              every panel, essential or not. Nothing in either number's own text
              says so — "N panels left" reads like it could be the same axis as
              an adjacent, unlabeled "X of Y". One line breaks the assumption
              rather than trying to rename either number (known issues #16). */}
              {!isFreshTenant && essentialsLeft > 0 && (
                <Typography sx={{ fontSize: 'var(--ds-text-caption)', color: 'var(--ds-gray-500)', mt: 'var(--ds-space-1)' }}>
                  Counts everything your modules use, across every panel - not just the {essentialsLeft} essential{' '}
                  {essentialsLeft === 1 ? 'panel' : 'panels'} above.
                </Typography>
              )}
            </Box>

            {isFreshTenant ? (
              <>
                {/* No account yet, so nothing else can be opened — every integration
                form needs an account_id. One card: pick a provider, then a flat
                list of what unlocks the moment one exists. Not the six-card
                accordion below, which only makes sense once there's something
                to scope it to. */}
                {canWrite && (
                  <Box sx={{ mt: 'var(--ds-space-3)' }}>
                    <Typography
                      sx={{
                        fontSize: 'var(--ds-text-caption)',
                        fontWeight: 'var(--ds-font-weight-medium)',
                        color: 'var(--ds-gray-700)',
                        textTransform: 'uppercase',
                        letterSpacing: '0.04em',
                      }}
                    >
                      Start here - pick a provider
                    </Typography>
                    <Box sx={{ mt: 'var(--ds-space-2)' }}>
                      <ProviderPicker
                        itemId={accountsPanel.items[0].id}
                        providers={accountsPanel.items[0].providers}
                        stateByLabel={{}}
                        connectedProviders={connectedProviders}
                        onSelect={openAccountModal}
                      />
                    </Box>
                  </Box>
                )}

                <Box sx={{ mt: 'var(--ds-space-4)' }}>
                  <Typography
                    sx={{
                      fontSize: 'var(--ds-text-caption)',
                      fontWeight: 'var(--ds-font-weight-medium)',
                      color: 'var(--ds-gray-700)',
                      textTransform: 'uppercase',
                      letterSpacing: '0.04em',
                      mb: 'var(--ds-space-0)',
                    }}
                  >
                    Unlocks once an account exists
                  </Typography>
                  <Typography sx={{ fontSize: 'var(--ds-text-caption)', color: 'var(--ds-gray-600)', mb: 'var(--ds-space-2)' }}>
                    Every integration form asks which account it belongs to, so none of these can be opened yet. Connect one above and all five unlock
                    at once.
                  </Typography>
                  {rest.map((panel, idx) => (
                    <LockedPanelRow key={panel.id} panel={panel} first={idx === 0} />
                  ))}
                </Box>

                {!canWrite && (
                  <Typography sx={{ fontSize: 'var(--ds-text-caption)', color: 'var(--ds-gray-600)', fontStyle: 'italic', mt: 'var(--ds-space-3)' }}>
                    You need write access to connect accounts and integrations. This checklist shows what a tenant administrator still has to finish.
                  </Typography>
                )}
              </>
            ) : (
              <>
                <PanelBody
                  panel={accountsPanel}
                  expanded={expandedPanel === accountsPanel.id}
                  onToggle={() => togglePanel(accountsPanel.id)}
                  openWhy={openWhy}
                  openPicker={openPicker}
                  canWrite={canWrite}
                  onToggleWhy={toggleWhy}
                  onTogglePicker={togglePicker}
                  onSelect={openAccountModal}
                  connectedProviders={connectedProviders}
                  selectedModules={selectedModules}
                  onReopenAgentInstall={reopenAgentInstall}
                  canOpenAccountHealth={!locked}
                />

                {followUps.length > 0 && (
                  <Box sx={{ mt: 'var(--ds-space-4)' }}>
                    <Banner
                      tone='info'
                      surface='section'
                      title='Worth checking on the accounts you have'
                      message={followUps.map((f) => (
                        <Box key={`${f.provider}-${f.text}`} component='span' sx={{ display: 'block', mt: 'var(--ds-space-1)' }}>
                          {f.provider}: {f.text}
                        </Box>
                      ))}
                      actions={[{ id: 'setup-followups-ack', label: 'Got it', onClick: acknowledgeFollowUps }]}
                      actionsPlacement='inline'
                    />
                  </Box>
                )}
              </>
            )}
          </Card>

          {!isFreshTenant && (
            <>
              {rest.map((panel) => (
                <Card key={panel.id} id={`${CARD_ID}-${panel.id}`} data-testid={`setup-panel-${panel.id}`} size='sm' elevation='flat'>
                  <PanelBody
                    panel={panel}
                    expanded={expandedPanel === panel.id}
                    onToggle={() => togglePanel(panel.id)}
                    openWhy={openWhy}
                    openPicker={openPicker}
                    canWrite={canWrite}
                    onToggleWhy={toggleWhy}
                    onTogglePicker={togglePicker}
                    onSelect={openIntegration}
                    connectedProviders={connectedProviders}
                    connectedIntegrationsByType={aiIntegrations}
                    onOpenConnectedIntegration={openConnectedIntegration}
                    alertIntegrationsByType={alertIntegrations}
                    connectedKnowledgeBases={knowledgeBases}
                    onOpenKnowledgeBase={handleOpenKnowledgeBase}
                    pendingKnowledgeBaseId={pendingKnowledgeBaseId}
                    selectedModules={selectedModules}
                    onSetDefaultChannel={openDefaultChannelSetup}
                  />
                </Card>
              ))}

              {!canWrite && (
                <Typography sx={{ fontSize: 'var(--ds-text-caption)', color: 'var(--ds-gray-600)', fontStyle: 'italic' }}>
                  You need write access to connect accounts and integrations. This checklist shows what a tenant administrator still has to finish.
                </Typography>
              )}
            </>
          )}
        </Box>
        <Box
          data-testid='setup-summary'
          sx={{ display: { xs: 'none', lg: 'block' }, width: 300, flexShrink: 0, position: 'sticky', top: 'var(--ds-space-4)' }}
        >
          <SetupSummary
            panels={panels}
            percent={percent}
            done={done}
            total={total}
            requiredItems={readiness.requiredItems}
            essentialsLeft={essentialsLeft}
            isFreshTenant={isFreshTenant}
            onOpenPanel={openPanelFromSummary}
          />
        </Box>
      </Box>

      {/* A fixed footer, not a row in the stack — reachable without scrolling
          back down through however many panels are expanded, the same reason
          `Card`'s own `elevation='floating'` doc comment names for this exact
          shape (a sticky/fixed surface that needs to visually separate itself
          from content scrolling underneath it). There is no Save: nothing
          here is a draft, every connection is already live.

          The outer strip spans the full viewport so it can center the card
          the same way the page itself is centered, without knowing the
          sidebar's width — and stays `pointerEvents: 'none'` outside the
          card itself so it never intercepts a click meant for whatever
          (sidebar, a scrolled panel's own button) is underneath its empty
          margins. Only the card re-enables pointer events.

          It now unlocks too — see `handleGoToDashboard` above. Pressing it
          persists `setup_completed` (SetupGateContext's own new signal, #9)
          before navigating, so the gate stops redirecting back here for
          good. `canGoToDashboard` below still asks a stricter question on
          purpose for *when this button may be pressed at all*: is there a
          *finished*
          account to actually look at — any one, not every one. A lone K8s
          row still `partial` (agent not connected yet) leaves this disabled
          even though the gate is already open — pressing it while it's live
          never sends someone to a dashboard with nothing on it yet. A second
          account still installing does not hold this back once a first one
          is done: there is already somewhere real to send them. Stays visible
          on a fresh tenant with zero accounts too — `canGoToDashboard`'s copy
          says what's still needed and the button stays disabled, rather than
          the whole bar vanishing and leaving no on-screen answer to "what do
          I do now". */}
      {exitBarVisible && (
        <Box sx={{ position: 'fixed', bottom: 0, left: 80, right: 0, zIndex: 10, pointerEvents: 'none' }}>
          <Box sx={{ maxWidth: 1240, mx: 'auto', px: 'var(--ds-space-4)', pointerEvents: 'auto' }}>
            <Card elevation='floating' size='sm' sx={{ borderRadius: 'var(--ds-radius-xl) var(--ds-radius-xl) 0 0' }}>
              <Box sx={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 'var(--ds-space-3)', flexWrap: 'wrap' }}>
                <Box sx={{ display: 'flex', alignItems: 'center', gap: 'var(--ds-space-2)' }}>
                  {canGoToDashboard ? (
                    <CelebrationOutlinedIcon sx={{ fontSize: 'var(--ds-text-heading)', color: 'var(--ds-green-600)' }} />
                  ) : (
                    <InfoOutlinedIcon sx={{ fontSize: 'var(--ds-text-heading)', color: 'var(--ds-blue-400)' }} />
                  )}
                  <Typography sx={{ fontFamily: 'var(--ds-font-display)', fontSize: 'var(--ds-text-body-lg)', color: 'var(--ds-gray-700)' }}>
                    {canGoToDashboard
                      ? `Nice work! To get the best out of ${brandTitle}, please add more integrations.`
                      : `You need at least one connected account to use ${brandTitle}.`}
                  </Typography>
                </Box>
                <Button
                  tone='primary'
                  size='md'
                  disabled={!canGoToDashboard || markingSetupComplete}
                  loading={markingSetupComplete}
                  data-testid='setup-go-to-dashboard'
                  trailingAccent={<ArrowForwardIcon />}
                  onClick={handleGoToDashboard}
                >
                  Go to dashboard
                </Button>
              </Box>
            </Card>
          </Box>
        </Box>
      )}

      {integrationModal &&
        (integrationModal.type === 'llm' ? (
          <AddLLMConfigModal
            open
            onClose={() => closeIntegrationModal(false)}
            editData={integrationModal.editData}
            onSaved={() => closeIntegrationModal(true)}
          />
        ) : integrationModal.type === 'google_chat_space' ? (
          // Google Chat has no in-app "start" action (#41112): an admin adds
          // the bot to a space, and its Connect card links back with the space
          // id. The dialog binds that space and picks the default, in place.
          <GoogleChatSetupDialog
            open
            onClose={closeGoogleChatSetup}
            onSaved={refreshReadiness}
            pendingSpace={pendingGoogleChatSpace}
            canConnect={canWrite}
            brandTitle={brandTitle}
          />
        ) : integrationModal.type === 'ms_teams' ? (
          // The bot's link goes to /integrations/ms-teams/connect, a page that
          // sits outside the setup gate, so it works while this tenant is still
          // locked. The tab-focus refresh above picks the new team up on return.
          <Modal
            open
            handleClose={() => closeIntegrationModal(false)}
            title='Connect Microsoft Teams'
            subtitle='Connects from inside Microsoft Teams - nothing to sign into here.'
            actionButtons={
              <Box sx={{ display: 'flex', justifyContent: 'flex-end', gap: 'var(--ds-space-3)', p: `var(--ds-space-3) var(--ds-space-5)` }}>
                <Button id='close-teams-connect-btn' tone='secondary' size='md' onClick={() => closeIntegrationModal(false)}>
                  Close
                </Button>
              </Box>
            }
          >
            <Typography sx={{ fontSize: 'var(--ds-text-body)', color: 'var(--ds-gray-700)', lineHeight: 1.5, p: 'var(--ds-space-5)', pt: 0 }}>
              Add {brandTitle ? `the ${brandTitle} app` : 'the app'} to a team in Microsoft Teams, then open the link it posts (or @mention it) to
              connect that team. Come back to this tab afterwards - it picks up the new team on its own.
            </Typography>
          </Modal>
        ) : integrationModal.type === 'otel_clickhouse' && !integrationModal.editData ? (
          <Modal
            open
            handleClose={() => closeIntegrationModal(false)}
            title='Connect OpenTelemetry'
            subtitle='Traces come in through the agent on your cluster - nothing to fill in here.'
            actionButtons={
              <Box sx={{ display: 'flex', justifyContent: 'flex-end', gap: 'var(--ds-space-3)', p: `var(--ds-space-3) var(--ds-space-5)` }}>
                <Button id='close-otel-connect-btn' tone='secondary' size='md' onClick={() => closeIntegrationModal(false)}>
                  Close
                </Button>
              </Box>
            }
          >
            <Box sx={{ display: 'flex', flexDirection: 'column', gap: 'var(--ds-space-3)', p: 'var(--ds-space-5)', pt: 0 }}>
              <Typography sx={{ fontSize: 'var(--ds-text-body)', color: 'var(--ds-gray-700)', lineHeight: 1.5 }}>
                The agent&apos;s OpenTelemetry collector receives your services&apos; traces and stores them in ClickHouse on the cluster. The agent
                install command turns both off, so turn them on:
              </Typography>
              <CodeBlock code={otelAgentEnableCommand(agentChart)} language='bash' />
              <Typography sx={{ fontSize: 'var(--ds-text-body)', color: 'var(--ds-gray-700)', lineHeight: 1.5 }}>
                Then send your services&apos; traces to the collector over OTLP. Traces is marked done here once the agent reports them, which can
                take a few minutes.
              </Typography>
            </Box>
          </Modal>
        ) : DedicatedAccountModal ? (
          <DedicatedAccountModal
            openModal
            handleClose={(saved?: boolean) => closeIntegrationModal(saved)}
            tool={integrationModal.type}
            editConfig={integrationModal.editData}
          />
        ) : (
          <IntegrationDynamicFormModal
            openModal
            handleClose={(saved?: boolean) => closeIntegrationModal(saved)}
            integrationName={integrationModal.type}
            title={integrationModalTitle(integrationModal)}
            subtitle={getIntegrationDescription(integrationModal.type)}
            integrationData={[]}
            // `{}` for Add, as ListIntegrations passes it: the modal reads a
            // bare `null` differently on save (it adds an empty webhook
            // `token` value the Integrations page never sends).
            editData={integrationModal.editData ?? {}}
          />
        ))}

      {/* Same in-place treatment for accounts: these are the exact modals
          /accounts/account-form?cloudProvider=X mounts, reached here directly
          instead of through that page's own listing view. */}
      {accountModal === 'K8S' && <K8sAccountModal openModal handleClose={closeAccountModal} handleOnAccountCreate={refreshReadiness} />}
      {accountModal === 'AWS' && <AddAwsAccountModal open onClose={closeAccountModal} onAccountCreated={refreshReadiness} />}
      {accountModal === 'GCP' && <AddGcpAccountModal open onClose={closeAccountModal} onAccountCreated={refreshReadiness} />}
      {accountModal === 'AZURE' && <AddAzureAccountModal open onClose={closeAccountModal} onAccountCreated={refreshReadiness} />}
      {accountModal === 'SELFHOSTED' && <AddSelfHostedAccountModal open onClose={closeSelfHostedAccountModal} />}
      <K8sAgentInstallDialog open={!!k8sAgentInstallAccount} onClose={closeK8sAgentInstall} account={k8sAgentInstallAccount} />
      <TeamsDefaultChannelDialog open={teamsDefaultChannelOpen} onClose={() => setTeamsDefaultChannelOpen(false)} onSaved={refreshReadiness} />
      <ChatDefaultChannelDialog
        open={!!chatDefaultChannelFor}
        provider={chatDefaultChannelFor?.provider}
        displayName={chatDefaultChannelFor?.label}
        onClose={() => setChatDefaultChannelFor(null)}
        onSaved={refreshReadiness}
      />

      {/* Only shown when Add on Skills has more than one account to choose
          from — a single eligible account skips straight to the create form. */}
      {kbAccountPickerOpen && (
        <Modal open handleClose={() => setKbAccountPickerOpen(false)} title='Which account is this knowledge base for?' width='sm'>
          <Box sx={{ padding: 'var(--ds-space-5)' }}>
            <Typography sx={{ fontSize: 'var(--ds-text-small)', color: 'var(--ds-gray-600)', mb: 'var(--ds-space-4)' }}>
              A knowledge base belongs to one account. Choose which one, then add it.
            </Typography>
            <Box data-testid='setup-kb-account-picker'>
              <Select
                id='setup-kb-account-picker'
                size='sm'
                placeholder='Select an account'
                value={null}
                options={eligibleKbAccounts.map((a) => ({ value: a.id, label: a.account_name || a.id }))}
                onChange={handlePickKbAccount}
              />
            </Box>
          </Box>
        </Modal>
      )}

      {kbForm.open && (
        <KnowledgeBaseFormModal
          open
          onClose={kbForm.close}
          onSubmit={kbForm.handleSubmit}
          editKnowledgeBase={kbForm.editKnowledgeBase}
          loading={kbForm.submitting}
          agents={kbForm.agents}
          agentsLoading={kbForm.agentsLoading}
          tools={kbForm.tools}
          toolsLoading={kbForm.toolsLoading}
          contextTagOptions={kbForm.contextTagOptions}
          contextTagsLoading={kbForm.contextTagsLoading}
          initialAgentIds={kbForm.formAgentIds}
        />
      )}
    </Box>
  );
};

export default SetupCenter;
