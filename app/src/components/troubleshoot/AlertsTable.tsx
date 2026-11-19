import React, { useEffect, useMemo, useState } from 'react';
import { Box, Typography } from '@mui/material';
// ds-allow: a full-width section line is a CustomTable rowComponent, which renders MUI table rows
import TableRow from '@mui/material/TableRow';
// ds-allow: the section line spans every column, which a CustomTable cell cannot
import TableCell from '@mui/material/TableCell';
import { FiArrowRight } from 'react-icons/fi';
import { type IncidentMember } from '@api1/triage';
import { queryGraphQL } from '@lib/HttpService';
import CustomTable, { ExpandableTableRow } from '@shared/tables/CustomTable';
import Text from '@shared/format/Text';
import Datetime from '@shared/format/Datetime';
import TriageScore from '@components/common/widgets/TriageScore';
import SeverityIcon from '@ui/SeverityIcon';
import { Button as DsButton } from '@ui/Button';
import Chip from '@ui/Chip';
import { Label } from '@ui/Label';
import { getAlertStatusLabel, getAlertStatusTone, toSeverityLevel } from 'src/utils/common';
import { ds } from 'src/utils/colors';

// The alerts of an incident, an alert group or one alert, in the Triage Inbox's own columns,
// under section headers ("Proven part of this problem", "Grouped alerts", …).

export type AlertsTableRow = {
  member: IncidentMember;
  /** Why the analysis put the alert in its section. */
  reason?: string;
  note?: string;
  mergedFrom?: string;
};

export type AlertsTableSection = { key: string; title: string; rows: AlertsTableRow[] };

// Rows a section shows before "Show N more".
export const SECTION_PREVIEW = 5;

const HEADERS = [
  { name: 'Triage Score', width: '13%' },
  { name: 'Source Severity', width: '10%' },
  { name: 'Application', width: '20%' },
  { name: 'Message', width: '31%' },
  { name: 'Firings', width: '8%' },
  { name: 'Alert Status', width: '8%' },
  { name: 'Action', width: '10%', align: 'right' as const },
];

// What the members do not carry: the source's severity and the alert's state.
type EventFacts = { priority: string; status: string; subject_name: string };

const EVENT_FACTS = `
query alerts_table_events($limit: Int) {
  events: events_list(where: {id: {_in: __IDS__}}, limit: $limit) {
    rows { id priority status subject_name }
  }
}`;

function useEventFacts(eventIds: string[]): Map<string, EventFacts> {
  const [facts, setFacts] = useState<Map<string, EventFacts>>(new Map());
  const key = [...eventIds].sort().join(',');
  useEffect(() => {
    if (!key) return;
    let active = true;
    const ids = key.split(',');
    queryGraphQL(EVENT_FACTS.replace('__IDS__', JSON.stringify(ids)), 'alerts_table_events', { limit: ids.length })
      .then((res: any) => {
        const rows: any[] = res?.data?.data?.events?.rows ?? [];
        if (active) setFacts(new Map(rows.map((r) => [r.id, r])));
      })
      // The table still reads without them: the columns they fill stay empty.
      .catch(() => undefined);
    return () => {
      active = false;
    };
  }, [key]);
  return facts;
}

// The alert's own text, with the resource added when the text does not already name it.
// A closing full stop goes, or "…15 minutes. on web" reads as two sentences.
export function memberLabel(m: IncidentMember): string {
  const name = (m.title || m.alert_name).replace(/\.\s*$/, '');
  return name.toLowerCase().includes(m.subject.toLowerCase()) ? name : `${name} on ${m.subject}`;
}

const small = { fontSize: 'var(--ds-text-small)', color: ds.gray[600] };

function alertCells(row: AlertsTableRow, facts: EventFacts | undefined, accountId: string) {
  const m = row.member;
  const status = facts?.status ?? '';
  const subject = facts?.subject_name || m.subject;
  return [
    { component: <TriageScore score={m.score} priority={m.priority || null} /> },
    {
      component: (
        <Box sx={{ display: 'flex', flexDirection: 'column', alignItems: 'center' }}>
          <SeverityIcon level={toSeverityLevel(facts?.priority ?? '')} aria-label={facts?.priority || 'unknown'} />
          <Datetime value={m.last_seen_at} sx={{ fontSize: 'var(--ds-text-caption)' }} />
        </Box>
      ),
    },
    {
      component: (
        <Box>
          <Box sx={{ display: 'flex', alignItems: 'center', gap: 'var(--ds-space-1)' }}>
            <Text showAutoEllipsis value={subject} style={{ fontWeight: 'var(--ds-font-weight-medium)' }} />
            {m.is_chronic && (
              <Chip variant='tag' tone='neutral' size='xs' data-testid='alerts-table-chronic'>
                FIRES OFTEN
              </Chip>
            )}
          </Box>
          {m.workload && m.workload !== subject && <Text value={`workload: ${m.workload}`} secondaryText showAutoEllipsis />}
          {m.namespace && <Text value={`ns: ${m.namespace}`} secondaryText showAutoEllipsis />}
        </Box>
      ),
    },
    {
      component: (
        <Box>
          <Typography sx={{ fontSize: 'var(--ds-text-small)', fontStyle: 'italic', color: ds.gray[700] }}>{memberLabel(m)}</Typography>
          {(row.reason || row.note) && <Typography sx={small}>{[row.reason, row.note].filter(Boolean).join(' ')}</Typography>}
          {row.mergedFrom && <Typography sx={small}>Came in with merged incident: {row.mergedFrom}</Typography>}
        </Box>
      ),
    },
    { component: <Text value={String(m.firing_count)} /> },
    { component: status ? <Label text={getAlertStatusLabel(status)} variant={getAlertStatusTone(status)} /> : <Text secondaryText value='—' /> },
    {
      component: m.event_id ? (
        <DsButton
          tone='secondary'
          size='xs'
          trailingAccent={<FiArrowRight />}
          href={`/investigate?id=${m.event_id}&accountId=${accountId}`}
          onClick={(e: React.MouseEvent) => e.stopPropagation()}
        >
          {m.investigated ? 'View Analysis' : 'Investigate'}
        </DsButton>
      ) : null,
    },
  ];
}

// A row of the table is either an alert (cells) or a full-width line: a section header or
// a section's "Show N more". The full-width ones carry `line` on the row array.
type Line = { kind: 'header' | 'more'; text: string; count?: number; onClick?: () => void };
type TableRowData = any[] & { line?: Line };

function SectionRow(props: any) {
  const line: Line | undefined = props.row?.line;
  if (!line) return <ExpandableTableRow {...props} />;
  return (
    <TableRow data-testid={line.kind === 'header' ? 'alerts-table-section' : 'alerts-table-more'}>
      <TableCell colSpan={HEADERS.length} sx={{ background: line.kind === 'header' ? ds.background[200] : undefined }}>
        {line.kind === 'header' ? (
          <Typography sx={{ fontWeight: ds.weight.semibold, fontSize: 'var(--ds-text-body)', color: ds.gray[700] }}>
            {line.text}
            {line.count != null && <span style={{ color: ds.gray[500], fontWeight: 'var(--ds-font-weight-regular)' }}> · {line.count}</span>}
          </Typography>
        ) : (
          <DsButton tone='link' size='sm' onClick={line.onClick}>
            {line.text}
          </DsButton>
        )}
      </TableCell>
    </TableRow>
  );
}

const lineRow = (line: Line): TableRowData => Object.assign([] as any[], { line });

export default function AlertsTable({ sections, accountId }: { sections: AlertsTableSection[]; accountId: string }) {
  const [open, setOpen] = useState<Record<string, boolean>>({});
  const eventIds = useMemo(() => sections.flatMap((s) => s.rows.map((r) => r.member.event_id)).filter(Boolean), [sections]);
  const facts = useEventFacts(eventIds);
  const tableData = useMemo(() => {
    const rows: TableRowData[] = [];
    for (const s of sections) {
      if (s.rows.length === 0) continue;
      rows.push(lineRow({ kind: 'header', text: s.title, count: s.rows.length }));
      const shown = open[s.key] ? s.rows : s.rows.slice(0, SECTION_PREVIEW);
      for (const r of shown) rows.push(alertCells(r, facts.get(r.member.event_id), accountId));
      const hidden = s.rows.length - shown.length;
      if (hidden > 0) {
        rows.push(lineRow({ kind: 'more', text: `Show ${hidden} more`, onClick: () => setOpen((o) => ({ ...o, [s.key]: true })) }));
      }
    }
    return rows;
  }, [sections, open, facts, accountId]);

  return (
    <CustomTable
      id='alerts-table'
      headers={HEADERS}
      tableData={tableData}
      rowComponent={SectionRow}
      rowsPerPage={Math.max(tableData.length, 1)}
      totalRows={tableData.length}
      // A panel lists every alert, so no pagination: sections fold with "Show N more".
      onPageChange={() => undefined}
      showAllLink
      tableHeadingCenter={['Source Severity', 'Alert Status']}
    />
  );
}
