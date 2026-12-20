package pdfua

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestOnlyValidProviderResponsesCountAsHybrid(t *testing.T) {
	var reply atomic.Value
	var calls atomic.Int32
	router := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		raw, err := io.ReadAll(r.Body)
		if err != nil || r.Header.Get("Authorization") != "Bearer fixture" || !bytes.Contains(raw, []byte("findings_summary")) ||
			bytes.Contains(raw, []byte("%PDF-")) || bytes.Contains(raw, []byte("JVBER")) {
			t.Error("router must receive authenticated summaries without PDF contents")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, reply.Load().(string))
	}))
	defer router.Close()
	opts := AnalysisOptions{UseR38Router: true}
	logger := slog.New(slog.DiscardHandler)
	doc := untaggedMinimalPDF()
	client := NewHTTPR38Client(router.URL, "fixture", true, time.Second, time.Second)
	a := NewResilientAdapter(client, nil, true, time.Second, logger)
	defer a.Close()
	reply.Store(`{"model_id":"fixture","summary":"valid result","calibrated_boost":0.2}`)
	valid, _, degraded, err := a.Analyze(t.Context(), logger, doc, opts)
	if err != nil || degraded || valid.ModelSource != "r38-hybrid" {
		t.Fatalf("valid provider response rejected: %v", err)
	}
	for _, input := range []string{`null`, `{}`, `{"error":"busy"}`, `{"model_id":" " , "summary":"bad"}`, `{"model_id":"fixture","summary":" "}`} {
		reply.Store(input)
		report, _, degraded, err := a.Analyze(t.Context(), logger, doc, opts)
		if err != nil || !degraded || report == nil || report.ModelSource != "heuristic-offline" {
			t.Errorf("unusable response %q counted as success: degraded=%t err=%v", input, degraded, err)
		}
	}
	if a.CircuitBreaker().State() != CircuitOpen || calls.Load() != 6 {
		t.Fatalf("unusable responses did not open breaker, calls=%d", calls.Load())
	}
	strict := NewResilientAdapter(client, nil, false, time.Second, logger)
	defer strict.Close()
	_, _, _, err = strict.Analyze(t.Context(), logger, doc, opts)
	var unavailable *ProviderUnavailableError
	if !errors.As(err, &unavailable) || !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("strict mode suppressed malformed response: %v", err)
	}
}

func TestRequestedRouterMissing(t *testing.T) {
	for _, fallback := range []bool{true, false} {
		a := NewResilientAdapter(nil, nil, fallback, time.Second, slog.New(slog.DiscardHandler))
		plain, _, degraded, err := a.Analyze(t.Context(), nil, untaggedMinimalPDF(), AnalysisOptions{})
		if err != nil || degraded || plain.ModelSource != "heuristic-offline" {
			t.Fatalf("ordinary offline mode failed: %v", err)
		}
		out, _, degraded, err := a.Analyze(t.Context(), nil, untaggedMinimalPDF(), AnalysisOptions{UseR38Router: true})
		a.Close()
		var unavailable *ProviderUnavailableError
		if fallback && (err != nil || !degraded || out == nil || out.ModelSource != "heuristic-offline") || !fallback && (!errors.As(err, &unavailable) || out != nil) {
			t.Errorf("router unavailable, fallback=%t: degraded=%v, error=%v", fallback, degraded, err)
		}
	}
}
