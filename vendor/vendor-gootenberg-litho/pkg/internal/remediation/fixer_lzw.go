package remediation

import (
	"bytes"
	"compress/zlib"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/compliance"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/core/ast"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/core/document"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/core/writer"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/filter"
)

// matchLZW claims the LZWDecode ban in every spelling the parts give it.
//
// One requirement, four clause numbers: ISO 19005-1 spells it 6.1.10, ISO
// 19005-2 and 19005-3 spell the stream-filter half 6.1.7.2, and ISO 19005-4
// spells it 6.1.6.2. Only 6.1.10 was claimed, so a PDF/A-2, -3 or -4 target
// kept an LZWDecode stream that [fixLZW] already knew how to re-encode.
//
// Exact equality, never clausePrefix: "6.1.7" would swallow 6.1.7.1, the
// unrelated stream-length and stream-keyword-EOL rule that the full rewrite
// handles.
//
// 6.1.7.2 and 6.1.6.2 forbid more than LZWDecode: a filter absent from ISO
// 32000 Table 6, and a Crypt filter whose decode parameters name anything but
// Identity. [fixLZW] now also repairs the first of those in its narrowest form,
// a Table 6 name misspelled by CASE ([fixFilterNameCase]); a Crypt filter with
// non-Identity parameters is still unrepaired and stays in the residual rather
// than being silenced.
//
// The inline-image spellings stay outside this matcher's reach on purpose:
// they name the Inline Image /F key, and a BI...ID...EI sequence is rewritten
// inside its content stream, which [matchInlineImageFilter] and
// [fixInlineImageFilters] do. Every part has one, and they
// collide with the stream-filter spellings rather than sitting clear of them:
// ISO 19005-1 splits 6.1.10 by TEST NUMBER (t01 the stream filter, t02 the
// inline image, carrying the SAME description word for word), parts 2 and 3
// give 6.1.10 entirely to the inline image while their stream filter is
// 6.1.7.2, and part 4 calls it 6.1.9.
//
// So matching the clause alone claimed three rules this fixer does not
// repair, and matching Specification and Clause together would
// still claim ISO 19005-1 t02. A clause number is not a rule id: the identity
// is Specification, Clause and TestNumber together, which is why this is an
// explicit allow-list rather than a set of literals. Comparing descriptions
// would not separate part 1's two either.
func matchLZW(v compliance.Violation) bool {
	spec, clause, test := v.Rule.Specification, v.Rule.Clause, v.Rule.TestNumber
	switch {
	case spec == "ISO_19005_1" && clause == "6.1.10" && test == 1:
		return true
	case spec == "ISO_19005_2" && clause == "6.1.7.2" && test == 1:
		return true
	case spec == "ISO_19005_3" && clause == "6.1.7.2" && test == 1:
		return true
	case spec == "ISO_19005_4" && clause == "6.1.6.2" && test == 1:
		return true
	}
	return false
}

// fixLZW re-encodes every LZWDecode stream as FlateDecode, and normalises a
// stream /Filter name that differs from a Table 6 spelling only by case.
//
// Both repairs answer the same clause. The LZW half rewrites the bytes; the
// case half rewrites only the name, and only when the bytes prove it right.
//
// Each stream is read through the allocator. This fixer visits every object in
// the file and runs late in the content tier, so an earlier fixer has often
// rewritten the stream already: images keeps an LZW body under a repaired
// dictionary, and the content fixers write their rewrite back unfiltered.
// Re-encoding the document's copy discarded either edit.
//
// # Corpus evidence
//
//   - litho complex_1b.pdf, complex_2a.pdf, complex_2b.pdf, complex_2u.pdf,
//     complex_3b.pdf, a4syntax_4.pdf: the /DefaultRGB output-intent adds to
//     the /Resources of an LZW Form XObject was discarded at PDF/A-1b, 2b
//     and 4.
//   - govdocs thread_100_100603.pdf, thread_100_100635.pdf,
//     thread_100_100636.pdf: under aggressive remediation, text-control's
//     rewrite of four LZW content streams per file was reverted.
func fixLZW(ctx context.Context, alloc *writer.ObjAllocator, doc *document.Document, _ Options, _ []compliance.Violation, _ string) ([]string, error) {
	var count int
	renamed := make(map[int]string)

	for objNum, entry := range sweptObjects(doc) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if entry.Free {
			continue
		}

		stream, ok := liveStream(ctx, alloc, doc, ast.PdfIndirectRef{ObjectNum: objNum, GenNum: entry.Generation})
		if !ok {
			continue
		}

		filterObj, ok := stream.Dict["Filter"]
		if !ok {
			continue
		}

		isLZW := false
		switch f := filterObj.(type) {
		case ast.PdfName:
			isLZW = f == "LZWDecode" || f == "LZW"
		case ast.PdfArray:
			if len(f) == 1 {
				if name, ok := f[0].(ast.PdfName); ok {
					isLZW = name == "LZWDecode" || name == "LZW"
				}
			}
		}

		if !isLZW {
			if desc := fixFilterNameCase(ctx, alloc, doc, objNum, stream, filterObj); desc != "" {
				renamed[objNum] = desc
			}
			continue
		}

		decoded, err := doc.DecodeStream(ctx, stream)
		if err != nil {
			continue
		}

		var compressed bytes.Buffer
		w := zlib.NewWriter(&compressed)
		if _, err := w.Write(decoded); err != nil {
			continue
		}
		if err := w.Close(); err != nil {
			continue
		}

		newDict := make(ast.PdfDict, len(stream.Dict))
		maps.Copy(newDict, stream.Dict)
		newDict["Filter"] = ast.PdfName("FlateDecode")
		delete(newDict, "DecodeParms")
		newDict["Length"] = ast.PdfInt(compressed.Len())

		alloc.AllocAt(objNum, ast.NewStream(newDict, compressed.Bytes()))
		count++
	}

	var fixes []string
	if count > 0 {
		fixes = append(fixes, fmt.Sprintf("re-encoded %d LZW streams as FlateDecode", count))
	}
	// Sorted: renamed is a map, and identical input must produce identical
	// output.
	for _, objNum := range slices.Sorted(maps.Keys(renamed)) {
		fixes = append(fixes, renamed[objNum])
	}
	return fixes, nil
}

// canonicalStreamFilters lists the stream filter names ISO 32000-2, Table 6
// defines, which ISO 19005-2/3 §6.1.7.2 and ISO 19005-4 §6.1.6.2 restrict a
// conforming file to. It mirrors compliance's standardFilters, which is the
// authority for the verdict; this copy supplies only the canonical SPELLING to
// repair towards, so the two must stay in sync.
//
//nolint:gochecknoglobals // static spec table, mirrors compliance.standardFilters
var canonicalStreamFilters = []ast.PdfName{
	"ASCIIHexDecode",
	"ASCII85Decode",
	"LZWDecode",
	"FlateDecode",
	"RunLengthDecode",
	"CCITTFaxDecode",
	"JBIG2Decode",
	"DCTDecode",
	"JPXDecode",
	"Crypt",
}

// canonicalFilterSpelling returns the Table 6 name that differs from name only
// by case. A name already spelled canonically yields false: there is nothing to
// repair, which is what keeps this away from the LZWDecode streams the caller
// re-encodes instead.
//
// PDF names are case-sensitive (ISO 32000-1, 7.3.5), so /Flatedecode is not
// /FlateDecode. It is "a filter not listed in Table 6", exactly what the clause
// forbids, and compliance's own comment names this case as the example.
func canonicalFilterSpelling(name ast.PdfName) (ast.PdfName, bool) {
	for _, want := range canonicalStreamFilters {
		if name == want {
			return "", false
		}
		if strings.EqualFold(string(name), string(want)) {
			return want, true
		}
	}
	return "", false
}

// fixFilterNameCase rewrites a stream /Filter whose name differs from a Table 6
// spelling only by case, but ONLY when the stream actually decodes under the
// canonical name. The decode is the proof; the name alone is not.
//
// The check must be [filter.DecodeStreamChecked], never a nil error from
// DecodeStream. Decoding is best-effort: an unsupported filter is SKIPPED and
// its bytes pass through unchanged, so DecodeStream reports success having
// decoded nothing. It also reports data damaged under the canonical name, an
// ASCII character the filter rejects or deflate data cut short, which decodes
// only up to the damage, so such a stream keeps its name as well.
//
// Only a single-name /Filter is repaired. An array would need each element
// verified in chain order, and no real file exercises that code.
//
// # Corpus evidence
//
//   - verapdf 6-1-6-2-t01-fail-b: on object 11, DecodeStream returned err=nil
//     for /Flatedecode with the raw 37 bytes untouched, byte for byte.
//   - All corpora: no file carries a case-misspelled name inside a /Filter
//     array, so the gate could not falsify an array repair.
//   - All corpora: the one case-misspelled FlateDecode stream, object 11 of
//     verapdf PDF_A-4__veraPDF_test_suite_6-1-6-2-t01-fail-b.pdf, inflates
//     whole under the canonical name, so no rename depends on damaged data.
func fixFilterNameCase(ctx context.Context, alloc *writer.ObjAllocator, doc *document.Document, objNum int, stream ast.PdfStream, filterObj ast.PdfObject) string {
	name, ok := filterObj.(ast.PdfName)
	if !ok {
		return ""
	}
	canonical, ok := canonicalFilterSpelling(name)
	if !ok {
		return ""
	}

	newDict := make(ast.PdfDict, len(stream.Dict))
	maps.Copy(newDict, stream.Dict)
	newDict["Filter"] = canonical

	// The raw bytes carry across unchanged, so /Length stays correct.
	candidate := ast.NewLazyStream(newDict, stream.Bytes)
	// The built-in decoders under the document's budgets: the proof is that
	// litho decodes the canonical name, not that a plugin claims it.
	if _, incomplete, err := filter.NewDecoder(nil, doc.Limits()).DecodeStreamChecked(ctx, candidate); err != nil || incomplete {
		return ""
	}

	alloc.AllocAt(objNum, candidate)
	return fmt.Sprintf("renamed non-standard filter /%s to /%s on object %d", name, canonical, objNum)
}
