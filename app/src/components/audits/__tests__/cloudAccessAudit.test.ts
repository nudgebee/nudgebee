import { cloudAccessContext, cloudAccessUserLabel, cloudCredentialsSummary, isCloudAccessRecord, EventListing } from '../common';

const attr = (fields: Record<string, unknown>) => JSON.stringify({ route: 'cli_credentials', ...fields });

describe('cloud access audit rows', () => {
  it('names the caller and the run a credential request was for', () => {
    expect(cloudCredentialsSummary(attr({ caller: 'runbook-server', workflow_run_id: 'run-1' }), 'SUCCESS')).toBe(
      'Cloud Credentials Issued by runbook-server for run run-1'
    );
  });

  it('says when credentials went to a step run by hand', () => {
    expect(cloudCredentialsSummary(attr({ caller: 'runbook-server', trigger: 'task_runner' }), 'SUCCESS')).toBe(
      'Cloud Credentials Issued by runbook-server for a task run by hand'
    );
  });

  it('flags a refused request from an unknown caller with no run', () => {
    expect(cloudCredentialsSummary(attr({ caller: '' }), 'FAILURE')).toBe('Cloud Credentials Refused by an unknown caller with no automation run');
  });

  it('adds caller and run to a command row', () => {
    expect(cloudAccessContext(attr({ route: 'execute_cli', caller: 'runbook-server', workflow_run_id: 'run-2' }))).toBe(
      ' by runbook-server for run run-2'
    );
  });

  it('shows an unknown caller, not the collector, for a row with no real user', () => {
    expect(cloudAccessUserLabel(attr({}))).toBe('Unknown Caller');
    expect(cloudAccessUserLabel(attr({ claimed_user_id: 'admin' }))).toBe('Unknown Caller (claimed "admin")');
  });

  it('only treats rows that name their route as cloud access records', () => {
    expect(isCloudAccessRecord(attr({}))).toBe(true);
    expect(isCloudAccessRecord(JSON.stringify({ commands: [], recommendation_id: 'r' }))).toBe(false);
    expect(isCloudAccessRecord('not json')).toBe(false);
  });

  it('lists the credential event type in the filter', () => {
    expect(EventListing).toContain('CLI_CREDENTIALS');
  });
});
