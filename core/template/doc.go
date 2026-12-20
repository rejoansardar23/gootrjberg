// Package template implements the R01-F05 policy, governance, and cryptographic
// verification engine for the Template Merge Engine under OWN-01 and
// contracts.pdf.render.http.v1.
//
// It provides canonical manifest digesting, Ed25519 signature verification with
// tenant-scoped key rotation and revocation, fail-closed policy DAG evaluation
// via deterministic topological sorting, bounded verification caching,
// tamper-evident SHA-256 audit chains, and a deterministic offline PDF fallback
// merger backed by the vendored litho PDF engine.
package template
