import { useState } from 'react';
import PropTypes from 'prop-types';
import { Box, Typography } from '@mui/material';
import { Button } from '@ui/Button';
import { Modal } from '@ui/Modal';
import { ds } from '@utils/colors';

// The frame is the security boundary for markup nobody here wrote (an alert
// email can come from anyone who can mail the polled inbox):
//   - sandbox without allow-scripts, allow-forms or allow-same-origin: no script
//     runs, no form submits, and the document cannot reach this page.
//   - allow-popups(-to-escape-sandbox) only so a link can open in a new tab,
//     outside the app, the way a mail client opens it.
export const HTML_EVIDENCE_SANDBOX = 'allow-popups allow-popups-to-escape-sandbox';

// Only what the email itself carries is allowed to load: inline styles and
// embedded (data:) images and fonts. Remote images, stylesheets, frames and
// plugins are refused, so opening a card never contacts another server.
export const HTML_EVIDENCE_POLICY = "default-src 'none'; img-src data:; style-src 'unsafe-inline'; font-src data:";

// A doctype may follow comments or an XML declaration (saved and exported mail
// often starts with one) and still set the rendering mode, so those are skipped.
// A comment's body stops at its first "-->": letting it run on to a later one
// gives a long run of comments exponentially many readings (ReDoS).
const DOCTYPE = /^(?:\s*(?:<!--(?:(?!-->)[\s\S])*-->|<\?xml[^>]*>))*\s*<!doctype[^>]*>/i;

// buildHtmlEvidenceDocument returns the srcdoc for one card: the email as sent,
// with the policy in front of it. Nothing in the email is rewritten, because
// sanitizing strips the Outlook markup and <style> the card exists to show.
//
// The prefix goes right after the email's own doctype when it has one, so the
// email keeps the rendering mode it was written for, and before everything
// else, because a policy <meta> only covers what comes after it.
export function buildHtmlEvidenceDocument(html) {
  const prefix =
    `<meta http-equiv="Content-Security-Policy" content="${HTML_EVIDENCE_POLICY}">` +
    // A link that opens the sender's site must not tell it which event page it came from.
    '<meta name="referrer" content="no-referrer">' +
    // The policy governs loads, not DNS: without this a <link rel=dns-prefetch>
    // in the email could still look up a tracking host when the card opens.
    '<meta http-equiv="x-dns-prefetch-control" content="off">' +
    '<meta name="color-scheme" content="light">' +
    '<base target="_blank">' +
    // Emails are written for a white page; without this one sits on the app's
    // dark background in dark mode. The email's own styles still override it.
    '<style>html{background:#ffffff}</style>'; // ds-allow: email content is designed for a white page in either app theme
  const doctype = html.match(DOCTYPE);
  if (doctype) {
    return doctype[0] + prefix + html.slice(doctype[0].length);
  }
  return prefix + html;
}

const HtmlEvidenceFrame = ({ html, title }) => {
  const [expanded, setExpanded] = useState(false);
  const srcDoc = buildHtmlEvidenceDocument(html);

  return (
    <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[2], p: ds.space[4] }}>
      <Box sx={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: ds.space[3], flexWrap: 'wrap' }}>
        <Typography sx={{ fontSize: ds.text.small, color: ds.gray[600] }}>
          Shown as sent. Scripts and outside images never load; links open in a new tab.
        </Typography>
        <Button tone='secondary' size='xs' onClick={() => setExpanded(true)} data-testid='html-evidence-expand-btn'>
          Expand
        </Button>
      </Box>
      <Box
        component='iframe'
        title={title}
        sandbox={HTML_EVIDENCE_SANDBOX}
        srcDoc={srcDoc}
        data-testid='html-evidence-frame'
        sx={{ width: '100%', height: 480, border: `1px solid ${ds.gray[300]}`, borderRadius: ds.radius.md, display: 'block' }}
      />
      <Modal open={expanded} handleClose={() => setExpanded(false)} title={title} width='xl'>
        {expanded && (
          <Box
            component='iframe'
            title={`${title}, full size`}
            sandbox={HTML_EVIDENCE_SANDBOX}
            srcDoc={srcDoc}
            data-testid='html-evidence-frame-expanded'
            sx={{ width: '100%', height: '75vh', border: 0, display: 'block' }}
          />
        )}
      </Modal>
    </Box>
  );
};

HtmlEvidenceFrame.propTypes = {
  html: PropTypes.string.isRequired,
  title: PropTypes.string.isRequired,
};

export default HtmlEvidenceFrame;
