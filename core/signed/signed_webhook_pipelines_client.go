package signed

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ClientOption configures a [Client] instance created by [NewClient].
type ClientOption func(*Client)

// ClientError represents an HTTP or protocol error returned by the signed
// webhook pipelines API.
type ClientError struct {
	StatusCode int
	Envelope   ErrorEnvelope
	RetryAfter string
	Err        error
}

// SnapshotResponse holds the compacted snapshot, catch-up deltas, and top-level
// consistency metadata returned by [Client.GetSnapshot].
type SnapshotResponse struct {
	PipelineID    string             `json:"pipeline_id,omitempty"`
	TenantID      string             `json:"tenant_id,omitempty"`
	Snapshot      *CompactedSnapshot `json:"snapshot,omitempty"`
	Deltas        []StateDelta       `json:"deltas,omitempty"`
	Lamport       uint64             `json:"lamport"`
	Status        PipelineStatus     `json:"status"`
	AuditChecksum string             `json:"audit_checksum"`
}

// Client is a production Go SDK client for the Signed Webhook Pipelines v2
// REST Snapshot API and RFC 6455 binary WebSocket stream.
type Client struct {
	baseURL     string
	tenantID    string
	bearerToken string
	role        string
	httpClient  *http.Client
}

// WSSession represents an active RFC 6455 binary WebSocket session bound to a
// signed webhook pipeline stream.
type WSSession struct {
	conn       net.Conn
	reader     *bufio.Reader
	pipelineID string
	tenantID   string
	writeMu    sync.Mutex
	closeOnce  sync.Once
}

const (
	defaultClientTimeout = 30 * time.Second
	defaultWSDialTimeout = 10 * time.Second
	wsKeyNonceBytes      = 16
	pipelinesBasePath    = "/api/v2/gootrjberg/signed-webhook-pipelines"
)

var (
	// ErrWSHandshakeFailed signals an invalid or rejected RFC 6455 upgrade.
	ErrWSHandshakeFailed = errors.New("websocket handshake failed")

	// ErrWSProtocolViolation signals an unexpected WebSocket frame or payload.
	ErrWSProtocolViolation = errors.New("websocket protocol violation")
)

// Error returns a human-readable summary of the API error.
func (e *ClientError) Error() string {
	if e == nil {
		return ""
	}
	if e.Envelope.Code != "" && e.Envelope.Message != "" {
		return fmt.Sprintf("signed webhook pipelines API status %d (%s): %s", e.StatusCode, e.Envelope.Code, e.Envelope.Message)
	}
	if e.Envelope.Message != "" {
		return fmt.Sprintf("signed webhook pipelines API status %d: %s", e.StatusCode, e.Envelope.Message)
	}
	if e.Err != nil {
		return fmt.Sprintf("signed webhook pipelines API status %d: %v", e.StatusCode, e.Err)
	}
	return fmt.Sprintf("signed webhook pipelines API status %d", e.StatusCode)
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

// WithHTTPClient configures a custom [http.Client] for REST requests and TLS
// configuration reuse.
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

// Submit creates or replays a signed webhook pipeline using idempotencyKey.
// Both HTTP 200 OK (idempotent replay or sync completion) and HTTP 202 Accepted
// responses are decoded into a [StateRecord].
func (c *Client) Submit(ctx context.Context, idempotencyKey string, req *PipelineRequest) (*StateRecord, error) {
	if c == nil {
		return nil, fmt.Errorf("client is nil: %w", ErrInvalidSchema)
	}
	if err := ValidateTenantID(c.tenantID); err != nil {
		return nil, err
	}
	if err := ValidateIdempotencyKey(idempotencyKey); err != nil {
		return nil, err
	}
	if req == nil {
		return nil, fmt.Errorf("pipeline request is nil: %w", ErrInvalidSchema)
	}

	payload, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("marshal pipeline request: %w", err)
	}

	endpoint := c.baseURL + pipelinesBasePath
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("build submit request: %w", err)
	}
	c.applyCommonHeaders(httpReq.Header)
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Idempotency-Key", idempotencyKey)

	resp, err := c.httpClient.Do(httpReq) // #nosec G704 -- baseURL is configured by the SDK caller.
	if err != nil {
		return nil, fmt.Errorf("execute submit request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := readBoundedBody(resp.Body, MaxPayloadBytes)
	if err != nil {
		return nil, fmt.Errorf("read submit response: %w", err)
	}

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusAccepted {
		return nil, parseClientError(resp.StatusCode, resp.Header, body)
	}

	var wrapped pipelineCreateResponse
	if err := json.Unmarshal(body, &wrapped); err == nil && wrapped.Record != nil {
		return wrapped.Record, nil
	}

	var direct StateRecord
	if err := json.Unmarshal(body, &direct); err != nil {
		return nil, fmt.Errorf("decode submit response: %w", err)
	}
	return &direct, nil
}

// GetPipeline retrieves the authoritative [StateRecord] for pipelineID.
func (c *Client) GetPipeline(ctx context.Context, pipelineID string) (*StateRecord, error) {
	if c == nil {
		return nil, fmt.Errorf("client is nil: %w", ErrInvalidSchema)
	}
	if err := ValidateTenantID(c.tenantID); err != nil {
		return nil, err
	}
	if err := ValidateSafeIdentifier("pipeline_id", pipelineID, MaxPipelineNameLen); err != nil {
		return nil, err
	}

	endpoint := c.baseURL + pipelinesBasePath + "/" + url.PathEscape(pipelineID)
	body, err := c.doGet(ctx, endpoint)
	if err != nil {
		return nil, err
	}

	var rec StateRecord
	if err := json.Unmarshal(body, &rec); err != nil {
		return nil, fmt.Errorf("decode pipeline record: %w", err)
	}
	return &rec, nil
}

// GetSnapshot retrieves the compacted snapshot and catch-up deltas recorded
// after sinceLamport for pipelineID.
func (c *Client) GetSnapshot(ctx context.Context, pipelineID string, sinceLamport uint64) (*SnapshotResponse, error) {
	if c == nil {
		return nil, fmt.Errorf("client is nil: %w", ErrInvalidSchema)
	}
	if err := ValidateTenantID(c.tenantID); err != nil {
		return nil, err
	}
	if err := ValidateSafeIdentifier("pipeline_id", pipelineID, MaxPipelineNameLen); err != nil {
		return nil, err
	}

	endpoint := fmt.Sprintf("%s%s/%s/snapshot?since_lamport=%d",
		c.baseURL, pipelinesBasePath, url.PathEscape(pipelineID), sinceLamport)
	body, err := c.doGet(ctx, endpoint)
	if err != nil {
		return nil, err
	}

	var snapResp SnapshotResponse
	if err := json.Unmarshal(body, &snapResp); err != nil {
		return nil, fmt.Errorf("decode snapshot response: %w", err)
	}

	snapResp.AuditChecksum = strings.TrimSpace(snapResp.AuditChecksum)
	if snapResp.Snapshot != nil {
		if snapResp.Lamport == 0 {
			snapResp.Lamport = snapResp.Snapshot.Lamport
		}
		if snapResp.Status == "" {
			snapResp.Status = snapResp.Snapshot.Status
		}
		if snapResp.AuditChecksum == "" {
			snapResp.AuditChecksum = snapResp.Snapshot.SnapshotSHA256
		}
	}
	if len(snapResp.Deltas) > 0 {
		last := snapResp.Deltas[len(snapResp.Deltas)-1]
		if last.Lamport > snapResp.Lamport {
			snapResp.Lamport = last.Lamport
		}
		if snapResp.Status == "" {
			snapResp.Status = last.To
		}
		if snapResp.AuditChecksum == "" {
			snapResp.AuditChecksum = last.Checksum
		}
	}

	return &snapResp, nil
}

// GetDeltas retrieves ordered [StateDelta] entries recorded after sinceLamport
// for pipelineID.
func (c *Client) GetDeltas(ctx context.Context, pipelineID string, sinceLamport uint64) ([]StateDelta, error) {
	if c == nil {
		return nil, fmt.Errorf("client is nil: %w", ErrInvalidSchema)
	}
	if err := ValidateTenantID(c.tenantID); err != nil {
		return nil, err
	}
	if err := ValidateSafeIdentifier("pipeline_id", pipelineID, MaxPipelineNameLen); err != nil {
		return nil, err
	}

	endpoint := fmt.Sprintf("%s%s/%s/deltas?since_lamport=%d",
		c.baseURL, pipelinesBasePath, url.PathEscape(pipelineID), sinceLamport)
	body, err := c.doGet(ctx, endpoint)
	if err != nil {
		return nil, err
	}

	trimmed := bytes.TrimSpace(body)
	if len(trimmed) > 0 && trimmed[0] == '[' {
		var direct []StateDelta
		if err := json.Unmarshal(trimmed, &direct); err != nil {
			return nil, fmt.Errorf("decode deltas array: %w", err)
		}
		return direct, nil
	}

	var wrapped deltasResponse
	if err := json.Unmarshal(trimmed, &wrapped); err != nil {
		return nil, fmt.Errorf("decode deltas response: %w", err)
	}
	if wrapped.Deltas == nil {
		return []StateDelta{}, nil
	}
	return wrapped.Deltas, nil
}

// ConnectWS establishes a pure-Go RFC 6455 binary WebSocket session for
// pipelineID starting from sinceLamport.
func (c *Client) ConnectWS(ctx context.Context, pipelineID string, sinceLamport uint64) (*WSSession, error) {
	if c == nil {
		return nil, fmt.Errorf("client is nil: %w", ErrInvalidSchema)
	}
	if err := ValidateTenantID(c.tenantID); err != nil {
		return nil, err
	}
	if err := ValidateSafeIdentifier("pipeline_id", pipelineID, MaxPipelineNameLen); err != nil {
		return nil, err
	}

	parsed, err := url.Parse(c.baseURL)
	if err != nil {
		return nil, fmt.Errorf("parse baseURL: %w", err)
	}

	scheme := strings.ToLower(parsed.Scheme)
	var useTLS bool
	switch scheme {
	case "http", "ws":
	case "https", "wss":
		useTLS = true
	default:
		return nil, fmt.Errorf("unsupported scheme %q for websocket connection: %w", parsed.Scheme, ErrWSHandshakeFailed)
	}

	hostHeader := parsed.Host
	if hostHeader == "" {
		return nil, fmt.Errorf("baseURL missing host: %w", ErrWSHandshakeFailed)
	}
	dialAddr := hostHeader
	if _, _, splitErr := net.SplitHostPort(dialAddr); splitErr != nil {
		if useTLS {
			dialAddr = net.JoinHostPort(parsed.Hostname(), "443")
		} else {
			dialAddr = net.JoinHostPort(parsed.Hostname(), "80")
		}
	}

	conn, err := c.dialWSConn(ctx, dialAddr, parsed.Hostname(), useTLS)
	if err != nil {
		return nil, err
	}

	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	} else {
		_ = conn.SetDeadline(time.Now().Add(defaultWSDialTimeout))
	}

	wsKey, err := generateWSClientKey()
	if err != nil {
		_ = conn.Close()
		return nil, err
	}

	basePath := strings.TrimRight(parsed.Path, "/")
	reqURI := fmt.Sprintf("%s%s/%s/ws?since_lamport=%d",
		basePath, pipelinesBasePath, url.PathEscape(pipelineID), sinceLamport)

	var reqBuf strings.Builder
	reqBuf.WriteString("GET ")
	reqBuf.WriteString(reqURI)
	reqBuf.WriteString(" HTTP/1.1\r\n")
	reqBuf.WriteString("Host: ")
	reqBuf.WriteString(hostHeader)
	reqBuf.WriteString("\r\n")
	reqBuf.WriteString("Upgrade: websocket\r\n")
	reqBuf.WriteString("Connection: Upgrade\r\n")
	reqBuf.WriteString("Sec-WebSocket-Key: ")
	reqBuf.WriteString(wsKey)
	reqBuf.WriteString("\r\n")
	reqBuf.WriteString("Sec-WebSocket-Version: 13\r\n")
	reqBuf.WriteString("X-Tenant-ID: ")
	reqBuf.WriteString(c.tenantID)
	reqBuf.WriteString("\r\n")
	if c.bearerToken != "" {
		reqBuf.WriteString("Authorization: Bearer ")
		reqBuf.WriteString(c.bearerToken)
		reqBuf.WriteString("\r\n")
	}
	if c.role != "" {
		reqBuf.WriteString("X-Tenant-Role: ")
		reqBuf.WriteString(c.role)
		reqBuf.WriteString("\r\n")
	}
	reqBuf.WriteString("\r\n")

	if _, err := io.WriteString(conn, reqBuf.String()); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("write websocket handshake: %w", err)
	}

	reader := bufio.NewReader(conn)
	dummyReq, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+hostHeader+reqURI, nil)
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("build websocket upgrade request: %w", err)
	}

	resp, err := http.ReadResponse(reader, dummyReq)
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("read websocket handshake response: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusSwitchingProtocols {
		body, _ := readBoundedBody(resp.Body, MaxPayloadBytes)
		_ = conn.Close()
		return nil, parseClientError(resp.StatusCode, resp.Header, body)
	}

	if !strings.EqualFold(strings.TrimSpace(resp.Header.Get("Upgrade")), "websocket") {
		_ = conn.Close()
		return nil, fmt.Errorf("missing websocket Upgrade header: %w", ErrWSHandshakeFailed)
	}

	if !headerContainsToken(resp.Header.Values("Connection"), "upgrade") {
		_ = conn.Close()
		return nil, fmt.Errorf("missing Connection upgrade token: %w", ErrWSHandshakeFailed)
	}

	expectedAccept := computeWSAcceptKey(wsKey)
	actualAccept := strings.TrimSpace(resp.Header.Get("Sec-WebSocket-Accept"))
	if actualAccept != expectedAccept {
		_ = conn.Close()
		return nil, fmt.Errorf("invalid Sec-WebSocket-Accept header: %w", ErrWSHandshakeFailed)
	}

	_ = conn.SetDeadline(time.Time{})

	return &WSSession{
		conn:       conn,
		reader:     reader,
		pipelineID: pipelineID,
		tenantID:   c.tenantID,
	}, nil
}

// Recv reads the next binary [WSMessage] from the WebSocket session, replying
// automatically to server Ping control frames.
func (s *WSSession) Recv(ctx context.Context) (*WSMessage, error) {
	if s == nil || s.conn == nil || s.reader == nil {
		return nil, fmt.Errorf("websocket session is not connected: %w", ErrWSProtocolViolation)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if deadline, ok := ctx.Deadline(); ok {
		_ = s.conn.SetReadDeadline(deadline)
	} else {
		_ = s.conn.SetReadDeadline(time.Time{})
	}

	done := make(chan struct{})
	if ctx.Done() != nil {
		go func() {
			select {
			case <-ctx.Done():
				_ = s.conn.SetReadDeadline(time.Now())
			case <-done:
			}
		}()
	}
	defer close(done)

	for {
		opcode, payload, err := ReadWSFrame(s.reader, MaxWSFrameBytes, false)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
			return nil, err
		}

		switch opcode {
		case WSOpcodePing:
			pongPayload := payload
			if len(pongPayload) > wsFrameMaxControlPayload {
				pongPayload = pongPayload[:wsFrameMaxControlPayload]
			}
			s.writeMu.Lock()
			_ = s.conn.SetWriteDeadline(time.Now().Add(defaultWSWriteTimeout))
			_ = writeWSFrame(s.conn, WSOpcodePong, pongPayload, true)
			s.writeMu.Unlock()
		case WSOpcodePong:
			continue
		case WSOpcodeClose:
			_ = s.Close()
			return nil, io.EOF
		case WSOpcodeBinary:
			var msg WSMessage
			if err := json.Unmarshal(payload, &msg); err != nil {
				return nil, fmt.Errorf("decode websocket message: %w", err)
			}
			return &msg, nil
		default:
			return nil, fmt.Errorf("unexpected websocket opcode 0x%x: %w", opcode, ErrWSProtocolViolation)
		}
	}
}

// RequestSync sends a masked RFC 6455 binary sync_request frame asking the
// server to stream a snapshot and catch-up deltas since sinceLamport.
func (s *WSSession) RequestSync(sinceLamport uint64) error {
	if s == nil || s.conn == nil {
		return fmt.Errorf("websocket session is not connected: %w", ErrWSProtocolViolation)
	}

	msg := WSMessage{
		Kind:         "sync_request",
		PipelineID:   s.pipelineID,
		TenantID:     s.tenantID,
		SinceLamport: sinceLamport,
	}
	payload, err := json.Marshal(msg)
	if err != nil {
		return fmt.Errorf("marshal sync request: %w", err)
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	_ = s.conn.SetWriteDeadline(time.Now().Add(defaultWSWriteTimeout))
	if err := WriteWSBinaryFrame(s.conn, payload, true); err != nil {
		return fmt.Errorf("write sync request frame: %w", err)
	}
	return nil
}

// Close sends a masked RFC 6455 close control frame and closes the underlying
// network connection.
func (s *WSSession) Close() error {
	if s == nil || s.conn == nil {
		return nil
	}

	var closeErr error
	s.closeOnce.Do(func() {
		s.writeMu.Lock()
		_ = s.conn.SetWriteDeadline(time.Now().Add(defaultWSWriteTimeout))
		_ = writeWSFrame(s.conn, WSOpcodeClose, nil, true)
		s.writeMu.Unlock()
		closeErr = s.conn.Close()
	})
	return closeErr
}

// VerifyWebhookRequest validates the HMAC-SHA256 signature headers on an
// incoming signed webhook HTTP request using signer at time now.
func VerifyWebhookRequest(signer *HMACSigner, headers http.Header, body []byte, now time.Time) error {
	if signer == nil {
		return fmt.Errorf("hmac signer is nil: %w", ErrInvalidSignature)
	}
	if headers == nil {
		return fmt.Errorf("webhook headers are nil: %w", ErrInvalidSignature)
	}

	signature := strings.TrimSpace(headers.Get(SignatureHeader))
	if signature == "" {
		return fmt.Errorf("missing %s header: %w", SignatureHeader, ErrInvalidSignature)
	}

	rawTimestamp := strings.TrimSpace(headers.Get(TimestampHeader))
	if rawTimestamp == "" {
		return fmt.Errorf("missing %s header: %w", TimestampHeader, ErrInvalidSignature)
	}
	timestamp, err := strconv.ParseInt(rawTimestamp, 10, 64)
	if err != nil {
		return fmt.Errorf("invalid %s header: %w", TimestampHeader, ErrInvalidSignature)
	}

	keyID := strings.TrimSpace(headers.Get(KeyIDHeader))
	if keyID == "" {
		return fmt.Errorf("missing %s header: %w", KeyIDHeader, ErrUnknownSigningKey)
	}

	return signer.Verify(keyID, timestamp, body, signature, now)
}

func (c *Client) doGet(ctx context.Context, endpoint string) ([]byte, error) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("build GET request: %w", err)
	}
	c.applyCommonHeaders(httpReq.Header)

	resp, err := c.httpClient.Do(httpReq) // #nosec G704 -- baseURL is configured by the SDK caller.
	if err != nil {
		return nil, fmt.Errorf("execute GET request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := readBoundedBody(resp.Body, MaxPayloadBytes)
	if err != nil {
		return nil, fmt.Errorf("read GET response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		return nil, parseClientError(resp.StatusCode, resp.Header, body)
	}
	return body, nil
}

func (c *Client) applyCommonHeaders(h http.Header) {
	h.Set("X-Tenant-ID", c.tenantID)
	if c.bearerToken != "" {
		h.Set("Authorization", "Bearer "+c.bearerToken)
	}
	if c.role != "" {
		h.Set("X-Tenant-Role", c.role)
	}
}

func (c *Client) dialWSConn(ctx context.Context, dialAddr, serverName string, useTLS bool) (net.Conn, error) {
	dialer := &net.Dialer{Timeout: defaultWSDialTimeout}
	if !useTLS {
		conn, err := dialer.DialContext(ctx, "tcp", dialAddr)
		if err != nil {
			return nil, fmt.Errorf("dial websocket endpoint: %w", err)
		}
		return conn, nil
	}

	tlsCfg := &tls.Config{
		MinVersion: tls.VersionTLS12,
		ServerName: serverName,
	}
	if c.httpClient != nil {
		if tr, ok := c.httpClient.Transport.(*http.Transport); ok && tr.TLSClientConfig != nil {
			tlsCfg = tr.TLSClientConfig.Clone()
			if tlsCfg.ServerName == "" {
				tlsCfg.ServerName = serverName
			}
			if tlsCfg.MinVersion == 0 {
				tlsCfg.MinVersion = tls.VersionTLS12
			}
		}
	}

	tlsDialer := &tls.Dialer{
		NetDialer: dialer,
		Config:    tlsCfg,
	}
	conn, err := tlsDialer.DialContext(ctx, "tcp", dialAddr)
	if err != nil {
		return nil, fmt.Errorf("dial tls websocket endpoint: %w", err)
	}
	return conn, nil
}

func generateWSClientKey() (string, error) {
	var nonce [wsKeyNonceBytes]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", fmt.Errorf("generate websocket handshake key: %w", err)
	}
	return base64.StdEncoding.EncodeToString(nonce[:]), nil
}

func headerContainsToken(values []string, target string) bool {
	for _, val := range values {
		for tok := range strings.SplitSeq(val, ",") {
			if strings.EqualFold(strings.TrimSpace(tok), target) {
				return true
			}
		}
	}
	return false
}

func readBoundedBody(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("response body exceeds maximum size of %d bytes: %w", limit, ErrInvalidSchema)
	}
	return data, nil
}

func parseClientError(statusCode int, headers http.Header, body []byte) *ClientError {
	ce := &ClientError{
		StatusCode: statusCode,
		RetryAfter: strings.TrimSpace(headers.Get("Retry-After")),
	}
	if len(bytes.TrimSpace(body)) > 0 {
		_ = json.Unmarshal(body, &ce.Envelope)
	}
	ce.Err = mapStatusToSentinel(statusCode, ce.Envelope.Code)
	return ce
}

func mapStatusToSentinel(statusCode int, code string) error {
	switch code {
	case ErrorCodeSSRFBlocked:
		return ErrSSRFBlocked
	case ErrorCodeConflict:
		return ErrIdempotencyConflict
	case ErrorCodeBackpressure:
		return ErrBackpressureSaturated
	case ErrorCodeUnauthorized:
		return ErrUnauthorized
	case ErrorCodeForbidden:
		return ErrForbidden
	case ErrorCodeNotFound:
		return ErrNotFound
	case ErrorCodeValidationFailed:
		return ErrInvalidSchema
	}

	switch statusCode {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity:
		return ErrInvalidSchema
	case http.StatusUnauthorized:
		return ErrUnauthorized
	case http.StatusForbidden:
		return ErrForbidden
	case http.StatusNotFound:
		return ErrNotFound
	case http.StatusConflict:
		return ErrIdempotencyConflict
	case http.StatusTooManyRequests:
		return ErrBackpressureSaturated
	case http.StatusServiceUnavailable:
		return ErrCircuitOpen
	default:
		return nil
	}
}
