import assert from 'node:assert/strict';
import test from 'node:test';

import { validateDiff, validatePrBody, validateTestReport } from './verify-pr-evidence.mjs';

const VALID_PR_BODY = `## Summary
- Part of #1 (R01-F09, R01-F10)

## Acceptance Evidence
| Layer | Command | Result |
|---|---|---|
| All 4 | go test -race ./... | PASS |

## Before-Fix / Negative-Case Proof
Verified 401 UNAUTHENTICATED on spoofed x-actor-roles header, 403 TENANT_MISMATCH on cross-tenant IDOR, and 409 Conflict on stale expected_version.

## Verification Checklist
- [x] Formatter passes
- [x] Linter passes
`;

test('validatePrBody passes on complete valid PR body', () => {
  assert.deepEqual(validatePrBody(VALID_PR_BODY), []);
});

test('validatePrBody fails on Closes #1 master tracker keyword', () => {
  const errs = validatePrBody(VALID_PR_BODY.replace('Part of #1', 'Closes #1'));
  assert.ok(errs.some((e) => e.includes('master tracker')));
});

test('validatePrBody fails on unchecked checklist items', () => {
  const errs = validatePrBody(VALID_PR_BODY.replace('- [x] Linter passes', '- [ ] Linter passes'));
  assert.ok(errs.some((e) => e.includes('Unchecked')));
});

test('validateDiff passes on clean Go production diff', () => {
  const diff = `+++ b/pkg/prod/auth/guard.go\n+hash := sha256.Sum256([]byte(token))\n`;
  assert.deepEqual(validateDiff(diff), []);
});

test('validateDiff fails on spoofable header, FNV-1a hash, TODO, t.Skip, and continue-on-error', () => {
  const diff = [
    '+++ b/pkg/prod/handler.go',
    '+role := req.Header.Get("x-actor-roles")',
    '+h := fnv.New64a()',
    '+// TODO: wire real db',
    '+++ b/pkg/prod/handler_test.go',
    '+t.Skip("flaky")',
    '+++ b/.github/workflows/ci.yml',
    '+    continue-on-error: true',
  ].join('\n');
  const errs = validateDiff(diff);
  assert.equal(errs.length, 5);
});

test('validateTestReport passes on valid Go NDJSON test output', () => {
  const ndjson = [
    JSON.stringify({ Action: 'run', Package: 'pkg/prod/auth', Test: 'TestGuard' }),
    JSON.stringify({ Action: 'pass', Package: 'pkg/prod/auth', Test: 'TestGuard' }),
    JSON.stringify({ Action: 'pass', Package: 'pkg/prod/auth' }),
  ].join('\n');
  assert.deepEqual(validateTestReport(ndjson), []);
});

test('validateTestReport fails on skipped or failed tests', () => {
  const ndjson = [
    JSON.stringify({ Action: 'pass', Package: 'pkg/prod/auth', Test: 'TestA' }),
    JSON.stringify({ Action: 'skip', Package: 'pkg/prod/auth', Test: 'TestB' }),
    JSON.stringify({ Action: 'fail', Package: 'pkg/prod/auth', Test: 'TestC' }),
  ].join('\n');
  const errs = validateTestReport(ndjson);
  assert.equal(errs.length, 2);
});
