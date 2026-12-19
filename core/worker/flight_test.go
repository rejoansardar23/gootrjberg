package worker

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

func TestFlightTicketAndTenantIsolation(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	auth, err := NewAuthPolicy(AuthModeLocalRBAC, "tenant-a=alpha,tenant-b=beta", "", "")
	if err != nil {
		t.Fatal(err)
	}
	svc, err := NewService(ServiceConfig{Auth: auth, SpillDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	module := &Module{service: svc, flightAddr: "127.0.0.1:0"}
	if err := module.Start(); err != nil {
		t.Fatal(err)
	}
	defer module.Stop(ctx)
	if _, err := startFlight("0.0.0.0:0", svc); err == nil {
		t.Fatal("public plaintext Flight listener")
	}
	srv := newTestEchoServer(t, svc)
	client := NewClient(srv.URL, "alpha", "tenant-a", srv.Client())
	if _, err := client.IndexBatch(ctx, []IndexedDocument{{ExternalID: "invoice", SourcePool: "chromium", Status: "ready"}}); err != nil {
		t.Fatal(err)
	}
	response, _, err := client.Query(ctx, "flight-query", &QueryRequest{SchemaVersion: SchemaVersionV2, Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	conn, err := grpc.NewClient(module.flight.addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	open := func(token, id string) grpc.ClientStream {
		callCtx := metadata.NewOutgoingContext(ctx, metadata.Pairs("authorization", "Bearer "+token))
		stream, err := conn.NewStream(callCtx, &grpc.StreamDesc{ServerStreams: true}, "/arrow.flight.protocol.FlightService/DoGet")
		if err != nil {
			t.Fatal(err)
		}
		if err := stream.SendMsg(wrapperspb.Bytes([]byte(id))); err != nil {
			t.Fatal(err)
		}
		if err := stream.CloseSend(); err != nil {
			t.Fatal(err)
		}
		return stream
	}
	job := response.Record.ID
	for _, tc := range []struct {
		token, id string
		want      codes.Code
	}{{"wrong", job, codes.Unauthenticated}, {"beta", job, codes.PermissionDenied}, {"alpha", "../x", codes.InvalidArgument}} {
		if got := status.Code(open(tc.token, tc.id).RecvMsg(&flightData{})); got != tc.want {
			t.Fatalf("got %v, want %v", got, tc.want)
		}
	}
	stream := open("alpha", job)
	// Walk the FlatBuffers by offsets, independently of the encoder layout.
	read := binary.LittleEndian.Uint32
	field := func(data []byte, obj, index int) int {
		vtable := obj - int(read(data[obj:]))
		return obj + int(binary.LittleEndian.Uint16(data[vtable+4+2*index:]))
	}
	deref := func(data []byte, pos int) int { return pos + int(read(data[pos:])) }
	next := func(kind byte) ([]byte, []byte, int) {
		var msg flightData
		if err := stream.RecvMsg(&msg); err != nil {
			t.Fatal(err)
		}
		h := msg.Header
		obj := deref(h, 0)
		if h[field(h, obj, 1)] != kind || int(binary.LittleEndian.Uint64(h[field(h, obj, 3):])) != len(msg.Body) {
			t.Fatal("invalid IPC message")
		}
		return h, msg.Body, deref(h, field(h, obj, 2))
	}
	h, _, schema := next(1)
	fields := deref(h, field(h, schema, 1))
	col := deref(h, fields+4)
	name := deref(h, field(h, col, 0))
	if read(h[fields:]) != 1 || h[field(h, col, 2)] != 5 || string(h[name+4:name+4+int(read(h[name:]))]) != "hit_json" {
		t.Fatal("expected one UTF-8 column")
	}
	h, body, batch := next(3)
	buffers := deref(h, field(h, batch, 2))
	if read(h[buffers:]) != 3 || read(h[field(h, batch, 0):]) != 1 {
		t.Fatal("bad row or buffer count")
	}
	start := int(binary.LittleEndian.Uint64(h[buffers+4+32:]))
	var row FusedHit
	if err := json.Unmarshal(body[start:start+int(read(body[4:]))], &row); err != nil || row.TenantID != "tenant-a" || row.ExternalID != "invoice" {
		t.Fatalf("unexpected Flight row: %+v %v", row, err)
	}
	if err := stream.RecvMsg(&flightData{}); !errors.Is(err, io.EOF) {
		t.Fatalf("unexpected end: %v", err)
	}
}

func TestIndexReplacementRevokesStalePermissions(t *testing.T) {
	t.Parallel()
	if _, err := NewAuthPolicy(AuthModeLocalRBAC, "tenant-a=same,tenant-b=same", "", ""); err == nil {
		t.Fatal("shared bearer token")
	}
	idx := NewFederatedIndex(nil)
	doc := IndexedDocument{DocID: 9, TenantID: "tenant-a", ExternalID: "a", SourcePool: "pdf", Status: "ready", StageOp: "merge", Tags: []string{"internal"}, PermissionBits: 1}
	if err := idx.IndexDocument(doc); err != nil {
		t.Fatal(err)
	}
	bm, _ := idx.authz.PreFilterBitmap(doc.TenantID, "", 1)
	idx.authz.RegisterZedToken(doc.TenantID, "snapshot", bm)
	doc.SourcePool = "office"
	doc.Status = "queued"
	doc.PermissionBits = 2
	if err := idx.IndexDocument(doc); err != nil {
		t.Fatal(err)
	}
	for _, token := range []string{"", "snapshot"} {
		if got, _ := idx.authz.PreFilterBitmap(doc.TenantID, token, 1); got.Contains(9) {
			t.Fatal("stale ownership grant")
		}
	}
	if idx.statusBitmaps[doc.TenantID]["ready"].Contains(9) || idx.sourceBitmaps[doc.TenantID]["pdf"].Contains(9) {
		t.Fatal("stale index")
	}
}
