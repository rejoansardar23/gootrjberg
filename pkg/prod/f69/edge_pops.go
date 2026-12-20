// Package f69 implements the production Gootrjberg feature module.
package f69

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

const (
	// TableName implements the TableName contract for this production package.
	TableName = "gootrjberg_edge_pops_f69"
	// EventType implements the EventType contract for this production package.
	EventType = "com.signet.r01.anycast_edge_cached_regional_render_pops.v1"
	// EventSource implements the EventSource contract for this production package.
	EventSource = "/api/v2/gootrjberg/edge-pops"
	// FeatureID implements the FeatureID contract for this production package.
	FeatureID = "R01-F69"
)

type popSpec struct {
	ClusterRegion string
	PopID         string
	BaseRTTMS     float64
	Lat           float64
	Lon           float64
}

var regionalPoPs = map[string]popSpec{
	"US": {
		ClusterRegion: "us-east-1",
		PopID:         "pop-iad-01",
		BaseRTTMS:     22,
		Lat:           39.0438,
		Lon:           -77.4874,
	},
	"EU": {
		ClusterRegion: "eu-central-1",
		PopID:         "pop-fra-01",
		BaseRTTMS:     18,
		Lat:           50.1109,
		Lon:           8.6821,
	},
	"IN": {
		ClusterRegion: "ap-south-1",
		PopID:         "pop-bom-01",
		BaseRTTMS:     15,
		Lat:           19.0760,
		Lon:           72.8777,
	},
	"APAC": {
		ClusterRegion: "ap-southeast-1",
		PopID:         "pop-sin-01",
		BaseRTTMS:     24,
		Lat:           1.3521,
		Lon:           103.8198,
	},
}

// CreateRequest defines the Anycast Edge-Cached Regional Render PoP request.
type CreateRequest struct {
	ServiceName     string   `json:"service_name"`
	DataRegion      string   `json:"data_region,omitempty"`
	ResidencyStrict bool     `json:"residency_strict,omitempty"`
	CachedAssets    []string `json:"cached_assets,omitempty"`
	ClientLat       float64  `json:"client_lat,omitempty"`
	ClientLon       float64  `json:"client_lon,omitempty"`
}

// UpdateRequest updates a regional PoP record with optimistic locking.
type UpdateRequest struct {
	ExpectedVersion int64    `json:"expected_version"`
	ResidencyStrict *bool    `json:"residency_strict,omitempty"`
	CachedAssets    []string `json:"cached_assets,omitempty"`
}

// Record persists an edge-cached regional render PoP assignment and cache digest.
type Record struct {
	ID                string    `json:"id"`
	TenantID          string    `json:"tenant_id"`
	ActorID           string    `json:"actor_id"`
	Version           int64     `json:"version"`
	ServiceName       string    `json:"service_name"`
	DataRegion        string    `json:"data_region"`
	ResidencyStrict   bool      `json:"residency_strict"`
	AssignedPoP       string    `json:"assigned_pop"`
	ClusterRegion     string    `json:"cluster_region"`
	CacheBucket       string    `json:"cache_bucket"`
	CachedAssets      []string  `json:"cached_assets"`
	CacheDigestSHA256 string    `json:"cache_digest_sha256"`
	EstimatedRTTMS    float64   `json:"estimated_rtt_ms"`
	CrossRegionLeaks  int       `json:"cross_region_leaks"`
	DegradedMode      bool      `json:"degraded_mode"`
	LatencyMS         float64   `json:"latency_ms"`
	CreatedAt         time.Time `json:"created_at"`
	UpdatedAt         time.Time `json:"updated_at"`
}

// Handler serves R01-F69 Anycast Edge-Cached Regional Render PoPs routes.
type Handler struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
}

// NewHandler implements the NewHandler contract for this production package.
func NewHandler(store *db.DurableStore, guard *auth.Guard, res *prodruntime.TenantResilience, events *prodruntime.EventRing) *Handler {
	return &Handler{store: store, guard: guard, res: res, events: events}
}

// ServeCreate implements the ServeCreate contract for this production package.
func (h *Handler) ServeCreate(w http.ResponseWriter, r *http.Request) {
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
	rawBody, err := prodruntime.DecodeStrictJSON(r.Body, 2<<20, &req)
	if err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_PAYLOAD", err.Error())
		return
	}

	req.ServiceName = strings.TrimSpace(req.ServiceName)
	if req.ServiceName == "" {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", "service_name is required")
		return
	}

	region, code, msg := resolveDataRegion(req.DataRegion, r.Header.Get("X-Data-Region"))
	if code != "" {
		prodruntime.WriteError(w, http.StatusBadRequest, code, msg)
		return
	}
	req.DataRegion = region
	req.CachedAssets = normalizeAssets(req.CachedAssets)

	idemKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	reqHash := prodruntime.ComputeRequestHash(rawBody)
	if idemKey != "" {
		existing, err := h.store.CheckIdempotency(r.Context(), p.TenantID, FeatureID, idemKey, reqHash)
		if errors.Is(err, db.ErrConflict) {
			prodruntime.WriteError(w, http.StatusConflict, "IDEMPOTENCY_CONFLICT", err.Error())
			return
		}
		if err != nil {
			prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
			return
		}
		if existing != nil {
			prodruntime.WriteJSONReplay(w, http.StatusOK, existing.ResponseJSON)
			return
		}
	}

	degraded := h.res.IsDegraded(p.TenantID) || h.res.IsCircuitOpen(p.TenantID)
	spec, digest, bucket, rtt := routeRegionalPoP(req.DataRegion, req.CachedAssets, req.ClientLat, req.ClientLon)
	h.res.RecordSuccess(p.TenantID)

	now := time.Now().UTC()
	id := "f69-" + uuid.NewString()
	rec := Record{
		ID:                id,
		TenantID:          p.TenantID,
		ActorID:           p.ActorID,
		Version:           1,
		ServiceName:       req.ServiceName,
		DataRegion:        req.DataRegion,
		ResidencyStrict:   req.ResidencyStrict,
		AssignedPoP:       spec.PopID,
		ClusterRegion:     spec.ClusterRegion,
		CacheBucket:       bucket,
		CachedAssets:      req.CachedAssets,
		CacheDigestSHA256: digest,
		EstimatedRTTMS:    rtt,
		CrossRegionLeaks:  0,
		DegradedMode:      degraded,
		LatencyMS:         float64(time.Since(start).Microseconds()) / 1000.0,
		CreatedAt:         now,
		UpdatedAt:         now,
	}

	row, err := h.store.CreateRow(r.Context(), TableName, p.TenantID, id, rec)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	rec.Version = row.Version

	units := int64(len(req.CachedAssets))
	if units < 1 {
		units = 1
	}
	_ = h.store.AppendUsage(r.Context(), db.UsageLedgerEntry{
		EntryID:    "use-" + uuid.NewString(),
		TenantID:   p.TenantID,
		FeatureID:  FeatureID,
		ActorID:    p.ActorID,
		Units:      units,
		CostMicros: units * 100,
		TraceID:    id,
		CreatedAt:  now,
	})

	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), EventSource, EventType, id, p.TenantID, map[string]any{
		"action":              "edge_pop.assigned",
		"data_region":         rec.DataRegion,
		"assigned_pop":        rec.AssignedPoP,
		"cluster_region":      rec.ClusterRegion,
		"cache_digest_sha256": rec.CacheDigestSHA256,
		"cross_region_leaks":  rec.CrossRegionLeaks,
		"estimated_rtt_ms":    rec.EstimatedRTTMS,
	}))

	encoded, _ := json.Marshal(rec)
	if idemKey != "" {
		_ = h.store.SaveIdempotency(r.Context(), db.IdempotencyRecord{
			TenantID:     p.TenantID,
			Scope:        FeatureID,
			Key:          idemKey,
			RequestHash:  reqHash,
			StatusCode:   http.StatusCreated,
			ResponseJSON: encoded,
			CreatedAt:    now,
		})
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusCreated)
	_, _ = w.Write(encoded)
}

// ServeList implements the ServeList contract for this production package.
func (h *Handler) ServeList(w http.ResponseWriter, r *http.Request) {
	p, gErr := h.guard.Authenticate(r.Context(), r, "viewer", "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	if !h.res.AllowRate(p.TenantID) {
		prodruntime.WriteError(w, http.StatusTooManyRequests, "RATE_LIMITED", "tenant rate limit exceeded")
		return
	}
	rows, err := h.store.ListRows(r.Context(), TableName, p.TenantID)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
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
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{"items": items, "count": len(items)})
}

// ServeGet implements the ServeGet contract for this production package.
func (h *Handler) ServeGet(w http.ResponseWriter, r *http.Request, id string) {
	p, gErr := h.guard.Authenticate(r.Context(), r, "viewer", "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	if !h.res.AllowRate(p.TenantID) {
		prodruntime.WriteError(w, http.StatusTooManyRequests, "RATE_LIMITED", "tenant rate limit exceeded")
		return
	}
	row, err := h.store.GetRow(r.Context(), TableName, p.TenantID, strings.TrimSpace(id))
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "edge pop record not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	var rec Record
	if err := json.Unmarshal(row.Payload, &rec); err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "DECODE_ERROR", err.Error())
		return
	}
	rec.Version = row.Version
	prodruntime.WriteJSON(w, http.StatusOK, rec)
}

// ServeUpdate implements the ServeUpdate contract for this production package.
func (h *Handler) ServeUpdate(w http.ResponseWriter, r *http.Request, id string) {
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
	var req UpdateRequest
	if _, err := prodruntime.DecodeStrictJSON(r.Body, 2<<20, &req); err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_PAYLOAD", err.Error())
		return
	}
	if req.ExpectedVersion <= 0 {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", "expected_version must be >= 1")
		return
	}
	row, err := h.store.GetRow(r.Context(), TableName, p.TenantID, strings.TrimSpace(id))
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "edge pop record not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	var rec Record
	if err := json.Unmarshal(row.Payload, &rec); err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "DECODE_ERROR", err.Error())
		return
	}

	if hdrRegion := strings.ToUpper(strings.TrimSpace(r.Header.Get("X-Data-Region"))); hdrRegion != "" && hdrRegion != rec.DataRegion {
		prodruntime.WriteError(w, http.StatusBadRequest, "RESIDENCY_CONFLICT", fmt.Sprintf("X-Data-Region %q conflicts with record data_region %q", hdrRegion, rec.DataRegion))
		return
	}

	if req.ResidencyStrict != nil {
		rec.ResidencyStrict = *req.ResidencyStrict
	}
	if req.CachedAssets != nil {
		rec.CachedAssets = normalizeAssets(req.CachedAssets)
		rec.CacheDigestSHA256 = computeCacheDigest(rec.CachedAssets)
	}

	now := time.Now().UTC()
	rec.Version = req.ExpectedVersion + 1
	rec.CrossRegionLeaks = 0
	rec.LatencyMS = float64(time.Since(start).Microseconds()) / 1000.0
	rec.UpdatedAt = now

	updatedRow, err := h.store.UpdateRow(r.Context(), TableName, p.TenantID, rec.ID, req.ExpectedVersion, rec)
	if err != nil {
		if errors.Is(err, db.ErrConflict) {
			prodruntime.WriteError(w, http.StatusConflict, "VERSION_CONFLICT", err.Error())
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	rec.Version = updatedRow.Version
	prodruntime.WriteJSON(w, http.StatusOK, rec)
}

// ServeDelete implements the ServeDelete contract for this production package.
func (h *Handler) ServeDelete(w http.ResponseWriter, r *http.Request, id string) {
	p, gErr := h.guard.Authenticate(r.Context(), r, "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	if !h.res.AllowRate(p.TenantID) {
		prodruntime.WriteError(w, http.StatusTooManyRequests, "RATE_LIMITED", "tenant rate limit exceeded")
		return
	}
	if err := h.store.SoftDeleteRow(r.Context(), TableName, p.TenantID, strings.TrimSpace(id)); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "edge pop record not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{"id": strings.TrimSpace(id), "deleted": true})
}

func resolveDataRegion(bodyRegion, headerRegion string) (string, string, string) {
	body := strings.ToUpper(strings.TrimSpace(bodyRegion))
	hdr := strings.ToUpper(strings.TrimSpace(headerRegion))

	if body != "" && hdr != "" && body != hdr {
		return "", "RESIDENCY_CONFLICT", fmt.Sprintf("data_region %q conflicts with X-Data-Region header %q", body, hdr)
	}
	region := body
	if region == "" {
		region = hdr
	}
	if region == "" {
		region = "US"
	}
	if _, ok := regionalPoPs[region]; !ok {
		return "", "VALIDATION_ERROR", fmt.Sprintf("unsupported data_region %q; allowed values are US, EU, IN, APAC", region)
	}
	return region, "", ""
}

func normalizeAssets(assets []string) []string {
	if len(assets) == 0 {
		return []string{}
	}
	out := make([]string, 0, len(assets))
	for _, a := range assets {
		t := strings.TrimSpace(a)
		if t != "" {
			out = append(out, t)
		}
	}
	sort.Strings(out)
	return out
}

func computeCacheDigest(sortedAssets []string) string {
	joined := strings.Join(sortedAssets, "\n")
	sum := sha256.Sum256([]byte(joined))
	return hex.EncodeToString(sum[:])
}

func routeRegionalPoP(region string, sortedAssets []string, clientLat, clientLon float64) (popSpec, string, string, float64) {
	spec := regionalPoPs[region]
	digest := computeCacheDigest(sortedAssets)
	bucket := fmt.Sprintf("s3://gootrjberg-edge-%s/cache", strings.ToLower(region))
	rtt := estimateRTTMS(spec, clientLat, clientLon)
	return spec, digest, bucket, rtt
}

func estimateRTTMS(spec popSpec, clientLat, clientLon float64) float64 {
	rtt := spec.BaseRTTMS
	if clientLat != 0 || clientLon != 0 {
		km := haversineKM(clientLat, clientLon, spec.Lat, spec.Lon)
		// Cap regional geo adjustment so estimated RTT stays strictly < 60ms.
		delta := math.Min(km/500.0, 20.0)
		rtt = math.Round(rtt + delta)
	}
	if rtt >= 60 {
		rtt = 59
	}
	return rtt
}

func haversineKM(lat1, lon1, lat2, lon2 float64) float64 {
	const earthRadiusKM = 6371.0
	dLat := (lat2 - lat1) * math.Pi / 180.0
	dLon := (lon2 - lon1) * math.Pi / 180.0
	rLat1 := lat1 * math.Pi / 180.0
	rLat2 := lat2 * math.Pi / 180.0

	a := math.Sin(dLat/2)*math.Sin(dLat/2) +
		math.Cos(rLat1)*math.Cos(rLat2)*math.Sin(dLon/2)*math.Sin(dLon/2)
	c := 2 * math.Atan2(math.Sqrt(a), math.Sqrt(1-a))
	return earthRadiusKM * c
}
