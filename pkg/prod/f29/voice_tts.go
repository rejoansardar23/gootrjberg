// Package f29 implements the production Gootrjberg feature module.
package f29

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

const (
	// TableName is the durable SQL table for R01-F29 multilingual TTS & voice command sessions.
	TableName = "gootrjberg_audio_media_sessions_f29"
	// EventType is the CloudEvents v1.0 type for R01-F29.
	EventType = "com.signet.r01.r02_multilingual_tts_r10_voice_command_mode.v1"
	// EventSource is the CloudEvents v1.0 source URI for R01-F29.
	EventSource = "/api/v2/gootrjberg/voice-tts"
	// FeatureID identifies Feature 29.
	FeatureID = "R01-F29"

	defaultCodec       = "opus_24khz"
	maxTextChars       = 4000
	statusStreamed     = "streamed"
	statusDegradedText = "degraded_text_fallback"
)

var validCodecs = map[string]bool{
	"pcm_16khz":  true,
	"opus_24khz": true,
	"wav":        true,
}

var validVoiceCommands = map[string]bool{
	"render_pdf":    true,
	"summarize":     true,
	"export_report": true,
	"status":        true,
}

// CreateRequest validates a multilingual TTS & voice command session creation payload.
type CreateRequest struct {
	Text         string `json:"text"`
	Locale       string `json:"locale"`
	Codec        string `json:"codec,omitempty"`
	VoiceCommand string `json:"voice_command,omitempty"`
}

// UpdateRequest updates a TTS/voice session with optimistic version locking.
type UpdateRequest struct {
	ExpectedVersion int64  `json:"expected_version"`
	Text            string `json:"text,omitempty"`
	Locale          string `json:"locale,omitempty"`
	Codec           string `json:"codec,omitempty"`
	VoiceCommand    string `json:"voice_command,omitempty"`
}

// Record is persisted in gootrjberg_audio_media_sessions_f29.
type Record struct {
	ID           string    `json:"id"`
	TenantID     string    `json:"tenant_id"`
	ActorID      string    `json:"actor_id"`
	Version      int64     `json:"version"`
	Text         string    `json:"text"`
	Locale       string    `json:"locale"`
	Codec        string    `json:"codec"`
	VoiceCommand string    `json:"voice_command,omitempty"`
	VADSegments  int       `json:"vad_segments"`
	ChunkDigests []string  `json:"chunk_digests"`
	TTFAMs       int64     `json:"ttfa_ms"`
	DegradedMode bool      `json:"degraded_mode"`
	Status       string    `json:"status"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// Handler serves R01-F29 Multilingual TTS & Voice Command Mode routes.
type Handler struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
}

// NewHandler wires R01-F29 to durable storage, auth guard, resilience, and SSE ring.
func NewHandler(store *db.DurableStore, guard *auth.Guard, res *prodruntime.TenantResilience, events *prodruntime.EventRing) *Handler {
	return &Handler{store: store, guard: guard, res: res, events: events}
}

func newSecureID(prefix string) string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return prefix + "-" + hex.EncodeToString(b[:])
}

func isValidLocale(loc string) bool {
	if loc == "" || len(loc) > 32 || strings.ContainsAny(loc, " \t\r\n/\\") {
		return false
	}
	parts := strings.Split(loc, "-")
	if len(parts) < 1 || len(parts) > 3 {
		return false
	}
	for _, part := range parts {
		if len(part) < 2 || len(part) > 8 {
			return false
		}
		for _, r := range part {
			isLetter := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
			isDigit := r >= '0' && r <= '9'
			if !isLetter && !isDigit {
				return false
			}
		}
	}
	return true
}

func segmentByVAD(text string) []string {
	segments := make([]string, 0, 4)
	var cur strings.Builder
	flush := func() {
		s := strings.TrimSpace(cur.String())
		if s != "" {
			segments = append(segments, s)
		}
		cur.Reset()
	}
	for _, r := range text {
		cur.WriteRune(r)
		switch r {
		case '.', '!', '?', ';', ':', ',', '\n', '।', '。', '！', '？', '،', '؛':
			flush()
		}
	}
	flush()
	if len(segments) == 0 {
		segments = append(segments, strings.TrimSpace(text))
	}
	return segments
}

func synthesizeChunks(tenantID, locale, codec, voiceCmd string, segments []string, degraded bool) []string {
	if degraded {
		return []string{}
	}
	digests := make([]string, 0, len(segments))
	for _, seg := range segments {
		raw := tenantID + "|" + locale + "|" + codec + "|" + voiceCmd + "|" + seg
		sum := sha256.Sum256([]byte(raw))
		digests = append(digests, hex.EncodeToString(sum[:]))
	}
	return digests
}

func isDegraded(res *prodruntime.TenantResilience, tenantID string) bool {
	return res != nil && (res.IsDegraded(tenantID) || res.IsCircuitOpen(tenantID))
}

func statusForMode(degraded bool) string {
	if degraded {
		return statusDegradedText
	}
	return statusStreamed
}

// ServeCreate creates a multilingual TTS & voice command session with chunk digests and VAD segmentation.
func (h *Handler) ServeCreate(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	start := time.Now()
	p, gErr := h.guard.Authenticate(r.Context(), r, "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	if !h.res.AllowRate(p.TenantID) {
		prodruntime.WriteError(w, http.StatusTooManyRequests, "RATE_LIMITED", "tenant rate limit exceeded")
		return
	}

	var req CreateRequest
	rawBody, err := prodruntime.DecodeStrictJSON(r.Body, 1<<20, &req)
	if err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_PAYLOAD", err.Error())
		return
	}

	text := strings.TrimSpace(req.Text)
	if text == "" {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_TEXT", "text is required and must be non-empty")
		return
	}
	if utf8.RuneCountInString(text) > maxTextChars {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_TEXT", "text must not exceed 4000 characters")
		return
	}

	locale := strings.TrimSpace(req.Locale)
	if !isValidLocale(locale) {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_LOCALE", "locale is required and must be a valid BCP-47 tag (e.g. en-US, hi-IN, ar-SA)")
		return
	}

	codec := strings.ToLower(strings.TrimSpace(req.Codec))
	if codec == "" {
		codec = defaultCodec
	}
	if !validCodecs[codec] {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_CODEC", "codec must be pcm_16khz, opus_24khz, or wav")
		return
	}

	voiceCmd := strings.ToLower(strings.TrimSpace(req.VoiceCommand))
	if voiceCmd != "" && !validVoiceCommands[voiceCmd] {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_VOICE_COMMAND", "voice_command must be render_pdf, summarize, export_report, or status")
		return
	}

	idemKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	reqHash := prodruntime.ComputeRequestHash(rawBody)
	if idemKey != "" {
		existing, err := h.store.CheckIdempotency(r.Context(), p.TenantID, FeatureID, idemKey, reqHash)
		if err != nil {
			if errors.Is(err, db.ErrConflict) {
				prodruntime.WriteError(w, http.StatusConflict, "IDEMPOTENCY_CONFLICT", err.Error())
				return
			}
			prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
			return
		}
		if existing != nil {
			prodruntime.WriteJSONReplay(w, http.StatusOK, existing.ResponseJSON)
			return
		}
	}

	segments := segmentByVAD(text)
	degraded := isDegraded(h.res, p.TenantID)
	digests := synthesizeChunks(p.TenantID, locale, codec, voiceCmd, segments, degraded)
	id := newSecureID("f29")
	now := time.Now().UTC()

	rec := Record{
		ID:           id,
		TenantID:     p.TenantID,
		ActorID:      p.ActorID,
		Version:      1,
		Text:         text,
		Locale:       locale,
		Codec:        codec,
		VoiceCommand: voiceCmd,
		VADSegments:  len(segments),
		ChunkDigests: digests,
		TTFAMs:       time.Since(start).Milliseconds(),
		DegradedMode: degraded,
		Status:       statusForMode(degraded),
		CreatedAt:    now,
		UpdatedAt:    now,
	}

	row, err := h.store.CreateRow(r.Context(), TableName, p.TenantID, id, rec)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "PERSIST_FAILED", err.Error())
		return
	}
	rec.Version = row.Version

	units := int64(len(segments))
	_ = h.store.AppendUsage(r.Context(), db.UsageLedgerEntry{
		EntryID:    newSecureID("use"),
		TenantID:   p.TenantID,
		FeatureID:  FeatureID,
		ActorID:    p.ActorID,
		Units:      units,
		CostMicros: units * 25,
		TraceID:    id,
		CreatedAt:  now,
	})

	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent(newSecureID("ev"), EventSource, EventType, id, p.TenantID, map[string]any{
		"id":            rec.ID,
		"locale":        rec.Locale,
		"codec":         rec.Codec,
		"voice_command": rec.VoiceCommand,
		"vad_segments":  rec.VADSegments,
		"chunk_count":   len(rec.ChunkDigests),
		"degraded_mode": rec.DegradedMode,
		"status":        rec.Status,
		"ttfa_ms":       rec.TTFAMs,
		"version":       rec.Version,
	}))

	respBytes, _ := json.Marshal(rec)
	if idemKey != "" {
		_ = h.store.SaveIdempotency(r.Context(), db.IdempotencyRecord{
			TenantID:     p.TenantID,
			Scope:        FeatureID,
			Key:          idemKey,
			RequestHash:  reqHash,
			StatusCode:   http.StatusCreated,
			ResponseJSON: respBytes,
			CreatedAt:    now,
		})
	}
	prodruntime.WriteJSON(w, http.StatusCreated, rec)
}

// ServeList lists tenant-scoped multilingual TTS & voice command sessions.
func (h *Handler) ServeList(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	p, gErr := h.guard.Authenticate(r.Context(), r, "viewer", "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	rows, err := h.store.ListRows(r.Context(), TableName, p.TenantID)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "LIST_FAILED", err.Error())
		return
	}
	items := make([]Record, 0, len(rows))
	for _, row := range rows {
		var rec Record
		if json.Unmarshal(row.Payload, &rec) == nil {
			rec.Version = row.Version
			items = append(items, rec)
		}
	}
	units, cost := h.store.TotalUsage(r.Context(), p.TenantID, FeatureID)
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{
		"feature_id":        FeatureID,
		"tenant_id":         p.TenantID,
		"count":             len(items),
		"total_units":       units,
		"total_cost_micros": cost,
		"items":             items,
	})
}

// ServeGet returns a single tenant-scoped multilingual TTS & voice command session.
func (h *Handler) ServeGet(w http.ResponseWriter, r *http.Request, id string) {
	w.Header().Set("Cache-Control", "no-store")
	p, gErr := h.guard.Authenticate(r.Context(), r, "viewer", "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	row, err := h.store.GetRow(r.Context(), TableName, p.TenantID, id)
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "voice tts session not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "GET_FAILED", err.Error())
		return
	}
	var rec Record
	_ = json.Unmarshal(row.Payload, &rec)
	rec.Version = row.Version
	prodruntime.WriteJSON(w, http.StatusOK, rec)
}

// ServeUpdate updates a multilingual TTS & voice command session under optimistic locking.
func (h *Handler) ServeUpdate(w http.ResponseWriter, r *http.Request, id string) {
	w.Header().Set("Cache-Control", "no-store")
	start := time.Now()
	p, gErr := h.guard.Authenticate(r.Context(), r, "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}

	var req UpdateRequest
	if _, err := prodruntime.DecodeStrictJSON(r.Body, 1<<20, &req); err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_PAYLOAD", err.Error())
		return
	}
	if req.ExpectedVersion < 1 {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_FAILED", "expected_version must be >= 1")
		return
	}

	existing, err := h.store.GetRow(r.Context(), TableName, p.TenantID, id)
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "voice tts session not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "GET_FAILED", err.Error())
		return
	}

	var rec Record
	_ = json.Unmarshal(existing.Payload, &rec)

	if req.Text != "" {
		text := strings.TrimSpace(req.Text)
		if text == "" || utf8.RuneCountInString(text) > maxTextChars {
			prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_TEXT", "text must be non-empty and not exceed 4000 characters")
			return
		}
		rec.Text = text
	}
	if req.Locale != "" {
		locale := strings.TrimSpace(req.Locale)
		if !isValidLocale(locale) {
			prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_LOCALE", "locale must be a valid BCP-47 tag")
			return
		}
		rec.Locale = locale
	}
	if req.Codec != "" {
		codec := strings.ToLower(strings.TrimSpace(req.Codec))
		if !validCodecs[codec] {
			prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_CODEC", "codec must be pcm_16khz, opus_24khz, or wav")
			return
		}
		rec.Codec = codec
	}
	if req.VoiceCommand != "" {
		voiceCmd := strings.ToLower(strings.TrimSpace(req.VoiceCommand))
		if !validVoiceCommands[voiceCmd] {
			prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_VOICE_COMMAND", "voice_command must be render_pdf, summarize, export_report, or status")
			return
		}
		rec.VoiceCommand = voiceCmd
	}

	segments := segmentByVAD(rec.Text)
	degraded := isDegraded(h.res, p.TenantID)
	rec.VADSegments = len(segments)
	rec.ChunkDigests = synthesizeChunks(p.TenantID, rec.Locale, rec.Codec, rec.VoiceCommand, segments, degraded)
	rec.DegradedMode = degraded
	rec.Status = statusForMode(degraded)
	rec.TTFAMs = time.Since(start).Milliseconds()
	rec.UpdatedAt = time.Now().UTC()

	updated, err := h.store.UpdateRow(r.Context(), TableName, p.TenantID, id, req.ExpectedVersion, rec)
	if errors.Is(err, db.ErrConflict) {
		prodruntime.WriteError(w, http.StatusConflict, "VERSION_CONFLICT", err.Error())
		return
	}
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "voice tts session not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "UPDATE_FAILED", err.Error())
		return
	}
	rec.Version = updated.Version

	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent(newSecureID("ev"), EventSource, EventType, id, p.TenantID, map[string]any{
		"id":            rec.ID,
		"locale":        rec.Locale,
		"codec":         rec.Codec,
		"voice_command": rec.VoiceCommand,
		"vad_segments":  rec.VADSegments,
		"chunk_count":   len(rec.ChunkDigests),
		"degraded_mode": rec.DegradedMode,
		"status":        rec.Status,
		"ttfa_ms":       rec.TTFAMs,
		"version":       rec.Version,
	}))
	prodruntime.WriteJSON(w, http.StatusOK, rec)
}

// ServeDelete soft-deletes a multilingual TTS & voice command session without refunding usage.
func (h *Handler) ServeDelete(w http.ResponseWriter, r *http.Request, id string) {
	w.Header().Set("Cache-Control", "no-store")
	p, gErr := h.guard.Authenticate(r.Context(), r, "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	if err := h.store.SoftDeleteRow(r.Context(), TableName, p.TenantID, id); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "voice tts session not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "DELETE_FAILED", err.Error())
		return
	}
	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent(newSecureID("ev"), EventSource, EventType, id, p.TenantID, map[string]any{"id": id, "deleted": true}))
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{"id": id, "deleted": true})
}

// ServeEvents streams tenant-scoped CloudEvents v1.0 TTS & voice command events over SSE.
func (h *Handler) ServeEvents(w http.ResponseWriter, r *http.Request, id string) {
	w.Header().Set("Cache-Control", "no-store")
	p, gErr := h.guard.Authenticate(r.Context(), r, "viewer", "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	if _, err := h.store.GetRow(r.Context(), TableName, p.TenantID, id); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "voice tts session not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "GET_FAILED", err.Error())
		return
	}
	evs := h.events.List(p.TenantID, id, strings.TrimSpace(r.Header.Get("Last-Event-ID")))
	prodruntime.WriteSSE(w, evs)
}
