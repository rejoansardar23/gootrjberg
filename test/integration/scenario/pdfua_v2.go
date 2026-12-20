package scenario

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/cucumber/godog"

	pdfua "github.com/rejoansardar23/gootrjberg/v9/core/pdf-ua"
)

func (v *v2Steps) registerUA(c *godog.ScenarioContext) {
	c.Then("^the PDF/UA artifact matches the declared digest$", func() error {
		data := v.s.resp.Body.Bytes()
		if !bytes.HasPrefix(data, []byte("%PDF-")) || fmt.Sprintf("%x", sha256.Sum256(data)) != v.s.resp.Header().Get("X-Content-SHA256") {
			return errors.New("invalid PDF/UA artifact or digest")
		}
		return nil
	})
	c.Then("^all PDF/UA findings have grounded spans$", func() error {
		var report pdfua.AccessibilityReport
		if err := json.Unmarshal(v.s.resp.Body.Bytes(), &report); err != nil {
			return fmt.Errorf("read report: %w", err)
		}
		if len(report.Findings) == 0 {
			return errors.New("empty accessibility findings")
		}
		for _, finding := range report.Findings {
			span := finding.SourceSpan
			if span.Page < 1 || span.Page > report.PageCount || span.ObjectRef == "" {
				return fmt.Errorf("invalid source span: %+v", span)
			}
		}
		return pdfua.ValidateReportSchema(&report)
	})
	c.Then("^the PDF/UA checkpoints and final report verify$", func() error {
		var job pdfua.StateRecord
		if err := json.Unmarshal(v.s.resp.Body.Bytes(), &job); err != nil {
			return fmt.Errorf("read audit: %w", err)
		}
		if job.ID != v.originalID || job.Report == nil || job.Report.ReportSHA256 == "" {
			return errors.New("missing final report")
		}
		if err := pdfua.ValidateReportSchema(job.Report); err != nil {
			return fmt.Errorf("validate final report: %w", err)
		}
		return pdfua.VerifyAuditChain(&job)
	})
	c.Then("^the PDF/UA callback authenticates this job$", func(ctx context.Context) error {
		if err := v.s.server.waitForWebhook(ctx, 5*time.Second); err != nil {
			return fmt.Errorf("wait for callback: %w", err)
		}
		request, err := v.s.server.received("webhook request")
		if err != nil {
			return err
		}
		event, err := pdfua.ParseAndVerifyCallback("integration-only-ua-fixture", request.header, request.body)
		if err != nil {
			return fmt.Errorf("authenticate PDF/UA callback: %w", err)
		}
		if event.Subject != v.originalID || event.TenantID != "tenant-alpha" || event.Type != "com.signet.r01.pdf_ua_accessibility.v1" || event.Status != pdfua.StatusCompleted {
			return errors.New("unexpected callback event")
		}
		return nil
	})
}
