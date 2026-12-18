package scenario

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/cucumber/godog"

	"github.com/rejoansardar23/gootrjberg/v9/core/worker"
)

func (v *v2Steps) registerWorker(c *godog.ScenarioContext) {
	var alpha, beta *worker.Client
	var first *worker.QueryResult
	c.Given("^I index worker documents in two tenants$", func(ctx context.Context) error {
		base, err := containerHttpEndpoint(ctx, v.s.gotenbergContainer, "3000")
		if err != nil {
			return fmt.Errorf("resolve worker endpoint: %w", err)
		}
		alpha = worker.NewClient(base, "alpha-key", "tenant-alpha", nil)
		beta = worker.NewClient(base, "beta-key", "tenant-beta", nil)
		docs := []worker.IndexedDocument{
			{ExternalID: "invoice-one", SourcePool: "chromium", Status: "ready", Score: 3, PayloadBytes: 768},
			{ExternalID: "invoice-two", SourcePool: "pdf", Status: "ready", Score: 2, PayloadBytes: 768},
			{ExternalID: "invoice-three", SourcePool: "chromium", Status: "ready", Score: 1, PayloadBytes: 768},
		}
		if n, err := alpha.IndexBatch(ctx, docs); err != nil || n != 3 {
			return fmt.Errorf("index first tenant: %d records, %v", n, err)
		}
		if n, err := beta.IndexBatch(ctx, []worker.IndexedDocument{{ExternalID: "invoice-other", SourcePool: "chromium", Status: "ready", Score: 10}}); err != nil || n != 1 {
			return fmt.Errorf("index second tenant: %d records, %v", n, err)
		}
		return nil
	})
	c.Then("^the worker page contains two ranked sources and a valid audit chain$", func() error {
		var resp worker.CreateQueryResponse
		if err := json.Unmarshal(v.s.resp.Body.Bytes(), &resp); err != nil {
			return fmt.Errorf("read worker response: %w", err)
		}
		rec := resp.Record
		if rec == nil || rec.Result == nil || rec.PlanChecksum == "" || v.s.resp.Header().Get(worker.HeaderPlanChecksum) != rec.PlanChecksum {
			return errors.New("invalid query plan or checksum")
		}
		first = rec.Result
		if len(first.Hits) != 2 || first.TotalMatched != 3 || first.Hits[0].SourcePool == first.Hits[1].SourcePool || first.Spill.SpillFilesCreated != first.Spill.SpillFilesCleaned {
			return errors.New("invalid ranking or spill count")
		}
		for _, h := range first.Hits {
			if h.TenantID != "tenant-alpha" || h.RRFScore <= 0 {
				return errors.New("unauthorized or unranked worker hit")
			}
		}
		return worker.VerifyAuditChain(rec)
	})
	c.Then("^only the owning tenant can use the next worker cursor$", func(ctx context.Context) error {
		if first == nil || first.NextCursor == "" {
			return errors.New("missing worker cursor")
		}
		req := worker.QueryRequest{SchemaVersion: worker.SchemaVersionV2, QueryText: "invoice", Limit: 2, Cursor: first.NextCursor}
		_, _, err := beta.Query(ctx, "foreign", &req)
		var apiErr *worker.APIError
		if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusForbidden {
			return fmt.Errorf("cross-tenant cursor response: %v", err)
		}
		result, _, err := alpha.Query(ctx, "next", &req)
		if err != nil {
			return fmt.Errorf("read next worker page: %w", err)
		}
		if result.Record == nil || result.Record.Result == nil || len(result.Record.Result.Hits) != 1 || result.Record.Result.Hits[0].ExternalID != "invoice-three" {
			return errors.New("invalid final page")
		}
		return nil
	})
	c.Then("^the worker binary stream contains two authorized hits and an end marker$", func() error {
		data := v.s.resp.Body.Bytes()
		if len(data) < 16 || string(data[:4]) != "ARWB" || int(binary.BigEndian.Uint32(data[4:8])) != len(data)-16 || string(data[len(data)-8:]) != "ARWB\x00\x00\x00\x00" {
			return errors.New("bad worker batch framing")
		}
		var hits []worker.FusedHit
		if err := json.Unmarshal(data[8:len(data)-8], &hits); err != nil {
			return fmt.Errorf("decode framed hits: %w", err)
		}
		if len(hits) != 2 || hits[0].TenantID != "tenant-alpha" || hits[1].TenantID != "tenant-alpha" {
			return errors.New("incorrect tenant in binary stream")
		}
		return nil
	})
}
