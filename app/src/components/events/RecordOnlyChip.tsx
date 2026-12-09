import Chip from '@ui/Chip';
import Tooltip from '@ui/Tooltip';
import { RECORD_ONLY_TEXT, isRecordOnlyEvent } from '@components/k8s/investigate/sidebarLabels';

/** Marks an event row whose alert had already ended when first read, so nobody was told. */
const RecordOnlyChip = ({ event }: { event: { source?: string; labels?: unknown } }) => {
  if (!isRecordOnlyEvent(event)) return null;
  return (
    <Tooltip title={RECORD_ONLY_TEXT}>
      <span>
        <Chip variant='tag' tone='neutral' size='xs' data-testid='record-only-chip'>
          NOT NOTIFIED
        </Chip>
      </span>
    </Tooltip>
  );
};

export default RecordOnlyChip;
