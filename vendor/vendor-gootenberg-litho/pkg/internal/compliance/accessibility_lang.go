package compliance

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/core/ast"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/core/document"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/graphics/content"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/intconv"
)

// langTagAlphaNum and langTagAlphaOnly encode the two language-tag grammars the
// profiles require: RFC 3066 / BCP 47 (alphanumeric subtags) for PDF/A-2/3/4 and
// PDF/UA, and the stricter alpha-only subtags ISO 19005-1 §6.8.4 t1 demands for
// PDF/A-1.
//
//nolint:gochecknoglobals // compiled-once regex tables.
var (
	langTagAlphaNum  = regexp.MustCompile(`^[a-zA-Z]{1,8}(-[a-zA-Z0-9]{1,8})*$`)
	langTagAlphaOnly = regexp.MustCompile(`^[a-zA-Z]{1,8}(-[a-zA-Z]{1,8})*$`)
)

// spanLangSubjects pairs each /Span marked-content property whose text needs a
// determinable natural language with the test that reports it. Mirrors the three
// ISO 14289-1 §7.2 SEMarkedContent rules, which differ only in the property key.
//
//nolint:gochecknoglobals // static spec table (ISO 14289-1 §7.2 t30/t31/t32).
var spanLangSubjects = []struct {
	key  ast.PdfName
	rule Rule
}{
	{"ActualText", Rule_14289_1_7_2_t30},
	{"Alt", Rule_14289_1_7_2_t31},
	{"E", Rule_14289_1_7_2_t32},
}

// contentOpCancelCheckInterval is how many content-stream operators a scan
// processes between cancellation checks. Checking every operator would dominate
// the scan, and 200 operators is short enough to abandon a crafted stream
// promptly. Anti-DoS guard, not spec-mandated.
const contentOpCancelCheckInterval = 200

// checkMarkedContentLang validates the language tag of any /Lang set on a
// marked-content property list in content (see [forEachContentLang] for which
// ones). A /Lang on a marked-content property list is a language tag like any
// other, so it must match the RFC 3066 / BCP 47 grammar; an ill-formed value
// fails UA-1 §7.2 t29 or UA-2 §8.4.4 t2. The dict-based catalog and
// structure-tree checks operate on object dictionaries and never reach
// content-operator language tags, so this content-stream pass is required to
// cover them.
//
// # Corpus evidence
//
//   - All corpora: over the 71 files veraPDF parses among the 72 whose pages
//     or forms spell "/Lang" in their content, the count equals veraPDF's on
//     every file at PDF/UA-1 and PDF/UA-2, as it did when a DP operator
//     counted and forms and annotation appearances did not.
func checkMarkedContentLang(ctx context.Context, doc *document.Document, catalog ast.PdfDict, profile string) []Violation {
	if !IsPDFUA(profile) {
		return nil
	}
	rule := langValidRule(profile)

	var results []Violation
	forEachContentLang(ctx, doc, catalog, func(pageNum int, langObj ast.PdfObject, _ string) {
		// Best-effort: a /Lang that resolves to a non-string is reported as the
		// empty tag it decodes to, which fails the Language-Tag grammar just as
		// the malformed value does.
		lang, _ := document.ResolveString(ctx, doc, langObj)
		// A /Lang present on a marked-content sequence must be a valid
		// Language-Tag; for PDF/UA an empty value is invalid (UA-1 §7.2 t29
		// / UA-2 §8.4.4 t2), unlike PDF/A where an empty text string is
		// permitted. This pass runs only under PDF/UA (guarded above).
		tag := strings.TrimSpace(document.DecodePdfString(lang))
		if tag == "" || !IsValidUALangTag(lang) {
			results = append(results, failf(rule,
				"page %d: marked-content /Lang %q is not a valid language tag", pageNum, tag)...)
		}
	})
	return results
}

// forEachPageContentOps parses every page content stream and invokes fn with the
// page index, the page and the parsed operations. A page whose content is
// absent or unparsable is skipped. fn returns true to stop the scan early.
func forEachPageContentOps(ctx context.Context, doc *document.Document, catalog ast.PdfDict, fn func(pageIdx int, page *pageObject, ops []content.Operation) bool) {
	pages := collectPageObjects(ctx, doc, catalog)
	for pageIdx := range pages {
		if ctx.Err() != nil {
			return
		}
		page := &pages[pageIdx]
		data, err := resolvePageContentBytes(ctx, doc, page.dict)
		if err != nil || len(data) == 0 {
			continue
		}
		ops, err := content.ParseStreamData(ctx, data)
		if err != nil {
			continue
		}
		if fn(pageIdx, page, ops) {
			return
		}
	}
}

// markedContentProps resolves the property list of a BDC or DP operator in one
// content stream: a page's, a Form XObject's or an annotation appearance's. A
// property list written inline is the operand itself, and a named one comes
// from the /Properties of the stream's resources (ISO 32000-1, 14.6.2). A
// Form XObject or an annotation appearance names through its own resources
// first and then through the page's, as veraPDF's
// PDResourcesHandler.getProperties resolves every stream but the page's own.
// Each /Properties dictionary is resolved once and reused: a content stream can
// carry thousands of marked-content operators.
//
// # Corpus evidence
//
//   - pdfjs issue20722.pdf: the one file whose marked content names a list
//     carrying an /MCID, from its pages and from its forms' own resources, and
//     it has no structure tree, so no rule set moves.
//   - litho mcform_2a.pdf: the one file whose form names a list only the page
//     defines, carrying a /Lang.
type markedContentProps struct {
	doc  *document.Document
	page ast.PdfDict
	// resources names the property lists first: the resources a page states or
	// inherits (see [pageObject.effectiveResources]). Nil reads the /Resources
	// page states itself, which is what a Form XObject's content names them
	// from.
	resources ast.PdfDict
	// pageResources are the resources of the page a Form XObject or an
	// annotation appearance is drawn on, which define a name the stream's own
	// resources leave out. Nil for a page's own content.
	pageResources ast.PdfDict
	props         ast.PdfDict
	pageProps     ast.PdfDict
	resolved      bool
	// parentTree is the structure tree's ParentTree when the scan judges
	// MCID-owned text through the tree, nil otherwise; owners caches the entry
	// page's /StructParents selects in it.
	parentTree     ast.PdfDict
	owners         ast.PdfArray
	ownersResolved bool
	// ownersComplete reports whether the ParentTree read that filled owners
	// finished. A read the depth bound stopped cannot say what owns an MCID.
	ownersComplete bool
}

// dict returns the property list op carries, or nil when it carries none or the
// list cannot be resolved. veraPDF leaves its properties dict null in the same
// cases (GFOpMarkedContent.initializePropertiesDict), so every property-derived
// test passes for such an operator.
func (m *markedContentProps) dict(ctx context.Context, op content.Operation) ast.PdfDict {
	if len(op.Operands) < 2 {
		return nil
	}
	switch v := op.Operands[1].(type) {
	case ast.PdfDict:
		return v
	case ast.PdfName:
		if !m.resolved {
			res := m.resources
			if res == nil {
				res = resolveResources(ctx, m.doc, m.page)
			}
			// Best-effort: a missing or unresolvable /Properties dict leaves
			// the map nil, and a nil map defines no name.
			m.props, _ = document.ResolveDict(ctx, m.doc, res["Properties"])
			m.pageProps, _ = document.ResolveDict(ctx, m.doc, m.pageResources["Properties"])
			m.resolved = true
		}
		// A name the stream's own resources define, even as something other
		// than a dictionary, is answered there; only one they leave out, or
		// define as null (ISO 32000-1, 7.3.7), falls to the page's.
		entry, ok := m.props[v]
		if !ok || isNullObject(entry) {
			entry = m.pageProps[v]
		}
		if entry == nil {
			return nil
		}
		// Best-effort: an unresolvable property entry yields nil, which callers
		// treat as "no property list".
		pd, _ := document.ResolveDict(ctx, m.doc, entry)
		return pd
	}
	return nil
}

// mcid returns the marked-content identifier the property list of a BDC
// operator carries, inline or named ([markedContentProps.dict]), or -1 when it
// carries none. Only an integer counts ([mcidValue]). veraPDF reads the
// identifier from the same property list (GFOpMarkedContent.getMCID, over
// initializePropertiesDict), so a sequence naming its list from /Properties is
// tied to the structure element the ParentTree maps as surely as one writing
// it inline.
func (m *markedContentProps) mcid(ctx context.Context, op content.Operation) int {
	if op.Operator != "BDC" {
		return -1
	}
	pd := m.dict(ctx, op)
	if pd == nil {
		return -1
	}
	mcid, ok := mcidValue(ctx, m.doc, pd["MCID"])
	if !ok || mcid < 0 {
		return -1
	}
	return mcid
}

// pageRes returns the resources of the page the stream m reads is drawn on,
// which name what a Form XObject it draws leaves out.
func (m *markedContentProps) pageRes(ctx context.Context) ast.PdfDict {
	if m.pageResources != nil {
		return m.pageResources
	}
	if m.resources != nil {
		return m.resources
	}
	return resolveResources(ctx, m.doc, m.page)
}

// checkSpanMarkedContentLang reports ISO 14289-1 §7.2 t30, t31 and t32: text
// carried by the /ActualText, /Alt and /E entries of a /Span marked-content
// sequence must have a determinable natural language.
//
// The three rules share one shape, differing only in the property key:
//
//	tag != 'Span' || <key> == null || Lang != null || inheritedLang != null ||
//	gContainsCatalogLang == true
//
// A language is in scope when the catalog carries a /Lang
// (GFPDDocument.getcontainsLang), when the sequence's own property list carries
// one, or when an enclosing sequence or the structure element owning a
// sequence's marked-content identifier supplies one
// (GFOpMarkedContent.getInheritedLang, GFOp_BDC.getStructParentLang).
//
// Presence decides, never the value: an empty /Lang is a non-null COSString for
// veraPDF and determines the language, exactly as §7.2 t34 already treats it. A
// malformed tag is a present one here; its grammar is reported separately by
// [checkMarkedContentLang] as §7.2 t29.
//
// PDF/UA-2 is out of scope: PDFUA-2-ISO32005.xml declares no SEMarkedContent
// rule and no inheritedLang term, so ISO 32005 has no counterpart to implement.
func checkSpanMarkedContentLang(ctx context.Context, doc *document.Document, catalog ast.PdfDict, profile string) []Violation {
	if profile != "PDF/UA-1" {
		return nil
	}

	// gContainsCatalogLang: a catalog /Lang that resolves to a string, the empty
	// string included, determines the language for every marked-content sequence.
	if hasStringKeyPresent(ctx, doc, catalog, "Lang") {
		return nil
	}

	var parentTree ast.PdfDict
	if treeRoot, err := document.ResolveDict(ctx, doc, catalog["StructTreeRoot"]); err == nil && treeRoot != nil {
		// Best-effort: without a resolvable ParentTree no sequence reaches a
		// structure element, which is veraPDF's null struct-parent language.
		parentTree, _ = document.ResolveDict(ctx, doc, treeRoot["ParentTree"])
	}

	var results []Violation
	forEachPageContentOps(ctx, doc, catalog, func(pageIdx int, page *pageObject, ops []content.Operation) bool {
		results = append(results, spanLangViolations(ctx, doc, parentTree, page.dict, page.effectiveResources(ctx, doc), pageIdx, ops)...)
		return ctx.Err() != nil
	})
	return results
}

// spanLangViolations scans one page's operations for /Span marked-content
// sequences whose natural language cannot be determined, following the Form
// XObjects the page draws.
func spanLangViolations(ctx context.Context, doc *document.Document, parentTree, page, res ast.PdfDict, pageIdx int, ops []content.Operation) []Violation {
	scan := spanLangScan{doc: doc, parentTree: parentTree, pageRes: res, pageIdx: pageIdx, seen: make(map[int]bool)}
	return scan.ops(ctx, ops, page, res, false, 0)
}

// spanLangScan carries what one page's /Span scan shares across the Form
// XObjects it follows: the structure tree's ParentTree, the page's resources,
// which name the property lists a form's own leave out, the page number the
// findings name, and the XObjects already scanned, so a cyclic or repeated
// invocation chain is walked once.
type spanLangScan struct {
	doc        *document.Document
	parentTree ast.PdfDict
	pageRes    ast.PdfDict
	pageIdx    int
	seen       map[int]bool
}

// ops scans one content stream. owner is the dictionary the stream belongs to (the
// page, or a Form XObject's stream dictionary), which names its property lists
// and its /StructParents; res resolves the XObjects it draws. covered reports
// whether the sequence enclosing the stream already supplies a language, and
// depth caps the invocation chain at the form budget ([formTooDeep]).
//
// # Corpus evidence
//
//   - pdfjs issue19971.pdf: veraPDF reports each /Span with /ActualText in the
//     Form XObject the page draws, as it does for the page's own stream.
func (s *spanLangScan) ops(ctx context.Context, ops []content.Operation, owner, res ast.PdfDict, covered bool, depth int) []Violation {
	if formTooDeep(s.doc, depth) {
		return nil
	}
	props := markedContentProps{doc: s.doc, page: owner, pageResources: s.pageRes}
	if depth == 0 {
		// The page's own content, whose property lists its resources name,
		// stated or inherited.
		props = markedContentProps{doc: s.doc, page: owner, resources: res}
	}
	// Completeness is not threaded here: this scan asks only whether a language
	// covers a sequence, and a truncated read withholds languages rather than
	// inventing a missing one. Measured on a ParentTree nested past the bound,
	// which adds no span-language finding.
	entries, _ := pageParentTreeEntries(ctx, s.doc, s.parentTree, owner)
	owners := structElemLang{
		doc:     s.doc,
		entries: entries,
		cache:   make(map[int]bool),
	}

	// open records, per open marked-content sequence, whether it supplies a
	// language; inScope counts the ones that do, so testing the whole enclosing
	// chain stays constant time. Nesting is bounded by len(ops), which the caller
	// already holds.
	var open []bool
	inScope := 0

	var results []Violation
	for i, op := range ops {
		if i%contentOpCancelCheckInterval == 0 && ctx.Err() != nil {
			return results
		}
		switch op.Operator {
		case "BMC":
			// BMC carries no property list, so it supplies neither /Lang nor an
			// /MCID: veraPDF never initializes a properties dict for it.
			open = append(open, false)
		case "BDC":
			pd := props.dict(ctx, op)
			supplies := pd != nil && (hasStringKeyPresent(ctx, s.doc, pd, "Lang") || owners.hasLang(ctx, pd))
			open = append(open, supplies)
			if supplies {
				inScope++
			} else if inScope == 0 && !covered {
				results = append(results, spanPropLangViolations(ctx, s.doc, op, pd, s.pageIdx)...)
			}
		case "EMC":
			if n := len(open); n > 0 {
				if open[n-1] {
					inScope--
				}
				open = open[:n-1]
			}
		case "Do":
			// veraPDF builds the marked content of a Form XObject a page draws
			// as it does the page's own, so a form's /Span with /ActualText
			// reports too. The form paints inside the sequence the Do sits in
			// (ISO 32000-1 §14.6), whose language covers it.
			results = append(results, s.form(ctx, op, res, covered || inScope > 0, depth)...)
		}
	}
	return results
}

// form scans the Form XObject a Do operator draws. A Do naming an absent or
// non-Form XObject, or one that cannot be read, shows no marked content (ISO
// 32000-1 §8.10.1).
func (s *spanLangScan) form(ctx context.Context, op content.Operation, res ast.PdfDict, covered bool, depth int) []Violation {
	if res == nil || len(op.Operands) < 1 {
		return nil
	}
	name, ok := op.Operands[0].(ast.PdfName)
	if !ok {
		return nil
	}
	xobjects, err := document.ResolveDict(ctx, s.doc, res["XObject"])
	if err != nil || xobjects == nil {
		return nil
	}
	if ref, isRef := xobjects[name].(ast.PdfIndirectRef); isRef {
		if s.seen[ref.ObjectNum] {
			return nil
		}
		s.seen[ref.ObjectNum] = true
	}
	stream, err := document.ResolveStream(ctx, s.doc, xobjects[name])
	if err != nil || stream.Dict == nil {
		return nil
	}
	if subtype, _ := document.ResolveName(ctx, s.doc, stream.Dict["Subtype"]); subtype != "Form" {
		return nil
	}
	data, reads := decodeContentStream(ctx, s.doc, stream)
	if !reads {
		return nil
	}
	formOps, err := content.ParseStreamData(ctx, data)
	if err != nil {
		s.doc.Logger.Debug("compliance.accessibility: cannot parse Form XObject content stream", "error", err)
		return nil
	}
	// A Form XObject without its own /Resources inherits the invoking stream's
	// (ISO 32000-1 §8.10.2), so nested names still resolve.
	subRes, err := document.ResolveDict(ctx, s.doc, stream.Dict["Resources"])
	if err != nil || subRes == nil {
		subRes = res
	}
	return s.ops(ctx, formOps, stream.Dict, subRes, covered, depth+1)
}

// spanPropLangViolations reports §7.2 t30/t31/t32 for a marked-content sequence
// already known to have no language in scope. Only a /Span tag is a subject, and
// only a property that resolves to a string counts as present, matching
// veraPDF's typed getStringAttribute accessors.
func spanPropLangViolations(ctx context.Context, doc *document.Document, op content.Operation, pd ast.PdfDict, pageIdx int) []Violation {
	if pd == nil || len(op.Operands) < 2 {
		return nil
	}
	if tag, ok := op.Operands[0].(ast.PdfName); !ok || tag != "Span" {
		return nil
	}

	var results []Violation
	for _, subject := range spanLangSubjects {
		if hasStringKeyPresent(ctx, doc, pd, subject.key) {
			results = append(results, failf(subject.rule,
				"page %d: /Span marked content /%s", pageIdx+1, subject.key)...)
		}
	}
	return results
}

// structElemLang answers, for one page, whether the structure element owning a
// marked-content identifier reaches a /Lang. entries is that page's ParentTree
// array, indexed by marked-content identifier (ISO 32000-1 §14.7.4.4). cache
// keeps a page whose thousands of sequences share a few identifiers from walking
// the same /P chain over and over.
type structElemLang struct {
	doc     *document.Document
	entries ast.PdfArray
	cache   map[int]bool
}

// hasLang reports whether the structure element owning the /MCID in pd, or one
// of that element's /P ancestors, carries a /Lang. It mirrors
// GFOp_BDC.getStructParentLang: the identifier selects a ParentTree entry, and
// the walk stops at the first ancestor holding a /Lang key whatever its value.
func (s *structElemLang) hasLang(ctx context.Context, pd ast.PdfDict) bool {
	if len(s.entries) == 0 {
		return false
	}
	// An /MCID counts only as an integer, as GFOpMarkedContent.getMCID reads it
	// (mcidValue): a null one no longer borrows element 0's /Lang.
	mcid, ok := mcidValue(ctx, s.doc, pd["MCID"])
	if !ok || mcid < 0 || mcid >= len(s.entries) {
		return false
	}
	if found, ok := s.cache[mcid]; ok {
		return found
	}
	elem, err := document.ResolveDict(ctx, s.doc, s.entries[mcid])
	found := err == nil && elem != nil && structElemChainHasLang(ctx, s.doc, elem)
	s.cache[mcid] = found
	return found
}

// structElemChainHasLang reports whether elem or one of its /P ancestors carries
// a /Lang key. Presence decides, not the value, matching veraPDF's
// COSObject.getStringKey walk. seen breaks a crafted /P cycle and
// maxStructTreeWalkDepth bounds a long chain.
func structElemChainHasLang(ctx context.Context, doc *document.Document, elem ast.PdfDict) bool {
	seen := make(map[int]bool)
	for depth := 0; elem != nil && depth <= maxStructTreeWalkDepth; depth++ {
		if hasStringKeyPresent(ctx, doc, elem, "Lang") {
			return true
		}
		parentObj, ok := elem["P"]
		if !ok {
			return false
		}
		if ref, ok := parentObj.(ast.PdfIndirectRef); ok {
			if seen[ref.ObjectNum] {
				return false
			}
			seen[ref.ObjectNum] = true
		}
		parent, err := document.ResolveDict(ctx, doc, parentObj)
		if err != nil {
			return false
		}
		elem = parent
	}
	return false
}

// pageParentTreeEntries returns the ParentTree array a page's /StructParents key
// selects, or nil when the page declares none or the lookup fails. The array is
// indexed by marked-content identifier (ISO 32000-1 §14.7.4.4).
//
// complete reports whether the lookup read the tree whole. A page that declares
// no entry returns nil and complete: nothing owns its marked content, and that
// is an answer. A read [maxEFNameTreeDepth] stopped returns nil and incomplete,
// which is not.
func pageParentTreeEntries(ctx context.Context, doc *document.Document, parentTree, page ast.PdfDict) (entries ast.PdfArray, complete bool) {
	if parentTree == nil {
		return nil, true
	}
	spObj, ok := page["StructParents"]
	if !ok {
		return nil, true
	}
	key, err := document.ResolveInt(ctx, doc, spObj)
	if err != nil {
		return nil, true
	}
	return numberTreeLookup(ctx, doc, parentTree, intconv.Clamp(key), 0, make(map[int]bool))
}

// checkLangRequired ensures the catalog has a /Lang key with a valid RFC 3066 tag.
// Rule mapping:
//   - Missing /Lang or empty /Lang in catalog -> langRequiredRule (t34 for PDF/UA-1, 8.4.4 t01 for PDF/UA-2)
//   - Present but invalid /Lang format        -> langValidRule (t29 for PDF/UA-1, 8.4.4 t02 for PDF/UA-2)
func checkLangRequired(ctx context.Context, doc *document.Document, catalog ast.PdfDict, profile string) []Violation {
	langRule := langRequiredRule(profile)
	validRule := langValidRule(profile)

	catalogLang := resolveNonEmptyLang(ctx, doc, catalog)

	if catalogLang == "" {
		// A /Lang entry that is present but empty is an invalid Language-Tag,
		// not an absent one. The empty string fails the Language-Tag grammar, so
		// it is the lang-valid rule (UA-1 §7.2 t29 / UA-2 §8.4.4 t2) that fires,
		// not the undeterminable-language path. Only a genuinely absent /Lang
		// takes the determinability path below.
		if langPresentButEmpty(ctx, doc, catalog) {
			return failf(validRule, "catalog /Lang is empty")
		}

		// PDF/UA-2 §8.4.4 requires catalog /Lang explicitly (t1); the grammar of
		// any /Lang on a structure element is still validated (empty/malformed
		// fires §8.4.4 t2), since the catalog-present struct-walk below is
		// skipped on this early return.
		if profile == "PDF/UA-2" {
			return append(fail(langRule, "catalog"), validateStructureLangs(ctx, doc, catalog, validRule)...)
		}

		// PDF/UA-1 §7.2 t34: natural language must be determinable. If catalog
		// /Lang is absent, the language can still be determined through the
		// structure tree. The tree root or individual elements may carry /Lang.
		results := checkStructureTreeLangCoverage(ctx, doc, catalog, langRule, validRule)
		results = append(results, checkAnnotFormLang(ctx, doc, catalog)...)

		// §7.2 t33: the document metadata's natural language must be
		// determinable. With no catalog /Lang, each language alternative in the
		// metadata must name its language: one whose single item is qualified
		// only "x-default" leaves it undetermined.
		//
		// The rule's subject is a language alternative (veraPDF's XMPLangAlt,
		// test xDefault == false || gContainsCatalogLang == true), so a packet
		// carrying no alternative at all presents nothing to qualify and passes.
		// Reporting on a bare packet flagged every metadata stream without a
		// dc:title or dc:description.
		//
		// A packet that is not well-formed XML presents no alternative either:
		// XML 1.0 §2.1 gives it no infoset, so veraPDF builds no XMPLangAlt
		// from it. Reading one out of a malformed packet condemned a document
		// on a qualifier only litho's lenient scan could see.
		if documentMetadataLangUndetermined(ctx, doc, catalog) {
			results = append(results, fail(Rule_14289_1_7_2_t33, "document metadata")...)
		}
		return results
	}

	if !langEntryValid(ctx, doc, catalog) {
		return failf(validRule, "lang=%s", catalogLang)
	}

	// Catalog provides global /Lang. Validate /Lang format in structure elements.
	return validateStructureLangs(ctx, doc, catalog, validRule)
}

// documentMetadataLangUndetermined reports whether any metadata stream the
// document carries leaves its natural language undetermined for ISO 14289-1,
// 7.2 t33. The caller has established that the catalog carries no /Lang.
//
// ISO 32000-1, 14.3.2 lets any component carry a /Metadata stream, and veraPDF
// judges each one, not the catalog's alone: it models the /Metadata of every
// dictionary in the cross-reference table whose /Type is not /Catalog
// (GFCosDict.getMetadata over GFCosDocument's indirectObjects), which
// [xmpCollectMetadataStreams] and [xmpPacketBytes] already mirror.
//
// # Corpus evidence
//
//   - pdfjs bug867484.pdf: gives a structure element a packet whose dc:title
//     and dc:description carry only x-default; veraPDF reports it, and litho,
//     which read the catalog's packet only, did not.
func documentMetadataLangUndetermined(ctx context.Context, doc *document.Document, catalog ast.PdfDict) bool {
	if data, ok := readCatalogXMP(ctx, doc, catalog); ok && xmpLangUndetermined(data) {
		return true
	}
	for _, objNum := range xmpCollectMetadataStreams(ctx, doc, catalog) {
		if data := xmpPacketBytes(ctx, doc, objNum); data != nil && xmpLangUndetermined(data) {
			return true
		}
	}
	return false
}

// xmpLangUndetermined reports whether a metadata packet holds a language
// alternative qualified only by x-default ([xmpLangAltOnlyXDefault]). A packet
// that is not well-formed XML presents no alternative at all (XML 1.0, 2.1), so
// it leaves no language undetermined.
func xmpLangUndetermined(data []byte) bool {
	return xmpWellFormed(data) && xmpLangAltOnlyXDefault(data)
}

// resolveNonEmptyLang resolves a /Lang entry from a dict and returns the trimmed
// string, or "" if absent, unresolvable, or empty/whitespace.
func resolveNonEmptyLang(ctx context.Context, doc *document.Document, dict ast.PdfDict) string {
	langObj, ok := dict["Lang"]
	if !ok {
		return ""
	}
	langStr, err := document.ResolveString(ctx, doc, langObj)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(document.DecodePdfString(langStr))
}

// langEntryValid reports whether dict's /Lang passes the PDF/UA Language-Tag
// test as written ([IsValidUALangTag]). An absent or unreadable entry passes:
// the callers judge presence and emptiness themselves.
func langEntryValid(ctx context.Context, doc *document.Document, dict ast.PdfDict) bool {
	s, ok := langString(ctx, doc, dict)
	if !ok {
		return true
	}
	return IsValidUALangTag(s)
}

// langString returns the string dict's /Lang resolves to, and false when the
// entry is absent or resolves to anything but a string. A /Lang that resolves to
// null is absent (ISO 32000-1, 7.3.7 and 7.3.10), not the empty tag
// document.ResolveString would read it as: veraPDF reports no invalid tag for
// one on the catalog or on a structure element, measured.
func langString(ctx context.Context, doc *document.Document, dict ast.PdfDict) (ast.PdfString, bool) {
	obj, ok := dict["Lang"]
	if !ok {
		return "", false
	}
	resolved, err := document.ResolveObject(ctx, doc, obj)
	if err != nil {
		return "", false
	}
	str, isStr := resolved.(ast.PdfString)
	return str, isStr
}

// langPresentButEmpty reports whether dict carries a /Lang key that resolves to
// an empty (or whitespace-only) string. Such a value is an invalid Language-Tag,
// not an absent one: the key exists but its value fails the tag grammar.
func langPresentButEmpty(ctx context.Context, doc *document.Document, dict ast.PdfDict) bool {
	// A /Lang that resolves to null is absent, not empty (langString).
	langStr, ok := langString(ctx, doc, dict)
	if !ok {
		return false
	}
	return strings.TrimSpace(document.DecodePdfString(langStr)) == ""
}

// checkAnnotFormLang reports ISO 14289-1 §7.2 t24/t25: the natural language for
// text in an annotation's /Contents entry (t24) and in a form field's /TU key
// (t25) must be determinable. It is called only when the catalog carries no
// /Lang, so an object's language is determinable only through its own /Lang or
// that of the structure element enclosing it ([objLangDeterminable]).
//
// # Corpus evidence
//
//   - verapdf 7.2-t24-pass-a, 7.2-t25-pass-a: rely on the catalog /Lang.
//   - verapdf 7.2-t24-fail-a, 7.2-t25-fail-a: have neither catalog nor object
//     /Lang, and their enclosing structure element carries no /Lang either.
func checkAnnotFormLang(ctx context.Context, doc *document.Document, catalog ast.PdfDict) []Violation {
	var results []Violation
	treeRoot, _ := document.ResolveDict(ctx, doc, catalog["StructTreeRoot"])

	// Each annotation is judged in the unit veraPDF judges it in
	// ([judgedAnnotations]): an annotation object two pages list fails once.
	for _, pa := range judgedAnnotations(ctx, doc, collectPageObjects(ctx, doc, catalog)) {
		if ctx.Err() != nil {
			return results
		}
		// veraPDF's test is Contents == null || ..., and its getStringKey
		// returns null only for an absent or non-string entry, so an empty
		// /Contents still needs a determinable language.
		contentsObj, ok := pa.annot["Contents"]
		if !ok {
			continue
		}
		if _, err := document.ResolveString(ctx, doc, contentsObj); err != nil {
			continue
		}
		if !objLangDeterminable(ctx, doc, treeRoot, pa.annot) {
			results = append(results, fail(Rule_14289_1_7_2_t24, "annotation /Contents")...)
		}
	}

	acroForm, err := document.ResolveDict(ctx, doc, catalog["AcroForm"])
	if err == nil && acroForm != nil {
		if fields, err := document.ResolveArray(ctx, doc, acroForm["Fields"]); err == nil {
			seen := make(map[int]bool)
			checkFieldTULang(ctx, doc, treeRoot, fields, seen, 0, &results)
		}
	}

	return results
}

// objLangDeterminable reports whether an annotation or form field supplies a
// determinable natural language: its own /Lang, or the /Lang of the structure
// element it is nested in (via /StructParent, see [structElementLang]). The
// catalog-/Lang case is handled by the caller (this runs only when the catalog
// carries no /Lang).
func objLangDeterminable(ctx context.Context, doc *document.Document, treeRoot, obj ast.PdfDict) bool {
	if resolveNonEmptyLang(ctx, doc, obj) != "" {
		return true
	}
	return structElementLang(ctx, doc, treeRoot, obj) != ""
}

// structElementLang returns the /Lang of the structure element that obj's
// /StructParent references directly, or "" if absent. veraPDF determines an
// annotation's or form field's language from that element's own /Lang only, not
// from an inherited ancestor value.
//
// # Corpus evidence
//
//   - verapdf 7.2-t25-fail-a: a /Form element with no /Lang whose parent
//     carries /Lang still fails.
//   - verapdf 7.2-t24-pass-b, 7.2-t25-pass-b: carry /Lang directly on the
//     element and pass.
func structElementLang(ctx context.Context, doc *document.Document, treeRoot, obj ast.PdfDict) string {
	if treeRoot == nil {
		return ""
	}
	spObj, ok := obj["StructParent"]
	if !ok {
		return ""
	}
	key, err := document.ResolveInt(ctx, doc, spObj)
	if err != nil {
		return ""
	}
	ptDict, err := document.ResolveDict(ctx, doc, treeRoot["ParentTree"])
	if err != nil || ptDict == nil {
		return ""
	}
	elem, err := document.ResolveDict(ctx, doc, numberTreeLookupObj(ctx, doc, ptDict, intconv.Clamp(key), 0, make(map[int]bool)))
	if err != nil || elem == nil {
		return ""
	}
	return resolveNonEmptyLang(ctx, doc, elem)
}

// checkFieldTULang walks the form-field tree, reporting §7.2 t25 for a field
// whose /TU entry is present but whose language is undeterminable. seen and
// depth bound a shared or cyclic /Kids tree: seen holds the fields, and the
// /Kids arrays written as objects of their own, already walked
// ([document.VisitedBefore]).
func checkFieldTULang(ctx context.Context, doc *document.Document, treeRoot ast.PdfDict, fields ast.PdfArray, seen map[int]bool, depth int, results *[]Violation) {
	if ctx.Err() != nil || depth > maxFieldTreeDepth {
		return
	}
	for _, fieldObj := range fields {
		if ref, ok := fieldObj.(ast.PdfIndirectRef); ok {
			if seen[ref.ObjectNum] {
				continue
			}
			seen[ref.ObjectNum] = true
		}
		field, err := document.ResolveDict(ctx, doc, fieldObj)
		if err != nil || field == nil {
			continue
		}
		// veraPDF's test is TU == null || ..., and its getStringKey returns null
		// only for an absent or non-string entry, so an empty /TU still needs a
		// determinable language.
		if tuObj, ok := field["TU"]; ok {
			if _, err := document.ResolveString(ctx, doc, tuObj); err == nil && !objLangDeterminable(ctx, doc, treeRoot, field) {
				*results = append(*results, fail(Rule_14289_1_7_2_t25, "form field /TU")...)
			}
		}
		if document.VisitedBefore(field["Kids"], seen) {
			continue
		}
		if kids, err := document.ResolveArray(ctx, doc, field["Kids"]); err == nil && len(kids) > 0 {
			checkFieldTULang(ctx, doc, treeRoot, kids, seen, depth+1, results)
		}
	}
}

// checkStructureTreeLangCoverage verifies that all structure elements can
// determine their natural language through /Lang inheritance in the structure
// tree, even when catalog /Lang is absent. An element inherits /Lang from its
// nearest ancestor that carries a non-empty /Lang value.
//
// §7.2 t34 takes SETextItem as its object, so it is stated once per text item
// whose language stays undetermined, each content stream counted once: an
// element fails once for each such item it owns, and text no element owns
// once per item ([documentUndeterminedText]).
//
// # Corpus evidence
//
//   - pdfjs issue16176.pdf: shows a Tj outside every marked-content sequence,
//     and veraPDF reports it under §7.2 t34.
//   - pdfjs bug1755507.pdf: shows three Tj inside a /Part with no /MCID, and
//     veraPDF reports it under §7.2 t34.
//   - litho and verapdf corpora: counting per text item puts §7.2 t34 on
//     veraPDF's count in 350 of the 352 cells where either fires, up from
//     238, and moves no rule set. The two left are litho baretree_2b.pdf,
//     whose root /Count lets veraPDF read four of its five pages, and litho
//     complex_ua2.pdf, whose element with no /P veraPDF drops from the tree.
func checkStructureTreeLangCoverage(ctx context.Context, doc *document.Document, catalog ast.PdfDict, langRule, validRule Rule) []Violation {
	treeRoot, err := document.ResolveDict(ctx, doc, catalog["StructTreeRoot"])
	if err != nil || treeRoot == nil {
		// No structure tree, so no element can carry a /Lang. ISO 14289-1 §7.2
		// t34 still needs a subject: its object is SETextItem, which exists only
		// where a content stream shows text. A document that paints no text
		// presents nothing whose language could be undetermined, and veraPDF
		// reports nothing on it. The absent tree is itself a violation, but of
		// §7.1 t11, reported by the structure-tree check.
		//
		// With no tree to walk, the marked content around each text-showing
		// operator is the only source of a language, so the scan reads it per
		// item rather than taking the document-wide answer the tree walk below
		// has to settle for.
		return undeterminedTextViolations(langRule, "catalog", documentUndeterminedText(ctx, doc, catalog, false))
	}

	// Structure tree root /Lang provides fallback for all elements.
	rootLang := resolveNonEmptyLang(ctx, doc, treeRoot)
	if rootLang != "" && !langEntryValid(ctx, doc, treeRoot) {
		return failf(validRule, "lang=%s, StructTreeRoot", rootLang)
	}

	// A /Lang set inline via a BDC marked-content operator also makes the
	// language determinable (veraPDF reads these tags for §7.2 t34), even though
	// the structure-tree walk below cannot see them. The answer is per element,
	// resolved through the marked-content sequence that owns each element's
	// text: a tag on one sequence leaves the text of every other sequence
	// undetermined.
	textElems := structElemsShowingText(ctx, doc, catalog, treeRoot)

	var results []Violation
	walkStructureElementsWithLang(ctx, doc, treeRoot, hasStringKeyPresent(ctx, doc, treeRoot, "Lang"),
		func(elem ast.PdfDict, path string, objNum int, ancestorLang bool) {
			// A present-but-empty /Lang on a structure element is an invalid
			// Language-Tag for PDF/UA (UA-1 §7.2 t29 / UA-2 §8.4.4 t2), not an
			// absent one. Report it and stop, so the element is not also counted
			// toward the undeterminable-language path below.
			if langPresentButEmpty(ctx, doc, elem) {
				results = append(results, Violation{Rule: validRule, Context: fmt.Sprintf("empty /Lang, %s", path)})
				return
			}
			elemLang := resolveNonEmptyLang(ctx, doc, elem)
			if elemLang != "" && !langEntryValid(ctx, doc, elem) {
				// Validate format of this element's own /Lang. A malformed tag is
				// still a present one, so it determines the language for veraPDF
				// (Lang != null) and only the format rule fires.
				results = append(results, Violation{Rule: validRule, Context: fmt.Sprintf("lang=%s, %s", elemLang, path)})
				return
			}
			if ancestorLang || elemLang != "" {
				return
			}

			// Text carried by the /ActualText, /Alt and /E attributes draws its
			// natural language only from the structure tree (this element's /Lang or
			// an ancestor's), never from a content-stream marked-content tag, so its
			// determinability is decided here without parsing content. When no such
			// /Lang covers the element (catalog /Lang is already known absent on this
			// path), veraPDF reports the source-specific test (ISO 14289-1 §7.2
			// t21/t22/t23) regardless of whether a sibling carries /Lang.
			if _, ok := elem["ActualText"]; ok {
				results = append(results, Violation{Rule: Rule_14289_1_7_2_t21, Context: path})
			}
			if _, ok := elem["Alt"]; ok {
				results = append(results, Violation{Rule: Rule_14289_1_7_2_t22, Context: path})
			}
			if _, ok := elem["E"]; ok {
				results = append(results, Violation{Rule: Rule_14289_1_7_2_t23, Context: path})
			}

			// Determinability is per element, never per document: veraPDF resolves
			// an SETextItem's language from the /Lang of the structure element that
			// owns its marked content or of one of that element's /P ancestors, so a
			// /Lang on an unrelated sibling leaves this element undetermined. The
			// test is stated once per text item, so an element no marked-content
			// /Lang covers fails once for each text item it owns.
			if owned := textElems[objNum]; owned.shows && !owned.covered {
				for range max(owned.uncovered, 1) {
					results = append(results, Violation{Rule: langRule, Context: path})
				}
			}
		})

	// Text that no structure element owns has no element /Lang to inherit, so
	// with no catalog /Lang only a marked-content /Lang around it determines its
	// language, and the walk above never sees it. veraPDF resolves every
	// SETextItem that way, artifact text included: text outside every
	// marked-content sequence, or inside one with no /MCID, draws §7.2 t34.
	// Text in an MCID-bearing sequence belongs to its owning element, which the
	// walk above already judges, so the scan treats that sequence as covered.
	results = append(results, undeterminedTextViolations(langRule, "text outside the structure tree",
		documentUndeterminedText(ctx, doc, catalog, true))...)

	return results
}

// undeterminedTextViolations states rule once per text item found counts, and
// once when the scan found such text without counting an item: on a page
// whose content litho cannot read, or in a stream veraPDF read on an earlier
// page, litho keeps the finding it states for the document.
func undeterminedTextViolations(rule Rule, subject string, found undeterminedText) []Violation {
	if !found.shows {
		return nil
	}
	results := make([]Violation, 0, max(found.items, 1))
	for item := range max(found.items, 1) {
		results = append(results, Violation{Rule: rule, Context: fmt.Sprintf("%s, text item %d", subject, item+1)})
	}
	return results
}

// structElemsShowingText returns, keyed by object number, the structure
// elements that own text shown by a page content stream, with what
// [mcidText] says of that text.
//
// ISO 14289-1 §7.2 t34 has SETextItem as its object, so only an element that
// owns a text-showing operator can carry one. Ownership follows the forward link
// veraPDF uses: the page /StructParents key selects a ParentTree entry whose
// array is indexed by marked-content identifier (ISO 32000-1 §14.7.4.4,
// GFOp_BDC.getStructElem). An element that owns only images, line art or
// nothing at all is not a subject.
//
// An element reached only through a direct (non-indirect) /K entry has no object
// number and cannot be named here, so it is never a subject. Under-reporting is
// the safe direction: veraPDF's own link runs through the ParentTree, which can
// only name indirect elements.
//
// # Corpus evidence
//
//   - verapdf 7.2-t22-fail-a: the /Figure owning MCID 6 carries no /Lang, yet
//     veraPDF reports no t34 because that sequence draws an image XObject
//     rather than text.
func structElemsShowingText(ctx context.Context, doc *document.Document, catalog, treeRoot ast.PdfDict) map[int]mcidText {
	elems := make(map[int]mcidText)
	ptDict, err := document.ResolveDict(ctx, doc, treeRoot["ParentTree"])
	if err != nil || ptDict == nil {
		return elems
	}

	// veraPDF validates each object once, so a content stream two pages share
	// shows its text items once.
	counted := make(map[int]bool)
	forEachPageContentOps(ctx, doc, catalog, func(_ int, page *pageObject, ops []content.Operation) bool {
		// Truncation empties arr, which drops elements from textElems
		// entirely, so no finding is manufactured.
		arr, _ := pageParentTreeEntries(ctx, doc, ptDict, page.dict)
		props := &markedContentProps{doc: doc, page: page.dict, resources: page.effectiveResources(ctx, doc)}
		count := firstContentVisit(counted, page.dict["Contents"])
		for mcid, text := range mcidTextItems(ctx, ops, props) {
			if mcid >= len(arr) {
				continue
			}
			if ref, ok := arr[mcid].(ast.PdfIndirectRef); ok {
				owned := elems[ref.ObjectNum]
				owned.shows = true
				owned.covered = owned.covered || text.covered
				if count {
					owned.uncovered += text.uncovered
				}
				elems[ref.ObjectNum] = owned
			}
		}
		return ctx.Err() != nil
	})
	return elems
}

// mcidText is what the text a marked-content identifier, or a structure
// element, owns says about its language: whether it shows text at all,
// whether a marked-content /Lang covers any of it, and how many of its text
// items none covers.
type mcidText struct {
	shows, covered bool
	uncovered      int
}

// firstContentVisit reports whether the content stream obj names is met for
// the first time, recording it in counted. A stream with no object number of
// its own, written directly or in a /Contents array, is always new.
func firstContentVisit(counted map[int]bool, obj ast.PdfObject) bool {
	ref, ok := obj.(ast.PdfIndirectRef)
	if !ok || ref.ObjectNum == 0 {
		return true
	}
	if counted[ref.ObjectNum] {
		return false
	}
	counted[ref.ObjectNum] = true
	return true
}

// mcidTextItems returns the marked-content identifiers whose sequence
// contains a text-showing operator, with whether an enclosing /Lang covers any
// of their text and how many of their text items none covers. A text-showing
// operator belongs to the innermost enclosing sequence that carries an /MCID,
// matching how veraPDF resolves a text item's owner through the enclosing
// marked content (GFOpMarkedContent.getInheritedLang walks the same chain
// outwards).
//
// The /MCID and the /Lang come from the sequence's property list, written
// inline or named from the page's /Properties ([markedContentProps]), as veraPDF
// reads both. Measured against veraPDF 1.30.2 at PDF/UA-1: text under a named
// list carrying an /MCID and no /Lang, owned by an element with no /Lang in a
// catalog with none, fails §7.2 t34, and the same list carrying a /Lang passes.
func mcidTextItems(ctx context.Context, ops []content.Operation, props *markedContentProps) map[int]mcidText {
	found := make(map[int]mcidText)
	// One entry per open marked-content sequence: its /MCID (or -1) and whether
	// it carries a /Lang. Bounded by len(ops), which the caller already holds.
	type openSeq struct {
		mcid    int
		hasLang bool
	}
	var open []openSeq
	for i, op := range ops {
		if i%contentOpCancelCheckInterval == 0 && ctx.Err() != nil {
			return found
		}
		switch op.Operator {
		case "BMC", "BDC":
			open = append(open, openSeq{mcid: props.mcid(ctx, op), hasLang: markedContentLangPresent(ctx, props, op)})
		case "EMC":
			if len(open) > 0 {
				open = open[:len(open)-1]
			}
		case "Tj", "TJ", "'", "\"":
			// veraPDF resolves a text item's language by walking the enclosing
			// sequences outwards (GFOp_BDC.getInheritedLang), so a /Lang on any
			// of them covers this text, not only one on the sequence that owns
			// the /MCID.
			covered := false
			for _, o := range slices.Backward(open) {
				if o.hasLang {
					covered = true
					break
				}
			}
			for _, o := range slices.Backward(open) {
				if o.mcid >= 0 {
					text := found[o.mcid]
					text.shows = true
					text.covered = text.covered || covered
					if !covered {
						text.uncovered++
					}
					found[o.mcid] = text
					break
				}
			}
		}
	}
	return found
}

// undeterminedText is what a scan for text no /Lang covers found: whether any
// page shows such text, and how many text items veraPDF reaches it in.
type undeterminedText struct {
	shows bool
	items int
}

// add merges what o found into u.
func (u *undeterminedText) add(o undeterminedText) {
	u.shows = u.shows || o.shows
	u.items += o.items
}

// documentUndeterminedText reports whether any page paints text that no
// enclosing marked-content /Lang covers, following a Do into the Form XObjects
// the page invokes, and counts the text items that show it.
//
// ISO 14289-1 §7.2 t34 takes SETextItem as its object and passes it on
// Lang != null, so the rule has a subject only where text is shown and nothing
// around it names a language. veraPDF resolves that language by walking outwards
// from the text-showing operator through the marked content enclosing it
// (GFOpMarkedContent.getInheritedLang), which is the walk this scan mirrors.
//
// A page whose /Contents litho cannot resolve or parse counts as painting such
// text. litho cannot prove that page shows none, and exempting it would drop a
// violation veraPDF reports on the very files whose streams are damaged. A
// content stream that does not decode shows none: veraPDF reads no operator
// from it ([decodeContentStream]).
//
// mcidCovers treats a marked-content sequence carrying an /MCID as covered, for
// callers that judge MCID-owned text through the structure tree instead.
//
// The test is stated once per text item, and veraPDF validates each object
// once, so a page content stream or a form met before adds no item: a content
// stream two pages share, or a form two streams draw, shows its text once.
func documentUndeterminedText(ctx context.Context, doc *document.Document, catalog ast.PdfDict, mcidCovers bool) undeterminedText {
	var parentTree ast.PdfDict
	if mcidCovers {
		// Best-effort: a missing or unresolvable tree or ParentTree leaves it nil,
		// and then no MCID owns its text (markedContentHasMCID).
		treeRoot, _ := document.ResolveDict(ctx, doc, catalog["StructTreeRoot"])
		if treeRoot != nil {
			parentTree, _ = document.ResolveDict(ctx, doc, treeRoot["ParentTree"])
		}
	}
	var found undeterminedText
	counted := make(map[int]bool)
	for _, po := range collectPageObjects(ctx, doc, catalog) {
		page := po.dict
		if ctx.Err() != nil {
			return found
		}
		data, err := resolvePageContentBytes(ctx, doc, page)
		if err != nil {
			doc.Logger.Debug("compliance.accessibility: cannot read page content", "error", err)
			found.shows = true
			continue
		}
		if len(data) == 0 {
			continue
		}
		ops, err := content.ParseStreamData(ctx, data)
		if err != nil {
			doc.Logger.Debug("compliance.accessibility: cannot parse page content", "error", err)
			found.shows = true
			continue
		}
		// The visited set is per page: a Form XObject with no /Resources of its
		// own resolves its nested names against the invoking page's, so the same
		// XObject can reach different content from two pages. counted is the
		// document's, and only decides what counts as an item.
		res := po.effectiveResources(ctx, doc)
		props := &markedContentProps{doc: doc, page: page, resources: res, parentTree: parentTree}
		scan := textLangScan{doc: doc, mcidCovers: mcidCovers, seen: make(map[int]bool), counted: counted}
		found.add(scan.ops(ctx, ops, props, res, false, 0, firstContentVisit(counted, page["Contents"])))
	}
	return found
}

// textLangScan carries one page's [documentUndeterminedText] scan: whether an
// /MCID covers its sequence, the forms the page already scanned, and the
// document's content streams already counted.
type textLangScan struct {
	doc        *document.Document
	mcidCovers bool
	seen       map[int]bool
	counted    map[int]bool
}

// ops reports whether ops paint text no /Lang covers, directly or through a
// Form XObject they invoke, counting the text items when count is true.
// covered carries the enclosing scope's answer into a nested stream, seen
// skips an XObject already scanned, and depth caps the invocation chain at the
// form budget ([formTooDeep]), so a cyclic or deeply nested chain cannot loop.
func (s *textLangScan) ops(ctx context.Context, ops []content.Operation, props *markedContentProps, res ast.PdfDict, covered bool, depth int, count bool) undeterminedText {
	var found undeterminedText
	if formTooDeep(s.doc, depth) {
		return found
	}
	// One entry per open marked-content sequence, true once the sequence or one
	// enclosing it carries a /Lang. The bottom entry is the caller's scope.
	stack := []bool{covered}
	for i, op := range ops {
		if i%contentOpCancelCheckInterval == 0 && ctx.Err() != nil {
			return found
		}
		cur := stack[len(stack)-1]
		switch op.Operator {
		case "BMC", "BDC":
			stack = append(stack, cur || markedContentLangPresent(ctx, props, op) ||
				(s.mcidCovers && markedContentHasMCID(ctx, props, op)))
		case "EMC":
			if len(stack) > 1 {
				stack = stack[:len(stack)-1]
			}
		case "Tj", "TJ", "'", "\"":
			if !cur {
				found.shows = true
				if count {
					found.items++
				}
			}
		case "Do":
			// The XObject paints inside the sequence the Do sits in (ISO 32000-1
			// §14.6), so that sequence's /Lang covers its text too.
			found.add(s.form(ctx, op, res, cur, props, depth, count))
		}
	}
	return found
}

// markedContentHasMCID reports whether a BDC operator's property list carries an
// integer /MCID ([mcidValue]) that ties its content to a structure element: the
// ParentTree entry the page's (or Form XObject's) /StructParents selects maps
// the identifier to an element (ISO 32000-1, 14.7.4.4). veraPDF finds a text
// item's owner that way alone, so an MCID the ParentTree does not map, or any
// MCID of a tree with no ParentTree, owns nothing, and its text draws no /Lang
// from the element that lists it in /K. Measured against veraPDF.
func markedContentHasMCID(ctx context.Context, props *markedContentProps, op content.Operation) bool {
	pd := props.dict(ctx, op)
	if pd == nil {
		return false
	}
	mcid, ok := mcidValue(ctx, props.doc, pd["MCID"])
	if !ok || mcid < 0 {
		return false
	}
	if !props.ownersResolved {
		props.owners, props.ownersComplete = pageParentTreeEntries(ctx, props.doc, props.parentTree, props.page)
		props.ownersResolved = true
	}
	// A read the depth bound stopped cannot show this MCID has no owner. Count
	// the content as owned: the §7.2 t34 finding the caller draws from a false
	// answer here would be manufactured by the bound rather than by the file.
	if !props.ownersComplete {
		return true
	}
	if mcid >= len(props.owners) {
		return false
	}
	_, isRef := props.owners[mcid].(ast.PdfIndirectRef)
	return isRef
}

// markedContentLangPresent reports whether the property list of a marked-content
// operator carries a /Lang key. Presence is what counts, not the value: veraPDF
// takes the language as determined from the first enclosing sequence holding the
// key even when the tag is empty or malformed, and judges that value under UA-1
// §7.2 t29 instead (see [checkMarkedContentLang]).
func markedContentLangPresent(ctx context.Context, props *markedContentProps, op content.Operation) bool {
	pd := props.dict(ctx, op)
	if pd == nil {
		return false
	}
	_, ok := pd["Lang"]
	return ok
}

// form reports whether the Form XObject a Do operator invokes paints text no
// /Lang covers, counting its text items when count is true and the form is
// met for the first time in the document. A Do naming an absent or non-Form
// XObject paints no text: per ISO 32000-1 §8.10.1 an unresolvable name makes
// the operator a no-op. outer reads the invoking stream's property lists; the
// form names its own through its resources and then the page's.
func (s *textLangScan) form(ctx context.Context, op content.Operation, res ast.PdfDict, covered bool, outer *markedContentProps, depth int, count bool) undeterminedText {
	var none undeterminedText
	if res == nil || len(op.Operands) < 1 {
		return none
	}
	name, ok := op.Operands[0].(ast.PdfName)
	if !ok {
		return none
	}
	xobjects, err := document.ResolveDict(ctx, s.doc, res["XObject"])
	if err != nil || xobjects == nil {
		return none
	}
	if ref, isRef := xobjects[name].(ast.PdfIndirectRef); isRef {
		if s.seen[ref.ObjectNum] {
			return none
		}
		s.seen[ref.ObjectNum] = true
	}
	stream, err := document.ResolveStream(ctx, s.doc, xobjects[name])
	if err != nil {
		s.doc.Logger.Debug("compliance.accessibility: cannot resolve XObject stream", "error", err)
		return none
	}
	if stream.Dict == nil {
		return none
	}
	// An image XObject paints no text, and an unreadable /Subtype names no
	// content this scan can follow, so both leave the operator out of the answer.
	if subtype, _ := document.ResolveName(ctx, s.doc, stream.Dict["Subtype"]); subtype != "Form" {
		return none
	}
	// A stream veraPDF reads no operator from shows no text
	// ([decodeContentStream]).
	data, reads := decodeContentStream(ctx, s.doc, stream)
	if !reads {
		return none
	}
	ops, err := content.ParseStreamData(ctx, data)
	if err != nil {
		s.doc.Logger.Debug("compliance.accessibility: cannot parse Form XObject content stream", "error", err)
		return undeterminedText{shows: true}
	}
	count = count && firstContentVisit(s.counted, xobjects[name])
	// A Form XObject without its own /Resources inherits the invoking stream's
	// (ISO 32000-1 §8.10.2), so nested names still resolve.
	subRes, err := document.ResolveDict(ctx, s.doc, stream.Dict["Resources"])
	if err != nil || subRes == nil {
		subRes = res
	}
	props := &markedContentProps{doc: s.doc, page: stream.Dict, pageResources: outer.pageRes(ctx), parentTree: outer.parentTree}
	return s.ops(ctx, ops, props, subRes, covered, depth+1, count)
}

// walkStructureElementsWithLang is like walkStructureElements but tracks /Lang
// inheritance through the tree. The callback receives whether an ancestor
// carries a /Lang entry, the element's own entry excluded. Presence is what
// counts, not the value: veraPDF walks the /P chain to the first element with a
// /Lang key and treats the language as determined from there, even when the tag
// is empty or malformed (GFPDStructElem.getparentLang, GFOp_BDC
// .getStructParentLang).
func walkStructureElementsWithLang(ctx context.Context, doc *document.Document, root ast.PdfDict, rootLang bool, fn structLangVisitor) {
	kidsObj, ok := root["K"]
	if !ok {
		return
	}
	walkStructKidsWithLang(ctx, doc, kidsObj, "root", make(map[int]bool), 0, rootLang, fn)
}

// structLangVisitor receives each structure element of a /Lang-tracking walk.
// objNum is the element's object number, or 0 when a direct /K entry embeds it
// inline and no ParentTree entry can name it.
type structLangVisitor func(elem ast.PdfDict, path string, objNum int, ancestorLang bool)

// walkStructKidsWithLang is the /Lang-tracking twin of [walkStructKids]; seen
// gives it the same one-visit guard, per element and per /K array written as an
// object of its own, against a fan-out denial of service.
func walkStructKidsWithLang(ctx context.Context, doc *document.Document, obj ast.PdfObject, path string, seen map[int]bool, depth int, ancestorLang bool, fn structLangVisitor) {
	if ctx.Err() != nil || depth > maxStructTreeWalkDepth {
		return
	}

	arr, err := document.ResolveArray(ctx, doc, obj)
	if err != nil {
		objNum := 0
		if ref, ok := obj.(ast.PdfIndirectRef); ok {
			if seen[ref.ObjectNum] {
				return
			}
			seen[ref.ObjectNum] = true
			objNum = ref.ObjectNum
		}
		dict, err := document.ResolveDict(ctx, doc, obj)
		if err != nil || dict == nil {
			return
		}
		visitStructElemWithLang(ctx, doc, dict, path, seen, depth, objNum, ancestorLang, fn)
		return
	}
	if document.VisitedBefore(obj, seen) {
		return
	}

	for i, kid := range arr {
		if ctx.Err() != nil {
			return
		}
		objNum := 0
		if ref, ok := kid.(ast.PdfIndirectRef); ok {
			if seen[ref.ObjectNum] {
				continue
			}
			seen[ref.ObjectNum] = true
			objNum = ref.ObjectNum
		}
		kidDict, err := document.ResolveDict(ctx, doc, kid)
		if err != nil || kidDict == nil {
			continue
		}
		childPath := fmt.Sprintf("%s[%d]", path, i)
		visitStructElemWithLang(ctx, doc, kidDict, childPath, seen, depth, objNum, ancestorLang, fn)
	}
}

func visitStructElemWithLang(ctx context.Context, doc *document.Document, elem ast.PdfDict, path string, seen map[int]bool, depth, objNum int, ancestorLang bool, fn structLangVisitor) {
	// A structure element with no /S still carries its /Lang to its kids, and
	// its kids still show text veraPDF judges (isStructElemDict).
	if !isStructElemDict(ctx, doc, elem) {
		return
	}
	typeName, _ := document.ResolveName(ctx, doc, elem["S"])
	elemPath := fmt.Sprintf("%s/%s", path, string(typeName))

	fn(elem, elemPath, objNum, ancestorLang)

	childLang := ancestorLang || hasStringKeyPresent(ctx, doc, elem, "Lang")
	if kidsObj, ok := elem["K"]; ok {
		walkStructKidsWithLang(ctx, doc, kidsObj, elemPath, seen, depth+1, childLang, fn)
	}
}

// checkOutlineLang verifies that outline entries (bookmarks) have a determinable
// natural language. Per ISO 14289-1:2014 §7.2 t2, an outline item's /Title text
// needs a determinable language, and the document catalog /Lang is its only
// source: ISO 32000-1:2008 Table 153 (entries in an outline item dictionary)
// defines no /Lang entry, and ISO 32000-1:2008 §14.9.2 attaches language to the
// catalog, to structure elements, and to marked content, none of which covers an
// outline title. So the catalog /Lang decides the whole outline tree.
func checkOutlineLang(ctx context.Context, doc *document.Document, catalog ast.PdfDict, profile string) []Violation {
	if profile != "PDF/UA-1" {
		return nil
	}

	outlinesObj, ok := catalog["Outlines"]
	if !ok {
		return nil
	}
	outlines, err := document.ResolveDict(ctx, doc, outlinesObj)
	if err != nil || outlines == nil {
		return nil
	}

	// If the catalog declares /Lang at all, outline entries inherit it and
	// their language is determinable. A present-but-empty /Lang is an invalid
	// Language-Tag (reported once as §7.2 t29 in checkLangRequired), not an
	// undeterminable-language defect, so it must not also fire t2 per outline.
	// A catalog /Lang that resolves to null declares nothing (ISO 32000-1, 7.3.7
	// and 7.3.10): veraPDF reports each outline item then, measured.
	if stringKeyPresent(ctx, doc, catalog, "Lang") {
		return nil
	}

	// The catalog declares no /Lang, so no outline item's language is
	// determinable: report one violation per item, as veraPDF does per PDOutline.
	var results []Violation
	walkOutlineItemsForLang(ctx, doc, outlines["First"], &results, 0, make(map[int]bool))
	return results
}

// walkOutlineItemsForLang reports every outline item as undeterminable-language,
// walking siblings iteratively via /Next and recursing into children via /First.
// The caller established that the catalog declares no /Lang.
// visited tracks resolved item object numbers across the whole walk: a crafted
// /Next or /First cycle would otherwise recurse forever (a 700-byte file
// exhausts the goroutine stack, which is not recoverable in Go), and a long flat
// /Next chain must not recurse one frame per sibling.
//
// # Corpus evidence
//
//   - pdfjs issue10880.pdf: points /Outlines /First at a page object; veraPDF
//     reports it and litho, which stopped at the missing /Title, did not.
func walkOutlineItemsForLang(ctx context.Context, doc *document.Document, itemObj ast.PdfObject, results *[]Violation, depth int, visited map[int]bool) {
	if depth > maxStructTreeWalkDepth {
		return
	}
	for itemObj != nil {
		if ctx.Err() != nil {
			return
		}
		if ref, ok := itemObj.(ast.PdfIndirectRef); ok {
			if visited[ref.ObjectNum] {
				return
			}
			visited[ref.ObjectNum] = true
		}

		// Every dictionary-based object reached through /First and /Next is an
		// item, whatever keys it carries. ISO 32000-1, Table 153 requires /Title,
		// but veraPDF models an item without one (OutlinesHelper walks
		// PDOutlineDictionary.getOutlineItem, which asks only isDictionaryBased),
		// and a non-dictionary value ends the chain, so a page object in that
		// place is an item too. Measured against veraPDF on an untitled item, on
		// a page in that place, and on an untitled item followed by a titled
		// one.
		resolved, err := document.ResolveObject(ctx, doc, itemObj)
		if err != nil {
			return
		}
		var item ast.PdfDict
		switch v := resolved.(type) {
		case ast.PdfDict:
			item = v
		case ast.PdfStream:
			item = v.Dict
		}
		if item == nil {
			return
		}

		// A /Lang on the item itself grants no exemption: ISO 32000-1:2008
		// Table 153 defines no /Lang entry on an outline item dictionary, so a
		// consumer has no defined way to read one. ISO 14289-1:2014 §7.2 t2 is
		// therefore unsatisfiable here once the catalog omits /Lang.
		*results = append(*results, fail(Rule_14289_1_7_2_t02, "outline item")...)

		// Recurse into children; siblings continue the loop.
		walkOutlineItemsForLang(ctx, doc, item["First"], results, depth+1, visited)
		itemObj = item["Next"]
	}
}

// validateStructureLangs walks the structure tree and validates any /Lang entries.
func validateStructureLangs(ctx context.Context, doc *document.Document, catalog ast.PdfDict, rule Rule) []Violation {
	treeRoot, err := document.ResolveDict(ctx, doc, catalog["StructTreeRoot"])
	if err != nil || treeRoot == nil {
		return nil
	}

	var results []Violation
	walkStructureElements(ctx, doc, treeRoot, func(elem ast.PdfDict, path string) {
		// An absent /Lang, or one that resolves to null or to no string, carries
		// no tag to validate (langString).
		langStr, ok := langString(ctx, doc, elem)
		if !ok {
			return
		}
		trimmed := strings.TrimSpace(document.DecodePdfString(langStr))
		if trimmed == "" {
			// A present-but-empty /Lang is an invalid Language-Tag for PDF/UA
			// (this walk runs only under PDF/UA via checkAccessibilityGroup).
			// UA-1 §7.2 t29 / UA-2 §8.4.4 t2.
			results = append(results, Violation{Rule: rule, Context: fmt.Sprintf("empty /Lang, %s", path)})
			return
		}
		if !IsValidUALangTag(langStr) {
			results = append(results, Violation{Rule: rule, Context: fmt.Sprintf("lang=%s, %s", trimmed, path)})
		}
	})

	return results
}

// structParentLangViolations reports rule once for each /Lang that invalid
// condemns on a structure element an annotation or a form field names by its
// /StructParent: the element the /ParentTree maps that key to (ISO 32000-1,
// 14.7.4.4), whose /Lang [structParentLangValues] collects as veraPDF reads it
// (GFPDAnnot.getLang, GFPDFormField.getLang). Every rule scoped to veraPDF's
// CosLang judges these tags: ISO 14289-1, 7.2 t29, ISO 14289-2, 8.4.4 t2, ISO
// 19005-1, 6.8.4 t1 and ISO 19005-2 and -3, 6.7.4 t1.
//
// veraPDF builds a CosLang from that /Lang whether or not the structure tree
// reaches the element, whatever the element's /Type and /S, and whether or not
// the catalog carries a /Lang, and judges it apart from the CosLang the tree
// walk builds for the same element. So an element the tree also reaches is
// judged once more for each annotation or field that names it, and a widget
// that is also a field of the /AcroForm twice. Measured on veraPDF 1.30.2 at
// PDF/UA-1 and PDF/UA-2, with and without a catalog /Lang, and at PDF/A-1a
// and PDF/A-2a.
func structParentLangViolations(ctx context.Context, vctx *validationCtx, rule Rule, invalid func(ast.PdfString) bool) []Violation {
	if rule.Specification == "" {
		return nil
	}
	root, err := document.ResolveDict(ctx, vctx.doc, vctx.catalog["StructTreeRoot"])
	if err != nil || root == nil {
		return nil
	}
	var results []Violation
	for _, v := range structParentLangValues(ctx, vctx, root) {
		s, ok := v.value.(ast.PdfString)
		if !ok || !invalid(s) {
			continue
		}
		results = append(results, failf(rule, "lang=%s, %s", strings.TrimSpace(document.DecodePdfString(s)), v.where)...)
	}
	return results
}

// uaLangTagInvalid reports whether s fails the PDF/UA Language-Tag test
// ([IsValidUALangTag]), in the shape [structParentLangViolations] takes.
func uaLangTagInvalid(s ast.PdfString) bool {
	return !IsValidUALangTag(s)
}

// IsValidLangTag reports whether tag is a well-formed language identifier for
// PDF/A-2/3/4 and PDF/UA (ISO 19005-2/3 §6.7.4 t1, ISO 14289-1 §7.2 t29, ISO
// 14289-2 §8.4.4 t2): a 1-8 letter primary subtag followed by any number of 1-8
// alphanumeric subtags. An empty or whitespace-only tag is "not present" and
// passes. The PDF/A tests read the value as written rather than trimmed, so
// they go through [pdfaLangTagInvalid], which also carries PDF/A-1's stricter
// §6.8.4 t1 grammar of letters-only subtags.
//
// The grammar is RFC 3066 as referenced by ISO 32000-1:2008, 14.9.2, NOT the
// tighter RFC 5646: subtags may be 1-8 alphanumerics (e.g. "en-12" is valid),
// and structural well-formedness is checked, not the IANA subtag registry.
func IsValidLangTag(tag string) bool {
	trimmed := strings.TrimSpace(tag)
	return trimmed == "" || langTagAlphaNum.MatchString(trimmed)
}

// IsValidUALangTag reports whether a /Lang text string passes the PDF/UA
// Language-Tag test (ISO 14289-1, 7.2 t29; ISO 14289-2, 8.4.4 t2) as veraPDF
// runs it: the grammar of [IsValidLangTag] against the value as written, with
// nothing trimmed and no byte dropped. "EN-US\x00" and "EN-US " fail it and
// veraPDF reports both, while [IsValidLangTag], which trims and decodes for
// display, lets them through. An empty value fails too, so a caller that treats
// it apart checks it first.
//
// # Corpus evidence
//
//   - pdfjs issue12706.pdf: writes the /Lang "EN-US\x00", which veraPDF
//     reports.
func IsValidUALangTag(s ast.PdfString) bool {
	return !document.ContainsUndefinedPDFDocBytes(s) && langTagAlphaNum.MatchString(document.DecodePdfString(s))
}

// pdfaLangTagInvalid reports whether a /Lang value breaks the PDF/A
// language-tag grammar, judged on the bytes the file wrote rather than on the
// display form.
//
// ISO 19005-1, 6.8.4 t1 and ISO 19005-2/3, 6.7.4 t1 read the value as written:
// veraPDF admits an empty value or one matching
// /^[a-zA-Z]{1,8}(-[a-zA-Z]{1,8})*$/, with nothing trimmed and no byte
// dropped, the same way [IsValidUALangTag] reads the PDF/UA restatement.
// [document.DecodePdfString] drops an undefined PDFDocEncoding byte by design,
// so "EN-US\x00" reached the grammar as a legal "EN-US".
//
// A BOM-prefixed value is exempt from the byte test, as
// [document.ContainsUndefinedPDFDocBytes] states, because its bytes are UTF-16
// code units and not PDFDocEncoding: veraPDF passes a BOM'd "en-GB". Such a
// value is still held to the grammar after decoding, which is what reports a
// BOM'd "EN-US\x00".
//
// An empty or all-whitespace value states no tag, which every profile permits.
//
// # Corpus evidence
//
//   - govdocs thread_100_100172, thread_100_100195, thread_200_200961,
//     thread_300_300346: write "EN-US\x00" exactly, and veraPDF reports every
//     one.
//   - verapdf 6-8-4-t01-pass-f: veraPDF passes the BOM'd "en-GB" of its own
//     fixture.
//   - govdocs thread_000_000153, thread_200_200295: the grammar after decoding
//     already reports their BOM'd "EN-US\x00".
func pdfaLangTagInvalid(s ast.PdfString, part int) bool {
	decoded := document.DecodePdfString(s)
	if strings.TrimSpace(decoded) == "" {
		return false
	}
	if document.ContainsUndefinedPDFDocBytes(s) {
		return true
	}
	if part == 1 {
		return !langTagAlphaOnly.MatchString(decoded)
	}
	return !langTagAlphaNum.MatchString(decoded)
}

func isDigit(b byte) bool {
	return b >= '0' && b <= '9'
}
