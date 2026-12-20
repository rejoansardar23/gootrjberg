@pdf-ua-accessibility-v2
Feature: /api/v2/gootrjberg/pdf-ua-accessibility

  Scenario: Reject an unauthenticated submission
    Given I have a Gotenberg container with the following environment variable(s):
      | PDF_UA_ACCESSIBILITY_RBAC_TOKENS     | alpha-key:tenant-alpha:render:write,beta-key:tenant-beta:render:read |
      | PDF_UA_ACCESSIBILITY_CALLBACK_SECRET | integration-only-ua-fixture                                          |
    When I post to v2 "/api/v2/gootrjberg/pdf-ua-accessibility" for "tenant-alpha" with token "" and key "submit":
      """
      {
        "schema_version": "2026-01-v2",
        "filename": "report.pdf",
        "pdf_base64": "@base64(page_1.pdf)",
        "options": { "profile": "PDF/UA-1", "language": "en-US", "remediate": false },
        "async": true
      }
      """
    Then the response status code should be 401

  Scenario: Replay the original job with the same key
    Given I have a Gotenberg container with the following environment variable(s):
      | PDF_UA_ACCESSIBILITY_RBAC_TOKENS     | alpha-key:tenant-alpha:render:write,beta-key:tenant-beta:render:read |
      | PDF_UA_ACCESSIBILITY_CALLBACK_SECRET | integration-only-ua-fixture                                          |
    When I post to v2 "/api/v2/gootrjberg/pdf-ua-accessibility" for "tenant-alpha" with token "alpha-key" and key "submit":
      """
      {
        "schema_version": "2026-01-v2",
        "filename": "report.pdf",
        "pdf_base64": "@base64(page_1.pdf)",
        "options": { "profile": "PDF/UA-1", "language": "en-US", "remediate": false },
        "async": true
      }
      """
    Then the response status code should be 202
    When I replay the v2 submission
    Then the response status code should be 200
    And the response header "X-Idempotency-Replayed" should be "true"
    And the v2 job matches the original submission

  Scenario: Reject changed content for a previously used key
    Given I have a Gotenberg container with the following environment variable(s):
      | PDF_UA_ACCESSIBILITY_RBAC_TOKENS     | alpha-key:tenant-alpha:render:write,beta-key:tenant-beta:render:read |
      | PDF_UA_ACCESSIBILITY_CALLBACK_SECRET | integration-only-ua-fixture                                          |
    When I post to v2 "/api/v2/gootrjberg/pdf-ua-accessibility" for "tenant-alpha" with token "alpha-key" and key "submit":
      """
      {
        "schema_version": "2026-01-v2",
        "filename": "report.pdf",
        "pdf_base64": "@base64(page_1.pdf)",
        "options": { "profile": "PDF/UA-1", "language": "en-US", "remediate": false },
        "async": true
      }
      """
    Then the response status code should be 202
    When I post to v2 "/api/v2/gootrjberg/pdf-ua-accessibility" for "tenant-alpha" with token "alpha-key" and key "submit":
      """
      {
        "schema_version": "2026-01-v2",
        "filename": "report.pdf",
        "pdf_base64": "@base64(pages_3.pdf)",
        "options": { "profile": "PDF/UA-1", "language": "en-US", "remediate": false },
        "async": true
      }
      """
    Then the response status code should be 409

  Scenario: Deny cross-tenant access to job resources
    Given I have a Gotenberg container with the following environment variable(s):
      | PDF_UA_ACCESSIBILITY_RBAC_TOKENS     | alpha-key:tenant-alpha:render:write,beta-key:tenant-beta:render:read |
      | PDF_UA_ACCESSIBILITY_CALLBACK_SECRET | integration-only-ua-fixture                                          |
    When I post to v2 "/api/v2/gootrjberg/pdf-ua-accessibility" for "tenant-alpha" with token "alpha-key" and key "submit":
      """
      {
        "schema_version": "2026-01-v2",
        "filename": "report.pdf",
        "pdf_base64": "@base64(page_1.pdf)",
        "options": { "profile": "PDF/UA-1", "language": "en-US", "remediate": false },
        "async": true
      }
      """
    Then the response status code should be 202
    When I fetch v2 "/api/v2/gootrjberg/pdf-ua-accessibility/{id}" for "tenant-beta" with token "beta-key"
    Then the response status code should be 403
    When I fetch v2 "/api/v2/gootrjberg/pdf-ua-accessibility/{id}/report" for "tenant-beta" with token "beta-key"
    Then the response status code should be 403
    When I fetch v2 "/api/v2/gootrjberg/pdf-ua-accessibility/{id}/events" for "tenant-beta" with token "beta-key"
    Then the response status code should be 403

  Scenario: Download and validate the remediated PDF as the owner
    Given I have a Gotenberg container with the following environment variable(s):
      | PDF_UA_ACCESSIBILITY_RBAC_TOKENS     | alpha-key:tenant-alpha:render:write,beta-key:tenant-beta:render:read |
      | PDF_UA_ACCESSIBILITY_CALLBACK_SECRET | integration-only-ua-fixture                                          |
    When I post to v2 "/api/v2/gootrjberg/pdf-ua-accessibility" for "tenant-alpha" with token "alpha-key" and key "submit":
      """
      {
        "schema_version": "2026-01-v2",
        "filename": "report.pdf",
        "pdf_base64": "@base64(page_1.pdf)",
        "options": { "profile": "PDF/UA-1", "language": "en-US", "remediate": true },
        "async": true
      }
      """
    Then the response status code should be 202
    When I fetch v2 "/api/v2/gootrjberg/pdf-ua-accessibility/{id}/events" for "tenant-alpha" with token "alpha-key"
    Then the response status code should be 200
    And the v2 events have type "com.signet.r01.pdf_ua_accessibility.v1" and resume after the first event
    When I fetch v2 "/api/v2/gootrjberg/pdf-ua-accessibility/{id}/artifact" for "tenant-alpha" with token "alpha-key"
    Then the response status code should be 200
    And the response header "Content-Type" should be "application/pdf"
    And the PDF/UA artifact matches the declared digest
    When I fetch v2 "/api/v2/gootrjberg/pdf-ua-accessibility/{id}/artifact" for "tenant-beta" with token "beta-key"
    Then the response status code should be 403

  Scenario: Reject invalid PDF input
    Given I have a Gotenberg container with the following environment variable(s):
      | PDF_UA_ACCESSIBILITY_RBAC_TOKENS     | alpha-key:tenant-alpha:render:write,beta-key:tenant-beta:render:read |
      | PDF_UA_ACCESSIBILITY_CALLBACK_SECRET | integration-only-ua-fixture                                          |
    When I post to v2 "/api/v2/gootrjberg/pdf-ua-accessibility" for "tenant-alpha" with token "alpha-key" and key "submit":
      """
      {
        "schema_version": "2026-01-v2",
        "filename": "report.pdf",
        "pdf_base64": "bm90LWFuLWFjdHVhbC1wZGY=",
        "options": { "profile": "PDF/UA-1", "language": "en-US", "remediate": false },
        "async": true
      }
      """
    Then the response status code should be 422

  Scenario: Reject a loopback callback URL
    Given I have a Gotenberg container with the following environment variable(s):
      | PDF_UA_ACCESSIBILITY_RBAC_TOKENS     | alpha-key:tenant-alpha:render:write,beta-key:tenant-beta:render:read |
      | PDF_UA_ACCESSIBILITY_CALLBACK_SECRET | integration-only-ua-fixture                                          |
    When I post to v2 "/api/v2/gootrjberg/pdf-ua-accessibility" for "tenant-alpha" with token "alpha-key" and key "submit":
      """
      {
        "schema_version": "2026-01-v2",
        "filename": "report.pdf",
        "pdf_base64": "@base64(page_1.pdf)",
        "options": { "profile": "PDF/UA-1", "language": "en-US", "remediate": false },
        "async": true,
        "webhook_url": "http://127.0.0.1:1/blocked"
      }
      """
    Then the response status code should be 403

  Scenario: Resume progress events and deliver a signed callback
    Given I have a Gotenberg container with the following environment variable(s):
      | PDF_UA_ACCESSIBILITY_RBAC_TOKENS       | alpha-key:tenant-alpha:render:write,beta-key:tenant-beta:render:read |
      | PDF_UA_ACCESSIBILITY_CALLBACK_SECRET   | integration-only-ua-fixture                                          |
      | PDF_UA_ACCESSIBILITY_ALLOW_PRIVATE_IPS | true                                                                 |
    And I have a webhook server
    When I post to v2 "/api/v2/gootrjberg/pdf-ua-accessibility" for "tenant-alpha" with token "alpha-key" and key "submit":
      """
      {
        "schema_version": "2026-01-v2",
        "filename": "report.pdf",
        "pdf_base64": "@base64(page_1.pdf)",
        "options": { "profile": "PDF/UA-1", "language": "en-US", "remediate": false },
        "async": true,
        "webhook_url": "{helper}/v2-callback"
      }
      """
    Then the response status code should be 202
    When I fetch v2 "/api/v2/gootrjberg/pdf-ua-accessibility/{id}/events" for "tenant-alpha" with token "alpha-key"
    Then the response status code should be 200
    And the v2 events have type "com.signet.r01.pdf_ua_accessibility.v1" and resume after the first event
    And the PDF/UA callback authenticates this job

  Scenario: Ground accessibility findings in the source document
    Given I have a Gotenberg container with the following environment variable(s):
      | PDF_UA_ACCESSIBILITY_RBAC_TOKENS     | alpha-key:tenant-alpha:render:write,beta-key:tenant-beta:render:read |
      | PDF_UA_ACCESSIBILITY_CALLBACK_SECRET | integration-only-ua-fixture                                          |
    When I post to v2 "/api/v2/gootrjberg/pdf-ua-accessibility" for "tenant-alpha" with token "alpha-key" and key "submit":
      """
      {
        "schema_version": "2026-01-v2",
        "filename": "report.pdf",
        "pdf_base64": "@base64(pages_3.pdf)",
        "options": { "profile": "PDF/UA-1", "language": "en-US", "remediate": false },
        "async": true
      }
      """
    Then the response status code should be 202
    When I fetch v2 "/api/v2/gootrjberg/pdf-ua-accessibility/{id}/events" for "tenant-alpha" with token "alpha-key"
    Then the response status code should be 200
    And the v2 events have type "com.signet.r01.pdf_ua_accessibility.v1" and resume after the first event
    When I fetch v2 "/api/v2/gootrjberg/pdf-ua-accessibility/{id}/report" for "tenant-alpha" with token "alpha-key"
    Then the response status code should be 200
    And all PDF/UA findings have grounded spans

  Scenario: Use offline heuristics within 35 ms when the R38 route is unavailable
    Given I have a webhook server
    And I have a Gotenberg container with the following environment variable(s):
      | PDF_UA_ACCESSIBILITY_RBAC_TOKENS       | alpha-key:tenant-alpha:render:write,beta-key:tenant-beta:render:read |
      | PDF_UA_ACCESSIBILITY_CALLBACK_SECRET   | integration-only-ua-fixture                                          |
      | PDF_UA_ACCESSIBILITY_ALLOW_PRIVATE_IPS | true                                                                 |
      | PDF_UA_ACCESSIBILITY_R38_URL           | {helper}/missing-r38                                                 |
    When I post to v2 "/api/v2/gootrjberg/pdf-ua-accessibility" for "tenant-alpha" with token "alpha-key" and key "submit":
      """
      {
        "schema_version": "2026-01-v2",
        "filename": "report.pdf",
        "pdf_base64": "@base64(page_1.pdf)",
        "options": { "profile": "PDF/UA-1", "language": "en-US", "remediate": false, "use_r38_router": true },
        "async": false
      }
      """
    Then the response status code should be 200
    And the v2 response arrived within 35 milliseconds
    And the response body should match JSON:
      """
      { "degraded_fallback_used": true, "report": { "model_source": "heuristic-offline" } }
      """

  Scenario: Verify the audit chain and final report
    Given I have a Gotenberg container with the following environment variable(s):
      | PDF_UA_ACCESSIBILITY_RBAC_TOKENS     | alpha-key:tenant-alpha:render:write,beta-key:tenant-beta:render:read |
      | PDF_UA_ACCESSIBILITY_CALLBACK_SECRET | integration-only-ua-fixture                                          |
    When I post to v2 "/api/v2/gootrjberg/pdf-ua-accessibility" for "tenant-alpha" with token "alpha-key" and key "submit":
      """
      {
        "schema_version": "2026-01-v2",
        "filename": "report.pdf",
        "pdf_base64": "@base64(page_1.pdf)",
        "options": { "profile": "PDF/UA-1", "language": "en-US", "remediate": false },
        "async": true
      }
      """
    Then the response status code should be 202
    When I fetch v2 "/api/v2/gootrjberg/pdf-ua-accessibility/{id}/events" for "tenant-alpha" with token "alpha-key"
    Then the response status code should be 200
    And the v2 events have type "com.signet.r01.pdf_ua_accessibility.v1" and resume after the first event
    When I fetch v2 "/api/v2/gootrjberg/pdf-ua-accessibility/{id}" for "tenant-alpha" with token "alpha-key"
    Then the response status code should be 200
    And the PDF/UA checkpoints and final report verify
