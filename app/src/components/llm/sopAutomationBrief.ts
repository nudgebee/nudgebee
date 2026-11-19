// Turns a reviewed SOP plan into the request the automation builder is started with. The builder still
// plans, asks for approval, builds and validates on its own; this only tells it which steps the review
// found, which capability each one maps to, and which ones must stay behind a person.

// Where the brief waits while the browser moves from the knowledge base to the Automations page: it is
// too long for a URL. The Automations page reads it once and removes it.
export const AUTOMATION_BRIEF_STORAGE_KEY = 'automationAiBrief';

// The query parameter that tells the Automations page a brief is waiting.
export const AUTOMATION_BRIEF_QUERY = 'ai_brief';

// Another page a step points at, and whether a knowledge base the account reads holds it.
export interface SOPPlanReference {
  text: string;
  status: 'found' | 'missing' | 'unchecked';
  document_title?: string;
}

export interface SOPPlanStep {
  number: number;
  title: string;
  step_type: string;
  bucket: string;
  capability?: string;
  surface?: string;
  input?: string;
  effect?: string;
  // What the capability does with the input: 'read' | 'create' | 'update' | 'delete'. A label only.
  operation?: string;
  // What the account has to connect before the capability can run; set on a 'no_integration' step.
  missing_integration?: string;
  human_reason?: string;
  excerpt?: string;
  // The excerpt was found in the document, so it is the SOP's own words rather than the model's.
  excerpt_found?: boolean;
  // A rule the SOP sets ("Do not restart X"): nothing to run, but the automation must keep it.
  constraint?: boolean;
  // What the step should find; expected_source is 'document' when the SOP says it, 'suggested' otherwise.
  expected?: string;
  expected_source?: string;
  // The step does not say what to look at or what result is good enough.
  vague?: boolean;
  suggested_rewrite?: string;
  references?: SOPPlanReference[];
}

export interface SOPPlan {
  title: string;
  summary: string;
  truncated?: boolean;
  steps: SOPPlanStep[];
}

const surfaceName = (surface?: string) => (surface === 'workflow_task' ? 'workflow task' : 'agent tool');

// How the automation should carry a step out.
const stepAction = (step: SOPPlanStep, index: number): string => {
  const n = `${index + 1}. ${step.title}`;
  const via = step.capability ? ` using ${step.capability} (${surfaceName(step.surface)})${step.input ? ` with: ${step.input}` : ''}` : '';
  switch (step.bucket) {
    case 'automatic':
      return `${n}:${via || ' as a read-only step'}. It only reads, so it can run without approval.`;
    case 'needs_approval':
      return `${n}:${via}. It changes the system, so put an approval step before it and run it only when the approval is approved.${
        step.human_reason ? ` Reason: ${step.human_reason}` : ''
      }`;
    case 'agent':
      return `${n}: an AI step that works from the results of the earlier steps; no system call.`;
    case 'human':
      return `${n}: a person must do this, so add an approval or notification step that asks them and waits.${
        step.human_reason ? ` Reason: ${step.human_reason}` : ''
      }`;
    case 'no_capability':
      return `${n}: no platform capability does this yet, so notify a person to do it and continue when they confirm.`;
    case 'no_integration':
      return `${n}:${via}. It needs ${
        step.missing_integration || 'an integration'
      }, which this account has not connected, so notify a person to do it and continue when they confirm.`;
    default:
      return `${n}.`;
  }
};

// What the step should find, as the condition the automation checks before it goes on.
const stepSuccess = (step: SOPPlanStep): string => {
  if (step.expected) {
    return step.expected_source === 'document'
      ? ` Success condition: ${step.expected}.`
      : ` Success condition (suggested by the review, not in the SOP): ${step.expected}.`;
  }
  return step.vague ? ' The SOP does not say what this step should find, so ask me what counts as success.' : '';
};

// One line per step: how to carry it out and what it should find.
const stepLine = (step: SOPPlanStep, index: number): string => `${stepAction(step, index)}${stepSuccess(step)}`;

// The brief for the builder. Information-only steps are left out, as there is nothing to build for them,
// except the rules the SOP sets: the builder is told to keep those. A rule is passed on only in the SOP's
// own words (an excerpt found in the document), so a paraphrase can't reach the builder as a rule.
export const sopAutomationBrief = (plan: SOPPlan): string => {
  const steps = plan.steps.filter((step) => step.bucket !== 'informational');
  const rules = plan.steps.filter((step) => step.constraint && step.excerpt_found && step.excerpt);
  // Pages the SOP points at that no knowledge base holds, from every step: "for rollback, see X" often reads
  // as information only, and is still a procedure the automation must not make up.
  const missing = plan.steps.flatMap((step) => (step.references ?? []).filter((ref) => ref.status === 'missing'));
  const lines = [
    `Build an automation from the reviewed SOP "${plan.title}". ${plan.summary}`.trim(),
    '',
    'Follow these steps in this order:',
    ...steps.map(stepLine),
    '',
    ...(rules.length
      ? ['The SOP sets these rules. Keep them: never add a step that breaks one.', ...rules.map((rule) => `- ${rule.excerpt}`), '']
      : []),
    ...(missing.length
      ? [
          'The SOP points to these pages, which are not in any knowledge base. Do not make up their steps: where the automation needs one, add a step that asks a person to follow it.',
          ...missing.map((ref) => `- ${ref.text}`),
          '',
        ]
      : []),
    'Keep every step that changes a system behind an approval step, and stop the run when an approval is rejected. Use a manual trigger.',
  ];
  if (plan.truncated) {
    lines.push('Only part of the SOP was reviewed, so ask me whether steps are missing before you plan.');
  }
  return lines.join('\n');
};

// Whether the plan has anything an automation could do.
export const canBuildAutomation = (plan?: SOPPlan | null): boolean => Boolean(plan?.steps?.some((step) => step.bucket !== 'informational'));

// Hands a plan to the automation builder: the brief waits in sessionStorage and the browser loads the
// Automations page for the account. A full page load rather than a client-side route change, because the
// plan is reviewed inside b-Cortex, which belongs to the app shell and would otherwise stay open on top of
// the builder. Returns false when the brief could not be stored, in which case nothing navigates.
export const openAutomationBuilder = (
  accountId: string,
  plan: SOPPlan,
  navigate: (url: string) => void = (url) => window.location.assign(url)
): boolean => {
  try {
    sessionStorage.setItem(AUTOMATION_BRIEF_STORAGE_KEY, sopAutomationBrief(plan));
  } catch {
    return false;
  }
  navigate(`/automation?accountId=${encodeURIComponent(accountId)}&${AUTOMATION_BRIEF_QUERY}=sop`);
  return true;
};
