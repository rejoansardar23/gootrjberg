package worker

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// Flight uses the REST job ID as the ticket. A trusted local proxy can
// terminate TLS before forwarding authenticated DoGet calls over loopback.
// The existing /stream endpoint retains its own framing for older clients.
const flightService = "arrow.flight.protocol.FlightService"

type flightEndpoint struct {
	server *grpc.Server
	addr   string
}

// These are the wire fields of FlightData in Apache Arrow's Flight.proto.
// grpc-go supports both the V1 proto message interface and generated V2 types.
type flightData struct {
	Header []byte `protobuf:"bytes,2,opt,name=data_header,json=dataHeader,proto3"`
	Body   []byte `protobuf:"bytes,1000,opt,name=data_body,json=dataBody,proto3"`
}

func (f *flightData) Reset()       { *f = flightData{} }
func (*flightData) String() string { return "FlightData" }
func (*flightData) ProtoMessage()  {}

func startFlight(addr string, s *Service) (*flightEndpoint, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil || !net.ParseIP(host).IsLoopback() || s == nil || s.auth.Mode == AuthModePermissiveDev {
		return nil, errors.New("worker Flight requires a loopback address and authenticated worker service")
	}
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("listen for Flight: %w", err)
	}
	server := grpc.NewServer(grpc.MaxRecvMsgSize(4096))
	server.RegisterService(&grpc.ServiceDesc{ServiceName: flightService, HandlerType: (*interface{ doGet(grpc.ServerStream) error })(nil), Streams: []grpc.StreamDesc{{
		StreamName: "DoGet", ServerStreams: true, Handler: func(_ any, stream grpc.ServerStream) error { return s.doGet(stream) },
	}}}, s)
	go func() { _ = server.Serve(listener) }()
	return &flightEndpoint{server: server, addr: listener.Addr().String()}, nil
}

func (s *Service) doGet(stream grpc.ServerStream) error {
	ctx := stream.Context()
	req := (&http.Request{Header: make(http.Header)}).WithContext(ctx)
	for _, key := range []string{"authorization", "x-tenant-id"} {
		if vals := metadata.ValueFromIncomingContext(ctx, key); len(vals) == 1 {
			req.Header.Set(key, vals[0])
		}
	}
	tenant, err := s.auth.Authenticate(req)
	if err != nil {
		return status.Error(codes.Unauthenticated, "invalid Flight credentials")
	}
	// Ticket and BytesValue both carry a single length-delimited field 1.
	var ticket wrapperspb.BytesValue
	if err := stream.RecvMsg(&ticket); err != nil || ValidateSafeIdentifier(string(ticket.Value)) != nil {
		return status.Error(codes.InvalidArgument, "invalid query ticket")
	}
	rec, err := s.store.Get(string(ticket.Value))
	if err != nil || rec.TenantID != tenant {
		return status.Error(codes.PermissionDenied, "query unavailable")
	}
	if rec.Result == nil || !IsTerminalStatus(rec.Status) {
		return status.Error(codes.FailedPrecondition, "query result is not ready")
	}
	if err := VerifyAuditChain(rec); err != nil {
		return status.Error(codes.DataLoss, "invalid query audit chain")
	}
	if err := stream.SendMsg(&flightData{Header: flightSchema()}); err != nil {
		return fmt.Errorf("send Flight schema: %w", err)
	}
	hits := rec.Result.Hits
	for len(hits) > 0 {
		n := min(len(hits), arrowBatchSize)
		batch, err := flightBatch(hits[:n])
		if err != nil {
			return status.Error(codes.Internal, "invalid result batch")
		}
		if err := stream.SendMsg(batch); err != nil {
			return fmt.Errorf("send Flight batch: %w", err)
		}
		hits = hits[n:]
	}
	return nil
}

// Arrow IPC V5 metadata for a fixed, non-null Utf8 column named hit_json.
// The schema and RecordBatch layouts follow format/{Message,Schema}.fbs.
// Offsets in each FlatBuffer table point forward from the offset's slot.
// Struct vectors and the body buffers start at aligned 8-byte boundaries.
type ipcHeader []byte

func (h ipcHeader) u16(at int, v uint16) { binary.LittleEndian.PutUint16(h[at:], v) }
func (h ipcHeader) u32(at int, v uint32) { binary.LittleEndian.PutUint32(h[at:], v) }
func (h ipcHeader) u64(at int, v uint64) { binary.LittleEndian.PutUint64(h[at:], v) }
func (h ipcHeader) table(vtable, object, size int, fields ...uint16) {
	h.u16(vtable, uint16(4+2*len(fields))) //nolint:gosec // fixed schema below
	h.u16(vtable+2, uint16(size))          //nolint:gosec // fixed metadata sizes
	for i, off := range fields {
		h.u16(vtable+4+2*i, off)
	}
	h.u32(object, uint32(object-vtable)) //nolint:gosec // offsets within a 160-byte message
}

func flightMessage(size int, kind byte, payload uint32, bodySize uint64) ipcHeader {
	h := make(ipcHeader, size)
	h.u32(0, 16)
	h.table(4, 16, 24, 4, 6, 8, 16)
	h.u16(20, 4) // MetadataVersion.V5
	h[22] = kind
	h.u32(24, payload-24)
	h.u64(32, bodySize)
	return h
}

func flightSchema() ipcHeader {
	h := flightMessage(128, 1, 48, 0)
	h.table(40, 48, 8, 0, 4) // Schema, little endian
	h.u32(52, 4)
	h.u32(56, 1) // fields
	h.u32(60, 20)
	h.table(64, 80, 20, 4, 0, 8, 12, 0, 16) // Field
	h.u32(84, 16)
	h[88] = 5 // Type.Utf8
	h.u32(92, 28)
	h.u32(96, 28)
	h.u32(100, 8)
	copy(h[104:], "hit_json")
	h.table(116, 120, 4) // Utf8
	h.u32(124, 0)        // no children
	return h
}

func flightBatch(hits []FusedHit) (*flightData, error) {
	offsets := 4 * (len(hits) + 1)
	start := (offsets + 7) &^ 7
	body := make(ipcHeader, start)
	for i, hit := range hits {
		raw, err := json.Marshal(hit)
		if err != nil {
			return nil, fmt.Errorf("encode Flight row: %w", err)
		}
		body = append(body, raw...)
		body.u32(4*(i+1), uint32(len(body)-start)) //nolint:gosec // bounded result page
	}
	length := uint64(len(body[start:]))
	body = append(body, make([]byte, (-len(body))&7)...)
	h := flightMessage(160, 3, 56, uint64(len(body)))
	h.table(40, 56, 24, 8, 16, 20) // RecordBatch
	h.u64(64, uint64(len(hits)))
	h.u32(72, 12)
	h.u32(76, 32)
	h.u32(84, 1)
	h.u64(88, uint64(len(hits))) // single FieldNode, no nulls
	h.u32(108, 3)                // empty validity bitmap, offsets and values
	h.u64(136, uint64(offsets))
	h.u64(144, uint64(len(body[:start])))
	h.u64(152, length)
	return &flightData{Header: h, Body: body}, nil
}
