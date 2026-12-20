// Package chromium implements the tenant-scoped Chromium PDF/A-2b API,
// its Go client, the pipeline compiler and the job audit chain (R01-F01).
//
// The default local-rbac mode denies requests until the operator configures
// CHROMIUM_PDF_A_2B_RBAC_TOKENS. It takes comma-separated token:tenant:role
// entries, with reader or writer roles. Send the token as a bearer credential
// and the matching tenant in X-Tenant-ID. In oidc mode the API verifier must
// supply sub, tenant_id and role claims. Use permissive-dev only for local
// development with trusted input.
//
// Submit an HTML or public HTTP(S) URL source to [RouteBasePath] with an
// Idempotency-Key. Active duplicates return HTTP 202. Completed requests
// replay their result while it remains in the bounded job store. An optional
// state file persists inputs and PDFs for a single instance. Protect this file
// as document data. Interrupted jobs become failed records on startup.
//
// A degraded artifact is a summary of the request. When the original content
// is required, reject degraded results or disable fallback. Both full and
// degraded outputs undergo PDF/A-2b validation before delivery.
package chromium
