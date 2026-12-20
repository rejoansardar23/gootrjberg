@signed-webhook-pipelines-v2
Feature: /api/v2/gootrjberg/signed-webhook-pipelines

  Scenario: Reject unauthenticated pipeline submission
    Given I have a Gotenberg container with the following environment variable(s):
      | SIGNED_WEBHOOK_PIPELINES_RBAC_TOKENS       | alpha-key:tenant-alpha:render:write,beta-key:tenant-beta:render:read |
      | SIGNED_WEBHOOK_PIPELINES_SIGNING_SECRET    | integration-only-hmac-fixture-000000                                 |
      | SIGNED_WEBHOOK_PIPELINES_ALLOW_PRIVATE_IPS | true                                                                 |
    And I have a webhook server
    When I post to v2 "/api/v2/gootrjberg/signed-webhook-pipelines" for "tenant-alpha" with token "" and key "submit":
      """
      {
        "schema_version": "2026-01-v2",
        "webhook_url": "{helper}/signed-webhook",
        "method": "POST",
        "key_id": "k1",
        "event_payload": { "status": "rendered" },
        "async": true
      }
      """
    Then the response status code should be 401

  Scenario: Reject unknown signed request fields
    Given I have a Gotenberg container with the following environment variable(s):
      | SIGNED_WEBHOOK_PIPELINES_RBAC_TOKENS       | alpha-key:tenant-alpha:render:write,beta-key:tenant-beta:render:read |
      | SIGNED_WEBHOOK_PIPELINES_SIGNING_SECRET    | integration-only-hmac-fixture-000000                                 |
      | SIGNED_WEBHOOK_PIPELINES_ALLOW_PRIVATE_IPS | true                                                                 |
    And I have a webhook server
    When I post to v2 "/api/v2/gootrjberg/signed-webhook-pipelines" for "tenant-alpha" with token "alpha-key" and key "submit":
      """
      {
        "schema_version": "2026-01-v2",
        "webhook_url": "{helper}/signed-webhook",
        "method": "POST",
        "key_id": "k1",
        "event_payload": { "status": "rendered" },
        "async": true,
        "unknown": true
      }
      """
    Then the response status code should be 400

  Scenario: Idempotent replay returns the original pipeline
    Given I have a Gotenberg container with the following environment variable(s):
      | SIGNED_WEBHOOK_PIPELINES_RBAC_TOKENS       | alpha-key:tenant-alpha:render:write,beta-key:tenant-beta:render:read |
      | SIGNED_WEBHOOK_PIPELINES_SIGNING_SECRET    | integration-only-hmac-fixture-000000                                 |
      | SIGNED_WEBHOOK_PIPELINES_ALLOW_PRIVATE_IPS | true                                                                 |
    And I have a webhook server
    When I post to v2 "/api/v2/gootrjberg/signed-webhook-pipelines" for "tenant-alpha" with token "alpha-key" and key "submit":
      """
      {
        "schema_version": "2026-01-v2",
        "webhook_url": "{helper}/signed-webhook",
        "method": "POST",
        "key_id": "k1",
        "event_payload": { "status": "rendered" },
        "async": true
      }
      """
    Then the response status code should be 202
    When I replay the v2 submission
    Then the response status code should be 200
    And the response header "X-Idempotency-Replayed" should be "true"
    And the v2 job matches the original submission

  Scenario: Reject a different payload with the same idempotency key
    Given I have a Gotenberg container with the following environment variable(s):
      | SIGNED_WEBHOOK_PIPELINES_RBAC_TOKENS       | alpha-key:tenant-alpha:render:write,beta-key:tenant-beta:render:read |
      | SIGNED_WEBHOOK_PIPELINES_SIGNING_SECRET    | integration-only-hmac-fixture-000000                                 |
      | SIGNED_WEBHOOK_PIPELINES_ALLOW_PRIVATE_IPS | true                                                                 |
    And I have a webhook server
    When I post to v2 "/api/v2/gootrjberg/signed-webhook-pipelines" for "tenant-alpha" with token "alpha-key" and key "submit":
      """
      {
        "schema_version": "2026-01-v2",
        "webhook_url": "{helper}/signed-webhook",
        "method": "POST",
        "key_id": "k1",
        "event_payload": { "status": "rendered" },
        "async": true
      }
      """
    Then the response status code should be 202
    When I post to v2 "/api/v2/gootrjberg/signed-webhook-pipelines" for "tenant-alpha" with token "alpha-key" and key "submit":
      """
      {
        "schema_version": "2026-01-v2",
        "webhook_url": "{helper}/signed-webhook",
        "method": "POST",
        "key_id": "k1",
        "event_payload": { "status": "pending" },
        "async": true
      }
      """
    Then the response status code should be 409

  Scenario: Deny cross-tenant access for every read and sync route
    Given I have a Gotenberg container with the following environment variable(s):
      | SIGNED_WEBHOOK_PIPELINES_RBAC_TOKENS       | alpha-key:tenant-alpha:render:write,beta-key:tenant-beta:render:read |
      | SIGNED_WEBHOOK_PIPELINES_SIGNING_SECRET    | integration-only-hmac-fixture-000000                                 |
      | SIGNED_WEBHOOK_PIPELINES_ALLOW_PRIVATE_IPS | true                                                                 |
    And I have a webhook server
    When I post to v2 "/api/v2/gootrjberg/signed-webhook-pipelines" for "tenant-alpha" with token "alpha-key" and key "submit":
      """
      {
        "schema_version": "2026-01-v2",
        "webhook_url": "{helper}/signed-webhook",
        "method": "POST",
        "key_id": "k1",
        "event_payload": { "status": "rendered" },
        "async": true
      }
      """
    Then the response status code should be 202
    When I fetch v2 "/api/v2/gootrjberg/signed-webhook-pipelines/{id}" for "tenant-beta" with token "beta-key"
    Then the response status code should be 403
    When I fetch v2 "/api/v2/gootrjberg/signed-webhook-pipelines/{id}/snapshot" for "tenant-beta" with token "beta-key"
    Then the response status code should be 403
    When I fetch v2 "/api/v2/gootrjberg/signed-webhook-pipelines/{id}/deltas" for "tenant-beta" with token "beta-key"
    Then the response status code should be 403
    When I fetch v2 "/api/v2/gootrjberg/signed-webhook-pipelines/{id}/ws" for "tenant-beta" with token "beta-key"
    Then the response status code should be 403

  Scenario: Block private webhook targets
    Given I have a Gotenberg container with the following environment variable(s):
      | SIGNED_WEBHOOK_PIPELINES_RBAC_TOKENS       | alpha-key:tenant-alpha:render:write,beta-key:tenant-beta:render:read |
      | SIGNED_WEBHOOK_PIPELINES_SIGNING_SECRET    | integration-only-hmac-fixture-000000                                 |
      | SIGNED_WEBHOOK_PIPELINES_ALLOW_PRIVATE_IPS | false                                                                |
    When I post to v2 "/api/v2/gootrjberg/signed-webhook-pipelines" for "tenant-alpha" with token "alpha-key" and key "submit":
      """
      {
        "schema_version": "2026-01-v2",
        "webhook_url": "http://127.0.0.1:1/signed-webhook",
        "method": "POST",
        "key_id": "k1",
        "event_payload": { "status": "rendered" },
        "async": true
      }
      """
    Then the response status code should be 403

  Scenario: Check snapshot integrity and delta catch-up by Lamport clock
    Given I have a Gotenberg container with the following environment variable(s):
      | SIGNED_WEBHOOK_PIPELINES_RBAC_TOKENS       | alpha-key:tenant-alpha:render:write,beta-key:tenant-beta:render:read |
      | SIGNED_WEBHOOK_PIPELINES_SIGNING_SECRET    | integration-only-hmac-fixture-000000                                 |
      | SIGNED_WEBHOOK_PIPELINES_ALLOW_PRIVATE_IPS | true                                                                 |
    And I have a webhook server
    When I post to v2 "/api/v2/gootrjberg/signed-webhook-pipelines" for "tenant-alpha" with token "alpha-key" and key "submit":
      """
      {
        "schema_version": "2026-01-v2",
        "webhook_url": "{helper}/signed-webhook",
        "method": "POST",
        "key_id": "k1",
        "event_payload": { "status": "rendered" },
        "async": true
      }
      """
    Then the response status code should be 202
    And the signed pipeline snapshot and deltas agree

  Scenario: Receive live binary CloudEvents on the WebSocket
    Given I have a Gotenberg container with the following environment variable(s):
      | SIGNED_WEBHOOK_PIPELINES_RBAC_TOKENS       | alpha-key:tenant-alpha:render:write,beta-key:tenant-beta:render:read |
      | SIGNED_WEBHOOK_PIPELINES_SIGNING_SECRET    | integration-only-hmac-fixture-000000                                 |
      | SIGNED_WEBHOOK_PIPELINES_ALLOW_PRIVATE_IPS | true                                                                 |
    And I have a webhook server
    When I post to v2 "/api/v2/gootrjberg/signed-webhook-pipelines" for "tenant-alpha" with token "alpha-key" and key "submit":
      """
      {
        "schema_version": "2026-01-v2",
        "webhook_url": "{helper}/signed-webhook?hold=true",
        "method": "POST",
        "key_id": "k1",
        "event_payload": { "status": "rendered" },
        "async": true
      }
      """
    Then the response status code should be 202
    And I receive a signed pipeline CloudEvent over WebSocket

  Scenario: Verify outbound HMAC and pipeline audit chain
    Given I have a Gotenberg container with the following environment variable(s):
      | SIGNED_WEBHOOK_PIPELINES_RBAC_TOKENS       | alpha-key:tenant-alpha:render:write,beta-key:tenant-beta:render:read |
      | SIGNED_WEBHOOK_PIPELINES_SIGNING_SECRET    | integration-only-hmac-fixture-000000                                 |
      | SIGNED_WEBHOOK_PIPELINES_ALLOW_PRIVATE_IPS | true                                                                 |
    And I have a webhook server
    When I post to v2 "/api/v2/gootrjberg/signed-webhook-pipelines" for "tenant-alpha" with token "alpha-key" and key "submit":
      """
      {
        "schema_version": "2026-01-v2",
        "webhook_url": "{helper}/signed-webhook",
        "method": "POST",
        "key_id": "k1",
        "event_payload": { "status": "rendered" },
        "async": true
      }
      """
    Then the response status code should be 202
    And the signed webhook and its audit chain verify

  Scenario: Return a verifiable offline receipt in under 500 ms
    Given I have a Gotenberg container with the following environment variable(s):
      | SIGNED_WEBHOOK_PIPELINES_RBAC_TOKENS       | alpha-key:tenant-alpha:render:write,beta-key:tenant-beta:render:read |
      | SIGNED_WEBHOOK_PIPELINES_SIGNING_SECRET    | integration-only-hmac-fixture-000000                                 |
      | SIGNED_WEBHOOK_PIPELINES_ALLOW_PRIVATE_IPS | true                                                                 |
    And I have a webhook server
    When I post to v2 "/api/v2/gootrjberg/signed-webhook-pipelines" for "tenant-alpha" with token "alpha-key" and key "submit":
      """
      {
        "schema_version": "2026-01-v2",
        "webhook_url": "{helper}/failing-webhook",
        "method": "POST",
        "key_id": "k1",
        "event_payload": { "status": "rendered" },
        "async": false
      }
      """
    Then the response status code should be 200
    And the v2 response arrived within 500 milliseconds
    And the offline receipt matches the signed payload
