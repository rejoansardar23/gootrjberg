@chromium
@chromium-pdf-a-2b-v2
Feature: Chromium PDF/A-2b v2 API (R01-F01)

  # FR01: Tenant isolation and idempotency
  Scenario: FR01 Synchronous HTML to PDF/A-2b submission with tenant isolation and idempotent replay
    Given I have a Gotenberg container with the following environment variable(s):
      | CHROMIUM_PDF_A_2B_RBAC_TOKENS | alpha-key:tenant-alpha:writer,beta-key:tenant-beta:writer,gamma-key:tenant-gamma:writer,owner-key:tenant-owner:writer,other-key:tenant-attacker:reader |
    When I send a "POST" JSON request to "/api/v2/gootrjberg/chromium-pdf-a-2b" with headers:
      | X-Tenant-ID     | tenant-alpha        |
      | Authorization   | Bearer alpha-key    |
      | Idempotency-Key | idem-fr01-sync-001  |
      | Gotenberg-Trace | trace-fr01-sync-001 |
      | Content-Type    | application/json    |
    And the JSON request body is:
      """
      {
        "schema_version": "2026-01-v2",
        "source_type": "html",
        "html": "<!doctype html><html><body><h1>FR01 Invoice</h1></body></html>",
        "pdf_profile": "PDF/A-2b",
        "async": false
      }
      """
    Then the response status code should be 200
    And the response header "Content-Type" should contain "application/json"
    And the response JSON should record tenant "tenant-alpha" with status "completed" and profile "PDF/A-2b"
    When I replay the same "POST" JSON request with tenant "tenant-alpha" and idempotency key "idem-fr01-sync-001"
    Then the response status code should be 200
    And the replayed response should return the identical job id and audit checksum without creating a duplicate job

  Scenario: FR01 Idempotency key reuse with a different payload returns 409 conflict
    Given I have a Gotenberg container with the following environment variable(s):
      | CHROMIUM_PDF_A_2B_RBAC_TOKENS | alpha-key:tenant-alpha:writer,beta-key:tenant-beta:writer,gamma-key:tenant-gamma:writer,owner-key:tenant-owner:writer,other-key:tenant-attacker:reader |
    When I send a "POST" JSON request to "/api/v2/gootrjberg/chromium-pdf-a-2b" with headers:
      | X-Tenant-ID     | tenant-alpha           |
      | Authorization   | Bearer alpha-key       |
      | Idempotency-Key | idem-fr01-conflict-001 |
      | Content-Type    | application/json       |
    And the JSON request body is:
      """
      {
        "schema_version": "2026-01-v2",
        "source_type": "html",
        "html": "<!doctype html><html><body><p>Original payload</p></body></html>",
        "pdf_profile": "PDF/A-2b"
      }
      """
    Then the response status code should be 200
    When I send a "POST" JSON request to "/api/v2/gootrjberg/chromium-pdf-a-2b" with headers:
      | X-Tenant-ID     | tenant-alpha           |
      | Authorization   | Bearer alpha-key       |
      | Idempotency-Key | idem-fr01-conflict-001 |
      | Content-Type    | application/json       |
    And the JSON request body is:
      """
      {
        "schema_version": "2026-01-v2",
        "source_type": "html",
        "html": "<!doctype html><html><body><p>Mutated payload</p></body></html>",
        "pdf_profile": "PDF/A-2b"
      }
      """
    Then the response status code should be 409
    And the response body should match JSON:
      """
      {
        "code": "OWN01_IDEMPOTENCY_CONFLICT",
        "message": "ignore",
        "retryable": false,
        "degraded_fallback_used": false,
        "correlation_id": "ignore"
      }
      """

  Scenario: FR01 Missing X-Tenant-ID header is rejected with structured SES-2 error envelope
    Given I have a Gotenberg container with the following environment variable(s):
      | CHROMIUM_PDF_A_2B_RBAC_TOKENS | alpha-key:tenant-alpha:writer,beta-key:tenant-beta:writer,gamma-key:tenant-gamma:writer,owner-key:tenant-owner:writer,other-key:tenant-attacker:reader |
    When I send a "POST" JSON request to "/api/v2/gootrjberg/chromium-pdf-a-2b" with headers:
      | Idempotency-Key | idem-fr01-no-tenant-001 |
      | Authorization   | Bearer alpha-key        |
      | Content-Type    | application/json        |
    And the JSON request body is:
      """
      {
        "schema_version": "2026-01-v2",
        "source_type": "html",
        "html": "<!doctype html><html><body><p>No tenant</p></body></html>",
        "pdf_profile": "PDF/A-2b"
      }
      """
    Then the response status code should be 401
    And the response body should match JSON:
      """
      {
        "code": "OWN01_UNAUTHORIZED",
        "message": "ignore",
        "retryable": false,
        "degraded_fallback_used": false,
        "correlation_id": "ignore"
      }
      """

  # FR02: Versioned schema validation and SSE CloudEvents streaming
  Scenario: FR02 Unsupported schema_version is rejected with OWN01_VALIDATION_FAILED
    Given I have a Gotenberg container with the following environment variable(s):
      | CHROMIUM_PDF_A_2B_RBAC_TOKENS | alpha-key:tenant-alpha:writer,beta-key:tenant-beta:writer,gamma-key:tenant-gamma:writer,owner-key:tenant-owner:writer,other-key:tenant-attacker:reader |
    When I send a "POST" JSON request to "/api/v2/gootrjberg/chromium-pdf-a-2b" with headers:
      | X-Tenant-ID     | tenant-beta          |
      | Authorization   | Bearer beta-key      |
      | Idempotency-Key | idem-fr02-schema-001 |
      | Content-Type    | application/json     |
    And the JSON request body is:
      """
      {
        "schema_version": "2025-01-v1",
        "source_type": "html",
        "html": "<!doctype html><html><body><p>Legacy schema</p></body></html>",
        "pdf_profile": "PDF/A-2b"
      }
      """
    Then the response status code should be 400
    And the response body should match JSON:
      """
      {
        "code": "OWN01_VALIDATION_FAILED",
        "message": "ignore",
        "retryable": false,
        "degraded_fallback_used": false,
        "correlation_id": "ignore"
      }
      """

  Scenario: FR02 Cyclic pipeline DAG is rejected during compilation
    Given I have a Gotenberg container with the following environment variable(s):
      | CHROMIUM_PDF_A_2B_RBAC_TOKENS | alpha-key:tenant-alpha:writer,beta-key:tenant-beta:writer,gamma-key:tenant-gamma:writer,owner-key:tenant-owner:writer,other-key:tenant-attacker:reader |
    When I send a "POST" JSON request to "/api/v2/gootrjberg/chromium-pdf-a-2b" with headers:
      | X-Tenant-ID     | tenant-beta         |
      | Authorization   | Bearer beta-key     |
      | Idempotency-Key | idem-fr02-cycle-001 |
      | Content-Type    | application/json    |
    And the JSON request body is:
      """
      {
        "schema_version": "2026-01-v2",
        "source_type": "html",
        "html": "<!doctype html><html><body><p>Cycle test</p></body></html>",
        "pdf_profile": "PDF/A-2b",
        "pipeline": [
          {
            "id": "node-a",
            "op": "render_chromium",
            "depends_on": ["node-b"]
          },
          {
            "id": "node-b",
            "op": "remediate_pdfa2b",
            "depends_on": ["node-a"]
          }
        ]
      }
      """
    Then the response status code should be 422
    And the response body should match JSON:
      """
      {
        "code": "OWN01_VALIDATION_FAILED",
        "message": "ignore",
        "retryable": false,
        "degraded_fallback_used": false,
        "correlation_id": "ignore"
      }
      """

  Scenario: FR02 Asynchronous job streams CloudEvents over SSE with type com.signet.r01.chromium_pdf_a_2b.v1
    Given I have a Gotenberg container with the following environment variable(s):
      | CHROMIUM_PDF_A_2B_RBAC_TOKENS | alpha-key:tenant-alpha:writer,beta-key:tenant-beta:writer,gamma-key:tenant-gamma:writer,owner-key:tenant-owner:writer,other-key:tenant-attacker:reader |
    When I send a "POST" JSON request to "/api/v2/gootrjberg/chromium-pdf-a-2b" with headers:
      | X-Tenant-ID     | tenant-beta        |
      | Authorization   | Bearer beta-key    |
      | Idempotency-Key | idem-fr02-sse-001  |
      | Gotenberg-Trace | trace-fr02-sse-001 |
      | Content-Type    | application/json   |
    And the JSON request body is:
      """
      {
        "schema_version": "2026-01-v2",
        "source_type": "html",
        "html": "<!doctype html><html><body><h1>Async SSE Render</h1></body></html>",
        "pdf_profile": "PDF/A-2b",
        "async": true
      }
      """
    Then the response status code should be 202
    When I stream SSE events from "/api/v2/gootrjberg/chromium-pdf-a-2b/{job_id}/events" for tenant "tenant-beta"
    Then the response header "Content-Type" should contain "text/event-stream"
    And every streamed CloudEvent should have specversion "1.0" and type "com.signet.r01.chromium_pdf_a_2b.v1"
    And the SSE stream should end with a terminal status and a non-empty audit checksum

  # FR03: Checksummed state transitions and degraded fallback
  Scenario: FR03 Checksummed audit chain and downloadable PDF/A-2b artifact
    Given I have a Gotenberg container with the following environment variable(s):
      | CHROMIUM_PDF_A_2B_RBAC_TOKENS | alpha-key:tenant-alpha:writer,beta-key:tenant-beta:writer,gamma-key:tenant-gamma:writer,owner-key:tenant-owner:writer,other-key:tenant-attacker:reader |
    When I send a "POST" JSON request to "/api/v2/gootrjberg/chromium-pdf-a-2b" with headers:
      | X-Tenant-ID     | tenant-gamma        |
      | Authorization   | Bearer gamma-key    |
      | Idempotency-Key | idem-fr03-audit-001 |
      | Content-Type    | application/json    |
    And the JSON request body is:
      """
      {
        "schema_version": "2026-01-v2",
        "source_type": "html",
        "html": "<!doctype html><html><body><h1>Audit Chain Document</h1></body></html>",
        "pdf_profile": "PDF/A-2b",
        "async": false
      }
      """
    Then the response status code should be 200
    When I make a "GET" request to Gotenberg at the "/api/v2/gootrjberg/chromium-pdf-a-2b/{job_id}" endpoint with the following header(s):
      | X-Tenant-ID   | tenant-gamma     |
      | Authorization | Bearer gamma-key |
    Then the response status code should be 200
    And the state record should contain monotonically sequenced SHA-256 checkpoints linking prev_checksum to audit_checksum
    When I make a "GET" request to Gotenberg at the "/api/v2/gootrjberg/chromium-pdf-a-2b/{job_id}/artifact" endpoint with the following header(s):
      | X-Tenant-ID   | tenant-gamma     |
      | Authorization | Bearer gamma-key |
    Then the response status code should be 200
    And the response header "Content-Type" should contain "application/pdf"
    And the response PDF(s) should be valid "PDF/A-2b" with a tolerance of 0 failed rule(s)

  Scenario: FR03 Degraded fallback produces a valid PDF/A-2b artifact when Chromium is unavailable
    Given I have a Gotenberg container with the following environment variable(s):
      | CHROMIUM_PDF_A_2B_RBAC_TOKENS | alpha-key:tenant-alpha:writer,beta-key:tenant-beta:writer,gamma-key:tenant-gamma:writer,owner-key:tenant-owner:writer,other-key:tenant-attacker:reader |
      | CHROMIUM_BIN_PATH             | /bin/false                                                                                                                                             |
      | CHROMIUM_AUTO_START           | false                                                                                                                                                  |
    When I send a "POST" JSON request to "/api/v2/gootrjberg/chromium-pdf-a-2b" with headers:
      | X-Tenant-ID     | tenant-gamma           |
      | Authorization   | Bearer gamma-key       |
      | Idempotency-Key | idem-fr03-fallback-001 |
      | Content-Type    | application/json       |
    And the JSON request body is:
      """
      {
        "schema_version": "2026-01-v2",
        "source_type": "html",
        "html": "<!doctype html><html><body><h1>Degraded Fallback</h1></body></html>",
        "pdf_profile": "PDF/A-2b",
        "async": false
      }
      """
    Then the response status code should be 200
    And the state record should report status "degraded_fallback" with degraded_fallback_used true
    When I make a "GET" request to Gotenberg at the "/api/v2/gootrjberg/chromium-pdf-a-2b/{job_id}/artifact" endpoint with the following header(s):
      | X-Tenant-ID   | tenant-gamma     |
      | Authorization | Bearer gamma-key |
    Then the response status code should be 200
    And the response header "Content-Type" should contain "application/pdf"
    And the response PDF(s) should be valid "PDF/A-2b" with a tolerance of 0 failed rule(s)

  # Security: Cross-tenant IDOR rejection
  Scenario: IDOR rejection blocks cross-tenant access to job status, SSE events, and artifact
    Given I have a Gotenberg container with the following environment variable(s):
      | CHROMIUM_PDF_A_2B_RBAC_TOKENS | alpha-key:tenant-alpha:writer,beta-key:tenant-beta:writer,gamma-key:tenant-gamma:writer,owner-key:tenant-owner:writer,other-key:tenant-attacker:reader |
    When I send a "POST" JSON request to "/api/v2/gootrjberg/chromium-pdf-a-2b" with headers:
      | X-Tenant-ID     | tenant-owner        |
      | Authorization   | Bearer owner-key    |
      | Idempotency-Key | idem-idor-owner-001 |
      | Content-Type    | application/json    |
    And the JSON request body is:
      """
      {
        "schema_version": "2026-01-v2",
        "source_type": "html",
        "html": "<!doctype html><html><body><h1>Confidential Tenant Doc</h1></body></html>",
        "pdf_profile": "PDF/A-2b",
        "async": false
      }
      """
    Then the response status code should be 200
    When I make a "GET" request to Gotenberg at the "/api/v2/gootrjberg/chromium-pdf-a-2b/{job_id}" endpoint with the following header(s):
      | X-Tenant-ID   | tenant-attacker  |
      | Authorization | Bearer other-key |
    Then the response status code should be 403
    And the response body should match JSON:
      """
      {
        "code": "OWN01_FORBIDDEN",
        "message": "ignore",
        "retryable": false,
        "degraded_fallback_used": false,
        "correlation_id": "ignore"
      }
      """
    When I make a "GET" request to Gotenberg at the "/api/v2/gootrjberg/chromium-pdf-a-2b/{job_id}/events" endpoint with the following header(s):
      | X-Tenant-ID   | tenant-attacker  |
      | Authorization | Bearer other-key |
    Then the response status code should be 403
    When I make a "GET" request to Gotenberg at the "/api/v2/gootrjberg/chromium-pdf-a-2b/{job_id}/artifact" endpoint with the following header(s):
      | X-Tenant-ID   | tenant-attacker  |
      | Authorization | Bearer other-key |
    Then the response status code should be 403
