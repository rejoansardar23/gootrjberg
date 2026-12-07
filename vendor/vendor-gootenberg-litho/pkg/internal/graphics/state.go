package graphics

import (
	"context"

	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/core/ast"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/core/document"
)

// GlyphBoundsFunc returns the bounds [minX minY maxX maxY] of the outline of
// the glyph that code, the bytes of one character code (ISO 32000-1, 9.4.3),
// selects in the font resources names font (the operand of Tf, 9.3.1), in
// text space at a font size of 1 with the glyph's origin at (0, 0): the
// outline through the font matrix (9.2.4), before Tfs, Th, Trise and the text
// matrix apply (9.4.4). ok is false when it bounds no outline: a font it
// cannot read, one the document does not embed, whose outline is the
// viewer's, and a glyph that paints nothing.
type GlyphBoundsFunc func(ctx context.Context, resources ast.PdfDict, font string, code []byte) (box [4]float64, ok bool)

// TextState represents the text-specific graphics state.
type TextState struct {
	Tc    float64    // Character spacing
	Tw    float64    // Word spacing
	Tz    float64    // Horizontal scaling (default 100)
	Tl    float64    // Leading
	Ts    float64    // Text rise (ISO 32000-1, 9.3.7)
	Tf    string     // Font name
	Tfs   float64    // Font size
	Tmode int        // Text rendering mode (0=Fill, 1=Stroke, 3=Invisible, etc)
	Tm    [6]float64 // Text matrix
	Tlm   [6]float64 // Text line matrix
	// Unadvanced is how far Tm advanced past where PDF.js reads the
	// position, since a text-positioning operator last set it: text
	// extraction adds the advance of each glyph PDF.js does not advance
	// past, and the operators that set the position (BT, ET, Td, TD, Tm,
	// T*, ' and ") reset it. Tf leaves it alone, as it leaves Tm (ISO
	// 32000-1, 9.3.1 and 9.4.2).
	//
	// It rides the state, so q saves it and Q restores it with Tm. ISO
	// 32000-1, 8.2, Figure 9 allows no q or Q inside a text object, and
	// neither the graphics state (8.4.1, Tables 52 and 53) nor the text
	// state (9.3.1, Table 104) lists the text matrix, so no clause says
	// what Q does to it there. The machine restores Tm with the rest of the
	// state, as PDF.js restores its whole text state, text matrix included
	// (src/core/evaluator.js, StateManager.save and TextState.clone), and
	// the shift has to follow the matrix it measures.
	Unadvanced float64
	// GStateFont and GStateFontSize are the font and size a gs operator's
	// ExtGState /Font entry set (ISO 32000-1, 8.4.5, Table 58): an indirect
	// reference to a font dictionary, not a /Font resource name. A later Tf
	// clears GStateFont, since both set the one text font parameter (9.3.1).
	// Tf and Tfs keep the resource name and size text extraction reads; a
	// caller drawing glyphs prefers GStateFont when it is set.
	GStateFont     ast.PdfObject
	GStateFontSize float64
}

// Point represents a 2D coordinate.
type Point struct {
	X, Y float64
}

// Path represents a sequence of drawing operations.
type Path []Point

// BoundingBox represents a rectangular region.
type BoundingBox struct {
	MinX, MinY, MaxX, MaxY float64
}

// State represents the current graphics state.
type State struct {
	CTM            [6]float64 // Current Transformation Matrix
	LineWidth      float64
	Text           TextState
	SkipExtraction bool        // Used for Optional Content Groups (Hidden Layers)
	ClippingPath   BoundingBox // Simplified clipping to a bounding box for performance
	// ClipApplied reports whether a W or W* operator has taken part in the
	// current clipping path. [NewMachine] seeds ClippingPath with the page box,
	// so without this flag "outside the clipping path" cannot be told from
	// "outside the CropBox", which is already reported separately. It rides the
	// graphics state, so q/Q restore it with everything else.
	ClipApplied bool

	// The parameters below complete the device-independent graphics state of
	// ISO 32000-1, 8.4.1, Tables 52 and 53. Text extraction reads the line
	// parameters among them to bound stroked text. Slices and pointers among them are never edited in place, so the
	// shallow copy q makes keeps each frame's values apart.

	// LineCap, LineJoin and MiterLimit are set by J, j and M or the LC, LJ
	// and ML entries of an ExtGState (8.4.3.3 to 8.4.3.5). LineWidth above is
	// set by w or /LW (8.4.3.2).
	LineCap    int
	LineJoin   int
	MiterLimit float64
	// Dash is set by d or an ExtGState /D (8.4.3.6).
	Dash DashPattern
	// RenderingIntent is set by ri or an ExtGState /RI (8.6.5.8).
	RenderingIntent string
	// BlackPointCompensation is the black point compensation colour
	// conversions use, set by an ExtGState /UseBlackPtComp (ISO 32000-2,
	// Table 57): "ON", "OFF" or "Default", its initial value.
	BlackPointCompensation string
	// Flatness is set by i or an ExtGState /FL (10.6.2). Smoothness is set by
	// /SM (10.6.3) and stays 0 until an ExtGState sets it, since its initial
	// value is device-dependent.
	Flatness   float64
	Smoothness float64
	// StrokeAdjustment is set by an ExtGState /SA (10.6.5).
	StrokeAdjustment bool
	// Transfer is the transfer function an ExtGState /TR or /TR2 sets
	// (10.5), as written: a function, an array of four, or the name
	// /Identity or /Default. nil is the initial, device-default one.
	Transfer ast.PdfObject
	// StrokeOverprint, FillOverprint and OverprintMode are set by an
	// ExtGState's OP, op and OPM (8.6.7).
	StrokeOverprint bool
	FillOverprint   bool
	OverprintMode   int
	// StrokeAlpha and FillAlpha are the constant alphas CA and ca, BlendMode
	// the blend mode BM, SoftMask the soft mask SMask (nil for /None),
	// AlphaIsShape AIS and TextKnockout TK, all set by an ExtGState (11.3.5,
	// 11.6.4.3, 11.6.4.4, 9.3.8).
	StrokeAlpha  float64
	FillAlpha    float64
	BlendMode    string
	SoftMask     *SoftMask
	AlphaIsShape bool
	TextKnockout bool
	// Fill and Stroke are the current colours with the colour space that
	// holds them (8.6.8), Pattern spaces included. They are the one record of
	// colour: g, rg, k, cs, sc, scn and their stroking forms replace them, and
	// text extraction reads them as every other caller does.
	Fill   Color
	Stroke Color
}

// MarkedContentState tracks the nested state of marked content blocks.
type MarkedContentState struct {
	ActualText    string
	HasText       bool
	Tag           string
	MCID          int
	IsHiddenOC    bool
	IsArtifact    bool   // True when the block is tagged /Artifact
	Language      string // /Lang tag for TTS language override (BCP 47)
	ExpansionText string // /E tag for abbreviation/acronym expansion
}

// Machine is the graphics state machine that processes content stream operations.
type Machine struct {
	Stack              []State
	MarkedContent      []MarkedContentState
	IgnoreTextOps      bool
	StripArtifacts     bool // When true, text inside /Artifact marked content is discarded
	IgnoreOCVisibility bool // When true, optional-content layer visibility does not drive SkipExtraction; the machine still records IsHiddenOC for callers that care.
	PendingActualText  string
	OCConfigOn         map[int]bool
	OCConfigOff        map[int]bool
	ActiveOCs          map[string]bool
	CurrentPath        BoundingBox // Tracks the current active path bounds
	Doc                *document.Document
	Resources          ast.PdfDict // Current page resources (for resolving Pattern names)
	// Staged holds objects an edit has queued for writing, keyed by object
	// number, and the machine prefers them to the document's when it resolves
	// an XObject. A caller reading content as earlier edits staged it sets it:
	// a stamp queues the XObject it draws at a number the document does not
	// define, and resolving that against the document alone counted the Do as
	// unresolved. Nil reads the document alone.
	Staged map[int]ast.PdfObject
	// Chunk is a monotonically increasing counter bumped by text
	// operators that start or reposition a new show-text chain
	// (BT, ET, Td, TD, Tm, Tf, T*). Glyphs produced while it is
	// unchanged came from the same operator chain, so downstream
	// reconstruction can treat them as one logical text run and
	// suppress gap-based space insertion inside that run.
	Chunk int
	// RecordUnknownOperators makes the machine remember every operator it
	// has no handler for. Off by default, because ignoring one is right for
	// extraction: a page still yields its text when the machine skips a
	// construct it does not model. It is wrong for a caller that must refuse
	// rather than silently pass over content it cannot account for, which
	// cannot currently tell the two apart. See [Machine.UnknownOperators].
	RecordUnknownOperators bool
	unknownOperators       map[string]int
	// RecordImageBoxes makes the machine remember where each image XObject
	// paints. Off by default, because the common caller extracts text and would
	// pay for geometry it never reads. A caller that removes content needs it:
	// an image inside the region it is clearing is content it must account for.
	// See [Machine.ImageBoxes], [Machine.UnresolvedXObjects] and
	// [Machine.UnparsedForms].
	RecordImageBoxes   bool
	imageBoxes         []ImageBox
	unresolvedXObjects int
	unparsedForms      []UnparsedForm
	// RecordPathBoxes makes the machine remember where each painted path
	// covers. Off by default for the same reason as [Machine.RecordImageBoxes]:
	// the common caller extracts text and would pay for geometry it never
	// reads. See [Machine.PathBoxes].
	RecordPathBoxes bool
	pathBoxes       []PathBox
	// RecordShadingBoxes makes the machine remember the bounds of the clipping
	// region in force at each sh operator. Off by default for the same reason
	// as [Machine.RecordImageBoxes]. See [Machine.ShadingBoxes].
	RecordShadingBoxes bool
	shadingBoxes       []BoundingBox
	shadingPageOps     []int
	// RecordShowAdvances makes the text extractor remember how far each
	// show-text operator of the page's own content stream moved the text
	// matrix. Off by default for the same reason as [Machine.RecordImageBoxes].
	// A caller that removes a show operator needs it: the operator's advance
	// is what positions every later glyph on the same line, so removing it
	// without putting the advance back moves text the caller never selected.
	// See [Machine.ShowAdvances].
	RecordShowAdvances bool
	showAdvances       map[int]ShowAdvance
	// RecordGlyphAdvances makes the text extractor remember, code by code,
	// how each show-text operator of the page's own content stream split its
	// strings and moved the text matrix. Off by default for the same reason as
	// [Machine.RecordImageBoxes]. A caller that removes some of an operator's
	// glyphs and keeps the rest needs it: the kept codes stay where they were
	// only if each removed code's advance is put back. See
	// [Machine.GlyphAdvances].
	RecordGlyphAdvances bool
	glyphAdvances       map[int][]GlyphAdvance
	// RecordTextPaints makes the text extractor remember how it painted each
	// text element it emits: the rendering mode, colours and transparency in
	// force. Off by default for the same reason as [Machine.RecordImageBoxes].
	// A caller judging whether text can be seen, or against what, needs it.
	// See [Machine.TextPaints].
	RecordTextPaints bool
	textPaints       []TextPaint
	// RecordWhiteFills makes the text extractor remember, element by element,
	// only whether it judged the element invisible by its white paint alone:
	// the one part of [TextPaint] text extraction reads, recorded without the
	// colours. See [Machine.WhiteFills].
	RecordWhiteFills bool
	whiteFills       []bool
	// MarkUnvaluedText makes the text extractor read as U+FFFD every code of
	// a Type 0 font that no mapping gives a character, which ISO 32000-1,
	// 9.10.2 gives no Unicode value. The default extraction reads such a code
	// as its own value, the stand-in PDF.js reads, while the code's CID is
	// unknown, and as nothing once litho holds the font's whole encoding CMap
	// and the code selects .notdef (9.7.6.3). Off by default. A caller
	// comparing how much text two versions of a document show needs it: a
	// repair that moves such a code from one reading to the other shows the
	// same glyph and loses no character a reader is given.
	MarkUnvaluedText bool
	// GlyphOutlineBounds, when set, makes the text extractor bound the ink of
	// a glyph of any font other than Type 3 by its outline as well as by its
	// advance and its font's ascent and descent (see [GlyphBoundsFunc]), so
	// the ink box it records holds a glyph whose outline reaches past its
	// advance, a script face's swash or an italic overhang. Nil by default,
	// where the box is the advance box alone. A redaction selecting glyphs by
	// the ink they paint needs it.
	GlyphOutlineBounds GlyphBoundsFunc
	// FormDepth is the nesting level of the content stream being executed: 0 for
	// the page's own, one deeper per form XObject a caller recurses into. The
	// machine cannot know this by itself, because a form's operators arrive
	// through the same Execute calls as the page's; the caller driving the walk
	// sets it. Recorded geometry carries it so a caller can tell a mark the page
	// made from one a form made, whose bytes live in another stream.
	FormDepth int
	// OpIndex is the position in the caller's operation slice of the operator
	// now executing. The machine cannot know it for the same reason as
	// [Machine.FormDepth]: operators arrive one at a time with no index
	// attached, so the caller driving the walk sets it. Recorded geometry
	// carries it, which is what lets a caller map a mark back to the operator
	// that made it instead of re-deriving the correspondence by counting.
	OpIndex int
	// PageOpIndex is the position in the page's operation slice of the
	// page-level operator now executing: the operator itself on the page, and
	// the Do whose form XObject is executing below it. The caller driving the
	// walk sets it, as it sets [Machine.OpIndex]. Recorded geometry carries
	// it, which is what leads a caller from a mark a form drew back to the Do
	// on the page that drew the form.
	PageOpIndex int
	// FormCalls is the chain of Do operators whose form XObjects are
	// executing below the page, outermost first: one per level of
	// [Machine.FormDepth]. The caller driving the walk pushes and pops it,
	// as it sets [Machine.FormDepth]. A recorded image carries a copy (see
	// [ImageBox.Forms]).
	FormCalls []FormCall
	// pathStartOp is the OpIndex of the first construction operator of the path
	// being built. Bounds alone do not say which bytes drew them, and removing a
	// paint operator without the construction operators that fed it would leave
	// the path behind to merge into the next one.
	pathStartOp int
	// pathClipped records whether a W or W* took part in the path being built.
	// Such a path both paints and narrows the clip for everything after it, so a
	// caller removing it would change how later content renders.
	pathClipped bool
	// Glyph is what a d0 or d1 operator declared, nil until one runs. A caller
	// executing a Type 3 glyph description reads the glyph's width from it.
	// After d1 the machine ignores the description's colour operators, as ISO
	// 32000-1, 9.6.5, Table 113 requires of an uncoloured glyph.
	Glyph *Type3Glyph
}

// NewMachine initializes a new graphics state machine with the default state.
// CropBox can be passed in to set the initial clipping region.
func NewMachine(cropBox [4]float64) *Machine {
	// If cropBox is 0,0,0,0, set it to a very large number
	if cropBox[2] == 0 && cropBox[3] == 0 {
		cropBox = [4]float64{-10000, -10000, 10000, 10000}
	} else {
		// Ensure min/max are correct
		if cropBox[0] > cropBox[2] {
			cropBox[0], cropBox[2] = cropBox[2], cropBox[0]
		}
		if cropBox[1] > cropBox[3] {
			cropBox[1], cropBox[3] = cropBox[3], cropBox[1]
		}
	}

	defaultState := State{
		CTM: [6]float64{1, 0, 0, 1, 0, 0},
		Text: TextState{
			Tz:    100.0,
			Tm:    [6]float64{1, 0, 0, 1, 0, 0},
			Tlm:   [6]float64{1, 0, 0, 1, 0, 0},
			Tmode: 0, // Fill text by default
		},
		LineWidth:    1.0,
		ClippingPath: BoundingBox{MinX: cropBox[0], MinY: cropBox[1], MaxX: cropBox[2], MaxY: cropBox[3]},
	}
	defaultGraphicsParams(&defaultState)
	return &Machine{
		Stack:         []State{defaultState},
		MarkedContent: make([]MarkedContentState, 0),
		OCConfigOn:    make(map[int]bool),
		OCConfigOff:   make(map[int]bool),
		ActiveOCs:     make(map[string]bool),
		CurrentPath:   emptyBoundingBox,
	}
}

// Current returns a pointer to the current graphics state.
func (m *Machine) Current() *State {
	return &m.Stack[len(m.Stack)-1]
}
