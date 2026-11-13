import React, { useEffect, useMemo, useState } from 'react';
import { useRouter } from 'next/router';
import { Box, Typography } from '@mui/material';
import { FiArrowRight } from 'react-icons/fi';
import apiTriage, {
  type IncidentAnalysis,
  type IncidentAnalysisMember,
  type IncidentMember,
  type IncidentMergedFrom,
  type IncidentSummary,
} from '@api1/triage';
import apiHome from '@api1/home';
import apiUser from '@api1/user';
import { ListingLayout } from '@ui/ListingLayout';
import FilterDropdown from '@ui/FilterDropdown';
import SearchInput from '@ui/SearchInput';
import ToggleGroup from '@ui/ToggleGroup';
import { Label, type LabelTone } from '@ui/Label';
import { Button as DsButton } from '@ui/Button';
import CustomTable from '@shared/tables/CustomTable';
import Text from '@shared/format/Text';
import Datetime from '@shared/format/Datetime';
import TriageScore from '@components/common/widgets/TriageScore';
import { useBriefingWindow } from './briefing/useBriefingData';
import { ds } from 'src/utils/colors';

const TABLE_ID = 'incidentsTable';

const STATUS: Record<string, { label: string; tone: LabelTone }> = {
  active: { label: 'Active', tone: 'critical' },
  quiet: { label: 'Quiet', tone: 'warning' },
  recovered: { label: 'Recovered', tone: 'success' },
  closed: { label: 'Closed', tone: 'neutral' },
};

const PRIORITY_OPTIONS = [
  { label: 'P0 Critical', value: 'P0' },
  { label: 'P1 High', value: 'P1' },
  { label: 'P2 Medium', value: 'P2' },
  { label: 'P3 Low', value: 'P3' },
];

const SORT_OPTIONS = [
  { label: 'Priority', value: 'priority' },
  { label: 'Latest', value: 'recent' },
];

type StatusView = 'all' | 'open' | 'closed';

const SECTIONS: { verdict: IncidentAnalysisMember['verdict']; title: string }[] = [
  { verdict: 'proven', title: 'Proven part of this problem' },
  { verdict: 'possibly_related', title: 'Possibly related' },
  { verdict: 'not_part', title: 'Not part of this incident' },
  { verdict: 'not_judged', title: 'Not judged yet' },
];

const CONFIDENCE_LABEL: Record<string, string> = { proven: 'Proven cause', likely: 'Likely cause', unknown: 'Cause not known' };

const plural = (n: number, word: string) => `${n} ${word}${n === 1 ? '' : 's'}`;

// "1h 10m", "25m", "2d 3h": how long a closed incident lasted.
export function formatDuration(ms: number): string {
  const minutes = Math.max(0, Math.round(ms / 60000));
  if (minutes < 60) return `${minutes}m`;
  const hours = Math.floor(minutes / 60);
  if (hours < 24) return minutes % 60 ? `${hours}h ${minutes % 60}m` : `${hours}h`;
  const days = Math.floor(hours / 24);
  return hours % 24 ? `${days}d ${hours % 24}h` : `${days}d`;
}

// The alert's own text, with the resource added when the text does not already name it.
// A closing full stop goes, or "…15 minutes. on web" reads as two sentences.
function memberLabel(m: IncidentMember): string {
  const name = (m.title || m.alert_name).replace(/\.\s*$/, '');
  return name.toLowerCase().includes(m.subject.toLowerCase()) ? name : `${name} on ${m.subject}`;
}

function investigateHref(eventId: string, accountId: string) {
  return `/investigate?id=${eventId}&accountId=${accountId}`;
}

function InvestigateButton({ member, accountId }: { member: IncidentMember | undefined; accountId: string }) {
  if (!member?.event_id) return null;
  return (
    <DsButton
      tone='secondary'
      size='xs'
      trailingAccent={<FiArrowRight />}
      href={investigateHref(member.event_id, accountId)}
      onClick={(e: React.MouseEvent) => e.stopPropagation()}
    >
      {member.investigated ? 'View Analysis' : 'Investigate'}
    </DsButton>
  );
}

// The member a row's button opens: the one that sets the priority, else the first.
function leadMember(incident: IncidentSummary): IncidentMember | undefined {
  return incident.members.find((m) => m.member_key === incident.priority_member_key) ?? incident.members.find((m) => m.event_id);
}

// The title of the merged incident each alert came in with, by that incident's id.
function mergedTitles(incident: IncidentSummary): Map<string, string> {
  return new Map(incident.merged_from.map((m) => [m.id, m.title]));
}

export function MemberRow({
  member,
  accountId,
  reason,
  note,
  mergedFrom,
}: {
  member: IncidentMember;
  accountId: string;
  reason?: string;
  note?: string;
  mergedFrom?: string;
}) {
  return (
    <Box
      sx={{
        display: 'grid',
        gridTemplateColumns: '200px minmax(0, 1fr) 90px 120px 150px',
        gap: 'var(--ds-space-3)',
        alignItems: 'center',
        padding: 'var(--ds-space-2) 0',
        borderBottom: `1px solid ${ds.gray[100]}`,
      }}
    >
      <TriageScore score={member.score} priority={member.priority || null} layout='inline' />
      <Box>
        <Typography sx={{ fontSize: 'var(--ds-text-body)', color: member.is_chronic ? ds.gray[500] : ds.gray[700] }}>
          {memberLabel(member)}
          {member.is_chronic ? ', fires often' : ''}
        </Typography>
        {(reason || note) && (
          <Typography sx={{ fontSize: 'var(--ds-text-small)', color: ds.gray[600] }}>{[reason, note].filter(Boolean).join(' ')}</Typography>
        )}
        {mergedFrom && (
          <Typography sx={{ fontSize: 'var(--ds-text-small)', color: ds.gray[600] }}>Came in with merged incident: {mergedFrom}</Typography>
        )}
      </Box>
      <Typography sx={{ fontSize: 'var(--ds-text-small)', color: ds.gray[600] }}>{plural(member.firing_count, 'firing')}</Typography>
      <Datetime value={member.last_seen_at} />
      <Box sx={{ display: 'flex', justifyContent: 'flex-end' }}>
        <InvestigateButton member={member} accountId={accountId} />
      </Box>
    </Box>
  );
}

export function SectionTitle({ children }: { children: React.ReactNode }) {
  return <Typography sx={{ fontWeight: ds.weight.semibold, fontSize: 'var(--ds-text-body)', marginTop: 'var(--ds-space-2)' }}>{children}</Typography>;
}

function AnalysisView({ analysis, incident }: { analysis: IncidentAnalysis; incident: IncidentSummary }) {
  // Membership changes after a run, so the members are the list and verdicts join onto it.
  const judged = useMemo(() => new Map(analysis.members.map((m) => [m.member_key, m])), [analysis.members]);
  const merged = mergedTitles(incident);
  return (
    <Box>
      {analysis.cause && (
        <Typography sx={{ fontSize: 'var(--ds-text-body)' }}>
          <strong>{CONFIDENCE_LABEL[analysis.confidence] ?? 'Cause'}:</strong> {analysis.cause}
        </Typography>
      )}
      {SECTIONS.map(({ verdict, title }) => {
        const section = incident.members.filter((m) => (judged.get(m.member_key)?.verdict ?? 'not_judged') === verdict);
        if (section.length === 0) return null;
        return (
          <Box key={verdict}>
            <SectionTitle>{title}</SectionTitle>
            {section.map((m) => {
              const j = judged.get(m.member_key);
              return (
                <MemberRow
                  key={m.member_key}
                  member={m}
                  accountId={incident.cloud_account_id}
                  reason={j?.reason}
                  note={j?.old_report ? '(cause last time)' : undefined}
                  mergedFrom={merged.get(m.merged_from_incident_id)}
                />
              );
            })}
          </Box>
        );
      })}
      {analysis.other_problems.length > 0 && (
        <Box>
          <SectionTitle>Other problems found</SectionTitle>
          {analysis.other_problems.map((p) => (
            <Typography key={p} sx={{ fontSize: 'var(--ds-text-body)', color: ds.gray[600] }}>
              {p}
            </Typography>
          ))}
        </Box>
      )}
      {analysis.conflicts.length > 0 && (
        <Box>
          <SectionTitle>Reports disagree</SectionTitle>
          {analysis.conflicts.map((c) => (
            <Typography key={c} sx={{ fontSize: 'var(--ds-text-body)', color: ds.gray[600] }}>
              {c}
            </Typography>
          ))}
        </Box>
      )}
    </Box>
  );
}

export function IncidentAlerts({ incident }: { incident: IncidentSummary }) {
  if (incident.analysis) return <AnalysisView analysis={incident.analysis} incident={incident} />;
  const merged = mergedTitles(incident);
  return (
    <Box>
      <Typography sx={{ fontSize: 'var(--ds-text-small)', color: ds.gray[600] }}>Cause not analysed yet.</Typography>
      {incident.members.map((m) => (
        <MemberRow key={m.member_key} member={m} accountId={incident.cloud_account_id} mergedFrom={merged.get(m.merged_from_incident_id)} />
      ))}
    </Box>
  );
}

export function IncidentMerged({ incident }: { incident: IncidentSummary }) {
  if (incident.merged_from.length === 0) {
    return <Typography sx={{ fontSize: 'var(--ds-text-body)', color: ds.gray[600] }}>No incident was merged into this one.</Typography>;
  }
  return (
    <Box>
      {incident.merged_from.map((m) => (
        <MergedIncident key={m.id} merged={m} alerts={incident.members.filter((a) => a.merged_from_incident_id === m.id).length} />
      ))}
    </Box>
  );
}

function MergedIncident({ merged, alerts }: { merged: IncidentMergedFrom; alerts: number }) {
  return (
    <Box sx={{ padding: 'var(--ds-space-2) 0', borderBottom: `1px solid ${ds.gray[100]}` }}>
      <Typography sx={{ fontSize: 'var(--ds-text-body)', color: ds.gray[700] }}>{merged.title}</Typography>
      <Box
        sx={{
          display: 'flex',
          flexWrap: 'wrap',
          alignItems: 'center',
          gap: 'var(--ds-space-1)',
          fontSize: 'var(--ds-text-small)',
          color: ds.gray[600],
        }}
      >
        {merged.reason && <span>{merged.reason} ·</span>}
        {alerts > 0 && <span>brought {plural(alerts, 'alert')} ·</span>}
        <Datetime value={merged.merged_at} prefix='merged ' />
      </Box>
    </Box>
  );
}

const renderAlerts = (_opt: unknown, incident: IncidentSummary) => <IncidentAlerts incident={incident} />;
const renderMerged = (_opt: unknown, incident: IncidentSummary) => <IncidentMerged incident={incident} />;

function incidentRow(incident: IncidentSummary, accountName: string) {
  const lead = leadMember(incident);
  const driver = incident.members.find((m) => m.member_key === incident.priority_member_key);
  const firings = incident.members.reduce((sum, m) => sum + m.firing_count, 0);
  const status = STATUS[incident.status] ?? { label: incident.status, tone: 'neutral' as LabelTone };
  const where = [incident.workload, `acc: ${accountName}`, incident.namespace ? `ns: ${incident.namespace}` : ''].filter(Boolean).join(' · ');
  const lasted = incident.closed_at ? new Date(incident.closed_at).getTime() - new Date(incident.started_at).getTime() : null;
  return [
    {
      drilldownQuery: incident,
      component: <TriageScore score={incident.score} priority={incident.priority || null} />,
    },
    {
      component: (
        <Box>
          <Text value={incident.title} showAutoEllipsis sx={{ fontWeight: ds.weight.semibold }} />
          <Text value={where} secondaryText showAutoEllipsis />
          {driver && incident.members.length > 1 && (
            <Text
              value={`Priority from ${memberLabel(driver)}${incident.priority_basis === 'proven' ? ' (proven part of this problem)' : ''}`}
              secondaryText
              showAutoEllipsis
            />
          )}
        </Box>
      ),
    },
    {
      component: (
        <Box>
          <Label text={status.label} tone={status.tone} />
          <Box sx={{ fontSize: 'var(--ds-text-small)', color: ds.gray[600], marginTop: 'var(--ds-space-1)' }}>
            {lasted !== null ? `lasted ${formatDuration(lasted)}` : <Datetime value={incident.started_at} prefix='started ' />}
          </Box>
        </Box>
      ),
    },
    {
      component: (
        <Box>
          <Typography sx={{ fontSize: 'var(--ds-text-body)' }}>{plural(incident.members.length, 'alert')}</Typography>
          {firings !== incident.members.length && <Text value={plural(firings, 'firing')} secondaryText />}
          {incident.merged_from.length > 0 && <Text value={`${plural(incident.merged_from.length, 'incident')} merged in`} secondaryText />}
        </Box>
      ),
    },
    { component: <Datetime value={incident.last_seen_at} /> },
    {
      component: (
        <Box sx={{ display: 'flex', justifyContent: 'flex-end' }}>
          <InvestigateButton member={lead} accountId={incident.cloud_account_id} />
        </Box>
      ),
    },
  ];
}

export default function IncidentsTab() {
  const router = useRouter();
  const { startMs, endMs } = useBriefingWindow();
  // The same page-level account filter the event tables read.
  const rawAccounts = router.query.accountIds;
  const accountIds = useMemo(() => {
    const raw = Array.isArray(rawAccounts) ? rawAccounts.join(',') : rawAccounts;
    return raw ? raw.split(',').filter(Boolean) : [];
  }, [rawAccounts]);

  const [accountNames, setAccountNames] = useState<Record<string, string>>({});
  const [status, setStatus] = useState<StatusView>('all');
  const [priorities, setPriorities] = useState<string[]>([]);
  const [sort, setSort] = useState<'priority' | 'recent'>('priority');
  const [searchText, setSearchText] = useState('');
  const [search, setSearch] = useState('');
  const [page, setPage] = useState(1);
  const [rowsPerPage, setRowsPerPage] = useState<number>(apiUser.getUserPreferencesTablePageSize());
  const [incidents, setIncidents] = useState<IncidentSummary[]>([]);
  const [counts, setCounts] = useState({ total: 0, open: 0, closed: 0 });
  const [loading, setLoading] = useState(true);
  const [failed, setFailed] = useState(false);

  useEffect(() => {
    apiHome
      .getCloudAccounts()
      .then((accounts: any[]) =>
        setAccountNames(Object.fromEntries((accounts || []).map((a) => [a.id || a.value, a.label || a.account_name || a.id])))
      )
      .catch(() => setAccountNames({}));
  }, []);

  useEffect(() => {
    let active = true;
    setLoading(true);
    setFailed(false);
    apiTriage
      .listIncidents({
        cloud_account_ids: accountIds,
        start_time: startMs,
        end_time: endMs,
        status: status === 'all' ? '' : status,
        priorities,
        search,
        sort,
        limit: rowsPerPage,
        offset: (page - 1) * rowsPerPage,
      })
      .then((res) => {
        if (!active) return;
        setIncidents(res.incidents);
        setCounts({ total: res.total, open: res.open_count, closed: res.closed_count });
      })
      .catch(() => active && setFailed(true))
      .finally(() => active && setLoading(false));
    return () => {
      active = false;
    };
  }, [accountIds, startMs, endMs, status, priorities, search, sort, page, rowsPerPage]);

  const tableData = useMemo(
    () => incidents.map((i) => incidentRow(i, accountNames[i.cloud_account_id] || i.cloud_account_id)),
    [incidents, accountNames]
  );

  const resetPage = () => setPage(1);

  return (
    <ListingLayout id='incidents-list-box'>
      <ListingLayout.Toolbar data-testid='incidents-filter-toolbar'>
        <ToggleGroup
          id='incidents-status'
          selection='single'
          size='md'
          ariaLabel='Incident status'
          value={status}
          onChange={(next: StatusView) => {
            setStatus(next);
            resetPage();
          }}
          options={[
            { value: 'all', label: `All ${counts.open + counts.closed}` },
            { value: 'open', label: `Open ${counts.open}` },
            { value: 'closed', label: `Closed ${counts.closed}` },
          ]}
        />
        <SearchInput
          id='incidents-search'
          label='Search incident, alert or workload'
          value={searchText}
          onChange={(next: string) => {
            if (search !== '' && next.trim() === '') {
              setSearch('');
              resetPage();
            }
            setSearchText(next);
          }}
          onEnterPress={() => {
            setSearch(searchText.trim());
            resetPage();
          }}
          onClear={() => setSearchText('')}
        />
        <FilterDropdown
          id='incidents-filter-priority'
          label='Triage Priority'
          multiple
          options={PRIORITY_OPTIONS}
          value={PRIORITY_OPTIONS.filter((o) => priorities.includes(o.value))}
          onSelect={(_e: unknown, items: any) => {
            setPriorities((Array.isArray(items) ? items : []).map((i: any) => i.value));
            resetPage();
          }}
        />
        <FilterDropdown
          id='incidents-sort'
          label='Sort By'
          clearable={false}
          options={SORT_OPTIONS}
          value={SORT_OPTIONS.find((o) => o.value === sort) ?? null}
          onSelect={(_e: unknown, item: any) => {
            setSort(item?.value === 'recent' ? 'recent' : 'priority');
            resetPage();
          }}
        />
      </ListingLayout.Toolbar>
      <ListingLayout.Body>
        {failed ? (
          <Typography sx={{ padding: 'var(--ds-space-4)' }}>Incidents could not be loaded.</Typography>
        ) : (
          <CustomTable
            id={TABLE_ID}
            totalRows={counts.total}
            tableData={tableData}
            headers={[
              { name: 'Priority', width: '11%' },
              { name: 'Incident', width: '41%' },
              { name: 'Status', width: '13%' },
              { name: 'Alerts', width: '9%' },
              { name: 'Last firing', width: '11%' },
              { name: 'Action', width: '15%' },
            ]}
            rowsPerPage={rowsPerPage}
            loading={loading}
            onPageChange={(next: number, nextRowsPerPage: number) => {
              if (nextRowsPerPage !== rowsPerPage) {
                setRowsPerPage(nextRowsPerPage);
                setPage(1);
                return;
              }
              setPage(next);
            }}
            onSortChange={undefined}
            pageNumber={page}
            emptyStateText='No incidents in this time range'
            emptySubHeading='An incident opens when related alerts fire together, or when one P0 or P1 alert fires alone.'
            showExpandable
            expandable={{
              tabs: [
                { text: 'Alerts', value: 0, key: 'alerts', componentFn: renderAlerts },
                { text: 'Merged', value: 1, key: 'merged', componentFn: renderMerged },
              ],
            }}
          />
        )}
      </ListingLayout.Body>
    </ListingLayout>
  );
}
