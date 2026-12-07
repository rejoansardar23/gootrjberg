// Package function evaluates the PDF functions of ISO 32000-1, 7.10: sampled
// (type 0), exponential (type 2), stitching (type 3) and PostScript calculator
// (type 4). Type 4 programs are executed by
// [github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/graphics/postscript].
//
// A function is compiled once with [New] and evaluated many times, so a caller
// building a lookup table pays the parse and the stream decode once.
package function
