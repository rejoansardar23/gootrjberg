package worker

import (
	"bufio"
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"math/bits"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// RoaringBitmap is a compact chunked bitmap indexed by high 16-bit chunk keys
// with 64K-bit dense containers for sub-millisecond 10M-scale intersections.
type RoaringBitmap struct {
	chunks map[uint16]*[1024]uint64
}

// R22BitmapAuthorizer is a thread-safe tenant-scoped permission bitmap store
// supporting ZedToken snapshots and standalone local RBAC bitmap fallback.
type R22BitmapAuthorizer struct {
	mu           sync.RWMutex
	tenantDocs   map[string]*RoaringBitmap
	permBitmaps  map[string]map[uint8]*RoaringBitmap
	zedSnapshots map[string]map[string]*RoaringBitmap
}

// FederatedIndex is a thread-safe multi-pool document index with inverted
// roaring bitmaps for tenant, source pool, status, tag, and stage predicates.
type FederatedIndex struct {
	mu            sync.RWMutex
	authz         *R22BitmapAuthorizer
	nextDocID     uint32
	docs          map[uint32]IndexedDocument
	tenantBitmaps map[string]*RoaringBitmap
	sourceBitmaps map[string]map[string]*RoaringBitmap
	statusBitmaps map[string]map[string]*RoaringBitmap
	tagBitmaps    map[string]map[string]*RoaringBitmap
	stageBitmaps  map[string]map[string]*RoaringBitmap
}

// QueryMemoryTracker enforces a per-query memory ceiling and manages
// deterministic 0o600 spill-to-disk files with guaranteed cleanup.
type QueryMemoryTracker struct {
	mu                sync.Mutex
	ceilingBytes      int64
	currentBytes      int64
	peakBytes         int64
	spillDir          string
	spillFiles        map[string]spillIdentity
	spilledBytes      int64
	spillFilesCreated int
	spillFilesCleaned int
	spilledToDisk     bool
}

// QueryPlanner plans and executes federated queries using R22 pre-filter
// bitmaps, predicate pushdown, bounded memory spilling, and RRF fusion.
type QueryPlanner struct {
	index        *FederatedIndex
	authz        *R22BitmapAuthorizer
	cursorSecret []byte
	spillDir     string
}

type spillIdentity struct {
	info   os.FileInfo
	digest []byte
}

type scoredDoc struct {
	score     float64
	id, group uint32
}

const (
	r22ModeZedSnapshot = "zed_token_bitmap"
	r22ModeLocalRBAC   = "local_rbac_bitmap"

	benchmarkMaxSampleDocs = 1000
	baseHitMemoryBytes     = 256
)

// NewRoaringBitmap creates an empty [RoaringBitmap].
func NewRoaringBitmap() *RoaringBitmap {
	return &RoaringBitmap{
		chunks: make(map[uint16]*[1024]uint64),
	}
}

// Add inserts docID into the bitmap.
func (b *RoaringBitmap) Add(docID uint32) {
	if b == nil {
		return
	}
	if b.chunks == nil {
		b.chunks = make(map[uint16]*[1024]uint64)
	}
	hi := uint16(docID >> 16) //nolint:gosec // high 16 bits fit in uint16
	lo := docID & 0xFFFF
	chunk, ok := b.chunks[hi]
	if !ok {
		chunk = new([1024]uint64)
		b.chunks[hi] = chunk
	}
	chunk[lo>>6] |= uint64(1) << (lo & 63)
}

// Remove deletes docID from the bitmap if present.
func (b *RoaringBitmap) Remove(docID uint32) {
	if b == nil || len(b.chunks) == 0 {
		return
	}
	hi := uint16(docID >> 16) //nolint:gosec // high 16 bits fit in uint16
	chunk, ok := b.chunks[hi]
	if !ok {
		return
	}
	lo := docID & 0xFFFF
	chunk[lo>>6] &^= uint64(1) << (lo & 63)
}

// Contains reports whether docID is set in the bitmap.
func (b *RoaringBitmap) Contains(docID uint32) bool {
	if b == nil || len(b.chunks) == 0 {
		return false
	}
	hi := uint16(docID >> 16) //nolint:gosec // high 16 bits fit in uint16
	chunk, ok := b.chunks[hi]
	if !ok {
		return false
	}
	lo := docID & 0xFFFF
	return (chunk[lo>>6] & (uint64(1) << (lo & 63))) != 0
}

// Cardinality returns the number of set document IDs in the bitmap.
func (b *RoaringBitmap) Cardinality() uint64 {
	if b == nil || len(b.chunks) == 0 {
		return 0
	}
	var total uint64
	for _, chunk := range b.chunks {
		for i := range chunk {
			total += uint64(bits.OnesCount64(chunk[i])) //nolint:gosec // OnesCount64 returns 0..64
		}
	}
	return total
}

// And returns a new [RoaringBitmap] containing the intersection of b and other.
func (b *RoaringBitmap) And(other *RoaringBitmap) *RoaringBitmap {
	out := NewRoaringBitmap()
	if b == nil || other == nil || len(b.chunks) == 0 || len(other.chunks) == 0 {
		return out
	}
	small, large := b, other
	if len(other.chunks) < len(b.chunks) {
		small, large = other, b
	}
	for hi, sc := range small.chunks {
		lc, ok := large.chunks[hi]
		if !ok {
			continue
		}
		var res [1024]uint64
		var nonZero uint64
		for i := range res {
			w := sc[i] & lc[i]
			res[i] = w
			nonZero |= w
		}
		if nonZero != 0 {
			copied := res
			out.chunks[hi] = &copied
		}
	}
	return out
}

// Or returns a new [RoaringBitmap] containing the union of b and other.
func (b *RoaringBitmap) Or(other *RoaringBitmap) *RoaringBitmap {
	if b == nil && other == nil {
		return NewRoaringBitmap()
	}
	if b == nil || len(b.chunks) == 0 {
		return other.Clone()
	}
	if other == nil || len(other.chunks) == 0 {
		return b.Clone()
	}
	out := b.Clone()
	for hi, oc := range other.chunks {
		if dst, ok := out.chunks[hi]; ok {
			for i := range dst {
				dst[i] |= oc[i]
			}
			continue
		}
		copied := *oc
		out.chunks[hi] = &copied
	}
	return out
}

// ForEach invokes fn for every set document ID in ascending order until fn returns false.
func (b *RoaringBitmap) ForEach(fn func(docID uint32) bool) {
	if b == nil || fn == nil || len(b.chunks) == 0 {
		return
	}
	keys := make([]uint16, 0, len(b.chunks))
	for hi := range b.chunks {
		keys = append(keys, hi)
	}
	slices.Sort(keys)
	for _, hi := range keys {
		chunk := b.chunks[hi]
		base := uint32(hi) << 16
		for wordIdx := range chunk {
			w := chunk[wordIdx]
			for w != 0 {
				tz := bits.TrailingZeros64(w)
				docID := base | uint32(wordIdx<<6) | uint32(tz) //nolint:gosec // wordIdx in [0,1023], tz in [0,63]
				if !fn(docID) {
					return
				}
				w &= w - 1
			}
		}
	}
}

// Clone returns a deep copy of the bitmap.
func (b *RoaringBitmap) Clone() *RoaringBitmap {
	out := NewRoaringBitmap()
	if b == nil || len(b.chunks) == 0 {
		return out
	}
	out.chunks = make(map[uint16]*[1024]uint64, len(b.chunks))
	for hi, chunk := range b.chunks {
		copied := *chunk
		out.chunks[hi] = &copied
	}
	return out
}

func (b *RoaringBitmap) addRange(start, end uint32) {
	if b == nil || end < start {
		return
	}
	if b.chunks == nil {
		b.chunks = make(map[uint16]*[1024]uint64)
	}
	cur := start
	for cur <= end {
		hi := uint16(cur >> 16) //nolint:gosec // high 16 bits fit in uint16
		chunk, ok := b.chunks[hi]
		if !ok {
			chunk = new([1024]uint64)
			b.chunks[hi] = chunk
		}
		chunkEnd := (uint32(hi) << 16) | 0xFFFF
		limit := min(end, chunkEnd)

		loStart := cur & 0xFFFF
		loEnd := limit & 0xFFFF
		wStart := loStart >> 6
		wEnd := loEnd >> 6
		bStart := loStart & 63
		bEnd := loEnd & 63

		if wStart == wEnd {
			mask := (^uint64(0) << bStart) & (^uint64(0) >> (63 - bEnd))
			chunk[wStart] |= mask
		} else {
			chunk[wStart] |= ^uint64(0) << bStart
			for w := wStart + 1; w < wEnd; w++ {
				chunk[w] = ^uint64(0)
			}
			chunk[wEnd] |= ^uint64(0) >> (63 - bEnd)
		}

		if limit == ^uint32(0) {
			break
		}
		cur = limit + 1
	}
}

// NewR22BitmapAuthorizer creates an empty [R22BitmapAuthorizer].
func NewR22BitmapAuthorizer() *R22BitmapAuthorizer {
	return &R22BitmapAuthorizer{
		tenantDocs:   make(map[string]*RoaringBitmap),
		permBitmaps:  make(map[string]map[uint8]*RoaringBitmap),
		zedSnapshots: make(map[string]map[string]*RoaringBitmap),
	}
}

// Grant authorizes docID for tenantID with the specified permission bitmask.
func (a *R22BitmapAuthorizer) Grant(tenantID string, docID uint32, permBits uint64) {
	if a == nil || tenantID == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()

	bm, ok := a.tenantDocs[tenantID]
	if !ok {
		bm = NewRoaringBitmap()
		a.tenantDocs[tenantID] = bm
	}
	bm.Add(docID)

	if permBits == 0 {
		return
	}
	pMap, ok := a.permBitmaps[tenantID]
	if !ok {
		pMap = make(map[uint8]*RoaringBitmap)
		a.permBitmaps[tenantID] = pMap
	}
	rem := permBits
	for rem != 0 {
		bit := uint8(bits.TrailingZeros64(rem)) //nolint:gosec // TrailingZeros64 returns 0..63
		pbm, exists := pMap[bit]
		if !exists {
			pbm = NewRoaringBitmap()
			pMap[bit] = pbm
		}
		pbm.Add(docID)
		rem &= rem - 1
	}
}

func (a *R22BitmapAuthorizer) grantBitmap(tenantID string, allowed *RoaringBitmap) {
	if a == nil || tenantID == "" || allowed == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()

	if existing, ok := a.tenantDocs[tenantID]; ok {
		a.tenantDocs[tenantID] = existing.Or(allowed)
	} else {
		a.tenantDocs[tenantID] = allowed.Clone()
	}
}

// Revoke removes docID from tenantID's authorization and permission bitmaps.
func (a *R22BitmapAuthorizer) Revoke(tenantID string, docID uint32) {
	if a == nil || tenantID == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()

	for _, snapshot := range a.zedSnapshots[tenantID] {
		snapshot.Remove(docID)
	}
	if bm, ok := a.tenantDocs[tenantID]; ok {
		bm.Remove(docID)
	}
	if pMap, ok := a.permBitmaps[tenantID]; ok {
		for _, pbm := range pMap {
			pbm.Remove(docID)
		}
	}
}

// RegisterZedToken stores a tenant-scoped ZedToken consistency snapshot bitmap.
func (a *R22BitmapAuthorizer) RegisterZedToken(tenantID, zedToken string, allowed *RoaringBitmap) {
	if a == nil || tenantID == "" || zedToken == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()

	snaps, ok := a.zedSnapshots[tenantID]
	if !ok {
		snaps = make(map[string]*RoaringBitmap)
		a.zedSnapshots[tenantID] = snaps
	}
	snaps[zedToken] = allowed.Clone()
}

// PreFilterBitmap returns the tenant-scoped pre-filter bitmap and the
// authorization mode ("zed_token_bitmap" or "local_rbac_bitmap").
func (a *R22BitmapAuthorizer) PreFilterBitmap(tenantID, zedToken string, requiredPerm uint64) (*RoaringBitmap, string) {
	if a == nil || tenantID == "" {
		return NewRoaringBitmap(), r22ModeLocalRBAC
	}
	a.mu.RLock()
	defer a.mu.RUnlock()

	if zedToken != "" {
		if snaps, ok := a.zedSnapshots[tenantID]; ok {
			if snap, exists := snaps[zedToken]; exists {
				return snap.Clone(), r22ModeZedSnapshot
			}
		}
	}

	base, ok := a.tenantDocs[tenantID]
	if !ok {
		return NewRoaringBitmap(), r22ModeLocalRBAC
	}
	if requiredPerm == 0 {
		return base.Clone(), r22ModeLocalRBAC
	}

	pMap, ok := a.permBitmaps[tenantID]
	if !ok {
		return NewRoaringBitmap(), r22ModeLocalRBAC
	}

	result := base.Clone()
	rem := requiredPerm
	for rem != 0 {
		bit := uint8(bits.TrailingZeros64(rem)) //nolint:gosec // TrailingZeros64 returns 0..63
		pbm, exists := pMap[bit]
		if !exists {
			return NewRoaringBitmap(), r22ModeLocalRBAC
		}
		result = result.And(pbm)
		rem &= rem - 1
	}
	return result, r22ModeLocalRBAC
}

// NewFederatedIndex creates a new [FederatedIndex] backed by authz.
func NewFederatedIndex(authz *R22BitmapAuthorizer) *FederatedIndex {
	if authz == nil {
		authz = NewR22BitmapAuthorizer()
	}
	return &FederatedIndex{
		authz:         authz,
		docs:          make(map[uint32]IndexedDocument),
		tenantBitmaps: make(map[string]*RoaringBitmap),
		sourceBitmaps: make(map[string]map[string]*RoaringBitmap),
		statusBitmaps: make(map[string]map[string]*RoaringBitmap),
		tagBitmaps:    make(map[string]map[string]*RoaringBitmap),
		stageBitmaps:  make(map[string]map[string]*RoaringBitmap),
	}
}

// IndexDocument validates and indexes a single document into the tenant's bitmaps
// and grants its permissions in the authorizer.
func (idx *FederatedIndex) IndexDocument(doc IndexedDocument) error {
	if err := validateIndexedDocument(doc); err != nil {
		return err
	}

	idx.mu.Lock()
	if doc.DocID == 0 {
		if idx.nextDocID == math.MaxUint32 {
			idx.mu.Unlock()
			return fmt.Errorf("document ID space exhausted: %w", ErrValidation)
		}
		idx.nextDocID++
		doc.DocID = idx.nextDocID
	} else {
		if existing, exists := idx.docs[doc.DocID]; exists && existing.TenantID == doc.TenantID {
			idx.sourceBitmaps[existing.TenantID][existing.SourcePool].Remove(doc.DocID)
			if existing.Status != "" {
				idx.statusBitmaps[existing.TenantID][existing.Status].Remove(doc.DocID)
			}
			if existing.StageOp != "" {
				idx.stageBitmaps[existing.TenantID][existing.StageOp].Remove(doc.DocID)
			}
			for _, tag := range existing.Tags {
				if bm := idx.tagBitmaps[existing.TenantID][strings.TrimSpace(tag)]; bm != nil {
					bm.Remove(doc.DocID)
				}
			}
			idx.authz.Revoke(existing.TenantID, doc.DocID)
		}
		if existing, exists := idx.docs[doc.DocID]; exists && existing.TenantID != doc.TenantID {
			idx.mu.Unlock()
			return fmt.Errorf("doc_id %d belongs to another tenant: %w", doc.DocID, ErrForbidden)
		}
		if doc.DocID > idx.nextDocID {
			idx.nextDocID = doc.DocID
		}
	}

	stored := cloneIndexedDocument(doc)
	idx.docs[stored.DocID] = stored

	getOrCreateBitmap(idx.tenantBitmaps, stored.TenantID).Add(stored.DocID)
	getOrCreateNestedBitmap(idx.sourceBitmaps, stored.TenantID, stored.SourcePool).Add(stored.DocID)
	if stored.Status != "" {
		getOrCreateNestedBitmap(idx.statusBitmaps, stored.TenantID, stored.Status).Add(stored.DocID)
	}
	if stored.StageOp != "" {
		getOrCreateNestedBitmap(idx.stageBitmaps, stored.TenantID, stored.StageOp).Add(stored.DocID)
	}
	for _, tag := range stored.Tags {
		trimmed := strings.TrimSpace(tag)
		if trimmed != "" {
			getOrCreateNestedBitmap(idx.tagBitmaps, stored.TenantID, trimmed).Add(stored.DocID)
		}
	}
	idx.authz.Grant(stored.TenantID, stored.DocID, stored.PermissionBits)
	idx.mu.Unlock()
	return nil
}

// IndexBatch validates tenant ownership for every document and indexes the batch.
func (idx *FederatedIndex) IndexBatch(tenantID string, docs []IndexedDocument) (int, error) {
	if err := ValidateTenantID(tenantID); err != nil {
		return 0, err
	}
	for i, doc := range docs {
		if doc.TenantID != tenantID {
			return 0, fmt.Errorf("document[%d] tenant_id %q does not match %q: %w", i, doc.TenantID, tenantID, ErrForbidden)
		}
		if err := validateIndexedDocument(doc); err != nil {
			return 0, fmt.Errorf("document[%d]: %w", i, err)
		}
	}
	indexed := 0
	for i, doc := range docs {
		if err := idx.IndexDocument(doc); err != nil {
			return indexed, fmt.Errorf("index document[%d]: %w", i, err)
		}
		indexed++
	}
	return indexed, nil
}

// DocumentCountForTenant returns the number of indexed document IDs owned by tenantID.
func (idx *FederatedIndex) DocumentCountForTenant(tenantID string) uint64 {
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	if bm, ok := idx.tenantBitmaps[tenantID]; ok {
		return bm.Cardinality()
	}
	return 0
}

// DocumentCount returns the total number of indexed document IDs across all tenants.
func (idx *FederatedIndex) DocumentCount() uint64 {
	if idx == nil {
		return 0
	}
	idx.mu.RLock()
	defer idx.mu.RUnlock()

	var total uint64
	for _, bm := range idx.tenantBitmaps {
		total += bm.Cardinality()
	}
	return total
}

// SourcesForTenant returns a sorted list of source pools indexed for tenantID.
func (idx *FederatedIndex) SourcesForTenant(tenantID string) []string {
	if idx == nil || tenantID == "" {
		return nil
	}
	idx.mu.RLock()
	defer idx.mu.RUnlock()

	return idx.sourcesForTenantLocked(tenantID)
}

func (idx *FederatedIndex) sourcesForTenantLocked(tenantID string) []string {
	srcMap, ok := idx.sourceBitmaps[tenantID]
	if !ok || len(srcMap) == 0 {
		return nil
	}
	out := make([]string, 0, len(srcMap))
	for src := range srcMap {
		out = append(out, src)
	}
	slices.Sort(out)
	return out
}

// SeedLargeBitmapForBenchmark populates 10M-scale roaring bitmaps and
// representative matched documents for fast large-scale benchmarking.
func (idx *FederatedIndex) SeedLargeBitmapForBenchmark(tenantID, sourcePool, status string, totalDocs, matchEvery uint32) {
	if idx == nil || totalDocs == 0 || tenantID == "" || sourcePool == "" {
		return
	}
	if matchEvery == 0 {
		matchEvery = 1
	}

	tenantBM := NewRoaringBitmap()
	tenantBM.addRange(1, totalDocs)

	statusBM := NewRoaringBitmap()
	if matchEvery == 1 {
		statusBM.addRange(1, totalDocs)
	} else {
		for id := matchEvery; id <= totalDocs; id += matchEvery {
			statusBM.Add(id)
			if totalDocs-id < matchEvery {
				break
			}
		}
	}

	idx.mu.Lock()
	if existing, ok := idx.tenantBitmaps[tenantID]; ok {
		idx.tenantBitmaps[tenantID] = existing.Or(tenantBM)
	} else {
		idx.tenantBitmaps[tenantID] = tenantBM
	}

	srcMap, ok := idx.sourceBitmaps[tenantID]
	if !ok {
		srcMap = make(map[string]*RoaringBitmap)
		idx.sourceBitmaps[tenantID] = srcMap
	}
	if existing, exists := srcMap[sourcePool]; exists {
		srcMap[sourcePool] = existing.Or(tenantBM)
	} else {
		srcMap[sourcePool] = tenantBM.Clone()
	}

	if status != "" {
		stMap, stOk := idx.statusBitmaps[tenantID]
		if !stOk {
			stMap = make(map[string]*RoaringBitmap)
			idx.statusBitmaps[tenantID] = stMap
		}
		if existing, exists := stMap[status]; exists {
			stMap[status] = existing.Or(statusBM)
		} else {
			stMap[status] = statusBM
		}
	}

	nowUnix := time.Now().UTC().Unix()
	samples := 0
	for id := matchEvery; id <= totalDocs && samples < benchmarkMaxSampleDocs; id += matchEvery {
		idx.docs[id] = IndexedDocument{
			DocID:         id,
			ExternalID:    fmt.Sprintf("bench-%s-%d", sourcePool, id),
			TenantID:      tenantID,
			SourcePool:    sourcePool,
			Status:        status,
			Score:         1.0 / float64(samples+1),
			PayloadBytes:  256,
			CreatedAtUnix: nowUnix,
		}
		samples++
		if totalDocs-id < matchEvery {
			break
		}
	}
	if totalDocs > idx.nextDocID {
		idx.nextDocID = totalDocs
	}
	idx.authz.grantBitmap(tenantID, tenantBM)
	idx.mu.Unlock()
}

func validateIndexedDocument(doc IndexedDocument) error {
	if err := ValidateTenantID(doc.TenantID); err != nil {
		return err
	}
	if err := ValidateSafeIdentifier(doc.SourcePool); err != nil {
		return fmt.Errorf("invalid source_pool: %w", err)
	}
	if err := ValidateSafeIdentifier(doc.ExternalID); err != nil {
		return fmt.Errorf("invalid external_id: %w", err)
	}
	if doc.PayloadBytes < 0 || doc.PayloadBytes > 1<<50 || len(doc.Attributes) > 256 {
		return fmt.Errorf("document bounds exceeded: %w", ErrValidation)
	}
	if len(doc.Tags) > MaxTagsPerDocument {
		return fmt.Errorf("tags exceeds max %d: %w", MaxTagsPerDocument, ErrValidation)
	}
	return nil
}

func cloneIndexedDocument(doc IndexedDocument) IndexedDocument {
	cp := doc
	cp.Status = strings.TrimSpace(doc.Status)
	cp.StageOp = strings.TrimSpace(doc.StageOp)
	if len(doc.Tags) > 0 {
		cp.Tags = slices.Clone(doc.Tags)
	}
	if len(doc.Attributes) > 0 {
		cp.Attributes = make(map[string]string, len(doc.Attributes))
		maps.Copy(cp.Attributes, doc.Attributes)
	}
	return cp
}

func getOrCreateBitmap(m map[string]*RoaringBitmap, key string) *RoaringBitmap {
	bm, ok := m[key]
	if !ok {
		bm = NewRoaringBitmap()
		m[key] = bm
	}
	return bm
}

func getOrCreateNestedBitmap(m map[string]map[string]*RoaringBitmap, outer, inner string) *RoaringBitmap {
	sub, ok := m[outer]
	if !ok {
		sub = make(map[string]*RoaringBitmap)
		m[outer] = sub
	}
	return getOrCreateBitmap(sub, inner)
}

// NewQueryMemoryTracker creates a [QueryMemoryTracker] with ceilingBytes
// (defaulting to [MaxQueryMemoryBytes]) and validates spillDir against path traversal.
func NewQueryMemoryTracker(ceilingBytes int64, spillDir string) (*QueryMemoryTracker, error) {
	if ceilingBytes <= 0 || ceilingBytes > MaxQueryMemoryBytes {
		ceilingBytes = MaxQueryMemoryBytes
	}
	if spillDir != "" && HasPathTraversal(spillDir) {
		return nil, fmt.Errorf("unsafe spill directory %q: %w", spillDir, ErrPathTraversal)
	}
	return &QueryMemoryTracker{
		ceilingBytes: ceilingBytes,
		spillDir:     spillDir,
	}, nil
}

// Track updates tracked query memory by deltaBytes and reports whether the
// configured memory ceiling was exceeded.
func (t *QueryMemoryTracker) Track(deltaBytes int64) (bool, error) {
	if t == nil {
		return false, fmt.Errorf("query memory tracker is nil: %w", ErrValidation)
	}
	t.mu.Lock()
	defer t.mu.Unlock()

	if deltaBytes > math.MaxInt64-t.currentBytes {
		return false, ErrMemoryLimitExceeded
	}
	next := max(t.currentBytes+deltaBytes, 0)
	if next > t.peakBytes {
		t.peakBytes = next
	}
	if next > t.ceilingBytes {
		t.spilledToDisk = true
		return true, nil
	}
	t.currentBytes = next
	return false, nil
}

// SpillHits writes hits as NDJSON to a temporary 0o600 file and records it for cleanup.
func (t *QueryMemoryTracker) SpillHits(hits []FusedHit) (string, error) {
	if t == nil {
		return "", fmt.Errorf("query memory tracker is nil: %w", ErrValidation)
	}
	dir := t.spillDir
	if dir == "" {
		dir = os.TempDir()
	}
	if HasPathTraversal(dir) {
		return "", fmt.Errorf("unsafe spill directory %q: %w", dir, ErrPathTraversal)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("create spill directory: %w", err)
	}

	f, err := os.CreateTemp(dir, "gootrjberg-f06-spill-*.ndjson")
	if err != nil {
		return "", fmt.Errorf("create spill file: %w", err)
	}
	path := f.Name()

	cleanupOnErr := func(opErr error) (string, error) {
		_ = f.Close()
		_ = os.Remove(path)
		return "", opErr
	}

	if err := f.Chmod(0o600); err != nil {
		return cleanupOnErr(fmt.Errorf("chmod spill file: %w", err))
	}

	digest := sha256.New()
	bw := bufio.NewWriter(io.MultiWriter(f, digest))
	var written int64
	for _, hit := range hits {
		raw, marshalErr := json.Marshal(hit)
		if marshalErr != nil {
			return cleanupOnErr(fmt.Errorf("marshal spilled hit: %w", marshalErr))
		}
		n, writeErr := bw.Write(raw)
		if writeErr != nil {
			return cleanupOnErr(fmt.Errorf("write spilled hit: %w", writeErr))
		}
		written += int64(n)
		if nlErr := bw.WriteByte('\n'); nlErr != nil {
			return cleanupOnErr(fmt.Errorf("write spill newline: %w", nlErr))
		}
		written++
	}
	if err := bw.Flush(); err != nil {
		return cleanupOnErr(fmt.Errorf("flush spill buffer: %w", err))
	}
	if err := f.Sync(); err != nil {
		return cleanupOnErr(fmt.Errorf("sync spill file: %w", err))
	}
	info, err := f.Stat()
	if err != nil {
		return cleanupOnErr(fmt.Errorf("stat spill: %w", err))
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return "", fmt.Errorf("close spill file: %w", err)
	}

	t.mu.Lock()
	t.spilledToDisk = true
	t.spilledBytes += written
	t.spillFilesCreated++
	if t.spillFiles == nil {
		t.spillFiles = make(map[string]spillIdentity)
	}
	t.spillFiles[filepath.Clean(path)] = spillIdentity{info: info, digest: digest.Sum(nil)}
	t.currentBytes = 0
	t.mu.Unlock()

	return path, nil
}

// ReadSpilledHits reads NDJSON-encoded hits back from a spill file path.
func (t *QueryMemoryTracker) ReadSpilledHits(path string) ([]FusedHit, error) {
	if path == "" || HasPathTraversal(path) {
		return nil, fmt.Errorf("invalid spill path %q: %w", path, ErrPathTraversal)
	}
	if t == nil {
		return nil, ErrValidation
	}
	cleanPath := filepath.Clean(path)
	t.mu.Lock()
	owned, ok := t.spillFiles[cleanPath]
	t.mu.Unlock()
	if !ok || !owned.matches(cleanPath) {
		return nil, fmt.Errorf("spill not owned by this query: %w", ErrValidation)
	}
	f, err := os.Open(cleanPath) //nolint:gosec // G304: path validated against traversal
	if err != nil {
		return nil, fmt.Errorf("open spill file: %w", err)
	}
	defer func() {
		_ = f.Close()
	}()

	var hits []FusedHit
	info, err := f.Stat()
	if err != nil || !os.SameFile(info, owned.info) || info.Size() != owned.info.Size() {
		return nil, fmt.Errorf("unexpected spill file: %w", ErrValidation)
	}
	digest := sha256.New()
	scanner := bufio.NewScanner(io.TeeReader(io.LimitReader(f, info.Size()+1), digest))
	scanner.Buffer(make([]byte, 64*1024), MaxPayloadBytes)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var hit FusedHit
		if err := json.Unmarshal([]byte(line), &hit); err != nil {
			return nil, fmt.Errorf("unmarshal spilled hit: %w", err)
		}
		hits = append(hits, hit)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scan spill file: %w", err)
	}
	if !hmac.Equal(digest.Sum(nil), owned.digest) {
		return nil, fmt.Errorf("spill contents changed: %w", ErrValidation)
	}
	return hits, nil
}

func (s spillIdentity) matches(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode().IsRegular() && os.SameFile(s.info, info)
}

// Cleanup removes all created spill files and returns the final [SpillMetrics].
func (t *QueryMemoryTracker) Cleanup() SpillMetrics {
	if t == nil {
		return SpillMetrics{}
	}
	t.mu.Lock()
	defer t.mu.Unlock()

	for p, owned := range t.spillFiles {
		if !owned.matches(p) {
			if _, err := os.Lstat(p); errors.Is(err, os.ErrNotExist) {
				t.spillFilesCleaned++
			}
			continue
		}
		if err := os.Remove(p); err == nil || errors.Is(err, os.ErrNotExist) {
			t.spillFilesCleaned++
		}
	}
	t.spillFiles = nil

	return SpillMetrics{
		MemoryCeilingBytes: t.ceilingBytes,
		PeakMemoryBytes:    t.peakBytes,
		SpilledToDisk:      t.spilledToDisk,
		SpilledBytes:       t.spilledBytes,
		SpillFilesCreated:  t.spillFilesCreated,
		SpillFilesCleaned:  t.spillFilesCleaned,
	}
}

// NewQueryPlanner creates a [QueryPlanner] wired to index, authz, cursorSecret, and spillDir.
func NewQueryPlanner(index *FederatedIndex, authz *R22BitmapAuthorizer, cursorSecret []byte, spillDir string) *QueryPlanner {
	if authz == nil && index != nil {
		authz = index.authz
	}
	if authz == nil {
		authz = NewR22BitmapAuthorizer()
	}
	if index == nil {
		index = NewFederatedIndex(authz)
	}
	return &QueryPlanner{
		index:        index,
		authz:        authz,
		cursorSecret: slices.Clone(cursorSecret),
		spillDir:     spillDir,
	}
}

// Plan builds a cost-based [QueryPlan] by intersecting R22 pre-filter bitmaps
// with pushed-down predicate bitmaps before scoring or fusion.
func (p *QueryPlanner) Plan(req *QueryRequest) (*QueryPlan, *RoaringBitmap, error) {
	if p == nil || p.index == nil || p.authz == nil {
		return nil, nil, fmt.Errorf("query planner is not initialized: %w", ErrValidation)
	}
	if req == nil {
		return nil, nil, fmt.Errorf("query request is nil: %w", ErrValidation)
	}
	if err := req.NormalizeAndValidate(req.TenantID); err != nil {
		return nil, nil, err
	}

	candidates, r22Mode := p.authz.PreFilterBitmap(req.TenantID, req.ZedToken, req.RequiredPermission)
	if r22Mode == r22ModeZedSnapshot {
		current, _ := p.authz.PreFilterBitmap(req.TenantID, "", req.RequiredPermission)
		candidates = candidates.And(current)
	}

	p.index.mu.RLock()
	if tenantBM, ok := p.index.tenantBitmaps[req.TenantID]; ok {
		candidates = candidates.And(tenantBM)
	} else {
		candidates = NewRoaringBitmap()
	}

	var selectedSources []string
	if len(req.Sources) > 0 {
		seen := make(map[string]struct{}, len(req.Sources))
		selectedSources = make([]string, 0, len(req.Sources))
		srcUnion := NewRoaringBitmap()
		srcMap := p.index.sourceBitmaps[req.TenantID]
		for _, src := range req.Sources {
			if _, dup := seen[src]; dup {
				continue
			}
			seen[src] = struct{}{}
			selectedSources = append(selectedSources, src)
			if bm, ok := srcMap[src]; ok {
				srcUnion = srcUnion.Or(bm)
			}
		}
		slices.Sort(selectedSources)
		candidates = candidates.And(srcUnion)
	} else {
		selectedSources = p.index.sourcesForTenantLocked(req.TenantID)
		if selectedSources == nil {
			selectedSources = []string{}
		}
	}

	pushed := make([]PredicateFilter, 0, len(req.Filters))
	residual := make([]PredicateFilter, 0, len(req.Filters))

	for _, f := range req.Filters {
		switch {
		case f.Field == "status" && f.Operator == "eq":
			candidates = intersectNestedBitmap(candidates, p.index.statusBitmaps, req.TenantID, f.Value)
			pushed = append(pushed, f)
		case f.Field == "source_pool" && f.Operator == "eq":
			candidates = intersectNestedBitmap(candidates, p.index.sourceBitmaps, req.TenantID, f.Value)
			pushed = append(pushed, f)
		case f.Field == "source_pool" && f.Operator == "in":
			union := NewRoaringBitmap()
			srcMap := p.index.sourceBitmaps[req.TenantID]
			for part := range strings.SplitSeq(f.Value, ",") {
				trimmed := strings.TrimSpace(part)
				if bm, ok := srcMap[trimmed]; ok {
					union = union.Or(bm)
				}
			}
			candidates = candidates.And(union)
			pushed = append(pushed, f)
		case f.Field == "tag" && f.Operator == "eq":
			candidates = intersectNestedBitmap(candidates, p.index.tagBitmaps, req.TenantID, f.Value)
			pushed = append(pushed, f)
		case f.Field == "stage_op" && f.Operator == "eq":
			candidates = intersectNestedBitmap(candidates, p.index.stageBitmaps, req.TenantID, f.Value)
			pushed = append(pushed, f)
		default:
			residual = append(residual, f)
		}
	}
	p.index.mu.RUnlock()

	candidateCount := candidates.Cardinality()
	estimatedCost := float64(candidateCount)*0.01 + float64(len(selectedSources))*1.5 + float64(len(residual))*0.5
	spillThreshold := req.MemoryBudgetBytes
	if spillThreshold <= 0 {
		spillThreshold = DefaultSpillThresholdBytes
	}

	plan := &QueryPlan{
		EstimatedCost:      estimatedCost,
		CandidateCount:     candidateCount,
		PushedPredicates:   pushed,
		ResidualPredicates: residual,
		SelectedSources:    selectedSources,
		R22FilterMode:      r22Mode,
		ZedToken:           req.ZedToken,
		RRFK:               req.RRFK,
		SpillThreshold:     spillThreshold,
		PlannedAt:          time.Now().UTC(),
	}
	plan.PlanChecksum = computePlanChecksum(req, plan)
	return plan, candidates, nil
}

// Execute runs the planned federated query, enforces cursor ownership and memory
// bounds with spill-to-disk, and returns RRF-fused paginated results.
func (p *QueryPlanner) Execute(ctx context.Context, req *QueryRequest, backendName string, degraded bool) (*QueryResult, error) {
	start := time.Now()
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("query context canceled: %w", err)
	}

	plan, candidates, err := p.Plan(req)
	if err != nil {
		return nil, err
	}

	offset := 0
	if req.Cursor != "" {
		cursorPayload, cursorErr := DecodeAndVerifyCursor(p.cursorSecret, req.Cursor, req.TenantID, plan.PlanChecksum)
		if cursorErr != nil {
			return nil, cursorErr
		}
		offset = cursorPayload.Offset
	}

	tracker, err := NewQueryMemoryTracker(plan.SpillThreshold, p.spillDir)
	if err != nil {
		return nil, err
	}
	defer tracker.Cleanup()

	page, totalMatched, err := p.rankPage(ctx, req, plan, candidates, tracker, offset)
	if err != nil {
		return nil, err
	}
	hasMore := offset < totalMatched && len(page) < totalMatched-offset
	nextCursor := ""
	if hasMore {
		nextCursor, err = EncodeCursor(p.cursorSecret, CursorPayload{
			TenantID:     req.TenantID,
			PlanChecksum: plan.PlanChecksum,
			Offset:       offset + len(page),
			IssuedAtUnix: time.Now().UTC().Unix(),
		})
		if err != nil {
			return nil, fmt.Errorf("encode next cursor: %w", err)
		}
	}

	spillMetrics := tracker.Cleanup()

	return &QueryResult{
		Plan:                 plan,
		Hits:                 page,
		TotalMatched:         totalMatched,
		NextCursor:           nextCursor,
		HasMore:              hasMore,
		Spill:                spillMetrics,
		BackendUsed:          backendName,
		DegradedFallbackUsed: degraded,
		DurationUs:           time.Since(start).Microseconds(),
	}, nil
}

// Rank by descending score, then by ascending ID to keep ties stable.
func compareScored(a, b scoredDoc) int {
	if a.score != b.score {
		return cmp.Compare(b.score, a.score)
	}
	return cmp.Compare(a.id, b.id)
}

// Keep a bounded worst-first heap per source. No source can contribute more
// than offset+limit rows to the requested prefix of the fused ordering.
func retainBest(group []scoredDoc, row scoredDoc) []scoredDoc {
	if len(group) < cap(group) {
		group = append(group, row)
		for i := len(group) - 1; i > 0; {
			parent := (i - 1) / 2
			if compareScored(group[parent], group[i]) >= 0 {
				break
			}
			group[parent], group[i] = group[i], group[parent]
			i = parent
		}
		return group
	}
	if len(group) == 0 || compareScored(row, group[0]) >= 0 {
		return group
	}
	group[0] = row
	for i := 0; 2*i+1 < len(group); {
		j := 2*i + 1
		if j+1 < len(group) && compareScored(group[j+1], group[j]) > 0 {
			j++
		}
		if compareScored(group[i], group[j]) >= 0 {
			break
		}
		group[i], group[j] = group[j], group[i]
		i = j
	}
	return group
}

// rankPage keeps compact 16-byte references while scoring. The index owns
// exactly one source per document ID. Equal source ranks therefore share an
// RRF score, with the document ID as a deterministic tie breaker. Materialize
// only the requested page, including when previous pages were spilled.
func (p *QueryPlanner) rankPage(ctx context.Context, req *QueryRequest, plan *QueryPlan, candidates *RoaringBitmap, tracker *QueryMemoryTracker, offset int) ([]FusedHit, int, error) {
	p.index.mu.RLock()
	defer p.index.mu.RUnlock()
	count := min(plan.CandidateCount, uint64(len(p.index.docs)))
	if count == 0 || len(plan.SelectedSources) == 0 {
		return []FusedHit{}, 0, nil
	}
	if offset < 0 || req.Limit <= 0 || tracker.ceilingBytes <= 0 {
		return nil, 0, ErrMemoryLimitExceeded
	}
	// Bound arithmetic before converting an untrusted cursor into a capacity.
	budget := tracker.ceilingBytes / 2
	slots := int(budget / 16)
	sources := len(plan.SelectedSources)
	var groups [][]scoredDoc
	if count > math.MaxInt {
		return nil, 0, ErrMemoryLimitExceeded
	}
	totalCandidates := int(count)
	capacity := totalCandidates
	if capacity > slots {
		if sources > slots/2 || offset > slots/sources-req.Limit-2 {
			return nil, 0, ErrMemoryLimitExceeded
		}
		capacity = (offset + req.Limit) * sources
	}
	reserved := int64(capacity) * 16
	if capacity < totalCandidates {
		reserved += int64(sources) * 32
	}
	if spill, err := tracker.Track(reserved); err != nil || spill {
		return nil, 0, ErrMemoryLimitExceeded
	}
	rows := make([]scoredDoc, 0, capacity)
	if capacity < totalCandidates {
		groups = make([][]scoredDoc, sources)
		for i := range groups {
			start := i * (offset + req.Limit)
			groups[i] = rows[start : start : start+offset+req.Limit]
		}
	}
	matched := 0
	tokens := tokenizeQuery(req.QueryText)
	// Grants and document content may have changed since the plan was built.
	// Read both under the same lock order used by IndexDocument.
	p.authz.mu.RLock()
	allowed := p.authz.tenantDocs[req.TenantID]
	snapshot := p.authz.zedSnapshots[req.TenantID][req.ZedToken]
	var permissions []*RoaringBitmap
	for mask := req.RequiredPermission; mask != 0; mask &= mask - 1 {
		bit := bits.TrailingZeros64(mask)
		permissions = append(permissions, p.authz.permBitmaps[req.TenantID][uint8(bit&63)])
	}
	candidates.ForEach(func(id uint32) bool {
		if ctx.Err() != nil {
			return false
		}
		if allowed == nil || !allowed.Contains(id) || (snapshot != nil && !snapshot.Contains(id)) {
			return true
		}
		for _, perm := range permissions {
			if perm == nil || !perm.Contains(id) {
				return true
			}
		}
		doc, ok := p.index.docs[id]
		if !ok || doc.TenantID != req.TenantID || !matchesResidualPredicates(doc, plan.ResidualPredicates) {
			return true
		}
		src, ok := slices.BinarySearch(plan.SelectedSources, doc.SourcePool)
		if ok && src >= 0 && src <= MaxQueryMemoryBytes {
			matched++
			row := scoredDoc{id: id, score: doc.Score + lexicalBoost(doc, tokens), group: uint32(src)}
			if groups == nil {
				rows = append(rows, row)
			} else {
				groups[src] = retainBest(groups[src], row)
			}
		}
		return true
	})
	p.authz.mu.RUnlock()
	if err := ctx.Err(); err != nil {
		return nil, 0, fmt.Errorf("query scan canceled: %w", err)
	}
	// Compact in source order. The write cursor never overtakes a source.
	for _, group := range groups {
		rows = append(rows, group...)
	}
	slices.SortFunc(rows, func(a, b scoredDoc) int {
		if a.group != b.group {
			return cmp.Compare(a.group, b.group)
		}
		return compareScored(a, b)
	})
	var previous, rank uint32
	for i, row := range rows {
		if i == 0 || row.group != previous {
			rank = 0
		}
		previous = row.group
		rank++
		rows[i].group = rank
	}
	slices.SortFunc(rows, func(a, b scoredDoc) int {
		if a.group != b.group {
			return cmp.Compare(a.group, b.group)
		}
		return cmp.Compare(a.id, b.id)
	})
	if offset >= len(rows) {
		return []FusedHit{}, matched, nil
	}
	pageRows := rows[offset:min(len(rows), offset+req.Limit)]
	var paths []string
	var batch []FusedHit
	var resultBytes int64
	for _, row := range pageRows {
		if err := ctx.Err(); err != nil {
			return nil, 0, fmt.Errorf("materialize page: %w", err)
		}
		doc := p.index.docs[row.id]
		size := estimateHitMemoryBytes(doc)
		resultBytes += size - doc.PayloadBytes
		if resultBytes > MaxStateFileBytes/2 {
			return nil, 0, ErrMemoryLimitExceeded
		}
		hit := FusedHit{DocID: doc.DocID, ExternalID: doc.ExternalID, TenantID: doc.TenantID, SourcePool: doc.SourcePool, Status: doc.Status, StageOp: doc.StageOp, Tags: slices.Clone(doc.Tags), RRFScore: 1 / (plan.RRFK + float64(row.group)), SourceRanks: map[string]int{doc.SourcePool: int(row.group)}, PayloadBytes: doc.PayloadBytes, CreatedAtUnix: doc.CreatedAtUnix, Attributes: cloneStringMap(doc.Attributes)}
		batch = append(batch, hit)
		spill, err := tracker.Track(size)
		if err != nil {
			return nil, 0, err
		}
		if spill {
			path, err := tracker.SpillHits(batch)
			if err != nil {
				return nil, 0, err
			}
			paths = append(paths, path)
			if overflow, trackErr := tracker.Track(reserved); trackErr != nil || overflow {
				return nil, 0, ErrMemoryLimitExceeded
			}
			batch = nil
		}
	}
	hits := make([]FusedHit, 0, len(pageRows))
	for _, path := range paths {
		chunk, err := tracker.ReadSpilledHits(path)
		if err != nil {
			return nil, 0, err
		}
		hits = append(hits, chunk...)
	}
	return mergeRRFHits(append(hits, batch...)), matched, nil
}

func intersectNestedBitmap(
	candidates *RoaringBitmap,
	nested map[string]map[string]*RoaringBitmap,
	tenantID, key string,
) *RoaringBitmap {
	sub, ok := nested[tenantID]
	if !ok {
		return NewRoaringBitmap()
	}
	bm, ok := sub[key]
	if !ok {
		return NewRoaringBitmap()
	}
	return candidates.And(bm)
}

func computePlanChecksum(req *QueryRequest, plan *QueryPlan) string {
	h := sha256.New()
	writePart := func(s string) {
		_, _ = h.Write([]byte(s))
		_, _ = h.Write([]byte{0})
	}
	writePart(req.TenantID)
	writePart(req.QueryText)
	writePart(plan.R22FilterMode)
	writePart(plan.ZedToken)
	writePart(strconv.FormatUint(req.RequiredPermission, 10))
	writePart(strconv.FormatFloat(plan.RRFK, 'f', 6, 64))
	for _, src := range plan.SelectedSources {
		writePart("src:" + src)
	}
	for _, f := range plan.PushedPredicates {
		writePart("push:" + f.Field + ":" + f.Operator + ":" + f.Value)
	}
	for _, f := range plan.ResidualPredicates {
		writePart("res:" + f.Field + ":" + f.Operator + ":" + f.Value)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func matchesResidualPredicates(doc IndexedDocument, predicates []PredicateFilter) bool {
	for _, f := range predicates {
		if !matchesSinglePredicate(doc, f) {
			return false
		}
	}
	return true
}

func matchesSinglePredicate(doc IndexedDocument, f PredicateFilter) bool {
	switch f.Field {
	case "created_at_unix":
		return matchInt64Predicate(doc.CreatedAtUnix, f.Operator, f.Value)
	case "payload_bytes":
		return matchInt64Predicate(doc.PayloadBytes, f.Operator, f.Value)
	case "score":
		return matchFloat64Predicate(doc.Score, f.Operator, f.Value)
	case "status":
		return matchStringPredicate(doc.Status, f.Operator, f.Value)
	case "source_pool":
		return matchStringPredicate(doc.SourcePool, f.Operator, f.Value)
	case "stage_op":
		return matchStringPredicate(doc.StageOp, f.Operator, f.Value)
	case "tag":
		for _, t := range doc.Tags {
			if matchStringPredicate(t, f.Operator, f.Value) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

func matchInt64Predicate(actual int64, op, target string) bool {
	want, err := strconv.ParseInt(target, 10, 64)
	if err != nil {
		return false
	}
	switch op {
	case "eq":
		return actual == want
	case "gte":
		return actual >= want
	case "lte":
		return actual <= want
	default:
		return false
	}
}

func matchFloat64Predicate(actual float64, op, target string) bool {
	want, err := strconv.ParseFloat(target, 64)
	if err != nil {
		return false
	}
	switch op {
	case "eq":
		return actual == want
	case "gte":
		return actual >= want
	case "lte":
		return actual <= want
	default:
		return false
	}
}

func matchStringPredicate(actual, op, target string) bool {
	switch op {
	case "eq":
		return actual == target
	case "contains":
		return strings.Contains(strings.ToLower(actual), strings.ToLower(target))
	case "in":
		for part := range strings.SplitSeq(target, ",") {
			if actual == strings.TrimSpace(part) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

func tokenizeQuery(queryText string) []string {
	if queryText == "" {
		return nil
	}
	return strings.Fields(strings.ToLower(queryText))
}

func lexicalBoost(doc IndexedDocument, tokens []string) float64 {
	if len(tokens) == 0 {
		return 0
	}
	ext := strings.ToLower(doc.ExternalID)
	src := strings.ToLower(doc.SourcePool)
	st := strings.ToLower(doc.Status)
	op := strings.ToLower(doc.StageOp)

	var boost float64
	for _, tok := range tokens {
		if strings.Contains(ext, tok) || strings.Contains(src, tok) || strings.Contains(st, tok) || strings.Contains(op, tok) {
			boost += 1.0
			continue
		}
		matched := false
		for _, tag := range doc.Tags {
			if strings.Contains(strings.ToLower(tag), tok) {
				matched = true
				break
			}
		}
		if !matched {
			for k, v := range doc.Attributes {
				if strings.Contains(strings.ToLower(k), tok) || strings.Contains(strings.ToLower(v), tok) {
					matched = true
					break
				}
			}
		}
		if matched {
			boost += 0.5
		}
	}
	return boost
}

func estimateHitMemoryBytes(doc IndexedDocument) int64 {
	size := int64(baseHitMemoryBytes) +
		int64(len(doc.ExternalID)+len(doc.TenantID)+len(doc.SourcePool)+len(doc.Status)+len(doc.StageOp))
	for _, t := range doc.Tags {
		size += int64(len(t)) + 16
	}
	for k, v := range doc.Attributes {
		size += int64(len(k)+len(v)) + 32
	}
	if doc.PayloadBytes > 0 {
		size += doc.PayloadBytes
	}
	return size
}

func cloneStringMap(m map[string]string) map[string]string {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]string, len(m))
	maps.Copy(out, m)
	return out
}

func mergeRRFHits(hits []FusedHit) []FusedHit {
	if len(hits) == 0 {
		return []FusedHit{}
	}
	byDoc := make(map[uint32]FusedHit, len(hits))
	for _, h := range hits {
		existing, ok := byDoc[h.DocID]
		if !ok {
			if h.SourceRanks == nil {
				h.SourceRanks = make(map[string]int)
			}
			byDoc[h.DocID] = h
			continue
		}
		existing.RRFScore += h.RRFScore
		maps.Copy(existing.SourceRanks, h.SourceRanks)
		byDoc[h.DocID] = existing
	}

	fused := make([]FusedHit, 0, len(byDoc))
	for _, h := range byDoc {
		fused = append(fused, h)
	}
	slices.SortFunc(fused, func(a, b FusedHit) int {
		if a.RRFScore != b.RRFScore {
			if a.RRFScore > b.RRFScore {
				return -1
			}
			return 1
		}
		if a.DocID < b.DocID {
			return -1
		}
		if a.DocID > b.DocID {
			return 1
		}
		return 0
	})
	return fused
}

// ComputeStepChecksum computes the deterministic SHA-256 hex digest for a
// single audit chain checkpoint.
func ComputeStepChecksum(
	recordID, tenantID, payloadSHA256, prevChecksum string,
	seq int,
	from, to JobStatus,
	ts time.Time,
	detail string,
) string {
	h := sha256.New()
	writeField := func(s string) {
		_, _ = h.Write([]byte(s))
		_, _ = h.Write([]byte{0})
	}
	writeField(recordID)
	writeField(tenantID)
	writeField(payloadSHA256)
	writeField(prevChecksum)
	writeField(strconv.Itoa(seq))
	writeField(string(from))
	writeField(string(to))
	writeField(ts.UTC().Format(time.RFC3339Nano))
	writeField(detail)
	return hex.EncodeToString(h.Sum(nil))
}

// TransitionState advances rec to the next valid [JobStatus] and appends a
// tamper-evident SHA-256 [AuditCheckpoint].
func TransitionState(rec *StateRecord, to JobStatus, detail string, now time.Time) error {
	if rec == nil {
		return fmt.Errorf("state record is nil: %w", ErrValidation)
	}
	if !IsValidTransition(rec.Status, to) {
		return fmt.Errorf("invalid transition from %q to %q: %w", rec.Status, to, ErrValidation)
	}
	ts := now.UTC()
	if len(rec.Checkpoints) > 0 {
		prevTS := rec.Checkpoints[len(rec.Checkpoints)-1].Timestamp
		if ts.Before(prevTS) {
			return fmt.Errorf("non-monotonic transition timestamp %s before %s: %w", ts.Format(time.RFC3339Nano), prevTS.Format(time.RFC3339Nano), ErrValidation)
		}
	}

	seq := len(rec.Checkpoints) + 1
	prev := rec.AuditChecksum
	checksum := ComputeStepChecksum(rec.ID, rec.TenantID, rec.PayloadSHA256, prev, seq, rec.Status, to, ts, detail)

	rec.Checkpoints = append(rec.Checkpoints, AuditCheckpoint{
		Seq:          seq,
		From:         rec.Status,
		To:           to,
		Timestamp:    ts,
		Detail:       detail,
		PrevChecksum: prev,
		Checksum:     checksum,
	})
	rec.Status = to
	rec.AuditChecksum = checksum
	rec.StepCount = seq
	rec.UpdatedAt = ts
	if IsTerminalStatus(to) {
		completed := ts
		rec.CompletedAt = &completed
	}
	return nil
}

// VerifyAuditChain validates the entire SHA-256 audit chain of rec from genesis
// to head using constant-time checksum verification.
func VerifyAuditChain(rec *StateRecord) error {
	if rec == nil {
		return fmt.Errorf("state record is nil: %w", ErrAuditTampered)
	}
	if len(rec.Checkpoints) == 0 {
		return fmt.Errorf("audit chain has no checkpoints: %w", ErrAuditTampered)
	}
	if rec.StepCount != len(rec.Checkpoints) {
		return fmt.Errorf("step_count %d does not match %d checkpoints: %w", rec.StepCount, len(rec.Checkpoints), ErrAuditTampered)
	}
	if !isHexSHA256(rec.AuditChecksum) {
		return fmt.Errorf("invalid head audit_checksum format: %w", ErrAuditTampered)
	}

	for i, cp := range rec.Checkpoints {
		expectedSeq := i + 1
		if cp.Seq != expectedSeq {
			return fmt.Errorf("checkpoint[%d] seq %d != %d: %w", i, cp.Seq, expectedSeq, ErrAuditTampered)
		}
		var expectedFrom JobStatus
		expectedPrev := ""
		if i > 0 {
			prevCP := rec.Checkpoints[i-1]
			expectedFrom = prevCP.To
			expectedPrev = prevCP.Checksum
			if cp.Timestamp.Before(prevCP.Timestamp) {
				return fmt.Errorf("checkpoint[%d] timestamp regressed: %w", i, ErrAuditTampered)
			}
		}
		if cp.From != expectedFrom {
			return fmt.Errorf("checkpoint[%d] from %q != %q: %w", i, cp.From, expectedFrom, ErrAuditTampered)
		}
		if !IsValidTransition(cp.From, cp.To) {
			return fmt.Errorf("checkpoint[%d] invalid transition %q -> %q: %w", i, cp.From, cp.To, ErrAuditTampered)
		}
		if !hmac.Equal([]byte(cp.PrevChecksum), []byte(expectedPrev)) {
			return fmt.Errorf("checkpoint[%d] prev_checksum mismatch: %w", i, ErrAuditTampered)
		}
		if !isHexSHA256(cp.Checksum) {
			return fmt.Errorf("checkpoint[%d] checksum is not valid hex sha256: %w", i, ErrAuditTampered)
		}
		expectedChecksum := ComputeStepChecksum(
			rec.ID,
			rec.TenantID,
			rec.PayloadSHA256,
			cp.PrevChecksum,
			cp.Seq,
			cp.From,
			cp.To,
			cp.Timestamp,
			cp.Detail,
		)
		if !hmac.Equal([]byte(cp.Checksum), []byte(expectedChecksum)) {
			return fmt.Errorf("checkpoint[%d] checksum mismatch: %w", i, ErrAuditTampered)
		}
	}

	last := rec.Checkpoints[len(rec.Checkpoints)-1]
	if last.To != rec.Status {
		return fmt.Errorf("head checkpoint status %q != record status %q: %w", last.To, rec.Status, ErrAuditTampered)
	}
	if !hmac.Equal([]byte(last.Checksum), []byte(rec.AuditChecksum)) {
		return fmt.Errorf("head checkpoint checksum != record audit_checksum: %w", ErrAuditTampered)
	}
	return nil
}
