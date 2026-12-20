package engine_test

import (
	"context"
	"strings"
	"testing"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/engine"
)

func TestNativePDFAndQPDFAndGhostscriptEngines(t *testing.T) {
	ctx := context.Background()
	pdfBytes, err := engine.BuildPDF(
		[][]string{
			{"Page 1: Gootrjberg Production Verification", "Invoice Total: USD 1250.00"},
			{"Page 2: Spot Color & Imposition Target"},
			{"Page 3: Archival Verification"},
			{"Page 4: Closing Signature Sheet"},
		},
		engine.PDFOptions{
			Title:       "Gootrjberg E2E PDF",
			PDFXProfile: "PDF/X-6",
			SpotInks:    []string{"PANTONE 485 C"},
		},
	)
	if err != nil {
		t.Fatalf("BuildPDF failed: %v", err)
	}

	chk, err := engine.RunQPDFCheck(ctx, pdfBytes)
	if err != nil || !chk.Valid || chk.PageCount != 4 {
		t.Fatalf("RunQPDFCheck failed: %+v err=%v", chk, err)
	}

	imposed, _, err := engine.RunQPDFImpose(ctx, pdfBytes, []int{4, 1, 2, 3})
	if err != nil {
		t.Fatalf("RunQPDFImpose failed: %v", err)
	}
	imposedChk, err := engine.RunQPDFCheck(ctx, imposed)
	if err != nil || !imposedChk.Valid || imposedChk.PageCount != 4 {
		t.Fatalf("imposed pdf invalid: %+v err=%v", imposedChk, err)
	}

	inkPages, _, err := engine.RunGhostscriptInkCov(ctx, pdfBytes)
	if err != nil || len(inkPages) == 0 {
		t.Fatalf("RunGhostscriptInkCov failed: pages=%+v err=%v", inkPages, err)
	}

	plates, _, err := engine.RunGhostscriptSeparations(ctx, pdfBytes, 72)
	if err != nil || len(plates) == 0 {
		t.Fatalf("RunGhostscriptSeparations failed: plates=%+v err=%v", plates, err)
	}

	text, _, err := engine.RunPDFToText(ctx, pdfBytes)
	if err != nil {
		t.Fatalf("RunPDFToText failed: %v", err)
	}
	if !strings.Contains(text, "Invoice Total") {
		t.Fatalf("expected extracted PDF text to contain 'Invoice Total', got %q", text)
	}
}

func TestVectorBarcodeBrailleDXFSTEMIXBRLFHIR(t *testing.T) {
	c128 := engine.GenerateCode128SVG("GS1-0123456789", 72)
	if !strings.Contains(c128, "<svg") || !strings.Contains(c128, "<rect") {
		t.Fatalf("invalid Code128 SVG")
	}
	qr := engine.GenerateQRSVG("https://id.gs1.org/01/09506000134352", 6)
	if !strings.Contains(qr, "<svg") || !strings.Contains(qr, "<rect") {
		t.Fatalf("invalid QR SVG")
	}

	brf, uni, cells := engine.GenerateBrailleBRF("The quick patient 42", 2)
	if cells == 0 || brf == "" || uni == "" {
		t.Fatalf("invalid Braille generation: brf=%q cells=%d", brf, cells)
	}
	pef := engine.GenerateBraillePEF("Discharge", uni, 40, 25)
	if !strings.Contains(pef, "<pef") || !strings.Contains(pef, "<row>") {
		t.Fatalf("invalid PEF XML")
	}
	tactile := engine.GenerateTactileSVG(uni)
	if !strings.Contains(tactile, "<circle") {
		t.Fatalf("invalid tactile SVG")
	}

	dxf := "0\nSECTION\n2\nENTITIES\n0\nLINE\n8\nWALLS\n10\n0\n20\n0\n11\n100\n21\n50\n0\nCIRCLE\n8\nPIPES\n10\n50\n20\n25\n40\n10\n0\nENDSEC\n0\nEOF\n"
	dxfRes := engine.ParseAndRenderDXFToSVG(dxf, 1.5)
	if dxfRes.EntityCount != 2 || !strings.Contains(dxfRes.SVG, "<line") || !strings.Contains(dxfRes.SVG, "<circle") {
		t.Fatalf("unexpected DXF parse result: %+v", dxfRes)
	}

	mathSVG, mathToks := engine.RenderSTEMToSVG("LaTeX", `\int_0^\infty \alpha dx`)
	if mathToks == 0 || !strings.Contains(mathSVG, "∫") {
		t.Fatalf("unexpected Math SVG: %s", mathSVG)
	}
	chemSVG, atoms := engine.RenderSTEMToSVG("SMILES", "CC(=O)OC1=CC=CC=C1C(=O)O")
	if atoms < 6 || !strings.Contains(chemSVG, "<line") {
		t.Fatalf("unexpected SMILES SVG: atoms=%d", atoms)
	}

	facts, err := engine.ParseIXBRLFacts(`<html><body><ix:nonFraction name="us-gaap:Revenues" contextRef="FY2025" unitRef="USD">14250000</ix:nonFraction></body></html>`)
	if err != nil || len(facts) != 1 || facts[0].Name != "us-gaap:Revenues" || facts[0].Value != "14250000" {
		t.Fatalf("unexpected iXBRL facts: %+v err=%v", facts, err)
	}

	fhir, err := engine.ParseFHIRClinical(`{"resourceType":"Bundle","id":"pat-99","entry":[{"resource":{"resourceType":"Patient"}},{"resource":{"resourceType":"Observation"}}]}`)
	if err != nil || fhir.ResourceCount != 2 || !strings.Contains(fhir.HTML, "HL7 FHIR Bundle") {
		t.Fatalf("unexpected FHIR parse result: %+v err=%v", fhir, err)
	}
}
