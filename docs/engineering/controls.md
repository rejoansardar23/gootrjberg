# Engineering Controls & Governance Inventory — `gootrjberg`

## In-Repository Automated Controls

1. **`.github/workflows/gootrjberg-verification-gate.yml`** — Hardened two-job verification gate (`Gootrjberg Policy` + `Gootrjberg Verification Gate`) with pinned SHA actions, `step-security/harden-runner`, read-only permissions, and single stable required status check.
2. **`scripts/ci/verify-pr-evidence.mjs`** — Fail-closed validator checking PR body completeness, master tracker safety (`Part of #1/#2`), absence of skipped/focused tests (`t.Skip`, `it.skip`, `continue-on-error: true`), absence of spoofable header trust, absence of FNV-1a/MD5 placeholder hashes, and 100% passing JSON test reports.
3. **`pkg/prod/auth/guard.go`** — Centralized fail-closed server-side authentication, tenant isolation, and RBAC guard (`401`/`403`, `Cache-Control: no-store`).
4. **`.github/CODEOWNERS`** — Protects CI workflows, `scripts/ci/`, `ci/`, `docs/engineering/`, `pkg/prod/auth/`, `CONTRIBUTING.md`, and `AGENTS.md`.
5. **`.github/pull_request_template.md`** — Enforces structured Acceptance Evidence, negative-case proof, and 8-item checklist.

## Host-Side Activation Commands

Run locally with an authenticated `gh` CLI session:

```bash
bash ci/protect-main.sh rejoansardar23/gootrjberg
bash ci/install-standing-guide.sh rejoansardar23/gootrjberg
```
