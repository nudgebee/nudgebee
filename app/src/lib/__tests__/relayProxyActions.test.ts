import fs from 'fs';
import path from 'path';

// The api-server's cluster proxy forwards only the action_names in its
// relayProxyActionNames allowlist; anything else is refused. This keeps every
// action_name the UI sends through relayForwardRequest on that list, so a UI
// change that adds one fails here instead of silently breaking in production.
// The api-server side has the mirror test (relay_proxy_allowlist_test.go).

const APP_SRC = path.join(__dirname, '..', '..');
const RELAY_GO = path.join(APP_SRC, '..', '..', 'api-server', 'services', 'api', 'relay.go');

// OSS screens no page imports; their actions stay refused (same list in the mirror test).
const UNMOUNTED = new Set(['KubernetesAlertSilencer.tsx', 'KubernetesSilenceAlertListing.tsx', 'KubernetesMonitoringView.tsx']);

function allowlist(): Set<string> {
  const src = fs.readFileSync(RELAY_GO, 'utf8');
  const block = src.match(/var relayProxyActionNames = map\[string\]bool\{([\s\S]*?)\n\}/);
  if (!block) throw new Error(`relayProxyActionNames not found in ${RELAY_GO}`);
  return new Set([...block[1].matchAll(/"([a-z0-9_]+)":\s*true/g)].map((m) => m[1]));
}

function sourceFiles(dir: string): string[] {
  return fs.readdirSync(dir, { withFileTypes: true }).flatMap((entry) => {
    const full = path.join(dir, entry.name);
    if (entry.isDirectory()) {
      return entry.name === '__tests__' || entry.name === 'api1' ? [] : sourceFiles(full);
    }
    return /\.(jsx?|tsx?)$/.test(entry.name) && !UNMOUNTED.has(entry.name) ? [full] : [];
  });
}

describe('relay proxy allowlist', () => {
  it('allows every action_name the UI sends through relayForwardRequest', () => {
    const allowed = allowlist();
    expect(allowed.size).toBeGreaterThan(0);
    const problems: string[] = [];
    for (const file of sourceFiles(APP_SRC)) {
      const src = fs.readFileSync(file, 'utf8');
      if (!src.includes('relayForwardRequest')) continue;
      for (const m of src.matchAll(/action_name:\s*([^,\n]+)/g)) {
        const literals = [...m[1].matchAll(/['"`]([a-z0-9_]+)['"`]/g)].map((l) => l[1]);
        const rel = path.relative(APP_SRC, file);
        if (literals.length === 0) problems.push(`${rel}: action_name ${m[1].trim()} is not a string literal`);
        for (const name of literals) {
          if (!allowed.has(name)) problems.push(`${rel}: ${name} is not in relayProxyActionNames (api-server relay.go)`);
        }
      }
    }
    expect(problems).toEqual([]);
  });
});
