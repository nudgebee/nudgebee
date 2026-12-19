import React from 'react';
import { useRouter } from 'next/router';
import { Box } from '@mui/material';
import CallMergeIcon from '@mui/icons-material/CallMerge';
import ConfirmationNumberOutlinedIcon from '@mui/icons-material/ConfirmationNumberOutlined';
import ScheduleOutlinedIcon from '@mui/icons-material/ScheduleOutlined';
import { Button } from '@ui/Button';
import { ds } from '@utils/colors';
import type { FixInProgress } from './fixInProgress';

interface Props {
  fix: FixInProgress;
  id?: string;
}

const tooltipText = (fix: FixInProgress) => `Fix in progress: ${fix.label}. Click to open.`;

// Same icons the PR link and the row menu's "Create ticket" use; a clock for
// anything else that is running.
const KindIcon = ({ kind }: { kind: FixInProgress['kind'] }) => {
  const sx = { fontSize: 16, color: ds.amber[600] };
  if (kind === 'pullRequest') return <CallMergeIcon sx={sx} />;
  if (kind === 'ticket') return <ConfirmationNumberOutlinedIcon sx={sx} />;
  return <ScheduleOutlinedIcon sx={sx} />;
};

// Opens the pull request or ticket in a new tab, or the Resolutions row in place.
const useOpenFix = (fix: FixInProgress) => {
  const router = useRouter();
  return (e: React.MouseEvent) => {
    e.stopPropagation();
    if (fix.external) {
      window.open(fix.href, '_blank', 'noopener,noreferrer');
    } else {
      router.push(fix.href);
    }
  };
};

// Takes the apply icon's place in an icon-only action column. Its tooltip names
// the running fix.
export function FixInProgressIcon({ fix, id }: Props) {
  const open = useOpenFix(fix);
  return (
    <Button
      tone='ghost'
      size='xs'
      composition='icon-only'
      icon={<KindIcon kind={fix.kind} />}
      aria-label={tooltipText(fix)}
      tooltip={tooltipText(fix)}
      onClick={open}
      id={id}
    />
  );
}

// The rendered width of an xs "Optimize" button with its arrow tile, so the
// marker takes exactly the place of the action it replaces.
const ACTION_BUTTON_WIDTH = '84px';

// Takes a text action's place (a "Review sizing" link, an "Optimize" button) at
// the same size: the fix's icon and number, the full name in the tooltip.
export function FixInProgressChip({ fix, id }: Props) {
  const open = useOpenFix(fix);
  return (
    // The tooltip wraps the button in a span; both stretch to the box.
    <Box sx={{ display: 'inline-flex', minWidth: ACTION_BUTTON_WIDTH, '& > *, & button': { flex: '1 1 auto', width: '100%' } }}>
      <Button
        tone='secondary'
        size='xs'
        fullWidth
        icon={<KindIcon kind={fix.kind} />}
        tooltip={tooltipText(fix)}
        aria-label={tooltipText(fix)}
        onClick={open}
        id={id}
      >
        {fix.short}
      </Button>
    </Box>
  );
}
