// #38925: the Root Cause report (`detailed_response`) is assembled from the investigation and opens
// with it verbatim, then appends the affected components, code findings and firing history. Any
// surface that renders both the report and the investigation would therefore print the same text
// twice.
//
// This is a cross-service contract, not a component detail: the Go composer produces the shape, the
// Slack poster trims the same prefix before its closing message, and the investigate view and the
// remediation panel both ask this question. It lives here so those callers cannot drift apart.
//
// Returns false while the report is still being produced, and for older analyses where the report
// was a separate rewrite rather than an assembly — in both cases the two texts genuinely differ and
// both are worth showing.
export function reportContainsInvestigation(report?: string | null, investigation?: string | null): boolean {
  const text = (investigation || '').trim();
  return !!text && (report || '').trim().startsWith(text);
}

export interface ReportSection {
  id: string;
  /** Heading text without the leading #s, as the report wrote it ("🧭 Next Steps"). */
  title: string;
  /** Markdown under the heading, up to the next heading of the same level. */
  body: string;
}

// An optional closing run of #s counts only after a space (CommonMark), so `### Impact on C#` keeps its #.
const HEADING_LINE = /^(#{2,3})[^\S\n]+(.+?)(?:[^\S\n]+#+)?[^\S\n]*$/;
const FENCE_LINE = /^\s*(```|~~~)/;

// splitReportSections cuts a report into the text before its first section heading and one entry per
// section. It splits on `###`, the event investigation format, unless the report is built from `##`
// sections (three or more of them, as older reports were), so a `###` inside a `##` section stays in that
// section's body. A lone `##` title above `###` sections does not change the level. Headings inside fenced
// code blocks are not headings.
export function splitReportSections(markdown?: string | null): { preamble: string; sections: ReportSection[] } {
  const lines = (markdown || '').split('\n');
  let inFence = false;
  const headings: { index: number; level: number; title: string }[] = [];
  lines.forEach((line, index) => {
    if (FENCE_LINE.test(line)) {
      inFence = !inFence;
      return;
    }
    const m = inFence ? null : HEADING_LINE.exec(line);
    if (m) {
      headings.push({ index, level: m[1].length, title: m[2] });
    }
  });
  const level = headings.filter((h) => h.level === 2).length >= 3 ? 2 : 3;
  const top = headings.filter((h) => h.level === level);
  if (top.length === 0) {
    return { preamble: markdown || '', sections: [] };
  }
  const sections = top.map((h, i) => ({
    id: `section-${i}`,
    title: h.title,
    body: lines.slice(h.index + 1, i + 1 < top.length ? top[i + 1].index : lines.length).join('\n'),
  }));
  return { preamble: lines.slice(0, top[0].index).join('\n'), sections };
}

// How each canonical section of the investigation report reads on screen. The report keeps its fixed headers
// (the event investigation prompt and llm-server event_detailed_response.go write them, and other features
// parse them); the screen asks the question each section answers instead. The short answer and the "why" are
// the answer itself and stay open; the rest are follow-up questions a reader opens when they need them. The
// event summary repeats the alert's own panel and is not shown.
const SECTION_VIEWS: { match: RegExp; question: string; open?: boolean; hidden?: boolean }[] = [
  { match: /event summary/i, question: 'Event summary', hidden: true },
  { match: /quick investigation/i, question: 'The short answer', open: true },
  { match: /causality chain/i, question: 'Why did it happen?', open: true },
  { match: /findings/i, question: 'What did we find?', open: true },
  { match: /runbook steps/i, question: 'What did the runbook check?' },
  { match: /recommended data retrieval/i, question: 'What data would help?' },
  { match: /next steps/i, question: 'What should we do?' },
  { match: /related alerts/i, question: 'What else fired around then?' },
  { match: /affected components/i, question: "What's affected?" },
  { match: /code impact/i, question: 'What code is involved?' },
  { match: /historical pattern/i, question: 'Has this happened before?' },
];

const sectionView = (title: string) => SECTION_VIEWS.find((v) => v.match.test(title));

// A leading emoji (and its variation selector) in a heading the report wrote.
const LEADING_EMOJI = /^(?:\p{Extended_Pictographic}️?\s*)+/u;

/** The heading to show: the section's question, or the report's own heading without its emoji. */
export function sectionLabel(title: string): string {
  return sectionView(title)?.question ?? title.replace(LEADING_EMOJI, '').trim();
}

/** Whether the section is one of the canonical ones that start folded. Unrecognised sections stay open. */
export function sectionStartsCollapsed(title: string): boolean {
  const view = sectionView(title);
  return !!view && !view.open && !view.hidden;
}

/** Whether the section is left out of the folded view. */
export function sectionIsHidden(title: string): boolean {
  return !!sectionView(title)?.hidden;
}

const ROOT_CAUSE_PREFIX = /^\s*(?:[-*]\s+|\d+\.\s+)?(?:\*\*)?root cause(?::\*\*|\*\*:|:)\s*/i;

// rootCauseMarkdown is the Causality Chain's "Root Cause:" line without its label, as markdown, so it can be
// shown on its own above the report. '' when the section has no such line.
export function rootCauseMarkdown(body?: string | null): string {
  const line = (body || '').split('\n').find((l) => ROOT_CAUSE_PREFIX.test(l));
  return line ? line.replace(ROOT_CAUSE_PREFIX, '').trim() : '';
}

// shortenCitations turns an evidence link `[Kubectl Execute - E14](#task-…)` into `[E14](#task-… "Kubectl
// Execute - E14")`: a short chip whose full name shows on hover. Citations are resolved by their href, so the
// link keeps working.
export function shortenCitations(markdown?: string | null): string {
  return (markdown || '').replace(
    /\[([^\]\n]*?)\s+-\s+(E\d+)\]\((#task-[^)\s]+)\)/g,
    (_, tool: string, step: string, href: string) => `[${step}](${href} "${`${tool} - ${step}`.replace(/"/g, "'")}")`
  );
}
