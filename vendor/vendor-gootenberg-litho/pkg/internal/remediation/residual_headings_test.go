package remediation

import (
	"context"
	"errors"
	"testing"

	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/compliance"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/core/ast"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/models"
)

// TestRemediatePDFUA1KeepsASkippedHeadingLevel pins what a PDF/UA-1
// remediation does with headings that skip a level (ISO 14289-1, 7.4.2): no
// fixer renumbers them, since a heading's level is the author's meaning, and
// the report states the violation as a residual. The H3 below the second H1
// skips H2.
func TestRemediatePDFUA1KeepsASkippedHeadingLevel(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	headings := map[int]ast.PdfName{6: "H1", 7: "H2", 8: "H1", 9: "H3"}
	doc, alloc := newTestDoc(t, buildStructPDF(
		"<< /Type /Catalog /Pages 2 0 R /StructTreeRoot 4 0 R /MarkInfo << /Marked true >> /Lang (en) >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /StructParents 0 >>",
		"<< /Type /StructTreeRoot /K [5 0 R] /ParentTree << /Nums [0 [6 0 R 7 0 R 8 0 R 9 0 R]] >> >>",
		"<< /Type /StructElem /S /Document /P 4 0 R /K [6 0 R 7 0 R 8 0 R 9 0 R] >>",
		"<< /Type /StructElem /S /H1 /P 5 0 R /Pg 3 0 R /K 0 >>",
		"<< /Type /StructElem /S /H2 /P 5 0 R /Pg 3 0 R /K 1 >>",
		"<< /Type /StructElem /S /H1 /P 5 0 R /Pg 3 0 R /K 2 >>",
		"<< /Type /StructElem /S /H3 /P 5 0 R /Pg 3 0 R /K 3 >>",
	))
	rep, err := RemediatePDFUA(ctx, doc, alloc, models.PDFUA1, Options{})
	if err != nil {
		t.Fatalf("RemediatePDFUA: %v", err)
	}

	residual := 0
	for _, e := range rep.Residual {
		var v compliance.Violation
		if errors.As(e, &v) && v.Rule == compliance.Rule_14289_1_7_4_2_t01 {
			residual++
		}
	}
	if residual != 1 {
		t.Errorf("7.4.2 t1 residuals = %d, want 1 (residuals %v)", residual, rep.Residual)
	}

	for objNum, want := range headings {
		obj, ok := alloc.Pending()[objNum]
		if !ok {
			continue
		}
		dict, ok := obj.(ast.PdfDict)
		if !ok {
			t.Errorf("object %d rewritten as %T", objNum, obj)
			continue
		}
		if got := dict["S"]; got != want {
			t.Errorf("object %d /S = %v, want %v kept", objNum, got, want)
		}
	}
}
