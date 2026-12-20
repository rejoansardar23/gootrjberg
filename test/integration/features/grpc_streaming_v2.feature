@grpc-streaming-v2
Feature: /api/v2/gootrjberg/grpc-streaming

  Scenario: Require bearer authentication and a single valid JSON document
    Given I have a Gotenberg container with the following environment variable(s):
      | GRPC_STREAMING_TENANT_TOKENS         | tenant-alpha=alpha-key,tenant-beta=beta-key |
      | GRPC_STREAMING_WEBHOOK_SECRET        | integration-only-stream-fixture             |
      | GRPC_STREAMING_ALLOW_PRIVATE_TARGETS | true                                        |
    And I have a webhook server
    When I post to v2 "/api/v2/gootrjberg/grpc-streaming" for "tenant-alpha" with token "" and key "submit":
      """
      {
        "schema_version": "2026-01-v2",
        "stream_topic": "batch",
        "target_url": "{helper}/v2-callback",
        "payload": { "item": 1 }
      }
      """
    Then the response status code should be 401
    When I post to v2 "/api/v2/gootrjberg/grpc-streaming" for "tenant-alpha" with token "alpha-key" and key "submit":
      """
      {"schema_version":"2026-01-v2","stream_topic":"batch","target_url":"{helper}/v2-callback","payload":{"item":1}} {}
      """
    Then the response status code should be 400
    When I post to v2 "/api/v2/gootrjberg/grpc-streaming" for "tenant-alpha" with token "alpha-key" and key "submit":
      """
      {
        "schema_version": "invalid",
        "stream_topic": "batch",
        "target_url": "{helper}/v2-callback",
        "payload": { "item": 1 }
      }
      """
    Then the response status code should be 400

  Scenario: Return the signed audit head and deduplicate delivery on replay
    Given I have a Gotenberg container with the following environment variable(s):
      | GRPC_STREAMING_TENANT_TOKENS         | tenant-alpha=alpha-key,tenant-beta=beta-key |
      | GRPC_STREAMING_WEBHOOK_SECRET        | integration-only-stream-fixture             |
      | GRPC_STREAMING_ALLOW_PRIVATE_TARGETS | true                                        |
    And I have a webhook server
    When I post to v2 "/api/v2/gootrjberg/grpc-streaming" for "tenant-alpha" with token "alpha-key" and key "submit":
      """
      {
        "schema_version": "2026-01-v2",
        "stream_topic": "batch",
        "target_url": "{helper}/v2-callback",
        "payload": { "item": 1 }
      }
      """
    Then the response status code should be 200
    And the gRPC record and audit header verify
    When I replay the v2 submission
    Then the response status code should be 200
    And the response header "X-Idempotency-Replayed" should be "true"
    And the v2 job matches the original submission
    When I post to v2 "/api/v2/gootrjberg/grpc-streaming" for "tenant-alpha" with token "alpha-key" and key "submit":
      """
      {
        "schema_version": "2026-01-v2",
        "stream_topic": "batch",
        "target_url": "{helper}/v2-callback",
        "payload": { "item": 2 }
      }
      """
    Then the response status code should be 409
    And the response body should match JSON:
      """
      { "code": "OWN01_IDEMPOTENCY_CONFLICT" }
      """

  Scenario: Schedule a signed CloudEvent and resume the SSE stream
    Given I have a Gotenberg container with the following environment variable(s):
      | GRPC_STREAMING_TENANT_TOKENS         | tenant-alpha=alpha-key,tenant-beta=beta-key |
      | GRPC_STREAMING_WEBHOOK_SECRET        | integration-only-stream-fixture             |
      | GRPC_STREAMING_ALLOW_PRIVATE_TARGETS | true                                        |
    And I have a webhook server
    When I post to v2 "/api/v2/gootrjberg/grpc-streaming" for "tenant-alpha" with token "alpha-key" and key "submit":
      """
      {
        "schema_version": "2026-01-v2",
        "stream_topic": "batch",
        "target_url": "{helper}/v2-callback",
        "payload": { "item": 1 },
        "delay_ms": 100
      }
      """
    Then the response status code should be 202
    And the scheduled CloudEvent and delivery key verify
    When I fetch v2 "/api/v2/gootrjberg/grpc-streaming/{id}/events" for "tenant-alpha" with token "alpha-key"
    Then the response status code should be 200
    And the v2 events have type "com.signet.r01.grpc_streaming.v1" and resume after the first event

  Scenario: Isolate failing targets and emit deterministic offline gRPC frames
    Given I have a Gotenberg container with the following environment variable(s):
      | GRPC_STREAMING_TENANT_TOKENS         | tenant-alpha=alpha-key,tenant-beta=beta-key |
      | GRPC_STREAMING_WEBHOOK_SECRET        | integration-only-stream-fixture             |
      | GRPC_STREAMING_ALLOW_PRIVATE_TARGETS | true                                        |
    And I have a webhook server
    When I post to v2 "/api/v2/gootrjberg/grpc-streaming" for "tenant-alpha" with token "alpha-key" and key "fail-1":
      """
      {
        "schema_version": "2026-01-v2",
        "stream_topic": "batch",
        "target_url": "http://127.0.0.1:1/down",
        "payload": { "item": 1 }
      }
      """
    Then the response status code should be 200
    And the response header "X-Fallback-Used" should be "true"
    When I post to v2 "/api/v2/gootrjberg/grpc-streaming" for "tenant-alpha" with token "alpha-key" and key "fail-2":
      """
      {
        "schema_version": "2026-01-v2",
        "stream_topic": "batch",
        "target_url": "http://127.0.0.1:1/down",
        "payload": { "item": 1 }
      }
      """
    Then the response status code should be 200
    And the response header "X-Fallback-Used" should be "true"
    When I post to v2 "/api/v2/gootrjberg/grpc-streaming/stream" for "tenant-alpha" with token "alpha-key" and key "frame":
      """
      {
        "schema_version": "2026-01-v2",
        "stream_topic": "batch",
        "target_url": "http://127.0.0.1:1/down",
        "payload": { "item": 1 }
      }
      """
    Then the response status code should be 200
    And the response header "X-Fallback-Used" should be "true"
    And the v2 response arrived within 500 milliseconds
    And replaying the gRPC frame returns an identical fallback
    When I post to v2 "/api/v2/gootrjberg/grpc-streaming" for "tenant-alpha" with token "alpha-key" and key "ok":
      """
      {
        "schema_version": "2026-01-v2",
        "stream_topic": "batch",
        "target_url": "{helper}/v2-callback",
        "payload": { "item": 1 }
      }
      """
    Then the response status code should be 200
    And the response header "X-Fallback-Used" should be "false"
    And the response body should match JSON:
      """
      { "record": { "status": "delivered" } }
      """

  Scenario: Deny cross-tenant job reads, event streams, replay and cancellation
    Given I have a Gotenberg container with the following environment variable(s):
      | GRPC_STREAMING_TENANT_TOKENS         | tenant-alpha=alpha-key,tenant-beta=beta-key |
      | GRPC_STREAMING_WEBHOOK_SECRET        | integration-only-stream-fixture             |
      | GRPC_STREAMING_ALLOW_PRIVATE_TARGETS | true                                        |
    And I have a webhook server
    When I post to v2 "/api/v2/gootrjberg/grpc-streaming" for "tenant-alpha" with token "alpha-key" and key "submit":
      """
      {
        "schema_version": "2026-01-v2",
        "stream_topic": "batch",
        "target_url": "{helper}/v2-callback",
        "payload": { "item": 1 }
      }
      """
    Then the response status code should be 200
    When I fetch v2 "/api/v2/gootrjberg/grpc-streaming/{id}" for "tenant-beta" with token "beta-key"
    Then the response status code should be 403
    When I fetch v2 "/api/v2/gootrjberg/grpc-streaming/{id}/events" for "tenant-beta" with token "beta-key"
    Then the response status code should be 403
    And a second tenant cannot cancel or replay the gRPC job

  Scenario: Block private webhook and health probe targets
    Given I have a Gotenberg container with the following environment variable(s):
      | GRPC_STREAMING_TENANT_TOKENS         | tenant-alpha=alpha-key,tenant-beta=beta-key |
      | GRPC_STREAMING_WEBHOOK_SECRET        | integration-only-stream-fixture             |
      | GRPC_STREAMING_ALLOW_PRIVATE_TARGETS | false                                       |
    When I post to v2 "/api/v2/gootrjberg/grpc-streaming" for "tenant-alpha" with token "alpha-key" and key "submit":
      """
      {
        "schema_version": "2026-01-v2",
        "stream_topic": "batch",
        "target_url": "http://127.0.0.1:1/v2-callback",
        "payload": { "item": 1 }
      }
      """
    Then the response status code should be 400
    And the response body should match JSON:
      """
      { "code": "OWN01_SSRF_BLOCKED" }
      """
    When I post to v2 "/api/v2/gootrjberg/grpc-streaming" for "tenant-alpha" with token "alpha-key" and key "submit":
      """
      {
        "schema_version": "2026-01-v2",
        "stream_topic": "batch",
        "target_url": "https://hooks.example.com/v2-callback",
        "payload": { "item": 1 },
        "healthz_url": "http://127.0.0.1:1/healthz"
      }
      """
    Then the response status code should be 400
    And the response body should match JSON:
      """
      { "code": "OWN01_SSRF_BLOCKED" }
      """

  Scenario: Inspect the tenant dead-letter queue and accept a replay
    Given I have a Gotenberg container with the following environment variable(s):
      | GRPC_STREAMING_TENANT_TOKENS         | tenant-alpha=alpha-key,tenant-beta=beta-key |
      | GRPC_STREAMING_WEBHOOK_SECRET        | integration-only-stream-fixture             |
      | GRPC_STREAMING_ALLOW_PRIVATE_TARGETS | true                                        |
    And I have a webhook server
    When I post to v2 "/api/v2/gootrjberg/grpc-streaming" for "tenant-alpha" with token "alpha-key" and key "submit":
      """
      {
        "schema_version": "2026-01-v2",
        "stream_topic": "batch",
        "target_url": "{helper}/absent-callback",
        "payload": { "item": 1 },
        "async": true
      }
      """
    Then the response status code should be 202
    When I fetch v2 "/api/v2/gootrjberg/grpc-streaming/{id}/events" for "tenant-alpha" with token "alpha-key"
    Then the response status code should be 200
    And only the owner can list and replay the dead-lettered job
