// Package runtime provides shared cryptography, strict JSON decoding, DAG validation, resilience, and SSE helpers.
package runtime

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

// CloudEvent represents a CloudEvents v1.0 structured envelope.
type CloudEvent struct {
	SpecVersion string         `json:"specversion"`
	ID          string         `json:"id"`
	Source      string         `json:"source"`
	Type        string         `json:"type"`
	Subject     string         `json:"subject,omitempty"`
	Time        string         `json:"time"`
	TenantID    string         `json:"tenantid"`
	Data        map[string]any `json:"data"`
}

// NewCloudEvent builds a deterministic CloudEvents v1.0 envelope.
func NewCloudEvent(id, source, eventType, subject, tenantID string, data map[string]any) CloudEvent {
	return CloudEvent{
		SpecVersion: "1.0",
		ID:          id,
		Source:      source,
		Type:        eventType,
		Subject:     subject,
		Time:        time.Now().UTC().Format(time.RFC3339Nano),
		TenantID:    tenantID,
		Data:        data,
	}
}

// ComputeRequestHash computes a canonical SHA-256 hex digest for idempotency checks.
func ComputeRequestHash(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// SignHMACSHA256 computes a hex HMAC-SHA256 signature.
func SignHMACSHA256(secret, payload []byte) string {
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write(payload)
	return hex.EncodeToString(mac.Sum(nil))
}

// EncryptAES256GCM encrypts plaintext using a 32-byte key derived via SHA-256 from secret.
func EncryptAES256GCM(secret, plaintext []byte) (string, error) {
	key := sha256.Sum256(secret)
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return "", fmt.Errorf("aes cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", fmt.Errorf("aes gcm: %w", err)
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", fmt.Errorf("generate gcm nonce: %w", err)
	}
	sealed := gcm.Seal(nonce, nonce, plaintext, nil)
	return base64.StdEncoding.EncodeToString(sealed), nil
}

// DecryptAES256GCM decrypts a base64 AES-256-GCM ciphertext produced by EncryptAES256GCM.
func DecryptAES256GCM(secret []byte, encoded string) ([]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, fmt.Errorf("decode ciphertext: %w", err)
	}
	key := sha256.Sum256(secret)
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, fmt.Errorf("aes cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("aes gcm: %w", err)
	}
	if len(raw) < gcm.NonceSize() {
		return nil, errors.New("ciphertext shorter than nonce")
	}
	nonce, ct := raw[:gcm.NonceSize()], raw[gcm.NonceSize():]
	pt, err := gcm.Open(nil, nonce, ct, nil)
	if err != nil {
		return nil, fmt.Errorf("decrypt gcm: %w", err)
	}
	return pt, nil
}

// DecodeStrictJSON decodes a bounded JSON body rejecting unknown fields and trailing garbage.
func DecodeStrictJSON(r io.Reader, maxBytes int64, dst any) ([]byte, error) {
	if maxBytes <= 0 {
		maxBytes = 1 << 20
	}
	limited := io.LimitReader(r, maxBytes+1)
	raw, err := io.ReadAll(limited)
	if err != nil {
		return nil, fmt.Errorf("read request body: %w", err)
	}
	if int64(len(raw)) > maxBytes {
		return nil, fmt.Errorf("request body exceeds limit of %d bytes", maxBytes)
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, errors.New("request body is empty")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return nil, fmt.Errorf("invalid json payload: %w", err)
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return nil, errors.New("unexpected trailing tokens in json payload")
	}
	return raw, nil
}

// WriteJSON writes a JSON response with Cache-Control: no-store.
func WriteJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

// WriteError writes a structured JSON error envelope with Cache-Control: no-store.
func WriteError(w http.ResponseWriter, status int, code, message string) {
	WriteJSON(w, status, map[string]string{
		"error":   code,
		"code":    code,
		"message": message,
	})
}

// ValidateDAG checks whether a directed graph (node -> dependencies) is acyclic using Kahn's topological sort.
// Returns the deterministic topological order or an error if a cycle exists.
func ValidateDAG(edges map[string][]string) ([]string, error) {
	inDegree := make(map[string]int, len(edges))
	adj := make(map[string][]string, len(edges))
	for node, deps := range edges {
		if _, ok := inDegree[node]; !ok {
			inDegree[node] = 0
		}
		for _, dep := range deps {
			if _, ok := inDegree[dep]; !ok {
				inDegree[dep] = 0
			}
			adj[dep] = append(adj[dep], node)
			inDegree[node]++
		}
	}

	queue := make([]string, 0, len(inDegree))
	for node, deg := range inDegree {
		if deg == 0 {
			queue = append(queue, node)
		}
	}
	sort.Strings(queue)

	order := make([]string, 0, len(inDegree))
	for len(queue) > 0 {
		curr := queue[0]
		queue = queue[1:]
		order = append(order, curr)
		nexts := adj[curr]
		sort.Strings(nexts)
		for _, nxt := range nexts {
			inDegree[nxt]--
			if inDegree[nxt] == 0 {
				queue = append(queue, nxt)
				sort.Strings(queue)
			}
		}
	}

	if len(order) != len(inDegree) {
		return nil, errors.New("cyclic dependency graph detected")
	}
	return order, nil
}

// TenantResilience provides strict per-tenant isolation for degraded-mode sets,
// sliding-window circuit breakers (5 failures / 30s), and adaptive token-bucket rate limiters.
type TenantResilience struct {
	mu          sync.Mutex
	degraded    map[string]bool
	failures    map[string][]time.Time
	openUntil   map[string]time.Time
	buckets     map[string]*tokenBucket
	maxFailures int
	window      time.Duration
	openWindow  time.Duration
	ratePerSec  float64
	burst       float64
}

type tokenBucket struct {
	tokens float64
	last   time.Time
}

// NewTenantResilience creates a per-tenant resilience controller (default 5 failures / 30s).
func NewTenantResilience(ratePerSec, burst float64) *TenantResilience {
	if ratePerSec <= 0 {
		ratePerSec = 50
	}
	if burst <= 0 {
		burst = 100
	}
	return &TenantResilience{
		degraded:    make(map[string]bool),
		failures:    make(map[string][]time.Time),
		openUntil:   make(map[string]time.Time),
		buckets:     make(map[string]*tokenBucket),
		maxFailures: 5,
		window:      30 * time.Second,
		openWindow:  30 * time.Second,
		ratePerSec:  ratePerSec,
		burst:       burst,
	}
}

// AllowRate consumes 1 token from the tenant's adaptive token bucket.
func (r *TenantResilience) AllowRate(tenantID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now().UTC()
	b, ok := r.buckets[tenantID]
	if !ok {
		b = &tokenBucket{tokens: r.burst, last: now}
		r.buckets[tenantID] = b
	}
	elapsed := now.Sub(b.last).Seconds()
	b.tokens += elapsed * r.ratePerSec
	if b.tokens > r.burst {
		b.tokens = r.burst
	}
	b.last = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// RecordFailure records a failure in the tenant's 30s sliding window and trips the circuit at 5 failures.
func (r *TenantResilience) RecordFailure(tenantID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now().UTC()
	cutoff := now.Add(-r.window)
	prev := r.failures[tenantID]
	kept := make([]time.Time, 0, len(prev)+1)
	for _, ts := range prev {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	kept = append(kept, now)
	r.failures[tenantID] = kept
	if len(kept) >= r.maxFailures {
		r.openUntil[tenantID] = now.Add(r.openWindow)
		r.degraded[tenantID] = true
		return true
	}
	return false
}

// RecordSuccess clears failure history and exits degraded mode for the tenant.
func (r *TenantResilience) RecordSuccess(tenantID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.failures, tenantID)
	delete(r.openUntil, tenantID)
	delete(r.degraded, tenantID)
}

// IsCircuitOpen returns true if the tenant's circuit breaker is currently open.
func (r *TenantResilience) IsCircuitOpen(tenantID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	until, ok := r.openUntil[tenantID]
	if !ok {
		return false
	}
	if time.Now().UTC().After(until) {
		delete(r.openUntil, tenantID)
		return false
	}
	return true
}

// IsDegraded reports whether the specific tenant is in degraded mode (never global singleton).
func (r *TenantResilience) IsDegraded(tenantID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.degraded[tenantID]
}

// SetDegraded explicitly toggles degraded mode for a single tenant.
func (r *TenantResilience) SetDegraded(tenantID string, degraded bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if degraded {
		r.degraded[tenantID] = true
	} else {
		delete(r.degraded, tenantID)
	}
}

// EventRing stores up to 1000 CloudEvents per tenant-scoped stream for non-blocking SSE replay.
type EventRing struct {
	mu      sync.RWMutex
	streams map[string][]CloudEvent
	cap     int
}

// NewEventRing initializes a bounded 1000-event ring broker.
func NewEventRing() *EventRing {
	return &EventRing{
		streams: make(map[string][]CloudEvent),
		cap:     1000,
	}
}

// Publish appends an event to the tenant-scoped stream ring.
func (e *EventRing) Publish(tenantID, streamID string, ev CloudEvent) {
	e.mu.Lock()
	defer e.mu.Unlock()
	key := tenantID + "\x00" + streamID
	e.streams[key] = append(e.streams[key], ev)
	if len(e.streams[key]) > e.cap {
		e.streams[key] = e.streams[key][len(e.streams[key])-e.cap:]
	}
}

// List returns events for a tenant-scoped stream, optionally after lastEventID.
func (e *EventRing) List(tenantID, streamID, lastEventID string) []CloudEvent {
	e.mu.RLock()
	defer e.mu.RUnlock()
	list := e.streams[tenantID+"\x00"+streamID]
	if len(list) == 0 {
		return nil
	}
	start := 0
	if lastEventID != "" {
		for i, ev := range list {
			if ev.ID == lastEventID {
				start = i + 1
				break
			}
		}
	}
	if start >= len(list) {
		return nil
	}
	out := make([]CloudEvent, len(list)-start)
	copy(out, list[start:])
	return out
}

// WriteSSE writes CloudEvents v1.0 frames as text/event-stream.
func WriteSSE(w http.ResponseWriter, events []CloudEvent) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	for _, ev := range events {
		b, err := json.Marshal(ev)
		if err != nil {
			continue
		}
		_, _ = fmt.Fprintf(w, "id: %s\nevent: %s\ndata: %s\n\n", strings.ReplaceAll(ev.ID, "\n", ""), ev.Type, string(b))
	}
}
