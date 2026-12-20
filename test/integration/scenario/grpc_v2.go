package scenario

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/cucumber/godog"

	streaming "github.com/rejoansardar23/gootrjberg/v9/core/grpc"
)

func (v *v2Steps) registerGRPC(c *godog.ScenarioContext) {
	c.Then("^the gRPC record and audit header verify$", func() error {
		var result streaming.SubmitStreamResponse
		if err := json.Unmarshal(v.s.resp.Body.Bytes(), &result); err != nil {
			return fmt.Errorf("decode submission: %w", err)
		}
		if result.Record == nil || result.Record.ID == "" || result.Record.Status != streaming.JobStatusDelivered || result.Record.HeadChecksum != v.s.resp.Header().Get(streaming.HeaderAuditChecksum) {
			return errors.New("invalid delivery or audit header")
		}
		return streaming.VerifyAuditChain(result.Record)
	})
	c.Then("^the scheduled CloudEvent and delivery key verify$", func(ctx context.Context) error {
		if err := v.s.server.waitForWebhook(ctx, 1600*time.Millisecond); err != nil {
			return fmt.Errorf("wait for trigger: %w", err)
		}
		req, err := v.s.server.received("webhook request")
		if err != nil {
			return err
		}
		if req.header.Get(streaming.HeaderIdempotencyKey) != v.originalID || !streaming.VerifyCloudEventSignature("integration-only-stream-fixture", req.body, req.header.Get(streaming.HeaderWebhookSignature)) {
			return errors.New("missing delivery key or invalid CloudEvent signature")
		}
		var e streaming.CloudEvent
		if err := json.Unmarshal(req.body, &e); err != nil {
			return fmt.Errorf("decode webhook: %w", err)
		}
		if e.ID != v.originalID || e.SpecVersion != "1.0" || e.Type != streaming.CloudEventType || e.Data["tenant_id"] != "tenant-alpha" {
			return errors.New("unexpected CloudEvent")
		}
		return nil
	})
	c.Then("^replaying the gRPC frame returns an identical fallback$", func() error {
		data := bytes.Clone(v.s.resp.Body.Bytes())
		r := bytes.NewReader(data)
		payload, err := streaming.DecodeGRPCFrame(r, streaming.MaxPayloadBytes)
		if err != nil {
			return fmt.Errorf("read fallback frame: %w", err)
		}
		var frame streaming.GRPCStreamFrame
		if err := json.Unmarshal(payload, &frame); err != nil {
			return fmt.Errorf("decode fallback frame: %w", err)
		}
		if r.Len() != 0 || len(data) != 5+len(payload) || !frame.Final || frame.Sequence != 1 || frame.Status != string(streaming.JobStatusDegradedFallback) {
			return errors.New("invalid fallback frame")
		}
		if err := v.send(http.MethodPost, v.endpoint, v.body, v.headers); err != nil {
			return err
		}
		if !bytes.Equal(data, v.s.resp.Body.Bytes()) {
			return errors.New("fallback bytes changed on replay")
		}
		return nil
	})
	c.Then("^a second tenant cannot cancel or replay the gRPC job$", func(ctx context.Context) error {
		base, err := containerHttpEndpoint(ctx, v.s.gotenbergContainer, "3000")
		if err != nil {
			return fmt.Errorf("resolve server: %w", err)
		}
		for _, op := range []string{"cancel", "replay"} {
			if err := v.send(http.MethodPost, base+streaming.RouteBase+"/"+v.originalID+"/"+op, "", map[string]string{"Authorization": "Bearer beta-key", "X-Tenant-ID": "tenant-beta"}); err != nil {
				return err
			}
			if v.s.resp.Code != http.StatusForbidden {
				return fmt.Errorf("%s returned %d", op, v.s.resp.Code)
			}
		}
		return nil
	})
	c.Then("^only the owner can list and replay the dead-lettered job$", func(ctx context.Context) error {
		base, err := containerHttpEndpoint(ctx, v.s.gotenbergContainer, "3000")
		if err != nil {
			return fmt.Errorf("resolve gRPC server: %w", err)
		}
		client := streaming.NewClient(base, "alpha-key", "tenant-alpha", nil)
		snapshot, err := client.ListDLQ(ctx)
		if err != nil {
			return fmt.Errorf("list queue: %w", err)
		}
		if len(snapshot.Records) != 1 || snapshot.Records[0].ID != v.originalID || snapshot.Records[0].Status != streaming.JobStatusDeadLettered {
			return errors.New("missing dead-lettered record")
		}
		other, err := streaming.NewClient(base, "beta-key", "tenant-beta", nil).ListDLQ(ctx)
		if err != nil {
			return fmt.Errorf("list other queue: %w", err)
		}
		if other.Count != 0 || len(other.Records) != 0 {
			return errors.New("leaked dead-lettered record")
		}
		if err := v.send(http.MethodPost, base+streaming.RouteBase+"/"+v.originalID+"/replay", "", map[string]string{"Authorization": "Bearer alpha-key", "X-Tenant-ID": "tenant-alpha"}); err != nil {
			return err
		}
		if v.s.resp.Code != http.StatusAccepted || v.job["status"] != "queued" {
			return fmt.Errorf("replay returned HTTP %d with status %v", v.s.resp.Code, v.job["status"])
		}
		return v.replayed()
	})
}
