package recolor

import (
	"context"
	"fmt"
	"maps"

	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/core/ast"
)

// rewriteStreamContent converts the content of a form, pattern or glyph
// stream painted with the resources res and returns the stream to write in
// its place, with the copies it paints that res lacks
// ([contentRewriter.paintVariant]) when ownResources says the stream's
// resources are its own, to which they can be added. It returns false when
// nothing in it converts. id names the stream in overprint judgements, "" for
// one not judged on its own ([contentRewriter.id]).
func (s *session) rewriteStreamContent(ctx context.Context, stream ast.PdfStream, res ast.PdfDict, id string, ownResources bool) (ast.PdfStream, resourceAdds, bool, error) {
	data, err := s.doc.DecodeStream(ctx, stream)
	if err != nil {
		return ast.PdfStream{}, nil, false, fmt.Errorf("decoding content: %w", err)
	}
	cr := s.newContentRewriter(ctx, res)
	cr.id = id
	if ownResources && res != nil {
		cr.adds = resourceAdds{}
	}
	out, changed, err := cr.rewrite(ctx, data)
	if err != nil || !changed {
		return ast.PdfStream{}, nil, false, err
	}
	s.report.Operators += cr.operators
	s.report.KOnlyBlack += cr.kOnly
	s.report.Streams++
	s.countBlackPoint(cr)
	ns, err := newStream(stream.Dict, out)
	if err != nil {
		return ast.PdfStream{}, nil, false, err
	}
	return ns, cr.adds, true, nil
}

// checkDepth refuses a form nesting past the document's budget
// ([document.Document.Limits]).
func (s *session) checkDepth(depth int) error {
	if limit := s.doc.Limits().MaxFormDepth; depth > limit {
		return fmt.Errorf("%w: forms nest deeper than %d", ErrUnsupportedSpace, limit)
	}
	return nil
}

// rewriteForm converts a form XObject (ISO 32000-1, 8.10): its content, its
// resources and its transparency group's blending space. A form without
// /Resources paints with parent's (7.8.3), and is converted for the first
// resources it is reached with. Another XObject, an image, is left.
func (s *session) rewriteForm(ctx context.Context, obj ast.PdfObject, parent ast.PdfDict, depth int) (ast.PdfObject, bool, error) {
	return s.edit(ctx, obj, "form XObject", func(resolved ast.PdfObject) (ast.PdfObject, bool, error) {
		stream, ok := resolved.(ast.PdfStream)
		if !ok {
			return nil, false, nil
		}
		if sub, _ := s.resolveName(ctx, stream.Dict["Subtype"]); sub != "Form" {
			return nil, false, nil
		}
		if err := s.checkDepth(depth); err != nil {
			return nil, false, err
		}
		// A form's overprinting is judged where it is painted, under the
		// state it inherits there ([contentRewriter.judgeDo]).
		return s.rewritePainting(ctx, stream, parent, depth, true, "")
	})
}

// rewritePainting converts a stream that paints with resources: a form, a
// tiling pattern, an appearance stream, painted with its /Resources or,
// lacking them, parent. group reports a stream that may carry a
// transparency group, which a pattern does not. id names the stream in
// overprint judgements ([session.rewriteStreamContent]).
func (s *session) rewritePainting(ctx context.Context, stream ast.PdfStream, parent ast.PdfDict, depth int, group bool, id string) (ast.PdfObject, bool, error) {
	resObj := stream.Dict["Resources"]
	res := parent
	if resObj != nil {
		r, err := s.resolveDict(ctx, resObj)
		if err != nil {
			return nil, false, err
		}
		res = r
	}
	out, adds, changed, err := s.rewriteStreamContent(ctx, stream, res, id, resObj != nil)
	if err != nil {
		return nil, false, err
	}
	dict := stream.Dict
	if changed {
		dict = out.Dict
	}
	newDict := maps.Clone(dict)
	dictChanged := false
	if resObj != nil {
		v, ch, err := s.rewriteResources(ctx, resObj, depth)
		if err != nil {
			return nil, false, err
		}
		if ch {
			newDict["Resources"], dictChanged = v, true
		}
	} else if changed && !s.t.device() {
		newDict["Resources"], dictChanged = ast.PdfDict{"ColorSpace": ast.PdfDict{s.targetName(nil): s.t.ColorSpace}}, true
	}
	if len(adds) > 0 {
		base := resObj
		if dictChanged {
			base = newDict["Resources"]
		}
		merged, err := s.withVariants(ctx, base, adds)
		if err != nil {
			return nil, false, fmt.Errorf("adding the copies the stream paints to its resources: %w", err)
		}
		newDict["Resources"], dictChanged = merged, true
	}
	if group {
		v, ch, err := s.rewriteGroup(ctx, dict["Group"], false)
		if err != nil {
			return nil, false, err
		}
		if ch {
			newDict["Group"], dictChanged = v, true
		}
	}
	switch {
	case changed:
		return ast.NewLazyStream(newDict, out.Bytes), true, nil
	case dictChanged:
		return ast.NewLazyStream(newDict, stream.Bytes), true, nil
	}
	return nil, false, nil
}

// rewritePattern converts a pattern (ISO 32000-1, 8.7): a tiling pattern's
// content (8.7.3), or a shading pattern's shading (8.7.4). An uncoloured
// tiling pattern's colour operators set no colour (8.7.3.3), and convert all
// the same: what it draws stays as it was, and the output names no space
// beside the target.
func (s *session) rewritePattern(ctx context.Context, obj ast.PdfObject, depth int) (ast.PdfObject, bool, error) {
	return s.edit(ctx, obj, "pattern", func(resolved ast.PdfObject) (ast.PdfObject, bool, error) {
		switch v := resolved.(type) {
		case ast.PdfStream:
			if err := s.checkDepth(depth + 1); err != nil {
				return nil, false, err
			}
			// A tiling pattern's cell paints under the graphics state of
			// the pattern's establishment (8.7.3.1), not the painting's.
			return s.rewritePainting(ctx, v, nil, depth+1, false, s.streamID("pattern", obj))
		case ast.PdfDict:
			sh, ch, err := s.rewriteShading(ctx, v["Shading"])
			if err != nil || !ch {
				return nil, false, err
			}
			out := maps.Clone(v)
			out["Shading"] = sh
			return out, true, nil
		}
		return nil, false, nil
	})
}

// rewriteType3 converts the glyph descriptions of a Type 3 font (ISO
// 32000-1, 9.6.5), painted with the font's /Resources or, lacking them, the
// resources of the content that shows the font. A glyph that begins with d1
// sets no colour of its own (Table 113), and its colour operators convert
// all the same, as an uncoloured pattern's do.
func (s *session) rewriteType3(ctx context.Context, obj ast.PdfObject, parent ast.PdfDict, depth int) (ast.PdfObject, bool, error) {
	return s.edit(ctx, obj, "Type 3 font", func(resolved ast.PdfObject) (ast.PdfObject, bool, error) {
		font, ok := resolved.(ast.PdfDict)
		if !ok {
			return nil, false, nil
		}
		if sub, _ := s.resolveName(ctx, font["Subtype"]); sub != "Type3" {
			return nil, false, nil
		}
		if err := s.checkDepth(depth); err != nil {
			return nil, false, err
		}
		res := parent
		if font["Resources"] != nil {
			r, err := s.resolveDict(ctx, font["Resources"])
			if err != nil {
				return nil, false, err
			}
			res = r
		}
		procs, ch, err := s.rewriteEach(ctx, font["CharProcs"], "glyphs", func(o ast.PdfObject) (ast.PdfObject, bool, error) {
			return s.edit(ctx, o, "glyph", func(g ast.PdfObject) (ast.PdfObject, bool, error) {
				stream, ok := g.(ast.PdfStream)
				if !ok {
					return nil, false, nil
				}
				// A glyph's overprinting is judged where the text shows it,
				// under the state it inherits there
				// ([contentRewriter.judgeShow]).
				// A glyph has no resources of its own (9.6.5): the font's
				// serve every glyph, so no copy is named in one.
				out, _, changed, err := s.rewriteStreamContent(ctx, stream, res, "", false)
				if err != nil || !changed {
					return nil, false, err
				}
				return out, true, nil
			})
		})
		if err != nil {
			return nil, false, err
		}
		out := maps.Clone(font)
		changed := false
		if ch {
			out["CharProcs"], changed = procs, true
		}
		if font["Resources"] != nil {
			v, rch, err := s.rewriteResources(ctx, font["Resources"], depth)
			if err != nil {
				return nil, false, err
			}
			if rch {
				out["Resources"], changed = v, true
			}
		}
		return out, changed, nil
	})
}
