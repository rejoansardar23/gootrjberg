# Engineering Verification Standards — `gootrjberg`

This document defines the mandatory local and CI verification baseline for `rejoansardar23/gootrjberg` (`github.com/rejoansardar23/gootrjberg/v9`), complementing `CONTRIBUTING.md` and Issue #10.

## 1. 4-Layer 100% Production Completion Checklist

Every feature (`R01-F01`–`R01-F80`) MUST satisfy all four vertical layers before merge:

1. **Layer 1 — Real Persistence, SQL Migrations & Live Repositories**
   - Normalized SQL migrations (`migrations/*.sql` with `CREATE TABLE IF NOT EXISTS`, composite `(tenant_id, ...)` indexes, optimistic `version`, and soft-delete `deleted_at`).
   - Live repository implementation supporting `*sql.DB` and durable `0o600` atomic `fsync` disk persistence. Zero volatile in-memory `map`/slice runtime adapters inside production HTTP routes.
2. **Layer 2 — Complete Domain Logic & Real Cryptography**
   - Standard cryptography only (`crypto/sha256`, `crypto/hmac`, `crypto/aes` GCM, `crypto/subtle.ConstantTimeCompare`). Zero FNV-1a, MD5, or plaintext secret exposure.
   - Per-tenant isolation, `Idempotency-Key` deduplication (`201`/`200`/`409`), optimistic locking (`expected_version` -> `409`), immutable usage/token-budget ledgers (DELETE never refunds), cascading deletes preventing resurrection, server-measured `time.Since` latency, Kahn's DAG cycle checks where applicable, sliding-window circuit breakers (`5` fails / `30s`), adaptive token-bucket rate limiters (`429`), CloudEvents 1.0 envelopes, and SSE streaming (`text/event-stream`).
3. **Layer 3 — Centralized Fail-Closed Auth, Validated Env Secrets & Dedicated Routes**
   - Every production route MUST authenticate via `pkg/prod/auth.Guard` (real SHA-256 API key store lookup + verified HMAC-SHA256 Bearer/session tokens + validated `GOOTRJBERG_PROD_SIGNING_SECRET` environment secret).
   - Never trust raw `x-tenant-id`, `x-actor-id`, `x-actor-roles`, or `x-actor-permissions` headers for identity or authorization.
   - Dedicated strict-schema REST route per feature PLUS exact roadmap slug alias route. All Gotenberg v9 routes MUST have 100% unique `Path` values (`api.Validate()`).
   - Fail-closed status codes (`400`, `401`, `403`, `404`, `409`, `429`, `200`/`201`) with `Cache-Control: no-store`.
4. **Layer 4 — Mounted Interactive UI & Positive/Negative Regression Suite**
   - Interactive CRUD web page mounted in the real Echo router (`/studio/prod`) wired via authenticated `fetch()` with loading, empty, error, degraded, and success states.
   - Positive and negative `-race` Go unit/integration tests covering persistence, auth guard, every dedicated route + slug alias, security invariants, and UI endpoints (`>= 85%` statement coverage on new packages, 0 failed, 0 skipped).

## 2. Exact Baseline Verification Commands

```bash
go build ./...
go vet ./...
gofmt -l ./pkg/prod/...
golangci-lint run ./pkg/prod/... ./pkg/standard/...
go test -race -count=1 -json ./pkg/prod/... > /tmp/gootrjberg-test-report.json
node --test scripts/ci/verify-pr-evidence.test.mjs
node scripts/ci/verify-pr-evidence.mjs --test-report /tmp/gootrjberg-test-report.json
```

## 3. Master Tracker Safety Rule

Issues `#1` and `#2` are 40-feature Master Trackers. NEVER write `Closes #1`, `Fixes #1`, `Closes #2`, or `Fixes #2`. Always write `Part of #1 (<FEATURE_IDs>)` or `Part of #2 (<FEATURE_IDs>)`.
