import {
  reportContainsInvestigation,
  rootCauseMarkdown,
  sectionIsHidden,
  sectionLabel,
  sectionStartsCollapsed,
  shortenCitations,
  splitReportSections,
} from '@utils/investigationReport';

// #38925: the Root Cause report is assembled from the investigation and opens with it verbatim, so
// the Investigation section would otherwise render the same text a second time.
describe('reportContainsInvestigation', () => {
  const investigation = '### Causality Chain\n- Root Cause: OOMKilled.';

  it('recognises a report that opens with the investigation and adds sections after it', () => {
    const report = `${investigation}\n\n### Affected Components\n- **Namespace:** \`nudgebee\``;

    expect(reportContainsInvestigation(report, investigation)).toBe(true);
  });

  it('ignores surrounding whitespace on either side', () => {
    expect(reportContainsInvestigation(`\n  ${investigation}\n\n### More\n- x`, `${investigation}\n `)).toBe(true);
  });

  it('keeps both sections when the report is a separate rewrite', () => {
    expect(reportContainsInvestigation('Full write-up: OOMKilled after a limit regression.', investigation)).toBe(false);
  });

  it('keeps both sections while the report is still pending', () => {
    expect(reportContainsInvestigation('', investigation)).toBe(false);
    expect(reportContainsInvestigation(null, investigation)).toBe(false);
  });

  it('is false when there is no investigation to fold away', () => {
    expect(reportContainsInvestigation('Some report.', '')).toBe(false);
    expect(reportContainsInvestigation('Some report.', null)).toBe(false);
    expect(reportContainsInvestigation('Some report.', '   ')).toBe(false);
  });
});

const REPORT = [
  '**Related Event:** abc',
  '',
  '### 📝 Event Summary',
  '- **Title:** Collector High Latency',
  '',
  '### 🔍 Quick Investigation',
  '- **Hurting now:** Yes.',
  '',
  '```text',
  '### not a heading',
  '```',
  '',
  '### Causality Chain (Root Cause)',
  '- **Symptom:** p95 4.9s [Shell Execute - E8](#task-E8).',
  '- **Root Cause:** Synchronous CLI calls in `/v1/cloud/execute_cli` block handlers [Kubectl Execute - E13](#task-E13), [Kubectl Execute - E14](#task-E14).',
  '',
  '#### Detail',
  'kept in the chain',
  '',
  '### 🧭 Next Steps',
  '1. Decouple CLI calls.',
].join('\n');

describe('splitReportSections', () => {
  it('splits on the top section level and keeps fenced and deeper headings in the body', () => {
    const { preamble, sections } = splitReportSections(REPORT);
    expect(preamble.trim()).toBe('**Related Event:** abc');
    expect(sections.map((s) => s.title)).toEqual(['📝 Event Summary', '🔍 Quick Investigation', 'Causality Chain (Root Cause)', '🧭 Next Steps']);
    expect(sections[1].body).toContain('### not a heading');
    expect(sections[2].body).toContain('#### Detail');
    expect(sections[3].body.trim()).toBe('1. Decouple CLI calls.');
  });

  it('splits on ## when the report is built from ## sections, leaving ### inside its section', () => {
    const { sections } = splitReportSections('## Root Cause\ntext\n### Sub\nmore\n## Next Steps\n- a\n## History\n- b');
    expect(sections.map((s) => s.title)).toEqual(['Root Cause', 'Next Steps', 'History']);
    expect(sections[0].body).toContain('### Sub');
  });

  it('keeps splitting on ### when a single ## title sits above them', () => {
    const { preamble, sections } = splitReportSections('## Investigation Report\n### A\n- a\n### B\n- b\n### C\n- c');
    expect(preamble).toBe('## Investigation Report');
    expect(sections.map((s) => s.title)).toEqual(['A', 'B', 'C']);
  });

  it('keeps a trailing # that is part of the title and drops a closing run of #s', () => {
    const { sections } = splitReportSections('### Impact on C#\nx\n### Next Steps ###\ny\r\n### Issue #123\r\nz');
    expect(sections.map((s) => s.title)).toEqual(['Impact on C#', 'Next Steps', 'Issue #123']);
  });

  it('returns the whole text as preamble when there are no headings', () => {
    expect(splitReportSections('just prose')).toEqual({ preamble: 'just prose', sections: [] });
    expect(splitReportSections(null)).toEqual({ preamble: '', sections: [] });
  });
});

describe('section views', () => {
  it('folds the follow-up sections and keeps the short answer, the why and findings open', () => {
    for (const t of [
      '📖 Runbook Steps',
      '💡 Recommended Data Retrieval',
      '🧭 Next Steps',
      'Related Alerts Check',
      'Affected Components',
      'Code Impact',
      'Historical Pattern',
    ]) {
      expect(sectionStartsCollapsed(t)).toBe(true);
    }
    for (const t of ['🔍 Quick Investigation', 'Causality Chain (Root Cause)', '📋 Findings', 'Something new', '📝 Event Summary']) {
      expect(sectionStartsCollapsed(t)).toBe(false);
    }
  });

  it('hides only the event summary', () => {
    expect(sectionIsHidden('📝 Event Summary')).toBe(true);
    expect(sectionIsHidden('🔍 Quick Investigation')).toBe(false);
    expect(sectionIsHidden('Something new')).toBe(false);
  });

  it('shows each canonical section as the question it answers, and other headings without their emoji', () => {
    expect(sectionLabel('🔍 Quick Investigation')).toBe('The short answer');
    expect(sectionLabel('Causality Chain (Root Cause)')).toBe('Why did it happen?');
    expect(sectionLabel('📖 Runbook Steps')).toBe('What did the runbook check?');
    expect(sectionLabel('🧭 Next Steps')).toBe('What should we do?');
    expect(sectionLabel('Related Alerts Check')).toBe('What else fired around then?');
    expect(sectionLabel('Affected Components')).toBe("What's affected?");
    expect(sectionLabel('Historical Pattern')).toBe('Has this happened before?');
    expect(sectionLabel('⚠️ Something new')).toBe('Something new');
  });
});

describe('rootCauseMarkdown', () => {
  it('returns the Root Cause line without its label, keeping its markdown and citations', () => {
    const { sections } = splitReportSections(REPORT);
    expect(rootCauseMarkdown(sections[2].body)).toBe(
      'Synchronous CLI calls in `/v1/cloud/execute_cli` block handlers [Kubectl Execute - E13](#task-E13), [Kubectl Execute - E14](#task-E14).'
    );
  });

  it('accepts the colon outside the bold and a numbered line, and ignores lines that only mention root cause', () => {
    expect(rootCauseMarkdown('- **Root Cause**: Disk full.')).toBe('Disk full.');
    expect(rootCauseMarkdown('5. **Root Cause:** Disk full.')).toBe('Disk full.');
    expect(rootCauseMarkdown('Root cause analysis was not possible.')).toBe('');
    expect(rootCauseMarkdown('')).toBe('');
  });
});

describe('shortenCitations', () => {
  it('turns an evidence link into a short chip that keeps its target and shows the full name on hover', () => {
    expect(shortenCitations('slow [Kubectl Execute - E14](#task-abc-1), [Shell Execute - E8](#task-E8).')).toBe(
      'slow [E14](#task-abc-1 "Kubectl Execute - E14"), [E8](#task-E8 "Shell Execute - E8").'
    );
  });

  it('leaves other links alone', () => {
    const text = '[Deployment was changed](#event-1) and [docs](https://example.com/a - E1)';
    expect(shortenCitations(text)).toBe(text);
  });
});
