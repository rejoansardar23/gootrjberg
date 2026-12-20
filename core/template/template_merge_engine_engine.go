package template

import (
	"bytes"
	"container/list"
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	litho "github.com/rejoansardar23/vendor-gootenberg-litho/pkg/pdf"
)

// DefaultPolicyID is the built-in fail-closed policy pre-registered by [NewPolicyRegistry].
const DefaultPolicyID = "default-strict-v1"

// KeyRegistry manages tenant-scoped Ed25519 verification keys with rotation and revocation.
type KeyRegistry struct {
	mu   sync.RWMutex
	keys map[string]map[string]*storedKey
}

type storedKey struct {
	meta TrustedKey
	pub  ed25519.PublicKey
}

// NewKeyRegistry creates an empty, thread-safe [KeyRegistry].
func NewKeyRegistry() *KeyRegistry {
	return &KeyRegistry{
		keys: make(map[string]map[string]*storedKey),
	}
}

// RegisterKey validates and registers a tenant-scoped Ed25519 public key.
func (r *KeyRegistry) RegisterKey(key TrustedKey) error {
	if err := ValidateSafeIdentifier(key.KeyID); err != nil {
		return fmt.Errorf("invalid key_id: %w", err)
	}
	if err := ValidateTenantID(key.TenantID); err != nil {
		return fmt.Errorf("invalid key tenant_id: %w", err)
	}
	pubBytes, err := base64.StdEncoding.DecodeString(key.PublicKeyBase64)
	if err != nil {
		return fmt.Errorf("decode public_key_base64: %w", ErrValidation)
	}
	if len(pubBytes) != ed25519.PublicKeySize {
		return fmt.Errorf("invalid Ed25519 public key size %d: %w", len(pubBytes), ErrValidation)
	}
	if key.Status == "" {
		key.Status = KeyStatusActive
	}
	switch key.Status {
	case KeyStatusActive, KeyStatusVerifyOnly, KeyStatusRevoked:
	default:
		return fmt.Errorf("invalid key status %q: %w", key.Status, ErrValidation)
	}
	if key.CreatedAt.IsZero() {
		key.CreatedAt = time.Now().UTC()
	} else {
		key.CreatedAt = key.CreatedAt.UTC()
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	tenantMap, ok := r.keys[key.TenantID]
	if !ok {
		tenantMap = make(map[string]*storedKey)
		r.keys[key.TenantID] = tenantMap
	}
	pubCopy := make(ed25519.PublicKey, len(pubBytes))
	copy(pubCopy, pubBytes)
	tenantMap[key.KeyID] = &storedKey{
		meta: cloneTrustedKey(key),
		pub:  pubCopy,
	}
	return nil
}

// RotateKey marks oldKeyID as verify_only and registers newKey as active for tenantID.
func (r *KeyRegistry) RotateKey(tenantID, oldKeyID string, newKey TrustedKey) error {
	if err := ValidateTenantID(tenantID); err != nil {
		return err
	}
	if err := ValidateSafeIdentifier(oldKeyID); err != nil {
		return fmt.Errorf("invalid old key_id: %w", err)
	}
	if err := ValidateSafeIdentifier(newKey.KeyID); err != nil {
		return fmt.Errorf("invalid new key_id: %w", err)
	}
	if newKey.TenantID == "" {
		newKey.TenantID = tenantID
	} else if newKey.TenantID != tenantID {
		return fmt.Errorf("new key tenant_id %q does not match %q: %w", newKey.TenantID, tenantID, ErrForbidden)
	}
	pubBytes, err := base64.StdEncoding.DecodeString(newKey.PublicKeyBase64)
	if err != nil {
		return fmt.Errorf("decode new public_key_base64: %w", ErrValidation)
	}
	if len(pubBytes) != ed25519.PublicKeySize {
		return fmt.Errorf("invalid Ed25519 public key size %d: %w", len(pubBytes), ErrValidation)
	}

	now := time.Now().UTC()
	newKey.Status = KeyStatusActive
	if newKey.CreatedAt.IsZero() {
		newKey.CreatedAt = now
	} else {
		newKey.CreatedAt = newKey.CreatedAt.UTC()
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	tenantMap, ok := r.keys[tenantID]
	if !ok {
		return fmt.Errorf("key %q for tenant %q: %w", oldKeyID, tenantID, ErrKeyNotFound)
	}
	oldEntry, exists := tenantMap[oldKeyID]
	if !exists {
		return fmt.Errorf("key %q for tenant %q: %w", oldKeyID, tenantID, ErrKeyNotFound)
	}
	if oldEntry.meta.Status == KeyStatusRevoked {
		return fmt.Errorf("cannot rotate revoked key %q: %w", oldKeyID, ErrKeyRevoked)
	}

	oldEntry.meta.Status = KeyStatusVerifyOnly
	oldEntry.meta.RotatedAt = now

	pubCopy := make(ed25519.PublicKey, len(pubBytes))
	copy(pubCopy, pubBytes)
	tenantMap[newKey.KeyID] = &storedKey{
		meta: cloneTrustedKey(newKey),
		pub:  pubCopy,
	}
	return nil
}

// RevokeKey marks a tenant key as revoked so subsequent verification attempts fail.
func (r *KeyRegistry) RevokeKey(tenantID, keyID string) error {
	if err := ValidateTenantID(tenantID); err != nil {
		return err
	}
	if err := ValidateSafeIdentifier(keyID); err != nil {
		return fmt.Errorf("invalid key_id: %w", err)
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	tenantMap, ok := r.keys[tenantID]
	if !ok {
		return fmt.Errorf("key %q for tenant %q: %w", keyID, tenantID, ErrKeyNotFound)
	}
	entry, exists := tenantMap[keyID]
	if !exists {
		return fmt.Errorf("key %q for tenant %q: %w", keyID, tenantID, ErrKeyNotFound)
	}
	entry.meta.Status = KeyStatusRevoked
	return nil
}

// LookupKey retrieves a tenant-scoped Ed25519 public key, enforcing tenant isolation,
// revocation status, and expiration checks.
func (r *KeyRegistry) LookupKey(tenantID, keyID string) (TrustedKey, ed25519.PublicKey, error) {
	if err := ValidateTenantID(tenantID); err != nil {
		return TrustedKey{}, nil, err
	}
	if err := ValidateSafeIdentifier(keyID); err != nil {
		return TrustedKey{}, nil, fmt.Errorf("invalid key_id: %w", err)
	}

	r.mu.RLock()
	defer r.mu.RUnlock()
	tenantMap, ok := r.keys[tenantID]
	if !ok {
		return TrustedKey{}, nil, fmt.Errorf("key %q for tenant %q: %w", keyID, tenantID, ErrKeyNotFound)
	}
	entry, exists := tenantMap[keyID]
	if !exists {
		return TrustedKey{}, nil, fmt.Errorf("key %q for tenant %q: %w", keyID, tenantID, ErrKeyNotFound)
	}
	if entry.meta.Status == KeyStatusRevoked {
		return TrustedKey{}, nil, fmt.Errorf("key %q is revoked: %w", keyID, ErrKeyRevoked)
	}
	if entry.meta.ExpiresAt != nil && !time.Now().UTC().Before(*entry.meta.ExpiresAt) {
		return TrustedKey{}, nil, fmt.Errorf("key %q is expired: %w", keyID, ErrKeyRevoked)
	}
	pubCopy := make(ed25519.PublicKey, len(entry.pub))
	copy(pubCopy, entry.pub)
	return cloneTrustedKey(entry.meta), pubCopy, nil
}

// ListKeys returns a sorted snapshot of all keys registered for tenantID.
func (r *KeyRegistry) ListKeys(tenantID string) []TrustedKey {
	r.mu.RLock()
	defer r.mu.RUnlock()
	tenantMap, ok := r.keys[tenantID]
	if !ok {
		return nil
	}
	out := make([]TrustedKey, 0, len(tenantMap))
	for _, entry := range tenantMap {
		out = append(out, cloneTrustedKey(entry.meta))
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].KeyID < out[j].KeyID
	})
	return out
}

// KeyStatusDigest returns a deterministic SHA-256 digest of a tenant's key states,
// including live expiration state, so cache entries automatically miss after key
// registration, rotation, revocation, or expiration.
func (r *KeyRegistry) KeyStatusDigest(tenantID string) string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	tenantMap := r.keys[tenantID]
	if len(tenantMap) == 0 {
		return "empty"
	}
	ids := make([]string, 0, len(tenantMap))
	for id := range tenantMap {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	now := time.Now().UTC()
	h := sha256.New()
	for _, id := range ids {
		entry := tenantMap[id]
		_, _ = fmt.Fprintf(h, "%s|%s|%s|", id, entry.meta.Status, entry.meta.PublicKeyBase64)
		if entry.meta.ExpiresAt != nil {
			expired := !now.Before(*entry.meta.ExpiresAt)
			_, _ = fmt.Fprintf(h, "%s|expired=%t|", entry.meta.ExpiresAt.UTC().Format(time.RFC3339Nano), expired)
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

func cloneTrustedKey(k TrustedKey) TrustedKey {
	out := k
	if k.ExpiresAt != nil {
		exp := k.ExpiresAt.UTC()
		out.ExpiresAt = &exp
	}
	return out
}

// PolicyRegistry stores validated tenant-scoped and global policy DAGs.
type PolicyRegistry struct {
	mu       sync.RWMutex
	policies map[string]map[string]PolicyDAG
}

// NewPolicyRegistry creates a [PolicyRegistry] pre-populated with the default
// fail-closed policy ("default-strict-v1").
func NewPolicyRegistry() *PolicyRegistry {
	reg := &PolicyRegistry{
		policies: make(map[string]map[string]PolicyDAG),
	}
	defaultDAG := PolicyDAG{
		PolicyID: DefaultPolicyID,
		Version:  "1.0.0",
		TenantID: "*",
		Nodes: []PolicyNode{
			{
				ID:         "tenant-match",
				Kind:       PolicyRuleRequireTenantMatch,
				FailClosed: true,
			},
			{
				ID:         "require-sig",
				DependsOn:  []string{"tenant-match"},
				Kind:       PolicyRuleRequireSignature,
				FailClosed: true,
			},
			{
				ID:         "max-sources",
				DependsOn:  []string{"require-sig"},
				Kind:       PolicyRuleMaxSources,
				Params:     map[string]string{"max": strconv.Itoa(MaxSources)},
				FailClosed: true,
			},
			{
				ID:         "max-bytes",
				DependsOn:  []string{"max-sources"},
				Kind:       PolicyRuleMaxTotalBytes,
				Params:     map[string]string{"max_bytes": strconv.Itoa(MaxPayloadBytes)},
				FailClosed: true,
			},
		},
	}
	_ = reg.RegisterPolicy(defaultDAG)
	return reg
}

// RegisterPolicy validates a policy DAG for structure, supported rule kinds,
// limits, and acyclicity before storing it under its tenant scope.
func (r *PolicyRegistry) RegisterPolicy(dag PolicyDAG) error {
	if err := ValidateSafeIdentifier(dag.PolicyID); err != nil {
		return fmt.Errorf("invalid policy_id: %w", err)
	}
	if dag.TenantID == "" {
		return fmt.Errorf("policy tenant_id is required: %w", ErrValidation)
	}
	if dag.TenantID != "*" {
		if err := ValidateTenantID(dag.TenantID); err != nil {
			return fmt.Errorf("invalid policy tenant_id: %w", err)
		}
	}
	if dag.Version == "" {
		dag.Version = "1.0.0"
	}
	for _, node := range dag.Nodes {
		if !isValidPolicyRuleKind(node.Kind) {
			return fmt.Errorf("policy node %q has unsupported rule kind %q: %w", node.ID, node.Kind, ErrValidation)
		}
	}
	if _, err := topologicalSortDAG(dag); err != nil {
		return err
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	tenantMap, ok := r.policies[dag.TenantID]
	if !ok {
		tenantMap = make(map[string]PolicyDAG)
		r.policies[dag.TenantID] = tenantMap
	}
	tenantMap[dag.PolicyID] = clonePolicyDAG(dag)
	return nil
}

func isValidPolicyRuleKind(kind PolicyRuleKind) bool {
	switch kind {
	case PolicyRuleRequireSignature,
		PolicyRuleMaxSources,
		PolicyRuleMaxTotalBytes,
		PolicyRuleAllowedTemplatePrefix,
		PolicyRuleRequireMetadataKeys,
		PolicyRuleDenyUntrustedVariables,
		PolicyRuleRequireTenantMatch:
		return true
	default:
		return false
	}
}

// GetPolicy looks up policyID for tenantID, falling back to global ("*") policies.
func (r *PolicyRegistry) GetPolicy(tenantID, policyID string) (PolicyDAG, error) {
	if err := ValidateSafeIdentifier(policyID); err != nil {
		return PolicyDAG{}, fmt.Errorf("invalid policy_id: %w", err)
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	if tenantMap, ok := r.policies[tenantID]; ok {
		if dag, exists := tenantMap[policyID]; exists {
			return clonePolicyDAG(dag), nil
		}
	}
	if globalMap, ok := r.policies["*"]; ok {
		if dag, exists := globalMap[policyID]; exists {
			return clonePolicyDAG(dag), nil
		}
	}
	return PolicyDAG{}, fmt.Errorf("policy %q for tenant %q: %w", policyID, tenantID, ErrNotFound)
}

// ListPolicies returns all policies visible to tenantID, with tenant-scoped
// policies overriding global policies of the same ID.
func (r *PolicyRegistry) ListPolicies(tenantID string) []PolicyDAG {
	r.mu.RLock()
	defer r.mu.RUnlock()
	merged := make(map[string]PolicyDAG)
	for id, dag := range r.policies["*"] {
		merged[id] = clonePolicyDAG(dag)
	}
	for id, dag := range r.policies[tenantID] {
		merged[id] = clonePolicyDAG(dag)
	}
	out := make([]PolicyDAG, 0, len(merged))
	for _, dag := range merged {
		out = append(out, dag)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].PolicyID < out[j].PolicyID
	})
	return out
}

func clonePolicyDAG(dag PolicyDAG) PolicyDAG {
	out := dag
	if len(dag.Nodes) > 0 {
		out.Nodes = make([]PolicyNode, len(dag.Nodes))
		for i, n := range dag.Nodes {
			nodeCopy := n
			if len(n.DependsOn) > 0 {
				nodeCopy.DependsOn = slices.Clone(n.DependsOn)
			}
			if len(n.Params) > 0 {
				nodeCopy.Params = maps.Clone(n.Params)
			}
			out.Nodes[i] = nodeCopy
		}
	}
	return out
}

// PolicyEvalContext supplies the runtime inputs evaluated against a [PolicyDAG].
type PolicyEvalContext struct {
	TenantID          string
	PolicyTenantID    string
	TemplateID        string
	SourcesCount      int
	TotalBytes        int64
	Metadata          map[string]string
	Variables         map[string]string
	SignatureVerified bool
	SignatureKeyID    string
}

// EvaluatePolicyDAG validates acyclicity and depth limits using deterministic
// Kahn's topological sort, then evaluates every rule node fail-closed.
func EvaluatePolicyDAG(dag PolicyDAG, evalCtx PolicyEvalContext) (*PolicyDecision, error) {
	start := time.Now()
	now := start.UTC()
	decision := &PolicyDecision{
		PolicyID:    dag.PolicyID,
		Allowed:     false,
		EvaluatedAt: now,
	}

	if evalCtx.PolicyTenantID == "" {
		evalCtx.PolicyTenantID = dag.TenantID
	}

	order, err := topologicalSortDAG(dag)
	if err != nil {
		decision.DenyReason = err.Error()
		decision.DurationUs = time.Since(start).Microseconds()
		return decision, err
	}

	nodeByID := make(map[string]PolicyNode, len(dag.Nodes))
	for _, n := range dag.Nodes {
		nodeByID[n.ID] = n
	}

	decision.EvaluationOrder = order
	decision.Results = make([]PolicyNodeResult, 0, len(order))
	allAllowed := true

	for _, id := range order {
		node := nodeByID[id]
		nodeStart := time.Now()
		allowed, reason := evaluatePolicyNode(node, evalCtx)
		decision.Results = append(decision.Results, PolicyNodeResult{
			NodeID:     node.ID,
			Kind:       node.Kind,
			Allowed:    allowed,
			Reason:     reason,
			DurationUs: time.Since(nodeStart).Microseconds(),
		})
		if !allowed && allAllowed {
			allAllowed = false
			decision.DenyReason = fmt.Sprintf("node %q (%s): %s", node.ID, node.Kind, reason)
		}
	}

	decision.Allowed = allAllowed
	decision.DurationUs = time.Since(start).Microseconds()
	return decision, nil
}

func topologicalSortDAG(dag PolicyDAG) ([]string, error) {
	if len(dag.Nodes) == 0 {
		return nil, fmt.Errorf("policy DAG must contain at least one node: %w", ErrValidation)
	}
	if len(dag.Nodes) > MaxDAGNodes {
		return nil, fmt.Errorf("policy DAG node count %d exceeds limit %d: %w", len(dag.Nodes), MaxDAGNodes, ErrDAGLimitExceeded)
	}

	nodeSet := make(map[string]struct{}, len(dag.Nodes))
	inDegree := make(map[string]int, len(dag.Nodes))
	dependents := make(map[string][]string, len(dag.Nodes))
	depth := make(map[string]int, len(dag.Nodes))

	for _, n := range dag.Nodes {
		if err := ValidateSafeIdentifier(n.ID); err != nil {
			return nil, fmt.Errorf("invalid policy node id: %w", err)
		}
		if _, dup := nodeSet[n.ID]; dup {
			return nil, fmt.Errorf("duplicate policy node id %q: %w", n.ID, ErrValidation)
		}
		nodeSet[n.ID] = struct{}{}
		inDegree[n.ID] = 0
		depth[n.ID] = 1
	}

	for _, n := range dag.Nodes {
		seenDep := make(map[string]struct{}, len(n.DependsOn))
		for _, dep := range n.DependsOn {
			if _, ok := nodeSet[dep]; !ok {
				return nil, fmt.Errorf("policy node %q depends on unknown node %q: %w", n.ID, dep, ErrValidation)
			}
			if dep == n.ID {
				return nil, fmt.Errorf("policy node %q depends on itself: %w", n.ID, ErrDAGCycle)
			}
			if _, dup := seenDep[dep]; dup {
				continue
			}
			seenDep[dep] = struct{}{}
			dependents[dep] = append(dependents[dep], n.ID)
			inDegree[n.ID]++
		}
	}

	ready := make([]string, 0, len(dag.Nodes))
	for id, deg := range inDegree {
		if deg == 0 {
			ready = append(ready, id)
		}
	}
	sort.Strings(ready)

	order := make([]string, 0, len(dag.Nodes))
	maxDepth := 0

	for len(ready) > 0 {
		curr := ready[0]
		ready = ready[1:]
		order = append(order, curr)
		if depth[curr] > maxDepth {
			maxDepth = depth[curr]
		}
		children := dependents[curr]
		sort.Strings(children)
		for _, child := range children {
			if depth[curr]+1 > depth[child] {
				depth[child] = depth[curr] + 1
			}
			inDegree[child]--
			if inDegree[child] == 0 {
				ready = append(ready, child)
				sort.Strings(ready)
			}
		}
	}

	if len(order) < len(dag.Nodes) {
		return nil, fmt.Errorf("policy DAG %q contains a cycle: %w", dag.PolicyID, ErrDAGCycle)
	}
	if maxDepth > MaxDAGDepth {
		return nil, fmt.Errorf("policy DAG %q depth %d exceeds limit %d: %w", dag.PolicyID, maxDepth, MaxDAGDepth, ErrDAGLimitExceeded)
	}
	return order, nil
}

func evaluatePolicyNode(node PolicyNode, evalCtx PolicyEvalContext) (bool, string) {
	switch node.Kind {
	case PolicyRuleRequireSignature:
		if !evalCtx.SignatureVerified || evalCtx.SignatureKeyID == "" {
			return false, "valid Ed25519 signature is required"
		}
		return true, ""

	case PolicyRuleMaxSources:
		limit := MaxSources
		if raw := strings.TrimSpace(node.Params["max"]); raw != "" {
			parsed, err := strconv.Atoi(raw)
			if err != nil || parsed <= 0 {
				return false, "invalid max_sources parameter"
			}
			limit = parsed
		}
		if evalCtx.SourcesCount <= 0 || evalCtx.SourcesCount > limit {
			return false, fmt.Sprintf("sources count %d exceeds allowed maximum %d", evalCtx.SourcesCount, limit)
		}
		return true, ""

	case PolicyRuleMaxTotalBytes:
		limit := int64(MaxPayloadBytes)
		raw := strings.TrimSpace(node.Params["max_bytes"])
		if raw == "" {
			raw = strings.TrimSpace(node.Params["max"])
		}
		if raw != "" {
			parsed, err := strconv.ParseInt(raw, 10, 64)
			if err != nil || parsed <= 0 {
				return false, "invalid max_total_bytes parameter"
			}
			limit = parsed
		}
		if evalCtx.TotalBytes < 0 || evalCtx.TotalBytes > limit {
			return false, fmt.Sprintf("total bytes %d exceeds allowed maximum %d", evalCtx.TotalBytes, limit)
		}
		return true, ""

	case PolicyRuleAllowedTemplatePrefix:
		raw := strings.TrimSpace(node.Params["prefixes"])
		if raw == "" {
			raw = strings.TrimSpace(node.Params["prefix"])
		}
		if raw == "" {
			return false, "no allowed template prefix configured"
		}
		for _, p := range strings.Split(raw, ",") {
			prefix := strings.TrimSpace(p)
			if prefix != "" && strings.HasPrefix(evalCtx.TemplateID, prefix) {
				return true, ""
			}
		}
		return false, fmt.Sprintf("template_id %q does not match allowed prefixes", evalCtx.TemplateID)

	case PolicyRuleRequireMetadataKeys:
		raw := strings.TrimSpace(node.Params["keys"])
		if raw == "" {
			return false, "no required metadata keys configured"
		}
		for _, k := range strings.Split(raw, ",") {
			key := strings.TrimSpace(k)
			if key == "" {
				continue
			}
			if strings.TrimSpace(evalCtx.Metadata[key]) == "" {
				return false, fmt.Sprintf("required metadata key %q is missing or empty", key)
			}
		}
		return true, ""

	case PolicyRuleDenyUntrustedVariables:
		var allowSet map[string]struct{}
		if raw := strings.TrimSpace(node.Params["allowed_keys"]); raw != "" {
			allowSet = make(map[string]struct{})
			for _, k := range strings.Split(raw, ",") {
				if trimmed := strings.TrimSpace(k); trimmed != "" {
					allowSet[trimmed] = struct{}{}
				}
			}
		}
		for k, v := range evalCtx.Variables {
			if allowSet != nil {
				if _, ok := allowSet[k]; !ok {
					return false, fmt.Sprintf("variable %q is not in allowlist", k)
				}
			}
			if hasControlOrInjectionChars(v) || HasPathTraversal(v) {
				return false, fmt.Sprintf("variable %q contains untrusted characters", k)
			}
		}
		return true, ""

	case PolicyRuleRequireTenantMatch:
		if evalCtx.TenantID == "" {
			return false, "tenant_id is empty"
		}
		if expected := strings.TrimSpace(node.Params["tenant_id"]); expected != "" && evalCtx.TenantID != expected {
			return false, fmt.Sprintf("tenant_id %q does not match required tenant %q", evalCtx.TenantID, expected)
		}
		if evalCtx.PolicyTenantID != "" && evalCtx.PolicyTenantID != "*" && evalCtx.TenantID != evalCtx.PolicyTenantID {
			return false, fmt.Sprintf("tenant_id %q does not match policy tenant %q", evalCtx.TenantID, evalCtx.PolicyTenantID)
		}
		return true, ""

	default:
		return false, fmt.Sprintf("unknown policy rule kind %q", node.Kind)
	}
}

// VerificationCache is a bounded thread-safe LRU and TTL cache for verification decisions.
type VerificationCache struct {
	mu         sync.Mutex
	maxEntries int
	ttl        time.Duration
	ll         *list.List
	items      map[string]*list.Element
	hits       atomic.Uint64
	misses     atomic.Uint64
}

type cacheEntry struct {
	key       string
	tenantID  string
	expiresAt time.Time
	resp      *VerifyCheckResponse
}

// NewVerificationCache creates a bounded [VerificationCache] with maxEntries and ttl.
func NewVerificationCache(maxEntries int, ttl time.Duration) *VerificationCache {
	if maxEntries <= 0 || maxEntries > MaxVerifyCacheEntries {
		maxEntries = MaxVerifyCacheEntries
	}
	if ttl <= 0 {
		ttl = DefaultVerifyCacheTTL
	}
	return &VerificationCache{
		maxEntries: maxEntries,
		ttl:        ttl,
		ll:         list.New(),
		items:      make(map[string]*list.Element, maxEntries),
	}
}

// Get retrieves a non-expired verification decision from the cache.
func (c *VerificationCache) Get(key string) (*VerifyCheckResponse, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	elem, ok := c.items[key]
	if !ok {
		c.misses.Add(1)
		return nil, false
	}
	entry, _ := elem.Value.(*cacheEntry)
	if entry == nil || !time.Now().UTC().Before(entry.expiresAt) {
		c.ll.Remove(elem)
		delete(c.items, key)
		c.misses.Add(1)
		return nil, false
	}
	c.ll.MoveToFront(elem)
	c.hits.Add(1)
	cloned := cloneVerifyResponse(entry.resp)
	cloned.CacheHit = true
	return cloned, true
}

// Set stores a verification decision in the cache using the cache's default TTL,
// evicting the least recently used entry when at capacity.
func (c *VerificationCache) Set(key string, resp *VerifyCheckResponse) {
	c.setWithTenantTTL(key, "", resp, c.ttl)
}

// SetWithTTL stores a verification decision in the cache with an explicit TTL
// capped at the cache's configured default TTL. Non-positive TTLs skip caching.
func (c *VerificationCache) SetWithTTL(key string, resp *VerifyCheckResponse, ttl time.Duration) {
	c.setWithTenantTTL(key, "", resp, ttl)
}

func (c *VerificationCache) setWithTenantTTL(key, tenantID string, resp *VerifyCheckResponse, ttl time.Duration) {
	if resp == nil || key == "" || ttl <= 0 {
		return
	}
	if ttl > c.ttl {
		ttl = c.ttl
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now().UTC()
	if elem, ok := c.items[key]; ok {
		entry, _ := elem.Value.(*cacheEntry)
		if entry != nil {
			entry.tenantID = tenantID
			entry.expiresAt = now.Add(ttl)
			entry.resp = cloneVerifyResponse(resp)
		}
		c.ll.MoveToFront(elem)
		return
	}
	for c.ll.Len() >= c.maxEntries {
		back := c.ll.Back()
		if back == nil {
			break
		}
		c.ll.Remove(back)
		if old, ok := back.Value.(*cacheEntry); ok && old != nil {
			delete(c.items, old.key)
		}
	}
	entry := &cacheEntry{
		key:       key,
		tenantID:  tenantID,
		expiresAt: now.Add(ttl),
		resp:      cloneVerifyResponse(resp),
	}
	elem := c.ll.PushFront(entry)
	c.items[key] = elem
}

// InvalidateTenant removes all cached entries associated with tenantID.
func (c *VerificationCache) InvalidateTenant(tenantID string) {
	if tenantID == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	prefix := tenantID + "|"
	for key, elem := range c.items {
		entry, _ := elem.Value.(*cacheEntry)
		if (entry != nil && entry.tenantID == tenantID) || strings.HasPrefix(key, prefix) {
			c.ll.Remove(elem)
			delete(c.items, key)
		}
	}
}

// Stats returns cache hit count, miss count, and current resident entry count.
func (c *VerificationCache) Stats() (uint64, uint64, int) {
	c.mu.Lock()
	size := c.ll.Len()
	c.mu.Unlock()
	return c.hits.Load(), c.misses.Load(), size
}

func cloneVerifyResponse(resp *VerifyCheckResponse) *VerifyCheckResponse {
	if resp == nil {
		return nil
	}
	out := *resp
	if resp.PolicyDecision != nil {
		pd := *resp.PolicyDecision
		pd.EvaluationOrder = slices.Clone(resp.PolicyDecision.EvaluationOrder)
		pd.Results = slices.Clone(resp.PolicyDecision.Results)
		out.PolicyDecision = &pd
	}
	return &out
}

// GovernanceEngine coordinates Ed25519 signature verification, fail-closed policy
// DAG evaluation, and bounded verification caching.
type GovernanceEngine struct {
	Keys     *KeyRegistry
	Policies *PolicyRegistry
	Cache    *VerificationCache
}

// NewGovernanceEngine creates a [GovernanceEngine] using the provided registries
// and cache, initializing defaults for any nil dependency.
func NewGovernanceEngine(keys *KeyRegistry, policies *PolicyRegistry, cache *VerificationCache) *GovernanceEngine {
	if keys == nil {
		keys = NewKeyRegistry()
	}
	if policies == nil {
		policies = NewPolicyRegistry()
	}
	if cache == nil {
		cache = NewVerificationCache(MaxVerifyCacheEntries, DefaultVerifyCacheTTL)
	}
	return &GovernanceEngine{
		Keys:     keys,
		Policies: policies,
		Cache:    cache,
	}
}

// VerifyCheck validates the request, verifies the Ed25519 signature over
// req.ManifestSHA256, evaluates the baseline registered policy DAG and any
// additive inline policy DAG fail-closed, and caches the resulting decision.
func (e *GovernanceEngine) VerifyCheck(ctx context.Context, req *VerifyCheckRequest) (*VerifyCheckResponse, error) {
	start := time.Now()
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("verification context cancelled: %w", err)
	}
	if req == nil {
		return nil, fmt.Errorf("verify check request is nil: %w", ErrValidation)
	}
	schemaVersion := req.SchemaVersion
	if schemaVersion == "" {
		schemaVersion = SchemaVersionV2
	}
	if schemaVersion != SchemaVersionV2 {
		return nil, fmt.Errorf("unsupported schema_version %q, expected %q: %w", schemaVersion, SchemaVersionV2, ErrValidation)
	}
	if err := ValidateTenantID(req.TenantID); err != nil {
		return nil, err
	}
	if err := ValidateSafeIdentifier(req.TemplateID); err != nil {
		return nil, fmt.Errorf("invalid template_id: %w", err)
	}
	manifestSHA := strings.ToLower(strings.TrimSpace(req.ManifestSHA256))
	if !isHexSHA256(manifestSHA) {
		return nil, fmt.Errorf("manifest_sha256 must be a 64-character hex SHA-256 digest: %w", ErrValidation)
	}
	if req.SourcesCount < 0 {
		return nil, fmt.Errorf("sources_count %d cannot be negative: %w", req.SourcesCount, ErrValidation)
	}
	if req.TotalBytes < 0 {
		return nil, fmt.Errorf("total_bytes %d cannot be negative: %w", req.TotalBytes, ErrValidation)
	}
	if err := validateStringMap("metadata", req.Metadata, MaxMetadataEntries); err != nil {
		return nil, err
	}
	if err := validateStringMap("variables", req.Variables, MaxVariables); err != nil {
		return nil, err
	}

	baseDAG, inlineDAG, err := e.resolvePolicyDAGs(req)
	if err != nil {
		if errors.Is(err, ErrForbidden) {
			return nil, err
		}
		resp := &VerifyCheckResponse{
			Allowed:        false,
			DigestVerified: true,
			ErrorCode:      ErrCodePolicyDenied,
			Reason:         err.Error(),
			LatencyUs:      time.Since(start).Microseconds(),
			CheckedAt:      time.Now().UTC(),
		}
		resp.AuditDigest = computeVerifyAuditDigest(req.TenantID, req.TemplateID, manifestSHA, req.PolicyID, resp)
		return resp, nil
	}

	keyDigest := e.Keys.KeyStatusDigest(req.TenantID)
	cacheKey := buildVerifyCacheKey(req, manifestSHA, baseDAG, inlineDAG, keyDigest)
	if !req.BypassCache {
		if cached, ok := e.Cache.Get(cacheKey); ok {
			cached.LatencyUs = time.Since(start).Microseconds()
			return cached, nil
		}
	}

	sigVerified, keyMeta, sigErrCode, sigReason := e.verifySignature(req.TenantID, req.SignatureKeyID, req.SignatureBase64, manifestSHA)

	evalCtx := PolicyEvalContext{
		TenantID:          req.TenantID,
		PolicyTenantID:    baseDAG.TenantID,
		TemplateID:        req.TemplateID,
		SourcesCount:      req.SourcesCount,
		TotalBytes:        req.TotalBytes,
		Metadata:          req.Metadata,
		Variables:         req.Variables,
		SignatureVerified: sigVerified,
		SignatureKeyID:    req.SignatureKeyID,
	}

	decision, evalErr := EvaluatePolicyDAG(baseDAG, evalCtx)
	if inlineDAG != nil {
		inlineEvalCtx := evalCtx
		inlineEvalCtx.PolicyTenantID = inlineDAG.TenantID
		inlineDecision, inlineErr := EvaluatePolicyDAG(*inlineDAG, inlineEvalCtx)
		decision = mergePolicyDecisions(decision, inlineDecision)
		if evalErr == nil && inlineErr != nil {
			evalErr = inlineErr
		}
	}

	resp := &VerifyCheckResponse{
		Allowed:           decision != nil && decision.Allowed && evalErr == nil,
		SignatureVerified: sigVerified,
		DigestVerified:    true,
		CacheHit:          false,
		PolicyDecision:    decision,
		CheckedAt:         time.Now().UTC(),
	}

	if evalErr != nil {
		resp.Allowed = false
		resp.ErrorCode = ErrCodePolicyDenied
		resp.Reason = evalErr.Error()
	} else if !resp.Allowed {
		if sigErrCode != "" {
			resp.ErrorCode = sigErrCode
			resp.Reason = sigReason
		} else {
			resp.ErrorCode = ErrCodePolicyDenied
			if decision != nil {
				resp.Reason = decision.DenyReason
			}
		}
	}

	auditPolicyID := baseDAG.PolicyID
	if decision != nil && decision.PolicyID != "" {
		auditPolicyID = decision.PolicyID
	}
	resp.LatencyUs = time.Since(start).Microseconds()
	resp.AuditDigest = computeVerifyAuditDigest(req.TenantID, req.TemplateID, manifestSHA, auditPolicyID, resp)

	cacheTTL := e.Cache.ttl
	if keyMeta != nil && keyMeta.ExpiresAt != nil {
		remaining := time.Until(*keyMeta.ExpiresAt)
		if remaining <= 0 {
			cacheTTL = 0
		} else if remaining < cacheTTL {
			cacheTTL = remaining
		}
	}
	e.Cache.setWithTenantTTL(cacheKey, req.TenantID, resp, cacheTTL)
	return resp, nil
}

func (e *GovernanceEngine) resolvePolicyDAGs(req *VerifyCheckRequest) (PolicyDAG, *PolicyDAG, error) {
	var inlineDAG *PolicyDAG
	if req.InlinePolicy != nil {
		if req.InlinePolicy.TenantID != "" && req.InlinePolicy.TenantID != req.TenantID {
			return PolicyDAG{}, nil, fmt.Errorf("inline policy tenant_id %q does not match caller tenant %q: %w", req.InlinePolicy.TenantID, req.TenantID, ErrForbidden)
		}
		dag := clonePolicyDAG(*req.InlinePolicy)
		if dag.PolicyID == "" {
			dag.PolicyID = "inline-policy"
		}
		if dag.Version == "" {
			dag.Version = "inline"
		}
		if dag.TenantID == "" {
			dag.TenantID = req.TenantID
		}
		inlineDAG = &dag
	}

	policyID := req.PolicyID
	if policyID == "" {
		policyID = DefaultPolicyID
	}
	baseDAG, err := e.Policies.GetPolicy(req.TenantID, policyID)
	if err != nil {
		return PolicyDAG{}, nil, err
	}
	return baseDAG, inlineDAG, nil
}

func mergePolicyDecisions(base, inline *PolicyDecision) *PolicyDecision {
	if base == nil {
		return inline
	}
	if inline == nil {
		return base
	}
	merged := &PolicyDecision{
		PolicyID:        base.PolicyID + "+" + inline.PolicyID,
		Allowed:         base.Allowed && inline.Allowed,
		EvaluationOrder: make([]string, 0, len(base.EvaluationOrder)+len(inline.EvaluationOrder)),
		Results:         make([]PolicyNodeResult, 0, len(base.Results)+len(inline.Results)),
		EvaluatedAt:     base.EvaluatedAt,
		DurationUs:      base.DurationUs + inline.DurationUs,
	}
	merged.EvaluationOrder = append(merged.EvaluationOrder, base.EvaluationOrder...)
	merged.EvaluationOrder = append(merged.EvaluationOrder, inline.EvaluationOrder...)
	merged.Results = append(merged.Results, base.Results...)
	merged.Results = append(merged.Results, inline.Results...)
	if !base.Allowed && base.DenyReason != "" {
		merged.DenyReason = base.DenyReason
	} else if !inline.Allowed && inline.DenyReason != "" {
		merged.DenyReason = inline.DenyReason
	}
	return merged
}

func (e *GovernanceEngine) verifySignature(tenantID, keyID, sigBase64, manifestSHA string) (bool, *TrustedKey, string, string) {
	if keyID == "" && sigBase64 == "" {
		return false, nil, "", ""
	}
	if keyID == "" || sigBase64 == "" {
		return false, nil, ErrCodeSignatureInvalid, "both signature_key_id and signature_base64 are required"
	}
	meta, pubKey, err := e.Keys.LookupKey(tenantID, keyID)
	if err != nil {
		if errors.Is(err, ErrKeyRevoked) {
			return false, nil, ErrCodeSignatureInvalid, "signing key is revoked or expired"
		}
		return false, nil, ErrCodeSignatureInvalid, "signing key not found for tenant"
	}
	sigBytes, err := base64.StdEncoding.DecodeString(sigBase64)
	if err != nil || len(sigBytes) != ed25519.SignatureSize {
		return false, &meta, ErrCodeSignatureInvalid, "malformed Ed25519 signature"
	}
	if !ed25519.Verify(pubKey, []byte(manifestSHA), sigBytes) {
		return false, &meta, ErrCodeSignatureInvalid, "Ed25519 signature verification failed"
	}
	return true, &meta, "", ""
}

func buildVerifyCacheKey(req *VerifyCheckRequest, manifestSHA string, baseDAG PolicyDAG, inlineDAG *PolicyDAG, keyStatusDigest string) string {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%s|%s|%s|%s|%s|%s|%s|%s|%d|%d|",
		req.TenantID,
		req.TemplateID,
		manifestSHA,
		req.SignatureKeyID,
		req.SignatureBase64,
		baseDAG.PolicyID,
		baseDAG.Version,
		keyStatusDigest,
		req.SourcesCount,
		req.TotalBytes,
	)
	if dagJSON, err := json.Marshal(baseDAG); err == nil {
		_, _ = h.Write(dagJSON)
	}
	if inlineDAG != nil {
		_, _ = h.Write([]byte("|inline|"))
		if inlineJSON, err := json.Marshal(inlineDAG); err == nil {
			_, _ = h.Write(inlineJSON)
		}
	}
	if metaJSON, err := json.Marshal(req.Metadata); err == nil {
		_, _ = h.Write(metaJSON)
	}
	if varJSON, err := json.Marshal(req.Variables); err == nil {
		_, _ = h.Write(varJSON)
	}
	return req.TenantID + "|" + hex.EncodeToString(h.Sum(nil))
}

func computeVerifyAuditDigest(tenantID, templateID, manifestSHA, policyID string, resp *VerifyCheckResponse) string {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%s|%s|%s|%s|%t|%t|%s",
		tenantID,
		templateID,
		manifestSHA,
		policyID,
		resp.Allowed,
		resp.SignatureVerified,
		resp.ErrorCode,
	)
	return hex.EncodeToString(h.Sum(nil))
}

// ComputeStepChecksum computes the deterministic SHA-256 hex digest for a single
// state transition in a tamper-evident audit chain.
func ComputeStepChecksum(
	recordID, tenantID, payloadSHA256, prevChecksum string,
	seq int,
	from, to JobStatus,
	ts time.Time,
	detail string,
) string {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%s|%s|%s|%s|%d|%s|%s|%s|%s",
		recordID,
		tenantID,
		payloadSHA256,
		prevChecksum,
		seq,
		from,
		to,
		ts.UTC().Format(time.RFC3339Nano),
		detail,
	)
	return hex.EncodeToString(h.Sum(nil))
}

// Bind the governance decision to each checkpoint independently of its
// user-facing detail. Pre-verification records have no decision yet.
func decisionDigest(r *StateRecord) string {
	if !r.SignatureVerified && r.PolicyDecision == nil && r.SignatureKeyID == "" {
		return ""
	}
	data, err := json.Marshal([]any{r.SignatureVerified, r.SignatureKeyID, r.PolicyDecision})
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func bindDecision(checksum, decision string) string {
	if decision == "" {
		return checksum
	}
	sum := sha256.Sum256([]byte("gootrjberg/decision/v1|" + checksum + "|" + decision))
	return hex.EncodeToString(sum[:])
}

// Bind each new checkpoint to the idempotency identity and the actual result.
// Missing result digests remain readable on earlier recorded checkpoints.
func resultDigest(r *StateRecord) string {
	data, err := json.Marshal([]any{
		r.Entity, r.IdempotencyKey, r.ManifestSHA256, r.ArtifactSHA256,
		r.ArtifactSizeBytes, r.PageCount, r.BackendUsed, r.DegradedFallbackUsed,
	})
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func bindResult(checksum, digest string) string {
	if digest == "" {
		return checksum
	}
	sum := sha256.Sum256([]byte("gootrjberg/result/v1|" + checksum + "|" + digest))
	return hex.EncodeToString(sum[:])
}

// TransitionState validates a finite-state machine transition on rec, appends a
// chained [AuditCheckpoint], increments StepCount, and updates AuditChecksum.
func TransitionState(rec *StateRecord, to JobStatus, detail string, now time.Time) error {
	if rec == nil {
		return fmt.Errorf("state record is nil: %w", ErrValidation)
	}
	if !IsValidTransition(rec.Status, to) {
		return fmt.Errorf("invalid state transition from %q to %q: %w", rec.Status, to, ErrValidation)
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	if len(rec.Checkpoints) > 0 {
		lastTS := rec.Checkpoints[len(rec.Checkpoints)-1].Timestamp.UTC()
		if now.Before(lastTS) {
			return fmt.Errorf("transition timestamp %s precedes previous checkpoint %s: %w", now.Format(time.RFC3339Nano), lastTS.Format(time.RFC3339Nano), ErrValidation)
		}
	}

	from := rec.Status
	prevChecksum := rec.AuditChecksum
	seq := rec.StepCount + 1
	checksum := ComputeStepChecksum(rec.ID, rec.TenantID, rec.PayloadSHA256, prevChecksum, seq, from, to, now, detail)

	decision := decisionDigest(rec)
	result := resultDigest(rec)
	checksum = bindResult(bindDecision(checksum, decision), result)
	rec.Checkpoints = append(rec.Checkpoints, AuditCheckpoint{
		DecisionSHA256: decision,
		ResultSHA256:   result,
		Seq:            seq,
		From:           from,
		To:             to,
		Timestamp:      now,
		Detail:         detail,
		PrevChecksum:   prevChecksum,
		Checksum:       checksum,
	})
	rec.Status = to
	rec.StepCount = seq
	rec.AuditChecksum = checksum
	rec.UpdatedAt = now
	if IsTerminalStatus(to) {
		completed := now
		rec.CompletedAt = &completed
	}
	return nil
}

// VerifyAuditChain validates the complete tamper-evident SHA-256 audit chain of rec,
// checking sequence continuity, valid FSM transitions, monotonic timestamps, and
// constant-time hash recomputation from genesis through the terminal checksum.
func VerifyAuditChain(rec *StateRecord) error {
	if rec == nil {
		return fmt.Errorf("state record is nil: %w", ErrAuditTampered)
	}
	if rec.StepCount < 0 {
		return fmt.Errorf("negative step_count %d: %w", rec.StepCount, ErrAuditTampered)
	}
	if rec.StepCount > 0 && len(rec.Checkpoints) == 0 {
		return fmt.Errorf("step_count is %d but checkpoints slice is empty: %w", rec.StepCount, ErrAuditTampered)
	}
	if len(rec.Checkpoints) != rec.StepCount {
		return fmt.Errorf("checkpoints count %d does not match step_count %d: %w", len(rec.Checkpoints), rec.StepCount, ErrAuditTampered)
	}
	if rec.StepCount == 0 {
		if rec.AuditChecksum != "" {
			return fmt.Errorf("unexpected audit_checksum on zero-step record: %w", ErrAuditTampered)
		}
		return nil
	}
	if !isHexSHA256(rec.AuditChecksum) {
		return fmt.Errorf("record audit_checksum is not a valid hex SHA-256: %w", ErrAuditTampered)
	}

	prev := ""
	for i, cp := range rec.Checkpoints {
		if cp.Seq != i+1 {
			return fmt.Errorf("checkpoint[%d] seq %d expected %d: %w", i, cp.Seq, i+1, ErrAuditTampered)
		}
		if !IsValidTransition(cp.From, cp.To) {
			return fmt.Errorf("checkpoint[%d] invalid transition %q -> %q: %w", i, cp.From, cp.To, ErrAuditTampered)
		}
		if i == 0 {
			if cp.PrevChecksum != "" {
				return fmt.Errorf("genesis checkpoint prev_checksum must be empty: %w", ErrAuditTampered)
			}
		} else {
			prevCP := rec.Checkpoints[i-1]
			if cp.From != prevCP.To {
				return fmt.Errorf("checkpoint[%d] from %q does not match prior to %q: %w", i, cp.From, prevCP.To, ErrAuditTampered)
			}
			if cp.Timestamp.UTC().Before(prevCP.Timestamp.UTC()) {
				return fmt.Errorf("checkpoint[%d] timestamp regressed: %w", i, ErrAuditTampered)
			}
			if !hmac.Equal([]byte(cp.PrevChecksum), []byte(prev)) {
				return fmt.Errorf("checkpoint[%d] prev_checksum mismatch: %w", i, ErrAuditTampered)
			}
		}
		if !isHexSHA256(cp.Checksum) {
			return fmt.Errorf("checkpoint[%d] checksum is not a valid hex SHA-256: %w", i, ErrAuditTampered)
		}
		expected := ComputeStepChecksum(
			rec.ID,
			rec.TenantID,
			rec.PayloadSHA256,
			prev,
			cp.Seq,
			cp.From,
			cp.To,
			cp.Timestamp,
			cp.Detail,
		)
		expected = bindResult(bindDecision(expected, cp.DecisionSHA256), cp.ResultSHA256)
		if !hmac.Equal([]byte(cp.Checksum), []byte(expected)) {
			return fmt.Errorf("checkpoint[%d] checksum mismatch: %w", i, ErrAuditTampered)
		}
		prev = cp.Checksum
	}

	lastCP := rec.Checkpoints[len(rec.Checkpoints)-1]
	if lastCP.ResultSHA256 != "" && !hmac.Equal([]byte(lastCP.ResultSHA256), []byte(resultDigest(rec))) {
		return fmt.Errorf("merge outcome differs from last checkpoint: %w", ErrAuditTampered)
	}
	if !hmac.Equal([]byte(lastCP.DecisionSHA256), []byte(decisionDigest(rec))) {
		return fmt.Errorf("governance decision differs from last checkpoint: %w", ErrAuditTampered)
	}
	if rec.Status != lastCP.To {
		return fmt.Errorf("record status %q does not match terminal checkpoint status %q: %w", rec.Status, lastCP.To, ErrAuditTampered)
	}
	if !hmac.Equal([]byte(rec.AuditChecksum), []byte(prev)) {
		return fmt.Errorf("record audit_checksum does not match terminal checkpoint: %w", ErrAuditTampered)
	}
	return nil
}

// LithoFallbackMerger merges PDF documents deterministically offline using the
// vendored litho pure-Go PDF engine within the < 500ms fallback budget.
type LithoFallbackMerger struct{}

// NewLithoFallbackMerger creates a new [LithoFallbackMerger].
func NewLithoFallbackMerger() *LithoFallbackMerger {
	return &LithoFallbackMerger{}
}

// MergePDFs opens each input PDF, merges them in order using litho, applies
// best-effort Info dictionary metadata when provided, and returns the merged PDF
// bytes and exact page count.
func (m *LithoFallbackMerger) MergePDFs(
	ctx context.Context,
	pdfs [][]byte,
	_ map[string]string,
	metadata map[string]string,
) ([]byte, int, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, fmt.Errorf("fallback merge context cancelled: %w", err)
	}
	if len(pdfs) == 0 || len(pdfs) > MaxSources {
		return nil, 0, fmt.Errorf("invalid PDF source count %d: %w", len(pdfs), ErrValidation)
	}

	readers := make([]*litho.Reader, 0, len(pdfs))
	defer func() {
		for _, r := range readers {
			_ = r.Close()
		}
	}()

	for i, raw := range pdfs {
		if err := ValidatePDFBytes(raw); err != nil {
			return nil, 0, fmt.Errorf("validate PDF source[%d]: %w", i, err)
		}
		reader, err := litho.Open(ctx, bytes.NewReader(raw), int64(len(raw)))
		if err != nil {
			return nil, 0, fmt.Errorf("open PDF source[%d] with litho: %w", i, err)
		}
		readers = append(readers, reader)
	}

	var mergedBuf bytes.Buffer
	if err := litho.Merge(ctx, readers, &mergedBuf); err != nil {
		return nil, 0, fmt.Errorf("merge PDFs with litho: %w", err)
	}

	mergedBytes := mergedBuf.Bytes()
	mergedReader, err := litho.Open(ctx, bytes.NewReader(mergedBytes), int64(len(mergedBytes)))
	if err != nil {
		return nil, 0, fmt.Errorf("re-open merged PDF with litho: %w", err)
	}
	defer func() {
		_ = mergedReader.Close()
	}()

	pageCount, err := mergedReader.PageCount(ctx)
	if err != nil {
		return nil, 0, fmt.Errorf("count merged PDF pages: %w", err)
	}

	if len(metadata) > 0 {
		meta := buildLithoMetadata(metadata)
		if hasLithoMetadata(meta) {
			writer := litho.NewWriter(mergedReader)
			writer.SetMetadata(meta)
			var metaBuf bytes.Buffer
			if writeErr := writer.WriteTo(ctx, &metaBuf); writeErr == nil && metaBuf.Len() > 0 {
				mergedBytes = metaBuf.Bytes()
			}
			_ = writer.Close()
		}
	}

	return mergedBytes, pageCount, nil
}

func buildLithoMetadata(metadata map[string]string) litho.Metadata {
	var meta litho.Metadata
	for k, v := range metadata {
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "title":
			meta.Title = v
		case "author":
			meta.Author = v
		case "subject":
			meta.Subject = v
		case "keywords":
			meta.Keywords = v
		case "creator":
			meta.Creator = v
		case "producer":
			meta.Producer = v
		}
	}
	return meta
}

func hasLithoMetadata(m litho.Metadata) bool {
	return m.Title != "" ||
		m.Author != "" ||
		m.Subject != "" ||
		m.Keywords != "" ||
		m.Creator != "" ||
		m.Producer != ""
}

// BuildMinimalValidPDF constructs a self-contained PDF 1.4 document with a valid
// cross-reference table and %%EOF trailer suitable for testing and pure-text fallback.
func BuildMinimalValidPDF(title string, lines []string) []byte {
	var stream bytes.Buffer
	stream.WriteString("BT\n/F1 12 Tf\n72 720 Td\n14 TL\n")
	if title != "" {
		fmt.Fprintf(&stream, "(%s) Tj T*\n", escapePDFString(title))
	}
	for _, line := range lines {
		fmt.Fprintf(&stream, "(%s) Tj T*\n", escapePDFString(line))
	}
	stream.WriteString("ET\n")

	contentBytes := stream.Bytes()
	infoTitle := title
	if infoTitle == "" {
		infoTitle = "Template Merge Document"
	}

	objects := []string{
		"1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj\n",
		"2 0 obj\n<< /Type /Pages /Kids [3 0 R] /Count 1 >>\nendobj\n",
		"3 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 4 0 R >> >> /Contents 5 0 R >>\nendobj\n",
		"4 0 obj\n<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>\nendobj\n",
		fmt.Sprintf("5 0 obj\n<< /Length %d >>\nstream\n%sendstream\nendobj\n", len(contentBytes), contentBytes),
		fmt.Sprintf("6 0 obj\n<< /Title (%s) /Producer (gootrjberg-template-merge-engine) >>\nendobj\n", escapePDFString(infoTitle)),
	}

	var buf bytes.Buffer
	buf.WriteString("%PDF-1.4\n")
	offsets := make([]int, len(objects))
	for i, obj := range objects {
		offsets[i] = buf.Len()
		buf.WriteString(obj)
	}

	xrefOffset := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 %d\n", len(objects)+1)
	buf.WriteString("0000000000 65535 f \n")
	for _, off := range offsets {
		fmt.Fprintf(&buf, "%010d 00000 n \n", off)
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size %d /Root 1 0 R /Info 6 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objects)+1, xrefOffset)
	return buf.Bytes()
}

func escapePDFString(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\\' || c == '(' || c == ')':
			b.WriteByte('\\')
			b.WriteByte(c)
		case c >= 0x20 && c <= 0x7e:
			b.WriteByte(c)
		default:
			b.WriteByte(' ')
		}
	}
	return b.String()
}
