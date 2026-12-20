# Standing Engineering & Verification Guide — `gootrjberg`

All pull requests targeting `main` MUST pass **Gootrjberg Verification Gate** and satisfy the 4-layer 100% production checklist in `docs/engineering/verification.md`:
1. Real persistence (`migrations/*.sql` + live `pkg/prod/db` repository — zero volatile in-memory runtime adapters).
2. Real cryptography (HMAC-SHA256, AES-256-GCM, SHA-256, `subtle.ConstantTimeCompare` — zero FNV-1a/MD5/hardcoded secrets).
3. Fail-closed `pkg/prod/auth.Guard` (zero trust in raw `x-tenant-id`/`x-actor-roles`/`x-actor-permissions`) + dedicated validated REST routes & exact roadmap slug aliases.
4. Mounted interactive UI (`/studio/prod`) + 100% passing positive and negative `-race` tests verified via `scripts/ci/verify-pr-evidence.mjs`.
5. Master tracker safety: ALWAYS use `Part of #1 (<FEATURE_IDs>)` or `Part of #2 (<FEATURE_IDs>)` — NEVER `Closes #1` or `Closes #2`.
