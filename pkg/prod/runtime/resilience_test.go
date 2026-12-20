package runtime

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

func TestEncryptDecryptAES256GCM(t *testing.T) {
	secret := []byte("prod-master-secret-key")
	plaintext := []byte("tenant-a-confidential-token-12345")

	encoded, err := EncryptAES256GCM(secret, plaintext)
	if err != nil {
		t.Fatalf("EncryptAES256GCM failed: %v", err)
	}
	if encoded == "" || encoded == string(plaintext) {
		t.Fatalf("expected non-empty encrypted output distinct from plaintext")
	}

	decrypted, err := DecryptAES256GCM(secret, encoded)
	if err != nil {
		t.Fatalf("DecryptAES256GCM failed: %v", err)
	}
	if !bytes.Equal(decrypted, plaintext) {
		t.Fatalf("round-trip mismatch: got %q, want %q", decrypted, plaintext)
	}

	if _, err := DecryptAES256GCM([]byte("wrong-secret-key"), encoded); err == nil {
		t.Fatalf("expected DecryptAES256GCM to fail with wrong secret")
	}

	if _, err := DecryptAES256GCM(secret, "not-valid-base64!!!"); err == nil {
		t.Fatalf("expected DecryptAES256GCM to fail with invalid base64")
	}
}

func TestSignHMACSHA256AndComputeRequestHash(t *testing.T) {
	secret := []byte("webhook-signing-secret")
	payload := []byte(`{"event":"invoice.paid","amount":4200}`)

	sig1 := SignHMACSHA256(secret, payload)
	sig2 := SignHMACSHA256(secret, payload)
	if sig1 != sig2 {
		t.Fatalf("SignHMACSHA256 not deterministic: %q != %q", sig1, sig2)
	}
	if len(sig1) != 64 {
		t.Fatalf("expected 64-char hex HMAC-SHA256 signature, got len %d", len(sig1))
	}
	if sigDiff := SignHMACSHA256(secret, []byte(`{"event":"invoice.paid","amount":4201}`)); sigDiff == sig1 {
		t.Fatalf("expected different signature for modified payload")
	}
	if sigOtherSecret := SignHMACSHA256([]byte("other-secret"), payload); sigOtherSecret == sig1 {
		t.Fatalf("expected different signature for different secret")
	}

	hash1 := ComputeRequestHash(payload)
	hash2 := ComputeRequestHash(payload)
	if hash1 != hash2 {
		t.Fatalf("ComputeRequestHash not deterministic: %q != %q", hash1, hash2)
	}
	if len(hash1) != 64 {
		t.Fatalf("expected 64-char hex SHA-256 digest, got len %d", len(hash1))
	}
	if hashDiff := ComputeRequestHash([]byte(`{"event":"invoice.voided"}`)); hashDiff == hash1 {
		t.Fatalf("expected different hash for different payload")
	}
}

func TestDecodeStrictJSON(t *testing.T) {
	type strictPayload struct {
		Name  string `json:"name"`
		Count int    `json:"count"`
	}

	var valid strictPayload
	raw, err := DecodeStrictJSON(strings.NewReader(`{"name":"alpha","count":3}`), 1024, &valid)
	if err != nil {
		t.Fatalf("DecodeStrictJSON rejected valid payload: %v", err)
	}
	if valid.Name != "alpha" || valid.Count != 3 || string(raw) != `{"name":"alpha","count":3}` {
		t.Fatalf("unexpected decoded result: %+v raw=%q", valid, string(raw))
	}

	cases := []struct {
		name     string
		body     string
		maxBytes int64
	}{
		{
			name:     "unknown field",
			body:     `{"name":"alpha","count":3,"unknown":true}`,
			maxBytes: 1024,
		},
		{
			name:     "empty body",
			body:     "",
			maxBytes: 1024,
		},
		{
			name:     "whitespace-only body",
			body:     "   \n\t  ",
			maxBytes: 1024,
		},
		{
			name:     "oversized body",
			body:     `{"name":"abcdefghijklmnopqrstuvwxyz","count":1}`,
			maxBytes: 16,
		},
		{
			name:     "trailing json object",
			body:     `{"name":"alpha","count":1}{"name":"beta","count":2}`,
			maxBytes: 1024,
		},
		{
			name:     "trailing garbage token",
			body:     `{"name":"alpha","count":1} garbage`,
			maxBytes: 1024,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var dst strictPayload
			if _, err := DecodeStrictJSON(strings.NewReader(tc.body), tc.maxBytes, &dst); err == nil {
				t.Fatalf("expected DecodeStrictJSON to reject %s", tc.name)
			}
		})
	}
}

func TestValidateDAG(t *testing.T) {
	acyclic := map[string][]string{
		"d": {"b", "c"},
		"b": {"a"},
		"c": {"a"},
		"a": {},
	}
	want := []string{"a", "b", "c", "d"}

	for i := 0; i < 5; i++ {
		order, err := ValidateDAG(acyclic)
		if err != nil {
			t.Fatalf("ValidateDAG rejected acyclic graph on run %d: %v", i, err)
		}
		if !reflect.DeepEqual(order, want) {
			t.Fatalf("ValidateDAG order mismatch on run %d: got %v, want %v", i, order, want)
		}
	}

	cyclic := map[string][]string{
		"a": {"b"},
		"b": {"a"},
	}
	if _, err := ValidateDAG(cyclic); err == nil {
		t.Fatalf("expected ValidateDAG to reject cyclic graph a -> b -> a")
	}
}

func TestTenantResilienceIsolationAndRateLimit(t *testing.T) {
	res := NewTenantResilience(0.01, 2)

	for i := 1; i <= 4; i++ {
		if tripped := res.RecordFailure("tenant-a"); tripped {
			t.Fatalf("circuit tripped prematurely on failure %d", i)
		}
		if res.IsCircuitOpen("tenant-a") || res.IsDegraded("tenant-a") {
			t.Fatalf("tenant-a should not be open or degraded after %d failures", i)
		}
	}

	if tripped := res.RecordFailure("tenant-a"); !tripped {
		t.Fatalf("expected 5th failure to trip tenant-a circuit breaker")
	}
	if !res.IsCircuitOpen("tenant-a") {
		t.Fatalf("expected IsCircuitOpen(tenant-a) == true")
	}
	if !res.IsDegraded("tenant-a") {
		t.Fatalf("expected IsDegraded(tenant-a) == true")
	}

	if res.IsCircuitOpen("tenant-b") {
		t.Fatalf("expected IsCircuitOpen(tenant-b) == false")
	}
	if res.IsDegraded("tenant-b") {
		t.Fatalf("expected IsDegraded(tenant-b) == false")
	}

	res.RecordSuccess("tenant-a")
	if res.IsCircuitOpen("tenant-a") || res.IsDegraded("tenant-a") {
		t.Fatalf("expected RecordSuccess to clear tenant-a circuit and degraded state")
	}

	if !res.AllowRate("tenant-a") {
		t.Fatalf("expected 1st token for tenant-a to be allowed")
	}
	if !res.AllowRate("tenant-a") {
		t.Fatalf("expected 2nd token for tenant-a to be allowed")
	}
	if res.AllowRate("tenant-a") {
		t.Fatalf("expected 3rd token for tenant-a to be rejected (429) once burst is exhausted")
	}
	if !res.AllowRate("tenant-b") {
		t.Fatalf("expected tenant-b rate limiter to remain unaffected by tenant-a exhaustion")
	}
}

func TestEventRingAndWriteSSEReplayAndIsolation(t *testing.T) {
	ring := NewEventRing()

	ev1 := NewCloudEvent("ev-1", "/api/v1/runs", "run.started", "run-1", "tenant-a", map[string]any{"step": 1})
	ev2 := NewCloudEvent("ev-2", "/api/v1/runs", "run.progress", "run-1", "tenant-a", map[string]any{"step": 2})
	ev3 := NewCloudEvent("ev-3", "/api/v1/runs", "run.completed", "run-1", "tenant-a", map[string]any{"step": 3})
	evB := NewCloudEvent("ev-b1", "/api/v1/runs", "run.started", "run-9", "tenant-b", map[string]any{"step": 1})

	ring.Publish("tenant-a", "stream-1", ev1)
	ring.Publish("tenant-a", "stream-1", ev2)
	ring.Publish("tenant-a", "stream-1", ev3)
	ring.Publish("tenant-b", "stream-1", evB)

	allA := ring.List("tenant-a", "stream-1", "")
	if len(allA) != 3 {
		t.Fatalf("expected 3 events for tenant-a, got %d", len(allA))
	}

	replayed := ring.List("tenant-a", "stream-1", "ev-1")
	if len(replayed) != 2 || replayed[0].ID != "ev-2" || replayed[1].ID != "ev-3" {
		t.Fatalf("expected replay [ev-2, ev-3] after Last-Event-ID=ev-1, got %+v", replayed)
	}

	if none := ring.List("tenant-a", "stream-1", "ev-3"); len(none) != 0 {
		t.Fatalf("expected 0 events after latest event ev-3, got %d", len(none))
	}

	listB := ring.List("tenant-b", "stream-1", "")
	if len(listB) != 1 || listB[0].ID != "ev-b1" || listB[0].TenantID != "tenant-b" {
		t.Fatalf("expected strict tenant-b isolation with only ev-b1, got %+v", listB)
	}

	if emptyC := ring.List("tenant-c", "stream-1", ""); len(emptyC) != 0 {
		t.Fatalf("expected 0 events for unknown tenant-c, got %d", len(emptyC))
	}

	rec := httptest.NewRecorder()
	WriteSSE(rec, replayed)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected HTTP 200 from WriteSSE, got %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("expected Content-Type text/event-stream, got %q", ct)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("expected Cache-Control no-store, got %q", cc)
	}

	body := rec.Body.String()
	if strings.Contains(body, "id: ev-1\n") || strings.Contains(body, "ev-b1") {
		t.Fatalf("SSE replay body leaked prior or cross-tenant events: %s", body)
	}
	if !strings.Contains(body, "id: ev-2\nevent: run.progress\n") || !strings.Contains(body, "id: ev-3\nevent: run.completed\n") {
		t.Fatalf("SSE replay body missing expected frames: %s", body)
	}

	var decodedCount int
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(line, "data: ") {
			var ce CloudEvent
			if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ce); err != nil {
				t.Fatalf("failed to decode SSE CloudEvent frame: %v", err)
			}
			if ce.SpecVersion != "1.0" || ce.TenantID != "tenant-a" {
				t.Fatalf("unexpected CloudEvent envelope in SSE frame: %+v", ce)
			}
			decodedCount++
		}
	}
	if decodedCount != 2 {
		t.Fatalf("expected 2 CloudEvent data frames in SSE output, got %d", decodedCount)
	}
}
