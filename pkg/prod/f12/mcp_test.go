package f12_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f12"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

type f12Env struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
	h      *f12.Handler
}

func newF12Env(t *testing.T) f12Env {
	t.Helper()
	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f12.json"), nil)
	if err != nil {
		t.Fatalf("open durable store: %v", err)
	}
	secret := []byte("test-signing-secret-f12-at-least-32-bytes")
	guard, err := auth.NewGuard(store, secret)
	if err != nil {
		t.Fatalf("new auth guard: %v", err)
	}
	res := prodruntime.NewTenantResilience(100, 100)
	events := prodruntime.NewEventRing()
	return f12Env{
		store:  store,
		guard:  guard,
		res:    res,
		events: events,
		h:      f12.NewHandler(store, guard, res, events),
	}
}

func seedF12Key(t *testing.T, store *db.DurableStore, id, tenantID, actorID, rawKey string, roles ...string) {
	t.Helper()
	err := store.UpsertAPIKey(context.Background(), db.APIKeyRecord{
		ID:         id,
		TenantID:   tenantID,
		ActorID:    actorID,
		LookupHash: db.HashAPIKey(rawKey),
		Roles:      roles,
		CreatedAt:  time.Now().UTC(),
	})
	if err != nil {
		t.Fatalf("upsert api key: %v", err)
	}
}

func postF12Create(t *testing.T, h *f12.Handler, apiKey string, body any) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v2/gootrjberg/mcp", bytes.NewReader(raw))
	if apiKey != "" {
		req.Header.Set("X-API-Key", apiKey)
	}
	rec := httptest.NewRecorder()
	h.ServeCreate(rec, req)
	return rec
}

func TestMCPToolSchemaCatalogAndArgumentValidation(t *testing.T) {
	env := newF12Env(t)
	seedF12Key(t, env.store, "k-op", "tenant-a", "actor-op", "raw-op-key-f12", "operator")

	// List returns sorted tool schema catalog.
	listReq := httptest.NewRequest(http.MethodGet, "/api/v2/gootrjberg/mcp", nil)
	listReq.Header.Set("X-API-Key", "raw-op-key-f12")
	listRec := httptest.NewRecorder()
	env.h.ServeList(listRec, listReq)
	if listRec.Code != http.StatusOK {
		t.Fatalf("expected 200 list, got %d: %s", listRec.Code, listRec.Body.String())
	}
	var listResp f12.ListInvocationsResponse
	if err := json.Unmarshal(listRec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("unmarshal list: %v", err)
	}
	if len(listResp.ToolSchemas) != 4 {
		t.Fatalf("expected 4 tool schemas, got %d", len(listResp.ToolSchemas))
	}
	if listResp.ToolSchemas[0].Name != "font.subset" || listResp.ToolSchemas[3].Name != "webhook.dispatch" {
		t.Fatalf("unexpected schema catalog order: %s .. %s", listResp.ToolSchemas[0].Name, listResp.ToolSchemas[3].Name)
	}

	// Unknown tool rejected.
	unknownRec := postF12Create(t, env.h, "raw-op-key-f12", f12.CreateInvocationRequest{
		ToolName:  "shell.exec",
		Arguments: map[string]any{},
	})
	if unknownRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 unknown tool, got %d", unknownRec.Code)
	}

	// Missing required parameter rejected.
	missingRec := postF12Create(t, env.h, "raw-op-key-f12", f12.CreateInvocationRequest{
		ToolName:  "pdf.render",
		Arguments: map[string]any{"template_id": "invoice-v1"},
	})
	if missingRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 missing required arg, got %d", missingRec.Code)
	}

	// Wrong parameter type rejected.
	typeRec := postF12Create(t, env.h, "raw-op-key-f12", f12.CreateInvocationRequest{
		ToolName: "pdf.render",
		Arguments: map[string]any{
			"template_id": "invoice-v1",
			"payload":     "not-an-object",
		},
	})
	if typeRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 invalid arg type, got %d", typeRec.Code)
	}

	// Unknown parameter rejected.
	extraRec := postF12Create(t, env.h, "raw-op-key-f12", f12.CreateInvocationRequest{
		ToolName: "pdf.render",
		Arguments: map[string]any{
			"template_id": "invoice-v1",
			"payload":     map[string]any{"total": 42},
			"extra_arg":   true,
		},
	})
	if extraRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 unknown arg, got %d", extraRec.Code)
	}
}

func TestMCPCapabilityEnforcementAndApprovalOptimisticLocking(t *testing.T) {
	env := newF12Env(t)
	seedF12Key(t, env.store, "k-a", "tenant-a", "actor-a", "raw-a-f12", "operator")
	seedF12Key(t, env.store, "k-b", "tenant-b", "actor-b", "raw-b-f12", "operator")

	// Disallowed capabilities are denied with 403.
	for _, badCap := range []string{"fs:write", "net:raw", "proc:exec"} {
		rec := postF12Create(t, env.h, "raw-a-f12", f12.CreateInvocationRequest{
			ToolName:     "pdf.render",
			Capabilities: []string{badCap},
			Arguments: map[string]any{
				"template_id": "invoice-v1",
				"payload":     map[string]any{"k": "v"},
			},
		})
		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for capability %q, got %d: %s", badCap, rec.Code, rec.Body.String())
		}
	}

	// Tool requiring approval starts in pending_approval.
	createRec := postF12Create(t, env.h, "raw-a-f12", f12.CreateInvocationRequest{
		ToolName:     "font.subset",
		Capabilities: []string{"font:subset"},
		Arguments: map[string]any{
			"font_family":  "Inter",
			"glyph_ranges": []any{"U+0020-007E"},
		},
	})
	if createRec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", createRec.Code, createRec.Body.String())
	}
	var created f12.InvocationRecord
	if err := json.Unmarshal(createRec.Body.Bytes(), &created); err != nil {
		t.Fatalf("unmarshal created: %v", err)
	}
	if created.ApprovalState != f12.StatePendingApproval || !created.RequiresApproval {
		t.Fatalf("expected pending_approval, got %+v", created)
	}

	// Cross-tenant GET returns 404.
	getB := httptest.NewRequest(http.MethodGet, "/api/v2/gootrjberg/mcp/"+created.ID, nil)
	getB.Header.Set("X-API-Key", "raw-b-f12")
	getBRec := httptest.NewRecorder()
	env.h.ServeGet(getBRec, getB, created.ID)
	if getBRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 cross-tenant get, got %d", getBRec.Code)
	}

	// Optimistic lock mismatch returns 409.
	staleBody, _ := json.Marshal(f12.UpdateInvocationRequest{
		ExpectedVersion: 9,
		ApprovalState:   f12.StateApproved,
	})
	staleReq := httptest.NewRequest(http.MethodPatch, "/api/v2/gootrjberg/mcp/"+created.ID, bytes.NewReader(staleBody))
	staleReq.Header.Set("X-API-Key", "raw-a-f12")
	staleRec := httptest.NewRecorder()
	env.h.ServeUpdate(staleRec, staleReq, created.ID)
	if staleRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 version conflict, got %d", staleRec.Code)
	}

	// Invalid transition pending_approval -> executed returns 400.
	badStateBody, _ := json.Marshal(f12.UpdateInvocationRequest{
		ExpectedVersion: created.Version,
		ApprovalState:   f12.StateExecuted,
	})
	badStateReq := httptest.NewRequest(http.MethodPatch, "/api/v2/gootrjberg/mcp/"+created.ID, bytes.NewReader(badStateBody))
	badStateReq.Header.Set("X-API-Key", "raw-a-f12")
	badStateRec := httptest.NewRecorder()
	env.h.ServeUpdate(badStateRec, badStateReq, created.ID)
	if badStateRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 invalid state transition, got %d", badStateRec.Code)
	}

	// Valid transition: pending_approval -> approved (v2) -> executed (v3).
	approveBody, _ := json.Marshal(f12.UpdateInvocationRequest{
		ExpectedVersion: 1,
		ApprovalState:   f12.StateApproved,
		Reason:          "verified license",
	})
	approveReq := httptest.NewRequest(http.MethodPatch, "/api/v2/gootrjberg/mcp/"+created.ID, bytes.NewReader(approveBody))
	approveReq.Header.Set("X-API-Key", "raw-a-f12")
	approveRec := httptest.NewRecorder()
	env.h.ServeUpdate(approveRec, approveReq, created.ID)
	if approveRec.Code != http.StatusOK {
		t.Fatalf("expected 200 approve, got %d: %s", approveRec.Code, approveRec.Body.String())
	}

	execBody, _ := json.Marshal(f12.UpdateInvocationRequest{
		ExpectedVersion: 2,
		ApprovalState:   f12.StateExecuted,
	})
	execReq := httptest.NewRequest(http.MethodPatch, "/api/v2/gootrjberg/mcp/"+created.ID, bytes.NewReader(execBody))
	execReq.Header.Set("X-API-Key", "raw-a-f12")
	execRec := httptest.NewRecorder()
	env.h.ServeUpdate(execRec, execReq, created.ID)
	if execRec.Code != http.StatusOK {
		t.Fatalf("expected 200 execute, got %d: %s", execRec.Code, execRec.Body.String())
	}
	var executed f12.InvocationRecord
	if err := json.Unmarshal(execRec.Body.Bytes(), &executed); err != nil {
		t.Fatalf("unmarshal executed: %v", err)
	}
	if executed.Version != 3 || executed.ApprovalState != f12.StateExecuted || executed.ExecutedAt == nil {
		t.Fatalf("unexpected executed record: %+v", executed)
	}

	// Soft-delete preserves usage ledger.
	delReq := httptest.NewRequest(http.MethodDelete, "/api/v2/gootrjberg/mcp/"+created.ID, nil)
	delReq.Header.Set("X-API-Key", "raw-a-f12")
	delRec := httptest.NewRecorder()
	env.h.ServeDelete(delRec, delReq, created.ID)
	if delRec.Code != http.StatusOK {
		t.Fatalf("expected 200 delete, got %d", delRec.Code)
	}
	units, cost := env.store.TotalUsage(context.Background(), "tenant-a", f12.FeatureID)
	if units != 1 || cost != 2000 {
		t.Fatalf("expected preserved usage units=1 cost=2000, got units=%d cost=%d", units, cost)
	}
}
