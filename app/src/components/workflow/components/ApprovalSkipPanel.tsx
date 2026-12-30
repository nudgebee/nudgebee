import React, { useEffect, useState } from 'react';
import dayjs from 'dayjs';
import { Box, Typography } from '@mui/material';
import { Button } from '@ui/Button';
import { Callout } from '@ui/Callout';
import { Input } from '@ui/Input';
import { Modal } from '@ui/Modal';
import { toast } from '@ui/Toast';
import { ds } from '@utils/colors';
import apiWorkflow from '@api1/workflow';
import type { ApprovalSkip, ApprovalSkipChange, ApprovalSkipCheck } from '@api1/workflow/types';
import { hasDeleteAccess, hasFeatureAccessForAccount, isSuperAdmin, isTenantAdmin } from '@lib/auth';
import { parseHttpResponseBodyMessage } from 'src/utils/common';

/**
 * "Run without approval" (#44556): an account admin lets one proven approval
 * step answer itself. The server decides; this panel asks it (Check), shows
 * why not, and sets or removes the mark.
 */

const REQUIRED_RUNS = 3;
const FEATURE = 'AUTOMATION_STEP_RUNS_WITHOUT_APPROVAL';
const MAX_UNDO_CHARS = 1000;

/** Why a step may not run without approval, by the server's reason code. */
export const APPROVAL_SKIP_REASONS: Record<string, string> = {
  feature_off: 'Not enabled for this account.',
  agent_automation: 'This automation belongs to an agent. Its approval steps always ask.',
  not_published: 'The automation has no published version. Publish it first.',
  draft_differs: 'The draft differs from the published version. Publish it first.',
  not_approval_step: 'This is not a top-level approval step in the published version.',
  nested_step: 'A step inside another step has the same id as this one.',
  options_not_fixed: 'The approval options are not a written-out list.',
  no_change_step: 'No step after this approval changes anything, so there is nothing to approve.',
  several_change_steps: 'More than one step changes something. Only one may.',
  other_change: 'A step inside another step, or a hook, changes something.',
  templated_steps: 'Some steps come from a template.',
  condition_not_simple: 'The step that makes the change does not wait for a single answer of this approval.',
  delete_step: 'The change deletes something. A delete always asks.',
  not_limited_step:
    'The step that makes the change has no limit of its own. Only a horizontal rightsize with a min and max can run without approval.',
  matrix: 'The step that makes the change runs once per item of a list.',
  templated_target: 'What the step changes, or by how much, comes from a template.',
  other_account: 'The step that makes the change acts on another account.',
  no_limit: 'The step that makes the change has no min or max in the direction it scales.',
  too_few_clean_runs: `It needs ${REQUIRED_RUNS} runs approved by a person with no failure. Only runs still kept in the run history count.`,
};

export const describeApprovalSkipReason = (code: string): string => APPROVAL_SKIP_REASONS[code] || `Not allowed (${code}).`;

const formatAllowedAt = (at?: string): string => {
  const d = at ? dayjs(at) : null;
  return d?.isValid() ? d.format('D MMM YYYY') : 'an unknown date';
};

/** "Runs without approval, allowed by <name> on <date>" for a mark. */
export const describeApprovalSkip = (skip: Pick<ApprovalSkip, 'allowed_by_name' | 'allowed_at'>): string =>
  `Runs without approval, allowed by ${skip.allowed_by_name || 'an account admin'} on ${formatAllowedAt(skip.allowed_at)}`;

const replicas = (n: number) => `${n} ${n === 1 ? 'replica' : 'replicas'}`;

/**
 * What marking lets happen with nobody approving, in one sentence, e.g.
 * "scale will scale Deployment shop/checkout up to 5 replicas (never above 10) with no person approving."
 */
export const describeApprovalSkipChange = (change?: ApprovalSkipChange | null): string => {
  if (!change) return 'The step after this approval will make its change with no person approving.';
  const amount = change.change_to != null ? `to ${replicas(change.change_to)}` : `by ${replicas(change.change_by ?? 0)}`;
  const limit = change.direction === 'up' ? `never above ${change.limit}` : `never below ${change.limit}`;
  const what = `scale ${change.kind} ${change.namespace}/${change.name} ${change.direction} ${amount} (${limit})`;
  const verb = change.pull_request ? `will open a pull request to ${what}` : `will ${what}`;
  return `${change.step_id} ${verb} with no person approving.`;
};

/**
 * The line a run's approval step reads when it answered from a mark instead of
 * asking, or null when a person answered it.
 */
export const ranWithoutApprovalText = (output: unknown): string | null => {
  let o = output as Record<string, any> | null | undefined;
  if (typeof output === 'string') {
    try {
      o = JSON.parse(output);
    } catch {
      return null;
    }
  }
  if (!o || typeof o !== 'object' || o.ran_without_approval !== true) return null;
  return `Ran without approval, allowed by ${o.allowed_by_name || 'an account admin'} on ${formatAllowedAt(o.allowed_at)}`;
};

interface ApprovalSkipPanelProps {
  accountId: string;
  workflowId: string;
  taskId: string;
  /** The step's current mark, from workflow_get. */
  skip?: ApprovalSkip | null;
  /** Called with the new mark (or null) after a check, mark or removal changes it. */
  onSkipChange?: (taskId: string, skip: ApprovalSkip | null) => void;
  /** Changes when the workflow is saved or published; a check of an older definition is dropped. */
  definitionVersion?: string;
}

const ApprovalSkipPanel: React.FC<ApprovalSkipPanelProps> = ({ accountId, workflowId, taskId, skip, onSkipChange, definitionVersion }) => {
  // The server admits a super admin, a tenant admin, or account_admin on this
  // account (hasDeleteAccess: the account_admin accounts in the session).
  const canAct = isSuperAdmin() || isTenantAdmin() || hasDeleteAccess(accountId);
  const [check, setCheck] = useState<ApprovalSkipCheck | null>(null);
  const [undo, setUndo] = useState('');
  const [busy, setBusy] = useState<'check' | 'mark' | 'remove' | null>(null);
  const [confirming, setConfirming] = useState(false);
  // Account-or-tenant, as the server decides; null while loading. Fails closed.
  const [featureOn, setFeatureOn] = useState<boolean | null>(null);

  useEffect(() => {
    let active = true;
    hasFeatureAccessForAccount(FEATURE, accountId)
      .then((on) => active && setFeatureOn(on))
      .catch(() => active && setFeatureOn(false));
    return () => {
      active = false;
    };
  }, [accountId]);

  // A save or publish changes the definition: the last check and undo note were for the old one.
  useEffect(() => {
    setCheck(null);
    setUndo('');
    setConfirming(false);
  }, [definitionVersion]);

  const runCheck = async () => {
    setBusy('check');
    try {
      const response = await apiWorkflow.checkApprovalSkip(accountId, workflowId, taskId);
      const err = parseHttpResponseBodyMessage(response);
      if (err || !response.data) {
        toast.error(err || 'Could not check this step.');
        return;
      }
      setCheck(response.data);
      // The mark may have gone (an edit or a failed run removes it) or come from elsewhere.
      const next = response.data.skip ?? null;
      if (next?.allowed_at !== skip?.allowed_at) onSkipChange?.(taskId, next);
    } finally {
      setBusy(null);
    }
  };

  const mark = async () => {
    setConfirming(false);
    setBusy('mark');
    try {
      const response = await apiWorkflow.updateApprovalSkip(accountId, workflowId, taskId, true, undo.trim());
      const err = parseHttpResponseBodyMessage(response);
      if (err || !response.data) {
        toast.error(err || 'Could not mark this step.');
        return;
      }
      onSkipChange?.(taskId, response.data);
      setCheck(null);
      setUndo('');
      toast.success('This step now runs without approval.');
    } finally {
      setBusy(null);
    }
  };

  const remove = async () => {
    setBusy('remove');
    try {
      const response = await apiWorkflow.updateApprovalSkip(accountId, workflowId, taskId, false);
      const err = parseHttpResponseBodyMessage(response);
      if (err) {
        toast.error(err);
        return;
      }
      onSkipChange?.(taskId, null);
      setCheck(null);
      toast.success('This step asks for approval again.');
    } finally {
      setBusy(null);
    }
  };

  // Off for this account: nothing to offer, unless a mark is left to see and remove.
  if (!featureOn && !skip) return null;

  const featureOff = !!check?.reasons?.includes('feature_off');
  const undoTrimmed = undo.trim();
  const undoError = [...undoTrimmed].length > MAX_UNDO_CHARS ? `At most ${MAX_UNDO_CHARS} characters.` : undefined;
  const canMark = canAct && !skip && !!check?.eligible && undoTrimmed.length > 0 && !undoError;

  return (
    <Box
      data-testid='approval-skip-panel'
      sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[3], mt: ds.space[5], pt: ds.space[4], borderTop: `1px solid ${ds.gray[200]}` }}
    >
      <Box>
        <Typography sx={{ fontSize: ds.text.bodyLg, fontWeight: ds.weight.semibold, color: ds.gray[700] }}>Run without approval</Typography>
        <Typography sx={{ fontSize: ds.text.small, color: ds.gray[600], mt: ds.space[1] }}>
          {`Once this step has ${REQUIRED_RUNS} approved runs with no failure, an account admin can let it answer itself. Any edit to the automation takes this away.`}
        </Typography>
      </Box>

      {skip && (
        <Box data-testid='approval-skip-marked' sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[2] }}>
          <Callout tone='success' message={describeApprovalSkip(skip)} />
          {skip.undo && (
            <Typography sx={{ fontSize: ds.text.small, color: ds.gray[700], whiteSpace: 'pre-wrap' }}>
              <strong>To undo the change: </strong>
              {skip.undo}
            </Typography>
          )}
        </Box>
      )}

      {!canAct && <Callout tone='info' message='Only an account admin can check or change this.' />}

      {check && featureOff && <Callout tone='info' data-testid='approval-skip-feature-off' message='Not enabled for this account' />}

      {check && !featureOff && (
        <Box data-testid='approval-skip-result' sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[2] }}>
          <Typography sx={{ fontSize: ds.text.body, fontWeight: ds.weight.medium, color: ds.gray[700] }}>
            {`${check.clean_runs} of ${check.required_runs || REQUIRED_RUNS} clean runs`}
          </Typography>
          {check.reasons.length > 0 && (
            <Box component='ul' sx={{ m: 0, pl: ds.space[5], display: 'flex', flexDirection: 'column', gap: ds.space[1] }}>
              {check.reasons.map((code) => (
                <Typography
                  component='li'
                  key={code}
                  data-testid={`approval-skip-reason-${code}`}
                  sx={{ fontSize: ds.text.small, color: ds.gray[700] }}
                >
                  {describeApprovalSkipReason(code)}
                </Typography>
              ))}
            </Box>
          )}
          {check.eligible && !skip && (
            <Input
              type='textarea'
              label='How to undo the change'
              required
              value={undo}
              onChange={setUndo}
              disabled={!canAct}
              error={undoError}
              help='Tell whoever is on call how to reverse what the next step changes.'
              placeholder='e.g. Scale the deployment back to its previous replica count.'
              data-testid='approval-skip-undo-input'
            />
          )}
        </Box>
      )}

      <Box sx={{ display: 'flex', gap: ds.space[2] }}>
        <Button
          id='approval-skip-check-btn'
          tone='secondary'
          size='sm'
          onClick={runCheck}
          disabled={!canAct || busy !== null}
          loading={busy === 'check'}
        >
          Check
        </Button>
        {check?.eligible && !skip && !featureOff && (
          <Button
            id='approval-skip-mark-btn'
            tone='primary'
            size='sm'
            onClick={() => setConfirming(true)}
            disabled={!canMark || busy !== null}
            loading={busy === 'mark'}
          >
            Mark
          </Button>
        )}
        {skip && (
          <Button
            id='approval-skip-remove-btn'
            tone='danger'
            size='sm'
            onClick={remove}
            disabled={!canAct || busy !== null}
            loading={busy === 'remove'}
          >
            Remove
          </Button>
        )}
      </Box>

      <Modal
        open={confirming}
        handleClose={() => setConfirming(false)}
        title='Run without approval?'
        width='sm'
        confirmText='Mark'
        onConfirm={mark}
        confirmDisabled={!canMark || busy !== null}
      >
        <Box data-testid='approval-skip-confirm' sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[3] }}>
          <Typography sx={{ fontSize: ds.text.body, color: ds.gray[700] }}>{describeApprovalSkipChange(check?.change)}</Typography>
          <Typography sx={{ fontSize: ds.text.small, color: ds.gray[700], whiteSpace: 'pre-wrap' }}>
            <strong>To undo the change: </strong>
            {undoTrimmed}
          </Typography>
          <Typography sx={{ fontSize: ds.text.small, color: ds.gray[600] }}>Any edit to the automation, or a failed run, takes this away.</Typography>
        </Box>
      </Modal>
    </Box>
  );
};

export default ApprovalSkipPanel;
