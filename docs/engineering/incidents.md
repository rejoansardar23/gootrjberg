# Engineering Incident & Audit Defect Catalog — `gootrjberg`

Durable catalog of systemic defects and security risks identified during the Phase 0 repository and PR audit (`main` @ `c8b4dba66abfd0b7e04d0ad886b9a339d86d70cb`).

| ID | Category | Concrete Defect / Risk Observed | Permanent Prevention Control |
|---|---|---|---|
| `INC-001` | Routing / Gotenberg v9 | Duplicate `Path` values across distinct HTTP methods in `Module.Routes()` fail `pkg/modules/api/api.go` (`api.Validate()`). | Every registered `api.Route` MUST use a 100% unique `Path` string; verified by unit tests and live server startup. |
| `INC-002` | Auth / Spoofable Headers | Feature routes that accept raw `x-tenant-id`, `x-actor-id`, `x-actor-roles`, or `x-actor-permissions` without server-side credential verification allow trivial privilege escalation and cross-tenant IDOR. | Centralized fail-closed `pkg/prod/auth.Guard` + `scripts/ci/verify-pr-evidence.mjs` static diff check rejecting spoofable header trust. |
| `INC-003` | Persistence / Volatility | Pure in-memory `map` stores lose tenant state, idempotency keys, and audit chains on restart and bypass SQL migration discipline. | Mandatory SQL migrations (`migrations/*.sql`) + durable `pkg/prod/db` repository layer (`*sql.DB` + `0o600` atomic `fsync` fallback store). |
| `INC-004` | Crypto & Secrets | Hardcoded fallback signing secrets or non-cryptographic hashes (FNV-1a/MD5) weaken signature and token verification. | Mandatory `GOOTRJBERG_PROD_SIGNING_SECRET` validation (`>= 32` bytes), `crypto/hmac` SHA-256 + `subtle.ConstantTimeCompare`, and CI diff enforcement. |
| `INC-005` | Usage / Quota Integrity | Soft-deleting traces or records must never refund consumed usage/token budgets, and deleted records must never be resurrected by stale updates. | Immutable append-only `prod_usage_ledger` + `deleted_at` guards + optimistic `expected_version` (`409 Conflict`). |
| `INC-006` | Dependency Pinning | Upgrading `github.com/chromedp/chromedp` past `v0.14.2` breaks the headless print-mode paint pipeline (gotenberg/gotenberg#1535). | `go.mod` / `go.sum` pin preserved untouched; CI policy checks prevent accidental unpinning. |
| `INC-007` | Tracker Safety | Using `Closes #1` or `Closes #2` on single-feature PRs prematurely closes the 40-feature master roadmap trackers. | `scripts/ci/verify-pr-evidence.mjs` fails closed on `Closes/Fixes/Resolves #1` or `#2`. |
