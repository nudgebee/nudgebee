# Upstream

Vendored from <https://github.com/cloudflare/security-audit-skill> (`skills/security-audit/`). MIT; see `LICENSE`.

- Pinned commit: `c1c8a8c1471069fb0e188eeaff69b8e8db6564a8` (2026-09-14, "Clarify guidance and full audit modes")
- Files are copied unchanged. Nudgebee-specific context lives in `docs/ee/security-review-context.md` (enterprise repo only), not here, so an update is a straight re-copy.
- Reviewed on vendoring: the two validators (`validate-*.cjs`) only read files (`fs.open/read/fstat`). The tests only spawn `node` on the validators. No network calls, no install steps.

To update: download the new commit, diff it against this folder, re-check the `.cjs` files for new `require`s, then copy it in and bump the commit above.
