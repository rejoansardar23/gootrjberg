// Package db provides durable tenant-isolated persistence, migrations, and binary artifact storage.
package db

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// ArtifactMeta describes a persisted tenant-isolated binary artifact on disk.
type ArtifactMeta struct {
	TenantID    string    `json:"tenant_id"`
	Feature     string    `json:"feature"`
	ID          string    `json:"id"`
	Filename    string    `json:"filename"`
	ContentType string    `json:"content_type"`
	SizeBytes   int       `json:"size_bytes"`
	SHA256      string    `json:"sha256"`
	CreatedAt   time.Time `json:"created_at"`
}

func sanitizeArtifactToken(v string) string {
	v = strings.TrimSpace(v)
	var b strings.Builder
	b.Grow(len(v))
	for _, r := range v {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), ".")
	if out == "" {
		return "artifact"
	}
	return out
}

func (s *DurableStore) artifactPaths(tenantID, feature, id string) (dataPath string, metaPath string, err error) {
	if strings.TrimSpace(tenantID) == "" || strings.TrimSpace(feature) == "" || strings.TrimSpace(id) == "" {
		return "", "", fmt.Errorf("%w: tenant_id, feature, and id are required", ErrInvalidInput)
	}
	baseDir := filepath.Join(filepath.Dir(s.filePath), "artifacts", sanitizeArtifactToken(tenantID), sanitizeArtifactToken(feature))
	safeID := sanitizeArtifactToken(id)
	return filepath.Join(baseDir, safeID+".bin"), filepath.Join(baseDir, safeID+".meta.json"), nil
}

// SaveArtifact atomically persists a tenant-isolated binary artifact (PDF, EPUB, XML, PNG, SVG, ZPL)
// with 0o600 permissions, fsync durability, and SHA-256 integrity metadata.
func (s *DurableStore) SaveArtifact(tenantID, feature, id, filename, contentType string, data []byte) (ArtifactMeta, error) {
	if len(data) == 0 {
		return ArtifactMeta{}, fmt.Errorf("%w: artifact payload must not be empty", ErrInvalidInput)
	}
	dataPath, metaPath, err := s.artifactPaths(tenantID, feature, id)
	if err != nil {
		return ArtifactMeta{}, err
	}
	if err := os.MkdirAll(filepath.Dir(dataPath), 0o700); err != nil {
		return ArtifactMeta{}, fmt.Errorf("create artifact directory: %w", err)
	}

	sum := sha256.Sum256(data)
	meta := ArtifactMeta{
		TenantID:    tenantID,
		Feature:     feature,
		ID:          id,
		Filename:    sanitizeArtifactToken(filename),
		ContentType: strings.TrimSpace(contentType),
		SizeBytes:   len(data),
		SHA256:      hex.EncodeToString(sum[:]),
		CreatedAt:   time.Now().UTC(),
	}
	if meta.ContentType == "" {
		meta.ContentType = "application/octet-stream"
	}

	if err := writeAtomic0600(dataPath, data); err != nil {
		return ArtifactMeta{}, err
	}
	metaBytes, err := json.Marshal(meta)
	if err != nil {
		return ArtifactMeta{}, fmt.Errorf("marshal artifact metadata: %w", err)
	}
	if err := writeAtomic0600(metaPath, metaBytes); err != nil {
		return ArtifactMeta{}, err
	}
	return meta, nil
}

// LoadArtifact reads a tenant-isolated binary artifact and verifies its SHA-256 integrity.
func (s *DurableStore) LoadArtifact(tenantID, feature, id string) ([]byte, ArtifactMeta, error) {
	dataPath, metaPath, err := s.artifactPaths(tenantID, feature, id)
	if err != nil {
		return nil, ArtifactMeta{}, err
	}
	metaRaw, err := os.ReadFile(metaPath) //#nosec G304 -- path derived from sanitized tokens under durable store directory
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ArtifactMeta{}, ErrNotFound
		}
		return nil, ArtifactMeta{}, fmt.Errorf("read artifact metadata: %w", err)
	}
	var meta ArtifactMeta
	if err := json.Unmarshal(metaRaw, &meta); err != nil {
		return nil, ArtifactMeta{}, fmt.Errorf("decode artifact metadata: %w", err)
	}
	if meta.TenantID != tenantID {
		return nil, ArtifactMeta{}, ErrNotFound
	}
	data, err := os.ReadFile(dataPath) //#nosec G304 -- path derived from sanitized tokens under durable store directory
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ArtifactMeta{}, ErrNotFound
		}
		return nil, ArtifactMeta{}, fmt.Errorf("read artifact bytes: %w", err)
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != meta.SHA256 {
		return nil, ArtifactMeta{}, fmt.Errorf("%w: artifact checksum mismatch", ErrConflict)
	}
	return data, meta, nil
}

// DeleteArtifact removes a tenant-isolated binary artifact from disk.
func (s *DurableStore) DeleteArtifact(tenantID, feature, id string) error {
	dataPath, metaPath, err := s.artifactPaths(tenantID, feature, id)
	if err != nil {
		return err
	}
	_ = os.Remove(dataPath)
	_ = os.Remove(metaPath)
	return nil
}

func writeAtomic0600(targetPath string, data []byte) error {
	tmpPath := targetPath + ".tmp"
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600) //#nosec G304 -- controlled atomic temp file in store dir
	if err != nil {
		return fmt.Errorf("open temp artifact file: %w", err)
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("write temp artifact file: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("fsync temp artifact file: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("close temp artifact file: %w", err)
	}
	if err := os.Rename(tmpPath, targetPath); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("rename temp artifact file: %w", err)
	}
	return nil
}
