import { render } from '@testing-library/react';
import MarkDowns, { markdownToPrintableHtml } from '@shared/viewers/MarkDowns';

jest.mock('@utils/localTime', () => {
  const actual = jest.requireActual('@utils/localTime');
  return { ...actual, localizeUtcTimes: (text, options) => actual.localizeUtcTimes(text, { ...options, timeZone: 'Asia/Kolkata', locale: 'en-US' }) };
});

// A lone tilde means "approximately" in LLM answers; marked's GFM strikethrough
// also fires on a single tilde pair, which struck out everything between two
// approximate values. The guard used to be a source-text escape applied in two
// places at once, and the double escape rendered a stray backslash plus a live
// strikethrough. These tests pin the tokenizer rule that replaced it.
describe('MarkDowns tilde handling', () => {
  const html = (data) => render(<MarkDowns data={data} />).container.innerHTML;

  it('keeps lone tildes literal instead of striking the text between them', () => {
    const out = html('Namespace CPU: ~5.67 cores avg (Peak: ~40.97 cores)');
    expect(out).not.toContain('<del>');
    expect(out).not.toContain('\\');
    expect(out).toContain('~5.67 cores avg (Peak: ~40.97 cores)');
  });

  it('keeps a tilde pair inside one word literal', () => {
    const out = html('path /tmp/~foo~bar');
    expect(out).not.toContain('<del>');
    expect(out).toContain('/tmp/~foo~bar');
  });

  it('still renders real double-tilde strikethrough', () => {
    expect(html('~~removed~~ kept')).toContain('<del>removed</del>');
  });

  it('leaves tildes in code spans alone', () => {
    const out = html('run `kubectl ~a~ b`');
    expect(out).not.toContain('<del>');
    expect(out).toContain('~a~');
  });

  it('renders an already-escaped tilde as a single tilde', () => {
    const out = html('approx \\~5.67 cores');
    expect(out).toContain('~5.67 cores');
    expect(out).not.toContain('\\~');
  });
});

// Server-written times are UTC; the viewer shows them in the reader's zone, followed by the UTC time. The conversion
// itself is pinned in utils/__tests__/localTime.test.ts; these check where it applies, in a fixed zone (localTime is
// wrapped above: in a UTC runner every rewrite would be the identity).
describe('MarkDowns UTC times', () => {
  const html = (data) => render(<MarkDowns data={data} />).container.innerHTML;

  it('rewrites a UTC time in text, a heading, a list and a table cell', () => {
    const out = html(
      [
        '### Fired Nov 18, 2026 06:10:39 UTC',
        '**Time:** Nov 18, 2026 06:10:39 UTC',
        '- likely again by Nov 18 06:41 UTC',
        '',
        '| When | What |',
        '| --- | --- |',
        '| 2026-11-18T06:00:38Z | fired |',
      ].join('\n')
    );
    expect(out.split('Nov 18, 2026 11:40:39 GMT+5:30 (06:10:39 UTC)')).toHaveLength(3);
    expect(out).toContain('Nov 18 12:11 GMT+5:30 (06:41 UTC)');
    expect(out).toContain('Nov 18, 2026 11:30:38 GMT+5:30 (06:00:38 UTC)');
  });

  it('leaves code spans and fenced blocks as written', () => {
    const out = html('run `date` at `06:10 UTC`\n\n```\n2026-11-18 06:10:39 UTC deadlock\n```');
    expect(out).not.toContain('GMT+5:30');
    expect(out).toContain('06:10 UTC');
    expect(out).toContain('2026-11-18 06:10:39 UTC deadlock');
  });

  it('keeps every time in UTC in a block where formatting splits one or an unmarked clock time sits beside it', () => {
    expect(html('Nov 17, 2026 **23:50 UTC**')).not.toContain('GMT+5:30');
    expect(html('between **23:50** and 00:10 UTC')).not.toContain('GMT+5:30');
  });

  it('rewrites the printable copy too', () => {
    expect(markdownToPrintableHtml('Time: Nov 18, 2026 06:10:39 UTC')).toContain('Nov 18, 2026 11:40:39 GMT+5:30 (06:10:39 UTC)');
  });
});
