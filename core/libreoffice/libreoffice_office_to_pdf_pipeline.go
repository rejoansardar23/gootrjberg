package libreoffice

import (
	"archive/zip"
	"bytes"
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/models"
	litho "github.com/rejoansardar23/vendor-gootenberg-litho/pkg/pdf"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/summaryfont"
)

// BackpressureStats captures a point-in-time snapshot of worker capacity and
// queue metrics from [BackpressureController].
type BackpressureStats struct {
	CurrentLimit   int
	InFlight       int
	Queued         int
	RejectedTotal  int64
	CompletedTotal int64
}

// BackpressureController enforces bounded active workers and queue depth while
// adapting concurrency based on observed latency and failure rate.
type BackpressureController struct {
	mu             sync.Mutex
	minWorkers     int
	maxWorkers     int
	maxQueueDepth  int
	targetLatency  time.Duration
	currentLimit   int
	inFlight       int
	queued         int
	waiters        []chan struct{}
	healthyStreak  int
	rejectedTotal  int64
	completedTotal int64
}

// CacheStats captures a point-in-time snapshot of [DeterministicCache] usage.
type CacheStats struct {
	Entries int
	Bytes   int64
	Hits    int64
	Misses  int64
}

// DeterministicCache is a tenant-scoped, memory-bounded LRU cache keyed by
// tenant ID and content digest.
type DeterministicCache struct {
	mu            sync.Mutex
	maxEntries    int
	maxTotalBytes int64
	totalBytes    int64
	hits          int64
	misses        int64
	ll            *list.List
	entries       map[string]*list.Element
}

type cacheEntry struct {
	key       string
	pdfBytes  []byte
	pdfSHA256 string
	size      int64
}

type canonicalDocumentDigest struct {
	Filename    string `json:"filename"`
	ContentType string `json:"content_type"`
	SHA256      string `json:"sha256"`
}

type canonicalRequestDigest struct {
	Ordered       bool                      `json:"ordered,omitempty"`
	SchemaVersion string                    `json:"schema_version"`
	Options       ConvertOptions            `json:"options"`
	Merge         bool                      `json:"merge"`
	Documents     []canonicalDocumentDigest `json:"documents"`
}

const (
	defaultTargetLatency   = 500 * time.Millisecond
	defaultCacheMaxEntries = 512
	defaultCacheMaxBytes   = 64 << 20
	cacheMaxItemFraction   = 4
	healthyStreakThreshold = 4
	copyBufferSize         = 32 << 10
	pdfDocumentIDLen       = 16
)

var validTransitions = map[JobStatus]map[JobStatus]struct{}{
	"": {
		StatusPending: {},
	},
	StatusPending: {
		StatusValidated: {},
		StatusFailed:    {},
	},
	StatusValidated: {
		StatusConverting:       {},
		StatusCompleted:        {},
		StatusDegradedFallback: {},
		StatusFailed:           {},
	},
	StatusConverting: {
		StatusFinalizing:       {},
		StatusDegradedFallback: {},
		StatusFailed:           {},
	},
	StatusFinalizing: {
		StatusCompleted:        {},
		StatusDegradedFallback: {},
		StatusFailed:           {},
	},
	StatusCompleted:        {},
	StatusDegradedFallback: {},
	StatusFailed:           {},
}

// CanTransition reports whether a job may transition directly from the source status to the target status.
func CanTransition(from, to JobStatus) bool {
	next, ok := validTransitions[from]
	if !ok {
		return false
	}
	_, allowed := next[to]
	return allowed
}

// ComputeAuditChecksum computes the deterministic SHA-256 audit checksum for
// rec using its canonical state fields and previous checksum.
func ComputeAuditChecksum(rec *StateRecord) string {
	if rec == nil {
		return ""
	}
	errCode := ""
	if rec.Error != nil {
		errCode = rec.Error.Code
	}
	h := sha256.New()
	parts := []string{
		rec.ID,
		rec.TenantID,
		rec.IdempotencyKey,
		string(rec.Status),
		rec.PayloadSHA256,
		rec.ContentDigest,
		rec.PrevChecksum,
		strconv.Itoa(rec.StepCount),
		strconv.FormatBool(rec.CacheHit),
		strconv.FormatBool(rec.DegradedFallbackUsed),
		rec.PDFSHA256,
		strconv.Itoa(rec.PDFBytes),
		rec.PDFProfile,
		rec.CorrelationID,
		errCode,
	}
	for _, p := range parts {
		_, _ = io.WriteString(h, p)
		_, _ = h.Write([]byte{'\x1f'})
	}
	// Bind every earlier checkpoint, the compact request and the current
	// transition details. The current digest cannot include itself.
	history := rec.Checkpoints
	if len(history) > 0 && len(history) == rec.StepCount {
		cp := history[len(history)-1]
		cp.Checksum = ""
		b, _ := json.Marshal(cp)
		_, _ = h.Write(b)
		history = history[:len(history)-1]
	}
	b, _ := json.Marshal(history)
	_, _ = h.Write(b)
	_, _ = h.Write(rec.PayloadJSON)
	return hex.EncodeToString(h.Sum(nil))
}

// TransitionState validates and applies a state transition on rec, updating its
// audit checksum and appending a [StateCheckpoint].
func TransitionState(rec *StateRecord, to JobStatus, detail string, now time.Time) error {
	if rec == nil {
		return fmt.Errorf("state record is nil: %w", ErrInvalidTransition)
	}
	if !CanTransition(rec.Status, to) {
		return fmt.Errorf("cannot transition from %q to %q: %w", rec.Status, to, ErrInvalidTransition)
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}

	from := rec.Status
	rec.PrevChecksum = rec.AuditChecksum
	rec.Status = to
	rec.StepCount++
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = now
	}
	rec.UpdatedAt = now
	rec.Checkpoints = append(rec.Checkpoints, StateCheckpoint{
		Sequence:  rec.StepCount,
		From:      from,
		To:        to,
		Timestamp: now,
		Detail:    detail,
	})
	rec.AuditChecksum = ComputeAuditChecksum(rec)
	rec.Checkpoints[len(rec.Checkpoints)-1].Checksum = rec.AuditChecksum
	return nil
}

// VerifyAuditChain validates that rec's current audit checksum and checkpoint
// history form an intact, legal transition chain.
func VerifyAuditChain(rec *StateRecord) error {
	if rec == nil {
		return fmt.Errorf("state record is nil: %w", ErrAuditChecksumMismatch)
	}
	if rec.PDFBase64 != "" {
		data, err := base64.StdEncoding.Strict().DecodeString(rec.PDFBase64)
		if err != nil || len(data) != rec.PDFBytes || fmt.Sprintf("%x", sha256.Sum256(data)) != rec.PDFSHA256 {
			return fmt.Errorf("mismatched PDF: %w", ErrAuditChecksumMismatch)
		}
	}
	expected := ComputeAuditChecksum(rec)
	if rec.AuditChecksum == "" || rec.AuditChecksum != expected {
		return fmt.Errorf("audit checksum does not match record state: %w", ErrAuditChecksumMismatch)
	}
	if len(rec.Checkpoints) != rec.StepCount {
		return fmt.Errorf("checkpoint count %d does not match step count %d: %w", len(rec.Checkpoints), rec.StepCount, ErrAuditChecksumMismatch)
	}
	for i, cp := range rec.Checkpoints {
		if cp.Sequence != i+1 {
			return fmt.Errorf("checkpoint %d has unexpected sequence %d: %w", i, cp.Sequence, ErrAuditChecksumMismatch)
		}
		if !CanTransition(cp.From, cp.To) {
			return fmt.Errorf("checkpoint %d has illegal transition %q -> %q: %w", i, cp.From, cp.To, ErrAuditChecksumMismatch)
		}
		if i > 0 && cp.From != rec.Checkpoints[i-1].To {
			return fmt.Errorf("checkpoint %d breaks status continuity: %w", i, ErrAuditChecksumMismatch)
		}
		if cp.Checksum == "" {
			return fmt.Errorf("checkpoint %d has empty checksum: %w", i, ErrAuditChecksumMismatch)
		}
	}
	if len(rec.Checkpoints) > 0 {
		last := rec.Checkpoints[len(rec.Checkpoints)-1]
		if last.To != rec.Status || last.Checksum != rec.AuditChecksum {
			return fmt.Errorf("final checkpoint does not match record state: %w", ErrAuditChecksumMismatch)
		}
		if len(rec.Checkpoints) > 1 {
			prev := rec.Checkpoints[len(rec.Checkpoints)-2]
			if rec.PrevChecksum != prev.Checksum {
				return fmt.Errorf("prev_checksum does not match penultimate checkpoint: %w", ErrAuditChecksumMismatch)
			}
		}
	}
	return nil
}

// ComputeContentDigest computes a deterministic SHA-256 digest over canonical
// conversion options and decoded content. Explicit merges preserve input order.
func ComputeContentDigest(req *ConvertRequest) (string, error) {
	return computeContentDigest(req, req != nil && req.Merge)
}

// The artifact endpoint emits one PDF even for legacy batches without the
// merge flag. Keep their cache identities ordered too, while preserving the
// public unordered digest for callers comparing non-merge document sets.
func computeContentDigest(req *ConvertRequest, ordered bool) (string, error) {
	if req == nil {
		return "", fmt.Errorf("request is nil: %w", ErrInvalidSchema)
	}

	opts := req.Options
	opts.PDFProfile = strings.TrimSpace(opts.PDFProfile)
	if opts.PDFProfile == "" {
		opts.PDFProfile = DefaultPDFProfile
	}
	opts.PageRanges = strings.TrimSpace(opts.PageRanges)
	opts.Locale = strings.TrimSpace(opts.Locale)

	schemaVersion := strings.TrimSpace(req.SchemaVersion)
	if schemaVersion == "" {
		schemaVersion = SchemaVersionV2
	}

	docs := make([]canonicalDocumentDigest, 0, len(req.Documents))
	for i, d := range req.Documents {
		cleanName, err := SanitizeFilename(d.Filename)
		if err != nil {
			return "", fmt.Errorf("documents[%d]: %w", i, err)
		}
		content := strings.TrimSpace(d.ContentBase64)
		if content == "" {
			return "", fmt.Errorf("documents[%d] content_base64 is empty: %w", i, ErrInvalidSchema)
		}
		dec := base64.NewDecoder(base64.StdEncoding, strings.NewReader(content))
		h := sha256.New()
		written, err := io.Copy(h, io.LimitReader(dec, MaxDocumentBytes+1))
		if err != nil {
			return "", fmt.Errorf("documents[%d] base64 decode: %w", i, ErrInvalidSchema)
		}
		if written == 0 || written > MaxDocumentBytes {
			return "", fmt.Errorf("documents[%d] decoded size %d out of bounds: %w", i, written, ErrInvalidSchema)
		}
		docs = append(docs, canonicalDocumentDigest{
			Filename:    cleanName,
			ContentType: strings.TrimSpace(d.ContentType),
			SHA256:      hex.EncodeToString(h.Sum(nil)),
		})
	}

	if !ordered {
		sort.Slice(docs, func(i, j int) bool {
			if docs[i].Filename != docs[j].Filename {
				return docs[i].Filename < docs[j].Filename
			}
			if docs[i].ContentType != docs[j].ContentType {
				return docs[i].ContentType < docs[j].ContentType
			}
			return docs[i].SHA256 < docs[j].SHA256
		})
	}
	payload, err := json.Marshal(canonicalRequestDigest{
		Ordered:       ordered,
		SchemaVersion: schemaVersion,
		Options:       opts,
		Merge:         req.Merge,
		Documents:     docs,
	})
	if err != nil {
		return "", fmt.Errorf("marshal canonical digest payload: %w", err)
	}
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:]), nil
}

// StreamDecodeBase64ToFile streams base64-decoded bytes from r directly into
// dstPath while enforcing maxBytes and computing the SHA-256 hex digest.
func StreamDecodeBase64ToFile(r io.Reader, dstPath string, maxBytes int64) (int64, string, error) {
	if r == nil {
		return 0, "", fmt.Errorf("input reader is nil: %w", ErrInvalidSchema)
	}
	if strings.TrimSpace(dstPath) == "" {
		return 0, "", fmt.Errorf("destination path is empty: %w", ErrInvalidSchema)
	}
	if maxBytes <= 0 {
		return 0, "", fmt.Errorf("maxBytes must be positive: %w", ErrInvalidSchema)
	}

	cleanPath := filepath.Clean(dstPath)
	if err := os.MkdirAll(filepath.Dir(cleanPath), 0o750); err != nil {
		return 0, "", fmt.Errorf("create destination directory: %w", err)
	}

	out, err := os.OpenFile(cleanPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600) //nolint:gosec // Destination path is controlled by the caller.
	if err != nil {
		return 0, "", fmt.Errorf("open destination file: %w", err)
	}

	h := sha256.New()
	dec := base64.NewDecoder(base64.StdEncoding, r)
	limited := io.LimitReader(dec, maxBytes+1)
	tee := io.TeeReader(limited, h)
	buf := make([]byte, copyBufferSize)

	written, copyErr := io.CopyBuffer(out, tee, buf)
	closeErr := out.Close()
	if copyErr != nil {
		_ = os.Remove(cleanPath)
		return 0, "", fmt.Errorf("stream decode base64: %w", ErrInvalidSchema)
	}
	if closeErr != nil {
		_ = os.Remove(cleanPath)
		return 0, "", fmt.Errorf("close destination file: %w", closeErr)
	}
	if written > maxBytes {
		_ = os.Remove(cleanPath)
		return 0, "", fmt.Errorf("decoded payload exceeds %d bytes: %w", maxBytes, ErrInvalidSchema)
	}
	if written == 0 {
		_ = os.Remove(cleanPath)
		return 0, "", fmt.Errorf("decoded payload is empty: %w", ErrInvalidSchema)
	}

	return written, hex.EncodeToString(h.Sum(nil)), nil
}

// ExtractSafeArchive unpacks a ZIP archive into destDir while rejecting
// zip-slip paths, encrypted entries, symlinks, macro violations, excess entry
// counts, and decompression ratio bombs based on actual streamed bytes.
func ExtractSafeArchive(archivePath, destDir string, maxEntries int, maxRatio int64, allowMacros bool) ([]string, error) {
	if strings.TrimSpace(archivePath) == "" || strings.TrimSpace(destDir) == "" {
		return nil, fmt.Errorf("archivePath and destDir are required: %w", ErrArchiveUnsafe)
	}
	if maxEntries <= 0 {
		maxEntries = MaxArchiveEntries
	}
	if maxRatio <= 0 {
		maxRatio = MaxArchiveRatio
	}

	info, err := os.Stat(archivePath)
	if err != nil {
		return nil, fmt.Errorf("stat archive: %w", err)
	}
	archiveSize := max(info.Size(), int64(1))
	maxTotalBytes := min(safeMultiplyInt64(archiveSize, maxRatio), int64(MaxArchiveTotalBytes))

	absDest, err := filepath.Abs(filepath.Clean(destDir))
	if err != nil {
		return nil, fmt.Errorf("resolve destination directory: %w", err)
	}
	if err := os.MkdirAll(absDest, 0o750); err != nil {
		return nil, fmt.Errorf("create destination directory: %w", err)
	}

	zr, err := zip.OpenReader(archivePath)
	if err != nil {
		return nil, fmt.Errorf("open zip archive: %w", ErrArchiveUnsafe)
	}
	defer func() {
		_ = zr.Close()
	}()

	extracted := make([]string, 0, min(len(zr.File), maxEntries))
	buf := make([]byte, copyBufferSize)
	entryCount := 0
	var totalDecompressed int64

	for _, f := range zr.File {
		if f.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("%w: symlink entry %q is not allowed", ErrArchiveUnsafe, f.Name)
		}
		if f.FileInfo().IsDir() {
			continue
		}
		if isIgnoredArchiveEntry(f.Name) {
			continue
		}
		if f.Flags&0x1 != 0 {
			return nil, fmt.Errorf("encrypted archive entry %q: %w", f.Name, ErrArchiveUnsafe)
		}

		targetPath, err := resolveArchiveTarget(absDest, f.Name)
		if err != nil {
			return nil, err
		}

		entryCount++
		if entryCount > maxEntries {
			return nil, fmt.Errorf("archive exceeds max entries %d: %w", maxEntries, ErrArchiveUnsafe)
		}

		base := filepath.Base(targetPath)
		if strings.EqualFold(filepath.Ext(base), ".zip") {
			return nil, fmt.Errorf("nested archive %q is not allowed: %w", base, ErrArchiveUnsafe)
		}
		if err := validateDocumentExtension(base, allowMacros); err != nil {
			return nil, fmt.Errorf("archive entry %q: %w", base, err)
		}

		remaining := maxTotalBytes - totalDecompressed
		if remaining <= 0 {
			return nil, fmt.Errorf("archive decompressed size exceeds ratio limit: %w", ErrArchiveUnsafe)
		}
		fileLimit := min(remaining, int64(MaxDocumentBytes))

		written, err := extractArchiveEntry(f, targetPath, fileLimit, buf)
		if err != nil {
			return nil, err
		}
		totalDecompressed += written
		if totalDecompressed > maxTotalBytes {
			_ = os.Remove(targetPath)
			return nil, fmt.Errorf("archive decompressed size exceeds ratio limit: %w", ErrArchiveUnsafe)
		}

		extracted = append(extracted, targetPath)
	}

	sort.Strings(extracted)
	return extracted, nil
}

// NewBackpressureController constructs a [BackpressureController] with bounded
// worker concurrency and queue depth.
func NewBackpressureController(minWorkers, maxWorkers, maxQueueDepth int, targetLatency time.Duration) *BackpressureController {
	if minWorkers < 1 {
		minWorkers = 1
	}
	if maxWorkers < minWorkers {
		maxWorkers = minWorkers
	}
	if maxQueueDepth < 0 {
		maxQueueDepth = 0
	}
	if targetLatency <= 0 {
		targetLatency = defaultTargetLatency
	}
	return &BackpressureController{
		minWorkers:    minWorkers,
		maxWorkers:    maxWorkers,
		maxQueueDepth: maxQueueDepth,
		targetLatency: targetLatency,
		currentLimit:  maxWorkers,
	}
}

// Acquire obtains a worker execution slot or returns [ErrBackpressureSaturated]
// immediately when the wait queue is full. Callers must invoke the returned
// release function once when work finishes.
func (c *BackpressureController) Acquire(ctx context.Context) (func(latency time.Duration, failed bool), error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("acquire canceled: %w", err)
	}

	c.mu.Lock()
	if c.inFlight < c.currentLimit {
		c.inFlight++
		c.mu.Unlock()
		return c.makeReleaseFunc(), nil
	}

	if c.queued >= c.maxQueueDepth {
		c.rejectedTotal++
		c.mu.Unlock()
		return nil, fmt.Errorf("worker queue full: %w", ErrBackpressureSaturated)
	}

	waiter := make(chan struct{})
	c.waiters = append(c.waiters, waiter)
	c.queued++
	c.mu.Unlock()

	select {
	case <-waiter:
		return c.makeReleaseFunc(), nil
	case <-ctx.Done():
		c.mu.Lock()
		if c.removeWaiterLocked(waiter) {
			c.mu.Unlock()
			return nil, fmt.Errorf("acquire timed out: %w", ctx.Err())
		}
		// A releaser already handed a slot to this waiter; return it immediately.
		c.inFlight--
		c.dispatchWaitersLocked()
		c.mu.Unlock()
		return nil, fmt.Errorf("acquire canceled: %w", ctx.Err())
	}
}

// Stats returns a snapshot of current controller metrics.
func (c *BackpressureController) Stats() BackpressureStats {
	c.mu.Lock()
	defer c.mu.Unlock()
	return BackpressureStats{
		CurrentLimit:   c.currentLimit,
		InFlight:       c.inFlight,
		Queued:         c.queued,
		RejectedTotal:  c.rejectedTotal,
		CompletedTotal: c.completedTotal,
	}
}

func (c *BackpressureController) makeReleaseFunc() func(latency time.Duration, failed bool) {
	var once sync.Once
	return func(latency time.Duration, failed bool) {
		once.Do(func() {
			c.mu.Lock()
			defer c.mu.Unlock()

			if c.inFlight > 0 {
				c.inFlight--
			}
			c.completedTotal++

			if failed || latency > c.targetLatency {
				c.healthyStreak = 0
				if c.currentLimit > c.minWorkers {
					c.currentLimit--
				}
			} else {
				c.healthyStreak++
				if c.healthyStreak >= healthyStreakThreshold && c.currentLimit < c.maxWorkers {
					c.currentLimit++
					c.healthyStreak = 0
				}
			}

			c.dispatchWaitersLocked()
		})
	}
}

func (c *BackpressureController) removeWaiterLocked(target chan struct{}) bool {
	for i, w := range c.waiters {
		if w == target {
			copy(c.waiters[i:], c.waiters[i+1:])
			c.waiters[len(c.waiters)-1] = nil
			c.waiters = c.waiters[:len(c.waiters)-1]
			c.queued--
			return true
		}
	}
	return false
}

func (c *BackpressureController) dispatchWaitersLocked() {
	for c.inFlight < c.currentLimit && len(c.waiters) > 0 {
		w := c.waiters[0]
		c.waiters[0] = nil
		c.waiters = c.waiters[1:]
		c.queued--
		c.inFlight++
		close(w)
	}
}

// NewDeterministicCache creates a bounded, tenant-scoped LRU cache for
// rendered PDF artifacts.
func NewDeterministicCache(maxEntries int, maxTotalBytes int64) *DeterministicCache {
	if maxEntries <= 0 {
		maxEntries = defaultCacheMaxEntries
	}
	if maxTotalBytes <= 0 {
		maxTotalBytes = defaultCacheMaxBytes
	}
	return &DeterministicCache{
		maxEntries:    maxEntries,
		maxTotalBytes: maxTotalBytes,
		ll:            list.New(),
		entries:       make(map[string]*list.Element),
	}
}

// Get retrieves a defensive copy of the cached PDF bytes and SHA-256 digest
// for the given tenantID and contentDigest.
func (c *DeterministicCache) Get(tenantID, contentDigest string) ([]byte, string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if tenantID == "" || contentDigest == "" {
		c.misses++
		return nil, "", false
	}

	key := tenantID + ":" + contentDigest
	elem, ok := c.entries[key]
	if !ok {
		c.misses++
		return nil, "", false
	}

	c.ll.MoveToFront(elem)
	c.hits++
	entry := elem.Value.(*cacheEntry)
	out := make([]byte, len(entry.pdfBytes))
	copy(out, entry.pdfBytes)
	return out, entry.pdfSHA256, true
}

// Put stores a defensive copy of pdfBytes under the tenant-scoped key,
// skipping oversized items and evicting least-recently-used entries as needed.
func (c *DeterministicCache) Put(tenantID, contentDigest string, pdfBytes []byte, pdfSHA256 string) {
	if tenantID == "" || contentDigest == "" || len(pdfBytes) == 0 {
		return
	}
	itemSize := int64(len(pdfBytes))
	if itemSize > c.maxTotalBytes/cacheMaxItemFraction {
		return
	}

	cloned := make([]byte, len(pdfBytes))
	copy(cloned, pdfBytes)
	key := tenantID + ":" + contentDigest

	c.mu.Lock()
	defer c.mu.Unlock()

	if elem, ok := c.entries[key]; ok {
		entry := elem.Value.(*cacheEntry)
		c.totalBytes -= entry.size
		entry.pdfBytes = cloned
		entry.pdfSHA256 = pdfSHA256
		entry.size = itemSize
		c.totalBytes += itemSize
		c.ll.MoveToFront(elem)
	} else {
		entry := &cacheEntry{
			key:       key,
			pdfBytes:  cloned,
			pdfSHA256: pdfSHA256,
			size:      itemSize,
		}
		elem := c.ll.PushFront(entry)
		c.entries[key] = elem
		c.totalBytes += itemSize
	}

	for c.ll.Len() > c.maxEntries || c.totalBytes > c.maxTotalBytes {
		tail := c.ll.Back()
		if tail == nil {
			break
		}
		c.ll.Remove(tail)
		evicted := tail.Value.(*cacheEntry)
		delete(c.entries, evicted.key)
		c.totalBytes -= evicted.size
	}
}

// Stats returns a snapshot of current cache utilization and hit/miss counters.
func (c *DeterministicCache) Stats() CacheStats {
	c.mu.Lock()
	defer c.mu.Unlock()
	return CacheStats{
		Entries: c.ll.Len(),
		Bytes:   c.totalBytes,
		Hits:    c.hits,
		Misses:  c.misses,
	}
}

var fallbackResources = summaryfont.Prepare(func(ctx context.Context, alphabet string) []byte {
	sum := sha256.Sum256([]byte(alphabet))
	id := sum[:pdfDocumentIDLen]
	seed, ok := tryRemediatePDFA2b(ctx, buildBaselinePDFA2b(alphabet, DefaultPDFProfile, nil, id), id)
	if !ok {
		return nil
	}
	return seed
})

// GenerateDeterministicFallbackPDF produces a deterministic, spec-valid
// PDF/A-2b summary offline without invoking LibreOffice.
func GenerateDeterministicFallbackPDF(ctx context.Context, req *ConvertRequest, jobID string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("fallback pdf generation canceled: %w", err)
	}

	profile := DefaultPDFProfile
	filenames := make([]string, 0)
	if req != nil {
		if p := strings.TrimSpace(req.Options.PDFProfile); p != "" {
			profile = p
		}
		filenames = make([]string, 0, len(req.Documents))
		for _, d := range req.Documents {
			cleanName, err := SanitizeFilename(d.Filename)
			if err != nil {
				cleanName = "document"
			}
			filenames = append(filenames, cleanName)
		}
	}

	safeJobID := sanitizePDFText(jobID)
	if safeJobID == "" {
		safeJobID = "unknown"
	}
	safeProfile := sanitizePDFText(profile)

	seed := sha256.Sum256([]byte(safeJobID + "\x1f" + safeProfile + "\x1f" + strings.Join(filenames, "\x1f")))
	docID := seed[:pdfDocumentIDLen]

	if res := fallbackResources(); res != nil {
		return validateSummary(ctx, buildSummary(safeJobID, safeProfile, filenames, docID, res))
	}
	baseline := buildBaselinePDFA2b(safeJobID, safeProfile, filenames, docID)

	remediated, ok := tryRemediatePDFA2b(ctx, baseline, docID)
	if ok {
		return validateSummary(ctx, remediated)
	}
	return nil, fmt.Errorf("cannot remediate fallback PDF/A-2b for job %q", jobID)
}

// Verify the final bytes, including the cross-reference table.
func validateSummary(ctx context.Context, data []byte) ([]byte, error) {
	r, err := litho.Open(ctx, bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, fmt.Errorf("open summary: %w", err)
	}
	defer func() { _ = r.Close() }()
	violations, err := r.ValidatePDFAReport(ctx, models.PDFA2b)
	if err != nil {
		return nil, fmt.Errorf("validate summary: %w", err)
	}
	if len(violations) > 0 {
		return nil, fmt.Errorf("summary has %d PDF/A-2b violations", len(violations))
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("summary interrupted: %w", err)
	}
	return data, nil
}

func tryRemediatePDFA2b(ctx context.Context, baseline, docID []byte) ([]byte, bool) {
	r, err := litho.Open(ctx, bytes.NewReader(baseline), int64(len(baseline)))
	if err != nil {
		return nil, false
	}
	defer func() {
		_ = r.Close()
	}()

	w := litho.NewWriter(r)
	defer func() {
		_ = w.Close()
	}()

	report, err := w.RemediatePDFA(ctx, models.PDFA2b, summaryfont.Option(), litho.WithDocumentID(docID))
	if err != nil || len(report.Residual) != 0 {
		return nil, false
	}

	var out bytes.Buffer
	if err := w.WriteTo(ctx, &out); err != nil || out.Len() == 0 {
		return nil, false
	}
	return out.Bytes(), true
}

func buildBaselinePDFA2b(jobID, profile string, filenames []string, docID []byte) []byte {
	return buildSummary(jobID, profile, filenames, docID, nil)
}

func buildSummary(jobID, profile string, filenames []string, docID []byte, res *summaryfont.Resources) []byte {
	lines := make([]string, 0, 5+len(filenames))
	lines = append(lines,
		"Degraded Offline Fallback Document",
		"LibreOffice conversion engine was unavailable; generated deterministic fallback.",
		"Job ID: "+jobID,
		"PDF Profile: "+profile,
		"Documents:",
	)
	if len(filenames) == 0 {
		lines = append(lines, "- none")
	} else {
		for _, name := range filenames {
			lines = append(lines, "- "+sanitizePDFText(name))
		}
	}

	var content bytes.Buffer
	content.WriteString("BT\n50 780 Td\n16 TL\n")
	var previous float64
	for i, line := range lines {
		if i > 0 {
			content.WriteString("T*\n")
		}
		// Bound the full line within the 495pt text area, even at the filename limit.
		size := min(11.0, 495.0/float64(max(1, len(line))))
		if size != previous {
			fmt.Fprintf(&content, "/F1 %.6f Tf\n", size)
			previous = size
		}
		content.WriteString("(")
		content.WriteString(escapePDFString(line))
		content.WriteString(") Tj\n")
	}
	content.WriteString("ET\n")
	contentBytes := content.Bytes()

	xmp := fmt.Sprintf(`<?xpacket begin="" id="W5M0MpCehiHzreSzNTczkc9d"?>
<x:xmpmeta xmlns:x="adobe:ns:meta/">
  <rdf:RDF xmlns:rdf="http://www.w3.org/1999/02/22-rdf-syntax-ns#">
    <rdf:Description rdf:about=""
      xmlns:pdfaid="http://www.aiim.org/pdfa/ns/id/"
      xmlns:dc="http://purl.org/dc/elements/1.1/"
      xmlns:xmp="http://ns.adobe.com/xap/1.0/"
      xmlns:pdf="http://ns.adobe.com/pdf/1.3/"
      pdfaid:part="2"
      pdfaid:conformance="B">
      <dc:title><rdf:Alt><rdf:li xml:lang="x-default">Fallback Document %s</rdf:li></rdf:Alt></dc:title>
      <xmp:CreatorTool>gootrjberg-libreoffice-fallback</xmp:CreatorTool>
      <xmp:CreateDate>2026-01-01T00:00:00Z</xmp:CreateDate>
      <xmp:ModifyDate>2026-01-01T00:00:00Z</xmp:ModifyDate>
      <pdf:Producer>gootrjberg</pdf:Producer>
    </rdf:Description>
  </rdf:RDF>
</x:xmpmeta>
<?xpacket end="w"?>`, escapeXMLText(jobID))
	if res != nil {
		return res.Render(contentBytes, []byte(xmp), 595, 842, hex.EncodeToString(docID))
	}

	var buf bytes.Buffer
	buf.WriteString("%PDF-1.7\n%\xe2\xe3\xcf\xd3\n")

	offsets := make([]int, 7)

	offsets[1] = buf.Len()
	buf.WriteString("1 0 obj\n<< /Type /Catalog /Pages 2 0 R /Metadata 6 0 R >>\nendobj\n")

	offsets[2] = buf.Len()
	buf.WriteString("2 0 obj\n<< /Type /Pages /Kids [3 0 R] /Count 1 >>\nendobj\n")

	offsets[3] = buf.Len()
	buf.WriteString("3 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 595 842] /Resources << /Font << /F1 4 0 R >> >> /Contents 5 0 R >>\nendobj\n")

	offsets[4] = buf.Len()
	buf.WriteString("4 0 obj\n<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding >>\nendobj\n")

	offsets[5] = buf.Len()
	fmt.Fprintf(&buf, "5 0 obj\n<< /Length %d >>\nstream\n", len(contentBytes))
	buf.Write(contentBytes)
	buf.WriteString("endstream\nendobj\n")

	offsets[6] = buf.Len()
	fmt.Fprintf(&buf, "6 0 obj\n<< /Type /Metadata /Subtype /XML /Length %d >>\nstream\n%s\nendstream\nendobj\n", len(xmp), xmp)

	xrefOffset := buf.Len()
	buf.WriteString("xref\n0 7\n0000000000 65535 f \n")
	for i := 1; i <= 6; i++ {
		fmt.Fprintf(&buf, "%010d 00000 n \n", offsets[i])
	}

	hexID := hex.EncodeToString(docID)
	fmt.Fprintf(&buf, "trailer\n<< /Size 7 /Root 1 0 R /ID [<%s> <%s>] >>\nstartxref\n%d\n%%%%EOF\n", hexID, hexID, xrefOffset)

	return buf.Bytes()
}

func isIgnoredArchiveEntry(name string) bool {
	normalized := strings.ReplaceAll(name, "\\", "/")
	if strings.HasPrefix(normalized, "__MACOSX/") || strings.Contains(normalized, "/__MACOSX/") {
		return true
	}
	base := filepath.Base(normalized)
	return strings.HasPrefix(base, "._")
}

func validateArchiveEntryPath(entryName string) (string, error) {
	if strings.ContainsRune(entryName, '\x00') || hasControlChars(entryName) {
		return "", fmt.Errorf("archive entry contains control characters: %w", ErrArchiveUnsafe)
	}
	if strings.Contains(entryName, "\\") {
		return "", fmt.Errorf("archive entry %q contains backslash: %w", entryName, ErrArchiveUnsafe)
	}
	cleanEntry := filepath.Clean(filepath.FromSlash(entryName))
	if filepath.IsAbs(cleanEntry) || cleanEntry == "." || cleanEntry == ".." || strings.HasPrefix(cleanEntry, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("archive entry %q escapes destination: %w", entryName, ErrArchiveUnsafe)
	}
	return cleanEntry, nil
}

func resolveArchiveTarget(absDest, entryName string) (string, error) {
	cleanEntry, err := validateArchiveEntryPath(entryName)
	if err != nil {
		return "", err
	}
	targetPath := filepath.Join(absDest, cleanEntry)
	rel, err := filepath.Rel(absDest, targetPath)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", fmt.Errorf("archive entry %q escapes destination: %w", entryName, ErrArchiveUnsafe)
	}
	return targetPath, nil
}

func extractArchiveEntry(f *zip.File, targetPath string, maxRemaining int64, buf []byte) (int64, error) {
	rc, err := f.Open()
	if err != nil {
		return 0, fmt.Errorf("open archive entry %q: %w", f.Name, ErrArchiveUnsafe)
	}
	defer func() {
		_ = rc.Close()
	}()

	if err := os.MkdirAll(filepath.Dir(targetPath), 0o750); err != nil {
		return 0, fmt.Errorf("create entry parent directory: %w", err)
	}

	out, err := os.OpenFile(targetPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600) //nolint:gosec // Path containment verified by resolveArchiveTarget.
	if err != nil {
		return 0, fmt.Errorf("create extracted file: %w", err)
	}

	written, copyErr := io.CopyBuffer(out, io.LimitReader(rc, maxRemaining+1), buf)
	closeErr := out.Close()
	if copyErr != nil {
		_ = os.Remove(targetPath)
		return 0, fmt.Errorf("extract archive entry %q: %w", f.Name, ErrArchiveUnsafe)
	}
	if closeErr != nil {
		_ = os.Remove(targetPath)
		return 0, fmt.Errorf("close extracted file: %w", closeErr)
	}
	if written > maxRemaining {
		_ = os.Remove(targetPath)
		return 0, fmt.Errorf("archive entry %q exceeds decompression budget: %w", f.Name, ErrArchiveUnsafe)
	}
	return written, nil
}

func safeMultiplyInt64(a, b int64) int64 {
	if a <= 0 || b <= 0 {
		return 0
	}
	if a > math.MaxInt64/b {
		return math.MaxInt64
	}
	return a * b
}

func sanitizePDFText(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r >= 0x20 && r <= 0x7e {
			b.WriteRune(r)
		}
	}
	return strings.TrimSpace(b.String())
}

func escapePDFString(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\', '(', ')':
			b.WriteByte('\\')
			b.WriteByte(s[i])
		default:
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

func escapeXMLText(s string) string {
	replacer := strings.NewReplacer(
		"&", "&amp;",
		"<", "&lt;",
		">", "&gt;",
		"\"", "&quot;",
		"'", "&apos;",
	)
	return replacer.Replace(s)
}
