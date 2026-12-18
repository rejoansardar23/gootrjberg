package template

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/encoding"
	"google.golang.org/grpc/metadata"
)

const (
	headerArtifactSHA256 = "X-Artifact-SHA256"
	headerLastEventID    = "Last-Event-ID"
	maxErrorBodyBytes    = 64 << 10
	maxSSEScannerBytes   = 1 << 20
)

// APIError represents a structured HTTP error response returned by the Template Merge Engine API.
type APIError struct {
	StatusCode int
	Envelope   *ErrorEnvelope
	RetryAfter string
	Op         string
}

// Error formats the APIError with operation, HTTP status code, and structured error details.
func (e *APIError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Envelope != nil && (e.Envelope.Code != "" || e.Envelope.Message != "") {
		return fmt.Sprintf("%s: status %d (%s): %s", e.Op, e.StatusCode, e.Envelope.Code, e.Envelope.Message)
	}
	return fmt.Sprintf("%s: unexpected HTTP status %d", e.Op, e.StatusCode)
}

// Unwrap maps known structured error codes on the APIError to package sentinel errors.
func (e *APIError) Unwrap() error {
	if e == nil || e.Envelope == nil {
		return nil
	}
	switch e.Envelope.Code {
	case ErrCodeValidation:
		return ErrValidation
	case ErrCodeUnauthorized:
		return ErrUnauthorized
	case ErrCodeForbidden:
		return ErrForbidden
	case ErrCodeNotFound:
		return ErrNotFound
	case ErrCodeIdempotencyConflict:
		return ErrIdempotencyConflict
	case ErrCodePolicyDenied:
		return ErrPolicyDenied
	case ErrCodeSignatureInvalid:
		return ErrSignatureInvalid
	case ErrCodeTamperDetected:
		return ErrAuditTampered
	case ErrCodeProviderUnavailable:
		return ErrProviderUnavailable
	case ErrCodeBackpressure:
		return ErrBackpressure
	default:
		return nil
	}
}

// ClientOption configures optional settings on a [Client].
type ClientOption func(*Client)

// WithHTTPClient configures [Client] to use a custom [http.Client].
func WithHTTPClient(hc *http.Client) ClientOption {
	return func(c *Client) {
		if hc != nil {
			c.httpClient = hc
		}
	}
}

// WithTimeout configures the default request timeout on the [Client]'s HTTP client.
func WithTimeout(timeout time.Duration) ClientOption {
	return func(c *Client) {
		if timeout > 0 {
			cloned := *c.httpClient
			cloned.Timeout = timeout
			c.httpClient = &cloned
		}
	}
}

// Client is the HTTP Admin REST and SSE SDK client for the R01-F05 Template Merge Engine.
type Client struct {
	baseURL     string
	bearerToken string
	tenantID    string
	httpClient  *http.Client
}

// NewClient creates a new HTTP REST and SSE [Client] targeting baseURL with bearer
// authentication and tenant scoping headers.
func NewClient(baseURL, bearerToken, tenantID string, opts ...ClientOption) (*Client, error) {
	trimmed := strings.TrimSpace(baseURL)
	if trimmed == "" {
		return nil, fmt.Errorf("baseURL is required: %w", ErrValidation)
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return nil, fmt.Errorf("invalid baseURL %q: %w", baseURL, ErrValidation)
	}
	if tenantID != "" {
		if err := ValidateTenantID(tenantID); err != nil {
			return nil, err
		}
	}

	c := &Client{
		baseURL:     strings.TrimRight(trimmed, "/"),
		bearerToken: bearerToken,
		tenantID:    tenantID,
		httpClient:  &http.Client{Timeout: DefaultMediaTimeout},
	}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	return c, nil
}

// SubmitMerge submits a [MergeManifest] to the Template Merge Engine REST endpoint.
func (c *Client) SubmitMerge(ctx context.Context, req *MergeManifest, idempotencyKey string) (*CreateMergeResponse, error) {
	if req == nil {
		return nil, fmt.Errorf("merge manifest is nil: %w", ErrValidation)
	}
	var headers map[string]string
	if idempotencyKey != "" {
		headers = map[string]string{HeaderIdempotencyKey: idempotencyKey}
	}
	var resp CreateMergeResponse
	if err := c.doJSON(ctx, "SubmitMerge", http.MethodPost, BaseRoute, headers, req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// SubmitSignedMerge normalizes a copy of req to match server-side canonicalization,
// signs it using keyID and priv via [SignManifestEd25519], and submits the signed manifest.
func (c *Client) SubmitSignedMerge(
	ctx context.Context,
	req *MergeManifest,
	keyID string,
	priv ed25519.PrivateKey,
	idempotencyKey string,
) (*CreateMergeResponse, error) {
	if req == nil {
		return nil, fmt.Errorf("merge manifest is nil: %w", ErrValidation)
	}
	if err := ValidateSafeIdentifier(keyID); err != nil {
		return nil, fmt.Errorf("invalid keyID: %w", err)
	}

	signed := *req
	signed.SchemaVersion = strings.TrimSpace(signed.SchemaVersion)
	if signed.SchemaVersion == "" {
		signed.SchemaVersion = SchemaVersionV2
	}
	signed.TemplateID = strings.TrimSpace(signed.TemplateID)
	signed.TenantID = strings.TrimSpace(signed.TenantID)
	if signed.TenantID == "" && c.tenantID != "" {
		signed.TenantID = c.tenantID
	}
	if len(req.Sources) > 0 {
		signed.Sources = slices.Clone(req.Sources)
		for i := range signed.Sources {
			if signed.Sources[i].Name == "" {
				signed.Sources[i].Name = fmt.Sprintf("source-%d.pdf", i+1)
			}
			if signed.Sources[i].ExpectedSHA256 != "" {
				signed.Sources[i].ExpectedSHA256 = strings.ToLower(strings.TrimSpace(signed.Sources[i].ExpectedSHA256))
			}
		}
	}
	signed.SignatureKeyID = keyID
	signed.SignatureBase64 = ""

	_, sigBase64, err := SignManifestEd25519(priv, &signed)
	if err != nil {
		return nil, err
	}
	signed.SignatureBase64 = sigBase64
	return c.SubmitMerge(ctx, &signed, idempotencyKey)
}

// GetJob retrieves the persisted [StateRecord] for jobID.
func (c *Client) GetJob(ctx context.Context, jobID string) (*StateRecord, error) {
	if err := ValidateSafeIdentifier(jobID); err != nil {
		return nil, fmt.Errorf("invalid jobID: %w", err)
	}
	var rec StateRecord
	path := BaseRoute + "/" + url.PathEscape(jobID)
	if err := c.doJSON(ctx, "GetJob", http.MethodGet, path, nil, nil, &rec); err != nil {
		return nil, err
	}
	return &rec, nil
}

// DownloadArtifact downloads the merged PDF artifact for jobID with bounded body reading
// and verifies that the received bytes match the X-Artifact-SHA256 response header.
func (c *Client) DownloadArtifact(ctx context.Context, jobID string) ([]byte, string, error) {
	if err := ValidateSafeIdentifier(jobID); err != nil {
		return nil, "", fmt.Errorf("invalid jobID: %w", err)
	}
	path := BaseRoute + "/" + url.PathEscape(jobID) + "/artifact"
	httpReq, err := c.newRequest(ctx, http.MethodGet, path, nil, map[string]string{
		"Accept": "application/pdf",
	})
	if err != nil {
		return nil, "", fmt.Errorf("DownloadArtifact: %w", err)
	}

	resp, err := c.httpClient.Do(httpReq) // #nosec G704 -- baseURL is validated in NewClient and jobID is validated by ValidateSafeIdentifier.
	if err != nil {
		return nil, "", fmt.Errorf("DownloadArtifact: %w", err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, "", decodeAPIError("DownloadArtifact", resp)
	}

	pdfBytes, err := io.ReadAll(io.LimitReader(resp.Body, MaxPayloadBytes+1))
	if err != nil {
		return nil, "", fmt.Errorf("DownloadArtifact: read response body: %w", err)
	}
	if len(pdfBytes) > MaxPayloadBytes {
		return nil, "", fmt.Errorf("DownloadArtifact: artifact size exceeds limit %d: %w", MaxPayloadBytes, ErrValidation)
	}

	headerSHA := strings.ToLower(strings.TrimSpace(resp.Header.Get(headerArtifactSHA256)))
	if headerSHA == "" {
		return nil, "", fmt.Errorf("DownloadArtifact: missing %s header: %w", headerArtifactSHA256, ErrDigestMismatch)
	}

	sum := sha256.Sum256(pdfBytes)
	computedSHA := hex.EncodeToString(sum[:])
	if !hmac.Equal([]byte(computedSHA), []byte(headerSHA)) {
		return nil, "", fmt.Errorf(
			"DownloadArtifact: artifact SHA-256 mismatch (header=%s computed=%s): %w",
			headerSHA,
			computedSHA,
			ErrDigestMismatch,
		)
	}
	return pdfBytes, computedSHA, nil
}

// StreamEvents subscribes to the CloudEvents 1.0 SSE stream for jobID. It clones the
// underlying HTTP client with Timeout set to 0 so stream lifetime is controlled purely by ctx.
func (c *Client) StreamEvents(ctx context.Context, jobID, lastEventID string, onEvent func(CloudEvent) error) error {
	if err := ValidateSafeIdentifier(jobID); err != nil {
		return fmt.Errorf("invalid jobID: %w", err)
	}
	if onEvent == nil {
		return fmt.Errorf("onEvent callback is required: %w", ErrValidation)
	}

	headers := map[string]string{
		"Accept":        "text/event-stream",
		"Cache-Control": "no-cache",
	}
	if lastEventID != "" {
		headers[headerLastEventID] = lastEventID
	}

	path := BaseRoute + "/" + url.PathEscape(jobID) + "/events"
	httpReq, err := c.newRequest(ctx, http.MethodGet, path, nil, headers)
	if err != nil {
		return fmt.Errorf("StreamEvents: %w", err)
	}

	sseClient := *c.httpClient
	sseClient.Timeout = 0

	resp, err := sseClient.Do(httpReq) // #nosec G704 -- baseURL is validated in NewClient and jobID is validated by ValidateSafeIdentifier.
	if err != nil {
		return fmt.Errorf("StreamEvents: %w", err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return decodeAPIError("StreamEvents", resp)
	}

	return readSSEStream(ctx, resp.Body, onEvent)
}

// VerifyREST invokes the REST cryptographic signature and policy DAG verification endpoint.
// When the server returns HTTP 403 with a structured [VerifyCheckResponse] carrying a non-empty
// ErrorCode, both the decoded response and a matching [*APIError] are returned.
func (c *Client) VerifyREST(ctx context.Context, req *VerifyCheckRequest) (*VerifyCheckResponse, error) {
	if req == nil {
		return nil, fmt.Errorf("verify check request is nil: %w", ErrValidation)
	}

	encoded, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("VerifyREST: marshal request: %w", err)
	}

	httpReq, err := c.newRequest(ctx, http.MethodPost, BaseRoute+"/verify", bytes.NewReader(encoded), map[string]string{
		"Accept":       "application/json",
		"Content-Type": "application/json",
	})
	if err != nil {
		return nil, fmt.Errorf("VerifyREST: %w", err)
	}

	resp, err := c.httpClient.Do(httpReq) // #nosec G704 -- baseURL is validated in NewClient.
	if err != nil {
		return nil, fmt.Errorf("VerifyREST: %w", err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	if resp.StatusCode == http.StatusForbidden {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
		retryAfter := strings.TrimSpace(resp.Header.Get("Retry-After"))
		var verifyResp VerifyCheckResponse
		if len(raw) > 0 && json.Unmarshal(raw, &verifyResp) == nil && verifyResp.ErrorCode != "" {
			return &verifyResp, &APIError{
				StatusCode: http.StatusForbidden,
				RetryAfter: retryAfter,
				Op:         "verify",
				Envelope: &ErrorEnvelope{
					Code:    verifyResp.ErrorCode,
					Message: verifyResp.Reason,
				},
			}
		}
		return nil, decodeAPIErrorBytes("VerifyREST", resp.StatusCode, retryAfter, raw)
	}

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, decodeAPIError("VerifyREST", resp)
	}

	var verifyResp VerifyCheckResponse
	if err := json.NewDecoder(resp.Body).Decode(&verifyResp); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("VerifyREST: decode response: %w", err)
	}
	return &verifyResp, nil
}

// RegisterPolicy registers or updates a governance [PolicyDAG] for the caller's tenant.
func (c *Client) RegisterPolicy(ctx context.Context, dag *PolicyDAG) (*PolicyDAG, error) {
	if dag == nil {
		return nil, fmt.Errorf("policy DAG is nil: %w", ErrValidation)
	}
	var resp PolicyDAG
	if err := c.doJSON(ctx, "RegisterPolicy", http.MethodPost, BaseRoute+"/policies/register", nil, dag, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// ListPolicies returns all governance [PolicyDAG] definitions visible to the caller's tenant.
func (c *Client) ListPolicies(ctx context.Context) ([]PolicyDAG, error) {
	var raw json.RawMessage
	if err := c.doJSON(ctx, "ListPolicies", http.MethodGet, BaseRoute+"/policies", nil, nil, &raw); err != nil {
		return nil, err
	}
	return decodeList[PolicyDAG]("ListPolicies", "policies", raw)
}

// RegisterKey registers a tenant-scoped Ed25519 [TrustedKey].
func (c *Client) RegisterKey(ctx context.Context, key *TrustedKey) (*TrustedKey, error) {
	if key == nil {
		return nil, fmt.Errorf("trusted key is nil: %w", ErrValidation)
	}
	var resp TrustedKey
	if err := c.doJSON(ctx, "RegisterKey", http.MethodPost, BaseRoute+"/keys/register", nil, key, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// RevokeKey revokes the tenant-scoped Ed25519 key identified by keyID.
func (c *Client) RevokeKey(ctx context.Context, keyID string) error {
	if err := ValidateSafeIdentifier(keyID); err != nil {
		return fmt.Errorf("invalid keyID: %w", err)
	}
	path := BaseRoute + "/keys/" + url.PathEscape(keyID) + "/revoke"
	return c.doJSON(ctx, "RevokeKey", http.MethodPost, path, nil, nil, nil)
}

// ListKeys returns all Ed25519 [TrustedKey] records registered for the caller's tenant.
func (c *Client) ListKeys(ctx context.Context) ([]TrustedKey, error) {
	var raw json.RawMessage
	if err := c.doJSON(ctx, "ListKeys", http.MethodGet, BaseRoute+"/keys", nil, nil, &raw); err != nil {
		return nil, err
	}
	return decodeList[TrustedKey]("ListKeys", "keys", raw)
}

func (c *Client) doJSON(
	ctx context.Context,
	op, method, path string,
	extraHeaders map[string]string,
	body, dst any,
) error {
	var bodyReader io.Reader
	headers := make(map[string]string, len(extraHeaders)+2)
	headers["Accept"] = "application/json"
	for k, v := range extraHeaders {
		headers[k] = v
	}

	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("%s: marshal request: %w", op, err)
		}
		bodyReader = bytes.NewReader(encoded)
		headers["Content-Type"] = "application/json"
	}

	httpReq, err := c.newRequest(ctx, method, path, bodyReader, headers)
	if err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}

	resp, err := c.httpClient.Do(httpReq) // #nosec G704 -- baseURL is validated in NewClient and path segments are escaped.
	if err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return decodeAPIError(op, resp)
	}

	if dst == nil || resp.StatusCode == http.StatusNoContent {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}

	if err := json.NewDecoder(resp.Body).Decode(dst); err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("%s: decode response: %w", op, err)
	}
	return nil
}

func (c *Client) newRequest(
	ctx context.Context,
	method, path string,
	body io.Reader,
	extraHeaders map[string]string,
) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, body)
	if err != nil {
		return nil, err
	}
	if c.bearerToken != "" {
		req.Header.Set("Authorization", "Bearer "+c.bearerToken)
	}
	if c.tenantID != "" {
		req.Header.Set(HeaderTenantID, c.tenantID)
	}
	for k, v := range extraHeaders {
		req.Header.Set(k, v)
	}
	return req, nil
}

func decodeAPIError(op string, resp *http.Response) error {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
	return decodeAPIErrorBytes(op, resp.StatusCode, strings.TrimSpace(resp.Header.Get("Retry-After")), raw)
}

func decodeAPIErrorBytes(op string, statusCode int, retryAfter string, raw []byte) error {
	apiErr := &APIError{
		StatusCode: statusCode,
		RetryAfter: retryAfter,
		Op:         op,
	}
	var env ErrorEnvelope
	if len(raw) > 0 && json.Unmarshal(raw, &env) == nil && (env.Code != "" || env.Message != "") {
		apiErr.Envelope = &env
	} else if msg := strings.TrimSpace(string(raw)); msg != "" {
		apiErr.Envelope = &ErrorEnvelope{Message: msg}
	}
	return apiErr
}

func readSSEStream(ctx context.Context, r io.Reader, onEvent func(CloudEvent) error) error {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64<<10), maxSSEScannerBytes)

	var dataLines []string
	dispatch := func() error {
		if len(dataLines) == 0 {
			return nil
		}
		payload := strings.Join(dataLines, "\n")
		dataLines = dataLines[:0]

		var evt CloudEvent
		if err := json.Unmarshal([]byte(payload), &evt); err != nil {
			return fmt.Errorf("StreamEvents: decode CloudEvent: %w", err)
		}
		return onEvent(evt)
	}

	for scanner.Scan() {
		line := strings.TrimSuffix(scanner.Text(), "\r")
		if line == "" {
			if err := dispatch(); err != nil {
				return err
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if after, ok := strings.CutPrefix(line, "data:"); ok {
			dataLines = append(dataLines, strings.TrimPrefix(after, " "))
		}
	}

	if err := scanner.Err(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("StreamEvents: read stream: %w", err)
	}
	return dispatch()
}

func decodeList[T any](op, field string, raw json.RawMessage) ([]T, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	if trimmed[0] == '[' {
		var list []T
		if err := json.Unmarshal(trimmed, &list); err != nil {
			return nil, fmt.Errorf("%s: decode array: %w", op, err)
		}
		return list, nil
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return nil, fmt.Errorf("%s: decode wrapper: %w", op, err)
	}
	for _, key := range []string{field, "items"} {
		if entry, ok := obj[key]; ok {
			var list []T
			if err := json.Unmarshal(entry, &list); err != nil {
				return nil, fmt.Errorf("%s: decode %s: %w", op, key, err)
			}
			return list, nil
		}
	}
	return nil, nil
}

// GRPCCheckClient is the low-latency gRPC client for [GRPCServiceName] verification
// and health probes using the JSON wire codec ([GRPCCodecName]).
type GRPCCheckClient struct {
	conn        *grpc.ClientConn
	bearerToken string
	tenantID    string
}

// NewGRPCCheckClient dials target using [grpc.NewClient] with the JSON content subtype
// codec ([GRPCCodecName]) and attaches bearer and tenant metadata on each call.
func NewGRPCCheckClient(target, bearerToken, tenantID string, dialOpts ...grpc.DialOption) (*GRPCCheckClient, error) {
	trimmedTarget := strings.TrimSpace(target)
	if trimmedTarget == "" {
		return nil, fmt.Errorf("gRPC target is required: %w", ErrValidation)
	}
	if tenantID != "" {
		if err := ValidateTenantID(tenantID); err != nil {
			return nil, err
		}
	}

	ensureClientGRPCJSONCodec()

	opts := make([]grpc.DialOption, 0, len(dialOpts)+2)
	opts = append(opts, grpc.WithDefaultCallOptions(grpc.CallContentSubtype(GRPCCodecName)))
	if len(dialOpts) == 0 {
		opts = append(opts, grpc.WithTransportCredentials(insecure.NewCredentials()))
	} else {
		opts = append(opts, dialOpts...)
	}

	conn, err := grpc.NewClient(trimmedTarget, opts...)
	if err != nil {
		return nil, fmt.Errorf("dial gRPC target %q: %w", trimmedTarget, err)
	}
	return &GRPCCheckClient{
		conn:        conn,
		bearerToken: bearerToken,
		tenantID:    tenantID,
	}, nil
}

// CheckPolicyAndSignature invokes the gRPC CheckPolicyAndSignature RPC with outgoing
// authorization and x-tenant-id metadata.
func (c *GRPCCheckClient) CheckPolicyAndSignature(ctx context.Context, req *VerifyCheckRequest) (*VerifyCheckResponse, error) {
	if req == nil {
		return nil, fmt.Errorf("verify check request is nil: %w", ErrValidation)
	}
	var resp VerifyCheckResponse
	if err := c.conn.Invoke(c.outgoingContext(ctx), "/"+GRPCServiceName+"/CheckPolicyAndSignature", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// CheckHealth invokes the gRPC CheckHealth RPC on [GRPCServiceName].
func (c *GRPCCheckClient) CheckHealth(ctx context.Context, req *HealthCheckRequest) (*HealthCheckResponse, error) {
	if req == nil {
		req = &HealthCheckRequest{Service: GRPCServiceName}
	}
	var resp HealthCheckResponse
	if err := c.conn.Invoke(c.outgoingContext(ctx), "/"+GRPCServiceName+"/CheckHealth", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// Close closes the underlying gRPC client connection.
func (c *GRPCCheckClient) Close() error {
	if c == nil || c.conn == nil {
		return nil
	}
	return c.conn.Close()
}

func (c *GRPCCheckClient) outgoingContext(ctx context.Context) context.Context {
	pairs := make([]string, 0, 4)
	if c.bearerToken != "" {
		pairs = append(pairs, "authorization", "Bearer "+c.bearerToken)
	}
	if c.tenantID != "" {
		pairs = append(pairs, "x-tenant-id", c.tenantID)
	}
	if len(pairs) == 0 {
		return ctx
	}
	return metadata.AppendToOutgoingContext(ctx, pairs...)
}

type clientGRPCJSONCodec struct{}

func (clientGRPCJSONCodec) Name() string {
	return GRPCCodecName
}

func (clientGRPCJSONCodec) Marshal(v any) ([]byte, error) {
	return json.Marshal(v)
}

func (clientGRPCJSONCodec) Unmarshal(data []byte, v any) error {
	return json.Unmarshal(data, v)
}

func ensureClientGRPCJSONCodec() {
	if encoding.GetCodec(GRPCCodecName) == nil {
		encoding.RegisterCodec(clientGRPCJSONCodec{})
	}
}
