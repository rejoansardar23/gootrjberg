package compliance

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/core/ast"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/core/document"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/models"
)

// TestContentStreamHexStringsReportsEveryFinding pins that a page contributes
// every hex-string finding it carries, not just its first.
//
// ISO 19005-1, 6.1.6 splits into two independent tests: t1 an odd digit count,
// t2 a character outside 0-9/A-F/a-f. veraPDF keys both on the CosString, so a
// page holding two of each answers four times. Stopping at the page's first
// finding reported t1 once and lost t2 altogether, since the odd-digit string
// came first in the stream.
func TestContentStreamHexStringsReportsEveryFinding(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Two odd-digit strings, then two carrying a non-hex character.
	content := "BT /F1 12 Tf 50 700 Td <41424> Tj <43444> Tj <4142ZZ> Tj <4344ZZ> Tj ET"
	doc, catalog := objsDocPDF(t,
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 4 0 R >>",
		"<< /Length "+strconv.Itoa(len(content))+" >>\nstream\n"+content+"\nendstream",
	)

	got := checkContentStreamFormat(ctx, buildValidationCtx(ctx, doc, catalog, "PDF/A-1b"))

	var odd, invalid int
	for _, v := range got {
		switch v.Rule {
		case Rule_19005_1_6_1_6_t01:
			odd++
		case Rule_19005_1_6_1_6_t02:
			invalid++
		default:
			t.Errorf("unexpected rule %s test %d", v.Rule.Clause, v.Rule.TestNumber)
		}
	}
	if odd != 2 {
		t.Errorf("odd-digit findings = %d, want 2", odd)
	}
	if invalid != 2 {
		t.Errorf("invalid-character findings = %d, want 2", invalid)
	}
}

// TestContentStreamExponentOperands pins the rule a number written with an
// exponent answers to in a page content stream. ISO 32000-1, 7.3.3 gives a
// number no exponent, and the content parse reads the stream as veraPDF does
// (BaseParser.readNumber and PDFStreamParser.nextOperator): the number ends at
// the exponent letter, and the letter up to the next digit is an operator ISO
// 32000-1 does not define, ISO 19005-1, 6.2.10 t1 and ISO 19005-2, 6.2.2 t1,
// once per token where an operand stands. Inside an array, a dictionary or an
// inline image dictionary it is a syntax error no rule states, which makes
// veraPDF give up on the whole stream, and the format check, where the
// exponent used to land, stays silent. Measured with veraPDF 1.30 on one-page
// fixtures at PDF/A-1b and PDF/A-2b: "1.5e1 w" and "1E1 w" fail the operator
// test for e and E, and a stream holding one of the nested forms, alone or
// beside them, fails nothing.
func TestContentStreamExponentOperands(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	const unnested = "1.5e1 w 1E1 w 0 0 m 10 10 l S"
	for _, content := range []struct {
		data string
		want []string
	}{
		{unnested, []string{`"e"`, `"E"`}},
		{"1.5e1 w [2.5e1 3] 0 d " + unnested, nil},
		{"1.5e1 w /P << /MCID 1.5e1 >> BDC EMC " + unnested, nil},
		{"1.5e1 w q BI /W 1 /H 1 /BPC 8 /CS /G /Foo 1.5e1 ID \x80 EI Q " + unnested, nil},
	} {
		doc, catalog := objsDocPDF(t,
			"<< /Type /Catalog /Pages 2 0 R >>",
			"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
			"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 4 0 R >>",
			"<< /Length "+strconv.Itoa(len(content.data))+" >>\nstream\n"+content.data+"\nendstream",
		)
		for _, tc := range []struct {
			profile models.PDFAProfile
			want    Rule
		}{
			{models.PDFA1b, Rule_19005_1_6_2_10_t01},
			{models.PDFA2b, Rule_19005_2_6_2_2_t01},
		} {
			if got := checkContentStreamFormat(ctx, buildValidationCtx(ctx, doc, catalog, string(tc.profile))); len(got) != 0 {
				t.Errorf("%s: %q: the format check states %v, want nothing", tc.profile, content.data, got)
			}
			viols, err := ValidatePDFA(ctx, doc, tc.profile)
			if err != nil {
				t.Fatalf("%s: ValidatePDFA: %v", tc.profile, err)
			}
			var operators []string
			for _, e := range viols {
				if v, ok := e.(Violation); ok && v.Rule == tc.want {
					operators = append(operators, v.Context)
				}
			}
			if len(operators) != len(content.want) {
				t.Errorf("%s: %q: the undefined-operator test states %q, want %q", tc.profile, content.data, operators, content.want)
				continue
			}
			for i, want := range content.want {
				if !strings.Contains(operators[i], want) {
					t.Errorf("%s: %q: the undefined-operator test states %q, want %q", tc.profile, content.data, operators, content.want)
				}
			}
		}
	}
}

// TestContentStreamHexStringsOnlyWhereRead pins which strings of a content
// stream answer to the hex string tests, ISO 19005-2, 6.1.6 t1: those veraPDF
// reads through an operator, never the operands of an operator ISO 32000-1
// does not define, an operand an operator does not read as text or as a
// dictionary, or operands no operator follows. Measured with veraPDF 1.30 at
// PDF/A-2b, each content on a one-page fixture.
func TestContentStreamHexStringsOnlyWhereRead(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	for _, tc := range []struct {
		content string
		want    int
	}{
		{"BT <414> Tj ET", 1},
		{"BT <434> <414> Tj ET", 1},
		{"BT [<414> 5 [<434>]] TJ ET", 2},
		{"BT <414> ' ET", 1},
		{"BT 0 0 <414> \" ET", 1},
		{"/Span << /E <414> >> BDC EMC", 1},
		{"/Span << /X [<414>] >> BDC EMC", 1},
		{"/Foo << /X << /Y <414> >> >> DP", 1},
		{"q BI /W 1 /H 1 /BPC 8 /CS /G /Foo <414> ID \x80 EI Q", 1},
		{"<414> <434> zz", 0},
		{"<414> zz <434> Tj", 1},
		{"[<414>] zz", 0},
		{"<414> w", 0},
		{"<414> Do", 0},
		{"<414> BMC EMC", 0},
		{"BT <414> 12 Tf ET", 0},
		{"BT <414> 5 Tj ET", 0},
		{"/Span <414> BDC EMC", 0},
		{"0 0 m 10 10 l S <414>", 0},
	} {
		t.Run(tc.content, func(t *testing.T) {
			t.Parallel()
			doc, catalog := objsDocPDF(t,
				"<< /Type /Catalog /Pages 2 0 R >>",
				"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
				"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 4 0 R >>",
				"<< /Length "+strconv.Itoa(len(tc.content))+" >>\nstream\n"+tc.content+"\nendstream",
			)
			got := 0
			for _, v := range checkContentStreamFormat(ctx, buildValidationCtx(ctx, doc, catalog, "PDF/A-2b")) {
				if v.Rule == Rule_19005_2_6_1_6_t01 {
					got++
				}
			}
			if got != tc.want {
				t.Errorf("t1 fired %d times, want %d", got, tc.want)
			}
		})
	}
}

// TestContentStreamHexStringsPropertyListTwice pins that a bad hex string
// written as the /ActualText or /Alt of a BDC or DP property list, or as the
// /Lang of a BDC one, fails the hex string tests twice, as veraPDF fails them:
// once as a value of the property list and once as the string veraPDF models
// that entry as. Measured with veraPDF 1.30 at PDF/A-1b, PDF/A-2b and PDF/A-4,
// each content on a one-page fixture and again in a painted form XObject. /E,
// /Lang under DP and an /ActualText nested in another entry are the controls:
// each fails once.
func TestContentStreamHexStringsPropertyListTwice(t *testing.T) {
	t.Parallel()

	const (
		catalog = "<< /Type /Catalog /Pages 2 0 R >>"
		pages   = "<< /Type /Pages /Kids [3 0 R] /Count 1 >>"
		page    = "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 4 0 R " +
			"/Resources << /XObject << /Fm0 5 0 R >> >> >>"
		formDict = "/Type /XObject /Subtype /Form /BBox [0 0 100 100] /Resources << >>"
	)
	cases := []struct {
		content      string
		odd, invalid int
	}{
		{"/Span <</ActualText <414>>> BDC EMC", 2, 0},
		{"/Span <</Alt <414>>> BDC EMC", 2, 0},
		{"/Span <</Lang <414>>> BDC EMC", 2, 0},
		{"/Span <</ActualText <414>>> DP", 2, 0},
		{"/Span <</Alt <414>>> DP", 2, 0},
		{"/Span <</ActualText <41Z4>>> BDC EMC", 0, 2},
		{"/Span <</ActualText <41Z>>> BDC EMC", 2, 2},
		{"/Span <</ActualText <414> /Alt <414> /Lang <414> /E <414>>> BDC EMC", 7, 0},
		{"/Span <</E <414>>> BDC EMC", 1, 0},
		{"/Span <</Lang <414>>> DP", 1, 0},
		{"/Span <</X <</ActualText <414>>> /Y [<414>]>> BDC EMC", 2, 0},
		{"/Span <</ActualText <4142>>> BDC EMC", 0, 0},
	}
	for _, tc := range cases {
		for _, where := range []string{"page", "form"} {
			pageContent, formContent := tc.content, "0 0 m 10 10 l S"
			if where == "form" {
				pageContent, formContent = "/Fm0 Do", tc.content
			}
			objs := []string{catalog, pages, page, exponentStream("", pageContent), exponentStream(formDict, formContent)}
			for _, p := range []struct {
				profile      models.PDFAProfile
				odd, invalid Rule
			}{
				{models.PDFA1b, Rule_19005_1_6_1_6_t01, Rule_19005_1_6_1_6_t02},
				{models.PDFA2b, Rule_19005_2_6_1_6_t01, Rule_19005_2_6_1_6_t02},
				{models.PDFA4, Rule_19005_4_6_1_5_t01, Rule_19005_4_6_1_5_t02},
			} {
				t.Run(where+" "+tc.content+" "+string(p.profile), func(t *testing.T) {
					t.Parallel()
					doc, _ := objsDocPDF(t, objs...)
					viols, err := ValidatePDFA(context.Background(), doc, p.profile)
					if err != nil {
						t.Fatalf("ValidatePDFA: %v", err)
					}
					if got := countRuleErrs(t, viols, p.odd); got != tc.odd {
						t.Errorf("%s test %d fired %d times, want %d: %v", p.odd.Clause, p.odd.TestNumber, got, tc.odd, viols)
					}
					if got := countRuleErrs(t, viols, p.invalid); got != tc.invalid {
						t.Errorf("%s test %d fired %d times, want %d: %v", p.invalid.Clause, p.invalid.TestNumber, got, tc.invalid, viols)
					}
				})
			}
		}
	}
}

// namedPropertyListObjs builds the objects of a PDF of one page per content,
// each with its own content stream, sharing the resources object 3, whose
// /Properties is props and which names the form /Fm0 (object 5). The form
// draws fm0 with the resources fm0Res, or is an empty dictionary when fm0 is
// "". Object 6 is p6, object 4 an empty dictionary. pageRes writes the
// resources directly in every page dictionary instead of referencing object 3.
func namedPropertyListObjs(props, p6, fm0, fm0Res string, pageRes bool, contents ...string) []string {
	res := "<< /Properties " + props + " /XObject << /Fm0 5 0 R >> >>"
	form := "<< >>"
	if fm0 != "" {
		form = exponentStream("/Type /XObject /Subtype /Form /BBox [0 0 10 10] /Resources "+fm0Res, fm0)
	}
	kids := ""
	for i := range contents {
		kids += " " + strconv.Itoa(7+2*i) + " 0 R"
	}
	objs := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [" + kids + "] /Count " + strconv.Itoa(len(contents)) + " >>",
		res,
		"<< >>",
		form,
		p6,
	}
	pageResources := "3 0 R"
	if pageRes {
		pageResources = res
	}
	for i, c := range contents {
		objs = append(objs,
			"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 200 100] /Resources "+pageResources+" /Contents "+strconv.Itoa(8+2*i)+" 0 R >>",
			exponentStream("", c))
	}
	return objs
}

// TestPropertyListHexStringsPerNamingOperator pins that a bad hex string in a
// property list BDC or DP names from /Resources/Properties fails the hex
// string tests as many times as veraPDF 1.30 fails them: once as part of the
// file, once more per operator naming the property list, and once more again
// when it is the /ActualText or /Alt, or under BDC the /Lang, of the property
// list. Every count below was measured on the same file at PDF/A-1b and
// PDF/A-2b, and the first three at PDF/A-4 too.
func TestPropertyListHexStringsPerNamingOperator(t *testing.T) {
	t.Parallel()

	const (
		at  = "<< /P0 << /ActualText <414> >> >>"
		bdc = "/Span /P0 BDC EMC"
	)
	appearance := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 200 100] /Resources << >> /Contents 4 0 R /Annots [5 0 R] >>",
		exponentStream("", "0 0 1 1 re S"),
		"<< /Type /Annot /Subtype /Square /Rect [0 0 10 10] /F 4 /AP << /N 6 0 R >> >>",
		exponentStream("/Type /XObject /Subtype /Form /BBox [0 0 10 10] /Resources << /Properties "+at+" >>", bdc+" "+bdc),
	}
	cases := []struct {
		name         string
		objs         []string
		odd, invalid int
		pdfa4        bool
	}{
		{"two BDC name a direct property list", namedPropertyListObjs(at, "<< >>", "", "", false, bdc+" "+bdc), 5, 0, true},
		{"two BDC name a non-hex /ActualText", namedPropertyListObjs("<< /P0 << /ActualText <41Z4> >> >>", "<< >>", "", "", false, bdc+" "+bdc), 0, 5, true},
		{"two BDC name a direct /E", namedPropertyListObjs("<< /P0 << /E <414> >> >>", "<< >>", "", "", false, bdc+" "+bdc), 3, 0, true},
		{"one BDC names a direct property list", namedPropertyListObjs(at, "<< >>", "", "", false, bdc), 3, 0, false},
		{"one BDC names an indirect property list", namedPropertyListObjs("<< /P0 6 0 R >>", "<< /ActualText <414> >>", "", "", false, bdc), 3, 0, false},
		{"two BDC name an indirect property list", namedPropertyListObjs("<< /P0 6 0 R >>", "<< /ActualText <414> >>", "", "", false, bdc+" "+bdc), 5, 0, false},
		{"two BDC name an indirect /E", namedPropertyListObjs("<< /P0 6 0 R >>", "<< /E <414> >>", "", "", false, bdc+" "+bdc), 3, 0, false},
		{"two pages name an indirect property list", namedPropertyListObjs("<< /P0 6 0 R >>", "<< /ActualText <414> >>", "", "", false, bdc, bdc), 5, 0, false},
		{"an indirect /Properties holds it", namedPropertyListObjs("6 0 R", at, "", "", false, bdc+" "+bdc), 5, 0, false},
		{"DP names an /ActualText", namedPropertyListObjs(at, "<< >>", "", "", false, "/Span /P0 DP"), 3, 0, false},
		{"DP names a /Lang", namedPropertyListObjs("<< /P0 << /Lang <414> >> >>", "<< >>", "", "", false, "/Span /P0 DP"), 2, 0, false},
		{"BDC names a /Lang", namedPropertyListObjs("<< /P0 << /Lang <414> >> >>", "<< >>", "", "", false, bdc), 3, 0, false},
		{"BDC names a nested /ActualText", namedPropertyListObjs("<< /P0 << /X << /ActualText <414> >> >> >>", "<< >>", "", "", false, bdc), 2, 0, false},
		{"BDC names an /ActualText and an /Alt", namedPropertyListObjs("<< /P0 << /ActualText <414> /Alt <414> >> >>", "<< >>", "", "", false, bdc), 6, 0, false},
		{"no operator names it", namedPropertyListObjs(at, "<< >>", "", "", false, "0 0 m 1 1 l S"), 1, 0, false},
		{"BDC names another property list", namedPropertyListObjs(at, "<< >>", "", "", false, "/Span /P1 BDC EMC"), 1, 0, false},
		{"two pages name it", namedPropertyListObjs(at, "<< >>", "", "", false, bdc, bdc), 5, 0, false},
		{"the page dictionary writes the resources", namedPropertyListObjs(at, "<< >>", "", "", true, bdc), 4, 0, false},
		{"a form painted twice names its own", namedPropertyListObjs("<< >>", "<< >>", bdc, "<< /Properties "+at+" >>", false, "/Fm0 Do /Fm0 Do"), 3, 0, false},
		{"a form names the page's", namedPropertyListObjs(at, "<< >>", bdc, "<< >>", false, "/Fm0 Do"), 3, 0, false},
		{"an appearance stream names its own twice", appearance, 5, 0, false},
	}
	for _, tc := range cases {
		profiles := []struct {
			profile      models.PDFAProfile
			odd, invalid Rule
		}{
			{models.PDFA1b, Rule_19005_1_6_1_6_t01, Rule_19005_1_6_1_6_t02},
			{models.PDFA2b, Rule_19005_2_6_1_6_t01, Rule_19005_2_6_1_6_t02},
		}
		if tc.pdfa4 {
			profiles = append(profiles, struct {
				profile      models.PDFAProfile
				odd, invalid Rule
			}{models.PDFA4, Rule_19005_4_6_1_5_t01, Rule_19005_4_6_1_5_t02})
		}
		for _, p := range profiles {
			t.Run(tc.name+" "+string(p.profile), func(t *testing.T) {
				t.Parallel()
				doc, _ := objsDocPDF(t, tc.objs...)
				viols, err := ValidatePDFA(context.Background(), doc, p.profile)
				if err != nil {
					t.Fatalf("ValidatePDFA: %v", err)
				}
				if got := countRuleErrs(t, viols, p.odd); got != tc.odd {
					t.Errorf("%s test %d fired %d times, want %d: %v", p.odd.Clause, p.odd.TestNumber, got, tc.odd, viols)
				}
				if got := countRuleErrs(t, viols, p.invalid); got != tc.invalid {
					t.Errorf("%s test %d fired %d times, want %d: %v", p.invalid.Clause, p.invalid.TestNumber, got, tc.invalid, viols)
				}
			})
		}
	}
}

// TestHexStringsInObjectsOpeningCached pins that a bad hex string fails the
// hex string tests, ISO 19005-1/2, 6.1.6 t1 and t2, in the objects opening the
// file resolves before any validation starts: the catalog, the root of the page
// tree, and the optional-content configuration. Those objects were cached with
// no format check, so the tests never fired in them. Measured with veraPDF 1.30
// at PDF/A-1b and PDF/A-2b on the same files: each count below is veraPDF's,
// and a property list the root of the page tree defines for its page fails as
// often as one the page defines itself.
//
// Each file is judged three ways, with the same counts: freshly opened, a
// second time on the same Document, and after every object was resolved before
// the validation began, as text extraction does.
func TestHexStringsInObjectsOpeningCached(t *testing.T) {
	t.Parallel()

	const (
		catalog = "<< /Type /Catalog /Pages 2 0 R >>"
		pages   = "<< /Type /Pages /Kids [3 0 R] /Count 1 >>"
		page    = "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 200 100] /Resources << >> /Contents 4 0 R >>"
		bdc     = "/Span /P0 BDC EMC"
	)
	rootProps := "<< /Type /Pages /Kids [3 0 R] /Count 1 /Resources << /Properties << /P0 << /ActualText <414> >> >> >> >>"
	inherits := "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 200 100] /Contents 4 0 R >>"
	cases := []struct {
		name         string
		objs         []string
		odd, invalid int
	}{
		{"catalog odd", []string{"<< /Type /Catalog /Pages 2 0 R /Foo <414> >>", pages, page, exponentStream("", "")}, 1, 0},
		{"catalog non-hex", []string{"<< /Type /Catalog /Pages 2 0 R /Foo <41Z4> >>", pages, page, exponentStream("", "")}, 0, 1},
		{"page tree root odd", []string{catalog, "<< /Type /Pages /Kids [3 0 R] /Count 1 /Foo <414> >>", page, exponentStream("", "")}, 1, 0},
		{"page tree root non-hex", []string{catalog, "<< /Type /Pages /Kids [3 0 R] /Count 1 /Foo <41Z4> >>", page, exponentStream("", "")}, 0, 1},
		{"root property list named once", []string{catalog, rootProps, inherits, exponentStream("", bdc)}, 3, 0},
		{"root property list named twice", []string{catalog, rootProps, inherits, exponentStream("", bdc+" "+bdc)}, 5, 0},
		{"optional-content configuration", []string{
			"<< /Type /Catalog /Pages 2 0 R /OCProperties << /OCGs [5 0 R] /D 6 0 R >> >>", pages, page, exponentStream("", ""),
			"<< /Type /OCG /Name <414> >>", "<< /ON [5 0 R] /Foo <414> >>",
		}, 2, 0},
	}
	for _, tc := range cases {
		for _, p := range []struct {
			profile      models.PDFAProfile
			odd, invalid Rule
		}{
			{models.PDFA1b, Rule_19005_1_6_1_6_t01, Rule_19005_1_6_1_6_t02},
			{models.PDFA2b, Rule_19005_2_6_1_6_t01, Rule_19005_2_6_1_6_t02},
		} {
			t.Run(tc.name+" "+string(p.profile), func(t *testing.T) {
				t.Parallel()
				ctx := context.Background()
				check := func(when string, doc *document.Document) {
					t.Helper()
					viols, err := ValidatePDFA(ctx, doc, p.profile)
					if err != nil {
						t.Fatalf("%s: ValidatePDFA: %v", when, err)
					}
					if got := countRuleErrs(t, viols, p.odd); got != tc.odd {
						t.Errorf("%s: %s test %d fired %d times, want %d: %v", when, p.odd.Clause, p.odd.TestNumber, got, tc.odd, viols)
					}
					if got := countRuleErrs(t, viols, p.invalid); got != tc.invalid {
						t.Errorf("%s: %s test %d fired %d times, want %d: %v", when, p.invalid.Clause, p.invalid.TestNumber, got, tc.invalid, viols)
					}
				}

				doc, _ := objsDocPDF(t, tc.objs...)
				check("opened", doc)
				check("validated again", doc)

				warmed, _ := objsDocPDF(t, tc.objs...)
				for objNum := range warmed.XRefEntries() {
					if _, err := document.ResolveObject(ctx, warmed, ast.PdfIndirectRef{ObjectNum: objNum}); err != nil {
						t.Fatalf("resolve object %d: %v", objNum, err)
					}
				}
				check("every object resolved first", warmed)
			})
		}
	}
}
