package scenario

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/cucumber/godog"

	"github.com/rejoansardar23/gootrjberg/v9/core/signed"
)

func (v *v2Steps) registerSigned(c *godog.ScenarioContext) {
	c.Then("^the signed pipeline snapshot and deltas agree$", v.checkSnapshot)
	c.Then("^I receive a signed pipeline CloudEvent over WebSocket$", v.checkWS)
	c.Then("^the signed webhook and its audit chain verify$", v.checkSigned)
	c.Then("^the offline receipt matches the signed payload$", v.checkReceipt)
}

func (v *v2Steps) signedClient(ctx context.Context) (*signed.Client, error) {
	base, err := containerHttpEndpoint(ctx, v.s.gotenbergContainer, "3000")
	if err != nil {
		return nil, fmt.Errorf("resolve signed API: %w", err)
	}
	return signed.NewClient(base, "tenant-alpha", signed.WithBearerToken("alpha-key")), nil
}

func (v *v2Steps) checkSnapshot(ctx context.Context) error {
	client, err := v.signedClient(ctx)
	if err != nil {
		return err
	}
	snap, err := client.GetSnapshot(ctx, v.originalID, 0)
	if err != nil {
		return fmt.Errorf("read snapshot: %w", err)
	}
	if snap.Snapshot == nil || snap.AuditChecksum == "" {
		return errors.New("missing snapshot or checksum")
	}
	deltas, err := client.GetDeltas(ctx, v.originalID, 1)
	if err != nil {
		return fmt.Errorf("read deltas: %w", err)
	}
	last := uint64(1)
	for _, d := range deltas {
		if d.Lamport <= last {
			return errors.New("non-increasing Lamport clock")
		}
		last = d.Lamport
	}
	if len(deltas) == 0 || last < snap.Lamport {
		return errors.New("incomplete delta catch-up")
	}
	return nil
}

func (v *v2Steps) checkWS(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	client, err := v.signedClient(ctx)
	if err != nil {
		return err
	}
	session, err := client.ConnectWS(ctx, v.originalID, 0)
	if err != nil {
		return fmt.Errorf("WS handshake: %w", err)
	}
	defer session.Close()
	msg, err := session.Recv(ctx)
	if err != nil {
		return fmt.Errorf("WS snapshot: %w", err)
	}
	if msg.Kind != "sync" || msg.Snapshot == nil {
		return errors.New("expected initial sync")
	}
	close(v.s.server.signedAck)
	msg, err = session.Recv(ctx)
	if err != nil {
		return fmt.Errorf("WS update: %w", err)
	}
	if msg.Event == nil || msg.Event.Type != signed.EventTypeV1 {
		return errors.New("missing signed pipeline CloudEvent")
	}
	return nil
}

func (v *v2Steps) checkSigned(ctx context.Context) error {
	if err := v.s.server.waitForWebhook(ctx, 5*time.Second); err != nil {
		return fmt.Errorf("wait for signed webhook: %w", err)
	}
	request, err := v.s.server.received("webhook request")
	if err != nil {
		return err
	}
	signer, err := signed.NewHMACSigner("k1", "integration-only-hmac-fixture-000000", nil, signed.DefaultReplayWindow)
	if err != nil {
		return fmt.Errorf("init verifier: %w", err)
	}
	if err := signed.VerifyWebhookRequest(signer, request.header, request.body, time.Now()); err != nil {
		return fmt.Errorf("verify webhook: %w", err)
	}
	client, err := v.signedClient(ctx)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for {
		rec, err := client.GetPipeline(ctx, v.originalID)
		if err != nil {
			return fmt.Errorf("read signed record: %w", err)
		}
		if rec.Status == signed.StatusDelivered {
			return signed.VerifyAuditChain(rec)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("pipeline status %s: %w", rec.Status, ctx.Err())
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func (v *v2Steps) checkReceipt() error {
	var resp struct{ Record signed.StateRecord }
	if err := json.Unmarshal(v.s.resp.Body.Bytes(), &resp); err != nil {
		return fmt.Errorf("read degraded response: %w", err)
	}
	r := resp.Record.OfflineReceipt
	data := []byte(`{"status":"rendered"}`)
	if resp.Record.Status != signed.StatusDegradedFallback || r == nil || r.PipelineID != v.originalID || r.PayloadSHA256 != fmt.Sprintf("%x", sha256.Sum256(data)) {
		return errors.New("invalid offline receipt or digest")
	}
	signer, err := signed.NewHMACSigner("k1", "integration-only-hmac-fixture-000000", nil, signed.DefaultReplayWindow)
	if err != nil {
		return fmt.Errorf("init verifier: %w", err)
	}
	return signer.Verify(r.KeyID, r.Timestamp, data, r.Signature, time.Now())
}
