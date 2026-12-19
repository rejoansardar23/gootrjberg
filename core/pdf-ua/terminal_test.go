package pdfua

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/labstack/echo/v5"
)

// Reproduce the gap between committing a terminal state and notifying the broker.
func TestCommittedResultEndsProgressStream(t *testing.T) {
	for _, outcome := range []AnalysisStatus{StatusCompleted, StatusFailed, StatusDegradedFallback} {
		t.Run(string(outcome), func(t *testing.T) {
			svc := &Service{broker: NewEventBroker(4)}
			rec := &StateRecord{ID: "invoice", StepCount: 4, Status: StatusScoring, UpdatedAt: time.Now().UTC(), TenantID: "tenant-a"}
			svc.broker.Publish(rec.ID, buildCloudEvent(rec, 80), false)
			rec.Status = outcome
			rec.StepCount++
			rec.AuditChecksum = "final"
			check := func(last string, expected int) {
				t.Helper()
				w := httptest.NewRecorder()
				req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, apiBasePath+"/invoice/events", nil)
				req.Header.Set("Last-Event-ID", last)
				if err := svc.streamEvents(echo.New().NewContext(req, w), rec); err != nil {
					t.Fatal(err)
				}
				var events []CloudEvent
				if err := parseSSEStream(w.Body, last, func(ev CloudEvent) error { events = append(events, ev); return nil }); err != nil {
					t.Fatal(err)
				}
				if len(events) != expected {
					t.Errorf("after %q got %d events, want %d", last, len(events), expected)
					return
				}
				if expected == 0 {
					return
				}
				final := events[expected-1]
				if final.ID != "invoice-5" || final.Status != outcome || final.Progress != 100 || final.AuditChecksum != "final" {
					t.Errorf("wrong terminal receipt %+v", final)
				}
				if expected == 2 && events[0].ID != "invoice-4" {
					t.Error("dropped the scoring event")
				}
			}
			check("", 2)
			check("invoice-4", 1)
			check("invoice-5", 0)
			svc.broker.Publish(rec.ID, buildCloudEvent(rec, 100), true)
			check("", 2)
			check("invoice-5", 0)
			svc.broker = NewEventBroker(4)
			check("", 1)
			check("invoice-5", 0)
		})
	}
}
