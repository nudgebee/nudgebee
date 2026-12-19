import React, { useEffect, useState } from 'react';
import { Box, Typography } from '@mui/material';
import { Modal } from '@ui/Modal';
import { Button as DsButton } from '@ui/Button';
import { ToggleGroup } from '@ui/ToggleGroup';
import { Callout } from '@ui/Callout';
import { Label, LabelTone } from '@ui/Label';
import apiNotifications, { DailyEmailOutcome } from '@api1/notification';
import apiUser from '@api1/user';
import { ds } from '@utils/colors';
import { Rule } from './model';
import { dailyEmailOff, dailyEmailRecipients } from './dailyEmail';

interface Props {
  open: boolean;
  dailyRule?: Rule;
  // The next scheduled send, e.g. "tomorrow, 10:30 AM".
  nextSend: string;
  onClose: () => void;
}

type Audience = 'everyone' | 'me';

const REPORT_NAME: Record<DailyEmailOutcome['report'], string> = {
  daily_highlights: 'Highlights',
  daily_agent_status: 'Agent status',
  daily_events_summary: 'Events summary',
};

const STATUS: Record<DailyEmailOutcome['status'], { text: string; tone: LabelTone }> = {
  queued: { text: 'Queued', tone: 'success' },
  skipped: { text: 'Skipped', tone: 'neutral' },
  failed: { text: 'Failed', tone: 'critical' },
};

const isValidEmail = (email: string) => /^[a-zA-Z0-9._%+-]+@[a-zA-Z0-9.-]+\.[a-zA-Z]{2,}$/.test(email);

// Sends the three daily emails now, whatever the schedule or the Daily email rule.
const SendDailyEmailModal: React.FC<Props> = ({ open, dailyRule, nextSend, onClose }) => {
  const off = dailyEmailOff(dailyRule);
  const [audience, setAudience] = useState<Audience>('everyone');
  const [count, setCount] = useState<number | null>(null);
  const [sending, setSending] = useState(false);
  const [error, setError] = useState('');
  const [results, setResults] = useState<DailyEmailOutcome[] | null>(null);

  useEffect(() => {
    if (!open) return;
    setAudience('everyone');
    setError('');
    setResults(null);
    setCount(null);
    // The same people the daily email goes to: the tenant's active users, plus
    // and minus what a Send rule adds or leaves out.
    apiUser.listUsers({ status: 'active' }).then((res: any) => {
      const users = new Set<string>(
        (res?.data || [])
          .filter((u: any) => (u.kind ?? 'person') === 'person' && u.username && isValidEmail(u.username))
          .map((u: any) => u.username.toLowerCase())
      );
      if (!off) {
        const { also, excluded } = dailyEmailRecipients(dailyRule);
        also.forEach((e) => users.add(e.toLowerCase()));
        excluded.forEach((e) => users.delete(e.toLowerCase()));
      }
      setCount(users.size);
    });
  }, [open, off, dailyRule]);

  const send = async () => {
    setSending(true);
    setError('');
    const res = await apiNotifications.sendDailyEmailNow(audience === 'me');
    setSending(false);
    if (res.error) {
      setError(res.error);
      return;
    }
    setResults(res.emails || []);
  };

  const people = count === null ? '' : ` (${count})`;
  const everyoneLabel = off ? `All your users${people}` : `Everyone who gets it${people}`;

  return (
    <Modal
      width='sm'
      open={open}
      handleClose={onClose}
      title={results ? 'Daily email sent' : 'Send the daily email now?'}
      loader={sending}
      backdropClickClose={!sending}
      actionButtons={
        <Box sx={{ display: 'flex', justifyContent: 'flex-end', gap: ds.space[3], p: `${ds.space[3]} ${ds.space[5]}` }}>
          {results ? (
            <DsButton id='daily-email-send-close' onClick={onClose}>
              Close
            </DsButton>
          ) : (
            <>
              <DsButton id='daily-email-send-cancel' tone='secondary' onClick={onClose} disabled={sending}>
                Cancel
              </DsButton>
              <DsButton id='daily-email-send-confirm' onClick={send} loading={sending}>
                Send now
              </DsButton>
            </>
          )}
        </Box>
      }
    >
      <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[4], padding: `${ds.space[4]} ${ds.space[5]}` }}>
        {results ? (
          <>
            <Box id='daily-email-send-results' sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[2] }}>
              {results.map((r) => (
                <Box key={r.report} sx={{ display: 'flex', alignItems: 'center', gap: ds.space[2], fontSize: ds.text.body }}>
                  <Box component='span' sx={{ minWidth: 120, color: ds.gray[700] }}>
                    {REPORT_NAME[r.report] || r.report}
                  </Box>
                  <Label text={STATUS[r.status]?.text || r.status} tone={STATUS[r.status]?.tone || 'neutral'} size='sm' textTransform='none' />
                  {r.reason && (
                    <Box component='span' sx={{ color: ds.gray[600] }}>
                      {r.reason}
                    </Box>
                  )}
                </Box>
              ))}
            </Box>
            <Typography sx={{ fontSize: ds.text.small, color: ds.gray[600] }}>
              Queued emails go out within a few minutes. Delivery history shows each one.
            </Typography>
          </>
        ) : (
          <>
            <Typography sx={{ fontSize: ds.text.body, color: ds.gray[600] }}>
              {off
                ? 'It covers the 24 hours up to now. The daily email stays off afterwards.'
                : `It covers the 24 hours up to now. The scheduled email still goes out ${nextSend}.`}
            </Typography>
            <Box sx={{ alignSelf: 'flex-start' }}>
              <ToggleGroup
                id='daily-email-send-audience'
                selection='single'
                ariaLabel='Send to'
                value={audience}
                options={[
                  { value: 'everyone', label: everyoneLabel },
                  { value: 'me', label: 'Only me' },
                ]}
                onChange={(value) => setAudience(value as Audience)}
              />
            </Box>
            {error && <Callout tone='critical' message={error} />}
          </>
        )}
      </Box>
    </Modal>
  );
};

export default SendDailyEmailModal;
