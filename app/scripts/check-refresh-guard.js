#!/usr/bin/env node
/**
 * Stale-response guard gate.
 *
 * `useRefresh` hands a screen a `beginRequest(scope)` claim whose `superseded`
 * flag must be checked before the response writes state. Miss it and a slow
 * refresh landing after a newer filter change overwrites the newer result —
 * the table shows data that does not match its own filters, with no error and
 * no spinner.
 *
 * The guard is per-call-site and therefore forgettable, so it is checked
 * rather than reviewed. This ships before the screen-by-screen rollout on
 * purpose: landing 100+ screens first and adding the gate afterwards leaves it
 * with a backlog of violations it can never be turned on against.
 *
 * Two rules, because one is not enough:
 *
 *   R1 (coverage)  A function that calls `beginRequest` must mention
 *                  `superseded` somewhere inside it. Catches the whole
 *                  await/try-catch style, which has no `.then` to inspect, and
 *                  `.then(namedCallbackDefinedElsewhere)`.
 *   R2 (per-handler)  Inside such a function, every `.then` / `.catch` /
 *                  `.finally` callback — in ANY argument position — that
 *                  writes state must mention `superseded`. Catches a guarded
 *                  `.then` whose `.catch`, second `.then` argument, or
 *                  `.finally` was forgotten, which R1 alone would pass.
 *
 * R2 only looks at callbacks that actually write state (a `setFoo(...)` call),
 * so pure transform steps like `.then((r) => r.json())` are not flagged.
 *
 * An earlier version checked only the first argument of `.then`/`.catch` and
 * selected files by a substring match on "useRefresh". A fresh-context review
 * showed it passing four genuinely unguarded shapes and flagging a file whose
 * only match was a variable named `useRefreshToken`. Both are fixed here, and
 * `__tests__/check-refresh-guard.test.js` pins all of it.
 *
 * Scope: files that call `useRefresh()`. Screens with their own sequencing
 * (`requestCountRef`, `AbortController`) are out of scope — they are not
 * claiming this contract.
 *
 * Escape hatch: `// refresh-guard-exempt: <reason>` on or just above the
 * offending line. Use it when the code cannot write stale state. For R1 the
 * marker counts anywhere inside the function, since the author writes it next
 * to the call being excused rather than on the function header.
 */

const fs = require('fs');
const path = require('path');
const ts = require('typescript');

// Scan root. Defaults to the app's src/; the test suite points it at fixtures.
const SRC = process.argv[2] ? path.resolve(process.argv[2]) : path.resolve(__dirname, '..', 'src');
const EXTS = new Set(['.ts', '.tsx', '.js', '.jsx']);
const EXEMPT = /refresh-guard-exempt/;
const PROMISE_METHODS = new Set(['then', 'catch', 'finally']);
const REPO_ROOT = path.resolve(__dirname, '..', '..');

function walk(dir, out = []) {
  for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
    const full = path.join(dir, entry.name);
    if (entry.isDirectory()) {
      if (entry.name !== 'node_modules') walk(full, out);
    } else if (EXTS.has(path.extname(entry.name))) {
      out.push(full);
    }
  }
  return out;
}

function subtreeHas(node, predicate) {
  let found = false;
  const visit = (n) => {
    if (found) return;
    if (predicate(n)) {
      found = true;
      return;
    }
    ts.forEachChild(n, visit);
  };
  visit(node);
  return found;
}

const isIdent = (name) => (n) => ts.isIdentifier(n) && n.text === name;

/** `useRefresh()` / `useRefresh(...)` actually invoked — not a lookalike identifier. */
const callsUseRefresh = (n) => ts.isCallExpression(n) && ts.isIdentifier(n.expression) && n.expression.text === 'useRefresh';

const callsBeginRequest = (n) =>
  ts.isCallExpression(n) &&
  ((ts.isIdentifier(n.expression) && n.expression.text === 'beginRequest') ||
    (ts.isPropertyAccessExpression(n.expression) && n.expression.name.text === 'beginRequest'));

/** A React state write by convention: setFoo(...) / setFoo.current = ... */
const writesState = (n) => ts.isCallExpression(n) && ts.isIdentifier(n.expression) && /^set[A-Z]/.test(n.expression.text);

const isFunctionLike = (n) => ts.isArrowFunction(n) || ts.isFunctionExpression(n) || ts.isFunctionDeclaration(n) || ts.isMethodDeclaration(n);

const violations = [];

for (const file of walk(SRC)) {
  const text = fs.readFileSync(file, 'utf8');
  if (!text.includes('useRefresh')) continue; // cheap pre-filter only; the AST decides
  const base = path.basename(file);
  if (base.startsWith('useRefresh.')) continue;

  const sf = ts.createSourceFile(file, text, ts.ScriptTarget.Latest, true, ts.ScriptKind.TSX);
  if (!subtreeHas(sf, callsUseRefresh)) continue;

  const lines = text.split('\n');
  const rel = path.relative(REPO_ROOT, file).split(path.sep).join('/');

  const report = (node, message) => {
    const { line } = sf.getLineAndCharacterOfPosition(node.getStart(sf));
    if (EXEMPT.test(lines[line] || '') || EXEMPT.test(lines[line - 1] || '')) return;
    violations.push({ file: rel, line: line + 1, message });
  };

  // R1 points at the whole function, but an author writes the exemption next to
  // the call they mean to excuse. Accept it anywhere inside the function.
  const exemptedWithin = (node) => {
    const from = sf.getLineAndCharacterOfPosition(node.getStart(sf)).line;
    const to = sf.getLineAndCharacterOfPosition(node.getEnd()).line;
    for (let i = from; i <= to; i++) if (EXEMPT.test(lines[i] || '')) return true;
    return false;
  };

  // Check the NEAREST function enclosing each beginRequest() call, not the
  // outermost one that happens to contain it. Matching outside-in let a
  // component with one guarded helper and one unguarded helper pass, because
  // the outer function "mentioned superseded" somewhere.
  const claimFunctions = new Set();
  const collect = (n) => {
    if (callsBeginRequest(n)) {
      for (let cur = n.parent; cur; cur = cur.parent) {
        if (isFunctionLike(cur)) {
          claimFunctions.add(cur);
          break;
        }
      }
    }
    ts.forEachChild(n, collect);
  };
  collect(sf);

  for (const fn of claimFunctions) {
    // R1 — the claim exists but nothing in this function ever reads it.
    if (!subtreeHas(fn, isIdent('superseded'))) {
      if (!exemptedWithin(fn)) report(fn, 'claims beginRequest() but never checks `superseded`');
      continue;
    }
    // R2 — a state-writing promise callback that skipped the guard.
    const scan = (n) => {
      if (ts.isCallExpression(n) && ts.isPropertyAccessExpression(n.expression) && PROMISE_METHODS.has(n.expression.name.text)) {
        for (const arg of n.arguments) {
          if (isFunctionLike(arg) && subtreeHas(arg, writesState) && !subtreeHas(arg, isIdent('superseded'))) {
            report(n.expression.name, `.${n.expression.name.text}() writes state without checking \`superseded\``);
          }
        }
      }
      // Don't descend into a nested claim function; it is checked on its own.
      if (n !== fn && isFunctionLike(n) && claimFunctions.has(n)) return;
      ts.forEachChild(n, scan);
    };
    scan(fn);
  }
}

if (violations.length > 0) {
  console.error(`check-refresh-guard: ${violations.length} unguarded response handler(s):\n`);
  violations.forEach((v) => console.error(`  ${v.file}:${v.line}  ${v.message}`));
  console.error('\nA response that arrives after a newer request must not write state:\n');
  console.error("  const req = beginRequest('rows');");
  console.error('  api.list(filters)');
  console.error('    .then((res) => { if (req.superseded) return; setRows(res.rows); })');
  console.error('    .catch((err) => { if (req.superseded) return; setError(err); });\n');
  console.error('If the code cannot write stale state, add `// refresh-guard-exempt: <reason>`.');
  process.exit(1);
}

console.log('check-refresh-guard: all response handlers guarded.');
