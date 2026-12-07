package semantics

import (
	"context"
	"fmt"
	"io"
	"log/slog"

	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/core/ast"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/core/document"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/models"
)

// Extract3DModels scans a page's annotations for /3D subtype annotations and
// returns metadata with a lazy Open accessor for each 3D data stream. The
// stream data is not decoded until the caller invokes Open.
func Extract3DModels(ctx context.Context, doc *document.Document, page *document.Page) ([]models.Model3D, error) {
	annotsObj, ok := page.Dict["Annots"]
	if !ok {
		return nil, nil
	}

	annotsArr, err := document.ResolveArray(ctx, doc, annotsObj)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve /Annots: %w", err)
	}

	if annotsArr == nil {
		return nil, nil
	}

	var results []models.Model3D
	modelIdx := 0

	for _, annotRef := range annotsArr {
		annotDict, err := document.ResolveDict(ctx, doc, annotRef)
		if err != nil {
			continue
		}

		if annotDict == nil {
			continue
		}

		// Check /Subtype is /3D.
		subtypeObj, ok := annotDict["Subtype"]
		if !ok {
			continue
		}
		subtypeName, err := document.ResolveName(ctx, doc, subtypeObj)
		if err != nil {
			doc.Logger.Debug("resolving 3D annotation subtype", slog.Any("err", err))
		}
		if subtypeName != "3D" {
			continue
		}

		// Extract the /3DD (3D Data) stream.
		ddObj, ok := annotDict["3DD"]
		if !ok {
			continue
		}

		stream, err := document.ResolveStream(ctx, doc, ddObj)
		if err != nil {
			continue
		}

		if stream.Dict == nil {
			continue
		}

		// Determine the 3D subtype: U3D or PRC.
		subtype, err := determine3DSubtype(ctx, doc, stream)
		if err != nil {
			continue
		}

		// Extract a name from the annotation if available.
		name := fmt.Sprintf("model_%d", modelIdx)
		if nmObj, ok := annotDict["NM"]; ok {
			nmStr, err := document.ResolveString(ctx, doc, nmObj)
			if err != nil {
				doc.Logger.Debug("resolving 3D annotation name", slog.Any("err", err))
			}
			if nmStr != "" {
				decoded := document.DecodePdfString(nmStr)
				if decoded != "" {
					name = decoded
				}
			}
		}

		results = append(results, models.Model3D{
			Name:    name,
			Subtype: subtype,
			Open:    doc.OpenFunc(stream),
		})
		modelIdx++
	}

	if len(results) == 0 {
		return nil, nil
	}
	return results, nil
}

// determine3DSubtype checks the stream dictionary to determine whether the
// 3D data is U3D or PRC format.
func determine3DSubtype(ctx context.Context, doc *document.Document, stream ast.PdfStream) (string, error) {
	// Check /Subtype on the 3D stream dictionary.
	if stObj, ok := stream.Dict["Subtype"]; ok {
		name, err := document.ResolveName(ctx, doc, stObj)
		if err != nil {
			doc.Logger.Debug("resolving 3D stream subtype", slog.Any("err", err))
		}
		switch name {
		case "U3D":
			return "U3D", nil
		case "PRC":
			return "PRC", nil
		}
	}

	// Check /Type as a fallback (some producers use /Type instead of /Subtype).
	if typeObj, ok := stream.Dict["Type"]; ok {
		name, err := document.ResolveName(ctx, doc, typeObj)
		if err != nil {
			doc.Logger.Debug("resolving 3D stream type", slog.Any("err", err))
		}
		switch name {
		case "U3D":
			return "U3D", nil
		case "PRC":
			return "PRC", nil
		case "3D":
			// Generic /Type /3D. Try to detect from magic bytes.
			return detect3DFromStream(ctx, doc, stream)
		}
	}

	// Last resort: check magic bytes of the raw stream data.
	return detect3DFromStream(ctx, doc, stream)
}

// detect3DFromStream reads only the first 4 bytes of a 3D stream to determine
// the format, avoiding loading the entire (potentially large) model into memory.
func detect3DFromStream(ctx context.Context, doc *document.Document, stream ast.PdfStream) (string, error) {
	rc, err := doc.NewStreamReader(ctx, stream)
	if err != nil {
		return "", fmt.Errorf("opening 3D stream: %w", err)
	}
	defer func() {
		if closeErr := rc.Close(); closeErr != nil {
			doc.Logger.Debug("closing 3D stream reader", slog.Any("err", closeErr))
		}
	}()
	var header [4]byte
	n, _ := io.ReadFull(rc, header[:])
	if n < 3 {
		return "U3D", nil // Too short to detect; default to U3D.
	}
	if header[0] == 'P' && header[1] == 'R' && header[2] == 'C' {
		return "PRC", nil
	}
	return "U3D", nil
}
