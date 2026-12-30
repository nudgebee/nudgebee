import React, { useCallback, useEffect, useMemo, useState } from 'react';
import PropTypes from 'prop-types';
import { Box, Typography } from '@mui/material';
import CustomDrawer from '@shared/CustomDrawer';
import MarkDowns from '@shared/viewers/MarkDowns';
import Card from '@ui/Card';
import { Chip } from '@ui/Chip';
import { Button } from '@ui/Button';
import { Input } from '@ui/Input';
import { Modal } from '@ui/Modal';
import { Skeleton } from '@ui/Skeleton';
import { EmptyState } from '@ui/EmptyState';
import { snackbar } from '@shared/snackbarService';
import { formatClockCompact } from '@shared/format/Datetime';
import k8sApi from '@api1/kubernetes';
import { ds } from '@utils/colors';

// An alert's learned playbook (#44035): what earlier investigations of the alert found, what this firing changed, and —
// for account admins — edit / mark wrong / undo on each finding, data-guide note and check. The next investigation of
// the alert is given the corrected version. Opened from an event (eventId) or from b-Cortex (playbookKey).

const sectionTitleSx = { fontSize: ds.text.small, fontWeight: ds.weight.semibold, color: ds.gray[700], mb: ds.space[2] };
const bodySx = { fontSize: ds.text.body, color: ds.gray[700], wordBreak: 'break-word' };
const mutedSx = { fontSize: ds.text.small, color: ds.gray[600] };
const markdownSx = { fontSize: ds.text.body, '& p': { m: 0 } };

const shortDate = (v) => formatClockCompact(v);
const plural = (n, word) => `${n} ${word}${n === 1 ? '' : 's'}`;
const confirmedCount = (f) => (f.confirmed_inject || 0) + (f.confirmed_control || 0) + (f.confirmed_chat || 0);
const clip = (s, n = 70) => {
  const t = String(s || '')
    .replace(/`/g, '')
    .trim();
  return t.length > n ? `${t.slice(0, n - 1)}…` : t;
};

// mdText keeps placeholders such as <ns> visible: outside code spans markdown reads them as HTML tags, which the
// sanitizer then drops, so they are escaped there, with any backslash already in the text.
export const mdText = (text) =>
  String(text || '')
    .split(/(`[^`]*`)/)
    .map((part, i) => (i % 2 === 1 ? part : part.replace(/[\\<>]/g, '\\$&')))
    .join('');

// findingBadge is the one status a reader needs first: a person's review wins over run counts.
export const findingBadge = (f) => {
  if (f.person?.state === 'wrong') return { tone: 'critical', text: 'Marked wrong' };
  if (f.person?.state === 'edited') return { tone: 'info', text: 'Edited by a person' };
  if ((f.reconfirmed || 0) > 0) return { tone: 'success', text: `Re-found by ${plural(f.reconfirmed, 'later firing')}` };
  if (confirmedCount(f) > 0) return { tone: 'neutral', text: 'Found once, not re-found yet' };
  return { tone: 'neutral', text: 'Not confirmed by a run' };
};

// eventChangeIds is the ids of what this firing's run and chat follow-ups added, edited or confirmed.
export const eventChangeIds = (changes) => {
  const ids = new Set();
  (changes || []).forEach((ch) => {
    (ch.applied_ops || []).forEach((op) => op.result === 'applied' && op.id && ids.add(op.id));
    (ch.counted || []).forEach((c) => ids.add(String(c).split(':')[0]));
  });
  return ids;
};

// summarizeEventChanges says what this firing did to the playbook, naming what it touched.
export const summarizeEventChanges = (changes, playbook) => {
  if (!changes?.length) return [];
  const label = (part, id) => {
    const list = { findings: playbook?.findings, checks: playbook?.checks, fixes: playbook?.fixes, data_guide: playbook?.data_guide }[part];
    const entry = (list || []).find((x) => x.id === id);
    return clip(entry?.cause || entry?.text || id);
  };
  const lines = [];
  const skipped = [];
  changes.forEach((ch) => {
    if (ch.state === 'skipped') {
      if (ch.reason) skipped.push(ch.reason);
      return;
    }
    (ch.applied_ops || []).forEach((op) => {
      if (op.result !== 'applied' || !op.id) return;
      const what = op.part === 'findings' ? 'finding' : op.part === 'checks' ? 'check' : 'note';
      if (/\badd\b/.test(op.op || '')) lines.push(`Added ${what}: ${label(op.part, op.id)}`);
      else if (op.op === 'edit') lines.push(`Updated ${what}: ${label(op.part, op.id)}`);
      const stance = /\buser:(confirmed|rejected)\b/.exec(op.op || '');
      if (stance) {
        const who = ch.source === 'vote' ? 'Feedback' : 'A person in chat';
        lines.push(`${who} ${stance[1]}: ${label('findings', op.id)}`);
      }
    });
    (ch.counted || []).forEach((c) => {
      const [id, how] = String(c).split(':');
      if (how === 'confirm') lines.push(`Confirmed: ${label('findings', id)}`);
      if (how === 'contradict') lines.push(`Contradicted: ${label('findings', id)}`);
    });
  });
  if (lines.length) return [...new Set(lines)];
  if (skipped.length) return [`Did not change the playbook (${skipped[0]}).`];
  return ['Did not change the playbook.'];
};

const PersonLine = ({ person }) =>
  person ? (
    <Typography sx={{ ...mutedSx, mt: ds.space[1] }}>
      {person.state === 'wrong' ? 'Marked wrong' : 'Edited'} by {person.by || 'a person'} {shortDate(person.at)}
      {person.reason ? ` — ${person.reason}` : ''}
    </Typography>
  ) : null;

PersonLine.propTypes = { person: PropTypes.object };

// ReviewActions are the edit / mark wrong / undo buttons every entry shares.
const ReviewActions = ({ canEdit, wrong, canUndo, busy, onEdit, onMarkWrong, onUndo, testIdSuffix }) =>
  canEdit ? (
    <Box sx={{ display: 'flex', gap: ds.space[2], mt: ds.space[2] }}>
      {!wrong && (
        <Button tone='secondary' size='xs' onClick={onEdit} data-testid={`playbook-edit${testIdSuffix}`}>
          Edit
        </Button>
      )}
      {!wrong && (
        <Button tone='secondary' size='xs' onClick={onMarkWrong} data-testid={`playbook-mark-wrong${testIdSuffix}`}>
          Mark wrong
        </Button>
      )}
      {canUndo && (
        <Button tone='ghost' size='xs' loading={busy} onClick={onUndo} data-testid={`playbook-undo${testIdSuffix}`}>
          Undo
        </Button>
      )}
    </Box>
  ) : null;

ReviewActions.propTypes = {
  canEdit: PropTypes.bool,
  wrong: PropTypes.bool,
  canUndo: PropTypes.bool,
  busy: PropTypes.bool,
  onEdit: PropTypes.func,
  onMarkWrong: PropTypes.func,
  onUndo: PropTypes.func,
  testIdSuffix: PropTypes.string,
};

const EditForm = ({ initialText, initialVerify, withVerify, busy, onSave, onCancel }) => {
  const [text, setText] = useState(initialText);
  const [verify, setVerify] = useState(initialVerify || '');
  return (
    <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[2] }}>
      <Input type='textarea' rows={3} label={withVerify ? 'Cause' : 'Text'} value={text} onChange={setText} data-testid='playbook-edit-cause' />
      {withVerify && (
        <Input
          type='textarea'
          rows={2}
          label='How to check it (optional)'
          value={verify}
          onChange={setVerify}
          placeholder='The one command that confirms or rules out this cause, and what to look for'
          data-testid='playbook-edit-verify'
        />
      )}
      <Box sx={{ display: 'flex', gap: ds.space[2] }}>
        <Button tone='primary' size='sm' loading={busy} disabled={!text.trim()} onClick={() => onSave(text, verify)} data-testid='playbook-edit-save'>
          Save
        </Button>
        <Button tone='ghost' size='sm' onClick={onCancel} data-testid='playbook-edit-cancel'>
          Cancel
        </Button>
      </Box>
    </Box>
  );
};

EditForm.propTypes = {
  initialText: PropTypes.string,
  initialVerify: PropTypes.string,
  withVerify: PropTypes.bool,
  busy: PropTypes.bool,
  onSave: PropTypes.func.isRequired,
  onCancel: PropTypes.func.isRequired,
};

const FindingCard = ({ finding, canEdit, busy, onSave, onMarkWrong, onUndo, isThisWorkload, changedHere, defaultOpen }) => {
  const [editing, setEditing] = useState(false);
  const [open, setOpen] = useState(defaultOpen);
  const badge = findingBadge(finding);
  const wrong = finding.person?.state === 'wrong';
  const where = finding.scope === 'alert' ? 'The alert itself' : finding.workload;

  return (
    <Card variant='outlined' size='sm' data-testid={`playbook-finding-${finding.id}`}>
      <Box sx={{ display: 'flex', flexWrap: 'wrap', alignItems: 'center', gap: ds.space[2], mb: ds.space[2] }}>
        <Chip variant='status' size='xs' tone={badge.tone}>
          {badge.text}
        </Chip>
        <Chip variant='tag' size='xs'>
          {finding.kind === 'standing' ? 'Standing cause' : 'Trigger'}
        </Chip>
        {changedHere && (
          <Chip variant='status' size='xs' tone='info'>
            Changed by this firing
          </Chip>
        )}
        <Typography sx={mutedSx}>
          {where}
          {isThisWorkload ? ' · this firing' : ''}
        </Typography>
      </Box>

      {editing ? (
        <EditForm
          initialText={finding.cause}
          initialVerify={finding.verify}
          withVerify
          busy={busy}
          onCancel={() => setEditing(false)}
          onSave={async (text, verify) => {
            if (await onSave(finding, text, verify)) setEditing(false);
          }}
        />
      ) : (
        <>
          <Box sx={{ textDecoration: wrong ? 'line-through' : 'none', color: wrong ? ds.gray[500] : 'inherit' }}>
            {open ? <MarkDowns data={mdText(finding.cause)} sx={markdownSx} /> : <Typography sx={bodySx}>{clip(finding.cause, 140)}</Typography>}
          </Box>
          {open && !wrong && finding.verify && (
            <Box sx={{ mt: ds.space[2], p: ds.space[2], bgcolor: ds.gray[100], borderRadius: ds.radius.md }}>
              <Typography sx={sectionTitleSx}>How to check</Typography>
              <MarkDowns data={mdText(finding.verify)} sx={markdownSx} />
            </Box>
          )}
          {open && !wrong && finding.chain?.length > 0 && (
            <Box sx={{ mt: ds.space[2] }}>
              <Typography sx={sectionTitleSx}>How it was found</Typography>
              <Box component='ol' sx={{ m: 0, pl: ds.space[5], ...bodySx }}>
                {finding.chain.map((step, i) => (
                  <li key={`${finding.id}-${i}`}>{step}</li>
                ))}
              </Box>
            </Box>
          )}
        </>
      )}

      <Typography sx={{ ...mutedSx, mt: ds.space[2] }}>
        {plural(confirmedCount(finding), 'run')} confirmed it
        {finding.contradicted ? `, ${finding.contradicted} contradicted` : ''}
        {finding.last_confirmed_at ? ` · last ${shortDate(finding.last_confirmed_at)}` : ''}
      </Typography>
      <PersonLine person={finding.person} />
      {finding.chat_stance && !finding.person && (
        <Typography sx={{ ...mutedSx, mt: ds.space[1] }}>
          {finding.chat_source === 'vote'
            ? `From feedback on ${shortDate(finding.chat_at)}: a person ${finding.chat_stance} this — “${finding.chat_quote}”`
            : `A person ${finding.chat_stance} this in chat: “${finding.chat_quote}”`}
        </Typography>
      )}

      {!editing && (
        <Box sx={{ display: 'flex', alignItems: 'flex-end', justifyContent: 'space-between' }}>
          <ReviewActions
            canEdit={canEdit}
            wrong={wrong}
            canUndo={finding.can_undo}
            busy={busy}
            testIdSuffix=''
            onEdit={() => {
              setOpen(true);
              setEditing(true);
            }}
            onMarkWrong={() => onMarkWrong('findings', finding)}
            onUndo={() => onUndo('findings', finding)}
          />
          <Button tone='link' size='xs' onClick={() => setOpen((v) => !v)} data-testid={`playbook-toggle-${finding.id}`}>
            {open ? 'Less' : 'More'}
          </Button>
        </Box>
      )}
    </Card>
  );
};

FindingCard.propTypes = {
  finding: PropTypes.object.isRequired,
  canEdit: PropTypes.bool,
  busy: PropTypes.bool,
  onSave: PropTypes.func.isRequired,
  onMarkWrong: PropTypes.func.isRequired,
  onUndo: PropTypes.func.isRequired,
  isThisWorkload: PropTypes.bool,
  changedHere: PropTypes.bool,
  defaultOpen: PropTypes.bool,
};

// ItemRow is one data-guide note or check.
const ItemRow = ({ part, item, index, canEdit, busy, changedHere, onSave, onMarkWrong, onUndo }) => {
  const [editing, setEditing] = useState(false);
  const wrong = item.person?.state === 'wrong';
  return (
    <Box
      component='li'
      sx={{ py: ds.space[2], borderBottom: `1px solid ${ds.gray[200]}`, listStyle: 'none' }}
      data-testid={`playbook-${part}-${item.id}`}
    >
      {editing ? (
        <EditForm
          initialText={item.text}
          busy={busy}
          onCancel={() => setEditing(false)}
          onSave={async (text) => {
            if (await onSave(part, item, text)) setEditing(false);
          }}
        />
      ) : (
        <Box sx={{ display: 'flex', gap: ds.space[2], alignItems: 'flex-start' }}>
          {part === 'checks' && <Typography sx={{ ...bodySx, minWidth: ds.space[4] }}>{index + 1}.</Typography>}
          <Box sx={{ flex: 1, textDecoration: wrong ? 'line-through' : 'none', color: wrong ? ds.gray[500] : 'inherit' }}>
            <MarkDowns data={mdText(item.text)} sx={markdownSx} />
          </Box>
          {(changedHere || item.person) && (
            <Chip variant='status' size='xs' tone={wrong ? 'critical' : 'info'}>
              {wrong ? 'Marked wrong' : item.person ? 'Edited' : 'Changed by this firing'}
            </Chip>
          )}
        </Box>
      )}
      <PersonLine person={item.person} />
      {!editing && (
        <ReviewActions
          canEdit={canEdit}
          wrong={wrong}
          canUndo={item.can_undo}
          busy={busy}
          testIdSuffix={`-${part}`}
          onEdit={() => setEditing(true)}
          onMarkWrong={() => onMarkWrong(part, item)}
          onUndo={() => onUndo(part, item)}
        />
      )}
    </Box>
  );
};

ItemRow.propTypes = {
  part: PropTypes.oneOf(['data_guide', 'checks', 'fixes']).isRequired,
  item: PropTypes.object.isRequired,
  index: PropTypes.number,
  canEdit: PropTypes.bool,
  busy: PropTypes.bool,
  changedHere: PropTypes.bool,
  onSave: PropTypes.func.isRequired,
  onMarkWrong: PropTypes.func.isRequired,
  onUndo: PropTypes.func.isRequired,
};

// OPEN_ALERT_PLAYBOOK is the window event that asks the event page to open the playbook drawer (from the investigation
// header; the sidebar owns the drawer).
export const OPEN_ALERT_PLAYBOOK = 'nb:open-alert-playbook';

// Whether an event's alert has a playbook, and its size, shared by the sidebar row and the investigation header so the
// page asks once.
const summaryCache = new Map();
export const useAlertPlaybookSummary = (accountId, eventId) => {
  const [summary, setSummary] = useState(null);
  useEffect(() => {
    let alive = true;
    setSummary(null);
    if (!accountId || !eventId) return undefined;
    const cacheKey = `${accountId}:${eventId}`;
    const hit = summaryCache.get(cacheKey);
    if (!hit || Date.now() - hit.at > 30000) {
      summaryCache.set(cacheKey, {
        at: Date.now(),
        promise: k8sApi
          .getAlertPlaybook(accountId, { eventId })
          .then((p) => (p?.found ? { findings: (p.findings || []).length } : null))
          .catch(() => {
            summaryCache.delete(cacheKey); // a failed read is retried next time, not remembered
            return null;
          }),
      });
    }
    summaryCache.get(cacheKey).promise.then((s) => alive && setSummary(s));
    return () => {
      alive = false;
    };
  }, [accountId, eventId]);
  return summary;
};

// AlertPlaybookPanel is the playbook itself: the drawer on the event page, inline in b-Cortex. It loads while active.
export const AlertPlaybookPanel = ({ active = true, accountId, eventId, playbookKey, onChanged }) => {
  const [playbook, setPlaybook] = useState(null);
  const [loading, setLoading] = useState(false);
  const [busyId, setBusyId] = useState('');
  const [wrongTarget, setWrongTarget] = useState(null);
  const [wrongReason, setWrongReason] = useState('');

  // Only the newest request may set state, so switching playbooks never shows the previous one's answer.
  const requestSeq = React.useRef(0);
  const load = useCallback(async () => {
    const seq = ++requestSeq.current;
    setLoading(true);
    try {
      const next = await k8sApi.getAlertPlaybook(accountId, eventId ? { eventId } : { key: playbookKey });
      if (seq === requestSeq.current) setPlaybook(next);
    } catch (err) {
      if (seq === requestSeq.current) snackbar.error(err?.message || 'Could not read the playbook.');
    } finally {
      if (seq === requestSeq.current) setLoading(false);
    }
  }, [accountId, eventId, playbookKey]);

  useEffect(() => {
    setPlaybook(null); // another playbook: never show the previous one while this one loads
  }, [accountId, eventId, playbookKey]);

  useEffect(() => {
    if (active) load();
    return () => {
      requestSeq.current += 1; // closing or switching drops an answer still in flight
    };
  }, [active, load]);

  const change = async (part, item, payload) => {
    setBusyId(`${part}:${item.id}`);
    try {
      const next = await k8sApi.updateAlertPlaybookItem({
        accountId,
        eventId,
        playbookKey: eventId ? undefined : playbookKey,
        part,
        itemId: item.id,
        version: playbook.version,
        ...payload,
      });
      setPlaybook(next);
      onChanged?.();
      return true;
    } catch (err) {
      snackbar.error(err?.message || 'Could not change the playbook.');
      load(); // a stale version: show what is there now
      return false;
    } finally {
      setBusyId('');
    }
  };

  const changed = useMemo(() => eventChangeIds(playbook?.event_changes), [playbook]);
  const findings = useMemo(() => {
    const all = playbook?.findings || [];
    // This firing's workload first, then the rest; a cause marked wrong last.
    const rank = (f) => (f.person?.state === 'wrong' ? 2 : f.workload === playbook?.workload || f.scope === 'alert' ? 0 : 1);
    return [...all].sort((a, b) => rank(a) - rank(b));
  }, [playbook]);
  const summary = summarizeEventChanges(playbook?.event_changes, playbook);
  const onMarkWrong = (part, item) => {
    setWrongReason('');
    setWrongTarget({ part, item });
  };
  const onUndo = (part, item) => change(part, item, { op: 'undo' });
  const busy = (part, item) => busyId === `${part}:${item.id}`;

  return (
    <>
      <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[4], p: ds.space[4] }} data-testid='alert-playbook-drawer'>
        {playbook?.key && (
          <Typography sx={{ fontSize: ds.text.bodyLg, fontWeight: ds.weight.semibold, color: ds.gray[700] }}>{playbook.key}</Typography>
        )}
        {loading && !playbook && <Skeleton size='title' />}
        {!loading && playbook && !playbook.found && (
          <EmptyState title='No playbook yet' description='Investigations of this alert have not learned anything to keep yet.' />
        )}
        {playbook?.found && (
          <>
            <Box>
              <Typography sx={mutedSx}>
                Learned from earlier investigations of this alert in this account; the next investigation checks these findings first.
                {` The alert fired ${plural(playbook.firings_30d || 0, 'time')} in the last 30 days.`}
                {playbook.updated_at ? ` Updated ${shortDate(playbook.updated_at)}.` : ''}
              </Typography>
              {!playbook.can_edit && <Typography sx={{ ...mutedSx, mt: ds.space[1] }}>Account admins can edit an entry or mark it wrong.</Typography>}
            </Box>

            {summary.length > 0 && (
              <Card variant='tinted' tone='info' size='sm' data-testid='playbook-this-firing'>
                <Typography sx={sectionTitleSx}>This firing</Typography>
                <Box component='ul' sx={{ m: 0, pl: ds.space[5], ...bodySx }}>
                  {summary.map((line) => (
                    <li key={line}>{line}</li>
                  ))}
                </Box>
              </Card>
            )}

            {playbook.definition && (
              <Box>
                <Typography sx={sectionTitleSx}>What this alert is</Typography>
                <MarkDowns data={mdText(playbook.definition)} sx={markdownSx} />
              </Box>
            )}

            <Box>
              <Typography sx={sectionTitleSx}>Findings ({findings.length})</Typography>
              <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[3] }}>
                {findings.length === 0 && <Typography sx={mutedSx}>No findings yet.</Typography>}
                {findings.map((f) => {
                  const isThisWorkload = !!playbook.workload && f.workload === playbook.workload;
                  return (
                    <FindingCard
                      key={f.id}
                      finding={f}
                      canEdit={playbook.can_edit}
                      busy={busy('findings', f)}
                      isThisWorkload={isThisWorkload}
                      changedHere={changed.has(f.id)}
                      // From an event, its own workload's findings start open; from the list, all do.
                      defaultOpen={!eventId || isThisWorkload || f.scope === 'alert' || findings.length === 1}
                      onSave={(finding, text, verify) => change('findings', finding, { op: 'edit', text, verify })}
                      onMarkWrong={onMarkWrong}
                      onUndo={onUndo}
                    />
                  );
                })}
              </Box>
            </Box>

            {[
              ['checks', 'What to check', playbook.checks],
              ['data_guide', 'Data guide (this environment)', playbook.data_guide],
              ['fixes', 'Fixes tried (from your feedback)', playbook.fixes],
            ].map(
              ([part, title, items]) =>
                items?.length > 0 && (
                  <Box key={part}>
                    <Typography sx={sectionTitleSx}>{title}</Typography>
                    <Box component='ul' sx={{ m: 0, p: 0 }}>
                      {items.map((item, i) => (
                        <ItemRow
                          key={item.id}
                          part={part}
                          item={item}
                          index={i}
                          canEdit={playbook.can_edit}
                          busy={busy(part, item)}
                          changedHere={changed.has(item.id)}
                          onSave={(p, it, text) => change(p, it, { op: 'edit', text })}
                          onMarkWrong={onMarkWrong}
                          onUndo={onUndo}
                        />
                      ))}
                    </Box>
                  </Box>
                )
            )}
          </>
        )}
      </Box>

      <Modal
        open={!!wrongTarget}
        onClose={() => setWrongTarget(null)}
        title={wrongTarget?.part === 'findings' ? 'Mark this cause wrong?' : 'Mark this entry wrong?'}
        confirmText='Mark wrong'
        confirmTone='danger'
        confirmDisabled={busyId !== ''}
        isConfirmRequired
        isCancelRequired
        onConfirm={async () => {
          if (await change(wrongTarget.part, wrongTarget.item, { op: 'mark_wrong', reason: wrongReason })) setWrongTarget(null);
        }}
      >
        <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[3] }}>
          <Typography sx={bodySx}>
            {wrongTarget?.part === 'findings'
              ? 'The next investigation is told a person ruled this cause out, and it is never learned again.'
              : 'It is no longer given to investigations, and it is never learned again.'}{' '}
            You can undo this.
          </Typography>
          <Input
            type='textarea'
            rows={2}
            label='Why (optional)'
            value={wrongReason}
            onChange={setWrongReason}
            placeholder='e.g. the pool was resized last week'
            data-testid='playbook-wrong-reason'
          />
        </Box>
      </Modal>
    </>
  );
};

AlertPlaybookPanel.propTypes = {
  active: PropTypes.bool,
  accountId: PropTypes.string,
  eventId: PropTypes.string,
  playbookKey: PropTypes.string,
  onChanged: PropTypes.func,
};

const AlertPlaybookDrawer = ({ open, onClose, accountId, eventId, playbookKey, onChanged }) => (
  <CustomDrawer open={open} onClose={onClose} title='Alert playbook' width='600px'>
    <AlertPlaybookPanel active={open} accountId={accountId} eventId={eventId} playbookKey={playbookKey} onChanged={onChanged} />
  </CustomDrawer>
);

AlertPlaybookDrawer.propTypes = {
  open: PropTypes.bool.isRequired,
  onClose: PropTypes.func.isRequired,
  accountId: PropTypes.string,
  eventId: PropTypes.string,
  playbookKey: PropTypes.string,
  onChanged: PropTypes.func,
};

export default AlertPlaybookDrawer;
