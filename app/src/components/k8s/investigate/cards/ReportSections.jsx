import { Box } from '@mui/material';
import MarkDowns from '@shared/viewers/MarkDowns';
import { Accordion } from '@ui/Accordion';
import { Card } from '@ui/Card';
import { ds } from '@utils/colors';
import { splitAtNextSteps } from '@components/k8s/investigate/remediationLink';
import {
  rootCauseMarkdown,
  sectionIsHidden,
  sectionLabel,
  sectionStartsCollapsed,
  shortenCitations,
  splitReportSections,
} from '@utils/investigationReport';

const NEXT_STEPS_TITLE = /\bnext steps\b/i;
const CAUSALITY_TITLE = /causality chain/i;

// Inline code in the report reads as plain monospace: no border, the faintest fill.
const reportCodeSx = {
  '& p code, & ul li code, & ol li code': {
    border: 'none',
    margin: 0,
    padding: '0 var(--ds-space-0)',
    backgroundColor: 'var(--ds-background-200)',
  },
};

// ReportSections renders the investigation report as an answer followed by questions. The root cause sits in
// a box on top; "The short answer" and "Why did it happen?" are open; runbook steps, next steps, related
// alerts, affected components and history are folded questions the reader opens when they need them. The
// event summary is left out (the alert's panel shows the same facts). Section headers in the report are not
// changed; only how they are shown. Reports with fewer than three sections, or none of the foldable ones,
// render as one block, as before.
//
// remediationButton, when set, is the "made these runnable → Remediation" link. It sits on the Next Steps
// heading so it is visible while that section is folded, or at the top when the report has no Next Steps.
export default function ReportSections({ content, markdownSx, onLinkClick, remediationButton = null }) {
  const { preamble, sections } = splitReportSections(content);
  const remediationLine = remediationButton ? (
    <Box sx={{ my: 'var(--ds-space-2)' }} data-testid='investigation-remediation-link'>
      {remediationButton}
    </Box>
  ) : null;
  const foldable = sections.length >= 3 && sections.some((s) => sectionStartsCollapsed(s.title));

  if (!foldable) {
    if (!remediationLine) {
      return <MarkDowns data={content} sx={markdownSx} onLinkClick={onLinkClick} />;
    }
    const parts = splitAtNextSteps(content);
    return parts ? (
      <>
        {parts.before.trim() ? <MarkDowns data={parts.before} sx={markdownSx} onLinkClick={onLinkClick} /> : null}
        {remediationLine}
        <MarkDowns data={parts.after} sx={markdownSx} onLinkClick={onLinkClick} />
      </>
    ) : (
      <>
        {remediationLine}
        <MarkDowns data={content} sx={markdownSx} onLinkClick={onLinkClick} />
      </>
    );
  }

  const sx = { ...markdownSx, ...reportCodeSx };
  const shown = sections.filter((s) => !sectionIsHidden(s.title));
  const hasNextSteps = shown.some((s) => NEXT_STEPS_TITLE.test(s.title));
  const rootCause = rootCauseMarkdown(sections.find((s) => CAUSALITY_TITLE.test(s.title))?.body);
  const items = shown.map((s) => ({
    id: s.id,
    label: sectionLabel(s.title),
    // The line is a button inside the clickable heading: its click must not also fold the section.
    meta:
      remediationButton && NEXT_STEPS_TITLE.test(s.title) ? (
        <Box
          component='span'
          data-testid='investigation-remediation-link'
          onClick={(e) => e.stopPropagation()}
          onKeyDown={(e) => e.stopPropagation()}
        >
          {remediationButton}
        </Box>
      ) : undefined,
    body: <MarkDowns data={shortenCitations(s.body)} sx={sx} onLinkClick={onLinkClick} />,
  }));

  return (
    <Box data-testid='investigation-report-sections' sx={{ maxWidth: ds.space.mul(7, 16) }}>
      {remediationLine && !hasNextSteps ? remediationLine : null}
      {preamble.trim() ? <MarkDowns data={shortenCitations(preamble)} sx={sx} onLinkClick={onLinkClick} /> : null}
      {rootCause ? (
        <Card variant='tinted' tone='warning' size='sm' data-testid='investigation-root-cause' sx={{ mb: 'var(--ds-space-3)' }}>
          <MarkDowns
            data={`**Root cause:** ${shortenCitations(rootCause)}`}
            sx={{ ...sx, '& p:last-child': { marginBottom: 0 } }}
            onLinkClick={onLinkClick}
          />
        </Card>
      ) : null}
      {/* Keyed on the section headings: a report with other sections opens with the default folds, while new
          text under the same headings keeps what the reader opened. */}
      <Accordion
        key={shown.map((s) => s.title).join('\n')}
        selection='multi'
        density='sm'
        variant='quiet'
        items={items}
        defaultExpandedIds={shown.filter((s) => !sectionStartsCollapsed(s.title)).map((s) => s.id)}
      />
    </Box>
  );
}
