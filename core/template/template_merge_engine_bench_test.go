package template

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func setupBenchGovernance(b *testing.B) (*GovernanceEngine, *VerifyCheckRequest) {
	b.Helper()

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		b.Fatalf("generate Ed25519 key: %v", err)
	}
	keys := NewKeyRegistry()
	if err := keys.RegisterKey(TrustedKey{
		KeyID:           "bench-k1",
		TenantID:        testTenantA,
		PublicKeyBase64: base64.StdEncoding.EncodeToString(pub),
	}); err != nil {
		b.Fatalf("register key: %v", err)
	}

	gov := NewGovernanceEngine(keys, NewPolicyRegistry(), NewVerificationCache(MaxVerifyCacheEntries, DefaultVerifyCacheTTL))
	manifest := makeTestManifest(testTenantA, "tmpl-bench-01", 2)
	cloned := *manifest
	cloned.SignatureKeyID = "bench-k1"
	cloned.SignatureBase64 = ""
	digest, sig, err := SignManifestEd25519(priv, &cloned)
	if err != nil {
		b.Fatalf("sign manifest: %v", err)
	}

	req := &VerifyCheckRequest{
		SchemaVersion:   SchemaVersionV2,
		TenantID:        testTenantA,
		TemplateID:      cloned.TemplateID,
		ManifestSHA256:  digest,
		SourcesCount:    2,
		TotalBytes:      1024,
		Metadata:        cloned.Metadata,
		Variables:       cloned.Variables,
		SignatureKeyID:  "bench-k1",
		SignatureBase64: sig,
	}
	return gov, req
}

func BenchmarkVerifyCheckCached(b *testing.B) {
	ctx := b.Context()
	gov, req := setupBenchGovernance(b)

	// Warm the cache.
	resp, err := gov.VerifyCheck(ctx, req)
	if err != nil || !resp.Allowed {
		b.Fatalf("warm VerifyCheck failed: %+v, err=%v", resp, err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		r, err := gov.VerifyCheck(ctx, req)
		if err != nil || !r.Allowed || !r.CacheHit {
			b.Fatalf("cached VerifyCheck failed: %+v, err=%v", r, err)
		}
	}
}

func BenchmarkVerifyCheckCold(b *testing.B) {
	ctx := b.Context()
	gov, req := setupBenchGovernance(b)
	req.BypassCache = true

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		r, err := gov.VerifyCheck(ctx, req)
		if err != nil || !r.Allowed || r.CacheHit {
			b.Fatalf("cold VerifyCheck failed: %+v, err=%v", r, err)
		}
	}
}

func BenchmarkDeterministicFallbackMerge(b *testing.B) {
	ctx := b.Context()
	fallback := NewLithoFallbackMerger()
	pdfs := [][]byte{
		BuildMinimalValidPDF("Bench 1", []string{"Line A", "Line B"}),
		BuildMinimalValidPDF("Bench 2", []string{"Line C", "Line D"}),
		BuildMinimalValidPDF("Bench 3", []string{"Line E", "Line F"}),
	}
	meta := map[string]string{"title": "Bench Merged", "author": "Signet"}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		merged, pages, err := fallback.MergePDFs(ctx, pdfs, nil, meta)
		if err != nil || pages != 3 || len(merged) == 0 {
			b.Fatalf("fallback merge failed: pages=%d err=%v", pages, err)
		}
	}
}

func BenchmarkAuditChainVerify(b *testing.B) {
	now := time.Now().UTC()
	rec := &StateRecord{
		ID:            "bench-rec-01",
		Entity:        EntityName,
		TenantID:      testTenantA,
		PayloadSHA256: strings.Repeat("a", 64),
		CreatedAt:     now,
	}
	_ = TransitionState(rec, JobStatusQueued, "accepted", now)
	_ = TransitionState(rec, JobStatusVerifying, "verifying", now.Add(time.Millisecond))
	_ = TransitionState(rec, JobStatusMerging, "merging", now.Add(2*time.Millisecond))
	_ = TransitionState(rec, JobStatusCompleted, "completed", now.Add(3*time.Millisecond))

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := VerifyAuditChain(rec); err != nil {
			b.Fatalf("VerifyAuditChain failed: %v", err)
		}
	}
}

func BenchmarkGRPCCheckPolicyAndSignature(b *testing.B) {
	ctx := b.Context()
	gov, req := setupBenchGovernance(b)

	auth, err := NewAuthPolicy(AuthModeLocalRBAC, []RBACTokenConfig{
		{Token: testTokenARead, TenantID: testTenantA, Roles: []string{RoleRenderRead}},
	}, nil)
	if err != nil {
		b.Fatal(err)
	}
	svc, err := NewService(ServiceConfig{
		Auth:       auth,
		Governance: gov,
		Logger:     slog.New(slog.DiscardHandler),
	})
	if err != nil {
		b.Fatal(err)
	}
	addr, err := svc.StartGRPCServer("127.0.0.1:0")
	if err != nil {
		b.Fatal(err)
	}
	defer svc.StopGRPCServer(context.Background())

	gc, err := NewGRPCCheckClient(addr.String(), testTokenARead, testTenantA)
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = gc.Close() }()

	// Warm the cache.
	if resp, err := gc.CheckPolicyAndSignature(ctx, req); err != nil || !resp.Allowed {
		b.Fatalf("warm gRPC check failed: %+v, err=%v", resp, err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		r, err := gc.CheckPolicyAndSignature(ctx, req)
		if err != nil || !r.Allowed {
			b.Fatalf("gRPC CheckPolicyAndSignature failed: %+v, err=%v", r, err)
		}
	}
}
