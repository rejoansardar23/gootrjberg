package libreoffice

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

	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

// Client invokes the LibreOffice Office-to-PDF v2 HTTP, SSE, and gRPC endpoints.
type Client struct {
	baseURL     string
	tenantID    string
	bearerToken string
	role        string
	httpClient  *http.Client
}

// ClientOption configures a [Client] during construction.
type ClientOption func(*Client)

// ClientError represents a structured error returned by the LibreOffice Office-to-PDF v2 API.
type ClientError struct {
	StatusCode int
	Envelope   ErrorEnvelope
	Err        error
}

type lastEventIDContextKey struct{}

const (
	defaultHTTPTimeout     = 60 * time.Second
	maxSSELineBytes        = 1 << 20
	maxJSONResponseBytes   = 1 << 20
	officeToPDFBasePath    = "/api/v2/gootrjberg/libreoffice-office-to-pdf"
	headerTenantID         = "X-Tenant-ID"
	headerTenantRole       = "X-Tenant-Role"
	headerIdempotencyKey   = "Idempotency-Key"
	headerAuthorization    = "Authorization"
	headerLastEventID      = "Last-Event-ID"
	grpcContentSubtypeJSON = "json"
)

// NewClient creates a LibreOffice Office-to-PDF v2 SDK client for the given base URL and tenant ID.
func NewClient(baseURL, tenantID string, opts ...ClientOption) *Client {
	c := &Client{
		baseURL:  strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		tenantID: strings.TrimSpace(tenantID),
		httpClient: &http.Client{
			Timeout: defaultHTTPTimeout,
		},
	}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	return c
}

// WithHTTPClient sets a custom [http.Client] for HTTP and SSE requests.
func WithHTTPClient(hc *http.Client) ClientOption {
	return func(c *Client) {
		if hc != nil {
			c.httpClient = hc
		}
	}
}

// WithBearerToken configures a Bearer token sent in the Authorization header and gRPC metadata.
func WithBearerToken(token string) ClientOption {
	return func(c *Client) {
		c.bearerToken = strings.TrimSpace(token)
	}
}

// WithRole configures the tenant role sent in the X-Tenant-Role header and gRPC metadata.
func WithRole(role string) ClientOption {
	return func(c *Client) {
		c.role = strings.TrimSpace(role)
	}
}

// WithLastEventID attaches a Last-Event-ID value to ctx for resuming [Client.StreamEvents].
func WithLastEventID(ctx context.Context, lastEventID string) context.Context {
	return context.WithValue(ctx, lastEventIDContextKey{}, strings.TrimSpace(lastEventID))
}

// Error formats the HTTP status, API error code, and message.
func (e *ClientError) Error() string {
	if e.Envelope.Code != "" {
		return fmt.Sprintf("libreoffice client error (status %d, code %s): %s", e.StatusCode, e.Envelope.Code, e.Envelope.Message)
	}
	if e.Envelope.Message != "" {
		return fmt.Sprintf("libreoffice client error (status %d): %s", e.StatusCode, e.Envelope.Message)
	}
	return fmt.Sprintf("libreoffice client error (status %d)", e.StatusCode)
}

// Unwrap returns the underlying sentinel error associated with this API error.
func (e *ClientError) Unwrap() error {
	return e.Err
}

// Submit creates a synchronous (200) or asynchronous (202) Office-to-PDF v2 conversion job.
func (c *Client) Submit(ctx context.Context, idempotencyKey string, req *ConvertRequest) (*StateRecord, error) {
	if req == nil {
		return nil, fmt.Errorf("submit office-to-pdf: request is nil: %w", ErrInvalidSchema)
	}

	payload, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("submit office-to-pdf: marshal request: %w", err)
	}
	if len(payload) > MaxPayloadBytes {
		return nil, fmt.Errorf("submit office-to-pdf: payload size %d exceeds %d bytes: %w", len(payload), MaxPayloadBytes, ErrInvalidSchema)
	}

	endpoint := c.baseURL + officeToPDFBasePath
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("submit office-to-pdf: build request: %w", err)
	}
	c.applyCommonHeaders(httpReq)
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")
	if key := strings.TrimSpace(idempotencyKey); key != "" {
		httpReq.Header.Set(headerIdempotencyKey, key)
	}

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("submit office-to-pdf: execute request: %w", err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxJSONResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("submit office-to-pdf: read response body: %w", err)
	}

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusAccepted {
		return nil, decodeClientError(resp.StatusCode, body)
	}

	var record StateRecord
	if err := json.Unmarshal(body, &record); err != nil {
		return nil, fmt.Errorf("submit office-to-pdf: decode state record: %w", err)
	}
	return &record, nil
}

// GetJob retrieves the current [StateRecord] for the specified job ID.
func (c *Client) GetJob(ctx context.Context, jobID string) (*StateRecord, error) {
	trimmedID := strings.TrimSpace(jobID)
	if trimmedID == "" {
		return nil, fmt.Errorf("get office-to-pdf job: job ID is empty: %w", ErrInvalidSchema)
	}

	endpoint := fmt.Sprintf("%s%s/%s", c.baseURL, officeToPDFBasePath, url.PathEscape(trimmedID))
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("get office-to-pdf job: build request: %w", err)
	}
	c.applyCommonHeaders(httpReq)
	httpReq.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("get office-to-pdf job: execute request: %w", err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxJSONResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("get office-to-pdf job: read response body: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		return nil, decodeClientError(resp.StatusCode, body)
	}

	var record StateRecord
	if err := json.Unmarshal(body, &record); err != nil {
		return nil, fmt.Errorf("get office-to-pdf job: decode state record: %w", err)
	}
	return &record, nil
}

// DownloadArtifact fetches the rendered PDF bytes for a completed job.
func (c *Client) DownloadArtifact(ctx context.Context, jobID string) ([]byte, error) {
	trimmedID := strings.TrimSpace(jobID)
	if trimmedID == "" {
		return nil, fmt.Errorf("download office-to-pdf artifact: job ID is empty: %w", ErrInvalidSchema)
	}

	endpoint := fmt.Sprintf("%s%s/%s/artifact", c.baseURL, officeToPDFBasePath, url.PathEscape(trimmedID))
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("download office-to-pdf artifact: build request: %w", err)
	}
	c.applyCommonHeaders(httpReq)
	httpReq.Header.Set("Accept", "application/pdf")

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("download office-to-pdf artifact: execute request: %w", err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	if resp.StatusCode != http.StatusOK {
		errBody, readErr := io.ReadAll(io.LimitReader(resp.Body, maxJSONResponseBytes))
		if readErr != nil {
			return nil, fmt.Errorf("download office-to-pdf artifact: read error body: %w", readErr)
		}
		return nil, decodeClientError(resp.StatusCode, errBody)
	}

	limit := int64(MaxPayloadBytes) + 1
	pdfBytes, err := io.ReadAll(io.LimitReader(resp.Body, limit))
	if err != nil {
		return nil, fmt.Errorf("download office-to-pdf artifact: read artifact body: %w", err)
	}
	if int64(len(pdfBytes)) > int64(MaxPayloadBytes) {
		return nil, fmt.Errorf("download office-to-pdf artifact: artifact exceeds %d bytes", MaxPayloadBytes)
	}
	return pdfBytes, nil
}

// StreamEvents subscribes to the job SSE endpoint and invokes onEvent for each CloudEvent.
// Pass [WithLastEventID] on ctx to resume from a prior event ID.
func (c *Client) StreamEvents(ctx context.Context, jobID string, onEvent func(CloudEvent) error) error {
	lastEventID, _ := ctx.Value(lastEventIDContextKey{}).(string)
	return c.StreamEventsFrom(ctx, jobID, lastEventID, onEvent)
}

// StreamEventsFrom subscribes to the job SSE endpoint starting after lastEventID.
func (c *Client) StreamEventsFrom(ctx context.Context, jobID, lastEventID string, onEvent func(CloudEvent) error) error {
	trimmedID := strings.TrimSpace(jobID)
	if trimmedID == "" {
		return fmt.Errorf("stream office-to-pdf events: job ID is empty: %w", ErrInvalidSchema)
	}

	endpoint := fmt.Sprintf("%s%s/%s/events", c.baseURL, officeToPDFBasePath, url.PathEscape(trimmedID))
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return fmt.Errorf("stream office-to-pdf events: build request: %w", err)
	}
	c.applyCommonHeaders(httpReq)
	httpReq.Header.Set("Accept", "text/event-stream")
	httpReq.Header.Set("Cache-Control", "no-cache")
	if id := strings.TrimSpace(lastEventID); id != "" {
		httpReq.Header.Set(headerLastEventID, id)
	}

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return fmt.Errorf("stream office-to-pdf events: execute request: %w", err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	if resp.StatusCode != http.StatusOK {
		errBody, readErr := io.ReadAll(io.LimitReader(resp.Body, maxJSONResponseBytes))
		if readErr != nil {
			return fmt.Errorf("stream office-to-pdf events: read error body: %w", readErr)
		}
		return decodeClientError(resp.StatusCode, errBody)
	}

	return parseSSEStream(resp.Body, lastEventID, onEvent)
}

// StreamConvertGRPC executes a bidirectional gRPC conversion stream using the JSON content subtype.
func (c *Client) StreamConvertGRPC(
	ctx context.Context,
	conn *grpc.ClientConn,
	idempotencyKey string,
	req *ConvertRequest,
	onEvent func(CloudEvent) error,
) (*StateRecord, []byte, error) {
	if conn == nil {
		return nil, nil, fmt.Errorf("grpc stream convert: client connection is nil: %w", ErrInvalidSchema)
	}
	if req == nil {
		return nil, nil, fmt.Errorf("grpc stream convert: request is nil: %w", ErrInvalidSchema)
	}

	md := metadata.New(nil)
	if c.tenantID != "" {
		md.Set("x-tenant-id", c.tenantID)
	}
	if c.role != "" {
		md.Set("x-tenant-role", c.role)
	}
	if c.bearerToken != "" {
		md.Set("authorization", "Bearer "+c.bearerToken)
	}
	if key := strings.TrimSpace(idempotencyKey); key != "" {
		md.Set("idempotency-key", key)
	}
	streamCtx := metadata.NewOutgoingContext(ctx, md)

	desc := &grpc.StreamDesc{
		StreamName:    "StreamConvert",
		ServerStreams: true,
		ClientStreams: true,
	}
	stream, err := conn.NewStream(
		streamCtx,
		desc,
		GRPCMethodStreamConvert,
		grpc.CallContentSubtype(grpcContentSubtypeJSON),
	)
	if err != nil {
		return nil, nil, fmt.Errorf("grpc stream convert: open stream: %w", err)
	}

	initFrame := &StreamFrame{
		Kind:           "init",
		TenantID:       c.tenantID,
		IdempotencyKey: strings.TrimSpace(idempotencyKey),
		Role:           c.role,
		BearerToken:    c.bearerToken,
		Request:        req,
	}
	if err := stream.SendMsg(initFrame); err != nil {
		return nil, nil, fmt.Errorf("grpc stream convert: send init frame: %w", err)
	}

	eofFrame := &StreamFrame{
		Kind: "eof",
	}
	if err := stream.SendMsg(eofFrame); err != nil {
		return nil, nil, fmt.Errorf("grpc stream convert: send eof frame: %w", err)
	}
	if err := stream.CloseSend(); err != nil {
		return nil, nil, fmt.Errorf("grpc stream convert: close send: %w", err)
	}

	var (
		record      *StateRecord
		artifactBuf bytes.Buffer
	)

	for {
		var frame StreamFrame
		err := stream.RecvMsg(&frame)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, nil, fmt.Errorf("grpc stream convert: receive frame: %w", err)
		}

		switch frame.Kind {
		case "event":
			if frame.Event != nil && onEvent != nil {
				if err := onEvent(*frame.Event); err != nil {
					return nil, nil, fmt.Errorf("grpc stream convert: handle event: %w", err)
				}
			}
		case "artifact":
			if len(frame.Chunk) > 0 {
				if artifactBuf.Len()+len(frame.Chunk) > MaxPayloadBytes {
					return nil, nil, fmt.Errorf("grpc stream convert: artifact exceeds %d bytes", MaxPayloadBytes)
				}
				_, _ = artifactBuf.Write(frame.Chunk)
			}
		case "record":
			if frame.Record != nil {
				recCopy := *frame.Record
				record = &recCopy
			}
		case "error":
			if frame.Error != nil {
				return nil, nil, &ClientError{
					StatusCode: statusForErrorCode(frame.Error.Code),
					Envelope:   *frame.Error,
					Err:        sentinelForEnvelope(*frame.Error, statusForErrorCode(frame.Error.Code)),
				}
			}
			return nil, nil, fmt.Errorf("grpc stream convert: received empty error frame")
		}
	}

	return record, artifactBuf.Bytes(), nil
}

func (c *Client) applyCommonHeaders(req *http.Request) {
	if c.tenantID != "" {
		req.Header.Set(headerTenantID, c.tenantID)
	}
	if c.role != "" {
		req.Header.Set(headerTenantRole, c.role)
	}
	if c.bearerToken != "" {
		req.Header.Set(headerAuthorization, "Bearer "+c.bearerToken)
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
			return fmt.Errorf("stream office-to-pdf events: decode cloud event: %w", err)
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
			// Reconnection interval hint is managed by callers.
		}
	}

	if err := scanner.Err(); err != nil {
		return fmt.Errorf("stream office-to-pdf events: read stream: %w", err)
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

func decodeClientError(statusCode int, body []byte) error {
	var env ErrorEnvelope
	if len(body) > 0 {
		if err := json.Unmarshal(body, &env); err != nil {
			env.Message = strings.TrimSpace(string(body))
		}
	}
	return &ClientError{
		StatusCode: statusCode,
		Envelope:   env,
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
	case ErrorCodeValidationFailed:
		return validationSentinel(env.Message, statusCode)
	default:
		return sentinelForStatus(statusCode)
	}
}

func validationSentinel(message string, statusCode int) error {
	lower := strings.ToLower(message)
	switch {
	case strings.Contains(lower, "macro"):
		return ErrMacroBlocked
	case strings.Contains(lower, "archive"):
		return ErrArchiveUnsafe
	case strings.Contains(lower, "unsupported"):
		return ErrUnsupportedFormat
	case statusCode == http.StatusUnprocessableEntity:
		return ErrMacroBlocked
	default:
		return ErrInvalidSchema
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
		return ErrMacroBlocked
	case http.StatusTooManyRequests:
		return ErrBackpressureSaturated
	case http.StatusServiceUnavailable:
		return ErrCircuitOpen
	default:
		return nil
	}
}

func statusForErrorCode(code string) int {
	switch code {
	case ErrorCodeValidationFailed:
		return http.StatusBadRequest
	case ErrorCodeUnauthorized:
		return http.StatusUnauthorized
	case ErrorCodeForbidden:
		return http.StatusForbidden
	case ErrorCodeNotFound:
		return http.StatusNotFound
	case ErrorCodeConflict:
		return http.StatusConflict
	case ErrorCodeBackpressure:
		return http.StatusTooManyRequests
	case ErrorCodeProviderUnavailable:
		return http.StatusServiceUnavailable
	default:
		return http.StatusInternalServerError
	}
}
