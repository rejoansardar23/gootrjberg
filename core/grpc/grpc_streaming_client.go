package grpc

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
)

// APIError represents a non-2xx HTTP error response from the gRPC streaming API.
type APIError struct {
	StatusCode int
	Envelope   ErrorEnvelope
	RetryAfter string
}

// Client is a production Go SDK client for the Gootrjberg v2 gRPC streaming HTTP API.
type Client struct {
	baseURL     string
	bearerToken string
	tenantID    string
	httpClient  *http.Client
	sseClient   *http.Client
}

// WebhookReceiver verifies and parses inbound CloudEvents 1.0 webhook deliveries.
type WebhookReceiver struct {
	secret string
}

const sseInitialScannerBufSize = 64 * 1024

// Error implements the error interface for APIError.
func (e *APIError) Error() string {
	if e == nil {
		return "grpc streaming api error"
	}

	code := strings.TrimSpace(e.Envelope.Code)
	msg := strings.TrimSpace(e.Envelope.Message)
	base := fmt.Sprintf("grpc streaming api status %d", e.StatusCode)
	switch {
	case code != "" && msg != "":
		base = fmt.Sprintf("%s (%s): %s", base, code, msg)
	case msg != "":
		base = fmt.Sprintf("%s: %s", base, msg)
	case code != "":
		base = fmt.Sprintf("%s (%s)", base, code)
	}

	if e.RetryAfter != "" {
		return fmt.Sprintf("%s [retry-after=%s]", base, e.RetryAfter)
	}

	return base
}

// NewClient constructs a Client configured with baseURL, optional bearer token,
// tenant identifier, and an optional HTTP client. A dedicated streaming client with
// Timeout: 0 is provisioned for long-lived SSE and frame streams.
func NewClient(baseURL, bearerToken, tenantID string, httpClient *http.Client) *Client {
	client := httpClient
	if client == nil {
		client = &http.Client{Timeout: MediaPDFTimeout}
	}

	sseClient := &http.Client{
		Transport:     client.Transport,
		CheckRedirect: client.CheckRedirect,
		Jar:           client.Jar,
		Timeout:       0,
	}

	return &Client{
		baseURL:     strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		bearerToken: strings.TrimSpace(bearerToken),
		tenantID:    strings.TrimSpace(tenantID),
		httpClient:  client,
		sseClient:   sseClient,
	}
}

// Submit submits a new gRPC streaming job with an optional idempotency key.
func (c *Client) Submit(ctx context.Context, idempotencyKey string, req *SubmitStreamRequest) (*SubmitStreamResponse, http.Header, error) {
	if req == nil {
		return nil, nil, fmt.Errorf("%w: submit request is required", ErrValidation)
	}

	var extra map[string]string
	if key := strings.TrimSpace(idempotencyKey); key != "" {
		extra = map[string]string{HeaderIdempotencyKey: key}
	}

	var out SubmitStreamResponse
	headers, err := c.doJSON(ctx, http.MethodPost, RouteBase, extra, req, &out)
	if err != nil {
		return nil, headers, err
	}

	return &out, headers, nil
}

// GetJob retrieves the durable state record for jobID.
func (c *Client) GetJob(ctx context.Context, jobID string) (*StateRecord, error) {
	if err := ValidateSafeIdentifier(jobID); err != nil {
		return nil, fmt.Errorf("invalid job id: %w", err)
	}

	var out StateRecord
	endpoint := RouteBase + "/" + url.PathEscape(jobID)
	if _, err := c.doJSON(ctx, http.MethodGet, endpoint, nil, nil, &out); err != nil {
		return nil, err
	}

	return &out, nil
}

// StreamEvents subscribes to the SSE CloudEvents 1.0 stream for jobID using a
// dedicated zero-timeout HTTP client. Streaming stops when the server closes the
// stream, ctx is canceled, or onEvent returns false.
func (c *Client) StreamEvents(ctx context.Context, jobID, lastEventID string, onEvent func(CloudEvent) bool) error {
	if err := ValidateSafeIdentifier(jobID); err != nil {
		return fmt.Errorf("invalid job id: %w", err)
	}
	if onEvent == nil {
		return fmt.Errorf("%w: onEvent callback is required", ErrValidation)
	}

	endpoint := RouteBase + "/" + url.PathEscape(jobID) + "/events"
	req, err := c.newRequest(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "text/event-stream")
	if id := strings.TrimSpace(lastEventID); id != "" {
		req.Header.Set(HeaderLastEventID, id)
	}

	resp, err := c.sseClient.Do(req) //nolint:gosec // SDK client intentionally calls caller-configured baseURL.
	if err != nil {
		return fmt.Errorf("open sse stream: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return parseAPIError(resp)
	}

	return consumeSSEStream(resp.Body, onEvent)
}

// CancelJob requests cancellation of a queued or scheduled gRPC streaming job.
func (c *Client) CancelJob(ctx context.Context, jobID string) (*StateRecord, error) {
	if err := ValidateSafeIdentifier(jobID); err != nil {
		return nil, fmt.Errorf("invalid job id: %w", err)
	}

	var out StateRecord
	endpoint := RouteBase + "/" + url.PathEscape(jobID) + "/cancel"
	if _, err := c.doJSON(ctx, http.MethodPost, endpoint, nil, nil, &out); err != nil {
		return nil, err
	}

	return &out, nil
}

// ReplayJob re-enqueues a dead-lettered or fallback gRPC streaming job.
func (c *Client) ReplayJob(ctx context.Context, jobID string) (*SubmitStreamResponse, error) {
	if err := ValidateSafeIdentifier(jobID); err != nil {
		return nil, fmt.Errorf("invalid job id: %w", err)
	}

	var out SubmitStreamResponse
	endpoint := RouteBase + "/" + url.PathEscape(jobID) + "/replay"
	if _, err := c.doJSON(ctx, http.MethodPost, endpoint, nil, nil, &out); err != nil {
		return nil, err
	}

	return &out, nil
}

// ListDLQ retrieves the dead-letter queue snapshot and target circuit statuses for the client's tenant.
func (c *Client) ListDLQ(ctx context.Context) (*DLQSnapshot, error) {
	var out DLQSnapshot
	if _, err := c.doJSON(ctx, http.MethodGet, RouteDLQ, nil, nil, &out); err != nil {
		return nil, err
	}

	return &out, nil
}

// StreamFrames posts req to the binary gRPC frame streaming endpoint and decodes
// each 5-byte length-prefixed frame via DecodeGRPCFrame until EOF or onFrame returns false.
func (c *Client) StreamFrames(ctx context.Context, req *SubmitStreamRequest, onFrame func(GRPCStreamFrame) bool) (http.Header, error) {
	if req == nil {
		return nil, fmt.Errorf("%w: stream request is required", ErrValidation)
	}
	if onFrame == nil {
		return nil, fmt.Errorf("%w: onFrame callback is required", ErrValidation)
	}

	bodyBytes, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("marshal stream request: %w", err)
	}

	httpReq, err := c.newRequest(ctx, http.MethodPost, RouteStream, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", GRPCStreamContentType)

	resp, err := c.sseClient.Do(httpReq) //nolint:gosec // SDK client intentionally calls caller-configured baseURL.
	if err != nil {
		return nil, fmt.Errorf("open gRPC frame stream: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	headers := resp.Header.Clone()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return headers, parseAPIError(resp)
	}

	for {
		rawFrame, decodeErr := DecodeGRPCFrame(resp.Body, MaxPayloadBytes)
		if decodeErr != nil {
			if errors.Is(decodeErr, io.EOF) {
				return headers, nil
			}
			return headers, fmt.Errorf("decode gRPC stream frame: %w", decodeErr)
		}

		var frame GRPCStreamFrame
		if err := json.Unmarshal(rawFrame, &frame); err != nil {
			return headers, fmt.Errorf("unmarshal gRPC stream frame: %w", err)
		}

		if !onFrame(frame) {
			return headers, nil
		}
	}
}

// NewWebhookReceiver creates a WebhookReceiver configured with an optional HMAC-SHA256 signing secret.
func NewWebhookReceiver(secret string) *WebhookReceiver {
	return &WebhookReceiver{secret: secret}
}

// VerifyAndParse validates and decodes an inbound CloudEvents 1.0 webhook HTTP request.
func (wr *WebhookReceiver) VerifyAndParse(r *http.Request) (*CloudEvent, error) {
	secret := ""
	if wr != nil {
		secret = wr.secret
	}
	return VerifyAndParseWebhook(r, secret)
}

// VerifyAndParseWebhook reads a bounded HTTP request body (up to MaxPayloadBytes),
// verifies the X-Gootrjberg-Signature-256 HMAC-SHA256 signature when secret is non-empty,
// and parses and validates a CloudEvents 1.0 payload matching CloudEventType.
func VerifyAndParseWebhook(r *http.Request, secret string) (*CloudEvent, error) {
	if r == nil || r.Body == nil {
		return nil, fmt.Errorf("%w: webhook request body is required", ErrValidation)
	}

	raw, err := io.ReadAll(io.LimitReader(r.Body, MaxPayloadBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read webhook body: %w", err)
	}
	if len(raw) == 0 {
		return nil, fmt.Errorf("%w: webhook body is empty", ErrValidation)
	}
	if len(raw) > MaxPayloadBytes {
		return nil, fmt.Errorf("%w: webhook body exceeds %d bytes", ErrValidation, MaxPayloadBytes)
	}

	if secret != "" {
		sig := strings.TrimSpace(r.Header.Get(HeaderWebhookSignature))
		if !VerifyCloudEventSignature(secret, raw, sig) {
			return nil, fmt.Errorf("%w: invalid %s webhook signature", ErrAuthRequired, HeaderWebhookSignature)
		}
	}

	var evt CloudEvent
	if err := json.Unmarshal(raw, &evt); err != nil {
		return nil, fmt.Errorf("%w: invalid CloudEvent JSON: %w", ErrValidation, err)
	}

	if evt.SpecVersion != CloudEventsSpecVersion {
		return nil, fmt.Errorf("%w: unsupported CloudEvents specversion %q", ErrValidation, evt.SpecVersion)
	}
	if evt.Type != CloudEventType {
		return nil, fmt.Errorf("%w: unexpected CloudEvent type %q", ErrValidation, evt.Type)
	}
	if strings.TrimSpace(evt.ID) == "" {
		return nil, fmt.Errorf("%w: CloudEvent id is required", ErrValidation)
	}
	if strings.TrimSpace(evt.Source) == "" {
		return nil, fmt.Errorf("%w: CloudEvent source is required", ErrValidation)
	}

	return &evt, nil
}

func (c *Client) doJSON(
	ctx context.Context,
	method, endpoint string,
	extraHeaders map[string]string,
	reqBody, respOut any,
) (http.Header, error) {
	var bodyReader io.Reader
	if reqBody != nil {
		encoded, err := json.Marshal(reqBody)
		if err != nil {
			return nil, fmt.Errorf("marshal request body: %w", err)
		}
		bodyReader = bytes.NewReader(encoded)
	}

	req, err := c.newRequest(ctx, method, endpoint, bodyReader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range extraHeaders {
		req.Header.Set(k, v)
	}

	resp, err := c.httpClient.Do(req) //nolint:gosec // SDK client intentionally calls caller-configured baseURL.
	if err != nil {
		return nil, fmt.Errorf("execute %s %s: %w", method, endpoint, err)
	}
	defer func() { _ = resp.Body.Close() }()

	headers := resp.Header.Clone()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return headers, parseAPIError(resp)
	}

	if respOut == nil {
		return headers, nil
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, MaxPayloadBytes+1))
	if err != nil {
		return headers, fmt.Errorf("read response body: %w", err)
	}
	if len(raw) > MaxPayloadBytes {
		return headers, fmt.Errorf("%w: response body exceeds %d bytes", ErrValidation, MaxPayloadBytes)
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return headers, nil
	}

	if err := json.Unmarshal(raw, respOut); err != nil {
		return headers, fmt.Errorf("decode response body: %w", err)
	}

	return headers, nil
}

func (c *Client) newRequest(ctx context.Context, method, endpoint string, body io.Reader) (*http.Request, error) {
	if c == nil || c.baseURL == "" {
		return nil, fmt.Errorf("%w: client base URL is required", ErrValidation)
	}

	fullURL := c.baseURL + endpoint
	req, err := http.NewRequestWithContext(ctx, method, fullURL, body)
	if err != nil {
		return nil, fmt.Errorf("build request %s %s: %w", method, endpoint, err)
	}

	req.Header.Set(HeaderAPIVersion, SchemaVersionV2)
	if c.bearerToken != "" {
		req.Header.Set("Authorization", "Bearer "+c.bearerToken)
	}
	if c.tenantID != "" {
		req.Header.Set(HeaderTenantID, c.tenantID)
	}

	return req, nil
}

func parseAPIError(resp *http.Response) error {
	apiErr := &APIError{
		StatusCode: resp.StatusCode,
		RetryAfter: strings.TrimSpace(resp.Header.Get(HeaderRetryAfter)),
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, MaxPayloadBytes))
	if err == nil && len(bytes.TrimSpace(raw)) > 0 {
		var env ErrorEnvelope
		if unmarshalErr := json.Unmarshal(raw, &env); unmarshalErr == nil && (env.Code != "" || env.Message != "") {
			apiErr.Envelope = env
		} else {
			apiErr.Envelope = ErrorEnvelope{
				Message: strings.TrimSpace(string(raw)),
			}
		}
	}

	return apiErr
}

func consumeSSEStream(r io.Reader, onEvent func(CloudEvent) bool) error {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, sseInitialScannerBufSize), MaxPayloadBytes)

	var dataLines []string
	dispatch := func() (bool, error) {
		if len(dataLines) == 0 {
			return true, nil
		}
		payload := strings.Join(dataLines, "\n")
		dataLines = dataLines[:0]

		var evt CloudEvent
		if err := json.Unmarshal([]byte(payload), &evt); err != nil {
			return false, fmt.Errorf("decode sse CloudEvent: %w", err)
		}
		return onEvent(evt), nil
	}

	for scanner.Scan() {
		line := strings.TrimSuffix(scanner.Text(), "\r")
		if line == "" {
			cont, err := dispatch()
			if err != nil {
				return err
			}
			if !cont {
				return nil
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
		return fmt.Errorf("read sse stream: %w", err)
	}

	if _, err := dispatch(); err != nil {
		return err
	}

	return nil
}
