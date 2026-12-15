@template-merge-engine-v2
Feature: /api/v2/gootrjberg/template-merge-engine

  Scenario: Require a bearer token
    Given a template merge server in "normal" mode with an ephemeral trusted key
    When I submit a "unauthenticated" signed merge for "invoice-2026" with policy "" and key "merge"
    Then the response status code should be 401
    And the response body should match JSON:
      """
      { "code": "OWN01_UNAUTHORIZED" }
      """

  Scenario: Verify the signed merge, returned record and audit chain
    Given a template merge server in "normal" mode with an ephemeral trusted key
    When I submit a "valid" signed merge for "invoice-2026" with policy "" and key "merge"
    Then the response status code should be 200
    And the v2 response has nonempty fields "report_url,events_url,artifact_url"
    And the response body should match JSON:
      """
      {
        "record": {
          "entity": "gootrjberg_core_f05_state_f05",
          "tenant_id": "tenant-alpha",
          "status": "completed",
          "signature_verified": true
        }
      }
      """
    And the signed merge audit chain verifies

  Scenario: Deny a changed variable after signing, including on replay
    Given a template merge server in "normal" mode with an ephemeral trusted key
    When I submit a "tampered" signed merge for "invoice-2026" with policy "" and key "merge"
    Then the response status code should be 403
    And the response body should match JSON:
      """
      { "code": "OWN01_SIGNATURE_INVALID" }
      """
    When I replay the v2 submission
    Then the response status code should be 403
    And the response body should match JSON:
      """
      { "code": "OWN01_SIGNATURE_INVALID" }
      """

  Scenario: Only administrators can register a policy and template prefixes fail closed
    Given a template merge server in "normal" mode with an ephemeral trusted key
    When I post to v2 "/api/v2/gootrjberg/template-merge-engine/policies/register" for "tenant-alpha" with token "writer-key" and key "submit":
      """
      {
        "policy_id": "invoice-only-v1",
        "version": "1.0.0",
        "tenant_id": "tenant-alpha",
        "nodes": [
          { "id": "sig", "kind": "require_signature", "fail_closed": true },
          {
            "id": "prefix",
            "kind": "allowed_template_prefix",
            "depends_on": ["sig"],
            "params": { "prefix": "invoice-" },
            "fail_closed": true
          }
        ]
      }
      """
    Then the response status code should be 403
    When I post to v2 "/api/v2/gootrjberg/template-merge-engine/policies/register" for "tenant-alpha" with token "alpha-key" and key "submit":
      """
      {
        "policy_id": "invoice-only-v1",
        "version": "1.0.0",
        "tenant_id": "tenant-alpha",
        "nodes": [
          { "id": "sig", "kind": "require_signature", "fail_closed": true },
          {
            "id": "prefix",
            "kind": "allowed_template_prefix",
            "depends_on": ["sig"],
            "params": { "prefix": "invoice-" },
            "fail_closed": true
          }
        ]
      }
      """
    Then the response status code should be 201
    When I submit a "valid" signed merge for "contract-99" with policy "invoice-only-v1" and key "merge"
    Then the response status code should be 403
    And the response body should match JSON:
      """
      { "code": "OWN01_POLICY_DENIED" }
      """

  Scenario: Return the original job for identical submissions and reject conflicting content
    Given a template merge server in "normal" mode with an ephemeral trusted key
    When I submit a "valid" signed merge for "invoice-2026" with policy "" and key "merge"
    Then the response status code should be 200
    When I replay the v2 submission
    Then the response status code should be 200
    And the response header "X-Idempotency-Replayed" should be "true"
    And the response body should match JSON:
      """
      { "idempotency_replayed": true }
      """
    And the v2 job matches the original submission
    When I submit a "valid" signed merge for "invoice-2027" with policy "" and key "merge"
    Then the response status code should be 409
    And the response body should match JSON:
      """
      { "code": "OWN01_IDEMPOTENCY_CONFLICT" }
      """

  Scenario: Deny cross-tenant reads of job, stream and artifact
    Given a template merge server in "normal" mode with an ephemeral trusted key
    When I submit a "valid" signed merge for "invoice-2026" with policy "" and key "merge"
    Then the response status code should be 200
    When I fetch v2 "/api/v2/gootrjberg/template-merge-engine/{id}" for "tenant-beta" with token "beta-key"
    Then the response status code should be 403
    And the response body should match JSON:
      """
      { "code": "OWN01_FORBIDDEN" }
      """
    When I fetch v2 "/api/v2/gootrjberg/template-merge-engine/{id}/events" for "tenant-beta" with token "beta-key"
    Then the response status code should be 403
    And the response body should match JSON:
      """
      { "code": "OWN01_FORBIDDEN" }
      """
    When I fetch v2 "/api/v2/gootrjberg/template-merge-engine/{id}/artifact" for "tenant-beta" with token "beta-key"
    Then the response status code should be 403
    And the response body should match JSON:
      """
      { "code": "OWN01_FORBIDDEN" }
      """

  Scenario: Resume asynchronous lifecycle events by sequence
    Given a template merge server in "normal" mode with an ephemeral trusted key
    When I submit a "async" signed merge for "invoice-2026" with policy "" and key "merge"
    Then the response status code should be 202
    When I fetch v2 "/api/v2/gootrjberg/template-merge-engine/{id}/events" for "tenant-alpha" with token "alpha-key"
    Then the response status code should be 200
    And the v2 events have type "com.signet.r01.template_merge_engine.v1" and resume after the first event

  Scenario: Download a merged PDF with matching artifact digests
    Given a template merge server in "normal" mode with an ephemeral trusted key
    When I submit a "valid" signed merge for "invoice-2026" with policy "" and key "merge"
    Then the response status code should be 200
    When I fetch v2 "/api/v2/gootrjberg/template-merge-engine/{id}/artifact" for "tenant-alpha" with token "alpha-key"
    Then the response status code should be 200
    And the response header "Content-Type" should contain "application/pdf"
    And the merged document matches its SHA-256 digest

  Scenario: Complete offline fallback in under 500 ms
    Given a template merge server in "fallback" mode with an ephemeral trusted key
    When I submit a "valid" signed merge for "invoice-2026" with policy "" and key "merge"
    Then the response status code should be 200
    And the v2 response arrived within 500 milliseconds
    And the response body should match JSON:
      """
      { "record": { "degraded_fallback_used": true, "status": "degraded_completed" } }
      """
    And the signed merge audit chain verifies
