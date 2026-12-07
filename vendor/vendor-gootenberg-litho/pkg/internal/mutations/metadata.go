package mutations

import (
	"context"
	"maps"

	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/core/ast"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/core/document"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/core/writer"
)

// Metadata holds document information dictionary fields.
type Metadata struct {
	Title        string
	Author       string
	Subject      string
	Keywords     string
	Creator      string
	Producer     string
	CreationDate string
	ModDate      string
}

// SetMetadata creates or replaces the /Info dictionary.
func SetMetadata(ctx context.Context, alloc *writer.ObjAllocator, doc *document.Document, meta Metadata) error {
	// Resolve the existing Info dict if any, through the allocator.
	//
	// Mutations queued on one writer share a single allocator and are applied
	// in order with no flush between them, so an earlier [ClearMetadata] in the
	// same write has already emptied this object. The contract that an empty
	// field preserves "the existing value" has to mean the value as it now
	// stands, not the one the file carried on disk: reading the document put
	// every field the caller asked to clear straight back into the output, and
	// reported success doing it. Clearing metadata is a privacy action, so that
	// restored exactly what was meant to be destroyed.
	//
	// [ResolveFromAllocOrDoc] rather than [LiveCatalogDict]: that one ignores a
	// pending value that is empty, because a catalog with no entries is not a
	// catalog. An /Info dictionary with no entries IS valid, and is precisely
	// what ClearMetadata leaves behind, so the empty guard must not apply here.
	var infoDict ast.PdfDict
	if infoObj, ok := doc.Index.Trailer["Info"]; ok {
		var existing ast.PdfDict
		if ref, isRef := infoObj.(ast.PdfIndirectRef); isRef {
			existing = ResolveFromAllocOrDoc(ctx, alloc, doc, ref)
		} else if d, err := document.ResolveDict(ctx, doc, infoObj); err == nil {
			existing = d
		}
		if existing != nil {
			infoDict = make(ast.PdfDict, len(existing))
			maps.Copy(infoDict, existing)
		}
	}
	if infoDict == nil {
		infoDict = make(ast.PdfDict)
	}

	// Apply non-empty fields.
	setInfoField(infoDict, "Title", meta.Title)
	setInfoField(infoDict, "Author", meta.Author)
	setInfoField(infoDict, "Subject", meta.Subject)
	setInfoField(infoDict, "Keywords", meta.Keywords)
	setInfoField(infoDict, "Creator", meta.Creator)
	setInfoField(infoDict, "Producer", meta.Producer)
	setInfoField(infoDict, "CreationDate", meta.CreationDate)
	setInfoField(infoDict, "ModDate", meta.ModDate)

	// Allocate as a new or replacement object.
	if infoRef, ok := doc.Index.Trailer["Info"].(ast.PdfIndirectRef); ok {
		alloc.AllocAt(infoRef.ObjectNum, infoDict)
	} else {
		ref := alloc.Alloc(infoDict)
		doc.Index.Trailer["Info"] = ref
	}

	return nil
}

func setInfoField(d ast.PdfDict, key, value string) {
	if value != "" {
		// /Info values are text strings (ISO 32000-1, 14.3.3), so they carry a
		// PDFDocEncoding or UTF-16BE payload, never raw UTF-8.
		d[ast.PdfName(key)] = document.EncodePdfString(value)
	}
}

// ClearMetadata removes all document metadata. It empties all /Info dictionary
// fields and removes the catalog /Metadata stream (XMP).
func ClearMetadata(ctx context.Context, alloc *writer.ObjAllocator, doc *document.Document) error {
	// Clear /Info dictionary: replace with an empty dict.
	if infoRef, ok := doc.Index.Trailer["Info"].(ast.PdfIndirectRef); ok {
		alloc.AllocAt(infoRef.ObjectNum, ast.PdfDict{})
	} else {
		ref := alloc.Alloc(ast.PdfDict{})
		doc.Index.Trailer["Info"] = ref
	}

	// Remove /Metadata from catalog.
	catalogRef, ok := CatalogRef(ctx, doc)
	if !ok {
		return nil
	}

	catalogDict := ResolveFromAllocOrDoc(ctx, alloc, doc, catalogRef)
	if catalogDict == nil {
		return nil
	}

	if _, hasMetadata := catalogDict["Metadata"]; hasMetadata {
		newCatalog := make(ast.PdfDict, len(catalogDict))
		maps.Copy(newCatalog, catalogDict)
		delete(newCatalog, ast.PdfName("Metadata"))
		alloc.AllocAt(catalogRef.ObjectNum, newCatalog)
	}

	return nil
}
