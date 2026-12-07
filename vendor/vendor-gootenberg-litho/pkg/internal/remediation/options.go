package remediation

import "github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/core/ast"

// Options configures remediation behavior.
type Options struct {
	// Lang is the BCP 47 language tag for the catalog /Lang entry.
	// Defaults to "en" if empty.
	Lang string
	// PreserveContent controls whether fixers may alter visible page content.
	// When true (default), only structural/metadata fixes are applied.
	// When false, aggressive fixers are enabled that may change rendering
	// (e.g., stripping unknown operators, clamping integers, generating
	// empty annotation appearances, re-encoding LZW streams).
	PreserveContent bool
	// FigureAlt is the alternate text written into a Figure structure element
	// that lacks the /Alt (or /ActualText) PDF/UA requires. A processor cannot
	// describe an image, and a generic placeholder satisfies the validator's
	// presence check (ISO 14289-1 §7.3, ISO 14289-2 §8.2.5.28.2) while masking
	// the missing description from assistive technology, so it is never
	// fabricated by default. When set, this string is used in either mode. When
	// empty, the figure is left for a human in the default safe mode, and in
	// aggressive mode (PreserveContent == false) a Figure enclosing no content
	// is removed ([fixEmptyFigure]) and a generic placeholder is inserted in the
	// others so the document passes the mechanical check.
	FigureAlt string
	// PinnedID, when 16 bytes long, is the trailer /ID string the trailer-id
	// fixer mints instead of the one [deriveDocumentID] derives from the
	// document bytes and these options. Both are reproducible: pinning lets a
	// caller choose the identifier.
	PinnedID []byte
	// Disabled names the fixers the run skips: the content-tier fixers whose
	// repairs a writer rolled back in an earlier round of the same
	// remediation ([Report.ContentFixers]). The violations they match stay
	// in the residual.
	Disabled []string
	// Fonts supplies the programs of the fonts the document shows without
	// embedding them ([fixFontEmbed]). Nil leaves every such font unembedded.
	Fonts FontProvider
	// SystemFonts reports that Fonts searches the operating system's font
	// directories, which [deriveDocumentID] hashes, since the output then
	// depends on the fonts of the host.
	SystemFonts bool
	// WholeFonts embeds every program Fonts supplies whole instead of a
	// subset of the glyphs the document shows, so a later edit can show
	// characters the document does not show yet.
	WholeFonts bool
	// MediaBoxFallback is the size tried for a page no node gives a media
	// box a viewer uses after the sizes of the document's pages, nil for none
	// (see [document.MediaBoxDefault]).
	MediaBoxFallback ast.PdfArray
	// fonts collects the fonts a run embedded and the ones it left
	// unembedded although Fonts was set, for [Report.FontRefusals] and
	// [Report.FontsEmbedded]. [remediate] sets it for its run.
	fonts *fontLedger
	// flattened collects what [fixTransparencyFlatten] did for
	// [Report.FlattenedImages]. [remediate] sets it for its run.
	flattened *flattenLedger
}

// flattenLedger is what one run of [fixTransparencyFlatten] did.
type flattenLedger struct {
	// images counts the images the pages list fewer, their pixels in the
	// composites ([flatten.PageReport.ReplacedImages]).
	images int
}

// fontLedger is what one run of [fixFontEmbed] did with the fonts it met.
type fontLedger struct {
	refused  []FontRefusal
	embedded []FontEmbed
}

// WithDisabled returns a copy of o whose run skips the fixers named in names
// ([Options.Disabled]).
func (o Options) WithDisabled(names []string) Options {
	o.Disabled = names
	return o
}
