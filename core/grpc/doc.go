// Package grpc implements R01-F07 gRPC Streaming under OWN-01, Part of #1 (R01-F07).
//
// It provides the shared wire schema, CloudEvents 1.0 signing and verification,
// length-prefixed gRPC framing, SSRF-hardened webhook target validation,
// tamper-evident audit chains, per-target circuit breakers, idempotent resilient
// delivery with sub-500ms offline fallback receipts, and a high-throughput
// min-heap durable scheduler.
package grpc
