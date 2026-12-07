package compliance

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/core/ast"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/core/document"
)

// checkDocumentGroup validates document-level properties for PDF/A:
//   - PDF/A-1: /OCProperties forbidden. The version NUMBER is deliberately not
//     checked: §6.1.2 governs the header's FORMAT, not its value, so a part-1
//     file declaring a later version is not a violation here. See
//     [checkVersionPart1], which says so and returns nothing.
//   - PDF/A-4: the catalog /Version entry, WHEN PRESENT, must be 2.n. An
//     absent entry conforms, because [checkVersionPart4] defers to §6.1.2 for
//     the header rather than falling back to it.
//   - PDF/A parts 2+/4: /AlternatePresentations forbidden in /Names,
//     /Requirements key forbidden in catalog.
//   - PDF/A parts 2+/4: /OCProperties must have /AS array if /OCGs present;
//     OC config dicts require unique /Name and complete /Order.
//   - PDF/A-4: /Info dict restrictions, /Perms dict restrictions.
func checkDocumentGroup(ctx context.Context, vctx *validationCtx) []Violation {
	doc, catalog, profile := vctx.doc, vctx.catalog, vctx.profile
	part := vctx.part

	doc.Logger.Debug("compliance.document: starting document checks",
		"profile", profile, "part", part)

	// A PDF/UA profile has no PDF/A part, and no PDF/UA list registers this
	// group (see [pdfuaCheckGroups]).
	if part == 0 {
		return nil
	}

	var results []Violation

	if part == 1 {
		results = append(results, checkVersionPart1(doc, catalog)...)
		results = append(results, checkForbiddenOCProperties(catalog)...)
	}

	if part == 4 {
		results = append(results, checkVersionPart4(catalog)...)
	}

	if part >= 2 {
		results = append(results, checkAlternatePresentations(ctx, doc, catalog, part)...)
		results = append(results, checkRequirementsKey(ctx, doc, catalog, part)...)
		results = append(results, checkNeedsRenderingKey(catalog, part)...)
	}

	if part >= 2 {
		results = append(results, checkOCGUsageApplication(ctx, doc, catalog, part)...)
	}

	if part >= 2 {
		results = append(results, checkOCConfigNamesPDFA(ctx, doc, catalog, part)...)
		results = append(results, checkOCGOrderCompleteness(ctx, doc, catalog, part)...)
	}

	if part == 4 {
		results = append(results, checkInfoDictPart4(ctx, doc, catalog)...)
	}

	if part >= 2 {
		results = append(results, checkPermissionsDict(ctx, doc, catalog, part)...)
	}

	// §6.10 t2 (parts 2/3) / §6.11 t2 (part 4): PresSteps forbidden.
	if part >= 2 {
		results = append(results, checkPresSteps(ctx, doc, catalog, part)...)
	}

	// §6.9 t1: embedded file stream /Subtype MIME type.
	if part == 4 {
		results = append(results, checkEmbeddedFileMIME(ctx, doc, catalog)...)
	}

	doc.Logger.Debug("compliance.document: document checks complete", "violations", len(results))
	return results
}

// checkVersionPart1 validates that the PDF header format is correct for PDF/A-1.
// Per §6.1.2, the rule checks that the header is `%PDF-x.y` format, NOT the
// version number value.
func checkVersionPart1(_ *document.Document, _ ast.PdfDict) []Violation {
	// The header format is validated at parse time by the lexer.
	// §6.1.2 does not restrict the version number for PDF/A-1.
	return nil
}

// checkVersionPart4 validates the PDF/A-4 catalog /Version key (§6.1.12).
// The rule constrains ONLY the catalog /Version entry when present: veraPDF
// tests `Version == null || /^2\.[0-9]$/`. An absent /Version conforms, because
// the file-header version is governed separately by §6.1.2 t1 (which requires
// the header to be %PDF-2.n). Falling back to the header here would fire §6.1.12
// on every non-2.0 header, duplicating §6.1.2 under the wrong clause.
func checkVersionPart4(catalog ast.PdfDict) []Violation {
	version := catalogVersion(catalog)
	if version == "" {
		return nil
	}

	// Must be exactly "2.n" (3 characters) where n is a digit.
	if len(version) == 3 && version[0] == '2' && version[1] == '.' && version[2] >= '0' && version[2] <= '9' {
		return nil
	}

	return failf(Rule_19005_4_6_1_12_t01, "PDF version %s is not 2.0", version)
}

// catalogVersion extracts the /Version name from the catalog dictionary.
//
// The name holds the bytes it stands for: the lexer already expanded its #XX
// escapes (ISO 32000-1, 7.3.5), so /#32#2E#30 reads "2.0" here. Expanding them
// a second time misread a name whose bytes spell an escape: /#2332#2E0 stands
// for "#32.0", which is no 2.n version, and read "2.0". veraPDF 1.30 fails
// ISO 19005-4, 6.1.12 t1 on it and passes /2#2E0.
func catalogVersion(catalog ast.PdfDict) string {
	vObj, ok := catalog["Version"]
	if !ok {
		return ""
	}
	if name, ok := vObj.(ast.PdfName); ok {
		return string(name)
	}
	return ""
}

// checkAlternatePresentations validates that /AlternatePresentations is not
// present in the /Names dictionary (parts 2+/4).
func checkAlternatePresentations(ctx context.Context, doc *document.Document, catalog ast.PdfDict, part int) []Violation {
	namesObj, ok := catalog["Names"]
	if !ok {
		return nil
	}

	namesDict, err := document.ResolveDict(ctx, doc, namesObj)
	if err != nil || namesDict == nil {
		doc.Logger.Debug("compliance.document: cannot resolve /Names dict", "error", err)
		return nil
	}

	// An entry that resolves to null is absent (ISO 32000-1, 7.3.7 and 7.3.10):
	// veraPDF reports neither a null nor a reference to a null object. Measured.
	if nonNullKeyPresent(ctx, doc, namesDict, "AlternatePresentations") {
		rule := alternatePresentationsRule(part)
		return fail(rule, "AlternatePresentations key present in Names dictionary")
	}

	return nil
}

// checkRequirementsKey validates that the /Requirements key is not present in
// the document catalog (parts 2+/4).
func checkRequirementsKey(ctx context.Context, doc *document.Document, catalog ast.PdfDict, part int) []Violation {
	// An entry that resolves to null is absent (ISO 32000-1, 7.3.7 and 7.3.10),
	// as veraPDF reads it. Measured.
	if nonNullKeyPresent(ctx, doc, catalog, "Requirements") {
		rule := requirementsRule(part)
		return fail(rule, "Requirements key present in document catalog")
	}

	return nil
}

// checkNeedsRenderingKey validates that the catalog does not contain the
// forbidden /NeedsRendering key (ISO 19005-2/3/4 §6.4.2).
func checkNeedsRenderingKey(catalog ast.PdfDict, part int) []Violation {
	// veraPDF reads the key with knownKey: a direct null is absent
	// (ISO 32000-1, 7.3.7), a reference counts. Measured.
	if knownKey(catalog, "NeedsRendering") {
		return fail(needsRenderingRule(part), "NeedsRendering key present in document catalog")
	}

	return nil
}

// checkOCGUsageApplication validates that no optional-content configuration
// dictionary carries an /AS (usage application) array. ISO 19005-2/3 §6.9 t4
// requires /AS to be absent: a usage-application array would let viewers toggle
// content visibility automatically, which PDF/A forbids. PDF/A-4 drops the rule
// (ISO 19005-4 §6.10 has no AS test), so [ocgASRule] returns a zero Rule there.
func checkOCGUsageApplication(ctx context.Context, doc *document.Document, catalog ast.PdfDict, part int) []Violation {
	rule := ocgASRule(part)
	if rule.Specification == "" {
		return nil
	}

	ocProps, err := document.ResolveDict(ctx, doc, catalog["OCProperties"])
	if err != nil || ocProps == nil {
		return nil
	}

	var results []Violation
	checkConfig := func(cfg ast.PdfDict, label string) {
		if cfg == nil {
			return
		}
		if _, hasAS := cfg["AS"]; hasAS {
			results = append(results, fail(rule,
				fmt.Sprintf("optional content %s dictionary contains forbidden /AS array", label))...)
		}
	}

	// The default configuration (/D) and every alternate configuration
	// (/Configs) is an OC configuration dictionary subject to the rule.
	if dDict, err := document.ResolveDict(ctx, doc, ocProps["D"]); err == nil {
		checkConfig(dDict, "default config (D)")
	}
	if configs, err := document.ResolveArray(ctx, doc, ocProps["Configs"]); err == nil {
		for i, cfgObj := range configs {
			if ctx.Err() != nil {
				break
			}
			cfg, _ := document.ResolveDict(ctx, doc, cfgObj)
			checkConfig(cfg, fmt.Sprintf("config %d", i))
		}
	}

	return results
}

// checkInfoDictPart4 validates Info dict restrictions for PDF/A-4:
//   - /Info key forbidden in trailer unless /PieceInfo exists in catalog.
//   - If /Info exists, only /ModDate key allowed.
//
// This is the only site that states ISO 19005-4, 6.1.3 t4 and t5. Both tests
// are once-per-document (veraPDF objects CosDocument and CosInfo), so a second
// reporter states them twice.
func checkInfoDictPart4(ctx context.Context, doc *document.Document, catalog ast.PdfDict) []Violation {
	trailer := doc.Index.Trailer
	if trailer == nil {
		return nil
	}

	infoObj, hasInfo := trailer["Info"]
	if !hasInfo {
		return nil
	}

	var results []Violation

	// t04: /Info is forbidden in the trailer unless /PieceInfo exists in the
	// catalog (§6.1.3 t4: `containsPieceInfo || !containsInfo`).
	if _, hasPieceInfo := catalog["PieceInfo"]; !hasPieceInfo {
		results = append(results, fail(Rule_19005_4_6_1_3_t04, "Info key present in trailer but PieceInfo not in catalog")...)
	}

	// t05: an /Info dict, when present, may contain ONLY /ModDate (§6.1.3 t5:
	// `size == 1 && ModDate != null`). This is independent of the t04
	// PieceInfo condition, so it is checked even when t04 fires. Use
	// ResolveDict to handle indirect references.
	infoDict, err := document.ResolveDict(ctx, doc, infoObj)
	if err != nil {
		doc.Logger.Debug("compliance.document: cannot resolve Info dict", "error", err)
		return results
	}
	if infoDict != nil {
		_, hasModDate := infoDict["ModDate"]
		if len(infoDict) != 1 || !hasModDate {
			var badKeys []string
			for key := range infoDict {
				if key != "ModDate" {
					badKeys = append(badKeys, string(key))
				}
			}
			slices.Sort(badKeys) // deterministic message order
			detail := "only ModDate allowed"
			if !hasModDate {
				detail = "missing required ModDate; only ModDate allowed"
			}
			results = append(results, failf(Rule_19005_4_6_1_3_t05,
				"Info dictionary contains keys [%s] (%s)", strings.Join(badKeys, ", "), detail)...)
		}
	}

	return results
}

// checkPermissionsDict validates that the /Perms dict only contains /UR3 and
// /DocMDP keys (parts 2+/4).
func checkPermissionsDict(ctx context.Context, doc *document.Document, catalog ast.PdfDict, part int) []Violation {
	permsObj, ok := catalog["Perms"]
	if !ok {
		return nil
	}

	permsDict, err := document.ResolveDict(ctx, doc, permsObj)
	if err != nil || permsDict == nil {
		doc.Logger.Debug("compliance.document: cannot resolve /Perms dict", "error", err)
		return nil
	}

	var badKeys []string
	for key := range permsDict {
		if key != "UR3" && key != "DocMDP" {
			badKeys = append(badKeys, string(key))
		}
	}
	slices.Sort(badKeys) // deterministic message order

	if len(badKeys) > 0 {
		rule := permsDictRule(part)
		return failf(rule,
			"Perms dictionary contains keys [%s] other than UR3 and DocMDP",
			strings.Join(badKeys, ", "))
	}

	return nil
}

func alternatePresentationsRule(part int) Rule {
	return ruleByPart(part, Rule{}, Rule_19005_2_6_10_t01, Rule_19005_3_6_10_t01, Rule_19005_4_6_11_t01)
}

func requirementsRule(part int) Rule {
	return ruleByPart(part, Rule{}, Rule_19005_2_6_11_t01, Rule_19005_3_6_11_t01, Rule_19005_4_6_12_t01)
}

func needsRenderingRule(part int) Rule {
	return ruleByPart(part, Rule{}, Rule_19005_2_6_4_2_t02, Rule_19005_3_6_4_2_t02, Rule_19005_4_6_4_2_t02)
}

func ocgASRule(part int) Rule {
	// The "/AS forbidden in an OC config dict" rule (parts 2/3 only; PDF/A-4's
	// 6.10 has no AS test, so part 4 returns a zero Rule).
	return ruleByPart(part, Rule{}, Rule_19005_2_6_9_t04, Rule_19005_3_6_9_t04, Rule{})
}

func permsDictRule(part int) Rule {
	return ruleByPart(part, Rule{}, Rule_19005_2_6_1_12_t01, Rule_19005_3_6_1_12_t01, Rule_19005_4_6_1_11_t01)
}

// checkForbiddenOCProperties validates ISO 19005-1 §6.1.13 t1: a PDF/A-1
// document catalog shall not contain the OCProperties key. Optional content is
// not permitted in PDF/A-1, and the catalog /OCProperties entry is the canonical
// indicator that a document declares optional content, so its presence alone is
// the conformance signal.
func checkForbiddenOCProperties(catalog ast.PdfDict) []Violation {
	// A direct null is absent (ISO 32000-1, 7.3.7), a reference counts, as
	// veraPDF's knownKey reads it. Measured.
	if knownKey(catalog, "OCProperties") {
		return fail(Rule_19005_1_6_1_13_t01, "catalog contains /OCProperties (optional content forbidden in PDF/A-1)")
	}
	return nil
}

// ocConfigNamePDFARule selects the OC-configuration /Name presence rule by part:
// ISO 19005-2/3 §6.9 t1 and ISO 19005-4 §6.10 t1.
func ocConfigNamePDFARule(part int) Rule {
	return ruleByPart(part, Rule{}, Rule_19005_2_6_9_t01, Rule_19005_3_6_9_t01, Rule_19005_4_6_10_t01)
}

// ocConfigNameUniquePDFARule selects the OC-configuration /Name uniqueness rule
// by part: ISO 19005-2/3 §6.9 t2 and ISO 19005-4 §6.10 t2.
func ocConfigNameUniquePDFARule(part int) Rule {
	return ruleByPart(part, Rule{}, Rule_19005_2_6_9_t02, Rule_19005_3_6_9_t02, Rule_19005_4_6_10_t02)
}

// ocgOrderCompletePDFARule selects the OC-configuration /Order completeness rule
// by part: ISO 19005-2/3 §6.9 t3 and ISO 19005-4 §6.10 t3.
func ocgOrderCompletePDFARule(part int) Rule {
	return ruleByPart(part, Rule{}, Rule_19005_2_6_9_t03, Rule_19005_3_6_9_t03, Rule_19005_4_6_10_t03)
}

// checkOCConfigNamesPDFA validates that OC configuration dictionaries in
// /OCProperties carry a /Name entry whose value is unique (ISO 19005-2/3 §6.9
// t1/t2, ISO 19005-4 §6.10 t1/t2). PDF/A-2 and PDF/A-3 additionally require the
// name to be non-empty (§6.9 t1: Name != null && length > 0); PDF/A-4 requires
// only presence (§6.10 t1: Name != null).
func checkOCConfigNamesPDFA(ctx context.Context, doc *document.Document, catalog ast.PdfDict, part int) []Violation {
	ocPropsObj, ok := catalog["OCProperties"]
	if !ok {
		return nil
	}

	ocProps, err := document.ResolveDict(ctx, doc, ocPropsObj)
	if err != nil || ocProps == nil {
		return nil
	}

	var results []Violation
	var names []string

	inspect := func(cfg ast.PdfDict, format string, args ...any) {
		name := configName(ctx, doc, cfg)
		if !configNameValid(cfg, name, part) {
			results = append(results, failf(ocConfigNamePDFARule(part), format, args...)...)
			return
		}
		if name != "" {
			names = append(names, name)
		}
	}

	// Check default config (/D).
	if dObj, hasD := ocProps["D"]; hasD {
		if dConfig, err := document.ResolveDict(ctx, doc, dObj); err == nil && dConfig != nil {
			inspect(dConfig, "default config (D)")
		}
	}

	// Check /Configs array.
	if configsObj, hasConfigs := ocProps["Configs"]; hasConfigs {
		if configs, err := document.ResolveArray(ctx, doc, configsObj); err == nil {
			for i, cfgObj := range configs {
				if ctx.Err() != nil {
					return results
				}
				cfg, err := document.ResolveDict(ctx, doc, cfgObj)
				if err != nil || cfg == nil {
					continue
				}
				inspect(cfg, "config %d", i)
			}
		}
	}

	// Check uniqueness of names.
	seen := make(map[string]bool, len(names))
	for _, n := range names {
		if seen[n] {
			results = append(results, failf(ocConfigNameUniquePDFARule(part), "duplicate name %q", n)...)
		}
		seen[n] = true
	}

	return results
}

// configNameValid reports whether an OC configuration dictionary's /Name
// satisfies the part requirement: presence only for PDF/A-4 (§6.10 t1), or
// presence and non-empty for PDF/A-2/3 (§6.9 t1).
func configNameValid(cfg ast.PdfDict, name string, part int) bool {
	if part == 4 {
		return configHasName(cfg)
	}
	return name != ""
}

// configHasName returns true if the OC configuration dict has a /Name key.
func configHasName(cfg ast.PdfDict) bool {
	_, ok := cfg["Name"]
	return ok
}

// configName extracts the /Name value from an OC configuration dictionary.
// The value may be a PdfString (text string) or occasionally a PdfName.
// Returns "" for absent, empty, or unresolvable values.
func configName(ctx context.Context, doc *document.Document, cfg ast.PdfDict) string {
	nameObj, ok := cfg["Name"]
	if !ok {
		return ""
	}
	// Try as string first (most common). Accept empty strings.
	nameStr, err := document.ResolveString(ctx, doc, nameObj)
	if err == nil {
		return string(nameStr)
	}
	// Try as name (some PDF generators).
	nameVal, err := document.ResolveName(ctx, doc, nameObj)
	if err == nil && nameVal != "" {
		return string(nameVal)
	}
	return ""
}

// checkPresSteps validates that no page contains a /PresSteps entry:
// ISO 19005-2/3 §6.10 t2 and ISO 19005-4 §6.11 t2.
func checkPresSteps(ctx context.Context, doc *document.Document, catalog ast.PdfDict, part int) []Violation {
	pages := collectPages(ctx, doc, catalog)
	for i, page := range pages {
		// An entry that resolves to null is absent (ISO 32000-1, 7.3.7 and
		// 7.3.10), as veraPDF reads it. Measured.
		if nonNullKeyPresent(ctx, doc, page, "PresSteps") {
			return failf(presStepsRule(part), "page %d contains /PresSteps entry", i)
		}
	}
	return nil
}

// presStepsRule selects the forbidden-/PresSteps rule by part: ISO 19005-2/3
// §6.10 t2 and ISO 19005-4 §6.11 t2.
func presStepsRule(part int) Rule {
	return ruleByPart(part, Rule{}, Rule_19005_2_6_10_t02, Rule_19005_3_6_10_t02, Rule_19005_4_6_11_t02)
}

// checkEmbeddedFileMIME validates PDF/A-4 §6.9 t1: embedded file streams must
// have a valid /Subtype MIME type. Every /Type /Filespec object is examined via
// [collectFileSpecs], so a file specification reachable only through an
// intermediate /Kids node of the EmbeddedFiles name tree is not missed (a direct
// /Names read would skip it). This overlaps the PDF/A-3 §6.8 t1 check
// [checkEmbeddedSubtypeMIME]; consolidating the two is left to a reviewed change.
func checkEmbeddedFileMIME(ctx context.Context, doc *document.Document, catalog ast.PdfDict) []Violation {
	var results []Violation
	for _, fs := range collectFileSpecs(ctx, doc, catalog) {
		if !fs.hasEF {
			continue
		}
		efDict, err := document.ResolveDict(ctx, doc, fs.dict["EF"])
		if err != nil || efDict == nil {
			continue
		}
		// Check /F and /UF streams for /Subtype.
		for _, key := range []ast.PdfName{"F", "UF"} {
			streamObj, ok := efDict[key]
			if !ok {
				continue
			}
			stream, err := document.ResolveStream(ctx, doc, streamObj)
			if err != nil {
				doc.Logger.Debug("compliance.document: cannot resolve embedded file stream", "error", err)
				continue
			}
			if defect := embeddedSubtypeDefect(ctx, doc, stream.Dict); defect != "" {
				results = append(results, failf(Rule_19005_4_6_9_t01, "%s: embedded file %s", fs.label(), defect)...)
				break
			}
		}
	}
	return results
}

// checkOCGOrderCompleteness validates ISO 19005-2/3 §6.9 t3 and ISO 19005-4
// §6.10 t3: if an optional content configuration dictionary has an /Order
// key, the Order array must reference all OCGs in the document.
//
// The rule names any configuration dictionary, so the default /D and every
// /Configs entry are judged (ISO 32000-1, Table 100), and each failing
// configuration is reported once, as veraPDF reports one check per PDOCConfig.
// An /Order that is not an array is not judged: the clause tests what the
// Order array contains, and veraPDF ignores a non-array /Order the same way.
//
// # Corpus evidence
//
//   - litho complex_ua2.pdf: /Configs [ << /Order [ ] >> ], an incomplete
//     /Order a /D-only read never inspected; veraPDF reports it.
func checkOCGOrderCompleteness(ctx context.Context, doc *document.Document, catalog ast.PdfDict, part int) []Violation {
	ocProps, err := document.ResolveDict(ctx, doc, catalog["OCProperties"])
	if err != nil || ocProps == nil {
		return nil
	}
	ocgs := DocumentOCGs(ctx, doc, ocProps)
	if len(ocgs) == 0 {
		return nil
	}

	var results []Violation
	// An indirect configuration reached from /D and from /Configs is one
	// object, and veraPDF validates an object once however many paths reach
	// it.
	seen := make(map[int]bool)
	judge := func(cfgObj ast.PdfObject, label string) {
		if ref, isRef := cfgObj.(ast.PdfIndirectRef); isRef {
			if seen[ref.ObjectNum] {
				return
			}
			seen[ref.ObjectNum] = true
		}
		cfg, err := document.ResolveDict(ctx, doc, cfgObj)
		if err != nil || cfg == nil {
			return
		}
		// The missing set is sorted, so a file omitting several always names
		// the same one.
		if missing := OCGsMissingFromOrder(ctx, doc, cfg, ocgs); len(missing) > 0 {
			results = append(results, failf(ocgOrderCompletePDFARule(part),
				"%s: OCG object %d not referenced in Order array", label, missing[0].ObjectNum)...)
		}
	}

	if dObj, ok := ocProps["D"]; ok {
		judge(dObj, "default config (D)")
	}
	if configs, err := document.ResolveArray(ctx, doc, ocProps["Configs"]); err == nil {
		for i, cfgObj := range configs {
			if ctx.Err() != nil {
				return results
			}
			judge(cfgObj, fmt.Sprintf("config %d", i))
		}
	}
	return results
}

// DocumentOCGs returns the optional content groups an /OCProperties
// dictionary lists in /OCGs, sorted by object number and without repeats.
// ISO 32000-1, Table 100 makes /OCGs the array of every OCG in the document,
// and it is the set ISO 19005-2 §6.9 t3 and ISO 19005-4 §6.10 t3 require
// every /Order to reference. A direct entry has no object number for /Order
// to reference and is skipped.
func DocumentOCGs(ctx context.Context, doc *document.Document, ocProps ast.PdfDict) []ast.PdfIndirectRef {
	arr, err := document.ResolveArray(ctx, doc, ocProps["OCGs"])
	if err != nil {
		return nil
	}
	refs := make([]ast.PdfIndirectRef, 0, len(arr))
	for _, ocg := range arr {
		if ref, ok := ocg.(ast.PdfIndirectRef); ok {
			refs = append(refs, ref)
		}
	}
	slices.SortFunc(refs, func(a, b ast.PdfIndirectRef) int { return a.ObjectNum - b.ObjectNum })
	return slices.CompactFunc(refs, func(a, b ast.PdfIndirectRef) bool { return a.ObjectNum == b.ObjectNum })
}

// OCGsMissingFromOrder returns the OCGs of ocgs that the configuration's
// /Order array never references, in the order of ocgs. It returns none for a
// configuration without /Order, or whose /Order is not an array, since neither
// states the requirement, and none when the depth bound stopped the read of
// /Order, since a partial read cannot tell an omitted OCG from an unread one.
//
// [checkOCGOrderCompleteness] and the remediation that completes /Order both
// read this, so the repair adds exactly what the check reports missing.
func OCGsMissingFromOrder(ctx context.Context, doc *document.Document, cfg ast.PdfDict, ocgs []ast.PdfIndirectRef) []ast.PdfIndirectRef {
	orderObj, hasOrder := cfg["Order"]
	if !hasOrder {
		return nil
	}
	if _, err := document.ResolveArray(ctx, doc, orderObj); err != nil {
		return nil
	}

	// Collect OCG refs in the Order array (can be nested). A walk the depth
	// bound stopped read only part of /Order, and this clause asks whether
	// /Order names every OCG, which a partial read cannot answer: counting the
	// OCGs it never reached as unreferenced lets an anti-DoS bound fail a
	// conforming file. Abstain instead.
	orderOCGs := make(map[int]bool)
	if !collectOrderOCGRefs(ctx, doc, orderObj, orderOCGs, make(map[int]bool), 0) {
		return nil
	}

	var missing []ast.PdfIndirectRef
	for _, ref := range ocgs {
		if !orderOCGs[ref.ObjectNum] {
			missing = append(missing, ref)
		}
	}
	return missing
}

// maxOCGOrderDepth bounds recursion into the attacker-nested /Order array of
// an optional-content configuration. Anti-DoS guard, not spec-mandated: real
// /Order nesting is a handful of levels deep; 20 is far beyond that. Nesting
// past the bound makes the read incomplete rather than partial-but-trusted, and
// [checkOCGOrderCompleteness] abstains on an incomplete read: a cap on what
// litho reads must not decide what litho reports.
const maxOCGOrderDepth = 20

// collectOrderOCGRefs recursively collects OCG indirect refs from an Order
// array, reporting whether it read that array whole. A walk stopped by
// [maxOCGOrderDepth] reports false, and absence from a partial read is not
// evidence that the file omits an OCG.
//
// # Corpus evidence
//
//   - pdfjs cmykjpeg.pdf, issue11144_reduced.pdf, transparent.pdf: all write
//     /Order as "N 0 R", and litho reported an ISO 19005-2 §6.9 t3 violation
//     on each that veraPDF does not while it read the reference as an OCG.
func collectOrderOCGRefs(ctx context.Context, doc *document.Document, obj ast.PdfObject, result, visited map[int]bool, depth int) (complete bool) {
	if depth > maxOCGOrderDepth {
		return false
	}
	// An array first, resolving it: /Order is an array and its nested groupings
	// are arrays, and ISO 32000-1, 7.3.10 lets any of them be written
	// indirectly. Reading the reference as an OCG instead recorded the array's
	// own object number and never descended, so every OCG the file does list
	// looked absent.
	if arr, err := document.ResolveArray(ctx, doc, obj); err == nil {
		// Walk a grouping written indirectly once. ResolveObject's cycle guard
		// is per-resolution, so a grouping that names itself resolves afresh on
		// every frame and would otherwise spend the whole depth budget on one
		// cycle, truncating the read of an /Order that is in fact complete.
		// Marks persist because result is keyed on object number and is
		// path-independent: a grouping reached twice contributes the same OCGs
		// both times, so skipping the repeat loses nothing.
		if ref, isRef := obj.(ast.PdfIndirectRef); isRef {
			if visited[ref.ObjectNum] {
				return true
			}
			visited[ref.ObjectNum] = true
		}
		// Every element is walked even once one has truncated, so the collected
		// set stays as full as the bound allows.
		complete = true
		for _, item := range arr {
			if !collectOrderOCGRefs(ctx, doc, item, result, visited, depth+1) {
				complete = false
			}
		}
		return complete
	}
	// Anything else that is a reference is an OCG. A title string, which
	// ISO 32000-1, 8.11.4.5 allows as the first element of a nested grouping,
	// is neither and is ignored.
	if ref, ok := obj.(ast.PdfIndirectRef); ok {
		result[ref.ObjectNum] = true
	}
	return true
}
