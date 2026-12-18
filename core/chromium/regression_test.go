package chromium

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"
)

// The caller remains live after the renderer runs out of time.
func TestRenderDeadlineFallback(t *testing.T) {
	backend := &fakeRenderBackend{renderFn: func(ctx context.Context, _ *slog.Logger, _ *RenderRequest) ([]byte, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	cfg := DefaultResilientAdapterConfig()
	cfg.EnableFallback = true
	cfg.MediaPDFTimeout = 2 * time.Second
	a := NewResilientAdapter(backend, slog.New(slog.DiscardHandler), cfg)
	req := &RenderRequest{SourceType: "html", HTML: "<p>receipt</p>", PDFProfile: PDFProfilePDFA2b, SchemaVersion: SchemaVersionV2}
	ctx, cancel := context.WithTimeout(t.Context(), cfg.MediaPDFTimeout+5*time.Second)
	defer cancel()
	start := time.Now()
	pdf, fallback, err := a.RenderForJob(ctx, "review-3", req, "diag")
	if ctx.Err() != nil {
		t.Fatal("caller timed out during test")
	}
	if err != nil || !fallback || len(pdf) == 0 {
		t.Fatalf("renderer budget %v, caller active, elapsed %v, fallback=%t, bytes=%d, deadline error=%t, err=%v", cfg.MediaPDFTimeout, time.Since(start), fallback, len(pdf), errors.Is(err, context.DeadlineExceeded), err)
	}
	assertValidPDFA2b(t, pdf)
}
