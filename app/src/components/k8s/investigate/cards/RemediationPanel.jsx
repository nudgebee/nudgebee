import React, { useState, useEffect, useMemo, useRef, forwardRef, useImperativeHandle } from 'react';
import PropTypes from 'prop-types';
import { Box, IconButton, CircularProgress } from '@mui/material';
import Tooltip from '@ui/Tooltip';
import PlayArrowRoundedIcon from '@mui/icons-material/PlayArrowRounded';
import { Button } from '@ui/Button';
import { Card } from '@ui/Card';
import { Label } from '@ui/Label';
import { Link } from '@ui/Link';
import { Modal } from '@ui/Modal';
import { Input } from '@ui/Input';
import { CodeBlock } from '@ui/CodeBlock';
import { ds } from '@utils/colors';
import { hasWriteAccess } from '@lib/auth';
import apiKubernetes from '@api1/kubernetes';
import apiTriage from '@api1/triage';
import apiKubernetes1 from '@api1/kubernetes1';
import { getBrandTitle } from '@hooks/useTenantBranding';
import { reportContainsInvestigation } from '@utils/investigationReport';
import AlertRuleChangeAction from './AlertRuleChangeAction';
import { buildAlertRuleContext, isAlertRuleChangeApplied } from './remediationAlertRule';
import { formatClockCompact } from '@shared/format/Datetime';
import { truncateText } from '@utils/common';
import { appliedCommands, decisionsByStep, describeResolution, latestFollowup, readData, verifiedSuccess } from '../resolutionStatus';
import FollowupCheck from './FollowupCheck';

const STATUS_META = {
  SUCCESS: { text: 'Success', tone: 'success' },
  FAILED: { text: 'Failed', tone: 'critical' },
  RUNNING: { text: 'Running', tone: 'info' },
  // A verification asserts something about observed state. A command that exits 0 having observed
  // nothing has not verified anything — a selector that matches no object, a query that returns no
  // rows, a log tail with no lines all exit 0. Reporting that as Success tells the operator the fix
  // held when nothing was actually checked, so it gets its own state rather than a green tick.
  INCONCLUSIVE: { text: 'Inconclusive — no output', tone: 'warning' },
  // No exit code came back: the command may have run, and nothing says how it ended.
  UNKNOWN: { text: 'Outcome unknown', tone: 'warning' },
  // The server refused the request before sending anything: nothing ran.
  REFUSED: { text: 'Not run', tone: 'warning' },
};

// A fix removes the root cause; a mitigation only restores service while the cause survives, so the
// problem recurs. The server classifies every action, so an unrecognized value means an older saved
// plan from before the field existed — show no chip rather than guess.
const KIND_META = {
  fix: { text: 'Fix', tone: 'success' },
  mitigation: { text: 'Mitigation', tone: 'warning' },
};

// Confidence is normalized to a 0-100 integer server-side, so just clamp defensively here. Returns
// null when the value is missing/non-numeric so the chip is simply omitted.
function formatConfidence(value) {
  if (typeof value !== 'number' || Number.isNaN(value)) return null;
  return Math.max(0, Math.min(100, Math.round(value)));
}

function trimmedString(value) {
  return typeof value === 'string' ? value.trim() : '';
}

// Cap on the diff we forward as context. A code fix is normally a handful of lines; anything much
// larger is a refactor the panel cannot meaningfully summarise into one action, and it would crowd
// out the investigation text in the prompt.
const MAX_DIFF_CHARS = 4000;

// extractCodeFix pulls the already-computed code fix off the log-analysis record. Returns null when
// code analysis produced nothing. The diff is the authoritative artifact — it is rendered and sent
// verbatim, never round-tripped through the model, so what the operator sees is the real change.
function extractCodeFix(rec) {
  const files = Array.isArray(rec?.files_modified) ? rec.files_modified.filter((f) => trimmedString(f)) : [];
  const diff = trimmedString(rec?.git_diff);
  const originalCode = trimmedString(rec?.original_code);
  const prUrl = trimmedString(rec?.automated_fix_pr?.url) || trimmedString(rec?.automated_fix_pr?.html_url);
  if (!files.length && !diff && !prUrl) return null;
  return { files, diff, originalCode, prUrl };
}

// formatCodeFixContext renders the code fix as a labelled block for the prompt. Returns '' when code
// analysis produced nothing, so the caller can filter it out.
function formatCodeFixContext(rec) {
  const fix = extractCodeFix(rec);
  if (!fix) return '';
  const { files, diff, originalCode, prUrl } = fix;

  const lines = ['## Code fix already identified by code analysis'];
  lines.push('This fix was derived from the source and is the durable fix for the root cause. Do not re-derive it.');
  if (files.length) lines.push(`Files: ${files.join(', ')}`);
  if (prUrl) lines.push(`An automated fix PR already exists: ${prUrl}`);
  if (originalCode) lines.push(`Current code:\n${originalCode}`);
  if (diff) {
    lines.push(`Proposed diff:\n${diff.length > MAX_DIFF_CHARS ? `${diff.slice(0, MAX_DIFF_CHARS)}\n[diff truncated]` : diff}`);
  }
  return lines.join('\n');
}

// Recommendation types that actually propose changing the alert. The rest are triage saying it could
// not reach a tuning conclusion (insufficient_data, investigate_signal, review_alert, none,
// not_eligible), and forwarding those as remediation candidates misreads "I don't know" as advice.
// An absent type means an older suggestion from before the field existed, which stays eligible.
const TUNABLE_RECOMMENDATION_TYPES = ['tune_threshold', 'increase_duration', 'tune_both', 'disable'];

// formatThresholdContext renders a triage-computed threshold suggestion. `res` is the
// event_get_threshold_suggestion response: the numbers live under .alert_definition (current) and
// .suggestion (proposed), with `available` telling us whether triage produced anything at all.
//
// Three of triage's own judgements decide eligibility, rather than a proxy invented here:
//   - risk_level "dangerous" — the apply service refuses these without an explicit override
//     (threshold_apply_service.go), so proposing one produces an action that cannot be carried out.
//   - recommendation_type — only the tuning verdicts are advice; the others are non-conclusions.
//   - confidence "low" — triage marks its own inputs unsound (a contaminated baseline, a saturated
//     histogram), and those produce absurd numbers: one live suggestion raises a 4xx-rate threshold
//     from 5 to 97.67, which would silence every error on the ingress.
//
// A "review" risk still goes through, carrying its warnings, because that is a judgement for the
// operator rather than a reason to hide the option.
function formatThresholdContext(res) {
  const suggestion = res?.suggestion;
  if (!res?.available || !suggestion || typeof suggestion.suggested_threshold !== 'number') return '';
  if (trimmedString(suggestion.confidence).toLowerCase() === 'low') return '';
  if (trimmedString(suggestion.risk_level).toLowerCase() === 'dangerous') return '';
  const recommendationType = trimmedString(suggestion.recommendation_type).toLowerCase();
  if (recommendationType && !TUNABLE_RECOMMENDATION_TYPES.includes(recommendationType)) return '';

  const def = res.alert_definition || {};
  const lines = ['## Threshold suggestion already computed by triage'];
  lines.push('This is a candidate only, not an established fix: it addresses alert noise, not a service fault.');
  lines.push('Propose it only if your hypotheses conclude the alert is miscalibrated. It is applied through the threshold panel, not a command.');
  if (trimmedString(def.alarm_name)) lines.push(`Alert: ${def.alarm_name}`);
  if (trimmedString(def.metric_name)) lines.push(`Metric: ${def.metric_name}`);
  // Only a tuning carries a new value; the other verdicts (a longer wait, disable) keep the current
  // threshold, and "10 -> 10" would read as a suggestion that changes nothing.
  if (suggestion.suggested_threshold === def.current_threshold) {
    lines.push(`Current threshold: ${def.current_threshold} (no new value suggested)`);
  } else {
    lines.push(`Current threshold: ${def.current_threshold ?? 'unknown'} -> suggested: ${suggestion.suggested_threshold}`);
  }
  if (recommendationType) lines.push(`Recommendation: ${recommendationType}`);
  if (trimmedString(suggestion.reason)) lines.push(`Reason: ${suggestion.reason}`);
  if (trimmedString(suggestion.confidence)) lines.push(`Confidence: ${suggestion.confidence}`);
  if (typeof suggestion.estimated_reduction === 'number' && suggestion.estimated_reduction > 0) {
    lines.push(`Estimated noise reduction: ${suggestion.estimated_reduction}`);
  }
  if (trimmedString(res.alert_quality?.classification)) lines.push(`Alert quality: ${res.alert_quality.classification}`);
  // Carried through so a reviewable suggestion is proposed with its caveats rather than as a clean
  // recommendation the operator has no reason to question.
  if (trimmedString(suggestion.risk_level)) lines.push(`Operational risk: ${suggestion.risk_level}`);
  const warnings = Array.isArray(suggestion.risk_warnings) ? suggestion.risk_warnings.filter((w) => trimmedString(w)) : [];
  if (warnings.length) lines.push(`Risk warnings: ${warnings.join('; ')}`);
  return lines.join('\n');
}

// Human-readable timestamp for when an action was last applied; empty string if unparseable.
function formatAppliedAt(value) {
  return formatClockCompact(value);
}

// Reasoning can arrive as an array of points or (defensively) a newline-separated string; normalize
// to a clean list of short points for point-wise rendering.
function toPoints(value) {
  if (Array.isArray(value)) return value.filter((p) => typeof p === 'string' && p.trim()).map((p) => p.trim());
  if (typeof value === 'string' && value.trim()) {
    return value
      .split('\n')
      .map((p) => p.trim())
      .filter(Boolean);
  }
  return [];
}

// A compact bulleted list of reasoning points.
function ReasoningBullets({ points }) {
  if (!points.length) return null;
  return (
    <Box component='ul' sx={{ m: 0, pl: 'var(--ds-space-5)', display: 'flex', flexDirection: 'column', gap: 'var(--ds-space-1)' }}>
      {points.map((p, i) => (
        <Box component='li' key={i} sx={{ fontSize: 'var(--ds-text-small)', color: 'var(--ds-gray-600)' }}>
          {p}
        </Box>
      ))}
    </Box>
  );
}

ReasoningBullets.propTypes = {
  points: PropTypes.array.isRequired,
};

// One candidate cause with the evidence behind it. Rendered once for the whole plan: several actions
// commonly address the same cause, and repeating the statement and its evidence on each of their
// cards made the operator read the same three bullets three times before reaching the differences.
function HypothesisBlock({ hypothesis }) {
  const text = trimmedString(hypothesis?.hypothesis);
  if (!text) return null;
  const confidence = formatConfidence(hypothesis?.confidence);
  return (
    <Box sx={{ display: 'flex', flexDirection: 'column', gap: 'var(--ds-space-1)' }}>
      <Box sx={{ fontSize: 'var(--ds-text-small)' }}>
        {text}
        {confidence !== null ? <Box component='span' sx={{ color: 'var(--ds-gray-500)' }}>{` — ${confidence}% likely cause`}</Box> : null}
      </Box>
      <ReasoningBullets points={toPoints(hypothesis?.reasoning)} />
    </Box>
  );
}

HypothesisBlock.propTypes = {
  hypothesis: PropTypes.object,
};

// A single command with an inline play button and its output. The server re-derives read-vs-write
// and enforces write RBAC + the safety blocklist, so the click here is the human approval. Exposes an
// imperative run() (returning success) so the action block can sequence execute → verify.
const CommandRow = forwardRef(function CommandRow(
  {
    label,
    tone,
    command,
    accountId,
    eventId,
    canRun,
    disabled,
    onExecuted,
    slot,
    executeCommand,
    runnable = true,
    planVersion,
    onRequestRun,
    onRefused,
  },
  ref
) {
  const [status, setStatus] = useState('IDLE');
  const [result, setResult] = useState(null);

  // Reset row state when the command changes (e.g. after Regenerate) so a previous run's
  // status/output never lingers on a different command reconciled into the same position.
  useEffect(() => {
    setStatus('IDLE');
    setResult(null);
  }, [command]);

  // acknowledgeUnknown: the person confirmed that the last run of this command may have run.
  const run = async ({ acknowledgeUnknown = false } = {}) => {
    setStatus('RUNNING');
    setResult(null);
    try {
      const res = await apiKubernetes.executeRemediationCommand(accountId, command, eventId, undefined, slot, executeCommand, undefined, {
        acknowledgeUnknown,
        planVersion,
      });
      if (res && typeof res === 'object') {
        setResult(res);
        const observedNothing = slot === 'verify' && !trimmedString(res.stdout);
        // Only a verified success is a success; a run with no exit code is not chained to its verify.
        setStatus(res.status === 'Unknown' ? 'UNKNOWN' : res.success ? (observedNothing ? 'INCONCLUSIVE' : 'SUCCESS') : 'FAILED');
        if (typeof onExecuted === 'function') onExecuted();
        return !!res.success;
      }
      setResult({ stderr: 'No response from server.' });
      setStatus('FAILED');
      return false;
    } catch (e) {
      const message = e?.message || 'Execution failed.';
      // A server refusal ("remediation: …") comes before anything is sent. Any other error (the network,
      // the gateway) leaves it unknown whether the command went out, so it stays a failure.
      const refused = message.startsWith('remediation: ');
      setResult({ error: refused ? message.replace(/^remediation: /, '') : message });
      setStatus(refused ? 'REFUSED' : 'FAILED');
      // A refused run (already decided, already running, the plan changed) changes nothing, but the recorded
      // state or the plan may have.
      if (typeof onExecuted === 'function') onExecuted();
      if (refused && typeof onRefused === 'function') onRefused(message);
      return false;
    }
  };

  useImperativeHandle(ref, () => ({ run }));

  const meta = STATUS_META[status];
  const isDisabled = status === 'RUNNING' || !canRun || disabled;

  return (
    <Box sx={{ display: 'flex', flexDirection: 'column', gap: 'var(--ds-space-1)' }}>
      <Box sx={{ display: 'flex', alignItems: 'center', gap: 'var(--ds-space-2)' }}>
        <Label tone={tone} text={label} size='sm' />
        {meta ? <Label tone={meta.tone} text={meta.text} size='sm' /> : null}
      </Box>
      <Box sx={{ display: 'flex', alignItems: 'flex-start', gap: 'var(--ds-space-2)' }}>
        <Box sx={{ flex: 1, minWidth: 0 }}>
          <CodeBlock code={command} language='bash' tone='dark' wrap copyToast='Command copied' />
        </Box>
        {runnable ? (
          <Tooltip
            title={!canRun ? 'Requires write access' : status === 'RUNNING' ? 'Running…' : `Run ${label.toLowerCase()} command`}
            placement='bottom'
          >
            <span>
              <IconButton
                size='small'
                onClick={onRequestRun || (() => run())}
                disabled={isDisabled}
                aria-label={`run-${label.toLowerCase()}-command`}
                data-testid={`remediation-run-${label.toLowerCase()}`}
                sx={{ color: 'var(--ds-green-600)', mt: 'var(--ds-space-1)' }}
              >
                {status === 'RUNNING' ? <CircularProgress size={16} thickness={5} /> : <PlayArrowRoundedIcon fontSize='small' />}
              </IconButton>
            </span>
          </Tooltip>
        ) : null}
      </Box>
      {result && (typeof result.exit_code === 'number' || result.duration) ? (
        <Box sx={{ display: 'flex', gap: 'var(--ds-space-3)', fontSize: 'var(--ds-text-small)', color: 'var(--ds-gray-500)' }}>
          {typeof result.exit_code === 'number' ? <Box component='span'>{`Exit code: ${result.exit_code}`}</Box> : null}
          {result.duration ? <Box component='span'>{`Duration: ${result.duration}`}</Box> : null}
        </Box>
      ) : null}
      {result?.stdout ? (
        <Card variant='tinted' tone='neutral' size='sm' elevation='flat'>
          <Box
            sx={{
              mb: 'var(--ds-space-1)',
              fontSize: 'var(--ds-text-small)',
              fontWeight: 'var(--ds-font-weight-medium)',
              color: 'var(--ds-gray-500)',
            }}
          >
            stdout
          </Box>
          <Box
            sx={{
              maxHeight: ds.space.mul(2, 50),
              overflowY: 'auto',
              fontFamily: 'var(--ds-font-mono)',
              fontSize: 'var(--ds-text-small)',
              whiteSpace: 'pre-wrap',
              wordBreak: 'break-all',
            }}
          >
            {result.stdout}
          </Box>
        </Card>
      ) : null}
      {result?.stderr || result?.error ? (
        <Card variant='tinted' tone={status === 'REFUSED' ? 'warning' : 'danger'} size='sm' elevation='flat'>
          {/* "stderr" only for the command's own output; the server's words get their own label. */}
          <Box sx={{ mb: 'var(--ds-space-1)', fontSize: 'var(--ds-text-small)', fontWeight: 'var(--ds-font-weight-medium)' }}>
            {result?.stderr ? 'stderr' : status === 'REFUSED' ? 'Why it did not run' : 'Details'}
          </Box>
          <Box
            sx={{
              maxHeight: ds.space.mul(2, 50),
              overflowY: 'auto',
              fontFamily: 'var(--ds-font-mono)',
              fontSize: 'var(--ds-text-small)',
              whiteSpace: 'pre-wrap',
              wordBreak: 'break-all',
            }}
          >
            {result.stderr || result.error}
          </Box>
        </Card>
      ) : null}
    </Box>
  );
});

CommandRow.propTypes = {
  label: PropTypes.string.isRequired,
  tone: PropTypes.string.isRequired,
  command: PropTypes.string.isRequired,
  accountId: PropTypes.string.isRequired,
  eventId: PropTypes.string,
  canRun: PropTypes.bool.isRequired,
  disabled: PropTypes.bool,
  onExecuted: PropTypes.func,
  slot: PropTypes.oneOf(['execute', 'verify', 'rollback']).isRequired,
  // False when NudgeBee cannot run this command (the action is the operator's to run): no ▶ button.
  runnable: PropTypes.bool,
  // Only sent for the verify slot; identifies the attempt whose result this checks.
  executeCommand: PropTypes.string,
  // The plan version the person reviewed, sent with every run.
  planVersion: PropTypes.string,
  // When set, ▶ asks for a confirmation instead of running: the caller runs the row once confirmed.
  onRequestRun: PropTypes.func,
  // Called when the server refuses the run, so the caller can refresh the plan.
  onRefused: PropTypes.func,
};

// CodeFixDetails shows the actual change behind a code-fix action: the files touched and the diff
// code analysis produced. Without it the card is a sentence telling the operator a fix exists
// somewhere else, which is not enough to act on or to judge. The diff comes straight from the
// analysis record, not from the remediation model.
function CodeFixDetails({ codeFix }) {
  if (!codeFix) return null;
  const { files, diff, prUrl } = codeFix;
  return (
    <Box sx={{ display: 'flex', flexDirection: 'column', gap: 'var(--ds-space-2)' }}>
      {files.length ? (
        <Box sx={{ fontSize: 'var(--ds-text-small)' }}>
          <Box component='span' sx={{ fontWeight: 'var(--ds-font-weight-medium)' }}>
            {files.length > 1 ? 'Files: ' : 'File: '}
          </Box>
          {files.join(', ')}
        </Box>
      ) : null}
      {diff ? <CodeBlock code={diff} language='diff' title={files.length === 1 ? files[0] : undefined} maxHeight={320} /> : null}
      {prUrl ? (
        <Box sx={{ fontSize: 'var(--ds-text-small)' }}>
          <a href={prUrl} target='_blank' rel='noreferrer' data-testid='remediation-fix-pr-link'>
            View the automated fix PR
          </a>
        </Box>
      ) : null}
    </Box>
  );
}

CodeFixDetails.propTypes = {
  codeFix: PropTypes.shape({
    files: PropTypes.arrayOf(PropTypes.string),
    diff: PropTypes.string,
    prUrl: PropTypes.string,
  }),
};

// Where a required change is made, in the operator's words.
const REQUIRED_CHANGE_WHERE = {
  deployment_source: 'Deployment source (chart or GitOps values)',
  code: 'Application code',
  infrastructure: 'Infrastructure',
  dependency: 'Dependency',
  process: 'Process',
};

// A fix no command applies durably: the operator makes this change in its source.
export function RequiredChangeDetails({ change }) {
  const where = REQUIRED_CHANGE_WHERE[trimmedString(change?.where)] || 'Change required';
  return (
    <Box
      sx={{ display: 'flex', flexDirection: 'column', gap: 'var(--ds-space-1)', fontSize: 'var(--ds-text-small)' }}
      data-testid='remediation-required-change'
    >
      <Box sx={{ fontWeight: 'var(--ds-font-weight-medium)' }}>{`Change required — ${where}`}</Box>
      {trimmedString(change?.target) ? <Box sx={{ color: 'var(--ds-gray-600)' }}>{change.target}</Box> : null}
      <Box>{change.change}</Box>
    </Box>
  );
}

RequiredChangeDetails.propTypes = {
  change: PropTypes.shape({ where: PropTypes.string, target: PropTypes.string, change: PropTypes.string }).isRequired,
};

// Names what was checked, not "Resolved": ready pods or an OK alarm do not prove the incident is over.
const outcomeMeta = (passed, isAlarm) =>
  passed === true
    ? { tone: 'success', text: isAlarm ? 'Alarm OK' : 'Pods ready' }
    : passed === false
    ? { tone: 'critical', text: isAlarm ? 'Alarm firing' : 'Pods not ready' }
    : { tone: 'neutral', text: 'Could not tell' };

// OutcomeCheck reads the incident's own signal (rollout, alarm state) after the fix. The parent owns the
// outcome: a run hands its result up through onChecked.
export function OutcomeCheck({ check, accountId, eventId, canRun, lastOutcome, onChecked }) {
  const [running, setRunning] = useState(false);
  const [error, setError] = useState('');
  const command = trimmedString(check?.command);
  if (!command) return null;
  // A verdict from a check the plan no longer carries (regenerated since) says nothing about this one.
  const outcome = lastOutcome && trimmedString(lastOutcome.command) === command ? lastOutcome : null;
  // Set by the server when NudgeBee will not run this check (not a strict kubectl read): the person checks it.
  const checkYourself = trimmedString(check?.reason);

  const run = async () => {
    setRunning(true);
    setError('');
    try {
      const res = await apiKubernetes.executeRemediationCommand(accountId, command, eventId, undefined, 'outcome');
      if (res && typeof res === 'object') onChecked(res);
      else setError('No response from server.');
    } catch (e) {
      setError(e?.message || 'The check failed to run.');
    } finally {
      setRunning(false);
    }
  };

  const meta = outcome ? outcomeMeta(outcome.passed, Boolean(trimmedString(check?.expect))) : null;
  return (
    <Card
      variant='outlined'
      tone='neutral'
      size='sm'
      elevation='flat'
      data-testid='remediation-outcome-check'
      header={
        <Box sx={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 'var(--ds-space-2)' }}>
          <Box component='span' sx={{ fontWeight: 'var(--ds-font-weight-semibold)', fontSize: 'var(--ds-text-small)' }}>
            Did it work?
          </Box>
          <Box sx={{ display: 'flex', alignItems: 'center', gap: 'var(--ds-space-2)' }}>
            {meta ? <Label tone={meta.tone} size='sm' text={meta.text} /> : null}
            {checkYourself ? null : (
              <Tooltip title={!canRun ? 'Requires write access' : 'Check the incident now'} placement='bottom'>
                <span>
                  <Button
                    tone='secondary'
                    size='xs'
                    onClick={run}
                    loading={running}
                    disabled={!canRun || running}
                    data-testid='remediation-outcome-run'
                  >
                    {outcome ? 'Check again' : 'Check now'}
                  </Button>
                </span>
              </Tooltip>
            )}
          </Box>
        </Box>
      }
    >
      <Box sx={{ display: 'flex', flexDirection: 'column', gap: 'var(--ds-space-2)' }}>
        <Box sx={{ fontSize: 'var(--ds-text-small)', color: 'var(--ds-gray-600)' }}>{`Checks that ${
          trimmedString(check?.describes) || 'the incident has ended'
        }.`}</Box>
        <CodeBlock code={command} language='bash' tone='dark' wrap copyToast='Command copied' />
        {checkYourself ? (
          <Box sx={{ fontSize: 'var(--ds-text-small)', color: 'var(--ds-gray-600)' }} data-testid='remediation-outcome-check-yourself'>
            {checkYourself}
          </Box>
        ) : null}
        {outcome?.at ? (
          <Box sx={{ fontSize: 'var(--ds-text-small)', color: 'var(--ds-gray-500)' }}>{`Last checked ${formatAppliedAt(outcome.at)}${
            trimmedString(outcome.output) ? `: ${truncateText(trimmedString(outcome.output), 200)}` : ''
          }`}</Box>
        ) : null}
        {error ? (
          <Card variant='tinted' tone='danger' size='sm' elevation='flat'>
            <Box sx={{ fontSize: 'var(--ds-text-small)', whiteSpace: 'pre-wrap', wordBreak: 'break-all' }}>{error}</Box>
          </Card>
        ) : null}
      </Box>
    </Card>
  );
}

OutcomeCheck.propTypes = {
  check: PropTypes.shape({ command: PropTypes.string, expect: PropTypes.string, describes: PropTypes.string, reason: PropTypes.string }),
  accountId: PropTypes.string.isRequired,
  eventId: PropTypes.string,
  canRun: PropTypes.bool.isRequired,
  lastOutcome: PropTypes.object,
  onChecked: PropTypes.func.isRequired,
};

// latestOutcome is the most recent outcome recorded on any attempt.
export function latestOutcome(rows) {
  let best = null;
  (rows || []).forEach((r) => {
    const o = r?.type === 'CommandExecution' ? r?.data?.outcome : null;
    if (o && o.at && (!best || o.at > best.at)) best = o;
  });
  return best;
}

// isUnknownOutcomeRefusal: the server refused a run because the command's last run has an unknown outcome
// (decisionConflictMessage, llm-server api/remediation_run.go); not during its "run again in N min" wait.
// ponytail: matches the server's sentence; give the 409 a reason code if a second refusal needs telling apart.
function isUnknownOutcomeRefusal(message) {
  return /has an unknown outcome.*then confirm that you checked/s.test(message || '');
}

// Improvements the incident does not need. Kept apart from the actions so they never read as its fix.
// StepSource names the runbook line a step follows. The server checked the line against the document, and the
// text is the document's own, so it reads as a citation rather than as NudgeBee's words.
export function StepSource({ source, testId }) {
  const document = trimmedString(source?.document);
  const step = trimmedString(source?.step);
  if (!document || !step) return null;
  const url = trimmedString(source?.url);
  return (
    <Box sx={{ fontSize: 'var(--ds-text-small)', color: 'var(--ds-gray-600)', overflowWrap: 'anywhere' }} data-testid={testId}>
      {'From runbook '}
      {url ? (
        <Link href={url} openInNew secondaryText>
          {document}
        </Link>
      ) : (
        document
      )}
      {`: ${step}`}
    </Box>
  );
}

StepSource.propTypes = {
  source: PropTypes.shape({
    document: PropTypes.string,
    step: PropTypes.string,
    url: PropTypes.string,
  }),
  testId: PropTypes.string,
};

export function OptionalHardening({ items, title = 'Optional hardening — not required to resolve this incident' }) {
  return (
    <Card variant='tinted' tone='neutral' size='sm' elevation='flat'>
      <Box
        sx={{ display: 'flex', flexDirection: 'column', gap: 'var(--ds-space-2)', fontSize: 'var(--ds-text-small)' }}
        data-testid='remediation-optional-hardening'
      >
        <Box sx={{ fontWeight: 'var(--ds-font-weight-medium)' }}>{title}</Box>
        {items.map((h, i) => (
          <Box key={i}>
            {trimmedString(h?.target) ? <Box component='span' sx={{ fontWeight: 'var(--ds-font-weight-medium)' }}>{`${h.target}: `}</Box> : null}
            {h.change}
            {trimmedString(h?.reason) ? <Box component='span' sx={{ color: 'var(--ds-gray-500)' }}>{` — ${h.reason}`}</Box> : null}
          </Box>
        ))}
      </Box>
    </Card>
  );
}

OptionalHardening.propTypes = {
  items: PropTypes.arrayOf(PropTypes.shape({ target: PropTypes.string, change: PropTypes.string, reason: PropTypes.string })).isRequired,
  // The heading; the default keeps the items apart from the fix.
  title: PropTypes.string,
};

// One remediation action: header (label + confidence), the hypothesis it addresses (with reasoning +
// confidence, shown inline — there is no separate hypotheses box), and its command rows. A per-block
// "Run" button runs this action's execute → verify one-by-one, stopping on the first failure.
// A code-fix action carries no command, so it renders the diff instead of command rows.
export function ActionCard({
  index,
  action,
  hypothesis,
  accountId,
  eventId,
  canRun,
  appliedAt,
  onExecuted,
  codeFix,
  alertControls,
  onAlertRuleApplied,
  after,
  decision,
  rollbackDecision,
  planVersion,
  target,
  onPlanStale,
}) {
  const [running, setRunning] = useState(false);
  // Every cluster-changing command runs only after a dialog confirms exactly what runs and where. `confirm`
  // (step, unknown re-run, whole action) is kept while the dialog closes, so it never shows another command.
  const [confirm, setConfirm] = useState({ step: 'apply', unknown: false, block: true });
  // The server refused this step's run because the same command's last run on this account, maybe from
  // another alert's plan, has an unknown outcome. The step then runs only after "I checked, run it again".
  const [unknownRefused, setUnknownRefused] = useState(false);
  useEffect(() => setUnknownRefused(false), [decision?.id]);
  const [confirming, setConfirming] = useState(false);
  const [rollbackRunning, setRollbackRunning] = useState(false);
  const askRun = (step, { unknown = false, block = false } = {}) => {
    setConfirm({ step, unknown, block });
    setConfirming(true);
  };
  const runRollback = async (opts) => {
    if (rollbackRunning || !rollbackRef.current) return;
    setRollbackRunning(true);
    try {
      await rollbackRef.current.run(opts);
    } finally {
      setRollbackRunning(false);
    }
  };
  const [declining, setDeclining] = useState(false);
  const [declineReason, setDeclineReason] = useState('');
  const [marking, setMarking] = useState(false);
  const [markError, setMarkError] = useState('');
  const execRef = useRef(null);
  const verifyRef = useRef(null);
  const rollbackRef = useRef(null);
  const appliedLabel = appliedAt ? formatAppliedAt(appliedAt) : '';

  // A mitigation that gives something up (stops, deletes, reverses a person's change) does not resolve
  // the incident, so it states its cost instead of a likely-to-resolve score. A fix keeps its score.
  const tradeOff = trimmedString(action?.trade_off);
  const kind = trimmedString(action?.kind).toLowerCase();
  const confidence = tradeOff && kind !== 'fix' ? null : formatConfidence(action?.confidence);
  const kindMeta = KIND_META[kind] || null;
  const execCmd = trimmedString(action?.execute_command);
  const verifyCmd = trimmedString(action?.verify_command);
  const rollbackCmd = trimmedString(action?.rollback_command);
  // Set by the server when NudgeBee will not run the verify without a confirmation (not a strict
  // kubectl read): the person checks it themselves, and Run does not chain it.
  const verifyReason = trimmedString(action?.verify_reason);

  const hypText = trimmedString(hypothesis?.hypothesis) || trimmedString(action?.hypothesis);
  const hypConfidence = formatConfidence(hypothesis?.confidence);
  // Only a command-less fix stands in for the code change; a mitigation with a command shows its
  // command rows instead, and must not carry someone else's diff.
  // A change to the alert rule is applied from the card, not by a command, and is not the code fix.
  const ruleChange = action?.alert_rule_change || null;
  const ruleChangeApplied = ruleChange ? isAlertRuleChangeApplied(ruleChange, alertControls) : false;
  // A fix that states its own required change (chart values, infrastructure, another team's process)
  // is not the code fix either: attaching the event's diff to it showed an unrelated change.
  const requiredChange = action?.required_change && trimmedString(action.required_change.change) ? action.required_change : null;
  const showCodeFix = !execCmd && !ruleChange && !requiredChange && trimmedString(action?.kind).toLowerCase() === 'fix' && !!codeFix;
  // How the step reaches the system, decided by the server from the account's executor. Plans saved
  // before delivery existed carry none and keep today's behaviour.
  const delivery = trimmedString(action?.delivery) || 'run';
  const operatorStep = delivery === 'operator';
  // A refused step stays runnable: write permission may have been granted since, and a successful run
  // clears the refusal. The executor enforces permissions either way.
  const runnableHere = !operatorStep || action?.delivery_retry === true;
  const sourceStep = delivery === 'source' && (requiredChange || showCodeFix);
  const deliveryReason = trimmedString(action?.delivery_reason);
  // The decision recorded on this step in this plan version. A step is decided once (Run, Decline or
  // "I ran this", from any surface); a run with an unknown outcome may be run again after acknowledging
  // it, and a run that provably never ran leaves the step open.
  const stepOpen = (row) => !row || (row.status === 'Failed' && readData(row).not_sent === true);
  const inFlight = decision?.status === 'InProgress';
  const outcomeUnknown = decision?.status === 'Unknown' || unknownRefused;
  // Decided for good: nothing more can be done on this step in this plan version. A run in flight shows
  // a disabled Run; an unknown outcome offers "Run again…".
  const decided = !stepOpen(decision) && !outcomeUnknown && !inFlight;
  // A verified or "I ran this" success shows as the Applied chip (appliedCommands); any other success, e.g.
  // a helm step with no exit code, keeps its status here.
  const shownAsApplied = decision?.status === 'Success' && (verifiedSuccess(decision) || readData(decision).manual === true);
  const decisionMeta = decision && !stepOpen(decision) && !shownAsApplied ? describeResolution(decision) : null;
  // The rollback is its own step, with the same rules.
  const rollbackUnknown = rollbackDecision?.status === 'Unknown';
  const rollbackMeta = rollbackDecision && !stepOpen(rollbackDecision) ? describeResolution(rollbackDecision) : null;

  // Record a decision that runs nothing: the operator carried the step out themselves ('manual'), or
  // declined it ('decline', with an optional reason). Either is the step's one decision in this plan.
  const recordDecision = async (slot, reason) => {
    setMarking(true);
    setMarkError('');
    try {
      const res = await apiKubernetes.executeRemediationCommand(
        accountId,
        execCmd,
        eventId,
        undefined,
        slot,
        undefined,
        trimmedString(action?.action),
        {
          planVersion,
          reason,
        }
      );
      if (!res) throw new Error('No response from server.');
      if (onExecuted) await onExecuted();
    } catch (err) {
      // The server's reason, without its package prefix ("remediation: …").
      const reason = (err?.message || '').replace(/^remediation: /, '');
      setMarkError(reason || (slot === 'decline' ? 'Could not record the decline.' : 'Could not record the step as done.'));
      if (onPlanStale) onPlanStale();
    } finally {
      setMarking(false);
    }
  };
  const markDone = () => recordDecision('manual');

  // Run the action's execute command, then (only if it succeeded) its verify command. Rollback is
  // never auto-run. Each row shows its own output live as it runs.
  const runBlock = async ({ acknowledgeUnknown = false, verify = true } = {}) => {
    if (running || !canRun) return;
    setRunning(true);
    try {
      if (execRef.current) {
        const ok = await execRef.current.run({ acknowledgeUnknown });
        if (!ok) return;
        setUnknownRefused(false);
      }
      if (verify && verifyRef.current && !verifyReason) {
        await verifyRef.current.run();
      }
    } finally {
      setRunning(false);
    }
  };
  const confirmRun = () => {
    setConfirming(false);
    if (confirm.step === 'rollback') runRollback({ acknowledgeUnknown: confirm.unknown });
    else runBlock({ acknowledgeUnknown: confirm.unknown, verify: confirm.block });
  };
  // Declinable while nobody has acted: not decided, in flight, or after its own Unknown run (server refuses too);
  // another alert's Unknown run of the same command does not block it.
  // `waiting`: an earlier step on this plan has not succeeded, so the server refuses this run.
  const waiting = Boolean(after && !after.applied);
  const declinable = (execCmd || operatorStep || sourceStep) && !appliedAt && !decided && !inFlight && decision?.status !== 'Unknown';

  return (
    <Card
      variant='outlined'
      tone='neutral'
      size='sm'
      elevation='flat'
      header={
        <Box sx={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 'var(--ds-space-2)' }}>
          <Box sx={{ display: 'flex', alignItems: 'baseline', gap: 'var(--ds-space-2)', minWidth: 0 }}>
            <Box component='span' sx={{ fontWeight: 'var(--ds-font-weight-semibold)', fontSize: 'var(--ds-text-small)' }}>
              {action?.action || 'Remediation'}
            </Box>
          </Box>
          <Box sx={{ display: 'flex', alignItems: 'center', gap: 'var(--ds-space-2)' }}>
            {after ? <Label tone={after.applied ? 'neutral' : 'warning'} size='sm' textTransform='none' text={`After “${after.name}”`} /> : null}
            {kindMeta ? <Label tone={kindMeta.tone} size='sm' text={kindMeta.text} /> : null}
            {appliedAt ? <Label tone='success' size='sm' text={appliedLabel ? `Applied · ${appliedLabel}` : 'Applied'} /> : null}
            {decisionMeta ? (
              <Box component='span' data-testid={`remediation-decision-${index + 1}`}>
                <Label tone={decisionMeta.tone} size='sm' text={decisionMeta.label} />
              </Box>
            ) : null}
            {ruleChangeApplied ? <Label tone='success' size='sm' text='Applied' /> : null}
            {confidence !== null ? (
              // Says what the number measures. The hypothesis below carries its own percentage
              // measuring something different (is this the cause), and two bare "confidence" chips
              // stacked read as a contradiction rather than as two distinct judgements.
              <Box
                sx={{ color: 'var(--ds-gray-500)', fontSize: 'var(--ds-text-small)', whiteSpace: 'nowrap' }}
              >{`${confidence}% likely to resolve`}</Box>
            ) : null}
            {declinable ? (
              <Tooltip title={!canRun ? 'Requires write access' : 'Decline this step; it is recorded with your reason'} placement='bottom'>
                <span>
                  <Button
                    tone='secondary'
                    size='xs'
                    onClick={() => setDeclining(true)}
                    disabled={!canRun || marking || running}
                    data-testid={`remediation-decline-${index + 1}`}
                  >
                    Decline
                  </Button>
                </span>
              </Tooltip>
            ) : null}
            {(operatorStep || sourceStep) && !appliedAt && !decided && !inFlight ? (
              <Tooltip title={!canRun ? 'Requires write access' : `Record that you made this change outside ${getBrandTitle()}`} placement='bottom'>
                <span>
                  <Button
                    tone='secondary'
                    size='xs'
                    onClick={markDone}
                    loading={marking}
                    disabled={!canRun || marking}
                    data-testid={`remediation-mark-done-${index + 1}`}
                  >
                    {operatorStep ? 'I ran this' : 'I made this change'}
                  </Button>
                </span>
              </Tooltip>
            ) : null}
            {execCmd && runnableHere && !decided ? (
              <Tooltip
                title={
                  !canRun
                    ? 'Requires write access'
                    : inFlight
                    ? 'Running. The result is recorded even if you leave this page.'
                    : outcomeUnknown
                    ? 'The last run may have run. Check the cluster before running it again.'
                    : after && !after.applied
                    ? `Apply “${after.name}” first: this change has no effect without it`
                    : 'Run this action (execute, then verify), stopping on failure'
                }
                placement='bottom'
              >
                <span>
                  <Button
                    tone={appliedAt || outcomeUnknown ? 'secondary' : 'primary'}
                    size='xs'
                    onClick={() => askRun('apply', { unknown: outcomeUnknown, block: true })}
                    loading={running}
                    disabled={!canRun || running || inFlight || waiting}
                    data-testid={`remediation-run-action-${index + 1}`}
                  >
                    {outcomeUnknown ? 'Run again…' : appliedAt ? 'Re-run' : 'Run'}
                  </Button>
                </span>
              </Tooltip>
            ) : null}
          </Box>
        </Box>
      }
    >
      <Box sx={{ display: 'flex', flexDirection: 'column', gap: 'var(--ds-space-4)' }}>
        {action?.title ? <Box sx={{ fontSize: 'var(--ds-text-small)', color: 'var(--ds-gray-600)' }}>{action.title}</Box> : null}
        <StepSource source={action?.source} testId={`remediation-source-${index + 1}`} />
        {tradeOff ? (
          <Card variant='tinted' tone='warning' size='sm' elevation='flat' data-testid={`remediation-trade-off-${index + 1}`}>
            <Box sx={{ fontSize: 'var(--ds-text-small)' }}>
              <Box component='span' sx={{ fontWeight: 'var(--ds-font-weight-semibold)' }}>
                Before you run:{' '}
              </Box>
              {tradeOff}
            </Box>
          </Card>
        ) : null}
        {operatorStep ? (
          <Card variant='tinted' tone='warning' size='sm' elevation='flat' data-testid={`remediation-operator-step-${index + 1}`}>
            <Box sx={{ fontSize: 'var(--ds-text-small)' }}>
              <Box component='span' sx={{ fontWeight: 'var(--ds-font-weight-semibold)' }}>
                Run this in your terminal.{' '}
              </Box>
              {deliveryReason || `${getBrandTitle()} cannot run this command on this account.`}
              {action?.delivery_retry === true && !decided ? (
                <Box sx={{ marginTop: 'var(--ds-space-1)' }}>If {getBrandTitle()} has been granted that permission since, run it here.</Box>
              ) : null}
            </Box>
          </Card>
        ) : null}
        {decided && decision?.status === 'Failed' ? (
          <Box sx={{ fontSize: 'var(--ds-text-small)', color: 'var(--ds-gray-600)' }} data-testid={`remediation-step-failed-${index + 1}`}>
            This step ran and failed. Each step is decided once: regenerate the plan for a new proposal before trying again.
          </Box>
        ) : null}
        {markError ? (
          <Card variant='tinted' tone='danger' size='sm' elevation='flat' data-testid={`remediation-mark-done-error-${index + 1}`}>
            <Box sx={{ fontSize: 'var(--ds-text-small)' }}>{markError}</Box>
          </Card>
        ) : null}
        {hypText ? (
          // A reference, not a restatement — the cause and its evidence are listed once above, so the
          // card only needs to say which one it addresses.
          <Box sx={{ fontSize: 'var(--ds-text-small)', color: 'var(--ds-gray-600)' }}>
            <Box component='span' sx={{ fontWeight: 'var(--ds-font-weight-medium)' }}>
              Addresses:{' '}
            </Box>
            {hypText}
            {hypConfidence !== null ? <Box component='span' sx={{ color: 'var(--ds-gray-500)' }}>{` — ${hypConfidence}% likely cause`}</Box> : null}
          </Box>
        ) : null}
        {requiredChange ? <RequiredChangeDetails change={requiredChange} /> : null}
        {showCodeFix ? <CodeFixDetails codeFix={codeFix} /> : null}
        {ruleChange ? (
          <AlertRuleChangeAction
            change={ruleChange}
            controls={alertControls}
            accountId={accountId}
            eventId={eventId}
            canRun={canRun}
            onApplied={onAlertRuleApplied}
          />
        ) : null}
        {execCmd ? (
          <CommandRow
            ref={execRef}
            label='Execute'
            slot='execute'
            tone='info'
            command={execCmd}
            accountId={accountId}
            eventId={eventId}
            canRun={canRun}
            disabled={running || inFlight}
            onExecuted={onExecuted}
            // The step's own ▶ follows its decision: none once decided, and an unknown outcome is run again
            // only through "Run again…", which asks first.
            runnable={runnableHere && !decided && !outcomeUnknown && !waiting}
            planVersion={planVersion}
            onRequestRun={() => askRun('apply', { block: false })}
            onRefused={(message) => {
              setUnknownRefused(isUnknownOutcomeRefusal(message));
              onPlanStale?.();
            }}
          />
        ) : null}
        {verifyCmd ? (
          <CommandRow
            ref={verifyRef}
            label='Verify'
            slot='verify'
            tone='neutral'
            command={verifyCmd}
            // Correlation key: the server attaches this verify's result to the execute attempt.
            executeCommand={execCmd}
            accountId={accountId}
            eventId={eventId}
            canRun={canRun}
            disabled={running}
            onExecuted={onExecuted}
            runnable={runnableHere && !verifyReason && decision?.status !== 'Declined'}
          />
        ) : null}
        {verifyCmd && verifyReason ? (
          <Box sx={{ fontSize: 'var(--ds-text-small)', color: 'var(--ds-gray-600)' }} data-testid={`remediation-verify-check-yourself-${index + 1}`}>
            {verifyReason}
          </Box>
        ) : null}
        {rollbackCmd ? (
          // Rollback is nested in its own box so it reads as separate from the block: "Run" never
          // executes it — it's a manual undo.
          <Card
            variant='tinted'
            tone='neutral'
            size='sm'
            elevation='flat'
            header={
              <Box sx={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 'var(--ds-space-2)' }}>
                <Box sx={{ fontSize: 'var(--ds-text-small)', color: 'var(--ds-gray-500)' }}>Rollback — manual undo, not run by “Run”</Box>
                {rollbackMeta ? (
                  <Box sx={{ display: 'flex', alignItems: 'center', gap: 'var(--ds-space-2)' }}>
                    <Box component='span' data-testid={`remediation-rollback-decision-${index + 1}`}>
                      <Label tone={rollbackMeta.tone} size='sm' text={rollbackMeta.label} />
                    </Box>
                    {rollbackUnknown && runnableHere ? (
                      <Tooltip
                        title={!canRun ? 'Requires write access' : 'The last rollback may have run. Check the cluster before running it again.'}
                      >
                        <span>
                          <Button
                            tone='secondary'
                            size='xs'
                            onClick={() => askRun('rollback', { unknown: true })}
                            disabled={!canRun || running || rollbackRunning}
                            loading={rollbackRunning}
                            data-testid={`remediation-rollback-run-again-${index + 1}`}
                          >
                            Run again…
                          </Button>
                        </span>
                      </Tooltip>
                    ) : null}
                  </Box>
                ) : null}
              </Box>
            }
          >
            <CommandRow
              ref={rollbackRef}
              label='Rollback'
              slot='rollback'
              tone='warning'
              command={rollbackCmd}
              accountId={accountId}
              eventId={eventId}
              canRun={canRun}
              disabled={running || rollbackDecision?.status === 'InProgress'}
              onExecuted={onExecuted}
              // A rollback is its own step, decided once like the action's. An unknown one is run again only
              // through "Run again…", which asks first; the server applies the same wait as for any step.
              runnable={runnableHere && (stepOpen(rollbackDecision) || rollbackDecision?.status === 'InProgress')}
              planVersion={planVersion}
              onRequestRun={() => askRun('rollback')}
              onRefused={onPlanStale}
            />
          </Card>
        ) : null}
      </Box>
      <Modal
        open={confirming}
        handleClose={() => setConfirming(false)}
        width='sm'
        title={confirm.unknown ? 'Run this command again?' : 'Run this command?'}
        confirmText={confirm.unknown ? 'I checked, run it again' : 'Run'}
        onConfirm={confirmRun}
      >
        <Box
          sx={{ display: 'flex', flexDirection: 'column', gap: 'var(--ds-space-2)', fontSize: 'var(--ds-text-small)' }}
          data-testid={`remediation-confirm-${index + 1}`}
        >
          {target ? (
            <Box data-testid={`remediation-confirm-target-${index + 1}`}>
              <Box component='span' sx={{ fontWeight: 'var(--ds-font-weight-semibold)' }}>
                Runs on:{' '}
              </Box>
              {trimmedString(target.account_name) || target.account_id}
            </Box>
          ) : null}
          {confirm.step === 'apply' && kindMeta ? (
            <Box>
              <Label tone={kindMeta.tone} size='sm' text={kindMeta.text} />
            </Box>
          ) : null}
          {confirm.step === 'apply' && tradeOff ? <Box>{`Before you run: ${tradeOff}`}</Box> : null}
          {confirm.unknown ? (
            <Box data-testid={`remediation-rerun-warning-${index + 1}`}>
              No result came back from the last run of this command. It may have run, and its effects may still be in progress. Check the cluster
              before running it again.
            </Box>
          ) : null}
          <CodeBlock code={confirm.step === 'rollback' ? rollbackCmd : execCmd} language='bash' tone='dark' wrap copyToast='Command copied' />
          {confirm.step === 'apply' && rollbackCmd ? (
            <Box sx={{ display: 'flex', flexDirection: 'column', gap: 'var(--ds-space-1)' }}>
              <Box sx={{ color: 'var(--ds-gray-600)' }}>To undo it:</Box>
              <CodeBlock code={rollbackCmd} language='bash' tone='dark' wrap copyToast='Command copied' />
            </Box>
          ) : null}
        </Box>
      </Modal>
      <Modal
        open={declining}
        handleClose={() => setDeclining(false)}
        width='sm'
        title='Decline this step?'
        confirmText='Decline'
        onConfirm={() => {
          setDeclining(false);
          recordDecision('decline', declineReason.trim());
          setDeclineReason('');
        }}
      >
        <Box
          sx={{ display: 'flex', flexDirection: 'column', gap: 'var(--ds-space-2)', fontSize: 'var(--ds-text-small)' }}
          data-testid={`remediation-decline-dialog-${index + 1}`}
        >
          <Box>Nothing runs. The step is recorded as declined, and a new proposal is needed to act on it.</Box>
          {execCmd ? <CodeBlock code={execCmd} language='bash' tone='dark' wrap copyToast='Command copied' /> : null}
          <Input
            label='Reason (optional)'
            value={declineReason}
            onChange={setDeclineReason}
            placeholder='Why not this step?'
            id={`remediation-decline-reason-${index + 1}`}
          />
        </Box>
      </Modal>
    </Card>
  );
}

ActionCard.propTypes = {
  index: PropTypes.number.isRequired,
  action: PropTypes.object.isRequired,
  hypothesis: PropTypes.object,
  accountId: PropTypes.string.isRequired,
  eventId: PropTypes.string,
  canRun: PropTypes.bool.isRequired,
  appliedAt: PropTypes.string,
  onExecuted: PropTypes.func,
  codeFix: PropTypes.object,
  alertControls: PropTypes.object,
  onAlertRuleApplied: PropTypes.func,
  // The action this one must follow; applied is false until that action has run here.
  after: PropTypes.shape({ name: PropTypes.string.isRequired, applied: PropTypes.bool.isRequired }),
  // The run row recorded on this action's step (and its rollback's) in the plan version shown.
  decision: PropTypes.object,
  rollbackDecision: PropTypes.object,
  // The plan version shown, sent with every decision so the server refuses one on a changed plan.
  planVersion: PropTypes.string,
  // Where the plan's commands run (the event's account), shown in the confirmation.
  target: PropTypes.shape({ account_id: PropTypes.string, account_name: PropTypes.string }),
  // Called when a decision is refused, so the panel can fetch the plan again.
  onPlanStale: PropTypes.func,
};

// afterOf resolves an action's "after" to the action it names, and whether that one has been applied.
// With the plan's decisions (decisionsByStep) it is the server's rule: that step succeeded on this plan
// version (run, or "I ran this"), so Run is offered only when the server would run it.
export function afterOf(action, actions, executedCommands, decisions, planVersion) {
  const name = trimmedString(action?.after);
  if (!name) return null;
  const priorIndex = (actions || []).findIndex((a) => trimmedString(a?.action) === name);
  if (priorIndex < 0) return null;
  const prior = actions[priorIndex];
  if (decisions && planVersion) return { name, applied: decisions[`${planVersion}|${priorIndex}:apply`]?.status === 'Success' };
  // A step done outside NudgeBee is recorded under its command, or under "change:<action>" when it is
  // a source change with no command (see "I made this change").
  const cmd = trimmedString(prior.execute_command) || `change:${name}`;
  return { name, applied: !!executedCommands?.[cmd] };
}

// noActionsText is the sentence shown in place of the action list when the plan has none. The
// root-cause card above already prints the summary whenever the plan has a root cause, so printing
// it here too put the same paragraph on screen twice.
export function noActionsText(plan) {
  if (plan?.root_cause && plan?.summary) return '';
  return plan?.summary || 'No automated remediation is recommended: the root cause is not conclusive enough.';
}

// isRemediationPlan reports whether a response is a plan rather than an empty or error body.
export function isRemediationPlan(value) {
  return !!value && typeof value === 'object' && Array.isArray(value.actions);
}

// runnableActionCount is how many of the plan's actions the operator can carry out from the panel:
// those with a command NudgeBee can run, or a change to the alert rule to apply. A fix stated as a
// change to make elsewhere, or a command only the operator can run, is listed but not counted.
export function runnableActionCount(plan) {
  if (!isRemediationPlan(plan)) return 0;
  const runnable = (a) => trimmedString(a?.execute_command) && (a?.delivery !== 'operator' || a?.delivery_retry === true);
  return plan.actions.filter((a) => runnable(a) || a?.alert_rule_change).length;
}

// RemediationPanel renders below the investigation analysis. "Generate Remediation" reuses the
// already-computed investigation as context (no re-investigation) and turns it into a structured plan
// of hypotheses + runnable actions, each with its own Run button.
// Statuses where the problem is genuinely over and remediation is likely moot.
//
// DUPLICATE is deliberately NOT here. It does not mean "already handled" — event_duplicates records
// it as occurrence N of a recurring problem, carrying first_event_id and occurrence_number, and the
// originating event is frequently still open. A problem on its 15th occurrence is the strongest case
// for a durable fix, not a reason to wave the operator off. DUPLICATE is also ~86% of events, so
// treating it as resolved suppressed the panel's whole point on almost every event.
const RESOLVED_STATUSES = ['RESOLVED', 'CLOSED'];

// The page owns the saved plan: it reads it once (savedPlan, with savedPlanReady false until that
// read settles) so the tab can count the plan's actions before the tab is opened, and it is told
// about a plan generated here through onPlanChange. The panel never reads the saved plan itself.
const RemediationPanel = ({ accountId, eventId, nbStatus, savedPlan, savedPlanReady, onPlanChange, resolutions }) => {
  const [plan, setPlan] = useState(savedPlanReady && isRemediationPlan(savedPlan) ? savedPlan : null);
  // The event's alert rule and what can be changed on it: sent with generate so the
  // plan can propose a rule fix, and read back to show when that fix is applied.
  const [alertControls, setAlertControls] = useState(null);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState('');
  // Whether pressing the button again could plausibly succeed. A failed fetch is worth retrying; an
  // investigation that completed with no text is not, and offering a retry there only wastes a click.
  const [errorRetryable, setErrorRetryable] = useState(true);
  // Derived from the page's resolution rows: successfully-executed commands (command → applied timestamp,
  // so Run turns into Re-run on reload), the run rows keyed by plan version and step, and the latest follow-up.
  const executedCommands = useMemo(() => appliedCommands(resolutions), [resolutions]);
  const decisions = useMemo(() => decisionsByStep(resolutions), [resolutions]);
  const followup = useMemo(() => latestFollowup(resolutions), [resolutions]);
  // State, not derived: a "Check now" here sets it before the rows catch up.
  const [lastOutcome, setLastOutcome] = useState(null);
  // The follow-up proposal whose plan was last fetched, so each new plan is fetched once.
  const proposalSeenRef = useRef('');
  const [initializing, setInitializing] = useState(true);
  // The code fix behind a command-less fix action ({files, diff, prUrl}), taken from the log-analysis
  // record rather than the plan, so the diff shown is always the real one.
  const [codeFix, setCodeFix] = useState(null);
  // Running any command requires write access; read-only users can still generate and read the plan
  // but the ▶ / Run buttons are disabled (the server 403s all three command kinds for them anyway).
  const canRun = hasWriteAccess(accountId);
  const autoTriggered = useRef(false);
  const mountedRef = useRef(true);
  useEffect(() => {
    // Set on the way in as well as cleared on the way out. Without the set, StrictMode's dev-mode
    // mount/unmount/mount on one instance leaves the ref false for the pass that actually renders,
    // and every state update guarded by it is silently dropped — the code-fix diff never appeared
    // and an applied command never got its badge, with no error to explain either.
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
    };
  }, []);

  const isResolved = typeof nbStatus === 'string' && RESOLVED_STATUSES.includes(nbStatus.toUpperCase());

  const loadAlertControls = async () => {
    try {
      const controls = await apiKubernetes1.getEventAlertControls({ event_id: eventId, account_id: accountId });
      if (mountedRef.current) setAlertControls(controls);
    } catch (err) {
      console.error('RemediationPanel: failed to load alert rule controls', err);
    }
  };

  // A decision the server refused may have been made on a plan regenerated since: fetch the stored plan
  // again and show it when it is a different version, so the person reviews what would actually run.
  // No stored plan (it went stale when the investigation re-ran): build one, as the page load does.
  const refreshPlan = async () => {
    try {
      const res = await apiKubernetes.getRemediation(accountId, eventId);
      if (!mountedRef.current) return;
      if (!isRemediationPlan(res)) {
        generate();
        return;
      }
      if (res.plan_version === plan?.plan_version) return;
      setPlan(res);
      onPlanChange?.(res);
    } catch (err) {
      console.error('RemediationPanel: failed to refresh the plan', err);
    }
  };

  // The page reads the event's resolution rows and polls them while a run or its follow-up is live, so the
  // panel shows what it is given and asks the page to look again after a decision.
  useEffect(() => setLastOutcome(latestOutcome(resolutions)), [resolutions]);
  // A follow-up proposed a new plan: fetch it once, unless it is already the plan shown.
  const proposedVersion = followup?.outcome === 'proposed' ? followup.proposed_plan_version : '';
  useEffect(() => {
    if (!proposedVersion || proposedVersion === plan?.plan_version || proposalSeenRef.current === proposedVersion) return;
    proposalSeenRef.current = proposedVersion;
    refreshPlan();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [proposedVersion]);
  const loadExecutions = () => {
    if (eventId) window.dispatchEvent(new CustomEvent('nb:event-resolution-changed'));
  };

  const generate = async () => {
    setLoading(true);
    setError('');
    setErrorRetryable(true);
    try {
      // Reuse the stored investigation/RCA text as context so we do not re-investigate.
      let context = '';
      // Whether the context came back empty because the event genuinely has none, or because the
      // fetch failed. Both leave `context` empty, and conflating them told operators an event had no
      // investigation when it had thousands of characters of one — the fetch had simply errored.
      let contextUnavailable = false;
      let contextFailureDetail = '';
      // Surfaces that actually hold something applicable for this event. An action with no command is
      // carried out on one of these, so the server uses this list to decide whether such an action is
      // real — without it the model will still describe a code change it has no artifact for.
      const artifacts = [];
      try {
        const rec = await apiKubernetes.generateAiRecommendation(accountId, eventId, 'pod_log_analysis');
        if (rec && typeof rec === 'object') {
          const fix = extractCodeFix(rec);
          if (mountedRef.current) setCodeFix(fix);
          if (fix) artifacts.push('code_fix');
          // #38925: passing the investigation and the report that already opens with it sends the
          // model the same text twice, crowding the prompt with no added evidence.
          const investigationInReport = reportContainsInvestigation(rec.detailed_response, rec.investigation);
          context = [rec.summary, investigationInReport ? '' : rec.investigation, rec.detailed_response, rec.root_cause_analysis]
            .filter((part) => typeof part === 'string' && part.trim())
            .join('\n\n');
          // Code analysis may already have produced the actual fix (file list + diff) on this same
          // record. Without it the model only sees prose and re-derives a fix from scratch — which is
          // how a code defect ends up "remediated" by a restart. Pass it through verbatim.
          context = [context, formatCodeFixContext(rec)].filter(Boolean).join('\n\n');
        } else if (typeof rec === 'string' && rec.trim()) {
          // The API hands back the server's message in place of the record when the call fails
          // (`...?.data || parseHttpResponseBodyMessage(...)`), so a string here is an error that
          // never threw — the one shape that used to be reported as "this event has no
          // investigation content".
          contextUnavailable = true;
          contextFailureDetail = rec.trim();
        }
      } catch (err) {
        contextUnavailable = true;
        console.error('RemediationPanel: failed to fetch investigation context', err);
      }
      // A tuned threshold is a remediation in its own right, and triage may already have computed one
      // for this event. Fetched separately (different service) and best-effort.
      try {
        const thresholdContext = formatThresholdContext(await apiTriage.getThresholdSuggestion(eventId));
        if (thresholdContext) artifacts.push('threshold');
        context = [context, thresholdContext].filter(Boolean).join('\n\n');
      } catch (err) {
        console.error('RemediationPanel: failed to fetch threshold suggestion', err);
      }
      // An investigation can complete with every field empty (the analyzer gave up, or produced only
      // structured data). The server rejects an empty context with a 400, which surfaced as a bare
      // failure; say plainly that there is nothing to work from instead.
      if (!context.trim()) {
        if (contextUnavailable) {
          setError(`Could not load this event's investigation${contextFailureDetail ? `: ${contextFailureDetail}` : '.'}`);
        } else {
          // Nothing to retry: the investigation completed and produced no text. Saying so plainly
          // beats a red failure and a button that would fail again identically.
          setError('This event has no investigation content to build a remediation from.');
          setErrorRetryable(false);
        }
        return;
      }
      // The event's alert rule, when the plan could change it. Appended after the check above
      // so a rule definition alone never counts as investigation content. Best-effort.
      let alertRule = null;
      try {
        const controls = await apiKubernetes1.getEventAlertControls({ event_id: eventId, account_id: accountId });
        if (mountedRef.current) setAlertControls(controls);
        const built = buildAlertRuleContext(controls, getBrandTitle());
        if (built) {
          artifacts.push('alert_rule');
          alertRule = built.alertRule;
          context = [context, built.text].join('\n\n');
        }
      } catch (err) {
        console.error('RemediationPanel: failed to fetch alert rule controls', err);
      }
      const res = await apiKubernetes.generateRemediation(accountId, eventId, context, artifacts, alertRule);
      if (isRemediationPlan(res)) {
        setPlan(res);
        onPlanChange?.(res);
      } else {
        setError('Could not generate a remediation plan for this event.');
      }
    } catch (e) {
      setError(e?.message || 'Failed to generate remediation.');
    } finally {
      setLoading(false);
    }
  };

  // Once the page's read of the saved plan has settled: restore that plan + past runs, and generate
  // a plan if the event has none. The panel is keyed on event + investigation refresh in the parent,
  // so a fresh mount corresponds to a completed investigation for this event.
  //
  // This mount only happens when the Remediation tab is opened (TabPanel renders its children behind
  // `value === index`), so generation follows someone actually looking for a remediation. It is
  // bounded by the saved-plan check — a plan is generated once per event, not once per visit — and by
  // autoTriggered, which holds across the StrictMode double-mount. Waiting for savedPlanReady is
  // what keeps a tab opened before that read finishes from generating a plan that already exists.
  //
  // The generation itself is not budget-checked server-side, so this is the only place that decides
  // whether the call happens. Anything that needs to cap it belongs on the endpoint, not here.
  useEffect(() => {
    if (!savedPlanReady) return undefined;
    let cancelled = false;
    const init = async () => {
      const loaded = isRemediationPlan(savedPlan);
      if (loaded) {
        setPlan(savedPlan);
        try {
          // A restored rule change shows Applied from the rule's live state.
          if (savedPlan.actions.some((a) => a?.alert_rule_change)) loadAlertControls();
          // A restored plan holds no diff (only generate() sees the analysis record), so fetch it
          // when the plan actually has a command-less fix to show it against. Skipped otherwise so
          // the common all-commands plan costs no extra request.
          const needsCodeFix = savedPlan.actions.some(
            (a) => trimmedString(a?.kind).toLowerCase() === 'fix' && !trimmedString(a?.execute_command) && !trimmedString(a?.required_change?.change)
          );
          if (needsCodeFix) {
            const rec = await apiKubernetes.generateAiRecommendation(accountId, eventId, 'pod_log_analysis');
            if (!cancelled && mountedRef.current) setCodeFix(extractCodeFix(rec));
          }
        } catch (err) {
          console.error('RemediationPanel: failed to load the code fix for the saved plan', err);
        }
      }
      if (cancelled) return;
      setInitializing(false);
      if (!loaded && !autoTriggered.current) {
        autoTriggered.current = true;
        generate();
      }
    };
    init();
    return () => {
      cancelled = true;
    };
    // Runs when the page's read settles, not when a plan generated here comes back as savedPlan.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [savedPlanReady]);

  const resolvedBanner = isResolved ? (
    <Card variant='tinted' tone='neutral' size='sm' elevation='flat'>
      <Box sx={{ display: 'flex', alignItems: 'center', gap: 'var(--ds-space-2)', fontSize: 'var(--ds-text-small)' }}>
        <Box component='span' sx={{ color: 'var(--ds-green-600)', fontWeight: 'var(--ds-font-weight-semibold)' }}>
          ✓
        </Box>
        <Box component='span'>
          <Box component='span' sx={{ fontWeight: 'var(--ds-font-weight-medium)' }}>
            {`This event is ${nbStatus.toLowerCase()}.`}
          </Box>{' '}
          Remediation may not be needed.
        </Box>
      </Box>
    </Card>
  ) : null;

  if (!plan) {
    return (
      <Box sx={{ mt: 'var(--ds-space-4)', display: 'flex', flexDirection: 'column', gap: 'var(--ds-space-2)' }}>
        {resolvedBanner}
        <Box sx={{ display: 'flex' }}>
          {/* The plan now generates on its own when the tab is opened, so the button is what is left
              when that produced nothing — a retry after a failure, or after a plan was cleared. Showing
              it while generation is already running would invite a click that does nothing. */}
          {initializing || loading ? (
            <Box
              sx={{ display: 'flex', alignItems: 'center', gap: 'var(--ds-space-2)', color: 'var(--ds-gray-500)', fontSize: 'var(--ds-text-small)' }}
            >
              <CircularProgress size={16} thickness={5} /> {initializing ? 'Loading remediation…' : 'Generating remediation…'}
            </Box>
          ) : !error || errorRetryable ? (
            <Button tone='primary' size='sm' onClick={generate} data-testid='generate-remediation-btn'>
              {error ? 'Try again' : 'Generate Remediation'}
            </Button>
          ) : null}
        </Box>
        {/* An unretryable message states a fact about the event, not a failure of the system, so it is
            not dressed as one. */}
        {error ? <Box sx={{ color: errorRetryable ? ds.red[500] : ds.gray[600], fontSize: ds.text.small }}>{error}</Box> : null}
      </Box>
    );
  }

  const hypotheses = Array.isArray(plan.hypotheses) ? plan.hypotheses : [];
  const hypByText = {};
  hypotheses.forEach((h) => {
    const key = trimmedString(h?.hypothesis);
    if (key) hypByText[key] = h;
  });
  const actions = Array.isArray(plan.actions) ? plan.actions : [];
  const hardening = Array.isArray(plan.optional_hardening) ? plan.optional_hardening.filter((h) => trimmedString(h?.change)) : [];

  return (
    <Box sx={{ mt: 'var(--ds-space-5)', display: 'flex', flexDirection: 'column', gap: 'var(--ds-space-4)' }}>
      <Box sx={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 'var(--ds-space-2)' }}>
        <Box sx={{ fontWeight: 'var(--ds-font-weight-semibold)', fontSize: 'var(--ds-text-title)', color: 'var(--ds-blue-500)' }}>Remediation</Box>
        <Button tone='secondary' size='xs' onClick={generate} loading={loading} disabled={loading} data-testid='regenerate-remediation-btn'>
          Regenerate
        </Button>
      </Box>

      {error ? <Box sx={{ color: 'var(--ds-red-500)', fontSize: 'var(--ds-text-small)' }}>{error}</Box> : null}

      {resolvedBanner}

      {plan.root_cause ? (
        <Card variant='tinted' tone='neutral' size='sm' elevation='flat'>
          <Box sx={{ fontSize: 'var(--ds-text-small)' }}>
            <Box component='span' sx={{ fontWeight: 'var(--ds-font-weight-medium)' }}>
              Root cause:{' '}
            </Box>
            {plan.root_cause}
          </Box>
          {plan.summary ? (
            <Box sx={{ fontSize: 'var(--ds-text-small)', color: 'var(--ds-gray-600)', mt: 'var(--ds-space-1)' }}>{plan.summary}</Box>
          ) : null}
        </Card>
      ) : null}

      {actions.length === 0 ? (
        <Box sx={{ display: 'flex', flexDirection: 'column', gap: 'var(--ds-space-2)' }}>
          {noActionsText(plan) ? <Box sx={{ fontSize: 'var(--ds-text-small)', color: 'var(--ds-gray-600)' }}>{noActionsText(plan)}</Box> : null}
          {hypotheses.map((h, i) => (
            <HypothesisBlock key={i} hypothesis={h} />
          ))}
        </Box>
      ) : (
        <>
          {hypotheses.length ? (
            <Card variant='tinted' tone='neutral' size='sm' elevation='flat'>
              <Box sx={{ display: 'flex', flexDirection: 'column', gap: 'var(--ds-space-2)' }}>
                <Box sx={{ fontSize: 'var(--ds-text-small)', fontWeight: 'var(--ds-font-weight-medium)' }}>
                  {hypotheses.length > 1 ? 'Candidate causes' : 'Candidate cause'}
                </Box>
                {hypotheses.map((h, i) => (
                  <HypothesisBlock key={i} hypothesis={h} />
                ))}
              </Box>
            </Card>
          ) : null}
          {actions.map((action, idx) => (
            <ActionCard
              key={idx}
              index={idx}
              action={action}
              hypothesis={hypByText[trimmedString(action?.hypothesis)]}
              accountId={accountId}
              eventId={eventId}
              canRun={canRun}
              appliedAt={executedCommands[trimmedString(action?.execute_command) || `change:${trimmedString(action?.action)}`] || ''}
              onExecuted={loadExecutions}
              codeFix={codeFix}
              alertControls={alertControls}
              onAlertRuleApplied={loadAlertControls}
              after={afterOf(action, actions, executedCommands, decisions, plan?.plan_version)}
              decision={decisions[`${plan?.plan_version}|${idx}:apply`] || null}
              rollbackDecision={decisions[`${plan?.plan_version}|${idx}:rollback`] || null}
              planVersion={plan?.plan_version}
              target={plan?.target}
              onPlanStale={() => {
                // A refused decision: the plan or the step's decision changed elsewhere; show both as they are now.
                refreshPlan();
                loadExecutions();
              }}
            />
          ))}
        </>
      )}

      {followup && followup.outcome !== 'superseded' ? <FollowupCheck followup={followup} accountId={accountId} /> : null}
      {plan.outcome_check ? (
        <OutcomeCheck
          check={plan.outcome_check}
          accountId={accountId}
          eventId={eventId}
          canRun={canRun}
          lastOutcome={lastOutcome}
          onChecked={setLastOutcome}
        />
      ) : null}
      {hardening.length ? <OptionalHardening items={hardening} /> : null}
    </Box>
  );
};

RemediationPanel.propTypes = {
  accountId: PropTypes.string,
  eventId: PropTypes.string,
  nbStatus: PropTypes.string,
  savedPlan: PropTypes.object,
  savedPlanReady: PropTypes.bool,
  onPlanChange: PropTypes.func,
  // The event's resolution rows, which the page reads and polls.
  resolutions: PropTypes.array.isRequired,
};

export default RemediationPanel;
