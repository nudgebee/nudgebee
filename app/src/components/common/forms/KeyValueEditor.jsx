import { Box, Typography } from '@mui/material';
import PropTypes from 'prop-types';
import { Button } from '@ui/Button';
import { Input } from '@ui/Input';
import { ds } from 'src/utils/colors';

// Key/value rows: a node's labels, a map property such as annotations, or a
// container tool's environment variables. Each row is { k, v }. Disabled, the
// rows are read-only and can't be added or removed.
const KeyValueEditor = ({ title, addLabel, rows, onChange, disabled = false }) => {
  const update = (i, field) => (next) => onChange(rows.map((l, j) => (j === i ? { ...l, [field]: next } : l)));
  return (
    <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[2] }}>
      <Typography sx={{ fontSize: ds.text.small, fontWeight: ds.weight.medium, color: ds.gray[500] }}>{title}</Typography>
      {rows.map((l, i) => (
        <Box key={i} sx={{ display: 'flex', gap: ds.space[2], alignItems: 'center' }}>
          <Box sx={{ flex: '1 1 0', minWidth: 0 }}>
            <Input size='sm' value={l.k} onChange={update(i, 'k')} placeholder='key' disabled={disabled} />
          </Box>
          <Box sx={{ flex: '1 1 0', minWidth: 0 }}>
            <Input size='sm' value={l.v} onChange={update(i, 'v')} placeholder='value' disabled={disabled} />
          </Box>
          <Button tone='ghost' size='xs' onClick={() => onChange(rows.filter((_, j) => j !== i))} disabled={disabled}>
            Remove
          </Button>
        </Box>
      ))}
      <Box>
        <Button tone='secondary' size='xs' onClick={() => onChange([...rows, { k: '', v: '' }])} disabled={disabled}>
          {addLabel}
        </Button>
      </Box>
    </Box>
  );
};

KeyValueEditor.propTypes = {
  title: PropTypes.string.isRequired,
  addLabel: PropTypes.string.isRequired,
  rows: PropTypes.array.isRequired,
  onChange: PropTypes.func.isRequired,
  disabled: PropTypes.bool,
};

export default KeyValueEditor;
