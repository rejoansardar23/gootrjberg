package recolor

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"

	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/core/ast"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/core/document"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/core/writer"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/graphics"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/graphics/content"
)

// Report counts what [Content] converted and lists what it left.
type Report struct {
	// Operators counts the colour operators written in the target.
	Operators int
	// Streams counts the content streams rewritten.
	Streams int
	// Spaces counts the colour space definitions rewritten: Indexed
	// palettes, spot alternates, Pattern bases.
	Spaces int
	// Shadings counts the shadings converted.
	Shadings int
	// KOnlyBlack counts the solid colours, of the Operators and the
	// annotation and default appearance colours, written as the black
	// colorant alone under [Options.KOnlyBlack].
	KOnlyBlack int
	// SpotsKept counts the spot colour spaces kept with their colorants,
	// and KeptColorants names their colorants, once each, in the order
	// the walk met them.
	SpotsKept     int
	KeptColorants []string
	// Images counts what the conversion of image XObjects and inline images
	// did. A refused image is also listed in Skipped.
	Images ImageReport
	// Overprint says how the conversion changed what overprinting paintings
	// print.
	Overprint OverprintReport
	// Skipped lists the objects left unconverted.
	Skipped []Skip
	// DeviceProfiles maps each device space the walk read ([SpaceGray],
	// [SpaceRGB], [SpaceCMYK]) to where the profiles it read the space
	// through came from, sorted, once each: [ProfileGiven], [ProfileTarget],
	// [ProfileBuiltin], [ProfileBuiltinFallback] or [ProfileDefaultSpace].
	DeviceProfiles map[string][]string
	// IntentFallbacks lists, once per profile, the profiles read through
	// another table than the one for the rendering intent, in the order the
	// walk built their transforms.
	IntentFallbacks []IntentFallback
	// BlackPoint says what the graphics states' /UseBlackPtComp changed.
	BlackPoint BlackPointReport
	// Intent says what the rendering intents the content states, ri, /RI
	// and an image's /Intent, changed.
	Intent IntentReport
}

// Skip is an object recolouring left as it was.
type Skip struct {
	// Object is its object number, 0 for a direct object or a page's.
	Object int
	// What names the kind of object.
	What string
	// Err is why. Match it with [errors.Is].
	Err error
}

// Content converts the colour of the content of pages to target: their
// content streams, resources, transparency groups, annotation appearances,
// and everything those reach, writing each object it changes to alloc in
// place of the original. The objects are read as alloc queues them, so an
// earlier edit carries.
//
// The image XObjects its resources name and the inline images its content
// draws are converted with it, through the same plans, read against the
// source's resources, so an image in a device space reads through the default
// colour space the source gives it (ISO 32000-1, 8.6.5.6) before the content
// pass removes the target family's. A soft mask (ISO 32000-1, 11.6.5) is not
// converted: its colour computes an opacity, which a conversion would change.
// The device colours an annotation dictionary states, which a viewer draws an
// annotation with no appearance stream from, are converted with them
// ([session.annotationColours]), and so is the text colour of the default
// appearance strings of the document's interactive form and its fields
// ([session.rewriteAcroForm]).
//
// It returns an error only for an invalid target or a cancelled context. An
// object it cannot convert is left and listed in the report.
//
// # Corpus evidence
//
//   - litho (214 files), pdfjs (1 in 3), govdocs (1 in 4), pdfcpu (1 in 2),
//     converted to DeviceRGB through each source profile's transform to
//     sRGB and rendered before and after, pages 1 to 3 at 36 dpi: no failure,
//     and 0 or 1 level apart on every page but these.
//   - pdfjs function_based_shading.pdf: a checkerboard function sampled at
//     256 by 256 blurs its edges over one sample, up to 128 levels on 507
//     edge pixels.
//   - pdfjs calrgb.pdf, govdocs thread_300_300924.pdf: CalRGB converted
//     exactly, where the renderer reads it through 8-bit tables, up to 4 and
//     9 levels apart in a near-zero channel of a saturated colour.
//   - govdocs thread_300_300253.pdf: Separation spaces over a Lab alternate
//     convert to their colour, which the renderer also paints since it reads
//     a Lab alternate.
//   - pdfjs transparency_group.pdf: a group's blending space becomes the
//     target, which moves a blend by up to 3 levels on 10 pixels.
//   - litho (215 files), pdfjs and govdocs (79 files each the render goldens
//     sample), images included, converted to the built-in CMYK through the
//     ICC engine and rendered at 72 dpi: no colour moves past the gamut
//     mapping of sRGB blue, 71.7 ΔE*ab, on 1% of a page, but where a PDF/X
//     intent the conversion keeps changes what DeviceCMYK means.
//   - litho sharedarray_2b.pdf, resinherit_2b.pdf, baretree_2b.pdf, pdfjs
//     issue18973.pdf: a stream two pages' /Contents arrays share, /Resources
//     naming a missing object or no dictionary, and a /Contents element
//     naming a missing object, which each left a page unconverted.
func Content(ctx context.Context, doc *document.Document, alloc *writer.ObjAllocator, pages []*document.Page, target Target, opts Options) (*Report, error) {
	s, err := NewSession(doc, alloc, target, opts)
	if err != nil {
		return nil, err
	}
	if err := s.Pages(ctx, pages); err != nil {
		return nil, err
	}
	if err := s.s.rewriteAcroForm(ctx); err != nil {
		return nil, fmt.Errorf("recolouring the interactive form: %w", err)
	}
	return s.Report(), nil
}

// Session is one recolouring of a document, which [Content] runs over its
// pages and an image recolouring shares: the objects it replaced, so each
// converts once, and the plans of the colour spaces it read. A Session is not
// safe for concurrent use.
type Session struct {
	s *session
}

// NewSession starts a recolouring of doc to target, writing to alloc. It
// returns [ErrUnsupportedTarget] for a target it cannot write.
func NewSession(doc *document.Document, alloc *writer.ObjAllocator, target Target, opts Options) (*Session, error) {
	t, err := target.info()
	if err != nil {
		return nil, err
	}
	s, err := newSession(doc, alloc, t, opts, &Report{})
	if err != nil {
		return nil, err
	}
	return &Session{s: s}, nil
}

// Pages converts the content of pages, as [Content] describes, then rewrites
// the graphics state dictionaries overprinting needs rewritten
// ([OverprintReport]). It is called once per session, with every page: a
// dictionary is rewritten only when no painting of pages needs it as it was.
func (s *Session) Pages(ctx context.Context, pages []*document.Page) error {
	for i, page := range pages {
		if err := s.s.rewritePage(ctx, page); err != nil {
			return fmt.Errorf("recolouring page %d: %w", i+1, err)
		}
	}
	if err := s.s.finishOverprint(ctx); err != nil {
		return fmt.Errorf("rewriting overprint modes: %w", err)
	}
	return nil
}

// Converter returns the converter of the colour space definition def,
// painted with the resources res (whose default spaces stand in for a device
// space, ISO 32000-1, 8.6.5.6; res may be nil), and true when the space's
// colour converts. It returns false for a space whose colour values stay: the
// target itself, an Indexed space, whose indices stay as its palette
// converts, a spot colour kept under the spot policy, and a space it cannot
// read, whose error it returns.
func (s *Session) Converter(ctx context.Context, def ast.PdfObject, res ast.PdfDict) (Converter, bool, error) {
	p := s.s.planDefinition(ctx, def, res)
	switch p.kind {
	case planConvert:
		return p.conv, true, nil
	case planUnknown:
		return nil, false, p.err
	case planIdentity, planKeep, planPattern:
	}
	return nil, false, nil
}

// Definition rewrites def, a colour space whose colour values stay: the
// Indexed space over its converted palette, the spot colour over the target
// alternate. A direct definition comes back rewritten, with true. An indirect
// one is rewritten in place at its number, once per session, and comes back
// as the reference, with false, as does a definition that stays or converts
// (see [Session.Converter]).
func (s *Session) Definition(ctx context.Context, def ast.PdfObject) (ast.PdfObject, bool, error) {
	return s.s.rewriteDefinition(ctx, def)
}

// Target returns the colour space object the target is written as in a
// definition: its family name, or the caller's ICCBased object.
func (s *Session) Target() ast.PdfObject {
	return s.s.t.spaceObject()
}

// Report returns what the session converted so far, its images included.
func (s *Session) Report() *Report {
	s.s.report.Images = s.s.images.Report()
	return s.s.report
}

// pageStream is one stream of a page's /Contents.
type pageStream struct {
	obj    ast.PdfObject // the reference, or the stream itself when direct
	stream ast.PdfStream
	data   []byte
}

// rewritePage converts one page: its content with its resources, which a
// page inherits whole from the nearest ancestor stating them (ISO 32000-1,
// 7.7.3.4), its group, and its annotations' appearances.
func (s *session) rewritePage(ctx context.Context, page *document.Page) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if page.Ref.ObjectNum == 0 {
		s.skip(0, "page", fmt.Errorf("%w: a page with no object number cannot be written back", ErrUnsupportedSpace))
		return nil
	}
	dict := page.Dict
	if d, ok := s.alloc.Pending()[page.Ref.ObjectNum].(ast.PdfDict); ok {
		dict = d
	}
	out := maps.Clone(dict)
	changed := false

	resObj := dict["Resources"]
	if _, isNull := resObj.(ast.PdfNull); resObj == nil || isNull {
		resObj = page.InheritedResources
	}
	res, err := s.resolveDict(ctx, resObj)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		// Resources that are no dictionary, or a reference to an object
		// the file lacks, which ISO 32000-1, 7.3.10 reads as null, define
		// nothing: the page paints as one without resources, as the
		// renderer draws it, and its content still converts.
		s.doc.Logger.Debug("recolor: page resources read as none", slog.Int("page", page.Ref.ObjectNum), slog.Any("err", err))
		res, resObj = nil, nil
	}

	contentsChanged, newContents, adds, err := s.rewritePageContents(ctx, dict["Contents"], res)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		s.skip(page.Ref.ObjectNum, "page content", err)
	}
	if newContents != nil {
		out["Contents"], changed = newContents, true
	}

	v, ch, err := s.rewriteResources(ctx, resObj, 0)
	if err != nil {
		return err
	}
	switch {
	case ch:
		out["Resources"], changed = v, true
	case resObj == nil && contentsChanged && !s.t.device():
		out["Resources"], changed = ast.PdfDict{"ColorSpace": ast.PdfDict{s.targetName(nil): s.t.ColorSpace}}, true
	}
	if len(adds) > 0 {
		// The page paints copies its resources lack: it gets resources of
		// its own, which a page states in place of those it would inherit
		// (ISO 32000-1, 7.7.3.4), and every other user of the shared ones
		// keeps them as they are.
		base := resObj
		if ch {
			base = v
		}
		merged, err := s.withVariants(ctx, base, adds)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			return fmt.Errorf("adding the copies the page paints to its resources: %w", err)
		}
		out["Resources"], changed = merged, true
	}

	v, ch, err = s.rewriteGroup(ctx, dict["Group"], true)
	if err != nil {
		return err
	}
	if ch {
		out["Group"], changed = v, true
	}
	if g := s.pageGroup(ctx, dict); g != nil {
		out["Group"], changed = g, true
	}

	v, ch, err = s.rewriteAnnotations(ctx, dict["Annots"])
	if err != nil {
		return err
	}
	if ch {
		out["Annots"], changed = v, true
	}
	if changed {
		s.replace(page.Ref.ObjectNum, dict, out)
	}
	return nil
}

// rewritePageContents converts a page's /Contents, a stream or an array of
// streams that read as one (ISO 32000-1, 7.8.2). Each stream is rewritten in
// place when each reads on its own as its part of the whole; otherwise, as
// when an operator's operands lie in one stream and the operator in the next,
// the page gets one stream of the whole. A stream another page's /Contents
// shares, which that page converted, is read for the colour state it leaves
// and not converted again. It reports whether the content
// changed, and the new /Contents when the page dictionary must name another.
func (s *session) rewritePageContents(ctx context.Context, obj ast.PdfObject, res ast.PdfDict) (bool, ast.PdfObject, resourceAdds, error) {
	changed, contents, cr, err := s.rewriteContentsWith(ctx, obj, res)
	if err != nil || cr == nil {
		return changed, contents, nil, err
	}
	s.countBlackPoint(cr)
	return changed, contents, cr.adds, nil
}

// rewriteContentsWith is [session.rewritePageContents], returning the
// rewriter that converted the content, nil when nothing was read.
func (s *session) rewriteContentsWith(ctx context.Context, obj ast.PdfObject, res ast.PdfDict) (bool, ast.PdfObject, *contentRewriter, error) {
	if obj == nil {
		return false, nil, nil, nil
	}
	var list []ast.PdfObject
	resolved, err := s.resolve(ctx, obj)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return false, nil, nil, ctxErr
		}
		// A /Contents naming an object the file lacks is null (ISO
		// 32000-1, 7.3.10): the page paints nothing of its own.
		s.doc.Logger.Debug("recolor: /Contents reads as null", slog.Any("err", err))
		return false, nil, nil, nil
	}
	switch v := resolved.(type) {
	case ast.PdfArray:
		list = v
	case ast.PdfStream:
		list = []ast.PdfObject{obj}
	default:
		return false, nil, nil, nil
	}
	var streams []pageStream
	var joined bytes.Buffer
	// direct marks a stream written inline, which has no number to be
	// replaced at: the page then gets one stream of the whole.
	shared, direct := false, false
	// done marks the streams another page already converted.
	done := make(map[int]bool)
	for _, o := range list {
		ref, isRef := o.(ast.PdfIndirectRef)
		direct = direct || !isRef
		if isRef && s.seen[ref.ObjectNum] {
			shared, done[ref.ObjectNum] = true, true
		}
		el, err := s.resolve(ctx, o)
		if _, isNull := el.(ast.PdfNull); err != nil || el == nil || isNull {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return false, nil, nil, ctxErr
			}
			// A reference to an object the file lacks is null (ISO
			// 32000-1, 7.3.10): the element paints nothing, as the
			// renderer reads it, and the rest of the page converts.
			s.doc.Logger.Debug("recolor: a /Contents element reads as null", slog.Any("err", err))
			continue
		}
		st, ok := el.(ast.PdfStream)
		if !ok {
			return false, nil, nil, fmt.Errorf("%w: a /Contents element that is a %T", ErrUnsupportedSpace, el)
		}
		data, err := s.doc.DecodeStream(ctx, st)
		if err != nil {
			return false, nil, nil, fmt.Errorf("decoding content: %w", err)
		}
		streams = append(streams, pageStream{obj: o, stream: st, data: data})
		joined.Write(data)
		joined.WriteByte('\n')
	}
	if len(streams) == 0 {
		return false, nil, nil, nil
	}
	perStream := true
	whole, _, err := parseContent(ctx, joined.Bytes())
	if err != nil {
		return false, nil, nil, err
	}
	var parts []content.Operation
	for _, st := range streams {
		ops, _, err := parseContent(ctx, st.data)
		if err != nil {
			perStream = false
			break
		}
		parts = append(parts, ops...)
	}
	perStream = perStream && sameOperations(parts, whole)

	cr := s.newContentRewriter(ctx, res)
	if res != nil {
		cr.adds = resourceAdds{}
	}
	if shared && (!perStream || direct) {
		// A stream another page already showed was converted with that
		// page's resources and state, and is not converted twice; the
		// rest can be converted beside it only stream by stream.
		return false, nil, nil, fmt.Errorf("%w: a content stream another page shows, in a /Contents that reads only as one stream", ErrUnsupportedSpace)
	}
	if !perStream || direct {
		cr.id = s.streamID("contents", streams[0].obj)
		out, changed, err := cr.rewrite(ctx, joined.Bytes())
		if err != nil || !changed {
			return false, nil, nil, err
		}
		ns, err := newStream(streams[0].stream.Dict, out)
		if err != nil {
			return false, nil, nil, err
		}
		for _, st := range streams {
			if ref, ok := st.obj.(ast.PdfIndirectRef); ok {
				s.seen[ref.ObjectNum] = true
			}
		}
		s.report.Operators += cr.operators
		s.report.KOnlyBlack += cr.kOnly
		s.report.Streams++
		return true, s.alloc.Alloc(ns), cr, nil
	}
	type pending struct {
		ref ast.PdfIndirectRef
		st  ast.PdfStream
		out ast.PdfStream
	}
	var writes []pending
	for _, st := range streams {
		cr.id = s.streamID("content", st.obj)
		if done[st.obj.(ast.PdfIndirectRef).ObjectNum] {
			// Converted with another page; read for the colour state it
			// leaves the next stream in.
			if err := cr.advance(ctx, st.data); err != nil {
				return false, nil, nil, err
			}
			if cr.adds != nil {
				// The stream paints the copies it named for the page that
				// converted it, which this page's resources define too.
				cr.adds.merge(s.streamVariants[st.obj.(ast.PdfIndirectRef).ObjectNum])
			}
			continue
		}
		out, changed, err := cr.rewrite(ctx, st.data)
		if err != nil {
			return false, nil, nil, err
		}
		if !changed {
			continue
		}
		ns, err := newStream(st.stream.Dict, out)
		if err != nil {
			return false, nil, nil, err
		}
		writes = append(writes, pending{ref: st.obj.(ast.PdfIndirectRef), st: st.stream, out: ns})
		if len(cr.streamAdds) > 0 {
			s.streamVariants[st.obj.(ast.PdfIndirectRef).ObjectNum] = cr.streamAdds
		}
	}
	for _, st := range streams {
		s.seen[st.obj.(ast.PdfIndirectRef).ObjectNum] = true
	}
	for _, w := range writes {
		s.replace(w.ref.ObjectNum, w.st, w.out)
	}
	s.report.Operators += cr.operators
	s.report.KOnlyBlack += cr.kOnly
	s.report.Streams += len(writes)
	return len(writes) > 0, nil, cr, nil
}

// rewriteAnnotations converts a page's annotations: the appearance streams
// (ISO 32000-1, 12.5.5), each normal, rollover and down appearance or each
// state of one, and the device colours the dictionary states
// ([session.annotationColours]). An annotation that cannot be read shows
// nothing to convert. It returns the page's new /Annots when the array is
// written in the page dictionary and holds an annotation written in it that
// changed; an array of its own is rewritten in place.
func (s *session) rewriteAnnotations(ctx context.Context, obj ast.PdfObject) (ast.PdfObject, bool, error) {
	if obj == nil || document.VisitedBefore(obj, s.seen) {
		return nil, false, nil
	}
	annots, _ := s.resolve(ctx, obj)
	list, _ := annots.(ast.PdfArray)
	// rewritten is list with the direct annotations that changed, made on
	// the first one.
	var rewritten ast.PdfArray
	for i, a := range list {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		if document.VisitedBefore(a, s.seen) {
			continue
		}
		resolved, _ := s.resolve(ctx, a)
		annot, _ := resolved.(ast.PdfDict)
		if annot == nil {
			continue
		}
		if converted, ok := s.annotationColours(ctx, annot); ok {
			if ref, isRef := a.(ast.PdfIndirectRef); isRef {
				s.replace(ref.ObjectNum, annot, converted)
			} else {
				if rewritten == nil {
					rewritten = slices.Clone(list)
				}
				rewritten[i] = converted
			}
		}
		if document.VisitedBefore(annot["AP"], s.seen) {
			continue
		}
		resolved, _ = s.resolve(ctx, annot["AP"])
		ap, _ := resolved.(ast.PdfDict)
		for _, key := range []ast.PdfName{"N", "R", "D"} {
			if err := s.rewriteAppearance(ctx, ap[key]); err != nil {
				return nil, false, err
			}
		}
	}
	if rewritten == nil {
		return nil, false, nil
	}
	if ref, isRef := obj.(ast.PdfIndirectRef); isRef {
		s.replace(ref.ObjectNum, list, rewritten)
		return nil, false, nil
	}
	return rewritten, true, nil
}

// annotationColours returns annot with the device colours its dictionary
// states converted to the target, and true, or false when none converts: the
// /C and /IC arrays (ISO 32000-1, Table 164 and 12.5.6) and the /BC and /BG
// arrays of its /MK dictionary (Table 189), whose component count selects
// DeviceGray, DeviceRGB or DeviceCMYK. A viewer draws an annotation with no
// appearance stream from them, as litho's renderer and a flattening do
// (12.5.6), so a colour left in another space would paint outside the target.
// The colour operators of its /DA, the default appearance a widget's or a free
// text annotation's text is drawn with (12.7.3.3, 12.5.6.6), convert too
// ([session.daColour]), since a viewer regenerating the appearance, as a form
// flattening does, paints with them. A /MK or /DA written as an object of its
// own is rewritten in place.
//
// The target's values are written with its component count, which these
// arrays read as the device family of that count: an ICCBased target's
// values then mean the device space its output intent characterises
// (14.11.5), which is the target when the conversion makes it the intent.
//
// # Corpus evidence
//
//   - litho annotsynth_2b.pdf: its Polygon, Underline and Squiggly
//     annotations have no appearance stream and RGB /C and /IC, which a
//     flattening after a CMYK conversion drew in DeviceRGB.
func (s *session) annotationColours(ctx context.Context, annot ast.PdfDict) (ast.PdfDict, bool) {
	var out ast.PdfDict
	set := func(key ast.PdfName, v ast.PdfObject) {
		if out == nil {
			out = maps.Clone(annot)
		}
		out[key] = v
	}
	for _, key := range []ast.PdfName{"C", "IC"} {
		if v, ok := s.deviceColour(ctx, annot[key]); ok {
			set(key, v)
		}
	}
	// edit returns an error only for a cancelled context, which the
	// caller's next check returns.
	if v, changed, _ := s.defaultAppearance(ctx, annot["DA"]); changed {
		set("DA", v)
	}
	if annot["MK"] != nil {
		// edit returns an error only for a cancelled context, which the
		// caller's next check returns.
		v, changed, _ := s.edit(ctx, annot["MK"], "appearance characteristics", func(resolved ast.PdfObject) (ast.PdfObject, bool, error) {
			mk, ok := resolved.(ast.PdfDict)
			if !ok {
				return nil, false, nil
			}
			var o ast.PdfDict
			for _, key := range []ast.PdfName{"BC", "BG"} {
				if v, ok := s.deviceColour(ctx, mk[key]); ok {
					if o == nil {
						o = maps.Clone(mk)
					}
					o[key] = v
				}
			}
			return o, o != nil, nil
		})
		if changed {
			set("MK", v)
		}
	}
	return out, out != nil
}

// deviceColour converts obj, a colour array outside a content stream whose
// component count, 1, 3 or 4, selects DeviceGray, DeviceRGB or DeviceCMYK
// (ISO 32000-1, Table 164), to the target, read as the source's device space
// with no default space standing in (8.6.5.6 applies to content streams). It
// returns false for an array of another length, no colour at all for 0, one
// that holds a non-number, and one already in the target.
func (s *session) deviceColour(ctx context.Context, obj ast.PdfObject) (ast.PdfArray, bool) {
	if obj == nil {
		return nil, false
	}
	resolved, err := s.resolve(ctx, obj)
	arr, ok := resolved.(ast.PdfArray)
	if err != nil || !ok {
		return nil, false
	}
	var family string
	switch len(arr) {
	case 1:
		family = graphics.FamilyDeviceGray
	case 3:
		family = graphics.FamilyDeviceRGB
	case 4:
		family = graphics.FamilyDeviceCMYK
	default:
		return nil, false
	}
	in := make([]float64, len(arr))
	for i, e := range arr {
		v, err := s.resolve(ctx, e)
		if err != nil {
			return nil, false
		}
		n, ok := document.Number(v)
		if !ok {
			return nil, false
		}
		// Table 164 gives the components on [0, 1], as viewers clip them.
		in[i] = clamp01(n)
	}
	p := s.solidPlan(s.planDefinition(ctx, ast.PdfName(family), nil))
	if p.kind != planConvert {
		return nil, false
	}
	conv := make([]float64, s.t.n)
	p.conv.Convert(in, conv)
	if p.kOnlyWritten(in) {
		s.report.KOnlyBlack++
	}
	out := make(ast.PdfArray, len(conv))
	for i, v := range conv {
		out[i] = ast.PdfReal(roundComponent(v))
	}
	return out, true
}

// rewriteAppearance converts one appearance entry: a stream, or a
// dictionary of streams by appearance state.
func (s *session) rewriteAppearance(ctx context.Context, obj ast.PdfObject) error {
	if obj == nil {
		return nil
	}
	resolved, _ := s.resolve(ctx, obj)
	if states, ok := resolved.(ast.PdfDict); ok {
		if document.VisitedBefore(obj, s.seen) {
			return nil
		}
		for _, k := range sortedKeys(states) {
			if err := s.rewriteAppearanceStream(ctx, states[k]); err != nil {
				return err
			}
		}
		return nil
	}
	return s.rewriteAppearanceStream(ctx, obj)
}

// rewriteAppearanceStream converts an appearance stream, a form XObject
// (12.5.5) whether or not it states its /Subtype, painted with its own
// resources.
func (s *session) rewriteAppearanceStream(ctx context.Context, obj ast.PdfObject) error {
	_, _, err := s.edit(ctx, obj, "appearance", func(resolved ast.PdfObject) (ast.PdfObject, bool, error) {
		stream, ok := resolved.(ast.PdfStream)
		if !ok {
			return nil, false, nil
		}
		return s.rewritePainting(ctx, stream, nil, 1, true, s.streamID("appearance", obj))
	})
	return err
}

// streamID names a stream in the session's overprint judgements: by its
// object number, or, for a direct one, by a number of the session's own.
func (s *session) streamID(kind string, obj ast.PdfObject) string {
	if ref, ok := obj.(ast.PdfIndirectRef); ok {
		return fmt.Sprintf("%s %d", kind, ref.ObjectNum)
	}
	s.anonymous++
	return fmt.Sprintf("%s #%d", kind, s.anonymous)
}
