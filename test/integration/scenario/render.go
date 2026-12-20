package scenario

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"

	"github.com/cucumber/godog"

	render "github.com/rejoansardar23/gootrjberg/v9/core/chromium"
)

type renderScenario struct {
	endpoint, body string
	headers        map[string]string
	job            render.StateRecord
	events         []render.CloudEvent
}

func (s *scenario) registerRenderSteps(c *godog.ScenarioContext) {
	c.When(`^I send a "POST" JSON request to "([^"]*)" with headers:$`, s.prepareRender)
	c.Step(`^the JSON request body is:$`, s.submitRender)
	c.Then(`^the response JSON should record tenant "([^"]*)" with status "([^"]*)" and profile "([^"]*)"$`, s.checkRender)
	c.When(`^I replay the same "POST" JSON request with tenant "([^"]*)" and idempotency key "([^"]*)"$`, s.replayRender)
	c.Then(`^the replayed response should return the identical job id and audit checksum without creating a duplicate job$`, s.checkReplay)
	c.When(`^I stream SSE events from "([^"]*)" for tenant "([^"]*)"$`, s.readRenderEvents)
	c.Then(`^every streamed CloudEvent should have specversion "([^"]*)" and type "([^"]*)"$`, s.checkRenderEvents)
	c.Then(`^the SSE stream should end with a terminal status and a non-empty audit checksum$`, s.checkTerminalEvent)
	c.Then(`^the state record should contain monotonically sequenced SHA-256 checkpoints linking prev_checksum to audit_checksum$`, s.checkRenderAudit)
	c.Then(`^the state record should report status "([^"]*)" with degraded_fallback_used true$`, s.checkDegraded)
}

func (s *scenario) prepareRender(ctx context.Context, path string, table *godog.Table) error {
	base, err := containerHttpEndpoint(ctx, s.gotenbergContainer, "3000")
	if err != nil {
		return fmt.Errorf("resolve render service: %w", err)
	}
	s.render = renderScenario{endpoint: base + path, headers: map[string]string{}}
	for _, row := range table.Rows {
		if len(row.Cells) != 2 {
			return errors.New("expected a name and value for each render header")
		}
		s.render.headers[row.Cells[0].Value] = row.Cells[1].Value
	}
	return nil
}

func (s *scenario) submitRender(doc *godog.DocString) error {
	s.render.body = doc.Content
	if err := s.postRender(); err != nil {
		return err
	}
	if s.resp.Code != http.StatusOK && s.resp.Code != http.StatusAccepted {
		return nil
	}
	if err := json.Unmarshal(s.resp.Body.Bytes(), &s.render.job); err != nil {
		return fmt.Errorf("read submitted job: %w", err)
	}
	if s.render.job.ID == "" || s.render.job.TenantID != s.render.headers["X-Tenant-ID"] {
		return errors.New("missing job ID or wrong tenant")
	}
	return nil
}

func (s *scenario) postRender() error {
	resp, err := doRequest(http.MethodPost, s.render.endpoint, s.render.headers, strings.NewReader(s.render.body))
	if err != nil {
		return fmt.Errorf("post render: %w", err)
	}
	s.resp, _, err = recordResponse(resp)
	return err
}

func (s *scenario) replayRender(tenant, key string) error {
	if tenant != s.render.job.TenantID || key != s.render.job.IdempotencyKey {
		return errors.New("replay key or tenant mismatch")
	}
	return s.postRender()
}

func (s *scenario) checkRender(tenant, status, profile string) error {
	job := s.render.job
	if job.TenantID != tenant || string(job.Status) != status || job.PDFProfile != profile {
		return fmt.Errorf("unexpected tenant, status or profile: %q %q %q", job.TenantID, job.Status, job.PDFProfile)
	}
	return render.VerifyAuditChain(&job)
}

func (s *scenario) checkReplay() error {
	var replay render.StateRecord
	if err := json.Unmarshal(s.resp.Body.Bytes(), &replay); err != nil {
		return fmt.Errorf("decode replay: %w", err)
	}
	if s.resp.Header().Get("X-Idempotency-Replayed") != "true" || replay.ID != s.render.job.ID || replay.AuditChecksum != s.render.job.AuditChecksum {
		return errors.New("response was not a replay of the original job")
	}
	return nil
}

func (s *scenario) checkRenderAudit() error {
	var job render.StateRecord
	if err := json.Unmarshal(s.resp.Body.Bytes(), &job); err != nil {
		return fmt.Errorf("decode state: %w", err)
	}
	if job.ID != s.render.job.ID || job.AuditChecksum != s.render.job.AuditChecksum || len(job.Checkpoints) < 2 || job.Status != render.StatusCompleted {
		return errors.New("incomplete or inconsistent audit record")
	}
	return render.VerifyAuditChain(&job)
}

func (s *scenario) checkDegraded(status string) error {
	if !s.render.job.DegradedFallbackUsed || string(s.render.job.Status) != status {
		return fmt.Errorf("expected degraded response, got %q", s.render.job.Status)
	}
	return render.VerifyAuditChain(&s.render.job)
}

func (s *scenario) saveRenderArtifact(ctx context.Context, body []byte) error {
	digest := fmt.Sprintf("%x", sha256.Sum256(body))
	if digest != s.render.job.PDFSHA256 || digest != s.resp.Header().Get("X-Content-SHA256") {
		return errors.New("downloaded artifact checksum mismatch")
	}
	s.teststoreDir = filepath.Join(s.workdir, "artifact")
	return storeOutput(ctx, s.teststoreDir, "render.pdf", s.resp.Header().Get("Content-Type"), body)
}

func (s *scenario) readRenderEvents(ctx context.Context, endpoint, tenant string) error {
	if s.render.job.ID == "" {
		return errors.New("missing submitted job ID")
	}
	base, err := containerHttpEndpoint(ctx, s.gotenbergContainer, "3000")
	if err != nil {
		return fmt.Errorf("resolve event service: %w", err)
	}
	url := base + strings.ReplaceAll(endpoint, "{job_id}", s.render.job.ID)
	resp, err := doRequest(http.MethodGet, url, map[string]string{"X-Tenant-ID": tenant, "Authorization": s.render.headers["Authorization"], "Accept": "text/event-stream"}, nil)
	if err != nil {
		return fmt.Errorf("stream render events: %w", err)
	}
	s.resp, _, err = recordResponse(resp)
	if err != nil {
		return err
	}
	if s.resp.Code != http.StatusOK {
		return fmt.Errorf("stream returned HTTP %d", s.resp.Code)
	}
	scanner := bufio.NewScanner(bytes.NewReader(s.resp.Body.Bytes()))
	var id, name string
	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case strings.HasPrefix(line, "id:"):
			id = strings.TrimSpace(line[3:])
		case strings.HasPrefix(line, "event:"):
			name = strings.TrimSpace(line[6:])
		case strings.HasPrefix(line, "data:"):
			var event render.CloudEvent
			if err := json.Unmarshal([]byte(line[5:]), &event); err != nil {
				return fmt.Errorf("decode CloudEvent: %w", err)
			}
			if id == "" || id != event.ID || name != event.Type || event.TenantID != tenant || event.Subject != s.render.job.ID {
				return errors.New("inconsistent SSE frame or job identity")
			}
			s.render.events = append(s.render.events, event)
			id, name = "", ""
		}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("scan SSE: %w", err)
	}
	if len(s.render.events) == 0 {
		return errors.New("empty event stream")
	}
	return nil
}

func (s *scenario) checkRenderEvents(version, kind string) error {
	last := -1
	for _, evt := range s.render.events {
		if evt.Type != kind || evt.SpecVersion != version || evt.Progress <= last || evt.Progress > 100 {
			return fmt.Errorf("invalid envelope or progress for event %q", evt.ID)
		}
		last = evt.Progress
	}
	return nil
}

func (s *scenario) checkTerminalEvent() error {
	if len(s.render.events) == 0 {
		return errors.New("empty event stream")
	}
	last := s.render.events[len(s.render.events)-1]
	if last.Status != render.StatusCompleted || last.Progress != 100 || len(last.AuditChecksum) != 64 {
		return fmt.Errorf("unexpected terminal event for %q: %q", last.Subject, last.Status)
	}
	return nil
}
