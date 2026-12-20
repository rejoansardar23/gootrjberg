#!/usr/bin/env node
import fs from 'node:fs';
import process from 'node:process';

function parseArgs(argv) {
  const args = { prBody: null, diff: null, testReport: null };
  for (let i = 2; i < argv.length; i += 1) {
    const flag = argv[i];
    if (flag === '--pr-body' && argv[i + 1]) {
      args.prBody = argv[++i];
    } else if (flag === '--diff' && argv[i + 1]) {
      args.diff = argv[++i];
    } else if (flag === '--test-report' && argv[i + 1]) {
      args.testReport = argv[++i];
    } else {
      throw new Error(`Unknown or incomplete argument: ${flag}`);
    }
  }
  return args;
}

export function validatePrBody(body) {
  const errors = [];
  const text = String(body || '');
  const requiredSections = [
    '## Summary',
    '## Acceptance Evidence',
    '## Before-Fix / Negative-Case Proof',
    '## Verification Checklist',
  ];
  for (const section of requiredSections) {
    if (!text.includes(section)) {
      errors.push(`Missing required PR template section: ${section}`);
    }
  }

  if (/\b(?:closes|fixes|resolves)\s+#(?:1|2)\b/i.test(text)) {
    errors.push('Forbidden auto-close keyword targeting master tracker issue #1 or #2 (use "Part of #1" or "Part of #2").');
  }

  const unchecked = text.match(/^\s*-\s*\[\s\]\s+.+$/gm);
  if (unchecked && unchecked.length > 0) {
    errors.push(`Unchecked PR checklist items found (${unchecked.length}).`);
  }

  const negIdx = text.indexOf('## Before-Fix / Negative-Case Proof');
  if (negIdx !== -1) {
    const nextIdx = text.indexOf('\n## ', negIdx + 10);
    const negSection = (nextIdx === -1 ? text.slice(negIdx) : text.slice(negIdx, nextIdx)).trim();
    if (negSection.length < 80) {
      errors.push('Before-Fix / Negative-Case Proof section is empty or lacks concrete evidence.');
    }
  }

  return errors;
}

export function validateDiff(diffText) {
  const errors = [];
  const lines = String(diffText || '').split(/\r?\n/);
  let currentFile = '';

  for (const line of lines) {
    if (line.startsWith('+++ b/')) {
      currentFile = line.slice(6).trim();
      continue;
    }
    if (!line.startsWith('+') || line.startsWith('+++')) {
      continue;
    }
    const added = line.slice(1);
    const isSelfValidator = currentFile.startsWith('scripts/ci/verify-pr-evidence');
    const isDoc = currentFile.endsWith('.md');
    const isTest = currentFile.endsWith('_test.go') || currentFile.endsWith('.test.ts') || currentFile.endsWith('.test.mjs');
    const isWorkflow = currentFile.startsWith('.github/workflows/');

    if (isSelfValidator || isDoc) {
      continue;
    }

    if (/\b(?:it|test|describe)\.(?:skip|only)\s*\(/.test(added) || /\bt\.Skip(?:f|Now)?\s*\(/.test(added)) {
      errors.push(`${currentFile}: forbidden skipped/focused test directive in added line: ${added.trim()}`);
    }

    if (isWorkflow && /^\s*continue-on-error:\s*true\b/.test(added)) {
      errors.push(`${currentFile}: forbidden continue-on-error: true in workflow`);
    }

    if (!isTest && /\b(?:TODO|FIXME)\b/.test(added)) {
      errors.push(`${currentFile}: unresolved TODO/FIXME in added source line: ${added.trim()}`);
    }

    if (!isTest && /Header\.Get\(\s*["']x-actor-(?:roles|permissions)["']\s*\)/i.test(added)) {
      errors.push(`${currentFile}: spoofable raw actor role/permission header read in handler: ${added.trim()}`);
    }

    if (!isTest && /\b(?:fnv\.New(?:32|32a|64|64a)|md5\.New|md5\.Sum)\b/.test(added)) {
      errors.push(`${currentFile}: non-cryptographic placeholder hash (FNV-1a/MD5) forbidden: ${added.trim()}`);
    }
  }

  return errors;
}

export function validateTestReport(rawReport) {
  const errors = [];
  const trimmed = String(rawReport || '').trim();
  if (!trimmed) {
    return ['Test report is empty.'];
  }

  // Try single JSON object first (Jest / Vitest / custom summary format)
  if (trimmed.startsWith('{') && trimmed.endsWith('}')) {
    try {
      const parsed = JSON.parse(trimmed);
      if (typeof parsed.numTotalTests === 'number') {
        if (parsed.numTotalTests <= 0) errors.push('Test report contains 0 tests.');
        if ((parsed.numFailedTests || 0) > 0) errors.push(`Test report has ${parsed.numFailedTests} failed tests.`);
        if ((parsed.numPendingTests || 0) > 0 || (parsed.numSkippedTests || 0) > 0) {
          errors.push('Test report contains skipped/pending tests.');
        }
        return errors;
      }
    } catch {
      // Fall through to NDJSON (go test -json)
    }
  }

  // Parse Go `go test -json` NDJSON stream
  const lines = trimmed.split(/\r?\n/).filter(Boolean);
  let passedTests = 0;
  let failedTests = 0;
  let skippedTests = 0;
  let packageFails = 0;

  for (const line of lines) {
    let ev;
    try {
      ev = JSON.parse(line);
    } catch {
      errors.push(`Invalid JSON line in test report: ${line.slice(0, 80)}`);
      return errors;
    }
    if (ev.Test) {
      if (ev.Action === 'pass') passedTests += 1;
      if (ev.Action === 'fail') failedTests += 1;
      if (ev.Action === 'skip') skippedTests += 1;
    } else if (ev.Action === 'fail') {
      packageFails += 1;
    }
  }

  if (passedTests === 0) errors.push('Go JSON test report recorded 0 passing tests.');
  if (failedTests > 0 || packageFails > 0) {
    errors.push(`Go JSON test report recorded failures (tests=${failedTests}, packages=${packageFails}).`);
  }
  if (skippedTests > 0) errors.push(`Go JSON test report recorded ${skippedTests} skipped tests.`);

  return errors;
}

function main() {
  const args = parseArgs(process.argv);
  if (!args.prBody && !args.diff && !args.testReport) {
    console.error('Usage: verify-pr-evidence.mjs [--pr-body <file>] [--diff <file>] [--test-report <file>]');
    process.exit(1);
  }

  const allErrors = [];
  if (args.prBody) {
    allErrors.push(...validatePrBody(fs.readFileSync(args.prBody, 'utf8')));
  }
  if (args.diff) {
    allErrors.push(...validateDiff(fs.readFileSync(args.diff, 'utf8')));
  }
  if (args.testReport) {
    allErrors.push(...validateTestReport(fs.readFileSync(args.testReport, 'utf8')));
  }

  if (allErrors.length > 0) {
    console.error('PR EVIDENCE GATE FAILED:');
    for (const err of allErrors) {
      console.error(` - ${err}`);
    }
    process.exit(1);
  }

  console.log('PR EVIDENCE GATE PASSED');
}

if (import.meta.url === `file://${process.argv[1]}`) {
  main();
}
