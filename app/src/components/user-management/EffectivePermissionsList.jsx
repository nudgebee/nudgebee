import React, { useMemo, useState } from 'react';
import PropTypes from 'prop-types';
import { Box } from '@mui/material';
import Text from '@shared/format/Text';
import Chip from '@ui/Chip';
import SearchInput from '@ui/SearchInput';
import Divider from '@ui/Divider';

// Below this many module rows, a search box is more chrome than it's worth —
// the list is short enough to scan directly.
const SEARCH_THRESHOLD = 8;

// Not imported from PermissionMatrix.jsx's CLASSES: that module's import graph
// pulls in the integration-provider catalog (eager top-level evaluation), far
// more than this ordering needs.
const CLASS_ORDER = ['Read', 'Write', 'Execute'];

// Groups a flat set of "<module>:<class>" grant keys (e.g. a user's or
// group's effective permissions) into one row per module, classes in Read /
// Write / Execute order. Shared by AllUsers.jsx and UserGroup.jsx so both
// tabs render the same shape.
export function groupEffectivePermissions(keys) {
  const byModule = new Map();
  for (const key of keys) {
    const [module, cls] = key.split(':');
    if (!byModule.has(module)) byModule.set(module, new Set());
    byModule.get(module).add(cls);
  }
  return [...byModule.entries()]
    .map(([module, classes]) => ({ module, classes: CLASS_ORDER.filter((c) => classes.has(c)) }))
    .sort((a, b) => a.module.localeCompare(b.module));
}

// Renders grouped effective permissions as a searchable list: a module-name
// filter above a scrollable list of rows (module label on the left, a
// Read/Write/Execute chip per class the module is held under, on the right).
// Self-contained: owns its own search state and scroll region so callers
// just drop it into a tooltip. `formatLabel` lets a caller show a prettier
// name (e.g. formatModuleName's "AI Gateway") while still matching on and
// keying by the raw module — defaults to the raw module itself.
export default function EffectivePermissionsList({ permissions, formatLabel = (module) => module }) {
  const [search, setSearch] = useState('');

  const filtered = useMemo(() => {
    const q = search.trim().toLowerCase();
    if (!q) return permissions;
    return permissions.filter(({ module }) => module.toLowerCase().includes(q) || formatLabel(module).toLowerCase().includes(q));
  }, [permissions, search, formatLabel]);

  return (
    <Box sx={{ display: 'flex', flexDirection: 'column', gap: 'var(--ds-space-2)' }}>
      {permissions.length > SEARCH_THRESHOLD ? (
        <SearchInput
          id='effective-permissions-search'
          value={search}
          onChange={setSearch}
          onClear={() => setSearch('')}
          label='Search permissions'
          minWidth='100%'
          maxWidth='100%'
        />
      ) : (
        // No search box to separate the tooltip's title from the list —
        // a plain rule does that job instead.
        <Divider sx={{ marginTop: 0, marginBottom: 0 }} />
      )}
      <Box sx={{ maxHeight: '220px', overflowY: 'auto', display: 'flex', flexDirection: 'column', gap: 'var(--ds-space-1)' }}>
        {filtered.length === 0 ? (
          <Text value={`No permissions match "${search.trim()}".`} secondaryText />
        ) : (
          filtered.map(({ module, classes }) => (
            <Box key={module} sx={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 'var(--ds-space-2)' }}>
              <Text value={formatLabel(module)} showAutoEllipsis />
              <Box sx={{ display: 'flex', alignItems: 'center', gap: 'var(--ds-space-1)', flexShrink: 0 }}>
                {classes.map((cls) => (
                  <Chip key={cls} variant='tag' size='xs' tone='neutral'>
                    {cls}
                  </Chip>
                ))}
              </Box>
            </Box>
          ))
        )}
      </Box>
    </Box>
  );
}

EffectivePermissionsList.propTypes = {
  permissions: PropTypes.arrayOf(
    PropTypes.shape({
      module: PropTypes.string.isRequired,
      classes: PropTypes.arrayOf(PropTypes.string).isRequired,
    })
  ).isRequired,
  formatLabel: PropTypes.func,
};
