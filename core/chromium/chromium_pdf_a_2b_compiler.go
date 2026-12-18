package chromium

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/models"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/pdf"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/summaryfont"
)

const (
	defaultPageWidthPt  = 612.0
	defaultPageHeightPt = 792.0
	pointsPerInch       = 72.0
	checksumHexLen      = 64
)

// CompiledPlan is the deterministic execution plan produced by [CompilePipeline].
type CompiledPlan struct {
	OrderedNodes []PipelineNode `json:"ordered_nodes"`
	Depth        int            `json:"depth"`
	PlanChecksum string         `json:"plan_checksum"`
}

// CompilePipeline validates req, expands a canonical default DAG when no custom
// pipeline is provided, topologically orders all nodes deterministically using
// Kahn's algorithm, enforces complexity limits, and computes a SHA-256 checksum.
func CompilePipeline(req *RenderRequest) (*CompiledPlan, error) {
	if err := req.NormalizeAndValidate(); err != nil {
		return nil, err
	}

	nodes := req.Pipeline
	if len(nodes) == 0 {
		nodes = canonicalPipelineNodes()
	}

	if len(nodes) > MaxPipelineNodes {
		return nil, fmt.Errorf("%w: pipeline has %d nodes, maximum is %d", ErrPipelineTooComplex, len(nodes), MaxPipelineNodes)
	}

	nodeByID := make(map[string]PipelineNode, len(nodes))
	inDegree := make(map[string]int, len(nodes))
	dependents := make(map[string][]string, len(nodes))

	for _, n := range nodes {
		id := strings.TrimSpace(n.ID)
		if id == "" {
			return nil, fmt.Errorf("%w: pipeline node id must not be empty", ErrInvalidSchema)
		}
		if !isAllowedPipelineOp(n.Op) {
			return nil, fmt.Errorf("%w: pipeline node %q has unsupported op %q", ErrInvalidSchema, id, n.Op)
		}
		if _, exists := nodeByID[id]; exists {
			return nil, fmt.Errorf("%w: duplicate pipeline node id %q", ErrInvalidSchema, id)
		}
		copied := PipelineNode{
			ID:        id,
			Op:        n.Op,
			DependsOn: dedupeAndSortStrings(n.DependsOn),
			Params:    n.Params,
		}
		nodeByID[id] = copied
		inDegree[id] = 0
	}

	for id, n := range nodeByID {
		for _, dep := range n.DependsOn {
			if dep == id {
				return nil, fmt.Errorf("%w: node %q depends on itself", ErrPipelineCycle, id)
			}
			if _, exists := nodeByID[dep]; !exists {
				return nil, fmt.Errorf("%w: node %q depends on unknown node %q", ErrInvalidSchema, id, dep)
			}
			dependents[dep] = append(dependents[dep], id)
			inDegree[id]++
		}
	}

	for dep := range dependents {
		slices.Sort(dependents[dep])
	}

	ready := make([]string, 0, len(nodes))
	depth := make(map[string]int, len(nodes))
	for id, deg := range inDegree {
		if deg == 0 {
			ready = append(ready, id)
			depth[id] = 1
		}
	}
	slices.Sort(ready)

	ordered := make([]PipelineNode, 0, len(nodes))
	maxDepth := 0

	for len(ready) > 0 {
		currID := ready[0]
		ready = ready[1:]

		ordered = append(ordered, nodeByID[currID])
		if depth[currID] > maxDepth {
			maxDepth = depth[currID]
		}

		for _, nextID := range dependents[currID] {
			if depth[currID]+1 > depth[nextID] {
				depth[nextID] = depth[currID] + 1
			}
			inDegree[nextID]--
			if inDegree[nextID] == 0 {
				ready = insertSorted(ready, nextID)
			}
		}
	}

	if len(ordered) != len(nodes) {
		return nil, fmt.Errorf("%w: dependency cycle detected in pipeline", ErrPipelineCycle)
	}

	if maxDepth > MaxPipelineDepth {
		return nil, fmt.Errorf("%w: pipeline depth %d exceeds maximum %d", ErrPipelineTooComplex, maxDepth, MaxPipelineDepth)
	}

	checksum, err := computePlanChecksum(req, ordered)
	if err != nil {
		return nil, fmt.Errorf("compute pipeline checksum: %w", err)
	}

	return &CompiledPlan{
		OrderedNodes: ordered,
		Depth:        maxDepth,
		PlanChecksum: checksum,
	}, nil
}

// CanTransition reports whether moving from state from to state to is allowed
// by the R01-F01 finite state machine.
func CanTransition(from, to JobStatus) bool {
	switch from {
	case StatusPending:
		return to == StatusValidated || to == StatusFailed
	case StatusValidated:
		return to == StatusRendering || to == StatusDegradedFallback || to == StatusFailed
	case StatusRendering:
		return to == StatusRemediating || to == StatusDegradedFallback || to == StatusFailed
	case StatusRemediating:
		return to == StatusCompleted || to == StatusDegradedFallback || to == StatusFailed
	case StatusCompleted, StatusDegradedFallback, StatusFailed:
		return false
	default:
		return false
	}
}

// ComputeAuditChecksum computes the deterministic SHA-256 hex digest over the
// canonical audit fields of rec.
func ComputeAuditChecksum(rec *StateRecord) string {
	if rec == nil {
		return ""
	}
	// Length-delimited JSON fields avoid delimiter collisions. Only a terminal
	// checkpoint binds the output, which does not exist at earlier stages.
	detail := ""
	if n := len(rec.Checkpoints); n > 0 {
		detail = rec.Checkpoints[n-1].Detail
	}
	fields := []any{
		rec.ID, rec.TenantID, rec.IdempotencyKey, rec.Status, rec.PrevChecksum, rec.StepCount,
		rec.PayloadSHA256, rec.PDFProfile, rec.CorrelationID, rec.CreatedAt, rec.UpdatedAt, detail,
	}
	if isTerminalStatus(rec.Status) {
		fields = append(fields, rec.PDFSHA256, rec.PDFBytes, rec.DegradedFallbackUsed, rec.Error)
	}
	data, err := json.Marshal(fields)
	if err != nil {
		return ""
	}
	return digestHex(data)
}

func digestHex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// TransitionState validates the requested state transition, advances the audit
// chain on rec, and appends a [StateCheckpoint].
func TransitionState(rec *StateRecord, to JobStatus, detail string, now time.Time) error {
	if rec == nil {
		return fmt.Errorf("%w: state record is nil", ErrInvalidTransition)
	}
	if !CanTransition(rec.Status, to) {
		return fmt.Errorf("%w: cannot transition from %q to %q", ErrInvalidTransition, rec.Status, to)
	}

	ts := now.UTC()
	from := rec.Status
	rec.PrevChecksum = rec.AuditChecksum
	rec.StepCount++
	rec.Status = to
	if to == StatusDegradedFallback {
		rec.DegradedFallbackUsed = true
	}
	rec.UpdatedAt = ts
	rec.Checkpoints = append(rec.Checkpoints, StateCheckpoint{
		Sequence:  rec.StepCount,
		From:      from,
		To:        to,
		Timestamp: ts,
		Detail:    detail,
	})
	rec.AuditChecksum = ComputeAuditChecksum(rec)
	rec.Checkpoints[len(rec.Checkpoints)-1].Checksum = rec.AuditChecksum
	return nil
}

// VerifyAuditChain validates checkpoint sequencing, state-machine transitions,
// checkpoint links, and the final [StateRecord.AuditChecksum].
func VerifyAuditChain(rec *StateRecord) error {
	if rec == nil {
		return fmt.Errorf("%w: state record is nil", ErrAuditChecksumMismatch)
	}
	if rec.StepCount != len(rec.Checkpoints) {
		return fmt.Errorf("%w: step_count %d does not match checkpoint count %d", ErrAuditChecksumMismatch, rec.StepCount, len(rec.Checkpoints))
	}

	if len(rec.PayloadJSON) > 0 && digestHex(rec.PayloadJSON) != rec.PayloadSHA256 {
		return fmt.Errorf("%w: payload digest", ErrAuditChecksumMismatch)
	}
	if rec.PDFBase64 != "" || rec.PDFBytes != 0 || rec.PDFSHA256 != "" {
		data, err := base64.StdEncoding.Strict().DecodeString(rec.PDFBase64)
		if err != nil || len(data) == 0 || len(data) > maxArtifactBytes || len(data) != rec.PDFBytes || digestHex(data) != rec.PDFSHA256 ||
			(rec.Status != StatusCompleted && rec.Status != StatusDegradedFallback) {
			return fmt.Errorf("%w: artifact digest or size", ErrAuditChecksumMismatch)
		}
	}
	if rec.DegradedFallbackUsed != (rec.Status == StatusDegradedFallback) || (rec.Error != nil && rec.Status != StatusFailed) {
		return fmt.Errorf("%w: inconsistent outcome", ErrAuditChecksumMismatch)
	}
	v := *rec
	v.Status, v.StepCount, v.Checkpoints, v.PrevChecksum, v.UpdatedAt = StatusPending, 0, nil, "", rec.CreatedAt
	v.AuditChecksum = ComputeAuditChecksum(&v)
	for i, cp := range rec.Checkpoints {
		if cp.Sequence != i+1 || cp.From != v.Status || cp.Timestamp.Before(v.UpdatedAt) || !isValidHexChecksum(cp.Checksum) {
			return fmt.Errorf("%w: invalid checkpoint %d", ErrAuditChecksumMismatch, i+1)
		}
		if err := TransitionState(&v, cp.To, cp.Detail, cp.Timestamp); err != nil || v.AuditChecksum != cp.Checksum {
			return fmt.Errorf("%w: checkpoint %d", ErrAuditChecksumMismatch, i+1)
		}
	}
	if v.Status != rec.Status || v.PrevChecksum != rec.PrevChecksum || v.AuditChecksum != rec.AuditChecksum || !v.UpdatedAt.Equal(rec.UpdatedAt) {
		return fmt.Errorf("%w: final state", ErrAuditChecksumMismatch)
	}
	return nil
}

var fallbackResources = summaryfont.Prepare(func(ctx context.Context, alphabet string) []byte {
	data, err := tryLithoRemediatePDFA2b(ctx, buildDeterministicBaselinePDFA2b(nil, alphabet))
	if err != nil {
		return nil
	}
	return data
})

// GenerateDeterministicFallbackPDFA2b builds a deterministic, valid PDF/A-2b
// summary document without launching a browser. Never return the unremediated draft.
func GenerateDeterministicFallbackPDFA2b(ctx context.Context, req *RenderRequest, jobID string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("fallback pdf/a-2b generation canceled: %w", err)
	}

	if resources := fallbackResources(); resources != nil {
		return validatedPDFA2b(ctx, buildSummary(req, jobID, resources))
	}
	basePDF := buildDeterministicBaselinePDFA2b(req, jobID)

	return tryLithoRemediatePDFA2b(ctx, basePDF)
}

func canonicalPipelineNodes() []PipelineNode {
	return []PipelineNode{
		{ID: "validate", Op: "validate"},
		{ID: "render_chromium", Op: "render_chromium", DependsOn: []string{"validate"}},
		{ID: "remediate_pdfa2b", Op: "remediate_pdfa2b", DependsOn: []string{"render_chromium"}},
		{ID: "checksum", Op: "checksum", DependsOn: []string{"remediate_pdfa2b"}},
	}
}

func isAllowedPipelineOp(op string) bool {
	switch op {
	case "validate", "render_chromium", "remediate_pdfa2b", "checksum", "metadata_stamp":
		return true
	default:
		return false
	}
}

func dedupeAndSortStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	for _, s := range in {
		trimmed := strings.TrimSpace(s)
		if trimmed != "" {
			out = append(out, trimmed)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func insertSorted(list []string, val string) []string {
	idx, _ := slices.BinarySearch(list, val)
	return slices.Insert(list, idx, val)
}

func computePlanChecksum(req *RenderRequest, ordered []PipelineNode) (string, error) {
	type planHashInput struct {
		SchemaVersion string         `json:"schema_version"`
		SourceType    string         `json:"source_type"`
		PDFProfile    string         `json:"pdf_profile"`
		OrderedNodes  []PipelineNode `json:"ordered_nodes"`
	}
	raw, err := json.Marshal(planHashInput{
		SchemaVersion: req.SchemaVersion,
		SourceType:    req.SourceType,
		PDFProfile:    req.PDFProfile,
		OrderedNodes:  ordered,
	})
	if err != nil {
		return "", fmt.Errorf("marshal plan hash input: %w", err)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

func isValidHexChecksum(s string) bool {
	if len(s) != checksumHexLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isDigit := c >= '0' && c <= '9'
		isHexLower := c >= 'a' && c <= 'f'
		if !isDigit && !isHexLower {
			return false
		}
	}
	return true
}

// Litho lazily indexes installed fonts once for all conversions using this option.
var remediationFonts = pdf.WithSystemFonts()

func tryLithoRemediatePDFA2b(ctx context.Context, input []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("context canceled before litho remediation: %w", err)
	}
	reader, err := pdf.Open(ctx, bytes.NewReader(input), int64(len(input)))
	if err != nil {
		return nil, fmt.Errorf("open fallback pdf with litho: %w", err)
	}
	defer func() {
		_ = reader.Close()
	}()

	writer := pdf.NewWriter(reader)
	defer func() {
		_ = writer.Close()
	}()

	if _, err := writer.RemediatePDFA(ctx, models.PDFA2b, summaryfont.Option()); err != nil {
		return nil, fmt.Errorf("remediate fallback pdf to pdf/a-2b: %w", err)
	}

	var out bytes.Buffer
	if err := writer.WriteTo(ctx, &out); err != nil {
		return nil, fmt.Errorf("write remediated fallback pdf: %w", err)
	}
	return validatedPDFA2b(ctx, out.Bytes())
}

// Validate the serialized artifact, including the final cross-reference table.
func validatedPDFA2b(ctx context.Context, data []byte) ([]byte, error) {
	if len(data) > maxArtifactBytes {
		return nil, fmt.Errorf("PDF exceeds %d bytes", maxArtifactBytes)
	}
	r, err := pdf.Open(ctx, bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, fmt.Errorf("reopen PDF/A-2b: %w", err)
	}
	defer func() { _ = r.Close() }()
	violations, err := r.ValidatePDFAReport(ctx, models.PDFA2b)
	if err != nil {
		return nil, fmt.Errorf("validate PDF/A-2b: %w", err)
	}
	if len(violations) > 0 {
		return nil, fmt.Errorf("PDF/A-2b has %d remaining violations", len(violations))
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("PDF/A-2b validation interrupted: %w", err)
	}
	return data, nil
}

func buildDeterministicBaselinePDFA2b(req *RenderRequest, jobID string) []byte {
	return buildSummary(req, jobID, nil)
}

func buildSummary(req *RenderRequest, jobID string, resources *summaryfont.Resources) []byte {
	widthPt := defaultPageWidthPt
	heightPt := defaultPageHeightPt
	sourceSummary := "source: unknown"
	profile := PDFProfilePDFA2b

	if req != nil {
		if req.Options.PaperWidth > 0 {
			widthPt = req.Options.PaperWidth * pointsPerInch
		}
		if req.Options.PaperHeight > 0 {
			heightPt = req.Options.PaperHeight * pointsPerInch
		}
		if req.Options.Landscape {
			widthPt, heightPt = heightPt, widthPt
		}
		if req.PDFProfile != "" {
			profile = req.PDFProfile
		}
		switch req.SourceType {
		case "html":
			sum := sha256.Sum256([]byte(req.HTML))
			sourceSummary = fmt.Sprintf("Source: html (%d bytes, sha256:%s)", len(req.HTML), hex.EncodeToString(sum[:8]))
		case "url":
			sanitizedURL := sanitizeURLForFallback(req.URL)
			if len(sanitizedURL) > 96 {
				sanitizedURL = sanitizedURL[:96]
			}
			sourceSummary = fmt.Sprintf("Source: url (%s)", sanitizedURL)
		default:
			sourceSummary = fmt.Sprintf("Source: %s", req.SourceType)
		}
	}

	if jobID == "" {
		jobID = "unassigned"
	}

	lines := []string{
		"gootrjberg R01-F01 Deterministic PDF/A-2b Fallback",
		fmt.Sprintf("Job ID: %s", jobID),
		fmt.Sprintf("Profile: %s", profile),
		sourceSummary,
		"Mode: degraded_fallback (Chromium unavailable, deterministic artifact generated)",
	}

	var streamBuf bytes.Buffer
	// Place all five lines inside the requested media box. A fixed Letter
	// baseline would put the whole summary above a landscape page.
	longest := 1
	for _, line := range lines {
		longest = max(longest, len(line))
	}
	margin := min(54.0, widthPt/16, heightPt/10)
	size := min(12.0, (widthPt-2*margin)/float64(longest), (heightPt-2*margin)/(1.5*float64(len(lines))))
	fmt.Fprintf(&streamBuf, "BT\n/F1 %.6f Tf\n%.6f %.6f Td\n%.6f TL\n", size, margin, heightPt-margin-size, 1.5*size)
	for i, line := range lines {
		if i > 0 {
			streamBuf.WriteString("T*\n")
		}
		streamBuf.WriteString("(")
		streamBuf.WriteString(escapePDFText(line))
		streamBuf.WriteString(") Tj\n")
	}
	streamBuf.WriteString("ET\n")
	contentBytes := streamBuf.Bytes()

	xmpBytes := buildDeterministicXMP(jobID, profile)
	docIDHex := computeDeterministicDocID(jobID, sourceSummary, profile)
	if resources != nil {
		return resources.Render(contentBytes, xmpBytes, widthPt, heightPt, docIDHex)
	}

	objects := []string{
		"1 0 obj\n<< /Type /Catalog /Pages 2 0 R /MarkInfo << /Marked true >> /Metadata 6 0 R /OutputIntents [ 7 0 R ] >>\nendobj\n",
		"2 0 obj\n<< /Type /Pages /Kids [ 3 0 R ] /Count 1 >>\nendobj\n",
		fmt.Sprintf("3 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 %.2f %.2f] /Resources << /Font << /F1 4 0 R >> >> /Contents 5 0 R >>\nendobj\n", widthPt, heightPt),
		"4 0 obj\n<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding >>\nendobj\n",
		fmt.Sprintf("5 0 obj\n<< /Length %d >>\nstream\n%sendstream\nendobj\n", len(contentBytes), string(contentBytes)),
		fmt.Sprintf("6 0 obj\n<< /Type /Metadata /Subtype /XML /Length %d >>\nstream\n%sendstream\nendobj\n", len(xmpBytes), string(xmpBytes)),
		"7 0 obj\n<< /Type /OutputIntent /S /GTS_PDFA1 /OutputConditionIdentifier (sRGB IEC61966-2.1) /RegistryName (http://www.color.org) /Info (sRGB IEC61966-2.1) >>\nendobj\n",
	}

	var out bytes.Buffer
	out.WriteString("%PDF-1.7\n%\xe2\xe3\xcf\xd3\n")

	offsets := make([]int, len(objects)+1)
	for i, obj := range objects {
		offsets[i+1] = out.Len()
		out.WriteString(obj)
	}

	xrefOffset := out.Len()
	fmt.Fprintf(&out, "xref\n0 %d\n", len(objects)+1)
	out.WriteString("0000000000 65535 f \n")
	for i := 1; i <= len(objects); i++ {
		fmt.Fprintf(&out, "%010d 00000 n \n", offsets[i])
	}

	fmt.Fprintf(&out, "trailer\n<< /Size %d /Root 1 0 R /ID [<%s> <%s>] >>\nstartxref\n%d\n%%%%EOF\n",
		len(objects)+1, docIDHex, docIDHex, xrefOffset)

	return out.Bytes()
}

func sanitizeURLForFallback(raw string) string {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return "redacted"
	}
	clean := url.URL{
		Scheme: parsed.Scheme,
		Host:   parsed.Host,
		Path:   parsed.Path,
	}
	return clean.String()
}

func buildDeterministicXMP(jobID, profile string) []byte {
	safeJobID := escapeXMLText(jobID)
	safeProfile := escapeXMLText(profile)
	xmp := fmt.Sprintf(`<?xpacket begin="" id="W5M0MpCehiHzreSzNTczkc9d"?>
<x:xmpmeta xmlns:x="adobe:ns:meta/">
 <rdf:RDF xmlns:rdf="http://www.w3.org/1999/02/22-rdf-syntax-ns#">
  <rdf:Description rdf:about=""
    xmlns:pdfaid="http://www.aiim.org/pdfa/ns/id/"
    xmlns:dc="http://purl.org/dc/elements/1.1/"
    xmlns:xmp="http://ns.adobe.com/xap/1.0/"
    pdfaid:part="2"
    pdfaid:conformance="B">
   <dc:title>
    <rdf:Alt>
     <rdf:li xml:lang="x-default">gootrjberg %s fallback %s</rdf:li>
    </rdf:Alt>
   </dc:title>
   <xmp:CreatorTool>gootrjberg-r01-f01-fallback</xmp:CreatorTool>
  </rdf:Description>
 </rdf:RDF>
</x:xmpmeta>
<?xpacket end="w"?>`, safeProfile, safeJobID)
	return []byte(xmp)
}

func computeDeterministicDocID(jobID, sourceSummary, profile string) string {
	sum := sha256.Sum256([]byte(jobID + "|" + sourceSummary + "|" + profile))
	return hex.EncodeToString(sum[:16])
}

func escapePDFText(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\\', c == '(', c == ')':
			b.WriteByte('\\')
			b.WriteByte(c)
		case c >= 0x20 && c <= 0x7e:
			b.WriteByte(c)
		default:
			b.WriteByte(' ')
		}
	}
	return b.String()
}

func escapeXMLText(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch c {
		case '&':
			b.WriteString("&amp;")
		case '<':
			b.WriteString("&lt;")
		case '>':
			b.WriteString("&gt;")
		case '"':
			b.WriteString("&quot;")
		case '\'':
			b.WriteString("&apos;")
		default:
			if c >= 0x20 && c <= 0x7e {
				b.WriteByte(c)
			} else {
				b.WriteByte(' ')
			}
		}
	}
	return b.String()
}
