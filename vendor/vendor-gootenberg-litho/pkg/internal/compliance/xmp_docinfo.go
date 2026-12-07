package compliance

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/core/ast"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/core/document"
)

// xmpCheckDocInfoSync verifies that document info dict entries are consistent
// with their XMP equivalents (§6.7.3).
func xmpCheckDocInfoSync(ctx context.Context, doc *document.Document, xmpData []byte, part int, results *[]Violation) {
	infoObj, ok := doc.Index.Trailer["Info"]
	if !ok {
		return
	}
	infoDict, err := document.ResolveDict(ctx, doc, infoObj)
	if err != nil || infoDict == nil {
		doc.Logger.Debug("compliance.xmp: failed to resolve Info dict", "error", err)
		return
	}

	// A file with no XMP packet at all still has to answer §6.7.3: every test
	// reads "Key == null || Key == XMPKey", so an Info entry that is present
	// cannot match an absent XMP property and the rule fires. Substituting an
	// empty result makes the absent-property branch below cover that case, the
	// same way it covers a packet that simply omits one property.
	syncResult := xmpParseForSync(xmpData)
	if syncResult == nil {
		syncResult = &xmpSyncResult{
			values:      map[string]string{},
			entryCounts: map[string]int{},
			present:     map[string]bool{},
		}
	}

	syncPairs := []struct {
		infoKey string
		xmpKey  string
		testNum int
	}{
		{"CreationDate", "xmp:CreateDate", 1},
		{"Title", "dc:title", 2},
		{"Author", "dc:creator", 3},
		{"Subject", "dc:description", 4},
		{"Keywords", "pdf:Keywords", 5},
		{"Creator", "xmp:CreatorTool", 6},
		{"Producer", "pdf:Producer", 7},
		{"ModDate", "xmp:ModifyDate", 8},
	}

	for _, pair := range syncPairs {
		entry := xmpInfoEntryValue(ctx, doc, infoDict, pair.infoKey)
		isDateField := pair.infoKey == "CreationDate" || pair.infoKey == "ModDate"
		// Tests 1 and 8 read "doCreationDatesMatch != false", and veraPDF
		// leaves that null for a date entry that holds no string, so such an
		// entry passes them whatever the XMP says.
		if !entry.present || (isDateField && !entry.isString) {
			continue
		}
		if !entry.comparable {
			*results = append(*results, xmpDocInfoSyncRule(part, pair.testNum, pair.infoKey, entry.text, pair.xmpKey, syncResult.values[pair.xmpKey])...)
			continue
		}
		infoVal := entry.text
		if infoVal == "" {
			// An Info entry that is present but empty is still present: every
			// §6.7.3 test reads "Key == null || Key == XMPKey", and an empty
			// string is not null. So it must have a corresponding XMP property,
			// and the comparison turns on whether that property EXISTS, not on
			// its value. Measured on all four combinations: an empty /Title with
			// no packet, or with a packet that omits dc:title, fails on both
			// tools; an empty /Title against an empty dc:title passes on both.
			xmpVal := syncResult.values[pair.xmpKey]
			if !syncResult.present[pair.xmpKey] || xmpVal != "" || xmpCreatorSizeWrong(part, pair.infoKey, syncResult) {
				*results = append(*results, xmpDocInfoSyncRule(part, pair.testNum, pair.infoKey, "(empty)", pair.xmpKey, xmpVal)...)
			}
			continue
		}

		xmpVal, hasXMP := syncResult.values[pair.xmpKey]

		// If Info dict has a non-empty entry but XMP is missing the
		// corresponding property, that is a sync violation.
		if !hasXMP || xmpVal == "" {
			*results = append(*results, xmpDocInfoSyncRule(part, pair.testNum, pair.infoKey, infoVal, pair.xmpKey, "")...)
			continue
		}

		if xmpCreatorSizeWrong(part, pair.infoKey, syncResult) {
			*results = append(*results, xmpDocInfoSyncRule(part, pair.testNum, pair.infoKey, infoVal, pair.xmpKey,
				fmt.Sprintf("%d entries", syncResult.entryCounts[pair.xmpKey]))...)
			continue
		}

		// Non-date text fields compare exactly. The XMP parser already
		// trims element-form text per XML rules and preserves attribute
		// values as-is; the Info dict value is raw. §6.7.3 requires the
		// Info entry and its XMP equivalent to be equal, so neither side is
		// trimmed here: trimming the Info side hides a real non-equivalence
		// (trailing whitespace in /Author vs trimmed dc:creator), and
		// trimming the XMP side creates false positives when producers use
		// attribute-form properties like pdf:Producer="value ". Nor is a
		// text value read as a date: only /CreationDate and /ModDate are
		// dates (ISO 32000-1, Table 317), and veraPDF compares the others
		// as strings ("Title == XMPTitle"), so a /Title naming a path on
		// drive D ("D:\...") equals its own copy.
		if !isDateField {
			if infoVal != xmpVal {
				*results = append(*results, xmpDocInfoSyncRule(part, pair.testNum, pair.infoKey, infoVal, pair.xmpKey, xmpVal)...)
			}
			continue
		}

		normInfo := infoVal
		normXMP := xmpVal
		// Date fields: Info dict dates must use D: prefix format.
		// A date in non-D: format (e.g., raw ISO 8601) is malformed and
		// considered non-equivalent even if the time value matches.
		if !strings.HasPrefix(normInfo, "D:") {
			*results = append(*results, xmpDocInfoSyncRule(part, pair.testNum, pair.infoKey, infoVal, pair.xmpKey, xmpVal)...)
			continue
		}
		normInfo = xmpNormalizePDFDate(normInfo)
		infoHadTZ := xmpDateHasTimezone(normInfo)
		normInfo = xmpNormalizeISO8601(normInfo)
		normXMP = xmpNormalizeISO8601(normXMP)

		// A PDF Info date without a timezone has an unknown relationship to UT
		// (ISO 32000-1 §7.9.4). §6.7.3 does not specify how to compare a
		// zoneless Info date against a zoned XMP date, so litho follows the
		// interpretation that the two are equivalent when their wall-clock
		// values match: drop both timezones before the equality test when the
		// Info date carries none. Example: /CreationDate "D:20150310" and
		// xmp:CreateDate "2015-03-10T00:00:00Z" are treated as equivalent.
		if !infoHadTZ {
			normInfo = xmpStripTimezone(normInfo)
			normXMP = xmpStripTimezone(normXMP)
		} else {
			// Both sides carry a zone, so they denote absolute instants and the
			// comparison is between those instants, not between their local
			// wall-clock spellings.
			if utcInfo, ok := xmpDateInstant(normInfo); ok {
				if utcXMP, ok := xmpDateInstant(normXMP); ok {
					normInfo, normXMP = utcInfo, utcXMP
				}
			}
		}

		if normInfo != normXMP {
			*results = append(*results, xmpDocInfoSyncRule(part, pair.testNum, pair.infoKey, infoVal, pair.xmpKey, xmpVal)...)
		}
	}
}

// xmpCreatorSizeWrong reports whether a present /Author fails ISO 19005-1,
// 6.7.3 test 3 on the size of dc:creator alone: veraPDF's test reads
// "XMPCreatorSize == 1", and the size counts every item of the container, an
// empty one included, so an empty /Author against an empty first item still
// fails when a second item follows it.
func xmpCreatorSizeWrong(part int, infoKey string, sync *xmpSyncResult) bool {
	if part != 1 || infoKey != "Author" {
		return false
	}
	count, ok := sync.entryCounts["dc:creator"]
	return ok && count != 1
}

func xmpDocInfoSyncRule(part, testNum int, infoKey, infoVal, xmpKey, xmpVal string) []Violation {
	ctx := fmt.Sprintf("/%s=%q vs %s=%q", infoKey, infoVal, xmpKey, xmpVal)
	// Only ISO 19005-1 6.7.3 requires the document information dictionary to
	// agree with the XMP. ISO 19005-2 and -3 dropped it, and ISO 19005-4 states
	// no such requirement at all: its 6.1.3 test 5 already reduces /Info to a
	// lone /ModDate, so there is nothing left to disagree. litho used to report
	// part-4 mismatches under invented 6.7.3 test numbers 7 and 8, which collide
	// with a clause that identifies the PDF/A version.
	if part == 1 {
		return xmpDocInfoSyncRulePart1(testNum, ctx)
	}
	return nil
}

func xmpDocInfoSyncRulePart1(testNum int, ctx string) []Violation {
	switch testNum {
	case 1:
		return fail(Rule_19005_1_6_7_3_t01, ctx)
	case 2:
		return fail(Rule_19005_1_6_7_3_t02, ctx)
	case 3:
		return fail(Rule_19005_1_6_7_3_t03, ctx)
	case 4:
		return fail(Rule_19005_1_6_7_3_t04, ctx)
	case 5:
		return fail(Rule_19005_1_6_7_3_t05, ctx)
	case 6:
		return fail(Rule_19005_1_6_7_3_t06, ctx)
	case 7:
		return fail(Rule_19005_1_6_7_3_t07, ctx)
	case 8:
		return fail(Rule_19005_1_6_7_3_t08, ctx)
	}
	return nil
}

// xmpInfoEntry is one document information dictionary entry as ISO 19005-1,
// 6.7.3 compares it with its XMP analogue.
type xmpInfoEntry struct {
	// present is false for an absent entry and for one that is null, which
	// every 6.7.3 test ("Key == null || ...") passes.
	present bool
	// text is the value compared with the analogue, or, when comparable is
	// false, a description of the value for the violation context.
	text string
	// comparable is false for a value no XMP property equals.
	comparable bool
	// isString is true for a string value, direct or indirect.
	isString bool
}

// xmpInfoEntryValue reads key from the document information dictionary as
// veraPDF compares it with its XMP analogue.
//
// ISO 32000-1, Table 317 makes each of these entries a text string or a date,
// and a string is compared as it decodes. veraPDF compares any other value too,
// as the text its Java object renders, measured on crafted PDF/A-1b files: an
// integer passes 6.7.3 against its decimal digits, a real against its Java
// double spelling ("5.0", "0.5"), and a name against itself with its slash and
// escapes ("/T", "/A#20B"). A stream, a dictionary, an array and a boolean
// render as "stream(size = 10)", "dictionary(size = 1)", "[T]" and an object
// hash, which litho treats as matching no XMP value: no producer writes such
// a property, and a stream stands in for no title. A null value, and a
// reference to an object the file does not define, which ISO 32000-1, 7.3.10
// reads as null, pass every test as an absent entry does. So does a
// /CreationDate or /ModDate that holds no string, whatever its type: the
// caller skips it (see tests 1 and 8).
//
// # Corpus evidence
//
//   - verapdf PDF_A-1b__veraPDF_test_suite_6-1-5-t01-fail-j.pdf: its /Title is
//     a reference to a font program, and veraPDF fails 6.7.3 test 2 against
//     its dc:title and against an empty one alike. litho read the stream as an
//     empty /Title and passed the empty dc:title.
//   - pdfjs issue18030.pdf: its /CreationDate and /ModDate are booleans, which
//     veraPDF passes against its empty xmp:CreateDate and xmp:ModifyDate.
//   - All corpora: those two and verapdf
//     PDF_A-1b__veraPDF_test_suite_6-1-5-t02-pass-d.pdf, whose /Title is null,
//     are the only files with an /Info entry of 6.7.3 that holds no string.
func xmpInfoEntryValue(ctx context.Context, doc *document.Document, infoDict ast.PdfDict, key string) xmpInfoEntry {
	valObj, ok := infoDict[ast.PdfName(key)]
	if !ok {
		return xmpInfoEntry{}
	}
	resolved, err := document.ResolveObject(ctx, doc, valObj)
	if err != nil {
		doc.Logger.Debug("compliance.xmp: Info entry does not resolve, reading it as null", "key", key, "error", err)
		return xmpInfoEntry{}
	}
	switch v := resolved.(type) {
	case nil, ast.PdfNull:
		return xmpInfoEntry{}
	case ast.PdfString:
		// Dates are left to their own comparison.
		if key == "CreationDate" || key == "ModDate" {
			return xmpInfoEntry{present: true, text: document.DecodePdfString(v), comparable: true, isString: true}
		}
		text, control := XMPInfoText(v)
		if control {
			return xmpInfoEntry{present: true, text: text + " (holds a control character)", isString: true}
		}
		return xmpInfoEntry{present: true, text: text, comparable: true, isString: true}
	case ast.PdfInt:
		return xmpInfoEntry{present: true, text: strconv.FormatInt(int64(v), 10), comparable: true}
	case ast.PdfReal:
		return xmpInfoEntry{present: true, text: javaDoubleString(float64(v)), comparable: true}
	case ast.PdfName:
		return xmpInfoEntry{present: true, text: escapedPdfName(v), comparable: true}
	case ast.PdfStream, *ast.PdfStream:
		return xmpInfoEntry{present: true, text: "(stream)"}
	case ast.PdfDict:
		return xmpInfoEntry{present: true, text: "(dictionary)"}
	case ast.PdfArray:
		return xmpInfoEntry{present: true, text: "(array)"}
	case ast.PdfBool:
		return xmpInfoEntry{present: true, text: "(boolean)"}
	default:
		return xmpInfoEntry{present: true, text: fmt.Sprintf("(%T)", resolved)}
	}
}

// XMPInfoText returns the text a document information text string s holds as
// veraPDF compares it with its XMP analogue under ISO 19005-1, 6.7.3, and
// whether that text holds a control character, which no XMP value equals.
//
// veraPDF drops one trailing NUL, the terminator a C string carries, and reads
// every other byte PDFDocEncoding leaves undefined (ISO 32000-1, Table D.2) as
// the control character it is, where [document.DecodePdfString] drops it. A
// packet cannot hold a control character: XMPCore reads one, raw or
// referenced, as a space (see [xmpFixControlChars]). Measured on veraPDF
// 1.30.2 with crafted PDF/A-1b files: "ab" followed by one NUL equals an
// analogue of "ab", in PDFDocEncoding and in UTF-16BE alike, and two trailing
// NULs, a leading or a middle one, or a trailing 0x03 equal none.
//
// # Corpus evidence
//
//   - govdocs thread_400_400906.pdf: its /Title, /Author and /Creator each end
//     in one NUL, and veraPDF passes them against analogues without it.
func XMPInfoText(s ast.PdfString) (string, bool) {
	bom := len(s) >= 2 && (s[0] == 0xFE && s[1] == 0xFF || s[0] == 0xFF && s[1] == 0xFE) ||
		strings.HasPrefix(string(s), "\xEF\xBB\xBF")
	if !bom && len(s) > 0 && s[len(s)-1] == 0 {
		s = s[:len(s)-1]
	}
	text := document.DecodePdfString(s)
	if bom {
		text = strings.TrimSuffix(text, "\x00")
	}
	return text, document.ContainsUndefinedPDFDocBytes(s) || strings.ContainsFunc(text, XMPControlChar)
}

// javaDoubleString spells f as Java's Double.toString does, which is how
// veraPDF renders a real: at least one digit after the point, and scientific
// notation ("1.0E7") outside [10^-3, 10^7).
func javaDoubleString(f float64) string {
	if abs := math.Abs(f); f == 0 || (abs >= 1e-3 && abs < 1e7) {
		s := strconv.FormatFloat(f, 'f', -1, 64)
		if !strings.Contains(s, ".") {
			s += ".0"
		}
		return s
	}
	mantissa, exponent, _ := strings.Cut(strconv.FormatFloat(f, 'E', -1, 64), "E")
	if !strings.Contains(mantissa, ".") {
		mantissa += ".0"
	}
	exp, err := strconv.Atoi(exponent)
	if err != nil {
		return mantissa + "E" + exponent
	}
	return mantissa + "E" + strconv.Itoa(exp)
}

// escapedPdfName spells name as it is written in a file, slash included, with
// the #XX escape ISO 32000-1, 7.3.5 requires for a byte outside the regular
// printable characters.
func escapedPdfName(name ast.PdfName) string {
	var sb strings.Builder
	sb.WriteByte('/')
	for i := 0; i < len(name); i++ {
		b := name[i]
		if b < '!' || b > '~' || strings.IndexByte("#()<>[]{}/%", b) >= 0 {
			fmt.Fprintf(&sb, "#%02X", b)
			continue
		}
		sb.WriteByte(b)
	}
	return sb.String()
}

// xmpContainerTypedProperties are the §6.7.3 XMP analogues whose XMP type is an
// RDF container rather than a simple value, mapped to the containers that carry
// them. dc:title and dc:description are language alternatives, so only an
// rdf:Alt answers the lookup. dc:creator is an ordered array of names: veraPDF
// reaches it through either ordered container, accepting the rdf:Alt that the
// XMP Specification does not prescribe for it and rejecting only the unordered
// rdf:Bag. litho follows that leniency rather than demanding the rdf:Seq of
// XMP Specification Part 1 §8.4, because a stricter reading reports a mismatch
// on files veraPDF passes.
//
// A value written as an attribute or as a plain element carries no container at
// all and so answers no lookup either. An rdf:Alt answers whether or not its
// entry carries xml:lang="x-default".
//
// # Corpus evidence
//
//   - pdfjs issue4706: a nine-cell matrix built from it, holding the text
//     equal to the Info entry throughout, measured the table. A dc:title or
//     dc:description in an rdf:Seq or rdf:Bag reports 6.7.3 t2 or t4, and a
//     dc:creator in an rdf:Bag reports t3, while every rdf:Alt passes whether
//     or not its entry carries xml:lang="x-default".
var xmpContainerTypedProperties = map[string]map[string]bool{
	"dc:title":       {"Alt": true},
	"dc:creator":     {"Alt": true, "Seq": true},
	"dc:description": {"Alt": true},
}

// xmpSyncResult holds the parsed XMP values and container entry counts.
type xmpSyncResult struct {
	values map[string]string // Property key → first value
	// entryCounts holds, per container property, how many rdf:li items its
	// container holds, an empty item included: veraPDF's XMPCreatorSize.
	entryCounts map[string]int
	// present records every property the packet declares, whether or not it
	// carries a value. §6.7.3 compares an Info entry against its XMP analogue,
	// and an empty property that IS declared compares equal to an empty Info
	// entry, while an undeclared one does not. values alone cannot tell those
	// apart: a property with no character data leaves no entry there.
	present map[string]bool
}

// xmpParseForSync extracts key XMP property values for DocInfo comparison.
// It handles both inline attribute values and rdf:Alt/rdf:Seq container
// values. For Alt containers, the x-default language entry is preferred;
// if absent, the first entry is used. For Seq containers, the first entry
// is used. Entry counts are tracked for every container.
//
// An item is the text of one rdf:li, empty or not, as XMPCore reads it: an
// empty item is the value "" and counts, and a container-typed property whose
// container holds no item at all has no value, which veraPDF reads as null
// (XMPTitle, XMPCreator and XMPDescription), measured on crafted PDF/A-1b
// files against veraPDF 1.30.2.
//
// # Corpus evidence
//
//   - pdfjs issue20453: writes dc:title with no xmlns:dc binding, and veraPDF
//     reports the title as absent for exactly that reason.
func xmpParseForSync(data []byte) *xmpSyncResult {
	result := make(map[string]string)
	entryCounts := make(map[string]int)
	present := make(map[string]bool)
	// containerKind records which RDF container carried each property's value,
	// so a container-typed property can be held to the ones that answer its
	// lookup (see xmpContainerTypedProperties).
	containerKind := make(map[string]string)
	decoder := xml.NewDecoder(bytes.NewReader(data))
	decoder.Strict = false

	var propNS, propLocal string
	var inAlt, inSeqOrBag, inLI bool
	var liLang string // xml:lang attribute on current rdf:li
	// liText accumulates the character data of the current rdf:li item.
	var liText strings.Builder
	depth := 0
	inDesc := false
	// descDepth counts nested rdf:Description elements; only the outermost
	// starts a property scope.
	descDepth := 0

	// simpleRaw accumulates the raw character data of a depth-1 simple
	// property. XMP preserves element text verbatim (whitespace included),
	// and §6.7.3 compares that un-trimmed value against the Info dict:
	// a pretty-printed "\n   " pdf:Keywords is NOT equivalent to an empty
	// /Keywords (§6.7.3 t5). Trimming here would hide that class.
	var simpleRaw strings.Builder
	simpleHasChild := false

	// altDefaults tracks x-default values from rdf:Alt containers so they
	// can override any earlier first-entry value.
	altDefaults := make(map[string]string)
	// altFirst tracks the first rdf:li value in Alt containers as fallback.
	altFirst := make(map[string]string)

	// nsToPrefix maps namespace URIs to the shorthand prefixes used in sync keys.
	nsToPrefix := map[string]string{
		"http://purl.org/dc/elements/1.1/":   "dc",
		"http://ns.adobe.com/xap/1.0/":       "xmp",
		"http://ns.adobe.com/pdf/1.3/":       "pdf",
		"http://ns.adobe.com/xap/1.0/mm/":    "xmpMM",
		"http://ns.adobe.com/photoshop/1.0/": "photoshop",
	}

	makeKey := func(ns, local string) string {
		if prefix, ok := nsToPrefix[ns]; ok {
			return prefix + ":" + local
		}
		// An unbound prefix must not masquerade as the namespace it resembles.
		// The decoder runs non-strict, so a document that writes dc:title while
		// declaring no xmlns:dc yields the bare prefix "dc" as the namespace,
		// which would collide with the canonical key built from the Dublin Core
		// URI. Keys built from anything that is not a URI are namespaced apart,
		// as veraPDF reports such a title absent.
		if !strings.Contains(ns, ":") {
			return "?" + ns + ":" + local
		}
		return ns + ":" + local
	}

	for {
		tok, err := decoder.Token()
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if t.Name.Space == xmpRDFNamespace && t.Name.Local == "Description" {
				// XMP allows an rdf:Description as a structured property value,
				// nested inside a container (dc:date/rdf:Seq/rdf:li in the
				// wild). Only the outermost one starts a property scope:
				// resetting depth for a nested one loses the depth of every
				// property that follows it in the outer Description, so those
				// properties stop being recognised at all.
				descDepth++
				if descDepth > 1 {
					depth++
					continue
				}
				inDesc = true
				depth = 0
				for _, attr := range t.Attr {
					if attr.Name.Space != "" &&
						attr.Name.Space != "xmlns" &&
						attr.Name.Space != xmpRDFNamespace &&
						attr.Name.Space != "http://www.w3.org/XML/1998/namespace" {
						key := makeKey(attr.Name.Space, attr.Name.Local)
						result[key] = attr.Value
						present[key] = true
					}
				}
				continue
			}
			if inDesc {
				depth++
				if depth == 1 && t.Name.Space != "" && t.Name.Space != xmpRDFNamespace {
					propNS = t.Name.Space
					propLocal = t.Name.Local
					present[makeKey(propNS, propLocal)] = true
					simpleRaw.Reset()
					simpleHasChild = false
				}
				if depth == 2 {
					simpleHasChild = true
				}
				if depth == 2 && t.Name.Space == xmpRDFNamespace {
					switch t.Name.Local {
					case "Alt":
						inAlt = true
						containerKind[makeKey(propNS, propLocal)] = t.Name.Local
					case "Seq", "Bag":
						inSeqOrBag = true
						containerKind[makeKey(propNS, propLocal)] = t.Name.Local
					}
				}
				if depth == 3 && (inAlt || inSeqOrBag) && t.Name.Space == xmpRDFNamespace && t.Name.Local == "li" {
					inLI = true
					liText.Reset()
					entryCounts[makeKey(propNS, propLocal)]++
					// Extract xml:lang attribute for Alt container preference.
					liLang = ""
					for _, attr := range t.Attr {
						if attr.Name.Local == "lang" &&
							(attr.Name.Space == "http://www.w3.org/XML/1998/namespace" || attr.Name.Space == "xml") {
							liLang = attr.Value
						}
					}
				}
			}
		case xml.CharData:
			if !inDesc {
				continue
			}
			if depth == 1 && propNS != "" {
				simpleRaw.Write(t)
			}
			// rdf:li text is significant verbatim, whitespace included: under
			// §6.7.3 /Author=" x " is non-equivalent to a trimmed dc:creator
			// "x" yet equivalent to a spaced dc:creator " x " (§6.7.3 t3), and
			// a whitespace-only item is the value of a title of " ". Trimming
			// would erase whitespace the sync fixer deliberately writes to
			// match /Author, making litho unable to see its own fix.
			if inLI && depth == 3 {
				liText.Write(t)
			}
		case xml.EndElement:
			if t.Name.Space == xmpRDFNamespace && t.Name.Local == "Description" {
				if descDepth > 1 {
					descDepth--
					depth--
					continue
				}
				descDepth = 0
				inDesc = false
				depth = 0
				propNS = ""
				propLocal = ""
				inAlt = false
				inSeqOrBag = false
				inLI = false
				liLang = ""
			} else if inDesc {
				if inLI && depth == 3 && t.Name.Space == xmpRDFNamespace && t.Name.Local == "li" {
					key := makeKey(propNS, propLocal)
					raw := liText.String()
					if inAlt {
						// For Alt containers, track x-default and first entries separately.
						if liLang == "x-default" {
							altDefaults[key] = raw
						}
						if _, exists := altFirst[key]; !exists {
							altFirst[key] = raw
						}
					} else if _, exists := result[key]; !exists {
						// Seq/Bag: take the first entry.
						result[key] = raw
					}
					inLI = false
					liLang = ""
				}
				if depth == 2 && t.Name.Space == xmpRDFNamespace {
					switch t.Name.Local {
					case "Alt":
						inAlt = false
					case "Seq", "Bag":
						inSeqOrBag = false
					}
				}
				if depth == 1 {
					if propNS != "" && !simpleHasChild {
						result[makeKey(propNS, propLocal)] = simpleRaw.String()
					}
					propNS = ""
					propLocal = ""
				}
				depth--
			}
		}
	}

	// Merge Alt container values: prefer x-default, fall back to first entry.
	maps.Copy(result, altDefaults)
	for key, val := range altFirst {
		if _, exists := result[key]; !exists {
			result[key] = val
		}
	}

	// A container-typed property carried by no container, or by one that does
	// not answer its lookup, or by one holding no item, leaves the Info entry
	// nothing to match. Drop it entirely rather than leaving a value that would
	// compare equal.
	for key, carriers := range xmpContainerTypedProperties {
		if !carriers[containerKind[key]] || entryCounts[key] == 0 {
			delete(result, key)
			delete(present, key)
		}
	}

	// Pure-data helper (no *document.Document in scope): use slog.
	slog.Debug("compliance.xmp: sync parsing complete", "values", len(result))
	return &xmpSyncResult{values: result, entryCounts: entryCounts, present: present}
}

// xmpNormalizePDFDate converts a PDF date string (D:YYYYMMDDHHmmSS+HH'mm')
// to ISO 8601 format for comparison with XMP dates.
func xmpNormalizePDFDate(pdfDate string) string {
	s := strings.TrimPrefix(pdfDate, "D:")
	if len(s) < 4 {
		return pdfDate
	}

	year := s[:4]
	s = s[4:]

	get2 := func(def string) string {
		if len(s) < 2 {
			return def
		}
		val := s[:2]
		s = s[2:]
		return val
	}

	month := get2("01")
	day := get2("01")
	hour := get2("00")
	min := get2("00")
	sec := get2("00")

	tz := "" // No timezone means "relationship to UT is unknown" per PDF spec.
	s = strings.TrimSpace(s)
	if len(s) > 0 {
		switch s[0] {
		case 'Z':
			tz = "Z"
		case '+', '-':
			sign := string(s[0])
			s = s[1:]
			tzH := "00"
			tzM := "00"
			if len(s) >= 2 {
				tzH = s[:2]
				s = s[2:]
			}
			s = strings.TrimPrefix(s, "'")
			if len(s) >= 2 {
				tzM = s[:2]
			}
			tz = sign + tzH + ":" + tzM
		}
	}

	return year + "-" + month + "-" + day + "T" + hour + ":" + min + ":" + sec + tz
}

// xmpDateHasTimezone reports whether an ISO 8601 datetime carries a timezone
// designator (Z or a numeric offset) after its time component.
func xmpDateHasTimezone(s string) bool {
	tIdx := strings.LastIndex(s, "T")
	if tIdx < 0 {
		return false
	}
	timePart := s[tIdx+1:]
	return strings.ContainsAny(timePart, "Z+-")
}

// xmpStripTimezone removes the timezone designator (Z or numeric offset) from an
// ISO 8601 datetime, leaving the wall-clock value for zone-agnostic comparison.
func xmpStripTimezone(s string) string {
	tIdx := strings.LastIndex(s, "T")
	if tIdx < 0 {
		return s
	}
	timePart := s[tIdx+1:]
	for _, tz := range []string{"Z", "+", "-"} {
		if idx := strings.Index(timePart, tz); idx >= 0 {
			timePart = timePart[:idx]
			break
		}
	}
	return s[:tIdx+1] + timePart
}

// xmpDateInstant converts a normalized ISO 8601 datetime carrying an explicit
// timezone into a canonical UTC form, so two dates naming the same instant in
// different zones compare equal. §6.7.3 asks whether the Info entry and its XMP
// analogue are EQUIVALENT, not whether they are spelled alike: veraPDF treats
// "2022-04-06T20:15:41+02:00" and "2022-04-06T13:15:41-05:00" as equivalent,
// and both as equivalent to "2022-04-06T18:15:41Z". It reports false when the
// string cannot be parsed, leaving the caller on its literal comparison.
func xmpDateInstant(s string) (string, bool) {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return "", false
	}
	// Format with sub-second precision: RFC 3339 alone drops it, so
	// "07:42:46.729Z" and "07:42:46Z" collapsed to one string and a pair
	// 729 ms apart compared equal. veraPDF reports them as not equivalent.
	// RFC3339Nano omits trailing zeros, so ".000" still equals a value
	// carrying no fraction at all, which is the same instant.
	return t.UTC().Format(time.RFC3339Nano), true
}

// xmpNormalizeISO8601 canonicalizes an ISO 8601 date string for comparison.
// It normalizes +00:00 and -00:00 to Z (all represent UTC), pads HH:MM to
// HH:MM:SS, but preserves the absence of timezone when none is specified.
func xmpNormalizeISO8601(s string) string {
	if !strings.Contains(s, "T") {
		return s
	}

	// An offset written without minutes ("+03") is not RFC 3339, so the instant
	// comparison cannot parse it, and the caller falls back to comparing the two
	// spellings literally: a date that names the same instant is then reported as
	// a mismatch. veraPDF parses the short form and compares instants, measured
	// by a date in that form naming a DIFFERENT instant, which it does report as
	// a violation rather than passing vacuously. Expand it to the full form.
	if n := len(s); n >= 3 {
		if c := s[n-3]; (c == '+' || c == '-') &&
			s[n-2] >= '0' && s[n-2] <= '9' && s[n-1] >= '0' && s[n-1] <= '9' {
			s += ":00"
		}
	}

	// Normalize explicit UTC offsets (+00:00 / -00:00) to Z.
	if before, ok := strings.CutSuffix(s, "+00:00"); ok {
		s = before + "Z"
	} else if before, ok := strings.CutSuffix(s, "-00:00"); ok {
		s = before + "Z"
	}
	// Do NOT append Z when no timezone is present. An absent timezone
	// means "unknown" and must not compare equal to explicit UTC.

	tIdx := strings.LastIndex(s, "T")
	timePart := s[tIdx+1:]
	tzSuffix := ""
	for _, tz := range []string{"Z", "+", "-"} {
		if idx := strings.Index(timePart, tz); idx >= 0 {
			tzSuffix = timePart[idx:]
			timePart = timePart[:idx]
			break
		}
	}

	if strings.Count(timePart, ":") == 1 {
		timePart += ":00"
	}

	return s[:tIdx+1] + timePart + tzSuffix
}
