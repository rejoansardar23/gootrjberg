package worker

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/labstack/echo/v5"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/gotenberg"
)

func TestMain(m *testing.M) {
	shutdown, err := gotenberg.StartTelemetry(gotenberg.TelemetryConfig{
		ServiceName:     "gootrjberg-worker-test",
		ServiceVersion:  "test",
		LogLevel:        gotenberg.ErrorLoggingLevel,
		LogStdFormat:    gotenberg.TextLoggingFormat,
		LogStdLevelCase: gotenberg.LowerLevelCase,
	})
	if err != nil {
		panic(err)
	}
	code := m.Run()
	_ = shutdown(context.Background())
	os.Exit(code)
}

type funcPoolExecutor struct {
	fn func(ctx context.Context, req *QueryRequest) (*QueryResult, error)
}

func (f funcPoolExecutor) Execute(ctx context.Context, req *QueryRequest) (*QueryResult, error) {
	return f.fn(ctx, req)
}

func newTestEchoServer(t *testing.T, svc *Service) *httptest.Server {
	t.Helper()
	e := echo.New()
	e.POST(BaseRoute, svc.HandleCreateQuery)
	e.GET(BaseRoute+"/:id", svc.HandleGetJob)
	e.GET(BaseRoute+"/:id/events", svc.HandleStreamEvents)
	e.POST(GraphQLRoute, svc.HandleGraphQL)
	e.POST(StreamRoute, svc.HandleStreamArrowBatch)
	e.POST(IndexRoute, svc.HandleIndexBatch)
	e.GET(PoolsStatsRoute, svc.HandleGetPoolStats)
	srv := httptest.NewServer(e)
	t.Cleanup(srv.Close)
	return srv
}

func buildHS256JWT(t *testing.T, secret []byte, alg string, claims map[string]any) string {
	t.Helper()
	hdrRaw, err := json.Marshal(map[string]string{"alg": alg, "typ": "JWT"})
	if err != nil {
		t.Fatalf("marshal jwt header: %v", err)
	}
	payloadRaw, err := json.Marshal(claims)
	if err != nil {
		t.Fatalf("marshal jwt claims: %v", err)
	}
	hdrEnc := base64.RawURLEncoding.EncodeToString(hdrRaw)
	payloadEnc := base64.RawURLEncoding.EncodeToString(payloadRaw)
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(hdrEnc + "." + payloadEnc))
	sigEnc := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return hdrEnc + "." + payloadEnc + "." + sigEnc
}

func TestSchemaValidationAndIdentifiers(t *testing.T) {
	t.Parallel()

	t.Run("ValidateSafeIdentifier and ValidateTenantID", func(t *testing.T) {
		t.Parallel()
		validIDs := []string{"tenant-a", "t1", "pool_01.v2:east", strings.Repeat("a", MaxIdentifierLength)}
		for _, id := range validIDs {
			if err := ValidateSafeIdentifier(id); err != nil {
				t.Errorf("ValidateSafeIdentifier(%q) unexpected error: %v", id, err)
			}
			if err := ValidateTenantID(id); err != nil {
				t.Errorf("ValidateTenantID(%q) unexpected error: %v", id, err)
			}
		}

		invalidCases := []struct {
			name    string
			id      string
			wantErr error
		}{
			{name: "empty", id: "", wantErr: ErrValidation},
			{name: "too_long", id: strings.Repeat("x", MaxIdentifierLength+1), wantErr: ErrValidation},
			{name: "dotdot", id: "a..b", wantErr: ErrPathTraversal},
			{name: "slash", id: "tenant/a", wantErr: ErrPathTraversal},
			{name: "backslash", id: `tenant\a`, wantErr: ErrPathTraversal},
			{name: "leading_dash", id: "-bad", wantErr: ErrValidation},
			{name: "spaces", id: "bad tenant", wantErr: ErrValidation},
		}
		for _, tc := range invalidCases {
			if err := ValidateSafeIdentifier(tc.id); !errors.Is(err, tc.wantErr) {
				t.Errorf("%s: ValidateSafeIdentifier(%q) = %v, want %v", tc.name, tc.id, err, tc.wantErr)
			}
			if err := ValidateTenantID(tc.id); !errors.Is(err, tc.wantErr) {
				t.Errorf("%s: ValidateTenantID(%q) = %v, want %v", tc.name, tc.id, err, tc.wantErr)
			}
		}
	})

	t.Run("HasPathTraversal", func(t *testing.T) {
		t.Parallel()
		if HasPathTraversal("/tmp/safe/dir/state.json") {
			t.Errorf("expected safe path to pass")
		}
		for _, bad := range []string{"../etc/passwd", "/tmp/../secret", `C:\foo\..\bar`, "/tmp/bad\x00path"} {
			if !HasPathTraversal(bad) {
				t.Errorf("HasPathTraversal(%q) = false, want true", bad)
			}
		}
	})

	t.Run("StatusAndTransitions", func(t *testing.T) {
		t.Parallel()
		for _, s := range []JobStatus{JobStatusCompleted, JobStatusDegradedCompleted, JobStatusFailed} {
			if !IsTerminalStatus(s) {
				t.Errorf("IsTerminalStatus(%q) = false, want true", s)
			}
			if IsValidTransition(s, JobStatusQueued) {
				t.Errorf("terminal status %q must not transition", s)
			}
		}
		for _, s := range []JobStatus{JobStatusQueued, JobStatusPlanning, JobStatusExecuting, JobStatus("unknown")} {
			if IsTerminalStatus(s) {
				t.Errorf("IsTerminalStatus(%q) = true, want false", s)
			}
		}
		if !IsValidTransition("", JobStatusQueued) || IsValidTransition("", JobStatusExecuting) {
			t.Errorf("initial transition must only allow queued")
		}
		if !IsValidTransition(JobStatusQueued, JobStatusPlanning) || !IsValidTransition(JobStatusQueued, JobStatusFailed) {
			t.Errorf("queued transitions failed")
		}
		if !IsValidTransition(JobStatusPlanning, JobStatusExecuting) || !IsValidTransition(JobStatusPlanning, JobStatusDegradedCompleted) {
			t.Errorf("planning transitions failed")
		}
		if !IsValidTransition(JobStatusExecuting, JobStatusCompleted) || !IsValidTransition(JobStatusExecuting, JobStatusDegradedCompleted) {
			t.Errorf("executing transitions failed")
		}
		if IsValidTransition(JobStatus("unknown"), JobStatusQueued) {
			t.Errorf("unknown status must not transition")
		}
	})
}

func TestQueryRequestNormalizeAndValidate(t *testing.T) {
	t.Parallel()

	var nilReq *QueryRequest
	if err := nilReq.NormalizeAndValidate("tenant-a"); !errors.Is(err, ErrValidation) {
		t.Fatalf("nil request error = %v, want ErrValidation", err)
	}

	valid := &QueryRequest{
		QueryText: "  invoice pdf  ",
		Sources:   []string{" pool-a ", "pool-b"},
		Filters: []PredicateFilter{
			{Field: " STATUS ", Operator: " EQ ", Value: " ready "},
		},
	}
	if err := valid.NormalizeAndValidate("tenant-a"); err != nil {
		t.Fatalf("valid NormalizeAndValidate failed: %v", err)
	}
	if valid.SchemaVersion != SchemaVersionV2 || valid.Limit != DefaultPageLimit || valid.RRFK != DefaultRRFK {
		t.Fatalf("defaults not applied: %+v", valid)
	}
	if valid.QueryText != "invoice pdf" || valid.Sources[0] != "pool-a" || valid.Filters[0].Field != "status" {
		t.Fatalf("normalization failed: %+v", valid)
	}

	errCases := []struct {
		name    string
		req     QueryRequest
		tenant  string
		wantErr error
	}{
		{
			name:    "bad_schema_version",
			req:     QueryRequest{SchemaVersion: "2020-01-v1"},
			tenant:  "tenant-a",
			wantErr: ErrValidation,
		},
		{
			name:    "bad_tenant",
			req:     QueryRequest{},
			tenant:  "../evil",
			wantErr: ErrPathTraversal,
		},
		{
			name:    "tenant_mismatch",
			req:     QueryRequest{TenantID: "tenant-b"},
			tenant:  "tenant-a",
			wantErr: ErrForbidden,
		},
		{
			name:    "query_text_too_long",
			req:     QueryRequest{QueryText: strings.Repeat("q", MaxQueryTextLength+1)},
			tenant:  "tenant-a",
			wantErr: ErrValidation,
		},
		{
			name:    "too_many_sources",
			req:     QueryRequest{Sources: make([]string, MaxSourcesPerQuery+1)},
			tenant:  "tenant-a",
			wantErr: ErrValidation,
		},
		{
			name:    "invalid_source_id",
			req:     QueryRequest{Sources: []string{"bad/source"}},
			tenant:  "tenant-a",
			wantErr: ErrPathTraversal,
		},
		{
			name:    "too_many_filters",
			req:     QueryRequest{Filters: make([]PredicateFilter, MaxFiltersPerQuery+1)},
			tenant:  "tenant-a",
			wantErr: ErrValidation,
		},
		{
			name:    "unsupported_filter_field",
			req:     QueryRequest{Filters: []PredicateFilter{{Field: "secret_col", Operator: "eq", Value: "1"}}},
			tenant:  "tenant-a",
			wantErr: ErrValidation,
		},
		{
			name:    "unsupported_filter_op",
			req:     QueryRequest{Filters: []PredicateFilter{{Field: "status", Operator: "regex", Value: ".*"}}},
			tenant:  "tenant-a",
			wantErr: ErrValidation,
		},
		{
			name:    "filter_value_too_long",
			req:     QueryRequest{Filters: []PredicateFilter{{Field: "status", Operator: "eq", Value: strings.Repeat("v", 257)}}},
			tenant:  "tenant-a",
			wantErr: ErrValidation,
		},
		{
			name:    "limit_exceeds_max",
			req:     QueryRequest{Limit: MaxPageLimit + 1},
			tenant:  "tenant-a",
			wantErr: ErrValidation,
		},
		{
			name:    "rrf_k_exceeds_max",
			req:     QueryRequest{RRFK: 10001},
			tenant:  "tenant-a",
			wantErr: ErrValidation,
		},
		{
			name:    "negative_memory_budget",
			req:     QueryRequest{MemoryBudgetBytes: -1},
			tenant:  "tenant-a",
			wantErr: ErrValidation,
		},
		{
			name:    "memory_budget_exceeds_512mib",
			req:     QueryRequest{MemoryBudgetBytes: MaxQueryMemoryBytes + 1},
			tenant:  "tenant-a",
			wantErr: ErrValidation,
		},
	}

	for _, tc := range errCases {
		r := tc.req
		if err := r.NormalizeAndValidate(tc.tenant); !errors.Is(err, tc.wantErr) {
			t.Errorf("%s: got %v, want %v", tc.name, err, tc.wantErr)
		}
	}
}

func TestCanonicalQueryDigestAndCursors(t *testing.T) {
	t.Parallel()

	if _, _, err := CanonicalQueryDigest(nil); !errors.Is(err, ErrValidation) {
		t.Fatalf("nil digest error = %v, want ErrValidation", err)
	}

	q1 := &QueryRequest{
		SchemaVersion: SchemaVersionV2,
		TenantID:      "tenant-a",
		QueryText:     "report",
		Sources:       []string{"pool-b", "pool-a"},
		Filters: []PredicateFilter{
			{Field: "tag", Operator: "eq", Value: "urgent"},
			{Field: "status", Operator: "eq", Value: "done"},
			{Field: "status", Operator: "contains", Value: "don"},
		},
		Limit: 20,
		RRFK:  DefaultRRFK,
	}
	q2 := &QueryRequest{
		SchemaVersion: SchemaVersionV2,
		TenantID:      "tenant-a",
		QueryText:     "report",
		Sources:       []string{"pool-a", "pool-b"},
		Filters: []PredicateFilter{
			{Field: "status", Operator: "contains", Value: "don"},
			{Field: "status", Operator: "eq", Value: "done"},
			{Field: "tag", Operator: "eq", Value: "urgent"},
		},
		Limit: 20,
		RRFK:  DefaultRRFK,
	}
	d1, _, err := CanonicalQueryDigest(q1)
	if err != nil {
		t.Fatalf("digest q1: %v", err)
	}
	d2, _, err := CanonicalQueryDigest(q2)
	if err != nil {
		t.Fatalf("digest q2: %v", err)
	}
	if d1 != d2 || !isHexSHA256(d1) {
		t.Fatalf("expected deterministic sha256 digest, got %q vs %q", d1, d2)
	}

	secret := []byte("unit-test-hmac-secret-32-bytes!!")
	payload := CursorPayload{
		TenantID:     "tenant-a",
		PlanChecksum: d1,
		Offset:       25,
		IssuedAtUnix: time.Now().UTC().Unix(),
	}
	tok, err := EncodeCursor(secret, payload)
	if err != nil {
		t.Fatalf("EncodeCursor: %v", err)
	}
	decoded, err := DecodeAndVerifyCursor(secret, tok, "tenant-a", d1)
	if err != nil {
		t.Fatalf("DecodeAndVerifyCursor valid: %v", err)
	}
	if decoded != payload {
		t.Fatalf("decoded cursor mismatch: got %+v, want %+v", decoded, payload)
	}

	// Tampered HMAC signature.
	parts := strings.Split(tok, ".")
	tampered := parts[0] + ".AAAA" + parts[1][4:]
	if _, err := DecodeAndVerifyCursor(secret, tampered, "tenant-a", d1); !errors.Is(err, ErrInvalidCursor) {
		t.Errorf("tampered cursor error = %v, want ErrInvalidCursor", err)
	}
	// Malformed cursor structure & invalid base64.
	if _, err := DecodeAndVerifyCursor(secret, "no-dot", "tenant-a", d1); !errors.Is(err, ErrInvalidCursor) {
		t.Errorf("malformed cursor error = %v, want ErrInvalidCursor", err)
	}
	if _, err := DecodeAndVerifyCursor(secret, "!!!.!!!", "tenant-a", d1); !errors.Is(err, ErrInvalidCursor) {
		t.Errorf("bad base64 cursor error = %v, want ErrInvalidCursor", err)
	}
	// Cross-tenant cursor rejection (403 ErrForbidden).
	if _, err := DecodeAndVerifyCursor(secret, tok, "tenant-b", d1); !errors.Is(err, ErrForbidden) {
		t.Errorf("cross-tenant cursor error = %v, want ErrForbidden", err)
	}
	// Plan checksum mismatch.
	if _, err := DecodeAndVerifyCursor(secret, tok, "tenant-a", strings.Repeat("0", 64)); !errors.Is(err, ErrInvalidCursor) {
		t.Errorf("plan mismatch cursor error = %v, want ErrInvalidCursor", err)
	}
	// Negative offset cursor.
	negTok, err := EncodeCursor(secret, CursorPayload{TenantID: "tenant-a", PlanChecksum: d1, Offset: -5, IssuedAtUnix: 1})
	if err != nil {
		t.Fatalf("EncodeCursor negative: %v", err)
	}
	if _, err := DecodeAndVerifyCursor(secret, negTok, "tenant-a", d1); !errors.Is(err, ErrInvalidCursor) {
		t.Errorf("negative offset cursor error = %v, want ErrInvalidCursor", err)
	}
}

func TestRoaringBitmapOperations(t *testing.T) {
	t.Parallel()

	var nilBM *RoaringBitmap
	nilBM.Add(1)
	nilBM.Remove(1)
	if nilBM.Contains(1) || nilBM.Cardinality() != 0 {
		t.Fatalf("nil bitmap must be empty")
	}
	if nilBM.And(NewRoaringBitmap()).Cardinality() != 0 || nilBM.Or(nil).Cardinality() != 0 {
		t.Fatalf("nil bitmap set ops must return empty")
	}

	a := NewRoaringBitmap()
	b := NewRoaringBitmap()
	// Multi-chunk sparse + dense values.
	sparseIDs := []uint32{0, 1, 63, 64, 65535, 65536, 131072 + 7, 5_000_000}
	for _, id := range sparseIDs {
		a.Add(id)
	}
	a.addRange(200_000, 200_500)
	b.Add(64)
	b.Add(65536)
	b.Add(5_000_000)
	b.addRange(200_250, 200_750)

	if !a.Contains(200_300) || a.Contains(200_501) {
		t.Fatalf("addRange membership mismatch")
	}
	if got, want := a.Cardinality(), uint64(len(sparseIDs)+501); got != want {
		t.Fatalf("a.Cardinality() = %d, want %d", got, want)
	}

	inter := a.And(b)
	if got, want := inter.Cardinality(), uint64(3+251); got != want {
		t.Fatalf("inter.Cardinality() = %d, want %d", got, want)
	}
	if !inter.Contains(64) || !inter.Contains(65536) || !inter.Contains(200_250) || inter.Contains(63) {
		t.Fatalf("intersection contents incorrect")
	}

	union := a.Or(b)
	if got, want := union.Cardinality(), uint64(len(sparseIDs)+751); got != want {
		t.Fatalf("union.Cardinality() = %d, want %d", got, want)
	}
	if a.Or(nil).Cardinality() != a.Cardinality() || nilBM.Or(b).Cardinality() != b.Cardinality() {
		t.Fatalf("Or with nil failed")
	}

	clone := inter.Clone()
	clone.Remove(64)
	if clone.Contains(64) || !inter.Contains(64) {
		t.Fatalf("Clone must be independent of original")
	}

	var visited []uint32
	inter.ForEach(func(docID uint32) bool {
		visited = append(visited, docID)
		return len(visited) < 5
	})
	if len(visited) != 5 || !slices.IsSorted(visited) || visited[0] != 64 || visited[1] != 65536 {
		t.Fatalf("ForEach order or early stop failed: %v", visited)
	}
}

func TestR22BitmapAuthorizerAndFederatedIndex(t *testing.T) {
	t.Parallel()

	authz := NewR22BitmapAuthorizer()
	authz.Grant("tenant-a", 10, 0b0101)
	authz.Grant("tenant-a", 11, 0b0001)
	authz.Grant("tenant-b", 20, 0b0101)

	bm, mode := authz.PreFilterBitmap("tenant-a", "", 0b0101)
	if mode != r22ModeLocalRBAC || bm.Cardinality() != 1 || !bm.Contains(10) || bm.Contains(20) {
		t.Fatalf("local RBAC pre-filter mismatch: mode=%q card=%d", mode, bm.Cardinality())
	}

	// Missing permission bit returns empty.
	emptyBM, _ := authz.PreFilterBitmap("tenant-a", "", 0b1000)
	if emptyBM.Cardinality() != 0 {
		t.Fatalf("expected empty bitmap for ungranted permission bit")
	}

	// ZedToken snapshot mode.
	zedAllowed := NewRoaringBitmap()
	zedAllowed.Add(11)
	authz.RegisterZedToken("tenant-a", "zed-snap-1", zedAllowed)

	zedBM, zedMode := authz.PreFilterBitmap("tenant-a", "zed-snap-1", 0b0101)
	if zedMode != r22ModeZedSnapshot || zedBM.Cardinality() != 1 || !zedBM.Contains(11) {
		t.Fatalf("ZedToken pre-filter mismatch: mode=%q card=%d", zedMode, zedBM.Cardinality())
	}
	// Cross-tenant ZedToken must NOT leak tenant-a snapshot to tenant-b.
	crossBM, crossMode := authz.PreFilterBitmap("tenant-b", "zed-snap-1", 0)
	if crossMode != r22ModeLocalRBAC || crossBM.Contains(11) || !crossBM.Contains(20) {
		t.Fatalf("cross-tenant ZedToken leak detected: mode=%q card=%d", crossMode, crossBM.Cardinality())
	}

	authz.Revoke("tenant-a", 10)
	afterRevoke, _ := authz.PreFilterBitmap("tenant-a", "", 0)
	if afterRevoke.Contains(10) || !afterRevoke.Contains(11) {
		t.Fatalf("Revoke did not remove doc 10")
	}

	// FederatedIndex batch indexing & cross-tenant rejection.
	idx := NewFederatedIndex(authz)
	docs := []IndexedDocument{
		{ExternalID: "doc-1", TenantID: "tenant-a", SourcePool: "pool-z", Status: "ready", Tags: []string{"pdf"}},
		{ExternalID: "doc-2", TenantID: "tenant-a", SourcePool: "pool-a", Status: "ready", Tags: []string{"html"}},
	}
	n, err := idx.IndexBatch("tenant-a", docs)
	if err != nil || n != 2 {
		t.Fatalf("IndexBatch valid: n=%d err=%v", n, err)
	}
	if got := idx.SourcesForTenant("tenant-a"); !slices.Equal(got, []string{"pool-a", "pool-z"}) {
		t.Fatalf("SourcesForTenant = %v, want [pool-a pool-z]", got)
	}
	if _, err := idx.IndexBatch("tenant-a", []IndexedDocument{
		{ExternalID: "doc-evil", TenantID: "tenant-b", SourcePool: "pool-a"},
	}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("cross-tenant IndexBatch err = %v, want ErrForbidden", err)
	}

	idx.SeedLargeBitmapForBenchmark("tenant-bench", "pool-bench", "ready", 5000, 100)
	if idx.DocumentCount() < 5000 {
		t.Fatalf("expected >= 5000 documents after SeedLargeBitmapForBenchmark, got %d", idx.DocumentCount())
	}
}

func TestQueryMemoryTrackerAndSpillToDisk(t *testing.T) {
	t.Parallel()

	if _, err := NewQueryMemoryTracker(1024, "../bad-spill"); !errors.Is(err, ErrPathTraversal) {
		t.Fatalf("expected ErrPathTraversal on bad spill dir, got %v", err)
	}

	spillDir := t.TempDir()
	tracker, err := NewQueryMemoryTracker(512, spillDir)
	if err != nil {
		t.Fatalf("NewQueryMemoryTracker: %v", err)
	}

	exceeded, err := tracker.Track(600)
	if err != nil || !exceeded {
		t.Fatalf("expected ceiling exceeded, got exceeded=%v err=%v", exceeded, err)
	}

	sampleHits := []FusedHit{
		{DocID: 1, ExternalID: "e1", TenantID: "tenant-a", SourcePool: "pool-1", RRFScore: 0.5},
		{DocID: 2, ExternalID: "e2", TenantID: "tenant-a", SourcePool: "pool-1", RRFScore: 0.4},
	}
	spillPath, err := tracker.SpillHits(sampleHits)
	if err != nil {
		t.Fatalf("SpillHits: %v", err)
	}

	info, err := os.Stat(spillPath)
	if err != nil {
		t.Fatalf("stat spill file: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("spill file perm = %#o, want 0o600", perm)
	}

	readBack, err := tracker.ReadSpilledHits(spillPath)
	if err != nil || len(readBack) != 2 || readBack[0].ExternalID != "e1" {
		t.Fatalf("ReadSpilledHits mismatch: len=%d err=%v", len(readBack), err)
	}
	if _, err := tracker.ReadSpilledHits("../escape.ndjson"); !errors.Is(err, ErrPathTraversal) {
		t.Fatalf("expected ErrPathTraversal on ReadSpilledHits, got %v", err)
	}

	metrics := tracker.Cleanup()
	if !metrics.SpilledToDisk || metrics.SpillFilesCreated != 1 || metrics.SpillFilesCleaned != 1 || metrics.SpilledBytes <= 0 {
		t.Fatalf("unexpected SpillMetrics: %+v", metrics)
	}
	if _, err := os.Stat(spillPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("spill file leaked after Cleanup: err=%v", err)
	}

	// End-to-end QueryPlanner.Execute with tight 1024-byte memory budget on 25 hits.
	plannerSpillDir := t.TempDir()
	authz := NewR22BitmapAuthorizer()
	idx := NewFederatedIndex(authz)
	for i := range 25 {
		if err := idx.IndexDocument(IndexedDocument{
			ExternalID:    fmt.Sprintf("spill-doc-%02d", i),
			TenantID:      "tenant-spill",
			SourcePool:    "pool-a",
			Status:        "ready",
			Score:         float64(100 - i),
			PayloadBytes:  256,
			CreatedAtUnix: 1700000000 + int64(i),
		}); err != nil {
			t.Fatalf("IndexDocument %d: %v", i, err)
		}
	}
	planner := NewQueryPlanner(idx, authz, []byte("spill-test-secret"), plannerSpillDir)
	res, err := planner.Execute(context.Background(), &QueryRequest{
		TenantID:          "tenant-spill",
		Limit:             25,
		MemoryBudgetBytes: 1024,
	}, "primary_worker_pool", false)
	if err != nil {
		t.Fatalf("Execute with spill: %v", err)
	}
	if len(res.Hits) != 25 {
		t.Fatalf("expected 25 hits, got %d", len(res.Hits))
	}
	if !res.Spill.SpilledToDisk || res.Spill.SpillFilesCreated == 0 || res.Spill.SpilledBytes <= 0 {
		t.Fatalf("expected spill triggered, got %+v", res.Spill)
	}
	if res.Spill.SpillFilesCleaned != res.Spill.SpillFilesCreated {
		t.Fatalf("spill cleanup count mismatch: %+v", res.Spill)
	}

	entries, err := os.ReadDir(plannerSpillDir)
	if err != nil {
		t.Fatalf("ReadDir plannerSpillDir: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected 0 leaked spill files in %s, found %d", plannerSpillDir, len(entries))
	}
}

func TestQueryPlannerPlanExecuteAndPagination(t *testing.T) {
	t.Parallel()

	authz := NewR22BitmapAuthorizer()
	idx := NewFederatedIndex(authz)

	docs := []IndexedDocument{
		{
			ExternalID: "invoice-alpha", TenantID: "tenant-a", SourcePool: "chromium",
			Status: "ready", StageOp: "render", Tags: []string{"finance", "priority"},
			Score: 0.9, PayloadBytes: 1024, CreatedAtUnix: 1700000100, PermissionBits: 0b11,
			Attributes: map[string]string{"region": "eu"},
		},
		{
			ExternalID: "invoice-beta", TenantID: "tenant-a", SourcePool: "libreoffice",
			Status: "ready", StageOp: "render", Tags: []string{"finance"},
			Score: 0.8, PayloadBytes: 2048, CreatedAtUnix: 1700000200, PermissionBits: 0b11,
		},
		{
			ExternalID: "invoice-gamma", TenantID: "tenant-a", SourcePool: "chromium",
			Status: "ready", StageOp: "render", Tags: []string{"finance"},
			Score: 0.7, PayloadBytes: 4096, CreatedAtUnix: 1700000300, PermissionBits: 0b11,
		},
		{
			ExternalID: "draft-delta", TenantID: "tenant-a", SourcePool: "chromium",
			Status: "draft", StageOp: "merge", Tags: []string{"misc"},
			Score: 0.95, PayloadBytes: 512, CreatedAtUnix: 1700000050, PermissionBits: 0b11,
		},
		{
			ExternalID: "tenant-b-secret", TenantID: "tenant-b", SourcePool: "chromium",
			Status: "ready", StageOp: "render", Tags: []string{"finance"},
			Score: 10.0, PayloadBytes: 1024, CreatedAtUnix: 1700000200, PermissionBits: 0b11,
		},
	}
	for _, d := range docs {
		if err := idx.IndexDocument(d); err != nil {
			t.Fatalf("IndexDocument %s: %v", d.ExternalID, err)
		}
	}

	planner := NewQueryPlanner(idx, authz, []byte("planner-secret-key"), t.TempDir())
	req := &QueryRequest{
		TenantID:           "tenant-a",
		QueryText:          "invoice eu",
		RequiredPermission: 0b01,
		Filters: []PredicateFilter{
			{Field: "status", Operator: "eq", Value: "ready"},
			{Field: "source_pool", Operator: "in", Value: "chromium,libreoffice"},
			{Field: "tag", Operator: "eq", Value: "finance"},
			{Field: "stage_op", Operator: "eq", Value: "render"},
			{Field: "created_at_unix", Operator: "gte", Value: "1700000100"},
			{Field: "payload_bytes", Operator: "lte", Value: "4096"},
			{Field: "score", Operator: "gte", Value: "0.7"},
			{Field: "status", Operator: "contains", Value: "ead"},
		},
		Limit: 2,
	}

	page1, err := planner.Execute(context.Background(), req, "primary_worker_pool", false)
	if err != nil {
		t.Fatalf("Execute page1: %v", err)
	}
	if len(page1.Plan.PushedPredicates) != 4 || len(page1.Plan.ResidualPredicates) != 4 {
		t.Fatalf("unexpected pushdown split: pushed=%d residual=%d",
			len(page1.Plan.PushedPredicates), len(page1.Plan.ResidualPredicates))
	}
	if page1.TotalMatched != 3 || len(page1.Hits) != 2 || !page1.HasMore || page1.NextCursor == "" {
		t.Fatalf("unexpected page1 result: total=%d hits=%d hasMore=%v", page1.TotalMatched, len(page1.Hits), page1.HasMore)
	}
	for _, h := range page1.Hits {
		if h.TenantID != "tenant-a" {
			t.Fatalf("cross-tenant hit leaked: %+v", h)
		}
	}

	// Deterministic RRF ordering check across repeated execution.
	page1Again, err := planner.Execute(context.Background(), req, "primary_worker_pool", false)
	if err != nil {
		t.Fatalf("Execute page1Again: %v", err)
	}
	if page1.Hits[0].DocID != page1Again.Hits[0].DocID || page1.Hits[1].DocID != page1Again.Hits[1].DocID {
		t.Fatalf("non-deterministic RRF order: %+v vs %+v", page1.Hits, page1Again.Hits)
	}

	// Page 2 using signed cursor.
	reqPage2 := *req
	reqPage2.Cursor = page1.NextCursor
	page2, err := planner.Execute(context.Background(), &reqPage2, "primary_worker_pool", false)
	if err != nil {
		t.Fatalf("Execute page2: %v", err)
	}
	if len(page2.Hits) != 1 || page2.HasMore || page2.NextCursor != "" {
		t.Fatalf("unexpected page2 result: hits=%d hasMore=%v", len(page2.Hits), page2.HasMore)
	}

	// Cross-tenant cursor rejection (403 ErrForbidden).
	crossReq := &QueryRequest{
		TenantID: "tenant-b",
		Cursor:   page1.NextCursor,
	}
	if _, err := planner.Execute(context.Background(), crossReq, "primary_worker_pool", false); !errors.Is(err, ErrForbidden) {
		t.Fatalf("cross-tenant cursor execute err = %v, want ErrForbidden", err)
	}

	// Canceled context.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := planner.Execute(canceledCtx, req, "primary_worker_pool", false); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled context err = %v, want context.Canceled", err)
	}
}

func TestAuditChainTransitionsAndTamperDetection(t *testing.T) {
	t.Parallel()

	t0 := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	rec := &StateRecord{
		ID:            "wpi-audit-1",
		Entity:        EntityName,
		TenantID:      "tenant-a",
		PayloadSHA256: strings.Repeat("a", 64),
	}

	if err := TransitionState(rec, JobStatusQueued, "queued", t0); err != nil {
		t.Fatalf("TransitionState queued: %v", err)
	}
	if err := TransitionState(rec, JobStatusPlanning, "planning", t0.Add(time.Second)); err != nil {
		t.Fatalf("TransitionState planning: %v", err)
	}
	if err := TransitionState(rec, JobStatusExecuting, "executing", t0.Add(2*time.Second)); err != nil {
		t.Fatalf("TransitionState executing: %v", err)
	}
	// Non-monotonic timestamp rejected.
	if err := TransitionState(rec, JobStatusCompleted, "backwards", t0.Add(time.Second)); !errors.Is(err, ErrValidation) {
		t.Fatalf("non-monotonic timestamp err = %v, want ErrValidation", err)
	}
	if err := TransitionState(rec, JobStatusCompleted, "done", t0.Add(3*time.Second)); err != nil {
		t.Fatalf("TransitionState completed: %v", err)
	}
	if err := TransitionState(rec, JobStatusFailed, "invalid-after-terminal", t0.Add(4*time.Second)); !errors.Is(err, ErrValidation) {
		t.Fatalf("terminal transition err = %v, want ErrValidation", err)
	}
	if err := VerifyAuditChain(rec); err != nil {
		t.Fatalf("VerifyAuditChain valid failed: %v", err)
	}

	tamperCases := []struct {
		name   string
		mutate func(c *StateRecord)
	}{
		{
			name: "tampered_checksum",
			mutate: func(c *StateRecord) {
				c.Checkpoints[1].Checksum = strings.Repeat("f", 64)
			},
		},
		{
			name: "tampered_seq",
			mutate: func(c *StateRecord) {
				c.Checkpoints[1].Seq = 99
			},
		},
		{
			name: "tampered_status",
			mutate: func(c *StateRecord) {
				c.Status = JobStatusFailed
			},
		},
		{
			name: "regressed_timestamp",
			mutate: func(c *StateRecord) {
				c.Checkpoints[2].Timestamp = t0.Add(-time.Second)
			},
		},
		{
			name: "step_count_mismatch",
			mutate: func(c *StateRecord) {
				c.StepCount = 2
			},
		},
		{
			name: "empty_checkpoints",
			mutate: func(c *StateRecord) {
				c.Checkpoints = nil
			},
		},
	}

	for _, tc := range tamperCases {
		cp := cloneStateRecord(rec)
		tc.mutate(cp)
		if err := VerifyAuditChain(cp); !errors.Is(err, ErrAuditTampered) {
			t.Errorf("%s: VerifyAuditChain = %v, want ErrAuditTampered", tc.name, err)
		}
	}
	if err := VerifyAuditChain(nil); !errors.Is(err, ErrAuditTampered) {
		t.Errorf("nil record VerifyAuditChain = %v, want ErrAuditTampered", err)
	}
}

func TestCircuitBreakerLifecycle(t *testing.T) {
	t.Parallel()

	cb := NewCircuitBreaker(5, 30*time.Second, 15*time.Second)
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

	if st := cb.State(now); st != CircuitStateClosed {
		t.Fatalf("initial state = %q, want closed", st)
	}
	for i := range 4 {
		cb.RecordFailure(now)
		if cb.State(now) != CircuitStateClosed {
			t.Fatalf("breaker opened early after %d failures", i+1)
		}
	}
	// 5th consecutive failure opens the breaker.
	cb.RecordFailure(now)
	if cb.State(now) != CircuitStateOpen {
		t.Fatalf("expected open after 5 failures, got %q", cb.State(now))
	}
	if allowed, retryAfter := cb.Allow(now.Add(10 * time.Second)); allowed || retryAfter != 20*time.Second {
		t.Fatalf("during open window: allowed=%v retryAfter=%v", allowed, retryAfter)
	}

	// After 30s open window -> half_open single probe.
	probeAt := now.Add(30 * time.Second)
	if cb.State(probeAt) != CircuitStateHalfOpen {
		t.Fatalf("expected half_open after 30s, got %q", cb.State(probeAt))
	}
	if allowed, _ := cb.Allow(probeAt); !allowed {
		t.Fatalf("first half_open probe must be allowed")
	}
	// Second concurrent probe blocked during probe window.
	if allowed, _ := cb.Allow(probeAt.Add(time.Second)); allowed {
		t.Fatalf("second concurrent half_open probe must be rejected")
	}
	// ReleaseHalfOpen on cancel frees the probe slot.
	cb.ReleaseHalfOpen()
	if allowed, _ := cb.Allow(probeAt.Add(2 * time.Second)); !allowed {
		t.Fatalf("probe must be allowed after ReleaseHalfOpen")
	}
	// RecordSuccess closes the breaker.
	cb.RecordSuccess()
	if cb.State(probeAt.Add(3*time.Second)) != CircuitStateClosed {
		t.Fatalf("expected closed after RecordSuccess")
	}
}

func TestPoolSupervisorIsolationRetriesAndFallback(t *testing.T) {
	t.Parallel()

	authz := NewR22BitmapAuthorizer()
	idx := NewFederatedIndex(authz)
	for _, tenant := range []string{"tenant-a", "tenant-b"} {
		if err := idx.IndexDocument(IndexedDocument{
			ExternalID: "doc-" + tenant,
			TenantID:   tenant,
			SourcePool: "pool-1",
			Status:     "ready",
			Score:      1.0,
		}); err != nil {
			t.Fatalf("IndexDocument %s: %v", tenant, err)
		}
	}
	planner := NewQueryPlanner(idx, authz, []byte("sup-secret"), t.TempDir())

	t.Run("PerTenantConcurrencyQuotaIsolation", func(t *testing.T) {
		t.Parallel()
		started := make(chan struct{}, 2)
		releaseA := make(chan struct{})

		exec := funcPoolExecutor{fn: func(ctx context.Context, req *QueryRequest) (*QueryResult, error) {
			if req.TenantID == "tenant-a" {
				started <- struct{}{}
				<-releaseA
			}
			return planner.Execute(ctx, req, "primary_worker_pool", false)
		}}

		sup := NewPoolSupervisor(idx, planner, exec, 2, 6)
		var wg sync.WaitGroup
		for range 2 {
			wg.Go(func() {
				_, _ = sup.ExecuteQuery(context.Background(), &QueryRequest{TenantID: "tenant-a"})
			})
		}
		<-started
		<-started

		// 3rd request for tenant-a hits per-tenant quota immediately.
		if _, err := sup.ExecuteQuery(context.Background(), &QueryRequest{TenantID: "tenant-a"}); !errors.Is(err, ErrQuotaExceeded) {
			t.Fatalf("3rd tenant-a request err = %v, want ErrQuotaExceeded", err)
		}

		// tenant-b STILL executes immediately with zero starvation!
		resB, err := sup.ExecuteQuery(context.Background(), &QueryRequest{TenantID: "tenant-b"})
		if err != nil || len(resB.Hits) != 1 || resB.DegradedFallbackUsed {
			t.Fatalf("tenant-b starved or failed: res=%+v err=%v", resB, err)
		}

		stats := sup.Stats("tenant-a")
		if stats.TenantInFlight["tenant-a"] != 2 || stats.GlobalInFlight != 2 {
			t.Fatalf("unexpected stats while tenant-a blocked: %+v", stats)
		}

		close(releaseA)
		wg.Wait()
	})

	t.Run("RetriesOnTransientError", func(t *testing.T) {
		t.Parallel()
		var attempts atomic.Int32
		exec := funcPoolExecutor{fn: func(ctx context.Context, req *QueryRequest) (*QueryResult, error) {
			if attempts.Add(1) < 2 {
				return nil, ErrProviderUnavailable
			}
			return planner.Execute(ctx, req, "primary_worker_pool", false)
		}}
		sup := NewPoolSupervisor(idx, planner, exec, 4, 8)
		res, err := sup.ExecuteQuery(context.Background(), &QueryRequest{TenantID: "tenant-a"})
		if err != nil {
			t.Fatalf("expected retry success, got %v", err)
		}
		if attempts.Load() != 2 || res.DegradedFallbackUsed {
			t.Fatalf("expected 2 attempts without fallback, got attempts=%d fallback=%v", attempts.Load(), res.DegradedFallbackUsed)
		}
	})

	t.Run("NonRetryableErrorBypassesFallback", func(t *testing.T) {
		t.Parallel()
		var attempts atomic.Int32
		exec := funcPoolExecutor{fn: func(_ context.Context, _ *QueryRequest) (*QueryResult, error) {
			attempts.Add(1)
			return nil, ErrValidation
		}}
		sup := NewPoolSupervisor(idx, planner, exec, 4, 8)
		if _, err := sup.ExecuteQuery(context.Background(), &QueryRequest{TenantID: "tenant-a"}); !errors.Is(err, ErrValidation) {
			t.Fatalf("expected ErrValidation, got %v", err)
		}
		if attempts.Load() != 1 {
			t.Fatalf("non-retryable error must not retry, got %d attempts", attempts.Load())
		}
	})

	t.Run("DeterministicOfflineFallbackUnder500ms", func(t *testing.T) {
		t.Parallel()
		alwaysFail := funcPoolExecutor{fn: func(_ context.Context, _ *QueryRequest) (*QueryResult, error) {
			return nil, ErrProviderUnavailable
		}}
		sup := NewPoolSupervisor(idx, planner, alwaysFail, 4, 8)

		start := time.Now()
		res, err := sup.ExecuteQuery(context.Background(), &QueryRequest{TenantID: "tenant-a"})
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("offline fallback failed: %v", err)
		}
		if !res.DegradedFallbackUsed || res.BackendUsed != "offline_fallback" {
			t.Fatalf("expected offline fallback metadata, got %+v", res)
		}
		if elapsed >= 500*time.Millisecond {
			t.Fatalf("offline fallback exceeded 500ms SLA: %v", elapsed)
		}

		// Open circuit breaker triggers immediate fallback without invoking primary.
		cb := NewCircuitBreaker(1, time.Minute, time.Second)
		cb.RecordFailure(time.Now())
		sup.SetBreaker(cb)
		var called atomic.Bool
		sup.SetPrimaryExecutor(funcPoolExecutor{fn: func(_ context.Context, _ *QueryRequest) (*QueryResult, error) {
			called.Store(true)
			return nil, ErrProviderUnavailable
		}})

		start = time.Now()
		resOpen, err := sup.ExecuteQuery(context.Background(), &QueryRequest{TenantID: "tenant-a"})
		if err != nil || !resOpen.DegradedFallbackUsed || called.Load() {
			t.Fatalf("open breaker fallback failed: err=%v fallback=%v called=%v", err, resOpen != nil && resOpen.DegradedFallbackUsed, called.Load())
		}
		if time.Since(start) >= 500*time.Millisecond {
			t.Fatalf("open breaker fallback exceeded 500ms SLA")
		}

		completed, _, fallbacks, _ := sup.MetricsSnapshot()
		if completed < 2 || fallbacks < 2 {
			t.Fatalf("unexpected MetricsSnapshot: completed=%d fallbacks=%d", completed, fallbacks)
		}
	})
}

func TestModuleLifecycleAndUniqueRoutes(t *testing.T) {
	t.Parallel()

	mod := new(Module)
	desc := mod.Descriptor()
	if desc.ID != ModuleID || desc.FlagSet == nil || desc.New == nil {
		t.Fatalf("invalid ModuleDescriptor: %+v", desc)
	}

	fs := desc.FlagSet
	stateDir := t.TempDir()
	spillDir := t.TempDir()
	for k, v := range map[string]string{
		"worker-pool-isolation-auth-mode":              AuthModeLocalRBAC,
		"worker-pool-isolation-tenant-tokens":          "tenant-a=tok-a,tenant-b=tok-b",
		"worker-pool-isolation-state-dir":              stateDir,
		"worker-pool-isolation-spill-dir":              spillDir,
		"worker-pool-isolation-max-workers-per-tenant": "4",
		"worker-pool-isolation-max-global-workers":     "16",
		"worker-pool-isolation-max-query-memory-bytes": "1048576",
		"worker-pool-isolation-cursor-secret":          "mod-test-secret",
	} {
		if err := fs.Set(k, v); err != nil {
			t.Fatalf("set flag %s: %v", k, err)
		}
	}

	gctx := gotenberg.NewContext(gotenberg.ParsedFlags{FlagSet: fs}, nil)
	if err := mod.Provision(gctx); err != nil {
		t.Fatalf("Provision: %v", err)
	}
	if err := mod.Validate(); err != nil {
		t.Fatalf("Validate valid config: %v", err)
	}
	if err := mod.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	rep := mod.Report()
	if rep.Name != "Worker Pool Isolation" || len(rep.Fields) != 4 {
		t.Fatalf("unexpected Report: %+v", rep)
	}
	if mod.Service() == nil {
		t.Fatalf("expected non-nil Service after Provision")
	}

	routes, err := mod.Routes()
	if err != nil {
		t.Fatalf("Routes: %v", err)
	}
	if len(routes) != 7 {
		t.Fatalf("expected 7 routes, got %d", len(routes))
	}
	seenPaths := make(map[string]struct{}, len(routes))
	for _, r := range routes {
		if r.Handler == nil || r.Method == "" || r.Path == "" {
			t.Fatalf("incomplete route definition: %+v", r)
		}
		if _, dup := seenPaths[r.Path]; dup {
			t.Fatalf("duplicate route Path detected: %q", r.Path)
		}
		seenPaths[r.Path] = struct{}{}
	}

	if err := mod.Stop(context.Background()); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	// Disabled routes returns nil.
	mod.disableRoutes = true
	if disabledRoutes, err := mod.Routes(); err != nil || len(disabledRoutes) != 0 {
		t.Fatalf("expected 0 routes when disabled, got %d err=%v", len(disabledRoutes), err)
	}

	// Validate invalid configurations.
	badMod := &Module{
		authMode:            "invalid-mode",
		maxWorkersPerTenant: 0,
		maxGlobalWorkers:    -1,
		maxQueryMemoryBytes: MaxQueryMemoryBytes + 1,
		stateDir:            "../bad-state",
		spillDir:            "../bad-spill",
	}
	if err := badMod.Validate(); err == nil {
		t.Fatalf("expected Validate error for invalid flags")
	}

	oidcMissing := &Module{
		authMode:            AuthModeOIDC,
		maxWorkersPerTenant: 2,
		maxGlobalWorkers:    4,
		maxQueryMemoryBytes: 1024,
	}
	if err := oidcMissing.Validate(); err == nil {
		t.Fatalf("expected Validate error when oidc issuer/audience missing")
	}
}

func TestStateStorePersistencePermissionsAndRedaction(t *testing.T) {
	t.Parallel()

	if _, err := NewStateStore("../escape-dir"); !errors.Is(err, ErrPathTraversal) {
		t.Fatalf("expected ErrPathTraversal, got %v", err)
	}

	dir := t.TempDir()
	store, err := NewStateStore(dir)
	if err != nil {
		t.Fatalf("NewStateStore: %v", err)
	}

	now := time.Now().UTC()
	rec, replayed, err := store.ReserveIdempotent("tenant-a", "idem-1", strings.Repeat("b", 64), func() (*StateRecord, error) {
		r := &StateRecord{
			ID:             "wpi-persist-1",
			Entity:         EntityName,
			TenantID:       "tenant-a",
			IdempotencyKey: "idem-1",
			PayloadSHA256:  strings.Repeat("b", 64),
			PayloadJSON:    `{"query_text":"Authorization: super-secret-tok token=another-secret"}`,
			CreatedAt:      now,
			UpdatedAt:      now,
		}
		if err := TransitionState(r, JobStatusQueued, "queued", now); err != nil {
			return nil, err
		}
		return r, nil
	})
	if err != nil || replayed {
		t.Fatalf("ReserveIdempotent initial: replayed=%v err=%v", replayed, err)
	}
	if strings.Contains(rec.PayloadJSON, "super-secret-tok") || strings.Contains(rec.PayloadJSON, "another-secret") {
		t.Fatalf("sensitive tokens were not redacted in PayloadJSON: %s", rec.PayloadJSON)
	}

	// Verify 0o600 permissions on state.json.
	statePath := filepath.Join(dir, "state.json")
	info, err := os.Stat(statePath)
	if err != nil {
		t.Fatalf("stat state.json: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("state.json perm = %#o, want 0o600", perm)
	}

	// Verify on-disk contents also have tokens redacted.
	rawDisk, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("read state.json: %v", err)
	}
	if bytes.Contains(rawDisk, []byte("super-secret-tok")) {
		t.Fatalf("secret leaked to disk in state.json")
	}

	// Idempotent replay with same digest succeeds; different digest returns ErrIdempotencyConflict.
	replayedRec, wasReplayed, err := store.ReserveIdempotent("tenant-a", "idem-1", strings.Repeat("b", 64), nil)
	if err != nil || !wasReplayed || replayedRec.ID != rec.ID {
		t.Fatalf("expected idempotent replay, got replayed=%v err=%v", wasReplayed, err)
	}
	if _, _, err := store.ReserveIdempotent("tenant-a", "idem-1", strings.Repeat("c", 64), nil); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("expected ErrIdempotencyConflict, got %v", err)
	}

	// Reload from disk in a new StateStore instance (simulates restart).
	reloaded, err := NewStateStore(dir)
	if err != nil {
		t.Fatalf("NewStateStore reload: %v", err)
	}
	got, err := reloaded.Get(rec.ID)
	if err != nil || got.TenantID != "tenant-a" {
		t.Fatalf("reloaded Get failed: got=%+v err=%v", got, err)
	}
	if _, err := reloaded.Get("missing-id"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
}

func TestAuthPolicyModes(t *testing.T) {
	t.Parallel()

	if _, err := NewAuthPolicy("unknown", "", "", ""); !errors.Is(err, ErrValidation) {
		t.Fatalf("expected ErrValidation for unknown auth mode, got %v", err)
	}
	if _, err := NewAuthPolicy(AuthModeLocalRBAC, "malformed-pair", "", ""); !errors.Is(err, ErrValidation) {
		t.Fatalf("expected ErrValidation for malformed token pair, got %v", err)
	}

	// local-rbac mode.
	localAuth, err := NewAuthPolicy(AuthModeLocalRBAC, "tenant-a=secret-a,tenant-b=secret-b", "", "")
	if err != nil {
		t.Fatalf("NewAuthPolicy local-rbac: %v", err)
	}
	reqNoAuth := httptest.NewRequest(http.MethodGet, PoolsStatsRoute, nil)
	if _, err := localAuth.Authenticate(reqNoAuth); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("missing bearer err = %v, want ErrUnauthorized", err)
	}
	reqBadTok := httptest.NewRequest(http.MethodGet, PoolsStatsRoute, nil)
	reqBadTok.Header.Set("Authorization", "Bearer wrong-token")
	if _, err := localAuth.Authenticate(reqBadTok); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("bad bearer err = %v, want ErrUnauthorized", err)
	}
	reqMismatch := httptest.NewRequest(http.MethodGet, PoolsStatsRoute, nil)
	reqMismatch.Header.Set("Authorization", "Bearer secret-a")
	reqMismatch.Header.Set(HeaderTenantID, "tenant-b")
	if _, err := localAuth.Authenticate(reqMismatch); !errors.Is(err, ErrForbidden) {
		t.Fatalf("tenant mismatch err = %v, want ErrForbidden", err)
	}
	reqValid := httptest.NewRequest(http.MethodGet, PoolsStatsRoute, nil)
	reqValid.Header.Set("Authorization", "Bearer secret-a")
	reqValid.Header.Set(HeaderTenantID, "tenant-a")
	if tid, err := localAuth.Authenticate(reqValid); err != nil || tid != "tenant-a" {
		t.Fatalf("valid local-rbac: tid=%q err=%v", tid, err)
	}

	// oidc mode with HS256 JWT.
	oidcSecret := []byte("oidc-hs256-test-secret-32-bytes!")
	oidcAuth, err := NewAuthPolicy(AuthModeOIDC, "", "https://issuer.example", "gootrjberg-api")
	if err != nil {
		t.Fatalf("NewAuthPolicy oidc: %v", err)
	}
	// Fail-closed when secret/verifier not set.
	reqOIDC := httptest.NewRequest(http.MethodGet, PoolsStatsRoute, nil)
	reqOIDC.Header.Set("Authorization", "Bearer a.b.c")
	if _, err := oidcAuth.Authenticate(reqOIDC); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("unconfigured oidc err = %v, want ErrUnauthorized", err)
	}

	oidcAuth.OIDCSecret = oidcSecret
	validJWT := buildHS256JWT(t, oidcSecret, "HS256", map[string]any{
		"iss":       "https://issuer.example",
		"aud":       []string{"other", "gootrjberg-api"},
		"exp":       time.Now().Add(time.Hour).Unix(),
		"tenant_id": "tenant-oidc",
	})
	reqOIDCValid := httptest.NewRequest(http.MethodGet, PoolsStatsRoute, nil)
	reqOIDCValid.Header.Set("Authorization", "Bearer "+validJWT)
	if tid, err := oidcAuth.Authenticate(reqOIDCValid); err != nil || tid != "tenant-oidc" {
		t.Fatalf("valid oidc jwt: tid=%q err=%v", tid, err)
	}

	expiredJWT := buildHS256JWT(t, oidcSecret, "HS256", map[string]any{
		"iss":       "https://issuer.example",
		"aud":       "gootrjberg-api",
		"exp":       time.Now().Add(-time.Minute).Unix(),
		"tenant_id": "tenant-oidc",
	})
	reqExpired := httptest.NewRequest(http.MethodGet, PoolsStatsRoute, nil)
	reqExpired.Header.Set("Authorization", "Bearer "+expiredJWT)
	if _, err := oidcAuth.Authenticate(reqExpired); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expired oidc jwt err = %v, want ErrUnauthorized", err)
	}

	// permissive-dev mode.
	devAuth, err := NewAuthPolicy(AuthModePermissiveDev, "", "", "")
	if err != nil {
		t.Fatalf("NewAuthPolicy permissive-dev: %v", err)
	}
	if tid, err := devAuth.Authenticate(httptest.NewRequest(http.MethodGet, PoolsStatsRoute, nil)); err != nil || tid != "dev-tenant" {
		t.Fatalf("permissive-dev default: tid=%q err=%v", tid, err)
	}
	reqDevCustom := httptest.NewRequest(http.MethodGet, PoolsStatsRoute, nil)
	reqDevCustom.Header.Set(HeaderTenantID, "custom-dev")
	if tid, err := devAuth.Authenticate(reqDevCustom); err != nil || tid != "custom-dev" {
		t.Fatalf("permissive-dev custom: tid=%q err=%v", tid, err)
	}
}

func TestEndToEndHTTPAndGoSDKClient(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()
	spillDir := t.TempDir()
	auth, err := NewAuthPolicy(AuthModeLocalRBAC, "tenant-a=tok-a,tenant-b=tok-b", "", "")
	if err != nil {
		t.Fatalf("NewAuthPolicy: %v", err)
	}

	svc, err := NewService(ServiceConfig{
		Auth:                auth,
		StateDir:            stateDir,
		SpillDir:            spillDir,
		MaxWorkersPerTenant: 4,
		MaxGlobalWorkers:    16,
		CursorSecret:        []byte("e2e-cursor-secret-32-bytes-long!"),
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	t.Cleanup(func() {
		_ = svc.Close(context.Background())
	})

	srv := newTestEchoServer(t, svc)
	clientA := NewClient(srv.URL, "tok-a", "tenant-a", srv.Client())
	clientB := NewClient(srv.URL, "tok-b", "tenant-b", srv.Client())
	clientNoAuth := NewClient(srv.URL, "", "tenant-a", srv.Client())
	clientMismatch := NewClient(srv.URL, "tok-a", "tenant-b", srv.Client())

	ctx := context.Background()

	// Fail-closed 401 & 403 checks.
	if _, err := clientNoAuth.GetPoolStats(ctx); err == nil {
		t.Fatalf("expected 401 for unauthenticated request")
	} else {
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusUnauthorized {
			t.Fatalf("expected 401 APIError, got %v", err)
		}
	}
	if _, err := clientMismatch.GetPoolStats(ctx); err == nil {
		t.Fatalf("expected 403 for tenant header mismatch")
	} else {
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusForbidden {
			t.Fatalf("expected 403 APIError, got %v", err)
		}
	}

	// Index 20 documents for tenant-a (to span >1 Arrow batch of 16) + 2 for tenant-b.
	docsA := make([]IndexedDocument, 0, 20)
	for i := range 20 {
		pool := "chromium"
		if i%2 == 1 {
			pool = "libreoffice"
		}
		docsA = append(docsA, IndexedDocument{
			ExternalID:    fmt.Sprintf("e2e-a-%02d", i),
			TenantID:      "tenant-a",
			SourcePool:    pool,
			Status:        "ready",
			StageOp:       "render",
			Tags:          []string{"e2e"},
			Score:         float64(100 - i),
			PayloadBytes:  512,
			CreatedAtUnix: 1700001000 + int64(i),
		})
	}
	indexedA, err := clientA.IndexBatch(ctx, docsA)
	if err != nil || indexedA != 20 {
		t.Fatalf("clientA.IndexBatch: n=%d err=%v", indexedA, err)
	}
	// Cross-tenant IndexBatch rejected with 403.
	if _, err := clientA.IndexBatch(ctx, []IndexedDocument{
		{ExternalID: "evil", TenantID: "tenant-b", SourcePool: "chromium"},
	}); err == nil {
		t.Fatalf("expected 403 on cross-tenant IndexBatch")
	} else {
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusForbidden {
			t.Fatalf("expected 403 APIError, got %v", err)
		}
	}

	// Sync Query + X-Query-Plan-Checksum + idempotent replay + 409 conflict.
	qReq := &QueryRequest{
		QueryText: "e2e",
		Filters:   []PredicateFilter{{Field: "status", Operator: "eq", Value: "ready"}},
		Limit:     10,
	}
	qResp, hdrs, err := clientA.Query(ctx, "idem-sync-1", qReq)
	if err != nil {
		t.Fatalf("clientA.Query sync: %v", err)
	}
	if qResp.IdempotencyReplayed || hdrs.Get(HeaderIdempotencyReplayed) != "false" {
		t.Fatalf("expected non-replayed sync response")
	}
	planChecksum := hdrs.Get(HeaderPlanChecksum)
	if !isHexSHA256(planChecksum) || qResp.Record.PlanChecksum != planChecksum {
		t.Fatalf("invalid plan checksum header: %q", planChecksum)
	}
	if qResp.Record.Result == nil || len(qResp.Record.Result.Hits) != 10 || !qResp.Record.Result.HasMore {
		t.Fatalf("unexpected sync query result: %+v", qResp.Record.Result)
	}

	// Idempotent replay with same key + same payload.
	replayedResp, replayHdrs, err := clientA.Query(ctx, "idem-sync-1", qReq)
	if err != nil {
		t.Fatalf("idempotent replay: %v", err)
	}
	if !replayedResp.IdempotencyReplayed || replayHdrs.Get(HeaderIdempotencyReplayed) != "true" || replayedResp.Record.ID != qResp.Record.ID {
		t.Fatalf("idempotent replay mismatch: replayed=%v id=%q", replayedResp.IdempotencyReplayed, replayedResp.Record.ID)
	}

	// 409 idempotency conflict with same key + different payload.
	diffReq := &QueryRequest{QueryText: "different-query", Limit: 5}
	if _, _, err := clientA.Query(ctx, "idem-sync-1", diffReq); err == nil {
		t.Fatalf("expected 409 idempotency conflict")
	} else {
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusConflict {
			t.Fatalf("expected 409 APIError, got %v", err)
		}
	}

	// GetJob same-tenant 200 with verified audit chain; cross-tenant 403 IDOR!
	jobRec, err := clientA.GetJob(ctx, qResp.Record.ID)
	if err != nil {
		t.Fatalf("clientA.GetJob: %v", err)
	}
	if err := VerifyAuditChain(jobRec); err != nil {
		t.Fatalf("GetJob audit chain invalid: %v", err)
	}
	if _, err := clientB.GetJob(ctx, qResp.Record.ID); err == nil {
		t.Fatalf("expected 403 IDOR on cross-tenant GetJob")
	} else {
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusForbidden {
			t.Fatalf("expected 403 APIError on GetJob, got %v", err)
		}
	}

	// Async Query + SSE StreamEvents (CloudEvents 1.0 + Last-Event-ID replay + cross-tenant 403).
	asyncResp, _, err := clientA.Query(ctx, "idem-async-1", &QueryRequest{
		QueryText: "e2e",
		Limit:     5,
		Async:     true,
	})
	if err != nil {
		t.Fatalf("clientA.Query async: %v", err)
	}

	var events []CloudEvent
	streamCtx, cancelStream := context.WithTimeout(ctx, 5*time.Second)
	defer cancelStream()
	if err := clientA.StreamEvents(streamCtx, asyncResp.Record.ID, "", func(evt CloudEvent) bool {
		events = append(events, evt)
		return true
	}); err != nil {
		t.Fatalf("clientA.StreamEvents: %v", err)
	}
	if len(events) == 0 {
		t.Fatalf("expected CloudEvents over SSE")
	}
	for _, evt := range events {
		if evt.SpecVersion != CloudEventsSpecVersion || evt.Type != EventTypeV1 || evt.Subject != asyncResp.Record.ID {
			t.Fatalf("unexpected CloudEvent envelope: %+v", evt)
		}
	}

	// Deterministic Last-Event-ID replay on the completed sync job.
	var syncEvents []CloudEvent
	if err := clientA.StreamEvents(streamCtx, qResp.Record.ID, "", func(evt CloudEvent) bool {
		syncEvents = append(syncEvents, evt)
		return true
	}); err != nil {
		t.Fatalf("StreamEvents sync job: %v", err)
	}
	if len(syncEvents) < 2 {
		t.Fatalf("expected >= 2 buffered sync events, got %d", len(syncEvents))
	}
	var afterFirst []CloudEvent
	if err := clientA.StreamEvents(streamCtx, qResp.Record.ID, syncEvents[0].ID, func(evt CloudEvent) bool {
		afterFirst = append(afterFirst, evt)
		return true
	}); err != nil {
		t.Fatalf("StreamEvents Last-Event-ID: %v", err)
	}
	if len(afterFirst) != len(syncEvents)-1 || afterFirst[0].ID != syncEvents[1].ID {
		t.Fatalf("Last-Event-ID replay mismatch: got %d events (first=%v), want %d (first=%v)",
			len(afterFirst), afterFirst, len(syncEvents)-1, syncEvents[1].ID)
	}

	// Cross-tenant SSE denied with 403.
	if err := clientB.StreamEvents(streamCtx, asyncResp.Record.ID, "", nil); err == nil {
		t.Fatalf("expected 403 on cross-tenant SSE")
	} else {
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusForbidden {
			t.Fatalf("expected 403 APIError on SSE, got %v", err)
		}
	}

	// Post-restart terminal replay from StateStore (fresh Service with empty EventBroker).
	restartedSvc, err := NewService(ServiceConfig{
		Auth:     auth,
		StateDir: stateDir,
		SpillDir: spillDir,
	})
	if err != nil {
		t.Fatalf("NewService restarted: %v", err)
	}
	t.Cleanup(func() { _ = restartedSvc.Close(context.Background()) })
	restartedSrv := newTestEchoServer(t, restartedSvc)
	restartedClientA := NewClient(restartedSrv.URL, "tok-a", "tenant-a", restartedSrv.Client())

	var terminalReplay []CloudEvent
	if err := restartedClientA.StreamEvents(streamCtx, qResp.Record.ID, "", func(evt CloudEvent) bool {
		terminalReplay = append(terminalReplay, evt)
		return true
	}); err != nil {
		t.Fatalf("post-restart terminal replay: %v", err)
	}
	if len(terminalReplay) != 1 || !strings.HasPrefix(terminalReplay[0].ID, "evt-terminal-") {
		t.Fatalf("expected synthesized terminal replay event, got %+v", terminalReplay)
	}

	// GraphQL: workerPoolQuery, poolStats, jobStatus, cross-tenant jobStatus denied.
	gqlResp, err := clientA.GraphQL(ctx, &GraphQLRequest{
		Query: `query { workerPoolQuery { hits } poolStats { global_capacity } jobStatus(id: "` + qResp.Record.ID + `") { id status } }`,
		Variables: map[string]any{
			"queryText": "e2e",
			"limit":     5,
		},
	})
	if err != nil {
		t.Fatalf("clientA.GraphQL: %v", err)
	}
	if len(gqlResp.Errors) != 0 || gqlResp.Data["workerPoolQuery"] == nil || gqlResp.Data["poolStats"] == nil || gqlResp.Data["jobStatus"] == nil {
		t.Fatalf("unexpected GraphQL response: %+v", gqlResp)
	}

	// Cross-tenant GraphQL jobStatus denied with 403.
	if _, err := clientB.GraphQL(ctx, &GraphQLRequest{
		Query:     `query($id: ID!) { jobStatus(id: $id) { id } }`,
		Variables: map[string]any{"id": qResp.Record.ID},
	}); err == nil {
		t.Fatalf("expected 403 on cross-tenant GraphQL jobStatus")
	} else {
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusForbidden {
			t.Fatalf("expected 403 APIError on GraphQL jobStatus, got %v", err)
		}
	}

	// Arrow binary batch streaming (>16 hits -> 2 frames + EOS).
	var batchCount int
	var totalStreamed int
	arrowHdrs, err := clientA.StreamArrowBatches(ctx, &QueryRequest{
		QueryText: "e2e",
		Limit:     20,
	}, func(hits []FusedHit) bool {
		batchCount++
		totalStreamed += len(hits)
		return true
	})
	if err != nil {
		t.Fatalf("StreamArrowBatches: %v", err)
	}
	if batchCount != 2 || totalStreamed != 20 {
		t.Fatalf("expected 2 Arrow batches with 20 hits, got batches=%d hits=%d", batchCount, totalStreamed)
	}
	if arrowHdrs.Get(HeaderArrowSchemaVersion) != SchemaVersionV2 || !isHexSHA256(arrowHdrs.Get(HeaderPlanChecksum)) {
		t.Fatalf("missing Arrow stream headers: schema=%q plan=%q",
			arrowHdrs.Get(HeaderArrowSchemaVersion), arrowHdrs.Get(HeaderPlanChecksum))
	}

	// GetPoolStats.
	stats, err := clientA.GetPoolStats(ctx)
	if err != nil || stats.GlobalCapacity != 16 || stats.TenantQuota != 4 {
		t.Fatalf("GetPoolStats unexpected: stats=%+v err=%v", stats, err)
	}

	// Retry-After: 5 on 429 (ErrQuotaExceeded) and 503 (ErrProviderUnavailable).
	e := echo.New()
	for _, tc := range []struct {
		err        error
		wantStatus int
	}{
		{err: ErrQuotaExceeded, wantStatus: http.StatusTooManyRequests},
		{err: ErrProviderUnavailable, wantStatus: http.StatusServiceUnavailable},
	} {
		rec := httptest.NewRecorder()
		c := e.NewContext(httptest.NewRequest(http.MethodPost, BaseRoute, nil), rec)
		if err := writeMappedError(c, "corr-1", tc.err); err != nil {
			t.Fatalf("writeMappedError: %v", err)
		}
		if rec.Code != tc.wantStatus || rec.Header().Get(HeaderRetryAfter) != "5" {
			t.Fatalf("err=%v: status=%d Retry-After=%q, want %d and 5",
				tc.err, rec.Code, rec.Header().Get(HeaderRetryAfter), tc.wantStatus)
		}
	}
}

func TestPlannerResidualPredicatesAndRRFMerge(t *testing.T) {
	t.Parallel()

	doc := IndexedDocument{
		DocID:         1,
		ExternalID:    "doc-res",
		TenantID:      "tenant-a",
		SourcePool:    "chromium",
		Status:        "ready",
		StageOp:       "render",
		Tags:          []string{"alpha", "beta"},
		Score:         0.75,
		PayloadBytes:  2048,
		CreatedAtUnix: 1700000500,
	}

	predCases := []struct {
		filter PredicateFilter
		want   bool
	}{
		{PredicateFilter{Field: "created_at_unix", Operator: "eq", Value: "1700000500"}, true},
		{PredicateFilter{Field: "created_at_unix", Operator: "lte", Value: "1700000500"}, true},
		{PredicateFilter{Field: "created_at_unix", Operator: "gte", Value: "1700000600"}, false},
		{PredicateFilter{Field: "created_at_unix", Operator: "eq", Value: "not-a-number"}, false},
		{PredicateFilter{Field: "created_at_unix", Operator: "in", Value: "1"}, false},
		{PredicateFilter{Field: "payload_bytes", Operator: "eq", Value: "2048"}, true},
		{PredicateFilter{Field: "score", Operator: "eq", Value: "0.75"}, true},
		{PredicateFilter{Field: "score", Operator: "lte", Value: "0.80"}, true},
		{PredicateFilter{Field: "score", Operator: "gte", Value: "0.90"}, false},
		{PredicateFilter{Field: "score", Operator: "eq", Value: "bad-float"}, false},
		{PredicateFilter{Field: "score", Operator: "contains", Value: "0.7"}, false},
		{PredicateFilter{Field: "status", Operator: "eq", Value: "ready"}, true},
		{PredicateFilter{Field: "status", Operator: "in", Value: "queued,ready"}, true},
		{PredicateFilter{Field: "status", Operator: "in", Value: "failed,queued"}, false},
		{PredicateFilter{Field: "status", Operator: "gte", Value: "a"}, false},
		{PredicateFilter{Field: "source_pool", Operator: "contains", Value: "chrom"}, true},
		{PredicateFilter{Field: "stage_op", Operator: "eq", Value: "render"}, true},
		{PredicateFilter{Field: "tag", Operator: "contains", Value: "bet"}, true},
		{PredicateFilter{Field: "tag", Operator: "eq", Value: "missing"}, false},
		{PredicateFilter{Field: "unknown", Operator: "eq", Value: "x"}, false},
	}
	for _, tc := range predCases {
		if got := matchesSinglePredicate(doc, tc.filter); got != tc.want {
			t.Errorf("matchesSinglePredicate(%+v) = %v, want %v", tc.filter, got, tc.want)
		}
	}

	// Merge RRF hits across multiple sources for the same DocID.
	if empty := mergeRRFHits(nil); len(empty) != 0 {
		t.Fatalf("expected empty mergeRRFHits for nil input")
	}
	merged := mergeRRFHits([]FusedHit{
		{DocID: 2, RRFScore: 0.015, SourceRanks: map[string]int{"pool-a": 1}},
		{DocID: 1, RRFScore: 0.010, SourceRanks: map[string]int{"pool-a": 2}},
		{DocID: 1, RRFScore: 0.012, SourceRanks: map[string]int{"pool-b": 1}},
		{DocID: 3, RRFScore: 0.015},
	})
	if len(merged) != 3 || merged[0].DocID != 1 || len(merged[0].SourceRanks) != 2 {
		t.Fatalf("unexpected RRF merge order: %+v", merged)
	}
	// Tie-breaker: equal RRFScore sorted by ascending DocID.
	if merged[1].DocID != 2 || merged[2].DocID != 3 {
		t.Fatalf("RRF tie-breaker failed: %+v", merged)
	}

	// Plan with explicit deduplicated Sources, source_pool eq pushdown, and large-bitmap scan path.
	idx := NewFederatedIndex(nil)
	idx.SeedLargeBitmapForBenchmark("tenant-large", "pool-1", "ready", 10_000, 100)
	planner := NewQueryPlanner(idx, nil, []byte("secret-large"), t.TempDir())
	res, err := planner.Execute(context.Background(), &QueryRequest{
		TenantID: "tenant-large",
		Sources:  []string{"pool-1", "pool-1"},
		Filters: []PredicateFilter{
			{Field: "source_pool", Operator: "eq", Value: "pool-1"},
			{Field: "status", Operator: "eq", Value: "ready"},
		},
		Limit: 10,
	}, "primary_worker_pool", false)
	if err != nil || len(res.Hits) != 10 {
		t.Fatalf("large-bitmap Execute failed: hits=%d err=%v", len(res.Hits), err)
	}
}

func TestServiceErrorMappingEdgeCasesAndAccessors(t *testing.T) {
	t.Parallel()

	// Default NewService config + accessors.
	svc, err := NewService(ServiceConfig{})
	if err != nil {
		t.Fatalf("NewService default: %v", err)
	}
	t.Cleanup(func() { _ = svc.Close(context.Background()) })
	if svc.Index() == nil || svc.Authorizer() == nil || svc.Supervisor() == nil || svc.Store() == nil || svc.Broker() == nil {
		t.Fatalf("expected all Service accessors to be non-nil")
	}

	// APIError formatting with and without code.
	withCode := (&APIError{StatusCode: 403, Envelope: ErrorEnvelope{Code: ErrCodeForbidden, Message: "denied"}}).Error()
	noCode := (&APIError{StatusCode: 500, Envelope: ErrorEnvelope{Message: "boom"}}).Error()
	if !strings.Contains(withCode, ErrCodeForbidden) || !strings.Contains(noCode, "boom") {
		t.Fatalf("unexpected APIError strings: %q / %q", withCode, noCode)
	}

	// NewClient with nil httpClient uses default timeout.
	defaultClient := NewClient("http://example.invalid/", "tok", "tenant-a", nil)
	if defaultClient.httpClient == nil || defaultClient.httpClient.Timeout != DefaultSyncTimeout {
		t.Fatalf("expected default httpClient timeout")
	}

	// All sentinel error mappings.
	errMappings := []struct {
		err      error
		wantCode int
		wantEnv  string
	}{
		{errPayloadTooLarge, http.StatusRequestEntityTooLarge, ErrCodeValidation},
		{ErrUnauthorized, http.StatusUnauthorized, ErrCodeUnauthorized},
		{ErrForbidden, http.StatusForbidden, ErrCodeForbidden},
		{ErrNotFound, http.StatusNotFound, ErrCodeNotFound},
		{ErrIdempotencyConflict, http.StatusConflict, ErrCodeIdempotencyConflict},
		{ErrQuotaExceeded, http.StatusTooManyRequests, ErrCodeQuotaExceeded},
		{ErrBackpressure, http.StatusTooManyRequests, ErrCodeBackpressure},
		{ErrProviderUnavailable, http.StatusServiceUnavailable, ErrCodeProviderUnavailable},
		{ErrMemoryLimitExceeded, http.StatusBadRequest, ErrCodeMemoryLimitExceeded},
		{ErrAuditTampered, http.StatusInternalServerError, ErrCodeTamperDetected},
		{ErrInvalidCursor, http.StatusBadRequest, ErrCodeValidation},
		{errors.New("unexpected"), http.StatusInternalServerError, ErrCodeProviderUnavailable},
	}
	for _, tc := range errMappings {
		if got := httpStatusFromError(tc.err); got != tc.wantCode {
			t.Errorf("httpStatusFromError(%v) = %d, want %d", tc.err, got, tc.wantCode)
		}
		if env := envelopeFromError(tc.err, "c1"); env.Code != tc.wantEnv {
			t.Errorf("envelopeFromError(%v).Code = %q, want %q", tc.err, env.Code, tc.wantEnv)
		}
	}

	// Edge cases on HTTP endpoints: missing Idempotency-Key, bad JSON, ForceFallback, tampered audit, GraphQL errors, empty index.
	auth, err := NewAuthPolicy(AuthModePermissiveDev, "", "", "")
	if err != nil {
		t.Fatalf("NewAuthPolicy: %v", err)
	}
	devSvc, err := NewService(ServiceConfig{
		Auth:     auth,
		StateDir: t.TempDir(),
		SpillDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("NewService dev: %v", err)
	}
	t.Cleanup(func() { _ = devSvc.Close(context.Background()) })
	srv := newTestEchoServer(t, devSvc)
	cli := NewClient(srv.URL, "", "dev-tenant", srv.Client())
	ctx := context.Background()

	// ForceFallback -> degraded_completed.
	fbResp, hdrs, err := cli.Query(ctx, "idem-fb-1", &QueryRequest{ForceFallback: true})
	if err != nil || fbResp.Record.Status != JobStatusDegradedCompleted || hdrs.Get(HeaderFallbackUsed) != "true" {
		t.Fatalf("ForceFallback query failed: resp=%+v err=%v", fbResp, err)
	}

	// Missing Idempotency-Key -> 400.
	if _, _, err := cli.Query(ctx, "", &QueryRequest{}); err == nil {
		t.Fatalf("expected 400 on missing Idempotency-Key")
	}

	// Tampered record triggers 500 OWN01_TAMPER_DETECTED on GetJob.
	tamperedRec, err := devSvc.Store().Get(fbResp.Record.ID)
	if err != nil {
		t.Fatalf("Store.Get: %v", err)
	}
	tamperedRec.AuditChecksum = strings.Repeat("0", 64)
	if err := devSvc.Store().Save(tamperedRec); err != nil {
		t.Fatalf("Store.Save tampered: %v", err)
	}
	if _, err := cli.GetJob(ctx, fbResp.Record.ID); err == nil {
		t.Fatalf("expected 500 on tampered audit record")
	} else {
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusInternalServerError || apiErr.Envelope.Code != ErrCodeTamperDetected {
			t.Fatalf("expected OWN01_TAMPER_DETECTED 500, got %v", err)
		}
	}

	// GraphQL unsupported field & missing jobStatus.
	gqlResp, err := cli.GraphQL(ctx, &GraphQLRequest{Query: `query { unknownField }`})
	if err != nil || len(gqlResp.Errors) == 0 {
		t.Fatalf("expected GraphQL error for unknownField, got resp=%+v err=%v", gqlResp, err)
	}
	gqlMissing, err := cli.GraphQL(ctx, &GraphQLRequest{Query: `query { jobStatus(id: "missing-job") { id } }`})
	if err != nil || len(gqlMissing.Errors) == 0 {
		t.Fatalf("expected GraphQL not-found error, got resp=%+v err=%v", gqlMissing, err)
	}

	// Empty IndexBatch rejected with 400.
	if _, err := cli.IndexBatch(ctx, nil); err == nil {
		t.Fatalf("expected 400 for empty IndexBatch")
	}
}

func TestOIDCBranchesGlobalBackpressureAndEviction(t *testing.T) {
	t.Parallel()

	// OIDC verifier callback & JWT validation error branches.
	secret := []byte("oidc-edge-secret-32-bytes-long!!")
	policy, err := NewAuthPolicy(AuthModeOIDC, "", "https://iss.test", "aud-test")
	if err != nil {
		t.Fatalf("NewAuthPolicy: %v", err)
	}
	policy.OIDCSecret = secret

	badTokens := []string{
		"not-a-jwt",
		buildHS256JWT(t, secret, "RS256", map[string]any{"iss": "https://iss.test", "aud": "aud-test", "exp": time.Now().Add(time.Hour).Unix(), "tenant_id": "t1"}),
		buildHS256JWT(t, []byte("wrong-secret"), "HS256", map[string]any{"iss": "https://iss.test", "aud": "aud-test", "exp": time.Now().Add(time.Hour).Unix(), "tenant_id": "t1"}),
		buildHS256JWT(t, secret, "HS256", map[string]any{"iss": "https://wrong.iss", "aud": "aud-test", "exp": time.Now().Add(time.Hour).Unix(), "tenant_id": "t1"}),
		buildHS256JWT(t, secret, "HS256", map[string]any{"iss": "https://iss.test", "aud": "wrong-aud", "exp": time.Now().Add(time.Hour).Unix(), "tenant_id": "t1"}),
		buildHS256JWT(t, secret, "HS256", map[string]any{"iss": "https://iss.test", "aud": "aud-test", "exp": time.Now().Add(time.Hour).Unix()}),
	}
	for i, tok := range badTokens {
		req := httptest.NewRequest(http.MethodGet, PoolsStatsRoute, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		if _, err := policy.Authenticate(req); !errors.Is(err, ErrUnauthorized) {
			t.Errorf("badTokens[%d]: got %v, want ErrUnauthorized", i, err)
		}
	}

	// Custom OIDCVerifier callback.
	policy.OIDCVerifier = func(token string) (string, error) {
		if token == "custom-ok" {
			return "tenant-custom", nil
		}
		return "", errors.New("rejected")
	}
	reqOK := httptest.NewRequest(http.MethodGet, PoolsStatsRoute, nil)
	reqOK.Header.Set("Authorization", "Bearer custom-ok")
	if tid, err := policy.Authenticate(reqOK); err != nil || tid != "tenant-custom" {
		t.Fatalf("OIDCVerifier ok: tid=%q err=%v", tid, err)
	}
	reqFail := httptest.NewRequest(http.MethodGet, PoolsStatsRoute, nil)
	reqFail.Header.Set("Authorization", "Bearer custom-bad")
	if _, err := policy.Authenticate(reqFail); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("OIDCVerifier fail: got %v, want ErrUnauthorized", err)
	}

	// Global backpressure (ErrBackpressure) when maxGlobalWorkers == maxWorkersPerTenant == 1.
	started := make(chan struct{}, 1)
	unblock := make(chan struct{})
	idx := NewFederatedIndex(nil)
	planner := NewQueryPlanner(idx, nil, []byte("bp-secret"), t.TempDir())
	sup := NewPoolSupervisor(idx, planner, funcPoolExecutor{
		fn: func(ctx context.Context, req *QueryRequest) (*QueryResult, error) {
			if req.TenantID == "tenant-1" {
				started <- struct{}{}
				<-unblock
			}
			return planner.Execute(ctx, req, "primary_worker_pool", false)
		},
	}, 1, 1)

	var wg sync.WaitGroup
	wg.Go(func() {
		_, _ = sup.ExecuteQuery(context.Background(), &QueryRequest{TenantID: "tenant-1"})
	})
	<-started

	if _, err := sup.ExecuteQuery(context.Background(), &QueryRequest{TenantID: "tenant-2"}); !errors.Is(err, ErrBackpressure) {
		t.Fatalf("expected ErrBackpressure when global capacity full, got %v", err)
	}
	close(unblock)
	wg.Wait()

	// SetPrimaryExecutor(nil), NewCircuitBreaker defaults, computeBackoffWithJitter bounds.
	sup.SetPrimaryExecutor(nil)
	cbDefault := NewCircuitBreaker(0, 0, 0)
	if cbDefault.threshold != DefaultBreakerFailures {
		t.Fatalf("expected default threshold %d, got %d", DefaultBreakerFailures, cbDefault.threshold)
	}
	if b := computeBackoffWithJitter(-1); b < RetryBaseBackoff {
		t.Fatalf("unexpected negative attempt backoff: %v", b)
	}
	if b := computeBackoffWithJitter(10); b < RetryMaxBackoff {
		t.Fatalf("unexpected capped attempt backoff: %v", b)
	}

	// StateStore eviction of oldest terminal record & Save validation.
	store, err := NewStateStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStateStore: %v", err)
	}
	if err := store.Save(nil); !errors.Is(err, ErrValidation) {
		t.Fatalf("expected ErrValidation on Save(nil), got %v", err)
	}
	if redactSensitiveText("") != "" {
		t.Fatalf("expected empty redaction for empty input")
	}
	now := time.Now().UTC()
	store.mu.Lock()
	store.records["old-term"] = &StateRecord{ID: "old-term", TenantID: "t1", IdempotencyKey: "k1", Status: JobStatusCompleted, UpdatedAt: now.Add(-time.Hour)}
	store.idempotencyIndex[idempotencyCompositeKey("t1", "k1")] = "old-term"
	store.records["new-term"] = &StateRecord{ID: "new-term", TenantID: "t1", Status: JobStatusCompleted, UpdatedAt: now}
	store.records["active"] = &StateRecord{ID: "active", TenantID: "t1", Status: JobStatusExecuting, UpdatedAt: now.Add(-2 * time.Hour)}
	store.evictOldestTerminalLocked()
	_, oldStillThere := store.records["old-term"]
	_, activeStillThere := store.records["active"]
	store.mu.Unlock()
	if oldStillThere || !activeStillThere {
		t.Fatalf("evictOldestTerminalLocked did not evict oldest terminal record cleanly")
	}
}

func TestInvalidPayloadsAndBrokerRingBuffer(t *testing.T) {
	t.Parallel()

	// validateIndexedDocument branches.
	for _, doc := range []IndexedDocument{
		{TenantID: "tenant-a", SourcePool: "bad/pool", ExternalID: "ok"},
		{TenantID: "tenant-a", SourcePool: "ok", ExternalID: "bad/ext"},
		{TenantID: "tenant-a", SourcePool: "ok", ExternalID: "ok", Tags: make([]string, MaxTagsPerDocument+1)},
	} {
		if err := validateIndexedDocument(doc); err == nil {
			t.Errorf("expected validateIndexedDocument error for %+v", doc)
		}
	}

	// EventBroker ring buffer eviction at maxPerJob.
	broker := NewEventBroker(2)
	e1 := broker.Publish("job-ring", map[string]any{"status": JobStatusQueued})
	e2 := broker.Publish("job-ring", map[string]any{"status": JobStatusPlanning})
	e3 := broker.Publish("job-ring", map[string]any{"status": JobStatusCompleted})
	replay, _, unsub := broker.Subscribe("job-ring", "")
	defer unsub()
	if len(replay) != 2 || replay[0].ID != e2.ID || replay[1].ID != e3.ID || e1.ID == e2.ID {
		t.Fatalf("expected ring buffer to retain last 2 events, got %+v", replay)
	}

	// Invalid JSON payloads on POST endpoints.
	auth, err := NewAuthPolicy(AuthModePermissiveDev, "", "", "")
	if err != nil {
		t.Fatalf("NewAuthPolicy: %v", err)
	}
	svc, err := NewService(ServiceConfig{Auth: auth, StateDir: t.TempDir(), SpillDir: t.TempDir()})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	t.Cleanup(func() { _ = svc.Close(context.Background()) })
	srv := newTestEchoServer(t, svc)

	for _, route := range []string{BaseRoute, GraphQLRoute, StreamRoute, IndexRoute} {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, srv.URL+route, strings.NewReader("{bad-json"))
		if err != nil {
			t.Fatalf("NewRequest %s: %v", route, err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(HeaderIdempotencyKey, "idem-bad-json")
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatalf("POST %s: %v", route, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("POST %s invalid JSON status = %d, want 400", route, resp.StatusCode)
		}
	}
}

func TestSecurityHardeningRegressions(t *testing.T) {
	// 1. Cross-tenant DocID collision rejected by FederatedIndex.IndexDocument
	authz := NewR22BitmapAuthorizer()
	idx := NewFederatedIndex(authz)
	if err := idx.IndexDocument(IndexedDocument{
		DocID:      42,
		TenantID:   "tenant-a",
		SourcePool: "chromium-pool",
		ExternalID: "ext-42",
	}); err != nil {
		t.Fatalf("index tenant-a doc: %v", err)
	}
	err := idx.IndexDocument(IndexedDocument{
		DocID:      42,
		TenantID:   "tenant-b",
		SourcePool: "chromium-pool",
		ExternalID: "ext-42-evil",
	})
	if !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden on cross-tenant DocID collision, got %v", err)
	}

	// 2. Per-tenant document count isolation
	if got := idx.DocumentCountForTenant("tenant-a"); got != 1 {
		t.Fatalf("expected tenant-a count=1, got %d", got)
	}
	if got := idx.DocumentCountForTenant("tenant-b"); got != 0 {
		t.Fatalf("expected tenant-b count=0, got %d", got)
	}

	// 3. Space-delimited Bearer token redaction
	redacted := redactSensitiveText(`{"note":"Bearer eyJhbGciOiJIUzI1NiJ9.secret"}`)
	if strings.Contains(redacted, "eyJhbGciOiJIUzI1NiJ9") {
		t.Fatalf("expected Bearer token to be redacted, got %s", redacted)
	}

	// 4. Cursor 24h TTL expiration
	secret := []byte("01234567890123456789012345678901")
	expiredToken, err := EncodeCursor(secret, CursorPayload{
		TenantID:     "tenant-a",
		PlanChecksum: strings.Repeat("a", 64),
		Offset:       5,
		IssuedAtUnix: time.Now().Add(-25 * time.Hour).UTC().Unix(),
	})
	if err != nil {
		t.Fatalf("encode expired cursor: %v", err)
	}
	if _, err := DecodeAndVerifyCursor(secret, expiredToken, "tenant-a", strings.Repeat("a", 64)); !errors.Is(err, ErrInvalidCursor) {
		t.Fatalf("expected ErrInvalidCursor for expired cursor, got %v", err)
	}

	// 5. ServiceConfig.MaxQueryMemoryBytes default wiring
	auth, err := NewAuthPolicy(AuthModeLocalRBAC, "tenant-a=tok-a", "", "")
	if err != nil {
		t.Fatalf("auth policy: %v", err)
	}
	svc, err := NewService(ServiceConfig{
		Auth:                auth,
		StateDir:            t.TempDir(),
		SpillDir:            t.TempDir(),
		MaxQueryMemoryBytes: 1024,
	})
	if err != nil {
		t.Fatalf("new service: %v", err)
	}
	defer func() { _ = svc.Close(context.Background()) }()
	if svc.maxQueryMemoryBytes != 1024 {
		t.Fatalf("expected maxQueryMemoryBytes=1024, got %d", svc.maxQueryMemoryBytes)
	}
}
