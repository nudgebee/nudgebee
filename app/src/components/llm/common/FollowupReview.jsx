import React from 'react';
import PropTypes from 'prop-types';
import { Box } from '@mui/material';
import { Callout } from '@ui/Callout';
import { ds } from '@utils/colors';

const LABEL = "Assistant's assessment — may be wrong";
const IRREVERSIBLE = "Can't be undone";
const PRIOR_STATE_WARNING = 'The previous value was not checked — confirm it before approving.';

const Line = ({ term, children, testId }) => (
  <Box data-testid={testId} sx={{ fontSize: 'var(--ds-text-small)', color: 'var(--ds-gray-700)', wordBreak: 'break-word' }}>
    <Box component='span' sx={{ fontWeight: 'var(--ds-font-weight-medium)' }}>
      {term}
    </Box>
    {children ? <>: {children}</> : null}
  </Box>
);

Line.propTypes = {
  term: PropTypes.string.isRequired,
  children: PropTypes.node,
  testId: PropTypes.string,
};

const UndoText = ({ text }) => (
  <Box component='code' sx={{ fontFamily: ds.font.mono, fontSize: 'var(--ds-text-small)' }}>
    {text}
  </Box>
);

UndoText.propTypes = {
  text: PropTypes.string.isRequired,
};

/**
 * The model's review of a write it asks to approve — what the change affects and how
 * to undo it (see followupRecord `reviewOf`). Model-written, so it is labelled as such.
 * Renders nothing when there is no review or it says nothing.
 */
const FollowupReview = ({ review, sx }) => {
  if (!review) {
    return null;
  }
  const { impact, undo, reversible, priorStateSeen } = review;
  const irreversible = reversible === 'no';
  if (!impact && !undo && !irreversible && priorStateSeen) {
    return null;
  }
  return (
    <Box data-testid='followup-review' sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[1], ...sx }}>
      <Box sx={{ fontSize: 'var(--ds-text-caption)', color: 'var(--ds-gray-600)' }}>{LABEL}</Box>
      {impact && <Line term='Affects'>{impact}</Line>}
      {irreversible ? (
        // For a change that can't be undone, `undo` holds the reason in words, not a command.
        <Line term={IRREVERSIBLE} testId='followup-review-irreversible'>
          {undo || null}
        </Line>
      ) : (
        undo && (
          <Line term='Undo'>
            <UndoText text={undo} />
          </Line>
        )
      )}
      {!priorStateSeen && <Callout tone='warning' message={PRIOR_STATE_WARNING} data-testid='followup-review-prior-state' />}
    </Box>
  );
};

FollowupReview.propTypes = {
  review: PropTypes.shape({
    impact: PropTypes.string,
    undo: PropTypes.string,
    reversible: PropTypes.oneOf(['yes', 'no', 'unknown']),
    priorStateSeen: PropTypes.bool,
  }),
  sx: PropTypes.object,
};

export default FollowupReview;
