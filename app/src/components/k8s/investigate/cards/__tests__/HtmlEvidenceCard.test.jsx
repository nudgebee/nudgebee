import { render, screen } from '@testing-library/react';
import HtmlEvidenceCard from '../HtmlEvidenceCard';
import HtmlEvidenceFrame, { buildHtmlEvidenceDocument, HTML_EVIDENCE_POLICY, HTML_EVIDENCE_SANDBOX } from '../HtmlEvidenceFrame';
import { isAuthoredEvidence } from '../authoredEvidence';

// What api-server's BuildAuthoredEvidence emits for an html card
// (api-server/services/event/authored_evidence.go), written out by hand so a
// drift between the Go envelope and this card shows up here.
const email =
  '<!DOCTYPE html PUBLIC "-//W3C//DTD XHTML 1.0 Transitional//EN" "http://www.w3.org/TR/xhtml1/DTD/xhtml1-transitional.dtd">' +
  '<html><head><style>td.k{color:#5f6773}</style></head><body>' +
  '<!--[if mso]><table><tr><td><![endif]-->' +
  '<table><tr><td class="k">Entity</td><td>app-01</td></tr></table>' +
  '<img src="https://alerts.example.com/logo.png" alt="logo">' +
  '<script>document.body.innerHTML = "SCRIPT RAN"</script>' +
  '</body></html>';

const htmlEvidence = {
  type: 'html',
  title: 'Original email',
  data: email,
  filename: 'original-email.html',
  additional_info: {
    actual_action_name: 'workflow_evidence_html',
    title: 'Original email',
    severity: 'Info',
    source_workflow: { workflow_id: 'wf-1', workflow_name: 'email-alert-ingest', execution_id: 'run-1' },
  },
};

describe('html evidence card', () => {
  it('is an automation-written card that links back to its run', async () => {
    const card = new HtmlEvidenceCard(htmlEvidence, 0);
    await expect(card.canRenderContent()).resolves.toBe(true);
    expect(card.text).toBe('Original email');
    expect(card.sourceWorkflow).toEqual(htmlEvidence.additional_info.source_workflow);
    expect(card.authoredByAutomation).toBe(true);
  });

  it('draws nothing for an empty document', async () => {
    const card = new HtmlEvidenceCard({ ...htmlEvidence, data: '  ' }, 0);
    await expect(card.canRenderContent()).resolves.toBe(false);
  });

  it('recognises both authored dispatch keys, and nothing else', () => {
    expect(isAuthoredEvidence(htmlEvidence)).toBe(true);
    expect(isAuthoredEvidence({ additional_info: { actual_action_name: 'workflow_evidence' } })).toBe(true);
    expect(isAuthoredEvidence({ additional_info: { actual_action_name: 'text_enricher' } })).toBe(false);
    expect(isAuthoredEvidence(undefined)).toBe(false);
  });
});

describe('the document the frame shows', () => {
  const doc = buildHtmlEvidenceDocument(email);

  it('keeps the email exactly as sent, <style> and Outlook markup included', () => {
    expect(doc).toContain('<style>td.k{color:#5f6773}</style>');
    expect(doc).toContain('<!--[if mso]><table><tr><td><![endif]-->');
    expect(doc.endsWith(email.replace(/^<!DOCTYPE[^>]*>/, ''))).toBe(true);
  });

  it('keeps the email’s own doctype first, so it renders in the mode it was written for', () => {
    expect(doc.startsWith('<!DOCTYPE html PUBLIC "-//W3C//DTD XHTML 1.0 Transitional//EN"')).toBe(true);
  });

  it('puts the content policy before any of the email, because it only covers what follows it', () => {
    const policyAt = doc.indexOf(`content="${HTML_EVIDENCE_POLICY}"`);
    expect(policyAt).toBeGreaterThan(0);
    expect(policyAt).toBeLessThan(doc.indexOf('<html>'));
    expect(HTML_EVIDENCE_POLICY).toBe("default-src 'none'; img-src data:; style-src 'unsafe-inline'; font-src data:");
    expect(doc).toContain('<meta name="referrer" content="no-referrer">');
    expect(doc).toContain('<meta http-equiv="x-dns-prefetch-control" content="off">');
    expect(doc).toContain('<base target="_blank">');
  });

  it('finds a doctype behind a leading comment or XML declaration', () => {
    const saved = '<?xml version="1.0"?>\n<!-- saved from url=(0014)about:internet -->\n<!DOCTYPE html><html><body>x</body></html>';
    const built = buildHtmlEvidenceDocument(saved);
    expect(built.indexOf('<!DOCTYPE html>')).toBeLessThan(built.indexOf('Content-Security-Policy'));
    expect(built.indexOf('Content-Security-Policy')).toBeLessThan(built.indexOf('<html>'));
  });

  it('starts with the policy when the email has no doctype', () => {
    expect(buildHtmlEvidenceDocument('<p>Host down</p>').startsWith('<meta http-equiv="Content-Security-Policy"')).toBe(true);
  });
});

describe('the frame', () => {
  it('is sandboxed without scripts, forms or same-origin access', () => {
    render(<HtmlEvidenceFrame html={email} title='Original email' />);
    const frame = screen.getByTestId('html-evidence-frame');
    expect(frame.tagName).toBe('IFRAME');
    expect(frame.getAttribute('sandbox')).toBe(HTML_EVIDENCE_SANDBOX);
    expect(HTML_EVIDENCE_SANDBOX).toBe('allow-popups allow-popups-to-escape-sandbox');
    expect(frame.getAttribute('srcdoc')).toBe(buildHtmlEvidenceDocument(email));
    // The email's markup never reaches this page's own DOM.
    expect(document.body.innerHTML).not.toContain('<td class="k">');
  });
});
