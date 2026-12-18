# Mandatory Feature Implementation, Testing, Verification & Pull Request Standards

This file is the authoritative verification policy for gootrjberg. It applies to people and automated contributors. [Issue #10](https://github.com/rejoansardar23/gootrjberg/issues/10) mirrors this guide. Update both in the same change. AGENTS.md points to CONTRIBUTING.md. The PR template collects evidence. The workflow enforces the checks it can measure. A passing workflow alone cannot establish functional completeness.

## Before touching code

1. Read the complete issue, linked discussions, relevant roadmap section, shared standards, contracts and previous attempts. Record the base SHA and exact scope. For a roadmap feature write `Part of #1 (R01-F01)` or the corresponding ID. Never use a closing keyword for a master tracker.
2. Map every acceptance criterion to an observable result, a failure case, a test and an owner for any outstanding dependency. Preserve units, deadlines, supported platforms and scale. Mark missing evidence as blocked. Record why any conditional check does not apply.
3. Trace the existing Go module registration, full and variant binaries, Echo middleware and tenant identity, adapters, queues, cancellation, durable data, telemetry and artifact lifecycle. Reuse working code. Respect the chromedp pin, vendored source snapshots, CLI flags, environment variables, root paths, endpoint names and older clients.
4. Run the unchanged base with the same dependencies. Record pre-existing failures separately. Write the failing regression or Godog scenario before implementing a new path. Use synthetic tenants, ephemeral credentials and disposable storage.

## Required for every pull request

- Implement the whole selected scope. Trace the public entry point through real work to the observable output. Reject placeholders, empty stubs, canned successes and mock-only production paths. Flag material changes to dependencies, licenses and platform assumptions.
- Build all packages and supported binaries. Run the race suite, coverage, integration, real API smoke and document corpus tests. Execute the old feature paths affected by the change. Unit tests must assert outcomes, returned bytes and side effects. Check the negative path with the same inputs except for the property under test.
- Run Go vet, the repository-pinned golangci-lint, Prettier, workflow validation, secret scanning, module verification, module-level and reachable-symbol govulncheck scans and npm audit. Resolve reported issues. Do not suppress findings, omit failing jobs, delete assertions, relax timing limits, lower coverage, skip missing fixtures or retry until a passing sample appears. Record any intermittent failure and the investigation.
- Each core package must cover at least 85% of statements. Review branch behavior and assertions separately. Legacy packages must run with the race detector. New coverage must demonstrate meaningful behavior. Preserve existing test cases, including expected failures. Explain test refactors and obtain owner review for control changes.
- Compare old and new contracts, validate example requests and error responses, update the Bruno collection, user documentation and setup steps. Run examples against the built application. Document migrations, compatibility risks, rollback, observability and any unresolved limitations.
- Require the final checks on the latest merge candidate and an independent review for critical changes. Resolve discussions and conflicts without dropping either feature. Treat a new commit or target change as invalidating the previous verification.

## Set up and reproduce CI

Use Linux with the Go version from go.mod or a compatible patch release, a C compiler for race detection, Node from .node-version, npm, Python 3.12+, Git, jq, Docker Engine with Compose v2, Chrome or Chromium, and Poppler. The test containers start the converters, webhooks and supporting services. The fixtures live in test/integration/testdata and test/corpus/testdata. Use a disposable Docker host with sufficient free space. The suite prunes unused testcontainers networks.

```bash
sudo apt-get update
sudo apt-get install -y build-essential jq poppler-utils python3-venv
docker info
docker compose version
go version
node --version
npm ci --ignore-scripts
go mod download
python3 -m venv /tmp/gootrjberg-checks
source /tmp/gootrjberg-checks/bin/activate
python3 -m pip install -r scripts/ci/requirements.txt
git fetch origin main
export BASE_SHA=$(git merge-base origin/main HEAD)
export CHROMIUM_BIN_PATH=$(command -v google-chrome || command -v chromium)
test -x "$CHROMIUM_BIN_PATH"
make verify-build
make lint
make lint-prettier
make verify-policy
make verify-security
make verify-unit
make verify-integration
```

Use a clean, committed candidate. The policy compares the base with HEAD. Re-run after committing pending changes. The build includes native compilation, vet and a Linux arm64 cross-build. The unit target runs every Go test with race detection, rejects unexpected skips and measures feature coverage separately. It exercises registered feature fuzz targets, 100 queries on the 10-million-document index, spill cleanup and a full minute of dispatch when those packages exist. Allow enough memory for the shared index. Each of the first seven roadmap packages must run its named regression and tenant tests and supply its own POST route and cross-tenant scenario. The policy tests compile real passing and broken temporary Go fixtures and check their verdicts against the workflow. The integration target validates Compose, builds the local full image, checks health, downloads a real two-document merge, verifies both pages with Poppler, runs strict Godog scenarios and the release corpus. A failed first attempt is a failure in strict mode. Never use production credentials or a production database for tests.

For diagnosis, run `make test-unit`, `go test -count=1 -race ./core/chromium` when present, or the relevant package. Build before running selected integration tags. The following shorter commands are useful during implementation. The full gates still apply.

```bash
make build
GOOTRJBERG_STRICT_TESTS=1 make test-integration TAGS=pdf-merge CONCURRENCY=2
GOOTRJBERG_STRICT_TESTS=1 make test-corpus TAGS=pdf CONCURRENCY=2
python3 -m unittest discover -s scripts/ci -v
```

## Additional checks by change type

| Area                                      | Required evidence                                                                                                                                                                                                                                                                                                                     |
| ----------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| HTTP, SDK, gRPC, SSE or WebSockets        | Validate schemas, status and error envelopes, root path, body limits, unknown input, aborts, backpressure, event ordering, reconnect and duplicate handling. Verify actual client interoperability. Check OpenAPI changes with oasdiff and protobuf changes with buf against the base.                                                |
| Authentication and data access            | Exercise a valid and missing identity, expiry, wrong roles, mismatched tenants, direct object access, artifact access, signed callbacks, key rotation and redacted logs. Use local identities and controlled destinations. Exercise table tests and authorization fuzz cases.                                                         |
| Document conversion                       | Inspect actual downloaded pages, order, fonts, text and checksums. Cover malformed, encrypted, large and empty inputs. Validate claimed PDF/A conformance independently with veraPDF. Include a representative user document stripped of private data.                                                                                |
| Models and accessibility                  | Require evidence for every credited span. Check object, page, byte range and excerpt against the source. Test inaccurate provider output, offline mode, cancellation and confidence calibration. Record live provider verification separately from fixtures.                                                                          |
| Concurrent or durable work                | Test concurrent submissions, duplicates, full queues, dropped connections, retries, timeouts, failure between reservation and enqueue, write errors, restart, replay and cleanup. Check the actual stored record, scheduler and downstream effects. Mutate the first, middle and last audit steps, including after compaction.        |
| Persistence and migrations                | Test fresh initialization, legacy snapshots, failed saves, recovery and rollback. For a database change use disposable instances of supported engines. Apply up, down and up again with real prior-version data. Verify row counts, checksums and permissions. Add the engine-specific CI job before introducing its first migration. |
| Performance and resource use              | Measure cold and warm runs, P95/P99, throughput, CPU, heap, disk and descriptor cleanup with the issue's workload and deadlines. Compare actual allocations with counters. Use forced failures and restrictive limits. Record hardware, concurrency and sample size. A small benchmark cannot prove the target scale.                 |
| Configuration, dependencies and platforms | Test unset, invalid, extreme and explicitly disabled options, precedence of flags and environment variables, full and affected variant images, upgrades and older clients. Run native checks on affected operating systems and architectures. Cross-compilation alone proves only build compatibility.                                |
| Shared roadmap requirements               | Apply SES-1 through SES-5 and the specified OWN contract where applicable. Obtain platform-contracts, own-guard, R38 security and load/chaos results when required. Missing external tools or services remain open evidence gaps.                                                                                                     |
| Workflow or testing changes               | Exercise passing and failing controls locally or on an isolated branch. Check failure, cancellation, skip, absent result, test removal, assertion loss and coverage thresholds. Require independent code-owner review of changes to gates and permission settings.                                                                    |

## Before and after merge

Use the PR evidence table. Give commands, actual results, test counts, coverage, run links and commit IDs. Show the pre-fix failure and post-fix success. Never use checkmarks alone as evidence. Preserve all unresolved findings. An unavailable mandatory check blocks merge.

Merge one PR at a time through GitHub after local checks, required hosted jobs, independent review and every acceptance criterion pass. Never force-push main or bypass protections. Refresh the target, repeat affected regression and integration checks, verify the merged artifact and record its commit and workflow links. Close only a completely resolved standalone issue. Keep trackers open, preserve all feature descriptions and check only the verified, merged feature. Reopen a regressed item and record the failing evidence. Maintain a rollback path through a reviewed revert.

## Repository administration

Keep issue [#10](https://github.com/rejoansardar23/gootrjberg/issues/10) open and pinned. Review the contents of the administrator script in a trusted checkout. Use a signed-in GitHub CLI with repository administration rights on a maintainer machine. Never give PR jobs a privileged token. Pin the guide with `gh issue pin 10 --repo rejoansardar23/gootrjberg` if unpinned.

The proposed ruleset requires one independent approval, code-owner review, dismissal of stale approvals, last-push approval, resolved conversations, an up-to-date branch, all eight GitHub Actions checks, and no force pushes, deletions or bypass actors. Make sure a second eligible maintainer can review owner-authored changes to protected files. Keep the current protections until the additional ruleset is verified. After the workflow and CODEOWNERS have landed on main and its checks have passed, use the following commands.

```bash
python3 scripts/ci/protection.py
python3 scripts/ci/protection.py --apply
python3 scripts/ci/protection.py --verify
```

The first command prints the proposed policy. The administrator command resolves the app ID from successful checks and creates a missing ruleset only. It refuses to overwrite an existing rule. Resolve any reported drift in GitHub settings and repeat verification. Verify the protections with a disposable PR containing a controlled failure. Confirm GitHub disables merging for the failed check, a missing check, stale approval and unresolved discussions. Close the test PR without merging. Do not test destructive pushes to main. An offline policy test alone cannot prove that the server is enforcing a rule.
