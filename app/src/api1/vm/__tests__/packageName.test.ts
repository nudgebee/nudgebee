import fs from 'fs';
import path from 'path';
import { vulnerablePackageName } from '../packageName';

// Shared with the Go side (TestCanonicalVulnerablePackage_SharedNameCases): the
// name a finding is filed under is decided in persist.go, so a case added there
// for a new rule fails here until this copy learns it too.
const FIXTURE = path.resolve(__dirname, '../../../../../api-server/services/vmpackage/testdata/vulnerable_package_names.json');

const cases: Array<{ name: string; source_name: string; source_version: string; want: string }> = JSON.parse(fs.readFileSync(FIXTURE, 'utf8'));

describe('vulnerablePackageName', () => {
  it('has cases to check', () => {
    expect(cases.length).toBeGreaterThan(0);
  });

  it.each(cases)('$name (source $source_name) → $want', ({ name, source_name, source_version, want }) => {
    expect(vulnerablePackageName({ name, source_name, source_version })).toBe(want);
  });
});
