import React, { useEffect, useMemo, useState } from 'react';
import { useRouter } from 'next/router';
import { Box, CircularProgress, Collapse, Typography } from '@mui/material';
import apiTriage, { type IncidentAnalysis, type IncidentAnalysisMember, type IncidentMember, type IncidentSummary } from '@api1/triage';
import { ds } from 'src/utils/colors';

const STATUS_LABEL: Record<string, string> = {
  active: 'Active',
  quiet: 'Quiet, recovery not confirmed',
  recovered: 'Recovered',
  closed: 'Closed',
};

const when = (value: string | null) => (value ? new Date(value).toLocaleString() : '');

const plural = (n: number, word: string) => `${n} ${word}${n === 1 ? '' : 's'}`;

function statusLabel(incident: IncidentSummary) {
  return STATUS_LABEL[incident.status] ?? incident.status;
}

const SECTIONS: { verdict: IncidentAnalysisMember['verdict']; title: string }[] = [
  { verdict: 'proven', title: 'Proven' },
  { verdict: 'possibly_related', title: 'Possibly related' },
  { verdict: 'not_part', title: 'Not part of this incident' },
  { verdict: 'not_judged', title: 'Not judged' },
];

const CONFIDENCE_LABEL: Record<string, string> = { proven: 'Proven cause', likely: 'Likely cause', unknown: 'Cause not known' };

// The alert's own text, with the resource added when the text does not already name it.
function memberLabel(m: IncidentMember): string {
  const name = m.title || m.alert_name;
  return name.toLowerCase().includes(m.subject.toLowerCase()) ? name : `${name} on ${m.subject}`;
}

function AnalysisView({ analysis, members }: { analysis: IncidentAnalysis; members: IncidentMember[] }) {
  // Membership changes after a run, so the members are the list and verdicts join onto it.
  const rows = useMemo(() => {
    const judged = new Map(analysis.members.map((m) => [m.member_key, m]));
    return members.map((m) => ({
      label: memberLabel(m),
      member_key: m.member_key,
      verdict: judged.get(m.member_key)?.verdict ?? 'not_judged',
      reason: judged.get(m.member_key)?.reason ?? '',
      old_report: judged.get(m.member_key)?.old_report ?? false,
    }));
  }, [analysis.members, members]);
  return (
    <Box>
      {analysis.cause && (
        <Typography sx={{ fontSize: 'var(--ds-text-body)', marginBottom: 'var(--ds-space-2)' }}>
          <strong>{CONFIDENCE_LABEL[analysis.confidence] ?? 'Cause'}:</strong> {analysis.cause}
        </Typography>
      )}
      {SECTIONS.map(({ verdict, title }) => {
        const section = rows.filter((m) => m.verdict === verdict);
        if (section.length === 0) return null;
        return (
          <Box key={verdict} sx={{ marginBottom: 'var(--ds-space-2)' }}>
            <Typography sx={{ fontWeight: ds.weight.semibold, fontSize: 'var(--ds-text-body)' }}>{title}</Typography>
            {section.map((m) => (
              <Typography key={m.member_key} sx={{ fontSize: 'var(--ds-text-body)', color: ds.gray[600] }}>
                {m.label}
                {m.reason ? `: ${m.reason}` : ''}
                {m.old_report ? ' (cause last time)' : ''}
              </Typography>
            ))}
          </Box>
        );
      })}
      {analysis.other_problems.length > 0 && (
        <Box sx={{ marginBottom: 'var(--ds-space-2)' }}>
          <Typography sx={{ fontWeight: ds.weight.semibold, fontSize: 'var(--ds-text-body)' }}>Other problems found</Typography>
          {analysis.other_problems.map((p) => (
            <Typography key={p} sx={{ fontSize: 'var(--ds-text-body)', color: ds.gray[600] }}>
              {p}
            </Typography>
          ))}
        </Box>
      )}
      {analysis.conflicts.length > 0 && (
        <Box>
          <Typography sx={{ fontWeight: ds.weight.semibold, fontSize: 'var(--ds-text-body)' }}>Reports disagree</Typography>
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

function IncidentRow({ incident }: { incident: IncidentSummary }) {
  const [open, setOpen] = useState(false);
  const firings = useMemo(() => incident.members.reduce((sum, m) => sum + m.firing_count, 0), [incident.members]);
  return (
    <Box sx={{ borderBottom: `1px solid ${ds.gray[200]}` }}>
      <Box
        component='button'
        type='button'
        aria-expanded={open}
        onClick={() => setOpen((v) => !v)}
        sx={{
          all: 'unset',
          boxSizing: 'border-box',
          width: '100%',
          cursor: 'pointer',
          display: 'grid',
          gridTemplateColumns: 'minmax(0, 1fr) 220px 110px 190px',
          gap: 'var(--ds-space-3)',
          padding: 'var(--ds-space-3)',
        }}
      >
        <Typography sx={{ fontWeight: ds.weight.semibold, fontSize: 'var(--ds-text-body)' }}>{incident.title}</Typography>
        <Typography sx={{ fontSize: 'var(--ds-text-body)', color: ds.gray[600] }}>{statusLabel(incident)}</Typography>
        <Typography sx={{ fontSize: 'var(--ds-text-body)', color: ds.gray[600] }}>
          {plural(incident.members.length, 'alert')}, {plural(firings, 'firing')}
        </Typography>
        <Typography sx={{ fontSize: 'var(--ds-text-body)', color: ds.gray[600] }}>{when(incident.started_at)}</Typography>
      </Box>
      <Collapse in={open} unmountOnExit>
        <Box sx={{ padding: '0 var(--ds-space-3) var(--ds-space-3)' }}>
          {incident.analysis && <AnalysisView analysis={incident.analysis} members={incident.members} />}
          {!incident.analysis &&
            incident.members.map((m) => (
              <Typography key={m.member_key} sx={{ fontSize: 'var(--ds-text-body)', color: m.is_chronic ? ds.gray[500] : ds.gray[700] }}>
                {memberLabel(m)}, {m.firing_count} firings{m.is_chronic ? ', fires often' : ''}
              </Typography>
            ))}
          {incident.merged_from.length > 0 && (
            <Box sx={{ marginTop: 'var(--ds-space-2)' }}>
              <Typography sx={{ fontWeight: ds.weight.semibold, fontSize: 'var(--ds-text-body)' }}>Merged into this incident</Typography>
              {incident.merged_from.map((m) => (
                <Typography key={m.title} sx={{ fontSize: 'var(--ds-text-body)', color: ds.gray[600] }}>
                  {m.title}
                  {m.reason ? `: ${m.reason}` : ''}
                </Typography>
              ))}
            </Box>
          )}
        </Box>
      </Collapse>
    </Box>
  );
}

export default function IncidentsTab() {
  const router = useRouter();
  const [incidents, setIncidents] = useState<IncidentSummary[] | null>(null);
  const [failed, setFailed] = useState(false);
  // The same page-level account filter the event tables read.
  const rawAccounts = router.query.accountIds;
  const accounts = useMemo(() => {
    const raw = Array.isArray(rawAccounts) ? rawAccounts.join(',') : rawAccounts;
    return raw ? raw.split(',').filter(Boolean) : [];
  }, [rawAccounts]);

  useEffect(() => {
    let active = true;
    setIncidents(null);
    setFailed(false);
    apiTriage
      .listIncidents({ cloud_account_ids: accounts })
      .then((rows) => active && setIncidents(rows))
      .catch(() => active && setFailed(true));
    return () => {
      active = false;
    };
  }, [accounts]);

  if (failed) {
    return <Typography sx={{ padding: 'var(--ds-space-4)' }}>Incidents could not be loaded.</Typography>;
  }
  if (!incidents) {
    return <CircularProgress size={24} aria-label='Loading incidents' />;
  }
  if (incidents.length === 0) {
    return <Typography sx={{ padding: 'var(--ds-space-4)' }}>No incidents yet.</Typography>;
  }
  return (
    <Box aria-label='Incidents'>
      {incidents.map((incident) => (
        <IncidentRow key={incident.id} incident={incident} />
      ))}
    </Box>
  );
}
