package mutations

import (
	"context"
	"log/slog"
	"maps"

	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/core/ast"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/core/document"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/core/writer"
)

// maxDestTreeDepth caps /Names/Dests recursion in [pruneDestNameTree].
// Anti-DoS guard, not spec-mandated: real trees nest two or three levels;
// 64 mirrors maxAttachmentTreeDepth and maxNameTreeDepth in
// internal/core/document.
const maxDestTreeDepth = 64

// maxOutlineDepth caps the outline walk in [pruneOutlineItems]. Anti-DoS guard,
// not spec-mandated: a real outline nests a handful of levels, and a crafted
// /First or /Next cycle must not hang the writer. The walk also tracks visited
// items, so this bounds nesting rather than repetition.
const maxOutlineDepth = 64

// maxDestChainDepth caps how far [destTargetsRemoved] follows a destination
// through indirect references and /D indirection. Anti-DoS guard, not
// spec-mandated: ISO 32000-1, 12.3.2.2 allows one level of each, so 8 leaves
// ample room while bounding a reference cycle.
const maxDestChainDepth = 8

// removedPageSet returns the object numbers of the pages a rebuild drops.
//
// A page kept at one index and dropped at another is not removed: a split may
// repeat a page, and the object still belongs to the output.
func removedPageSet(allPages []*document.Page, keptIndices []int) map[int]bool {
	keptNums := make(map[int]bool, len(keptIndices))
	for _, idx := range keptIndices {
		keptNums[allPages[idx].Ref.ObjectNum] = true
	}
	removed := make(map[int]bool)
	for _, page := range allPages {
		if keptNums[page.Ref.ObjectNum] {
			continue
		}
		removed[page.Ref.ObjectNum] = true
	}
	return removed
}

// unselectedPages returns the object numbers of the source pages an operation
// does not take, the shape [removedPageSet] gives when the selection is a slice
// of pages rather than a slice of indices.
func unselectedPages(allPages, selected []*document.Page) map[int]bool {
	keptNums := make(map[int]bool, len(selected))
	for _, page := range selected {
		keptNums[page.Ref.ObjectNum] = true
	}
	removed := make(map[int]bool)
	for _, page := range allPages {
		if !keptNums[page.Ref.ObjectNum] {
			removed[page.Ref.ObjectNum] = true
		}
	}
	return removed
}

// destTargetsRemoved reports whether dest is an explicit destination whose page
// reference names a page the rebuild dropped.
//
// Named and byte-string destinations resolve through the tables this file
// prunes, so they need no separate check: an entry that survives points at a
// page that survives.
//
// # Corpus evidence
//
//   - All corpora, 5163 files: one file uses the integer page-number form of
//     an explicit destination, which is why it is left alone.
func destTargetsRemoved(ctx context.Context, doc *document.Document, dest ast.PdfObject, removed map[int]bool, depth int) bool {
	if depth > maxDestChainDepth || dest == nil {
		return false
	}
	switch d := dest.(type) {
	case ast.PdfIndirectRef:
		obj, err := document.ResolveObject(ctx, doc, d)
		if err != nil {
			return false
		}
		return destTargetsRemoved(ctx, doc, obj, removed, depth+1)
	case ast.PdfDict:
		return destTargetsRemoved(ctx, doc, d["D"], removed, depth+1)
	case ast.PdfArray:
		if len(d) == 0 {
			return false
		}
		// ISO 32000-1, 12.3.2.2: the first element of an explicit destination is
		// an indirect reference to the page, and the reference follows the page
		// object, so a destination that survives keeps naming what it named.
		//
		// The integer form names a zero-based page number, and the reader
		// accepts it for this document too (see
		// [document.ResolveDestinationPage]) because producers write it that
		// way. It cannot be checked here: this pass knows which page objects
		// went, not which index each one held, so an integer destination is
		// left alone. It is rare enough to leave alone and the page it names is
		// still a page; remapping the index would need the original page order
		// threaded through every caller of this pass.
		ref, isRef := d[0].(ast.PdfIndirectRef)
		return isRef && removed[ref.ObjectNum]
	}
	return false
}

// annotTargetsRemoved reports whether an annotation's destination, given either
// directly as /Dest or through a /GoTo action, names a removed page.
func annotTargetsRemoved(ctx context.Context, doc *document.Document, annot ast.PdfDict, removed map[int]bool) bool {
	if destTargetsRemoved(ctx, doc, annot["Dest"], removed, 0) {
		return true
	}
	action, err := document.ResolveDict(ctx, doc, annot["A"])
	if err != nil || action == nil {
		return false
	}
	if subtype, _ := action["S"].(ast.PdfName); subtype != "GoTo" {
		return false
	}
	return destTargetsRemoved(ctx, doc, action["D"], removed, 0)
}

// pruneLinkAnnots clears the destinations on a kept page that name a removed
// page, rewriting /Annots in pageDict.
//
// The removed page keeps the annotation as its own audience: an /Annots entry
// is a reachable reference, so leaving it behind writes the deleted page, and
// its content stream, back into the output.
//
// A link whose destination is gone has nothing left to do and is dropped, which
// is what qpdf and pdfcpu do with one. Any other annotation is kept and only
// loses the destination: a widget is a form control the page still paints (ISO
// 32000-1, 12.5.6.19), and deleting it over a stale /A would take a field off a
// page the caller asked to keep.
func pruneLinkAnnots(ctx context.Context, alloc *writer.ObjAllocator, doc *document.Document, pageDict ast.PdfDict, removed map[int]bool) {
	annotsObj, ok := pageDict["Annots"]
	if !ok {
		return
	}
	arr, err := document.ResolveArray(ctx, doc, annotsObj)
	if err != nil {
		doc.Logger.Debug("mutations: resolving /Annots while pruning destinations", slog.Any("err", err))
		return
	}

	kept := make(ast.PdfArray, 0, len(arr))
	changed := false
	for _, entry := range arr {
		annot, resolveErr := document.ResolveDict(ctx, doc, entry)
		if resolveErr != nil || annot == nil || !annotTargetsRemoved(ctx, doc, annot, removed) {
			kept = append(kept, entry)
			continue
		}
		changed = true
		if subtype, _ := annot["Subtype"].(ast.PdfName); subtype == "Link" {
			continue
		}
		kept = append(kept, stripAnnotDestination(alloc, entry, annot))
	}
	if !changed {
		return
	}

	if ref, isRef := annotsObj.(ast.PdfIndirectRef); isRef {
		alloc.AllocAt(ref.ObjectNum, kept)
		return
	}
	pageDict["Annots"] = kept
}

// stripAnnotDestination returns the annotation without the /Dest and /A that
// named a removed page, queueing the rewrite when the annotation is indirect.
func stripAnnotDestination(alloc *writer.ObjAllocator, entry ast.PdfObject, annot ast.PdfDict) ast.PdfObject {
	newAnnot := make(ast.PdfDict, len(annot))
	maps.Copy(newAnnot, annot)
	delete(newAnnot, "Dest")
	delete(newAnnot, "A")

	if ref, isRef := entry.(ast.PdfIndirectRef); isRef {
		alloc.AllocAt(ref.ObjectNum, newAnnot)
		return entry
	}
	return newAnnot
}

// droppedPageAnnots returns the annotations that live only on pages the
// operation removes.
//
// An annotation listed by both a kept and a removed page belongs to the output,
// so it is not dropped. The pages are read from alloc first, as earlier stages
// staged them; a nil alloc reads the document alone.
func droppedPageAnnots(ctx context.Context, alloc *writer.ObjAllocator, doc *document.Document, allPages []*document.Page, removed map[int]bool) map[int]bool {
	kept := make(map[int]bool)
	dropped := make(map[int]bool)
	for _, page := range allPages {
		target := kept
		if removed[page.Ref.ObjectNum] {
			target = dropped
		}
		pageDict := page.Dict
		if alloc != nil {
			pageDict = latestPageDict(alloc, page)
		}
		annotsObj, hasAnnots := pageDict["Annots"]
		if !hasAnnots {
			continue
		}
		arr, err := resolveArrayAllocFirst(ctx, alloc, doc, annotsObj)
		if err != nil {
			continue
		}
		for _, entry := range arr {
			if ref, isRef := entry.(ast.PdfIndirectRef); isRef {
				target[ref.ObjectNum] = true
			}
		}
	}
	for num := range kept {
		delete(dropped, num)
	}
	return dropped
}

// fieldKidOverrides walks the interactive form and filters every field's /Kids
// down to the widgets that survive, returning the patched fields by source
// object number. The catalog's /AcroForm /Fields array is keyed by the catalog's
// own object number when it needs filtering too.
//
// A field groups the widgets that present it on each page (ISO 32000-1,
// 12.7.3.1), and every widget names its page in /P. Keeping a widget whose page
// is gone therefore keeps the page. Only the dead widgets go; the field itself
// stays, because it may carry the value the form was filled with.
//
// The form and its fields are read from alloc first, as earlier stages staged
// them, so a field is rewritten from the value an edit gave it; a nil alloc
// reads the document alone. A form edit queues the form afresh, and reading the
// source's instead found none at its number, so the dead widgets stayed and
// carried the deleted page into the output.
//
// # Corpus evidence
//
//   - govdocs thread_100_100852.pdf: extracting nine pages dragged 47
//     unextracted pages and 510 KB of their content into the output, reachable
//     as /Pages/Kids[0]/Annots[0]/Parent/Kids[4]/P.
func fieldKidOverrides(
	ctx context.Context,
	alloc *writer.ObjAllocator,
	doc *document.Document,
	catalogDict ast.PdfDict,
	droppedAnnots map[int]bool,
) (map[int]ast.PdfObject, bool) {
	overrides := make(map[int]ast.PdfObject)
	if len(droppedAnnots) == 0 {
		return overrides, false
	}
	acroForm, err := resolveDictAllocFirst(ctx, alloc, doc, catalogDict["AcroForm"])
	if err != nil || acroForm == nil {
		return overrides, false
	}
	fields, err := resolveArrayAllocFirst(ctx, alloc, doc, acroForm["Fields"])
	if err != nil {
		return overrides, false
	}

	kept := make(ast.PdfArray, 0, len(fields))
	rootsChanged := false
	truncated := false
	for _, entry := range fields {
		if ref, isRef := entry.(ast.PdfIndirectRef); isRef && droppedAnnots[ref.ObjectNum] {
			// A field merged with its only widget (ISO 32000-1, 12.5.6.19):
			// the page is gone, so the field goes with it.
			rootsChanged = true
			continue
		}
		if pruneFieldKids(ctx, alloc, doc, entry, droppedAnnots, overrides, 0) {
			truncated = true
		}
		kept = append(kept, entry)
	}
	if rootsChanged {
		newForm := make(ast.PdfDict, len(acroForm))
		maps.Copy(newForm, acroForm)
		newForm["Fields"] = kept
		if ref, isRef := catalogDict["AcroForm"].(ast.PdfIndirectRef); isRef {
			overrides[ref.ObjectNum] = newForm
		}
	}
	return overrides, truncated
}

// pruneFieldKids filters one field's /Kids and recurses into the survivors,
// reporting whether the walk stopped at its depth bound with kids unread.
func pruneFieldKids(
	ctx context.Context,
	alloc *writer.ObjAllocator,
	doc *document.Document,
	fieldObj ast.PdfObject,
	droppedAnnots map[int]bool,
	overrides map[int]ast.PdfObject,
	depth int,
) bool {
	truncated := false
	pruneFieldKidsAt(ctx, alloc, doc, fieldObj, droppedAnnots, overrides, make(map[int]bool), depth, &truncated)
	return truncated
}

// pruneFieldKidsAt is [pruneFieldKids] carrying the fields already walked.
//
// visited bounds a crafted field tree. The walk fans out over /Kids, so the
// depth bound caps the work at branch^depth rather than at depth: a field whose
// /Kids names the same child twice costs 2^32 while nesting only 32 deep.
// Refusing the repeat cannot change the answer, because a second visit
// recomputes the identical entries in overrides under the same object numbers,
// so this is a limit rather than a repair.
//
// Every field here is an indirect object already, since a direct one is
// rejected below: it has no object number to write an override for.
//
// The bound reads maxFieldParentDepth, which is named for the /Parent ASCENT
// in acroform_split_merge.go, while this walk descends /Kids. That is a name
// mismatch, not a wrong limit: a field tree is a handful of levels deep either
// way (ISO 32000-1, 12.7.3), and 32 sits far above it. See that file's note for
// the measurement and for the rest of the family, which carries the same
// confusion under three different names.
func pruneFieldKidsAt(
	ctx context.Context,
	alloc *writer.ObjAllocator,
	doc *document.Document,
	fieldObj ast.PdfObject,
	droppedAnnots map[int]bool,
	overrides map[int]ast.PdfObject,
	visited map[int]bool,
	depth int,
	truncated *bool,
) {
	// Stopping here leaves the widgets below still listed in their field's
	// /Kids, and each names its page in /P, so the deleted page stays reachable.
	if depth > maxFieldParentDepth {
		*truncated = true
		return
	}
	ref, isRef := fieldObj.(ast.PdfIndirectRef)
	if !isRef {
		return
	}
	if visited[ref.ObjectNum] {
		return
	}
	visited[ref.ObjectNum] = true
	field, err := resolveDictAllocFirst(ctx, alloc, doc, fieldObj)
	if err != nil || field == nil {
		return
	}
	kidsObj, hasKids := field["Kids"]
	if !hasKids {
		return
	}
	kids, err := resolveArrayAllocFirst(ctx, alloc, doc, kidsObj)
	if err != nil {
		return
	}

	kept := make(ast.PdfArray, 0, len(kids))
	for _, kid := range kids {
		if kidRef, kidIsRef := kid.(ast.PdfIndirectRef); kidIsRef && droppedAnnots[kidRef.ObjectNum] {
			continue
		}
		pruneFieldKidsAt(ctx, alloc, doc, kid, droppedAnnots, overrides, visited, depth+1, truncated)
		kept = append(kept, kid)
	}
	if len(kept) == len(kids) {
		return
	}

	if arrRef, arrIsRef := kidsObj.(ast.PdfIndirectRef); arrIsRef {
		overrides[arrRef.ObjectNum] = kept
		return
	}
	newField := make(ast.PdfDict, len(field))
	maps.Copy(newField, field)
	newField["Kids"] = kept
	overrides[ref.ObjectNum] = newField
}

// pageDestOverrides returns pre-patched source objects for [writer.Copier], so
// a copy never follows a destination into a page it leaves out, and every link
// it keeps opens the page it opened in its source.
//
// Pruning after the copy would be too late. The copier walks references, so a
// link naming an unextracted page pulls that page, and its content stream, into
// the output.
//
// A destination given by name is replaced by the explicit destination the
// source's name tables map it to (ISO 32000-1, 12.3.2.3), before the check. An
// explicit destination names its page object, which the copy follows to the
// page's copy. A name only reads through the output's name tables, which a
// merge shares between sources and keeps the first source's entry for a name
// two of them use (see [rebuildDestinations]), so a link naming it could open
// the other source's page. A name that cannot be resolved is left as it is.
//
// removed holds the object numbers of the pages of doc the output leaves out,
// nil when it keeps them all. It adds to overrides rather than replacing it,
// so a page already patched there (by [pageCopyOverrides]) keeps that edit.
//
// # Corpus evidence
//
//   - govdocs thread_100_100852.pdf: extracting nine pages carried seventeen
//     unextracted ones along, and the text of page 26 was recoverable from a
//     file that was supposed to hold pages 2 to 10.
func pageDestOverrides(ctx context.Context, doc *document.Document, keptPages []*document.Page, removed map[int]bool, overrides map[int]ast.PdfObject) {
	named := make(map[string]ast.PdfArray)
	for _, page := range keptPages {
		pageDict := page.Dict
		if patched, alreadyPatched := overrides[page.Ref.ObjectNum].(ast.PdfDict); alreadyPatched {
			pageDict = patched
		}
		annotsObj, hasAnnots := pageDict["Annots"]
		if !hasAnnots {
			continue
		}
		arr, err := document.ResolveArray(ctx, doc, annotsObj)
		if err != nil {
			doc.Logger.Debug("mutations: resolving /Annots for copy overrides", slog.Any("err", err))
			continue
		}

		kept := make(ast.PdfArray, 0, len(arr))
		changed := false
		for _, entry := range arr {
			annot, resolveErr := document.ResolveDict(ctx, doc, entry)
			if resolveErr != nil || annot == nil {
				kept = append(kept, entry)
				continue
			}
			explicit, rewritten := explicitAnnotDest(ctx, doc, annot, named)
			if !annotTargetsRemoved(ctx, doc, explicit, removed) {
				if !rewritten {
					kept = append(kept, entry)
					continue
				}
				kept = append(kept, overrideAnnot(overrides, entry, explicit))
				if _, isRef := entry.(ast.PdfIndirectRef); !isRef {
					changed = true
				}
				continue
			}
			changed = true
			if subtype, _ := annot["Subtype"].(ast.PdfName); subtype == "Link" {
				continue
			}
			stripped := maps.Clone(explicit)
			delete(stripped, "Dest")
			delete(stripped, "A")
			kept = append(kept, overrideAnnot(overrides, entry, stripped))
		}
		if !changed {
			continue
		}

		if ref, isRef := annotsObj.(ast.PdfIndirectRef); isRef {
			overrides[ref.ObjectNum] = kept
			continue
		}
		newPage := make(ast.PdfDict, len(pageDict))
		maps.Copy(newPage, pageDict)
		newPage["Annots"] = kept
		overrides[page.Ref.ObjectNum] = newPage
	}
}

// overrideAnnot returns the /Annots entry that stands for annot, the patched
// copy of the annotation entry names: entry itself, with annot registered in
// overrides under its object number, when the annotation is indirect, and
// annot when the array spells it out.
func overrideAnnot(overrides map[int]ast.PdfObject, entry ast.PdfObject, annot ast.PdfDict) ast.PdfObject {
	if ref, isRef := entry.(ast.PdfIndirectRef); isRef {
		overrides[ref.ObjectNum] = annot
		return entry
	}
	return annot
}

// explicitAnnotDest returns annot with its destination, given by name as /Dest
// or as the /D of a /GoTo action, replaced by the explicit destination the name
// maps to, and reports whether it replaced one. An annotation that names no
// destination, or one no table of doc maps, is returned as it is.
//
// The action is written into the copy directly: an indirect action can be
// shared with an annotation of a page the copy leaves alone.
func explicitAnnotDest(ctx context.Context, doc *document.Document, annot ast.PdfDict, named map[string]ast.PdfArray) (ast.PdfDict, bool) {
	if dest, ok := explicitDest(ctx, doc, annot["Dest"], named); ok {
		out := maps.Clone(annot)
		out["Dest"] = dest
		return out, true
	}
	action, err := document.ResolveDict(ctx, doc, annot["A"])
	if err != nil || action == nil {
		return annot, false
	}
	if subtype, _ := action["S"].(ast.PdfName); subtype != "GoTo" {
		return annot, false
	}
	dest, ok := explicitDest(ctx, doc, action["D"], named)
	if !ok {
		return annot, false
	}
	newAction := maps.Clone(action)
	newAction["D"] = dest
	out := maps.Clone(annot)
	out["A"] = newAction
	return out, true
}

// explicitDest returns the explicit destination a named destination maps to,
// looked up as [document.ResolveNamedDest] does, and false when dest is no name
// or byte string or names nothing. named memoises the lookups of one copy, a
// miss included: a table of contents names each heading from several links.
func explicitDest(ctx context.Context, doc *document.Document, dest ast.PdfObject, named map[string]ast.PdfArray) (ast.PdfArray, bool) {
	if dest == nil {
		return nil, false
	}
	resolved, err := document.ResolveObject(ctx, doc, dest)
	if err != nil {
		return nil, false
	}
	var name string
	switch v := resolved.(type) {
	case ast.PdfName:
		name = string(v)
	case ast.PdfString:
		name = string(v)
	default:
		return nil, false
	}
	arr, seen := named[name]
	if !seen {
		arr, err = document.ResolveNamedDest(ctx, doc, name)
		if err != nil {
			doc.Logger.Debug("mutations: resolving a named destination", slog.String("name", name), slog.Any("err", err))
			arr = nil
		}
		named[name] = arr
	}
	return arr, len(arr) > 0
}

// pruneOutlineDestinations strips the destinations of outline items that name a
// removed page, walking the whole tree.
//
// The item itself stays. Its /Dest and /A are both optional (ISO 32000-1, Table
// 153), so a bookmark that keeps its title and its place in the tree is valid,
// while unlinking it would mean repairing /First, /Last, /Next, /Prev and /Count
// around the hole. The destination has to go regardless: it reaches the deleted
// page, which is enough to write that page into the output.
// It reports whether the walk stopped at its depth bound with items unread.
//
// The outline is read as earlier stages staged it, from alloc first: an
// outline edit queues a new tree at new object numbers, and walking the
// source's instead left that tree naming the deleted page.
//
// # Corpus evidence
//
//   - govdocs thread_000_000761.pdf: an outline destination wrote 2196 bytes
//     of the deleted page into the output.
func pruneOutlineDestinations(
	ctx context.Context,
	alloc *writer.ObjAllocator,
	doc *document.Document,
	catalogDict ast.PdfDict,
	removed map[int]bool,
) bool {
	root, err := resolveDictAllocFirst(ctx, alloc, doc, catalogDict["Outlines"])
	if err != nil || root == nil {
		return false
	}
	visited := make(map[int]bool)
	truncated := false
	pruneOutlineItems(ctx, alloc, doc, root["First"], removed, visited, 0, &truncated)
	return truncated
}

// pruneOutlineItems walks one sibling chain and recurses into each item's
// children.
func pruneOutlineItems(
	ctx context.Context,
	alloc *writer.ObjAllocator,
	doc *document.Document,
	itemObj ast.PdfObject,
	removed map[int]bool,
	visited map[int]bool,
	depth int,
	truncated *bool,
) {
	// Stopping here leaves the items below holding /Dest and /A that name the
	// deleted page, which is enough to write that page into the output.
	if depth > maxOutlineDepth {
		*truncated = true
		return
	}
	for current := itemObj; current != nil; {
		ref, isRef := current.(ast.PdfIndirectRef)
		if !isRef || visited[ref.ObjectNum] {
			return
		}
		visited[ref.ObjectNum] = true

		item, err := resolveDictAllocFirst(ctx, alloc, doc, current)
		if err != nil || item == nil {
			return
		}
		if outlineTargetsRemoved(ctx, alloc, doc, item, removed) {
			newItem := make(ast.PdfDict, len(item))
			maps.Copy(newItem, item)
			delete(newItem, "Dest")
			delete(newItem, "A")
			alloc.AllocAt(ref.ObjectNum, newItem)
		}
		pruneOutlineItems(ctx, alloc, doc, item["First"], removed, visited, depth+1, truncated)
		current = item["Next"]
	}
}

// outlineTargetsRemoved reports whether an outline item's destination, given
// either as /Dest or through a /GoTo action read from alloc first, names a
// removed page.
func outlineTargetsRemoved(ctx context.Context, alloc *writer.ObjAllocator, doc *document.Document, item ast.PdfDict, removed map[int]bool) bool {
	if destTargetsRemoved(ctx, doc, item["Dest"], removed, 0) {
		return true
	}
	action, err := resolveDictAllocFirst(ctx, alloc, doc, item["A"])
	if err != nil || action == nil {
		return false
	}
	if subtype, _ := action["S"].(ast.PdfName); subtype != "GoTo" {
		return false
	}
	return destTargetsRemoved(ctx, doc, action["D"], removed, 0)
}

// pruneDestsDict filters the catalog's /Dests dictionary, the PDF 1.1 form of
// the named destination table (ISO 32000-1, 12.3.2.3).
func pruneDestsDict(ctx context.Context, doc *document.Document, dests ast.PdfDict, removed map[int]bool) (ast.PdfDict, bool) {
	kept := make(ast.PdfDict, len(dests))
	for name, dest := range dests {
		if destTargetsRemoved(ctx, doc, dest, removed, 0) {
			continue
		}
		kept[name] = dest
	}
	return kept, len(kept) != len(dests)
}

// nameTreeDropFunc decides what becomes of one name-tree value. It returns nil
// when the value goes, and otherwise the value to keep in its place, reporting
// whether that is a rewrite of it. A value with an object number of its own
// stays as it is, the function queuing any rewrite of it, or of an object it
// reaches, at that number: that is how a Web Capture content set keeps its
// entry while losing the pages it named. A value written inline has no number
// to rewrite it at, so its rewrite comes back and takes its place in the node.
type nameTreeDropFunc func(value ast.PdfObject) (kept ast.PdfObject, rewritten bool)

// dropWhen returns the [nameTreeDropFunc] that drops a value when gone reports
// true and keeps it as it is otherwise.
func dropWhen(gone func(value ast.PdfObject) bool) nameTreeDropFunc {
	return func(value ast.PdfObject) (ast.PdfObject, bool) {
		if gone(value) {
			return nil, false
		}
		return value, false
	}
}

// pruneDestNameTree filters a name tree in place, returning the object to store
// in the parent and whether anything was dropped or rewritten.
//
// Nodes keep their shape: only the /Names pairs change. A /Limits left wider
// than the keys that remain still contains every key below it, which is all a
// lookup needs (ISO 32000-1, 7.9.6).
// The third result reports that the walk stopped at its depth bound with part
// of the tree unread, so absence of a drop is not evidence there was nothing to
// drop.
func pruneDestNameTree(ctx context.Context, alloc *writer.ObjAllocator, doc *document.Document, nodeObj ast.PdfObject, drop nameTreeDropFunc) (ast.PdfObject, bool, bool) {
	truncated := false
	obj, dropped := pruneDestNameTreeAt(ctx, alloc, doc, nodeObj, drop, make(map[int]bool), 0, &truncated)
	return obj, dropped, truncated
}

// PruneNameTree drops from the name tree rooted at tree every value gone
// reports, as [pruneDestNameTree] does, reading objects from alloc first and
// queuing every node it rewrites in alloc at its own number. It returns the
// object to store in the parent in place of tree, which differs from tree only
// when the root node is written inline, whether anything was dropped, and
// whether the walk stopped at its depth bound with part of the tree unread.
func PruneNameTree(ctx context.Context, alloc *writer.ObjAllocator, doc *document.Document, tree ast.PdfObject, gone func(value ast.PdfObject) bool) (ast.PdfObject, bool, bool) {
	return pruneDestNameTree(ctx, alloc, doc, tree, dropWhen(gone))
}

// pruneDestNameTreeAt is [pruneDestNameTree] carrying the nodes already walked.
//
// visited mirrors the guard [document.LookupNameTree] applies to the same kind
// of structure: a name tree is a strict tree (ISO 32000-1, 7.9.6), so a /Kids
// entry reached twice is malformed. The depth bound does not stand in for it,
// because this walk fans out and a node whose /Kids names the same child twice
// costs 2^depth. Each kid is written back at its own index, so a repeated visit
// produces the same output and only the work explodes.
func pruneDestNameTreeAt(ctx context.Context, alloc *writer.ObjAllocator, doc *document.Document, nodeObj ast.PdfObject, drop nameTreeDropFunc, visited map[int]bool, depth int, truncated *bool) (ast.PdfObject, bool) {
	// Stopping here leaves the destinations below naming the deleted page, and
	// the rewrite copies whatever the catalog reaches.
	if depth > maxDestTreeDepth {
		*truncated = true
		return nodeObj, false
	}
	if ref, isRef := nodeObj.(ast.PdfIndirectRef); isRef {
		if visited[ref.ObjectNum] {
			return nodeObj, false
		}
		visited[ref.ObjectNum] = true
	}

	var node ast.PdfDict
	if ref, isRef := nodeObj.(ast.PdfIndirectRef); isRef {
		node = ResolveFromAllocOrDoc(ctx, alloc, doc, ref)
	}
	if node == nil {
		node, _ = document.ResolveDict(ctx, doc, nodeObj) // Best-effort: a nil node ends the branch.
	}
	if node == nil {
		return nodeObj, false
	}

	newNode := make(ast.PdfDict, len(node))
	maps.Copy(newNode, node)
	changed := false

	// A /Kids array written as an object of its own is walked once too: its
	// direct nodes can each name it again, which fans out 2^depth however
	// the nodes are marked ([document.VisitedBefore]).
	if kidsObj, hasKids := node["Kids"]; hasKids && !document.VisitedBefore(kidsObj, visited) {
		if kids, err := resolveArrayAllocFirst(ctx, alloc, doc, kidsObj); err == nil {
			newKids := make(ast.PdfArray, len(kids))
			for i, kid := range kids {
				newKid, kidChanged := pruneDestNameTreeAt(ctx, alloc, doc, kid, drop, visited, depth+1, truncated)
				newKids[i] = newKid
				changed = changed || kidChanged
			}
			if _, kidsAreDirect := kidsObj.(ast.PdfArray); kidsAreDirect {
				newNode["Kids"] = newKids
			}
		}
	}

	if namesObj, hasNames := node["Names"]; hasNames {
		if names, err := resolveArrayAllocFirst(ctx, alloc, doc, namesObj); err == nil {
			keptPairs := make(ast.PdfArray, 0, len(names))
			pairsChanged := false
			for i := 0; i+1 < len(names); i += 2 {
				kept, rewritten := drop(names[i+1])
				if kept == nil {
					pairsChanged = true
					continue
				}
				pairsChanged = pairsChanged || rewritten
				keptPairs = append(keptPairs, names[i], kept)
			}
			// An odd trailing key has no value and goes with the rebuild.
			if pairsChanged || len(keptPairs) != len(names) {
				changed = true
				if ref, isRef := namesObj.(ast.PdfIndirectRef); isRef {
					alloc.AllocAt(ref.ObjectNum, keptPairs)
				} else {
					newNode["Names"] = keptPairs
				}
			}
		}
	}

	if !changed {
		return nodeObj, false
	}
	if ref, isRef := nodeObj.(ast.PdfIndirectRef); isRef {
		alloc.AllocAt(ref.ObjectNum, newNode)
		return nodeObj, true
	}
	return newNode, true
}

// pruneCatalogDestinations drops the named destinations that point at pages a
// rebuild removed, rewriting the catalog when either table changes.
//
// The tables are read as earlier stages staged them, from alloc first. An
// attachment queues the catalog's /Names afresh at a new object number, and
// reading the source's instead left its /Dests naming the deleted page.
//
// # Corpus evidence
//
//   - govdocs thread_400_400912.pdf: an /OpenAction left pointing at a deleted
//     page held on to 17204 bytes of the page the deletion had just removed.
func pruneCatalogDestinations(
	ctx context.Context,
	alloc *writer.ObjAllocator,
	doc *document.Document,
	catalogRef ast.PdfIndirectRef,
	catalogDict ast.PdfDict,
	removed map[int]bool,
) bool {
	newCatalog := make(ast.PdfDict, len(catalogDict))
	maps.Copy(newCatalog, catalogDict)
	changed := false
	truncated := false

	// /OpenAction names the view the document opens on (ISO 32000-1, 12.3.2 and
	// Table 28), as a destination or a /GoTo action. Left pointing at a deleted
	// page it opens the file on a page that is not there, and the reference keeps
	// that page in the output.
	if openAction, hasOpen := catalogDict["OpenAction"]; hasOpen {
		targets := destTargetsRemoved(ctx, doc, openAction, removed, 0)
		if !targets {
			if action, err := resolveDictAllocFirst(ctx, alloc, doc, openAction); err == nil && action != nil {
				if subtype, _ := action["S"].(ast.PdfName); subtype == "GoTo" {
					targets = destTargetsRemoved(ctx, doc, action["D"], removed, 0)
				}
			}
		}
		if targets {
			delete(newCatalog, "OpenAction")
			changed = true
		}
	}

	if destsObj, hasDests := catalogDict["Dests"]; hasDests {
		if dests, err := resolveDictAllocFirst(ctx, alloc, doc, destsObj); err == nil && dests != nil {
			if kept, dropped := pruneDestsDict(ctx, doc, dests, removed); dropped {
				changed = true
				if ref, isRef := destsObj.(ast.PdfIndirectRef); isRef {
					alloc.AllocAt(ref.ObjectNum, kept)
				} else {
					newCatalog["Dests"] = kept
				}
			}
		}
	}

	if namesObj, hasNames := catalogDict["Names"]; hasNames {
		if names, err := resolveDictAllocFirst(ctx, alloc, doc, namesObj); err == nil && names != nil {
			if destsRoot, hasDestsRoot := names["Dests"]; hasDestsRoot {
				newRoot, dropped, destsTruncated := pruneDestNameTree(ctx, alloc, doc, destsRoot,
					dropWhen(func(value ast.PdfObject) bool {
						return destTargetsRemoved(ctx, doc, value, removed, 0)
					}))
				if destsTruncated {
					truncated = true
				}
				if dropped {
					changed = true
					if _, rootIsRef := destsRoot.(ast.PdfIndirectRef); !rootIsRef {
						newNames := make(ast.PdfDict, len(names))
						maps.Copy(newNames, names)
						newNames["Dests"] = newRoot
						if ref, isRef := namesObj.(ast.PdfIndirectRef); isRef {
							alloc.AllocAt(ref.ObjectNum, newNames)
						} else {
							newCatalog["Names"] = newNames
						}
					}
				}
			}
		}
	}

	if changed {
		alloc.AllocAt(catalogRef.ObjectNum, newCatalog)
	}
	return truncated
}
