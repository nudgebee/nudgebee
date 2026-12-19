/**
 * Pins what the gate must catch. Every case here is a shape an earlier version
 * of the script let through — a fresh-context review found four of them, so
 * the rules are regression-tested rather than spot-checked by hand.
 */
const { execFileSync } = require('child_process');
const fs = require('fs');
const os = require('os');
const path = require('path');

const SCRIPT = path.resolve(__dirname, '..', 'check-refresh-guard.js');

let root;
beforeEach(() => {
  root = fs.mkdtempSync(path.join(os.tmpdir(), 'refresh-guard-'));
});
afterEach(() => {
  fs.rmSync(root, { recursive: true, force: true });
});

/** Runs the gate over a single fixture file. Returns { code, out }. */
function run(source, name = 'fixture.tsx') {
  fs.writeFileSync(path.join(root, name), source, 'utf8');
  try {
    return { code: 0, out: execFileSync(process.execPath, [SCRIPT, root], { encoding: 'utf8' }) };
  } catch (err) {
    return { code: err.status, out: `${err.stdout || ''}${err.stderr || ''}` };
  }
}

const preamble = `import useRefresh from '@hooks/useRefresh';
export function S(api, setRows, setErr, setLoading) {
  const { beginRequest } = useRefresh();`;

describe('check-refresh-guard', () => {
  it('passes a correctly guarded .then / .catch pair', () => {
    expect(
      run(`${preamble}
  const load = () => {
    const req = beginRequest('rows');
    api.list()
      .then((r) => { if (req.superseded) return; setRows(r); })
      .catch((e) => { if (req.superseded) return; setErr(e); });
  };
  return load;
}`).code
    ).toBe(0);
  });

  it('catches await + try/catch with no .then to inspect', () => {
    const { code, out } = run(`${preamble}
  const load = async () => {
    const req = beginRequest('rows');
    try { setRows(await api.list()); } catch (e) { setErr(e); }
    void req;
  };
  return load;
}`);
    expect(code).toBe(1);
    expect(out).toContain('never checks `superseded`');
  });

  it('catches a named callback passed to .then', () => {
    const { code } = run(`${preamble}
  const onOk = (r) => setRows(r);
  const load = () => {
    const req = beginRequest('rows');
    api.list().then(onOk);
    void req;
  };
  return { load, onOk };
}`);
    expect(code).toBe(1);
  });

  it('catches a rejection handler in the second argument of .then', () => {
    const { code, out } = run(`${preamble}
  const load = () => {
    const req = beginRequest('rows');
    api.list().then((r) => { if (req.superseded) return; setRows(r); }, (e) => setErr(e));
  };
  return load;
}`);
    expect(code).toBe(1);
    expect(out).toContain('.then() writes state');
  });

  it('catches a .finally that writes state', () => {
    const { code, out } = run(`${preamble}
  const load = () => {
    const req = beginRequest('rows');
    api.list()
      .then((r) => { if (req.superseded) return; setRows(r); })
      .finally(() => setLoading(false));
  };
  return load;
}`);
    expect(code).toBe(1);
    expect(out).toContain('.finally() writes state');
  });

  // One guarded helper used to vouch for the whole component, so a second
  // unguarded helper beside it slipped through.
  it('checks each helper separately when one component has several', () => {
    const { code, out } = run(`${preamble}
  const loadA = () => {
    const req = beginRequest('a');
    api.list().then((r) => { if (req.superseded) return; setRows(r); });
  };
  const loadB = async () => {
    const req = beginRequest('b');
    try { setRows(await api.list()); } catch (e) { setErr(e); }
    void req;
  };
  return { loadA, loadB };
}`);
    expect(code).toBe(1);
    expect(out).toContain('never checks `superseded`');
    expect(out.match(/never checks/g)).toHaveLength(1); // only loadB
  });

  it('ignores a pure transform step that writes no state', () => {
    expect(
      run(`${preamble}
  const load = () => {
    const req = beginRequest('rows');
    api.list()
      .then((r) => r.json())
      .then((j) => { if (req.superseded) return; setRows(j); });
  };
  return load;
}`).code
    ).toBe(0);
  });

  it('ignores a file whose only match is a lookalike identifier', () => {
    expect(
      run(`const useRefreshToken = 1;
export const go = (setRows) => fetch('/x').then((r) => r.json()).then((j) => setRows(j + useRefreshToken));`).code
    ).toBe(0);
  });

  it('honours the exemption comment', () => {
    expect(
      run(`${preamble}
  const load = () => {
    const req = beginRequest('rows');
    // refresh-guard-exempt: telemetry ping, writes no screen state
    api.list().then(() => setLoading(false));
    void req;
  };
  return load;
}`).code
    ).toBe(0);
  });
});
