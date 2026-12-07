package mutations

import (
	"context"
	"fmt"
	"strings"

	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/core/ast"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/core/document"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/core/writer"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/typography/truetype"
)

// TextStampOptions holds everything needed to stamp a line of text on one
// or more pages. It is the internal form of the public TextStamp API in
// pkg/pdf.
type TextStampOptions struct {
	// Text is the string to draw. It is escaped for PDF literal syntax by
	// the stamp engine for standard fonts, and hex-encoded via the font's
	// Unicode→GID map for custom TTF fonts.
	Text string
	// X and Y are the position in points from the page's bottom-left
	// corner. When Rotation is non-zero, (X, Y) is the rotation origin. With
	// a Position, they offset the stamp from it instead.
	X, Y float64
	// Position places the box bounding the text's ink against a position of
	// each page (see [stampPlacement]). [PositionNone] places it by X and Y.
	Position StampPosition
	// FontSize is the text size in points. Zero defaults to 12.
	FontSize float64
	// Opacity is 0.0-1.0 where 1.0 is fully opaque. A zero value is
	// treated as 1.0 for back-compat with the original StampText API.
	Opacity float64
	// Color is the RGB fill color (0.0-1.0 components). The zero value
	// draws in black.
	Color [3]float64
	// Rotation is the counter-clockwise rotation in degrees around (X, Y).
	Rotation float64
	// StandardFont selects one of the 14 standard PDF Type1 fonts by its
	// /BaseFont name (e.g., "Helvetica", "Times-Roman"). Ignored if
	// TTFBytes is set.
	StandardFont ast.PdfName
	// Fonts offers the programs that draw the text when StandardFont cannot:
	// text outside WinAnsiEncoding. Nil offers none, and such text fails
	// with [ErrTextNotEncodable]. Ignored if TTFBytes is set.
	Fonts TextFontSource
	// TTFBytes embeds a TrueType font file. When set, the stamp uses a
	// Type0 composite font with Identity-H encoding and a generated
	// ToUnicode CMap.
	TTFBytes []byte
}

// CheckStandardFontText returns [ErrTextNotEncodable], wrapped, when a
// standard font cannot draw text: one of its characters lies outside
// WinAnsiEncoding (ISO 32000-1, Annex D.2), the encoding [StampText] writes a
// standard font's text in. It reads text alone, so a caller checks a stamp
// before it is applied.
func CheckStandardFontText(text string) error {
	if _, ok := winAnsiEncode(text); !ok {
		return fmt.Errorf("%w: %q", ErrTextNotEncodable, text)
	}
	return nil
}

// StampText draws a single line of text on the given 1-based page numbers.
// See [TextStampOptions] for the available parameters. If pageNums is
// empty, the stamp is applied to every page the document holds as alloc
// stages it (see [pagesToEdit]).
func StampText(
	ctx context.Context,
	alloc *writer.ObjAllocator,
	doc *document.Document,
	pages []*document.Page,
	opts TextStampOptions,
	pageNums []int,
) error {
	if err := finiteValues(map[string]float64{
		"x": opts.X, "y": opts.Y, "font size": opts.FontSize,
		"opacity": opts.Opacity, "rotation": opts.Rotation,
		"red": opts.Color[0], "green": opts.Color[1], "blue": opts.Color[2],
	}); err != nil {
		return err
	}
	if err := checkStampPosition(opts.Position); err != nil {
		return err
	}
	pages, pageNums = pagesToEdit(ctx, alloc, doc, pages, pageNums)
	if err := stampPagesInRange(pages, pageNums); err != nil {
		return err
	}

	fontSize := opts.FontSize
	if fontSize == 0 {
		fontSize = 12
	}

	// Allocate the font resource.
	var (
		fontRef     ast.PdfIndirectRef
		fontResName ast.PdfName
		encoded     string
		err         error
		// glyphs is what a placed stamp measures its text by.
		glyphs []inkGlyph
	)
	if len(opts.TTFBytes) > 0 {
		var f *embeddedTTF
		f, err = parseTTF(opts.TTFBytes)
		if err != nil {
			return fmt.Errorf("parsing TTF for stamp: %w", err)
		}

		if opts.Position != PositionNone {
			// Measured before subsetting, which replaces f.raw. A program
			// with CFF outlines reads them from its CFF table.
			var cffData []byte
			if data, err := truetype.CFFTable(opts.TTFBytes); err == nil {
				cffData = data
			}
			if glyphs, err = embeddedInkGlyphs(ctx, doc, f, cffData, opts.Text); err != nil {
				return err
			}
		}

		// Subset the raw TTF to just the glyphs referenced by the stamp
		// text (plus .notdef and any composite-glyph dependencies). The
		// subsetter reuses the parsed font's Unicode→GID map so text
		// encoding continues to work with the same embeddedTTF. On any
		// subsetting failure the stamp falls back to full embedding so it
		// still renders. Correctness over size.
		keepGIDs := collectUsedGIDs(opts.Text, f)
		if subsetBytes, subErr := subsetTTF(opts.TTFBytes, keepGIDs); subErr == nil {
			f.raw = subsetBytes
		} else if doc != nil {
			doc.Logger.Debug("TTF subsetting failed, falling back to full embedding",
				"err", subErr,
			)
		}

		fontRef = embedTTFFont(alloc, f)
		encoded = encodeTextAsGIDs(opts.Text, f)
		fontResName = ast.PdfName(fmt.Sprintf("StampF%d", fontRef.ObjectNum))
	} else {
		baseFont := opts.StandardFont
		if baseFont == "" {
			baseFont = "Helvetica"
		}
		fontDict := ast.PdfDict{
			"Type":     ast.PdfName("Font"),
			"Subtype":  ast.PdfName("Type1"),
			"BaseFont": baseFont,
		}
		// Symbol and ZapfDingbats use their built-in encodings; all other
		// standard fonts use WinAnsiEncoding so extended Latin characters
		// render correctly.
		if baseFont != "Symbol" && baseFont != "ZapfDingbats" {
			fontDict["Encoding"] = ast.PdfName("WinAnsiEncoding")
		}
		fontRef = alloc.Alloc(fontDict)
		fontResName = ast.PdfName(fmt.Sprintf("StampF%d", fontRef.ObjectNum))

		// A standard font draws through WinAnsiEncoding, so the text has to be
		// written in it. Emitting the Go string's UTF-8 bytes instead put two
		// bytes on the page for every accented character and a viewer decoded
		// each one separately: stamping "Café" produced "CafÃ©", and a Cyrillic
		// stamp came out as mojibake end to end. A caller whose text this
		// encoding cannot express is refused rather than handed a corrupted
		// page.
		winAnsi, encodable := winAnsiEncode(opts.Text)
		switch {
		case encodable:
			encoded = "(" + escapePDFString(string(winAnsi)) + ")"
			if opts.Position != PositionNone {
				glyphs = standardInkGlyphs(string(baseFont), winAnsi)
			}
		case opts.Fonts == nil:
			return CheckStandardFontText(opts.Text)
		default:
			// A program the fonts offer that covers the text draws it,
			// embedded as a Type0 font matched to the standard font's family.
			fonts := newTextFonts(opts.Fonts)
			drawn, err := fonts.draw(ctx, alloc, doc, TextFontRequest{StandardFont: string(baseFont), Text: opts.Text})
			if err != nil {
				return err
			}
			if opts.Position != PositionNone {
				// Measured before finish writes the program's subset.
				if glyphs, err = embeddedInkGlyphs(ctx, doc, drawn.font.embeddedTTF, drawn.font.cff, opts.Text); err != nil {
					return err
				}
			}
			if err := fonts.finish(ctx, alloc, doc); err != nil {
				return err
			}
			fontRef, fontResName, encoded = drawn.ref, ast.PdfName(drawn.resName), drawn.encoded
		}
	}

	extGSName, extGSRef := buildExtGState(alloc, opts.Opacity)

	var ops strings.Builder
	ops.WriteString("q ")
	ops.WriteString(extGStateInvocation(extGSName))

	// Fill color: "r g b rg" (defaults to black when all zero).
	fmt.Fprintf(&ops, "%s %s %s rg ",
		FormatFloat(opts.Color[0]),
		FormatFloat(opts.Color[1]),
		FormatFloat(opts.Color[2]),
	)

	// A placed stamp draws in a frame of its own, from the origin, and moves
	// onto each page by its placement.
	x, y := opts.X, opts.Y
	var place *stampPlacement
	if opts.Position != PositionNone {
		x, y = 0, 0
		place = &stampPlacement{
			position: opts.Position,
			box:      lineInkBox(glyphs, fontSize),
			rotation: opts.Rotation,
			dx:       opts.X,
			dy:       opts.Y,
		}
	}

	if opts.Rotation != 0 {
		// Translate to the rotation origin, rotate, then draw at (0, 0).
		ops.WriteString(buildTransformMatrix(x, y, 1, 1, opts.Rotation))
		// string(), not the PdfName: its String method already supplies the
		// leading slash, so "/%s" emitted "//StampF23": two names where the
		// operator expects one, so the font was never selected and the stamp
		// drew (and extracted) under whatever font was current.
		fmt.Fprintf(&ops, "BT /%s %s Tf 0 0 Td %s Tj ET ",
			string(fontResName), FormatFloat(fontSize), encoded,
		)
	} else {
		fmt.Fprintf(&ops, "BT /%s %s Tf %s %s Td %s Tj ET ",
			string(fontResName), FormatFloat(fontSize),
			FormatFloat(x), FormatFloat(y),
			encoded,
		)
	}
	ops.WriteString("Q")

	resources := []stampResource{
		{category: "Font", name: fontResName, ref: fontRef},
	}
	if extGSName != "" {
		resources = append(resources, stampResource{
			category: "ExtGState", name: extGSName, ref: extGSRef,
		})
	}

	return applyStampToPages(ctx, doc, alloc, pages, pageNums, resources, ops.String(), place)
}
