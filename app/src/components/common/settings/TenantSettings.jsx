import React, { useEffect, useMemo, useState } from 'react';
import Link from 'next/link';
import { Box, Typography } from '@mui/material';
import SettingsOutlinedIcon from '@mui/icons-material/SettingsOutlined';
import LabelOutlinedIcon from '@mui/icons-material/LabelOutlined';
import TuneOutlinedIcon from '@mui/icons-material/TuneOutlined';
import OpenInNewIcon from '@mui/icons-material/OpenInNew';
import VisibilityOutlinedIcon from '@mui/icons-material/VisibilityOutlined';
import VisibilityOffOutlinedIcon from '@mui/icons-material/VisibilityOffOutlined';
import SearchIcon from '@mui/icons-material/Search';
import TenantAccountCommonSettings from '@shared/settings/TenantAccountCommonSettings';
import {
  EMPTY_TRACE_LABEL_SETTINGS,
  TRACE_LABEL_ADVANCED_FIELDS,
  TRACE_LABEL_FIELDS,
  traceLabelsToSettings,
  traceSettingsToLabelsValue,
} from '@shared/settings/labelMapperFields';
import { Input } from '@ui/Input';
import Loader from '@shared/Loader';
import { Button } from '@ui/Button';
import { Checkbox } from '@ui/Checkbox';
import Tabs from '@shared/navigation/Tabs';
import useAdminAction from '@components/user-management/useAdminAction';
import { Card } from '@ui/Card';
import { Switch } from '@ui/Switch';
import { Banner } from '@ui/Banner';
import FilterDropdown from '@ui/FilterDropdown';
import CustomTable from '@shared/tables/CustomTable';
import DsTooltip from '@ui/Tooltip';
import SafeIcon from '@shared/icons/SafeIcon';
import { infoIcon } from '@assets';
import { ds } from '@utils/colors';
import { useBrandingConfig, fillBrandTokens, toAssistantLabel } from '@hooks/useTenantBranding';
import {
  deleteTenantAttributes,
  getFeatures,
  getTenantAttributes,
  updateTenantFeatureFlag,
  updateTenantName,
  upsertTenantAttributes,
} from '@lib/UserService';
import { toast as snackbar } from '@ui/Toast';
import { parseHttpResponseBodyMessage, safeJSONParse } from 'src/utils/common';
import { canEditSignInSettings, canEditTenantSettings, fetchFeatureFlagsForTenant, missingPermissionMessage } from '@lib/auth';
import { HIDDEN_FEATURES, displayedFromStored, effectiveFeatureChoice } from '@lib/featureFlags';
import { fuzzyTokenMatches, MIN_FUZZY_TOKEN_LENGTH, wordsOf } from '@lib/navSearchPages';
import { useSession } from 'next-auth/react';
import apiUserManagement from '@api1/user';

const DEFAULT_SUBJECT_NAME_LABELS = [
  'destination_workload_name',
  'src_workload_name',
  'deployment',
  'daemonset',
  'statefulset',
  'app_id',
  'nb_alert_job',
  'service_name',
  'service.name',
  'pod',
  'pod_name',
  'container',
  'nb_resource_id',
  'job',
];
const DEFAULT_NAMESPACE_LABELS = ['destination_workload_namespace', 'namespace', 'k8s_namespace', 'k8s.namespace.name'];
const DEFAULT_SEVERITY_LABELS = ['severity'];

const COMMON_WEBHOOK_LABEL_KEYS = [
  'alertname',
  'severity',
  'priority',
  'level',
  'namespace',
  'destination_workload_namespace',
  'k8s_namespace',
  'k8s.namespace.name',
  'service_name',
  'service.name',
  'app_id',
  'app_name',
  'deployment',
  'daemonset',
  'statefulset',
  'pod',
  'pod_name',
  'container',
  'job',
  'instance',
  'cluster',
  'team',
  'env',
  'environment',
  'executor_name',
  'saas_env',
  'destination_workload_name',
  'src_workload_name',
  'nb_alert_job',
  'nb_resource_id',
  'monitorName',
  'rulename',
  'related_logs',
  'rule_id',
  'rule_type',
];

const SectionHeader = ({ title, description }) => (
  <Box>
    {title && <Typography sx={{ fontSize: ds.text.title, fontWeight: ds.weight.semibold, color: ds.gray[700] }}>{title}</Typography>}
    {description && <Typography sx={{ fontSize: ds.text.small, color: ds.gray[500], mt: ds.space[0] }}>{description}</Typography>}
  </Box>
);

// pr clears the fixed Nubi chat launcher (56px, 32px off the corner), which otherwise overlaps
// the Save on a short tab like Traces.
const SaveFooter = ({ onSave, loading, disabled }) => (
  <Box
    sx={{
      display: 'flex',
      justifyContent: 'flex-end',
      mt: ds.space[5],
      pt: ds.space[4],
      pr: ds.space.mul(0, 28),
      borderTop: `1px solid ${ds.gray[200]}`,
    }}
  >
    <Button size='md' onClick={onSave} loading={loading} disabled={disabled} sx={{ minWidth: ds.space.mul(0, 70) }}>
      Save
    </Button>
  </Box>
);

// Hand-maintained: the DB catalog (public.feature) has no when/why columns yet, so a flag missing here just falls back to its own description.
// A function taking the brand, not a constant: two entries name the product, which
// is tenant-branded and only resolved once /api/public/app_config has landed.
const featureRecommendedContent = (baseTitle, assistantName) => ({
  ANOMALY_DETECTION: {
    description:
      'Watches CPU, memory, latency, replica counts, error rates and cloud spend, and raises an event when a metric leaves its learned baseline.',
    whenToTurnOn: 'You want regressions surfaced that nobody wrote an alert rule for.',
    why: 'Baseline detection creates events of its own, so tenants already alerting on the same signals would get duplicates.',
  },
  TRIAGE_LLM_SCORING: {
    description: 'Classifies each alert and applies a fixed policy to derive a P0-P3 priority, replacing the severity x environment formula.',
    whenToTurnOn: 'Leave on. Turn off only if you need priorities to follow the severity your alert sources declare.',
    why: 'The legacy formula only sees declared severity and environment. Classification reads the alert itself; the deterministic policy keeps the result reproducible and auditable.',
  },
  WEBHOOK_LLM_RESOLUTION: {
    description: 'Works out which service, workload or cluster a generic webhook alert is about when the payload has no matchable labels.',
    whenToTurnOn: 'A meaningful share of your alerts arrive over generic webhooks rather than a first-class integration.',
    why: 'Free-text webhook alerts land unattached and cannot be investigated or grouped.',
  },
  EVENT_AUTO_AI_SUMMARY: {
    description:
      'Analyses each event on arrival and attaches a summary, so responders open an event that already has context. Master switch for auto-analysis.',
    whenToTurnOn: 'Leave on. Turn off per account when trialling, or when a noisy account should only be analysed on request.',
    why: 'Top of the automatic pipeline: every downstream stage depends on it. Also the single lever to stop model spend on unattended events.',
  },
  EVENT_INVESTIGATION_SKIP_SERVICE_LABEL_CHECK: {
    description:
      'Lets investigation run on events that carry no service label instead of skipping them. Accuracy drops, because the subject has to be inferred.',
    whenToTurnOn: 'Your alerts genuinely lack service labels and you accept lower-confidence results while labelling is fixed upstream.',
    why: 'The label check is a quality gate. Some estates do not label consistently, and no investigation at all is worse than an approximate one.',
  },
  EVENT_AUTO_RAISE_PR_ENABLED: {
    description: 'Opens a draft pull request with a proposed fix when log analysis localises a code-level cause. Nothing merges automatically.',
    whenToTurnOn: 'Repository mapping is in place and your team will triage bot-authored PRs.',
    why: `The only flag that causes ${baseTitle} to write outside its own system, so it stays opt-in and requires a mapped repository.`,
  },
  MEMORY_MODULE: {
    description:
      'Lets the assistant carry context across sessions (your environment, decisions already made, patterns it has seen) instead of starting cold.',
    whenToTurnOn: 'Leave on. Turn off only if your company must not have the assistant keep context between conversations.',
    why: 'The difference between re-asking which cluster is production every session and knowing. Each user can still turn memory off for themselves in Privacy.',
  },
  AI_WORKFLOW_TOOLS: {
    description:
      "Lets the assistant run automations you have explicitly marked as AI-invokable, plus curated built-in actions. Every run needs in-chat confirmation and the user's own permissions.",
    whenToTurnOn: 'You have automations you trust and want them reachable from a conversation.',
    why: "Moves the assistant from advising to acting, so it carries three guardrails: per-workflow opt-in, confirmation, and the caller's permissions. This flag is the outermost.",
  },
  CHANNEL_AWARENESS: {
    description: `${toAssistantLabel(
      assistantName
    )} follows the messaging channels you opt in and uses the recent conversation as context when mentioned.`,
    whenToTurnOn: 'Incident work happens in chat and re-pasting context into every mention is the friction.',
    why: 'Reading a channel is sensitive, so it is opt-in per channel: enabling joins the channel and posts a visible disclosure, and reverts if the disclosure fails.',
  },
  EVENT_ANALYSIS_ON_CHANNEL: {
    description: 'Delivers event analysis into the incident channel as it completes, instead of leaving it to be found in the UI.',
    whenToTurnOn: 'Responders live in the channel and would not otherwise open the event.',
    why: 'Analysis is most useful during the incident, in the place the incident is being run. The trade-off is channel volume.',
  },
  AI_COST_REPORT: {
    description: 'A daily and month-to-date digest of your AI and LLM spend, delivered to Slack and shown on the Cost Report tab of LLM Analyser.',
    whenToTurnOn: 'Someone owns the AI budget and wants the number without opening the dashboard.',
    why: `Model usage is the one ${baseTitle} cost that moves with how much you use it. The digest makes that visible daily rather than at invoice time.`,
  },
  LLM_ANALYSER: {
    description: 'Adds the LLM Analyser tab to Optimise, breaking model cost and usage down by model, feature and account.',
    whenToTurnOn: 'You are actively tuning which features justify their model cost.',
    why: 'The spend report answers how much; this answers on what. Most tenants want the number long before the breakdown.',
  },
  UPGRADE_PLANNER: {
    description:
      'Reads your cluster configuration and produces a step-by-step Kubernetes upgrade plan, including deprecated APIs and workloads needing attention.',
    whenToTurnOn: 'An upgrade is on the roadmap and you want the blockers enumerated before starting.',
    why: 'Upgrade planning is periodic rather than continuous, and the plan is only as good as the collected inventory.',
  },
  AI_ANSWER_CONFIDENCE: {
    description:
      'Rates how well each investigation answer is backed by the tools that actually ran, and shows the result as a high/medium/low badge on the answer.',
    whenToTurnOn: 'Responders act on investigation answers directly and you want the weakly-supported ones to say so before someone does.',
    why: 'A separate grading pass, so a model that wrote a thin answer cannot also mark it confident. It costs one extra AI call per investigation, which is why it is per-tenant rather than always on.',
  },
  LLM_TENANT_CONVERSATIONS: {
    description:
      'Lets a conversation start on several accounts at once. The assistant starts on the picked accounts and asks before using another one.',
    whenToTurnOn: 'Questions in your company often span clusters or clouds, and the people asking can read the accounts involved.',
    why: 'A conversation is hidden from anyone who cannot read every account it was given or used, so the team view shrinks as conversations span more accounts.',
  },
  CUSTOM_ROLES: {
    description: 'Tenant-defined roles carrying module-level Read, Write and Execute grants, additive to the built-in roles.',
    whenToTurnOn:
      'You need a role the built-ins do not express: auditor, workflow operator, cost analyst. Turning it back off is safe, definitions just stop applying.',
    why: 'Built-in roles are coarse. Because this switches on the grant mechanism that performs permission checks, it is admin-only and has a deployment-wide kill switch.',
  },
  WORKER_BEES: {
    description:
      'AI teammates with one job each: when their trigger fires they look into the problem, decide, and act, ask you first, or leave it alone, as far as each one is allowed.',
    whenToTurnOn:
      'You want recurring problems handled the same way every time, starting with suggestions only and widening once the track record is good.',
    why: 'A bee changes things only through its own automations, capped by each change’s risk, so it stays opt-in per tenant. Every bee starts at Suggest only until an admin moves its dial.',
  },
  OPTIMIZE: {
    description: 'Cost optimisation product tier: rightsizing, spend analysis and recommendations.',
    whenToTurnOn: 'Not a toggle. It changes with the plan.',
    why: 'A plan entitlement, tracked on the honour system rather than metered.',
  },
});

// Recommended Category and Who Can Change It are in the sheet but weren't part of the reviewed design, so they're omitted here.
const FEATURE_TABLE_HEADERS = [
  { name: 'Feature', width: '44%' },
  { name: 'When to turn it on', width: '27%' },
  { name: 'Why / notes', width: '12%', align: 'center' },
  { name: 'Toggle', width: '17%', align: 'right' },
];

// Where a flag surfaces once it's on: `route` for a plain in-app path, or `path`/`reason` when it needs context this modal doesn't have.
const FEATURE_NAVIGATION = {
  LLM_ANALYSER: { route: '/optimise#llm-analyser' },
  AI_COST_REPORT: { route: '/optimise#llm-analyser/cost-report' },
  CUSTOM_ROLES: { route: '/user-management#access-users/roles' },
  WORKER_BEES: { route: '/bees' },
  CHANNEL_AWARENESS: { route: '/user-management#integrations' },
  OPTIMIZE: { route: '/optimise' },
  UPGRADE_PLANNER: {
    path: 'Kubernetes › Details › Upgrade Planner',
    reason: 'Needs a cluster selected first, so it has no standalone link.',
  },
  ANOMALY_DETECTION: {
    path: 'Kubernetes › Details › Events › Anomaly',
    reason: 'Needs a cluster selected first, so it has no standalone link.',
  },
  AI_WORKFLOW_TOOLS: {
    path: 'Automation › a workflow’s settings',
    reason: 'Needs a specific workflow selected first, so it has no standalone link.',
  },
  MEMORY_MODULE: {
    path: 'Ask {Assistant} › Memory',
    reason: 'Lives inside the chat assistant panel — there is no dedicated screen to link to.',
  },
  AI_ANSWER_CONFIDENCE: {
    path: 'Ask {Assistant} › a completed investigation answer',
    reason: 'The badge sits on the answer itself, so it only appears once an investigation has run.',
  },
  LLM_TENANT_CONVERSATIONS: {
    path: 'Ask {Assistant} › account picker',
    reason: 'Lives inside the chat assistant panel — there is no dedicated screen to link to.',
  },
  WEBHOOK_LLM_RESOLUTION: { reason: 'Backend-only behavior — there is no screen it turns on or off.' },
  TRIAGE_LLM_SCORING: { reason: 'Backend-only behavior — there is no screen it turns on or off.' },
  EVENT_AUTO_AI_SUMMARY: { reason: 'Backend-only behavior — there is no screen it turns on or off.' },
  EVENT_ANALYSIS_ON_CHANNEL: { reason: 'Backend-only behavior — there is no screen it turns on or off.' },
  EVENT_INVESTIGATION_SKIP_SERVICE_LABEL_CHECK: { reason: 'Backend-only behavior — there is no screen it turns on or off.' },
  EVENT_AUTO_RAISE_PR_ENABLED: { reason: 'Backend-only behavior — there is no screen it turns on or off.' },
};

const FeatureNavigationIcon = ({ feature }) => {
  const nav = FEATURE_NAVIGATION[feature.value];
  if (!nav) return null;
  const label = feature.display_name || feature.value;
  if (nav.route) {
    return (
      <DsTooltip title={`Open ${label}`} placement='top'>
        <Link href={nav.route} target='_blank' aria-label={`Open ${label}`} style={{ display: 'inline-flex', color: ds.gray[400] }}>
          <OpenInNewIcon sx={{ fontSize: 13 }} />
        </Link>
      </DsTooltip>
    );
  }
  return (
    <DsTooltip title={nav.path ? `${fillBrandTokens(nav.path)} — ${nav.reason}` : nav.reason} placement='top'>
      <Box component='span' aria-label={`${label} has no direct link`} sx={{ display: 'inline-flex', opacity: 0.4 }}>
        <OpenInNewIcon sx={{ fontSize: 13 }} />
      </Box>
    </DsTooltip>
  );
};

const FeatureNameCell = ({ feature, description, isOn, showFlagIds }) => (
  <Box minWidth={0} display='flex' flexDirection='column' gap='4px'>
    <Box display='flex' alignItems='flex-start' justifyContent='space-between' gap='8px'>
      <Box minWidth={0} display='flex' alignItems='center' gap='4px'>
        <Typography sx={{ fontSize: ds.text.body, fontWeight: ds.weight.medium, color: ds.gray[700] }}>
          {feature.display_name || feature.value}
        </Typography>
        {/* Only once the flag is on -- for an off feature there's nothing to navigate to. */}
        {isOn && <FeatureNavigationIcon feature={feature} />}
      </Box>
      {/* Raw id, right-aligned on the same line; omitted when there's no display name since the title is already the id. */}
      {showFlagIds && feature.display_name && (
        <Typography sx={{ fontSize: ds.text.caption, fontFamily: ds.font.mono, color: ds.gray[400], whiteSpace: 'nowrap', flexShrink: 0 }}>
          {feature.value}
        </Typography>
      )}
    </Box>
    {description && <Typography sx={{ fontSize: ds.text.small, color: ds.gray[600], lineHeight: 1.5 }}>{description}</Typography>}
  </Box>
);

const FeatureWhyCell = ({ text }) => {
  if (!text) return null;
  return (
    <DsTooltip title={text} placement='top'>
      <Box component='span' sx={{ display: 'inline-flex', opacity: 0.6 }}>
        <SafeIcon src={infoIcon} alt='Why it exists' width={14} height={14} />
      </Box>
    </DsTooltip>
  );
};

const FeatureToggleCell = ({ feature, choice, canEdit, saving, onChange }) => {
  // Plain on/off switch: with no override it shows the flag's shipped polarity instead of an unselected state.
  const effectiveChoice = effectiveFeatureChoice(feature, choice);
  return (
    <Switch
      size='md'
      checked={effectiveChoice === 'on'}
      onChange={(_, checked) => onChange(checked ? 'on' : 'off')}
      disabled={!canEdit || saving}
      aria-label={feature.display_name || feature.value}
    />
  );
};

const FEATURE_STATUS_DEFAULT = 'default';

// Write-path inverse of displayedFromStored (settings-only, so it stays here rather than in the shared lib).
const storedFromDisplayed = (choice, inverted) => {
  if (choice === 'default') {
    return FEATURE_STATUS_DEFAULT;
  }
  const on = choice === 'on';
  return (inverted ? !on : on) ? 'enabled' : 'disabled';
};

// Same ranking tiers as the header's global search (fuzzyTokenMatches) -- exact/prefix/substring
// beats a fuzzy, typo-tolerant match. Returns null when the query doesn't match at all.
const rankFeatureSearchMatch = (label, full, query, queryTokens) => {
  if (label === query) return 0;
  if (label.startsWith(query)) return 1;
  if (label.includes(query)) return 2;
  if (full.includes(query)) return 3;
  if (queryTokens.length === 0) return null;
  // One missed token is tolerated for 3+ token queries only.
  let missedCount = 0;
  let usedFuzzy = false;
  let words = null;
  for (const token of queryTokens) {
    if (full.includes(token)) continue;
    if (token.length >= MIN_FUZZY_TOKEN_LENGTH) {
      words = words ?? wordsOf(full);
      if (fuzzyTokenMatches(token, words)) {
        usedFuzzy = true;
        continue;
      }
    }
    missedCount += 1;
    if (missedCount > 1 || queryTokens.length < 3) {
      return null;
    }
  }
  if (missedCount === 1) return 6;
  return usedFuzzy ? 5 : 4;
};

// Synthetic id for the "All" tab ahead of the per-category feature tabs.
const ALL_FEATURES_GROUP_ID = 'all';

// Admin > Tenant Settings tab body — relocated here from an avatar-menu modal
// (see docs/ia-consolidation-plan.md), so this now mounts once as a page
// section rather than being opened/closed. `initialLoading` gates a
// full-section loader for the first fetch only, so a subsequent Save doesn't
// blank the page out from under the user — that used `loading` alone via the
// old modal wrapper's own overlay, which no longer exists here.
const TenantSettings = () => {
  const { title: baseTitle, assistantName } = useBrandingConfig();
  const { data: session, update } = useSession();
  const VALID_ROLES = ['tenant_admin', 'tenant_admin_readonly'];

  const [logSettings, setLogSettings] = useState({
    logPodLabel: '',
    logNamespaceLabel: '',
    logAppLabel: '',
  });
  const [traceSettings, setTraceSettings] = useState({ ...EMPTY_TRACE_LABEL_SETTINGS });
  const [loading, setLoading] = useState(false);
  const [initialLoading, setInitialLoading] = useState(true);
  const [activeTab, setActiveTab] = useState('general');
  const [activeLabelTab, setActiveLabelTab] = useState('log');
  const [activeFeatureGroup, setActiveFeatureGroup] = useState(ALL_FEATURES_GROUP_ID);
  const [featureSearch, setFeatureSearch] = useState('');

  // Admin Overview quick-links land here with ?action=settings-<tab> and select
  // the matching inner tab (identity/self-onboarding → General, labels → Label
  // Mapping, features → Features).
  useAdminAction(['settings-general', 'settings-labels', 'settings-features'], (action) => {
    const tab = { 'settings-general': 'general', 'settings-labels': 'labels', 'settings-features': 'features' }[action];
    if (tab) setActiveTab(tab);
  });
  const [showFlagIds, setShowFlagIds] = useState(false);
  // Each flag is on/off/default, since "default" (no explicit row) and "off" are distinct states for a default-on flag.
  const [featureChoices, setFeatureChoices] = useState({});
  // feature_id -> true while its toggle write is in flight, so the Switch is disabled and can't double-fire.
  const [savingFeatures, setSavingFeatures] = useState({});
  const [featureOptions, setFeatureOptions] = useState([]);
  const [tenantName, setTenantName] = useState(session?.tenant?.name);
  const [checkboxEnabled, setCheckboxEnabled] = useState(false);
  const [allowDomainValue, setAllowDomainValue] = useState('');
  const [defaultAuthRole, setDefaultAuthRole] = useState('');
  const [selectedObservabilityPlatform, setSelectedObservabilityPlatform] = useState('');
  const [webhookLabelMapping, setWebhookLabelMapping] = useState({
    subject_name_labels: DEFAULT_SUBJECT_NAME_LABELS,
    namespace_labels: DEFAULT_NAMESPACE_LABELS,
    severity_labels: DEFAULT_SEVERITY_LABELS,
  });
  const [webhookMappingSaved, setWebhookMappingSaved] = useState(false);
  const [webhookMappingModified, setWebhookMappingModified] = useState(false);
  const [savedSnapshot, setSavedSnapshot] = useState(null);

  // Read-only for anyone but a tenant admin, super admin, or `tenants:Write` holder -- mirrors the backend CanManage gate every write goes through.
  const canEdit = canEditTenantSettings();
  // Self-onboarding decides which tenant a new sign-in joins and its role: tenant admin only (#44752).
  const canEditSignIn = canEdit && canEditSignInSettings();

  // Must mirror every field handleSaveSettings writes; drives the Save button's dirty state.
  const currentSnapshot = useMemo(
    () =>
      JSON.stringify({
        tenantName,
        checkboxEnabled,
        allowDomainValue,
        defaultAuthRole,
        selectedObservabilityPlatform,
        logSettings,
        traceSettings,
        webhookLabelMapping,
      }),
    [tenantName, checkboxEnabled, allowDomainValue, defaultAuthRole, selectedObservabilityPlatform, logSettings, traceSettings, webhookLabelMapping]
  );
  const isDirty = savedSnapshot !== null && currentSnapshot !== savedSnapshot;

  useEffect(() => {
    if (!initialLoading && savedSnapshot === null) {
      setSavedSnapshot(currentSnapshot);
    }
  }, [initialLoading, savedSnapshot, currentSnapshot]);

  useEffect(() => {
    let cancelled = false;
    const fetchTenantAttributes = async () => {
      try {
        setLoading(true);
        // listUserTenants rides along here (not a separate parallel call) so tenantName is set
        // before initialLoading flips -- otherwise the dirty-check baseline is captured without it
        // and a late tenantName update starts the form out dirty. `.catch` keeps a tenant-list
        // failure from failing the whole settings load.
        const [tenantAttributes, features, tenantsRes] = await Promise.all([
          getTenantAttributes(),
          getFeatures(),
          apiUserManagement.listUserTenants(session?.user?.email).catch(() => null),
        ]);
        if (cancelled) {
          return;
        }
        if (features.length > 0) {
          setFeatureOptions(features.filter((f) => !HIDDEN_FEATURES.has(f.value)));
        }

        if (tenantAttributes) {
          const logLabelValues = tenantAttributes.find((attr) => attr.name === 'log_labels');
          const allowedDomains = tenantAttributes.find((attr) => attr.name === 'allowed_domains');
          const defaultLogProvider = tenantAttributes.find((attr) => attr.name === 'default_log_provider');
          setSelectedObservabilityPlatform(defaultLogProvider?.value || '');
          if (logLabelValues && Object.keys(logLabelValues).length > 0) {
            const labels = safeJSONParse(logLabelValues.value) ?? logLabelValues.value;
            setLogSettings({
              logPodLabel: labels.pod || '',
              logNamespaceLabel: labels.namespace || '',
              logAppLabel: labels.app || '',
            });
          }
          // Guarded on the stored value, not on the row having keys the way the log
          // block above does — a found attribute row always has keys, so that test is
          // always true and says nothing about whether a mapping was configured.
          const traceLabelValues = tenantAttributes.find((attr) => attr.name === 'trace_labels');
          if (traceLabelValues?.value) {
            // safeJSONParse returns null on a malformed blob; traceLabelsToSettings then
            // yields the all-empty shape rather than spraying undefined into the inputs.
            setTraceSettings(traceLabelsToSettings(safeJSONParse(traceLabelValues.value)));
          }
          if (allowedDomains && Object.keys(allowedDomains).length > 0) {
            try {
              const parsedDomains = safeJSONParse(allowedDomains.value) ?? allowedDomains.value;
              const validDomains = Array.isArray(parsedDomains) ? parsedDomains.filter((d) => d?.trim()) : [];
              setCheckboxEnabled(validDomains.length > 0);
              setAllowDomainValue(validDomains.join(','));
            } catch (error) {
              console.error('Failed to parse allowed domains', error);
              setCheckboxEnabled(false);
              setAllowDomainValue('');
            }
          }
          const defaultRoleAttr = tenantAttributes.find((attr) => attr.name === 'auth_default_role');
          if (defaultRoleAttr && defaultRoleAttr.value) {
            setDefaultAuthRole(defaultRoleAttr.value);
          }

          const webhookMapping = tenantAttributes.find((attr) => attr.name === 'webhook_label_mapping');
          if (webhookMapping?.value) {
            try {
              const parsed = safeJSONParse(webhookMapping.value) ?? webhookMapping.value;
              setWebhookLabelMapping({
                subject_name_labels: parsed.subject_name_labels ?? DEFAULT_SUBJECT_NAME_LABELS,
                namespace_labels: parsed.namespace_labels ?? DEFAULT_NAMESPACE_LABELS,
                severity_labels: parsed.severity_labels ?? DEFAULT_SEVERITY_LABELS,
              });
              setWebhookMappingSaved(true);
            } catch (e) {
              console.error('Failed to parse webhook_label_mapping', e);
            }
          }
        }

        const tenantFeatureFlags = await fetchFeatureFlagsForTenant();
        if (cancelled) {
          return;
        }
        if (tenantFeatureFlags?.length > 0) {
          // Uses `features` fetched above, not featureOptions state, which React hasn't committed yet at this point.
          const invertedIds = new Set((features || []).filter((f) => f.stored_value_inverted).map((f) => f.value));
          const choices = {};
          tenantFeatureFlags.forEach((g) => {
            if (g.status === 'enabled' || g.status === 'disabled') {
              choices[g.feature_id] = displayedFromStored(g.status, invertedIds.has(g.feature_id));
            }
          });
          setFeatureChoices(choices);
        }

        const tenants = tenantsRes?.data ?? [];
        if (tenants.length > 0) {
          // Falls back to the session name (not blank) to guard against a momentarily stale session after a rename. See issue #32696.
          setTenantName(tenants.find((t) => t.name === session?.tenant?.name)?.name || session?.tenant?.name || '');
        }
      } catch (error) {
        if (!cancelled) {
          snackbar.error(`Failed to fetch Tenant settings - ${parseHttpResponseBodyMessage(error)}`);
        }
      } finally {
        if (!cancelled) {
          setLoading(false);
          setInitialLoading(false);
        }
      }
    };

    fetchTenantAttributes();
    return () => {
      cancelled = true;
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps -- mount-once fetch, same as the modal version's `[open]` effect it replaces
  }, []);

  const handleSaveSettings = async () => {
    // Belt-and-braces: the Save button isn't rendered without canEdit, but this handler is the only path to these mutations.
    if (!canEdit) return;
    setLoading(true);
    // Only true when every op below succeeds -- without it, the success toast fired on the catch path too. See issue #32868.
    let saveSucceeded = false;
    try {
      if (checkboxEnabled && !allowDomainValue.trim()) {
        snackbar.error('Allowed Domains field cannot be empty when domain login is enabled.');
        setLoading(false);
        return;
      }
      if (checkboxEnabled && defaultAuthRole.trim() !== '' && !VALID_ROLES.includes(defaultAuthRole.trim())) {
        snackbar.error("Invalid role. Allowed roles are 'tenant_Admin' or 'tenant_admin_readonly'.");
        setLoading(false);
        return;
      }
      const attrsToSave = [
        {
          name: 'log_labels',
          value: JSON.stringify({
            pod: logSettings.logPodLabel,
            namespace: logSettings.logNamespaceLabel,
            app: logSettings.logAppLabel,
          }),
        },
        // Written unconditionally, like log_labels and unlike webhook_label_mapping:
        // trace_labels has no non-empty defaults, so an untouched form serialises to all
        // empty strings, which getTenantTraceLabels discards. Gating the write instead
        // would make clearing the last override a silent no-op.
        { name: 'trace_labels', value: traceSettingsToLabelsValue(traceSettings) },
        { name: 'default_log_provider', value: selectedObservabilityPlatform ? selectedObservabilityPlatform : '' },
      ];
      if (webhookMappingModified || webhookMappingSaved) {
        attrsToSave.push({
          name: 'webhook_label_mapping',
          value: JSON.stringify({
            subject_name_labels: webhookLabelMapping.subject_name_labels,
            namespace_labels: webhookLabelMapping.namespace_labels,
            severity_labels: webhookLabelMapping.severity_labels,
          }),
        });
      }
      const response = await upsertTenantAttributes(attrsToSave);

      if (response?.data?.errors) {
        snackbar.error(`Failed to save label configuration - ${parseHttpResponseBodyMessage(response.data)}`);
        return;
      }

      // Feature flags aren't saved here -- each toggle persists on change via handleFeatureChoice.
      // Self-onboarding is written only when it changed: the backend refuses these keys to a
      // tenants:Write holder, so re-sending them unchanged would fail that user's every Save (#44752).
      const saved = savedSnapshot ? JSON.parse(savedSnapshot) : null;
      const signInChanged =
        !saved ||
        saved.checkboxEnabled !== checkboxEnabled ||
        saved.allowDomainValue !== allowDomainValue ||
        saved.defaultAuthRole !== defaultAuthRole;
      if (signInChanged && checkboxEnabled) {
        const updateAllowedLoginDomainResponse = await upsertTenantAttributes([
          {
            name: 'allowed_domains',
            value: JSON.stringify(
              allowDomainValue
                ? allowDomainValue
                    .split(',')
                    .map((d) => d.trim())
                    .filter(Boolean)
                : []
            ),
          },
          {
            name: 'auth_default_role',
            value: defaultAuthRole || '',
          },
        ]);
        if (updateAllowedLoginDomainResponse?.data?.errors) {
          snackbar.error(`Failed to save allowed login domain - ${parseHttpResponseBodyMessage(updateAllowedLoginDomainResponse.data)}`);
          return;
        }
      } else if (signInChanged && !checkboxEnabled) {
        const deleteAllowedLoginDomainResponse = await deleteTenantAttributes(['allowed_domains', 'auth_default_role']);
        if (deleteAllowedLoginDomainResponse?.data?.errors) {
          snackbar.error(`Failed to delete allowed login domain - ${parseHttpResponseBodyMessage(deleteAllowedLoginDomainResponse.data)}`);
          return;
        }
      }
      if (tenantName !== session?.tenant?.name) {
        const tenantId = session?.tenant?.id;
        if (!tenantId) {
          snackbar.error('Failed to update tenant name - no active tenant session found');
          return;
        }
        const response = await updateTenantName(tenantId, tenantName);
        if (response?.data?.errors) {
          snackbar.error(`Failed to update tenant name - ${parseHttpResponseBodyMessage(response?.data)}`);
          return;
        }
        // Refreshes the JWT so the renamed tenant propagates; otherwise the sidebar and next modal open stay stale. See issue #32696.
        await update({ ...session, tenantId });
      }
      saveSucceeded = true;
    } catch (error) {
      snackbar.error(`Error while saving settings - ${parseHttpResponseBodyMessage(error)}`);
    } finally {
      // Best-effort refresh -- a failure here must not leave the Save button stuck spinning.
      await getTenantAttributes(true).catch((e) => console.error('Failed to refresh tenant attributes:', e));
      setLoading(false);
    }

    if (saveSucceeded) {
      setSavedSnapshot(currentSnapshot);
      snackbar.success('Tenant Settings saved successfully');
    }
  };

  // Feature toggles apply immediately -- optimistically flip the Switch, persist the one flag,
  // and roll back to the pre-toggle value if the write fails so the UI never shows a change that isn't live.
  const handleFeatureChoice = async (featureValue, choice) => {
    if (!canEdit) return;
    const feature = featureOptions.find((f) => f.value === featureValue);
    const prevChoice = featureChoices[featureValue] || 'default';
    setFeatureChoices((prev) => ({ ...prev, [featureValue]: choice }));
    setSavingFeatures((prev) => ({ ...prev, [featureValue]: true }));
    try {
      const response = await updateTenantFeatureFlag([
        { feature_id: featureValue, status: storedFromDisplayed(choice, feature?.stored_value_inverted) },
      ]);
      if (response?.data?.errors) {
        setFeatureChoices((prev) => ({ ...prev, [featureValue]: prevChoice }));
        snackbar.error(`Failed to update feature - ${parseHttpResponseBodyMessage(response.data)}`);
        return;
      }
      fetchFeatureFlagsForTenant(true).catch((err) => console.error('Failed to refresh feature flags cache:', err)); // refresh cache
      snackbar.success(`${feature?.display_name || featureValue} ${choice === 'on' ? 'enabled' : 'disabled'}.`);
    } catch (error) {
      setFeatureChoices((prev) => ({ ...prev, [featureValue]: prevChoice }));
      snackbar.error(`Failed to update feature - ${parseHttpResponseBodyMessage(error)}`);
    } finally {
      setSavingFeatures((prev) => {
        const next = { ...prev };
        delete next[featureValue];
        return next;
      });
    }
  };

  const buildFeatureRow = (f) => {
    const content = featureRecommendedContent(baseTitle, assistantName)[f.value];
    return [
      {
        component: (
          <FeatureNameCell
            feature={f}
            description={content?.description || f.description}
            isOn={effectiveFeatureChoice(f, featureChoices[f.value] || 'default') === 'on'}
            showFlagIds={showFlagIds}
          />
        ),
      },
      {
        component: <Typography sx={{ fontSize: ds.text.small, color: ds.gray[600], lineHeight: 1.5 }}>{content?.whenToTurnOn || '—'}</Typography>,
      },
      { component: <FeatureWhyCell text={content?.why} />, align: 'center' },
      {
        component: (
          <FeatureToggleCell
            feature={f}
            choice={featureChoices[f.value] || 'default'}
            canEdit={canEdit}
            saving={!!savingFeatures[f.value]}
            onChange={(choice) => handleFeatureChoice(f.value, choice)}
          />
        ),
        align: 'right',
      },
    ];
  };

  // Memoized: this runs for the Tabs list and again inside currentFeatureGroup, and the modal re-renders on every keystroke elsewhere.
  const featureGroups = useMemo(() => {
    const groups = new Map();
    featureOptions.forEach((f) => {
      const id = f.category || 'other';
      if (!groups.has(id)) {
        groups.set(id, { id, label: f.category_label || 'Other', order: f.category_sort_order ?? 999, items: [] });
      }
      groups.get(id).items.push(f);
    });
    // Groups keep the catalog's curated order; rows inside a group go A-Z by the name shown.
    return [...groups.values()]
      .map((g) => ({ ...g, items: [...g.items].sort((x, y) => (x.display_name || x.value || '').localeCompare(y.display_name || y.value || '')) }))
      .sort((a, b) => a.order - b.order);
  }, [featureOptions]);

  // Every flag in one list, so finding one doesn't require knowing its category first.
  const allFeaturesGroup = useMemo(
    () => ({
      id: ALL_FEATURES_GROUP_ID,
      label: 'All',
      items: [...featureOptions].sort((x, y) => (x.display_name || x.value || '').localeCompare(y.display_name || y.value || '')),
    }),
    [featureOptions]
  );

  // Falls back to the first group so the panel still renders before a sub-tab is picked.
  const currentFeatureGroup = () => {
    if (activeFeatureGroup === ALL_FEATURES_GROUP_ID) return allFeaturesGroup;
    return featureGroups.find((g) => g.id === activeFeatureGroup) || featureGroups[0] || null;
  };

  // Scoped to the active group tab (switch to "All" to search across every flag).
  const filteredFeatureItems = useMemo(() => {
    const items = currentFeatureGroup()?.items || [];
    const query = featureSearch.trim().toLowerCase();
    if (!query) {
      return items;
    }
    // wordsOf (not a whitespace split) so underscore_joined flag ids tokenize per-word.
    const queryTokens = wordsOf(query);
    const recommendedContent = featureRecommendedContent(baseTitle, assistantName);
    const ranked = [];
    items.forEach((f, i) => {
      const content = recommendedContent[f.value];
      const label = (f.display_name || f.value || '').toLowerCase();
      // Search only the description actually shown in the row (buildFeatureRow uses the same fallback) --
      // matching the other one too would filter rows in on text nobody can see.
      const displayedDescription = content?.description || f.description;
      const extra = [f.value, displayedDescription].filter(Boolean).join(' ').toLowerCase();
      const full = extra ? `${label} ${extra}` : label;
      const rank = rankFeatureSearchMatch(label, full, query, queryTokens);
      if (rank !== null) {
        ranked.push({ f, rank, i });
      }
    });
    ranked.sort((a, b) => a.rank - b.rank || a.i - b.i);
    return ranked.map((r) => r.f);
    // eslint-disable-next-line react-hooks/exhaustive-deps -- currentFeatureGroup() closes over these same deps
  }, [featureSearch, activeFeatureGroup, featureGroups, allFeaturesGroup, baseTitle, assistantName]);

  if (initialLoading) {
    return <Loader />;
  }

  return (
    <>
      {/* No background/padding chrome here -- matches how AnchorComponent itself
          wraps a tabOptions sub-tab strip elsewhere (just position + bottom
          margin), rather than boxing it in its own card-like surface. Not
          sticky either (unlike the modal version this replaced): the page's own
          top-level tab strip may already be sticky, and stacking two sticky
          bars without a live browser to check the result risks an overlap this
          diff can't verify. */}
      <Box sx={{ position: 'relative', mb: ds.space[4] }}>
        <Tabs
          options={{
            tabOptions: [
              { value: 'general', text: 'General', icon: SettingsOutlinedIcon, iconSize: 16, showBottomMargin: true },
              { value: 'labels', text: 'Label Mapping', icon: LabelOutlinedIcon, iconSize: 16, showBottomMargin: true },
              { value: 'features', text: 'Features', icon: TuneOutlinedIcon, iconSize: 16, showBottomMargin: true },
            ],
          }}
          value={activeTab}
          onChange={(next) => setActiveTab(next)}
          smallSize
          behavior='filter'
          variant='primary'
          ariaLabel='Tenant settings'
        />
      </Box>
      <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[5], pb: ds.space[5] }}>
        {/* Stated once here rather than as a tooltip on each of the ~12 controls, since every field is inert for a read-only viewer. */}
        {!canEdit && <Banner tone='info' message={missingPermissionMessage('tenants:Write')} />}
        {activeTab === 'general' && (
          <Card variant='outlined' elevation='flat'>
            <Box sx={{ display: 'grid', gridTemplateColumns: '1fr 1fr', gap: ds.space[5], alignItems: 'start' }}>
              <Box display='flex' flexDirection='column' gap={ds.space[3]}>
                <SectionHeader title='Tenant Identity' description='Display name shown across the app.' />
                <Input size='sm' label='Tenant Name' value={tenantName} onChange={setTenantName} disabled={!canEdit} />
              </Box>

              <Box display='flex' flexDirection='column' gap={ds.space[3]}>
                <SectionHeader
                  title='Self-Onboarding'
                  description={
                    canEdit && !canEditSignIn
                      ? 'Self-onboarding rules for users joining this tenant. Only a tenant admin can change them.'
                      : 'Self-onboarding rules for users joining this tenant.'
                  }
                />
                <Checkbox
                  size='sm'
                  checked={checkboxEnabled}
                  label='Allow self-onboarding via domain login'
                  onChange={() => setCheckboxEnabled((prev) => !prev)}
                  disabled={!canEditSignIn}
                />
                <Box display='flex' flexDirection='column' gap={ds.space[3]}>
                  <Input
                    size='sm'
                    label='Allowed Domains'
                    value={allowDomainValue}
                    onChange={setAllowDomainValue}
                    disabled={!canEditSignIn || !checkboxEnabled}
                    placeholder='Enter allowed login domains, such as gmail.com'
                  />
                  <Input
                    size='sm'
                    label='Default Auth Role'
                    value={defaultAuthRole}
                    instructionText='Only "tenant_admin" or "tenant_admin_readonly" are allowed'
                    onChange={(value) => setDefaultAuthRole(value?.trim())}
                    disabled={!canEditSignIn || !checkboxEnabled}
                    placeholder='Enter default auth role for self-onboarding'
                  />
                </Box>
              </Box>
            </Box>

            {/* handleSaveSettings commits pending changes from all tabs at once, not just
                General's -- each tab/subtab just carries its own Save button to this one handler. */}
            {canEdit && <SaveFooter onSave={handleSaveSettings} loading={loading} disabled={!isDirty} />}
          </Card>
        )}

        {activeTab === 'labels' && (
          <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[4] }}>
            <Tabs
              options={{
                tabOptions: [
                  { value: 'log', text: 'Logs' },
                  { value: 'trace', text: 'Traces' },
                  { value: 'webhook', text: 'Webhook alerts' },
                ],
              }}
              value={activeLabelTab}
              onChange={(next) => setActiveLabelTab(next)}
              smallSize
              behavior='filter'
              variant='secondary'
              ariaLabel='Label mapping'
            />
            {activeLabelTab === 'log' && (
              <Card variant='outlined' elevation='flat' header={<SectionHeader description='Map Logs label keys to product concepts.' />}>
                <Box display='flex' flexDirection='column' gap={ds.space[3]}>
                  <TenantAccountCommonSettings idPrefix='log-label' settings={logSettings} setSettings={setLogSettings} disabled={!canEdit} />
                  {/* This card maps label names only. Two boxes used to sit below the grid and
                      both wrote keys no reader ever consumed: "Default query" (#37402) and
                      "Cluster Label" (tenant_attrs.log_cluster_label, frontend-only since it
                      shipped). The working setting is per-account on the log integration, so
                      name it here rather than leave operators hunting for it. */}
                  <Typography sx={{ fontSize: ds.text.small, color: ds.gray[500] }}>
                    Looking for filters applied to every log query? Those are per-account on the log integration: Integrations &rarr; your log
                    integration &rarr; Advanced Settings &rarr; Default Log Filters.
                  </Typography>
                </Box>
                {canEdit && <SaveFooter onSave={handleSaveSettings} loading={loading} disabled={!isDirty} />}
              </Card>
            )}

            {activeLabelTab === 'trace' && (
              <Card
                variant='outlined'
                elevation='flat'
                header={
                  <SectionHeader description="Map your trace backend's field names onto the canonical trace fields. Leave a field blank to use the provider default." />
                }
              >
                <TenantAccountCommonSettings
                  title='Trace Label Mapper'
                  idPrefix='trace-label'
                  fields={TRACE_LABEL_FIELDS}
                  advancedFields={TRACE_LABEL_ADVANCED_FIELDS}
                  advancedLabel='advanced trace fields'
                  settings={traceSettings}
                  setSettings={setTraceSettings}
                  disabled={!canEdit}
                />
                {canEdit && <SaveFooter onSave={handleSaveSettings} loading={loading} disabled={!isDirty} />}
              </Card>
            )}

            {activeLabelTab === 'webhook' && (
              <Card
                variant='outlined'
                elevation='flat'
                header={<SectionHeader description='Map alert label keys to event fields. Order matters — first non-empty value is used.' />}
              >
                <Box display='flex' flexDirection='column' gap={ds.space[3]}>
                  <Typography sx={{ color: ds.gray[600], fontSize: ds.text.body, lineHeight: ds.space.mul(0, 10) }}>
                    You can type custom label keys not in the suggestions. For advanced extraction, use Jinja2 templates (e.g.{' '}
                    {"{{ labels.app_id | split(sep='/') | last }}"}) or regex (e.g. app_id|/k8s/[^/]+/(.+)).
                  </Typography>
                  <FilterDropdown
                    multiple
                    freeSolo
                    label='Subject Name Labels'
                    value={webhookLabelMapping.subject_name_labels}
                    options={[...new Set([...COMMON_WEBHOOK_LABEL_KEYS, ...webhookLabelMapping.subject_name_labels])]}
                    onSelect={(e) => {
                      setWebhookLabelMapping((prev) => ({ ...prev, subject_name_labels: e.target.value }));
                      setWebhookMappingModified(true);
                    }}
                    limitTag={3}
                    disabled={!canEdit}
                  />
                  <FilterDropdown
                    multiple
                    freeSolo
                    label='Namespace Labels'
                    value={webhookLabelMapping.namespace_labels}
                    options={[...new Set([...COMMON_WEBHOOK_LABEL_KEYS, ...webhookLabelMapping.namespace_labels])]}
                    onSelect={(e) => {
                      setWebhookLabelMapping((prev) => ({ ...prev, namespace_labels: e.target.value }));
                      setWebhookMappingModified(true);
                    }}
                    limitTag={3}
                    disabled={!canEdit}
                  />
                  <FilterDropdown
                    multiple
                    freeSolo
                    label='Severity Labels'
                    value={webhookLabelMapping.severity_labels}
                    options={[...new Set([...COMMON_WEBHOOK_LABEL_KEYS, ...webhookLabelMapping.severity_labels])]}
                    onSelect={(e) => {
                      setWebhookLabelMapping((prev) => ({ ...prev, severity_labels: e.target.value }));
                      setWebhookMappingModified(true);
                    }}
                    limitTag={3}
                    disabled={!canEdit}
                  />
                </Box>
                {canEdit && <SaveFooter onSave={handleSaveSettings} loading={loading} disabled={!isDirty} />}
              </Card>
            )}
          </Box>
        )}

        {activeTab === 'features' && (
          <Box>
            <Card
              variant='outlined'
              elevation='flat'
              header={
                <Box sx={{ display: 'flex', alignItems: 'flex-start', justifyContent: 'space-between', gap: ds.space[3] }}>
                  <SectionHeader
                    title='Feature Flags'
                    description={`Control which ${toAssistantLabel(
                      assistantName
                    )} capabilities are active for your tenant. Toggle a feature on or off, changes apply immediately.`}
                  />
                  <Box sx={{ display: 'flex', alignItems: 'center', gap: ds.space[3] }}>
                    <Button
                      composition='icon-only'
                      tone='ghost'
                      size='sm'
                      icon={showFlagIds ? <VisibilityOffOutlinedIcon sx={{ fontSize: 16 }} /> : <VisibilityOutlinedIcon sx={{ fontSize: 16 }} />}
                      aria-label={showFlagIds ? 'Hide flag ids' : 'Show flag ids'}
                      tooltip={showFlagIds ? 'Hide flag ids' : 'Show flag ids'}
                      // Flip off so swapping the label on click can't re-flip the tooltip and flicker.
                      tooltipPlacement='top'
                      tooltipDisableFlip
                      onClick={() => setShowFlagIds((v) => !v)}
                    />
                  </Box>
                </Box>
              }
            >
              <Box display='flex' flexDirection='column' gap={ds.space[4]}>
                <Box sx={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: ds.space[3], flexWrap: 'wrap' }}>
                  <Tabs
                    options={{
                      tabOptions: [
                        { value: allFeaturesGroup.id, text: allFeaturesGroup.label, count: allFeaturesGroup.items.length },
                        ...featureGroups.map((g) => ({ value: g.id, text: g.label, count: g.items.length })),
                      ],
                    }}
                    value={currentFeatureGroup()?.id || ''}
                    onChange={(next) => setActiveFeatureGroup(next)}
                    smallSize
                    behavior='filter'
                    variant='secondary'
                    ariaLabel='Feature groups'
                  />
                  <Box sx={{ width: ds.space.mul(0, 280), flexShrink: 0 }}>
                    <Input
                      id='tenant-features-search-input'
                      size='sm'
                      value={featureSearch}
                      onChange={setFeatureSearch}
                      placeholder='Search by name, id, or description...'
                      leadingIcon={<SearchIcon sx={{ fontSize: 16 }} />}
                    />
                  </Box>
                </Box>
                <CustomTable
                  id='tenant-features-table'
                  headers={FEATURE_TABLE_HEADERS}
                  tableData={filteredFeatureItems.map(buildFeatureRow)}
                  {...(featureSearch.trim()
                    ? { emptyHeading: `No feature flags match "${featureSearch.trim()}"`, emptySubHeading: 'Try a different search term.' }
                    : {})}
                />
              </Box>
            </Card>
          </Box>
        )}
      </Box>
      {/* No Cancel/Close here -- there's no dialog to dismiss now that this is a
          page tab, not a modal. Switching to another Admin tab remounts this one
          fresh (ErrorBoundary's key in user-management/index.jsx), so navigating
          away already discards unsaved edits the same way Cancel used to.
          General and the three Labels subtabs each carry their own Save; Features has
          no Save because its toggles apply immediately on change -- no shared bottom bar. */}
    </>
  );
};

export default TenantSettings;
