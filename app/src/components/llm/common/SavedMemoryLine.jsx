import React from 'react';
import PropTypes from 'prop-types';
import { Box, Typography } from '@mui/material';
import { Button } from '@ui/Button';
import { toast } from '@ui/Toast';
import { ds } from '@utils/colors';
import { memoryDeleteSaved } from '@api1/memory';

const UNDOABLE_LAYERS = ['preference', 'team_knowledge', 'decision', 'playbook'];

/** The memories an answer saved, from its metadata (`memory_saved`); [] when none. */
export const parseSavedMemories = (metadata) => {
  let parsed = metadata;
  if (typeof parsed === 'string') {
    try {
      parsed = JSON.parse(parsed);
    } catch {
      return [];
    }
  }
  const notes = parsed?.memory_saved;
  return Array.isArray(notes) ? notes.filter((n) => n?.description) : [];
};

/** "Saved to memory: … · Undo" under an answer, one line per memory it saved. */
const SavedMemoryLine = ({ metadata, messageId }) => {
  const notes = React.useMemo(() => parseSavedMemories(metadata), [metadata]);
  const [removed, setRemoved] = React.useState({});
  const [busy, setBusy] = React.useState({});
  if (notes.length === 0) {
    return null;
  }

  const undo = async (note, i) => {
    setBusy((prev) => ({ ...prev, [i]: true }));
    try {
      const { data, errors } = await memoryDeleteSaved({ messageId, layer: note.layer, description: note.description });
      if (errors && errors.length) {
        toast.error('Could not undo. Try again, or remove it in b-Cortex.');
        return;
      }
      if (!data?.removed) {
        toast.info('Nothing to remove. It may already be gone, or it was in memory before this answer. You can check in b-Cortex.');
        return;
      }
      setRemoved((prev) => ({ ...prev, [i]: true }));
    } catch {
      toast.error('Could not undo. Try again, or remove it in b-Cortex.');
    } finally {
      setBusy((prev) => ({ ...prev, [i]: false }));
    }
  };

  return (
    <Box data-testid='saved-memory-line' sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[1], mt: ds.space[2] }}>
      {notes.map((note, i) => {
        const isRemoved = removed[i] || note.removed === true;
        const label = isRemoved ? 'Removed from memory' : note.op === 'update' ? 'Updated memory' : 'Saved to memory';
        const canUndo = note.op === 'add' && UNDOABLE_LAYERS.includes(note.layer) && !isRemoved && !!messageId;
        return (
          <Box key={`${note.layer}-${i}`} sx={{ display: 'flex', alignItems: 'center', gap: ds.space[2], flexWrap: 'wrap' }}>
            <Typography sx={{ fontSize: 'var(--ds-text-caption)', color: 'var(--ds-gray-500)', fontFamily: ds.font.sans, overflowWrap: 'anywhere' }}>
              {label}: “{note.description}”
            </Typography>
            {canUndo ? (
              <Button tone='link' size='xs' disabled={!!busy[i]} onClick={() => undo(note, i)} data-testid='saved-memory-undo'>
                Undo
              </Button>
            ) : null}
          </Box>
        );
      })}
    </Box>
  );
};

SavedMemoryLine.propTypes = {
  metadata: PropTypes.oneOfType([PropTypes.string, PropTypes.object]),
  messageId: PropTypes.string,
};

export default SavedMemoryLine;
