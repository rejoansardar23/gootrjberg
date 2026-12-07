package compliance

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/core/ast"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/core/document"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/graphics/content"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/typography/cmap"
)

// glyphRef names the glyph a glyph-level violation is about: the character
// code of a simple font, or the CID of a composite font. The zero value names
// no glyph.
type glyphRef struct {
	code  uint32
	named bool
}

// glyphFailf is [failf] for a rule veraPDF states on a Glyph object. It records
// code, so [fontJudgements.glyphs] can state the rule once per glyph.
func glyphFailf(rule Rule, code uint32, format string, args ...any) []Violation {
	return []Violation{{Rule: rule, Context: fmt.Sprintf(format, args...), glyph: glyphRef{code: code, named: true}}}
}

// glyphFaults gathers, for one rule, the first failure a glyph check finds for
// each code a content stream shows, so the check reports every failing glyph
// instead of the first. veraPDF states a Glyph rule on every glyph that fails
// it.
type glyphFaults struct {
	rule   Rule
	byCode map[uint32]Violation
}

// newGlyphFaults returns an empty collector for rule.
func newGlyphFaults(rule Rule) *glyphFaults {
	return &glyphFaults{rule: rule}
}

// add records a failure for code unless one is already recorded.
func (g *glyphFaults) add(code uint32, format string, args ...any) {
	if g.byCode == nil {
		g.byCode = make(map[uint32]Violation)
	}
	if _, ok := g.byCode[code]; ok {
		return
	}
	g.byCode[code] = glyphFailf(g.rule, code, format, args...)[0]
}

// violations returns the recorded failures in ascending code order.
func (g *glyphFaults) violations() []Violation {
	if len(g.byCode) == 0 {
		return nil
	}
	codes := make([]uint32, 0, len(g.byCode))
	for code := range g.byCode {
		codes = append(codes, code)
	}
	slices.Sort(codes)
	out := make([]Violation, 0, len(codes))
	for _, code := range codes {
		out = append(out, g.byCode[code])
	}
	return out
}

// first returns the failure for the lowest code alone, naming no glyph. A
// check that could not learn which codes a stream shows judges every code the
// font declares, and stating each of those would report glyphs nothing
// renders; it keeps to one violation, as it always did.
func (g *glyphFaults) first() []Violation {
	all := g.violations()
	if len(all) == 0 {
		return nil
	}
	v := all[0]
	v.glyph = glyphRef{}
	return []Violation{v}
}

// glyphContext is what veraPDF tells two glyphs of one font and one code apart
// by: the text rendering mode in force, the marked-content sequence around the
// show, the structure key of the stream it is shown in ([structureKey]), and
// whether that stream is real content. mc is empty outside marked content.
//
// real holds for a page's content and the forms it draws, and for the forms
// those draw, and not for a tiling cell, a Type 3 glyph procedure, an
// annotation appearance or a form one of those draws. veraPDF keys a Glyph by
// isRealContent (GFIDGenerator), which a PDF/UA or WTPDF validation sets for
// the streams it parses as semantic content (GFPDSemanticContentStream: a
// page's content and a form drawn from real content outside an annotation,
// GFPDPage and GFPDXForm) and clears for every other (GFPDContentStream, the
// only parse of a pattern cell, GFPDTilingPattern, and of a glyph procedure,
// GFPDType3Font), veraPDF-validation 1.30.2. A PDF/A validation parses no
// stream as semantic, so real tells nothing apart there, and
// [fontJudgements.glyphs] ignores it outside PDF/UA and WTPDF
// ([realContentSplitsGlyphs]). Measured with veraPDF 1.30.2 at PDF/UA-1,
// PDF/UA-2 and WTPDF 1.0 Accessibility on a Type 3 glyph with no Unicode
// value: shown by the page and by a cell, a glyph procedure, an annotation
// appearance or a form a cell draws, ISO 14289-1, 7.21.7 t1 and ISO 14289-2,
// 8.4.5.8 t1 fail twice, and by the page and a form it draws, or a form that
// form draws, once; at PDF/A-2u, ISO 19005-2, 6.2.11.7.2 t1 fails once for
// each.
type glyphContext struct {
	mode  int
	mc    string
	owner int32
	real  bool
}

// describe renders where a glyph was shown, for a violation stated for more
// than one context of the same stream.
func (g glyphContext) describe() string {
	var parts []string
	if g.mode != 0 {
		parts = append(parts, "rendering mode "+strconv.Itoa(g.mode))
	}
	switch {
	case g.mc == "":
	case g.mc == mcUnnamed:
		parts = append(parts, "in marked content")
	case strings.Contains(g.mc, "#"):
		parts = append(parts, "in the marked-content sequence at operator "+g.mc[strings.LastIndex(g.mc, "#")+1:])
	case strings.HasPrefix(g.mc, "object "):
		parts = append(parts, "in marked content whose property list is "+g.mc)
	default:
		parts = append(parts, "in marked content "+g.mc)
	}
	if len(parts) == 0 {
		return ""
	}
	return " (" + strings.Join(parts, ", ") + ")"
}

// glyphShow is one string a text-showing operator paints through a font, with
// the context it is painted in.
type glyphShow struct {
	str ast.PdfString
	at  glyphContext
}

// mcUnnamed identifies a marked-content sequence that carries no property
// list: a BMC, or a BDC whose operand is neither a dictionary nor a name.
// veraPDF hashes the missing list to 0, so all of them are one sequence to it.
const mcUnnamed = "none"

// showSite identifies the content stream a usage walk reads, so the
// marked-content sequences it opens can be told apart from another stream's.
// key is unique to the stream within the document; props is the /Properties
// dictionary of the stream's resources, which a BDC may name its property list
// from; owner is the stream's [structureKey]; fonts names the /Font dictionary
// of those resources ([fontDictKey]); mode is the text rendering mode the
// stream starts in, which a Form XObject inherits from the Do that draws it
// ([textStateWalk]); real records that the stream is real content
// ([glyphContext]); cellsOff records that the stream is, or is drawn by, a
// tiling cell whose colour operators are off, where the font walks follow no
// pattern ([checkPatternFonts]).
type showSite struct {
	key      string
	props    ast.PdfDict
	owner    int32
	fonts    string
	mode     int
	real     bool
	cellsOff bool
}

// structureKey returns the value veraPDF tells the glyphs of one content stream
// apart from another's by: the /StructParent and /StructParents entries of the
// dictionary that owns the stream, which is the page for a page's contents,
// the stream itself for a Form XObject, a tiling pattern or an annotation
// appearance, and the font for a Type 3 glyph procedure (ISO 32000-1, 14.7.4.4,
// Table 326 gives pages and content-bearing streams these entries). veraPDF
// keys a Glyph by StructureElementAccessObject.hashCode, 31 times the Java
// hash of /StructParent plus that of /StructParents, so an entry that is
// absent, zero or not an integer contributes nothing, and a page with
// /StructParents 0 shares its glyphs with a page carrying none.
//
// Measured with veraPDF 1.30 at PDF/A-2u, PDF/A-3u and PDF/UA-1 on one glyph
// with no Unicode value: shown on two pages whose /StructParents are 1 and 2,
// or 0 and 1, it fails twice, through a Type 3, a Type 1 and a composite font
// alike; on two pages with 1 and 1, 0 and none, or none and none, once. Which
// rules the key splits is [fontJudgements.glyphs]' concern.
//
// # Corpus evidence
//
//   - All corpora, at PDF/A-2u: keying the ToUnicode rules by it moved the
//     counts of ISO 19005-2, 6.2.11.7.2 t1 toward veraPDF's in 2 files and
//     those of t2 in 1, and none away; each now equals veraPDF's, a summed
//     distance of 368 and 298 before.
//   - govdocs thread_000_000028.pdf: a tagged document showing its glyphs
//     without Unicode values on pages with distinct /StructParents; litho
//     states 5450 of them, as veraPDF does, where it stated 5083.
//   - pdfcpu pkg_testdata__read.go.pdf: veraPDF states the value rule 324
//     times for the glyphs of its Type 3 fonts, page by page; litho states
//     324 where it stated 26.
func structureKey(ctx context.Context, doc *document.Document, owner ast.PdfDict) int32 {
	if owner == nil {
		return 0
	}
	entry := func(key ast.PdfName) int32 {
		obj, err := document.ResolveObject(ctx, doc, owner[key])
		if err != nil {
			return 0
		}
		n, ok := obj.(ast.PdfInt)
		if !ok {
			return 0
		}
		// Java's Long.hashCode folds the high half into the low one and keeps
		// 32 bits by definition.
		return int32(int64(n) ^ int64(uint64(n)>>32)) //nolint:gosec // the truncation is the hash being modelled.
	}
	// Signed overflow wraps in Go as it does in Java's int arithmetic.
	return 31*entry("StructParent") + entry("StructParents")
}

// markedContentKey identifies the property list of the BDC or BMC operator op,
// the index-th operator of the stream at site.
//
// veraPDF tells two glyphs apart by the property list of the sequence that
// encloses them, compared as an object rather than by value (GFOpMarkedContent
// hashes the dictionary's identity). A list written inline in the stream is a
// new object at every operator, so two sequences each carrying <</MCID 0>>
// hold two glyphs. A list named from /Properties is one object wherever it is
// named. A BMC has no list. The innermost sequence decides, and a Form
// XObject's glyphs belong to the sequences of its own stream, not to the one
// around the Do that draws it. Measured with veraPDF 1.30 at PDF/A-1b and
// PDF/A-2b: one missing glyph shown in two BDC sequences with inline lists
// fails twice, in two BMC sequences or two BDC naming one /Properties entry
// once, in two inline-list BDC nested in one BDC twice, in a BMC nested in
// each of two inline-list BDC once, and on the page and in a form drawn inside
// a BDC once.
func markedContentKey(op content.Operation, index int, site showSite) string {
	if op.Operator != "BDC" || len(op.Operands) < 2 {
		return mcUnnamed
	}
	switch v := op.Operands[1].(type) {
	case ast.PdfDict:
		return site.key + "#" + strconv.Itoa(index)
	case ast.PdfName:
		if ref, ok := site.props[v].(ast.PdfIndirectRef); ok {
			return "object " + strconv.Itoa(ref.ObjectNum)
		}
		return "/" + string(v)
	}
	return mcUnnamed
}

// fontIdentity names the font object veraPDF holds a font resource to be: the
// object a reference points at, or, for a font dictionary written directly in
// a /Font dictionary, that entry of that dictionary.
//
// veraPDF tells fonts apart by their dictionary as a Java object
// (GFIDGenerator hashes the COSDictionary, which keeps Object.hashCode), and
// judges a font object it has met before only once. A direct font is one
// object for every page or stream whose resources reach the same /Font
// dictionary, and a new one wherever a dictionary writes its own copy.
// Measured with veraPDF 1.30 at PDF/A-1b and PDF/A-2b on an unembedded
// Helvetica written directly in the resources: two pages each writing the
// resources inline fail ISO 19005-1, 6.3.4 t1 and ISO 19005-2, 6.2.11.4.1 t1
// twice, and one page naming two copies twice; two pages sharing one indirect
// /Resources, one indirect /Font dictionary or the resources of the /Pages
// node fail them once, as do two forms sharing one /Resources and one form
// drawn on two pages; a page naming an indirect font /F1 and another writing
// a copy under the same name fail them twice.
//
// # Corpus evidence
//
//   - All corpora: at PDF/A-1b and PDF/A-2b, judging each copy of a font
//     written directly in a /Font dictionary, rather than the first page that
//     names it, moves no count.
func fontIdentity(fontRef ast.PdfObject, name ast.PdfName, site showSite) string {
	if ref, ok := fontRef.(ast.PdfIndirectRef); ok {
		return "obj " + strconv.Itoa(ref.ObjectNum)
	}
	fonts := site.fonts
	if fonts == "" {
		fonts = site.key + "/Resources/Font"
	}
	return fonts + "/" + string(name)
}

// fontDictKey names the /Font dictionary of the resources res, which the
// object holder names writes as rawRes: the object a reference points at, or
// the path to the dictionary from the nearest object that writes it directly.
// Two streams whose resources reach one dictionary get one key, which is what
// makes a font written directly in it one font; see [fontIdentity].
func fontDictKey(holder string, rawRes ast.PdfObject, res ast.PdfDict) string {
	if ref, ok := res["Font"].(ast.PdfIndirectRef); ok {
		return "obj " + strconv.Itoa(ref.ObjectNum)
	}
	if ref, ok := rawRes.(ast.PdfIndirectRef); ok {
		return "obj " + strconv.Itoa(ref.ObjectNum) + "/Font"
	}
	return holder + "/Resources/Font"
}

// descendantIdentity names the descendant CIDFont descendant, the first entry
// of the /DescendantFonts array of the composite font id names: the object a
// reference points at, or that entry of the composite font. veraPDF states the
// rules of a CIDFont on that object, once however many composite fonts share
// it.
func descendantIdentity(id string, descendant ast.PdfObject) string {
	if ref, ok := descendant.(ast.PdfIndirectRef); ok {
		return "obj " + strconv.Itoa(ref.ObjectNum)
	}
	return id + "/DescendantFonts"
}

// glyphKey identifies one glyph-level statement: a rule, a font, a character
// code and the context it is shown in.
type glyphKey struct {
	rule Rule
	font string
	code uint32
	at   glyphContext
}

// shownGlyph is one character code a stream shows through a font, with the
// glyph the checks judge it by (the code itself for a simple font, its CID for
// a composite one) and the context it is shown in.
type shownGlyph struct {
	code  uint32
	glyph uint32
	at    glyphContext
}

// realContentSplitsGlyphs reports whether profile tells a glyph shown in real
// content apart from the same glyph shown elsewhere ([glyphContext]): a PDF/UA
// profile, the WTPDF levels included, whose validation veraPDF runs as a
// PDF/UA-related flavour (PDFFlavours.isPDFUARelatedFlavour).
func realContentSplitsGlyphs(profile string) bool {
	return IsPDFUA(profile)
}

// noContext stands for a glyph a check named but the stream's shows do not
// decode to, so it is stated once per font and code.
var noContext = glyphContext{mode: -1}

// glyphs states the violations the glyph checks raised against one content
// stream's use of a font, each once per glyph veraPDF tells apart. A violation
// that names no glyph passes through unchanged.
//
// veraPDF builds a Glyph object for each code a text-showing operator paints,
// identified by the font object, the code, the text rendering mode and the
// marked-content sequence around the show (GFIDGenerator), and judges an
// object it meets again only once. The font rules veraPDF states on a Glyph
// (ISO 19005-1, 6.3.5 t1, 6.3.6 t1 and 6.3.8 t1, ISO 19005-2 and ISO 19005-3,
// 6.2.11.4.1 t2, 6.2.11.5 t1, 6.2.11.7.2 and 6.2.11.8 t1, and their ISO
// 19005-4 and ISO 14289 counterparts) are therefore stated once per such glyph
// across the whole document, for every check that names the glyph it fails
// with [glyphFailf]: once for a code two pages show through one font, once per
// rendering mode it is shown in, once per marked-content sequence ([markedContentKey])
// and once per font object that shows it. The rules that exempt text
// rendering mode 3 (ISO 19005-2, 6.2.11.4.1 t2 and 6.2.11.5 t1 begin
// "renderingMode == 3 ||") state nothing for a glyph shown only in that mode.
// Measured with veraPDF 1.30 at PDF/A-1b and PDF/A-2b on one missing glyph:
// shown on two pages, or twice on one, it fails once; in rendering modes 0, 1,
// 2 and 3 three times; through two font objects that share one program twice,
// and through one object named twice once; on the page and in a Form XObject,
// or in one form drawn on two pages, once.
//
// veraPDF's identity also carries the structure key of the stream a glyph is
// shown in ([structureKey]), so every one of these rules states a glyph once
// per key: the ToUnicode rules (ISO 19005-2 and ISO 19005-3, 6.2.11.7.2, ISO
// 19005-1, 6.3.8, ISO 14289-1, 7.21.7, ISO 14289-2, 8.4.5.8 and ISO 19005-4,
// 6.2.10.7), the .notdef rule and the presence and width rules alike. The
// presence and width rules judge a glyph only where veraPDF reads the font's
// program for it ([fontJudgements.readsProgram]), which is the first page that
// shows the font in the common case, so a glyph two pages with distinct keys
// show mostly fails them once. Measured with veraPDF 1.30 at PDF/A-1b and
// PDF/A-2b on two pages whose /StructParents are 1 and 2: CID 0 of a composite
// font, and a code a simple font's encoding names .notdef, fail ISO 19005-2,
// 6.2.11.8 t1 twice; a CID the program lacks fails it twice and the presence
// and width rules once, and three times each when the second page also shows
// another missing CID in a rendering mode the first did not use.
//
// A composite font's checks judge CIDs, while veraPDF names a glyph by its
// character code, so a CID is stated once for every code that selects it:
// codes an embedded CMap leaves unmapped all select CID 0 and are as many
// glyphs.
//
// A font written directly in a /Font dictionary is identified by that entry of
// that dictionary ([fontIdentity]), as veraPDF identifies it by the dictionary
// object. Measured with veraPDF 1.30 at PDF/A-1b and PDF/A-2b on a Type1
// subset whose /Widths disagree with its program for two codes: two pages
// each writing the font inline fail the width rule four times, and two pages
// or two forms sharing one /Resources twice.
//
// # Corpus evidence
//
//   - All corpora: at PDF/A-1b and PDF/A-2b, and at their own profile for the
//     veraPDF files, the counts of ISO 19005-1, 6.3.5 t1 and ISO 19005-2,
//     6.2.11.4.1 t2 moved toward veraPDF's for 15 pairs of file and profile
//     and away for none; their summed distance from veraPDF fell from 382 to
//     236.
//   - pdfjs bug920426.pdf: shows 13 codes its embedded CMap leaves unmapped,
//     and veraPDF fails ISO 19005-1, 6.3.5 t1, ISO 19005-2, 6.2.11.4.1 t2 and
//     6.2.11.8 t1 13 times each, where litho failed each once, for CID 0.
//   - All corpora: the counts of ISO 19005-1, 6.3.6 t1, ISO 19005-2, 6.2.11.5
//     t1 and ISO 19005-4, 6.2.10.5 t1 moved toward veraPDF's for 68 pairs of
//     file and profile and away for 12, six files at each of PDF/A-1b and
//     PDF/A-2b; their summed distance fell from 3309 to 1090.
//   - govdocs thread_300_300035.pdf, thread_300_300083.pdf and
//     thread_300_300084.pdf: the width counts that moved away. Each embeds
//     Type 1 programs whose /FontMatrix makes the advances fractional, and
//     veraPDF truncates them: litho states 24, 30 and 37 glyphs against
//     veraPDF's 1, 12 and 12, and truncating litho's own program widths
//     leaves exactly veraPDF's 1, 12 and 12.
//   - govdocs thread_200_200155.pdf: the same truncation accounts for 148 of
//     the 217 width glyphs litho states, leaving veraPDF's 69. litho keeps
//     its exact comparison; see [checkType1FontWidths].
//   - pdfjs issue19835.pdf: litho stated 278 width glyphs against veraPDF's
//     204. The 74 more were shown by four fonts on pages after the first that
//     shows each, where veraPDF does not read the program
//     ([fontJudgements.readsProgram]); without them litho states veraPDF's
//     204, font by font and page by page.
//   - pdfjs issue7074_reduced.pdf: embeds a program whose post table is cut
//     short, which veraPDF does not judge widths against; litho reads its
//     hmtx and states 14 glyphs where it stated 1.
//   - All corpora: the counts of ISO 19005-2, 6.2.11.8 t1 moved toward
//     veraPDF's in 34 files and away in none; their summed distance fell from
//     2371 to 28.
//   - All corpora but verapdf, at PDF/A-2u: the counts of ISO 19005-2,
//     6.2.11.7.2 t1 moved toward veraPDF's in 273 files and away in 3; their
//     summed distance fell from 23493 to 2634. Those of 6.2.11.7.2 t2 moved
//     toward in 8 files and away in 1; their distance fell from 1493 to 1094.
//   - pdfcpu pkg_testdata__read.go.pdf: the t2 count that moved away, from 164
//     to 26 against veraPDF's 324, because veraPDF tells the glyphs of its
//     Type 3 fonts apart by the /StructParents of each page that shows them;
//     see [structureKey].
//   - verapdf: the ToUnicode presence counts at PDF/A-1a, PDF/A-2u, PDF/UA-1
//     and PDF/UA-2, a distance of 27 from veraPDF's, now match them.
//   - govdocs thread_200_200408.pdf: a ToUnicode count that moved away, from
//     26 to 15 against veraPDF's 181, because litho stated nothing for the
//     Type 3 fonts whose /ToUnicode leaves shown codes out; see
//     [checkType3ToUnicode]. For the fonts it did judge the counts moved
//     toward veraPDF's: T13 from 22 to 10 against 8, T18 from 3 to 4 against 4.
//   - pdfjs issue5010.pdf: its /ToUnicode takes most mappings from the
//     Adobe-Korea1-UCS2 base CMap it names with usecmap, which litho did not
//     load, so litho stated 10 unmapped codes where veraPDF states 5; see
//     [resolveUsedCMaps].
//   - All corpora, at PDF/A-1b, PDF/A-2b and PDF/A-2u, and at their own
//     profile for the verapdf files: keying ISO 19005-2, 6.2.11.8 t1 by the
//     structure key moves no count.
func (j *fontJudgements) glyphs(ctx context.Context, doc *document.Document, fontID string, font ast.PdfDict, usage *fontUsageInfo, profile string, vs []Violation) []Violation {
	var out []Violation
	var where map[uint32][]shownGlyph
	programRead := j.readsProgram(ctx, doc, fontID, font, usage)
	splitsReal := realContentSplitsGlyphs(profile)
	for _, v := range vs {
		renderedOnly := v.Rule == glyphPresenceRule(profile) || v.Rule == glyphWidthRule(profile)
		unread := renderedOnly && !programRead
		if !v.glyph.named {
			if !unread {
				out = append(out, v)
			}
			continue
		}
		if where == nil {
			where = shownGlyphs(ctx, doc, font, usage)
		}
		judgedGlyph := v.glyph.code
		v.glyph = glyphRef{}
		shown := where[judgedGlyph]
		if len(shown) == 0 {
			shown = []shownGlyph{{code: judgedGlyph, glyph: judgedGlyph, at: noContext}}
		}
		var fresh []shownGlyph
		for _, g := range shown {
			if renderedOnly && g.at.mode == invisibleRenderingMode {
				continue
			}
			at := g.at
			if !splitsReal {
				at.real = false
			}
			key := glyphKey{rule: v.Rule, font: fontID, code: g.code, at: at}
			if j.glyph[key] {
				continue
			}
			// A glyph met where the program is not read is still met: veraPDF
			// keeps the glyph it built then (StaticContainers.cachedGlyphs) and
			// judges its identity once, so a later stream that reads the
			// program does not state it either.
			j.glyph[key] = true
			if !unread {
				fresh = append(fresh, g)
			}
		}
		for _, g := range fresh {
			w := v
			if len(fresh) > 1 {
				w.Context += g.describe()
			}
			out = append(out, w)
		}
	}
	return out
}

// readsProgram reports whether veraPDF reads the embedded program of the font
// fontID names for the glyphs usage shows, and so whether the rules that read
// it judge them: glyph presence (ISO 19005-1, 6.3.5 t1, ISO 19005-2 and ISO
// 19005-3, 6.2.11.4.1 t2) and glyph width (ISO 19005-1, 6.3.6 t1, ISO 19005-2
// and ISO 19005-3, 6.2.11.5 t1), and their ISO 19005-4 and ISO 14289
// counterparts.
//
// veraPDF builds a font object for every resource dictionary and resource name
// a stream selects the font through (PDResources.getFont), and reads the
// program for it only when it builds the model of the font from it
// (GFPDType1Font, GFPDTrueTypeFont, GFPDType0Font and GFPDCIDFont call
// PDFont.setSuccessfullyParsed). It builds that model once per font object and
// rendering mode (FontFactory.parseFont keys StaticContainers.cachedFonts on
// both) as it parses a stream's text-showing operators, a Form XObject's where
// the stream draws it. A glyph shown through a font object whose program was
// never read has no isGlyphPresent, widthFromFontProgram or
// widthFromDictionary (GFGlyph), and both rules pass it. A stream therefore
// has its glyphs judged only when it is the first to show the font in some
// rendering mode, mode 3 included, though both rules exempt the glyphs shown
// in it. A Type 3 font has no program, and veraPDF judges its glyphs
// everywhere. The .notdef rule reads the glyph's name, which needs no program.
//
// veraPDF parses a page's text and the forms it draws in the order the page
// draws them, each form where its Do stands and in the rendering mode that Do
// leaves ([textStateWalk]), a Type 3 glyph procedure where the page shows its
// glyph, a tiling pattern where the page paints with it ([paintWalk]), and a
// page's annotation appearances before or after them by part
// ([annotationsParsedFirst]). litho judges a page's streams in another order,
// the page's own text first, so it makes the claims in veraPDF's order before
// it judges any ([fontJudgements.claimStreamReads],
// [fontJudgements.claimAnnotationReads]). A pattern a stream selects and never
// paints with claims its fonts as litho judges it, after the page's text,
// forms and, at PDF/A-2 and later, annotations.
//
// Measured with veraPDF 1.30 at PDF/A-1b and PDF/A-2b on a CID a composite
// program lacks: shown on a second page after the first showed another CID,
// it fails neither rule, whether the pages share one /Resources or not, and
// fails both when the second page shows it in a rendering mode the first did
// not use, or shows any glyph in such a mode, mode 3 included; shown in a form
// drawn after the page text shows another CID, it fails neither, and drawn
// before, both, as it does in a form nested in a form drawn before the text of
// the form drawing it; shown by the page text after such a form shows another
// CID, it fails neither. A Type1 width that disagrees with its program fails
// nothing on a second page, unless that page shows the font in a new rendering
// mode, and a Type 3 code with no glyph procedure fails presence there. The
// .notdef rule fails for each of them.
//
// A glyph first met where the program is not read keeps the values it was
// built with (StaticContainers.cachedGlyphs), so a later stream that reads the
// program does not judge it: a CID a second page shows, and a third page shows
// again beside a glyph in a new rendering mode, fails the presence rule for
// the new glyph alone ([fontJudgements.glyphs]).
//
// # Corpus evidence
//
//   - All corpora, at PDF/A-1b, PDF/A-2b and PDF/A-2u, and at their own
//     profile for the verapdf files: the counts of ISO 19005-1, 6.3.5 t1 and
//     ISO 19005-2, 6.2.11.4.1 t2 moved onto veraPDF's in 4 files, 12 pairs of
//     file and profile, and away in none; their summed distance fell from 21
//     to 0.
//   - pdfjs issue19835.pdf: the width counts moved onto veraPDF's at the
//     three profiles, from 278 to 204.
//   - govdocs thread_100_100870.pdf: the width counts that moved away, from 3
//     to 0 against veraPDF's 2. litho's 3 glyphs are shown on pages after
//     the first, which veraPDF does not judge. veraPDF's 2 are a CID the CFF
//     charset lacks, which litho now weighs too ([checkCFFMissingGlyphWidths]),
//     and a CID whose charstring advances 333, as /W declares, which veraPDF
//     reads as 400.
//   - All corpora, at PDF/A-1b, PDF/A-2b and PDF/A-2u, and at their own
//     profile for the verapdf files: claiming in veraPDF's order, forms where
//     the page draws them and annotations before the page at PDF/A-1b, moves
//     no count.
//   - verapdf and litho, at PDF/UA-1, PDF/UA-2 and both WTPDF levels: making
//     a form's claims unread and the annotations' first moves no count.
func (j *fontJudgements) readsProgram(ctx context.Context, doc *document.Document, fontID string, font ast.PdfDict, usage *fontUsageInfo) bool {
	if usage == nil || isType3Font(ctx, doc, font) {
		return true
	}
	for _, show := range usage.shows {
		j.claimProgram(usage.scope, fontID, show.at.mode)
	}
	return j.programScope[usage.scope+"\x00"+fontID]
}

// claimProgram records that the stream and resource name scope names show the
// font object fontID names in rendering mode mode. The first scope to show a
// pair of font object and mode is one veraPDF reads the program for; see
// [fontJudgements.readsProgram].
func (j *fontJudgements) claimProgram(scope, fontID string, mode int) {
	key := fontID + "\x00" + strconv.Itoa(mode)
	if !j.programMode[key] {
		j.programMode[key] = true
		j.programScope[scope+"\x00"+fontID] = true
	}
}

// claimWalk is what the claim walk of one page's content, or of one page's
// annotation appearances, shares across the streams it descends into: the
// page's number, the streams already walked, and whether a form drawn there is
// judged by the claims it makes ([formReads]).
type claimWalk struct {
	pageNum int
	visited map[int]bool
	forms   formReads
	// type3 caches, by object number, what [fontJudgements.claimType3Reads]
	// reads from a font a stream shows, nil for a font that is no Type 3 font
	// with glyph procedures, so a font shown by many operators is read once.
	type3 map[int]*type3Procs
	// type3Modes receives, for each Type 3 font object with glyph procedures
	// the walk meets shown, the rendering mode of the first operator showing
	// it; see [checkType3CharProcFonts].
	type3Modes map[string]int
}

// type3Procs is what the claim walk reads from a Type 3 font: its dictionary,
// its /Resources, its /CharProcs and the glyph names its encoding gives codes.
type type3Procs struct {
	font      ast.PdfDict
	res       ast.PdfDict
	charProcs ast.PdfDict
	encoding  map[byte]string
}

// resolveType3Procs returns what the claim walk reads from the font fontRef
// names, nil when it is no Type 3 font with /Resources and glyph procedures;
// see [claimWalk].
func (walk claimWalk) resolveType3Procs(ctx context.Context, doc *document.Document, fontRef ast.PdfObject) *type3Procs {
	ref, isRef := fontRef.(ast.PdfIndirectRef)
	if isRef && walk.type3 != nil {
		if procs, ok := walk.type3[ref.ObjectNum]; ok {
			return procs
		}
	}
	var procs *type3Procs
	font, err := document.ResolveDict(ctx, doc, fontRef)
	if err == nil && font != nil && fontSubtype(ctx, doc, font) == "Type3" {
		t3Res, _ := document.ResolveDict(ctx, doc, font["Resources"])
		charProcs, _ := document.ResolveDict(ctx, doc, font["CharProcs"])
		if t3Res != nil && len(charProcs) > 0 {
			procs = &type3Procs{font: font, res: t3Res, charProcs: charProcs, encoding: resolveSimpleFontEncoding(ctx, doc, font)}
		}
	}
	if isRef && walk.type3 != nil {
		walk.type3[ref.ObjectNum] = procs
	}
	return procs
}

// claimStreamReads makes the claims of [fontJudgements.claimProgram] for the
// text-showing operators of one content stream, whose operators are ops and
// resources res, and of the streams it draws, in the order veraPDF parses
// them: a Form XObject's operators where the Do that draws it stands, a Type 3
// glyph procedure's where an operator shows its glyph
// ([fontJudgements.claimType3Reads]), and a tiling pattern's where an operator
// paints with it ([fontJudgements.claimPatternReads]), each before the
// operators that follow. site is the stream's [showSite] and paint the colours
// it starts with. depth bounds the recursion as [formTooDeep] bounds the form
// walk. unread makes the claims without judging the stream's glyphs by them.
// The forms walked are those [checkFormXObjectFonts] judges.
func (j *fontJudgements) claimStreamReads(ctx context.Context, doc *document.Document, walk claimWalk, ops []content.Operation, res ast.PdfDict, site showSite, paint paintState, depth int, unread bool) {
	if formTooDeep(doc, depth) || ctx.Err() != nil {
		return
	}
	// A scope no usage carries is one no stream is judged through.
	scope := site.key + "/"
	if unread {
		scope = "unread " + scope
	}
	fonts, _ := document.ResolveDict(ctx, doc, res["Font"])
	xobjs, _ := document.ResolveDict(ctx, doc, res["XObject"])
	patterns, _ := document.ResolveDict(ctx, doc, res["Pattern"])
	text := textStateWalk{mode: site.mode}
	colour := paintWalk{paintState: paint}
	for i, op := range ops {
		if i%contentOpCancelCheckInterval == 0 && ctx.Err() != nil {
			return
		}
		text.step(op)
		colour.step(op, patterns)
		if shown, isShow := shownOperand(op); isShow {
			ref, ok := fonts[ast.PdfName(text.font)]
			if text.font != "" && ok && showsString(shown) {
				id := fontIdentity(ref, ast.PdfName(text.font), site)
				j.claimProgram(scope+text.font, id, text.mode)
				if _, seen := walk.type3Modes[id]; !seen && walk.type3Modes != nil && walk.resolveType3Procs(ctx, doc, ref) != nil {
					walk.type3Modes[id] = text.mode
				}
				j.claimType3Reads(ctx, doc, walk, ref, ast.PdfName(text.font), site, shown, text.mode, colour.paintState, depth, unread)
			}
			fill, stroke := textPaints(text.mode)
			j.claimPaintReads(ctx, doc, walk, colour.paintState, fill, stroke, site.mode, depth)
			continue
		}
		if fill, stroke := pathPaints(op.Operator); fill || stroke {
			j.claimPaintReads(ctx, doc, walk, colour.paintState, fill, stroke, site.mode, depth)
			continue
		}
		if len(xobjs) == 0 {
			continue
		}
		form, ok := resolveFontForm(ctx, doc, xobjs, op, walk.visited, walk.pageNum)
		if !ok {
			continue
		}
		sub := streamSite(ctx, doc, form.ref, form.dict["Resources"], form.res)
		sub.mode = text.mode
		j.claimStreamReads(ctx, doc, walk, form.ops, form.res, sub, colour.paintState, depth+1, unread || walk.forms == formsClaimUnread)
	}
}

// claimPaintReads makes the claims of the tiling patterns an operator paints
// with, the fill colour's where it fills and the stroke colour's where it
// strokes, in a stream that starts in the text rendering mode mode; see
// [fontJudgements.claimPatternReads].
func (j *fontJudgements) claimPaintReads(ctx context.Context, doc *document.Document, walk claimWalk, paint paintState, fill, stroke bool, mode, depth int) {
	if fill {
		j.claimPatternReads(ctx, doc, walk, paint.fill, mode, depth)
	}
	if stroke {
		j.claimPatternReads(ctx, doc, walk, paint.stroke, mode, depth)
	}
}

// claimPatternReads makes the claims of the tiling pattern patternRef names,
// where an operator paints with it, without judging its glyphs by them. The
// cell starts in mode, the text rendering mode the painting stream starts in
// ([checkPatternFonts]).
//
// veraPDF parses a coloured tiling pattern's cell where an operator paints
// with the pattern, and never judges the glyphs the cell shows by the program
// reads that parse makes, so the glyph-presence and glyph-width rules pass
// them wherever the cell is reached, while the .notdef and ToUnicode rules
// judge them as any other. A path-painting operator paints with the fill
// colour where it fills and the stroke colour where it strokes (ISO 32000-1,
// 8.5.3.1, Table 60), and a text-showing operator with either as its text
// rendering mode fills or strokes (ISO 32000-1, 9.3.6, Table 106). A pattern
// selected and never painted with is reached from the operator selecting it,
// after the page, and judged there ([checkPatternFonts]).
//
// Measured with veraPDF 1.30 at PDF/A-1b, PDF/A-2b, PDF/A-2u, PDF/UA-1,
// PDF/UA-2 and WTPDF 1.0 on a cell showing a CID a TrueType CIDFont lacks: a
// page filling a rectangle with the pattern fails neither ISO 19005-2,
// 6.2.11.4.1 t2 nor 6.2.11.5 t1, and fails 6.2.11.8 t1 and 6.2.11.7.2 t1;
// page text showing another missing CID after the fill fails neither, before
// it both, and after a fill whose cell shows the CID in rendering mode 2 both.
// A pattern set with scn and never painted fails both; one filled with f*, B
// or inside q and Q, stroked with S after SCN, filled inside a form drawn
// before the page text, or whose cell draws a form showing the CID, claims
// its fonts where it is painted, as does page text painted with it, after its
// own glyphs; n, W n, S after scn and f after SCN paint nothing with it.
//
// # Corpus evidence
//
//   - All corpora, at PDF/A-1b, PDF/A-2b and PDF/A-2u, and at their own
//     profile for the verapdf files: claiming where a pattern is painted, and
//     where a Type 3 glyph is shown ([fontJudgements.claimType3Reads]), moves
//     no count. litho fontclaims_2b.pdf plants both.
func (j *fontJudgements) claimPatternReads(ctx context.Context, doc *document.Document, walk claimWalk, patternRef ast.PdfObject, mode, depth int) {
	if patternRef == nil {
		return
	}
	pattern, ok := resolveFontPattern(ctx, doc, patternRef, walk.visited, walk.pageNum, false)
	if !ok {
		return
	}
	site := streamSite(ctx, doc, pattern.ref, pattern.dict["Resources"], pattern.res)
	site.mode = mode
	j.claimStreamReads(ctx, doc, walk, pattern.ops, pattern.res, site, paintState{}, depth+1, true)
}

// claimType3Reads makes the claims of the glyph procedures a text-showing
// operator shows through fontRef, when it is a Type 3 font, in the order the
// operator shows their glyphs, each procedure once. site is the stream showing
// the font through the resource name fontName, shown the operand of the
// operator, and mode the text rendering mode it shows in, which each procedure
// starts in; paint and unread are as the stream's own
// ([fontJudgements.claimStreamReads]).
//
// veraPDF parses a glyph procedure where an operator shows its glyph, and
// judges the procedure's glyphs by the reads that parse makes. Measured with
// veraPDF 1.30 at PDF/A-1b, PDF/A-2b, PDF/UA-1 and WTPDF 1.0 on a procedure
// showing a CID a TrueType CIDFont lacks: a Type 3 glyph shown before page text
// showing two other missing CIDs fails ISO 19005-2, 6.2.11.4.1 t2 once, shown
// after it twice, and three times when either shows in a rendering mode the
// other does not use, the procedure taking the mode the Type 3 glyph is shown
// in; shown in a form at PDF/UA-1, where the form's claims are unread, it
// fails ISO 14289-1, 7.21.4.1 t2 no time.
func (j *fontJudgements) claimType3Reads(ctx context.Context, doc *document.Document, walk claimWalk, fontRef ast.PdfObject, fontName ast.PdfName, site showSite, shown ast.PdfObject, mode int, paint paintState, depth int, unread bool) {
	// A Type 3 font shown only in rendering mode 3 paints nothing, so its
	// glyph procedures select nothing for rendering; see
	// [checkType3CharProcFonts].
	if mode == invisibleRenderingMode || formTooDeep(doc, depth+1) {
		return
	}
	procs := walk.resolveType3Procs(ctx, doc, fontRef)
	if procs == nil {
		return
	}
	var codes []byte
	switch s := shown.(type) {
	case ast.PdfString:
		codes = []byte(s)
	case ast.PdfArray:
		for _, item := range s {
			if str, ok := item.(ast.PdfString); ok {
				codes = append(codes, str...)
			}
		}
	}
	for _, code := range codes {
		glyphName := procs.encoding[code]
		if glyphName == "" {
			continue
		}
		procRef := procs.charProcs[ast.PdfName(glyphName)]
		ref, isRef := procRef.(ast.PdfIndirectRef)
		if isRef {
			if walk.visited[ref.ObjectNum] {
				continue
			}
			walk.visited[ref.ObjectNum] = true
		}
		proc, ok := parseType3Proc(ctx, doc, procRef, glyphName, walk.pageNum)
		if !ok {
			continue
		}
		procSite := type3ProcSite(ctx, doc, fontRef, fontName, procs.font, procs.res, site, procRef)
		procSite.mode = mode
		j.claimStreamReads(ctx, doc, walk, proc, procs.res, procSite, paint, depth+1, unread)
	}
}

// paintState is what a content stream paints with where it selects a tiling
// pattern as a colour: the entry of its /Pattern resources the fill colour
// and the stroke colour name, nil where the colour is no pattern.
type paintState struct {
	fill, stroke ast.PdfObject
}

// paintWalk follows the [paintState] of one content stream through its
// operators. The colours are part of the graphics state (ISO 32000-1, 8.4.2,
// Table 52), so Q restores them; the stack holds one entry per q operator
// already present in the materialized operator slice, as [textStateWalk]'s
// does.
type paintWalk struct {
	paintState
	saved []paintState
}

// step applies op to the paint state, resolving a pattern name against the
// stream's /Pattern resources patterns. Per ISO 32000-1, 8.6.8, Table 74, scn
// and SCN select a pattern by the name they end with, and every other colour
// operator, cs and CS included, sets a colour that is no pattern.
func (w *paintWalk) step(op content.Operation, patterns ast.PdfDict) {
	switch op.Operator {
	case "q":
		w.saved = append(w.saved, w.paintState)
	case "Q":
		if n := len(w.saved); n > 0 {
			w.paintState = w.saved[n-1]
			w.saved = w.saved[:n-1]
		}
	case "cs", "sc", "g", "rg", "k":
		w.fill = nil
	case "CS", "SC", "G", "RG", "K":
		w.stroke = nil
	case "scn":
		w.fill = selectedPattern(op, patterns)
	case "SCN":
		w.stroke = selectedPattern(op, patterns)
	}
}

// selectedPattern returns the /Pattern resource an scn or SCN operator names
// by its last operand, nil when it names none.
func selectedPattern(op content.Operation, patterns ast.PdfDict) ast.PdfObject {
	if len(op.Operands) == 0 {
		return nil
	}
	name, ok := op.Operands[len(op.Operands)-1].(ast.PdfName)
	if !ok {
		return nil
	}
	return patterns[name]
}

// pathPaints reports whether the operator named op paints the current path
// with the fill colour and with the stroke colour (ISO 32000-1, 8.5.3.1, Table
// 60). n ends the path without painting it.
func pathPaints(op string) (fill, stroke bool) {
	switch op {
	case "f", "F", "f*":
		return true, false
	case "S", "s":
		return false, true
	case "B", "B*", "b", "b*":
		return true, true
	}
	return false, false
}

// textPaints reports whether text shown in the given text rendering mode is
// painted with the fill colour and with the stroke colour (ISO 32000-1, 9.3.6,
// Table 106): modes 0, 2, 4 and 6 fill, and 1, 2, 5 and 6 stroke.
func textPaints(mode int) (fill, stroke bool) {
	switch mode {
	case 0, 4:
		return true, false
	case 1, 5:
		return false, true
	case 2, 6:
		return true, true
	}
	return false, false
}

// formReads says whether the Form XObjects a page draws are judged by the
// claims they make ([fontJudgements.claimStreamReads]).
type formReads bool

const (
	// formsReadWhereDrawn judges a form's glyphs where it is the first to show
	// a font in a rendering mode.
	formsReadWhereDrawn formReads = false
	// formsClaimUnread makes a form's claims where the page draws it without
	// ever judging its glyphs by them.
	formsClaimUnread formReads = true
)

// pageFormReads returns how veraPDF, validating against profile, reads the
// program of a font the forms a page draws show.
//
// For PDF/A, veraPDF parses a form where the page draws it and judges its
// glyphs by that parse. For PDF/UA it builds a page's content as a semantic
// content stream (GFPDPage.parseContentStream builds a GFPDSemanticContentStream
// for a PDF/UA flavour), and a form the page draws then claims its rendering
// modes where drawn while none of its glyphs is judged. Measured with veraPDF
// 1.30 at PDF/UA-1 and PDF/UA-2 on a CID a TrueType CIDFont lacks, shown in a
// form: drawn alone, or before page text showing another missing CID, it fails
// neither ISO 14289-1, 7.21.4.1 t2 nor ISO 14289-2, 8.4.5.5.1 t2, and neither
// does the page text; drawn after that page text, the page text fails them
// once. WTPDF, which veraPDF builds on the PDF/UA-2 rules, is read as PDF/UA
// without a measurement of its own.
func pageFormReads(profile string) formReads {
	if IsPDFUA(profile) {
		return formsClaimUnread
	}
	return formsReadWhereDrawn
}

// annotationsParsedFirst reports whether veraPDF, validating against profile,
// parses a page's annotation appearances before the page's content, and so
// reads a font's program for an annotation that shows it in a rendering mode
// before the page text that shows it in the same mode.
//
// veraPDF parses both where it first needs them. The PDF/A-2 and later profiles
// judge a page's transparency (ISO 19005-2, 6.2.10), which veraPDF computes
// from the page's content and then its annotations (GFPDPage.getcontainsTransparency),
// as soon as it meets the page. PDF/A-1 judges none, so the two are parsed as
// veraPDF gathers the page's links, which it does last to first
// (BaseValidator.addAllLinkedObjects), annotations before content. Measured
// with veraPDF 1.30 on a CID a TrueType CIDFont lacks: shown in an annotation
// appearance after page text that shows another CID, it fails ISO 19005-1,
// 6.3.5 t1 and 6.3.6 t1 at PDF/A-1b and neither ISO 19005-2, 6.2.11.4.1 t2 nor
// 6.2.11.5 t1 at PDF/A-2b and PDF/A-2u; shown by the page text instead, it
// fails neither at PDF/A-1b and both at PDF/A-2b and PDF/A-2u; a form the page
// draws orders as the page text does. PDF/UA judges no page transparency
// either, and an annotation's missing CIDs fail ISO 14289-1, 7.21.4.1 t2 and
// ISO 14289-2, 8.4.5.5.1 t2 at PDF/UA-1 and PDF/UA-2 where the page text's
// fail neither. PDF/A-3 and PDF/A-4 keep the PDF/A-2 order, which was not
// measured for them.
func annotationsParsedFirst(profile string) bool {
	return IsPDFUA(profile) || PDFAPart(profile) == 1
}

// claimAnnotationReads makes the claims of [fontJudgements.claimStreamReads]
// for the appearance streams of the annotations of page, in the order
// [checkAnnotationAppearanceFonts] walks them, pageNum being the page's number.
// modes receives the rendering mode each Type 3 font is first shown in
// ([claimWalk]).
func (j *fontJudgements) claimAnnotationReads(ctx context.Context, doc *document.Document, page ast.PdfDict, pageNum int, modes map[string]int) {
	annots, err := document.ResolveArray(ctx, doc, page["Annots"])
	if err != nil || len(annots) == 0 {
		return
	}
	visited := make(map[int]bool)
	for _, annotObj := range annots {
		if ctx.Err() != nil {
			return
		}
		annot, err := document.ResolveDict(ctx, doc, annotObj)
		if err != nil || annot == nil {
			continue
		}
		apDict, err := document.ResolveDict(ctx, doc, annot["AP"])
		if err != nil || apDict == nil {
			continue
		}
		for _, key := range []ast.PdfName{"N", "R", "D"} {
			if apObj, ok := apDict[key]; ok {
				j.claimAppearanceReads(ctx, doc, apObj, pageNum, visited, modes, 0)
			}
		}
	}
}

// claimAppearanceReads is [fontJudgements.claimAnnotationReads] for one
// appearance entry, a stream or a state subdictionary of streams, walked as
// [checkAppearanceStreamFonts] walks it.
func (j *fontJudgements) claimAppearanceReads(ctx context.Context, doc *document.Document, apObj ast.PdfObject, pageNum int, visited map[int]bool, modes map[string]int, stateCount int) {
	stream, err := document.ResolveStream(ctx, doc, apObj)
	if err != nil {
		subDict, err := document.ResolveDict(ctx, doc, apObj)
		if err != nil || subDict == nil {
			return
		}
		for _, stateName := range sortedNames(subDict) {
			if stateCount >= maxAppearanceStateFonts {
				break
			}
			stateCount++
			j.claimAppearanceReads(ctx, doc, subDict[stateName], pageNum, visited, modes, stateCount)
		}
		return
	}
	if ref, ok := apObj.(ast.PdfIndirectRef); ok {
		if visited[ref.ObjectNum] {
			return
		}
		visited[ref.ObjectNum] = true
	}
	res, _ := document.ResolveDict(ctx, doc, stream.Dict["Resources"])
	if res == nil {
		return
	}
	data, reads := decodeContentStream(ctx, doc, stream)
	if !reads {
		return
	}
	ops, err := content.ParseStreamData(ctx, data)
	if err != nil {
		doc.Logger.Debug("compliance: fonts: cannot parse appearance stream", "page", pageNum, "error", err)
		return
	}
	walk := claimWalk{pageNum: pageNum, visited: visited, forms: formsReadWhereDrawn, type3: make(map[int]*type3Procs), type3Modes: modes}
	j.claimStreamReads(ctx, doc, walk, ops, res, streamSite(ctx, doc, apObj, stream.Dict["Resources"], res), paintState{}, 0, false)
}

// showsString reports whether the operand of a text-showing operator holds a
// string, which is what [collectFontUsageAt] records a show for.
func showsString(obj ast.PdfObject) bool {
	switch v := obj.(type) {
	case ast.PdfString:
		return true
	case ast.PdfArray:
		for _, item := range v {
			if _, ok := item.(ast.PdfString); ok {
				return true
			}
		}
	}
	return false
}

// describe renders where a glyph stated for more than one code or context of
// the same stream was shown.
func (g shownGlyph) describe() string {
	at := g.at.describe()
	if g.code == g.glyph {
		return at
	}
	code := " (code <" + strings.ToUpper(strconv.FormatUint(uint64(g.code), 16)) + ">)"
	if at == "" {
		return code
	}
	return code + at
}

// invisibleRenderingMode is text rendering mode 3, neither fill nor stroke
// (ISO 32000-1, 9.3.6, Table 106).
const invisibleRenderingMode = 3

// shownGlyphs maps each glyph the checks judge, the character code of a
// simple font or the CID of a composite one, to the distinct character codes
// and contexts the shows of usage select it with. It is nil when the codes
// cannot be read.
func shownGlyphs(ctx context.Context, doc *document.Document, font ast.PdfDict, usage *fontUsageInfo) map[uint32][]shownGlyph {
	if usage == nil || len(usage.shows) == 0 {
		return nil
	}
	split := func(s ast.PdfString) []shownGlyph {
		codes := singleByteCodes([]byte(s))
		out := make([]shownGlyph, len(codes))
		for i, c := range codes {
			out[i] = shownGlyph{code: c, glyph: c}
		}
		return out
	}
	if fontSubtype(ctx, doc, font) == "Type0" {
		if split = type0ShownGlyphs(ctx, doc, font); split == nil {
			return nil
		}
	}
	seen := make(map[shownGlyph]bool)
	out := make(map[uint32][]shownGlyph)
	for _, show := range usage.shows {
		for _, g := range split(show.str) {
			g.at = show.at
			if seen[g] {
				continue
			}
			seen[g] = true
			out[g.glyph] = append(out[g.glyph], g)
		}
	}
	return out
}

// type0ShownGlyphs returns how a composite font's /Encoding turns a shown
// string into its character codes and the CIDs they select, decoding as
// [collectType0CIDs] does: two bytes per code, each its own CID, under
// Identity-H or Identity-V, through the CMap stream an embedded encoding holds,
// and through the bundled predefined CMap otherwise. A code that selects no
// CID litho can name is left out. It returns nil when the encoding cannot be
// read.
func type0ShownGlyphs(ctx context.Context, doc *document.Document, font ast.PdfDict) func(ast.PdfString) []shownGlyph {
	encName, _ := document.ResolveName(ctx, doc, font["Encoding"])
	switch encName {
	case "Identity-H", "Identity-V":
		return func(s ast.PdfString) []shownGlyph {
			data := []byte(s)
			out := make([]shownGlyph, 0, len(data)/2)
			for i := 0; i+1 < len(data); i += 2 {
				cid := uint32(data[i])<<8 | uint32(data[i+1])
				out = append(out, shownGlyph{code: cid, glyph: cid})
			}
			return out
		}
	}
	// A predefined CMap reads as an embedded one, its usecmap chain and notdef
	// mappings resolved; see [collectType0CIDs].
	var m *cmap.CIDMap
	if encName == "" {
		m = embeddedEncodingCIDMap(ctx, doc, font["Encoding"])
	} else {
		m = cmap.LoadConformanceCIDMap(string(encName))
	}
	if m == nil {
		return nil
	}
	return func(s ast.PdfString) []shownGlyph {
		return zipCodesAndCIDs(m, []byte(s), m.UnmappedNotdef())
	}
}

// zipCodesAndCIDs pairs each character code m reads from data with the CID it
// selects. [cmap.CIDMap.Codes] and [cmap.CIDMap.Decode] split data the same
// way, one entry per code. An unmapped code selects CID 0 when unmappedNotdef
// holds and is left out otherwise.
func zipCodesAndCIDs(m *cmap.CIDMap, data []byte, unmappedNotdef bool) []shownGlyph {
	codes, cids := m.Codes(data), m.Decode(data)
	out := make([]shownGlyph, 0, len(cids))
	for i, c := range cids {
		if i >= len(codes) {
			break
		}
		switch {
		case !c.Mapped:
			if unmappedNotdef && !c.Undefined {
				out = append(out, shownGlyph{code: codes[i], glyph: 0})
			}
		case c.CID >= 0 && c.CID <= maxCID:
			out = append(out, shownGlyph{code: codes[i], glyph: uint32(c.CID)})
		}
	}
	return out
}
