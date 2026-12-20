package grpc

import (
	"bytes"
	"context"
	"crypto"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/labstack/echo/v5"
	"go.opentelemetry.io/otel/metric/noop"
	gogrpc "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/gotenberg"
)

func TestMain(m *testing.M) {
	shutdown, err := gotenberg.StartTelemetry(gotenberg.TelemetryConfig{
		ServiceName:     "gootrjberg-grpc-test",
		ServiceVersion:  "test",
		LogLevel:        gotenberg.ErrorLoggingLevel,
		LogStdFormat:    gotenberg.TextLoggingFormat,
		LogStdLevelCase: gotenberg.LowerLevelCase,
	})
	if err != nil {
		panic(err)
	}
	code := m.Run()
	_ = shutdown(context.Background())
	os.Exit(code)
}

func TestSchemaValidationAndSSRF(t *testing.T) {
	t.Parallel()

	t.Run("HasPathTraversal", func(t *testing.T) {
		t.Parallel()

		if HasPathTraversal("") {
			t.Fatal("empty string should not be flagged as path traversal")
		}
		if HasPathTraversal("safe/path/file.json") {
			t.Fatal("normal relative path should not be flagged")
		}
		for _, bad := range []string{
			"../secret",
			"a/../../b",
			"foo\\bar",
			"foo%2e%2ebar",
			"foo%2Fbar",
			"foo%5cbar",
			"bad\x00byte",
		} {
			if !HasPathTraversal(bad) {
				t.Errorf("expected HasPathTraversal(%q) = true", bad)
			}
		}
	})

	t.Run("ValidateSafeIdentifier", func(t *testing.T) {
		t.Parallel()

		for _, good := range []string{"job_123", "topic.v1-alpha:01", "A_B-C.1:2"} {
			if err := ValidateSafeIdentifier(good); err != nil {
				t.Errorf("ValidateSafeIdentifier(%q) unexpected error: %v", good, err)
			}
		}

		if err := ValidateSafeIdentifier(""); !errors.Is(err, ErrValidation) {
			t.Errorf("expected ErrValidation for empty id, got %v", err)
		}
		if err := ValidateSafeIdentifier(strings.Repeat("a", maxIdentifierLen+1)); !errors.Is(err, ErrValidation) {
			t.Errorf("expected ErrValidation for oversize id, got %v", err)
		}
		if err := ValidateSafeIdentifier("../escape"); !errors.Is(err, ErrPathTraversal) {
			t.Errorf("expected ErrPathTraversal, got %v", err)
		}
		if err := ValidateSafeIdentifier("bad id/slash"); !errors.Is(err, ErrValidation) {
			t.Errorf("expected ErrValidation for invalid rune, got %v", err)
		}
	})

	t.Run("ValidateTenantID", func(t *testing.T) {
		t.Parallel()

		for _, good := range []string{"tenant-a", "acme_corp.01", "T123"} {
			if err := ValidateTenantID(good); err != nil {
				t.Errorf("ValidateTenantID(%q) unexpected error: %v", good, err)
			}
		}
		if err := ValidateTenantID(""); !errors.Is(err, ErrValidation) {
			t.Errorf("expected ErrValidation for empty tenant, got %v", err)
		}
		if err := ValidateTenantID(strings.Repeat("t", maxTenantIDLen+1)); !errors.Is(err, ErrValidation) {
			t.Errorf("expected ErrValidation for oversize tenant, got %v", err)
		}
		if err := ValidateTenantID("../tenant"); !errors.Is(err, ErrPathTraversal) {
			t.Errorf("expected ErrPathTraversal, got %v", err)
		}
		if err := ValidateTenantID("tenant:colon"); !errors.Is(err, ErrValidation) {
			t.Errorf("expected ErrValidation for colon in tenant ID, got %v", err)
		}
	})

	t.Run("ValidateWebhookTargetURL_SSRFProtection", func(t *testing.T) {
		t.Parallel()

		blockedURLs := []string{
			"http://127.0.0.1:8080/hook",
			"http://localhost/hook",
			"http://api.localhost/hook",
			"http://[::1]/hook",
			"http://10.0.0.1/hook",
			"http://172.16.0.1/hook",
			"http://192.168.1.1/hook",
			"http://169.254.169.254/latest/meta-data",
			"http://user:pass@example.com/hook",
			"file:///etc/passwd",
			"http://service.internal/hook",
			"http://printer.local/hook",
			"http://metadata/computeMetadata/v1/",
			"http://100.64.0.1/hook",
			"http://0.0.0.0/hook",
			"http://224.0.0.1/hook",
			"http://[fc00::1]/hook",
			"http://[fe80::1]/hook",
		}
		for _, raw := range blockedURLs {
			if _, err := ValidateWebhookTargetURL(raw, false); !errors.Is(err, ErrSSRFBlocked) {
				t.Errorf("ValidateWebhookTargetURL(%q, false) expected ErrSSRFBlocked, got %v", raw, err)
			}
		}

		for _, invalid := range []string{"", "   ", "https://", "://bad-url"} {
			if _, err := ValidateWebhookTargetURL(invalid, false); !errors.Is(err, ErrValidation) {
				t.Errorf("ValidateWebhookTargetURL(%q, false) expected ErrValidation, got %v", invalid, err)
			}
		}

		for _, allowed := range []string{
			"https://hooks.example.com/v1/events",
			"http://93.184.216.34/webhook",
		} {
			if parsed, err := ValidateWebhookTargetURL(allowed, false); err != nil || parsed == nil {
				t.Errorf("ValidateWebhookTargetURL(%q, false) unexpected error: %v", allowed, err)
			}
		}

		if parsed, err := ValidateWebhookTargetURL("http://127.0.0.1:8080/hook", true); err != nil || parsed == nil {
			t.Errorf("expected 127.0.0.1 allowed when allowPrivate=true, got %v", err)
		}
		if _, err := ValidateWebhookTargetURL("file:///etc/passwd", true); !errors.Is(err, ErrSSRFBlocked) {
			t.Errorf("expected file:// still blocked when allowPrivate=true, got %v", err)
		}
		if _, err := ValidateWebhookTargetURL("http://user:pass@127.0.0.1:8080/hook", true); !errors.Is(err, ErrSSRFBlocked) {
			t.Errorf("expected userinfo still blocked when allowPrivate=true, got %v", err)
		}
	})

	t.Run("NormalizeAndValidate", func(t *testing.T) {
		t.Parallel()

		var nilReq *SubmitStreamRequest
		if _, err := nilReq.NormalizeAndValidate("tenant-a", false); !errors.Is(err, ErrValidation) {
			t.Fatalf("expected ErrValidation on nil request, got %v", err)
		}

		chunkBytes := []byte("hello-chunk")
		chunkB64 := base64.StdEncoding.EncodeToString(chunkBytes)
		chunkSum := sha256.Sum256(chunkBytes)
		chunkHex := hex.EncodeToString(chunkSum[:])

		future := time.Now().UTC().Add(5 * time.Minute).Format(time.RFC3339Nano)
		validReq := &SubmitStreamRequest{
			StreamTopic: "orders.created",
			TargetURL:   "https://hooks.example.com/events",
			HealthzURL:  "https://hooks.example.com/healthz",
			ScheduleAt:  future,
			Payload:     json.RawMessage(`{"order_id":42}`),
			Chunks: []StreamChunk{
				{Sequence: 0, PayloadBase64: chunkB64, Final: true},
			},
		}
		sched, err := validReq.NormalizeAndValidate("tenant-a", false)
		if err != nil {
			t.Fatalf("valid request failed: %v", err)
		}
		if validReq.SchemaVersion != SchemaVersionV2 {
			t.Errorf("expected schema version %q, got %q", SchemaVersionV2, validReq.SchemaVersion)
		}
		if validReq.TenantID != "tenant-a" {
			t.Errorf("expected tenant-a, got %q", validReq.TenantID)
		}
		if sched == nil {
			t.Fatal("expected non-nil scheduled time")
		}
		if validReq.Chunks[0].ChecksumSHA256 != chunkHex {
			t.Errorf("expected auto-computed chunk checksum %q, got %q", chunkHex, validReq.Chunks[0].ChecksumSHA256)
		}

		delayReq := &SubmitStreamRequest{
			StreamTopic: "orders.delayed",
			TargetURL:   "https://hooks.example.com/events",
			DelayMs:     250,
		}
		delaySched, err := delayReq.NormalizeAndValidate("tenant-a", false)
		if err != nil || delaySched == nil {
			t.Fatalf("expected delay_ms to produce schedule time, err=%v", err)
		}

		cases := []struct {
			name    string
			req     SubmitStreamRequest
			wantErr error
		}{
			{
				name: "bad schema version",
				req: SubmitStreamRequest{
					SchemaVersion: "2024-01-v1",
					StreamTopic:   "t",
					TargetURL:     "https://hooks.example.com/e",
				},
				wantErr: ErrValidation,
			},
			{
				name: "tenant mismatch",
				req: SubmitStreamRequest{
					TenantID:    "tenant-b",
					StreamTopic: "t",
					TargetURL:   "https://hooks.example.com/e",
				},
				wantErr: ErrForbidden,
			},
			{
				name: "invalid healthz SSRF",
				req: SubmitStreamRequest{
					StreamTopic: "t",
					TargetURL:   "https://hooks.example.com/e",
					HealthzURL:  "http://127.0.0.1/healthz",
				},
				wantErr: ErrSSRFBlocked,
			},
			{
				name: "negative delay",
				req: SubmitStreamRequest{
					StreamTopic: "t",
					TargetURL:   "https://hooks.example.com/e",
					DelayMs:     -10,
				},
				wantErr: ErrValidation,
			},
			{
				name: "invalid schedule_at",
				req: SubmitStreamRequest{
					StreamTopic: "t",
					TargetURL:   "https://hooks.example.com/e",
					ScheduleAt:  "not-a-timestamp",
				},
				wantErr: ErrValidation,
			},
			{
				name: "oversize payload",
				req: SubmitStreamRequest{
					StreamTopic: "t",
					TargetURL:   "https://hooks.example.com/e",
					Payload:     json.RawMessage(bytes.Repeat([]byte("a"), MaxPayloadBytes+1)),
				},
				wantErr: ErrValidation,
			},
			{
				name: "invalid JSON payload",
				req: SubmitStreamRequest{
					StreamTopic: "t",
					TargetURL:   "https://hooks.example.com/e",
					Payload:     json.RawMessage(`{"broken":`),
				},
				wantErr: ErrValidation,
			},
			{
				name: "negative chunk sequence",
				req: SubmitStreamRequest{
					StreamTopic: "t",
					TargetURL:   "https://hooks.example.com/e",
					Chunks:      []StreamChunk{{Sequence: -1, PayloadBase64: chunkB64}},
				},
				wantErr: ErrValidation,
			},
			{
				name: "invalid base64 chunk",
				req: SubmitStreamRequest{
					StreamTopic: "t",
					TargetURL:   "https://hooks.example.com/e",
					Chunks:      []StreamChunk{{Sequence: 0, PayloadBase64: "%%%not-base64%%%"}},
				},
				wantErr: ErrValidation,
			},
			{
				name: "chunk checksum mismatch",
				req: SubmitStreamRequest{
					StreamTopic: "t",
					TargetURL:   "https://hooks.example.com/e",
					Chunks:      []StreamChunk{{Sequence: 0, PayloadBase64: chunkB64, ChecksumSHA256: "deadbeef"}},
				},
				wantErr: ErrValidation,
			},
		}

		for _, tc := range cases {
			r := tc.req
			if _, err := r.NormalizeAndValidate("tenant-a", false); !errors.Is(err, tc.wantErr) {
				t.Errorf("%s: expected error %v, got %v", tc.name, tc.wantErr, err)
			}
		}
	})
}

func TestDigestSignatureFramingAndAuditChain(t *testing.T) {
	t.Parallel()

	t.Run("CanonicalRequestDigest", func(t *testing.T) {
		t.Parallel()

		if _, _, err := CanonicalRequestDigest(nil); !errors.Is(err, ErrValidation) {
			t.Fatalf("expected ErrValidation on nil request, got %v", err)
		}

		reqA := &SubmitStreamRequest{
			SchemaVersion: SchemaVersionV2,
			TenantID:      "tenant-a",
			StreamTopic:   "events.v1",
			TargetURL:     "https://hooks.example.com/e",
			Payload:       json.RawMessage(`{ "b": 2, "a": 1 }`),
		}
		reqB := &SubmitStreamRequest{
			SchemaVersion: SchemaVersionV2,
			TenantID:      "tenant-a",
			StreamTopic:   "events.v1",
			TargetURL:     "https://hooks.example.com/e",
			Payload:       json.RawMessage(`{"a":1,"b":2}`),
		}
		dA, _, err := CanonicalRequestDigest(reqA)
		if err != nil {
			t.Fatalf("digest A failed: %v", err)
		}
		dB, _, err := CanonicalRequestDigest(reqB)
		if err != nil {
			t.Fatalf("digest B failed: %v", err)
		}
		if dA != dB {
			t.Errorf("canonical digests should match across JSON key order: %s != %s", dA, dB)
		}

		badReq := &SubmitStreamRequest{Payload: json.RawMessage(`{invalid`)}
		if _, _, err := CanonicalRequestDigest(badReq); !errors.Is(err, ErrValidation) {
			t.Errorf("expected ErrValidation for invalid JSON payload, got %v", err)
		}
	})

	t.Run("CloudEventSignatures", func(t *testing.T) {
		t.Parallel()

		payload := []byte(`{"specversion":"1.0","id":"evt-1"}`)
		sig := SignCloudEventPayload("top-secret", payload)
		if !strings.HasPrefix(sig, "sha256=") {
			t.Fatalf("expected sha256= prefix, got %q", sig)
		}
		if !VerifyCloudEventSignature("top-secret", payload, sig) {
			t.Fatal("expected valid signature verification")
		}
		if VerifyCloudEventSignature("wrong-secret", payload, sig) {
			t.Fatal("expected wrong secret to fail verification")
		}
		if VerifyCloudEventSignature("top-secret", []byte(`{"tampered":true}`), sig) {
			t.Fatal("expected tampered payload to fail verification")
		}
		if VerifyCloudEventSignature("", payload, sig) || VerifyCloudEventSignature("top-secret", payload, "") {
			t.Fatal("expected empty secret or signature to fail")
		}
	})

	t.Run("GRPCFrameEncodeDecode", func(t *testing.T) {
		t.Parallel()

		if err := EncodeGRPCFrame(nil, []byte("x")); !errors.Is(err, ErrValidation) {
			t.Errorf("expected ErrValidation on nil writer, got %v", err)
		}
		if _, err := DecodeGRPCFrame(nil, 1024); !errors.Is(err, ErrValidation) {
			t.Errorf("expected ErrValidation on nil reader, got %v", err)
		}

		var buf bytes.Buffer
		msg := []byte(`{"stream_id":"s1","sequence":1}`)
		if err := EncodeGRPCFrame(&buf, msg); err != nil {
			t.Fatalf("encode failed: %v", err)
		}
		if err := EncodeGRPCFrame(&buf, nil); err != nil {
			t.Fatalf("encode empty frame failed: %v", err)
		}

		got, err := DecodeGRPCFrame(&buf, MaxPayloadBytes)
		if err != nil {
			t.Fatalf("decode failed: %v", err)
		}
		if !bytes.Equal(got, msg) {
			t.Errorf("decoded frame mismatch: got %q want %q", got, msg)
		}

		empty, err := DecodeGRPCFrame(&buf, 0)
		if err != nil || len(empty) != 0 {
			t.Fatalf("expected empty frame, got len=%d err=%v", len(empty), err)
		}

		if err := EncodeGRPCFrame(&buf, make([]byte, MaxPayloadBytes+1)); !errors.Is(err, ErrValidation) {
			t.Errorf("expected ErrValidation for oversize encode, got %v", err)
		}

		// Truncated header.
		if _, err := DecodeGRPCFrame(bytes.NewReader([]byte{0x00, 0x00, 0x01}), 1024); err == nil {
			t.Error("expected error on truncated header")
		}
		// Truncated payload.
		trunc := []byte{0x00, 0x00, 0x00, 0x00, 0x0a, 'a', 'b'}
		if _, err := DecodeGRPCFrame(bytes.NewReader(trunc), 1024); err == nil {
			t.Error("expected error on truncated payload")
		}
		// Unsupported compression flag.
		compressed := []byte{0x01, 0x00, 0x00, 0x00, 0x01, 'a'}
		if _, err := DecodeGRPCFrame(bytes.NewReader(compressed), 1024); !errors.Is(err, ErrValidation) {
			t.Errorf("expected ErrValidation on compressed flag, got %v", err)
		}
		// Oversize frame length.
		var bigHdr [5]byte
		binary.BigEndian.PutUint32(bigHdr[1:], 2048)
		if _, err := DecodeGRPCFrame(bytes.NewReader(bigHdr[:]), 512); !errors.Is(err, ErrValidation) {
			t.Errorf("expected ErrValidation on oversize frame length, got %v", err)
		}
	})

	t.Run("TransitionStateAndVerifyAuditChain", func(t *testing.T) {
		t.Parallel()

		if !IsTerminalStatus(JobStatusDelivered) || !IsTerminalStatus(JobStatusCanceled) ||
			!IsTerminalStatus(JobStatusDegradedFallback) || !IsTerminalStatus(JobStatusDeadLettered) {
			t.Error("terminal statuses not recognized")
		}
		if IsTerminalStatus(JobStatusQueued) || IsTerminalStatus(JobStatusScheduled) ||
			IsTerminalStatus(JobStatusDispatching) || IsTerminalStatus("unknown") {
			t.Error("non-terminal status misclassified as terminal")
		}
		if !IsValidTransition(JobStatusDeadLettered, JobStatusQueued) || IsValidTransition(JobStatusDelivered, JobStatusQueued) {
			t.Error("unexpected transition matrix result")
		}

		if err := TransitionState(nil, JobStatusQueued, "nil", time.Now()); !errors.Is(err, ErrValidation) {
			t.Errorf("expected ErrValidation on nil record, got %v", err)
		}
		if err := VerifyAuditChain(nil); !errors.Is(err, ErrValidation) {
			t.Errorf("expected ErrValidation on nil record verify, got %v", err)
		}

		baseTime := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
		rec := &StateRecord{
			ID:            "job_audit_1",
			TenantID:      "tenant-a",
			PayloadSHA256: "abc123",
		}
		if err := TransitionState(rec, JobStatusQueued, "accepted", baseTime); err != nil {
			t.Fatalf("transition to queued failed: %v", err)
		}
		if err := TransitionState(rec, JobStatusDispatching, "started", baseTime.Add(time.Second)); err != nil {
			t.Fatalf("transition to dispatching failed: %v", err)
		}
		if err := TransitionState(rec, JobStatusDelivered, "ok", baseTime.Add(2*time.Second)); err != nil {
			t.Fatalf("transition to delivered failed: %v", err)
		}
		if err := TransitionState(rec, JobStatusQueued, "illegal", baseTime.Add(3*time.Second)); !errors.Is(err, ErrInvalidTransition) {
			t.Errorf("expected ErrInvalidTransition from delivered, got %v", err)
		}
		if err := VerifyAuditChain(rec); err != nil {
			t.Fatalf("valid audit chain failed verification: %v", err)
		}

		tamperCases := []struct {
			name   string
			mutate func(*StateRecord)
		}{
			{"checksum", func(r *StateRecord) { r.Checkpoints[1].Checksum = "0000" }},
			{"seq", func(r *StateRecord) { r.Checkpoints[1].Seq = 99 }},
			{"prev_checksum", func(r *StateRecord) { r.Checkpoints[1].PrevChecksum = "tampered" }},
			{"status", func(r *StateRecord) { r.Checkpoints[2].ToStatus = JobStatusCanceled }},
			{"timestamp", func(r *StateRecord) { r.Checkpoints[0].Timestamp = baseTime.Add(time.Hour) }},
			{"head_checksum", func(r *StateRecord) { r.HeadChecksum = "tampered-head" }},
		}
		for _, tc := range tamperCases {
			cp := cloneStateRecord(rec)
			tc.mutate(cp)
			if err := VerifyAuditChain(cp); !errors.Is(err, ErrAuditTampered) {
				t.Errorf("tamper %s: expected ErrAuditTampered, got %v", tc.name, err)
			}
		}
	})
}

func TestPerTargetCircuitBreakerIsolation(t *testing.T) {
	t.Parallel()

	var probeShouldFail atomic.Bool
	var probeCalls atomic.Int32

	reg := NewTargetBreakerRegistry(
		CircuitBreakerFailureThreshold,
		CircuitBreakerOpenWindow,
		CircuitBreakerProbeWindow,
		func(_ context.Context, _ string) error {
			probeCalls.Add(1)
			if probeShouldFail.Load() {
				return ErrProviderUnavailable
			}
			return nil
		},
	)

	targetA := "https://target-a.example.com/webhook"
	healthzA := "https://target-a.example.com/healthz"
	targetB := "https://target-b.example.com/webhook"
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

	for range CircuitBreakerFailureThreshold {
		reg.RecordFailure(targetA, now)
	}

	if st := reg.State(targetA, now); st != CircuitStateOpen {
		t.Fatalf("expected targetA open after %d failures, got %q", CircuitBreakerFailureThreshold, st)
	}
	if allowed, rem, halfOpen := reg.Allow(targetA, healthzA, now.Add(5*time.Second)); allowed || halfOpen || rem <= 0 {
		t.Fatalf("expected targetA blocked during 30s open window, got allowed=%v rem=%v halfOpen=%v", allowed, rem, halfOpen)
	}

	// Target B MUST remain completely isolated and closed!
	if st := reg.State(targetB, now); st != CircuitStateClosed {
		t.Fatalf("expected targetB closed, got %q", st)
	}
	if allowed, rem, halfOpen := reg.Allow(targetB, "", now.Add(5*time.Second)); !allowed || rem != 0 || halfOpen {
		t.Fatalf("expected targetB immediately allowed, got allowed=%v rem=%v halfOpen=%v", allowed, rem, halfOpen)
	}

	// Advance past 30s open window with failing /healthz probe -> re-opens Target A.
	probeShouldFail.Store(true)
	tAfterOpen := now.Add(CircuitBreakerOpenWindow + time.Second)
	if st := reg.State(targetA, tAfterOpen); st != CircuitStateHalfOpen {
		t.Fatalf("expected targetA half_open after window, got %q", st)
	}
	if allowed, rem, _ := reg.Allow(targetA, healthzA, tAfterOpen); allowed || rem != CircuitBreakerOpenWindow {
		t.Fatalf("expected failed half_open probe to re-open targetA, got allowed=%v rem=%v", allowed, rem)
	}

	// Advance another 30s with healthy /healthz probe -> single half-open probe admitted.
	probeShouldFail.Store(false)
	tRecover := tAfterOpen.Add(CircuitBreakerOpenWindow + time.Second)
	allowed, _, halfOpen := reg.Allow(targetA, healthzA, tRecover)
	if !allowed || !halfOpen {
		t.Fatalf("expected single half_open probe allowed, got allowed=%v halfOpen=%v", allowed, halfOpen)
	}

	// Concurrent second caller is rejected while probe is in flight.
	if allowed2, _, _ := reg.Allow(targetA, healthzA, tRecover.Add(time.Millisecond)); allowed2 {
		t.Fatal("expected concurrent half_open caller to be gated")
	}

	// ReleaseHalfOpen on cancel allows another probe.
	reg.ReleaseHalfOpen(targetA)
	allowed3, _, halfOpen3 := reg.Allow(targetA, healthzA, tRecover.Add(2*time.Millisecond))
	if !allowed3 || !halfOpen3 {
		t.Fatalf("expected probe allowed after ReleaseHalfOpen, got allowed=%v halfOpen=%v", allowed3, halfOpen3)
	}

	// RecordSuccess closes Target A.
	reg.RecordSuccess(targetA)
	if st := reg.State(targetA, tRecover.Add(3*time.Millisecond)); st != CircuitStateClosed {
		t.Fatalf("expected targetA closed after RecordSuccess, got %q", st)
	}

	snaps := reg.Snapshots(tRecover.Add(3 * time.Millisecond))
	if len(snaps) != 2 {
		t.Fatalf("expected 2 target snapshots, got %d", len(snaps))
	}
	if snaps[0].TargetURL > snaps[1].TargetURL {
		t.Errorf("expected sorted snapshots, got %+v", snaps)
	}
	if probeCalls.Load() < 3 {
		t.Errorf("expected at least 3 /healthz probes, got %d", probeCalls.Load())
	}
}

func TestZeroDuplicateSideEffectsAndRestartReplay(t *testing.T) {
	t.Parallel()

	const (
		webhookSecret = "whsec_zero_dup_test_secret"
		tenantToken   = "tok-tenant-alpha"
		tenantID      = "tenant-alpha"
		idemKey       = "idem-concurrent-001"
	)

	var deliveries atomic.Int64
	receiver := NewWebhookReceiver(webhookSecret)
	webhookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := receiver.VerifyAndParse(r); err != nil {
			http.Error(w, err.Error(), http.StatusUnauthorized)
			return
		}
		deliveries.Add(1)
		w.WriteHeader(http.StatusAccepted)
	}))
	defer webhookSrv.Close()

	stateDir := t.TempDir()
	env1 := newTestServerEnv(t, stateDir, AuthModeLocalRBAC, tenantID+"="+tenantToken, webhookSecret, true)
	defer env1.Close()

	client := NewClient(env1.httpSrv.URL, tenantToken, tenantID, env1.httpSrv.Client())
	reqPayload := json.RawMessage(`{"order":"ord-99","authorization":"Bearer super-secret-jwt","api_token":"tok-999","webhook_secret":"raw-secret"}`)
	req := &SubmitStreamRequest{
		StreamTopic: "payments.settled",
		TargetURL:   webhookSrv.URL,
		Payload:     reqPayload,
	}

	const concurrency = 16
	startGate := make(chan struct{})
	var wg sync.WaitGroup
	jobIDs := make([]string, concurrency)
	errs := make([]error, concurrency)

	for i := range concurrency {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-startGate
			resp, _, err := client.Submit(t.Context(), idemKey, req)
			errs[idx] = err
			if resp != nil && resp.Record != nil {
				jobIDs[idx] = resp.Record.ID
			}
		}(i)
	}
	close(startGate)
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("goroutine %d submit failed: %v", i, err)
		}
		if jobIDs[i] == "" || jobIDs[i] != jobIDs[0] {
			t.Fatalf("goroutine %d got mismatched jobID %q vs %q", i, jobIDs[i], jobIDs[0])
		}
	}

	if got := deliveries.Load(); got != 1 {
		t.Fatalf("expected EXACTLY 1 downstream delivery under %d concurrent submits, got %d", concurrency, got)
	}

	// Same Idempotency-Key with DIFFERENT payload -> 409 Conflict.
	conflictReq := &SubmitStreamRequest{
		StreamTopic: "payments.settled",
		TargetURL:   webhookSrv.URL,
		Payload:     json.RawMessage(`{"order":"ord-different"}`),
	}
	_, _, conflictErr := client.Submit(t.Context(), idemKey, conflictReq)
	var apiErr *APIError
	if !errors.As(conflictErr, &apiErr) || apiErr.StatusCode != http.StatusConflict || apiErr.Envelope.Code != CodeIdempotencyConflict {
		t.Fatalf("expected 409 OWN01_IDEMPOTENCY_CONFLICT, got %v", conflictErr)
	}

	// Verify 0o600 permissions and secret redaction on state.json.
	statePath := filepath.Join(stateDir, stateFileName)
	info, err := os.Stat(statePath)
	if err != nil {
		t.Fatalf("stat state.json failed: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("expected state.json mode 0o600, got %o", perm)
	}
	rawDisk, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("read state.json failed: %v", err)
	}
	diskStr := string(rawDisk)
	if !strings.Contains(diskStr, "[REDACTED]") {
		t.Fatalf("expected [REDACTED] in persisted state.json")
	}
	for _, secret := range []string{"super-secret-jwt", "tok-999", "raw-secret"} {
		if strings.Contains(diskStr, secret) {
			t.Errorf("state.json leaked unredacted secret %q", secret)
		}
	}

	// Restart service from same stateDir and replay same Idempotency-Key -> 0 duplicate deliveries!
	env1.Close()

	env2 := newTestServerEnv(t, stateDir, AuthModeLocalRBAC, tenantID+"="+tenantToken, webhookSecret, true)
	defer env2.Close()

	client2 := NewClient(env2.httpSrv.URL, tenantToken, tenantID, env2.httpSrv.Client())
	replayedResp, hdrs, err := client2.Submit(t.Context(), idemKey, req)
	if err != nil {
		t.Fatalf("post-restart replay failed: %v", err)
	}
	if !replayedResp.IdempotencyReplayed || hdrs.Get(HeaderIdempotencyReplayed) != "true" {
		t.Fatalf("expected idempotency replay after restart, resp=%+v hdr=%q", replayedResp, hdrs.Get(HeaderIdempotencyReplayed))
	}
	if replayedResp.Record.ID != jobIDs[0] {
		t.Fatalf("expected same job ID %q after restart, got %q", jobIDs[0], replayedResp.Record.ID)
	}
	if got := deliveries.Load(); got != 1 {
		t.Fatalf("expected STILL 1 downstream delivery after restart replay, got %d", got)
	}
}

func TestHighThroughputSchedulerSLA(t *testing.T) {
	t.Parallel()

	const totalTriggers = 600
	var completed atomic.Int64
	var maxLagMs atomic.Int64
	doneCh := make(chan struct{})

	sched := NewDurableScheduler(SchedulerConfig{
		WorkerCount:   MaxConcurrentDispatchesDefault,
		MaxQueueDepth: 2000,
		OnDispatch: func(_ context.Context, rec *StateRecord) error {
			for {
				prev := maxLagMs.Load()
				if rec.DispatchLagMs <= prev || maxLagMs.CompareAndSwap(prev, rec.DispatchLagMs) {
					break
				}
			}
			if completed.Add(1) == totalTriggers {
				close(doneCh)
			}
			return nil
		},
	})
	sched.Start()
	defer func() {
		_ = sched.Stop(t.Context())
	}()

	start := time.Now().UTC()
	for i := range totalTriggers {
		due := start.Add(time.Duration(i%40) * time.Millisecond)
		rec := &StateRecord{
			ID:           fmt.Sprintf("job_sched_%d", i),
			TenantID:     "tenant-a",
			StreamTopic:  "sla.triggers",
			TargetURL:    "https://hooks.example.com/sla",
			Status:       JobStatusScheduled,
			ScheduledFor: &due,
			Priority:     i % 5,
		}
		if err := sched.Enqueue(rec); err != nil {
			t.Fatalf("enqueue %d failed: %v", i, err)
		}
	}

	select {
	case <-doneCh:
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %d triggers; completed=%d", totalTriggers, completed.Load())
	}

	elapsed := time.Since(start)
	triggersPerMin := float64(totalTriggers) / elapsed.Minutes()
	if maxLag := maxLagMs.Load(); maxLag >= 1500 {
		t.Fatalf("dispatch lag SLA breached: maxLagMs=%d >= 1500ms", maxLag)
	}
	if triggersPerMin < 10000 {
		t.Fatalf("throughput SLA breached: %.0f triggers/min < 10000", triggersPerMin)
	}
	if got := sched.DispatchedCount(); got != totalTriggers {
		t.Errorf("expected DispatchedCount=%d, got %d", totalTriggers, got)
	}

	// Test Cancel on future scheduled item & ErrQueueFull.
	futureDue := time.Now().UTC().Add(10 * time.Minute)
	cancelRec := &StateRecord{ID: "job_cancel_me", ScheduledFor: &futureDue}
	if err := sched.Enqueue(cancelRec); err != nil {
		t.Fatalf("enqueue cancelable job failed: %v", err)
	}
	if sched.PendingCount() != 1 {
		t.Fatalf("expected PendingCount=1, got %d", sched.PendingCount())
	}
	if !sched.Cancel("job_cancel_me") {
		t.Fatal("expected Cancel to return true")
	}
	if sched.Cancel("job_cancel_me") || sched.Cancel("") {
		t.Fatal("expected second/empty Cancel to return false")
	}

	smallSched := NewDurableScheduler(SchedulerConfig{WorkerCount: 1, MaxQueueDepth: 1})
	if err := smallSched.Enqueue(&StateRecord{ID: "j1", ScheduledFor: &futureDue}); err != nil {
		t.Fatalf("enqueue 1 failed: %v", err)
	}
	if err := smallSched.Enqueue(&StateRecord{ID: "j2", ScheduledFor: &futureDue}); !errors.Is(err, ErrQueueFull) {
		t.Fatalf("expected ErrQueueFull, got %v", err)
	}
	_ = smallSched.Stop(t.Context())
	if err := smallSched.Enqueue(&StateRecord{ID: "j3"}); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("expected ErrInvalidTransition after stop, got %v", err)
	}
}

func TestDeterministicSub500msOfflineFallback(t *testing.T) {
	t.Parallel()

	t.Run("ForceFallback_Sub500ms", func(t *testing.T) {
		t.Parallel()

		disp := NewResilientDispatcher(DispatcherConfig{
			Deliver: func(_ context.Context, _ *StateRecord, _ CloudEvent) (int, bool, error) {
				t.Fatal("deliver must not be invoked when ForceFallback is true")
				return 0, false, nil
			},
		})
		rec := newQueuedTestRecord("job_fb_force", "https://target.example.com/hook", true)

		start := time.Now()
		if err := disp.Dispatch(t.Context(), rec); err != nil {
			t.Fatalf("forced fallback dispatch returned error: %v", err)
		}
		elapsed := time.Since(start)
		if elapsed >= OfflineFallbackBudget {
			t.Fatalf("fallback latency %v exceeded %v budget", elapsed, OfflineFallbackBudget)
		}
		assertValidOfflineFallback(t, rec, "forced_fallback")
	})

	t.Run("OpenCircuit_ImmediateSub500msFallback", func(t *testing.T) {
		t.Parallel()

		breakers := NewTargetBreakerRegistry(CircuitBreakerFailureThreshold, CircuitBreakerOpenWindow, CircuitBreakerProbeWindow, nil)
		target := "https://open-target.example.com/hook"
		now := time.Now().UTC()
		for range CircuitBreakerFailureThreshold {
			breakers.RecordFailure(target, now)
		}

		disp := NewResilientDispatcher(DispatcherConfig{
			Breakers: breakers,
			Deliver: func(_ context.Context, _ *StateRecord, _ CloudEvent) (int, bool, error) {
				t.Fatal("deliver must not be invoked when circuit is open")
				return 0, false, nil
			},
		})
		rec := newQueuedTestRecord("job_fb_circuit", target, false)

		start := time.Now()
		if err := disp.Dispatch(t.Context(), rec); err != nil {
			t.Fatalf("open circuit fallback returned error: %v", err)
		}
		if elapsed := time.Since(start); elapsed >= OfflineFallbackBudget {
			t.Fatalf("open circuit fallback latency %v exceeded %v", elapsed, OfflineFallbackBudget)
		}
		assertValidOfflineFallback(t, rec, "circuit_open")
	})

	t.Run("Transient503RetriesExhausted_Sub500msFallback", func(t *testing.T) {
		t.Parallel()

		disp := NewResilientDispatcher(DispatcherConfig{
			MaxRetries:  3,
			BaseBackoff: 5 * time.Millisecond,
			MaxBackoff:  15 * time.Millisecond,
			Deliver: func(_ context.Context, _ *StateRecord, _ CloudEvent) (int, bool, error) {
				return http.StatusServiceUnavailable, true, ErrProviderUnavailable
			},
		})
		rec := newQueuedTestRecord("job_fb_503", "https://failing.example.com/hook", false)

		start := time.Now()
		if err := disp.Dispatch(t.Context(), rec); err != nil {
			t.Fatalf("transient 503 fallback returned error: %v", err)
		}
		if elapsed := time.Since(start); elapsed >= OfflineFallbackBudget {
			t.Fatalf("retry fallback latency %v exceeded %v", elapsed, OfflineFallbackBudget)
		}
		if len(rec.Attempts) != 3 {
			t.Errorf("expected 3 attempts, got %d", len(rec.Attempts))
		}
		assertValidOfflineFallback(t, rec, "provider_unavailable_after_retries")
	})

	t.Run("Permanent400_DeadLettered", func(t *testing.T) {
		t.Parallel()

		disp := NewResilientDispatcher(DispatcherConfig{
			Deliver: func(_ context.Context, _ *StateRecord, _ CloudEvent) (int, bool, error) {
				return http.StatusBadRequest, false, fmt.Errorf("%w: bad payload", ErrProviderUnavailable)
			},
		})
		rec := newQueuedTestRecord("job_dlq_400", "https://reject.example.com/hook", false)

		if err := disp.Dispatch(t.Context(), rec); err == nil {
			t.Fatal("expected error for permanent 400 failure")
		}
		if rec.Status != JobStatusDeadLettered || rec.FallbackUsed {
			t.Fatalf("expected dead_lettered without fallback, got status=%q fallback=%v", rec.Status, rec.FallbackUsed)
		}
	})

	t.Run("UnconfiguredDelivererAndCanceledContext", func(t *testing.T) {
		t.Parallel()

		dispNil := NewResilientDispatcher(DispatcherConfig{})
		recNil := newQueuedTestRecord("job_nil_deliv", "https://target.example.com/hook", false)
		if err := dispNil.Dispatch(t.Context(), recNil); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		assertValidOfflineFallback(t, recNil, "delivery_transport_unconfigured")

		dispCtx := NewResilientDispatcher(DispatcherConfig{
			Deliver: func(_ context.Context, _ *StateRecord, _ CloudEvent) (int, bool, error) {
				return http.StatusOK, false, nil
			},
		})
		canceledCtx, cancel := context.WithCancel(t.Context())
		cancel()
		recCtx := newQueuedTestRecord("job_canceled_ctx", "https://target.example.com/hook", false)
		if err := dispCtx.Dispatch(canceledCtx, recCtx); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		assertValidOfflineFallback(t, recCtx, "context_canceled")
	})
}

func TestEndToEndHTTPAuthIDORAndAll7Routes(t *testing.T) {
	t.Parallel()

	const (
		webhookSecret = "whsec_e2e_secret"
		tokenA        = "secret-token-tenant-a"
		tokenB        = "secret-token-tenant-b"
		tenantA       = "tenant-a"
		tenantB       = "tenant-b"
	)

	var (
		receivedMu     sync.Mutex
		receivedEvents []*CloudEvent
		webhookStatus  atomic.Int32
	)
	webhookStatus.Store(http.StatusOK)

	receiver := NewWebhookReceiver(webhookSecret)
	webhookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.URL.Path == "/redirect-ssrf" {
			http.Redirect(w, r, "http://169.254.169.254/latest/meta-data", http.StatusFound)
			return
		}
		evt, err := receiver.VerifyAndParse(r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusUnauthorized)
			return
		}
		code := int(webhookStatus.Load())
		if code >= 200 && code < 300 {
			receivedMu.Lock()
			receivedEvents = append(receivedEvents, evt)
			receivedMu.Unlock()
		}
		w.WriteHeader(code)
	}))
	defer webhookSrv.Close()

	stateDir := t.TempDir()
	env := newTestServerEnv(
		t,
		stateDir,
		AuthModeLocalRBAC,
		fmt.Sprintf("%s=%s,%s=%s", tenantA, tokenA, tenantB, tokenB),
		webhookSecret,
		true,
	)
	defer env.Close()

	clientA := NewClient(env.httpSrv.URL, tokenA, tenantA, env.httpSrv.Client())
	clientB := NewClient(env.httpSrv.URL, tokenB, tenantB, env.httpSrv.Client())
	clientNoAuth := NewClient(env.httpSrv.URL, "", tenantA, env.httpSrv.Client())
	clientBadAuth := NewClient(env.httpSrv.URL, "wrong-token", tenantA, env.httpSrv.Client())
	clientMismatch := NewClient(env.httpSrv.URL, tokenA, tenantB, env.httpSrv.Client())

	// 1. Fail-closed auth checks: 401 missing, 401 bad token, 403 tenant mismatch.
	for _, tc := range []struct {
		name   string
		client *Client
		want   int
	}{
		{"missing bearer", clientNoAuth, http.StatusUnauthorized},
		{"invalid bearer", clientBadAuth, http.StatusUnauthorized},
		{"tenant header mismatch", clientMismatch, http.StatusForbidden},
	} {
		_, err := tc.client.ListDLQ(t.Context())
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.StatusCode != tc.want {
			t.Fatalf("%s: expected HTTP %d, got %v", tc.name, tc.want, err)
		}
		if apiErr.Error() == "" {
			t.Errorf("%s: expected non-empty APIError string", tc.name)
		}
	}

	// 2. Sync Submit -> real webhook receives signed CloudEvent 1.0.
	syncResp, syncHdrs, err := clientA.Submit(t.Context(), "idem-sync-1", &SubmitStreamRequest{
		StreamTopic: "invoices.rendered",
		TargetURL:   webhookSrv.URL + "/events",
		HealthzURL:  webhookSrv.URL + "/healthz",
		Payload:     json.RawMessage(`{"invoice":"inv-100"}`),
	})
	if err != nil {
		t.Fatalf("sync submit failed: %v", err)
	}
	if syncResp.Record.Status != JobStatusDelivered || syncHdrs.Get(HeaderAuditChecksum) == "" {
		t.Fatalf("expected delivered sync job with audit header, got %+v", syncResp.Record)
	}

	receivedMu.Lock()
	if len(receivedEvents) != 1 || receivedEvents[0].Type != CloudEventType || receivedEvents[0].SpecVersion != CloudEventsSpecVersion {
		t.Fatalf("expected 1 signed CloudEvent %s, got %+v", CloudEventType, receivedEvents)
	}
	receivedMu.Unlock()

	// 3. GetJob: same tenant 200, cross-tenant 403 IDOR, nonexistent 404.
	gotJob, err := clientA.GetJob(t.Context(), syncResp.Record.ID)
	if err != nil || gotJob.ID != syncResp.Record.ID {
		t.Fatalf("GetJob same tenant failed: rec=%+v err=%v", gotJob, err)
	}
	assertAPIStatus(t, "GetJob cross-tenant IDOR", func() error {
		_, err := clientB.GetJob(t.Context(), syncResp.Record.ID)
		return err
	}, http.StatusForbidden)
	assertAPIStatus(t, "GetJob missing", func() error {
		_, err := clientA.GetJob(t.Context(), "job_does_not_exist")
		return err
	}, http.StatusNotFound)

	// 4. StreamEvents: SSE CloudEvents 1.0, Last-Event-ID, cross-tenant 403.
	var sseEvents []CloudEvent
	if err := clientA.StreamEvents(t.Context(), syncResp.Record.ID, "", func(ev CloudEvent) bool {
		sseEvents = append(sseEvents, ev)
		return true
	}); err != nil {
		t.Fatalf("StreamEvents failed: %v", err)
	}
	if len(sseEvents) == 0 {
		t.Fatal("expected at least 1 SSE CloudEvent")
	}
	var resumedEvents []CloudEvent
	if err := clientA.StreamEvents(t.Context(), syncResp.Record.ID, "1", func(ev CloudEvent) bool {
		resumedEvents = append(resumedEvents, ev)
		return true
	}); err != nil {
		t.Fatalf("StreamEvents with Last-Event-ID failed: %v", err)
	}
	if len(resumedEvents) == 0 {
		t.Fatal("expected resumed terminal SSE CloudEvent")
	}
	assertAPIStatus(t, "StreamEvents cross-tenant IDOR", func() error {
		return clientB.StreamEvents(t.Context(), syncResp.Record.ID, "", func(CloudEvent) bool { return true })
	}, http.StatusForbidden)

	// Post-restart terminal SSE replay (empty in-memory broker, terminal record in store).
	env.svc.broker = NewEventBroker(EventBufferSize)
	var postRestartEvents []CloudEvent
	if err := clientA.StreamEvents(t.Context(), syncResp.Record.ID, "", func(ev CloudEvent) bool {
		postRestartEvents = append(postRestartEvents, ev)
		return true
	}); err != nil {
		t.Fatalf("post-restart StreamEvents failed: %v", err)
	}
	if len(postRestartEvents) != 1 {
		t.Fatalf("expected 1 synthetic terminal SSE event after restart, got %d", len(postRestartEvents))
	}

	// 5. Async & Scheduled Submit + CancelJob (same tenant 200, cross-tenant 403).
	schedResp, _, err := clientA.Submit(t.Context(), "idem-sched-1", &SubmitStreamRequest{
		StreamTopic: "reports.nightly",
		TargetURL:   webhookSrv.URL + "/events",
		DelayMs:     60000,
		Payload:     json.RawMessage(`{"report":"daily"}`),
	})
	if err != nil || schedResp.Record.Status != JobStatusScheduled {
		t.Fatalf("scheduled submit failed: resp=%+v err=%v", schedResp, err)
	}
	assertAPIStatus(t, "CancelJob cross-tenant IDOR", func() error {
		_, err := clientB.CancelJob(t.Context(), schedResp.Record.ID)
		return err
	}, http.StatusForbidden)
	canceledRec, err := clientA.CancelJob(t.Context(), schedResp.Record.ID)
	if err != nil || canceledRec.Status != JobStatusCanceled {
		t.Fatalf("CancelJob failed: rec=%+v err=%v", canceledRec, err)
	}
	assertAPIStatus(t, "CancelJob already terminal", func() error {
		_, err := clientA.CancelJob(t.Context(), schedResp.Record.ID)
		return err
	}, http.StatusConflict)

	// 6. Dead-lettered jobs for Tenant A and Tenant B -> ListDLQ isolation + ReplayJob.
	webhookStatus.Store(http.StatusBadRequest)
	_, _, dlqErrA := clientA.Submit(t.Context(), "idem-dlq-a", &SubmitStreamRequest{
		StreamTopic: "dlq.alpha",
		TargetURL:   webhookSrv.URL + "/events",
		Payload:     json.RawMessage(`{"tenant":"a"}`),
	})
	var dlqAPIErr *APIError
	if !errors.As(dlqErrA, &dlqAPIErr) || dlqAPIErr.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 on permanent DLQ failure for tenant A, got %v", dlqErrA)
	}
	_, _, _ = clientB.Submit(t.Context(), "idem-dlq-b", &SubmitStreamRequest{
		StreamTopic: "dlq.beta",
		TargetURL:   webhookSrv.URL + "/events",
		Payload:     json.RawMessage(`{"tenant":"b"}`),
	})

	dlqSnapA, err := clientA.ListDLQ(t.Context())
	if err != nil {
		t.Fatalf("ListDLQ tenant A failed: %v", err)
	}
	if dlqSnapA.TenantID != tenantA || dlqSnapA.Count != 1 || len(dlqSnapA.Records) != 1 || dlqSnapA.Records[0].TenantID != tenantA {
		t.Fatalf("expected strictly 1 DLQ record for tenant A, got %+v", dlqSnapA)
	}
	dlqJobID := dlqSnapA.Records[0].ID

	// Cross-tenant ReplayJob -> 403 IDOR.
	assertAPIStatus(t, "ReplayJob cross-tenant IDOR", func() error {
		_, err := clientB.ReplayJob(t.Context(), dlqJobID)
		return err
	}, http.StatusForbidden)

	// Restore webhook to 200 OK and ReplayJob for tenant A -> succeeds and delivers!
	webhookStatus.Store(http.StatusOK)
	replayResp, err := clientA.ReplayJob(t.Context(), dlqJobID)
	if err != nil || replayResp.Record.Status != JobStatusQueued {
		t.Fatalf("ReplayJob failed: resp=%+v err=%v", replayResp, err)
	}
	waitForJobStatus(t, clientA, dlqJobID, JobStatusDelivered, 5*time.Second)

	// Replaying an already delivered job -> 409 Conflict.
	assertAPIStatus(t, "ReplayJob delivered job", func() error {
		_, err := clientA.ReplayJob(t.Context(), dlqJobID)
		return err
	}, http.StatusConflict)

	// 7. StreamFrames: chunked request decoding 5-byte gRPC binary frames.
	chunk1 := base64.StdEncoding.EncodeToString([]byte("frame-one"))
	chunk2 := base64.StdEncoding.EncodeToString([]byte("frame-two"))
	var frames []GRPCStreamFrame
	streamHdrs, err := clientA.StreamFrames(t.Context(), &SubmitStreamRequest{
		StreamTopic: "binary.chunks",
		TargetURL:   webhookSrv.URL + "/events",
		Chunks: []StreamChunk{
			{Sequence: 1, PayloadBase64: chunk1, Final: false},
			{Sequence: 2, PayloadBase64: chunk2, Final: true},
		},
	}, func(f GRPCStreamFrame) bool {
		frames = append(frames, f)
		return true
	})
	if err != nil {
		t.Fatalf("StreamFrames failed: %v", err)
	}
	if streamHdrs.Get("Content-Type") != GRPCStreamContentType {
		t.Errorf("expected content-type %q, got %q", GRPCStreamContentType, streamHdrs.Get("Content-Type"))
	}
	if len(frames) != 2 || !frames[1].Final {
		t.Fatalf("expected 2 decoded gRPC frames with final=true, got %+v", frames)
	}

	// StreamFrames for existing job via query param (same tenant 200, cross-tenant 403).
	existingReq, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, env.httpSrv.URL+RouteStream+"?job_id="+syncResp.Record.ID, http.NoBody)
	existingReq.Header.Set("Authorization", "Bearer "+tokenA)
	existingReq.Header.Set(HeaderTenantID, tenantA)
	existingResp, err := env.httpSrv.Client().Do(existingReq)
	if err != nil {
		t.Fatalf("existing job frame stream failed: %v", err)
	}
	defer func() { _ = existingResp.Body.Close() }()
	if existingResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on existing job frame stream, got %d", existingResp.StatusCode)
	}
	rawFrame, err := DecodeGRPCFrame(existingResp.Body, MaxPayloadBytes)
	if err != nil || len(rawFrame) == 0 {
		t.Fatalf("expected valid gRPC frame for existing job, err=%v", err)
	}

	idorFrameReq, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, env.httpSrv.URL+RouteStream+"?job_id="+syncResp.Record.ID, http.NoBody)
	idorFrameReq.Header.Set("Authorization", "Bearer "+tokenB)
	idorFrameReq.Header.Set(HeaderTenantID, tenantB)
	idorFrameResp, err := env.httpSrv.Client().Do(idorFrameReq)
	if err != nil {
		t.Fatalf("IDOR frame stream request failed: %v", err)
	}
	_ = idorFrameResp.Body.Close()
	if idorFrameResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 IDOR on existing job frame stream, got %d", idorFrameResp.StatusCode)
	}
}

func TestAuthModesOIDCAndPermissiveDev(t *testing.T) {
	t.Parallel()

	t.Run("PermissiveDev", func(t *testing.T) {
		t.Parallel()

		policy, err := NewAuthPolicy(AuthModePermissiveDev, "", "", "")
		if err != nil {
			t.Fatalf("NewAuthPolicy failed: %v", err)
		}
		req := httptest.NewRequest(http.MethodGet, RouteDLQ, http.NoBody)
		tenant, err := policy.Authenticate(req)
		if err != nil || tenant != defaultDevTenantID {
			t.Fatalf("expected %q, got tenant=%q err=%v", defaultDevTenantID, tenant, err)
		}
		req.Header.Set(HeaderTenantID, "custom-dev")
		tenant, err = policy.Authenticate(req)
		if err != nil || tenant != "custom-dev" {
			t.Fatalf("expected custom-dev, got tenant=%q err=%v", tenant, err)
		}
		req.Header.Set(HeaderTenantID, "../bad")
		if _, err := policy.Authenticate(req); !errors.Is(err, ErrPathTraversal) {
			t.Fatalf("expected ErrPathTraversal, got %v", err)
		}
	})

	t.Run("OIDC_HS256_RS256_AndCustomVerifier", func(t *testing.T) {
		t.Parallel()

		now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
		policy, err := NewAuthPolicy(AuthModeOIDC, "", "https://issuer.example.com", "grpc-api")
		if err != nil {
			t.Fatalf("NewAuthPolicy oidc failed: %v", err)
		}
		policy.OIDCSecret = "hs256-test-secret"
		policy.Now = func() time.Time { return now }

		validHS256 := signTestHS256JWT(t, policy.OIDCSecret, map[string]any{
			"iss":       "https://issuer.example.com",
			"aud":       []string{"other", "grpc-api"},
			"tenant_id": "tenant-oidc",
			"exp":       now.Add(time.Hour).Unix(),
			"nbf":       now.Add(-time.Minute).Unix(),
		})
		req := httptest.NewRequest(http.MethodGet, RouteDLQ, http.NoBody)
		req.Header.Set("Authorization", "Bearer "+validHS256)
		tenant, err := policy.Authenticate(req)
		if err != nil || tenant != "tenant-oidc" {
			t.Fatalf("expected tenant-oidc, got tenant=%q err=%v", tenant, err)
		}

		// Tenant header mismatch -> 403.
		req.Header.Set(HeaderTenantID, "other-tenant")
		if _, err := policy.Authenticate(req); !errors.Is(err, ErrForbidden) {
			t.Fatalf("expected ErrForbidden on OIDC tenant mismatch, got %v", err)
		}

		// Expired token -> 401.
		expiredHS256 := signTestHS256JWT(t, policy.OIDCSecret, map[string]any{
			"iss":       "https://issuer.example.com",
			"aud":       "grpc-api",
			"tenant_id": "tenant-oidc",
			"exp":       now.Add(-time.Minute).Unix(),
		})
		reqExp := httptest.NewRequest(http.MethodGet, RouteDLQ, http.NoBody)
		reqExp.Header.Set("Authorization", "Bearer "+expiredHS256)
		if _, err := policy.Authenticate(reqExp); !errors.Is(err, ErrAuthRequired) {
			t.Fatalf("expected ErrAuthRequired for expired JWT, got %v", err)
		}

		// RS256 verification.
		privKey, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatalf("generate RSA key: %v", err)
		}
		policy.OIDCPublicKey = &privKey.PublicKey
		validRS256 := signTestRS256JWT(t, privKey, map[string]any{
			"iss": "https://issuer.example.com",
			"aud": "grpc-api",
			"sub": "tenant-rsa",
			"exp": now.Add(time.Hour).Unix(),
		})
		reqRSA := httptest.NewRequest(http.MethodGet, RouteDLQ, http.NoBody)
		reqRSA.Header.Set("Authorization", "Bearer "+validRS256)
		tenant, err = policy.Authenticate(reqRSA)
		if err != nil || tenant != "tenant-rsa" {
			t.Fatalf("expected tenant-rsa, got tenant=%q err=%v", tenant, err)
		}

		// Custom OIDCVerifier callback.
		policy.OIDCVerifier = func(_ context.Context, rawToken string) (string, error) {
			if rawToken == "custom-ok" {
				return "tenant-custom", nil
			}
			return "", errors.New("denied")
		}
		reqCustom := httptest.NewRequest(http.MethodGet, RouteDLQ, http.NoBody)
		reqCustom.Header.Set("Authorization", "Bearer custom-ok")
		tenant, err = policy.Authenticate(reqCustom)
		if err != nil || tenant != "tenant-custom" {
			t.Fatalf("expected tenant-custom, got tenant=%q err=%v", tenant, err)
		}
	})

	t.Run("InvalidAuthPolicySpecs", func(t *testing.T) {
		t.Parallel()

		if _, err := NewAuthPolicy("bogus", "", "", ""); !errors.Is(err, ErrValidation) {
			t.Errorf("expected ErrValidation for bogus mode, got %v", err)
		}
		if _, err := NewAuthPolicy(AuthModeLocalRBAC, "missing-equals", "", ""); !errors.Is(err, ErrValidation) {
			t.Errorf("expected ErrValidation for malformed token spec, got %v", err)
		}
		if _, err := NewAuthPolicy(AuthModeLocalRBAC, "tenant-a=", "", ""); !errors.Is(err, ErrValidation) {
			t.Errorf("expected ErrValidation for empty token, got %v", err)
		}
	})
}

func TestWebhookDelivererAndReceiverEdgeCases(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz-ok":
			w.WriteHeader(http.StatusOK)
		case "/healthz-fail":
			w.WriteHeader(http.StatusServiceUnavailable)
		case "/redirect-private":
			http.Redirect(w, r, "http://169.254.169.254/latest/meta-data", http.StatusFound)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	delivStrict := NewWebhookDeliverer(false, "sec", nil, nil)
	if err := delivStrict.ProbeHealthz(t.Context(), srv.URL+"/healthz-ok"); !errors.Is(err, ErrSSRFBlocked) {
		t.Fatalf("expected SSRF block on loopback healthz when allowPrivate=false, got %v", err)
	}

	delivLocal := NewWebhookDeliverer(true, "sec", nil, nil)
	if err := delivLocal.ProbeHealthz(t.Context(), srv.URL+"/healthz-ok"); err != nil {
		t.Fatalf("expected healthy probe, got %v", err)
	}
	if err := delivLocal.ProbeHealthz(t.Context(), srv.URL+"/healthz-fail"); !errors.Is(err, ErrProviderUnavailable) {
		t.Fatalf("expected ErrProviderUnavailable on 503 healthz, got %v", err)
	}

	// VerifyAndParseWebhook edge cases.
	if _, err := VerifyAndParseWebhook(nil, "sec"); !errors.Is(err, ErrValidation) {
		t.Errorf("expected ErrValidation for nil request, got %v", err)
	}
	emptyReq := httptest.NewRequest(http.MethodPost, "/", http.NoBody)
	if _, err := VerifyAndParseWebhook(emptyReq, "sec"); !errors.Is(err, ErrValidation) {
		t.Errorf("expected ErrValidation for empty body, got %v", err)
	}
	badSigReq := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"specversion":"1.0","type":"com.signet.r01.grpc_streaming.v1","id":"1","source":"/s"}`))
	badSigReq.Header.Set(HeaderWebhookSignature, "sha256=invalid")
	if _, err := VerifyAndParseWebhook(badSigReq, "sec"); !errors.Is(err, ErrAuthRequired) {
		t.Errorf("expected ErrAuthRequired for invalid signature, got %v", err)
	}
	badTypeReq := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"specversion":"1.0","type":"wrong.type","id":"1","source":"/s"}`))
	if _, err := VerifyAndParseWebhook(badTypeReq, ""); !errors.Is(err, ErrValidation) {
		t.Errorf("expected ErrValidation for wrong CloudEvent type, got %v", err)
	}
}

func TestGotenbergModuleLifecycleAndUniqueRoutes(t *testing.T) {
	t.Parallel()

	mod := new(Module)
	desc := mod.Descriptor()
	if desc.ID != ModuleID {
		t.Fatalf("expected module ID %q, got %q", ModuleID, desc.ID)
	}
	if desc.New() == nil {
		t.Fatal("Descriptor().New() returned nil")
	}

	stateDir := t.TempDir()
	fs := desc.FlagSet
	if err := fs.Parse([]string{
		"--" + flagAuthMode + "=" + AuthModeLocalRBAC,
		"--" + flagTenantTokens + "=tenant-a=tok-a",
		"--" + flagStateDir + "=" + stateDir,
		"--" + flagAllowPrivateTargets + "=true",
		"--" + flagMaxWorkers + "=8",
		"--" + flagMaxQueueDepth + "=500",
		"--" + flagWebhookSecret + "=mod-secret",
		"--" + flagGRPCListenAddr + "=127.0.0.1:0",
	}); err != nil {
		t.Fatalf("parse module flags: %v", err)
	}

	gCtx := gotenberg.NewContext(gotenberg.ParsedFlags{FlagSet: fs}, nil)
	if err := mod.Provision(gCtx); err != nil {
		t.Fatalf("Module.Provision failed: %v", err)
	}
	if err := mod.Validate(); err != nil {
		t.Fatalf("Module.Validate failed: %v", err)
	}

	// Assert all 7 routes exist and have 100% unique Path!
	routes, err := mod.Routes()
	if err != nil {
		t.Fatalf("Module.Routes failed: %v", err)
	}
	if len(routes) != 7 {
		t.Fatalf("expected 7 routes, got %d", len(routes))
	}
	seenPaths := make(map[string]struct{}, len(routes))
	for _, rt := range routes {
		if _, dup := seenPaths[rt.Path]; dup {
			t.Fatalf("duplicate route path detected: %q", rt.Path)
		}
		seenPaths[rt.Path] = struct{}{}
	}

	if err := mod.Start(); err != nil {
		t.Fatalf("Module.Start failed: %v", err)
	}
	defer func() {
		if stopErr := mod.Stop(t.Context()); stopErr != nil {
			t.Errorf("Module.Stop failed: %v", stopErr)
		}
	}()

	if msg := mod.StartupMessage(); !strings.Contains(msg, "gRPC streaming ready") {
		t.Errorf("unexpected StartupMessage: %q", msg)
	}
	if rep := mod.Report(); rep.Name != "gRPC Streaming" || len(rep.Fields) < 4 {
		t.Errorf("unexpected Report: %+v", rep)
	}
	if dbg := mod.Debug(); dbg["auth_mode"] != AuthModeLocalRBAC {
		t.Errorf("unexpected Debug map: %+v", dbg)
	}
	if mod.Service() == nil {
		t.Fatal("expected non-nil Service()")
	}

	// Exercise native google.golang.org/grpc server-streaming endpoint.
	grpcAddr := mod.GRPCAddr()
	if grpcAddr != "" {
		conn, err := gogrpc.NewClient(
			grpcAddr,
			gogrpc.WithTransportCredentials(insecure.NewCredentials()),
			gogrpc.WithDefaultCallOptions(gogrpc.ForceCodec(jsonGRPCCodec{})),
		)
		if err != nil {
			t.Fatalf("dial native gRPC server: %v", err)
		}
		defer func() { _ = conn.Close() }()

		for _, tc := range []struct {
			bearer, header, body string
			want                 codes.Code
		}{
			{"", "tenant-a", "tenant-a", codes.Unauthenticated}, {"Bearer wrong", "tenant-a", "tenant-a", codes.Unauthenticated}, {"Bearer tok-a", "tenant-b", "tenant-a", codes.PermissionDenied}, {"Bearer tok-a", "tenant-a", "tenant-b", codes.PermissionDenied},
		} {
			call := metadata.AppendToOutgoingContext(t.Context(), "authorization", tc.bearer, "x-tenant-id", tc.header)
			denied, err := conn.NewStream(call, &GRPCStreamingServiceDesc.Streams[0], "/"+GRPCStreamingServiceDesc.ServiceName+"/StreamJobs")
			if err != nil {
				t.Fatal(err)
			}
			if err := denied.SendMsg(&SubmitStreamRequest{TenantID: tc.body, StreamTopic: "native.grpc", TargetURL: "http://127.0.0.1:8080/hook"}); err != nil && !errors.Is(err, io.EOF) {
				t.Fatal(err)
			}
			_ = denied.CloseSend()
			if got := status.Code(denied.RecvMsg(&GRPCStreamFrame{})); got != tc.want {
				t.Fatalf("expected %v, got %v", tc.want, got)
			}
		}
		stream, err := conn.NewStream(
			metadata.AppendToOutgoingContext(t.Context(), "authorization", "Bearer tok-a", "x-tenant-id", "tenant-a"),
			&GRPCStreamingServiceDesc.Streams[0],
			"/"+GRPCStreamingServiceDesc.ServiceName+"/StreamJobs",
		)
		if err != nil {
			t.Fatalf("open native gRPC stream: %v", err)
		}
		if err := stream.SendMsg(&SubmitStreamRequest{
			TenantID:    "tenant-a",
			StreamTopic: "native.grpc",
			TargetURL:   "http://127.0.0.1:8080/hook",
			Payload:     json.RawMessage(`{"native":true}`),
		}); err != nil {
			t.Fatalf("send native gRPC request: %v", err)
		}
		if err := stream.CloseSend(); err != nil {
			t.Fatalf("close send: %v", err)
		}
		var frame GRPCStreamFrame
		if err := stream.RecvMsg(&frame); err != nil {
			t.Fatalf("recv native gRPC frame: %v", err)
		}
		if !frame.Final || frame.Topic != "native.grpc" {
			t.Fatalf("unexpected native gRPC frame: %+v", frame)
		}
	}

	// Exercise StreamingMetrics.
	metrics := NewStreamingMetrics(noop.NewMeterProvider().Meter("test"))
	metrics.IncSubmitted(t.Context())
	metrics.IncDelivered(t.Context())
	metrics.IncFallback(t.Context())
	metrics.IncDLQ(t.Context())
	metrics.RecordDispatchLag(t.Context(), 12)
	if metrics.submittedTotal.Load() != 1 || metrics.deliveredTotal.Load() != 1 ||
		metrics.fallbackTotal.Load() != 1 || metrics.dlqTotal.Load() != 1 {
		t.Error("StreamingMetrics atomic counters did not increment as expected")
	}

	// Validate invalid module configurations & disableRoutes.
	badMod := &Module{
		authMode:      "invalid-mode",
		maxWorkers:    0,
		maxQueueDepth: -1,
		stateDir:      "../escape",
		disableRoutes: true,
	}
	if err := badMod.Validate(); err == nil {
		t.Fatal("expected Validate() error for invalid module settings")
	}
	if rts, err := badMod.Routes(); err != nil || rts != nil {
		t.Fatalf("expected nil routes when disableRoutes=true, got rts=%v err=%v", rts, err)
	}
}

type testServerEnv struct {
	svc     *Service
	httpSrv *httptest.Server
	closed  atomic.Bool
}

func (e *testServerEnv) Close() {
	if e.closed.CompareAndSwap(false, true) {
		e.httpSrv.Close()
		_ = e.svc.Close(context.Background())
	}
}

func newTestServerEnv(
	t *testing.T,
	stateDir, authMode, tenantTokens, webhookSecret string,
	allowPrivate bool,
) *testServerEnv {
	t.Helper()

	auth, err := NewAuthPolicy(authMode, tenantTokens, "", "")
	if err != nil {
		t.Fatalf("NewAuthPolicy: %v", err)
	}
	store, err := NewStateStore(stateDir)
	if err != nil {
		t.Fatalf("NewStateStore: %v", err)
	}
	broker := NewEventBroker(EventBufferSize)

	var svc *Service
	deliv := NewWebhookDeliverer(allowPrivate, webhookSecret, func(jobID string) string {
		if svc == nil {
			return ""
		}
		return svc.LookupWebhookSecret(jobID)
	}, nil)
	breakers := NewTargetBreakerRegistry(
		CircuitBreakerFailureThreshold,
		CircuitBreakerOpenWindow,
		CircuitBreakerProbeWindow,
		deliv.ProbeHealthz,
	)
	disp := NewResilientDispatcher(DispatcherConfig{
		Deliver:        deliv.Deliver,
		Breakers:       breakers,
		MaxRetries:     2,
		BaseBackoff:    5 * time.Millisecond,
		MaxBackoff:     15 * time.Millisecond,
		AttemptTimeout: AttemptTimeout,
		FallbackBudget: OfflineFallbackBudget,
		OnUpdate: func(rec *StateRecord) {
			if svc != nil {
				svc.OnRecordUpdated(rec)
			}
		},
	})
	sched := NewDurableScheduler(SchedulerConfig{
		WorkerCount:   8,
		MaxQueueDepth: 1000,
		Dispatcher:    disp,
		Breakers:      breakers,
	})
	svc, err = NewService(ServiceConfig{
		Auth:                auth,
		Store:               store,
		Broker:              broker,
		Scheduler:           sched,
		Dispatcher:          disp,
		Breakers:            breakers,
		AllowPrivateTargets: allowPrivate,
		Metrics:             NewStreamingMetrics(noop.NewMeterProvider().Meter("test")),
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	sched.Start()

	e := echo.New()
	e.POST(RouteBase, svc.HandleSubmit)
	e.GET(RouteJobByID, svc.HandleGetJob)
	e.GET(RouteJobEvents, svc.HandleStreamEvents)
	e.POST(RouteJobCancel, svc.HandleCancelJob)
	e.POST(RouteJobReplay, svc.HandleReplayJob)
	e.GET(RouteDLQ, svc.HandleListDLQ)
	e.POST(RouteStream, svc.HandleGRPCStream)

	return &testServerEnv{
		svc:     svc,
		httpSrv: httptest.NewServer(e),
	}
}

func newQueuedTestRecord(id, targetURL string, forceFallback bool) *StateRecord {
	now := time.Now().UTC()
	rec := &StateRecord{
		ID:            id,
		TenantID:      "tenant-a",
		PayloadSHA256: "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
		SchemaVersion: SchemaVersionV2,
		StreamTopic:   "test.topic",
		TargetURL:     targetURL,
		ForceFallback: forceFallback,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	_ = TransitionState(rec, JobStatusQueued, "accepted", now)
	return rec
}

func assertValidOfflineFallback(t *testing.T, rec *StateRecord, wantReason string) {
	t.Helper()

	if rec.Status != JobStatusDegradedFallback {
		t.Fatalf("expected status %q, got %q", JobStatusDegradedFallback, rec.Status)
	}
	if !rec.FallbackUsed {
		t.Fatal("expected FallbackUsed == true")
	}
	if rec.OfflineReceipt == nil {
		t.Fatal("expected non-nil OfflineReceipt")
	}
	if rec.OfflineReceipt.Reason != wantReason {
		t.Errorf("expected fallback reason %q, got %q", wantReason, rec.OfflineReceipt.Reason)
	}
	if len(rec.OfflineReceipt.Checksum) != 64 || !strings.HasPrefix(rec.OfflineReceipt.ReceiptID, "rcpt_") {
		t.Errorf("invalid offline receipt checksum/ID: %+v", rec.OfflineReceipt)
	}
	if err := VerifyAuditChain(rec); err != nil {
		t.Errorf("audit chain verification failed after fallback: %v", err)
	}
}

func assertAPIStatus(t *testing.T, label string, fn func() error, wantCode int) {
	t.Helper()

	err := fn()
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != wantCode {
		t.Fatalf("%s: expected HTTP %d, got %v", label, wantCode, err)
	}
}

func waitForJobStatus(t *testing.T, client *Client, jobID string, want JobStatus, timeout time.Duration) {
	t.Helper()

	deadline := time.Now().Add(timeout)
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()

	for time.Now().Before(deadline) {
		rec, err := client.GetJob(t.Context(), jobID)
		if err == nil && rec.Status == want {
			return
		}
		<-ticker.C
	}
	t.Fatalf("timed out waiting for job %s to reach status %q", jobID, want)
}

func signTestHS256JWT(t *testing.T, secret string, claims map[string]any) string {
	t.Helper()

	hdr, _ := json.Marshal(map[string]string{"alg": "HS256", "typ": "JWT"})
	pay, _ := json.Marshal(claims)
	signingInput := base64.RawURLEncoding.EncodeToString(hdr) + "." + base64.RawURLEncoding.EncodeToString(pay)
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(signingInput))
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func signTestRS256JWT(t *testing.T, priv *rsa.PrivateKey, claims map[string]any) string {
	t.Helper()

	hdr, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT"})
	pay, _ := json.Marshal(claims)
	signingInput := base64.RawURLEncoding.EncodeToString(hdr) + "." + base64.RawURLEncoding.EncodeToString(pay)
	digest := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, priv, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatalf("sign RS256 JWT: %v", err)
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func percentileFloat64(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	if !slices.IsSorted(sorted) {
		slices.Sort(sorted)
	}
	idx := max(int(float64(len(sorted)-1)*p), 0)
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

var _ = io.EOF

func TestCoverageAndEdgeCases(t *testing.T) {
	t.Parallel()

	t.Run("APIErrorFormatting", func(t *testing.T) {
		t.Parallel()

		var nilErr *APIError
		if nilErr.Error() != "grpc streaming api error" {
			t.Errorf("unexpected nil APIError: %q", nilErr.Error())
		}
		e1 := &APIError{StatusCode: 503, Envelope: ErrorEnvelope{Code: CodeProviderUnavailable, Message: "down"}, RetryAfter: "30"}
		if !strings.Contains(e1.Error(), "[retry-after=30]") || !strings.Contains(e1.Error(), CodeProviderUnavailable) {
			t.Errorf("unexpected e1: %q", e1.Error())
		}
		e2 := &APIError{StatusCode: 400, Envelope: ErrorEnvelope{Message: "bad input"}}
		if !strings.Contains(e2.Error(), "bad input") {
			t.Errorf("unexpected e2: %q", e2.Error())
		}
		e3 := &APIError{StatusCode: 403, Envelope: ErrorEnvelope{Code: CodeTenantForbidden}}
		if !strings.Contains(e3.Error(), CodeTenantForbidden) {
			t.Errorf("unexpected e3: %q", e3.Error())
		}
	})

	t.Run("DefaultsBreakersAndHasDelivered", func(t *testing.T) {
		t.Parallel()

		reg := NewTargetBreakerRegistry(0, 0, 0, nil)
		if reg.threshold != CircuitBreakerFailureThreshold || reg.openWindow != CircuitBreakerOpenWindow || reg.probeWindow != CircuitBreakerProbeWindow {
			t.Fatalf("expected default breaker parameters, got %+v", reg)
		}

		disp := NewResilientDispatcher(DispatcherConfig{
			Deliver: func(_ context.Context, _ *StateRecord, _ CloudEvent) (int, bool, error) {
				return http.StatusOK, false, nil
			},
		})
		if disp.Breakers() == nil {
			t.Fatal("expected non-nil dispatcher Breakers()")
		}
		if disp.HasDelivered("tenant-a", "") || disp.HasDelivered("tenant-a", "idem-x") {
			t.Fatal("expected HasDelivered=false before delivery")
		}

		rec := newQueuedTestRecord("job_has_deliv", "https://hooks.example.com/ok", false)
		rec.IdempotencyKey = "idem-x"
		if err := disp.Dispatch(t.Context(), rec); err != nil {
			t.Fatalf("dispatch failed: %v", err)
		}
		if !disp.HasDelivered("tenant-a", "idem-x") {
			t.Fatal("expected HasDelivered=true after delivery")
		}
		// Second dispatch with same idempotency key is a no-op.
		if err := disp.Dispatch(t.Context(), rec); err != nil {
			t.Fatalf("re-dispatch should be no-op, got %v", err)
		}

		sched := NewDurableScheduler(SchedulerConfig{})
		if sched.Breakers() == nil {
			t.Fatal("expected non-nil scheduler Breakers()")
		}
		_ = sched.Stop(t.Context())
	})

	t.Run("NewServiceDefaultsAndMapServiceError", func(t *testing.T) {
		t.Parallel()

		svc, err := NewService(ServiceConfig{})
		if err != nil {
			t.Fatalf("NewService defaults failed: %v", err)
		}
		defer func() { _ = svc.Close(t.Context()) }()

		if svc.LookupWebhookSecret("") != "" || svc.LookupWebhookSecret("missing") != "" {
			t.Error("expected empty webhook secret for missing job")
		}
		svc.webhookSecrets.Store("job_sec", "per-req-secret")
		if got := svc.LookupWebhookSecret("job_sec"); got != "per-req-secret" {
			t.Errorf("expected per-req-secret, got %q", got)
		}

		errorChecks := []struct {
			err        error
			wantStatus int
			wantCode   string
		}{
			{ErrSSRFBlocked, http.StatusBadRequest, CodeSSRFBlocked},
			{ErrPathTraversal, http.StatusBadRequest, CodeValidationFailed},
			{ErrQueueFull, http.StatusTooManyRequests, CodeQueueFull},
			{ErrCircuitOpen, http.StatusServiceUnavailable, CodeProviderUnavailable},
			{ErrAuditTampered, http.StatusInternalServerError, CodeInternalError},
			{errors.New("unexpected"), http.StatusInternalServerError, CodeInternalError},
		}
		for _, tc := range errorChecks {
			st, code, _, _, _ := mapServiceError(tc.err)
			if st != tc.wantStatus || code != tc.wantCode {
				t.Errorf("mapServiceError(%v) = (%d, %q), want (%d, %q)", tc.err, st, code, tc.wantStatus, tc.wantCode)
			}
		}

		req := httptest.NewRequest(http.MethodGet, RouteDLQ, http.NoBody)
		req.Header.Set("Gotenberg-Trace", "trace-123")
		if got := correlationIDFromRequest(req); got != "trace-123" {
			t.Errorf("expected trace-123, got %q", got)
		}
		req.Header.Set(HeaderCorrelationID, "corr-456")
		if got := correlationIDFromRequest(req); got != "corr-456" {
			t.Errorf("expected corr-456, got %q", got)
		}
		if got := correlationIDFromRequest(nil); got != "" {
			t.Errorf("expected empty correlation ID for nil request, got %q", got)
		}
	})

	t.Run("EventBrokerRingOverflowAndDefaults", func(t *testing.T) {
		t.Parallel()

		bDef := NewEventBroker(0)
		if bDef.maxEvents != EventBufferSize {
			t.Fatalf("expected default maxEvents=%d, got %d", EventBufferSize, bDef.maxEvents)
		}

		b := NewEventBroker(3)
		for i := range 5 {
			b.Publish("job_ring", CloudEvent{ID: fmt.Sprintf("e-%d", i), Type: CloudEventType}, i == 4)
		}
		backlog, _, unsub := b.Subscribe("job_ring", 0)
		defer unsub()
		if len(backlog) != 3 || backlog[0].Seq != 3 || !backlog[2].Terminal {
			t.Fatalf("unexpected ring buffer backlog: %+v", backlog)
		}
	})

	t.Run("RecoverPendingAndRedactionNestedArrays", func(t *testing.T) {
		t.Parallel()

		stateDir := t.TempDir()
		store1, err := NewStateStore(stateDir)
		if err != nil {
			t.Fatalf("NewStateStore: %v", err)
		}
		now := time.Now().UTC()
		r1 := newQueuedTestRecord("job_pend_1", "https://hooks.example.com/1", false)
		r1.PayloadJSON = `{"items":[{"bearer":"secret-in-array","ok":"keep"}]}`
		r1.CreatedAt = now
		r2 := newQueuedTestRecord("job_pend_2", "https://hooks.example.com/2", false)
		r2.PayloadJSON = `not-valid-json`
		r2.CreatedAt = now.Add(time.Second)

		if err := store1.Save(r1); err != nil {
			t.Fatalf("save r1: %v", err)
		}
		if err := store1.Save(r2); err != nil {
			t.Fatalf("save r2: %v", err)
		}

		// Reload from disk and recover pending into scheduler.
		store2, err := NewStateStore(stateDir)
		if err != nil {
			t.Fatalf("reload store2: %v", err)
		}
		loaded, err := store2.Get("job_pend_1")
		if err != nil || strings.Contains(loaded.PayloadJSON, "secret-in-array") || !strings.Contains(loaded.PayloadJSON, "[REDACTED]") {
			t.Fatalf("expected nested array secret redacted, got %q err=%v", loaded.PayloadJSON, err)
		}

		var recovered atomic.Int32
		doneCh := make(chan struct{})
		sched := NewDurableScheduler(SchedulerConfig{
			WorkerCount:   2,
			MaxQueueDepth: 10,
			OnDispatch: func(_ context.Context, _ *StateRecord) error {
				if recovered.Add(1) == 2 {
					close(doneCh)
				}
				return nil
			},
		})
		svc, err := NewService(ServiceConfig{Store: store2, Scheduler: sched})
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		sched.Start()
		defer func() { _ = svc.Close(t.Context()) }()

		if err := svc.RecoverPending(); err != nil {
			t.Fatalf("RecoverPending failed: %v", err)
		}
		select {
		case <-doneCh:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for recovered jobs; count=%d", recovered.Load())
		}
	})

	t.Run("WebhookDelivererRedirectSSRFAndStatusCodes", func(t *testing.T) {
		t.Parallel()

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/429":
				w.WriteHeader(http.StatusTooManyRequests)
			case "/redirect":
				http.Redirect(w, r, "file:///etc/passwd", http.StatusFound)
			default:
				w.WriteHeader(http.StatusOK)
			}
		}))
		defer srv.Close()

		deliv := NewWebhookDeliverer(true, "sec", func(string) string { return "override-sec" }, nil)
		if _, _, err := deliv.Deliver(t.Context(), nil, CloudEvent{}); !errors.Is(err, ErrValidation) {
			t.Errorf("expected ErrValidation for nil record, got %v", err)
		}

		rec429 := newQueuedTestRecord("job_429", srv.URL+"/429", false)
		code, retryable, err := deliv.Deliver(t.Context(), rec429, buildCloudEvent(rec429, time.Now().UTC()))
		if code != http.StatusTooManyRequests || !retryable || !errors.Is(err, ErrProviderUnavailable) {
			t.Errorf("expected 429 retryable ErrProviderUnavailable, got code=%d retryable=%v err=%v", code, retryable, err)
		}

		recRedir := newQueuedTestRecord("job_redir", srv.URL+"/redirect", false)
		_, retryable, err = deliv.Deliver(t.Context(), recRedir, buildCloudEvent(recRedir, time.Now().UTC()))
		if retryable || !errors.Is(err, ErrSSRFBlocked) {
			t.Errorf("expected non-retryable ErrSSRFBlocked on file:// redirect, got retryable=%v err=%v", retryable, err)
		}
	})

	t.Run("OIDCNegativeValidationCases", func(t *testing.T) {
		t.Parallel()

		now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
		policy, _ := NewAuthPolicy(AuthModeOIDC, "", "https://iss.example.com", "aud-1")
		policy.OIDCSecret = "sec"
		policy.Now = func() time.Time { return now }

		badTokens := []string{
			"not-a-jwt",
			"%%%." + base64.RawURLEncoding.EncodeToString([]byte(`{}`)) + ".sig",
			signTestHS256JWT(t, "wrong-secret", map[string]any{"iss": "https://iss.example.com", "aud": "aud-1", "sub": "t", "exp": now.Add(time.Hour).Unix()}),
			signTestHS256JWT(t, "sec", map[string]any{"iss": "https://wrong.example.com", "aud": "aud-1", "sub": "t", "exp": now.Add(time.Hour).Unix()}),
			signTestHS256JWT(t, "sec", map[string]any{"iss": "https://iss.example.com", "aud": "wrong-aud", "sub": "t", "exp": now.Add(time.Hour).Unix()}),
			signTestHS256JWT(t, "sec", map[string]any{"iss": "https://iss.example.com", "aud": "aud-1", "sub": "t", "exp": now.Add(time.Hour).Unix(), "nbf": now.Add(time.Minute).Unix()}),
			signTestHS256JWT(t, "sec", map[string]any{"iss": "https://iss.example.com", "aud": "aud-1", "exp": now.Add(time.Hour).Unix()}),
		}
		for i, tok := range badTokens {
			req := httptest.NewRequest(http.MethodGet, RouteDLQ, http.NoBody)
			req.Header.Set("Authorization", "Bearer "+tok)
			if _, err := policy.Authenticate(req); !errors.Is(err, ErrAuthRequired) {
				t.Errorf("bad token #%d: expected ErrAuthRequired, got %v", i, err)
			}
		}
	})

	t.Run("LiveSSEAndExistingJobChunkFrames", func(t *testing.T) {
		t.Parallel()

		const (
			token  = "tok-live"
			tenant = "tenant-live"
		)
		env := newTestServerEnv(t, "", AuthModeLocalRBAC, tenant+"="+token, "whsec_live", true)
		defer env.Close()

		// Create a scheduled job with chunks, subscribe to live SSE & frame stream, then cancel it to trigger live terminal event!
		client := NewClient(env.httpSrv.URL, token, tenant, env.httpSrv.Client())
		chunkB64 := base64.StdEncoding.EncodeToString([]byte("chunk-data"))
		resp, _, err := client.Submit(t.Context(), "idem-live-sse", &SubmitStreamRequest{
			StreamTopic:   "live.stream",
			TargetURL:     "http://127.0.0.1:9/unused",
			WebhookSecret: "ephemeral-per-req-secret",
			DelayMs:       60000,
			Chunks:        []StreamChunk{{Sequence: 1, PayloadBase64: chunkB64, Final: true}},
		})
		if err != nil {
			t.Fatalf("submit scheduled chunked job: %v", err)
		}

		sseDone := make(chan int, 1)
		go func() {
			count := 0
			_ = client.StreamEvents(t.Context(), resp.Record.ID, "", func(CloudEvent) bool {
				count++
				return true
			})
			sseDone <- count
		}()

		frameDone := make(chan int, 1)
		go func() {
			body := strings.NewReader(fmt.Sprintf(`{"job_id":%q}`, resp.Record.ID))
			req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, env.httpSrv.URL+RouteStream, body)
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set(HeaderTenantID, tenant)
			r, doErr := env.httpSrv.Client().Do(req)
			if doErr != nil {
				frameDone <- 0
				return
			}
			defer func() { _ = r.Body.Close() }()
			n := 0
			for {
				if _, decErr := DecodeGRPCFrame(r.Body, MaxPayloadBytes); decErr != nil {
					break
				}
				n++
			}
			frameDone <- n
		}()

		// Cancel job to emit live terminal event on both SSE and gRPC frame streams.
		if _, err := client.CancelJob(t.Context(), resp.Record.ID); err != nil {
			t.Fatalf("cancel live job: %v", err)
		}

		select {
		case n := <-sseDone:
			if n == 0 {
				t.Error("expected live SSE events before terminal close")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for live SSE stream to finish")
		}

		select {
		case n := <-frameDone:
			if n < 2 {
				t.Errorf("expected chunk + status gRPC frames, got %d", n)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for live gRPC frame stream to finish")
		}
	})
}

func TestStreamingBoundaryValidation(t *testing.T) {
	t.Parallel()
	for _, spec := range []string{"a=one,b=one", "a=one,a=two"} {
		if _, err := NewAuthPolicy(AuthModeLocalRBAC, spec, "", ""); !errors.Is(err, ErrValidation) {
			t.Fatalf("ambiguous tenant config accepted: %v", err)
		}
	}
	req := &SubmitStreamRequest{TenantID: "tenant-a", StreamTopic: "delay", TargetURL: "https://example.com/notify", DelayMs: 1 << 62}
	if _, err := req.NormalizeAndValidate("tenant-a", false); !errors.Is(err, ErrValidation) {
		t.Fatalf("overflowing delay accepted: %v", err)
	}
	for _, raw := range []string{`{} {}`, `{"unexpected":true}`} {
		if err := decodeStreamRequest(strings.NewReader(raw), new(SubmitStreamRequest)); !errors.Is(err, ErrValidation) {
			t.Fatalf("invalid body accepted: %v", err)
		}
	}
	var requests atomic.Int32
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { requests.Add(1); w.WriteHeader(http.StatusOK) }))
	defer receiver.Close()
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, receiver.URL, http.StatusTemporaryRedirect)
	}))
	defer redirect.Close()
	deliverer := NewWebhookDeliverer(true, "fixture", nil, nil)
	rec := newQueuedTestRecord("redirect", redirect.URL, false)
	if _, _, err := deliverer.Deliver(t.Context(), rec, buildCloudEvent(rec, time.Now())); err == nil || requests.Load() != 0 {
		t.Fatalf("cross-origin redirect delivered: err=%v calls=%d", err, requests.Load())
	}
}

func TestStreamingOIDCIssuerAndTenantBinding(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	jwks := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{"kty": "RSA", "use": "sig", "alg": "RS256", "n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()), "e": "AQAB"}}})
	}))
	defer jwks.Close()
	m := new(Module)
	fs := m.Descriptor().FlagSet
	fs.String("api-oidc-jwks-url", jwks.URL, "test verifier")
	if err := fs.Parse([]string{"--" + flagAuthMode + "=oidc", "--" + flagOIDCIssuer + "=" + jwks.URL, "--" + flagOIDCAudience + "=stream-test", "--" + flagStateDir + "=" + t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	if err := m.Provision(gotenberg.NewContext(gotenberg.ParsedFlags{FlagSet: fs}, nil)); err != nil {
		t.Fatal(err)
	}
	defer m.Stop(t.Context())
	m.grpcListenAddr = "0.0.0.0:8888"
	if err := m.Validate(); err == nil {
		t.Fatal("accepted a public plaintext listener")
	}
	m.grpcListenAddr = "127.0.0.1:0"
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		audience, subject, tenant, header string
		want                              error
	}{
		{"stream-test", "member", "tenant-a", "tenant-a", nil},
		{"stream-test", "member", "tenant-a", "tenant-b", ErrForbidden},
		{"other", "member", "tenant-a", "tenant-a", ErrAuthRequired},
		{"stream-test", "", "tenant-a", "tenant-a", ErrAuthRequired},
		{"stream-test", "member", "", "tenant-a", ErrAuthRequired},
	} {
		jwt := signTestRS256JWT(t, key, map[string]any{"iss": jwks.URL, "aud": tc.audience, "sub": tc.subject, "tenant_id": tc.tenant, "exp": time.Now().Add(time.Hour).Unix()})
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, RouteDLQ, nil)
		r.Header.Set("Authorization", "Bearer "+jwt)
		r.Header.Set(HeaderTenantID, tc.header)
		tenant, err := m.service.auth.Authenticate(r)
		if !errors.Is(err, tc.want) || err == nil && tenant != tc.tenant {
			t.Fatalf("received tenant %q, error %v, want %v", tenant, err, tc.want)
		}
	}
}

func TestOpenCircuitFramesAreDeterministicAndTargetScoped(t *testing.T) {
	t.Parallel()
	svc := &Service{breakers: NewTargetBreakerRegistry(1, CircuitBreakerOpenWindow, CircuitBreakerProbeWindow, nil)}
	now := time.Now().UTC()
	req := &SubmitStreamRequest{TenantID: "tenant-a", StreamTopic: "frames", TargetURL: "https://down.example.com/hook", Payload: json.RawMessage(`{"x":1}`)}
	digest, _, err := CanonicalRequestDigest(req)
	if err != nil {
		t.Fatal(err)
	}
	svc.breakers.RecordFailure(req.TargetURL, now)
	a, offline := svc.streamFrames("a", req, digest, now)
	b, again := svc.streamFrames("b", req, digest, now.Add(time.Second))
	if !offline || !again || len(a) != 1 || len(b) != 1 || a[0].Status != string(JobStatusDegradedFallback) || a[0].StreamID != b[0].StreamID || !a[0].Timestamp.Equal(b[0].Timestamp) {
		t.Fatal("inconsistent offline frame")
	}
	req.TargetURL = "https://up.example.com/hook"
	if _, offline := svc.streamFrames("live", req, digest, now); offline {
		t.Fatal("unrelated target used fallback")
	}
}
