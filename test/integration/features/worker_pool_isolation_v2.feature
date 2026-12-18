@worker-pool-isolation-v2
Feature: /api/v2/gootrjberg/worker-pool-isolation

  Scenario: Reject unauthenticated requests
    Given I have a Gotenberg container with the following environment variable(s):
      | WORKER_POOL_ISOLATION_TENANT_TOKENS | tenant-alpha=alpha-key,tenant-beta=beta-key |
    When I post to v2 "/api/v2/gootrjberg/worker-pool-isolation" for "tenant-alpha" with token "" and key "submit":
      """
      { "schema_version": "2026-01-v2", "query_text": "invoice", "limit": 2 }
      """
    Then the response status code should be 401
    And the response body should match JSON:
      """
      { "code": "OWN01_UNAUTHORIZED" }
      """

  Scenario: Rank both sources and verify the cursor and audit chain
    Given I have a Gotenberg container with the following environment variable(s):
      | WORKER_POOL_ISOLATION_TENANT_TOKENS | tenant-alpha=alpha-key,tenant-beta=beta-key |
    And I index worker documents in two tenants
    When I post to v2 "/api/v2/gootrjberg/worker-pool-isolation" for "tenant-alpha" with token "alpha-key" and key "submit":
      """
      { "schema_version": "2026-01-v2", "query_text": "invoice", "limit": 2 }
      """
    Then the response status code should be 200
    And the worker page contains two ranked sources and a valid audit chain
    And only the owning tenant can use the next worker cursor

  Scenario: Replay the same submission and reject changed content
    Given I have a Gotenberg container with the following environment variable(s):
      | WORKER_POOL_ISOLATION_TENANT_TOKENS | tenant-alpha=alpha-key,tenant-beta=beta-key |
    And I index worker documents in two tenants
    When I post to v2 "/api/v2/gootrjberg/worker-pool-isolation" for "tenant-alpha" with token "alpha-key" and key "submit":
      """
      { "schema_version": "2026-01-v2", "query_text": "invoice", "limit": 2 }
      """
    Then the response status code should be 200
    When I replay the v2 submission
    Then the response status code should be 200
    And the response header "X-Idempotency-Replayed" should be "true"
    And the v2 job matches the original submission
    When I post to v2 "/api/v2/gootrjberg/worker-pool-isolation" for "tenant-alpha" with token "alpha-key" and key "submit":
      """
      { "schema_version": "2026-01-v2", "query_text": "draft", "limit": 2 }
      """
    Then the response status code should be 409
    And the response body should match JSON:
      """
      { "code": "OWN01_IDEMPOTENCY_CONFLICT" }
      """

  Scenario: Deny cross-tenant job and event reads
    Given I have a Gotenberg container with the following environment variable(s):
      | WORKER_POOL_ISOLATION_TENANT_TOKENS | tenant-alpha=alpha-key,tenant-beta=beta-key |
    And I index worker documents in two tenants
    When I post to v2 "/api/v2/gootrjberg/worker-pool-isolation" for "tenant-alpha" with token "alpha-key" and key "submit":
      """
      { "schema_version": "2026-01-v2", "query_text": "invoice", "limit": 2 }
      """
    Then the response status code should be 200
    When I fetch v2 "/api/v2/gootrjberg/worker-pool-isolation/{id}" for "tenant-beta" with token "beta-key"
    Then the response status code should be 403
    And the response body should match JSON:
      """
      { "code": "OWN01_FORBIDDEN" }
      """
    When I fetch v2 "/api/v2/gootrjberg/worker-pool-isolation/{id}/events" for "tenant-beta" with token "beta-key"
    Then the response status code should be 403
    And the response body should match JSON:
      """
      { "code": "OWN01_FORBIDDEN" }
      """

  Scenario: Read federated GraphQL and framed HTTP batches
    Given I have a Gotenberg container with the following environment variable(s):
      | WORKER_POOL_ISOLATION_TENANT_TOKENS | tenant-alpha=alpha-key,tenant-beta=beta-key |
    And I index worker documents in two tenants
    When I post to v2 "/api/v2/gootrjberg/worker-pool-isolation/graphql" for "tenant-alpha" with token "alpha-key" and key "submit":
      """
      { "query": "query { workerPoolQuery { totalMatched } }", "variables": { "limit": 2 } }
      """
    Then the response status code should be 200
    And the response body should match JSON:
      """
      { "data": { "workerPoolQuery": { "totalMatched": 3 } } }
      """
    When I post to v2 "/api/v2/gootrjberg/worker-pool-isolation/stream" for "tenant-alpha" with token "alpha-key" and key "submit":
      """
      { "schema_version": "2026-01-v2", "query_text": "invoice", "limit": 2 }
      """
    Then the response status code should be 200
    And the response header "Content-Type" should contain "application/vnd.apache.arrow.stream+x-gootrjberg-batch"
    And the worker binary stream contains two authorized hits and an end marker

  Scenario: Resume async CloudEvents after the first event
    Given I have a Gotenberg container with the following environment variable(s):
      | WORKER_POOL_ISOLATION_TENANT_TOKENS | tenant-alpha=alpha-key,tenant-beta=beta-key |
    And I index worker documents in two tenants
    When I post to v2 "/api/v2/gootrjberg/worker-pool-isolation" for "tenant-alpha" with token "alpha-key" and key "submit":
      """
      { "schema_version": "2026-01-v2", "query_text": "invoice", "limit": 2, "async": true }
      """
    Then the response status code should be 202
    When I fetch v2 "/api/v2/gootrjberg/worker-pool-isolation/{id}/events" for "tenant-alpha" with token "alpha-key"
    Then the response status code should be 200
    And the v2 events have type "com.signet.r01.worker_pool_isolation.v1" and resume after the first event

  Scenario: Enforce the configured budget and clean up spill files
    Given I have a Gotenberg container with the following environment variable(s):
      | WORKER_POOL_ISOLATION_TENANT_TOKENS          | tenant-alpha=alpha-key,tenant-beta=beta-key |
      | WORKER_POOL_ISOLATION_MAX_QUERY_MEMORY_BYTES | 512                                         |
    And I index worker documents in two tenants
    When I post to v2 "/api/v2/gootrjberg/worker-pool-isolation" for "tenant-alpha" with token "alpha-key" and key "submit":
      """
      { "schema_version": "2026-01-v2", "query_text": "invoice", "limit": 2, "memory_budget_bytes": 1048576 }
      """
    Then the response status code should be 200
    And the response header "X-Spill-To-Disk-Used" should be "true"
    And the worker page contains two ranked sources and a valid audit chain
    And the response body should match JSON:
      """
      { "record": { "result": { "plan": { "spill_threshold_bytes": 512 }, "spill": { "spilled_to_disk": true } } } }
      """
