package chromium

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
	"strings"
	"time"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/gotenberg"
)

// ClientError represents a non-2xx HTTP response returned by the Chromium
// PDF/A-2b v2 API, parsed into a structured [ErrorEnvelope] when available.
type ClientError struct {
	StatusCode int
	Envelope   ErrorEnvelope
	RawBody    string
}

// ClientOption configures optional settings on a [Client].
type ClientOption func(*Client)

// Client is an HTTP SDK client for contracts.pdf.render.http.v1 targeting the
// /api/v2/gootrjberg/chromium-pdf-a-2b endpoints.
type Client struct {
	baseURL     string
	httpClient  *http.Client
	tenantID    string
	bearerToken string
	role        string
}

const (
	// APIBasePathV2 is the HTTP base path for contracts.pdf.render.http.v1.
	APIBasePathV2 = "/api/v2/gootrjberg/chromium-pdf-a-2b"

	defaultClientTimeout = 60 * time.Second
	maxJSONResponseBytes = MaxPayloadBytes + ((maxArtifactBytes+2)/3)*4 + (1 << 20)
	maxErrorBodyBytes    = 1 << 20
	maxSSELineBytes      = 1 << 20
	maxArtifactBytes     = 64 << 20
)

// Error returns a human-readable summary of the HTTP status and error envelope.
func (e *ClientError) Error() string {
	if e == nil {
		return ""
	}
	if e.Envelope.Code != "" && e.Envelope.Message != "" {
		return fmt.Sprintf("chromium pdf/a-2b api error (status %d, code %s): %s", e.StatusCode, e.Envelope.Code, e.Envelope.Message)
	}
	if e.Envelope.Message != "" {
		return fmt.Sprintf("chromium pdf/a-2b api error (status %d): %s", e.StatusCode, e.Envelope.Message)
	}
	if e.RawBody != "" {
		return fmt.Sprintf("chromium pdf/a-2b api error (status %d): %s", e.StatusCode, e.RawBody)
	}
	return fmt.Sprintf("chromium pdf/a-2b api error (status %d)", e.StatusCode)
}

// Unwrap maps the structured [ErrorEnvelope] code or HTTP status code to the
// matching sentinel error in this package so callers can match with [errors.Is].
func (e *ClientError) Unwrap() error {
	if e == nil {
		return nil
	}
	switch e.Envelope.Code {
	case ErrorCodeValidationFailed:
		return ErrInvalidSchema
	case ErrorCodeUnauthorized:
		return ErrUnauthorized
	case ErrorCodeForbidden:
		return ErrForbidden
	case ErrorCodeNotFound:
		return ErrNotFound
	case ErrorCodeConflict:
		return ErrIdempotencyConflict
	case ErrorCodeProviderUnavailable:
		return ErrCircuitOpen
	}

	switch e.StatusCode {
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		return ErrInvalidSchema
	case http.StatusUnauthorized:
		return ErrUnauthorized
	case http.StatusForbidden:
		return ErrForbidden
	case http.StatusNotFound:
		return ErrNotFound
	case http.StatusConflict:
		return ErrIdempotencyConflict
	case http.StatusServiceUnavailable:
		return ErrCircuitOpen
	default:
		return nil
	}
}

// WithHTTPClient overrides the default HTTP client used by [Client].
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

// NewClient constructs a [Client] configured for baseURL and tenantID with any
// optional [ClientOption] overrides applied.
func NewClient(baseURL, tenantID string, opts ...ClientOption) *Client {
	c := &Client{
		baseURL: strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		httpClient: &http.Client{
			Timeout: defaultClientTimeout,
		},
		tenantID: strings.TrimSpace(tenantID),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	hc := *c.httpClient
	base := hc.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	hc.Transport = gotenberg.NewTracingTransport(base)
	c.httpClient = &hc
	return c
}

// Submit sends a render request to POST /api/v2/gootrjberg/chromium-pdf-a-2b
// with the supplied idempotencyKey. It accepts both synchronous 200 OK and
// asynchronous 202 Accepted responses and parses non-2xx responses into a
// typed [*ClientError].
func (c *Client) Submit(ctx context.Context, idempotencyKey string, req *RenderRequest) (*StateRecord, error) {
	if c == nil {
		return nil, errors.New("chromium client is nil")
	}
	if c.baseURL == "" {
		return nil, errors.New("chromium client base URL is empty")
	}
	if req == nil {
		return nil, fmt.Errorf("%w: render request is nil", ErrInvalidSchema)
	}

	input := *req
	if input.SchemaVersion == "" {
		input.SchemaVersion = SchemaVersionV2
	}
	if input.PDFProfile == "" {
		input.PDFProfile = PDFProfilePDFA2b
	}
	payload, err := json.Marshal(&input)
	if err != nil {
		return nil, fmt.Errorf("marshal render request: %w", err)
	}

	endpoint := c.baseURL + APIBasePathV2
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("create submit request: %w", err)
	}

	c.applyCommonHeaders(httpReq, "application/json")
	httpReq.Header.Set("Content-Type", "application/json")
	if key := strings.TrimSpace(idempotencyKey); key != "" {
		httpReq.Header.Set("Idempotency-Key", key)
	}

	resp, err := c.do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("submit render request: %w", err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusAccepted {
		return nil, parseClientError(resp)
	}

	var record StateRecord
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxJSONResponseBytes)).Decode(&record); err != nil {
		return nil, fmt.Errorf("decode submit state record: %w", err)
	}
	return &record, nil
}

// GetJob retrieves the authoritative [StateRecord] for jobID from
// GET /api/v2/gootrjberg/chromium-pdf-a-2b/{id}.
func (c *Client) GetJob(ctx context.Context, jobID string) (*StateRecord, error) {
	if c == nil {
		return nil, errors.New("chromium client is nil")
	}
	if c.baseURL == "" {
		return nil, errors.New("chromium client base URL is empty")
	}
	trimmedID := strings.TrimSpace(jobID)
	if trimmedID == "" {
		return nil, fmt.Errorf("%w: job id must not be empty", ErrInvalidSchema)
	}

	endpoint := c.baseURL + APIBasePathV2 + "/" + url.PathEscape(trimmedID)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("create get job request: %w", err)
	}
	c.applyCommonHeaders(httpReq, "application/json")

	resp, err := c.do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("get render job %q: %w", trimmedID, gotenberg.RedactURLError(err))
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	if resp.StatusCode != http.StatusOK {
		return nil, parseClientError(resp)
	}

	var record StateRecord
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxJSONResponseBytes)).Decode(&record); err != nil {
		return nil, fmt.Errorf("decode state record for job %q: %w", trimmedID, err)
	}
	return &record, nil
}

// DownloadArtifact retrieves the rendered PDF/A-2b bytes for jobID from
// GET /api/v2/gootrjberg/chromium-pdf-a-2b/{id}/artifact.
func (c *Client) DownloadArtifact(ctx context.Context, jobID string) ([]byte, error) {
	if c == nil {
		return nil, errors.New("chromium client is nil")
	}
	if c.baseURL == "" {
		return nil, errors.New("chromium client base URL is empty")
	}
	trimmedID := strings.TrimSpace(jobID)
	if trimmedID == "" {
		return nil, fmt.Errorf("%w: job id must not be empty", ErrInvalidSchema)
	}

	endpoint := c.baseURL + APIBasePathV2 + "/" + url.PathEscape(trimmedID) + "/artifact"
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("create download artifact request: %w", err)
	}
	c.applyCommonHeaders(httpReq, "application/pdf")

	resp, err := c.do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("download artifact for job %q: %w", trimmedID, gotenberg.RedactURLError(err))
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	if resp.StatusCode != http.StatusOK {
		return nil, parseClientError(resp)
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxArtifactBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read artifact body for job %q: %w", trimmedID, err)
	}
	if len(data) > maxArtifactBytes {
		return nil, fmt.Errorf("artifact for job %q exceeds maximum client limit of %d bytes", trimmedID, maxArtifactBytes)
	}
	return data, nil
}

// StreamEvents subscribes to the Server-Sent Events stream at
// GET /api/v2/gootrjberg/chromium-pdf-a-2b/{id}/events and invokes onEvent for
// each decoded [CloudEvent]. It handles event, id, multi-line data fields,
// SSE comments, clean EOF, and context cancellation.
func (c *Client) StreamEvents(ctx context.Context, jobID string, onEvent func(CloudEvent) error) error {
	if c == nil {
		return errors.New("chromium client is nil")
	}
	if c.baseURL == "" {
		return errors.New("chromium client base URL is empty")
	}
	trimmedID := strings.TrimSpace(jobID)
	if trimmedID == "" {
		return fmt.Errorf("%w: job id must not be empty", ErrInvalidSchema)
	}
	if onEvent == nil {
		return errors.New("onEvent callback must not be nil")
	}

	endpoint := c.baseURL + APIBasePathV2 + "/" + url.PathEscape(trimmedID) + "/events"
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return fmt.Errorf("create stream events request: %w", err)
	}
	c.applyCommonHeaders(httpReq, "text/event-stream")
	httpReq.Header.Set("Cache-Control", "no-cache")

	// Avoid applying a whole-request HTTP timeout to long-lived SSE streams;
	// lifecycle cancellation is governed by ctx.
	streamClient := c.streamingHTTPClient()
	resp, err := streamClient.Do(httpReq) // #nosec G704 -- URL is explicitly configured by the SDK caller.
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return fmt.Errorf("open event stream for job %q: %w", trimmedID, gotenberg.RedactURLError(err))
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	if resp.StatusCode != http.StatusOK {
		return parseClientError(resp)
	}

	return readSSEStream(ctx, resp.Body, onEvent)
}

func (c *Client) applyCommonHeaders(req *http.Request, accept string) {
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	if c.tenantID != "" {
		req.Header.Set("X-Tenant-ID", c.tenantID)
	}
	if c.bearerToken != "" {
		req.Header.Set("Authorization", "Bearer "+c.bearerToken)
	}
	if c.role != "" {
		req.Header.Set("X-Tenant-Role", c.role)
	}
}

func (c *Client) do(req *http.Request) (*http.Response, error) {
	hc := c.httpClient
	if hc == nil {
		hc = &http.Client{Timeout: defaultClientTimeout}
	}
	resp, err := hc.Do(req) // #nosec G704 -- URL is explicitly configured by the SDK caller.
	return resp, gotenberg.RedactURLError(err)
}

func (c *Client) streamingHTTPClient() *http.Client {
	if c.httpClient == nil {
		return &http.Client{}
	}
	cloned := *c.httpClient
	cloned.Timeout = 0
	return &cloned
}

func parseClientError(resp *http.Response) error {
	rawBytes, err := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
	if err != nil {
		return &ClientError{
			StatusCode: resp.StatusCode,
			RawBody:    fmt.Sprintf("failed to read error body: %v", err),
		}
	}

	raw := strings.TrimSpace(string(rawBytes))
	clientErr := &ClientError{
		StatusCode: resp.StatusCode,
		RawBody:    raw,
	}

	if len(rawBytes) == 0 {
		return clientErr
	}

	var env ErrorEnvelope
	if jsonErr := json.Unmarshal(rawBytes, &env); jsonErr == nil && (env.Code != "" || env.Message != "") {
		clientErr.Envelope = env
		return clientErr
	}

	// Support wrapped {"error": {...}} envelopes as a defensive fallback.
	var wrapped struct {
		Error *ErrorEnvelope `json:"error"`
	}
	if jsonErr := json.Unmarshal(rawBytes, &wrapped); jsonErr == nil && wrapped.Error != nil && (wrapped.Error.Code != "" || wrapped.Error.Message != "") {
		clientErr.Envelope = *wrapped.Error
	}

	return clientErr
}

func readSSEStream(ctx context.Context, r io.Reader, onEvent func(CloudEvent) error) error {
	reader := bufio.NewReader(r)

	var (
		eventName string
		eventID   string
		dataLines []string
	)

	dispatch := func() error {
		if len(dataLines) == 0 {
			eventName = ""
			eventID = ""
			return nil
		}

		payload := strings.Join(dataLines, "\n")
		curEvent := eventName
		curID := eventID

		eventName = ""
		eventID = ""
		dataLines = dataLines[:0]

		var evt CloudEvent
		if err := json.Unmarshal([]byte(payload), &evt); err != nil {
			return fmt.Errorf("decode sse cloud event: %w", err)
		}
		if evt.Type == "" {
			if curEvent != "" {
				evt.Type = curEvent
			} else {
				evt.Type = EventTypeV1
			}
		}
		if evt.ID == "" && curID != "" {
			evt.ID = curID
		}

		return onEvent(evt)
	}

	for {
		if err := ctx.Err(); err != nil {
			return err
		}

		line, err := readBoundedLine(reader, maxSSELineBytes)
		if err != nil && !errors.Is(err, io.EOF) {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			return fmt.Errorf("read sse stream: %w", err)
		}

		if line != "" {
			trimmed := strings.TrimRight(line, "\r\n")
			switch {
			case trimmed == "":
				if dispatchErr := dispatch(); dispatchErr != nil {
					return dispatchErr
				}
			case strings.HasPrefix(trimmed, ":"):
				// Per the SSE specification, lines starting with ':' are comments.
			default:
				field, value := splitSSEField(trimmed)
				switch field {
				case "event":
					eventName = value
				case "id":
					if !strings.ContainsRune(value, 0) {
						eventID = value
					}
				case "data":
					dataLines = append(dataLines, value)
				}
			}
		}

		if errors.Is(err, io.EOF) {
			if len(dataLines) > 0 {
				if dispatchErr := dispatch(); dispatchErr != nil {
					return dispatchErr
				}
			}
			return nil
		}
	}
}

func readBoundedLine(reader *bufio.Reader, maxBytes int) (string, error) {
	var buf []byte
	for {
		chunk, err := reader.ReadSlice('\n')
		if len(buf)+len(chunk) > maxBytes {
			return "", fmt.Errorf("sse line exceeds maximum length of %d bytes", maxBytes)
		}
		buf = append(buf, chunk...)
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		return string(buf), err
	}
}

func splitSSEField(line string) (string, string) {
	field, value, found := strings.Cut(line, ":")
	if !found {
		return line, ""
	}
	value = strings.TrimPrefix(value, " ")
	return field, value
}
