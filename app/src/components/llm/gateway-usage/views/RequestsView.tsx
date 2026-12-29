/**
 * RequestsView — the AI Gateway's Requests sub-tab.
 *
 * A paginated, newest-first list of individual gateway requests, fetched via the
 * self-contained `useGatewayRequests` hook (limit 50, offset paging). Rich
 * `@shared/tables/CustomTable` with Time · User · Model (with the requested model
 * as muted subtext when routing changed it) · Provider · Tokens (in/out) ·
 * Latency · Cost (severity dot) · Status (a small pill).
 *
 * A toolbar of FilterDropdowns scopes the list by user · API key · model · provider ·
 * status (Success 2xx / Error). User/model/provider options come from the
 * shell's already-fetched aggregate `metrics` breakdowns (same date window —
 * no extra fetch); filtering happens server-side so the pager total matches.
 * The user scope is owned by the shell (`userFilter`/`onChangeUser`) because
 * the Users tab drills into it; the User dropdown reads and writes that same
 * state. A Tools-tab drill-in (`toolFilter`) still shows as a removable chip.
 */
import * as React from 'react';
import { Box, CircularProgress } from '@mui/material';
import { ds } from '@utils/colors';
import dayjs from 'dayjs';
import VisibilityOutlinedIcon from '@mui/icons-material/VisibilityOutlined';
import GppMaybeOutlinedIcon from '@mui/icons-material/GppMaybeOutlined';
import CustomTable2 from '@shared/tables/CustomTable';
import { Card } from '@ui/Card';
import { Banner } from '@ui/Banner';
import { Chip } from '@ui/Chip';
import { Button } from '@ui/Button';
import { CostCallout } from '@ui/CostCallout';
import { EmptyState } from '@ui/EmptyState';
import FilterDropdown from '@ui/FilterDropdown';
import HeaderLabel from '@components/llm/cost-analyser/components/HeaderLabel';
import { fmtTokens, fmtDuration } from '@components/llm/cost-analyser/format';
import { makeSeverity, SeverityCell, type Severity } from '@components/llm/cost-analyser/components/severity';
import { useGatewayRequests } from '../useGatewayRequests';
import type { GatewayFilters, GovScope } from '../useGatewayData';
import type { GatewayRequestRow, GatewayUsageMetrics } from '@api1/gateway-usage';

// The per-request "view body" viewer is an ENTERPRISE surface — the EE body
// viewer lives under the ee/ subtree, which is removed from the OSS build, so
// this () => null stub stands in. The trigger only renders when row.can_view_body,
// which is always false in OSS (body-logging is EE-only), so it never renders.
const RequestBodyModal = (_props: { requestId: string; label: string; onClose: () => void }) => null;

interface RequestsViewProps {
  filters: GatewayFilters;
  /** Shell's aggregate metrics — sources the user/model/provider filter options. */
  metrics: GatewayUsageMetrics | null;
  metricsLoading: boolean;
  /** The user scope — set here via the User dropdown or by a Users-tab drill-in. */
  userFilter: { id: string; name: string } | null;
  onChangeUser: (user: { id: string; name: string } | null) => void;
  /** The API key scope — set here via the Key dropdown or by a Keys-tab drill-in. */
  keyFilter: { id: string; name: string } | null;
  onChangeKey: (key: { id: string; name: string } | null) => void;
  /** Set when drilled in from the Tools tab — scopes to requests that offered it. */
  toolFilter: string | null;
  onClearTool: () => void;
  /** Set when drilled in from the Governance tab — scopes to the rows behind a
   * governance count (a routing/reject reason, DLP, or the error class). */
  govFilter: GovScope | null;
  onClearGov: () => void;
  /** Set when drilled into one session/conversation (clicking a row's session). */
  sessionFilter: string | null;
  onSelectSession: (id: string) => void;
  onClearSession: () => void;
  /** Widen the shell's date window to the last 30 days (offered from the empty state). */
  onExpandRange: () => void;
}

const LIMIT = 50;

const STATUS_OPTIONS = [
  { label: 'Success (2xx)', value: 'success' },
  { label: 'Error', value: 'error' },
];

const DLP_OPTIONS = [{ label: 'Flagged (secret detected)', value: 'flagged' }];

type FDOption = string | { value?: string };
const toValues = (sel: FDOption[] | undefined): string[] => (sel ?? []).map((o) => (typeof o === 'string' ? o : String(o?.value ?? '')));

const numCell = { fontSize: 'var(--ds-text-body)', color: 'var(--ds-gray-700)', fontVariantNumeric: 'tabular-nums' } as const;

const H = {
  time: <HeaderLabel label='Time' info='When the gateway received the request, in your time zone.' />,
  user: <HeaderLabel label='User' info='The user whose request was forwarded through the gateway, and below it the API key it was sent with.' />,
  model: (
    <HeaderLabel
      label='Model'
      info='The model the request was routed to. Below it: the requested model when routing changed it, and the served (provider-responded) model when it differs — e.g. a dated snapshot.'
    />
  ),
  provider: <HeaderLabel label='Provider' info='The upstream provider that served the request.' />,
  tokens: (
    <HeaderLabel
      label='Tokens'
      secondary='(in/out)'
      info='Input / output tokens. Cached input tokens (prompt-cache reads) are shown below when present.'
    />
  ),
  latency: (
    <HeaderLabel
      label='Latency'
      info='End-to-end latency for this request. For a streamed answer, "first" below it is how long until the first part of the answer arrived.'
    />
  ),
  cost: <HeaderLabel label='Cost' info='Cost of this request.' />,
  status: <HeaderLabel label='Status' info='HTTP status the gateway returned for this request.' />,
  body: <HeaderLabel label='Body' info='View the captured request and response body (when available for your own requests).' />,
};

const HEADERS = [
  { name: 'Time', width: '12%', component: H.time },
  { name: 'User', width: '13%', component: H.user },
  { name: 'Model', width: '19%', component: H.model },
  { name: 'Provider', width: '10%', component: H.provider },
  { name: 'Tokens', width: '11%', align: 'right' as const, component: H.tokens },
  { name: 'Latency', width: '9%', align: 'right' as const, component: H.latency },
  { name: 'Cost', width: '10%', align: 'right' as const, component: H.cost },
  { name: 'Status', width: '8%', align: 'right' as const, component: H.status },
  { name: 'Body', width: '8%', align: 'right' as const, component: H.body },
];

/** Passthrough (native SDK mount) vs the generic /v1 endpoint — a muted tag next
 * to the provider, matching the local StatusPill's hand-rolled pill style. */
function SurfaceBadge({ surface }: { surface: string }) {
  const generic = surface === 'generic';
  return (
    <Box
      component='span'
      title={generic ? 'Generic /v1 endpoint' : 'Native passthrough mount'}
      sx={{
        display: 'inline-flex',
        alignItems: 'center',
        padding: '0 5px',
        borderRadius: 'var(--ds-radius-sm)',
        fontSize: 'var(--ds-text-small)',
        color: 'var(--ds-gray-600)',
        backgroundColor: 'var(--ds-gray-100)',
        border: '1px solid var(--ds-gray-200)',
        lineHeight: 1.7,
      }}
    >
      {generic ? 'generic' : 'native'}
    </Box>
  );
}

/** Egress-DLP outcome badge — shown under the model on a request that tripped the
 * secret filter. Coloured by mode (detect=amber, redact=blue, enforce=red). */
function DLPBadge({ dlp }: { dlp: { mode: string; rules: string[] } }) {
  const palette: Record<string, { fg: string; bg: string; bd: string }> = {
    detect: { fg: 'var(--ds-amber-700)', bg: 'var(--ds-amber-100)', bd: 'var(--ds-amber-300)' },
    redact: { fg: 'var(--ds-blue-700)', bg: 'var(--ds-blue-100)', bd: 'var(--ds-blue-300)' },
    enforce: { fg: 'var(--ds-red-700)', bg: 'var(--ds-red-100)', bd: 'var(--ds-red-300)' },
  };
  const c = palette[dlp.mode] ?? palette.detect;
  const rules = dlp.rules && dlp.rules.length > 0 ? dlp.rules.join(', ') : 'secret';
  const verb = dlp.mode === 'enforce' ? 'blocked' : dlp.mode === 'redact' ? 'redacted' : 'detected';
  return (
    <Box
      component='span'
      title={`Secret ${verb}: ${rules} (${dlp.mode} mode)`}
      sx={{
        display: 'inline-flex',
        alignItems: 'center',
        gap: ds.space[0],
        alignSelf: 'flex-start',
        marginTop: ds.space[0],
        padding: '0 5px',
        borderRadius: 'var(--ds-radius-sm)',
        fontSize: 'var(--ds-text-small)',
        color: c.fg,
        backgroundColor: c.bg,
        border: `1px solid ${c.bd}`,
        lineHeight: 1.7,
        maxWidth: '100%',
        overflow: 'hidden',
        textOverflow: 'ellipsis',
        whiteSpace: 'nowrap',
      }}
    >
      <GppMaybeOutlinedIcon sx={{ fontSize: 12 }} /> DLP: {rules}
    </Box>
  );
}

/** Compact, clickable session indicator shown under the request time. Clicking
 * scopes the list to that session (a removable chip). `session_source` decides
 * fidelity: an exact id (from a client session header or request metadata) reads
 * as a solid link; an inferred id (grouped by the conversation's opening prompt,
 * so approximate) is muted + italic + prefixed `~`. Empty session → nothing. */
function SessionCell({ id, source, onSelect }: { id: string; source: string; onSelect: (id: string) => void }) {
  if (!id) return null;
  const exact = source === 'header' || source === 'metadata.session_id' || source === 'metadata.user_id';
  const short = id.length > 8 ? id.slice(0, 8) : id;
  const origin =
    source === 'header'
      ? 'a client session header'
      : source === 'metadata.session_id'
      ? "the client's session id in request metadata"
      : source === 'metadata.user_id'
      ? 'request metadata'
      : "the conversation's opening prompt";
  const title = exact
    ? `Session ${id} (from ${origin}) — click to show only this session`
    : `Inferred session ${id} (grouped by ${origin}; approximate) — click to show only this session`;
  return (
    <Box
      component='button'
      type='button'
      title={title}
      onClick={(e: React.MouseEvent) => {
        e.stopPropagation();
        onSelect(id);
      }}
      sx={{
        display: 'inline-flex',
        alignItems: 'center',
        alignSelf: 'flex-start',
        marginTop: ds.space[0],
        padding: 0,
        border: 'none',
        background: 'none',
        cursor: 'pointer',
        fontSize: 'var(--ds-text-small)',
        fontFamily: 'inherit',
        fontVariantNumeric: 'tabular-nums',
        color: exact ? 'var(--ds-blue-600)' : 'var(--ds-gray-500)',
        fontStyle: exact ? 'normal' : 'italic',
        '&:hover': { textDecoration: 'underline' },
        '&:focus-visible': { outline: '2px solid var(--ds-blue-400)', outlineOffset: '1px', borderRadius: 'var(--ds-radius-sm)' },
      }}
    >
      {exact ? '' : '~'}session {short}
    </Box>
  );
}

function StatusPill({ code }: { code: number }) {
  if (!code) {
    return <Box sx={{ ...numCell, textAlign: 'right' }}>—</Box>;
  }
  const ok = code >= 200 && code <= 299;
  return (
    <Box
      component='span'
      sx={{
        display: 'inline-flex',
        alignItems: 'center',
        justifyContent: 'center',
        minWidth: 34,
        padding: '1px 6px',
        borderRadius: 'var(--ds-radius-sm)',
        fontSize: 'var(--ds-text-small)',
        fontWeight: 'var(--ds-font-weight-medium)',
        fontVariantNumeric: 'tabular-nums',
        color: ok ? 'var(--ds-green-700)' : 'var(--ds-red-700)',
        backgroundColor: ok ? 'var(--ds-green-100)' : 'var(--ds-red-100)',
        border: `1px solid ${ok ? 'var(--ds-green-300)' : 'var(--ds-red-300)'}`,
      }}
    >
      {code}
    </Box>
  );
}

function toRow(
  r: GatewayRequestRow,
  costSev: (v: number) => Severity,
  onViewBody: (r: GatewayRequestRow) => void,
  onSelectSession: (id: string) => void
) {
  const routed = r.requested_model && r.requested_model !== r.model;
  return [
    {
      component: (
        <Box sx={{ display: 'flex', flexDirection: 'column', minWidth: 0 }}>
          <Box sx={numCell}>{dayjs(r.created_at).format('DD MMM HH:mm')}</Box>
          <SessionCell id={r.session_id} source={r.session_source} onSelect={onSelectSession} />
        </Box>
      ),
    },
    {
      component: (
        <Box sx={{ display: 'flex', flexDirection: 'column', minWidth: 0 }}>
          <Box sx={{ fontSize: 'var(--ds-text-body)', color: 'var(--ds-gray-700)', overflowWrap: 'anywhere' }}>{r.user || '—'}</Box>
          {r.api_key && (
            <Box title='API key' sx={{ fontSize: 'var(--ds-text-caption)', color: 'var(--ds-gray-500)', overflowWrap: 'anywhere' }}>
              {r.api_key === r.api_key_id ? `Deleted key (${r.api_key_id.slice(0, 8)})` : r.api_key}
            </Box>
          )}
        </Box>
      ),
    },
    {
      component: (
        <Box sx={{ display: 'flex', flexDirection: 'column', minWidth: 0 }}>
          <Box
            sx={{
              fontSize: 'var(--ds-text-body)',
              color: 'var(--ds-gray-700)',
              fontWeight: 'var(--ds-font-weight-medium)',
              overflowWrap: 'anywhere',
            }}
          >
            {r.model || '—'}
          </Box>
          {routed && (
            <Box sx={{ fontSize: 'var(--ds-text-small)', color: 'var(--ds-gray-500)', overflowWrap: 'anywhere' }}>requested {r.requested_model}</Box>
          )}
          {r.responded_model && r.responded_model !== r.model && (
            <Box
              sx={{ fontSize: 'var(--ds-text-small)', color: 'var(--ds-gray-500)', overflowWrap: 'anywhere' }}
              title='The exact model id the provider served (snapshot/alias the provider swapped in)'
            >
              served {r.responded_model}
            </Box>
          )}
          {r.dlp && <DLPBadge dlp={r.dlp} />}
        </Box>
      ),
    },
    {
      component: (
        <Box sx={{ display: 'flex', alignItems: 'center', gap: 'var(--ds-space-1)', flexWrap: 'wrap' }}>
          <Box sx={{ fontSize: 'var(--ds-text-body)', color: 'var(--ds-gray-700)' }}>{r.provider || '—'}</Box>
          {r.surface && <SurfaceBadge surface={r.surface} />}
        </Box>
      ),
    },
    {
      align: 'right' as const,
      component: (
        <Box sx={{ display: 'flex', flexDirection: 'column', alignItems: 'flex-end' }}>
          <Box sx={{ ...numCell, textAlign: 'right' }}>
            {fmtTokens(r.input_tokens)} / {fmtTokens(r.output_tokens)}
          </Box>
          {r.cached_input_tokens > 0 && (
            <Box
              sx={{ fontSize: 'var(--ds-text-small)', color: 'var(--ds-gray-500)', fontVariantNumeric: 'tabular-nums' }}
              title='Cached input tokens (prompt-cache read)'
            >
              {fmtTokens(r.cached_input_tokens)} cached
            </Box>
          )}
        </Box>
      ),
    },
    {
      align: 'right' as const,
      component: (
        <Box sx={{ display: 'flex', flexDirection: 'column', alignItems: 'flex-end' }}>
          <Box sx={numCell}>{fmtDuration(r.latency_ms)}</Box>
          {r.ttft_ms != null && (
            <Box
              title='Time to first token'
              sx={{ fontSize: 'var(--ds-text-caption)', color: 'var(--ds-gray-500)', fontVariantNumeric: 'tabular-nums' }}
            >
              first {fmtDuration(r.ttft_ms)}
            </Box>
          )}
        </Box>
      ),
    },
    {
      align: 'right' as const,
      component: (
        <Box sx={{ display: 'inline-flex', justifyContent: 'flex-end', width: '100%' }}>
          <SeverityCell severity={costSev(r.cost_usd)} metric='cost'>
            <CostCallout value={r.cost_usd} size='sm' tone='neutral' fractionDigits={4} />
          </SeverityCell>
        </Box>
      ),
    },
    {
      align: 'right' as const,
      component: (
        <Box sx={{ display: 'inline-flex', justifyContent: 'flex-end', width: '100%' }}>
          <StatusPill code={r.status_code} />
        </Box>
      ),
    },
    {
      align: 'right' as const,
      component: (
        <Box sx={{ display: 'inline-flex', justifyContent: 'flex-end', width: '100%' }}>
          {r.can_view_body ? (
            <Button
              id={`gateway-request-body-btn-${r.id}`}
              data-testid={`gateway-request-body-btn-${r.id}`}
              tone='ghost'
              size='sm'
              composition='icon-only'
              icon={<VisibilityOutlinedIcon />}
              aria-label='View request body'
              tooltip='View request body'
              onClick={() => onViewBody(r)}
            />
          ) : (
            <Box sx={{ ...numCell, textAlign: 'right' }}>—</Box>
          )}
        </Box>
      ),
    },
  ];
}

export function RequestsView({
  filters,
  metrics,
  metricsLoading,
  userFilter,
  onChangeUser,
  keyFilter,
  onChangeKey,
  toolFilter,
  onClearTool,
  govFilter,
  onClearGov,
  sessionFilter,
  onSelectSession,
  onClearSession,
  onExpandRange,
}: RequestsViewProps) {
  const [offset, setOffset] = React.useState(0);
  const [limit, setLimit] = React.useState(LIMIT);
  const [models, setModels] = React.useState<string[]>([]);
  const [providers, setProviders] = React.useState<string[]>([]);
  const [status, setStatus] = React.useState('');
  const [dlpFilter, setDlpFilter] = React.useState(''); // '' (any) | 'flagged'
  // The row whose captured body is being viewed (EE). Null = modal closed.
  const [bodyRow, setBodyRow] = React.useState<GatewayRequestRow | null>(null);

  // A Governance drill-in maps to one request filter. Status and DLP each drive
  // their own dropdown (one source of truth); routing/reject have no dropdown, so
  // they show as a removable chip. A gov scope wins over the local dropdown until
  // the user changes the dropdown (which clears it).
  const govStatus = govFilter?.kind === 'status' ? govFilter.value : undefined;
  const effStatus = govStatus ?? status;
  const govRouting = govFilter?.kind === 'routing' ? govFilter.value : undefined;
  const govReject = govFilter?.kind === 'reject' ? govFilter.value : undefined;
  const govDlp = govFilter?.kind === 'dlp' ? true : undefined;
  const effDlp = govDlp || dlpFilter === 'flagged';
  const govChip = govFilter && (govFilter.kind === 'routing' || govFilter.kind === 'reject') ? govFilter : null;

  // Reset paging whenever the scope (date window or any filter) changes. The
  // array states are safe as deps: useState references are stable and only
  // change via their setters (which always receive a fresh array).
  React.useEffect(() => {
    setOffset(0);
  }, [filters.startDate, filters.endDate, userFilter?.id, keyFilter?.id, toolFilter, govFilter, sessionFilter, models, providers, effStatus, effDlp]);

  const { loading, error, data } = useGatewayRequests(filters, {
    userId: userFilter?.id,
    apiKeyId: keyFilter?.id,
    providers,
    models,
    status: effStatus || undefined,
    tool: toolFilter ?? undefined,
    sessionId: sessionFilter ?? undefined,
    routingReason: govRouting,
    rejectReason: govReject,
    dlp: effDlp || undefined,
    limit,
    offset,
  });

  // Filter options from the shell's aggregate breakdowns (same date window as
  // this list). Values with an empty key would filter on '' — drop them.
  const userOptions = React.useMemo(
    () => (metrics?.breakdowns.user ?? []).filter((g) => g.id).map((g) => ({ label: g.key, value: g.id as string })),
    [metrics]
  );
  const keyOptions = React.useMemo(
    () =>
      (metrics?.breakdowns.api_key ?? [])
        .filter((g) => g.id)
        .map((g) => ({ label: g.key === g.id ? `Deleted key (${(g.id as string).slice(0, 8)})` : g.key, value: g.id as string })),
    [metrics]
  );
  const modelOptions = React.useMemo(() => (metrics?.breakdowns.model ?? []).map((g) => g.key).filter(Boolean), [metrics]);
  const providerOptions = React.useMemo(() => (metrics?.breakdowns.provider ?? []).map((g) => g.key).filter(Boolean), [metrics]);

  const onSelectUser = (id: string | null) => {
    if (!id) {
      onChangeUser(null);
      return;
    }
    const name = userOptions.find((o) => o.value === id)?.label ?? id;
    onChangeUser({ id, name });
  };

  const onSelectKey = (id: string | null) => {
    if (!id) {
      onChangeKey(null);
      return;
    }
    const name = keyOptions.find((o) => o.value === id)?.label ?? id;
    onChangeKey({ id, name });
  };

  const rows = data?.rows ?? [];
  const total = data?.total ?? 0;
  const costSev = React.useMemo(() => makeSeverity(rows.map((r) => r.cost_usd)), [rows]);
  const tableData = React.useMemo(() => rows.map((r) => toRow(r, costSev, setBodyRow, onSelectSession)), [rows, costSev, onSelectSession]);

  const showEmpty = !loading && !error && rows.length === 0;

  // Empty-state guidance: if any filter is active it's the likely cause, so offer to
  // clear them; otherwise the window is just empty, so offer to widen it (unless it's
  // already ~30 days). effStatus/effDlp fold in any Governance-drill-in scope.
  const hasActiveFilters = Boolean(
    userFilter || keyFilter || models.length || providers.length || effStatus || effDlp || toolFilter || govChip || sessionFilter
  );
  const rangeDays = Math.round((Date.parse(filters.endDate) - Date.parse(filters.startDate)) / 86_400_000);
  const canExpand = rangeDays < 29;
  const clearAllFilters = () => {
    setModels([]);
    setProviders([]);
    setStatus('');
    setDlpFilter('');
    if (toolFilter) onClearTool();
    if (govFilter) onClearGov();
    if (sessionFilter) onClearSession();
    if (userFilter) onChangeUser(null);
    if (keyFilter) onChangeKey(null);
  };

  return (
    <Card>
      <Box sx={{ display: 'flex', flexDirection: 'column', gap: 'var(--ds-space-3)' }}>
        <Box sx={{ display: 'flex', alignItems: 'center', gap: 'var(--ds-space-2)', flexWrap: 'wrap' }}>
          <FilterDropdown
            id='gateway-requests-filter-user'
            label='User'
            options={userOptions}
            // Pass the {label, value} pair so the trigger shows the NAME even when
            // the drilled-in user isn't in the options yet (metrics still loading,
            // or the date window changed); selection matching uses .value (the id).
            value={userFilter ? { label: userFilter.name, value: userFilter.id } : ''}
            isOptionsLoading={metricsLoading}
            onSelect={(e: { target: { value: string | null } }) => onSelectUser(e?.target?.value ?? null)}
          />
          <FilterDropdown
            id='gateway-requests-filter-key'
            label='API key'
            options={keyOptions}
            value={keyFilter ? { label: keyFilter.name, value: keyFilter.id } : ''}
            isOptionsLoading={metricsLoading}
            onSelect={(e: { target: { value: string | null } }) => onSelectKey(e?.target?.value ?? null)}
          />
          <FilterDropdown
            id='gateway-requests-filter-model'
            label='Model'
            multiple
            options={modelOptions}
            value={models}
            isOptionsLoading={metricsLoading}
            onSelect={(_e: unknown, sel: FDOption[]) => setModels(toValues(sel))}
          />
          <FilterDropdown
            id='gateway-requests-filter-provider'
            label='Provider'
            multiple
            options={providerOptions}
            value={providers}
            isOptionsLoading={metricsLoading}
            onSelect={(_e: unknown, sel: FDOption[]) => setProviders(toValues(sel))}
          />
          <FilterDropdown
            id='gateway-requests-filter-status'
            label='Status'
            options={STATUS_OPTIONS}
            value={effStatus}
            onSelect={(e: { target: { value: string | null } }) => {
              // Changing the dropdown leaves any Governance status scope behind.
              if (govStatus) onClearGov();
              setStatus(e?.target?.value ?? '');
            }}
          />
          <FilterDropdown
            id='gateway-requests-filter-dlp'
            label='DLP'
            options={DLP_OPTIONS}
            value={effDlp ? 'flagged' : ''}
            onSelect={(e: { target: { value: string | null } }) => {
              // Changing the dropdown leaves any Governance DLP scope behind.
              if (govDlp) onClearGov();
              setDlpFilter(e?.target?.value ?? '');
            }}
          />
          {toolFilter && (
            <Chip tone='info' onDismiss={onClearTool} id='gateway-requests-tool-chip'>
              Tool: {toolFilter}
            </Chip>
          )}
          {govChip && (
            <Chip tone='info' onDismiss={onClearGov} id='gateway-requests-gov-chip'>
              {govChip.label}
            </Chip>
          )}
          {sessionFilter && (
            <Chip tone='info' onDismiss={onClearSession} id='gateway-requests-session-chip'>
              Session: {sessionFilter.length > 8 ? sessionFilter.slice(0, 8) : sessionFilter}
            </Chip>
          )}
        </Box>

        {error && <Banner tone='critical' title='Could not load gateway requests' message={error} />}

        {!error && !showEmpty && <Box sx={{ fontSize: 'var(--ds-text-caption)', color: 'var(--ds-gray-500)' }}>Newest first</Box>}

        {showEmpty ? (
          <EmptyState
            size='section'
            illustration='no-results'
            title={hasActiveFilters ? 'No matching requests' : 'No requests in this range'}
            description={
              hasActiveFilters
                ? 'No gateway requests match the current filters in this date range.'
                : 'No gateway requests were recorded in this date range.'
            }
            action={
              hasActiveFilters
                ? { label: 'Clear filters', onClick: clearAllFilters }
                : canExpand
                ? { label: 'View last 30 days', onClick: onExpandRange }
                : undefined
            }
          />
        ) : (
          !error &&
          (loading && !rows.length ? (
            <Box sx={{ display: 'flex', justifyContent: 'center', alignItems: 'center', minHeight: 240 }}>
              <CircularProgress size={28} />
            </Box>
          ) : (
            // Server-side pagination is owned by CustomTable2 (its built-in pager):
            // passing onPageChange + totalRows + pageNumber puts it in server mode,
            // so its footer reports the true unpaged total. Without onPageChange it
            // would client-paginate the single 50-row page and mislabel it "1–50 of 50".
            <CustomTable2
              id='gateway-requests-table'
              headers={HEADERS}
              tableData={tableData}
              loading={loading}
              totalRows={total}
              rowsPerPage={limit}
              pageNumber={Math.floor(offset / limit) + 1}
              onPageChange={(page: number, lim: number) => {
                const nextLimit = lim || limit;
                setLimit(nextLimit);
                setOffset((Math.max(1, page) - 1) * nextLimit);
              }}
            />
          ))
        )}
      </Box>

      {/* EE-only body viewer. RequestBodyModal is a () => null stub in OSS, and
          bodyRow can never be set there (the trigger only shows when
          can_view_body, which is always false in OSS), so this never renders. */}
      {bodyRow && (
        <RequestBodyModal
          requestId={bodyRow.id}
          label={`${bodyRow.model || 'request'} · ${dayjs(bodyRow.created_at).format('DD MMM HH:mm')}`}
          onClose={() => setBodyRow(null)}
        />
      )}
    </Card>
  );
}

export default RequestsView;
