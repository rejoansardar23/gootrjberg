package compliance

import (
	"context"
	"testing"

	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/core/ast"
)

func TestCheckNeedsRenderingKey(t *testing.T) {
	t.Parallel()
	present := ast.PdfDict{"NeedsRendering": ast.PdfBool(true)}

	if v := checkNeedsRenderingKey(present, 2); len(v) != 1 ||
		v[0].Rule.Clause != "6.4.2" || v[0].Rule.TestNumber != 2 ||
		v[0].Rule.Specification != "ISO_19005_2" {
		t.Errorf("part 2 with /NeedsRendering: got %v, want one ISO_19005_2 §6.4.2 t02 violation", v)
	}
	if v := checkNeedsRenderingKey(present, 4); len(v) != 1 || v[0].Rule.Specification != "ISO_19005_4" {
		t.Errorf("part 4 with /NeedsRendering: got %v, want a PDF/A-4 violation", v)
	}
	if v := checkNeedsRenderingKey(ast.PdfDict{}, 2); len(v) != 0 {
		t.Errorf("catalog without /NeedsRendering must not flag, got %v", v)
	}
}

// TestCheckVersionPart4_CatalogOnly pins that ISO 19005-4 §6.1.12 constrains
// only the catalog /Version key: an absent /Version conforms even when the file
// header is not 2.0 (that is §6.1.2 t1's job). Before this, litho fell back to
// the header version and fired §6.1.12 on every non-2.0 file.
func TestCheckVersionPart4_CatalogOnly(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		catalog ast.PdfDict
		wantFir bool
	}{
		{"absent /Version conforms despite 1.7 header", ast.PdfDict{}, false},
		{"catalog /Version 1.4 fires", ast.PdfDict{"Version": ast.PdfName("1.4")}, true},
		{"catalog /Version 2.0 conforms", ast.PdfDict{"Version": ast.PdfName("2.0")}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := checkVersionPart4(tc.catalog)
			if (len(got) > 0) != tc.wantFir {
				t.Errorf("checkVersionPart4 fired=%v, want %v (got %v)", len(got) > 0, tc.wantFir, got)
			}
		})
	}
}

// TestCheckInfoDictPart4_T04AndT05Independent pins that PDF/A-4 §6.1.3 t4
// (/Info requires /PieceInfo) and t5 (/Info may only contain /ModDate) fire
// independently: an /Info with extra keys and no /PieceInfo must report BOTH,
// not stop at t4. Previously litho returned after t4 and missed t5.
func TestCheckInfoDictPart4_T04AndT05Independent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	has := func(vs []Violation, r Rule) bool {
		for _, v := range vs {
			if v.Rule == r {
				return true
			}
		}
		return false
	}
	t4 := Rule_19005_4_6_1_3_t04
	t5 := Rule_19005_4_6_1_3_t05

	// obj 2 = /Info with an extra key beyond /ModDate.
	doc, cat := objsDocPDF(t,
		"<< /Type /Catalog >>",
		"<< /ModDate (D:20200101000000Z) /Creator (Acme) >>",
	)
	doc.Index.Trailer["Info"] = ast.PdfIndirectRef{ObjectNum: 2}

	// No /PieceInfo in catalog + extra key: both t4 and t5 fire.
	got := checkInfoDictPart4(ctx, doc, cat)
	if !has(got, t4) || !has(got, t5) {
		t.Errorf("want both t4 and t5, got t4=%v t5=%v (%v)", has(got, t4), has(got, t5), got)
	}

	// With /PieceInfo: t4 clears, t5 still fires (extra key).
	catPI := ast.PdfDict{"PieceInfo": ast.PdfDict{}}
	got = checkInfoDictPart4(ctx, doc, catPI)
	if has(got, t4) || !has(got, t5) {
		t.Errorf("with PieceInfo want only t5, got t4=%v t5=%v", has(got, t4), has(got, t5))
	}
}
