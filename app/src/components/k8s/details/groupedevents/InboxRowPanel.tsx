import React, { useEffect, useState } from 'react';
import { Box, Typography } from '@mui/material';
import apiTriage, { type IncidentMember, type IncidentSummary } from '@api1/triage';
import { queryGraphQL } from '@lib/HttpService';
import Text from '@shared/format/Text';
import { IncidentAlerts } from '@components/troubleshoot/IncidentsTab';
import AlertsTable, { type AlertsTableSection } from '@components/troubleshoot/AlertsTable';
import { ds } from 'src/utils/colors';

// What an opened Triage Inbox row shows, whatever the row is: a line on top (the cause or
// what the alerts are), then the alerts in one table, in sections, in the inbox's own columns.
// An incident shows its analysis; an alert group its grouped alerts; a lone alert its firings.

type Props = {
  incidentId?: string;
  // The event the row's group is resolved from (leader, or a child of it).
  groupEventId?: string;
  hasAlertGroup?: boolean;
  fingerprint?: string;
  accountId: string;
  startTime?: number;
  endTime?: number;
};

const EVENT_COLUMNS =
  'id title aggregation_key subject_name subject_owner subject_namespace computed_score computed_priority created_at is_investigated fingerprint';

const LIST_EVENTS = `
query inbox_row_events($limit: Int) {
  events: events_list(where: __WHERE__, order_by: [{column: "created_at", order: desc}], limit: $limit) {
    rows { ${EVENT_COLUMNS} }
  }
}`;

const RESOLVE_GROUP = `
query inbox_row_group($id: String!) {
  events: events_list(where: {id: {_eq: $id}}) {
    rows { id title starts_at incident_leader_id incident_member_count }
  }
}`;

async function listEvents(where: string, limit = 200): Promise<any[]> {
  const res = await queryGraphQL(LIST_EVENTS.replace('__WHERE__', where), 'inbox_row_events', { limit });
  return res?.data?.data?.events?.rows ?? [];
}

// Folds events into one compact row per key, keeping the highest-scored firing as the row's face.
function toMembers(events: any[], keyOf: (e: any) => string, subjectOf: (e: any) => string): IncidentMember[] {
  const byKey = new Map<string, IncidentMember>();
  for (const e of events) {
    const key = keyOf(e);
    const cur = byKey.get(key);
    const score = e.computed_score ?? null;
    if (!cur) {
      byKey.set(key, {
        incident_id: '',
        member_key: key,
        alert_name: e.aggregation_key ?? '',
        title: e.title ?? '',
        subject: subjectOf(e),
        is_chronic: false,
        firing_count: 1,
        first_seen_at: e.created_at,
        last_seen_at: e.created_at,
        merged_from_incident_id: '',
        event_id: e.id,
        score,
        priority: e.computed_priority ?? '',
        workload: e.subject_owner ?? '',
        namespace: e.subject_namespace ?? '',
        investigated: Boolean(e.is_investigated),
      });
      continue;
    }
    cur.firing_count += 1;
    // Compared as instants: the strings can differ in fractional-second precision.
    const at = Date.parse(e.created_at);
    if (at < Date.parse(cur.first_seen_at)) cur.first_seen_at = e.created_at;
    if (at > Date.parse(cur.last_seen_at)) cur.last_seen_at = e.created_at;
    if (score != null && (cur.score == null || score > cur.score)) {
      Object.assign(cur, { score, priority: e.computed_priority ?? '', event_id: e.id, title: e.title ?? cur.title });
    }
    cur.investigated = cur.investigated || Boolean(e.is_investigated);
  }
  return [...byKey.values()].sort((a, b) => (b.score ?? -1) - (a.score ?? -1) || Date.parse(b.last_seen_at) - Date.parse(a.last_seen_at));
}

const Lead = ({ children }: { children: React.ReactNode }) => (
  <Typography sx={{ fontSize: 'var(--ds-text-body)', color: ds.gray[700], marginBottom: 'var(--ds-space-2)' }}>{children}</Typography>
);

function IncidentPanel({ incidentId }: { incidentId: string }) {
  const [incident, setIncident] = useState<IncidentSummary | null>(null);
  const [failed, setFailed] = useState(false);
  useEffect(() => {
    let active = true;
    apiTriage
      .listIncidents({ incident_ids: [incidentId], limit: 1 })
      .then((res) => active && setIncident(res.incidents[0] ?? null))
      .catch(() => active && setFailed(true));
    return () => {
      active = false;
    };
  }, [incidentId]);
  if (failed) return <Text secondaryText value='Could not load this incident.' />;
  if (!incident) return <Text secondaryText value='Loading…' />;
  return <IncidentAlerts incident={incident} />;
}

function GroupPanel({ eventId, accountId }: { eventId: string; accountId: string }) {
  // Sections are built once per load, so the table's memos hold across renders.
  const [state, setState] = useState<{ leader: any; sections: AlertsTableSection[] } | null>(null);
  const [failed, setFailed] = useState(false);
  useEffect(() => {
    let active = true;
    (async () => {
      const first = (await queryGraphQL(RESOLVE_GROUP, 'inbox_row_group', { id: eventId }))?.data?.data?.events?.rows?.[0];
      let leader = first;
      if (first && !(first.incident_member_count > 0) && first.incident_leader_id) {
        leader = (await queryGraphQL(RESOLVE_GROUP, 'inbox_row_group', { id: first.incident_leader_id }))?.data?.data?.events?.rows?.[0];
      }
      if (!leader) return { leader: null, sections: [] };
      const [children, own] = await Promise.all([
        listEvents(`{incident_leader_id: {_eq: "${leader.id}"}}`),
        listEvents(`{id: {_eq: "${leader.id}"}}`, 1),
      ]);
      const subjectOf = (e: any) => e.subject_owner || e.subject_name || '';
      // The leader is its own row even when a grouped firing is the same alert, so the
      // grouped section lists every firing filed under it.
      const sections: AlertsTableSection[] = [
        { key: 'leader', title: 'Leading alert', rows: toMembers(own, () => 'leader', subjectOf).map((member) => ({ member })) },
        {
          key: 'grouped',
          title: 'Grouped under it',
          rows: toMembers(children, (e) => `${e.aggregation_key}|${subjectOf(e)}`, subjectOf).map((member) => ({ member })),
        },
      ];
      return { leader, sections };
    })()
      .then((s) => active && setState(s))
      .catch(() => active && setFailed(true));
    return () => {
      active = false;
    };
  }, [eventId]);
  if (failed) return <Text secondaryText value='Could not load this alert group.' />;
  if (!state) return <Text secondaryText value='Loading…' />;
  return (
    <Box>
      <Lead>
        <strong>Grouped under:</strong> {state.leader?.title ?? 'this alert'}
      </Lead>
      <AlertsTable accountId={accountId} sections={state.sections} />
    </Box>
  );
}

function AlertPanel({
  fingerprint,
  accountId,
  startTime,
  endTime,
}: {
  fingerprint: string;
  accountId: string;
  startTime?: number;
  endTime?: number;
}) {
  const [state, setState] = useState<{ lead?: IncidentMember; sections: AlertsTableSection[] } | null>(null);
  const [failed, setFailed] = useState(false);
  useEffect(() => {
    let active = true;
    const clauses = [`fingerprint: {_eq: ${JSON.stringify(fingerprint)}}`, `account_id: {_eq: ${JSON.stringify(accountId)}}`];
    if (startTime && endTime) {
      clauses.push(
        `created_at: {_gte: ${JSON.stringify(new Date(startTime).toISOString())}, _lte: ${JSON.stringify(new Date(endTime).toISOString())}}`
      );
    }
    listEvents(`{${clauses.join(', ')}}`)
      .then((events) =>
        toMembers(
          events,
          (e) => e.subject_name || e.subject_owner || '',
          (e) => e.subject_name || e.subject_owner || ''
        )
      )
      .then(
        (members) =>
          active &&
          setState({
            lead: members[0],
            sections: [
              {
                key: 'firings',
                title: members.length > 1 ? `Firings on ${members.length} subjects` : 'Firings',
                rows: members.map((member) => ({ member })),
              },
            ],
          })
      )
      .catch(() => active && setFailed(true));
    return () => {
      active = false;
    };
  }, [fingerprint, accountId, startTime, endTime]);
  if (failed) return <Text secondaryText value='Could not load the firings of this alert.' />;
  if (!state) return <Text secondaryText value='Loading…' />;
  const { lead } = state;
  return (
    <Box>
      <Lead>
        <strong>{lead?.investigated ? 'Investigated:' : 'Not investigated yet:'}</strong> {lead?.title || lead?.alert_name}
      </Lead>
      <AlertsTable accountId={accountId} sections={state.sections} />
    </Box>
  );
}

const InboxRowPanel: React.FC<Props> = ({ incidentId, groupEventId, hasAlertGroup, fingerprint, accountId, startTime, endTime }) => {
  if (incidentId) return <IncidentPanel incidentId={incidentId} />;
  if (hasAlertGroup && groupEventId) return <GroupPanel eventId={groupEventId} accountId={accountId} />;
  if (fingerprint) return <AlertPanel fingerprint={fingerprint} accountId={accountId} startTime={startTime} endTime={endTime} />;
  return null;
};

export default InboxRowPanel;
