import PropTypes from 'prop-types';
import dayjs from 'dayjs';
import { Box, Typography } from '@mui/material';
import { Button } from '@ui/Button';
import { Banner } from '@ui/Banner';
import { Label } from '@ui/Label';
import { Card } from '@ui/Card';
import CustomTable from '@shared/tables/CustomTable';
import { ds } from '@utils/colors';
import { canBuildAutomation } from '@components/llm/sopAutomationBrief';

// How each bucket of the plan reads, in the order the plan is summarised.
export const PLAN_BUCKETS = [
  { key: 'automatic', label: 'Automatic', tone: 'success' },
  { key: 'agent', label: 'Assistant reasoning', tone: 'success' },
  { key: 'needs_approval', label: 'Needs approval', tone: 'warning' },
  { key: 'human', label: 'Person', tone: 'info' },
  { key: 'no_capability', label: 'No capability', tone: 'critical' },
  { key: 'no_integration', label: 'No integration', tone: 'critical' },
  { key: 'informational', label: 'Info only', tone: 'neutral' },
];

const bucketOf = (key) => PLAN_BUCKETS.find((bucket) => bucket.key === key) || { label: key, tone: 'neutral' };

// Who acts on a step. A rule the SOP sets ("Do not restart X") has nothing to run but must not read as
// filler, so it is labelled as a rule. A step the account cannot run yet says what to connect.
const stepWho = (step) => {
  if (step.constraint) {
    return <Label tone='warning'>Rule</Label>;
  }
  const bucket = bucketOf(step.bucket);
  if (step.bucket === 'no_integration' && step.missing_integration) {
    return (
      <Label tone={bucket.tone} textTransform='none'>
        {`${bucket.label}: connect ${step.missing_integration}`}
      </Label>
    );
  }
  return <Label tone={bucket.tone}>{bucket.label}</Label>;
};

const Caption = ({ children }) => <Typography sx={{ fontSize: 'var(--ds-text-caption)', color: 'var(--ds-gray-600)' }}>{children}</Typography>;

Caption.propTypes = { children: PropTypes.node };

// What a command does to the system, as the review judged it. Shown only for a plan reviewed before steps
// carried an operation.
const EFFECT_LABELS = { read: 'read-only', write: 'changes the system' };

// What the capability does when called with the step's input. A label only: whether the step needs approval is
// its bucket.
const OPERATION_LABELS = {
  read: { label: 'Read', tone: 'neutral' },
  create: { label: 'Create', tone: 'info' },
  update: { label: 'Update', tone: 'warning' },
  delete: { label: 'Delete', tone: 'critical' },
};

// What the step would run, or why it cannot: the matched capability, a name the model proposed that is
// not in the catalog, or nothing.
const stepCapability = (step) => {
  if (step.capability) {
    const operation = OPERATION_LABELS[step.operation];
    return (
      <Box>
        <Box sx={{ display: 'flex', alignItems: 'center', gap: ds.space[1], flexWrap: 'wrap' }}>
          <Typography sx={{ fontSize: 'var(--ds-text-small)', fontFamily: 'var(--ds-font-mono)' }}>{step.capability}</Typography>
          {operation && (
            <Box data-testid='kb-document-plan-operation'>
              <Label tone={operation.tone}>{operation.label}</Label>
            </Box>
          )}
        </Box>
        <Caption>
          {[step.surface === 'workflow_task' ? 'Workflow task' : 'Agent tool', step.scope, !operation && EFFECT_LABELS[step.effect]]
            .filter(Boolean)
            .join(' · ')}
        </Caption>
        {step.input && <Caption>{step.input}</Caption>}
      </Box>
    );
  }
  if (step.rejected_capability) {
    return <Caption>{`Proposed "${step.rejected_capability}", which is not in the catalog`}</Caption>;
  }
  return <Caption>—</Caption>;
};

// Another page the step points at, and whether a knowledge base the account reads holds it.
const stepReference = (reference) => {
  if (reference.status === 'found') {
    return <Caption key={reference.text}>{`Refers to “${reference.document_title || reference.text}”, in the knowledge base`}</Caption>;
  }
  if (reference.status === 'missing') {
    return (
      <Box
        key={reference.text}
        sx={{ display: 'flex', alignItems: 'center', gap: ds.space[1], flexWrap: 'wrap' }}
        data-testid='kb-document-plan-reference-missing'
      >
        <Label tone='critical'>Reference missing</Label>
        <Caption>{`“${reference.text}” is not in any knowledge base`}</Caption>
      </Box>
    );
  }
  return <Caption key={reference.text}>{`Refers to “${reference.text}”; the knowledge bases could not be checked`}</Caption>;
};

// The step as the document wrote it. An excerpt that is not in the document is called out, since the
// model paraphrased or invented it and the step needs a closer look. Below it: what the step should find
// (the SOP's words, or the review's suggestion), a step too vague to tell whether it worked with a
// suggested rewrite, and the pages it points at.
const stepSource = (step) => (
  <Box>
    <Typography sx={{ fontSize: 'var(--ds-text-small)' }}>{step.title}</Typography>
    {step.excerpt && <Caption>{`“${step.excerpt}”`}</Caption>}
    {step.excerpt && !step.excerpt_found && <Caption>Quote not found in the document</Caption>}
    {step.expected && <Caption>{`Should find: ${step.expected}${step.expected_source === 'document' ? '' : ' (suggested)'}`}</Caption>}
    {step.vague && (
      <Box sx={{ display: 'flex', alignItems: 'center', gap: ds.space[1], flexWrap: 'wrap' }} data-testid='kb-document-plan-vague'>
        <Label tone='warning'>Too vague</Label>
        {step.suggested_rewrite && <Caption>{`Suggested: ${step.suggested_rewrite}`}</Caption>}
      </Box>
    )}
    {(step.references || []).map(stepReference)}
  </Box>
);

// Who reviewed the document, when, and the version of it the plan was made from.
const reviewedLine = ({ reviewedBy, reviewedAt, version }) =>
  [
    reviewedBy ? `Reviewed by ${reviewedBy}` : 'Reviewed',
    reviewedAt && dayjs(reviewedAt).isValid() ? dayjs(reviewedAt).format('D MMM YYYY, HH:mm') : '',
    version ? `version ${version}` : '',
  ]
    .filter(Boolean)
    .join(' · ');

// The reviewable automation plan for one knowledge-base document. A review is generated on request and stored, so
// reopening the document shows the last one with who reviewed it and from which version of the document. The
// review runs in the background and the caller polls it; the caller holds the plan so it survives tab changes.
const KBDocumentPlan = ({ state, onGenerate, onBuildAutomation, canEdit }) => {
  const plan = state?.plan;
  const loading = Boolean(state?.loading);
  const error = state?.error;

  const coverage = plan?.coverage;
  return (
    <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[3] }} data-testid='kb-document-plan'>
      <Box sx={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: ds.space[3] }}>
        <Caption>
          {plan
            ? plan.summary
            : 'Break this document into steps and see which ones the platform can run, which need approval and which need a person.'}
        </Caption>
        <Box sx={{ display: 'flex', gap: ds.space[2], flexShrink: 0 }}>
          <Button
            tone={plan ? 'secondary' : 'primary'}
            size='sm'
            loading={loading}
            disabled={!canEdit || loading}
            tooltip={canEdit ? undefined : 'You need write access to this knowledge base'}
            data-testid='kb-document-plan-generate'
            onClick={onGenerate}
          >
            {plan ? 'Review again' : 'Review as automation plan'}
          </Button>
          {onBuildAutomation && canBuildAutomation(plan) && !loading && (
            <Button
              tone='primary'
              size='sm'
              tooltip='Opens the automation builder with this plan. It asks you to approve its own plan before it builds anything.'
              data-testid='kb-document-plan-build-automation'
              onClick={onBuildAutomation}
            >
              Build automation
            </Button>
          )}
        </Box>
      </Box>
      {plan && (state.reviewedAt || state.version) && (
        <Box data-testid='kb-document-plan-reviewed'>
          <Caption>{reviewedLine(state)}</Caption>
        </Box>
      )}
      {loading && (
        <Box data-testid='kb-document-plan-running'>
          <Caption>Reviewing the document. This can take a few minutes.</Caption>
        </Box>
      )}
      {error && <Banner tone='critical' message={error} />}
      {plan?.truncated && <Banner tone='warning' message='Only part of this document was available or reviewed, so the plan may be missing steps.' />}
      {coverage && (
        <Card variant='tinted' size='sm'>
          <Box sx={{ display: 'flex', alignItems: 'center', gap: ds.space[2], flexWrap: 'wrap' }} data-testid='kb-document-plan-coverage'>
            <Typography sx={{ fontFamily: 'var(--ds-font-display)', fontSize: 'var(--ds-text-body)' }}>
              {`${coverage.automatable_percent ?? 0}% automatable`}
            </Typography>
            {PLAN_BUCKETS.filter((bucket) => coverage[bucket.key] > 0).map((bucket) => (
              <Label key={bucket.key} tone={bucket.tone}>{`${coverage[bucket.key]} ${bucket.label.toLowerCase()}`}</Label>
            ))}
          </Box>
        </Card>
      )}
      {plan && plan.steps.length === 0 && <Caption>No procedure found: this document reads as reference material.</Caption>}
      {plan && plan.steps.length > 0 && (
        <CustomTable
          headers={[{ name: '#' }, { name: 'Step' }, { name: 'Who' }, { name: 'Capability' }, { name: 'Why a person' }]}
          tableData={plan.steps.map((step) => [
            { text: String(step.number) },
            { component: stepSource(step) },
            { component: stepWho(step) },
            { component: stepCapability(step) },
            { text: step.human_reason || '—' },
          ])}
          rowsPerPage={plan.steps.length}
          totalRows={plan.steps.length}
        />
      )}
    </Box>
  );
};

KBDocumentPlan.propTypes = {
  state: PropTypes.shape({
    plan: PropTypes.object,
    loading: PropTypes.bool,
    error: PropTypes.string,
    reviewedBy: PropTypes.string,
    reviewedAt: PropTypes.string,
    version: PropTypes.string,
  }),
  onGenerate: PropTypes.func.isRequired,
  onBuildAutomation: PropTypes.func,
  canEdit: PropTypes.bool,
};

export default KBDocumentPlan;
