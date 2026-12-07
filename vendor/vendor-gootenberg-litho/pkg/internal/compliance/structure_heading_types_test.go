package compliance

import (
	"context"
	"testing"

	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/core/ast"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/core/document"
)

// TestHeadingNesting_ByStandardType pins that ISO 14289-1 §7.4.2 t1 reads a
// heading's level from its standard type, as veraPDF's SEHn object does.
//
// # Corpus evidence
//
//   - govdocs thread_000_000838.pdf: maps "Heading 1" to "Heading 5" onto H1
//     to H5 through its role map and skips levels; veraPDF reports each skip,
//     while litho read the names as written and found no heading at all.
func TestHeadingNesting_ByStandardType(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		roleMap string
		k       string
		fires   bool
	}{
		{
			"a role-mapped H2 opening the document", "/RoleMap << /Heading#202 /H2 >>",
			"[<< /S /Heading#202 >>]", true,
		},
		{
			"role-mapped headings in order", "/RoleMap << /Heading#201 /H1 /Heading#202 /H2 >>",
			"[<< /S /Heading#201 >> << /S /Heading#202 >>]", false,
		},
		{
			"an H3 opening the document", "",
			"[<< /S /H3 >>]", true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			doc, _ := objsDocPDF(t,
				"<< /Type /Catalog >>",
				"<< /Type /StructTreeRoot "+tt.roleMap+" /K "+tt.k+" >>",
			)
			root, err := document.ResolveDict(ctx, doc, ast.PdfIndirectRef{ObjectNum: 2})
			if err != nil {
				t.Fatalf("resolve root: %v", err)
			}
			var results []Violation
			walkStructureTree(ctx, doc, root, "PDF/UA-1", &results)
			if fired := hasRule(results, Rule_14289_1_7_4_2_t01); fired != tt.fires {
				t.Errorf("7.4.2 t1 fired = %v, want %v (%v)", fired, tt.fires, results)
			}
		})
	}
}

// TestHeadingNesting_AgainstThePreviousHeading pins ISO 14289-1, 7.4.2 t1 as
// the profile tests it (hasCorrectNestingLevel on SEHn): each H1 to H6, in the
// tree's depth-first document order, is judged against the heading right
// before it, starting from 0. A heading one level deeper or any number of
// levels higher passes; one that goes down by more than one level fails, and
// so does a first heading other than H1. Each case was measured against
// veraPDF 1.30.4, which reports the same count.
func TestHeadingNesting_AgainstThePreviousHeading(t *testing.T) {
	t.Parallel()

	const roleMap = "/RoleMap << /Heading1 /H1 /Heading2 /H2 /Heading3 /H3 /MyH3 /Heading3 >>"
	tests := []struct {
		name string
		k    string
		want int
	}{
		{"H1 then H3 skips H2", "[<< /S /H1 >> << /S /H3 >>]", 1},
		{"going up by any amount", "[<< /S /H1 >> << /S /H2 >> << /S /H3 >> << /S /H1 >>]", 0},
		{"going up then down one at a time", "[<< /S /H1 >> << /S /H2 >> << /S /H3 >> << /S /H4 >> << /S /H2 >> << /S /H3 >>]", 0},
		{"repeated levels", "[<< /S /H1 >> << /S /H1 >> << /S /H2 >> << /S /H2 >> << /S /H3 >>]", 0},
		{"H3 under a second H1 skips H2", "[<< /S /H1 >> << /S /H2 >> << /S /H1 >> << /S /H3 >> << /S /H4 >> << /S /H1 >>]", 1},
		{"a first H2", "[<< /S /H2 >> << /S /H3 >>]", 1},
		{"a first H3", "[<< /S /H3 >>]", 1},
		{
			"a skip across two sections",
			"[<< /S /Sect /K [<< /S /H1 >> << /S /H2 >>] >> << /S /Sect /K [<< /S /H1 >> << /S /H3 >>] >>]", 1,
		},
		{
			"nested sections in order",
			"[<< /S /Sect /K [<< /S /H1 >> << /S /Sect /K [<< /S /H2 >> << /S /Sect /K [<< /S /H3 >>] >>] >>] >> << /S /Sect /K [<< /S /H2 >>] >>]", 0,
		},
		{
			"depth-first, not breadth-first",
			"[<< /S /Sect /K [<< /S /H1 >> << /S /Sect /K [<< /S /H2 >>] >>] >> << /S /Sect /K [<< /S /H3 >>] >>]", 0,
		},
		{
			"a deeper H1 before a shallower H3",
			"[<< /S /Sect /K [<< /S /Sect /K [<< /S /H1 >>] >> << /S /H3 >>] >> << /S /H2 >>]", 1,
		},
		{"headings under Part and Div", "[<< /S /Part /K [<< /S /Div /K [<< /S /H1 >>] >>] >> << /S /Div /K [<< /S /H3 >>] >>]", 1},
		{"a heading inside a heading's sibling", "[<< /S /H1 /K [<< /S /P >>] >> << /S /H3 /K [<< /S /P >>] >>]", 1},
		{"role-mapped headings that skip", "[<< /S /Heading1 >> << /S /Heading3 >>]", 1},
		{"role-mapped headings in order", "[<< /S /Heading1 >> << /S /Heading2 >>]", 0},
		{"a role map chain to H3", "[<< /S /Heading1 >> << /S /MyH3 >>]", 1},
		{"generic H alone", "[<< /S /Sect /K [<< /S /H >> << /S /P >>] >> << /S /Sect /K [<< /S /H >> << /S /P >>] >>]", 0},
		{"a generic H leaves the sequence", "[<< /S /H >> << /S /H1 >> << /S /H3 >>]", 1},
		{"H7 is no heading", "[<< /S /H1 >> << /S /H7 >>]", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			doc, _ := objsDocPDF(t,
				"<< /Type /Catalog >>",
				"<< /Type /StructTreeRoot "+roleMap+" /K [<< /S /Document /K "+tt.k+" >>] >>",
			)
			root, err := document.ResolveDict(ctx, doc, ast.PdfIndirectRef{ObjectNum: 2})
			if err != nil {
				t.Fatalf("resolve root: %v", err)
			}
			var results []Violation
			walkStructureTree(ctx, doc, root, "PDF/UA-1", &results)
			if got := countRule(results, Rule_14289_1_7_4_2_t01); got != tt.want {
				t.Errorf("7.4.2 t1 fired %d times, want %d (%v)", got, tt.want, results)
			}
		})
	}
}

// TestOneHeadingKid pins ISO 14289-1, 7.4.4 t1 as the profile tests it: on
// every structure element, over its kids' standard types, where the role map
// decides each type and a Div, Part, or NonStruct kid contributes its own
// kids. An element fails once however many H it holds, and the structure tree
// root, no structure element, is not judged. Each case was measured against
// veraPDF 1.30.4, which reports the same count.
func TestOneHeadingKid(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		k    string // the structure tree root's /K
		want int
	}{
		{"two H under the root", "[<< /S /H >> << /S /H >>]", 0},
		{"two H in a section", "[<< /S /Sect /K [<< /S /H >> << /S /P >> << /S /H >>] >>]", 1},
		{"three H in a section", "[<< /S /Sect /K [<< /S /H >> << /S /H >> << /S /H >>] >>]", 1},
		{"one H in each of two sections", "[<< /S /Sect /K [<< /S /H >> << /S /P >>] >> << /S /Sect /K [<< /S /H >>] >>]", 0},
		{"two names mapped to H", "[<< /S /Sect /K [<< /S /MyH >> << /S /MyH >>] >>]", 1},
		{"an H beside a name mapped to P", "[<< /S /Sect /K [<< /S /H >> << /S /Hx >>] >>]", 0},
		{"an H inside a Div beside an H", "[<< /S /Sect /K [<< /S /Div /K [<< /S /H >>] >> << /S /H >>] >>]", 1},
		{"an H inside a Part beside an H", "[<< /S /Sect /K [<< /S /Part /K [<< /S /H >>] >> << /S /H >>] >>]", 1},
		{"one H in each of two NonStruct", "[<< /S /Sect /K [<< /S /NonStruct /K [<< /S /H >>] >> << /S /NonStruct /K [<< /S /H >>] >>] >>]", 1},
		{"two H in a Div under the root", "[<< /S /Div /K [<< /S /H >> << /S /H >>] >>]", 1},
		{"two H under a typeless element", "[<< /S /Sect /K [<< /Type /StructElem /K [<< /S /H >> << /S /H >>] >>] >>]", 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			doc, _ := objsDocPDF(t,
				"<< /Type /Catalog >>",
				"<< /Type /StructTreeRoot /RoleMap << /MyH /H /Hx /P >> /K "+tt.k+" >>",
			)
			root, err := document.ResolveDict(ctx, doc, ast.PdfIndirectRef{ObjectNum: 2})
			if err != nil {
				t.Fatalf("resolve root: %v", err)
			}
			var results []Violation
			walkStructureTree(ctx, doc, root, "PDF/UA-1", &results)
			if got := countRule(results, Rule_14289_1_7_4_4_t01); got != tt.want {
				t.Errorf("7.4.4 t1 fired %d times, want %d (%v)", got, tt.want, results)
			}
		})
	}
}
