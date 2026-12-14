# Container Image Hardening — Driver

**Goal:** `0 CRITICAL / 0 HIGH / 0 MEDIUM` (Grype; iterations 0–8 below were measured with Trivy) across **every first-party image we publish**, and keep it there.

Scope = images this org **builds and publishes**, across three repos:

| Repo | Images |
|---|---|
| `nudgebee-oss` | services-server, services-server-sidecar, migrations, app, ticket-server, code-analysis-agent, notifications, k8s-collector, cloud-collector-server, cost-server, relay-server, workflow-server, llm-server, rag-server, ml-k8s-server |
| `k8s-agent` | nudgebee-agent, application-profiler-bpf |
| `node-agent` | node-agent |

**Out of scope (Phase 1):** discarded build-stage/base images.

> **Phase 2 (added 2026-07-11):** a live scan of the running `nudgebee-oss` namespace showed the *deployed runtime dependencies* — Temporal, Qdrant, and the `ghcr.io/nudgebee/*` infra mirrors (redis / rabbitmq / postgres / postgres-exporter / nginx / kubewatch) — carry **~35× more fixable findings than all first-party services combined** (~2,000 vs ~61), including ~100 CRITICALs vs 0 on the services. Phase 1 measured ~3% of the deployed attack surface. Phase 2 brings the deployed runtime dependencies into scope. See [Phase 2 — deployed runtime dependencies](#phase-2--deployed-runtime-dependencies).

---

## The core constraint (why this is multi-phase)

Not every CVE is patchable today. Root-cause split of the 672 CRITICAL/HIGH/MEDIUM findings at baseline:

| Root cause | Count | Fixable now | Note |
|---|---|---|---|
| App deps (Go / Python / Node / Rust / .NET) | 205 | **198 (97%)** | dependency bump + rebuild |
| Alpine OS packages | 34 | **34 (100%)** | rebuild on current Alpine |
| Debian OS packages | 242 | **0** | no upstream fix published |
| RedHat / UBI9 OS packages | 137 | 38 | 99 unpatched upstream |
| Ubuntu OS packages | 54 | 6 | 48 unpatched upstream |

~389 findings sit in Debian/UBI9/Ubuntu base-OS packages with **no upstream fix available** (the two `perl-base` CRITICALs are `fix_deferred`/`affected`). You cannot patch your way out of those — the fixed version does not exist yet. Reaching absolute zero on the five affected images therefore requires **migrating their base image** off Debian/UBI9 onto a continuously-patched distro (Wolfi/Chainguard, distroless, or Alpine). That is Iter 3.

---

## Plan

| Iter | Objective | Status |
|---|---|---|
| **0** | Trivy scan workflow + committed baseline + this tracker (measurement ratchet, report-only) | 🟡 in progress |
| **1** | Drive the 13 fully-fixable images to `0/0/0` (Go 1.25.7+, Alpine rebase, dep bumps) | ⬜ |
| **2** | Patch the fixable floor on the 5 base-blocked images (residual = upstream-unfixable only) | ⬜ |
| **3** | Base migration on the 5 blocked images (Debian/UBI9/Ubuntu → Wolfi/distroless/Alpine) for absolute zero | ⬜ |
| **4** | Flip the CI gate to hard-fail on any **fixable** C/H/M; `.trivyignore` (CVE + reason + review-by) for unpatched residual; scheduled re-scan | ⬜ |

---

## Baseline (scanned at Iter 0)

Fixable = has an upstream FixedVersion (patchable now). Unfixable = no fix published yet.
Machine-readable snapshot: [`baseline.json`](baseline.json).

**Totals:** fixable `3 / 83 / 190` · unfixable `4 / 94 / 298` (C/H/M).

### Fully fixable → target `0/0/0` in Iter 1

| Image | Repo | Fixable C/H/M | Unfixable C/H/M | Base |
|---|---|---|---|---|
| services-server | nudgebee-oss | 0/0/0 | 0/0/0 | alpine |
| services-server-sidecar | nudgebee-oss | 0/0/0 | 0/0/0 | alpine |
| cost-server | nudgebee-oss | 0/0/0 | 0/0/0 | alpine |
| k8s-collector | nudgebee-oss | 0/0/0 | 0/0/0 | alpine |
| relay-server | nudgebee-oss | 0/0/0 | 0/0/0 | alpine |
| ticket-server | nudgebee-oss | 0/0/0 | 0/0/0 | alpine |
| cloud-collector-server | nudgebee-oss | 0/1/1 | 0/0/0 | alpine |
| code-analysis-agent | nudgebee-oss | 0/1/1 | 0/0/0 | alpine |
| workflow-server | nudgebee-oss | 0/3/0 | 0/0/0 | alpine |
| app | nudgebee-oss | 0/2/7 | 0/0/0 | node-alpine |
| notifications | nudgebee-oss | 0/2/14 | 0/0/0 | alpine |
| application-profiler-bpf | k8s-agent | 0/9/18 | 0/0/0 | alpine |
| nudgebee-agent | k8s-agent | 1/20/36 | 0/0/0 | alpine |

### Base-blocked → fixable floor in Iter 2, absolute zero in Iter 3

| Image | Repo | Fixable C/H/M | Unfixable C/H/M | Base |
|---|---|---|---|---|
| llm-server | nudgebee-oss | 0/0/3 | 0/1/29 | ubuntu-noble |
| migrations | nudgebee-oss | 0/0/3 | 0/0/18 | ubuntu:24.04 |
| node-agent | node-agent | 1/29/64 | 0/16/86 | UBI9-minimal |
| ml-k8s-server | nudgebee-oss | 0/1/1 | 2/37/82 | debian (ml-base) |
| rag-server | nudgebee-oss | 1/15/42 | 2/40/83 | debian (ml-base) |

### The 7 CRITICALs

| Image | CVE | Package | Fix |
|---|---|---|---|
| node-agent | CVE-2025-68121 | Go stdlib 1.25.0 | Go 1.25.7+ ✅ fixable |
| nudgebee-agent | CVE-2025-68121 | Go stdlib 1.23.4 | Go 1.25.7+ ✅ fixable |
| rag-server | CVE-2025-14009 | nltk 3.9.1 | nltk 3.9.3 ✅ fixable |
| ml-k8s-server | CVE-2026-42496 | perl-base 5.40.1-6 | ❌ no fix (Debian `fix_deferred`) |
| ml-k8s-server | CVE-2026-8376 | perl-base 5.40.1-6 | ❌ no fix (Debian `affected`) |
| rag-server | CVE-2026-42496 | perl-base 5.40.1-6 | ❌ no fix (Debian `fix_deferred`) |
| rag-server | CVE-2026-8376 | perl-base 5.40.1-6 | ❌ no fix (Debian `affected`) |

---

## Phase 2 — deployed runtime dependencies

Phase 1 hardened the images we **build**. A live Trivy scan of every image **running** in the
`nudgebee-oss` namespace (2026-07-11, 26 unique images incl. initContainers) showed those are a
small slice of the real attack surface. Full per-image + CRITICAL detail: the namespace scan report
(`nudgebee-oss-namespace-scan-2026-07-11`).

### What the live scan found

**Fleet:** 26 images · **2,148 fixable** + 526 unfixable C/H/M · **104 CRITICAL**.

| Category | Images | Fixable C/H/M | CRIT | Ownership |
|---|---|---|---|---|
| First-party services | 13 | ~61 | 0 | we build — Phase 1 |
| First-party agents (`nudgebee-agent`, `code-analysis-agent`) | 2 | ~89 | 1 | we build (agent repo / `:latest` tag) |
| **First-party infra mirrors** (redis, rabbitmq, postgres, postgres-exporter, nginx, kubewatch) | 7 | **~805** | ~53 | **we publish the `ghcr.io/nudgebee/*` mirror** |
| **Third-party** (Temporal ×3, Qdrant) | 4 | **~1,193** | 48 | upstream builds it |

Worst single offenders: `temporalio/admin-tools:1.29.1` (506 / 24 CRIT), `temporalio/server:1.29.1`
(357 / 15 CRIT), the debian-11 bitnami mirrors (`postgres-exporter`/`redis`/`postgresql` ~150–290
each). The mirror CRITICALs are stale **debian-11 (bullseye)** OS packages; the Temporal CRITICALs
are bundled Go deps (grpc, pgx, stdlib) only a newer Temporal release fixes.

### What "done" means here (differs by who builds the image)

- **Images we build** (services, agents, and the mirrors we bring into OSS): drive to **0 fixable
  C/H/M** modulo a documented `.trivyignore` vendored floor → **enforce** gate.
- **Images upstream owns** (Temporal, Qdrant): we can only **bump to the latest patched tag + pin**.
  Residual is **report-only** — never a hard gate, because we can't patch upstream on our schedule.

### Decisions taken (2026-07-11)

- **Infra mirrors → build them in OSS.** The `ghcr.io/nudgebee/*` mirrors are not built in this repo
  today (published by the enterprise/infra pipeline, only referenced in `values.yaml`). We will add
  GHCR publish workflows here — same pattern as the python / cloud-collector / llm / ml base-image
  workflows — that build a current bitnami tag (debian-12/13) with the weekly `OS_PKG_EPOCH` refresh.

### Workstreams

| WS | Scope | Fixable | Approach | Risk |
|---|---|---|---|---|
| **WS1** | First-party services | ~61 | Land #587/#588/#589; rag-server dep bump (safe transitive now, hold pypdf/transformers majors); `.trivyignore` vendored floor → flip services gate to **enforce** | low |
| **WS2** | Agents | ~89 | Re-point `code-analysis-agent` deploy off `:latest` to the hardened edge tag (✅ main/compose track `edge`, `release.yaml` pins `:<version>`); `nudgebee-agent` bump + release in the agent repo (with node-agent #291) — still open | low–med · cross-repo |
| **WS3** | Infra mirrors | ~805 | Add OSS publish workflows building current bitnami (debian-12/13) within the same app major; **test stateful DBs in `nudgebee-oss-qa` before prod** | **med–high** (stateful) |
| **WS4** | Temporal + Qdrant | ~1,193 | Bump Temporal chart `0.72.0`→latest (newer server/ui/admin-tools) and Qdrant `v1.16.0`→latest; test in qa; residual report-only | med (compat) |
| **WS5** | Gate + guardrail | — | Add all deployed images to `security-scan.yaml` as a **report-only** second matrix group; first-party group flips to **enforce**; third-party/mirror group stays report-only with a documented upstream floor | low |

### Phase 2 plan

| Iter | Objective | Status |
|---|---|---|
| **5** | WS5 report-only scan expansion (measure the whole deployed surface every run) | ⬜ |
| **6** | WS1 finish + services gate → enforce (+ `.trivyignore` vendored floor) | ⬜ |
| **7** | WS3 infra-mirror publish workflows on debian-12/13 (qa-tested) | ⬜ |
| **8** | WS4 Temporal + Qdrant bumps (qa-tested); WS2 agent bumps | ⬜ |

**Recommended order:** WS5 → WS1 → WS3 → WS4/WS2. Do WS5 first so progress on the big buckets is
measured every run.

---

## Progress log

| Date | Iter | Change | Fixable C/H/M after |
|---|---|---|---|
| 2026-07-09 | 0 | Baseline scan of all 18 published images; tracker + scan workflow added | 3 / 83 / 190 |
| 2026-07-10 | 1 | Go toolchain 1.26.4→1.26.5 across all 8 Go images (CVE-2026-42505 stdlib); `GOTOOLCHAIN=local` on all builders (#587 merged) | fleet 88 fixable |
| 2026-07-11 | 1 | migrations `migrate` builder Go 1.26.5 (#588, open); committed `OS_PKG_EPOCH` cache-bust for c-ares + gzip/tar across 7 Dockerfiles (#589, open) | services → ~61 fixable |
| 2026-07-11 | 2 | **Live scan of running `nudgebee-oss` namespace** (26 images) → deployed third-party surface is ~2,000 fixable / ~100 CRIT, ~35× the first-party services. Phase 2 opened. | fleet 2,148 fixable |
| 2026-09-03 | 3 | Atlas v1.3.0 in migrations (#711); Go toolchain 1.26.5→1.26.6 and OS_PKG_EPOCH 2026-W36 across first-party Go images & mirrors (#712) | fleet ~40 fixable |
| 2026-09-03 | 4 | Bump `golang.org/x/mod` v0.40.0, `x/text` v0.41.0, `x/net` v0.58.0, `x/crypto` v0.56.0 across Go services; PowerShell LTS 7.4.19 in runbook-server | fleet ~20 fixable |
| 2026-10-29 | 5 | Go toolchain 1.26.6→1.26.10 (5 stdlib HIGHs) + `x/net` v0.60.0, `klauspost/compress` v1.18.7; gh v2.103.3 / glab v1.126.0 on a Go 1.27.3 builder stage, golangci-lint v2.15.0; all golang builder stages now pull from `ghcr.io/nudgebee/golang` (identical digests); PowerShell 7.4.22 (.NET 8.0.33); app `next` 16.4.3 (2 CRIT RCE), dompurify, follow-redirects, nodemailer 10, sharp, systeminformation; azure-cli venv floors; rag-server nltk/urllib3; k8s-collector dnspython/filelock/virtualenv. Residual: excelize 9 HIGHs (parse-side only; we only write xlsx via `NewFile`; fix is untagged master — take the next tag), pip-vendored msgpack/setuptools/urllib3 SBOM (unfixed in pip 26.2.2), rag-server `unstructured` (0.24 needs filelock<4 + spacy) / `filelock` / `oauthlib` (pysnow caps <4), Atlas v1.3.0 binary deps | first-party fixable C/H 355 → 174 (runs 40829558501 → 40853267123) |
| 2026-10-29 | 6 | postgresql + redis mirrors: apt sources → `archive.debian.org` (bullseye security pool was removed after LTS ended, so the apt refresh 404'd and both mirror builds failed on `main`) | unchanged — restores the refresh |
| 2026-10-29 | 7 | Restore the GHCR publish workflow for `nudgebee-cloud-collector-base` (an EE sync on 2026-09-08 replaced it with the ECR/self-hosted-runner version, so the public `:alpine3.22` tag stopped refreshing after 2026-09-07 and the azure-cli venv fixes never shipped); k8s-collector virtualenv 21.14.9→21.14.13 (CVE-2026-115586, published after iter 5) | cloud-collector-server 19 → ~6 expected after base republish |
| 2026-10-29 | 8 | Drop pip from the notifications, k8s-collector, ml-k8s-server and rag-server runtime images (uv installs everything; pip's vendored msgpack/urllib3/setuptools are unfixed even in pip 26.2.2). code-analysis-agent keeps pip (its agents run `pip install`) and cloud-collector's azure-cli venv keeps it (`az extension`). rag-server's `unstructured` → lxml swap deferred: to be validated in EE `main` first | ~20 C/H expected cleared: notifications, k8s-collector, ml-k8s-server → 0; rag-server → 3 (`unstructured`, `filelock`, `oauthlib`) |
| 2026-10-31 | 9 | Grype C+H (default settings, linux/amd64): replace the `alpine/k8s` toolbox clone with a kubectl-only `kubectl:1.32.13-nb1` mirror (same kubectl source tag, patched Go, x/net, x/text, spdystream); postgres mirror 16.10 to 16.15; Temporal server and admin-tools 1.31.2 to 1.31.4; Qdrant v1.19.0 to v1.19.2 | hook image 480 to 0, postgres 26 to 0, temporal-server 54 to 15, admin-tools 61 to 22, qdrant 151 to 55 (54 of 55 have no upstream fix) |
| 2026-10-31 | 10 | Grype C+H: ml-base Python 3.11.8 to 3.11.18 (conda-forge); code-analysis-agent builds `gh` v2.103.3 from source on Go 1.27.3 instead of Alpine `github-cli` | ml-k8s-server 25 to 0, rag-server 28 to 0, code-analysis-agent 131 to 63 (linux/arm64) |
| 2026-10-31 | 11 | Grype C+H (linux/arm64, DB of 2026-10-31): rag-server `pypdf` 6.21.4 and `pyasn1` 0.6.5; code-analysis-agent moves to Alpine 3.23 (Node 22 to 24, curl 8.23.0, aws-cli 2.32.7) and replaces the apk npm with npm 11.21.1 | rag-server 11 to 0, code-analysis-agent 74 (linux/amd64 edge) to 14 |
| 2026-10-31 | 12 | Grype C+H: Redis moves from the Bitnami subchart (bitnami-legacy 7.0.12 Debian 11 rebuild) to official `redis:7.2.17-alpine` rendered by the umbrella chart. The StatefulSet, Services, Secret and PVC keep their Bitnami names and frozen fields, so `helm upgrade` only rolls the pod and keeps the data (spec: `redis-official-image-spec.md`) | redis 64 to 0 |
| 2026-10-31 | 13 | Grype C+H: RabbitMQ moves from the Bitnami subchart (bitnami-legacy 3.13.7 Debian 12 rebuild) to official `rabbitmq:4.2.9-management-alpine` rendered by the umbrella chart. Same StatefulSet, PVC, node name and data path, so `helm upgrade` keeps every queue and message. A pre-upgrade hook enables stable feature flags on 3.x first. One-way: 3.13 can't boot on 4.x data (spec: `rabbitmq-official-image-spec.md`) | rabbitmq 160 to 0 |
| 2026-10-31 | 12 | Grype C+H: Temporal 1.31.4 Go binaries rebuilt from the same tags on Go 1.26.10 with patched x/net and go-jose (temporal CLI 1.9.1 also patched echo and markdown); charts move to `1.31.4-nb1` | temporal-server 27 to 0, temporal-admin-tools 34 to 0 (published, linux/amd64) |
| 2026-10-31 | 14 | Grype C+H: PostgreSQL moves from the Bitnami subchart (bitnami-legacy 16.1 Debian 11 rebuild) to official `postgres:16.15-trixie` rendered by the umbrella chart. Same StatefulSet, PVC, PGDATA and Services; a minor upgrade, so rollback works. Debian, not Alpine: the existing databases use glibc `en_US.UTF-8` collation, which sorts identically on glibc 2.31 and 2.41 (verified) but not on musl. An init container checks the collatable indexes with amcheck and then refreshes the recorded collation version before PostgreSQL accepts connections (spec: `postgresql-official-image-spec.md`) | postgresql 132 to 90 (the rest are Debian packages with no fix yet) |
| 2026-11-02 | 15 | Grype C+H: a customer scan of 1.13.0-rc.5 found Go-module CVEs our scan reported as 0. Scanning an image directly, grype 0.121 catalogs the Go modules in our patched Go rebuilds but matches none; `security-scan.yaml` now catalogs each image into an SBOM and matches that (a superset of the direct scan). Fixed what it surfaced: postgres-exporter `v0.20.1-nb3` (x/net 0.62, x/crypto 0.58, x/text 0.43), kubectl `1.32.13-nb2` (x/text 0.42, x/oauth2 0.27) | postgres-exporter 9 to 0, kubectl 2 to 0 (local build, SBOM scan) |
| 2026-12-11 | 16 | WS2: `code-analysis-agent` off `:latest` — compose/chart main track `edge`, `release.yaml` re-pins published charts to `:<version>` | unchanged |

_Update this table after every merged iteration PR. Re-run the scan workflow (or, locally, `grype <image> -o cyclonedx-json=sbom.json && grype sbom:sbom.json --only-fixed`: a direct `grype <image>` misses Go-module findings) to get the new numbers._
