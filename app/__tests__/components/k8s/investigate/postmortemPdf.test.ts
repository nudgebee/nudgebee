import { postmortemFileName, postmortemPrintDocument, printPostmortem } from '@components/k8s/investigate/cards/postmortemPdf';

const report = `# Postmortem: node_pressure on /gke-pool-a-1

**Date:** 2026-10-28

| Severity | Duration |
|---|---|
| HIGH | 5m |

## Root Causes
Memory overcommitment on \`c4-standard-4\` nodes [E3].

[E3]: https://app.example.com/investigate?id=e1&accountId=a1#task-aa
`;

describe('postmortemFileName', () => {
  it('names the alert and the date the report states', () => {
    expect(postmortemFileName(report, '2026-11-02T10:00:00Z')).toBe('postmortem-node-pressure-on-gke-pool-a-1-2026-10-28');
  });

  it('falls back to the generated date, and to no alert for a generic heading', () => {
    expect(postmortemFileName('# 📝 Incident Postmortem\n\nBody', '2026-11-02T10:00:00Z')).toBe('postmortem-2026-11-02');
    expect(postmortemFileName('no heading')).toBe('postmortem');
  });

  it('does not take the date from a line such as "Last Update:"', () => {
    expect(postmortemFileName('# Postmortem: x\n\nLast Update: 2026-10-01', '2026-11-02T10:00:00Z')).toBe('postmortem-x-2026-11-02');
  });
});

describe('postmortemPrintDocument', () => {
  it('keeps the title, tables, code and the reference links as clickable links', () => {
    const doc = postmortemPrintDocument(report, 'postmortem-a<b');

    expect(doc).toContain('<title>postmortem-a&lt;b</title>');
    expect(doc).toContain('<table>');
    expect(doc).toContain('<code>c4-standard-4</code>');
    expect(doc).toContain('<a href="https://app.example.com/investigate?id=e1&amp;accountId=a1#task-aa">E3</a>');
  });

  it('drops script, and any style or form the report carries, so the printed page cannot be blanked or restyled', () => {
    const doc = postmortemPrintDocument(
      'Hi <script>alert(1)</script><img src=x onerror=alert(1)><style>body{display:none}</style><form><input></form>',
      't'
    );
    const body = doc.slice(doc.indexOf('<body>'));

    expect(body).not.toMatch(/<script|onerror|<style|<form|<input/);
  });
});

describe('printPostmortem', () => {
  // A stand-in for the frame's window: print is recorded and afterprint fires when the test says so.
  const loadFrame = (frame: HTMLIFrameElement, onPrint: () => void = () => {}) => {
    const after: Array<() => void> = [];
    const print = jest.fn(onPrint);
    const doc = { title: '' };
    Object.defineProperty(frame, 'contentWindow', {
      value: { print, focus: jest.fn(), document: doc, addEventListener: (_: string, cb: () => void) => after.push(cb) },
    });
    // The initial empty document loads first, then the report; both fire load.
    frame.onload?.(new Event('load'));
    doc.title = frame.title;
    frame.onload?.(new Event('load'));
    frame.onload?.(new Event('load'));
    return { print, afterprint: () => after.forEach((cb) => cb()) };
  };

  beforeEach(() => {
    document.title = 'Troubleshoot';
  });

  it('prints a hidden frame titled with the file name, then restores the page title and removes the frame', () => {
    printPostmortem(report, 'postmortem-x');
    const frame = document.querySelector('iframe') as HTMLIFrameElement;
    expect(frame.srcdoc).toContain('<title>postmortem-x</title>');

    const { print, afterprint } = loadFrame(frame, () => expect(document.title).toBe('postmortem-x'));
    expect(print).toHaveBeenCalledTimes(1);

    afterprint();
    expect(document.title).toBe('Troubleshoot');
    expect(document.querySelector('iframe')).toBeNull();
  });

  it('leaves a title the page set during the print alone', () => {
    printPostmortem(report, 'postmortem-x');
    const { afterprint } = loadFrame(document.querySelector('iframe') as HTMLIFrameElement);
    document.title = 'Optimize';

    afterprint();
    expect(document.title).toBe('Optimize');
    expect(document.querySelector('iframe')).toBeNull();
  });

  it('ends a print whose afterprint never came before starting the next, and keeps the page title', () => {
    printPostmortem(report, 'postmortem-a');
    loadFrame(document.querySelector('iframe') as HTMLIFrameElement);
    expect(document.title).toBe('postmortem-a');

    printPostmortem(report, 'postmortem-b');
    expect(document.querySelectorAll('iframe')).toHaveLength(1);
    expect(document.title).toBe('Troubleshoot');
    const { afterprint } = loadFrame(document.querySelector('iframe') as HTMLIFrameElement);
    expect(document.title).toBe('postmortem-b');

    afterprint();
    expect(document.title).toBe('Troubleshoot');
    expect(document.querySelector('iframe')).toBeNull();
  });
});
