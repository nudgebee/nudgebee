import { useEffect, useRef, useState } from 'react';
import PropTypes from 'prop-types';
import { Typography } from '@mui/material';
import Tooltip from '@ui/Tooltip';

// How much of the end always stays visible. Long enough for the part that tells sibling
// names apart, an environment or region suffix such as "Mancalcs-PoC-AWS".
const DEFAULT_TAIL_CHARS = 15;

/**
 * The two halves of a middle-cut label, for a parent that is `display: flex`, `min-width: 0`
 * and `white-space: pre` (`pre`, not `nowrap`: each half is its own line, so a space at the
 * cut would be dropped). The head comes first, so `parent.firstChild` is the element to read
 * for "is it cut" (`scrollWidth > clientWidth`).
 */
export const MiddleEllipsisParts = ({ text, tailChars = DEFAULT_TAIL_CHARS, headRef }) => {
  // At most half the text, so a short name that still overflows keeps its start as well.
  const tailLength = Math.min(tailChars, Math.floor(text.length / 2));
  return (
    <>
      <span ref={headRef} style={{ overflow: 'hidden', textOverflow: 'ellipsis' }}>
        {text.slice(0, text.length - tailLength)}
      </span>
      <span style={{ flexShrink: 0 }}>{text.slice(text.length - tailLength)}</span>
    </>
  );
};

MiddleEllipsisParts.propTypes = {
  text: PropTypes.string.isRequired,
  tailChars: PropTypes.number,
  headRef: PropTypes.oneOfType([PropTypes.func, PropTypes.object]),
};

/**
 * Single-line text that, when it does not fit, cuts the middle instead of the end:
 * "1118053-WIPRO…ancalcs-PoC-AWS". For lists of names that share a long prefix, where an
 * end ellipsis leaves every row reading the same.
 *
 * The last `tailChars` characters never shrink; the head gives up width first and ends in
 * the ellipsis, so the cut follows the container's width with no measuring. The full text
 * stays in the DOM, so find-in-page, copy and textContent still see all of it, and in a
 * tooltip shown only while the text is cut.
 */
const MiddleEllipsisText = ({ value, tailChars = DEFAULT_TAIL_CHARS, placement = 'top', sx = {} }) => {
  const text = value == null ? '' : String(value);
  const headRef = useRef(null);
  const [truncated, setTruncated] = useState(false);

  useEffect(() => {
    const el = headRef.current;
    if (!el) {
      return undefined;
    }
    const check = () => setTruncated(el.scrollWidth > el.clientWidth);
    check();
    const observer = new ResizeObserver(check);
    observer.observe(el);
    return () => observer.disconnect();
  }, [text]);

  return (
    <Tooltip title={text} placement={placement} disableHoverListener={!truncated} disableFocusListener={!truncated} disableTouchListener={!truncated}>
      <Typography
        component='span'
        sx={{
          display: 'flex',
          minWidth: 0,
          whiteSpace: 'pre',
          fontSize: 'var(--ds-text-body)',
          fontWeight: 'var(--ds-font-weight-regular)',
          color: 'var(--ds-gray-700)',
          ...sx,
        }}
      >
        <MiddleEllipsisParts text={text} tailChars={tailChars} headRef={headRef} />
      </Typography>
    </Tooltip>
  );
};

MiddleEllipsisText.propTypes = {
  value: PropTypes.oneOfType([PropTypes.string, PropTypes.number]),
  tailChars: PropTypes.number,
  placement: PropTypes.string,
  sx: PropTypes.object,
};

export default MiddleEllipsisText;
