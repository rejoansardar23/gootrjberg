package worker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// APIError represents a non-2xx HTTP response returned by the worker pool isolation API.
type APIError struct {
	StatusCode int
	Envelope   ErrorEnvelope
}

// Error formats the structured [APIError] message.
func (e *APIError) Error() string {
	if e.Envelope.Code != "" {
		return fmt.Sprintf("worker pool API error (%d %s): %s", e.StatusCode, e.Envelope.Code, e.Envelope.Message)
	}
	return fmt.Sprintf("worker pool API error (%d): %s", e.StatusCode, e.Envelope.Message)
}

// Client is the production Go SDK client for the R01-F06 worker pool isolation API.
type Client struct {
	baseURL     string
	bearerToken string
	tenantID    string
	httpClient  *http.Client
	sseClient   *http.Client
}

// NewClient constructs a [Client] targeting baseURL with bearerToken and tenantID.
func NewClient(baseURL, bearerToken, tenantID string, httpClient *http.Client) *Client {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: DefaultSyncTimeout}
	}
	sseClient := &http.Client{
		Transport: httpClient.Transport,
		Timeout:   0,
	}
	return &Client{
		baseURL:     strings.TrimRight(baseURL, "/"),
		bearerToken: bearerToken,
		tenantID:    tenantID,
		httpClient:  httpClient,
		sseClient:   sseClient,
	}
}

// Query executes or enqueues a federated worker-pool query with idempotency protection.
func (c *Client) Query(ctx context.Context, idempotencyKey string, req *QueryRequest) (*CreateQueryResponse, http.Header, error) {
	headers := map[string]string{
		HeaderIdempotencyKey: idempotencyKey,
	}
	if req != nil && req.ZedToken != "" {
		headers[HeaderZedToken] = req.ZedToken
	}
	var out CreateQueryResponse
	respHeaders, err := c.doJSON(ctx, http.MethodPost, BaseRoute, headers, req, &out)
	if err != nil {
		return nil, respHeaders, err
	}
	return &out, respHeaders, nil
}

// GetJob retrieves the tenant-scoped [StateRecord] for jobID.
func (c *Client) GetJob(ctx context.Context, jobID string) (*StateRecord, error) {
	var out StateRecord
	path := fmt.Sprintf("%s/%s", BaseRoute, url.PathEscape(jobID))
	if _, err := c.doJSON(ctx, http.MethodGet, path, nil, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// StreamEvents subscribes to the CloudEvents 1.0 SSE stream for jobID.
func (c *Client) StreamEvents(ctx context.Context, jobID, lastEventID string, onEvent func(CloudEvent) bool) error {
	path := fmt.Sprintf("%s/%s/events", BaseRoute, url.PathEscape(jobID))
	httpReq, err := c.newRequest(ctx, http.MethodGet, path, nil, nil)
	if err != nil {
		return err
	}
	httpReq.Header.Set("Accept", "text/event-stream")
	if lastEventID != "" {
		httpReq.Header.Set("Last-Event-ID", lastEventID)
	}

	resp, err := c.sseClient.Do(httpReq)
	if err != nil {
		return fmt.Errorf("open sse stream: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return decodeAPIError(resp)
	}

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	var dataLines []string

	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if len(dataLines) > 0 {
				raw := strings.Join(dataLines, "\n")
				dataLines = dataLines[:0]
				var evt CloudEvent
				if err := json.Unmarshal([]byte(raw), &evt); err != nil {
					return fmt.Errorf("decode cloud event: %w", err)
				}
				if onEvent != nil && !onEvent(evt) {
					return nil
				}
			}
			continue
		}
		if payload, ok := strings.CutPrefix(line, "data:"); ok {
			dataLines = append(dataLines, strings.TrimSpace(payload))
		}
	}
	if err := scanner.Err(); err != nil && !errors.Is(err, context.Canceled) {
		return fmt.Errorf("read sse stream: %w", err)
	}
	return nil
}

// GraphQL executes a GraphQL request against the worker pool GraphQL endpoint.
func (c *Client) GraphQL(ctx context.Context, req *GraphQLRequest) (*GraphQLResponse, error) {
	var out GraphQLResponse
	if _, err := c.doJSON(ctx, http.MethodPost, GraphQLRoute, nil, req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// StreamArrowBatches streams custom length-prefixed hit batches.
func (c *Client) StreamArrowBatches(ctx context.Context, req *QueryRequest, onBatch func(hits []FusedHit) bool) (http.Header, error) {
	rawBody, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("marshal stream request: %w", err)
	}
	var headers map[string]string
	if req != nil && req.ZedToken != "" {
		headers = map[string]string{HeaderZedToken: req.ZedToken}
	}
	httpReq, err := c.newRequest(ctx, http.MethodPost, StreamRoute, headers, bytes.NewReader(rawBody))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", HeaderArrowBatchFormat)

	resp, err := c.sseClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("open arrow batch stream: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.Header, decodeAPIError(resp)
	}

	var hdr [8]byte
	for {
		if _, err := io.ReadFull(resp.Body, hdr[:]); err != nil {
			if errors.Is(err, io.EOF) {
				return resp.Header, nil
			}
			return resp.Header, fmt.Errorf("read arrow batch frame header: %w", err)
		}
		if string(hdr[0:4]) != ArrowBatchMagic {
			return resp.Header, fmt.Errorf("invalid arrow batch frame magic %q", string(hdr[0:4]))
		}
		frameLen := binary.BigEndian.Uint32(hdr[4:8])
		if frameLen == 0 {
			return resp.Header, nil
		}
		if int64(frameLen) > MaxPayloadBytes {
			return resp.Header, fmt.Errorf("arrow batch frame length %d exceeds max %d", frameLen, MaxPayloadBytes)
		}
		payload := make([]byte, frameLen)
		if _, err := io.ReadFull(resp.Body, payload); err != nil {
			return resp.Header, fmt.Errorf("read arrow batch frame payload: %w", err)
		}
		var hits []FusedHit
		if err := json.Unmarshal(payload, &hits); err != nil {
			return resp.Header, fmt.Errorf("unmarshal arrow batch hits: %w", err)
		}
		if onBatch != nil && !onBatch(hits) {
			return resp.Header, nil
		}
	}
}

// IndexBatch indexes a batch of documents into the caller's tenant shards.
func (c *Client) IndexBatch(ctx context.Context, docs []IndexedDocument) (int, error) {
	req := IndexBatchRequest{
		SchemaVersion: SchemaVersionV2,
		Documents:     docs,
	}
	var out struct {
		Indexed      int `json:"indexed"`
		IndexedCount int `json:"indexed_count"`
	}
	if _, err := c.doJSON(ctx, http.MethodPost, IndexRoute, nil, req, &out); err != nil {
		return 0, err
	}
	if out.IndexedCount > 0 {
		return out.IndexedCount, nil
	}
	return out.Indexed, nil
}

// GetPoolStats retrieves live tenant-scoped worker pool isolation statistics.
func (c *Client) GetPoolStats(ctx context.Context) (*PoolStats, error) {
	var out PoolStats
	if _, err := c.doJSON(ctx, http.MethodGet, PoolsStatsRoute, nil, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) doJSON(ctx context.Context, method, path string, extraHeaders map[string]string, reqBody, out any) (http.Header, error) {
	var bodyReader io.Reader
	if reqBody != nil {
		raw, err := json.Marshal(reqBody)
		if err != nil {
			return nil, fmt.Errorf("marshal request body: %w", err)
		}
		bodyReader = bytes.NewReader(raw)
	}

	httpReq, err := c.newRequest(ctx, method, path, extraHeaders, bodyReader)
	if err != nil {
		return nil, err
	}
	if reqBody != nil {
		httpReq.Header.Set("Content-Type", "application/json")
	}
	httpReq.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("execute http request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.Header, decodeAPIError(resp)
	}
	if out != nil {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			return resp.Header, fmt.Errorf("decode response body: %w", err)
		}
	}
	return resp.Header, nil
}

func (c *Client) newRequest(ctx context.Context, method, path string, extraHeaders map[string]string, body io.Reader) (*http.Request, error) {
	httpReq, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, body)
	if err != nil {
		return nil, fmt.Errorf("build http request: %w", err)
	}
	if c.bearerToken != "" {
		httpReq.Header.Set("Authorization", "Bearer "+c.bearerToken)
	}
	if c.tenantID != "" {
		httpReq.Header.Set(HeaderTenantID, c.tenantID)
	}
	for k, v := range extraHeaders {
		if v != "" {
			httpReq.Header.Set(k, v)
		}
	}
	return httpReq, nil
}

func decodeAPIError(resp *http.Response) error {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var env ErrorEnvelope
	if err := json.Unmarshal(raw, &env); err != nil || env.Message == "" {
		env.Message = strings.TrimSpace(string(raw))
		if env.Message == "" {
			env.Message = http.StatusText(resp.StatusCode)
		}
	}
	return &APIError{
		StatusCode: resp.StatusCode,
		Envelope:   env,
	}
}
