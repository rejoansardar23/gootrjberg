// Package worker implements Issue #1 Feature 06 (R01-F06): Worker Pool
// Isolation — a Cross-Source Indexing, Federation & Query Engine under OWN-01
// (contracts.pdf.render.http.v1).
//
// It provides tenant-isolated worker pools with per-tenant concurrency quotas,
// a cost-based query planner with predicate pushdown, Reciprocal Rank Fusion
// (RRF), R22 pre-filter bitmap intersection (with local RBAC bitmap fallback),
// a hard 512 MiB per-query memory ceiling with deterministic 0o600 spill-to-disk,
// REST Cursor / GraphQL / custom binary-batch and Arrow Flight DoGet / SSE endpoints
// emitting CloudEvents 1.0 (com.signet.r01.worker_pool_isolation.v1), and
// checksummed state transitions (gootrjberg_core_f06_state_f06) with < 500ms
// deterministic offline fallback.
package worker
