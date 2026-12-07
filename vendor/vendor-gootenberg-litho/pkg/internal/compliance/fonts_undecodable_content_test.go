package compliance

import (
	"bytes"
	"context"
	"fmt"
	"testing"

	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/core/document"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/models"
)

// TestFontEmbeddingCheckedWhenContentIsCutShort pins that a page whose content
// stream is cut short still has the fonts its surviving operators select
// judged.
//
// veraPDF reads the operators a Flate stream decodes before it ends, and the
// filter chain keeps those bytes. A stream that fails to decode before its
// first byte reads as no content instead, as it does for veraPDF (see
// [TestContentStreamDecode_ReadsAsVeraPDF]).
//
// # Corpus evidence
//
//   - pdfjs issue17190_1.pdf: declares one unembedded TrueType font behind a
//     truncated Flate stream, and veraPDF 1.30.2 reports the embedding
//     failure while litho reported nothing at all.
func TestFontEmbeddingCheckedWhenContentIsCutShort(t *testing.T) {
	t.Parallel()

	shows := []byte("BT /F1 12 Tf 10 10 Td (A) Tj ET\n")
	for i := range 400 {
		shows = fmt.Appendf(shows, "%d %d m\n", i, i)
	}
	cut := flateEncoded(t, shows)
	cut = cut[:len(cut)/2]
	truncatedFlate := fmt.Sprintf("<< /Length %d /Filter /FlateDecode >>\nstream\n%s\nendstream", len(cut), cut)

	data := cyclePDF(
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 4 0 R"+
			" /Resources << /Font << /F1 5 0 R >> >> >>",
		truncatedFlate,
		"<< /Type /Font /Subtype /TrueType /BaseFont /Arial /FirstChar 32 /LastChar 32"+
			" /Widths [500] /Encoding /WinAnsiEncoding /FontDescriptor 6 0 R >>",
		// A descriptor with no /FontFile2: the font program is not embedded.
		"<< /Type /FontDescriptor /FontName /Arial /Flags 32 /FontBBox [0 0 1000 1000]"+
			" /ItalicAngle 0 /Ascent 900 /Descent -200 /CapHeight 700 /StemV 80 >>",
	)

	doc, err := document.NewDocument(context.Background(), bytes.NewReader(data), int64(len(data)), nil)
	if err != nil {
		t.Fatalf("NewDocument: %v", err)
	}
	viols, err := ValidatePDFA(context.Background(), doc, models.PDFA2b)
	if err != nil {
		t.Fatalf("ValidatePDFA: %v", err)
	}

	got := 0
	for _, e := range viols {
		if v, ok := e.(Violation); ok && v.Rule.Clause == "6.2.11.4.1" {
			got++
		}
	}
	if got == 0 {
		t.Error("no 6.2.11.4.1 violation: a font the operators of a stream cut short select was skipped as unused")
	}
}

// TestFontEmbeddingSkippedForUndecodableFilter pins the other half: a content
// stream whose /Filter names something litho cannot decode at all is left
// unparsed on purpose, and its fonts stay out of scope.
//
// veraPDF does not parse that stream either, so checking every declared font
// against it would report defects veraPDF never raises. The bad filter has its
// own rule (ISO 19005-2, 6.1.7.2).
func TestFontEmbeddingSkippedForUndecodableFilter(t *testing.T) {
	t.Parallel()

	const badFilter = "<< /Length 5 /Filter /Flatedecode >>\nstream\nhello\nendstream"

	data := cyclePDF(
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 4 0 R"+
			" /Resources << /Font << /F1 5 0 R >> >> >>",
		badFilter,
		"<< /Type /Font /Subtype /TrueType /BaseFont /Arial /FirstChar 32 /LastChar 32"+
			" /Widths [500] /Encoding /WinAnsiEncoding /FontDescriptor 6 0 R >>",
		"<< /Type /FontDescriptor /FontName /Arial /Flags 32 /FontBBox [0 0 1000 1000]"+
			" /ItalicAngle 0 /Ascent 900 /Descent -200 /CapHeight 700 /StemV 80 >>",
	)

	doc, err := document.NewDocument(context.Background(), bytes.NewReader(data), int64(len(data)), nil)
	if err != nil {
		t.Fatalf("NewDocument: %v", err)
	}
	viols, err := ValidatePDFA(context.Background(), doc, models.PDFA2b)
	if err != nil {
		t.Fatalf("ValidatePDFA: %v", err)
	}

	for _, e := range viols {
		if v, ok := e.(Violation); ok && v.Rule.Clause == "6.2.11.4.1" {
			t.Error("6.2.11.4.1 reported for a stream litho deliberately does not parse")
			return
		}
	}
}
