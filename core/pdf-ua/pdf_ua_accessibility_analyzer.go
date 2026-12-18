package pdfua

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	litho "github.com/rejoansardar23/vendor-gootenberg-litho/pkg/pdf"
)

type ruleEvaluation struct {
	finding  AccessibilityFinding
	grounded bool
	optional bool
}

type lithoHints struct {
	pageCount int
	title     string
}

const (
	lithoEnrichTimeout    = 15 * time.Millisecond
	spanBackscanWindow    = 2048
	spanExcerptRadius     = 48
	spanMaxExcerptLen     = 96
	figureAttrWindowBytes = 512
	minCalibratedConf     = 0.05
	maxCalibratedConf     = 0.99
	maxCalibratedBoost    = 5.0
)

// AnalyzeDeterministicHeuristic evaluates ISO 14289-1 (PDF/UA-1) compliance
// using bounded linear-time byte scanning with verifiable source-span grounding
// and optional fast litho metadata enrichment.
func AnalyzeDeterministicHeuristic(
	ctx context.Context,
	pdfBytes []byte,
	opts AnalysisOptions,
	now time.Time,
) (*AccessibilityReport, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("context canceled before analysis: %w", err)
	}
	if len(pdfBytes) == 0 {
		return nil, fmt.Errorf("pdf payload is empty: %w", ErrInvalidPDF)
	}
	headerEnd := min(len(pdfBytes), pdfMagicWindow)
	if !bytes.Contains(pdfBytes[:headerEnd], []byte("%PDF-")) {
		return nil, fmt.Errorf("missing %%PDF- header: %w", ErrInvalidPDF)
	}

	profile := strings.TrimSpace(opts.Profile)
	if profile == "" {
		profile = DefaultProfile
	}
	if !isSupportedProfile(profile) {
		return nil, fmt.Errorf("unsupported profile %q: %w", profile, ErrInvalidSchema)
	}
	if !isValidFloatRange(opts.MinConfidence, 0, 1) {
		return nil, fmt.Errorf("options.min_confidence must be in [0, 1]: %w", ErrInvalidSchema)
	}

	ts := now.UTC()
	if ts.IsZero() {
		ts = time.Now().UTC()
	}

	scanLen := min(len(pdfBytes), MaxPDFScanBytes)
	scan := pdfBytes[:scanLen]

	hints := extractLithoHints(ctx, pdfBytes)
	pageCount := hints.pageCount
	if pageCount < 1 {
		pageCount = countPDFPages(scan)
	}

	catalogOff := findCatalogOffset(scan)

	evals := make([]ruleEvaluation, 0, 11)

	markEval, hasMarkInfo := evalMarkInfo(scan, catalogOff)
	evals = append(evals, markEval)

	structEval, hasStructTree := evalStructTreeRoot(scan, catalogOff)
	evals = append(evals, structEval)

	langEval, detectedLang := evalDocumentLanguage(scan, catalogOff, opts.Language)
	evals = append(evals, langEval)

	titleEval, detectedTitle := evalDocumentTitle(scan, catalogOff, hints.title)
	evals = append(evals, titleEval)

	evals = append(evals, evalDisplayDocTitle(scan, catalogOff))
	evals = append(evals, evalFigureAltText(scan, catalogOff))
	evals = append(evals, evalHeadingHierarchy(scan, catalogOff, hasMarkInfo && hasStructTree))
	evals = append(evals, evalTableHeaders(scan, catalogOff))
	evals = append(evals, evalEmbeddedFonts(scan, catalogOff))
	evals = append(evals, evalReadingOrder(scan, catalogOff, hasStructTree))

	if opts.CheckContrast {
		contrastEval := evalColorContrast(scan, catalogOff)
		contrastEval.optional = true
		evals = append(evals, contrastEval)
	}

	findings := make([]AccessibilityFinding, 0, len(evals))
	groundedCount := 0
	for _, ev := range evals {
		f := ev.finding
		f.Confidence = CalibrateConfidence(f.Confidence, ev.grounded)
		if opts.MinConfidence > 0 && f.Confidence < opts.MinConfidence {
			if ev.optional {
				continue
			}
			f.Recommendation = strings.TrimSpace(f.Recommendation) + " Manual review recommended: confidence below threshold."
		}
		if ev.grounded {
			groundedCount++
		}
		findings = append(findings, f)
	}

	report := &AccessibilityReport{
		SchemaVersion: SchemaVersionV2,
		Profile:       profile,
		ModelSource:   "heuristic-offline",
		PageCount:     pageCount,
		Tagged:        hasMarkInfo && hasStructTree,
		Language:      detectedLang,
		Title:         detectedTitle,
		Findings:      findings,
		AnalyzedAt:    ts,
	}

	finalizeReportMetrics(report, "deterministic-heuristic", groundedCount, 0)

	if err := ValidateReportSchema(report); err != nil {
		return nil, fmt.Errorf("validate heuristic report: %w", err)
	}

	return report, nil
}

// MergeR38Enrichment safely merges optional R38 AI router findings and
// confidence adjustments into a baseline report using hybrid calibration.
func MergeR38Enrichment(base *AccessibilityReport, enrichment *R38Enrichment) (*AccessibilityReport, error) {
	return mergeR38Enrichment(base, enrichment, nil)
}

// Only the live analysis path has the source bytes. A standalone report
// cannot authenticate new offsets supplied by a provider.
func mergeR38Enrichment(base *AccessibilityReport, enrichment *R38Enrichment, doc []byte) (*AccessibilityReport, error) {
	if base == nil {
		return nil, fmt.Errorf("base report is nil: %w", ErrInvalidSchema)
	}

	merged := *base
	merged.Findings = make([]AccessibilityFinding, len(base.Findings))
	copy(merged.Findings, base.Findings)

	if enrichment == nil {
		if err := ValidateReportSchema(&merged); err != nil {
			return nil, fmt.Errorf("validate cloned report: %w", err)
		}
		return &merged, nil
	}

	groundedCount := base.Calibration.GroundedSpanCount
	existing := make(map[string]int, len(merged.Findings))
	for i := range merged.Findings {
		existing[merged.Findings[i].RuleID] = i
		if adj, ok := enrichment.ConfidenceAdjustments[merged.Findings[i].RuleID]; ok {
			if !math.IsNaN(adj) && !math.IsInf(adj, 0) {
				raw := clampFloat(merged.Findings[i].Confidence+adj, 0, 1)
				grounded := verifiedSpan(doc, merged.Findings[i].SourceSpan, base.PageCount)
				merged.Findings[i].Confidence = CalibrateConfidence(raw, grounded)
			}
		}
	}

	for _, extra := range enrichment.AdditionalFindings {
		ruleID := strings.TrimSpace(extra.RuleID)
		if ruleID == "" {
			continue
		}
		if _, dup := existing[ruleID]; dup {
			continue
		}

		// Validate the original reference before normalization can clamp
		// an impossible page, replace an object ID, or change a byte range.
		grounded := verifiedSpan(doc, extra.SourceSpan, base.PageCount)
		if !grounded && (doc != nil || extra.SourceSpan.ByteLength > 0) {
			continue
		}
		f := normalizeEnrichmentFinding(extra, ruleID, merged.PageCount)
		if grounded {
			groundedCount++
		}
		f.Confidence = CalibrateConfidence(f.Confidence, grounded)

		existing[ruleID] = len(merged.Findings)
		merged.Findings = append(merged.Findings, f)
	}

	boost := enrichment.CalibratedBoost
	if math.IsNaN(boost) || math.IsInf(boost, 0) {
		boost = 0
	}
	boost = clampFloat(boost, -maxCalibratedBoost, maxCalibratedBoost)

	merged.ModelSource = "r38-hybrid"
	finalizeReportMetrics(&merged, "isotonic-platt-hybrid", groundedCount, boost)

	if err := ValidateReportSchema(&merged); err != nil {
		return nil, fmt.Errorf("validate merged report: %w", err)
	}

	return &merged, nil
}

// CalibrateConfidence maps a raw confidence score onto a monotonic calibrated
// probability in [0.05, 0.99], rewarding verifiable source-span grounding.
func CalibrateConfidence(raw float64, grounded bool) float64 {
	if math.IsNaN(raw) || math.IsInf(raw, 0) {
		raw = 0.5
	}
	clamped := clampFloat(raw, 0, 1)

	// Blend logistic Platt curve with linear isotonic term to preserve strict monotonicity.
	platt := 1.0 / (1.0 + math.Exp(-4.0*(clamped-0.5)))
	blended := 0.65*clamped + 0.35*platt

	if grounded {
		blended += 0.04
	} else {
		blended -= 0.08
	}

	calibrated := clampFloat(blended, minCalibratedConf, maxCalibratedConf)
	return math.Round(calibrated*10000) / 10000
}

// CanTransition reports whether the analysis FSM permits moving from one status to another.
func CanTransition(from, to AnalysisStatus) bool {
	if from == "" {
		return to == StatusPending
	}

	switch from {
	case StatusPending:
		return to == StatusValidated || to == StatusFailed
	case StatusValidated:
		return to == StatusAnalyzing || to == StatusDegradedFallback || to == StatusFailed
	case StatusAnalyzing:
		return to == StatusScoring || to == StatusDegradedFallback || to == StatusFailed
	case StatusScoring:
		return to == StatusCompleted || to == StatusDegradedFallback || to == StatusFailed
	case StatusDegradedFallback:
		return to == StatusScoring || to == StatusCompleted || to == StatusFailed
	case StatusCompleted, StatusFailed:
		return false
	default:
		return false
	}
}

// ComputeAuditChecksum calculates the deterministic SHA-256 audit digest for a StateRecord.
func ComputeAuditChecksum(rec *StateRecord) string {
	if rec == nil {
		return ""
	}

	reportHash := ""
	if rec.Report != nil {
		reportHash = rec.Report.ReportSHA256
	}

	return computeStepChecksum(
		rec,
		rec.PrevChecksum,
		rec.Status,
		rec.StepCount,
		rec.DegradedFallbackUsed,
		reportHash,
	)
}

func computeStepChecksum(
	rec *StateRecord,
	prevChecksum string,
	status AnalysisStatus,
	stepCount int,
	degraded bool,
	reportHash string,
) string {
	var b strings.Builder
	b.Grow(256)
	b.WriteString(rec.ID)
	b.WriteByte('|')
	b.WriteString(rec.TenantID)
	b.WriteByte('|')
	b.WriteString(rec.IdempotencyKey)
	b.WriteByte('|')
	b.WriteString(string(status))
	b.WriteByte('|')
	b.WriteString(rec.PayloadSHA256)
	b.WriteByte('|')
	b.WriteString(rec.PDFSHA256)
	b.WriteByte('|')
	b.WriteString(prevChecksum)
	b.WriteByte('|')
	b.WriteString(strconv.Itoa(stepCount))
	b.WriteByte('|')
	b.WriteString(strconv.FormatBool(degraded))
	b.WriteByte('|')
	b.WriteString(reportHash)

	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}

// TransitionState validates and applies an FSM state transition, extending the
// cryptographic audit chain and appending a StateCheckpoint.
func TransitionState(rec *StateRecord, to AnalysisStatus, detail string, now time.Time) error {
	if rec == nil {
		return fmt.Errorf("state record is nil: %w", ErrInvalidSchema)
	}
	if !CanTransition(rec.Status, to) {
		return fmt.Errorf("cannot transition from %q to %q: %w", rec.Status, to, ErrInvalidTransition)
	}

	ts := now.UTC()
	if ts.IsZero() {
		ts = time.Now().UTC()
	}

	from := rec.Status
	rec.PrevChecksum = rec.AuditChecksum
	rec.Status = to
	rec.StepCount++
	rec.UpdatedAt = ts
	if to == StatusDegradedFallback {
		rec.DegradedFallbackUsed = true
	}

	checksum := ComputeAuditChecksum(rec)
	rec.AuditChecksum = checksum
	rec.Checkpoints = append(rec.Checkpoints, StateCheckpoint{
		Sequence:  rec.StepCount,
		From:      from,
		To:        to,
		Timestamp: ts,
		Checksum:  checksum,
		Detail:    detail,
	})

	return nil
}

// VerifyAuditChain validates the current audit checksum and checkpoint sequence
// of a StateRecord.
func VerifyAuditChain(rec *StateRecord) error {
	if rec == nil {
		return fmt.Errorf("state record is nil: %w", ErrAuditChecksumMismatch)
	}
	if !isHexSHA256(rec.AuditChecksum) {
		return fmt.Errorf("audit checksum is invalid: %w", ErrAuditChecksumMismatch)
	}

	if rec.Report != nil && (!isHexSHA256(rec.Report.ReportSHA256) || rec.Report.ReportSHA256 != computeReportSHA256(rec.Report)) {
		return fmt.Errorf("report digest mismatch: %w", ErrAuditChecksumMismatch)
	}
	expected := ComputeAuditChecksum(rec)
	if !hmac.Equal([]byte(rec.AuditChecksum), []byte(expected)) {
		return fmt.Errorf("audit checksum mismatch: %w", ErrAuditChecksumMismatch)
	}

	if rec.StepCount < 0 {
		return fmt.Errorf("step_count %d is negative: %w", rec.StepCount, ErrAuditChecksumMismatch)
	}
	if rec.StepCount > 0 && len(rec.Checkpoints) == 0 {
		return fmt.Errorf("checkpoints missing for step_count %d: %w", rec.StepCount, ErrAuditChecksumMismatch)
	}
	if len(rec.Checkpoints) != rec.StepCount {
		return fmt.Errorf("checkpoint count %d != step_count %d: %w", len(rec.Checkpoints), rec.StepCount, ErrAuditChecksumMismatch)
	}
	if len(rec.Checkpoints) == 0 {
		return nil
	}

	finalReportHash := ""
	if rec.Report != nil {
		finalReportHash = rec.Report.ReportSHA256
	}

	prevChecksum := ""
	degradedSeen := false
	reportAttached := false

	for i, cp := range rec.Checkpoints {
		if cp.Sequence != i+1 {
			return fmt.Errorf("checkpoint[%d] sequence %d != %d: %w", i, cp.Sequence, i+1, ErrAuditChecksumMismatch)
		}
		if cp.To == "" {
			return fmt.Errorf("checkpoint[%d] target status is empty: %w", i, ErrAuditChecksumMismatch)
		}
		if !CanTransition(cp.From, cp.To) {
			return fmt.Errorf("checkpoint[%d] invalid transition %q -> %q: %w", i, cp.From, cp.To, ErrAuditChecksumMismatch)
		}
		if cp.Timestamp.IsZero() {
			return fmt.Errorf("checkpoint[%d] timestamp is zero: %w", i, ErrAuditChecksumMismatch)
		}
		if !isHexSHA256(cp.Checksum) {
			return fmt.Errorf("checkpoint[%d] checksum is not a valid sha256 hex digest: %w", i, ErrAuditChecksumMismatch)
		}
		if i > 0 {
			if cp.From != rec.Checkpoints[i-1].To {
				return fmt.Errorf("checkpoint[%d] broken state link: %w", i, ErrAuditChecksumMismatch)
			}
			if cp.Timestamp.Before(rec.Checkpoints[i-1].Timestamp) {
				return fmt.Errorf("checkpoint[%d] timestamp precedes previous checkpoint: %w", i, ErrAuditChecksumMismatch)
			}
		}

		if cp.To == StatusDegradedFallback {
			degradedSeen = true
		}

		isLast := i == len(rec.Checkpoints)-1
		if isLast {
			expectedLast := computeStepChecksum(rec, prevChecksum, cp.To, cp.Sequence, rec.DegradedFallbackUsed, finalReportHash)
			if !hmac.Equal([]byte(cp.Checksum), []byte(expectedLast)) {
				return fmt.Errorf("checkpoint[%d] chain checksum mismatch: %w", i, ErrAuditChecksumMismatch)
			}
		} else {
			matched := false
			if !reportAttached {
				withoutReport := computeStepChecksum(rec, prevChecksum, cp.To, cp.Sequence, degradedSeen, "")
				if hmac.Equal([]byte(cp.Checksum), []byte(withoutReport)) {
					matched = true
				}
			}
			if !matched && finalReportHash != "" {
				withReport := computeStepChecksum(rec, prevChecksum, cp.To, cp.Sequence, degradedSeen, finalReportHash)
				if hmac.Equal([]byte(cp.Checksum), []byte(withReport)) {
					matched = true
					reportAttached = true
				}
			}
			if !matched {
				return fmt.Errorf("checkpoint[%d] intermediate chain checksum mismatch: %w", i, ErrAuditChecksumMismatch)
			}
		}

		prevChecksum = cp.Checksum
	}

	last := rec.Checkpoints[len(rec.Checkpoints)-1]
	if last.To != rec.Status {
		return fmt.Errorf("final checkpoint status %q != record status %q: %w", last.To, rec.Status, ErrAuditChecksumMismatch)
	}
	if !hmac.Equal([]byte(last.Checksum), []byte(rec.AuditChecksum)) {
		return fmt.Errorf("final checkpoint checksum mismatch: %w", ErrAuditChecksumMismatch)
	}
	if len(rec.Checkpoints) >= 2 {
		prev := rec.Checkpoints[len(rec.Checkpoints)-2]
		if !hmac.Equal([]byte(prev.Checksum), []byte(rec.PrevChecksum)) {
			return fmt.Errorf("previous checkpoint checksum mismatch: %w", ErrAuditChecksumMismatch)
		}
	} else if rec.PrevChecksum != "" {
		return fmt.Errorf("initial checkpoint must have empty prev_checksum: %w", ErrAuditChecksumMismatch)
	}

	return nil
}

// SignCallbackPayload signs a webhook callback payload with HMAC-SHA256 using
// the versioned format "v1=<hex>".
func SignCallbackPayload(secret string, timestamp int64, payload []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(strconv.FormatInt(timestamp, 10)))
	_, _ = mac.Write([]byte("."))
	_, _ = mac.Write(payload)
	return "v1=" + hex.EncodeToString(mac.Sum(nil))
}

// VerifyCallbackSignature validates a versioned HMAC-SHA256 callback signature
// in constant time.
func VerifyCallbackSignature(secret string, timestamp int64, payload []byte, signature string) bool {
	if secret == "" || !strings.HasPrefix(signature, "v1=") {
		return false
	}
	expected := SignCallbackPayload(secret, timestamp, payload)
	return hmac.Equal([]byte(expected), []byte(signature))
}

func extractLithoHints(ctx context.Context, pdfBytes []byte) lithoHints {
	enrichCtx, cancel := context.WithTimeout(ctx, lithoEnrichTimeout)
	defer cancel()

	reader, err := litho.Open(enrichCtx, bytes.NewReader(pdfBytes), int64(len(pdfBytes)))
	if err != nil || reader == nil {
		return lithoHints{}
	}
	defer func() {
		_ = reader.Close()
	}()

	var hints lithoHints
	if pages, err := reader.PageCount(enrichCtx); err == nil && pages > 0 {
		hints.pageCount = pages
	}
	if meta, err := reader.Metadata(enrichCtx); err == nil && meta != nil {
		if title := strings.TrimSpace(meta["Title"]); title != "" {
			hints.title = title
		}
	}
	return hints
}

func countPDFPages(scan []byte) int {
	needle := []byte("/Type")
	count := 0
	pos := 0
	for {
		idx := bytes.Index(scan[pos:], needle)
		if idx < 0 {
			break
		}
		abs := pos + idx + len(needle)
		rest := bytes.TrimLeft(scan[abs:], " \t\r\n")
		if bytes.HasPrefix(rest, []byte("/Page")) {
			if len(rest) == len("/Page") || isPDFDelimiter(rest[len("/Page")]) {
				count++
			}
		}
		pos = abs
	}
	if count < 1 {
		return 1
	}
	return count
}

func findCatalogOffset(scan []byte) int {
	if idx := bytes.Index(scan, []byte("/Catalog")); idx >= 0 {
		return idx
	}
	return 0
}

func evalMarkInfo(scan []byte, catalogOff int) (ruleEvaluation, bool) {
	markIdx := bytes.Index(scan, []byte("/MarkInfo"))
	markedTrue := hasMarkedTrue(scan)
	passed := markIdx >= 0 && markedTrue

	offset := catalogOff
	length := len("/Catalog")
	grounded := false
	if markIdx >= 0 {
		offset = markIdx
		length = len("/MarkInfo")
		grounded = true
	}

	msg := "Document declares /MarkInfo << /Marked true >>."
	rec := "Maintain /MarkInfo << /Marked true >> in the document catalog."
	conf := 0.94
	if !passed {
		msg = "Document is missing /MarkInfo << /Marked true >>."
		rec = "Add /MarkInfo << /Marked true >> to the document catalog."
		conf = 0.92
	}

	return ruleEvaluation{
		finding: AccessibilityFinding{
			RuleID:         "ISO-14289-1:7.1-1",
			Clause:         "7.1",
			Category:       "mark_info",
			Severity:       SeverityCritical,
			Passed:         passed,
			Message:        msg,
			Recommendation: rec,
			Confidence:     conf,
			SourceSpan:     buildSourceSpan(scan, offset, length, 1, "/Catalog", "/Document/MarkInfo"),
		},
		grounded: grounded,
	}, passed
}

func evalStructTreeRoot(scan []byte, catalogOff int) (ruleEvaluation, bool) {
	idx := bytes.Index(scan, []byte("/StructTreeRoot"))
	passed := idx >= 0

	offset := catalogOff
	length := len("/Catalog")
	if passed {
		offset = idx
		length = len("/StructTreeRoot")
	}

	msg := "Document contains a logical /StructTreeRoot."
	rec := "Keep the structure tree synchronized with page content streams."
	conf := 0.95
	if !passed {
		msg = "Document lacks a /StructTreeRoot logical structure tree."
		rec = "Tag the PDF and attach a /StructTreeRoot dictionary to the catalog."
		conf = 0.93
	}

	return ruleEvaluation{
		finding: AccessibilityFinding{
			RuleID:         "ISO-14289-1:7.1-2",
			Clause:         "7.1",
			Category:       "struct_tree",
			Severity:       SeverityCritical,
			Passed:         passed,
			Message:        msg,
			Recommendation: rec,
			Confidence:     conf,
			SourceSpan:     buildSourceSpan(scan, offset, length, 1, "/Catalog", "/Document/StructTreeRoot"),
		},
		grounded: passed,
	}, passed
}

func evalDocumentLanguage(scan []byte, catalogOff int, hintLang string) (ruleEvaluation, string) {
	langVal, idx := extractPDFStringAttr(scan, []byte("/Lang"))
	matchLen := len("/Lang")
	if langVal == "" {
		langVal, idx, matchLen = extractXMPLang(scan)
	}
	passed := langVal != ""

	offset := catalogOff
	length := len("/Catalog")
	if passed && idx >= 0 {
		offset = idx
		length = matchLen
	}

	msg := fmt.Sprintf("Document specifies natural language %q.", langVal)
	rec := "Ensure language switches within content use span-level /Lang attributes."
	conf := 0.93
	if !passed {
		suggested := "en-US"
		if hintLang != "" {
			suggested = hintLang
		}
		msg = "Document catalog does not specify a natural language via /Lang."
		rec = fmt.Sprintf("Set /Lang (%s) on the PDF catalog dictionary.", suggested)
		conf = 0.90
	}

	return ruleEvaluation{
		finding: AccessibilityFinding{
			RuleID:         "ISO-14289-1:7.2-1",
			Clause:         "7.2",
			Category:       "language",
			Severity:       SeverityMajor,
			Passed:         passed,
			Message:        msg,
			Recommendation: rec,
			Confidence:     conf,
			SourceSpan:     buildSourceSpan(scan, offset, length, 1, "/Catalog", "/Document/Lang"),
		},
		grounded: passed && idx >= 0,
	}, langVal
}

func evalDocumentTitle(scan []byte, catalogOff int, lithoTitle string) (ruleEvaluation, string) {
	title, idx := extractPDFStringAttr(scan, []byte("/Title"))
	matchLen := len("/Title")
	if title == "" {
		title, idx, matchLen = extractXMPTitle(scan)
	}
	if title == "" && lithoTitle != "" {
		title = lithoTitle
	}
	passed := title != ""

	offset := catalogOff
	length := len("/Catalog")
	grounded := false
	if idx >= 0 {
		offset = idx
		length = matchLen
		grounded = true
	}

	msg := fmt.Sprintf("Document declares title %q.", title)
	rec := "Keep XMP dc:title aligned with the document Info /Title entry."
	conf := 0.92
	if !passed {
		msg = "Document is missing a non-empty /Title or XMP dc:title."
		rec = "Add a descriptive /Title in the Info dictionary and XMP dc:title metadata."
		conf = 0.90
	}

	return ruleEvaluation{
		finding: AccessibilityFinding{
			RuleID:         "ISO-14289-1:7.1-3",
			Clause:         "7.1",
			Category:       "title",
			Severity:       SeverityMajor,
			Passed:         passed,
			Message:        msg,
			Recommendation: rec,
			Confidence:     conf,
			SourceSpan:     buildSourceSpan(scan, offset, length, 1, "/Info", "/Document/Title"),
		},
		grounded: grounded,
	}, title
}

func evalDisplayDocTitle(scan []byte, catalogOff int) ruleEvaluation {
	vpIdx := bytes.Index(scan, []byte("/ViewerPreferences"))
	ddtIdx := bytes.Index(scan, []byte("/DisplayDocTitle"))
	passed := ddtIdx >= 0 && hasFollowingTrue(scan[ddtIdx+len("/DisplayDocTitle"):])

	offset := catalogOff
	length := len("/Catalog")
	grounded := false
	if ddtIdx >= 0 {
		offset = ddtIdx
		length = len("/DisplayDocTitle")
		grounded = true
	} else if vpIdx >= 0 {
		offset = vpIdx
		length = len("/ViewerPreferences")
		grounded = true
	}

	msg := "ViewerPreferences enables /DisplayDocTitle true."
	rec := "Preserve /DisplayDocTitle true so assistive tools announce the document title."
	conf := 0.93
	if !passed {
		msg = "ViewerPreferences does not enable /DisplayDocTitle true."
		rec = "Set /ViewerPreferences << /DisplayDocTitle true >> in the catalog."
		conf = 0.91
	}

	return ruleEvaluation{
		finding: AccessibilityFinding{
			RuleID:         "ISO-14289-1:7.1-4",
			Clause:         "7.1",
			Category:       "display_doc_title",
			Severity:       SeverityMinor,
			Passed:         passed,
			Message:        msg,
			Recommendation: rec,
			Confidence:     conf,
			SourceSpan:     buildSourceSpan(scan, offset, length, 1, "/Catalog", "/Document/ViewerPreferences"),
		},
		grounded: grounded,
	}
}

func evalFigureAltText(scan []byte, catalogOff int) ruleEvaluation {
	offsets := findNameOffsets(scan, []byte("/Figure"))
	if len(offsets) == 0 {
		return ruleEvaluation{
			finding: AccessibilityFinding{
				RuleID:         "ISO-14289-1:7.3-1",
				Clause:         "7.3",
				Category:       "figure_alt",
				Severity:       SeverityCritical,
				Passed:         true,
				Message:        "No /Figure structure elements detected.",
				Recommendation: "Provide /Alt descriptions whenever figures are added.",
				Confidence:     0.86,
				SourceSpan:     buildSourceSpan(scan, catalogOff, len("/Catalog"), 1, "/Catalog", "/Document"),
			},
			grounded: false,
		}
	}

	missingCount := 0
	firstMissingIdx := -1
	firstMissingNum := 0
	for i, off := range offsets {
		if !hasAltNearOffset(scan, off) {
			missingCount++
			if firstMissingIdx < 0 {
				firstMissingIdx = off
				firstMissingNum = i + 1
			}
		}
	}

	passed := missingCount == 0
	if passed {
		return ruleEvaluation{
			finding: AccessibilityFinding{
				RuleID:         "ISO-14289-1:7.3-1",
				Clause:         "7.3",
				Category:       "figure_alt",
				Severity:       SeverityCritical,
				Passed:         true,
				Message:        fmt.Sprintf("All %d /Figure element(s) include /Alt text.", len(offsets)),
				Recommendation: "Review alternative text for conciseness and accuracy.",
				Confidence:     0.91,
				SourceSpan:     buildSourceSpan(scan, offsets[0], len("/Figure"), 1, "/StructElem", "/Document/Figure[1]"),
			},
			grounded: true,
		}
	}

	return ruleEvaluation{
		finding: AccessibilityFinding{
			RuleID:         "ISO-14289-1:7.3-1",
			Clause:         "7.3",
			Category:       "figure_alt",
			Severity:       SeverityCritical,
			Passed:         false,
			Message:        fmt.Sprintf("%d of %d /Figure element(s) are missing /Alt text.", missingCount, len(offsets)),
			Recommendation: "Add a descriptive /Alt string to every /Figure structure element.",
			Confidence:     0.92,
			SourceSpan: buildSourceSpan(
				scan,
				firstMissingIdx,
				len("/Figure"),
				1,
				"/StructElem",
				fmt.Sprintf("/Document/Figure[%d]", firstMissingNum),
			),
		},
		grounded: true,
	}
}

func evalHeadingHierarchy(scan []byte, catalogOff int, tagged bool) ruleEvaluation {
	type headingHit struct {
		level  int
		offset int
	}

	var hits []headingHit
	for i := 0; i+2 < len(scan); i++ {
		if scan[i] == '/' && scan[i+1] == 'H' && scan[i+2] >= '1' && scan[i+2] <= '6' {
			if i+3 == len(scan) || isPDFDelimiter(scan[i+3]) {
				hits = append(hits, headingHit{
					level:  int(scan[i+2] - '0'),
					offset: i,
				})
			}
		}
	}

	if len(hits) == 0 {
		if tagged {
			return ruleEvaluation{
				finding: AccessibilityFinding{
					RuleID:         "ISO-14289-1:7.4.2-1",
					Clause:         "7.4.2",
					Category:       "heading_hierarchy",
					Severity:       SeverityMajor,
					Passed:         true,
					Message:        "No skipped heading levels detected in tagged document.",
					Recommendation: "Use sequential H1 through H6 tags when adding section headings.",
					Confidence:     0.82,
					SourceSpan:     buildSourceSpan(scan, catalogOff, len("/Catalog"), 1, "/Catalog", "/Document/Headings"),
				},
				grounded: false,
			}
		}
		return ruleEvaluation{
			finding: AccessibilityFinding{
				RuleID:         "ISO-14289-1:7.4.2-1",
				Clause:         "7.4.2",
				Category:       "heading_hierarchy",
				Severity:       SeverityMajor,
				Passed:         false,
				Message:        "Untagged document has no semantic heading structure (H1 through H6).",
				Recommendation: "Tag document headings sequentially starting from H1 without skipping levels.",
				Confidence:     0.88,
				SourceSpan:     buildSourceSpan(scan, catalogOff, len("/Catalog"), 1, "/Catalog", "/Document/Headings"),
			},
			grounded: false,
		}
	}

	prevLevel := 0
	for i, hit := range hits {
		if i == 0 && hit.level > 1 {
			return ruleEvaluation{
				finding: AccessibilityFinding{
					RuleID:         "ISO-14289-1:7.4.2-1",
					Clause:         "7.4.2",
					Category:       "heading_hierarchy",
					Severity:       SeverityMajor,
					Passed:         false,
					Message:        fmt.Sprintf("Heading hierarchy starts at H%d instead of H1.", hit.level),
					Recommendation: "Start the document heading outline at H1 and increment by one level at a time.",
					Confidence:     0.91,
					SourceSpan:     buildSourceSpan(scan, hit.offset, 3, 1, "/StructElem", fmt.Sprintf("/Document/H%d", hit.level)),
				},
				grounded: true,
			}
		}
		if prevLevel > 0 && hit.level > prevLevel+1 {
			return ruleEvaluation{
				finding: AccessibilityFinding{
					RuleID:         "ISO-14289-1:7.4.2-1",
					Clause:         "7.4.2",
					Category:       "heading_hierarchy",
					Severity:       SeverityMajor,
					Passed:         false,
					Message:        fmt.Sprintf("Heading level skipped from H%d to H%d.", prevLevel, hit.level),
					Recommendation: fmt.Sprintf("Insert an H%d heading before H%d to maintain a continuous outline.", prevLevel+1, hit.level),
					Confidence:     0.92,
					SourceSpan:     buildSourceSpan(scan, hit.offset, 3, 1, "/StructElem", fmt.Sprintf("/Document/H%d", hit.level)),
				},
				grounded: true,
			}
		}
		prevLevel = hit.level
	}

	return ruleEvaluation{
		finding: AccessibilityFinding{
			RuleID:         "ISO-14289-1:7.4.2-1",
			Clause:         "7.4.2",
			Category:       "heading_hierarchy",
			Severity:       SeverityMajor,
			Passed:         true,
			Message:        fmt.Sprintf("Verified %d heading tag(s) with valid nesting order.", len(hits)),
			Recommendation: "Maintain sequential heading levels when editing sections.",
			Confidence:     0.91,
			SourceSpan:     buildSourceSpan(scan, hits[0].offset, 3, 1, "/StructElem", fmt.Sprintf("/Document/H%d", hits[0].level)),
		},
		grounded: true,
	}
}

func evalTableHeaders(scan []byte, catalogOff int) ruleEvaluation {
	tableOffsets := findNameOffsets(scan, []byte("/Table"))
	if len(tableOffsets) == 0 {
		return ruleEvaluation{
			finding: AccessibilityFinding{
				RuleID:         "ISO-14289-1:7.5-1",
				Clause:         "7.5",
				Category:       "table_headers",
				Severity:       SeverityMajor,
				Passed:         true,
				Message:        "No /Table structure elements detected.",
				Recommendation: "Mark header cells with /TH whenever data tables are included.",
				Confidence:     0.86,
				SourceSpan:     buildSourceSpan(scan, catalogOff, len("/Catalog"), 1, "/Catalog", "/Document"),
			},
			grounded: false,
		}
	}

	thOffsets := findNameOffsets(scan, []byte("/TH"))
	passed := len(thOffsets) > 0

	if passed {
		return ruleEvaluation{
			finding: AccessibilityFinding{
				RuleID:         "ISO-14289-1:7.5-1",
				Clause:         "7.5",
				Category:       "table_headers",
				Severity:       SeverityMajor,
				Passed:         true,
				Message:        fmt.Sprintf("Detected %d /Table element(s) with %d /TH header cell(s).", len(tableOffsets), len(thOffsets)),
				Recommendation: "Verify /Scope attributes on complex multi-level table headers.",
				Confidence:     0.90,
				SourceSpan:     buildSourceSpan(scan, thOffsets[0], len("/TH"), 1, "/StructElem", "/Document/Table[1]/TH[1]"),
			},
			grounded: true,
		}
	}

	return ruleEvaluation{
		finding: AccessibilityFinding{
			RuleID:         "ISO-14289-1:7.5-1",
			Clause:         "7.5",
			Category:       "table_headers",
			Severity:       SeverityMajor,
			Passed:         false,
			Message:        fmt.Sprintf("Detected %d /Table element(s) with no /TH header cells.", len(tableOffsets)),
			Recommendation: "Tag table header cells with /TH and associate data cells via /Scope or /Headers.",
			Confidence:     0.91,
			SourceSpan:     buildSourceSpan(scan, tableOffsets[0], len("/Table"), 1, "/StructElem", "/Document/Table[1]"),
		},
		grounded: true,
	}
}

func evalEmbeddedFonts(scan []byte, catalogOff int) ruleEvaluation {
	fontOffsets := findNameOffsets(scan, []byte("/Font"))
	if len(fontOffsets) == 0 {
		return ruleEvaluation{
			finding: AccessibilityFinding{
				RuleID:         "ISO-14289-1:7.21.4-1",
				Clause:         "7.21.4",
				Category:       "embedded_fonts",
				Severity:       SeverityMajor,
				Passed:         true,
				Message:        "No unembedded /Font dictionaries detected.",
				Recommendation: "Embed all font programs when adding text content.",
				Confidence:     0.85,
				SourceSpan:     buildSourceSpan(scan, catalogOff, len("/Catalog"), 1, "/Catalog", "/Document/Fonts"),
			},
			grounded: false,
		}
	}

	embedIdx, embedLen := findFirstAny(scan, [][]byte{
		[]byte("/FontFile3"),
		[]byte("/FontFile2"),
		[]byte("/FontFile"),
	})
	passed := embedIdx >= 0

	if passed {
		return ruleEvaluation{
			finding: AccessibilityFinding{
				RuleID:         "ISO-14289-1:7.21.4-1",
				Clause:         "7.21.4",
				Category:       "embedded_fonts",
				Severity:       SeverityMajor,
				Passed:         true,
				Message:        "Embedded font program stream (/FontFile) detected.",
				Recommendation: "Ensure every referenced font subset includes a /ToUnicode CMap.",
				Confidence:     0.90,
				SourceSpan:     buildSourceSpan(scan, embedIdx, embedLen, 1, "/FontDescriptor", "/Document/Fonts"),
			},
			grounded: true,
		}
	}

	return ruleEvaluation{
		finding: AccessibilityFinding{
			RuleID:         "ISO-14289-1:7.21.4-1",
			Clause:         "7.21.4",
			Category:       "embedded_fonts",
			Severity:       SeverityMajor,
			Passed:         false,
			Message:        "Document references /Font dictionaries without embedded /FontFile streams.",
			Recommendation: "Embed all used fonts using /FontFile, /FontFile2, or /FontFile3 streams.",
			Confidence:     0.91,
			SourceSpan:     buildSourceSpan(scan, fontOffsets[0], len("/Font"), 1, "/Font", "/Document/Fonts"),
		},
		grounded: true,
	}
}

func evalReadingOrder(scan []byte, catalogOff int, hasStructTree bool) ruleEvaluation {
	structElemIdx := bytes.Index(scan, []byte("/StructElem"))
	tabsStructIdx := findTabsStructure(scan)
	kIdx := findNameOffset(scan, []byte("/K"))

	passed := hasStructTree && (structElemIdx >= 0 || tabsStructIdx >= 0 || kIdx >= 0)

	offset := catalogOff
	length := len("/Catalog")
	grounded := false
	switch {
	case structElemIdx >= 0:
		offset = structElemIdx
		length = len("/StructElem")
		grounded = true
	case tabsStructIdx >= 0:
		offset = tabsStructIdx
		length = len("/Tabs")
		grounded = true
	case kIdx >= 0:
		offset = kIdx
		length = len("/K")
		grounded = true
	}

	msg := "Logical reading order is anchored via structure elements and /K or /Tabs /S."
	rec := "Confirm visual layout order matches the structure tree traversal sequence."
	conf := 0.90
	if !passed {
		msg = "Document lacks logical reading order markers (/StructElem, /K, or /Tabs /S)."
		rec = "Define logical structure elements with ordered /K children and set /Tabs /S on each page."
		conf = 0.91
	}

	return ruleEvaluation{
		finding: AccessibilityFinding{
			RuleID:         "ISO-14289-1:7.2-2",
			Clause:         "7.2",
			Category:       "reading_order",
			Severity:       SeverityMajor,
			Passed:         passed,
			Message:        msg,
			Recommendation: rec,
			Confidence:     conf,
			SourceSpan:     buildSourceSpan(scan, offset, length, 1, "/StructTreeRoot", "/Document/ReadingOrder"),
		},
		grounded: grounded,
	}
}

func evalColorContrast(scan []byte, catalogOff int) ruleEvaluation {
	// Heuristic check for explicit low-contrast white-on-white or near-white text operators.
	whiteFillIdx := bytes.Index(scan, []byte("1 1 1 rg"))
	passed := whiteFillIdx < 0

	offset := catalogOff
	length := len("/Catalog")
	grounded := false
	msg := "No obvious zero-contrast white-on-white RGB fill operator detected."
	rec := "Verify foreground-to-background contrast ratios meet at least 4.5:1 (WCAG AA)."
	if !passed {
		offset = whiteFillIdx
		length = len("1 1 1 rg")
		grounded = true
		msg = "Potential low-contrast RGB fill operator (1 1 1 rg) detected."
		rec = "Ensure text rendered with light RGB fills sits on a dark background with >= 4.5:1 contrast."
	}

	return ruleEvaluation{
		finding: AccessibilityFinding{
			RuleID:         "ISO-14289-1:7.1-contrast",
			Clause:         "7.1",
			Category:       "contrast",
			Severity:       SeverityMinor,
			Passed:         passed,
			Message:        msg,
			Recommendation: rec,
			Confidence:     0.74,
			SourceSpan:     buildSourceSpan(scan, offset, length, 1, "/Page", "/Document/Contrast"),
		},
		grounded: grounded,
	}
}

func finalizeReportMetrics(
	report *AccessibilityReport,
	method string,
	groundedCount int,
	calibratedBoost float64,
) {
	totalWeight := 0.0
	passedWeight := 0.0
	passedChecks := 0
	failedChecks := 0
	confSum := 0.0

	for _, f := range report.Findings {
		w := severityWeight(f.Severity)
		totalWeight += w
		if f.Passed {
			passedWeight += w
			passedChecks++
		} else {
			failedChecks++
		}
		confSum += f.Confidence
	}

	rawScore := 0.0
	if totalWeight > 0 {
		rawScore = (passedWeight / totalWeight) * 100.0
	}
	rawScore = round2(clampFloat(rawScore, 0, 100))

	meanConf := 0.0
	if len(report.Findings) > 0 {
		meanConf = math.Round((confSum/float64(len(report.Findings)))*10000) / 10000
	}

	calScore := round2(clampFloat(rawScore+calibratedBoost, 0, 100))

	report.Score = calScore
	report.Confidence = meanConf
	report.Compliant = failedChecks == 0
	report.Calibration = CalibrationMetrics{
		RawScore:          rawScore,
		CalibratedScore:   calScore,
		MeanConfidence:    meanConf,
		CalibrationMethod: method,
		GroundedSpanCount: groundedCount,
		TotalChecks:       len(report.Findings),
		PassedChecks:      passedChecks,
		FailedChecks:      failedChecks,
	}
	report.ReportSHA256 = computeReportSHA256(report)
}

func severityWeight(sev Severity) float64 {
	switch sev {
	case SeverityCritical:
		return 18.0
	case SeverityMajor:
		return 10.0
	case SeverityMinor:
		return 5.0
	case SeverityInfo:
		return 2.0
	default:
		return 5.0
	}
}

func computeReportSHA256(report *AccessibilityReport) string {
	// The same findings must hash identically across runs. Exclude the
	// collection time and digest itself, but cover every finding and its span.
	normalized := *report
	normalized.ReportSHA256 = ""
	normalized.AnalyzedAt = time.Time{}
	data, err := json.Marshal(normalized)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func normalizeEnrichmentFinding(f AccessibilityFinding, ruleID string, pageCount int) AccessibilityFinding {
	f.RuleID = ruleID
	if strings.TrimSpace(f.Clause) == "" {
		f.Clause = "7.1"
	}
	if strings.TrimSpace(f.Category) == "" {
		f.Category = "reading_order"
	}
	if !isValidSeverity(f.Severity) {
		f.Severity = SeverityMinor
	}
	if strings.TrimSpace(f.Message) == "" {
		f.Message = "AI-assisted PDF/UA accessibility finding."
	}
	if strings.TrimSpace(f.Recommendation) == "" {
		f.Recommendation = "Review the referenced PDF structure element for PDF/UA conformance."
	}
	if math.IsNaN(f.Confidence) || math.IsInf(f.Confidence, 0) {
		f.Confidence = 0.70
	}
	f.Confidence = clampFloat(f.Confidence, 0, 1)

	if pageCount < 1 {
		pageCount = 1
	}
	if f.SourceSpan.Page < 1 {
		f.SourceSpan.Page = 1
	} else if f.SourceSpan.Page > pageCount {
		f.SourceSpan.Page = pageCount
	}
	if f.SourceSpan.ByteOffset < 0 {
		f.SourceSpan.ByteOffset = 0
	}
	if f.SourceSpan.ByteLength < 0 {
		f.SourceSpan.ByteLength = 0
	}
	if f.SourceSpan.CharStart < 0 {
		f.SourceSpan.CharStart = f.SourceSpan.ByteOffset
	}
	if f.SourceSpan.CharEnd < f.SourceSpan.CharStart {
		f.SourceSpan.CharEnd = f.SourceSpan.CharStart + f.SourceSpan.ByteLength
	}
	if strings.TrimSpace(f.SourceSpan.ObjectRef) == "" {
		f.SourceSpan.ObjectRef = "/Catalog"
	}
	if strings.TrimSpace(f.SourceSpan.TagPath) == "" {
		f.SourceSpan.TagPath = "/Document"
	}

	return f
}

func verifiedSpan(doc []byte, span SourceSpan, pages int) bool {
	off, n := span.ByteOffset, span.ByteLength
	if off < 0 || n < 1 || off > len(doc) || n > len(doc)-off || span.Page < 1 || span.Page > pages || span.Excerpt == "" || span.ObjectRef == "" {
		return false
	}
	if (span.CharStart != 0 || span.CharEnd != 0) && (span.CharStart != off || span.CharEnd != off+n) {
		return false
	}
	obj := findEnclosingObjectRef(doc, off)
	if obj == "" || (span.ObjectRef != obj && span.ObjectRef != strings.TrimSuffix(obj, " obj")+" R") {
		return false
	}
	window := doc[max(0, off-spanBackscanWindow):off]
	if bytes.LastIndex(window, []byte("endobj")) > bytes.LastIndex(window, []byte(" obj")) {
		return false
	}
	if n > spanMaxExcerptLen || bytes.Contains(doc[off:off+n], []byte("endobj")) {
		return false
	}
	return span.Excerpt == string(doc[off:off+n]) || span.Excerpt == extractExcerpt(doc, off, n)
}

func buildSourceSpan(
	scan []byte,
	offset int,
	length int,
	page int,
	defaultObjRef string,
	tagPath string,
) SourceSpan {
	if offset < 0 {
		offset = 0
	}
	if offset > len(scan) {
		offset = len(scan)
	}
	if length < 0 {
		length = 0
	}
	if offset+length > len(scan) {
		length = len(scan) - offset
	}
	if page < 1 {
		page = 1
	}

	objRef := findEnclosingObjectRef(scan, offset)
	if objRef == "" {
		objRef = defaultObjRef
	}

	excerpt := extractExcerpt(scan, offset, length)

	return SourceSpan{
		Page:       page,
		ObjectRef:  objRef,
		TagPath:    tagPath,
		ByteOffset: offset,
		ByteLength: length,
		CharStart:  offset,
		CharEnd:    offset + length,
		Excerpt:    excerpt,
	}
}

func findEnclosingObjectRef(scan []byte, offset int) string {
	start := max(0, offset-spanBackscanWindow)
	window := scan[start:offset]
	idx := bytes.LastIndex(window, []byte(" obj"))
	if idx < 0 {
		return ""
	}

	lineStart := bytes.LastIndexAny(window[:idx], "\r\n")
	if lineStart < 0 {
		lineStart = 0
	} else {
		lineStart++
	}

	candidate := strings.TrimSpace(string(window[lineStart : idx+len(" obj")]))
	fields := strings.Fields(candidate)
	if len(fields) == 3 && fields[2] == "obj" {
		if _, err1 := strconv.Atoi(fields[0]); err1 == nil {
			if _, err2 := strconv.Atoi(fields[1]); err2 == nil {
				return candidate
			}
		}
	}
	return ""
}

func extractExcerpt(scan []byte, offset, length int) string {
	if len(scan) == 0 {
		return ""
	}
	start := max(0, offset-spanExcerptRadius/2)
	end := min(len(scan), offset+length+spanExcerptRadius)
	if end-start > spanMaxExcerptLen {
		end = start + spanMaxExcerptLen
	}

	var b strings.Builder
	b.Grow(end - start)
	for i := start; i < end; i++ {
		c := scan[i]
		if c >= 0x20 && c < 0x7f {
			b.WriteByte(c)
		} else {
			b.WriteByte(' ')
		}
	}
	return strings.TrimSpace(b.String())
}

func hasMarkedTrue(scan []byte) bool {
	needle := []byte("/Marked")
	pos := 0
	for {
		idx := bytes.Index(scan[pos:], needle)
		if idx < 0 {
			return false
		}
		abs := pos + idx + len(needle)
		if hasFollowingTrue(scan[abs:]) {
			return true
		}
		pos = abs
	}
}

func hasFollowingTrue(rest []byte) bool {
	trimmed := bytes.TrimLeft(rest, " \t\r\n")
	if !bytes.HasPrefix(trimmed, []byte("true")) {
		return false
	}
	if len(trimmed) == len("true") {
		return true
	}
	return isPDFDelimiter(trimmed[len("true")])
}

func extractPDFStringAttr(scan []byte, key []byte) (string, int) {
	pos := 0
	for {
		idx := bytes.Index(scan[pos:], key)
		if idx < 0 {
			return "", -1
		}
		abs := pos + idx
		after := abs + len(key)
		if after < len(scan) && !isPDFDelimiter(scan[after]) {
			pos = after
			continue
		}
		rest := bytes.TrimLeft(scan[after:], " \t\r\n")
		if len(rest) > 0 && rest[0] == '(' {
			val := parsePDFLiteralString(rest)
			if val != "" {
				return val, abs
			}
		}
		if len(rest) > 1 && rest[0] == '<' && rest[1] != '<' {
			val := parsePDFHexString(rest)
			if val != "" {
				return val, abs
			}
		}
		pos = after
	}
}

func parsePDFLiteralString(b []byte) string {
	if len(b) < 2 || b[0] != '(' {
		return ""
	}
	depth := 1
	var out strings.Builder
	for i := 1; i < len(b) && i < 256; i++ {
		c := b[i]
		if c == '\\' && i+1 < len(b) {
			i++
			out.WriteByte(b[i])
			continue
		}
		if c == '(' {
			depth++
			out.WriteByte(c)
			continue
		}
		if c == ')' {
			depth--
			if depth == 0 {
				return strings.TrimSpace(out.String())
			}
			out.WriteByte(c)
			continue
		}
		if c >= 0x20 && c < 0x7f {
			out.WriteByte(c)
		}
	}
	return ""
}

func parsePDFHexString(b []byte) string {
	end := bytes.IndexByte(b[1:min(len(b), 256)], '>')
	if end <= 0 {
		return ""
	}
	rawHex := strings.Map(func(r rune) rune {
		if (r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F') {
			return r
		}
		return -1
	}, string(b[1:1+end]))
	if len(rawHex)%2 == 1 {
		rawHex += "0"
	}
	decoded, err := hex.DecodeString(rawHex)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if r >= 0x20 && r < 0x7f {
			return r
		}
		return -1
	}, string(decoded)))
}

func extractXMPLang(scan []byte) (string, int, int) {
	needle := []byte("xml:lang=\"")
	idx := bytes.Index(scan, needle)
	if idx < 0 {
		return "", -1, 0
	}
	rest := scan[idx+len(needle):]
	end := bytes.IndexByte(rest[:min(len(rest), maxLangLen+1)], '"')
	if end <= 0 {
		return "", -1, 0
	}
	return strings.TrimSpace(string(rest[:end])), idx, len(needle) + end + 1
}

func extractXMPTitle(scan []byte) (string, int, int) {
	openTag := []byte("<dc:title>")
	idx := bytes.Index(scan, openTag)
	if idx < 0 {
		return "", -1, 0
	}
	windowEnd := min(len(scan), idx+512)
	window := scan[idx:windowEnd]
	liStart := bytes.Index(window, []byte("<rdf:li"))
	if liStart < 0 {
		return "", -1, 0
	}
	gt := bytes.IndexByte(window[liStart:], '>')
	if gt < 0 {
		return "", -1, 0
	}
	contentStart := liStart + gt + 1
	closeTag := bytes.Index(window[contentStart:], []byte("</rdf:li>"))
	if closeTag <= 0 {
		return "", -1, 0
	}
	return strings.TrimSpace(string(window[contentStart : contentStart+closeTag])), idx, len(openTag)
}

func findNameOffsets(scan []byte, name []byte) []int {
	var offsets []int
	pos := 0
	for {
		idx := bytes.Index(scan[pos:], name)
		if idx < 0 {
			break
		}
		abs := pos + idx
		after := abs + len(name)
		if after == len(scan) || isPDFDelimiter(scan[after]) {
			offsets = append(offsets, abs)
		}
		pos = after
	}
	return offsets
}

func findNameOffset(scan []byte, name []byte) int {
	pos := 0
	for {
		idx := bytes.Index(scan[pos:], name)
		if idx < 0 {
			return -1
		}
		abs := pos + idx
		after := abs + len(name)
		if after == len(scan) || isPDFDelimiter(scan[after]) {
			return abs
		}
		pos = after
	}
}

func findFirstAny(scan []byte, needles [][]byte) (int, int) {
	best := -1
	bestLen := 0
	for _, n := range needles {
		idx := bytes.Index(scan, n)
		if idx >= 0 && (best < 0 || idx < best || (idx == best && len(n) > bestLen)) {
			best = idx
			bestLen = len(n)
		}
	}
	return best, bestLen
}

func hasAltNearOffset(scan []byte, offset int) bool {
	winStart := max(0, offset-figureAttrWindowBytes/2)
	winEnd := min(len(scan), offset+figureAttrWindowBytes)

	// Clamp to the enclosing PDF object boundary (obj ... endobj).
	if lastEndObj := bytes.LastIndex(scan[winStart:offset], []byte("endobj")); lastEndObj >= 0 {
		winStart = winStart + lastEndObj + len("endobj")
	}
	if lastObj := bytes.LastIndex(scan[winStart:offset], []byte(" obj")); lastObj >= 0 {
		winStart = winStart + lastObj + len(" obj")
	}
	if nextEndObj := bytes.Index(scan[offset:winEnd], []byte("endobj")); nextEndObj >= 0 {
		winEnd = offset + nextEndObj
	}

	// Clamp further to the enclosing balanced PDF dictionary (<< ... >>).
	depth := 0
	for i := offset - 2; i >= winStart; i-- {
		if scan[i] == '>' && scan[i+1] == '>' {
			depth++
			i--
		} else if scan[i] == '<' && scan[i+1] == '<' {
			if depth == 0 {
				winStart = i
				break
			}
			depth--
			i--
		}
	}

	depth = 0
	for i := offset; i+1 < winEnd; i++ {
		if scan[i] == '<' && scan[i+1] == '<' {
			depth++
			i++
		} else if scan[i] == '>' && scan[i+1] == '>' {
			if depth == 0 {
				winEnd = i + 2
				break
			}
			depth--
			i++
		}
	}

	if winEnd <= winStart {
		return false
	}
	val, _ := extractPDFStringAttr(scan[winStart:winEnd], []byte("/Alt"))
	return val != ""
}

func findTabsStructure(scan []byte) int {
	needle := []byte("/Tabs")
	pos := 0
	for {
		idx := bytes.Index(scan[pos:], needle)
		if idx < 0 {
			return -1
		}
		abs := pos + idx
		rest := bytes.TrimLeft(scan[abs+len(needle):], " \t\r\n")
		if bytes.HasPrefix(rest, []byte("/S")) {
			if len(rest) == 2 || isPDFDelimiter(rest[2]) {
				return abs
			}
		}
		pos = abs + len(needle)
	}
}

func isPDFDelimiter(b byte) bool {
	switch b {
	case ' ', '\t', '\r', '\n', '\f', 0x00, '(', ')', '<', '>', '[', ']', '{', '}', '/', '%':
		return true
	default:
		return false
	}
}

func clampFloat(v, minVal, maxVal float64) float64 {
	if v < minVal {
		return minVal
	}
	if v > maxVal {
		return maxVal
	}
	return v
}

func round2(v float64) float64 {
	return math.Round(v*100) / 100
}
