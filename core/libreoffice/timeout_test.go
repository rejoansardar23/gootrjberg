package libreoffice

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	litho "github.com/rejoansardar23/vendor-gootenberg-litho/pkg/pdf"

	libreofficeapi "github.com/rejoansardar23/gootrjberg/v9/pkg/modules/libreoffice/api"
)

func TestConverterDeadlineLeavesTimeForSummary(t *testing.T) {
	backend := &stubBackend{convertFn: func(ctx context.Context, _ *slog.Logger, _ *ConvertRequest) ([]byte, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	a := NewResilientAdapter(backend, nil, AdapterConfig{EnableFallback: true, MediaPDFTimeout: 3 * time.Second})
	defer a.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 1500*time.Millisecond)
	defer cancel()
	out, err := a.Convert(ctx, nil, "timeout")
	if err != nil || out == nil || !out.DegradedFallback || out.Attempts != 1 || ctx.Err() != nil {
		t.Fatalf("expected one attempt then a summary while caller still active: err=%v, context=%v, attempts=%d", err, ctx.Err(), backend.calls.Load())
	}
}

func TestFallbackRespectsCancelledCaller(t *testing.T) {
	a := NewResilientAdapter(nil, nil, AdapterConfig{EnableFallback: true})
	defer a.Close()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	res, err := a.handleUnavailable(ctx, nil, "closed", 1, time.Now(), ErrCircuitOpen)
	if res != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("produced output for cancelled request: output=%t, error=%v", res != nil, err)
	}
}

func TestFallbackRetainsDocumentOrderAndLongNames(t *testing.T) {
	long := strings.Repeat("w", MaxFilenameLen-len(".docx")) + ".docx"
	req := &ConvertRequest{Merge: true, Documents: []DocumentInput{makeValidDoc(long, "original"), makeValidDoc("a.docx", "second")}}
	start := time.Now()
	data, err := GenerateDeterministicFallbackPDF(t.Context(), req, "original")
	elapsed := time.Since(start)
	if err != nil || elapsed >= DefaultFallbackTimeout {
		t.Fatalf("summary failed in %v: %v", elapsed, err)
	}
	t.Logf("summary generated in %v", elapsed)
	reader, err := litho.Open(t.Context(), bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader.Close() }()
	page, err := reader.ExtractText(t.Context(), 1)
	if err != nil || !strings.Contains(page, long) || strings.Index(page, long) >= strings.Index(page, "a.docx") {
		t.Fatalf("missing or reordered document names: %q, %v", page, err)
	}
}

func TestFailedStartupReservesImmediateFallback(t *testing.T) {
	backend := &stubBackend{convertFn: func(context.Context, *slog.Logger, *ConvertRequest) ([]byte, error) {
		return nil, classifyLibreOfficeConversionError("input.docx", errors.Join(libreofficeapi.ErrStartFailed, io.EOF))
	}}
	a := NewResilientAdapter(backend, nil, AdapterConfig{EnableFallback: true, MaxRetries: 3})
	defer a.Close()
	req := &ConvertRequest{Documents: []DocumentInput{makeValidDoc("input.docx", "invoice")}}
	result, err := a.Convert(t.Context(), req, "offline")
	if err != nil || !result.DegradedFallback || result.Attempts != 1 || backend.calls.Load() != 1 || !bytes.HasPrefix(result.PDFBytes, []byte("%PDF-")) {
		t.Fatalf("expected immediate fallback after a failed readiness exchange, attempts=%d, error=%v", backend.calls.Load(), err)
	}
	if isImmediateUnavailableError(classifyLibreOfficeConversionError("bad.docx", libreofficeapi.ErrLoadFailed)) {
		t.Error("bad input must remain a document error")
	}
}
