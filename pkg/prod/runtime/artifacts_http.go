package runtime

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
)

// WriteSafeSSEEvents serializes CloudEvents v1.0 frames into an in-memory buffer and writes them
// as text/event-stream with Cache-Control: no-store and sanitized headers.
func WriteSafeSSEEvents(w http.ResponseWriter, events []CloudEvent) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)

	var buf bytes.Buffer
	for _, ev := range events {
		b, err := json.Marshal(ev)
		if err != nil {
			continue
		}
		cleanID := strings.NewReplacer("\r", "", "\n", "").Replace(ev.ID)
		cleanType := strings.NewReplacer("\r", "", "\n", "").Replace(ev.Type)
		buf.WriteString("id: ")
		buf.WriteString(cleanID)
		buf.WriteString("\nevent: ")
		buf.WriteString(cleanType)
		buf.WriteString("\ndata: ")
		buf.Write(b)
		buf.WriteString("\n\n")
	}
	_, _ = w.Write(buf.Bytes())
}

// ServeArtifactDownload streams a persisted tenant-isolated binary artifact from DurableStore
// with its verified Content-Type, Content-Disposition, X-Artifact-SHA256, and Cache-Control: no-store.
func ServeArtifactDownload(w http.ResponseWriter, store *db.DurableStore, tenantID, feature, id string) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	data, meta, err := store.LoadArtifact(tenantID, feature, id)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		if errors.Is(err, db.ErrNotFound) {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"artifact not found"}`))
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"failed to load artifact"}`))
		return
	}
	w.Header().Set("Content-Type", meta.ContentType)
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, meta.Filename))
	w.Header().Set("X-Artifact-SHA256", meta.SHA256)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

// WriteJSONReplay safely validates and writes a stored idempotent JSON response with nosniff and no-store headers.
func WriteJSONReplay(w http.ResponseWriter, statusCode int, raw json.RawMessage) {
	w.Header().Set("X-Idempotency-Replayed", "true")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "corrupt idempotency payload"})
		return
	}
	w.WriteHeader(statusCode)
	_, _ = w.Write(buf.Bytes())
}
