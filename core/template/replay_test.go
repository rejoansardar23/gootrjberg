package template

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"testing"
)

func TestRejectedMergeDoesNotPoisonRetry(t *testing.T) {
	h := newTestHarness(t, func(cfg *ServiceConfig, _ *ResilientMergerConfig) { cfg.MaxConcurrency = 1 })
	req := makeTestManifest(testTenantA, "retry-after-busy", 1)
	submit := func() (*CreateMergeResponse, error) {
		return h.clientA.SubmitSignedMerge(t.Context(), req, h.keyIDA, h.privA, "retry-busy")
	}
	h.service.sem <- struct{}{}
	_, err := submit()
	<-h.service.sem
	var api *APIError
	if !errors.As(err, &api) || api.StatusCode != http.StatusTooManyRequests || api.RetryAfter == "" {
		t.Fatalf("expected retryable 429: %v", err)
	}
	got, err := submit()
	if err != nil || got.Record.Status != JobStatusCompleted || got.IdempotencyReplayed {
		t.Fatalf("retry failed or replayed a rejection: %+v, %v", got, err)
	}
	h.service.sem <- struct{}{}
	again, err := submit()
	<-h.service.sem
	if err != nil || !again.IdempotencyReplayed || again.Record.ID != got.Record.ID {
		t.Fatalf("cannot replay completed merge under load: %v", err)
	}
}

func TestFailedMergeReplayPreserves503(t *testing.T) {
	h := newTestHarness(t, func(_ *ServiceConfig, cfg *ResilientMergerConfig) { cfg.MaxRetries = 1; cfg.EnableFallback = false })
	h.primary.failCount = -1
	h.primary.err = errors.New("backend unreachable")
	req := makeTestManifest(testTenantA, "failed-job", 1)
	for i := range 2 {
		_, err := h.clientA.SubmitSignedMerge(t.Context(), req, h.keyIDA, h.privA, "failed-key")
		var api *APIError
		if !errors.As(err, &api) || api.StatusCode != http.StatusServiceUnavailable || api.RetryAfter == "" {
			t.Fatalf("attempt %d did not preserve failed outcome: %v", i, err)
		}
	}
}

func TestTemplateArtifactSubstitutionAcrossRestart(t *testing.T) {
	h := newTestHarness(t)
	got, err := h.clientA.SubmitSignedMerge(t.Context(), makeTestManifest(testTenantA, "signed-original", 1), h.keyIDA, h.privA, "artifact-key")
	if err != nil {
		t.Fatal(err)
	}
	alternate := BuildMinimalValidPDF("Other", []string{"Replacement"})
	if err := h.service.store.SaveArtifact(got.Record.ID, alternate); !errors.Is(err, ErrAuditTampered) {
		t.Errorf("accepted artifact substitution: %v", err)
	}
	data, err := os.ReadFile(h.stateFile)
	if err != nil {
		t.Fatal(err)
	}
	var snap persistedStateSnapshot
	if err := json.Unmarshal(data, &snap); err != nil {
		t.Fatal(err)
	}
	snap.Artifacts[got.Record.ID] = alternate
	snap.Records[0].ArtifactSHA256 = fmt.Sprintf("%x", sha256.Sum256(alternate))
	snap.Records[0].ArtifactSizeBytes = int64(len(alternate))
	data, err = json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(h.stateFile, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewStateStore(h.stateFile, MaxStateRecords); !errors.Is(err, ErrAuditTampered) {
		t.Fatalf("substituted PDF and checksum survived restart: %v", err)
	}
}
