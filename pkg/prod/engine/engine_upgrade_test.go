package engine_test

import (
	"bytes"
	"context"
	"image/png"
	"strings"
	"testing"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/engine"
)

func TestEngineRealISO32000QPDFAndImageCapabilities(t *testing.T) {
	ctx := context.Background()

	// 1. Real PDF Links + Outlines + StructTreeRoot + AcroForm + 3D + Deterministic ID
	pdfA, err := engine.BuildPDF(
		[][]string{
			{"Cover & Table of Contents"},
			{"Section 1: Financial Table & Signature"},
		},
		engine.PDFOptions{
			Title:             "Full ISO 32000 Verification",
			DeterministicSeed: "seed-42",
			Links: []engine.PDFLink{
				{SourcePage: 1, TargetPage: 2, Title: "Section 1", Rect: [4]float64{54, 700, 320, 720}},
			},
			TaggedTable: &engine.PDFTaggedTable{
				Summary: "Quarterly Revenue Table",
				Headers: []string{"Quarter", "Revenue"},
				Rows:    4,
			},
			ThreeDStream:  []byte("U3D\x00\x01\x02\x03CAD_MODEL"),
			ThreeDSubtype: "U3D",
			AcroFormFields: []engine.PDFAcroField{
				{Name: "CFO_Signature", FieldType: "Sig", Page: 2, Rect: [4]float64{72, 120, 280, 160}, Required: true},
				{Name: "Signing_Date", FieldType: "Tx", Page: 2, Rect: [4]float64{300, 120, 440, 160}, Required: true},
			},
		},
	)
	if err != nil {
		t.Fatalf("BuildPDF failed: %v", err)
	}
	pdfB, err := engine.BuildPDF(
		[][]string{
			{"Cover & Table of Contents"},
			{"Section 1: Financial Table & Signature"},
		},
		engine.PDFOptions{
			Title:             "Full ISO 32000 Verification",
			DeterministicSeed: "seed-42",
			Links: []engine.PDFLink{
				{SourcePage: 1, TargetPage: 2, Title: "Section 1", Rect: [4]float64{54, 700, 320, 720}},
			},
			TaggedTable: &engine.PDFTaggedTable{
				Summary: "Quarterly Revenue Table",
				Headers: []string{"Quarter", "Revenue"},
				Rows:    4,
			},
			ThreeDStream:  []byte("U3D\x00\x01\x02\x03CAD_MODEL"),
			ThreeDSubtype: "U3D",
			AcroFormFields: []engine.PDFAcroField{
				{Name: "CFO_Signature", FieldType: "Sig", Page: 2, Rect: [4]float64{72, 120, 280, 160}, Required: true},
				{Name: "Signing_Date", FieldType: "Tx", Page: 2, Rect: [4]float64{300, 120, 440, 160}, Required: true},
			},
		},
	)
	if err != nil {
		t.Fatalf("second BuildPDF failed: %v", err)
	}
	if !bytes.Equal(pdfA, pdfB) {
		t.Fatalf("expected byte-identical deterministic PDF output")
	}
	for _, token := range []string{"/Subtype /Link", "/Type /Outlines", "/StructTreeRoot", "/MarkInfo << /Marked true >>", "/Subtype /3D", "/AcroForm", "/Subtype /Widget", "/FT /Sig", "/ID [<"} {
		if !bytes.Contains(pdfA, []byte(token)) {
			t.Fatalf("expected PDF to contain %q", token)
		}
	}
	chk, err := engine.RunQPDFCheck(ctx, pdfA)
	if err != nil || !chk.Valid || chk.PageCount != 2 {
		t.Fatalf("RunQPDFCheck failed: chk=%+v err=%v", chk, err)
	}

	// 2. Real QPDF AES-256 Encryption
	encPDF, _, encInfo, err := engine.RunQPDFEncryptAES256(ctx, pdfA, "user-secret", "owner-secret", true, false)
	if err != nil {
		t.Fatalf("RunQPDFEncryptAES256 failed: %v", err)
	}
	if !bytes.Contains(encPDF, []byte("/Encrypt")) {
		t.Fatalf("expected encrypted PDF to contain /Encrypt dictionary")
	}
	if !strings.Contains(encInfo, "256") && !strings.Contains(encInfo, "R = 6") {
		t.Fatalf("expected qpdf --show-encryption to report AES-256 R=6, got: %s", encInfo)
	}

	// 3. Real QPDF PDF/A-3b XML Attachment
	xmlData := []byte(`<?xml version="1.0" encoding="UTF-8"?><rsm:CrossIndustryInvoice/>`)
	attPDF, _, list, err := engine.RunQPDFAddAttachment(ctx, pdfA, xmlData, "factur-x.xml", "text/xml")
	if err != nil {
		t.Fatalf("RunQPDFAddAttachment failed: %v", err)
	}
	if len(list) == 0 || !strings.Contains(strings.Join(list, " "), "factur-x.xml") {
		t.Fatalf("expected factur-x.xml in qpdf --list-attachments, got: %v", list)
	}
	if len(attPDF) <= len(pdfA) {
		t.Fatalf("expected attached PDF to be larger than base PDF")
	}

	// 4. Real Ghostscript CMYK Optimization
	cmykPDF, inkPages, _, err := engine.RunGSOptimizeCMYK(ctx, pdfA)
	if err != nil {
		t.Fatalf("RunGSOptimizeCMYK failed: %v", err)
	}
	if len(cmykPDF) == 0 || len(inkPages) == 0 {
		t.Fatalf("expected CMYK PDF and ink coverage pages, got bytes=%d pages=%d", len(cmykPDF), len(inkPages))
	}

	// 5. Real 2D Lanczos-3 PNG Upscaling
	srcPNG, err := engine.GenerateSyntheticPNG(32, 24, "test-seed")
	if err != nil {
		t.Fatalf("GenerateSyntheticPNG failed: %v", err)
	}
	up, err := engine.UpscalePNG(srcPNG, 3, true)
	if err != nil {
		t.Fatalf("UpscalePNG failed: %v", err)
	}
	if up.DstWidth != 96 || up.DstHeight != 72 {
		t.Fatalf("expected 96x72 upscaled PNG, got %dx%d", up.DstWidth, up.DstHeight)
	}
	decoded, err := png.Decode(bytes.NewReader(up.PNGBytes))
	if err != nil {
		t.Fatalf("decode upscaled PNG failed: %v", err)
	}
	if decoded.Bounds().Dx() != 96 || decoded.Bounds().Dy() != 72 {
		t.Fatalf("decoded upscaled PNG dimensions mismatch: %v", decoded.Bounds())
	}
}
