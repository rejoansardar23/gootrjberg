@libreoffice
@libreoffice-office-to-pdf-v2
Feature: /api/v2/gootrjberg/libreoffice-office-to-pdf

  Scenario: Require credentials and a tenant
    Given I have a Gotenberg container with the following environment variable(s):
      | LIBREOFFICE_OFFICE_TO_PDF_RBAC_TOKENS | alpha-key:tenant-alpha:render:write,read-key:tenant-alpha:render:read,beta-key:tenant-beta:render:read |
    When I post to v2 "/api/v2/gootrjberg/libreoffice-office-to-pdf" for "" with token "" and key "submit":
      """
      {
        "schema_version": "2026-01-v2",
        "documents": [{ "filename": "page_1.docx", "content_base64": "@base64(page_1.docx)" }]
      }
      """
    Then the response status code should be 401
    And the response body should match JSON:
      """
      { "code": "OWN01_UNAUTHORIZED" }
      """

  Scenario: Deduplicate identical submissions
    Given I have a Gotenberg container with the following environment variable(s):
      | LIBREOFFICE_OFFICE_TO_PDF_RBAC_TOKENS | alpha-key:tenant-alpha:render:write,read-key:tenant-alpha:render:read,beta-key:tenant-beta:render:read |
    When I post to v2 "/api/v2/gootrjberg/libreoffice-office-to-pdf" for "tenant-alpha" with token "alpha-key" and key "submit":
      """
      {
        "schema_version": "2026-01-v2",
        "documents": [{ "filename": "page_1.docx", "content_base64": "@base64(page_1.docx)" }]
      }
      """
    Then the response status code should be 200
    And the response body should match JSON:
      """
      { "status": "completed" }
      """
    When I replay the v2 submission
    Then the response status code should be 200
    And the v2 job matches the original submission

  Scenario: Reject reusing a key with a different payload
    Given I have a Gotenberg container with the following environment variable(s):
      | LIBREOFFICE_OFFICE_TO_PDF_RBAC_TOKENS | alpha-key:tenant-alpha:render:write,read-key:tenant-alpha:render:read,beta-key:tenant-beta:render:read |
    When I post to v2 "/api/v2/gootrjberg/libreoffice-office-to-pdf" for "tenant-alpha" with token "alpha-key" and key "submit":
      """
      {
        "schema_version": "2026-01-v2",
        "documents": [{ "filename": "page_1.docx", "content_base64": "@base64(page_1.docx)" }]
      }
      """
    Then the response status code should be 200
    When I post to v2 "/api/v2/gootrjberg/libreoffice-office-to-pdf" for "tenant-alpha" with token "alpha-key" and key "submit":
      """
      {
        "schema_version": "2026-01-v2",
        "documents": [{ "filename": "sheet.csv", "content_base64": "@base64(sheet.csv)" }]
      }
      """
    Then the response status code should be 409
    And the response body should match JSON:
      """
      { "code": "OWN01_IDEMPOTENCY_CONFLICT" }
      """

  Scenario: Deny cross-tenant access to the job, events and artifact
    Given I have a Gotenberg container with the following environment variable(s):
      | LIBREOFFICE_OFFICE_TO_PDF_RBAC_TOKENS | alpha-key:tenant-alpha:render:write,read-key:tenant-alpha:render:read,beta-key:tenant-beta:render:read |
    When I post to v2 "/api/v2/gootrjberg/libreoffice-office-to-pdf" for "tenant-alpha" with token "alpha-key" and key "submit":
      """
      {
        "schema_version": "2026-01-v2",
        "documents": [{ "filename": "page_1.docx", "content_base64": "@base64(page_1.docx)" }]
      }
      """
    Then the response status code should be 200
    When I fetch v2 "/api/v2/gootrjberg/libreoffice-office-to-pdf/{id}" for "tenant-beta" with token "beta-key"
    Then the response status code should be 403
    And the response body should match JSON:
      """
      { "code": "OWN01_FORBIDDEN" }
      """
    When I fetch v2 "/api/v2/gootrjberg/libreoffice-office-to-pdf/{id}/events" for "tenant-beta" with token "beta-key"
    Then the response status code should be 403
    And the response body should match JSON:
      """
      { "code": "OWN01_FORBIDDEN" }
      """
    When I fetch v2 "/api/v2/gootrjberg/libreoffice-office-to-pdf/{id}/artifact" for "tenant-beta" with token "beta-key"
    Then the response status code should be 403
    And the response body should match JSON:
      """
      { "code": "OWN01_FORBIDDEN" }
      """

  Scenario: Reject a missing filename
    Given I have a Gotenberg container with the following environment variable(s):
      | LIBREOFFICE_OFFICE_TO_PDF_RBAC_TOKENS | alpha-key:tenant-alpha:render:write,read-key:tenant-alpha:render:read,beta-key:tenant-beta:render:read |
    When I post to v2 "/api/v2/gootrjberg/libreoffice-office-to-pdf" for "tenant-alpha" with token "alpha-key" and key "submit":
      """
      { "schema_version": "2026-01-v2", "documents": [{ "filename": "", "content_base64": "@base64(page_1.docx)" }] }
      """
    Then the response status code should be 400
    And the response body should match JSON:
      """
      { "code": "OWN01_VALIDATION_FAILED" }
      """

  Scenario: Block macro-enabled documents
    Given I have a Gotenberg container with the following environment variable(s):
      | LIBREOFFICE_OFFICE_TO_PDF_RBAC_TOKENS | alpha-key:tenant-alpha:render:write,read-key:tenant-alpha:render:read,beta-key:tenant-beta:render:read |
    When I post to v2 "/api/v2/gootrjberg/libreoffice-office-to-pdf" for "tenant-alpha" with token "alpha-key" and key "submit":
      """
      {
        "schema_version": "2026-01-v2",
        "documents": [{ "filename": "macro.docm", "content_base64": "@base64(page_1.docx)" }]
      }
      """
    Then the response status code should be 422
    And the response body should match JSON:
      """
      { "code": "OWN01_VALIDATION_FAILED" }
      """

  Scenario: Reject an unsupported version
    Given I have a Gotenberg container with the following environment variable(s):
      | LIBREOFFICE_OFFICE_TO_PDF_RBAC_TOKENS | alpha-key:tenant-alpha:render:write,read-key:tenant-alpha:render:read,beta-key:tenant-beta:render:read |
    When I post to v2 "/api/v2/gootrjberg/libreoffice-office-to-pdf" for "tenant-alpha" with token "alpha-key" and key "submit":
      """
      {
        "schema_version": "legacy",
        "documents": [{ "filename": "page_1.docx", "content_base64": "@base64(page_1.docx)" }]
      }
      """
    Then the response status code should be 400
    And the response body should match JSON:
      """
      { "code": "OWN01_VALIDATION_FAILED" }
      """

  Scenario: Return links and resume CloudEvents for an asynchronous job
    Given I have a Gotenberg container with the following environment variable(s):
      | LIBREOFFICE_OFFICE_TO_PDF_RBAC_TOKENS | alpha-key:tenant-alpha:render:write,read-key:tenant-alpha:render:read,beta-key:tenant-beta:render:read |
    When I post to v2 "/api/v2/gootrjberg/libreoffice-office-to-pdf" for "tenant-alpha" with token "alpha-key" and key "submit":
      """
      {
        "schema_version": "2026-01-v2",
        "documents": [{ "filename": "page_1.docx", "content_base64": "@base64(page_1.docx)" }],
        "async": true
      }
      """
    Then the response status code should be 202
    And the v2 response has nonempty fields "events_url,artifact_url"
    When I fetch v2 "/api/v2/gootrjberg/libreoffice-office-to-pdf/{id}/events" for "tenant-alpha" with token "read-key"
    Then the response status code should be 200
    And the v2 events have type "com.signet.r01.libreoffice_office_to_pdf.v1" and resume after the first event

  Scenario: Link the PDF and checkpoint digests
    Given I have a Gotenberg container with the following environment variable(s):
      | LIBREOFFICE_OFFICE_TO_PDF_RBAC_TOKENS | alpha-key:tenant-alpha:render:write,read-key:tenant-alpha:render:read,beta-key:tenant-beta:render:read |
    When I post to v2 "/api/v2/gootrjberg/libreoffice-office-to-pdf" for "tenant-alpha" with token "alpha-key" and key "submit":
      """
      {
        "schema_version": "2026-01-v2",
        "documents": [{ "filename": "page_1.docx", "content_base64": "@base64(page_1.docx)" }]
      }
      """
    Then the response status code should be 200
    And the response body should match JSON:
      """
      { "status": "completed" }
      """
    When I fetch v2 "/api/v2/gootrjberg/libreoffice-office-to-pdf/{id}/artifact" for "tenant-alpha" with token "read-key"
    Then the response status code should be 200
    And the response header "Content-Type" should contain "application/pdf"
    And the response header "Content-Disposition" should contain "attachment"
    And the v2 PDF matches its SHA-256 digest and job checkpoints

  Scenario: Return an explicitly degraded PDF within 500 ms when LOK is unavailable
    Given I have a Gotenberg container with the following environment variable(s):
      | LIBREOFFICE_OFFICE_TO_PDF_RBAC_TOKENS | alpha-key:tenant-alpha:render:write,read-key:tenant-alpha:render:read,beta-key:tenant-beta:render:read |
      | LOK_BIN_PATH                          | /bin/false                                                                                             |
      | LIBREOFFICE_AUTO_START                | false                                                                                                  |
    When I post to v2 "/api/v2/gootrjberg/libreoffice-office-to-pdf" for "tenant-alpha" with token "alpha-key" and key "submit":
      """
      {
        "schema_version": "2026-01-v2",
        "documents": [{ "filename": "page_1.docx", "content_base64": "@base64(page_1.docx)" }]
      }
      """
    Then the response status code should be 200
    And the v2 response arrived within 500 milliseconds
    And the response body should match JSON:
      """
      { "status": "degraded_fallback", "degraded_fallback_used": true }
      """
