/**
 * Save the postmortem as a PDF through the browser's print dialog (#42642).
 *
 * The report is rendered into a hidden frame with print styles and the frame is printed: the browser's Save as PDF
 * keeps the text selectable, tables as tables and links clickable, with no PDF library in the bundle. The print
 * document is standalone, so it has no `--ds-*` tokens and its styles are written out for paper.
 */
import dayjs from 'dayjs';
import { markdownToPrintableHtml } from '@shared/viewers/MarkDowns';

// ds-allow: a standalone print document; the app's --ds-* tokens are not defined in it.
const PRINT_CSS = `
@page { margin: 16mm 14mm; }
body { font: 10.5pt/1.5 -apple-system, "Segoe UI", Roboto, Helvetica, Arial, sans-serif; color: #1a1a1a; margin: 0; print-color-adjust: exact; -webkit-print-color-adjust: exact; }
h1 { font-size: 17pt; margin: 0 0 8pt; }
h2 { font-size: 13pt; margin: 16pt 0 6pt; padding-bottom: 2pt; border-bottom: 0.5pt solid #b8b8b8; }
h3, h4 { font-size: 11pt; margin: 12pt 0 4pt; }
h1, h2, h3, h4 { break-after: avoid; }
p, ul, ol { margin: 0 0 6pt; }
table { border-collapse: collapse; width: 100%; margin: 4pt 0 8pt; }
th, td { border: 0.5pt solid #b8b8b8; padding: 3pt 5pt; text-align: left; vertical-align: top; }
th { background: #efefef; }
tr, li { break-inside: avoid; }
code { font-family: ui-monospace, Menlo, Consolas, monospace; font-size: 9pt; background: #efefef; padding: 0 2pt; overflow-wrap: anywhere; }
pre { white-space: pre-wrap; background: #efefef; padding: 6pt; }
pre code { padding: 0; }
a { color: #1d4ed8; }
`;

const escapeHtml = (text: string): string => text.replace(/[&<>"]/g, (c) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;' }[c] as string));

/**
 * The PDF's file name, which the browser takes from the document title: the alert from the report's heading and
 * the date the report states, else the date it was generated.
 */
export const postmortemFileName = (report: string, generatedAt?: string): string => {
  const heading = report.match(/^#\s+(.+)$/m)?.[1] ?? '';
  const slug = heading
    .replace(/^\W*(incident\s+)?postmortem\s*[:\-–—]?\s*/i, '')
    .toLowerCase()
    .replace(/[^a-z0-9]+/g, '-')
    .replace(/^-+|-+$/g, '')
    .slice(0, 80)
    .replace(/-+$/, '');
  const stated = report.match(/\bDate:\**\s*(\d{4}-\d{2}-\d{2})/i)?.[1];
  // In UTC, as the report states its times.
  const date = stated ?? (generatedAt && dayjs(generatedAt).isValid() ? dayjs(generatedAt).toDate().toISOString().slice(0, 10) : '');
  return ['postmortem', slug, date].filter(Boolean).join('-');
};

/** The report as a standalone, printable HTML document. */
export const postmortemPrintDocument = (report: string, title: string): string =>
  `<!doctype html><html><head><meta charset="utf-8"><title>${escapeHtml(title)}</title>` +
  `<style>${PRINT_CSS}</style></head><body>${markdownToPrintableHtml(report)}</body></html>`;

// Ends the print in progress, if any: restores the page title and removes its frame.
let endActivePrint: (() => void) | null = null;

/**
 * Opens the print dialog on the report. The page's own title is swapped for the file name while the dialog is
 * open, since browsers differ on which document's title names the PDF of a printed frame. One print at a time: the
 * dialog is modal, so a new click means the last one closed, and its cleanup runs first if afterprint never came.
 * There is no timer, since removing the frame under an open dialog would cancel the print.
 */
export const printPostmortem = (report: string, fileName: string): void => {
  endActivePrint?.();
  const pageTitle = document.title;
  const frame = document.createElement('iframe');
  const done = () => {
    if (endActivePrint !== done) return;
    endActivePrint = null;
    // Unless the page has set its own title since, after a route change say.
    if (document.title === fileName) document.title = pageTitle;
    frame.remove();
  };
  endActivePrint = done;
  frame.setAttribute('aria-hidden', 'true');
  frame.title = fileName;
  frame.style.cssText = 'position:fixed;right:0;bottom:0;width:0;height:0;border:0;';
  let printed = false;
  frame.onload = () => {
    const win = frame.contentWindow;
    if (!win || endActivePrint !== done) {
      done();
      return;
    }
    // A frame can fire load for its initial empty document too: print once, and only the report.
    if (printed || win.document?.title !== fileName) return;
    printed = true;
    win.addEventListener('afterprint', done, { once: true });
    document.title = fileName;
    win.focus();
    win.print();
  };
  frame.srcdoc = postmortemPrintDocument(report, fileName);
  document.body.appendChild(frame);
};
