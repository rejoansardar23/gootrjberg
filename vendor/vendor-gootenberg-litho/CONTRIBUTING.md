# Contributing to vendor-gootenberg-litho

litho is a pure-Go PDF Conforming Processor. Two rules override everything else:

- **Correctness.** Every output is a valid PDF that viewers can open.
- **Thread safety.** Every public type documents its concurrency contract and honors it under `-race`.

## Toolchain

- Module: `github.com/rejoansardar23/vendor-gootenberg-litho`
- Go: 1.27.3+, no CGO
- Node.js (see `.node-version`), for Prettier linting
- Docker, optional: provisions the integration corpora at the tool versions `test/integration/corpus/versions.env` pins

The Makefile runs golangci-lint and unparam at pinned versions through `go run`, never the copy on your `PATH`.

## Before you start

Plan non-trivial changes before coding: the problem, the approach, the affected files, and the test strategy. Open an issue or a draft PR to discuss it.

One thing per PR. Keep features, bug fixes, and refactoring in separate PRs.

## Project layout

```
cmd/gen-*/           -> Generators for committed tables (rules, CMaps, fonts, Schematron).
pkg/pdf/             -> Public API: Reader, Writer, Pipeline, options, sentinel errors.
pkg/models/          -> Public data types pkg/pdf returns.
pkg/plugins/         -> Public interfaces a caller implements.
pkg/internal/        -> Everything else: parser, filters, fonts, compliance, remediation, renderer.
examples/            -> Runnable programs, one per task.
test/integration/    -> Corpus matrix scoring litho against veraPDF, PDF.js and other oracles.
```

## Setup and Makefile

| Command                | Purpose                                                                      | When to use                                        |
| ---------------------- | ---------------------------------------------------------------------------- | -------------------------------------------------- |
| `make help`            | Show the available commands                                                  | To discover targets                                |
| `make fmt`             | Format Go code and tidy the dependencies                                     | Before committing                                  |
| `make prettify`        | Format non-Go files (Markdown, YAML, JSON)                                   | Before committing                                  |
| `make lint`            | Lint Go code (zero warnings permitted)                                       | Before committing                                  |
| `make lint-prettier`   | Lint non-Go files                                                            | Before committing                                  |
| `make lint-todo`       | Find TODOs in Go code                                                        | Before committing                                  |
| `make lint-unparam`    | Pinned unparam: unused parameters and results                                | Before committing                                  |
| `make test-unit`       | `go test -race ./...`                                                        | Before committing                                  |
| `make test-unit-386`   | `go test ./...` on linux/386, where `int` is 32 bits                         | Integer-width changes (needs linux/amd64)          |
| `make bench`           | `go test -bench=. -benchmem ./...`                                           | Performance changes                                |
| `make godoc`           | Serve the godoc locally                                                      | To check documentation                             |
| `make corpus`          | Score litho across the (corpus, feature) matrix. Auto-provisions the corpora | To measure the corpus matrix                       |
| `make corpus-init`     | Provision missing corpora via Docker at the pinned versions                  | Before the first `make corpus`                     |
| `make corpus-tools`    | Compare the local oracle tools with the pinned versions                      | When a corpus run reports version drift            |
| `make corpus-baseline` | Rewrite `test/integration/baseline.json` with the current matrix scores      | After an intended score change                     |
| `make corpus-check`    | Fail if a (corpus, feature) cell regressed against a baseline                | Before pushing: CI runs no corpus                  |
| `make clean-corpus`    | Remove all corpus testdata                                                   | To force re-provisioning on the next `make corpus` |
| `make outline-goldens` | Regenerate the TrueType and CFF outline goldens                              | After a font outline change                        |
| `make icc-goldens`     | Regenerate the ICC transform goldens                                         | After a color transform change                     |

`make fmt` rewrites the whole tree: stage only the files your change touches.

## Code conventions

### Encapsulation

`pkg/pdf`, `pkg/models` and `pkg/plugins` are the public surface. No type from `pkg/internal/` appears in a public signature, not even through a type alias. Translate at the boundary; use adapters for interfaces.

### Error handling

- Wrap and propagate every error: `fmt.Errorf("resolving font %q: %w", name, err)`.
- Name each fact once. A wrap adds what the wrapped error does not already say: `invalid image data: png: invalid format`, not `invalid image data: PNG: png: invalid format`. A public sentinel that stands for an internal one is the same value (`ErrRenderTooLarge = page.ErrTooLarge`), not a new error wrapping it.
- A per-page `Reader` method names its page once, as the first words of its error: `page 3: ...`. It defers `pageError(pageNum, &err)` before `recoverToError`. Its helpers leave the page out, and so does a caller of the method, another per-page method included.
- Classify what the caller causes. An error that comes from the document's bytes or from an argument wraps a sentinel `IsInvalidInput` reports, so a service answers it as a client error: a stream whose data does not decode wraps `ErrDamagedStream`. A litho bug or a host failure wraps none.
- Match errors with `errors.Is`, never `strings.Contains`.
- Sentinel errors live in `errors.go` per package.
- Never assign an error to `_` without a justification comment. If justified, log it at Debug via `doc.Logger`.
- Every named parameter is used. Remove an unused one and update the callers; prefix it with `_` only when an interface or a function type fixes the signature. Never write `_ = variable` to silence the compiler.
- Every `//nolint` carries a justification on the same line. A `gosec` suppression on an integer conversion states the bound that makes it safe.

### Context

Every public method that does I/O, loops, or recursion takes `context.Context` first. Never store `ctx` in a struct field. Trivial accessors of cached scalars (page count, PDF version) omit it.

Check `ctx.Err()` at natural checkpoints: per ~100 content-stream operators, per page-tree node, per xref entry, per filter buffer. Never in the lexer's per-token loop.

### Thread safety

`Document` is safe for concurrent reads after construction. Mutable caches use `sync.RWMutex`. Validation runs serialize via `Document.LockValidationRun`. `Authenticate` belongs to setup and completes before concurrent use begins.

Nothing that writes a document writes into the `Reader` it reads. `NewWriter`, `Split` and `Merge` work on `Document.Fork`, a copy with its own trailer, caches and logger. A field added to `Document` or `Reader` needs a fork decision (`TestForkDecidesEveryField`, `TestReaderForkDecidesEveryField`).

### Resource streaming

Never load embedded files, images, or binary streams into memory during parsing. The public API returns `Open func(ctx context.Context) (io.ReadCloser, error)`, not `[]byte`, and filters apply lazily inside `Open`.

### Parser safety

- Validate token types with `Expect`. Handle `io.EOF` gracefully. Never panic.
- Track visited nodes in `ResolveObject` to break circular references.
- Prefer typed resolvers (`ResolveDict`, `ResolveArray`, `ResolveName`) over `ResolveObject`.
- `ResolveDict`, `DecodePdfString`, `Float` and friends live in `pkg/internal/core/document`. Don't reimplement them.

### Untrusted input

- Any length, count, or offset read from the PDF is untrusted. Bound it before `make`, a buffer, or a loop, against a natural limit (page count vs `/Size`, `/Length` vs `Document.FileSize()`) or a documented cap. Reject negative and overflowing values: a panicking `make` is a denial of service.
- litho ships for 32-bit platforms, where `int` stops at 2^31 - 1. Narrow an `int64`, `uint64`, `uint32` or `uint` to `int` with `intconv.Clamp`, which saturates instead of wrapping, or state the bound on the same line: `int(n) // fits int: at most len(data), checked above`. `TestNarrowingConversionsAreClampedOrBounded` enforces it. Bound a sum or product of file-derived values before forming it, since a 32-bit `int` overflows where a 64-bit one does not.
- Every defensive cap is a named package-level const whose comment says it is an anti-DoS guard, not spec-mandated, and why its value is safe for real documents (see `maxPageTreeDepth`). No bare numeric limits, and no conceptual limit defined twice with divergent values.
- A cap that bounds a resource a caller trades against what litho reads joins `pdf.Limits`, with a default equal to the const it replaces, a ceiling, and a test that lowers it through the public API. Code reads `Document.Limits` at run time, never the const. A cap derived from a budget keeps a documented relation to it (see `pdf.Limits`). A recursion guard that protects litho's own stack never joins it: no `recover` catches a Go stack overflow.

### Panics and goroutines

- Internal code never panics and never calls `recover()`. Every exported `pkg/pdf` entry point that processes document bytes installs a top-level `recover()` that logs the panic at Error and returns a wrapped sentinel.
- Every goroutine exits before its parent call returns. `ctx` reaches every goroutine, and result collection selects on `ctx.Done()`.
- Each worker recovers its own panics into an error wrapping `document.ErrInternalPanic`, since the entry point's `recover()` never sees them.
- Fan-out is bounded by a fixed count or a pool, never one goroutine per untrusted-input element.

### Deterministic output

Identical input bytes and options write identical output bytes. Encryption, whose keys, salts, IVs and `/ID` are random, is the one exception. Never iterate a Go map to emit ordered output.

### Spec-grounded behavior

Code that produces a compliance verdict, accepts or rejects a construct, or hardcodes a spec table cites the governing clause (ISO 32000-1/2, ISO 19005-x, ISO 14289-x, EN 16931, Factur-X) at the decision. Deliberate leniency toward real-world producers names the clause it relaxes and the producer that needs it. Hardcoded tables cite the table they mirror and, where licensing permits, are generated.

### Naming

- No `Get` prefix, exported or not: `Metadata()`, `resolveResources`.
- `Resolve` chases indirect references and builds typed objects: `ResolveCatalog`, `ResolveFont`.
- `Extract` retrieves page-scoped data: `ExtractText`, `ExtractImages`.
- `Set` for setters: `SetMetadata`.
- Plain field accessors that chase nothing take no prefix: `dictInt`.

## Documentation conventions

### Tone

- Short, declarative sentences. Say what it does, then stop.
- Lead with the action. "Validates the input", not "This function validates the input".
- Active voice. "litho checks the input", not "The input is checked by litho".
- No em dashes. Use a period, colon, or comma.
- No "we" hedging. "Don't...", not "We do not recommend...".

### Godoc

Every exported identifier has a doc comment starting with its name, and every package a `doc.go` with a `// Package foo ...` comment. Reference identifiers with `[Name]` for pkg.go.dev links. Test, fuzz, benchmark and example functions are exempt.

A doc comment is a contract with the caller. Write down what the caller can rely on, and nothing they cannot act on.

- **The first sentence stands alone.** Package indexes show only it.
- **Document the contract, not the implementation.** Valid inputs, the result, what a zero value or nil means, the sentinel errors returned, what stays unchanged.
- **State ownership and lifetime.** Who closes the `io.ReadCloser`, whether a slice aliases internal state, whether the call mutates its argument.
- **State the concurrency contract on the type**, once, then only where a method deviates.
- **Options state their default and their range**, and what an out-of-range value does.
- **Name the cost of a trade-off**: size, speed or memory against fidelity, which way and roughly how much.
- **Cite the clause at the decision**: `(ISO 32000-1, 7.4.4.4)`. Name viewers only when matching them is the documented behavior.
- **One idea per paragraph.** Use short paragraphs, `# Headings` and `-` lists.
- **Say what is not supported.** `Only sequential JPEG qualifies.` saves the caller an experiment.

Public godoc never mentions the corpus, corpus files, gate cells, measurement counts, commit hashes, or how a behavior was found. `TestPublicGodocNeverMentionsCorpus` enforces it.

### Code comments

- Explain _why_, not _what_.
- No numbered steps, no section separators, no comments that restate the code.
- Mark debt with `// TODO: [context]`.
- Reference spec clauses: `// Per ISO 32000-2, Table 116...`.

### Corpus evidence

Corpus measurements back a decision; they are not the decision. Collect them in a `# Corpus evidence` section, the last block of the doc comment of the unexported declaration that decides, or of the test that locks the behavior. The prose above it reads complete without it.

```go
// maxPageTreeDepth caps recursion so a self-referential /Kids chain cannot
// exhaust the goroutine stack. Anti-DoS guard, not spec-mandated: ISO
// 32000-1, 7.7.3.2 makes the page tree a strict tree.
//
// # Corpus evidence
//
//   - All corpora: 5170 of 5171 files parse, and the deepest page tree is 4.
```

One bullet per finding, starting with the corpus (`All corpora`, `govdocs`, `pdfjs`, `verapdf`, `pdf20`, `pdfcpu`, `facturx`, `litho`), then the file names when file-specific, then a colon. Evidence behind a comment inside a function, a struct field, or a `const` group moves to the enclosing declaration.

## Testing

Tests live in `_test.go` files beside the code. Assert observable contracts (expected text present, page count matches), not internal state. Exact-value assertions belong in dedicated regression tests.

Any function whose leading argument is attacker-controlled `[]byte` (filter `Decode`, predictors, font and CMap parsers, image decoders) ships a `Fuzz*` target in a `*_fuzz_test.go`, seeded with one valid and one truncated input.

The integration matrix scores litho against oracles over several corpora. When no corpus file reaches a construct, craft a fixture in the litho corpus. See [test/integration/README.md](test/integration/README.md).

## Pull requests

### Commits

[Conventional Commits](https://www.conventionalcommits.org/), title only: `<type>(<scope>): <description>`. No body, no trailers (no `Co-Authored-By`, no `Signed-off-by`).

Common types: `feat`, `fix`, `refactor`, `test`, `docs`, `chore`, `ci`, `build`. The scope names the area of the change.

Stage specific files. Never `git add -A` or `git add .`.

### Checklist

- [ ] No `pkg/internal` type in a public signature.
- [ ] Errors wrapped, each fact named once, caller-caused errors classified; silenced errors justified and logged.
- [ ] I/O and recursive functions take and check `context.Context`.
- [ ] Concurrency contract documented and honored under `-race`.
- [ ] No eager materialization of binary resources.
- [ ] File-derived sizes bounded before allocation; caps are named consts; new byte decoders have a fuzz target.
- [ ] Verdicts, accept/reject decisions and hardcoded tables cite their clause.
- [ ] `make fmt && make lint && make lint-unparam && make prettify && make lint-prettier` pass with zero warnings.
- [ ] Godoc on every export, `doc.go` per package, no corpus mention in public godoc.
- [ ] `make test-unit` and `make corpus-check` pass.

## Further reading

- [`test/integration/README.md`](test/integration/README.md): the corpus matrix, tool versions, the regression baseline.
- [`pkg/internal/compliance/README.md`](pkg/internal/compliance/README.md): the compliance engine.
- [`pkg/internal/remediation/README.md`](pkg/internal/remediation/README.md): the remediation fixer contract.
