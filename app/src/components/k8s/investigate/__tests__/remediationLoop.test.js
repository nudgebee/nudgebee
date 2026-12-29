import {
  REASON_TEXT,
  attemptsOf,
  chosenOption,
  durationText,
  loopNeedsPoll,
  loopOf,
  optionDescription,
  optionTitle,
  pendingFor,
  phrase,
  plainReason,
  refireLabel,
  resolutionSummary,
  runPhase,
  cameBackOf,
  winningRun,
  isPlanStepRun,
  confirmedByName,
  answerText,
  timelineOf,
  clockOnly,
  prRequestText,
  PR_REPLY_ASK,
  optionMode,
  optionRepoOf,
  repoChangeOf,
  automationOf,
  automationHref,
  optionOfCommand,
  planSteps,
  nextStepOf,
  nextStepOffer,
  stepNote,
  pickableStep,
  triedOptions,
} from '../remediationLoop';
import { decisionsByStep } from '../resolutionStatus';

// Fixtures shaped exactly like the contracts: the C7 read (plan fields top level + loop), C1 run rows, C3 pull
// request rows, the C4 verdict on a run row, and the C5 / C6 event labels.
const plan = {
  root_cause: 'Memory limit 100Mi is below shared_buffers 128MB',
  summary: '',
  plan_version: 'pv1',
  actions: [
    { action: 'Raise memory to 256Mi in the GitOps source', kind: 'fix', confidence: 95 },
    { action: 'Live patch the Deployment to 256Mi', kind: 'mitigation', trade_off: 'Argo CD puts 100Mi back', rollback_command: 'kubectl set ...' },
  ],
};
const loopReady = { plan_status: 'ready', relevance: { alert_state: 'firing', firings_since_plan: 0, runs_since_plan: 0, stale: false } };
const c1 = (over = {}) => ({
  id: 'run-1',
  type: 'CommandExecution',
  resolver_type: 'User',
  resolver_display_name: 'Asha',
  type_reference_id: 'kubectl set resources deploy/db --limits=memory=256Mi',
  status: 'Success',
  created_at: '2026-10-22T20:12:00Z',
  data: {
    source: 'chat',
    tool: 'kubectl',
    command: 'kubectl set resources deploy/db --limits=memory=256Mi',
    approval_key: 'kubectl:scope-1:7f9c1a2e-0000-4000-8000-000000000001',
    approved_by: 'asha@example.com',
    plan_version: 'pv1',
    option: 2,
    exit_code: 0,
    exit_code_reported: true,
    slot: 'execute',
    ...over,
  },
});

describe('loop read (C7)', () => {
  it('is null with the loop off: the response is the plan alone', () => {
    expect(loopOf(plan)).toBeNull();
    expect(loopOf(null)).toBeNull();
    expect(loopOf({ ...plan, loop: loopReady })).toBe(loopReady);
  });

  it('splits pending approvals by where they are answered', () => {
    const loop = {
      pending_approvals: [
        { message_id: 'm1', agent_id: 'a1', tool: 'kubectl', command: 'kubectl delete pod x', created_at: '2026-10-22T20:00:00Z', origin: 'web' },
        { message_id: 'm2', agent_id: 'a2', tool: 'gh', command: 'gh workflow run ci', created_at: '2026-10-22T20:01:00Z', origin: 'slack' },
        {
          message_id: 'm3',
          agent_id: 'a3',
          tool: 'kubectl',
          command: 'kubectl rollout undo deploy/x',
          created_at: '2026-10-22T20:02:00Z',
          origin: 'ms_teams',
        },
      ],
    };
    const { web, thread } = pendingFor(loop);
    expect(web.map((p) => p.message_id)).toEqual(['m1']);
    expect(thread.map((p) => p.message_id)).toEqual(['m2', 'm3']);
  });
});

describe('C1 run records', () => {
  it('finds the option under way on the plan shown, and when it is done', () => {
    expect(chosenOption(plan, [c1()], 'OPEN')).toMatchObject({ option: 2, done: false });
    expect(chosenOption(plan, [c1({ followup: { verdict: 'fixed', verdict_at: '2026-10-22T20:30:00Z' } })], 'OPEN').done).toBe(true);
    expect(chosenOption(plan, [c1()], 'RESOLVED').done).toBe(true);
  });

  it('ignores rollbacks, runs on another plan version and runs with no option', () => {
    expect(chosenOption(plan, [c1({ slot: 'rollback' })], 'OPEN')).toBeNull();
    expect(chosenOption(plan, [c1({ plan_version: 'pv0' })], 'OPEN')).toBeNull();
    expect(chosenOption(plan, [c1({ option: undefined })], 'OPEN')).toBeNull();
  });

  it('counts a pull request raised for an option (C3)', () => {
    const pr = {
      id: 'pr-1',
      type: 'PullRequest',
      status: 'InProgress',
      created_at: '2026-10-22T20:15:00Z',
      type_reference_id: 'https://example.com/pr/1',
      data: { plan_version: 'pv1', option: 1 },
    };
    expect(chosenOption(plan, [pr], 'OPEN')).toMatchObject({ option: 1 });
  });
});

describe('Raise a PR request', () => {
  it('asks for the PR link first, in the same words as the server', () => {
    const action = { action: 'x', required_change: { where: 'code', target: 't', change: 'c', repo: 'example-org/web' } };
    expect(prRequestText({ index: 1, res: { version: 2 }, action, repo: 'https://github.com/example-org/web' })).toBe(
      `Raise a PR for option 1 of plan v2: c in t (repo https://github.com/example-org/web). ${PR_REPLY_ASK}`
    );
  });
  it('names only the repository the PR goes to, never the one the plan wrote (#42887)', () => {
    const action = { action: 'x', required_change: { where: 'code', target: 't', change: 'c', repo: 'example-org/unrelated' } };
    expect(prRequestText({ index: 1, res: { version: 2 }, action })).toBe(`Raise a PR for option 1 of plan v2: c in t. ${PR_REPLY_ASK}`);
  });
});

describe('how an option is carried out (llm-server pickMode and optionRepos)', () => {
  const change = (where, repo = '') => ({ action: 'x', required_change: { where, target: 't', change: 'c', repo } });
  it('a change always made in a repository is a PR; one made elsewhere only when the plan names a repository', () => {
    expect(repoChangeOf(change('code'))).toBe(true);
    expect(repoChangeOf(change('deployment_source'))).toBe(true);
    expect(repoChangeOf(change('infrastructure'))).toBe(false);
    expect(repoChangeOf(change('infrastructure', 'org/infra'))).toBe(true);
    expect(repoChangeOf(change('dependency', 'org/lib'))).toBe(true);
    expect(repoChangeOf(change('process', 'org/infra'))).toBe(false);
  });
  it('one click only for the workload’s own repository', () => {
    const loop = {
      option_repos: [{ option: 1, repo: 'https://github.com/org/web', known: 'workload' }],
    };
    expect(optionMode(change('code', 'org/web'), optionRepoOf(loop, 1))).toBe('pr');
    expect(optionMode(change('deployment_source', 'org/infra'), optionRepoOf(loop, 2))).toBe('pr_pick');
    expect(optionMode(change('code'), optionRepoOf(loop, 3))).toBe('pr_pick');
    expect(optionMode(change('process'), optionRepoOf(loop, 3))).toBe('manual');
    expect(optionMode({ action: 'x', execute_command: 'kubectl get pods' })).toBe('run');
    expect(optionRepoOf({}, 1)).toEqual({ repo: '', known: '', targetMissing: false, targetRef: '', otherEnvs: [] });
  });
});

describe('options, runs and attempts', () => {
  it('names an option in words: a slug title gives way to its description', () => {
    expect(optionTitle({ action: 'Roll back to revision 1' })).toBe('Roll back to revision 1');
    expect(optionTitle({ action: 'set-image', title: 'Update deployment image to nginx:1.27-alpine' })).toBe(
      'Update deployment image to nginx:1.27-alpine'
    );
    expect(optionDescription({ action: 'set-image', title: 'Update deployment image' })).toBe('');
    expect(optionTitle({ action: 'rollback-deployment' })).toBe('Rollback deployment');
    expect(phrase('Roll back a Deployment')).toBe('roll back a Deployment');
    expect(phrase('AWS scale-out')).toBe('AWS scale-out');
  });

  it('reads where a run is from its record and follow-up (C4)', () => {
    expect(runPhase(c1())).toMatchObject({ key: 'checking' });
    expect(runPhase({ ...c1(), status: 'InProgress' })).toMatchObject({ key: 'running' });
    expect(runPhase(c1({ followup: { recheck_at: '2026-10-22T20:20:00Z' } }))).toMatchObject({ key: 'verifying', until: '' });
    expect(runPhase(c1({ followup: { recheck_at: 'x', hold_until: '2026-10-22T20:23:00Z' } }))).toMatchObject({ until: '2026-10-22T20:23:00Z' });
    expect(runPhase(c1({ followup: { verdict: 'not_fixed', verdict_reason: 'fired_again_after_change' } }))).toMatchObject({
      key: 'not_fixed',
      reason: 'the alert fired again after the change',
    });
  });

  it('a failed run changed nothing: the alert cannot come back after it', () => {
    const loop = {
      firings: [
        { event_id: 'a', starts_at: '2026-10-22T20:00:00Z', ends_at: '2026-10-22T20:30:00Z' },
        { event_id: 'b', starts_at: '2026-10-22T21:00:00Z', ends_at: null },
      ],
    };
    expect(cameBackOf({ ...c1(), status: 'Failed' }, loop)).toBeNull();
    expect(cameBackOf(c1(), loop)).toMatchObject({ firedAt: '2026-10-22T21:00:00Z' });
  });

  it('writes reasons as sentences, never as codes', () => {
    Object.keys(REASON_TEXT).forEach((code) => expect(plainReason(code)).not.toMatch(/_/));
    expect(plainReason('written more than 24 h ago')).toBe('written more than 24 h ago');
    expect(plainReason('weird_code')).toBe('');
  });

  it('numbers attempts from the first, newest first, with the plan as a dated line', () => {
    const rows = [
      c1({ followup: { verdict: 'not_fixed', verdict_reason: 'still_firing' } }),
      { ...c1({ followup: { verdict: 'fixed', verdict_reason: 'some_new_code' } }), id: 'run-2', created_at: '2026-10-22T20:40:00Z' },
      { id: 'w1', type: 'WorkflowExecution', status: 'Success', created_at: '2026-10-22T20:50:00Z' },
      { ...c1(), id: 'd1', status: 'Declined' },
    ];
    const entries = attemptsOf({ ...plan, version: 2, generated_at: '2026-10-22T20:30:00Z' }, rows);
    expect(entries.map((e) => (e.kind === 'plan' ? e.title : `${e.k}:${e.title}:${e.result?.text}`))).toEqual([
      '3:Automation run:Checking',
      '2:Live patch the Deployment to 256Mi:Likely fixed',
      'Fix options prepared',
      '1:Live patch the Deployment to 256Mi:Not fixed',
    ]);
    // An unknown reason code is never shown.
    expect(entries[1].reason).toBe('');
    expect(entries[3].reason).toBe('The alert is still firing after the change');
  });

  it('finds the winning run from nb_resolved_by, else the newest fixed run, and says durations plainly', () => {
    const won = { ...c1({ followup: { verdict: 'fixed' } }), id: 'run-9' };
    expect(winningRun([c1(), won], { nb_resolved_by: '{"run_id":"run-9"}' }).id).toBe('run-9');
    expect(winningRun([c1(), won], {}).id).toBe('run-9');
    expect(durationText('2026-10-22T20:00:00Z', '2026-10-22T20:12:00Z')).toBe('12 min');
    expect(durationText('2026-10-22T20:00:00Z', '2026-10-22T23:05:00Z')).toBe('3 h 5 min');
  });
});

describe('polling', () => {
  const soon = Date.parse('2026-10-22T20:20:00Z');
  it('polls only while something moves without the person, and never with the loop off', () => {
    expect(loopNeedsPoll({ loop: null, res: plan, rows: [], nbStatus: 'OPEN' })).toBe(false);
    expect(loopNeedsPoll({ loop: { plan_status: 'preparing' }, res: {}, rows: [], nbStatus: 'OPEN' })).toBe(true);
    expect(loopNeedsPoll({ loop: { ...loopReady, conversation_busy: true }, res: plan, rows: [], nbStatus: 'OPEN' })).toBe(true);
    expect(loopNeedsPoll({ loop: loopReady, res: plan, rows: [], nbStatus: 'OPEN' })).toBe(false);
    expect(loopNeedsPoll({ loop: loopReady, res: plan, rows: [c1()], nbStatus: 'OPEN', now: soon })).toBe(true);
  });

  it('a fixed attempt keeps polling until the event itself is resolved', () => {
    const fixed = c1({ data: { ...c1().data, followup: { verdict: 'fixed', verdict_at: '2026-10-22T20:20:00Z' } } });
    expect(loopNeedsPoll({ loop: loopReady, res: plan, rows: [fixed], nbStatus: 'OPEN', now: soon })).toBe(true);
    expect(loopNeedsPoll({ loop: loopReady, res: plan, rows: [fixed], nbStatus: 'RESOLVED', now: soon })).toBe(false);
  });

  it('an attempt whose check ended, failed or not, stops the polling: it waits on the person', () => {
    const failed = { ...c1({ followup: { verdict: 'not_fixed', done_at: '2026-10-22T20:30:00Z' } }), status: 'Failed' };
    expect(loopNeedsPoll({ loop: loopReady, res: plan, rows: [failed], nbStatus: 'OPEN', now: soon })).toBe(false);
    const unclear = c1({ followup: { verdict: 'unclear', done_at: '2026-10-22T20:30:00Z' } });
    expect(loopNeedsPoll({ loop: loopReady, res: plan, rows: [unclear], nbStatus: 'OPEN', now: soon })).toBe(false);
  });

  it('polls while the attempt runs or its check is under way, and not for a run the check never picked up', () => {
    const later = Date.parse('2026-10-22T23:00:00Z');
    expect(loopNeedsPoll({ loop: loopReady, res: plan, rows: [{ ...c1(), status: 'InProgress' }], nbStatus: 'OPEN', now: later })).toBe(true);
    const checking = c1({ followup: { claimed_at: '2026-10-22T20:13:00Z', hold_until: '2026-10-22T23:30:00Z' } });
    expect(loopNeedsPoll({ loop: loopReady, res: plan, rows: [checking], nbStatus: 'OPEN', now: later })).toBe(true);
    expect(loopNeedsPoll({ loop: loopReady, res: plan, rows: [{ ...c1(), status: 'Failed' }], nbStatus: 'OPEN', now: later })).toBe(false);
  });
});

describe('event labels (C5, C6)', () => {
  it('reads the re-fire label: "fix did not hold" only for the same cause', () => {
    expect(refireLabel({ nb_refire: JSON.stringify({ kind: 'fix_did_not_hold', previous_run_id: 'run-1' }) })).toMatchObject({
      text: 'Fix did not hold',
    });
    expect(refireLabel({ nb_refire: { kind: 'unknown', previous_run_id: 'run-1' } })).toMatchObject({ text: 'Fired again' });
    expect(refireLabel({})).toBeNull();
  });

  it('summarises a resolve by the loop from nb_resolved_by and its run', () => {
    const run = c1({ followup: { verdict: 'fixed', verdict_at: '2026-10-22T20:30:00Z', verdict_reason: '0 OOMKilled for 5 min' } });
    const labels = {
      nb_resolved_by: JSON.stringify({
        run_id: 'run-1',
        verdict: 'fixed',
        cause_key: { what: 'oom', how: 'limit below buffers', against: 'demo/db' },
      }),
    };
    expect(resolutionSummary({ labels, nbStatus: 'RESOLVED', res: plan, rows: [run] })).toEqual({
      clearedBeforeChange: false,
      resolvedAt: '2026-10-22T20:30:00Z',
      cause: plan.root_cause,
      fix: 'kubectl set resources deploy/db --limits=memory=256Mi',
      fixedBy: 'Asha',
      proof: '0 OOMKilled for 5 min',
    });
    expect(resolutionSummary({ labels, nbStatus: 'RESOLVED', res: null, rows: [] }).cause).toBe('oom · limit below buffers · demo/db');
    expect(
      resolutionSummary({ labels: { nb_resolved_by: { run_id: 'run-1', verdict: 'cleared_before_change' } }, nbStatus: 'RESOLVED', rows: [run] })
        .clearedBeforeChange
    ).toBe(true);
  });

  it('reads the labels as the JSON strings T3 writes, and shows nothing for a malformed value', () => {
    const labels = {
      nb_resolved_by: '{"run_id":"run-1","verdict":"cleared_before_change","cause_key":null}',
      nb_refire: '{"kind":"fix_did_not_hold","previous_run_id":"run-1"}',
    };
    expect(resolutionSummary({ labels, nbStatus: 'RESOLVED', res: null, rows: [c1()] })).toMatchObject({ clearedBeforeChange: true, cause: '' });
    expect(refireLabel(labels)).toMatchObject({ text: 'Fix did not hold', previousRunId: 'run-1' });
    const broken = { nb_resolved_by: '{"run_id":"run-1",', nb_refire: 'fix_did_not_hold' };
    expect(resolutionSummary({ labels: broken, nbStatus: 'RESOLVED', rows: [c1()] })).toBeNull();
    expect(refireLabel(broken)).toBeNull();
    expect(refireLabel({ nb_refire: '"just a string"' })).toBeNull();
  });

  it('says nothing unless the event is resolved by the loop', () => {
    expect(resolutionSummary({ labels: {}, nbStatus: 'RESOLVED', rows: [] })).toBeNull();
    expect(resolutionSummary({ labels: { nb_resolved_by: { run_id: 'r' } }, nbStatus: 'OPEN', rows: [] })).toBeNull();
  });
});

describe('isPlanStepRun and confirmedByName', () => {
  it('a chat write with no plan option or step is not a plan step; every other run is', () => {
    expect(isPlanStepRun({ type: 'CommandExecution', data: { source: 'chat', command: 'kubectl delete pod x' } })).toBe(false);
    expect(isPlanStepRun({ type: 'CommandExecution', data: { source: 'chat', option: 1 } })).toBe(true);
    expect(isPlanStepRun({ type: 'CommandExecution', data: { source: 'chat', step: '0:apply' } })).toBe(true);
    expect(isPlanStepRun({ type: 'CommandExecution', data: { source: 'web' } })).toBe(true);
    expect(isPlanStepRun({ type: 'PullRequest', data: {} })).toBe(true);
  });
  it('names the person who confirmed the resolve', () => {
    expect(confirmedByName({ nb_resolved_by: JSON.stringify({ run_id: 'r', confirmed_by_name: 'Asha' }) })).toBe('Asha');
    expect(confirmedByName({ nb_resolved_by: JSON.stringify({ run_id: 'r' }) })).toBe('');
    expect(confirmedByName({})).toBe('');
  });
});

describe('answerText', () => {
  it('names Slack and quotes the note; the tab and chat add nothing', () => {
    expect(answerText('slack', ' after the freeze ')).toBe(' in Slack: “after the freeze”');
    expect(answerText('web', 'ok')).toBe(': “ok”');
    expect(answerText('slack', '')).toBe(' in Slack');
    expect(answerText('ms_teams', 'ok')).toBe(' in Microsoft Teams: “ok”');
    expect(answerText(undefined, undefined)).toBe('');
  });
});

describe('timelineOf: an approved run says what was recorded with its approval', () => {
  const res = { plan_version: 'pv1', actions: [{ action: 'Restart the API', execute_command: 'kubectl rollout restart deploy/api -n shop' }] };
  const row = (data) => ({
    id: 'r1',
    type: 'CommandExecution',
    resolver_type: 'User',
    resolver_display_name: 'Asha',
    status: 'Success',
    created_at: '2026-10-24T10:00:00Z',
    data: { command: 'kubectl rollout restart deploy/api -n shop', option: 1, plan_version: 'pv1', step: '0:apply', ...data },
  });
  const approvedText = (data) =>
    timelineOf({ res, rows: [row(data)], loop: {} })
      .flatMap((it) => it.steps || [])
      .find((st) => st.key === 'approved')?.text;
  it('the note, and Slack when it was approved there', () => {
    expect(approvedText({ approval_note: 'safe now', approved_from: 'slack' })).toBe('Approved by Asha in Slack: “safe now”');
    expect(approvedText({ approval_note: 'safe now', approved_from: 'web' })).toBe('Approved by Asha: “safe now”');
    expect(approvedText({})).toBe('Approved by Asha');
  });
  it('a change a person made carries no approval note', () => {
    expect(approvedText({ manual: true, approval_note: 'x' })).toBe('Made by Asha');
  });
  it('a step marked done with no command is titled by its option and shows no "change:" key as a command', () => {
    const marked = { ...row({ manual: true, command: '', option: undefined, step: '0:apply' }), type_reference_id: 'change:restart_the_api' };
    const [attempt] = attemptsOf(res, [marked]);
    expect(attempt.title).toBe('Restart the API');
    expect(attempt.command).toBe('');
    const ran = timelineOf({ res, rows: [marked], loop: {} })
      .flatMap((it) => it.steps || [])
      .find((st) => st.key === 'ran');
    expect(ran.text).toBe('Marked done');
  });
  it('a rollback step is told as "Rollback", not as the fix it undoes', () => {
    const rollback = row({ slot: 'rollback', step: '0:rollback', option: undefined, command: 'kubectl rollout undo deploy/api -n shop' });
    expect(attemptsOf(res, [rollback])[0].title).toBe('Rollback');
  });
  it('a change a person made reads "Marked done", with its command when it has one: NudgeBee did not run it', () => {
    const ranText = (data) =>
      timelineOf({ res, rows: [row(data)], loop: {} })
        .flatMap((it) => it.steps || [])
        .find((st) => st.key === 'ran')?.text;
    expect(ranText({ manual: true })).toMatch(/^Marked done · /);
    expect(ranText({ manual: true, command: '' })).toBe('Marked done');
    expect(ranText({ exit_code: 0, exit_code_reported: true })).toMatch(/^Ran /);
  });
});

describe('a run the executor refused for permission (#40734)', () => {
  const reason =
    'An error occurred (AccessDeniedException) when calling the DisableRule operation: User: r is not authorized to perform: events:DisableRule';
  const res = { plan_version: 'pv1', actions: [{ action: 'Disable the rule', execute_command: 'aws events disable-rule --name r1' }] };
  const row = (data) => ({
    id: 'r1',
    type: 'CommandExecution',
    status: 'Failed',
    created_at: '2026-10-28T04:56:00Z',
    data: {
      command: 'aws events disable-rule --name r1',
      option: 1,
      plan_version: 'pv1',
      step: '0:apply',
      exit_code: 254,
      exit_code_reported: true,
      error: `[account: prod]\n\n${reason}\nError from tool: command exited with status 254`,
      followup: { verdict: 'not_fixed', verdict_reason: 'change_failed', verdict_at: '2026-10-28T04:57:00Z' },
      ...data,
    },
  });
  const steps = (data) => timelineOf({ res, rows: [row(data)], loop: {}, assistant: 'Nubi' }).flatMap((it) => it.steps || []);
  it('is the person’s step, whatever the re-check said', () => {
    expect(runPhase(row({ refused: true, refused_reason: reason }))).toMatchObject({ key: 'refused', reason });
    expect(runPhase(row({}))).toMatchObject({ key: 'not_fixed' });
  });
  it('the timeline says why it failed', () => {
    const ran = steps({ refused: true, refused_reason: reason }).find((st) => st.key === 'ran');
    expect(ran.text).toMatch(/^Refused /);
    expect(ran.detail).toBe(reason);
    expect(steps({ refused: true, refused_reason: reason }).find((st) => st.key === 'recheck').text).toBe(
      'Re-check: Nubi wasn’t allowed to make the change'
    );
    // Any other failure: the first line of its error that says something.
    expect(steps({}).find((st) => st.key === 'ran').detail).toBe(reason);
  });
  it('decides nothing, like a run that was never sent (llm-server decisionRow.decides)', () => {
    expect(decisionsByStep([row({ refused: true })])).toEqual({});
  });
});

describe("an option that runs the account's own automation (#42459)", () => {
  const action = {
    action: 'Restart nginx',
    kind: 'mitigation',
    automation: { id: 'wf-restart', name: 'Restart VM service', version: 'v-7', inputs: { service: 'nginx', host: 'vm-1', retries: 2 } },
  };
  it('is run by the assistant after an approval, and names the automation and its inputs', () => {
    expect(optionMode(action)).toBe('run');
    expect(automationOf(action)).toEqual({
      id: 'wf-restart',
      name: 'Restart VM service',
      inputs: [
        ['host', 'vm-1'],
        ['retries', '2'],
        ['service', 'nginx'],
      ],
    });
    expect(automationOf({ action: 'x', execute_command: 'kubectl get pods' })).toBeNull();
    expect(automationHref('acct 1', 'wf-restart')).toBe('/automation/wf-restart?accountId=acct%201');
    // An approval's command names its option: the command, or automation:<id>.
    const res = { actions: [{ action: 'Scale', execute_command: 'kubectl scale deploy/api --replicas=3' }, action] };
    expect(optionOfCommand(res, 'automation:wf-restart')).toBe(2);
    expect(optionOfCommand(res, 'kubectl scale deploy/api --replicas=3')).toBe(1);
    expect(optionOfCommand(res, 'automation:wf-other')).toBe(0);
  });
  it("shows the run's state on the timeline with a link to the run", () => {
    const row = (status, data = {}) => ({
      id: 'r1',
      type: 'CommandExecution',
      status,
      status_message: status === 'Failed' ? 'Automation "Restart VM service" ended failed, stopped at step 2 of 3.' : '',
      created_at: '2026-10-27T10:00:00Z',
      updated_at: '2026-10-27T10:20:00Z',
      data: {
        command: 'automation:wf-restart',
        kind: 'automation',
        name: 'Restart VM service',
        url: 'https://example.com/run',
        option: 1,
        step: '0:apply',
        ...data,
      },
    });
    const ran = (status) =>
      timelineOf({ res: { plan_version: 'pv1', actions: [action] }, rows: [row(status)], loop: {} })
        .flatMap((it) => it.steps || [])
        .find((st) => st.key === 'ran');
    expect(ran('InProgress')).toMatchObject({ text: 'Running: automation Restart VM service', href: 'https://example.com/run', live: true });
    expect(ran('Success')).toMatchObject({ text: 'Completed: automation Restart VM service', detail: '' });
    expect(ran('Failed')).toMatchObject({ tone: 'critical', detail: 'Automation "Restart VM service" ended failed, stopped at step 2 of 3.' });
  });
});

describe('steps in order (after)', () => {
  // Shaped like the dev plans: six rule changes each after the one before; a silence then the fix; two alternatives.
  const aws = ['instance-state', 'asg-term', 'rebalance', 'scheduled', 'spot-term', 'decommission'].map((id, i, all) => ({
    action: id,
    kind: 'fix',
    title: `Step ${id}`,
    ...(i ? { after: all[i - 1] } : {}),
  }));
  const churn = [
    { action: 'silence_alert', kind: 'mitigation', title: 'Silence the alert' },
    { action: 'fix_cache_key', kind: 'fix', title: 'Fix the cache key', after: 'silence_alert' },
  ];
  const alternatives = [
    { action: 'raise-memory', kind: 'fix' },
    { action: 'patch-live', kind: 'mitigation' },
  ];

  it('a chain is numbered in order; each step names the one before it', () => {
    expect(planSteps(aws).map((s) => `${s.step}/${s.of} after ${s.prev}`)).toEqual([
      '1/6 after 0',
      '2/6 after 1',
      '3/6 after 2',
      '4/6 after 3',
      '5/6 after 4',
      '6/6 after 5',
    ]);
    expect(nextStepOf(aws, 1)).toBe(2);
    expect(nextStepOf(aws, 6)).toBe(0);
  });

  it('alternatives are no steps; an after naming no option, itself, or a loop is none either', () => {
    expect(planSteps(alternatives)).toEqual([null, null]);
    expect(
      planSteps([
        { action: 'a', after: 'missing' },
        { action: 'b', after: 'b' },
      ])
    ).toEqual([null, null]);
    expect(
      planSteps([
        { action: 'a', after: 'b' },
        { action: 'b', after: 'a' },
      ])
    ).toEqual([null, null]);
  });

  it('two options after the same one are alternatives sharing a prerequisite, and an after naming a shared id links nothing', () => {
    const tree = [{ action: 'a' }, { action: 'b', after: 'a' }, { action: 'c', after: 'a' }];
    expect(planSteps(tree)).toEqual([null, null, null]);
    expect(nextStepOf(tree, 1)).toBe(0);
    expect(pickableStep(tree, 3)).toBe(true);
    expect(planSteps([{ action: 'a' }, { action: 'a' }, { action: 'b', after: 'a' }])).toEqual([null, null, null]);
  });

  it('a mix: a chain beside an alternative, listed out of order', () => {
    const mix = [{ action: 'restart', after: 'config' }, { action: 'scale' }, { action: 'config' }];
    expect(planSteps(mix)).toEqual([{ step: 2, of: 2, prev: 3, chain: 3 }, null, { step: 1, of: 2, prev: 0, chain: 3 }]);
    expect(pickableStep(mix, 1)).toBe(false);
    expect(pickableStep(mix, 2)).toBe(true);
    expect(pickableStep(mix, 3)).toBe(true);
  });

  it('the next step is offered once the attempt settled unfixed; a fixed one ends the chain; a mitigation never does', () => {
    expect(nextStepOffer(aws, 1, 'not_fixed')).toBe(2);
    expect(nextStepOffer(aws, 1, 'unclear')).toBe(2);
    expect(nextStepOffer(aws, 1, 'verifying')).toBe(0);
    expect(nextStepOffer(aws, 1, 'fixed')).toBe(0);
    expect(nextStepOffer(aws, 6, 'not_fixed')).toBe(0);
    expect(nextStepOffer(churn, 1, 'fixed')).toBe(2);
    expect(nextStepOffer(churn, 1, 'running')).toBe(0);
    expect(nextStepOffer(alternatives, 1, 'not_fixed')).toBe(0);
    // A fix after a silence can be picked first.
    expect(pickableStep(churn, 2)).toBe(true);
    expect(pickableStep(aws, 2)).toBe(false);
  });

  it('beside the attempted step: next, tried, not run, after step k; an alternative is not chosen', () => {
    const tried = triedOptions({ plan_version: 'pv', actions: aws }, [
      { type: 'CommandExecution', status: 'Failed', created_at: '2026-10-27T23:26:00Z', data: { option: 1, plan_version: 'pv' } },
      { type: 'CommandExecution', status: 'Success', created_at: '2026-10-27T23:30:00Z', data: { option: 1, plan_version: 'pv', slot: 'rollback' } },
    ]);
    expect(tried).toEqual([1]);
    expect([2, 3].map((n) => stepNote({ options: aws, n, chosen: 1, next: 2, tried }))).toEqual(['next', 'after step 2']);
    expect(stepNote({ options: churn, n: 1, chosen: 2 })).toBe('not run');
    expect(stepNote({ options: alternatives, n: 2, chosen: 1 })).toBe('not chosen');
  });

  it('an attempt on a step says which step it was', () => {
    const res = { plan_version: 'pv', actions: aws };
    const row = { id: 'r1', type: 'CommandExecution', status: 'Failed', created_at: '2026-10-27T23:26:00Z', data: { option: 1, plan_version: 'pv' } };
    expect(attemptsOf(res, [row])[0].title).toBe('Step 1 of 6 · Step instance-state');
    // The card shows a step by its number, not as "Attempt 1", which reads like a retry.
    expect(timelineOf({ res, rows: [row], loop: {} }).find((t) => t.type === 'attempt').step).toBe('Step 1 of 6');
  });

  it('a step run again says which try it is; other attempts are numbered without the steps', () => {
    const res = { plan_version: 'pv', actions: aws };
    const at = (m) => `2026-10-27T23:${m}:00Z`;
    const rows = [
      { id: 'r1', type: 'CommandExecution', status: 'Failed', created_at: at(10), data: { option: 1, plan_version: 'pv' } },
      { id: 'r2', type: 'CommandExecution', status: 'Success', created_at: at(20), data: { option: 1, plan_version: 'pv' } },
      { id: 'r3', type: 'CommandExecution', status: 'Success', created_at: at(30), data: { slot: 'rollback', plan_version: 'pv' } },
    ];
    const attempts = timelineOf({ res, rows, loop: {} }).filter((t) => t.type === 'attempt');
    expect(attempts.map((a) => [a.title, a.step ? '' : a.k])).toEqual([
      ['Step 1 of 6 · Step instance-state', ''],
      ['Step 1 of 6 · try 2 · Step instance-state', ''],
      ['Rollback', 1],
    ]);
  });
});

describe('an alert re-sent while it keeps firing (#44095)', () => {
  // Alertmanager re-sends a still-firing alert every few hours; each arrives as a new event with the alert's start.
  const firings = Array.from({ length: 10 }, (_, i) => ({
    event_id: `f${i}`,
    starts_at: '2026-11-08T00:54:00Z',
    ends_at: null,
    status: 'FIRING',
    nb_status: i ? 'DUPLICATE' : 'OPEN',
  }));
  it('says how many times it was sent, not a range of one minute', () => {
    const fired = timelineOf({ res: {}, rows: [], loop: { firings } }).find((t) => t.type === 'alert' && t.kind === 'fired');
    expect(fired.text).toBe('Alert fired · still firing, sent 10 times');
  });
  it('keeps the range when the firings started at different times', () => {
    const spread = firings.map((f, i) => ({ ...f, starts_at: new Date(Date.parse(f.starts_at) + i * 600000).toISOString() }));
    const fired = timelineOf({ res: {}, rows: [], loop: { firings: spread } }).find((t) => t.type === 'alert' && t.kind === 'fired');
    expect(fired.text).toBe(`Alert fired · still firing, 10 alerts ${clockOnly(spread[0].starts_at)}–${clockOnly(spread[9].starts_at)}`);
  });
});

describe('a run with no recorded result (#42888)', () => {
  const res = { plan_version: 'pv1', actions: [{ action: 'Raise the timeout', execute_command: 'gcloud run services update api --timeout 60' }] };
  const row = {
    id: 'r1',
    type: 'CommandExecution',
    status: 'Unknown',
    status_message: 'No result was recorded. The command may have run.',
    created_at: '2026-10-30T07:53:02Z',
    updated_at: '2026-10-30T08:08:33Z',
    data: { command: 'gcloud run services update api --timeout 60', option: 1, plan_version: 'pv1', step: '0:apply', reaped: true },
  };
  it('reads "Outcome unknown" at the approval time, never "Ran" when the server gave up on it', () => {
    const ran = timelineOf({ res, rows: [row], loop: {}, assistant: 'Nubi' })
      .flatMap((it) => it.steps || [])
      .find((st) => st.key === 'ran');
    expect(ran.text).toMatch(/^Outcome unknown /);
    expect(ran.detail).toBe('No result was recorded. The command may have run.');
    expect(ran.at).toBe('2026-10-30T07:53:02Z');
  });
});
