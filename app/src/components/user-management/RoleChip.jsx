import React from 'react';
import PropTypes from 'prop-types';
import { Box } from '@mui/material';
import Chip from '@ui/Chip';
import Tooltip from '@ui/Tooltip';
import { ds } from 'src/utils/colors';

// A role chip with an optional "+N" accounts badge — shared by AllUsers.jsx
// and UserGroup.jsx so both tabs render a role the same way. A role bound to
// several accounts renders once (chip + badge) instead of being repeated per
// account. Hovering the badge lists the account names; a role with no
// accountNames (tenant-wide) renders as a plain chip.
export default function RoleChip({ label, tone, accountNames, testId }) {
  return (
    <Box component='span' sx={{ display: 'inline-flex', alignItems: 'center', gap: ds.space[1] }}>
      <Chip variant='tag' size='xs' tone={tone}>
        {label}
      </Chip>
      {accountNames?.length > 0 && (
        <Tooltip
          title={
            <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[1], p: ds.space[1], maxHeight: 240, overflowY: 'auto' }}>
              {accountNames.map((name, index) => (
                <Box component='span' key={`${testId}-${index}`} sx={{ wordBreak: 'break-all' }}>
                  {name}
                </Box>
              ))}
            </Box>
          }
          arrow
        >
          <span data-testid={testId}>
            {/* Same tone as the role chip it's paired with — a gray badge next
                to a blue role chip read as unrelated to it. */}
            <Chip variant='count' size='xs' tone={tone}>
              +{accountNames.length}
            </Chip>
          </span>
        </Tooltip>
      )}
    </Box>
  );
}

RoleChip.propTypes = {
  label: PropTypes.string.isRequired,
  tone: PropTypes.string.isRequired,
  accountNames: PropTypes.arrayOf(PropTypes.string),
  testId: PropTypes.string.isRequired,
};
