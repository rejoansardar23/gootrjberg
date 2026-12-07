package page

import (
	"context"
	"fmt"
	"image"
	"log/slog"
	"strings"
	"sync"

	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/core/ast"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/core/document"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/graphics"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/graphics/function"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/graphics/icc"
	pdfimage "github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/graphics/image"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/render/blend"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/render/colorconv"
)

// fromRGBMemoBits sizes the table a [blendConverter] remembers the colours
// it converted from sRGB in: 4096 slots. Anti-DoS guard, not spec-mandated:
// the table is direct-mapped and never grows, so an image of a million
// colours costs a million conversions and no memory, while the colours of a
// flat-coloured page all fit.
const fromRGBMemoBits = 12

// maxBlendSpaces bounds the blending colour spaces and the tint transforms
// one render keeps. Anti-DoS guard, not spec-mandated: a page names a
// handful of group spaces and spot colours, and past the bound a space or a
// transform is simply read again on each use.
const maxBlendSpaces = 1024

// blendConverter connects a grey or CMYK blending colour space with sRGB.
// To sRGB it reads the space as [colorconv] reads a colour in it, so a
// colour composited in the space shows as the same colour painted in sRGB
// does. From sRGB it converts a CMYK space, and a grey ICCBased space,
// through an ICC link from sRGB to the profile the space is read through
// ([blendLinkOptions]), and DeviceGray, CalGray, or a space whose profile
// holds no way back from the connection space, by the device formulas of
// ISO 32000-1, 10.3. A colour painted under /UseBlackPtComp /OFF converts
// through a second link, the first without black point compensation
// ([blendConverter.FromRGBUncompensated]).
//
// It is safe for concurrent use.
type blendConverter struct {
	kind blend.Kind
	to   colorconv.Converter
	// link converts sRGB to the space, nil for the device formula.
	link *icc.Link
	// src and dst are link's profiles, from which the uncompensated link is
	// built on first use: most pages never turn compensation off.
	src, dst *icc.Profile
	// formula is the space converted by the device formulas.
	formula *blend.Space

	offOnce sync.Once
	off     *icc.Link

	mu   sync.Mutex
	in   [4]float64
	keys []uint32
	memo []blend.Components
}

// uncompensatedKey is the bit a memo key of [blendConverter] sets for a
// colour converted without black point compensation, which keeps the two
// conversions of one colour in separate slots.
const uncompensatedKey = uint32(1) << 25

func (c *blendConverter) ToRGB(comps blend.Components) [3]float32 {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := c.kind.Channels()
	for i := range n {
		c.in[i] = float64(comps[i])
	}
	r, g, b := c.to.RGB(c.in[:n])
	return [3]float32{r, g, b}
}

func (c *blendConverter) FromRGB(rgb [3]float32) blend.Components {
	if c.link == nil {
		return c.formula.FromRGB(rgb)
	}
	return c.convert(c.link, rgb, 0)
}

// Profiled reports a grey space taken from sRGB through its ICC profile
// ([blend.ProfiledConverter]), whose luminosity reads through sRGB.
func (c *blendConverter) Profiled() bool {
	return c.kind == blend.Gray && c.link != nil
}

// FromRGBUncompensated converts rgb as [blendConverter.FromRGB] does, through
// the link without black point compensation (ISO 32000-2, Table 57). The
// device formula, which knows no black points, converts as before.
func (c *blendConverter) FromRGBUncompensated(rgb [3]float32) blend.Components {
	if c.link == nil {
		return c.formula.FromRGB(rgb)
	}
	c.offOnce.Do(func() {
		link, err := icc.NewLink(c.src, c.dst, blendLinkOptions(false))
		if err != nil || link.OutputChannels() != c.kind.Channels() {
			// The compensated link of the same profiles was built, so this
			// does not fail; should it, the colour keeps that link.
			return
		}
		c.off = link
	})
	if c.off == nil {
		return c.convert(c.link, rgb, 0)
	}
	return c.convert(c.off, rgb, uncompensatedKey)
}

// convert converts rgb through link, remembering the result under a key with
// the bits of tag set.
func (c *blendConverter) convert(link *icc.Link, rgb [3]float32, tag uint32) blend.Components {
	c.mu.Lock()
	defer c.mu.Unlock()
	// The renderer's rasters hold 8-bit colours at heart, so a colour is
	// quantised to 8 bits a channel and converted as such, whatever was
	// converted before; bit 24 keeps the empty slot unmatched.
	q := [3]uint8{to8(rgb[0]), to8(rgb[1]), to8(rgb[2])}
	key := tag | uint32(1)<<24 | uint32(q[0])<<16 | uint32(q[1])<<8 | uint32(q[2])
	if c.keys == nil {
		c.keys = make([]uint32, 1<<fromRGBMemoBits)
		c.memo = make([]blend.Components, 1<<fromRGBMemoBits)
	}
	slot := (uint64(key) * 0x9E3779B97F4A7C15) >> (64 - fromRGBMemoBits)
	if c.keys[slot] == key {
		return c.memo[slot]
	}
	in := [3]float64{float64(q[0]) / 255, float64(q[1]) / 255, float64(q[2]) / 255}
	var out [4]float64
	link.Convert(in[:], out[:])
	comps := blend.Components{float32(out[0]), float32(out[1]), float32(out[2]), float32(out[3])}
	c.keys[slot], c.memo[slot] = key, comps
	return comps
}

// to8 rounds v, in [0, 1], to an 8-bit level.
func to8(v float32) uint8 {
	switch {
	case !(v > 0):
		return 0
	case v >= 1:
		return 255
	}
	return uint8(v*255 + 0.5)
}

// groupSpace returns the blending colour space a transparency group's /CS
// object cs names (ISO 32000-1, 11.3.4, Table 147), against resources, or nil
// for sRGB: when cs is absent or names an RGB space, which the renderer
// blends in sRGB, or a space it does not blend in. DeviceGray, CalGray and a
// one-component ICCBased space are grey; DeviceCMYK and a four-component
// ICCBased space are CMYK. An ICCBased space whose profile litho cannot use
// sorts as its /Alternate does ([renderer.readGroupSpace]). Spaces are kept
// per render by their definition.
//
// Lab and the special families are no blending space Table 147 admits, and
// a calibrated or ICC RGB space blends in sRGB rather than in its own
// primaries: the renderer's elements are all sRGB, so the round trip would
// only approximate them.
func (r *renderer) groupSpace(cs ast.PdfObject, resources ast.PdfDict) *blend.Space {
	if cs == nil {
		return nil
	}
	resolved, err := document.ResolveObject(r.ctx, r.doc, cs)
	if err != nil {
		return nil
	}
	read, substituted := r.readGroupSpace(resolved)
	kind, key, ok := r.blendKind(read)
	if !ok {
		return nil
	}
	if substituted {
		// The space is still the group's /CS: colours selected in it keep
		// their components ([renderer.nativeColor]), and it is told apart
		// from the alternate named on its own.
		key = fmt.Sprintf("%v", resolved)
	}
	if sp, ok := r.spaces[key]; ok {
		return sp
	}
	to, err := colorconv.ForObject(r.ctx, r.doc, cs, resources, colorconv.Options{Page: r.page.Dict, Cache: r.colorCache})
	if err != nil {
		r.skip("group colour space", err)
		return nil
	}
	conv := &blendConverter{kind: kind, to: to, formula: blend.NewSpace(kind, key, nil)}
	conv.link, conv.src, conv.dst = r.linkFromRGB(read, kind)
	sp := blend.NewSpace(kind, key, conv)
	if len(r.spaces) < maxBlendSpaces {
		r.spaces[key] = sp
	}
	return sp
}

// readGroupSpace returns the resolved colour space a group whose resolved
// /CS is cs blends in: cs, or the /Alternate of an ICCBased space whose
// profile litho cannot use ([pdfimage.SubstituteICCAlternate]), which ISO
// 32000-1, 8.6.5.5, Table 66 has a reader use in its place, and which the
// group's colours are converted through ([colorconv.ForObject]). The intent
// is relative colorimetric, the one those colours are read under. An
// alternate that is a special space then blends in sRGB, as Table 147
// admits none. It reports whether the alternate replaced cs.
func (r *renderer) readGroupSpace(cs ast.PdfObject) (ast.PdfObject, bool) {
	alt, ok := pdfimage.SubstituteICCAlternate(r.ctx, r.doc, cs, icc.RelativeColorimetric, pdfimage.RoleSpace)
	if !ok {
		return cs, false
	}
	resolved, err := document.ResolveObject(r.ctx, r.doc, alt)
	if err != nil {
		return cs, false
	}
	return resolved, true
}

// blendKind returns the blending family of the resolved colour space object
// cs and the key its definition is told apart by, false when the renderer
// blends it in sRGB.
func (r *renderer) blendKind(cs ast.PdfObject) (blend.Kind, string, bool) {
	switch v := cs.(type) {
	case ast.PdfName:
		switch v {
		case graphics.FamilyDeviceGray:
			return blend.Gray, string(v), true
		case graphics.FamilyDeviceCMYK:
			return blend.CMYK, string(v), true
		}
	case ast.PdfArray:
		if len(v) < 2 {
			return 0, "", false
		}
		family, err := document.ResolveName(r.ctx, r.doc, v[0])
		if err != nil {
			return 0, "", false
		}
		key := fmt.Sprintf("%v", v)
		switch family {
		case graphics.FamilyCalGray:
			return blend.Gray, key, true
		case graphics.FamilyICCBased:
			space, err := graphics.DescribeColorSpace(r.ctx, r.doc, v)
			if err != nil {
				return 0, "", false
			}
			switch space.Components {
			case 1:
				return blend.Gray, key, true
			case 4:
				return blend.CMYK, key, true
			}
		}
	}
	return 0, "", false
}

// linkFromRGB returns the ICC link from sRGB to the profile the resolved
// space cs, a blending space of family kind, is read through: its own for an
// ICCBased space, the page's DeviceCMYK reading for DeviceCMYK
// ([pdfimage.CMYKProfile]). It returns nil, and the device formula then
// applies, for DeviceGray and CalGray, and when the profile holds no way
// back from the connection space. It also returns the link's two profiles.
//
// ISO 32000-1, 11.3.4 converts a colour painted into a group into the
// group's blending colour space, which for an ICCBased space is the
// profile's (8.6.5.5): through it, a colour drawn in a grey group reads as
// the same colour drawn outside it, where the formula's luminance, read back
// through a profile whose tone curve is not sRGB's, reads another grey. A
// colour under another intent than relative colorimetric that cannot keep
// its components ([renderer.nativeUnder]) enters the group the same way.
// DeviceGray keeps the formula ISO 32000-1, 10.3.2 defines for it, and so
// does CalGray, which litho reads by formulas with no profile to link to.
//
// # Corpus evidence
//
//   - litho greygroup_2b.pdf: in a page group of a linear tone curve, an RGB
//     grey 0.66 drew 213 through the formula and draws 170, as outside the
//     group and on poppler 26.09.0, PDFium and MuPDF 1.26.10. In a group of
//     an L* profile whose perceptual table reads lighter, a fill of its own
//     space under /Perceptual drew 163 and draws 171, as poppler (171) and
//     PDFium (170) draw it; MuPDF keeps its components (118).
//   - All corpora: 6 files name a grey ICCBased group (blendcs_4,
//     iccgroupalt_2b, pdfjs bug1721218_reduced, veraPDF 6-2-4-3-t04-fail-n,
//     -p, -u). Two draw otherwise: 0.95% of fail-u's page drew more than 8
//     levels from poppler 26.09.0, none does now, and 8 pixels of
//     bug1721218_reduced move by at most 2 levels.
func (r *renderer) linkFromRGB(cs ast.PdfObject, kind blend.Kind) (*icc.Link, *icc.Profile, *icc.Profile) {
	var dst *icc.Profile
	if _, isArray := cs.(ast.PdfArray); isArray {
		dst = pdfimage.ICCBasedProfile(r.ctx, r.doc, cs)
	} else if kind == blend.CMYK {
		dst = pdfimage.CMYKProfile(r.ctx, r.doc, r.page.Dict)
	}
	if dst == nil {
		return nil, nil, nil
	}
	src, err := icc.Parse(icc.SRGBProfile())
	if err != nil {
		r.doc.Logger.Debug("render: reading the sRGB profile", slog.Any("err", err))
		return nil, nil, nil
	}
	link, err := icc.NewLink(src, dst, blendLinkOptions(true))
	if err != nil || link.OutputChannels() != kind.Channels() {
		r.doc.Logger.Debug("render: no link from sRGB to the group's profile; using the device formula", slog.Any("err", err))
		return nil, nil, nil
	}
	return link, src, dst
}

// deviceCMYK returns the blending colour space of a page drawn for a CMYK
// device ([Options.CMYK]): DeviceCMYK, read in profile, or in the profile
// DeviceCMYK is read in for the page when profile is nil. Its key is
// DeviceCMYK's, so the device colours [renderer.nativeColor] passes through
// keep their components. A profile of another component count fails with
// [ErrInvalidOptions].
func (r *renderer) deviceCMYK(profile *icc.Profile) (*blend.Space, error) {
	name := ast.PdfName(graphics.FamilyDeviceCMYK)
	if profile == nil {
		if sp := r.groupSpace(name, nil); sp != nil {
			return sp, nil
		}
		// DeviceCMYK always converts; should it not, the device formulas
		// of ISO 32000-1, 10.3 connect it with sRGB.
		return blend.NewSpace(blend.CMYK, string(name), nil), nil
	}
	if profile.Components() != 4 {
		return nil, fmt.Errorf("%w: a CMYK device profile of %d components", ErrInvalidOptions, profile.Components())
	}
	srgb, err := icc.Parse(icc.SRGBProfile())
	if err != nil {
		return nil, fmt.Errorf("reading the sRGB profile: %w", err)
	}
	toRGB, err := icc.NewLink(profile, srgb, blendLinkOptions(true))
	if err != nil {
		return nil, fmt.Errorf("%w: linking the CMYK device profile to sRGB: %w", ErrInvalidOptions, err)
	}
	conv := &blendConverter{kind: blend.CMYK, to: linkConverter{toRGB}, formula: blend.NewSpace(blend.CMYK, string(name), nil)}
	link, err := icc.NewLink(srgb, profile, blendLinkOptions(true))
	if err == nil && link.OutputChannels() == 4 {
		conv.link, conv.src, conv.dst = link, srgb, profile
	} else {
		r.doc.Logger.Debug("render: no link from sRGB to the CMYK device profile; using the device formula", slog.Any("err", err))
	}
	return blend.NewSpace(blend.CMYK, string(name), conv), nil
}

// blendLinkOptions returns the options of the ICC links between sRGB and a
// CMYK or grey ICCBased blending space, both ways: the relative colorimetric
// intent the page is read under (ISO 32000-1, 8.6.5.8), with black point
// compensation (ISO 18619:2015) when compensate is set. ISO 32000-1, 8.6.5.8
// leaves how an intent is honoured to the conforming reader.
//
// The intent stays relative colorimetric whatever intent a colour was
// painted under: the colour reaches sRGB under its own intent, and the
// group's composite reads back under relative colorimetric
// ([renderer.nativeUnder]), so entering the group through the inverse of
// that reading draws the colour as it draws outside the group, as poppler
// 26.09.0 draws it, blending every group in its device RGB. Compensating
// keeps the links the inverse of litho's reading of the space into sRGB,
// which compensates ([icc.Profile.NewTransform]), so a colour painted in
// sRGB into a CMYK or grey group reads back as itself, and a CMYK device's
// inks read as the page's DeviceCMYK does in the same profile.
// poppler builds every Little CMS transform with
// cmsFLAGS_BLACKPOINTCOMPENSATION, an ICC source to a CMYK display profile
// included, and litho's links match Little CMS 2.19's under that flag.
// PDFium converts to sRGB alone and has no CMYK link to compare with.
// Uncompensated, sRGB black reached the profile's darkest clipped inks
// rather than its black point, and a profile whose black is lighter than
// sRGB's read K alone lighter through the device than through the page.
//
// Every link compensates but one: a colour painted under /UseBlackPtComp
// /OFF (ISO 32000-2, Table 57) enters a CMYK or grey space through a second
// link from sRGB without compensation ([blendConverter.FromRGBUncompensated]),
// as it reached sRGB uncompensated, and as Little CMS converts without the
// flag.
// /ON and /Default compensate. The links back to sRGB always compensate: they
// read the composite, which no one graphics state painted.
//
// # Corpus evidence
//
//   - All corpora: of the 11 distinct CMYK output intent profiles of 110
//     files, every one with a black point above XYZ 0 read K alone through
//     the device 14 to 118 levels lighter than through the page's DeviceCMYK
//     reading; compensated, the two agree to the level.
//   - litho, govdocs, pdfjs: the render, flatten, recolor and redact-render
//     cells score as before. DeviceCMYK under litho's built-in profile, whose
//     black point is XYZ 0, converts as before; only pdfjs issue8019 and
//     issue19319 flatten to other composites, within the cell's bars.
func blendLinkOptions(compensate bool) icc.TransformOptions {
	return icc.TransformOptions{Intent: icc.RelativeColorimetric, BlackPointCompensation: compensate}
}

// linkConverter reads colours through an ICC link to sRGB, a
// [colorconv.Converter]. It is safe for concurrent use, as [icc.Link] is.
type linkConverter struct{ link *icc.Link }

func (c linkConverter) RGB(components []float64) (r, g, b float32) {
	var out [3]float64
	c.link.Convert(components, out[:])
	return float32(out[0]), float32(out[1]), float32(out[2])
}

// solid is the colour of a painting of one colour: its sRGB, which a group
// blending in sRGB takes, and its components in the blending colour space of
// the group being painted when that is another.
type solid struct {
	rgb [3]float32
	in  blend.Components
}

// solidOf returns the solid colour of c, whose sRGB conv gave as rgb, for the
// group being painted. A colour in the group's own space, or in a device
// space the group's converts from by ISO 32000-1, 10.3, keeps its
// components ([renderer.nativeColor]) unless the graphics state's rendering
// intent reads them otherwise ([renderer.nativeUnder]); any other reaches
// the group through its sRGB (11.3.4 converts it into the blending colour
// space), without black point compensation under /UseBlackPtComp /OFF (ISO
// 32000-2, Table 57), as it reached sRGB.
func (r *renderer) solidOf(s *scope, c graphics.Color, rgb [3]float32) solid {
	sp := r.top().group.Space()
	if sp == nil {
		return solid{rgb: rgb, in: blend.Components{rgb[0], rgb[1], rgb[2]}}
	}
	if comps, ok := r.nativeColor(s, c, sp); ok && r.nativeUnder(s, c.Space, icc.ParseIntent(r.m.Current().RenderingIntent)) {
		return solid{rgb: rgb, in: comps}
	}
	if r.blackPointCompensation() == icc.BPCOff {
		return solid{rgb: rgb, in: sp.FromRGBUncompensated(rgb)}
	}
	return solid{rgb: rgb, in: sp.FromRGB(rgb)}
}

// nativeColor returns the components in sp of the colour c, painted against
// s's resources, when they need no trip through sRGB: c is in the space sp is,
// a DeviceGray colour enters a DeviceCMYK space as black alone (ISO 32000-1,
// 10.3), and a Separation or DeviceN colour whose alternate is sp's device
// space is its tint transform's output (8.6.6.4, 8.6.6.5). It reports false
// otherwise, under a transfer function, which applies to the device colour
// after conversion (10.5), and where a default colour space of the resources
// stands in for the device space (8.6.5.6).
func (r *renderer) nativeColor(s *scope, c graphics.Color, sp *blend.Space) (blend.Components, bool) {
	if r.currentTransfer() != nil {
		return blend.Components{}, false
	}
	key := sp.Key()
	switch c.Space.Family {
	case graphics.FamilyDeviceCMYK:
		if key == graphics.FamilyDeviceCMYK && !r.hasDefault(s, "DefaultCMYK") {
			return componentsOf(c.Components, 4), true
		}
	case graphics.FamilyDeviceGray:
		if r.hasDefault(s, "DefaultGray") {
			break
		}
		g := componentsOf(c.Components, 1)[0]
		switch key {
		case graphics.FamilyDeviceGray:
			return blend.Components{g}, true
		case graphics.FamilyDeviceCMYK:
			return blend.Components{0, 0, 0, 1 - g}, true
		}
	case graphics.FamilyICCBased, graphics.FamilyCalGray:
		if c.Space.Object != nil && fmt.Sprintf("%v", c.Space.Object) == key {
			return componentsOf(c.Components, sp.Kind().Channels()), true
		}
	case graphics.FamilySeparation, graphics.FamilyDeviceN:
		if (key == graphics.FamilyDeviceCMYK || key == graphics.FamilyDeviceGray) && !r.hasDefault(s, ast.PdfName("Default"+strings.TrimPrefix(key, "Device"))) {
			return r.tintIn(c, key, sp.Kind().Channels())
		}
	}
	return blend.Components{}, false
}

// nativeUnder reports whether a colour in space, painted against s's
// resources and converted under the given rendering intent (ISO 32000-1,
// 8.6.5.8), may keep the components [renderer.nativeColor] passes into a
// blending colour space. A group's composite reads back to sRGB under
// relative colorimetric, the initial intent ([renderer.groupSpace],
// [blendLinkOptions]), as no one graphics state painted it, so a colour
// painted under another intent keeps its components only where its space
// reads alike under both ([renderer.readsAlike]): DeviceGray, which ISO
// 32000-1, 10.3 carries into grey and CMYK by formula, and a profile whose
// tables for the two intents agree. Any other reaches the group through its
// sRGB under its own intent, as a colour in another space does (11.3.4), and
// reads as the same colour drawn outside the group: the native components
// would read under the group's intent instead.
//
// A page drawn for a CMYK device ([Options.CMYK]) or composited in its
// DeviceCMYK to preview overprinting ([Options.Overprint]) writes the
// device's own inks, which no intent converts, and keeps them.
//
// # Corpus evidence
//
//   - All corpora: 7 files paint under a perceptual ri or state an image
//     /Intent /Perceptual and hold a grey or CMYK transparency group (pdfjs
//     bug1721218_reduced, issue14297, issue14562, issue18444, issue18956,
//     issue19319; govdocs thread_200_200804). Every one of their pages draws
//     as before, their profiles reading alike; without the comparison
//     issue19319's pages 8, 9 and 19 drew farther from poppler 26.09.0, a
//     saturated ink taken through sRGB.
//   - litho cmykintent_2b.pdf: an image and a fill in a CMYK profile whose
//     perceptual table reads K 0.5 lighter, after /Perceptual ri, in a page
//     group of that profile, drew as relative colorimetric reads them (118);
//     they now draw 184, as outside the group and on poppler. MuPDF 1.26.10
//     draws 118.
func (r *renderer) nativeUnder(s *scope, space graphics.ColorSpace, intent icc.Intent) bool {
	if r.deviceInks || intent&3 == icc.RelativeColorimetric || space.Family == graphics.FamilyDeviceGray {
		return true
	}
	return r.readsAlike(s, space, intent&3)
}

// alikeSteps is how many values per component [renderer.readsAlike] samples
// a space at: 0, 1/4 ... 1, 625 colours of a CMYK space.
const alikeSteps = 5

// readsAlike reports whether the colours of space, against s's resources,
// read in sRGB to within one 8-bit level alike under the given rendering
// intent and under relative colorimetric, sampled at [alikeSteps] values per
// component. A space it cannot read reports false. Answers are kept per
// render by the space's definition and the intent, up to [maxBlendSpaces].
func (r *renderer) readsAlike(s *scope, space graphics.ColorSpace, intent icc.Intent) bool {
	key := fmt.Sprintf("%s|%v|%d", space.Family, space.Object, intent)
	if v, ok := r.alike[key]; ok {
		return v
	}
	alike := r.compareIntents(s, space, intent)
	if r.alike == nil {
		r.alike = make(map[string]bool)
	}
	if len(r.alike) < maxBlendSpaces {
		r.alike[key] = alike
	}
	return alike
}

func (r *renderer) compareIntents(s *scope, space graphics.ColorSpace, intent icc.Intent) bool {
	n := space.Components
	if n < 1 || n > 4 {
		return false
	}
	var res ast.PdfDict
	if s != nil {
		res = s.resources
	}
	opts := r.colorOptions()
	opts.Intent = intent.String()
	under, err := colorconv.For(r.ctx, r.doc, space, res, opts)
	if err != nil {
		return false
	}
	opts.Intent = icc.RelativeColorimetric.String()
	relative, err := colorconv.For(r.ctx, r.doc, space, res, opts)
	if err != nil {
		return false
	}
	comps := make([]float64, n)
	idx := make([]int, n)
	for {
		for i, v := range idx {
			comps[i] = float64(v) / (alikeSteps - 1)
		}
		ur, ug, ub := under.RGB(comps)
		rr, rg, rb := relative.RGB(comps)
		if levelsApart(ur, rr) || levelsApart(ug, rg) || levelsApart(ub, rb) {
			return false
		}
		i := 0
		for ; i < n; i++ {
			if idx[i]++; idx[i] < alikeSteps {
				break
			}
			idx[i] = 0
		}
		if i == n {
			return true
		}
	}
}

// levelsApart reports two sRGB components more than one 8-bit level apart.
func levelsApart(a, b float32) bool {
	d := a - b
	return d > 1.0/255 || d < -1.0/255
}

// nativeImage returns the colour of an image of width by height samples in
// sp, the blending colour space of the group being painted, as planes of
// three components each in the red, green and blue channels
// ([renderer.paintPlanes]), when it needs no trip through sRGB: the image's
// /ColorSpace is one whose colours [renderer.nativeColor] passes through,
// a device or ICC space, and its samples decode in it at that size. It
// returns nil otherwise, for samples a soft mask's /Matte preblends (ISO
// 32000-1, 11.6.5.3), which the native reading leaves preblended, and for an
// image converted under a rendering intent its native samples would not read
// under ([renderer.nativeUnder]): its own /Intent, else the graphics
// state's (8.6.5.8).
//
// ISO 32000-1, 11.3.4 converts a colour painted into a group into the
// group's blending colour space, which a colour already in it needs none
// of: a DeviceCMYK image in a DeviceCMYK group composites its own inks, as
// a DeviceCMYK fill does. Read through sRGB, a saturated ink comes back
// as other inks: the sRGB it reads as lies outside the gamut the profile's
// tables back from the connection space reach.
//
// # Corpus evidence
//
//   - litho blendspace_2b: the raster fallback's DeviceCMYK image of the
//     page's process cyan, drawn back into the page's DeviceCMYK group,
//     drew 1,755 pixels at 4 167 221 where the cyan fill beside it draws
//     0 174 239; poppler 26.09.0 and PDFium draw both alike.
//   - govdocs, pdfjs: flattening writes other composites for 9 files whose
//     CMYK page groups draw images. Of the 16 pages, 11 differ less from the
//     source by litho's rendering, 5 by at most 800 levels summed over the
//     page more; the flatten, render and recolor cells score as before.
func (r *renderer) nativeImage(s *scope, name ast.PdfName, stream ast.PdfStream, sp *blend.Space, width, height int) []image.Image {
	cs, ok := stream.Dict["ColorSpace"]
	if !ok || sp == nil {
		return nil
	}
	space, err := graphics.DescribeColorSpace(r.ctx, r.doc, cs)
	if err != nil {
		return nil
	}
	switch space.Family {
	case graphics.FamilyDeviceGray, graphics.FamilyDeviceCMYK, graphics.FamilyICCBased, graphics.FamilyCalGray:
	default:
		// A tinted or indexed image maps each sample through a function or
		// a palette, which its native samples do not apply.
		return nil
	}
	if _, ok := r.nativeColor(s, graphics.Color{Space: space, Components: make([]float64, space.Components)}, sp); !ok {
		return nil
	}
	if !r.nativeUnder(s, space, r.paintedIntent(stream.Dict)) {
		return nil
	}
	if r.preblended(stream) {
		return nil
	}
	native, ok, err := pdfimage.DecodeStreamNative(r.ctx, r.doc, &document.Page{Dict: r.page.Dict, Resources: s.resources}, name, stream)
	if err != nil {
		r.doc.Logger.Debug("render: reading an image's own components", slog.String("image", string(name)), slog.Any("err", err))
		return nil
	}
	n := sp.Kind().Channels()
	if !ok || native.Width != width || native.Height != height || (native.Components != n && (native.Components != 1 || n != 4)) {
		return nil
	}
	px := width * height
	if len(native.Data) < px*native.Components {
		return nil
	}
	comps := func(i int) (c blend.Components) {
		d := native.Data[i*native.Components:]
		if native.Components == 1 && n == 4 {
			// ISO 32000-1, 10.3: a DeviceGray colour enters CMYK as black
			// alone.
			return blend.Components{0, 0, 0, float32(255-d[0]) / 255}
		}
		for k := range n {
			c[k] = float32(d[k]) / 255
		}
		return c
	}
	if n == 1 {
		return []image.Image{&image.Gray{Pix: native.Data[:px], Stride: width, Rect: image.Rect(0, 0, width, height)}}
	}
	inks := image.NewNRGBA(image.Rect(0, 0, width, height))
	black := image.NewGray(image.Rect(0, 0, width, height))
	for i := range px {
		c := comps(i)
		inks.Pix[4*i], inks.Pix[4*i+1], inks.Pix[4*i+2], inks.Pix[4*i+3] = to8(c[0]), to8(c[1]), to8(c[2]), 0xff
		black.Pix[i] = to8(c[3])
	}
	return []image.Image{inks, black}
}

// preblended reports whether the soft mask of an image dictionary names a
// /Matte, whose samples hold the colour preblended with it (ISO 32000-1,
// 11.6.5.3).
func (r *renderer) preblended(stream ast.PdfStream) bool {
	obj, ok := stream.Dict["SMask"]
	if !ok {
		return false
	}
	sm, err := document.ResolveStream(r.ctx, r.doc, obj)
	if err != nil || sm.Dict == nil {
		return false
	}
	_, matte := sm.Dict["Matte"]
	return matte
}

// componentsOf clips the first n of comps to [0, 1], a missing one 0.
func componentsOf(comps []float64, n int) blend.Components {
	var out blend.Components
	for i := range n {
		if i < len(comps) {
			out[i] = float32(min(max(comps[i], 0), 1))
		}
	}
	return out
}

// hasDefault reports whether s's resources name the default colour space
// name (ISO 32000-1, 8.6.5.6).
func (r *renderer) hasDefault(s *scope, name ast.PdfName) bool {
	if s == nil || s.resources == nil {
		return false
	}
	spaces, err := document.ResolveDict(r.ctx, r.doc, s.resources["ColorSpace"])
	if err != nil || spaces == nil {
		return false
	}
	_, ok := spaces[name]
	return ok
}

// tintIn evaluates the tint transform of c's Separation or DeviceN space when
// its alternate space is the device space family, of n components, and
// returns the result. Compiled transforms are kept per render by the space's
// definition, failures included.
func (r *renderer) tintIn(c graphics.Color, family string, n int) (blend.Components, bool) {
	arr, err := document.ResolveArray(r.ctx, r.doc, c.Space.Object)
	if err != nil || len(arr) < 4 {
		return blend.Components{}, false
	}
	alt, err := document.ResolveName(r.ctx, r.doc, arr[2])
	if err != nil || string(alt) != family {
		return blend.Components{}, false
	}
	key := fmt.Sprintf("%v", arr)
	fn, ok := r.tints[key]
	if !ok {
		fn, err = function.New(r.ctx, r.doc, arr[3])
		if err != nil || fn.Outputs() != n {
			fn = nil
		}
		if len(r.tints) < maxBlendSpaces {
			r.tints[key] = fn
		}
	}
	if fn == nil {
		return blend.Components{}, false
	}
	in := make([]float64, fn.Inputs())
	for i := range in {
		if i < len(c.Components) {
			in[i] = min(max(c.Components[i], 0), 1)
		}
	}
	out, err := fn.Eval(in)
	if err != nil || len(out) < n {
		return blend.Components{}, false
	}
	return componentsOf(out, n), true
}

// formSpace returns the blending colour space of a transparency group
// XObject painted into a raster of its own (ISO 32000-1, 11.6.6): the
// parent's when it is non-isolated, as it composites with the parent's stack
// (11.4.5), or states no /CS, the default Table 147 gives; the space its /CS
// names when its content paints with transparency ([renderer.paintsOpaque]).
//
// Deliberate leniency toward the rest, against Table 147, which converts
// every colour painted into a group into the group's /CS whether or not it
// composites with anything: a group whose content paints opaque, with
// Normal, stays in its parent's space. There the group's space changes no
// compositing, only the gamut of the trip into it and back, which poppler
// 26.09.0 and PDFium both skip, blending every group in their device RGB,
// while print producers such as InDesign state /CS /DeviceCMYK on groups
// that composite nothing, where honouring it would pull every RGB colour and
// image through the CMYK gamut.
func (r *renderer) formSpace(attrs blend.Attributes, cs ast.PdfObject, ref ast.PdfIndirectRef, resources ast.PdfDict) *blend.Space {
	parent := r.top().group.Space()
	if !attrs.Isolated || cs == nil || r.paintsOpaque(ref, resources) {
		return parent
	}
	return r.groupSpace(cs, resources)
}

// paintsOpaque reports whether the content of form ref, against resources,
// paints with no transparency at all, as [renderer.scanNormal] scans it with
// alpha set. The answer is kept per form.
func (r *renderer) paintsOpaque(ref ast.PdfIndirectRef, resources ast.PdfDict) bool {
	if v, ok := r.opaqueForms[ref.ObjectNum]; ok && ref.ObjectNum != 0 {
		return v
	}
	v := r.scanNormal(resources, true, 0, map[int]bool{ref.ObjectNum: true})
	if ref.ObjectNum != 0 {
		r.opaqueForms[ref.ObjectNum] = v
	}
	return v
}

// pageSpace returns the blending colour space of the page group (ISO
// 32000-1, 11.4.7), whose /Group /CS is cs: the space it names when force is
// set or the page's content paints with transparency, as
// [renderer.paintsOpaque] tells a form's, and sRGB, the space of the device
// the renderer draws for, otherwise. The leniency is [renderer.formSpace]'s.
func (r *renderer) pageSpace(cs ast.PdfObject, resources ast.PdfDict, force bool) *blend.Space {
	if cs == nil || !force && r.scanNormal(resources, true, 0, map[int]bool{}) {
		return nil
	}
	return r.groupSpace(cs, resources)
}

// PageBlendSpace returns the /CS object of pg's page group when [Render],
// with no [Options.GroupSpace], [Options.CMYK] or [Options.Overprint], blends
// the page group in the grey or CMYK space it names (ISO 32000-1, 11.4.7,
// Table 147): when the page's content paints with transparency, as
// [renderer.pageSpace] decides. It returns nil when the page group blends in
// sRGB. Only the page's resources are scanned: the page group is not drawn.
func PageBlendSpace(ctx context.Context, doc *document.Document, pg *document.Page) ast.PdfObject {
	r := &renderer{
		ctx:         ctx,
		doc:         doc,
		page:        pg,
		report:      &Report{},
		normalForms: make(map[int]bool),
		opaqueForms: make(map[int]bool),
		spaces:      make(map[string]*blend.Space),
		colorCache:  &colorconv.Cache{},
	}
	_, cs, _ := r.groupAttrs(pg.Dict)
	if r.pageSpace(cs, pg.DrawResources, false) == nil {
		return nil
	}
	return cs
}

// maskBounds is the bounds of the pixels a clip lets through, kept for the
// last clip asked about: the elements painted under one clip share it, and
// keeping one entry holds no mask long past its clip.
type maskBounds struct {
	clip   *clip
	bounds image.Rectangle
}

// clipMaskBounds returns the device pixels the current clip's mask lets
// through, the whole raster when the clip is a rectangle alone.
func (r *renderer) clipMaskBounds() image.Rectangle {
	c := r.clip()
	if c.node == nil {
		return image.Rect(0, 0, r.width, r.height)
	}
	if r.lastMask.clip == c {
		return r.lastMask.bounds
	}
	// Only the clip's rectangle can let a pixel through, so only it is
	// scanned, and of it only the pixels the clip's shapes can cover.
	sx0, sx1, sy0, sy1 := c.span(r.width, r.height)
	scan := image.Rect(sx0, sy0, sx1, sy1)
	if c.node.values == nil {
		scan = scan.Intersect(c.node.bounds)
	}
	values, err := c.node.in(scan)
	if err != nil {
		// A clip whose coverage cannot be made bounds nothing; the
		// element's own painting meets the error.
		r.doc.Logger.Debug("render: clip bounds", slog.Any("err", err))
		return image.Rect(0, 0, r.width, r.height)
	}
	x0, y0, x1, y1 := scan.Max.X, scan.Max.Y, scan.Min.X, scan.Min.Y
	for y := scan.Min.Y; y < scan.Max.Y; y++ {
		row := values[(y-scan.Min.Y)*scan.Dx() : (y-scan.Min.Y+1)*scan.Dx()]
		for i, v := range row {
			if v > 0 {
				x := scan.Min.X + i
				x0, x1 = min(x0, x), max(x1, x+1)
				y0, y1 = min(y0, y), max(y1, y+1)
			}
		}
	}
	var b image.Rectangle
	if x0 < x1 {
		b = image.Rect(x0, y0, x1, y1)
	}
	r.lastMask = maskBounds{clip: c, bounds: b}
	return b
}

// translucentState reports whether the graphics state parameter dictionary
// gs paints with transparency besides its blend mode: a constant alpha below
// 1 (ISO 32000-1, 11.6.4.4) or a soft mask other than /None (11.6.5.2).
func (r *renderer) translucentState(gs ast.PdfDict) bool {
	for _, key := range []ast.PdfName{"CA", "ca"} {
		if v, ok := document.Number(gs[key]); ok && v < 1 {
			return true
		}
	}
	sm, ok := gs["SMask"]
	if !ok {
		return false
	}
	name, err := document.ResolveName(r.ctx, r.doc, sm)
	return err != nil || name != "None"
}

// maskedImage reports whether the XObject dictionary dict is an image with a
// soft mask of its own: /SMask (ISO 32000-1, 11.6.5.3), or /SMaskInData
// other than 0 (ISO 32000-1, Table 89).
func (r *renderer) maskedImage(dict ast.PdfDict) bool {
	if dict["SMask"] != nil {
		return true
	}
	v, ok := document.Number(dict["SMaskInData"])
	return ok && v != 0
}
