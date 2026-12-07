package function

import (
	"context"
	"fmt"
	"math"

	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/core/ast"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/core/document"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/graphics/postscript"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/intconv"
)

// Bounds on the untrusted sizes a function object declares.
//
// # Corpus evidence
//
//   - All corpora: the largest tint transform sample table is 255 entries,
//     far below the maxSampleCount bound.
//   - All corpora: 336 files hold 10,516 function objects. The widest /Range
//     declares 4 outputs, and the widest /C0 holds 5 values (govdocs
//     thread_400_400932.pdf).
//   - pdfjs issue21089.pdf: the widest /Domain outside test fixtures, 8
//     inputs, the tint transform of an 8-colorant DeviceN space.
//   - verapdf PDF_A-1b__veraPDF_test_suite_6-1-12-t09-fail-a.pdf, litho
//     limits_2b.pdf: tint transforms of 12 and 33 inputs, built to break the
//     PDF/A DeviceN limits. The 33-input one is the only function past
//     maxInputs.
const (
	// maxSampleCount bounds the sample table of a type 0 function. /Size and
	// /BitsPerSample both come from the file, so their product is untrusted.
	// A tint transform samples one input, so its table is small; 1<<20 leaves
	// room for a multi-input function while keeping the decoded table under a
	// few megabytes. Anti-DoS, not spec-mandated.
	maxSampleCount = 1 << 20

	// maxOutputs bounds /Range, and /C0 and /C1 of a type 2 function.
	// Anti-DoS, not spec-mandated: ISO 32000-1, 7.10 puts no bound on a
	// function's outputs. The widest colour space a function feeds is DeviceN:
	// a shading's function returns one value per component of the shading's
	// colour space (ISO 32000-1, 8.7.4.5), and ISO 19005-2, 6.1.13 caps a
	// DeviceN space at 32 colorants, mirroring the architectural limit of ISO
	// 32000-1, Annex C, Table C.1. A tint transform returns only the
	// components of its alternate space, four at most.
	maxOutputs = 32

	// maxInputs bounds /Domain for the same reason. A Separation tint takes
	// one input and a DeviceN tint one per colorant (ISO 32000-1, 8.6.6.5),
	// so the 32-colorant limit is also the widest input a function takes.
	maxInputs = 32

	// maxStitchDepth bounds how deep type 3 functions nest inside one
	// another. A stitching function names its subfunctions by reference, so
	// a file can chain them without end, and each level is a Go call frame.
	// Anti-DoS, not spec-mandated: ISO 32000-1, 7.10.4 puts no bound on
	// nesting. A gradient stitches plain type 2 or type 0 segments, one level
	// deep; 8 leaves room for a producer that stitches stitched ramps.
	maxStitchDepth = 8

	// maxStitchFunctions bounds the functions compiled for one function
	// object, across every nesting level. /Functions can name the same object
	// in every slot at every level, so the tree a file describes grows as the
	// fan-out raised to the depth while its bytes stay small: a depth bound
	// alone does not stop that. Anti-DoS, not spec-mandated: ISO 32000-1,
	// 7.10.4 puts no bound on k. A multi-stop gradient stitches one segment
	// per pair of stops, a few dozen at most; 1024 leaves room for a ramp
	// written one segment per sample of an 8-bit table, four times over.
	maxStitchFunctions = 1024
)

// Function is a compiled PDF function, ready for repeated evaluation.
//
// Values are safe for concurrent reads after [New] returns: evaluation writes
// nothing back.
type Function struct {
	kind    int
	domain  []float64 // 2 per input
	rng     []float64 // 2 per output, may be nil for type 2
	outputs int

	// Type 0.
	size    []int
	encode  []float64
	decode  []float64
	samples []float64 // normalised to [0,1], outputs vary fastest

	// Type 2.
	c0, c1 []float64
	expN   float64

	// Type 4.
	program *postscript.Program

	// Type 3. encode is shared with type 0: here it holds one pair per part.
	bounds []float64
	parts  []*Function
}

// compileState tracks one [New] call across the subfunctions a type 3
// function nests: the objects on the current descent, which detect a function
// that names itself, and how many functions have been compiled, which
// [maxStitchFunctions] bounds. A subfunction shared by two slots is legal and
// compiled once per slot, so only the current descent is tracked, not every
// object seen.
type compileState struct {
	onPath   map[int]bool
	compiled int
}

// New compiles the PDF function object obj.
//
// Per ISO 32000-1, 7.10 a function is a dictionary or, for types 0 and 4, a
// stream. Types 0, 2, 3 and 4 are evaluated; any other /FunctionType returns
// [ErrUnsupportedType]. A type 3 function compiles its subfunctions too, at
// most [maxStitchDepth] levels deep and [maxStitchFunctions] in all, and one
// that names itself returns [ErrStitchCycle].
func New(ctx context.Context, doc *document.Document, obj ast.PdfObject) (*Function, error) {
	return newAt(ctx, doc, obj, &compileState{onPath: make(map[int]bool)}, 0)
}

// newAt compiles obj at nesting level depth of the [New] call st tracks.
func newAt(ctx context.Context, doc *document.Document, obj ast.PdfObject, st *compileState, depth int) (*Function, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("compiling function: %w", err)
	}
	st.compiled++
	if st.compiled > maxStitchFunctions {
		return nil, fmt.Errorf("%w: more than %d functions", ErrStitchTooLarge, maxStitchFunctions)
	}
	if ref, isRef := obj.(ast.PdfIndirectRef); isRef {
		if st.onPath[ref.ObjectNum] {
			return nil, fmt.Errorf("%w: object %d", ErrStitchCycle, ref.ObjectNum)
		}
		st.onPath[ref.ObjectNum] = true
		defer delete(st.onPath, ref.ObjectNum)
	}

	resolved, err := document.ResolveObject(ctx, doc, obj)
	if err != nil {
		return nil, fmt.Errorf("resolving function object: %w", err)
	}

	// isStream is tracked explicitly rather than inferred from stream.Dict:
	// the zero ast.PdfStream carries a nil dict AND a nil loader, so a field
	// check would confuse "not a stream" with "a stream whose dict is empty"
	// and could reach DecodeStream with nothing to read.
	var dict ast.PdfDict
	var stream ast.PdfStream
	var isStream bool
	switch v := resolved.(type) {
	case ast.PdfStream:
		stream, dict, isStream = v, v.Dict, true
	case ast.PdfDict:
		dict = v
	default:
		return nil, fmt.Errorf("%w: got %T", ErrMalformed, resolved)
	}

	typeNum, err := document.ResolveInt(ctx, doc, dict["FunctionType"])
	if err != nil {
		return nil, fmt.Errorf("%w: no /FunctionType: %w", ErrMalformed, err)
	}

	f := &Function{kind: intconv.Clamp(typeNum)}
	if f.domain, err = floats(ctx, doc, dict["Domain"]); err != nil || len(f.domain) < 2 || len(f.domain)%2 != 0 {
		return nil, fmt.Errorf("%w: /Domain is required and holds pairs", ErrMalformed)
	}
	if len(f.domain)/2 > maxInputs {
		return nil, fmt.Errorf("%w: /Domain declares more than %d inputs", ErrMalformed, maxInputs)
	}
	// /Range is required for types 0 and 4 and optional for type 2, so an
	// absent one stays nil and the type's own initialiser decides. A present
	// one must be an array of numbers (ISO 32000-1, 7.10.1, Table 38): a
	// malformed /Range is reported rather than read as absent, which would
	// let a type 2 function guess its output count from /C0.
	if rangeObj, present := dict["Range"]; present {
		if f.rng, err = floats(ctx, doc, rangeObj); err != nil {
			return nil, fmt.Errorf("%w: /Range: %w", ErrMalformed, err)
		}
	}
	if len(f.rng)%2 != 0 {
		return nil, fmt.Errorf("%w: /Range does not hold pairs", ErrMalformed)
	}
	if len(f.rng)/2 > maxOutputs {
		return nil, fmt.Errorf("%w: /Range declares more than %d outputs", ErrMalformed, maxOutputs)
	}
	f.outputs = len(f.rng) / 2

	switch f.kind {
	case 0:
		return f, f.initSampled(ctx, doc, dict, stream, isStream)
	case 2:
		return f, f.initExponential(ctx, doc, dict)
	case 3:
		return f, f.initStitching(ctx, doc, dict, st, depth)
	case 4:
		return f, f.initPostScript(ctx, doc, stream, isStream)
	}
	return nil, fmt.Errorf("%w: %d", ErrUnsupportedType, f.kind)
}

// Outputs reports how many values [Function.Eval] returns.
func (f *Function) Outputs() int { return f.outputs }

// Inputs reports how many values [Function.Eval] requires, which /Domain
// declares as one pair per input.
//
// A caller feeding a colour space checks this rather than discovering the
// mismatch inside Eval: ISO 32000-1, 8.6.6.5 gives a DeviceN tint transform one
// input per colorant, and a file that breaks that should be refused by name
// rather than by a generic arity error from two layers down.
func (f *Function) Inputs() int { return len(f.domain) / 2 }

// initSampled reads the sample table of a type 0 function.
//
// Per ISO 32000-1, 7.10.2 the samples are packed most significant bit first
// with no padding between them, /Encode defaults to [0 Size-1] per input and
// /Decode defaults to /Range.
//
// The FIRST input varies fastest in the table: the sample for indices
// (i0, i1, ... ) sits at i0 + i1*Size[0] + i2*Size[0]*Size[1] and so on, which
// is what [Function.evalSampled] compounds its stride to match. One input makes
// the two possible orderings identical, so nothing below a two-input function
// can tell a correct index from a transposed one.
//
// # Corpus evidence
//
//   - All corpora: on a real 7-colorant tint table, reading the first input
//     fastest makes each single-colorant corner return its own ink (/Cyan
//     gives 0,173,239 and /Magenta 236,0,140) while the transpose returns
//     colours no colorant explains.
func (f *Function) initSampled(ctx context.Context, doc *document.Document, dict ast.PdfDict, stream ast.PdfStream, isStream bool) error {
	if !isStream {
		return fmt.Errorf("%w: a type 0 function shall be a stream", ErrMalformed)
	}
	sizes, err := floats(ctx, doc, dict["Size"])
	if err != nil || len(sizes) != len(f.domain)/2 {
		return fmt.Errorf("%w: /Size holds one entry per input", ErrMalformed)
	}
	total := 1
	for _, s := range sizes {
		n := int(s)
		if n < 1 {
			return fmt.Errorf("%w: /Size entry %v is not positive", ErrMalformed, s)
		}
		f.size = append(f.size, n)
		if total > maxSampleCount/n {
			return fmt.Errorf("%w: /Size describes more than %d samples", ErrMalformed, maxSampleCount)
		}
		total *= n
	}
	if f.outputs == 0 {
		return fmt.Errorf("%w: a type 0 function requires /Range", ErrMalformed)
	}

	bpsInt, err := document.ResolveInt(ctx, doc, dict["BitsPerSample"])
	if err != nil {
		return fmt.Errorf("%w: no /BitsPerSample: %w", ErrMalformed, err)
	}
	bps := intconv.Clamp(bpsInt)
	switch bps {
	case 1, 2, 4, 8, 12, 16, 24, 32:
	default:
		return fmt.Errorf("%w: /BitsPerSample %d is not one of 1,2,4,8,12,16,24,32", ErrMalformed, bps)
	}

	if f.encode, err = floats(ctx, doc, dict["Encode"]); err != nil || len(f.encode) != 2*len(f.size) {
		f.encode = nil
		for _, n := range f.size {
			f.encode = append(f.encode, 0, float64(n-1))
		}
	}
	if f.decode, err = floats(ctx, doc, dict["Decode"]); err != nil || len(f.decode) != 2*f.outputs {
		f.decode = append([]float64(nil), f.rng...)
	}

	data, err := doc.DecodeStream(ctx, stream)
	if err != nil {
		return fmt.Errorf("decoding function samples: %w", err)
	}
	want := total * f.outputs
	if need := (want*bps + 7) / 8; len(data) < need {
		return fmt.Errorf("%w: sample stream holds %d bytes, want %d", ErrMalformed, len(data), need)
	}

	// 1<<bps-1 is exact for every permitted depth: 32 is the widest and fits a
	// float64 mantissa without loss.
	maxVal := float64(uint64(1)<<uint(bps) - 1)
	f.samples = make([]float64, want)
	for i := range want {
		f.samples[i] = float64(bitsAt(data, i, bps)) / maxVal
	}
	return nil
}

// initExponential reads a type 2 function. Per ISO 32000-1, 7.10.3 /C0 and /C1
// default to [0] and [1], and /N is required.
func (f *Function) initExponential(ctx context.Context, doc *document.Document, dict ast.PdfDict) error {
	var err error
	if f.c0, err = floats(ctx, doc, dict["C0"]); err != nil || len(f.c0) == 0 {
		f.c0 = []float64{0}
	}
	if f.c1, err = floats(ctx, doc, dict["C1"]); err != nil || len(f.c1) == 0 {
		f.c1 = []float64{1}
	}
	if len(f.c0) != len(f.c1) {
		return fmt.Errorf("%w: /C0 has %d values and /C1 has %d", ErrMalformed, len(f.c0), len(f.c1))
	}
	if len(f.c0) > maxOutputs {
		return fmt.Errorf("%w: /C0 declares more than %d outputs", ErrMalformed, maxOutputs)
	}
	nObj, err := document.ResolveObject(ctx, doc, dict["N"])
	if err != nil {
		return fmt.Errorf("%w: no /N: %w", ErrMalformed, err)
	}
	n, isNum := document.Number(nObj)
	if !isNum {
		return fmt.Errorf("%w: /N is not a number", ErrMalformed)
	}
	f.expN = n
	// /Range is optional here, so the output count comes from /C0 when absent.
	if f.outputs == 0 {
		f.outputs = len(f.c0)
	}
	if f.outputs != len(f.c0) {
		return fmt.Errorf("%w: /Range declares %d outputs and /C0 holds %d", ErrMalformed, f.outputs, len(f.c0))
	}
	return nil
}

// initStitching reads a type 3 function and compiles its subfunctions.
//
// Per ISO 32000-1, 7.10.4, Table 39 a stitching function takes one input,
// /Functions holds its k subfunctions, each of one input and all yielding the
// same number of values, /Bounds holds the k-1 values that split /Domain into
// k subdomains, in increasing order and within /Domain, and /Encode holds one
// pair per subfunction mapping its subdomain onto that function's input.
// /Range is optional, so an absent one leaves the output count to the
// subfunctions.
//
// Equal adjacent bounds are accepted, relaxing 7.10.4's strict Domain0 <
// Bounds0 < ... < Domain1: they describe an empty subdomain that
// [Function.evalStitching] never selects, so the function stays well defined,
// and pdf.js evaluates them the same way. A decreasing bound, or one outside
// /Domain, describes no partition and is refused.
func (f *Function) initStitching(ctx context.Context, doc *document.Document, dict ast.PdfDict, st *compileState, depth int) error {
	if len(f.domain) != 2 {
		return fmt.Errorf("%w: a type 3 function takes one input, /Domain declares %d", ErrMalformed, len(f.domain)/2)
	}
	if depth >= maxStitchDepth {
		return fmt.Errorf("%w: nested deeper than %d", ErrStitchTooLarge, maxStitchDepth)
	}
	parts, err := document.ResolveArray(ctx, doc, dict["Functions"])
	if err != nil {
		return fmt.Errorf("%w: /Functions: %w", ErrMalformed, err)
	}
	k := len(parts)
	if k == 0 {
		return fmt.Errorf("%w: /Functions is empty", ErrMalformed)
	}
	if k > maxStitchFunctions {
		return fmt.Errorf("%w: /Functions holds %d entries, more than %d", ErrStitchTooLarge, k, maxStitchFunctions)
	}

	// /Bounds is required even for k = 1, where it is the empty array.
	if f.bounds, err = floats(ctx, doc, dict["Bounds"]); err != nil || len(f.bounds) != k-1 {
		return fmt.Errorf("%w: /Bounds holds %d values for %d functions", ErrMalformed, len(f.bounds), k)
	}
	prev := f.domain[0]
	for _, b := range f.bounds {
		if b < prev || b > f.domain[1] {
			return fmt.Errorf("%w: /Bounds %v is not increasing within /Domain %v", ErrMalformed, f.bounds, f.domain)
		}
		prev = b
	}
	if f.encode, err = floats(ctx, doc, dict["Encode"]); err != nil || len(f.encode) != 2*k {
		return fmt.Errorf("%w: /Encode holds one pair per function", ErrMalformed)
	}

	outputs := 0
	for i, part := range parts {
		sub, err := newAt(ctx, doc, part, st, depth+1)
		if err != nil {
			return fmt.Errorf("stitching subfunction %d: %w", i, err)
		}
		if sub.Inputs() != 1 {
			return fmt.Errorf("%w: subfunction %d takes %d inputs, want 1", ErrMalformed, i, sub.Inputs())
		}
		if i == 0 {
			outputs = sub.Outputs()
		} else if sub.Outputs() != outputs {
			return fmt.Errorf("%w: subfunction %d yields %d values, subfunction 0 yields %d",
				ErrMalformed, i, sub.Outputs(), outputs)
		}
		f.parts = append(f.parts, sub)
	}
	if f.outputs == 0 {
		f.outputs = outputs
	}
	if f.outputs != outputs {
		return fmt.Errorf("%w: /Range declares %d outputs and the subfunctions yield %d", ErrMalformed, f.outputs, outputs)
	}
	return nil
}

// initPostScript reads and compiles a type 4 function, whose program
// [postscript.Program.Execute] runs.
func (f *Function) initPostScript(ctx context.Context, doc *document.Document, stream ast.PdfStream, isStream bool) error {
	if !isStream {
		return fmt.Errorf("%w: a type 4 function shall be a stream", ErrMalformed)
	}
	if f.outputs == 0 {
		return fmt.Errorf("%w: a type 4 function requires /Range", ErrMalformed)
	}
	data, err := doc.DecodeStream(ctx, stream)
	if err != nil {
		return fmt.Errorf("decoding function program: %w", err)
	}
	program, err := postscript.Compile(data)
	if err != nil {
		return fmt.Errorf("compiling type 4 program: %w", err)
	}
	f.program = program
	return nil
}

// Eval evaluates the function, returning one value per output.
func (f *Function) Eval(inputs []float64) ([]float64, error) {
	if len(inputs) != len(f.domain)/2 {
		return nil, fmt.Errorf("%w: got %d, want %d", ErrInputCount, len(inputs), len(f.domain)/2)
	}
	clamped := make([]float64, len(inputs))
	for i, v := range inputs {
		clamped[i] = clamp(v, f.domain[2*i], f.domain[2*i+1])
	}

	switch f.kind {
	case 0:
		return f.evalSampled(clamped), nil
	case 2:
		return f.evalExponential(clamped[0]), nil
	case 3:
		return f.evalStitching(clamped[0])
	case 4:
		out, err := f.program.Execute(clamped)
		if err != nil {
			return nil, fmt.Errorf("evaluating type 4 function: %w", err)
		}
		// The program leaves its outputs on the stack; the LAST n are the
		// result per ISO 32000-1, 7.10.5, and /Range clips them.
		if len(out) < f.outputs {
			return nil, fmt.Errorf("%w: program left %d values, want %d", ErrMalformed, len(out), f.outputs)
		}
		out = out[len(out)-f.outputs:]
		for j := range out {
			out[j] = clamp(out[j], f.rng[2*j], f.rng[2*j+1])
		}
		return out, nil
	}
	return nil, fmt.Errorf("%w: %d", ErrUnsupportedType, f.kind)
}

// evalSampled interpolates the sample table. Multilinear interpolation over m
// inputs visits 2^m corners; a tint transform has one input, so the common case
// is the two-corner line.
func (f *Function) evalSampled(inputs []float64) []float64 {
	m := len(inputs)
	lo := make([]int, m)
	frac := make([]float64, m)
	for i, x := range inputs {
		e := interpolate(x, f.domain[2*i], f.domain[2*i+1], f.encode[2*i], f.encode[2*i+1])
		e = clamp(e, 0, float64(f.size[i]-1))
		lo[i] = int(math.Floor(e))
		if lo[i] > f.size[i]-2 {
			lo[i] = max(f.size[i]-2, 0)
		}
		frac[i] = e - float64(lo[i])
	}

	out := make([]float64, f.outputs)
	for corner := 0; corner < 1<<m; corner++ {
		weight := 1.0
		idx := 0
		stride := 1
		for i := range m {
			bit := (corner >> uint(i)) & 1
			pos := min(lo[i]+bit, f.size[i]-1)
			if bit == 1 {
				weight *= frac[i]
			} else {
				weight *= 1 - frac[i]
			}
			idx += pos * stride
			stride *= f.size[i]
		}
		if weight == 0 {
			continue
		}
		for j := range f.outputs {
			out[j] += weight * f.samples[idx*f.outputs+j]
		}
	}

	for j := range out {
		out[j] = clamp(
			interpolate(out[j], 0, 1, f.decode[2*j], f.decode[2*j+1]),
			f.rng[2*j], f.rng[2*j+1])
	}
	return out
}

// evalStitching picks the subfunction whose subdomain holds x, maps x through
// that subfunction's /Encode pair and evaluates it.
//
// Per ISO 32000-1, 7.10.4 the subdomains are half-open, Bounds(i-1) <= x <
// Bounds(i), except the last, which is closed at Domain1: a value equal to a
// bound belongs to the subdomain it opens, and x = Domain1 to the last one. An
// empty subdomain left by equal bounds is never selected, as in pdf.js.
func (f *Function) evalStitching(x float64) ([]float64, error) {
	i := 0
	for i < len(f.bounds) && x >= f.bounds[i] {
		i++
	}
	lo, hi := f.domain[0], f.domain[1]
	if i > 0 {
		lo = f.bounds[i-1]
	}
	if i < len(f.bounds) {
		hi = f.bounds[i]
	}
	out, err := f.parts[i].Eval([]float64{interpolate(x, lo, hi, f.encode[2*i], f.encode[2*i+1])})
	if err != nil {
		return nil, fmt.Errorf("evaluating stitching subfunction %d: %w", i, err)
	}
	if len(f.rng) == 2*len(out) {
		for j := range out {
			out[j] = clamp(out[j], f.rng[2*j], f.rng[2*j+1])
		}
	}
	return out, nil
}

// evalExponential computes C0 + x^N * (C1 - C0) per ISO 32000-1, 7.10.3.
func (f *Function) evalExponential(x float64) []float64 {
	xn := x
	if f.expN != 1 {
		xn = math.Pow(x, f.expN)
	}
	out := make([]float64, len(f.c0))
	for j := range f.c0 {
		out[j] = f.c0[j] + xn*(f.c1[j]-f.c0[j])
		if len(f.rng) == 2*len(f.c0) {
			out[j] = clamp(out[j], f.rng[2*j], f.rng[2*j+1])
		}
	}
	return out
}

// bitsAt reads the i-th sample of width bps, packed most significant bit first
// with no padding, per ISO 32000-1, 7.10.2.
func bitsAt(data []byte, i, bps int) uint64 {
	start := i * bps
	var v uint64
	for k := range bps {
		bit := start + k
		byteIdx := bit / 8
		if byteIdx >= len(data) {
			return v << uint(bps-k)
		}
		v = v<<1 | uint64((data[byteIdx]>>(7-uint(bit%8)))&1)
	}
	return v
}

// interpolate maps x from [xmin, xmax] onto [ymin, ymax]. A degenerate input
// interval yields ymin rather than a division by zero.
func interpolate(x, xmin, xmax, ymin, ymax float64) float64 {
	if xmin == xmax {
		return ymin
	}
	return ymin + (x-xmin)*((ymax-ymin)/(xmax-xmin))
}

func clamp(v, lo, hi float64) float64 {
	if lo > hi {
		lo, hi = hi, lo
	}
	return min(max(v, lo), hi)
}

// floats resolves obj as an array of numbers.
func floats(ctx context.Context, doc *document.Document, obj ast.PdfObject) ([]float64, error) {
	if obj == nil {
		return nil, fmt.Errorf("%w: absent", ErrMalformed)
	}
	arr, err := document.ResolveArray(ctx, doc, obj)
	if err != nil {
		return nil, fmt.Errorf("resolving number array: %w", err)
	}
	out := make([]float64, 0, len(arr))
	for _, v := range arr {
		resolved, err := document.ResolveObject(ctx, doc, v)
		if err != nil {
			return nil, fmt.Errorf("resolving array element: %w", err)
		}
		n, isNum := document.Number(resolved)
		if !isNum {
			return nil, fmt.Errorf("%w: array holds a non-number %T", ErrMalformed, resolved)
		}
		out = append(out, n)
	}
	return out, nil
}
