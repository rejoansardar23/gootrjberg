package mutations

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"strconv"
	"strings"

	"golang.org/x/text/encoding/charmap"

	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/core/ast"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/core/document"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/core/ioat"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/core/lexer"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/core/writer"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/render/annot"
)

// maxFieldTreeDepth bounds the walk up a widget's /Parent chain. It is an
// anti-DoS guard, not spec-mandated: ISO 32000-1, 12.7.3 describes a shallow
// field hierarchy, and a crafted file whose /Parent points back at a descendant
// would otherwise loop.
//
// The name says tree; the bound is on a /Parent ASCENT. This is the same
// concept as maxFieldParentDepth in acroform_split_merge.go, which carries the
// measured depth and the note on cycles. Renaming it would collide with that
// constant in this same package, so the two are cross-referenced instead.
// Beware that compliance and signature each define a maxFieldTreeDepth that
// really is a /Kids descent, a different walk entirely.
const maxFieldTreeDepth = 64

// FieldOptions tunes [SetFormField] and [SetFormFieldValues].
type FieldOptions struct {
	// Fonts offers the programs that draw a field's value when the standard
	// fonts cannot: a value outside WinAnsiEncoding. Nil offers none, and such
	// a value leaves its widgets with no appearance (see
	// [drawFieldAppearances]).
	Fonts TextFontSource
}

// SetFormField finds a form field by name and updates its /V value. The
// widgets of a text field or a combo box show the new value (see
// [drawFieldAppearances]).
//
// The field is looked for in the interactive form's /Fields array first
// (ISO 32000-1, 12.7.2) and then among the widget annotations the pages carry
// (12.5.6.19). A producer may write the widget without registering the field,
// leaving it reachable only from the page. Setting one of those registers it,
// creating the interactive form when the document states none, so a viewer
// that reads the form finds the value. A name found in neither returns
// [ErrFormFieldNotFound], and a value the field cannot hold
// [ErrFormFieldValue] (see [checkFieldValue]).
//
// The form, its fields and the widgets are read from alloc first, as earlier
// stages staged them: each is rewritten from what is read, so reading the
// source's copy of one a remediation had repaired wrote the repair away.
//
// # Corpus evidence
//
//   - pdfjs issue12963.pdf: has 27 fields reachable only from the page and no
//     /AcroForm at all.
//   - pdfjs issue18561.pdf and litho syntax_1b.pdf: a field set after a
//     PDF/A-2b remediation was rewritten from its source copy, and the output
//     failed ISO 19005-2, 6.4.1 again.
func SetFormField(ctx context.Context, alloc *writer.ObjAllocator, doc *document.Document, name, value string, opts FieldOptions) error {
	return setField(ctx, alloc, doc, name, fieldValue{values: []string{value}}, opts)
}

// SetFormFieldValues finds a list box by name and sets its selections, which
// /V holds as an array of text strings and /I as their positions in /Opt (ISO
// 32000-1, Table 231), as [SetFormField] finds and sets a field. The field
// must allow several selections (Table 230), unless values holds one, which
// any field takes as [SetFormField] does. A value outside the field's options
// returns [ErrFormFieldValue].
func SetFormFieldValues(ctx context.Context, alloc *writer.ObjAllocator, doc *document.Document, name string, values []string, opts FieldOptions) error {
	if len(values) == 0 {
		return fmt.Errorf("%w: no value for field %q", ErrFormFieldValue, name)
	}
	return setField(ctx, alloc, doc, name, fieldValue{values: values, list: true}, opts)
}

// setField is [SetFormField] and [SetFormFieldValues], writing val.
func setField(ctx context.Context, alloc *writer.ObjAllocator, doc *document.Document, name string, val fieldValue, opts FieldOptions) error {
	catalogRef, ok := CatalogRef(ctx, doc)
	if !ok {
		return fmt.Errorf("trailer missing /Root")
	}
	catalogDict, err := LiveCatalogDict(ctx, alloc, doc, catalogRef)
	if err != nil {
		return err
	}

	var acroFormDict ast.PdfDict
	acroFormObj, hasAcroForm := catalogDict["AcroForm"]
	if hasAcroForm {
		acroFormDict, err = resolveDictAllocFirst(ctx, alloc, doc, acroFormObj)
		if err != nil {
			return fmt.Errorf("resolving AcroForm: %w", err)
		}
	}

	var fieldsArr ast.PdfArray
	if acroFormDict != nil {
		if fieldsObj, ok := acroFormDict["Fields"]; ok {
			fieldsArr, err = resolveArrayAllocFirst(ctx, alloc, doc, fieldsObj)
			if err != nil {
				return fmt.Errorf("resolving Fields: %w", err)
			}
		}
	}

	look := &fieldAppearances{
		catalog: catalogDict,
		da:      formDefaultAppearance(ctx, doc, alloc, catalogDict),
		fonts:   newTextFonts(opts.Fonts),
	}
	found := false
	if len(fieldsArr) > 0 {
		found, err = findAndSetField(ctx, doc, alloc, fieldsArr, name, val, look)
		if err != nil {
			return err
		}
	}

	// Not in the form: the field may exist only as a page widget.
	var registered ast.PdfIndirectRef
	if !found {
		ref, ok, err := setPageWidgetField(ctx, alloc, doc, name, val, look)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%w: %q", ErrFormFieldNotFound, name)
		}
		registered = ref
	}
	if err := look.fonts.finish(ctx, alloc, doc); err != nil {
		return err
	}

	newAcroForm := make(ast.PdfDict, len(acroFormDict)+2)
	maps.Copy(newAcroForm, acroFormDict)
	// Set /NeedAppearances on AcroForm so viewers regenerate appearance.
	newAcroForm["NeedAppearances"] = ast.PdfBool(true)

	if registered.ObjectNum > 0 {
		// Register the previously unlisted field so the form describes it.
		newFields := make(ast.PdfArray, 0, len(fieldsArr)+1)
		newFields = append(newFields, fieldsArr...)
		newFields = append(newFields, registered)
		newAcroForm["Fields"] = newFields
	} else if _, ok := newAcroForm["Fields"]; !ok {
		newAcroForm["Fields"] = fieldsArr
	}

	acroFormRef, isRef := acroFormObj.(ast.PdfIndirectRef)
	if hasAcroForm && isRef {
		alloc.AllocAt(acroFormRef.ObjectNum, newAcroForm)
		return nil
	}

	// The document states no interactive form, or states it inline. Allocate one
	// and point the catalog at it.
	newRef := alloc.Alloc(newAcroForm)
	newCatalog := make(ast.PdfDict, len(catalogDict)+1)
	maps.Copy(newCatalog, catalogDict)
	newCatalog["AcroForm"] = newRef
	alloc.AllocAt(catalogRef.ObjectNum, newCatalog)
	return nil
}

// setPageWidgetField finds the field a page widget presents by its fully
// qualified name and writes the value on it, returning the field's reference so
// the caller can register it.
//
// A widget either is the field, carrying /T and /FT itself, or presents one
// through /Parent (ISO 32000-1, 12.7.3.1). The name is built from the /T chain,
// and the value is written on the node that supplies the last component, which
// is where a field's /V belongs.
func setPageWidgetField(
	ctx context.Context,
	alloc *writer.ObjAllocator,
	doc *document.Document,
	name string,
	val fieldValue,
	look *fieldAppearances,
) (ast.PdfIndirectRef, bool, error) {
	catalog, err := document.ResolveCatalog(ctx, doc)
	if err != nil {
		return ast.PdfIndirectRef{}, false, nil //nolint:nilerr // No catalog holds no widget, and the caller reports the field as not found.
	}
	pages, err := document.ResolvePages(ctx, doc, catalog)
	if err != nil {
		return ast.PdfIndirectRef{}, false, nil //nolint:nilerr // No page tree holds no widget, and the caller reports the field as not found.
	}

	for _, page := range pages {
		if err := ctx.Err(); err != nil {
			return ast.PdfIndirectRef{}, false, fmt.Errorf("setting form field canceled: %w", err)
		}
		annotsObj, ok := latestPageDict(alloc, page)["Annots"]
		if !ok {
			continue
		}
		annotsArr, err := resolveArrayAllocFirst(ctx, alloc, doc, annotsObj)
		if err != nil {
			continue
		}
		for _, annotObj := range annotsArr {
			fieldObj, fieldDict, entries, qualified, ok := widgetFieldIdentity(ctx, doc, alloc, annotObj)
			if !ok || qualified != name {
				continue
			}
			ref, isRef := fieldObj.(ast.PdfIndirectRef)
			if !isRef {
				// An inline field has no object number to address, so the value
				// would be dropped rather than written.
				continue
			}

			if err := writeFieldValue(ctx, doc, alloc, ref, fieldDict, name, entries, val, look); err != nil {
				return ast.PdfIndirectRef{}, false, err
			}

			// ISO 32000-1, 12.7.2: /Fields lists the document's ROOT fields.
			// Registering the named node instead would rename a nested field,
			// since a viewer qualifies names from the root down.
			rootRef, ok := rootFieldRef(ctx, alloc, doc, annotObj)
			if !ok {
				rootRef = ref
			}
			return rootRef, true, nil
		}
	}
	return ast.PdfIndirectRef{}, false, nil
}

// rootFieldRef returns the outermost field object a widget belongs to, which is
// the one an interactive form lists in /Fields.
func rootFieldRef(ctx context.Context, alloc *writer.ObjAllocator, doc *document.Document, annotObj ast.PdfObject) (ast.PdfIndirectRef, bool) {
	node, err := resolveDictAllocFirst(ctx, alloc, doc, annotObj)
	if err != nil || node == nil {
		return ast.PdfIndirectRef{}, false
	}
	current := annotObj
	seen := make(map[int]bool)
	for range maxFieldTreeDepth {
		parentObj, parentDict, ok := fieldParentAllocFirst(ctx, alloc, doc, node, seen)
		if !ok {
			break
		}
		current, node = parentObj, parentDict
	}
	ref, ok := current.(ast.PdfIndirectRef)
	return ref, ok
}

// widgetFieldIdentity returns the field object a widget presents, its
// dictionary, the entries it states or inherits, among them its field type,
// and its fully qualified name. The widget is read from alloc first.
func widgetFieldIdentity(ctx context.Context, doc *document.Document, alloc *writer.ObjAllocator, annotObj ast.PdfObject) (ast.PdfObject, ast.PdfDict, fieldEntries, string, bool) {
	annotDict, err := resolveDictAllocFirst(ctx, alloc, doc, annotObj)
	if err != nil || annotDict == nil {
		return nil, nil, fieldEntries{}, "", false
	}
	if subtype, err := document.ResolveName(ctx, doc, annotDict["Subtype"]); err != nil || subtype != "Widget" {
		return nil, nil, fieldEntries{}, "", false
	}

	var (
		names      []string
		fieldObj   ast.PdfObject
		fieldDict  ast.PdfDict
		fieldFT    string
		node       = annotDict
		nodeObj    = annotObj
		haveField  bool
		haveFTNode bool
		// The chain is walked from the widget up, so the first node that
		// states an entry is the nearest, whose value the field takes.
		ff, haveFf = 0, false
		opt        ast.PdfObject
		haveOpt    bool
		optFrom    int
	)
	seen := make(map[int]bool)
	for range maxFieldTreeDepth {
		if !haveFf {
			if ffObj, ok := node["Ff"]; ok {
				if v, err := document.ResolveInt(ctx, doc, ffObj); err == nil {
					ff, haveFf = int(v&math.MaxInt32), true // fits int: masked to 31 bits, which hold every flag ISO 32000-1 defines
				}
			}
		}
		if !haveOpt {
			if o, ok := node["Opt"]; ok {
				opt, haveOpt = o, true
				if ref, isRef := nodeObj.(ast.PdfIndirectRef); isRef {
					optFrom = ref.ObjectNum
				}
			}
		}
		partial := ""
		if tObj, ok := node["T"]; ok {
			if tStr, err := document.ResolveString(ctx, doc, tObj); err == nil && tStr != "" {
				partial = document.DecodePdfString(tStr)
			}
		}
		if partial != "" {
			names = append(names, partial)
			if !haveField {
				fieldObj, fieldDict, haveField = nodeObj, node, true
			}
		}
		if !haveFTNode {
			if ftObj, ok := node["FT"]; ok {
				if ft, err := document.ResolveName(ctx, doc, ftObj); err == nil && ft != "" {
					fieldFT, haveFTNode = string(ft), true
				}
			}
		}

		parentObj, parentDict, ok := fieldParentAllocFirst(ctx, alloc, doc, node, seen)
		if !ok {
			break
		}
		node, nodeObj = parentDict, parentObj
	}

	if !haveField || !haveFTNode {
		return nil, nil, fieldEntries{}, "", false
	}

	// The chain was walked from the widget upwards, so the names are innermost
	// first and the qualified name reads the other way.
	for i, j := 0, len(names)-1; i < j; i, j = i+1, j-1 {
		names[i], names[j] = names[j], names[i]
	}
	entries := fieldEntries{ft: fieldFT, ff: ff, opt: opt, optFrom: optFrom}
	return fieldObj, fieldDict, entries, strings.Join(names, "."), true
}

// findAndSetField recursively traverses the root fields in fields to find the
// field targetName and write val on it. The entries a kid does not state it
// takes from its ancestors (ISO 32000-1, 12.7.3.1), which carry them down.
func findAndSetField(ctx context.Context, doc *document.Document, alloc *writer.ObjAllocator, fields ast.PdfArray, targetName string, val fieldValue, look *fieldAppearances) (bool, error) {
	fs := &fieldSearch{onPath: make(map[int]bool), searched: make(map[fieldSearchKey]bool)}
	return findAndSetFieldAt(ctx, doc, alloc, fields, "", fieldEntries{}, targetName, val, look, fs, 0)
}

// fieldSearchKey keys one unit of a [findAndSetField] search: an indirect
// field, or a /Kids array written as an object of its own, reached under the
// fully qualified name parent with the inherited field type ft, flags ff and
// the /Opt the node numbered optFrom stated. Whether the target lies below it,
// and what it may be set to, depends on nothing else.
type fieldSearchKey struct {
	obj         int
	parent, ft  string
	ff, optFrom int
}

// fieldSearch carries the state of one [findAndSetField] search.
type fieldSearch struct {
	// onPath holds the fields, and the /Kids arrays written as objects of
	// their own, on the current path: one reached again there closes a cycle.
	onPath map[int]bool
	// searched holds the units already searched without a match.
	searched map[fieldSearchKey]bool
}

// firstSearch reports whether obj, reached under parent with the inherited
// entries e, is a unit this search has not searched yet, and records it. A
// direct object lives in the one container that spells it out, so only its
// container can be reached twice.
func (fs *fieldSearch) firstSearch(obj ast.PdfObject, parent string, e fieldEntries) bool {
	ref, ok := obj.(ast.PdfIndirectRef)
	if !ok {
		return true
	}
	key := fieldSearchKey{obj: ref.ObjectNum, parent: parent, ft: e.ft, ff: e.ff, optFrom: e.optFrom}
	if fs.searched[key] {
		return false
	}
	fs.searched[key] = true
	return true
}

// enter marks obj on the current path, and reports false when it is on it
// already. A direct object carries no object number and cannot name itself, so
// it closes no cycle and needs no mark.
func (fs *fieldSearch) enter(obj ast.PdfObject) bool {
	ref, ok := obj.(ast.PdfIndirectRef)
	if !ok {
		return true
	}
	if fs.onPath[ref.ObjectNum] {
		return false
	}
	fs.onPath[ref.ObjectNum] = true
	return true
}

// leave clears the mark [fieldSearch.enter] put on obj.
func (fs *fieldSearch) leave(obj ast.PdfObject) {
	if ref, ok := obj.(ast.PdfIndirectRef); ok {
		delete(fs.onPath, ref.ObjectNum)
	}
}

// findAndSetFieldAt is [findAndSetField] carrying the search's state. A /Kids
// entry naming an ancestor is a cycle: unguarded, a field whose /Kids named
// itself recursed until the goroutine stack was exhausted, which is a fatal
// runtime error no recover() converts, and every level appended another
// segment to the qualified name it was building.
//
// The path marks are cleared on the way back out rather than kept, because
// this walk SEARCHES and matches on the fully qualified name. The same field
// reached under a different parent has a different name, so a mark that
// outlived its path would not merely save work: it would make a legitimate
// match unfindable. They cover the /Kids arrays written as objects of their
// own as well as the fields, since the direct fields such an array holds can
// each name it again.
//
// What bounds the work is fs.searched and the target's name, not the path. A
// unit reached again under the same name and inherited type holds no match
// this time either, so it is searched once ([fieldSearchKey]); a /Kids array
// that names one field twice, or that the direct fields it holds name again,
// would otherwise fan out 2^depth. And a field's descendants all carry its
// fully qualified name followed by a period (ISO 32000-1, 12.7.3.2), so a
// field whose name does not begin the target's is not descended: fields that
// give a shared child distinct names reach only the names the target begins
// with. The descent borrows [maxFieldParentDepth], named for the /Parent
// ascent, for the stack's sake, as signedFieldWalk does.
func findAndSetFieldAt(ctx context.Context, doc *document.Document, alloc *writer.ObjAllocator, fields ast.PdfArray, parentName string, parent fieldEntries, targetName string, val fieldValue, look *fieldAppearances, fs *fieldSearch, depth int) (bool, error) {
	if depth > maxFieldParentDepth {
		return false, nil
	}
	for _, fieldObj := range fields {
		if err := ctx.Err(); err != nil {
			return false, fmt.Errorf("searching the form fields: %w", err)
		}
		if !fs.firstSearch(fieldObj, parentName, parent) {
			continue
		}
		var fieldRef ast.PdfIndirectRef
		if ref, ok := fieldObj.(ast.PdfIndirectRef); ok {
			fieldRef = ref
		}

		fieldDict, err := resolveDictAllocFirst(ctx, alloc, doc, fieldObj)
		if err != nil || fieldDict == nil {
			doc.Logger.Debug("resolving form field dict failed",
				slog.String("parent", parentName),
				slog.Any("err", err),
			)
			continue
		}

		// Build fully qualified name.
		partialName := ""
		if tObj, ok := fieldDict["T"]; ok {
			if tStr, err := document.ResolveString(ctx, doc, tObj); err == nil && tStr != "" {
				partialName = document.DecodePdfString(tStr)
			}
		}
		entries := parent.with(ctx, doc, fieldObj, fieldDict)

		fullName := parentName
		if partialName != "" {
			if fullName != "" {
				fullName += "." + partialName
			} else {
				fullName = partialName
			}
		}

		if fullName == targetName {
			if err := writeFieldValue(ctx, doc, alloc, fieldRef, fieldDict, targetName, entries, val, look); err != nil {
				return false, err
			}
			return true, nil
		}

		if fullName != "" && !strings.HasPrefix(targetName, fullName+".") {
			continue
		}
		if kidsObj, ok := fieldDict["Kids"]; ok {
			found, err := searchKids(ctx, doc, alloc, fieldObj, kidsObj, fullName, entries, targetName, val, look, fs, depth)
			if err != nil || found {
				return found, err
			}
		}
	}
	return false, nil
}

// searchKids searches the /Kids array kidsObj of the field fieldObj named
// fullName, for [findAndSetFieldAt]: once per unit ([fieldSearchKey]), and not
// at all when the field or the array is already on the path.
func searchKids(ctx context.Context, doc *document.Document, alloc *writer.ObjAllocator, fieldObj, kidsObj ast.PdfObject, fullName string, entries fieldEntries, targetName string, val fieldValue, look *fieldAppearances, fs *fieldSearch, depth int) (bool, error) {
	if !fs.enter(fieldObj) {
		return false, nil
	}
	defer fs.leave(fieldObj)
	if !fs.enter(kidsObj) {
		return false, nil
	}
	defer fs.leave(kidsObj)
	if !fs.firstSearch(kidsObj, fullName, entries) {
		return false, nil
	}
	// A /Kids that does not resolve holds no field to find.
	if kidsArr, err := resolveArrayAllocFirst(ctx, alloc, doc, kidsObj); err == nil && kidsArr != nil {
		return findAndSetFieldAt(ctx, doc, alloc, kidsArr, fullName, entries, targetName, val, look, fs, depth+1)
	}
	return false, nil
}

// FlattenForm bakes form field appearances into page content and removes
// the AcroForm dictionary from the catalog.
//
// A widget the viewer never displays, one whose Hidden or NoView flag is set
// (ISO 32000-1, Table 165), leaves with the form without being drawn, even when
// it would print: content that shows only in print needs optional content that
// PDF/A and PDF/UA forbid (see [annotationHiddenOrNoView]).
//
// A widget the viewer displays is baked as it shows on screen, whether or not
// its Print flag is set, so the flattened page prints it. Content that shows on
// screen and not in print is the mirror case and needs the same construct: an
// optional content group whose print usage the configuration's /AS array
// applies (ISO 32000-1, 8.11.4.3 and 8.11.4.4). ISO 19005-1, 6.1.13 forbids
// optional content, and ISO 19005-2 and ISO 19005-3, 6.9, ISO 14289-1, 7.10
// and ISO 14289-2, 8.7 forbid /AS. The flattened page matches what the viewer
// displayed.
//
// The form, the page annotations and their appearances are read from alloc
// first, as earlier stages staged them. A remediation that keeps one round
// queues its repairs there, and reading the source's copies undid them: the
// form still asked for appearance regeneration, so a widget was kept rather
// than flattened, and written back with the action the remediation removed.
//
// # Corpus evidence
//
//   - pdfjs 160F-2019.pdf: flattened after a PDF/A-2b remediation, it
//     validated to 42 violations, against 3 when the remediated file is
//     flattened on its own.
//
// FlattenOptions tunes [FlattenFormWith].
type FlattenOptions struct {
	// Fonts offers the programs that draw a field's value when the standard
	// fonts cannot: a value outside WinAnsiEncoding. Nil offers none, and such
	// a value fails the flatten with [ErrFlattenIncomplete].
	Fonts TextFontSource
}

// FlattenForm is [FlattenFormWith] with no options.
func FlattenForm(ctx context.Context, alloc *writer.ObjAllocator, doc *document.Document) error {
	return FlattenFormWith(ctx, alloc, doc, FlattenOptions{})
}

// FlattenFormWith bakes every widget of the document into its page and
// removes the form. A widget that stores no appearance, or a placeholder the
// form asks the viewer to regenerate, is drawn from the value the field holds
// (ISO 32000-1, 12.7.3.3) and the colours its /MK states (12.5.6.19). A value
// litho cannot draw fails the flatten with [ErrFlattenIncomplete], naming the
// field: a kept widget would outlive the form it belonged to.
func FlattenFormWith(ctx context.Context, alloc *writer.ObjAllocator, doc *document.Document, opts FlattenOptions) error {
	catalogRef, ok := CatalogRef(ctx, doc)
	if !ok {
		return fmt.Errorf("trailer missing /Root")
	}
	catalogDict, err := LiveCatalogDict(ctx, alloc, doc, catalogRef)
	if err != nil {
		return err
	}

	// Read the flag before the form goes: it decides whether the stored
	// appearances are authoritative (see [flattenPageAnnotations]).
	regenerated := formNeedsAppearances(ctx, doc, alloc, catalogDict)
	// The default appearance string a widget inherits from the form, which
	// the form's removal would otherwise take with it.
	inheritedDA := formDefaultAppearance(ctx, doc, alloc, catalogDict)
	// A tagged document's structure tree has to follow the widgets out.
	tags := newFlattenTags(ctx, alloc, doc, catalogRef, catalogDict)
	if tags == nil {
		tags = untaggedTags(ctx, doc, catalogDict)
	}
	fonts := newTextFonts(opts.Fonts)

	// Remove /AcroForm from the catalog.
	newCatalog := make(ast.PdfDict, len(catalogDict))
	for k, v := range catalogDict {
		if k == "AcroForm" {
			continue
		}
		newCatalog[k] = v
	}
	alloc.AllocAt(catalogRef.ObjectNum, newCatalog)

	// For each page, find widget annotations with /AP and stamp them into
	// the content stream, then remove them from /Annots.
	catalog, err := document.ResolveCatalog(ctx, doc)
	if err != nil {
		return fmt.Errorf("getting catalog: %w", err)
	}
	pages, err := document.ResolvePages(ctx, doc, catalog)
	if err != nil {
		return fmt.Errorf("getting pages: %w", err)
	}

	for _, page := range pages {
		if err := flattenPageAnnotations(ctx, doc, alloc, page, regenerated, inheritedDA, catalogDict, tags, fonts); err != nil {
			return err
		}
	}
	if err := fonts.finish(ctx, alloc, doc); err != nil {
		return err
	}

	return tags.commit(ctx, alloc, doc)
}

// flattenPageAnnotations bakes the page's widgets into its content as
// [FlattenForm] decides, one widget at a time, through [flattenPageWidgets].
//
// # Corpus evidence
//
//   - pdfjs annotation_hidden_noview.pdf: flattening drew both its hidden and
//     its no-view text field, and poppler renders neither in the original.
//   - pdfjs annotation-tx.pdf: holds a text field with a value and no /AP at
//     all, and flattening removed the widget and with it every character on
//     the page.
//   - pdfjs issue12233.pdf: keeps 12-to-45 byte appearances that paint nothing
//     behind the values "Man", "150" and "Red". Flattening wrote those empty
//     streams into the page and then deleted the widgets, so the values left
//     the document entirely.
func flattenPageAnnotations(ctx context.Context, doc *document.Document, alloc *writer.ObjAllocator, page *document.Page, regenerated bool, inheritedDA ast.PdfObject, catalogDict ast.PdfDict, tags *flattenTags, fonts *textFonts) error {
	var failed error
	flattenPageWidgets(ctx, doc, alloc, page, tags, func(annotObj ast.PdfObject, annotDict ast.PdfDict) (widgetOutcome, ast.PdfStream) {
		// Only flatten Widget annotations (form fields). Non-widget
		// annotations (Link, Text, Highlight, ...) are preserved.
		subtypeObj, _ := document.ResolveName(ctx, doc, annotDict["Subtype"])
		if subtypeObj != "Widget" {
			return widgetKept, ast.PdfStream{}
		}

		// A widget the viewer does not display is neither painted into the
		// page nor kept: it leaves with the form, drawing nothing (see
		// [annotationHiddenOrNoView] for the clauses).
		if annotationHiddenOrNoView(ctx, doc, annotDict) {
			return widgetDropped, ast.PdfStream{}
		}

		// A stored appearance is drawn as the viewer shows it. One that does
		// not show the value, in a form that asks the viewer to build its
		// appearances, is a placeholder: baking it in loses the value it
		// stands for, so the value is drawn instead. A widget with no
		// appearance at all is drawn from its value too, the way a viewer
		// would (ISO 32000-1, 12.7.3.3); `set-form` produces exactly that
		// shape, writing /V and asking for regeneration without an /AP.
		apStream, ok := resolveWidgetAppearance(ctx, doc, alloc, annotDict)
		if !ok || (regenerated && valueOutlivesAppearance(ctx, doc, alloc, annotDict, apStream)) {
			generated, built, err := generatedWidgetAppearance(ctx, doc, alloc, catalogDict, annotDict, inheritedDA, fonts)
			if err != nil {
				failed = flattenFieldError(ctx, doc, alloc, annotObj, err)
				return widgetKept, ast.PdfStream{}
			}
			if !built {
				if widgetDrawsNothing(ctx, doc, alloc, annotDict) {
					// Nothing to draw and nothing lost: the widget goes with
					// the form rather than outliving it as a field.
					return widgetDropped, ast.PdfStream{}
				}
				failed = flattenFieldError(ctx, doc, alloc, annotObj, undrawnError(ctx, doc, alloc, annotDict))
				return widgetKept, ast.PdfStream{}
			}
			apStream = generated
		}
		return widgetBaked, apStream
	})
	return failed
}

// undrawnError says what a widget shows that the flatten cannot draw, for
// a widget that stores no appearance for its state, that litho could not
// draw one for, and that [widgetDrawsNothing] does not know to be blank.
func undrawnError(ctx context.Context, doc *document.Document, alloc *writer.ObjAllocator, annotDict ast.PdfDict) error {
	fieldType, value := inheritedFieldTypeAndValue(ctx, doc, alloc, annotDict)
	rect, err := document.ResolveArray(ctx, doc, annotDict["Rect"])
	if err != nil || len(rect) < 4 {
		return errors.New("the widget's /Rect does not resolve to a rectangle to draw in")
	}
	rect = document.ResolveRectangle(ctx, doc, rect)
	if document.Float(rect[2]) == document.Float(rect[0]) || document.Float(rect[3]) == document.Float(rect[1]) {
		return errors.New("the widget's /Rect has no area to draw in")
	}
	if appearanceCharacteristicsPaint(ctx, doc, annotDict, true) {
		// A widget whose /MK states a colour is drawn from it: what is left
		// is a caption or an icon.
		return errors.New("the caption or icon the widget's /MK states cannot be drawn")
	}
	if fieldType == "" {
		return errors.New("the widget names no field type to draw its value by")
	}
	// The value itself stays out of the message: a form holds what its
	// users typed.
	return fmt.Errorf("the %s value of a /%s field cannot be drawn", valueKind(value), fieldType)
}

// valueKind names the PDF type of a field value for an error message.
func valueKind(v ast.PdfObject) string {
	switch v.(type) {
	case nil, ast.PdfNull:
		return "missing"
	case ast.PdfString:
		return "string"
	case ast.PdfName:
		return "name"
	case ast.PdfArray:
		return "array"
	}
	return "unreadable"
}

// flattenFieldError wraps cause as the [ErrFlattenIncomplete] of the field
// the widget annotObj presents. A later failure keeps the first.
func flattenFieldError(ctx context.Context, doc *document.Document, alloc *writer.ObjAllocator, annotObj ast.PdfObject, cause error) error {
	name := "?"
	if _, _, _, fieldName, ok := widgetFieldIdentity(ctx, doc, alloc, annotObj); ok && fieldName != "" {
		name = fieldName
	}
	return fmt.Errorf("%w: field %q: %w", ErrFlattenIncomplete, name, cause)
}

// widgetOutcome is what flattening a page does with one of its annotations.
type widgetOutcome int

const (
	// widgetKept stays in /Annots.
	widgetKept widgetOutcome = iota
	// widgetDropped leaves /Annots and the structure tree, drawing nothing.
	widgetDropped
	// widgetBaked leaves /Annots, its appearance drawn into the page content.
	widgetBaked
)

// flattenPageWidgets draws into the page's content the appearance of each
// annotation decide bakes, and removes from /Annots every annotation it bakes
// or drops. decide sees each annotation that resolves to a dictionary, and
// returns the appearance to draw with [widgetBaked]. An annotation whose /Rect
// cannot place a drawing is kept instead of baked.
//
// Each appearance is drawn as a form XObject placed on the widget's /Rect as a
// viewer places it, by ISO 32000-1, 12.5.5, Algorithm 8.1: its /BBox,
// transformed by its /Matrix, is scaled and translated onto /Rect (see
// [annot.Placement], which litho's renderer and [BakeAnnotations] place by
// too). A plain translation to the /Rect corner drew any appearance whose box
// is offset, sized apart from /Rect, or rotated by /Matrix somewhere else
// than the viewer showed it. The drawing goes inside the marked content tags
// gives it (see [flattenTags] and [untaggedTags]); with nil tags it goes in
// unmarked. All page-dict mutations (XObject resource additions, /Contents
// append, /Annots trim) are
// accumulated into a single draft and written with exactly one
// [writer.ObjAllocator.AllocAt] call per page, the same invariant
// [applyStampToPages] follows, so concurrent mutations cannot clobber each
// other.
//
// # Corpus evidence
//
//   - pdfjs issue18058.pdf, issue9367.pdf, bug1723568.pdf, issue17069.pdf,
//     bug1899804.pdf, issue16384.pdf: the translation drew a flattened page
//     13773, 9098, 6584, 5058, 3827 and 2096 pixels apart from its source in
//     litho's rendering at 72 dpi. Placed by Algorithm 8.1, each of the 15
//     pages across all corpora that drew apart draws like its source.
//   - verapdf PDF_UA-1 7.18.1-t03-pass-d.pdf, pdfjs bug1723568.pdf: carry a
//     widget whose /Rect has no area, which the translation drew at the full
//     size of its /BBox.
func flattenPageWidgets(
	ctx context.Context,
	doc *document.Document,
	alloc *writer.ObjAllocator,
	page *document.Page,
	tags *flattenTags,
	decide func(annotObj ast.PdfObject, annotDict ast.PdfDict) (widgetOutcome, ast.PdfStream),
) {
	// Start from the latest pending version of the page dict so the edit
	// composes correctly with any prior mutation that has already
	// rewritten this page, its /Annots included.
	baseDict := latestPageDict(alloc, page)

	annotsObj, ok := baseDict["Annots"]
	if !ok {
		return
	}
	annots, err := resolveArrayAllocFirst(ctx, alloc, doc, annotsObj)
	if err != nil || annots == nil {
		return
	}

	var (
		remainingAnnots  ast.PdfArray
		stampOps         []string
		xobjectAdditions []stampResource
	)

	for _, annotObj := range annots {
		annotDict, err := resolveDictAllocFirst(ctx, alloc, doc, annotObj)
		if err != nil || annotDict == nil {
			doc.Logger.Debug("resolving annotation dict failed during flatten",
				slog.Any("err", err),
			)
			remainingAnnots = append(remainingAnnots, annotObj)
			continue
		}

		outcome, apStream := decide(annotObj, annotDict)
		switch outcome {
		case widgetKept:
			remainingAnnots = append(remainingAnnots, annotObj)
			continue
		case widgetDropped:
			tags.drop(ctx, alloc, doc, annotObj, annotDict)
			continue
		case widgetBaked:
			// Drawn below.
		}

		rect, ok := widgetRect(ctx, doc, annotDict)
		if !ok {
			remainingAnnots = append(remainingAnnots, annotObj)
			continue
		}
		form := asFormXObject(apStream, rect[2]-rect[0], rect[3]-rect[1])
		placement, ok := annot.Placement(ctx, doc, annotDict["Rect"], form.Dict)
		if !ok {
			remainingAnnots = append(remainingAnnots, annotObj)
			continue
		}
		// A /Rect with no width or no height scales the appearance to
		// nothing (Algorithm 8.1), so the viewer shows nothing of it and the
		// widget leaves drawing nothing.
		if placement.Det() == 0 {
			tags.drop(ctx, alloc, doc, annotObj, annotDict)
			continue
		}

		apRef := alloc.Alloc(form)
		xobjName := ast.PdfName(fmt.Sprintf("FlatAP%d", apRef.ObjectNum))

		// On a tagged page the appearance is tagged under the widget's
		// structure element, or marked as an artifact when it had none (see
		// flattenTags).
		open, closing := tags.bake(ctx, alloc, doc, page, annotObj, annotDict)

		// string(): PdfName.String already adds the slash, and "//Name Do"
		// names no XObject, so the flattened appearance never drew.
		stampOps = append(stampOps, fmt.Sprintf("\n%sq %s cm /%s Do Q%s",
			open, matrixOperands(placement), string(xobjName), closing))
		xobjectAdditions = append(xobjectAdditions, stampResource{
			category: "XObject", name: xobjName, ref: apRef,
		})
	}

	// No widgets were flattenable, nothing to write.
	if len(stampOps) == 0 && len(remainingAnnots) == len(annots) {
		return
	}

	newDict := make(ast.PdfDict, len(baseDict)+1)
	maps.Copy(newDict, baseDict)

	// Merge XObject additions into /Resources.
	if len(xobjectAdditions) > 0 {
		newResources := mergeStampResources(ctx, doc, alloc, baseDict, page, xobjectAdditions)
		newDict["Resources"] = newResources
	}

	// Append the stamp operations to /Contents as a single new stream.
	if len(stampOps) > 0 {
		var content strings.Builder
		for _, op := range stampOps {
			content.WriteString(op)
		}
		stampStream := ast.NewStream(ast.PdfDict{}, []byte(content.String()))
		stampRef := alloc.Alloc(stampStream)
		// A flattened appearance is placed with the widget's absolute /Rect
		// coordinates, so it must start from the default graphics state rather
		// than whatever the page left in force (ISO 32000-1, 8.4.4).
		newDict["Contents"] = appendPageContents(ctx, doc, alloc, baseDict, newContentBrackets(alloc), stampRef)
	}
	// Marked content on a page that had none needs the key its /ParentTree
	// entry is filed under (ISO 32000-1, 14.7.4.4).
	if key, assigned := tags.structParents(page); assigned {
		newDict["StructParents"] = key
	}

	// Update /Annots: keep non-widget annotations, drop the rest.
	if len(remainingAnnots) > 0 {
		newDict["Annots"] = remainingAnnots
	} else {
		delete(newDict, "Annots")
	}

	alloc.AllocAt(page.Ref.ObjectNum, newDict)
}

// widgetRect returns the annotation's /Rect as x1, y1, x2, y2, and false when
// it is not an array of four numbers a drawing can be placed with.
func widgetRect(ctx context.Context, doc *document.Document, annotDict ast.PdfDict) ([4]float64, bool) {
	rectArr, err := document.ResolveArray(ctx, doc, annotDict["Rect"])
	if err != nil || len(rectArr) < 4 {
		doc.Logger.Debug("widget /Rect invalid, drawing nothing for it",
			slog.Int("len", len(rectArr)),
			slog.Any("err", err),
		)
		return [4]float64{}, false
	}
	return [4]float64{
		document.Float(rectArr[0]), document.Float(rectArr[1]),
		document.Float(rectArr[2]), document.Float(rectArr[3]),
	}, true
}

// Annotation flags that keep a viewer from showing the annotation on screen
// (ISO 32000-1, Table 165): bit 2 is Hidden and bit 6 is NoView.
const (
	annotFlagHidden = 1 << 1
	annotFlagNoView = 1 << 5
)

// annotationHiddenOrNoView reports whether the annotation's /F flags keep it
// off the displayed page, in which case [FlattenForm] drops the widget with its
// field rather than bake its appearance.
//
// ISO 32000-1, 12.5.3, Table 165 gives the flags their meaning. A Hidden
// annotation is neither displayed nor printed. A NoView one is not displayed,
// and is printed only when its Print flag is set too. Baking either appearance
// into the page content makes it visible on screen for good, and keeping the
// widget leaves a form field in a document whose interactive form (12.7) the
// flatten removes. A Hidden widget, or a NoView one that does not print, shows
// nothing on screen or on paper, so dropping it loses nothing.
//
// A NoView widget that prints is dropped too, and its printed appearance goes
// with it. Page content that shows only in print is optional content whose
// group states a print usage, and a usage dictionary sets a group's state only
// when the configuration's /AS array applies it (ISO 32000-1, 8.11.4.3 and
// 8.11.4.4). Without /AS the group keeps its /D state on screen and on paper
// alike, so no conformant construct shows the content in print alone: ISO
// 19005-1, 6.1.13 forbids optional content, and ISO 19005-2 and ISO 19005-3,
// 6.9, ISO 14289-1, 7.10 and ISO 14289-2, 8.7 forbid /AS. veraPDF reports each
// of those clauses on a flattened page holding the appearance in such a group,
// and none of them once the widget is dropped. A conforming PDF/A document
// loses nothing either way: ISO 19005-1, 6.5.3 and ISO 19005-2 to ISO 19005-4,
// 6.3.2 forbid the Hidden and NoView flags on any annotation.
//
// ToggleNoView (bit 9) inverts NoView on events a flattened page no longer
// receives, so it does not change the answer, and Invisible (bit 1) concerns
// only an annotation type with no handler, which a widget is not. A displayed
// widget whose Print flag (bit 3) is clear is not dropped: [FlattenForm] bakes
// it as the viewer shows it.
//
// # Corpus evidence
//
//   - All corpora, 618 files that mention a form: 7 carry 15 Hidden and 7
//     NoView widgets, 6 of those printed. Flattening kept every one of them
//     and a form field for 5 of the files. It now keeps none of them, and a
//     field only in pdfjs bug1847733.pdf, for 4 displayed widgets it keeps
//     for other reasons.
//   - All corpora, same files: none of the 7 outputs fails a PDF/A-2b, PDF/UA-1
//     or PDF/UA-2 rule the flatten that kept the widgets passed, and every
//     page keeps its text.
func annotationHiddenOrNoView(ctx context.Context, doc *document.Document, annotDict ast.PdfDict) bool {
	fObj, ok := annotDict["F"]
	if !ok {
		return false
	}
	resolved, err := document.ResolveObject(ctx, doc, fObj)
	if err != nil {
		doc.Logger.Debug("resolving annotation flags during flatten", slog.Any("err", err))
		return false
	}
	flags, isNum := document.Number(resolved)
	if !isNum {
		return false
	}
	return int(flags)&(annotFlagHidden|annotFlagNoView) != 0
}

// resolveWidgetAppearance extracts the /N appearance stream from a
// widget annotation dict. Handles both the direct-stream form and the
// state-dict form where /N is a dict keyed by /AS name. Returns the
// resolved stream and ok=true on success; ok=false if any step of the
// resolution failed (with a debug log explaining why). Each step reads alloc
// first, where an appearance an earlier stage built lives.
func resolveWidgetAppearance(ctx context.Context, doc *document.Document, alloc *writer.ObjAllocator, annotDict ast.PdfDict) (ast.PdfStream, bool) {
	apObj, ok := annotDict["AP"]
	if !ok {
		doc.Logger.Debug("widget has no /AP, skipping flatten")
		return ast.PdfStream{}, false
	}
	apDict, err := resolveDictAllocFirst(ctx, alloc, doc, apObj)
	if err != nil || apDict == nil {
		doc.Logger.Debug("resolving widget /AP failed", slog.Any("err", err))
		return ast.PdfStream{}, false
	}
	nObj, ok := apDict["N"]
	if !ok {
		doc.Logger.Debug("widget /AP has no /N, skipping flatten")
		return ast.PdfStream{}, false
	}

	var apStream ast.PdfStream
	switch v := nObj.(type) {
	case ast.PdfStream:
		apStream = v
	default:
		// /N is a dict of states, or an indirect reference to one.
		resolved, err := resolveAllocFirst(ctx, alloc, doc, nObj)
		if err != nil {
			doc.Logger.Debug("resolving widget /N failed", slog.Any("err", err))
			return ast.PdfStream{}, false
		}
		if s, ok := resolved.(ast.PdfStream); ok {
			apStream = s
		} else if stateDict, ok := resolved.(ast.PdfDict); ok {
			asName := ast.PdfName("Off")
			if as, ok := annotDict["AS"].(ast.PdfName); ok {
				asName = as
			}
			if stateObj, ok := stateDict[asName]; ok {
				resolved2, err := resolveAllocFirst(ctx, alloc, doc, stateObj)
				if err == nil {
					if s, ok := resolved2.(ast.PdfStream); ok {
						apStream = s
					}
				}
			}
		}
	}

	if apStream.Dict == nil {
		doc.Logger.Debug("widget appearance stream unresolved, skipping")
		return ast.PdfStream{}, false
	}
	return apStream, true
}

// asFormXObject returns the appearance stream with the entries a form XObject
// needs once it is invoked from page content, sized to the widget's rectangle
// when it declares no box of its own.
//
// An appearance stream is a form XObject by virtue of where it sits (ISO
// 32000-1, 12.5.5), so a producer can omit /Subtype and readers still draw it
// through the annotation. Flattening moves it into the page's /XObject
// resources, where Do resolves it by dictionary instead, and Table 95 makes
// /Subtype /Form and /BBox required there. Copying the stream unchanged left a
// Do that every reader skipped, so the tick of a checked box vanished from a
// flattened page that still reported success.
//
// The box is only synthesised when absent: a stream that declares one is placed
// by it, and overriding that would move the appearance. Width and height come
// from /Rect, so Algorithm 8.1 maps the box onto /Rect unscaled, and negative
// extents are normalised because a rectangle's corners may be given in either
// order (7.9.5).
//
// # Corpus evidence
//
//   - pdfjs checkbox-bad-appearance.pdf: the unchanged copy left a
//     "/FlatAP20 Do" that every reader skipped.
func asFormXObject(stream ast.PdfStream, width, height float64) ast.PdfStream {
	_, hasSubtype := stream.Dict["Subtype"]
	_, hasBBox := stream.Dict["BBox"]
	if hasSubtype && hasBBox {
		return stream
	}

	dict := make(ast.PdfDict, len(stream.Dict)+3)
	maps.Copy(dict, stream.Dict)
	dict["Type"] = ast.PdfName("XObject")
	if !hasSubtype {
		dict["Subtype"] = ast.PdfName("Form")
	}
	if !hasBBox {
		dict["BBox"] = ast.PdfArray{
			ast.PdfInt(0), ast.PdfInt(0),
			ast.PdfReal(math.Abs(width)), ast.PdfReal(math.Abs(height)),
		}
	}
	// Through the original loader, so the bytes stay raw and lazy: the copied
	// dictionary still names the /Filter they are encoded with.
	return ast.NewLazyStream(dict, stream.Bytes)
}

// formNeedsAppearances reports whether the interactive form asks viewers to
// build field appearances from the field values (ISO 32000-1, 12.7.3.3). The
// form is read from alloc first.
func formNeedsAppearances(ctx context.Context, doc *document.Document, alloc *writer.ObjAllocator, catalogDict ast.PdfDict) bool {
	acroForm, err := resolveDictAllocFirst(ctx, alloc, doc, catalogDict["AcroForm"])
	if err != nil || acroForm == nil {
		return false
	}
	resolved, err := document.ResolveObject(ctx, doc, acroForm["NeedAppearances"])
	if err != nil {
		return false
	}
	flag, ok := resolved.(ast.PdfBool)
	return ok && bool(flag)
}

// valueOutlivesAppearance reports whether baking this widget's stored appearance
// would drop text the field still carries.
//
// True only when the field holds a value and the appearance paints no glyphs, so
// a widget whose appearance already draws its value flattens as before.
func valueOutlivesAppearance(ctx context.Context, doc *document.Document, alloc *writer.ObjAllocator, annotDict ast.PdfDict, apStream ast.PdfStream) bool {
	if !fieldHoldsText(ctx, doc, alloc, annotDict) {
		return false
	}
	data, err := doc.DecodeStream(ctx, apStream)
	if err != nil {
		// Unreadable: assume it draws nothing rather than bake an unknown.
		return true
	}
	return !bytes.Contains(data, []byte("Tj")) && !bytes.Contains(data, []byte("TJ"))
}

// fieldHoldsText reports whether the widget's field is a variable-text field
// carrying a non-empty value. /FT and /V are inheritable (ISO 32000-1, 12.7.3.1),
// so both may live on an ancestor.
func fieldHoldsText(ctx context.Context, doc *document.Document, alloc *writer.ObjAllocator, annotDict ast.PdfDict) bool {
	dict := annotDict
	var fieldType ast.PdfName
	var value ast.PdfObject
	seen := make(map[int]bool)
	for depth := 0; depth < maxFieldAncestorDepth && dict != nil; depth++ {
		if fieldType == "" {
			if ft, err := document.ResolveName(ctx, doc, dict["FT"]); err == nil && ft != "" {
				fieldType = ft
			}
		}
		if value == nil {
			if v, ok := dict["V"]; ok {
				value = v
			}
		}
		if fieldType != "" && value != nil {
			break
		}
		_, parent, ok := fieldParentAllocFirst(ctx, alloc, doc, dict, seen)
		if !ok {
			break
		}
		dict = parent
	}
	if fieldType != "Tx" && fieldType != "Ch" {
		return false
	}
	text, ok := value.(ast.PdfString)
	return ok && len(document.DecodePdfString(text)) > 0
}

// Sizing for a generated field appearance. None of these are spec values: ISO
// 32000-1, 12.7.3.3 leaves an auto-sized field's size to the viewer, so these
// are the proportions that keep one line legible inside a widget's box.
const (
	autoFontSizeRatio      = 0.66
	autoFontSizeMax        = 12.0
	autoFontSizeMin        = 4.0
	baselineDescenderRatio = 0.25
	textInsetX             = 2.0
	checkMarkInset         = 0.25
	checkMarkStroke        = 0.12
	fallbackFontName       = "LithoHelv"
)

// maxFieldAncestorDepth bounds the walk up a field's /Parent chain. This is an
// anti-DoS guard, not a spec limit: ISO 32000-1, 12.7.3.1 puts no depth on the
// field tree, while a crafted file can chain parents indefinitely.
//
// Third name in this package for one walk, beside maxFieldParentDepth (32) in
// acroform_split_merge.go, which carries the measurement, and maxFieldTreeDepth
// (64) above. Cross-referenced rather than merged: real chains stay far
// shallower than either value, so no document tells them apart.
//
// # Corpus evidence
//
//   - All corpora: the deepest real /Parent chain is 7.
const maxFieldAncestorDepth = 32

// widgetDrawsNothing reports whether a widget that stores no appearance, and
// that litho could not draw one for, would show nothing on the page anyway.
//
// A viewer builds a missing appearance from the field's value (ISO 32000-1,
// 12.7.3.3), over the colours and captions the widget's /MK states (12.5.6.19,
// Table 189). A text or choice field with no value and a button that is off
// therefore draw nothing once /MK states nothing to paint either, a check box
// or radio button that is off nothing but its /MK colours
// ([toggleOffPaints]), and a signature field nothing, its appearance coming
// from its stream alone. Such a widget can leave with the form it belonged
// to: keeping it left a form field in a document the flatten promised had
// none. A widget of any other kind, or one holding a value litho could not
// draw, is not known to be blank and stays.
//
// # Corpus evidence
//
//   - litho filestruct_1b, sigcms_2b, typedreads_1b: each kept an empty text
//     field or an unsigned signature field after flattening, and litho still
//     read it as a form field.
//   - All corpora, 617 files that mention a form: 32 flattened outputs that
//     kept a form field keep none.
func widgetDrawsNothing(ctx context.Context, doc *document.Document, alloc *writer.ObjAllocator, annotDict ast.PdfDict) bool {
	fieldType, value := inheritedFieldTypeAndValue(ctx, doc, alloc, annotDict)
	if fieldType == "Btn" && buttonOff(value) && inheritedFieldFlags(ctx, doc, alloc, annotDict)&buttonFlagPushbutton == 0 {
		return !toggleOffPaints(ctx, doc, annotDict)
	}
	if appearanceCharacteristicsPaint(ctx, doc, annotDict, true) {
		return false
	}
	switch fieldType {
	case "Tx", "Ch":
		switch v := value.(type) {
		case nil, ast.PdfNull:
			return true
		case ast.PdfString:
			return strings.TrimSpace(document.DecodePdfString(v)) == ""
		case ast.PdfArray:
			// A multiple-selection choice field lists its values (Table 231).
			return len(v) == 0
		}
		return false
	case "Btn":
		return buttonOff(value)
	case "Sig":
		return true
	}
	return false
}

// buttonOff reports whether a button field's value v leaves it off: no
// value, or the name Off (ISO 32000-1, 12.7.4.2.3).
func buttonOff(v ast.PdfObject) bool {
	switch v := v.(type) {
	case nil, ast.PdfNull:
		return true
	case ast.PdfName:
		return v == "" || v == "Off"
	}
	return false
}

// toggleOffPaints reports whether a check box or radio button that is off
// and stores no appearance for its state paints anything: its /MK
// background or border colour alone (ISO 32000-1, Table 189). Its caption
// /CA is the mark its on state shows, the character a check box draws in
// ZapfDingbats, so it is not drawn while the box is off.
//
// # Corpus evidence
//
//   - pdfjs f1040, prefilled_f1040, 160F-2019, bug1860602: each holds a
//     check box or radio button, off, with /AS /Off, no /Off appearance in
//     /AP /N and a /CA of "4" or "8", and no /BG or /BC; pdftoppm 26.11.0
//     draws the same pixels where the widget lies with annotations shown and
//     hidden, and draws the on-state mark of a checked widget of
//     bug1860602. Flattening refused the four documents.
func toggleOffPaints(ctx context.Context, doc *document.Document, annotDict ast.PdfDict) bool {
	return appearanceCharacteristicsPaint(ctx, doc, annotDict, false)
}

// appearanceCharacteristicsPaint reports whether the widget's /MK states
// something a viewer paints when it builds the widget's appearance: a background
// or border colour, and with captions set a caption or an icon (ISO 32000-1,
// Table 189).
func appearanceCharacteristicsPaint(ctx context.Context, doc *document.Document, annotDict ast.PdfDict, captions bool) bool {
	mk, err := document.ResolveDict(ctx, doc, annotDict["MK"])
	if err != nil || mk == nil {
		return false
	}
	for _, key := range []ast.PdfName{"BG", "BC"} {
		if colour, err := document.ResolveArray(ctx, doc, mk[key]); err == nil && len(colour) > 0 {
			return true
		}
	}
	if !captions {
		return false
	}
	for _, key := range []ast.PdfName{"CA", "RC", "AC"} {
		if caption, err := document.ResolveString(ctx, doc, mk[key]); err == nil && len(caption) > 0 {
			return true
		}
	}
	for _, key := range []ast.PdfName{"I", "RI", "IX"} {
		if _, has := mk[key]; has {
			return true
		}
	}
	return false
}

// formDefaultAppearance returns the interactive form's /DA string, the default
// appearance a field inherits when it declares none (ISO 32000-1, 12.7.3.3).
// The form is read from alloc first.
func formDefaultAppearance(ctx context.Context, doc *document.Document, alloc *writer.ObjAllocator, catalogDict ast.PdfDict) ast.PdfObject {
	acroForm, err := resolveDictAllocFirst(ctx, alloc, doc, catalogDict["AcroForm"])
	if err != nil || acroForm == nil {
		return nil
	}
	resolved, err := document.ResolveObject(ctx, doc, acroForm["DA"])
	if err != nil {
		return nil
	}
	if _, ok := resolved.(ast.PdfString); !ok {
		return nil
	}
	return resolved
}

// generatedAppearance builds an appearance stream for a widget that stores
// none, from the value the field holds and the default-appearance string that
// says how to draw it.
//
// ISO 32000-1, 12.7.3.3 has a viewer generate the appearance of a variable-text
// field from /V and /DA when the widget carries no /AP. Flattening drops the
// widget, so a document whose fields rely on that would lose every value it
// shows, and litho used to keep such widgets rather than lose them. Drawing the
// value instead lets the flatten finish the job.
//
// The value is drawn on a single line. A text or choice field draws its string;
// a button draws a check when its value names an on-state. A field of any other
// type, or one holding nothing to show, reports false so the caller keeps the
// widget as before.
//
// # Corpus evidence
//
//   - pdfjs annotation-tx.pdf: its fields rely on a generated appearance.
func generatedAppearance(
	ctx context.Context,
	doc *document.Document,
	alloc *writer.ObjAllocator,
	catalogDict ast.PdfDict,
	annotDict ast.PdfDict,
	inheritedDA ast.PdfObject,
	fonts *textFonts,
	width, height float64,
) (ast.PdfStream, bool, error) {
	if width <= 0 || height <= 0 {
		return ast.PdfStream{}, false, nil
	}

	// The background and border /MK states are painted under the value, as
	// a viewer paints them when it builds the appearance (ISO 32000-1,
	// 12.5.6.19, Table 189).
	boxOps := appearanceCharacteristicsOps(ctx, doc, annotDict, width, height)

	fieldType, value := inheritedFieldTypeAndValue(ctx, doc, alloc, annotDict)
	switch fieldType {
	case "Tx", "Ch":
		text := ""
		switch v := value.(type) {
		case ast.PdfString:
			text = choiceDisplayText(ctx, doc, alloc, annotDict, fieldType, document.DecodePdfString(v))
		case ast.PdfArray:
			// A multiple-selection choice field lists its values (ISO 32000-1,
			// Table 231), drawn as one line in the order it lists them.
			var shown []string
			for _, item := range v {
				if s, ok := item.(ast.PdfString); ok {
					shown = append(shown, choiceDisplayText(ctx, doc, alloc, annotDict, fieldType, document.DecodePdfString(s)))
				}
			}
			text = strings.Join(shown, ", ")
		}
		if strings.TrimSpace(text) == "" {
			if boxOps == "" {
				return ast.PdfStream{}, false, nil
			}
			return formXObject(boxOps, nil, width, height), true, nil
		}
		return textFieldAppearance(ctx, doc, alloc, catalogDict, annotDict, inheritedDA, fonts, boxOps, text, width, height)
	case "Btn":
		state := ""
		if n, ok := value.(ast.PdfName); ok {
			state = string(n)
		}
		if state == "" || state == "Off" {
			if boxOps == "" {
				return ast.PdfStream{}, false, nil
			}
			return formXObject(boxOps, nil, width, height), true, nil
		}
		return checkMarkAppearance(boxOps, width, height), true, nil
	}
	if boxOps != "" {
		return formXObject(boxOps, nil, width, height), true, nil
	}
	return ast.PdfStream{}, false, nil
}

// appearanceCharacteristicsOps draws the background and the border the
// widget's /MK states, as a viewer does when it builds the appearance (ISO
// 32000-1, 12.5.6.19, Table 189): the /BG colour fills the box, and the /BC
// colour strokes its edge at the /BS /W width (12.5.4, Table 166), 1 by
// default. An empty array is transparent. It returns "" when /MK paints
// neither.
func appearanceCharacteristicsOps(ctx context.Context, doc *document.Document, annotDict ast.PdfDict, width, height float64) string {
	mk, err := document.ResolveDict(ctx, doc, annotDict["MK"])
	if err != nil || mk == nil {
		return ""
	}
	var ops strings.Builder
	if fill, ok := colourOperator(ctx, doc, mk["BG"], false); ok {
		fmt.Fprintf(&ops, "q\n%s\n0 0 %s %s re\nf\nQ\n", fill, formatFloat(width), formatFloat(height))
	}
	if stroke, ok := colourOperator(ctx, doc, mk["BC"], true); ok {
		lineWidth := 1.0
		if bs, err := document.ResolveDict(ctx, doc, annotDict["BS"]); err == nil && bs != nil {
			if w, ok := bs["W"]; ok {
				if v := document.Float(w); v >= 0 {
					lineWidth = v
				}
			}
		}
		if lineWidth > 0 {
			inset := lineWidth / 2
			fmt.Fprintf(&ops, "q\n%s\n%s w\n%s %s %s %s re\nS\nQ\n", stroke, formatFloat(lineWidth),
				formatFloat(inset), formatFloat(inset), formatFloat(width-lineWidth), formatFloat(height-lineWidth))
		}
	}
	return ops.String()
}

// colourOperator returns the operator that sets a colour an /MK array
// states, for a fill or a stroke: g or G for one component, rg or RG for
// three, k or K for four (ISO 32000-1, Table 189). It reports false for a
// missing or empty array, which paints nothing.
func colourOperator(ctx context.Context, doc *document.Document, obj ast.PdfObject, stroke bool) (string, bool) {
	arr, err := document.ResolveArray(ctx, doc, obj)
	if err != nil || len(arr) == 0 {
		return "", false
	}
	var op string
	switch len(arr) {
	case 1:
		op = "g"
	case 3:
		op = "rg"
	case 4:
		op = "k"
	default:
		return "", false
	}
	if stroke {
		op = strings.ToUpper(op)
	}
	parts := make([]string, 0, len(arr)+1)
	for _, c := range arr {
		parts = append(parts, formatFloat(math.Max(0, math.Min(1, document.Float(c)))))
	}
	parts = append(parts, op)
	return strings.Join(parts, " "), true
}

// formXObject wraps body, drawn under the fonts resources, as a form XObject
// of the widget's size.
func formXObject(body string, fonts ast.PdfDict, width, height float64) ast.PdfStream {
	dict := ast.PdfDict{
		"Type":     ast.PdfName("XObject"),
		"Subtype":  ast.PdfName("Form"),
		"FormType": ast.PdfInt(1),
		"BBox": ast.PdfArray{
			ast.PdfInt(0), ast.PdfInt(0),
			ast.PdfReal(width), ast.PdfReal(height),
		},
	}
	if len(fonts) > 0 {
		dict["Resources"] = ast.PdfDict{"Font": fonts}
	}
	return ast.NewStream(dict, []byte(body))
}

// choiceDisplayText returns the text a choice field shows for its value
// value: the display text of the /Opt entry that pairs it as its export value
// (ISO 32000-1, 12.7.4.4, Table 231), or value itself. A field of another
// type shows its value.
func choiceDisplayText(ctx context.Context, doc *document.Document, alloc *writer.ObjAllocator, annotDict ast.PdfDict, fieldType ast.PdfName, value string) string {
	if fieldType != "Ch" {
		return value
	}
	dict := annotDict
	seen := make(map[int]bool)
	for depth := 0; depth < maxFieldAncestorDepth && dict != nil; depth++ {
		if optObj, ok := dict["Opt"]; ok {
			opts, err := document.ResolveArray(ctx, doc, optObj)
			if err != nil {
				return value
			}
			for _, o := range opts {
				pair, err := document.ResolveArray(ctx, doc, o)
				if err != nil || len(pair) < 2 {
					continue
				}
				export, ok1 := pair[0].(ast.PdfString)
				display, ok2 := pair[1].(ast.PdfString)
				if ok1 && ok2 && document.DecodePdfString(export) == value {
					return document.DecodePdfString(display)
				}
			}
			return value
		}
		_, parent, ok := fieldParentAllocFirst(ctx, alloc, doc, dict, seen)
		if !ok {
			break
		}
		dict = parent
	}
	return value
}

// inheritedFieldTypeAndValue reads /FT and /V from the widget or the nearest
// ancestor that states them (ISO 32000-1, 12.7.3.1).
func inheritedFieldTypeAndValue(ctx context.Context, doc *document.Document, alloc *writer.ObjAllocator, annotDict ast.PdfDict) (ast.PdfName, ast.PdfObject) {
	var (
		fieldType ast.PdfName
		value     ast.PdfObject
	)
	dict := annotDict
	seen := make(map[int]bool)
	for depth := 0; depth < maxFieldAncestorDepth && dict != nil; depth++ {
		if fieldType == "" {
			if ft, err := document.ResolveName(ctx, doc, dict["FT"]); err == nil && ft != "" {
				fieldType = ft
			}
		}
		if value == nil {
			if v, ok := dict["V"]; ok {
				if resolved, err := document.ResolveObject(ctx, doc, v); err == nil {
					value = resolved
				}
			}
		}
		if fieldType != "" && value != nil {
			break
		}
		_, parent, ok := fieldParentAllocFirst(ctx, alloc, doc, dict, seen)
		if !ok {
			break
		}
		dict = parent
	}
	return fieldType, value
}

// textFieldAppearance draws a single line of text inside the widget's box.
//
// # Corpus evidence
//
//   - pdfjs issue12963.pdf: carries a Cyrillic value WinAnsi cannot express.
func textFieldAppearance(
	ctx context.Context,
	doc *document.Document,
	alloc *writer.ObjAllocator,
	catalogDict ast.PdfDict,
	annotDict ast.PdfDict,
	inheritedDA ast.PdfObject,
	fonts *textFonts,
	boxOps string,
	text string,
	width, height float64,
) (ast.PdfStream, bool, error) {
	fontName, size, colourOps := parseDefaultAppearance(widgetDefaultAppearance(ctx, doc, alloc, annotDict, inheritedDA))
	if size <= 0 {
		// An auto-sized field (0 Tf) leaves the size to the viewer. Fit the line
		// to the box, which is what a viewer does, and keep it readable.
		size = height * autoFontSizeRatio
		if size > autoFontSizeMax {
			size = autoFontSizeMax
		}
	}
	if size < autoFontSizeMin {
		size = autoFontSizeMin
	}
	if colourOps == "" {
		colourOps = "0 g"
	}
	// Sit the baseline so the line is vertically centred in the box, with a
	// small left inset so the glyphs do not touch the border.
	baseline := (height - size) / 2
	if baseline < 0 {
		baseline = 0
	}
	baseline += size * baselineDescenderRatio

	var (
		fontOperand string
		showText    string
		fontRes     ast.PdfDict
	)
	// The /DA font draws through WinAnsiEncoding, so the value has to be
	// expressible in it. A value that is not, such as a Cyrillic one, would
	// otherwise reach a viewer as raw UTF-8 bytes decoded one by one through
	// CP1252, i.e. mojibake: it is drawn with a program the fonts offer that
	// covers it, embedded as a Type0 font, matched to the /DA font's family.
	if encoded, ok := winAnsiEncode(text); ok {
		res, resourceName := appearanceFont(ctx, doc, alloc, catalogDict, fontName)
		// The font name comes from the document's /DA, so it is spelled by the
		// writer: written raw, a name holding white space, a delimiter or a "#"
		// reads back as another name (ISO 32000-1, 7.3.5), and the Tf selects no
		// font. One holding a NUL has no spelling at all, and the widget stays.
		var operand bytes.Buffer
		if _, err := writer.SerializeName(&operand, ast.PdfName(resourceName)); err != nil {
			return ast.PdfStream{}, false, fmt.Errorf("the /DA names a font with no PDF spelling: %w", err)
		}
		fontOperand = operand.String()
		showText = escapePdfString(encoded)
		fontRes = ast.PdfDict{ast.PdfName(resourceName): res}
	} else {
		drawn, err := fonts.draw(ctx, alloc, doc, TextFontRequest{
			StandardFont: standardFontOf(ctx, doc, alloc, catalogDict, fontName),
			Text:         text,
		})
		if err != nil {
			return ast.PdfStream{}, false, err
		}
		fontOperand = "/" + drawn.resName
		showText = drawn.encoded
		fontRes = ast.PdfDict{ast.PdfName(drawn.resName): drawn.ref}
	}
	body := fmt.Sprintf("%s/Tx BMC\nq\nBT\n%s\n%s %s Tf\n%s %s Td\n%s Tj\nET\nQ\nEMC\n",
		boxOps,
		colourOps,
		fontOperand,
		formatFloat(size),
		formatFloat(textInsetX),
		formatFloat(baseline),
		showText,
	)
	return formXObject(body, fontRes, width, height), true, nil
}

// widgetDefaultAppearance returns the /DA string the widget draws its value
// with: its own, or the nearest ancestor field's, since /DA is inheritable
// (ISO 32000-1, 12.7.3.3), or else the form's, inheritedDA. A field shown by
// several widgets states it once, on the field.
func widgetDefaultAppearance(ctx context.Context, doc *document.Document, alloc *writer.ObjAllocator, annotDict ast.PdfDict, inheritedDA ast.PdfObject) string {
	dict := annotDict
	seen := make(map[int]bool)
	for depth := 0; depth < maxFieldAncestorDepth && dict != nil; depth++ {
		if s, err := document.ResolveString(ctx, doc, dict["DA"]); err == nil && s != "" {
			return document.DecodePdfString(s)
		}
		_, parent, ok := fieldParentAllocFirst(ctx, alloc, doc, dict, seen)
		if !ok {
			break
		}
		dict = parent
	}
	if s, ok := inheritedDA.(ast.PdfString); ok {
		return document.DecodePdfString(s)
	}
	return ""
}

// standardFontOf returns the standard 14 font the /DA font fontName stands
// for, to match a program to: the /BaseFont of the form's /DR font of that
// name, or Helvetica.
func standardFontOf(ctx context.Context, doc *document.Document, alloc *writer.ObjAllocator, catalogDict ast.PdfDict, fontName string) string {
	res, _ := appearanceFont(ctx, doc, alloc, catalogDict, fontName)
	dict, err := resolveDictAllocFirst(ctx, alloc, doc, res)
	if err != nil || dict == nil {
		return "Helvetica"
	}
	base, err := document.ResolveName(ctx, doc, dict["BaseFont"])
	if err != nil || base == "" {
		return "Helvetica"
	}
	return string(base)
}

// checkMarkAppearance draws the tick a checked button shows, in strokes rather
// than glyphs so it needs no font.
func checkMarkAppearance(boxOps string, width, height float64) ast.PdfStream {
	inset := math.Min(width, height) * checkMarkInset
	body := boxOps + fmt.Sprintf("q\n0 g\n%s w\n1 J\n1 j\n%s %s m\n%s %s l\n%s %s l\nS\nQ\n",
		formatFloat(math.Max(math.Min(width, height)*checkMarkStroke, 0.5)),
		formatFloat(inset), formatFloat(height/2),
		formatFloat(width/2-inset/2), formatFloat(inset),
		formatFloat(width-inset), formatFloat(height-inset),
	)
	dict := ast.PdfDict{
		"Type":     ast.PdfName("XObject"),
		"Subtype":  ast.PdfName("Form"),
		"FormType": ast.PdfInt(1),
		"BBox": ast.PdfArray{
			ast.PdfInt(0), ast.PdfInt(0),
			ast.PdfReal(width), ast.PdfReal(height),
		},
	}
	return ast.NewStream(dict, []byte(body))
}

// appearanceFont returns the font the generated appearance draws with and the
// name it is reached by inside the stream's own resources.
//
// The form's /DR holds the fonts a /DA names (ISO 32000-1, 12.7.2). When the
// document does not supply one, a standard Helvetica is written: the alternative
// is drawing nothing, and Helvetica is one of the standard 14 a viewer knows
// without embedding. That leaves the output short of a PDF/A font-embedding
// requirement, which remediation fixes separately.
func appearanceFont(
	ctx context.Context,
	doc *document.Document,
	alloc *writer.ObjAllocator,
	catalogDict ast.PdfDict,
	fontName string,
) (ast.PdfObject, string) {
	if fontName != "" {
		if acroForm, err := resolveDictAllocFirst(ctx, alloc, doc, catalogDict["AcroForm"]); err == nil && acroForm != nil {
			if dr, err := resolveDictAllocFirst(ctx, alloc, doc, acroForm["DR"]); err == nil && dr != nil {
				if fonts, err := resolveDictAllocFirst(ctx, alloc, doc, dr["Font"]); err == nil && fonts != nil {
					if fontObj, ok := fonts[ast.PdfName(fontName)]; ok {
						return fontObj, fontName
					}
				}
			}
		}
	}

	ref := alloc.Alloc(ast.PdfDict{
		"Type":     ast.PdfName("Font"),
		"Subtype":  ast.PdfName("Type1"),
		"BaseFont": ast.PdfName("Helvetica"),
		"Encoding": ast.PdfName("WinAnsiEncoding"),
	})
	return ref, fallbackFontName
}

// parseDefaultAppearance reads the font name, size and colour operators out of
// a /DA string such as "/Helv 9 Tf 0 g" (ISO 32000-1, 12.7.3.3).
//
// The colour is whatever precedes the g, rg or k operator, so a /DA stating a
// grey, RGB or CMYK fill is carried across unchanged.
//
// The font name is returned decoded ([daFontName]), as the /DR key it names is.
func parseDefaultAppearance(da string) (fontName string, size float64, colourOps string) {
	tokens := strings.Fields(da)
	for i, tok := range tokens {
		switch tok {
		case "Tf":
			if i >= 2 {
				fontName = daFontName(tokens[i-2])
				if v, err := strconv.ParseFloat(tokens[i-1], 64); err == nil {
					size = v
				}
			}
		case "g", "rg", "k":
			operands := colourOperandCount(tok)
			if i >= operands {
				colourOps = strings.Join(tokens[i-operands:i+1], " ")
			}
		}
	}
	return fontName, size, colourOps
}

// daFontName decodes the name a /DA writes before its Tf. A /DA holds
// content-stream operators (ISO 32000-1, 12.7.3.3), so its font name is a name
// object whose "#" escapes the lexer decodes (ISO 32000-1, 7.3.5), and the /DR
// font dictionary it selects from is keyed by the decoded name: "/Helv#20Bold"
// names the key "Helv Bold".
//
// The token is split at white space only, so it can hold more than one name:
// "//Helvetica" is the empty name and the name Helvetica, and Tf takes the one
// next to its size. The last name in the token is therefore the font. A token
// holding no name keeps its spelling, less a leading solidus.
//
// # Corpus evidence
//
//   - All corpora: 13 files write a /DA font token this changes, each a
//     "//Helvetica" style run on an annotation flattening does not draw, so
//     flattening them writes the same content.
func daFontName(tok string) string {
	lex := lexer.NewLexer(ioat.NewReader(strings.NewReader(tok), int64(len(tok)), 0))
	name, found := "", false
	for range len(tok) {
		t, err := lex.NextToken()
		if err != nil || t.Type == lexer.TokenEOF {
			break
		}
		if t.Type == lexer.TokenName {
			name, found = strings.TrimPrefix(t.Value, "/"), true
		}
	}
	if !found {
		return strings.TrimPrefix(tok, "/")
	}
	return name
}

// colourOperandCount returns how many numbers a fill-colour operator takes.
func colourOperandCount(op string) int {
	switch op {
	case "g":
		return 1
	case "rg":
		return 3
	case "k":
		return 4
	}
	return 0
}

// winAnsiEncode renders s in the encoding the generated appearance's font
// declares, and reports whether every character could be expressed.
//
// ISO 32000-1, Annex D.2 defines WinAnsiEncoding, which covers Latin text and
// nothing else. A caller that cannot express its value must not draw it: the
// bytes would be decoded one per character and shown as mojibake.
func winAnsiEncode(s string) ([]byte, bool) {
	out, err := charmap.Windows1252.NewEncoder().Bytes([]byte(s))
	if err != nil {
		return nil, false
	}
	return out, true
}

// escapePdfString renders s as a PDF literal string, escaping the three
// characters that would otherwise end it or start an escape (ISO 32000-1,
// 7.3.4.2).
func escapePdfString(s []byte) string {
	var b strings.Builder
	b.WriteByte('(')
	for i := range s {
		switch s[i] {
		case '\\', '(', ')':
			b.WriteByte('\\')
			b.WriteByte(s[i])
		case '\n', '\r':
			// A generated appearance draws one line; a newline inside the value
			// would otherwise break the string across the content stream.
			b.WriteByte(' ')
		default:
			b.WriteByte(s[i])
		}
	}
	b.WriteByte(')')
	return b.String()
}

// formatFloat writes a number the way a content stream expects: no exponent,
// no trailing zeros, and no floating-point noise. Rounding to four decimals is
// far finer than a PDF unit (1/72 inch) can show and keeps the output
// byte-identical between runs.
func formatFloat(v float64) string {
	s := strconv.FormatFloat(v, 'f', 4, 64)
	s = strings.TrimRight(s, "0")
	return strings.TrimSuffix(s, ".")
}

// generatedWidgetAppearance measures the widget and draws its value into a form
// XObject sized to match.
func generatedWidgetAppearance(
	ctx context.Context,
	doc *document.Document,
	alloc *writer.ObjAllocator,
	catalogDict ast.PdfDict,
	annotDict ast.PdfDict,
	inheritedDA ast.PdfObject,
	fonts *textFonts,
) (ast.PdfStream, bool, error) {
	rect, err := document.ResolveArray(ctx, doc, annotDict["Rect"])
	if err != nil || len(rect) < 4 {
		// A widget whose /Rect does not resolve has nowhere to be drawn: it
		// is not built, and the caller decides whether it showed anything.
		return ast.PdfStream{}, false, nil //nolint:nilerr // an unreadable /Rect is a widget with no place, not a failure of the flatten
	}
	rect = document.ResolveRectangle(ctx, doc, rect)
	width := math.Abs(document.Float(rect[2]) - document.Float(rect[0]))
	height := math.Abs(document.Float(rect[3]) - document.Float(rect[1]))
	return generatedAppearance(ctx, doc, alloc, catalogDict, annotDict, inheritedDA, fonts, width, height)
}
