# Security pass — shared by `/review-pr` and `/ship`

A dedicated security read of a diff, run as its own pass so it doesn't get diluted into a
general review. Keep this file generic: it is published to the public repo, so no incident
details, ticket links, customer names, or exploit notes go here or into what the pass posts
on a public PR.

## How to run it

1. **Skip** when the diff has no runtime surface (docs, tests-only, CI config, comments). Say so
   in one line.
2. Spawn a **fresh-context subagent** (Task/Agent tool). Give it: the diff, the list of changed
   files (readable at their full paths), and this file. Not your own review notes — it should
   form its own read.
   - Tell it to load the [`security-audit`](../security-audit/SKILL.md) skill in **guidance
     mode**. That means no output directory and no six-phase run. Have it apply that skill's
     core principles: the candidate gate (lower-trust principal, input, control, crossed
     boundary, concrete result), "defense-in-depth gaps are not vulnerabilities", and the
     severity anchors.
   - Have it read only the domain file(s) for areas the diff actually touches, and none
     otherwise:
     - [`DATA-ISOLATION-AND-LIFECYCLE.md`](../security-audit/DATA-ISOLATION-AND-LIFECYCLE.md) for tenant or account scoping
     - [`PROTOCOLS-RPC-AND-MESSAGING.md`](../security-audit/PROTOCOLS-RPC-AND-MESSAGING.md) for RPC actions, the relay, webhooks or queues
     - [`AI-AND-LLM.md`](../security-audit/AI-AND-LLM.md) for agent tools or LLM output reaching a command or query
     - [`WEB-PROTOCOL-AND-AUTH.md`](../security-audit/WEB-PROTOCOL-AND-AUTH.md) for sessions, the gateway or OAuth
     - [`CLOUD-AND-DEPLOYMENT.md`](../security-audit/CLOUD-AND-DEPLOYMENT.md) for Helm, RBAC or IAM templates
     - [`SUPPLY-CHAIN-AND-RELEASE.md`](../security-audit/SUPPLY-CHAIN-AND-RELEASE.md) for CI, dependencies or images
   - If `docs/ee/security-review-context.md` exists, have it read that first. It holds this
     codebase's threat model, guard locations and accepted decisions.
3. Ask it to trace each changed entry point **source → sink** (request/event/LLM output →
   query, command, URL fetch, file path, outbound call, log line) and report only findings it
   can point to with `file:line` and a concrete input that triggers them. "Consider validating
   input" with no path is not a finding. A lead that depends on a fact outside the source
   (deployed config, ingress, provider policy) is `needs_validation` with that exact fact. It
   gets no severity. Post it as a question to the author, not as a severity-badged finding.
4. Each finding carries: severity, the triggering input, and the fix. Use the skill's severity
   anchors and map them to this pass's three levels:
   - `critical` or `high` → `high`: cross-tenant access, privilege escalation, RCE, secret
     exposure, auth bypass.
   - `medium` → `medium`: needs another condition or a privileged actor.
   - `low` or `informational` → `low`: hardening.
5. Verify every `high`/`medium` yourself by reading the code path before reporting it. Drop
   what doesn't survive.

## Full audits

This pass covers a diff. For a whole service or the whole repo (periodic audits, or after an
incident), run the `security-audit` skill in **full audit mode** instead. Ask explicitly ("full
security audit of `runbook-server`"), pick a profile (`quick` / `standard` / `deep`), and keep
its output directory outside the repo (the default is `~/security-audit-skill/...`). Audit the
current `origin/main`, not a local branch that may be weeks behind, and state whether each
finding is also on the production branch.

## What to check

**Tenant isolation**
- Every read and write is scoped by tenant/account taken from the authenticated session or
  service identity, never from a request body, query param, or header the caller controls.
- IDs in a request (resource, integration, rule, chat, workspace) are checked to belong to the
  caller's tenant before use — including on update/delete, not just on list.
- Caches, queues, and shared backends (metrics/log stores) key or filter by tenant.

**Authorization**
- New/changed RPC actions in `app/src/lib/actions.yaml` carry the right roles, and the handler
  enforces them too. Read-only roles reach no write path.
- Role/permission changes: the target role is allowlisted and the actor already holds it or
  higher; no path turns a tenant-scoped grant into a global one.
- Audit logging isn't skipped for privileged actors.

**Injection**
- SQL values go through placeholders. Identifiers spliced into query text (column, table,
  ORDER BY, direction, date unit, interval, JSON path, function name) come from an allowlist
  applied on every path to the splice. LIKE patterns are escaped.
- PromQL/LogQL/KQL/Elasticsearch queries built from request values can't break out of a label
  matcher (quotes, `}`, `|`, newlines).
- Shell commands: no string-built commands from user/LLM/event input; args passed as a list;
  any command allowlist is checked on the parsed command, not a prefix.
- Templates / HTML: no unescaped user content (XSS), no `dangerouslySetInnerHTML` on remote data.

**Authentication, sessions, tokens**
- Claims that grant power are recomputed or revoked when roles change.
- Service-to-service tokens fail closed when unset or empty; debug/admin endpoints need auth.
- Webhook/callback endpoints verify a signature or shared secret, and OAuth `state`/redirects
  are bound to the initiating tenant and can't redirect off-site.

**Secrets and internal details**
- No secrets in code, logs, error messages, audit rows, LLM prompts, or API responses.
- Commands or payloads that contain credentials are redacted before being stored or logged.
- New config secrets come from the secret store/env, not values files.
- No internal infrastructure details in test cases, fixtures, config/values files, comments, commit
  messages, or PR descriptions: real hostnames, IPs, cluster/environment names, account or
  resource IDs, customer or tenant names, internal URLs. Tests and examples use RFC 5737 IPs
  (192.0.2.x, 198.51.100.x, 203.0.113.x), `example.com`, and generic names.

**AI and agent execution**
- Tool calls driven by LLM output are treated as untrusted input (same rules as a request).
- Commands run on customer infrastructure stay within the declared tool's scope; read-only
  tools use read-only credentials/roles.
- Agent/collector processes can't upload or return files outside an intended path
  (process environment, service-account tokens, credential files).

**Outbound requests and files**
- Server-side fetches of user-supplied URLs block internal/link-local/metadata addresses,
  including after redirects and DNS resolution (SSRF).
- File paths built from input are confined to a base directory (no `..`, no absolute paths,
  no symlink escape). Archive extraction checks entry paths.
- Uploads have size/type limits.

**Dependencies and infra**
- New dependencies are maintained and pinned; no install-time scripts from unknown sources.
- Helm/K8s changes don't widen RBAC, add privileged/hostPath, or expose a service publicly
  without auth.
