package signed

import (
	"cmp"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// SigningKey pairs a signing key identifier with its raw HMAC secret bytes.
type SigningKey struct {
	ID     string
	Secret []byte
}

// HMACSigner signs and verifies outbound webhook payloads using HMAC-SHA256
// with key rotation and replay-window enforcement.
type HMACSigner struct {
	primaryID    string
	keys         map[string][]byte
	activeIDs    []string
	replayWindow time.Duration
}

type clockEntry struct {
	Node  string `json:"n"`
	Value uint64 `json:"v"`
}

type attrEntry struct {
	Key   string `json:"k"`
	Value string `json:"v"`
}

type lwwVersion struct {
	lamport  uint64
	nodeID   string
	sequence uint64
	checksum string
}

type snapshotCanonical struct {
	PipelineID     string         `json:"pipeline_id"`
	TenantID       string         `json:"tenant_id"`
	Version        uint64         `json:"version"`
	Lamport        uint64         `json:"lamport"`
	VectorClock    []clockEntry   `json:"vector_clock"`
	Status         PipelineStatus `json:"status"`
	CompactedCount int            `json:"compacted_count"`
	Attributes     []attrEntry    `json:"attributes"`
	CreatedAt      string         `json:"created_at"`
	UpdatedAt      string         `json:"updated_at"`
}

type auditCanonical struct {
	DeliveryBinding      string         `json:"delivery_binding,omitempty"`
	TransitionSHA256     string         `json:"transition_sha256,omitempty"`
	ID                   string         `json:"id"`
	TenantID             string         `json:"tenant_id"`
	IdempotencyKey       string         `json:"idempotency_key"`
	Status               PipelineStatus `json:"status"`
	WebhookURLRedacted   string         `json:"webhook_url_redacted"`
	Method               string         `json:"method"`
	KeyID                string         `json:"key_id"`
	PayloadSHA256        string         `json:"payload_sha256"`
	PrevChecksum         string         `json:"prev_checksum"`
	Lamport              uint64         `json:"lamport"`
	VectorClock          []clockEntry   `json:"vector_clock"`
	StepCount            int            `json:"step_count"`
	DegradedFallbackUsed bool           `json:"degraded_fallback_used"`
}

const signatureVersionPrefix = "v1="

// CloneVectorClock returns an independent copy of vc.
func CloneVectorClock(vc VectorClock) VectorClock {
	out := make(VectorClock, len(vc))
	maps.Copy(out, vc)
	return out
}

// MergeVectorClocks returns the component-wise maximum of a and b without
// mutating either input.
func MergeVectorClocks(a, b VectorClock) VectorClock {
	out := make(VectorClock, max(len(a), len(b)))
	maps.Copy(out, a)
	for k, v := range b {
		if existing, ok := out[k]; !ok || v > existing {
			out[k] = v
		}
	}
	return out
}

// CompareVectorClocks compares causal ordering between a and b, returning -1
// when a strictly precedes b, 1 when a strictly succeeds b, and 0 when a and b
// are equal or concurrent.
func CompareVectorClocks(a, b VectorClock) int {
	less, greater := compareVectorClockFlags(a, b)
	switch {
	case less && !greater:
		return -1
	case greater && !less:
		return 1
	default:
		return 0
	}
}

// AreConcurrent reports whether a and b are causally concurrent.
func AreConcurrent(a, b VectorClock) bool {
	less, greater := compareVectorClockFlags(a, b)
	return less && greater
}

// ReconcileDeltas deterministically orders, deduplicates, and merges incoming
// deltas onto base, returning the updated [CompactedSnapshot] and the ordered
// deduplicated delta slice.
func ReconcileDeltas(base *CompactedSnapshot, incoming []StateDelta) (*CompactedSnapshot, []StateDelta, error) {
	snap := cloneSnapshot(base)

	ordered := make([]StateDelta, len(incoming))
	for i := range incoming {
		ordered[i] = cloneDelta(&incoming[i])
	}
	slices.SortFunc(ordered, compareDeltas)

	deduped := make([]StateDelta, 0, len(ordered))
	for i := range ordered {
		if i > 0 && deltasEqual(&ordered[i-1], &ordered[i]) {
			continue
		}
		deduped = append(deduped, ordered[i])
	}

	baseVer := lwwVersion{lamport: snap.Lamport}
	statusVer := baseVer
	attrVers := make(map[string]lwwVersion, len(snap.Attributes))
	for k := range snap.Attributes {
		attrVers[k] = baseVer
	}

	for i := range deduped {
		d := &deduped[i]
		dVer := lwwVersion{
			lamport:  d.Lamport,
			nodeID:   d.NodeID,
			sequence: d.Sequence,
			checksum: d.Checksum,
		}

		if d.Lamport > snap.Lamport {
			snap.Lamport = d.Lamport
		}
		snap.VectorClock = MergeVectorClocks(snap.VectorClock, d.VectorClock)

		if d.To != "" && compareLWW(dVer, statusVer) >= 0 {
			snap.Status = d.To
			statusVer = dVer
		}

		if len(d.Attributes) > 0 {
			if snap.Attributes == nil {
				snap.Attributes = make(map[string]string, len(d.Attributes))
			}
			for k, v := range d.Attributes {
				cur, exists := attrVers[k]
				if !exists || compareLWW(dVer, cur) >= 0 {
					snap.Attributes[k] = v
					attrVers[k] = dVer
				}
			}
		}

		if !d.Timestamp.IsZero() {
			ts := d.Timestamp.UTC()
			if snap.CreatedAt.IsZero() || ts.Before(snap.CreatedAt) {
				snap.CreatedAt = ts
			}
			if snap.UpdatedAt.IsZero() || ts.After(snap.UpdatedAt) {
				snap.UpdatedAt = ts
			}
		}

		snap.CompactedCount++
		snap.Version++
	}

	snap.SnapshotSHA256 = computeSnapshotSHA256(snap)
	return snap, deduped, nil
}

// CompactSnapshot folds older deltas from rec into a deterministic
// [CompactedSnapshot] and trims rec.Deltas to at most keepRecent entries while
// preserving audit checksum continuity.
func CompactSnapshot(rec *StateRecord, keepRecent int) (*CompactedSnapshot, error) {
	if rec == nil {
		return nil, fmt.Errorf("state record is nil: %w", ErrInvalidSchema)
	}
	if err := VerifyAuditChain(rec); err != nil {
		return nil, fmt.Errorf("verify history before compaction: %w", err)
	}
	if keepRecent < 0 {
		keepRecent = 0
	}
	if keepRecent > MaxDeltaHistory {
		keepRecent = MaxDeltaHistory
	}

	base := cloneSnapshot(rec.Snapshot)
	if base.PipelineID == "" {
		base.PipelineID = rec.ID
	}
	if base.TenantID == "" {
		base.TenantID = rec.TenantID
	}
	if base.Status == "" {
		base.Status = rec.Status
	}
	if base.CreatedAt.IsZero() && !rec.CreatedAt.IsZero() {
		base.CreatedAt = rec.CreatedAt.UTC()
	}
	if base.UpdatedAt.IsZero() && !rec.UpdatedAt.IsZero() {
		base.UpdatedAt = rec.UpdatedAt.UTC()
	}

	var toCompact []StateDelta
	var kept []StateDelta
	if len(rec.Deltas) > keepRecent {
		split := len(rec.Deltas) - keepRecent
		toCompact = rec.Deltas[:split]
		kept = make([]StateDelta, keepRecent)
		for i := range kept {
			kept[i] = cloneDelta(&rec.Deltas[split+i])
		}
	} else {
		kept = rec.Deltas
	}

	unapplied := make([]StateDelta, 0, len(toCompact))
	for i := range toCompact {
		if rec.Snapshot == nil || toCompact[i].Lamport > base.Lamport {
			unapplied = append(unapplied, toCompact[i])
		}
	}

	snap, _, err := ReconcileDeltas(base, unapplied)
	if err != nil {
		return nil, fmt.Errorf("reconcile deltas during compaction: %w", err)
	}
	snap.PipelineID = rec.ID
	snap.TenantID = rec.TenantID
	if snap.Status == "" {
		snap.Status = rec.Status
	}
	if snap.Lamport < rec.Lamport && len(rec.Deltas) == 0 {
		snap.Lamport = rec.Lamport
	}
	snap.VectorClock = MergeVectorClocks(snap.VectorClock, rec.VectorClock)
	snap.SnapshotSHA256 = computeSnapshotSHA256(snap)

	rec.Snapshot = snap
	if len(rec.Deltas) > keepRecent {
		rec.Deltas = kept
	}
	return snap, nil
}

// DeltasSince returns deterministically ordered deltas from rec whose Lamport
// clock is strictly greater than sinceLamport.
func DeltasSince(rec *StateRecord, sinceLamport uint64) []StateDelta {
	if rec == nil || len(rec.Deltas) == 0 {
		return []StateDelta{}
	}
	out := make([]StateDelta, 0, len(rec.Deltas))
	for i := range rec.Deltas {
		if rec.Deltas[i].Lamport > sinceLamport {
			out = append(out, cloneDelta(&rec.Deltas[i]))
		}
	}
	slices.SortFunc(out, compareDeltas)
	return out
}

// CanTransition reports whether moving from the current status to the target
// status is permitted by the signed webhook pipeline state machine.
func CanTransition(from, to PipelineStatus) bool {
	switch from {
	case StatusPending:
		return to == StatusValidated || to == StatusDegradedFallback || to == StatusFailed
	case StatusValidated:
		return to == StatusDelivering || to == StatusReconciling || to == StatusDegradedFallback || to == StatusFailed
	case StatusDelivering:
		return to == StatusDelivered || to == StatusReconciling || to == StatusDegradedFallback || to == StatusFailed
	case StatusReconciling:
		return to == StatusDelivering || to == StatusDelivered || to == StatusDegradedFallback || to == StatusFailed
	case StatusDegradedFallback:
		return to == StatusReconciling || to == StatusDelivering || to == StatusDelivered || to == StatusFailed
	case StatusDelivered, StatusFailed:
		return false
	default:
		return from == "" && to == StatusPending
	}
}

// ComputeAuditChecksum computes the canonical SHA-256 hex digest over the
// tamper-evident audit fields of rec.
func ComputeAuditChecksum(rec *StateRecord) string {
	if rec == nil {
		return ""
	}
	payload := auditCanonical{
		DeliveryBinding:      rec.DeliveryBinding,
		TransitionSHA256:     rec.TransitionSHA256,
		ID:                   rec.ID,
		TenantID:             rec.TenantID,
		IdempotencyKey:       rec.IdempotencyKey,
		Status:               rec.Status,
		WebhookURLRedacted:   rec.WebhookURLRedacted,
		Method:               rec.Method,
		KeyID:                rec.KeyID,
		PayloadSHA256:        rec.PayloadSHA256,
		PrevChecksum:         rec.PrevChecksum,
		Lamport:              rec.Lamport,
		VectorClock:          canonicalVectorClock(rec.VectorClock),
		StepCount:            rec.StepCount,
		DegradedFallbackUsed: rec.DegradedFallbackUsed,
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

// TransitionState validates and applies a state transition to rec, advances
// its Lamport and vector clocks, updates its audit checksum and deterministic
// snapshot, and appends the resulting [StateDelta].
func TransitionState(rec *StateRecord, to PipelineStatus, nodeID, detail string, attrs map[string]string, now time.Time) (StateDelta, error) {
	if rec == nil {
		return StateDelta{}, fmt.Errorf("state record is nil: %w", ErrInvalidSchema)
	}
	if !CanTransition(rec.Status, to) {
		return StateDelta{}, fmt.Errorf("transition %q -> %q disallowed: %w", rec.Status, to, ErrInvalidTransition)
	}

	nodeID = strings.TrimSpace(nodeID)
	if nodeID == "" {
		nodeID = defaultNodeID
	}
	if err := ValidateSafeIdentifier("node_id", nodeID, MaxPipelineNameLen); err != nil {
		return StateDelta{}, err
	}

	ts := now.UTC()
	if now.IsZero() {
		ts = time.Now().UTC()
	}

	from := rec.Status
	rec.PrevChecksum = rec.AuditChecksum
	rec.Status = to
	if to == StatusDegradedFallback {
		rec.DegradedFallbackUsed = true
	}
	rec.Lamport++
	if rec.VectorClock == nil {
		rec.VectorClock = make(VectorClock)
	}
	rec.VectorClock[nodeID]++
	if rec.StepCount < 0 {
		rec.StepCount = 0
	}
	rec.StepCount++
	var seq uint64
	if rec.StepCount > 0 {
		seq = uint64(rec.StepCount)
	}
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = ts
	}
	rec.UpdatedAt = ts
	delta := StateDelta{
		AuditVersion:     2,
		PreviousChecksum: rec.PrevChecksum,
		SigningKeyID:     rec.KeyID,
		Degraded:         rec.DegradedFallbackUsed,
		Sequence:         seq,
		Lamport:          rec.Lamport,
		NodeID:           nodeID,
		VectorClock:      CloneVectorClock(rec.VectorClock),
		From:             from,
		To:               to,
		Detail:           detail,
		Timestamp:        ts,
		Attributes:       cloneStringMap(attrs),
	}

	rec.TransitionSHA256 = transitionDigest(delta)
	if rec.TransitionSHA256 == "" {
		return StateDelta{}, fmt.Errorf("cannot encode transition: %w", ErrInvalidSchema)
	}
	rec.AuditChecksum = ComputeAuditChecksum(rec)
	delta.Checksum = rec.AuditChecksum
	rec.Deltas = append(rec.Deltas, cloneDelta(&delta))

	base := rec.Snapshot
	if base == nil {
		base = &CompactedSnapshot{
			PipelineID:  rec.ID,
			TenantID:    rec.TenantID,
			VectorClock: make(VectorClock),
			CreatedAt:   rec.CreatedAt,
		}
	}
	snap, _, err := ReconcileDeltas(base, []StateDelta{delta})
	if err != nil {
		return StateDelta{}, fmt.Errorf("update snapshot after transition: %w", err)
	}
	snap.PipelineID = rec.ID
	snap.TenantID = rec.TenantID
	snap.SnapshotSHA256 = computeSnapshotSHA256(snap)
	rec.Snapshot = snap

	return delta, nil
}

// Hash the event itself in addition to the resulting state. The checksum
// field is populated after hashing and must never include itself.
func transitionDigest(d StateDelta) string {
	d.Checksum = ""
	data, err := json.Marshal(d)
	if err != nil {
		return ""
	}
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}

// Reconstruct each retained transition, including the first after compaction.
// Legacy histories lack a stored predecessor and require an intact prefix.
func verifyTransition(rec *StateRecord, i int) bool {
	d := rec.Deltas[i]
	expectedStep := rec.StepCount - len(rec.Deltas) + i + 1
	if expectedStep < 1 || d.Sequence != uint64(expectedStep) {
		return false
	}
	step := *rec
	step.StepCount = expectedStep
	step.Status, step.Lamport, step.VectorClock = d.To, d.Lamport, d.VectorClock
	step.PrevChecksum = d.PreviousChecksum
	switch d.AuditVersion {
	case 2:
		step.KeyID, step.DegradedFallbackUsed = d.SigningKeyID, d.Degraded
		step.TransitionSHA256 = transitionDigest(d)
		if step.TransitionSHA256 == "" || (d.Sequence == 1) != (step.PrevChecksum == "") {
			return false
		}
	case 0:
		if rec.Deltas[0].Sequence != 1 {
			return false
		}
		step.TransitionSHA256 = ""
		step.DegradedFallbackUsed = false
		for j := 0; j <= i; j++ {
			if rec.Deltas[j].To == StatusDegradedFallback {
				step.DegradedFallbackUsed = true
			}
		}
		if i > 0 {
			step.PrevChecksum = rec.Deltas[i-1].Checksum
		}
	default:
		return false
	}
	if i > 0 && step.PrevChecksum != rec.Deltas[i-1].Checksum {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(ComputeAuditChecksum(&step)), []byte(d.Checksum)) == 1
}

// VerifyAuditChain verifies the audit checksum, delta chain continuity, and
// compacted snapshot digest of rec.
func VerifyAuditChain(rec *StateRecord) error {
	if rec == nil {
		return fmt.Errorf("state record is nil: %w", ErrAuditChecksumMismatch)
	}
	if rec.AuditChecksum == "" {
		return fmt.Errorf("missing audit checksum: %w", ErrAuditChecksumMismatch)
	}
	expected := ComputeAuditChecksum(rec)
	if subtle.ConstantTimeCompare([]byte(rec.AuditChecksum), []byte(expected)) != 1 {
		return fmt.Errorf("record audit checksum mismatch: %w", ErrAuditChecksumMismatch)
	}

	for i := range rec.Deltas {
		d := &rec.Deltas[i]
		if d.Checksum == "" || !verifyTransition(rec, i) {
			return fmt.Errorf("delta at index %d invalid checksum: %w", i, ErrAuditChecksumMismatch)
		}
		if !CanTransition(d.From, d.To) {
			return fmt.Errorf("delta at index %d has invalid transition %q -> %q: %w", i, d.From, d.To, ErrAuditChecksumMismatch)
		}
		if i > 0 {
			prev := &rec.Deltas[i-1]
			if d.Sequence <= prev.Sequence {
				return fmt.Errorf("delta sequence regression at index %d: %w", i, ErrAuditChecksumMismatch)
			}
			if d.Lamport < prev.Lamport {
				return fmt.Errorf("delta lamport regression at index %d: %w", i, ErrAuditChecksumMismatch)
			}
			if prev.To != d.From {
				return fmt.Errorf("delta chain discontinuity at index %d: %w", i, ErrAuditChecksumMismatch)
			}
		}
	}

	if len(rec.Deltas) > 0 {
		last := &rec.Deltas[len(rec.Deltas)-1]
		if subtle.ConstantTimeCompare([]byte(last.Checksum), []byte(rec.AuditChecksum)) != 1 {
			return fmt.Errorf("tail delta checksum does not match record checksum: %w", ErrAuditChecksumMismatch)
		}
		if last.To != rec.Status {
			return fmt.Errorf("tail delta status %q does not match record status %q: %w", last.To, rec.Status, ErrAuditChecksumMismatch)
		}
		if last.Lamport != rec.Lamport {
			return fmt.Errorf("tail delta lamport %d does not match record lamport %d: %w", last.Lamport, rec.Lamport, ErrAuditChecksumMismatch)
		}
	}

	if rec.Snapshot != nil {
		expectedSnap := computeSnapshotSHA256(rec.Snapshot)
		if subtle.ConstantTimeCompare([]byte(rec.Snapshot.SnapshotSHA256), []byte(expectedSnap)) != 1 {
			return fmt.Errorf("snapshot digest mismatch: %w", ErrAuditChecksumMismatch)
		}
	}

	return nil
}

// deliveryBinding prevents false replays when only routing secrets or signing
// configuration change. The full URL and header values never go to disk.
// The domain prefix separates this MAC from the timestamped webhook signature.
func (s *HMACSigner) deliveryBinding(tenant, keyID string, req *PipelineRequest) (string, error) {
	if s == nil || len(s.keys[keyID]) == 0 {
		return "", ErrUnknownSigningKey
	}
	headers := make(map[string]string, len(req.ExtraHeaders))
	for k, v := range req.ExtraHeaders {
		headers[strings.ToLower(k)] = v
	}
	encoded, err := json.Marshal(struct {
		Tenant, Key, Method, URL string
		Headers                  map[string]string
	}{tenant, keyID, req.Method, req.WebhookURL, headers})
	if err != nil {
		return "", fmt.Errorf("encode routing identity: %w", err)
	}
	mac := hmac.New(sha256.New, s.keys[keyID])
	mac.Write([]byte("gootrjberg/signed/delivery/v1\x00"))
	mac.Write(encoded)
	return hex.EncodeToString(mac.Sum(nil)), nil
}

// NewHMACSigner constructs an [HMACSigner] with a primary signing key, optional
// rotated verification keys, and a replay window defaulting to
// [DefaultReplayWindow].
func NewHMACSigner(primaryID, primarySecret string, rotated map[string]string, replayWindow time.Duration) (*HMACSigner, error) {
	if err := ValidateSafeIdentifier("primary_key_id", primaryID, MaxPipelineNameLen); err != nil {
		return nil, err
	}
	if primarySecret == "" {
		return nil, fmt.Errorf("primary signing secret must not be empty: %w", ErrInvalidSchema)
	}
	if replayWindow <= 0 {
		replayWindow = DefaultReplayWindow
	}

	keys := make(map[string][]byte, 1+len(rotated))
	keys[primaryID] = []byte(primarySecret)

	for id, secret := range rotated {
		if err := ValidateSafeIdentifier("rotated_key_id", id, MaxPipelineNameLen); err != nil {
			return nil, err
		}
		if secret == "" {
			return nil, fmt.Errorf("rotated signing secret for %q must not be empty: %w", id, ErrInvalidSchema)
		}
		if id == primaryID && secret != primarySecret {
			return nil, fmt.Errorf("rotated key %q conflicts with primary key secret: %w", id, ErrInvalidSchema)
		}
		keys[id] = []byte(secret)
	}

	activeIDs := make([]string, 0, len(keys))
	for id := range keys {
		activeIDs = append(activeIDs, id)
	}
	slices.Sort(activeIDs)

	return &HMACSigner{
		primaryID:    primaryID,
		keys:         keys,
		activeIDs:    activeIDs,
		replayWindow: replayWindow,
	}, nil
}

// Sign computes an HMAC-SHA256 signature formatted as "v1=<hex>" over
// "<timestamp>.<payload>" using keyID or the primary key when keyID is empty.
func (s *HMACSigner) Sign(keyID string, timestamp int64, payload []byte) (string, string, error) {
	if s == nil {
		return "", "", fmt.Errorf("hmac signer is nil: %w", ErrUnknownSigningKey)
	}
	usedKeyID := keyID
	if usedKeyID == "" {
		usedKeyID = s.primaryID
	}
	secret, ok := s.keys[usedKeyID]
	if !ok {
		return "", "", fmt.Errorf("signing key %q not configured: %w", usedKeyID, ErrUnknownSigningKey)
	}
	mac := computeHMAC(secret, timestamp, payload)
	return usedKeyID, signatureVersionPrefix + hex.EncodeToString(mac), nil
}

// Verify checks the replay window and validates signature in constant time
// against keyID, or across all configured keys when keyID is empty.
func (s *HMACSigner) Verify(keyID string, timestamp int64, payload []byte, signature string, now time.Time) error {
	if s == nil {
		return fmt.Errorf("hmac signer is nil: %w", ErrUnknownSigningKey)
	}
	ref := now.UTC()
	if now.IsZero() {
		ref = time.Now().UTC()
	}
	skew := ref.Sub(time.Unix(timestamp, 0).UTC())
	if skew < 0 {
		skew = -skew
	}
	if skew > s.replayWindow {
		return fmt.Errorf("signature skew %s exceeds replay window %s: %w", skew, s.replayWindow, ErrReplayWindowExceeded)
	}

	provided, err := decodeSignature(signature)
	if err != nil {
		return err
	}

	if keyID != "" {
		secret, ok := s.keys[keyID]
		if !ok {
			return fmt.Errorf("signing key %q not configured: %w", keyID, ErrUnknownSigningKey)
		}
		expected := computeHMAC(secret, timestamp, payload)
		if !hmac.Equal(expected, provided) {
			return fmt.Errorf("signature mismatch for key %q: %w", keyID, ErrInvalidSignature)
		}
		return nil
	}

	matched := 0
	for _, id := range s.activeIDs {
		expected := computeHMAC(s.keys[id], timestamp, payload)
		matched |= subtle.ConstantTimeCompare(expected, provided)
	}
	if matched != 1 {
		return fmt.Errorf("signature mismatch across active keys: %w", ErrInvalidSignature)
	}
	return nil
}

// PrimaryKeyID returns the primary signing key identifier configured on s.
func (s *HMACSigner) PrimaryKeyID() string {
	if s == nil {
		return ""
	}
	return s.primaryID
}

// ActiveKeyIDs returns a sorted copy of all active signing and verification
// key identifiers configured on s.
func (s *HMACSigner) ActiveKeyIDs() []string {
	if s == nil {
		return nil
	}
	out := make([]string, len(s.activeIDs))
	copy(out, s.activeIDs)
	return out
}

// BuildDeterministicOfflineReceipt builds and HMAC-signs a deterministic local
// fallback receipt with a redacted target host and canonical payload SHA-256.
func BuildDeterministicOfflineReceipt(signer *HMACSigner, rec *StateRecord, payload []byte, reason string, now time.Time) (*OfflineReceipt, error) {
	if signer == nil {
		return nil, fmt.Errorf("hmac signer is nil: %w", ErrUnknownSigningKey)
	}
	if rec == nil {
		return nil, fmt.Errorf("state record is nil: %w", ErrInvalidSchema)
	}
	tsTime := now.UTC()
	if now.IsZero() {
		tsTime = time.Now().UTC()
	}
	ts := tsTime.Unix()

	payloadSum := sha256.Sum256(payload)
	payloadSHA := hex.EncodeToString(payloadSum[:])

	usedKeyID, sig, err := signer.Sign(rec.KeyID, ts, payload)
	if err != nil {
		return nil, fmt.Errorf("sign offline receipt: %w", err)
	}

	cleanReason := strings.TrimSpace(reason)
	if cleanReason == "" {
		cleanReason = "provider_unavailable"
	}

	targetHost := extractRedactedHost(rec.WebhookURLRedacted)
	receiptSeed := strings.Join([]string{
		rec.ID,
		rec.TenantID,
		targetHost,
		payloadSHA,
		usedKeyID,
		strconv.FormatUint(rec.Lamport, 10),
		strconv.FormatInt(ts, 10),
	}, "|")
	receiptSum := sha256.Sum256([]byte(receiptSeed))
	receiptID := "rcpt_" + hex.EncodeToString(receiptSum[:12])

	return &OfflineReceipt{
		ReceiptID:     receiptID,
		PipelineID:    rec.ID,
		TenantID:      rec.TenantID,
		TargetHost:    targetHost,
		PayloadSHA256: payloadSHA,
		KeyID:         usedKeyID,
		Signature:     sig,
		Timestamp:     ts,
		Lamport:       rec.Lamport,
		QueuedAt:      tsTime,
		Reason:        cleanReason,
	}, nil
}

func compareVectorClockFlags(a, b VectorClock) (bool, bool) {
	less := false
	greater := false

	for k, va := range a {
		vb := b[k]
		if va < vb {
			less = true
		} else if va > vb {
			greater = true
		}
	}
	for k, vb := range b {
		if _, exists := a[k]; exists {
			continue
		}
		if vb > 0 {
			less = true
		}
	}
	return less, greater
}

func compareDeltas(a, b StateDelta) int {
	if c := cmp.Compare(a.Lamport, b.Lamport); c != 0 {
		return c
	}
	if c := cmp.Compare(a.NodeID, b.NodeID); c != 0 {
		return c
	}
	if c := cmp.Compare(a.Sequence, b.Sequence); c != 0 {
		return c
	}
	if c := cmp.Compare(a.Checksum, b.Checksum); c != 0 {
		return c
	}
	if c := cmp.Compare(string(a.From), string(b.From)); c != 0 {
		return c
	}
	if c := cmp.Compare(string(a.To), string(b.To)); c != 0 {
		return c
	}
	if c := cmp.Compare(a.Detail, b.Detail); c != 0 {
		return c
	}
	return cmp.Compare(a.Timestamp.UTC().UnixNano(), b.Timestamp.UTC().UnixNano())
}

func deltasEqual(a, b *StateDelta) bool {
	if a.Lamport != b.Lamport ||
		a.NodeID != b.NodeID ||
		a.Sequence != b.Sequence ||
		a.Checksum != b.Checksum ||
		a.From != b.From ||
		a.To != b.To ||
		a.Detail != b.Detail ||
		!a.Timestamp.Equal(b.Timestamp) {
		return false
	}
	if !maps.Equal(a.VectorClock, b.VectorClock) {
		return false
	}
	return maps.Equal(a.Attributes, b.Attributes)
}

func compareLWW(a, b lwwVersion) int {
	if c := cmp.Compare(a.lamport, b.lamport); c != 0 {
		return c
	}
	if c := cmp.Compare(a.nodeID, b.nodeID); c != 0 {
		return c
	}
	if c := cmp.Compare(a.sequence, b.sequence); c != 0 {
		return c
	}
	return cmp.Compare(a.checksum, b.checksum)
}

func cloneDelta(d *StateDelta) StateDelta {
	cp := *d
	cp.VectorClock = CloneVectorClock(d.VectorClock)
	cp.Attributes = cloneStringMap(d.Attributes)
	cp.Timestamp = d.Timestamp.UTC()
	return cp
}

func cloneSnapshot(src *CompactedSnapshot) *CompactedSnapshot {
	if src == nil {
		return &CompactedSnapshot{
			VectorClock: make(VectorClock),
		}
	}
	return &CompactedSnapshot{
		PipelineID:     src.PipelineID,
		TenantID:       src.TenantID,
		Version:        src.Version,
		Lamport:        src.Lamport,
		VectorClock:    CloneVectorClock(src.VectorClock),
		Status:         src.Status,
		CompactedCount: src.CompactedCount,
		SnapshotSHA256: src.SnapshotSHA256,
		Attributes:     cloneStringMap(src.Attributes),
		CreatedAt:      src.CreatedAt.UTC(),
		UpdatedAt:      src.UpdatedAt.UTC(),
	}
}

func cloneStringMap(m map[string]string) map[string]string {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]string, len(m))
	maps.Copy(out, m)
	return out
}

func canonicalVectorClock(vc VectorClock) []clockEntry {
	if len(vc) == 0 {
		return []clockEntry{}
	}
	keys := make([]string, 0, len(vc))
	for k := range vc {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	out := make([]clockEntry, len(keys))
	for i, k := range keys {
		out[i] = clockEntry{Node: k, Value: vc[k]}
	}
	return out
}

func canonicalAttributes(attrs map[string]string) []attrEntry {
	if len(attrs) == 0 {
		return []attrEntry{}
	}
	keys := make([]string, 0, len(attrs))
	for k := range attrs {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	out := make([]attrEntry, len(keys))
	for i, k := range keys {
		out[i] = attrEntry{Key: k, Value: attrs[k]}
	}
	return out
}

func computeSnapshotSHA256(snap *CompactedSnapshot) string {
	if snap == nil {
		return ""
	}
	created := ""
	if !snap.CreatedAt.IsZero() {
		created = snap.CreatedAt.UTC().Format(time.RFC3339Nano)
	}
	updated := ""
	if !snap.UpdatedAt.IsZero() {
		updated = snap.UpdatedAt.UTC().Format(time.RFC3339Nano)
	}
	payload := snapshotCanonical{
		PipelineID:     snap.PipelineID,
		TenantID:       snap.TenantID,
		Version:        snap.Version,
		Lamport:        snap.Lamport,
		VectorClock:    canonicalVectorClock(snap.VectorClock),
		Status:         snap.Status,
		CompactedCount: snap.CompactedCount,
		Attributes:     canonicalAttributes(snap.Attributes),
		CreatedAt:      created,
		UpdatedAt:      updated,
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

func computeHMAC(secret []byte, timestamp int64, payload []byte) []byte {
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write([]byte(strconv.FormatInt(timestamp, 10)))
	_, _ = mac.Write([]byte("."))
	_, _ = mac.Write(payload)
	return mac.Sum(nil)
}

func decodeSignature(signature string) ([]byte, error) {
	if !strings.HasPrefix(signature, signatureVersionPrefix) {
		return nil, fmt.Errorf("signature missing %q prefix: %w", signatureVersionPrefix, ErrInvalidSignature)
	}
	hexPart := strings.TrimPrefix(signature, signatureVersionPrefix)
	decoded, err := hex.DecodeString(hexPart)
	if err != nil || len(decoded) != sha256.Size {
		return nil, fmt.Errorf("signature hex payload invalid: %w", ErrInvalidSignature)
	}
	return decoded, nil
}

func extractRedactedHost(rawURL string) string {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return ""
	}
	if u, err := url.Parse(trimmed); err == nil && u.Host != "" {
		return u.Host
	}
	host := trimmed
	if idx := strings.Index(host, "://"); idx >= 0 {
		host = host[idx+3:]
	}
	if idx := strings.IndexAny(host, "/?#"); idx >= 0 {
		host = host[:idx]
	}
	if idx := strings.LastIndex(host, "@"); idx >= 0 {
		host = host[idx+1:]
	}
	return host
}
