// Package auth enforces fail-closed API key and HMAC-SHA256 Bearer authentication with RBAC.
package auth

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
)

const (
	// SigningSecretEnvVar is the validated environment variable holding the HMAC-SHA256 signing secret.
	SigningSecretEnvVar = "GOOTRJBERG_PROD_SIGNING_SECRET" //#nosec G101 -- environment variable name, not a credential
	minSigningSecretLen = 32
)

// Principal represents a server-verified identity extracted strictly from an API key or signed Bearer token.
type Principal struct {
	TenantID  string   `json:"tenant_id"`
	ActorID   string   `json:"actor_id"`
	Roles     []string `json:"roles"`
	AuthType  string   `json:"auth_type"`
	ExpiresAt int64    `json:"exp,omitempty"`
}

// GuardError is a fail-closed structured auth/RBAC error returned with Cache-Control: no-store.
type GuardError struct {
	StatusCode int    `json:"-"`
	Code       string `json:"code"`
	Message    string `json:"message"`
}

// Error implements the error interface for GuardError.
func (e *GuardError) Error() string {
	return fmt.Sprintf("%s (%d): %s", e.Code, e.StatusCode, e.Message)
}

// KeyLookup resolves an API key record by its SHA-256 lookup hash from durable storage.
type KeyLookup interface {
	LookupAPIKeyByHash(ctx context.Context, lookupHash string) (db.APIKeyRecord, error)
}

// Guard enforces centralized fail-closed authentication, tenant isolation, and role checks.
// It NEVER trusts raw x-actor-id, x-actor-roles, x-actor-permissions, or unverified x-tenant-id headers.
type Guard struct {
	keys          KeyLookup
	signingSecret []byte
	now           func() time.Time
}

// ValidateSigningSecret enforces a non-empty >=32-byte signing secret (never hardcoded defaults).
func ValidateSigningSecret(secret string) ([]byte, error) {
	trimmed := strings.TrimSpace(secret)
	if len(trimmed) < minSigningSecretLen {
		return nil, fmt.Errorf("%s must be at least %d bytes", SigningSecretEnvVar, minSigningSecretLen)
	}
	return []byte(trimmed), nil
}

// LoadSigningSecretFromEnv loads and validates GOOTRJBERG_PROD_SIGNING_SECRET from the environment.
func LoadSigningSecretFromEnv() ([]byte, error) {
	return ValidateSigningSecret(os.Getenv(SigningSecretEnvVar))
}

// NewGuard constructs a fail-closed Guard bound to a real KeyLookup and validated signing secret.
func NewGuard(keys KeyLookup, signingSecret []byte) (*Guard, error) {
	if keys == nil {
		return nil, errors.New("auth guard requires a non-nil KeyLookup store")
	}
	if len(signingSecret) < minSigningSecretLen {
		return nil, fmt.Errorf("auth guard signing secret must be at least %d bytes", minSigningSecretLen)
	}
	sec := append([]byte(nil), signingSecret...)
	return &Guard{
		keys:          keys,
		signingSecret: sec,
		now:           func() time.Time { return time.Now().UTC() },
	}, nil
}

// SignBearerToken creates a deterministic HMAC-SHA256 signed Bearer token (<b64url(payload)>.<b64url(sig)>).
func SignBearerToken(signingSecret []byte, p Principal, ttl time.Duration) (string, error) {
	if len(signingSecret) < minSigningSecretLen {
		return "", fmt.Errorf("signing secret must be at least %d bytes", minSigningSecretLen)
	}
	if p.TenantID == "" || p.ActorID == "" {
		return "", errors.New("principal tenant_id and actor_id are required")
	}
	if ttl <= 0 {
		ttl = time.Hour
	}
	claims := Principal{
		TenantID:  p.TenantID,
		ActorID:   p.ActorID,
		Roles:     append([]string(nil), p.Roles...),
		AuthType:  "bearer_hmac",
		ExpiresAt: time.Now().UTC().Add(ttl).Unix(),
	}
	payloadBytes, err := json.Marshal(claims)
	if err != nil {
		return "", fmt.Errorf("marshal token claims: %w", err)
	}
	payloadB64 := base64.RawURLEncoding.EncodeToString(payloadBytes)
	mac := hmac.New(sha256.New, signingSecret)
	_, _ = mac.Write([]byte(payloadB64))
	sigB64 := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return payloadB64 + "." + sigB64, nil
}

// Authenticate verifies X-API-Key or Authorization: Bearer <token>, checks tenant header consistency,
// and enforces requiredRoles (empty roles always fail closed with 403 FORBIDDEN_ROLE).
func (g *Guard) Authenticate(ctx context.Context, req *http.Request, requiredRoles ...string) (Principal, *GuardError) {
	if req == nil {
		return Principal{}, &GuardError{
			StatusCode: http.StatusUnauthorized,
			Code:       "UNAUTHENTICATED",
			Message:    "missing request context",
		}
	}

	var (
		principal Principal
		authed    bool
	)

	if rawKey := strings.TrimSpace(req.Header.Get("X-API-Key")); rawKey != "" {
		rec, err := g.keys.LookupAPIKeyByHash(ctx, db.HashAPIKey(rawKey))
		if err != nil {
			return Principal{}, &GuardError{
				StatusCode: http.StatusUnauthorized,
				Code:       "UNAUTHENTICATED",
				Message:    "invalid api key",
			}
		}
		if rec.RevokedAt != nil {
			return Principal{}, &GuardError{
				StatusCode: http.StatusUnauthorized,
				Code:       "UNAUTHENTICATED",
				Message:    "api key has been revoked",
			}
		}
		if rec.ExpiresAt != nil && g.now().After(*rec.ExpiresAt) {
			return Principal{}, &GuardError{
				StatusCode: http.StatusUnauthorized,
				Code:       "UNAUTHENTICATED",
				Message:    "api key has expired",
			}
		}
		principal = Principal{
			TenantID: rec.TenantID,
			ActorID:  rec.ActorID,
			Roles:    append([]string(nil), rec.Roles...),
			AuthType: "api_key",
		}
		authed = true
	} else if authz := strings.TrimSpace(req.Header.Get("Authorization")); strings.HasPrefix(strings.ToLower(authz), "bearer ") {
		token := strings.TrimSpace(authz[7:])
		verified, gErr := g.verifyBearer(token)
		if gErr != nil {
			return Principal{}, gErr
		}
		principal = verified
		authed = true
	}

	if !authed || principal.TenantID == "" || principal.ActorID == "" {
		return Principal{}, &GuardError{
			StatusCode: http.StatusUnauthorized,
			Code:       "UNAUTHENTICATED",
			Message:    "valid X-API-Key or Authorization Bearer credential is required",
		}
	}

	if claimedTenant := strings.TrimSpace(req.Header.Get("X-Tenant-ID")); claimedTenant != "" && claimedTenant != principal.TenantID {
		return Principal{}, &GuardError{
			StatusCode: http.StatusForbidden,
			Code:       "TENANT_HEADER_MISMATCH",
			Message:    "X-Tenant-ID does not match authenticated tenant",
		}
	}

	if len(principal.Roles) == 0 {
		return Principal{}, &GuardError{
			StatusCode: http.StatusForbidden,
			Code:       "FORBIDDEN_ROLE",
			Message:    "authenticated principal has no assigned roles",
		}
	}

	if len(requiredRoles) > 0 && !hasAnyRole(principal.Roles, requiredRoles) {
		return Principal{}, &GuardError{
			StatusCode: http.StatusForbidden,
			Code:       "FORBIDDEN_ROLE",
			Message:    "principal lacks required role for this operation",
		}
	}

	return principal, nil
}

// EnforceTenantMatch verifies a target resource tenant matches the authenticated principal's tenant.
func EnforceTenantMatch(p Principal, targetTenantID string) *GuardError {
	if targetTenantID != "" && targetTenantID != p.TenantID {
		return &GuardError{
			StatusCode: http.StatusForbidden,
			Code:       "TENANT_MISMATCH",
			Message:    "cross-tenant resource access is forbidden",
		}
	}
	return nil
}

// WriteGuardError writes a JSON error payload with Cache-Control: no-store.
func WriteGuardError(w http.ResponseWriter, err *GuardError) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(err.StatusCode)
	_ = json.NewEncoder(w).Encode(map[string]string{
		"error":   err.Code,
		"code":    err.Code,
		"message": err.Message,
	})
}

func (g *Guard) verifyBearer(token string) (Principal, *GuardError) {
	parts := strings.Split(token, ".")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return Principal{}, &GuardError{
			StatusCode: http.StatusUnauthorized,
			Code:       "UNAUTHENTICATED",
			Message:    "malformed bearer token",
		}
	}
	expectedMAC := hmac.New(sha256.New, g.signingSecret)
	_, _ = expectedMAC.Write([]byte(parts[0]))
	expectedSig := expectedMAC.Sum(nil)

	gotSig, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || subtle.ConstantTimeCompare(gotSig, expectedSig) != 1 {
		return Principal{}, &GuardError{
			StatusCode: http.StatusUnauthorized,
			Code:       "UNAUTHENTICATED",
			Message:    "invalid bearer token signature",
		}
	}

	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return Principal{}, &GuardError{
			StatusCode: http.StatusUnauthorized,
			Code:       "UNAUTHENTICATED",
			Message:    "invalid bearer token encoding",
		}
	}
	var claims Principal
	if err := json.Unmarshal(payloadBytes, &claims); err != nil {
		return Principal{}, &GuardError{
			StatusCode: http.StatusUnauthorized,
			Code:       "UNAUTHENTICATED",
			Message:    "invalid bearer token payload",
		}
	}
	if claims.ExpiresAt <= 0 || g.now().Unix() > claims.ExpiresAt {
		return Principal{}, &GuardError{
			StatusCode: http.StatusUnauthorized,
			Code:       "UNAUTHENTICATED",
			Message:    "bearer token has expired",
		}
	}
	claims.AuthType = "bearer_hmac"
	return claims, nil
}

func hasAnyRole(principalRoles, required []string) bool {
	roleSet := make(map[string]struct{}, len(principalRoles))
	for _, r := range principalRoles {
		roleSet[strings.ToLower(strings.TrimSpace(r))] = struct{}{}
	}
	if _, ok := roleSet["admin"]; ok {
		return true
	}
	for _, req := range required {
		if _, ok := roleSet[strings.ToLower(strings.TrimSpace(req))]; ok {
			return true
		}
	}
	return false
}
