package pdfua

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// ClientOption configures a [Client] instance created by [NewClient].
type ClientOption func(*Client)

// ClientError represents an HTTP or protocol error returned by the PDF/UA
// Accessibility v2 API.
type ClientError struct {
	StatusCode int
	Envelope   ErrorEnvelope
	RetryAfter string
	Err        error
}

// Client is a production Go SDK client for the PDF/UA Accessibility v2 HTTP,
// Server-Sent Events, and artifact download endpoints.
type Client struct {
	baseURL     string
	tenantID    string
	bearerToken string
	role        string
	httpClient  *http.Client
}

const (
	defaultClientTimeout     = 30 * time.Second
	defaultCallbackTolerance = 5 * time.Minute
	maxJSONResponseBytes     = MaxPayloadBytes
	maxArtifactBytes         = MaxPDFBytes
	maxSSELineBytes          = 1 << 20
	pdfUABasePath            = "/api/v2/gootrjberg/pdf-ua-accessibility"
	headerTenantID           = "X-Tenant-ID"
	headerTenantRole         = "X-Tenant-Role"
	headerIdempotencyKey     = "Idempotency-Key"
	headerAuthorization      = "Authorization"
	headerLastEventID        = "Last-Event-ID"
	headerRetryAfter         = "Retry-After"
)

var (
	errClientResponseTooBig = errors.New("pdfua: response exceeds maximum size")
	errCallbackInvalid      = errors.New("pdfua: callback verification failed")
)

// Error returns a human-readable summary of the API error.
func (e *ClientError) Error() string {
	if e == nil {
		return ""
	}
	if e.Envelope.Code != "" && e.Envelope.Message != "" {
		return fmt.Sprintf("pdf-ua accessibility API status %d (%s): %s", e.StatusCode, e.Envelope.Code, e.Envelope.Message)
	}
	if e.Envelope.Message != "" {
		return fmt.Sprintf("pdf-ua accessibility API status %d: %s", e.StatusCode, e.Envelope.Message)
	}
	if e.Err != nil {
		return fmt.Sprintf("pdf-ua accessibility API status %d: %v", e.StatusCode, e.Err)
	}
	return fmt.Sprintf("pdf-ua accessibility API status %d", e.StatusCode)
}

// Unwrap returns the underlying sentinel error for use with [errors.Is].
func (e *ClientError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// NewClient creates a [Client] targeting baseURL for tenantID.
func NewClient(baseURL, tenantID string, opts ...ClientOption) *Client {
	c := &Client{
		baseURL:  strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		tenantID: strings.TrimSpace(tenantID),
		httpClient: &http.Client{
			Timeout: defaultClientTimeout,
		},
	}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	if c.httpClient == nil {
		c.httpClient = &http.Client{Timeout: defaultClientTimeout}
	}
	return c
}

// WithHTTPClient configures a custom [http.Client] for HTTP and SSE requests.
func WithHTTPClient(hc *http.Client) ClientOption {
	return func(c *Client) {
		if hc != nil {
			c.httpClient = hc
		}
	}
}

// WithBearerToken configures the bearer token sent in the Authorization header.
func WithBearerToken(token string) ClientOption {
	return func(c *Client) {
		c.bearerToken = strings.TrimSpace(token)
	}
}

// WithRole configures the RBAC role sent in the X-Tenant-Role header.
func WithRole(role string) ClientOption {
	return func(c *Client) {
		c.role = strings.TrimSpace(role)
	}
}

// Submit creates or replays a PDF/UA accessibility analysis job using
// idempotencyKey. Both HTTP 200 OK and HTTP 202 Accepted responses are decoded
// into a [StateRecord].
func (c *Client) Submit(ctx context.Context, idempotencyKey string, req *AnalysisRequest) (*StateRecord, error) {
	if c == nil {
		return nil, fmt.Errorf("submit pdf-ua analysis: client is nil: %w", ErrInvalidSchema)
	}
	if strings.TrimSpace(idempotencyKey) == "" {
		return nil, fmt.Errorf("submit pdf-ua analysis: idempotency key is empty: %w", ErrInvalidSchema)
	}
	if req == nil {
		return nil, fmt.Errorf("submit pdf-ua analysis: request is nil: %w", ErrInvalidSchema)
	}

	payload, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("submit pdf-ua analysis: marshal request: %w", err)
	}
	if len(payload) > MaxPayloadBytes {
		return nil, fmt.Errorf("submit pdf-ua analysis: payload size %d exceeds %d bytes: %w", len(payload), MaxPayloadBytes, ErrInvalidSchema)
	}

	endpoint := c.baseURL + pdfUABasePath
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("submit pdf-ua analysis: build request: %w", err)
	}
	c.applyCommonHeaders(httpReq.Header)
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")
	httpReq.Header.Set(headerIdempotencyKey, strings.TrimSpace(idempotencyKey))

	resp, err := c.httpClient.Do(httpReq) // #nosec G704 -- baseURL is configured by the SDK caller.
	if err != nil {
		return nil, fmt.Errorf("submit pdf-ua analysis: execute request: %w", err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	body, err := readBoundedBody(resp.Body, maxJSONResponseBytes)
	if err != nil {
		return nil, fmt.Errorf("submit pdf-ua analysis: read response: %w", err)
	}

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusAccepted {
		return nil, decodeClientError(resp.StatusCode, resp.Header.Get(headerRetryAfter), body)
	}

	var record StateRecord
	if err := json.Unmarshal(body, &record); err != nil {
		return nil, fmt.Errorf("submit pdf-ua analysis: decode state record: %w", err)
	}
	return &record, nil
}

// GetJob retrieves the current [StateRecord] for jobID.
func (c *Client) GetJob(ctx context.Context, jobID string) (*StateRecord, error) {
	if c == nil {
		return nil, fmt.Errorf("get pdf-ua job: client is nil: %w", ErrInvalidSchema)
	}
	trimmedID := strings.TrimSpace(jobID)
	if trimmedID == "" {
		return nil, fmt.Errorf("get pdf-ua job: job ID is empty: %w", ErrInvalidSchema)
	}

	var record StateRecord
	path := fmt.Sprintf("%s/%s", pdfUABasePath, url.PathEscape(trimmedID))
	if err := c.getJSON(ctx, "get pdf-ua job", path, &record); err != nil {
		return nil, err
	}
	return &record, nil
}

// GetReport retrieves the source-span grounded [AccessibilityReport] for jobID.
func (c *Client) GetReport(ctx context.Context, jobID string) (*AccessibilityReport, error) {
	if c == nil {
		return nil, fmt.Errorf("get pdf-ua report: client is nil: %w", ErrInvalidSchema)
	}
	trimmedID := strings.TrimSpace(jobID)
	if trimmedID == "" {
		return nil, fmt.Errorf("get pdf-ua report: job ID is empty: %w", ErrInvalidSchema)
	}

	var report AccessibilityReport
	path := fmt.Sprintf("%s/%s/report", pdfUABasePath, url.PathEscape(trimmedID))
	if err := c.getJSON(ctx, "get pdf-ua report", path, &report); err != nil {
		return nil, err
	}
	return &report, nil
}

// DownloadArtifact fetches the remediated PDF artifact bytes for jobID.
func (c *Client) DownloadArtifact(ctx context.Context, jobID string) ([]byte, error) {
	if c == nil {
		return nil, fmt.Errorf("download pdf-ua artifact: client is nil: %w", ErrInvalidSchema)
	}
	trimmedID := strings.TrimSpace(jobID)
	if trimmedID == "" {
		return nil, fmt.Errorf("download pdf-ua artifact: job ID is empty: %w", ErrInvalidSchema)
	}

	endpoint := fmt.Sprintf("%s%s/%s/artifact", c.baseURL, pdfUABasePath, url.PathEscape(trimmedID))
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("download pdf-ua artifact: build request: %w", err)
	}
	c.applyCommonHeaders(httpReq.Header)
	httpReq.Header.Set("Accept", "application/pdf")

	resp, err := c.httpClient.Do(httpReq) // #nosec G704 -- baseURL is configured by the SDK caller.
	if err != nil {
		return nil, fmt.Errorf("download pdf-ua artifact: execute request: %w", err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	if resp.StatusCode != http.StatusOK {
		errBody, readErr := readBoundedBody(resp.Body, maxJSONResponseBytes)
		if readErr != nil {
			return nil, fmt.Errorf("download pdf-ua artifact: read error response: %w", readErr)
		}
		return nil, decodeClientError(resp.StatusCode, resp.Header.Get(headerRetryAfter), errBody)
	}

	artifactBytes, err := readBoundedBody(resp.Body, maxArtifactBytes)
	if err != nil {
		return nil, fmt.Errorf("download pdf-ua artifact: read artifact body: %w", err)
	}
	return artifactBytes, nil
}

// StreamEvents subscribes to the job SSE endpoint starting after lastEventID
// and invokes onEvent for each decoded [CloudEvent]. Stream lifetime is governed
// solely by ctx.
func (c *Client) StreamEvents(ctx context.Context, jobID string, lastEventID string, onEvent func(CloudEvent) error) error {
	if c == nil {
		return fmt.Errorf("stream pdf-ua events: client is nil: %w", ErrInvalidSchema)
	}
	trimmedID := strings.TrimSpace(jobID)
	if trimmedID == "" {
		return fmt.Errorf("stream pdf-ua events: job ID is empty: %w", ErrInvalidSchema)
	}

	endpoint := fmt.Sprintf("%s%s/%s/events", c.baseURL, pdfUABasePath, url.PathEscape(trimmedID))
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return fmt.Errorf("stream pdf-ua events: build request: %w", err)
	}
	c.applyCommonHeaders(httpReq.Header)
	httpReq.Header.Set("Accept", "text/event-stream")
	httpReq.Header.Set("Cache-Control", "no-cache")
	if id := strings.TrimSpace(lastEventID); id != "" {
		httpReq.Header.Set(headerLastEventID, id)
	}

	var streamClient http.Client
	if c.httpClient != nil {
		streamClient = *c.httpClient
	}
	streamClient.Timeout = 0

	resp, err := streamClient.Do(httpReq) // #nosec G704 -- baseURL is configured by the SDK caller.
	if err != nil {
		return fmt.Errorf("stream pdf-ua events: execute request: %w", err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	if resp.StatusCode != http.StatusOK {
		errBody, readErr := readBoundedBody(resp.Body, maxJSONResponseBytes)
		if readErr != nil {
			return fmt.Errorf("stream pdf-ua events: read error response: %w", readErr)
		}
		return decodeClientError(resp.StatusCode, resp.Header.Get(headerRetryAfter), errBody)
	}

	return parseSSEStream(resp.Body, lastEventID, onEvent)
}

// ParseAndVerifyCallback verifies the callback HMAC signature and enforces a
// 5-minute timestamp replay window before unmarshaling the payload into a
// [CloudEvent].
func ParseAndVerifyCallback(secret string, headers http.Header, body []byte) (*CloudEvent, error) {
	return ParseAndVerifyCallbackWithTolerance(body, headers, secret, defaultCallbackTolerance)
}

// ParseAndVerifyCallbackWithTolerance verifies the callback HMAC signature,
// enforces that the callback timestamp is within tolerance of the current time,
// and unmarshals the payload into a [CloudEvent].
func ParseAndVerifyCallbackWithTolerance(body []byte, headers http.Header, secret string, tolerance time.Duration) (*CloudEvent, error) {
	if strings.TrimSpace(secret) == "" {
		return nil, fmt.Errorf("verify pdf-ua callback: secret is empty: %w", errCallbackInvalid)
	}
	if headers == nil {
		return nil, fmt.Errorf("verify pdf-ua callback: headers are nil: %w", errCallbackInvalid)
	}

	signature := strings.TrimSpace(headers.Get(CallbackSignatureHeader))
	timestampRaw := strings.TrimSpace(headers.Get(CallbackTimestampHeader))
	if signature == "" {
		return nil, fmt.Errorf("verify pdf-ua callback: missing %s header: %w", CallbackSignatureHeader, errCallbackInvalid)
	}
	if timestampRaw == "" {
		return nil, fmt.Errorf("verify pdf-ua callback: missing %s header: %w", CallbackTimestampHeader, errCallbackInvalid)
	}

	timestamp, err := strconv.ParseInt(timestampRaw, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("verify pdf-ua callback: invalid %s header: %w", CallbackTimestampHeader, errCallbackInvalid)
	}

	if tolerance <= 0 {
		tolerance = defaultCallbackTolerance
	}
	skew := time.Since(time.Unix(timestamp, 0))
	if skew < 0 {
		skew = -skew
	}
	if skew > tolerance {
		return nil, fmt.Errorf("verify pdf-ua callback: timestamp skew %s exceeds tolerance %s: %w", skew.Round(time.Second), tolerance, errCallbackInvalid)
	}

	if !VerifyCallbackSignature(secret, timestamp, body, signature) {
		return nil, fmt.Errorf("verify pdf-ua callback: signature mismatch: %w", errCallbackInvalid)
	}

	var event CloudEvent
	if err := json.Unmarshal(body, &event); err != nil {
		return nil, fmt.Errorf("verify pdf-ua callback: decode cloud event: %w", err)
	}
	return &event, nil
}

func (c *Client) getJSON(ctx context.Context, op, path string, dst any) error {
	endpoint := c.baseURL + path
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return fmt.Errorf("%s: build request: %w", op, err)
	}
	c.applyCommonHeaders(httpReq.Header)
	httpReq.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(httpReq) // #nosec G704 -- baseURL is configured by the SDK caller.
	if err != nil {
		return fmt.Errorf("%s: execute request: %w", op, err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	body, err := readBoundedBody(resp.Body, maxJSONResponseBytes)
	if err != nil {
		return fmt.Errorf("%s: read response: %w", op, err)
	}

	if resp.StatusCode != http.StatusOK {
		return decodeClientError(resp.StatusCode, resp.Header.Get(headerRetryAfter), body)
	}

	if err := json.Unmarshal(body, dst); err != nil {
		return fmt.Errorf("%s: decode response: %w", op, err)
	}
	return nil
}

func (c *Client) applyCommonHeaders(h http.Header) {
	if c.tenantID != "" {
		h.Set(headerTenantID, c.tenantID)
	}
	if c.role != "" {
		h.Set(headerTenantRole, c.role)
	}
	if c.bearerToken != "" {
		h.Set(headerAuthorization, "Bearer "+c.bearerToken)
	}
}

func readBoundedBody(r io.Reader, maxBytes int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("body exceeds %d bytes: %w", maxBytes, errClientResponseTooBig)
	}
	return data, nil
}

func decodeClientError(statusCode int, retryAfter string, body []byte) error {
	var env ErrorEnvelope
	if len(body) > 0 {
		if err := json.Unmarshal(body, &env); err != nil {
			env.Message = strings.TrimSpace(string(body))
		}
	}
	return &ClientError{
		StatusCode: statusCode,
		Envelope:   env,
		RetryAfter: strings.TrimSpace(retryAfter),
		Err:        sentinelForEnvelope(env, statusCode),
	}
}

func sentinelForEnvelope(env ErrorEnvelope, statusCode int) error {
	switch env.Code {
	case ErrorCodeUnauthorized:
		return ErrUnauthorized
	case ErrorCodeForbidden:
		return ErrForbidden
	case ErrorCodeNotFound:
		return ErrNotFound
	case ErrorCodeConflict:
		return ErrIdempotencyConflict
	case ErrorCodeBackpressure:
		return ErrBackpressureSaturated
	case ErrorCodeProviderUnavailable:
		return ErrCircuitOpen
	case ErrorCodeSSRFBlocked:
		return ErrSSRFBlocked
	case ErrorCodeValidationFailed:
		if statusCode == http.StatusUnprocessableEntity {
			return ErrInvalidPDF
		}
		return ErrInvalidSchema
	default:
		return sentinelForStatus(statusCode)
	}
}

func sentinelForStatus(statusCode int) error {
	switch statusCode {
	case http.StatusBadRequest:
		return ErrInvalidSchema
	case http.StatusUnauthorized:
		return ErrUnauthorized
	case http.StatusForbidden:
		return ErrForbidden
	case http.StatusNotFound:
		return ErrNotFound
	case http.StatusConflict:
		return ErrIdempotencyConflict
	case http.StatusUnprocessableEntity:
		return ErrInvalidPDF
	case http.StatusTooManyRequests:
		return ErrBackpressureSaturated
	case http.StatusServiceUnavailable:
		return ErrCircuitOpen
	default:
		return nil
	}
}

func parseSSEStream(r io.Reader, initialLastEventID string, onEvent func(CloudEvent) error) error {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), maxSSELineBytes)
	scanner.Split(splitSSELines)

	var (
		eventType   string
		lastEventID = strings.TrimSpace(initialLastEventID)
		dataLines   []string
	)

	dispatch := func() error {
		if len(dataLines) == 0 {
			eventType = ""
			return nil
		}
		rawData := strings.Join(dataLines, "\n")
		dataLines = dataLines[:0]
		currentType := eventType
		eventType = ""

		var ev CloudEvent
		if err := json.Unmarshal([]byte(rawData), &ev); err != nil {
			return fmt.Errorf("stream pdf-ua events: decode cloud event: %w", err)
		}
		if ev.Type == "" {
			if currentType != "" {
				ev.Type = currentType
			} else {
				ev.Type = EventTypeV1
			}
		}
		if ev.ID == "" && lastEventID != "" {
			ev.ID = lastEventID
		}
		if onEvent != nil {
			if err := onEvent(ev); err != nil {
				return err
			}
		}
		return nil
	}

	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if err := dispatch(); err != nil {
				return err
			}
			continue
		}
		// Per WHATWG EventSource, lines starting with ':' are comments and ignored.
		if strings.HasPrefix(line, ":") {
			continue
		}

		field, value, hasColon := strings.Cut(line, ":")
		if hasColon && strings.HasPrefix(value, " ") {
			value = value[1:]
		}

		switch field {
		case "event":
			eventType = value
		case "data":
			dataLines = append(dataLines, value)
		case "id":
			// Per WHATWG EventSource, ignore id fields containing U+0000 NULL.
			if !strings.ContainsRune(value, '\x00') {
				lastEventID = value
			}
		case "retry":
			// Reconnection interval hints are managed by callers.
		}
	}

	if err := scanner.Err(); err != nil {
		return fmt.Errorf("stream pdf-ua events: read stream: %w", err)
	}
	return dispatch()
}

// splitSSELines splits on CR, LF, or CRLF per the WHATWG EventSource specification.
func splitSSELines(data []byte, atEOF bool) (advance int, token []byte, err error) {
	if atEOF && len(data) == 0 {
		return 0, nil, nil
	}
	for i := range data {
		if data[i] == '\n' {
			return i + 1, data[:i], nil
		}
		if data[i] == '\r' {
			if i+1 < len(data) {
				if data[i+1] == '\n' {
					return i + 2, data[:i], nil
				}
				return i + 1, data[:i], nil
			}
			if atEOF {
				return i + 1, data[:i], nil
			}
			return 0, nil, nil
		}
	}
	if atEOF {
		return len(data), data, nil
	}
	return 0, nil, nil
}
