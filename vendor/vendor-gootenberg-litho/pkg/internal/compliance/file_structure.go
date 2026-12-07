package compliance

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/core/ast"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/core/document"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/core/xref"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/intconv"
)

const (
	headerReadSize = 64
	minBinaryBytes = 4
	eofMarker      = "%%EOF"
	tailReadSize   = 4096
	minPageBound   = 3.0
	maxPageBound   = 14400.0
)

// checkFileStructureGroup validates PDF file structure rules (§6.1).
func checkFileStructureGroup(ctx context.Context, vctx *validationCtx) []Violation {
	doc, catalog, profile := vctx.doc, vctx.catalog, vctx.profile
	part := vctx.part

	doc.Logger.Debug("compliance.file_structure: starting checks", "profile", profile)

	var results []Violation
	twice := cosReachedTwice(ctx, doc, catalog)
	typed := typedValues(ctx, vctx)

	results = append(results, checkFileHeader(ctx, doc, profile)...)
	results = append(results, checkTrailerID(ctx, doc, profile)...)
	results = append(results, checkEncryptionForbidden(doc, profile)...)
	results = append(results, checkPostEOFData(ctx, doc, profile)...)
	results = append(results, checkStreamExternalKeys(ctx, doc, profile, twice)...)
	results = append(results, checkStreamLZW(ctx, doc, profile, twice)...)
	results = append(results, checkEmbeddedFiles(ctx, doc, catalog, profile)...)
	results = append(results, checkFormatViolations(vctx, profile, twice, typed)...)
	results = append(results, trailerFormatViolations(doc, profile)...)
	results = append(results, checkObjHeaderByteFormat(doc, profile)...)
	results = append(results, checkStreamLengths(ctx, doc, profile, twice)...)
	results = append(results, checkContentStreamFormat(ctx, vctx)...)
	results = append(results, checkPropertyListHexStrings(ctx, vctx)...)
	results = append(results, checkNonStandardFilters(ctx, doc, profile, twice)...)
	results = append(results, checkPageBoundaries(ctx, doc, catalog, profile)...)
	results = append(results, checkNumericLimits(ctx, doc, profile, twice, typed)...)
	results = append(results, checkContentStreamLimits(ctx, vctx)...)
	results = append(results, checkFunctionLimits(ctx, vctx)...)
	results = append(results, checkXRefFormat(doc, profile)...)
	results = append(results, checkXRefTableByteFormat(doc, profile)...)

	if part >= 2 {
		results = append(results, checkSignatureReferences(ctx, doc, catalog, profile)...)
	}
	if part >= 2 {
		results = append(results, checkUTF8Names(profile, typed)...)
	}
	// ISO 19005-4, 6.1.3 t4 and t5 are stated once, by checkInfoDictPart4 in
	// document.go.

	doc.Logger.Debug("compliance.file_structure: checks complete",
		"profile", profile,
		"violations", len(results),
	)
	return results
}

// cosReachedTwice returns the indirect objects whose bytes veraPDF's COS rules
// judge twice: the document information dictionary the trailer's /Info
// references, and every XMP metadata stream a dictionary's /Metadata
// references.
//
// veraPDF judges every indirect object once through the cross-reference table
// (root/indirectObjects), and again where its model reaches the same object
// under a type of its own: the trailer's /Info as CosInfo
// (root/trailer[0]/Info[0]), and a metadata stream as the stream of its
// PDMetadata (root/document[0]/metadata[0]/stream[0] for the catalog's, and
// the metadata of any other dictionary for the rest). The two reaches are
// different objects to its identity check, so every ISO 19005 file-structure
// rule the object's bytes fail is failed twice. PDMetadata accepts a stream
// only with /Type /Metadata and /Subtype /XML (see [xmpMetadataStream]), and
// judges a stream several dictionaries name once.
//
// Measured with veraPDF 1.30 at PDF/A-1b, PDF/A-2b and PDF/A-4:
//
//   - An /Info dictionary holding a hex string with an odd digit count or a
//     non-hex character, one nested in an array, a string past the length
//     limit, an integer or a real past its range, or a name past its length
//     limit, as a key or a value, fails the rule twice.
//   - A metadata stream whose /Length misses its data, whose stream keyword
//     ends in a CR alone, that carries /F or an LZWDecode filter, or whose
//     dictionary holds an odd hex string, a long name or an out-of-range
//     integer fails the rule twice, whether the catalog, a page or an image
//     names it, and so does one two pages name.
//   - A catalog /Metadata stream with no /Type fails once.
//
// A trailer litho made up because the file has none names no /Info of the
// file's own. A single value a typed object reads again, an outline item's
// /Title or a font's /BaseFont among them, is counted by [typedValues].
//
// # Corpus evidence
//
//   - All corpora: 257 counts of ISO 19005-1, 6.1.6, 6.1.7 and 6.1.12 and
//     ISO 19005-2, 6.1.6 and 6.1.7.1 at PDF/A-1b, at PDF/A-2b and at the
//     veraPDF corpus's own profiles moved onto veraPDF's, from a summed
//     distance of 317, most of them a metadata stream's /Length or stream
//     keyword EOL.
//   - pdfjs issue13783.pdf, issue15833.pdf and PDFBOX-3148-2-fuzzed.pdf: the
//     only other counts that moved, on files veraPDF cannot parse.
//   - litho filestruct_1b.pdf: holds an odd hex string and a non-hex
//     character in its /Info, and veraPDF fails ISO 19005-1 and ISO
//     19005-2, 6.1.6 t1 and t2 twice each, where litho failed them once.
func cosReachedTwice(ctx context.Context, doc *document.Document, catalog ast.PdfDict) map[int]bool {
	twice := make(map[int]bool)
	if !doc.TrailerSynthesized {
		if ref, ok := doc.Index.Trailer["Info"].(ast.PdfIndirectRef); ok {
			if info, err := document.ResolveDict(ctx, doc, ref); err == nil && info != nil {
				twice[ref.ObjectNum] = true
			}
		}
	}
	metaNums := xmpCollectMetadataStreams(ctx, doc, catalog)
	if ref, ok := catalog["Metadata"].(ast.PdfIndirectRef); ok {
		metaNums = append(metaNums, ref.ObjectNum)
	}
	for _, objNum := range metaNums {
		if _, ok := xmpMetadataStream(ctx, doc, objNum); ok {
			twice[objNum] = true
		}
	}
	return twice
}

// asReached returns the violations object objNum's bytes fail, stated twice
// when veraPDF reaches the object twice; see [cosReachedTwice].
func asReached(twice map[int]bool, objNum int, violations []Violation) []Violation {
	if !twice[objNum] || len(violations) == 0 {
		return violations
	}
	return slices.Concat(violations, violations)
}

func fileHeaderRule(profile string) Rule {
	return ruleByPart(PDFAPart(profile), Rule_19005_1_6_1_2_t01, Rule_19005_2_6_1_2_t01, Rule_19005_3_6_1_2_t01, Rule_19005_4_6_1_2_t01)
}

func fileBinaryCommentRule(profile string) Rule {
	return ruleByPart(PDFAPart(profile), Rule_19005_1_6_1_2_t02, Rule_19005_2_6_1_2_t02, Rule_19005_3_6_1_2_t02, Rule_19005_4_6_1_2_t02)
}

func trailerIDRule(profile string) Rule {
	return ruleByPart(PDFAPart(profile), Rule_19005_1_6_1_3_t01, Rule_19005_2_6_1_3_t01, Rule_19005_3_6_1_3_t01, Rule_19005_4_6_1_3_t01)
}

func encryptRule(profile string) Rule {
	return ruleByPart(PDFAPart(profile), Rule_19005_1_6_1_3_t02, Rule_19005_2_6_1_3_t02, Rule_19005_3_6_1_3_t02, Rule_19005_4_6_1_3_t02)
}

func postEOFRule(profile string) Rule {
	return ruleByPart(PDFAPart(profile), Rule_19005_1_6_1_3_t03, Rule_19005_2_6_1_3_t03, Rule_19005_3_6_1_3_t03, Rule_19005_4_6_1_3_t03)
}

func streamExternalKeysRule(profile string) Rule {
	return ruleByPart(PDFAPart(profile), Rule_19005_1_6_1_7_t03, Rule_19005_2_6_1_7_1_t03, Rule_19005_3_6_1_7_1_t03, Rule_19005_4_6_1_6_1_t02)
}

func lzwFilterRule(profile string) Rule {
	return ruleByPart(PDFAPart(profile), Rule_19005_1_6_1_10_t01, Rule_19005_2_6_1_7_2_t01, Rule_19005_3_6_1_7_2_t01, Rule_19005_4_6_1_6_2_t01)
}

func embeddedFilesEFRule(_ string) Rule {
	return Rule_19005_1_6_1_11_t01
}

func embeddedFilesNameRule(_ string) Rule {
	return Rule_19005_1_6_1_11_t02
}

func pageBoundRule(profile string) Rule {
	// PDF/A-1 uses the same clause numbering as part 2 for this check.
	return ruleByPart(PDFAPart(profile), Rule_19005_2_6_1_13_t11, Rule_19005_2_6_1_13_t11, Rule_19005_3_6_1_13_t11, Rule{})
}

// checkFileHeader validates §6.1.2: file must start with %PDF-x.y and have
// a binary comment marker.
func checkFileHeader(ctx context.Context, doc *document.Document, profile string) []Violation {
	buf, err := safeReadHeader(ctx, doc, headerReadSize)
	if err != nil {
		doc.Logger.Debug("compliance.file_structure: cannot read header", "error", err)
		return nil
	}
	return checkHeaderBytes(buf, profile)
}

// checkHeaderBytes validates the §6.1.2 header rules on the leading file bytes:
// t1 (the %PDF-x.y version line) and t2 (the binary comment on the next line).
// The two are independent, so a malformed version line still lets the binary
// comment check run.
func checkHeaderBytes(buf []byte, profile string) []Violation {
	part := PDFAPart(profile)

	// Check that file starts with %PDF-.
	if !bytes.HasPrefix(buf, []byte("%PDF-")) {
		return fail(fileHeaderRule(profile), "header does not start with %PDF-")
	}

	// Validate version pattern.
	// PDF/A-1: any valid %PDF-x.y header is accepted; version is checked separately.
	// PDF/A-2/3: %PDF-1.n where n is 0-7.
	// PDF/A-4: %PDF-2.n where n is 0-9.
	if len(buf) < 8 {
		return fail(fileHeaderRule(profile), "header too short")
	}
	version := string(buf[5:8]) // e.g., "1.4" or "2.0"

	var valid bool
	switch part {
	case 1:
		// PDF/A-1: accept any valid %PDF-x.y (version validated separately).
		valid = buf[5] >= '1' && buf[5] <= '9' && buf[6] == '.' && buf[7] >= '0' && buf[7] <= '9'
	case 2, 3:
		// Must be %PDF-1.n where n is 0-7.
		valid = buf[5] == '1' && buf[6] == '.' && buf[7] >= '0' && buf[7] <= '7'
	case 4:
		// Must be %PDF-2.n where n is 0-9.
		valid = buf[5] == '2' && buf[6] == '.' && buf[7] >= '0' && buf[7] <= '9'
	}

	var results []Violation
	if !valid {
		results = append(results, fail(fileHeaderRule(profile),
			fmt.Sprintf("header %q does not match required pattern", "%PDF-"+version))...)
		// The §6.1.2 t2 binary comment on the next line is an independent check
		// veraPDF evaluates even when the version VALUE is wrong for the profile
		// (e.g. %PDF-1.4 forced to PDF/A-4 fires both t1 and t2). Continue only
		// when the header is structurally %PDF-d.d, so byte 8 reliably locates
		// the EOL and the comment; a structurally malformed version line has no
		// locatable comment to check.
		structuralVersion := buf[5] >= '0' && buf[5] <= '9' && buf[6] == '.' && buf[7] >= '0' && buf[7] <= '9'
		if !structuralVersion {
			return results
		}
	}

	// After %PDF-x.y, byte 8 should be an EOL marker immediately. A trailing
	// character (e.g. a stray space) is a header-format violation for parts
	// 2-4, whose §6.1.2 t1 anchors the header line to exactly %PDF-x.n
	// (veraPDF `/^%PDF-1\.[0-7]$/`). ISO 19005-1 §6.1.2 is more lenient: its
	// predicate `/%PDF-\d\.\d/` is unanchored, so any %PDF-d.d at byte zero
	// conforms regardless of what follows on the line. Do not flag a trailing
	// byte at part 1, but still scan on to the EOL so the t2 binary comment on
	// the next line is evaluated (it is independent of the version line).
	eol := 8
	if eol >= len(buf) {
		// The buffer ends with the version, so there is no byte 8 to hold an
		// EOL and no next line to hold the binary comment. The length guard
		// above only establishes len(buf) >= 8, which leaves this one byte
		// short: reading it panicked on an 8-byte buffer.
		//
		// Report what a file one byte longer would report: parts 2-4 anchor the
		// header line, so a missing EOL fails §6.1.2 t1 there, and the comment
		// is absent for every profile.
		if part >= 2 {
			results = append(results, fail(fileHeaderRule(profile),
				"header version not followed by EOL marker (buffer ends after the version)")...)
		}
		return append(results, failf(fileBinaryCommentRule(profile), "missing %% binary comment after header")...)
	}
	if buf[eol] != '\n' && buf[eol] != '\r' {
		if part >= 2 {
			results = append(results, fail(fileHeaderRule(profile),
				fmt.Sprintf("header version not immediately followed by EOL marker (byte 8 = 0x%02X)", buf[8]))...)
		}
		for eol < len(buf) && buf[eol] != '\n' && buf[eol] != '\r' {
			eol++
		}
		if eol >= len(buf) {
			return results
		}
	}

	// The EOL must be a single marker: LF, CR, or CR+LF.
	commentStart := eol + 1
	if buf[eol] == '\r' && commentStart < len(buf) && buf[commentStart] == '\n' {
		commentStart++ // CR+LF is a single EOL
	}

	// Verify no extra EOL before the binary comment. Only meaningful when the
	// header line ended cleanly at byte 8; a scanned-past trailing run already
	// consumed any stray characters.
	if eol == 8 && commentStart < len(buf) && (buf[commentStart] == '\r' || buf[commentStart] == '\n') {
		return append(results, fail(fileBinaryCommentRule(profile),
			"header followed by multiple EOL markers instead of single EOL")...)
	}

	if commentStart >= len(buf) || buf[commentStart] != '%' {
		return append(results, failf(fileBinaryCommentRule(profile), "missing %% binary comment after header")...)
	}

	// Check the 4 bytes after the %.
	binaryStart := commentStart + 1
	if binaryStart+minBinaryBytes > len(buf) {
		return append(results, failf(fileBinaryCommentRule(profile), "binary comment has fewer than 4 bytes")...)
	}

	for i := range minBinaryBytes {
		b := buf[binaryStart+i]
		if b <= 127 {
			return append(results, Violation{
				Rule:    fileBinaryCommentRule(profile),
				Context: fmt.Sprintf("binary comment byte %d has value %d (must be > 127)", i, b),
			})
		}
	}

	return results
}

// checkTrailerID validates §6.1.3: trailer must contain /ID key.
//
// The presence rule and the linearized-consistency rule are separate tests over
// the same key, so a trailer with no /ID answers both: it fails presence, and
// its absent value cannot equal the /ID the last trailer carries.
//
// # Corpus evidence
//
//   - pdfjs, 1201 files: 4 synthesize a trailer, and all four were reported
//     here.
//   - verapdf, 2601 files: 0 synthesize a trailer.
//   - pdfjs issue11330.pdf, issue14269.pdf, issue15833.pdf: each holds an /ID
//     in its bytes inside a /Type /XRef stream dictionary that the rebuild
//     could not recover, and veraPDF passes issue11330 with a real verdict.
//   - pdfjs bug1980958.pdf: is 219 damaged bytes with no /ID anywhere, so the
//     report there was true but unevidenced, and veraPDF does not evaluate the
//     rule on it at all.
//   - pdfjs issue11330.pdf: recovers no trailer and is still judged
//     linearized.
//   - pdfjs issue5599.pdf, issue11651.pdf: write /ID 77777777777777777 and
//     /ID null, and both fail t1 under parts 1 and 2 alike.
func checkTrailerID(ctx context.Context, doc *document.Document, profile string) []Violation {
	// A trailer litho made up because the file has none holds litho's entries,
	// not the file's, so it answers nothing about the identifier the file
	// carries. checkNumericLimits already declines to judge such a trailer for
	// the same reason. The file can hold an /ID the rebuild could not recover,
	// and a report on a file with no /ID at all is true but unevidenced.
	//
	// The linearized consistency test below goes the same way: recovering no
	// trailer leaves nothing to compare, and such a file can still be judged
	// linearized.
	if doc.TrailerSynthesized {
		return nil
	}

	trailer := trailerAnsweringID(doc)
	if trailer == nil {
		return fail(trailerIDRule(profile), "no trailer dictionary")
	}

	var results []Violation
	idObj, hasID := trailer["ID"]
	// File identifiers are an array of two byte strings (ISO 32000-1, 14.4), and
	// veraPDF reads any other value, null included, as no identifier at all,
	// under parts 1 and 2 alike. An indirect reference to an array is an
	// identifier (measured).
	resolvedID, _ := document.ResolveObject(ctx, doc, idObj)
	_, isArray := resolvedID.(ast.PdfArray)
	switch {
	case !hasID:
		results = fail(trailerIDRule(profile), "missing ID in trailer")
	case !isArray:
		results = fail(trailerIDRule(profile), "trailer ID is not an array of file identifiers")
	case PDFAPart(profile) != 1:
		// ISO 19005-1 §6.1.3 t1 asks only that the trailer carry an /ID
		// ("lastID != null"), so a part-1 file satisfies it whatever the entry
		// holds. ISO 19005-2/3 §6.1.3 t1 and ISO 19005-4 §6.1.3 t1 add
		// "lastID.length() > 0", which veraPDF measures over the entry as a
		// whole: measured on a five-cell matrix, [<AB><>] passes because its
		// first string carries content, while [<><>] and [] fail because the
		// entry carries none.
		if arr, ok := resolvedID.(ast.PdfArray); ok && fileIDContentLength(arr) == 0 {
			results = fail(trailerIDRule(profile), "ID array carries no content")
		}
	}

	// Check linearized ID consistency (§6.1.3 t04). PDF/A-1 only.
	if PDFAPart(profile) == 1 && doc.Linearization != nil {
		results = append(results, checkLinearizedID(doc)...)
	}

	return results
}

// trailerAnsweringID returns the trailer whose /ID answers §6.1.3 t1: "the last
// trailer dictionary in a PDF file".
//
// veraPDF keeps every xref section's start offset in a sorted set and reads the
// greatest one (COSXRefTableReader.setFirstLastTrailersAndStartXRefs), which is
// not the section the last startxref designates. A file laid out for
// linearization puts its first-page section at the top, so litho's
// [xref.Index.Trailer], latched on the first section parsed, is the one at the
// LOWER offset. That section carries the /ID while the section further into the
// file need not, and mergeTrailerKeys does not copy /ID between them.
//
// The distinction only shows when veraPDF does not judge the file linearized,
// because a linearized file resolves the identifier from its first-page section
// and passes. PDFParser.isLinearized requires /L to equal the file's real
// length, so trailing bytes after the last %%EOF defeat it.
// [document.Document.Linearization] answers that same question, being nil for a
// stale /L, so a non-nil value is the linearized case. It measures the length
// from the header while veraPDF measures the whole stream, which only parts
// company on a file carrying a prefix before %PDF-.
//
// # Corpus evidence
//
//   - govdocs thread_200_200432.pdf: its /L misses its size by the 2 bytes it
//     carries past %%EOF, and trimming those 2 bytes turns veraPDF's t1 from
//     fail to pass.
//   - govdocs thread_000_000012.pdf: appending 2 bytes turns veraPDF's t1 from
//     pass to fail.
//   - All corpora, 4963 files: 4 files answer differently (govdocs
//     thread_100_100820, thread_200_200432, thread_200_200932,
//     thread_400_400299), veraPDF reports every one, and NO file loses a
//     violation litho reports today.
func trailerAnsweringID(doc *document.Document) ast.PdfDict {
	if doc.Linearization != nil {
		return doc.Index.Trailer
	}
	// A rebuilt file has a trailer without a walked chain behind it.
	if doc.Index.HighestOffsetTrailer == nil {
		return doc.Index.Trailer
	}
	return doc.Index.HighestOffsetTrailer
}

// fileIDContentLength returns the total number of bytes the string elements of
// a file-identifier array carry. Non-string elements contribute nothing, which
// is what veraPDF's lastID reports for them.
func fileIDContentLength(arr ast.PdfArray) int {
	n := 0
	for _, el := range arr {
		if str, ok := el.(ast.PdfString); ok {
			n += len(str)
		}
	}
	return n
}

// checkLinearizedID validates ISO 19005-1, 6.1.3 test 4: when a linearized file
// states /ID in both the first-page trailer and the last trailer, the two shall
// be identical. The test reads `(isLinearized != true) || lastID == null ||
// (firstPageID == lastID)`, so a last trailer with no /ID passes and a
// first-page trailer with no /ID fails: an absent value equals nothing.
//
// Both array elements count. A file whose first-page trailer differs from the
// last one in either element was measured to fail on veraPDF 1.30.2.
func checkLinearizedID(doc *document.Document) []Violation {
	last := doc.Index.LastTrailer
	if last == nil {
		return nil
	}
	lastID, hasLast := last["ID"]
	if !hasLast {
		return nil
	}
	if sameFileID(doc.Index.Trailer["ID"], lastID) {
		return nil
	}
	return fail(Rule_19005_1_6_1_3_t04,
		"linearized file: first-page trailer /ID differs from the last trailer /ID")
}

// sameFileID reports whether two trailer /ID values are the same file
// identifier: the same number of elements, each holding the same bytes. A
// missing value equals nothing, including another missing value, because the
// caller only reaches it once one side is known present.
func sameFileID(a, b ast.PdfObject) bool {
	aArr, aOK := a.(ast.PdfArray)
	bArr, bOK := b.(ast.PdfArray)
	if !aOK || !bOK || len(aArr) != len(bArr) {
		return false
	}
	for i := range aArr {
		aStr, ok := aArr[i].(ast.PdfString)
		if !ok {
			return false
		}
		bStr, ok := bArr[i].(ast.PdfString)
		if !ok || aStr != bStr {
			return false
		}
	}
	return true
}

// checkEncryptionForbidden validates §6.1.3: /Encrypt must not be in trailer.
func checkEncryptionForbidden(doc *document.Document, profile string) []Violation {
	if doc.IsEncrypted {
		return fail(encryptRule(profile), "document is encrypted")
	}

	trailer := doc.Index.Trailer
	if trailer != nil {
		// A direct null is absent (ISO 32000-1, 7.3.7) and opens as an
		// unencrypted file, as veraPDF reads it. Measured.
		if knownKey(trailer, "Encrypt") {
			return fail(encryptRule(profile), "Encrypt key present in trailer")
		}
	}

	return nil
}

// checkPostEOFData validates §6.1.3: no data after the last %%EOF marker,
// except an optional single EOL.
func checkPostEOFData(ctx context.Context, doc *document.Document, profile string) []Violation {
	fileSize := doc.FileSize()
	if fileSize <= 0 {
		return nil
	}

	// Read the tail of the file.
	readLen := min(int64(tailReadSize), fileSize)
	offset := fileSize - readLen
	tail, err := doc.ReadFileBytes(ctx, offset, readLen)
	if err != nil {
		doc.Logger.Debug("compliance.file_structure: cannot read file tail", "error", err)
		return nil
	}

	// Find the last occurrence of %%EOF.
	lastIdx := bytes.LastIndex(tail, []byte(eofMarker))
	if lastIdx < 0 {
		// No %%EOF found. The rule specifically concerns data after %%EOF,
		// so report this structural issue under the post-EOF clause.
		return fail(postEOFRule(profile), "no %%EOF marker found in file")
	}

	afterEOF := lastIdx + len(eofMarker)
	remaining := len(tail) - afterEOF

	// Allow a single EOL marker (LF, CR, or CRLF) after %%EOF.
	if remaining > 0 {
		data := tail[afterEOF:]
		// Skip one optional EOL.
		consumed := 0
		if len(data) > 0 && data[0] == '\r' {
			consumed++
			if len(data) > 1 && data[1] == '\n' {
				consumed++
			}
		} else if len(data) > 0 && data[0] == '\n' {
			consumed++
		}
		extraBytes := remaining - consumed
		if extraBytes > 0 {
			return failf(postEOFRule(profile), "%d byte(s) after last %%%%EOF", extraBytes)
		}
	}

	return nil
}

// checkStreamExternalKeys validates §6.1.7: stream dicts must not contain
// /F, /FFilter, or /FDecodeParms. A stream in twice fails it twice; see
// [cosReachedTwice].
func checkStreamExternalKeys(ctx context.Context, doc *document.Document, profile string, twice map[int]bool) []Violation {
	forbiddenKeys := []ast.PdfName{"F", "FFilter", "FDecodeParms"}
	var results []Violation

	for objNum, entry := range sweptXRefEntries(doc) {
		if ctx.Err() != nil {
			return results
		}
		if entry.Free {
			continue
		}

		stream, err := document.ResolveStream(ctx, doc, ast.PdfIndirectRef{ObjectNum: objNum})
		if err != nil || stream.Dict == nil {
			continue
		}

		var found []string
		for _, key := range forbiddenKeys {
			if _, ok := stream.Dict[key]; ok {
				found = append(found, string(key))
			}
		}
		if len(found) > 0 {
			results = append(results, asReached(twice, objNum, failf(streamExternalKeysRule(profile),
				"object %d: stream dict contains %v", objNum, found))...)
		}
	}

	return results
}

// checkStreamLZW validates §6.1.10: LZWDecode filter is not permitted. A
// stream in twice fails it twice; see [cosReachedTwice].
func checkStreamLZW(ctx context.Context, doc *document.Document, profile string, twice map[int]bool) []Violation {
	var results []Violation

	for objNum, entry := range sweptXRefEntries(doc) {
		if ctx.Err() != nil {
			return results
		}
		if entry.Free {
			continue
		}

		stream, err := document.ResolveStream(ctx, doc, ast.PdfIndirectRef{ObjectNum: objNum})
		if err != nil || stream.Dict == nil {
			continue
		}

		if hasLZWFilter(ctx, doc, stream.Dict) {
			results = append(results, asReached(twice, objNum, failf(lzwFilterRule(profile),
				"object %d uses LZWDecode filter", objNum))...)
		}
	}

	return results
}

// hasLZWFilter checks if a stream dictionary's /Filter contains LZWDecode.
func hasLZWFilter(ctx context.Context, doc *document.Document, dict ast.PdfDict) bool {
	filterObj, ok := dict["Filter"]
	if !ok {
		return false
	}

	// Single filter name.
	name, err := document.ResolveName(ctx, doc, filterObj)
	if err == nil && name == "LZWDecode" {
		return true
	}

	// Array of filter names.
	arr, err := document.ResolveArray(ctx, doc, filterObj)
	if err != nil {
		return false
	}
	for _, elem := range arr {
		n, err := document.ResolveName(ctx, doc, elem)
		if err == nil && n == "LZWDecode" {
			return true
		}
	}

	return false
}

// standardFilters lists the PDF stream filter names from ISO 32000-2 Table 6.
// Filter names are case-sensitive.
var standardFilters = map[string]bool{
	"ASCIIHexDecode":  true,
	"ASCII85Decode":   true,
	"LZWDecode":       true, // listed but forbidden separately
	"FlateDecode":     true,
	"RunLengthDecode": true,
	"CCITTFaxDecode":  true,
	"JBIG2Decode":     true,
	"DCTDecode":       true,
	"JPXDecode":       true,
	"Crypt":           true,
}

// checkNonStandardFilters validates that all stream /Filter names are
// from the standard set (case-sensitive). Non-standard filter names
// like /Flatedecode (wrong case) are forbidden.
//
// This is scoped to parts 2-4. ISO 19005-1 §6.1.10 restricts only the LZWDecode
// filter (handled by [checkStreamLZW]); it imposes no general standard-filter
// requirement, so a non-LZW non-standard name (for example /Flatedecode with the
// wrong case) is not a filter violation under PDF/A-1. Parts 2-4 (§6.1.7.2 /
// §6.1.6.2) do require the standard filter set, so the same name fails there.
// A stream in twice fails it twice; see [cosReachedTwice].
func checkNonStandardFilters(ctx context.Context, doc *document.Document, profile string, twice map[int]bool) []Violation {
	if PDFAPart(profile) == 1 {
		return nil
	}
	rule := streamFilterRule(profile)
	if rule.Specification == "" {
		return nil
	}

	var results []Violation
	for objNum, entry := range sweptXRefEntries(doc) {
		if ctx.Err() != nil {
			return results
		}
		if entry.Free {
			continue
		}
		stream, err := document.ResolveStream(ctx, doc, ast.PdfIndirectRef{ObjectNum: objNum})
		if err != nil || stream.Dict == nil {
			continue
		}
		filterObj, ok := stream.Dict["Filter"]
		if !ok {
			continue
		}
		// Single filter name.
		if name, err := document.ResolveName(ctx, doc, filterObj); err == nil && name != "" {
			if !standardFilters[string(name)] {
				results = append(results, asReached(twice, objNum, failf(rule,
					"object %d uses non-standard filter /%s", objNum, name))...)
			}
			continue
		}
		// Array of filter names.
		if arr, err := document.ResolveArray(ctx, doc, filterObj); err == nil {
			for _, elem := range arr {
				if n, err := document.ResolveName(ctx, doc, elem); err == nil && n != "" {
					if !standardFilters[string(n)] {
						results = append(results, asReached(twice, objNum, failf(rule,
							"object %d uses non-standard filter /%s", objNum, n))...)
					}
				}
			}
		}
	}
	return results
}

// streamFilterRule returns the rule for non-standard stream filters.
func streamFilterRule(profile string) Rule {
	if PDFAPart(profile) == 4 {
		return Rule_19005_4_6_1_6_2_t01
	}
	// Parts 1-3 use the LZW/filter clause for non-standard filters.
	return lzwFilterRule(profile)
}

// checkEmbeddedFiles validates §6.1.11: embedded files are forbidden in PDF/A-1.
func checkEmbeddedFiles(ctx context.Context, doc *document.Document, catalog ast.PdfDict, profile string) []Violation {
	if PDFAPart(profile) != 1 {
		return nil
	}

	var results []Violation

	// Check for /EmbeddedFiles in the Names dictionary.
	namesObj, ok := catalog["Names"]
	if ok {
		namesDict, err := document.ResolveDict(ctx, doc, namesObj)
		if err == nil && namesDict != nil {
			// A direct null is absent (ISO 32000-1, 7.3.7), a reference counts,
			// as veraPDF's knownKey reads it. Measured.
			if knownKey(namesDict, "EmbeddedFiles") {
				results = append(results, fail(embeddedFilesNameRule(profile),
					"EmbeddedFiles key present in Names dictionary")...)
			}
		}
	}

	// Check file specification dictionaries for /EF key.
	//
	// Discovery goes through collectFileSpecs rather than a cross-reference
	// sweep. The xref map holds only indirect objects, and ISO 32000-1 §7.11.3
	// does not require a file specification to be one, so a sweep never sees a
	// filespec written inline. That let a producer evade the clause outright:
	// PDF/A-1 forbids embedded files, yet moving the same /EF-carrying filespec
	// from an indirect object into an annotation's /FS turned a violation into
	// a silent pass. Parts 2, 3 and 4 already discover both forms this way.
	for _, fs := range collectFileSpecs(ctx, doc, catalog) {
		if ctx.Err() != nil {
			return results
		}
		if !fs.hasEF {
			continue
		}
		results = append(results, Violation{
			Rule:    embeddedFilesEFRule(profile),
			Context: fmt.Sprintf("%s: file specification contains EF key", fs.label()),
		})
	}

	return results
}

// checkXRefFormat validates §6.1.4: xref streams are forbidden in PDF/A-1.
//
// # Corpus evidence
//
//   - govdocs thread_400_400545.pdf: a hybrid-reference file litho passed,
//     for which veraPDF answers containsXRefStream true.
func checkXRefFormat(doc *document.Document, profile string) []Violation {
	if PDFAPart(profile) != 1 {
		return nil
	}

	// Detect xref stream usage by checking if any entries use compressed type
	// (type 2), which is only possible with xref streams.
	for _, entry := range sweptXRefEntries(doc) {
		if entry.Type == xref.XRefTypeCompressed {
			return fail(xrefStreamForbiddenRule(profile), "document uses xref streams")
		}
	}

	// Also check if the trailer itself is a stream dict (xref stream trailer).
	trailer := doc.Index.Trailer
	if trailer != nil {
		if typeName, ok := trailer["Type"].(ast.PdfName); ok && typeName == "XRef" {
			return fail(xrefStreamForbiddenRule(profile), "document uses xref streams")
		}
		// A hybrid-reference file keeps a classic table for readers that
		// predate xref streams and an xref STREAM for the rest, linked from the
		// trailer's /XRefStm (ISO 32000-1, 7.5.8.4). Neither test above sees it:
		// the classic table supplies every entry, so none is compressed, and the
		// trailer is its own dictionary rather than the stream's. The file uses
		// an xref stream all the same, which is what this clause forbids, and
		// veraPDF answers containsXRefStream true for a hybrid file.
		if _, hybrid := trailer["XRefStm"]; hybrid {
			return fail(xrefStreamForbiddenRule(profile), "document uses xref streams")
		}
	}

	return nil
}

// checkStreamLengths validates §6.1.7.1 t1 / §6.1.6.1 t1: the declared /Length
// in a stream dictionary must match the actual byte count between the stream
// keyword and endstream keyword.
//
// Approach: for each uncompressed stream object, use the xref offset to read
// the object header and locate the "stream" keyword. Then use the declared
// /Length to seek directly to where "endstream" should appear. If "endstream"
// is not found at the expected position, the declared /Length is wrong.
//
// This avoids scanning the entire stream data for "endstream", which was
// fragile due to binary data containing the keyword or EOL normalization
// differences between producers.
//
// A stream in twice fails each rule twice; see [cosReachedTwice].
func checkStreamLengths(ctx context.Context, doc *document.Document, profile string, twice map[int]bool) []Violation {
	var results []Violation
	rule := streamLengthRule(profile)

	for objNum, entry := range sweptXRefEntries(doc) {
		if ctx.Err() != nil {
			return results
		}
		if entry.Free || entry.Type != xref.XRefTypeNormal {
			continue
		}

		// Resolve the object to check if it's a stream with a /Length key.
		stream, err := document.ResolveStream(ctx, doc, ast.PdfIndirectRef{ObjectNum: objNum})
		if err != nil || stream.Dict == nil {
			continue
		}

		lengthObj, ok := stream.Dict["Length"]
		if !ok {
			continue
		}

		declaredLen, judged := declaredStreamLength(ctx, doc, lengthObj)
		if !judged {
			continue
		}

		if declaredLen < 0 {
			results = append(results, asReached(twice, objNum, failf(rule,
				"object %d: negative /Length=%d", objNum, declaredLen))...)
			continue
		}

		// Read a small header window (up to 4 KiB) from the xref
		// offset to find the "stream" keyword position within the object.
		const headerBufSize = 4096
		headerBuf, err := doc.ReadFileBytes(ctx, entry.Offset, headerBufSize)
		if err != nil {
			continue
		}

		// Find the "stream" keyword that is NOT part of "endstream".
		streamDataStart := findStreamDataStart(ctx, headerBuf)
		if streamDataStart < 0 {
			continue // not a stream, or header too small to find it
		}

		// Byte-exact §6.1.7.1 t1: the real length is the number of
		// bytes from the stream data start up to (but not including) the EOL
		// marker preceding endstream (ISO 19005-2 §6.1.7.1 t1). Read a window
		// spanning a few bytes before the declared end through where endstream
		// should sit, locate endstream, back up over exactly one EOL marker, and
		// require the length to equal the declared /Length. veraPDF is strict
		// here: a /Length off by even the trailing EOL byte fails.
		absDataStart := entry.Offset + int64(streamDataStart)
		absExpectedEnd := absDataStart + int64(declaredLen)

		const preWindow = 4
		const tailBufSize = 32
		winStart := max(absExpectedEnd-preWindow, absDataStart)
		win, err := doc.ReadFileBytes(ctx, winStart, preWindow+tailBufSize)
		if err != nil {
			continue
		}
		expOff := intconv.Clamp(absExpectedEnd - winStart)

		var found []Violation
		esRel := bytes.Index(win, []byte("endstream"))
		if esRel < 0 || !streamLengthMatches(win, expOff, esRel) {
			// endstream is not one valid EOL past the declared end (or not within
			// the window at all): the /Length does not match the real length.
			found = append(found, failf(rule,
				"object %d: declared /Length=%d does not match the stream data extent", objNum, declaredLen)...)
		}

		// §6.1.7 t2 / §6.1.7.1 t2: the endstream keyword shall be immediately
		// preceded by an EOL marker (veraPDF's endstreamKeywordEOLCompliant). It
		// is non-compliant when the byte before endstream is not CR or LF, be it
		// stream data abutting endstream, or a space or tab left after the EOL.
		if eolRule := streamEOLRule(profile); eolRule.Specification != "" && esRel >= 1 && win[esRel-1] != '\n' && win[esRel-1] != '\r' {
			found = append(found, failf(eolRule,
				"object %d: endstream keyword not immediately preceded by an EOL marker", objNum)...)
		}
		results = append(results, asReached(twice, objNum, found)...)
	}

	return results
}

// declaredStreamLength reads a stream's /Length the way ISO 19005-2, 6.1.7.1 t1
// judges it, and reports whether the stream can be judged at all.
//
// ISO 32000-1, Table 5 makes /Length an integer, and 7.3.10 treats a reference
// to an undefined object as a reference to the null object. veraPDF reads any
// /Length that is not a number as null, which matches no real extent: measured
// on a name, a string, a boolean, an array, a dictionary, a stream, null, a free
// entry and an undefined object. litho used to skip any /Length it could not
// read as an integer. Such a /Length reads as 0 here, as a null one already
// did. A real stays unjudged, as before: veraPDF passes one equal to the
// extent, and how it reads a fractional one was not measured.
//
// # Corpus evidence
//
//   - pdfjs issue19510.pdf: gives its XRef stream /Length 9 0 R, and object 9
//     is the page's content stream. veraPDF reports it, and litho, which
//     skipped any /Length it could not read as an integer, did not.
func declaredStreamLength(ctx context.Context, doc *document.Document, lengthObj ast.PdfObject) (ast.PdfInt, bool) {
	resolved, err := document.ResolveObject(ctx, doc, lengthObj)
	if err != nil {
		if errors.Is(err, document.ErrObjectNotFound) {
			return 0, true
		}
		doc.Logger.Debug("compliance.file_structure: cannot resolve stream length", "error", err)
		return 0, false
	}
	switch v := resolved.(type) {
	case ast.PdfInt:
		return v, true
	case ast.PdfReal:
		return 0, false
	default:
		return 0, true
	}
}

// insideStringOrComment reports whether buf[pos] lies inside a literal string
// (ISO 32000-1, 7.3.4.2: balanced parentheses, a backslash escaping the next
// byte) or a comment (7.2.4: from % to the end of the line), scanning buf from
// its start, which is the object header.
func insideStringOrComment(buf []byte, pos int) bool {
	depth, comment := 0, false
	for i := 0; i < pos; i++ {
		c := buf[i]
		switch {
		case comment:
			comment = c != '\r' && c != '\n'
		case depth > 0:
			switch c {
			case '\\':
				i++
			case '(':
				depth++
			case ')':
				depth--
			}
		case c == '(':
			depth = 1
		case c == '%':
			comment = true
		}
	}
	return depth > 0 || comment
}

// findStreamDataStart locates the byte offset within buf where stream data
// begins (immediately after the "stream" keyword and its required EOL).
// Returns -1 if the "stream" keyword is not found in buf or when ctx is
// cancelled mid-scan; outer callers re-check ctx.
//
// # Corpus evidence
//
//   - pdfjs issue13823.pdf: its cross-reference stream dictionary holds
//     /XRef(stream), which placed the data start inside the dictionary and
//     reported its correct /Length as wrong. veraPDF lexes the string as a
//     string.
func findStreamDataStart(ctx context.Context, buf []byte) int {
	// Scan for the "stream" keyword. Skip occurrences that are part of
	// "endstream" or part of a PDF name or other token
	// (e.g., /application#2Foctet-stream).
	// Per ISO 32000, the stream keyword is a standalone keyword preceded by
	// whitespace or a delimiter (typically ">>" closing the stream dictionary)
	// and followed immediately by a single EOL (CR+LF or LF).
	searchFrom := 0
	for {
		if ctx.Err() != nil {
			return -1
		}
		idx := bytes.Index(buf[searchFrom:], []byte("stream"))
		if idx < 0 {
			return -1
		}
		absIdx := searchFrom + idx

		// Skip "endstream".
		if absIdx >= 3 && bytes.Equal(buf[absIdx-3:absIdx], []byte("end")) {
			searchFrom = absIdx + 6
			continue
		}

		// A "stream" inside a literal string or a comment of the dictionary is
		// no keyword (ISO 32000-1, 7.3.4.2 and 7.2.4). Reading it as one places
		// the data start inside the dictionary and reports a correct /Length
		// as wrong; veraPDF lexes the string as a string.
		if insideStringOrComment(buf, absIdx) {
			searchFrom = absIdx + 6
			continue
		}

		// The stream keyword must be preceded by whitespace or a PDF delimiter
		// to be a real keyword (not embedded in a name like /octet-stream).
		if absIdx > 0 && !isPdfWhitespaceOrDelim(buf[absIdx-1]) {
			searchFrom = absIdx + 6
			continue
		}

		afterKeyword := absIdx + 6 // position right after "stream"

		// A conforming stream keyword is followed by CRLF or a single LF; the data
		// then begins after that EOL. A keyword followed by anything else is
		// malformed (ISO 19005 §6.1.7 t2 / §6.1.7.1 t2, reported separately), but
		// veraPDF still takes the stream data to begin immediately after "stream",
		// so the /Length check proceeds from there rather than abandoning the
		// stream and missing the length defect.
		pos := afterKeyword
		if pos < len(buf) && buf[pos] == '\r' {
			pos++
		}
		if pos < len(buf) && buf[pos] == '\n' {
			pos++
		}
		return pos
	}
}

// isPdfWhitespaceOrDelim reports whether b is a PDF whitespace character
// (NUL, TAB, LF, FF, CR, SPACE) or a PDF delimiter character
// ( ) < > [ ] { } / % per ISO 32000-1 §7.2).
func isPdfWhitespaceOrDelim(b byte) bool {
	switch b {
	case 0, '\t', '\n', '\f', '\r', ' ', // whitespace
		'(', ')', '<', '>', '[', ']', '{', '}', '/', '%': // delimiters
		return true
	}
	return false
}

// streamLengthMatches reports whether the endstream keyword (at offset esRel in
// win) sits exactly one EOL marker past the declared stream end (at offset
// expOff), which is how ISO 19005-2 §6.1.7.1 t1 accepts a stream. veraPDF is
// lenient about the CR of a CRLF: the declared length may be followed by LF or
// by CRLF before endstream (the CR of a CRLF may be counted as stream data), so
// both a one-byte and a two-byte gap pass. An endstream sitting exactly at the
// declared end fails when the last declared byte is itself an EOL that belongs
// before endstream (the length counted the EOL); it passes when the last byte
// is real data (no EOL present, a §6.1.7.1 t2 concern reported separately).
//
// # Corpus evidence
//
//   - pdfjs issue4461.pdf: an empty stream whose endstream follows the
//     keyword's EOL alone fails t1 whatever its /Length, while a second EOL
//     before endstream passes, measured with LF and CRLF.
func streamLengthMatches(win []byte, expOff, esRel int) bool {
	switch esRel - expOff {
	case 0:
		// An endstream at the very start of the data follows only the EOL that
		// ends the stream keyword. veraPDF takes that EOL for the one before
		// endstream as well and measures the stream at -1 bytes, so an empty
		// stream whose endstream follows that EOL alone fails t1 whatever its
		// /Length, while a second EOL before endstream passes (measured with
		// LF and CRLF).
		return esRel >= 1 && win[esRel-1] != '\n' && win[esRel-1] != '\r'
	case 1:
		return expOff < len(win) && (win[expOff] == '\n' || win[expOff] == '\r')
	case 2:
		return expOff+1 < len(win) && win[expOff] == '\r' && win[expOff+1] == '\n'
	}
	return false
}

// streamLengthRule returns the rule for stream length mismatch.
func streamLengthRule(profile string) Rule {
	return ruleByPart(PDFAPart(profile), Rule_19005_1_6_1_7_t01, Rule_19005_2_6_1_7_1_t01, Rule_19005_3_6_1_7_1_t01, Rule_19005_4_6_1_6_1_t01)
}

// checkPageBoundaries validates §6.1.13 t11: page boundary box dimensions must
// be within [3, 14400] units in both directions.
//
// It judges each box as the file writes it and never the effective boxes on
// [document.Page]. Those are reduced to their intersection with the media box
// (ISO 32000-1, 14.11.2.1), so a declared 14405-unit trim box on a 500-unit
// page would read as 500 units and pass a limit ISO 19005-2, 6.1.13 places on
// the file. A box that is not four numbers is measured on the corners
// [pageBoxCorner] reads, so a short one fails.
//
// Each page is judged on the boxes it takes: its own bleed, trim and art boxes,
// and the media and crop boxes it states or inherits from its nearest ancestor
// in the page tree (ISO 32000-1, 7.7.3.3, Table 30; see [pageBoxes] and
// [pageObject.inheritedHolder]), as veraPDF reads them (PDPage.getMediaBox,
// getCropBox). A box an ancestor writes fails once for every page that takes
// it. Measured with veraPDF 1.30 at PDF/A-2b on two pages inheriting a 2 by 2
// media box: the rule fails twice, whether the intermediate node or the root
// writes it.
//
// # Corpus evidence
//
//   - All corpora: an unguarded zero Rule here would serialize as a
//     clause-less "-t00" residual in 21 cells.
//   - verapdf PDF_A-2b__veraPDF_test_suite_6-1-13-t09-fail-b.pdf: declares
//     14405-unit bleed, trim and art boxes on a 500-unit media box, and only
//     the declared entries fail it.
//   - All corpora: judging each page on the boxes it inherits, rather than the
//     root's boxes once, moves no count at PDF/A-2b.
func checkPageBoundaries(ctx context.Context, doc *document.Document, catalog ast.PdfDict, profile string) []Violation {
	part := PDFAPart(profile)
	// Page boundary size limits apply to PDF/A-2 and -3 only: PDF/A-4 builds
	// on PDF 2.0, which drops the ISO 32000-1 media-box implementation limit,
	// so ISO 19005-4 carries no equivalent rule. An unguarded zero Rule here
	// would also serialize as a clause-less "-t00" residual.
	if part < 2 {
		return nil
	}
	rule := pageBoundRule(profile)
	if rule.Specification == "" {
		return nil
	}
	var results []Violation

	pages := collectPageObjects(ctx, doc, catalog)
	for pageIdx := range pages {
		if ctx.Err() != nil {
			return results
		}

		for _, box := range pageBoxes {
			node := pages[pageIdx].dict
			if box.inherited {
				node, _, _ = pages[pageIdx].inheritedHolder(box.key)
			}
			boxObj, ok := node[box.key]
			if !ok {
				continue
			}

			arr, err := document.ResolveArray(ctx, doc, boxObj)
			if err != nil {
				continue
			}

			x1, y1 := pageBoxCorner(ctx, doc, arr, 0), pageBoxCorner(ctx, doc, arr, 1)
			x2, y2 := pageBoxCorner(ctx, doc, arr, 2), pageBoxCorner(ctx, doc, arr, 3)
			width := math.Abs(x2 - x1)
			height := math.Abs(y2 - y1)

			if width < minPageBound || width > maxPageBound || height < minPageBound || height > maxPageBound {
				results = append(results, Violation{
					Rule:    rule,
					Context: fmt.Sprintf("page %d /%s: width=%.1f height=%.1f (valid: %.0f-%.0f)", pageIdx+1, string(box.key), width, height, minPageBound, maxPageBound),
				})
			}
		}
	}

	return results
}

// pageBoxCorner returns the i-th number of a page boundary array as ISO
// 19005-2, 6.1.13 t11 measures it: 0 when the array holds fewer than i+1
// entries or the entry is no number.
//
// ISO 32000-1, 7.9.5 writes a rectangle as four numbers, so a box that is
// shorter or holds something else has no size the clause could accept, and
// veraPDF measures it: GFCosBBox.getRequiredValue answers null for a missing
// corner and for one that is no number, and the rule's arithmetic takes null
// for 0. A box listing more than four numbers is measured on its first four.
// Measured against veraPDF 1.30.2 at PDF/A-2b and PDF/A-3b: [0 0 612], [0 612],
// [], [0 0 612 /Foo] and [0 0 612 null] fail t11, [0 0 612 792 7] passes, and
// [10 10 300] passes, its height read as |0 - 10|.
//
// A corner written as an indirect reference to a number reads as that number
// (ISO 32000-1, 7.3.10 lets any object be indirect), where veraPDF reads it as
// 0: getRequiredValue tests the entry as written, a reference, for a number.
// Deliberate divergence, veraPDF-side: [0 0 612 5 0 R] naming 792 is a 612 by
// 792 box, which veraPDF 1.30.2 fails, measured.
//
// # Corpus evidence
//
//   - pdfjs issue7872.pdf: writes every corner of its boxes as an indirect
//     reference, and veraPDF fails t11 twice where litho passes it.
//   - pdfjs issue13783.pdf: a damaged page object's /MediaBox runs on into the
//     entries after it ([0 Resources 26 0 R ...]), and fails t11 at PDF/A-2b
//     and PDF/A-3b, where litho skipped it. veraPDF does not parse the file.
//   - All corpora: no other count moves at PDF/A-2b or PDF/A-3b.
func pageBoxCorner(ctx context.Context, doc *document.Document, box ast.PdfArray, i int) float64 {
	if i >= len(box) {
		return 0
	}
	v, err := resolveFloat(ctx, doc, box[i])
	if err != nil {
		return 0
	}
	return v
}

// resolveFloat resolves a PdfObject to a float64, handling both PdfInt and PdfReal.
func resolveFloat(ctx context.Context, doc *document.Document, obj ast.PdfObject) (float64, error) {
	resolved, err := document.ResolveObject(ctx, doc, obj)
	if err != nil {
		return 0, err
	}
	if f, ok := document.Number(resolved); ok {
		return f, nil
	}
	return 0, fmt.Errorf("expected numeric, got %T", resolved)
}

// checkSignatureReferences validates §6.1.12 t02 (PDF/A-2+): if /Perms/DocMDP
// is present, the Signature References dictionary shall not contain
// DigestLocation, DigestMethod, or DigestValue keys.
func checkSignatureReferences(ctx context.Context, doc *document.Document, catalog ast.PdfDict, profile string) []Violation {
	rule := sigRefRule(PDFAPart(profile))
	if rule.Specification == "" {
		return nil
	}
	permsObj, ok := catalog["Perms"]
	if !ok {
		return nil
	}
	perms, err := document.ResolveDict(ctx, doc, permsObj)
	if err != nil || perms == nil {
		return nil
	}
	docMDPObj, ok := perms["DocMDP"]
	if !ok {
		return nil
	}

	// Resolve the DocMDP signature dictionary.
	sigDict, err := document.ResolveDict(ctx, doc, docMDPObj)
	if err != nil || sigDict == nil {
		return nil
	}

	// Check /Reference array entries for forbidden keys.
	refArr, err := document.ResolveArray(ctx, doc, sigDict["Reference"])
	if err != nil || len(refArr) == 0 {
		return nil
	}

	var results []Violation
	forbidden := []ast.PdfName{"DigestLocation", "DigestMethod", "DigestValue"}

	for i, refObj := range refArr {
		refDict, err := document.ResolveDict(ctx, doc, refObj)
		if err != nil || refDict == nil {
			continue
		}
		for _, key := range forbidden {
			if _, has := refDict[key]; has {
				results = append(results, failf(rule,
					"Signature Reference[%d] contains forbidden key %s", i, key)...)
			}
		}
	}
	return results
}

// sigRefRule returns the rule forbidding a digest key on a signature reference
// under /Perms /DocMDP. Only ISO 19005-2/3, 6.1.12 t2 states it: ISO 19005-4
// has no PDSigRef rule at all, and its 6.1.12 t1 is the unrelated PDDocument
// requirement that the catalog /Version read 2.n. Reporting a reference defect
// there answered a signature question with the catalog's rule.
func sigRefRule(part int) Rule {
	return ruleByPart(part, Rule{}, Rule_19005_2_6_1_12_t02, Rule_19005_3_6_1_12_t02, Rule{})
}

// utf8NameRule returns the rule for UTF-8 name validation based on part.
func utf8NameRule(profile string) Rule {
	return ruleByPart(PDFAPart(profile), Rule{}, Rule_19005_2_6_1_8_t01, Rule_19005_3_6_1_8_t01, Rule_19005_4_6_1_7_t01)
}

// checkUTF8Names validates §6.1.7 (PDF/A-4) / §6.1.8 (PDF/A-2/3): font names,
// colorant names in Separation/DeviceN colour spaces, and structure type names
// must be valid UTF-8 once their #XX escapes are expanded, which the lexer
// does (see [nameNotUTF8]).
//
// veraPDF states the rule on a CosUnicodeName, a name its model reads again
// through a typed object, which has no identity of its own and is judged at
// every read (see [typedValue]). This judges the structure type names and the
// /RoleMap names of typed ([typedValues]): the /S of every structure element
// veraPDF reaches and every key of the /RoleMap whose value is a name, with
// that value. The font and colorant names of every resource dictionary veraPDF
// reaches are judged where it reaches them ([resourceNameLimits]), and the
// colorant names of every link to a Separation or DeviceN colour space where
// the link is followed ([colorantNameReads]). A font's /BaseFont read through
// the font itself (GFPDFont.getBaseFont) never fails: veraPDF decodes the
// name to a string and encodes it again as UTF-8.
//
// Measured with veraPDF 1.30 at PDF/A-2b and PDF/A-4 on names that are not
// valid UTF-8: two structure elements whose /S is /Bad#E9 fail ISO 19005-2,
// 6.1.8 t1 and ISO 19005-4, 6.1.7 t1 twice, and a /RoleMap mapping /Bad#E9 to
// /P and /Foo to /Worse#E8 twice.
//
// # Corpus evidence
//
//   - verapdf PDF_A-2b__veraPDF_test_suite_6-1-8-t01-fail-a.pdf and fail-b,
//     and PDF_A-4__veraPDF_test_suite_6-1-7-t01-fail-a.pdf, fail-b and
//     fail-d: litho stated the rule once each, and now 7, 4, 7, 4 and 2
//     times, veraPDF's counts, the colorant names a direct DeviceN or
//     Separation reads again at every cs, scn and f.
//   - pdfjs bug1734802.pdf: litho stated the rule once and now 5 times, as
//     veraPDF does.
//   - litho a4syntax_4.pdf: 2 at PDF/A-2b, PDF/A-2u and PDF/A-4, as veraPDF
//     states it, where litho stated 1.
//   - pdfjs issue10004.pdf: the one other count that moved, from 3 to 8,
//     which veraPDF 1.30 cannot check, as it cannot parse the file.
//   - All corpora, at PDF/A-2b and PDF/A-2u, and at their own profile for
//     the verapdf files: no other count moved.
func checkUTF8Names(profile string, typed []typedValue) []Violation {
	var results []Violation
	for _, v := range typed {
		if name, ok := v.value.(ast.PdfName); ok && v.unicodeName {
			results = append(results, nameNotUTF8(name, v.where, profile)...)
		}
	}
	return results
}
