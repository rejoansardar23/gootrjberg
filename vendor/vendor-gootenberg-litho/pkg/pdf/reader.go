package pdf

import (
	"bytes"
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"image"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/annotation"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/bookmarks"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/compliance"
	cii_schemas "github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/compliance/cii_schemas"
	cii_schematron "github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/compliance/cii_schematron"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/core/ast"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/core/document"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/crypto"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/filter"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/geospatial"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/graphics"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/graphics/content"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/graphics/icc"
	pdfimage "github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/graphics/image"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/heuristics"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/schematron"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/semantics"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/semantics/structure"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/signature"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/typography"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/xsd"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/models"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/plugins"
)

// OpenOption configures optional behavior when opening a PDF document via [Open] or [OpenFile].
// OpenOption closures must be safe to call from any goroutine.
type OpenOption func(*openOpts)

type openOpts struct {
	logger    *slog.Logger
	password  string
	ocr       models.OCREngine
	filters   []plugins.FilterDecoder
	ciiFS     fs.FS  // nil unless WithCIISchemas was supplied
	ciiRoot   string // schema root path within ciiFS
	ciiSchema *xsd.Schema
	schFS     fs.FS // nil unless WithSchematron was supplied
	schRoot   string
	schPhase  string
	schSchema *schematron.Schema
	lenient   bool   // relax Factur-X/ZUGFeRD consumer-path tolerances
	cmyk      []byte // nil unless WithDefaultCMYKProfile was supplied
	limits    Limits // zero fields keep their defaults (WithLimits)
	strict    bool   // refuse salvaged stream data (WithStrictStreams)
}

// WithLogger injects a structured logger for debug-level diagnostic output.
// When set, the parsing engine emits detailed debug logs (font resolution,
// object resolution, text extraction, etc.) using structured fields.
// If not set, all debug output is silently discarded.
func WithLogger(logger *slog.Logger) OpenOption {
	return func(o *openOpts) {
		o.logger = logger
	}
}

// WithPassword supplies the password for an encrypted PDF document.
// If the document is not encrypted, the password is ignored.
//
// An AES-256 document is tried with the password prepared by SASLprep (RFC
// 4013), as ISO 32000-2, 7.6.4.3.3 requires, then with its UTF-8 bytes as
// given, which is what producers that skip SASLprep hashed.
func WithPassword(password string) OpenOption {
	return func(o *openOpts) {
		o.password = password
	}
}

// WithOCREngine injects an OCR backend (e.g., Tesseract, Google Cloud Vision).
// When set, [Reader.ExtractText] automatically hands off scanned image pages to the
// OCR engine instead of returning [ErrRequiresOCR].
func WithOCREngine(engine models.OCREngine) OpenOption {
	return func(o *openOpts) {
		o.ocr = engine
	}
}

// WithFilterPlugin registers a [plugins.FilterDecoder] plugin for stream
// decompression. Multiple plugins can be registered; each handles the
// filter name returned by its FilterName method, and takes precedence over
// the built-in decoder for that name. A plugin whose Decode returns
// [plugins.ErrUnsupportedFilter] declines that stream, and the built-in
// decoder for the filter decodes it instead. When litho has no built-in
// decoder for the filter, decoding that stream fails. A plugin changes
// nothing for the filters it does not claim: one litho cannot decode is
// reported by [Reader.UndecodableStreams] and left encoded, as it is when no
// plugin is registered.
//
// Example:
//
//	reader, err := pdf.OpenFile(ctx, "doc.pdf", pdf.WithFilterPlugin(myDecoder))
func WithFilterPlugin(p plugins.FilterDecoder) OpenOption {
	return func(o *openOpts) {
		o.filters = append(o.filters, p)
	}
}

// WithCIISchemas loads the supplied Cross-Industry Invoice XSD set
// once at open time and threads it into every subsequent
// [Reader.ValidateFacturX] / [Reader.ValidateZUGFeRD] call. When set,
// the validator runs a full pure-Go XSD pass over the embedded CII
// XML and surfaces violations under the CII_XSD clause alongside the
// existing INVOICE and CII spine rules.
//
// fsys is any [io/fs.FS]: an embed.FS works for bundled schemas, an
// os.DirFS for a path on disk. rootPath is the schema root file
// (typically CrossIndustryInvoice_100pD16B.xsd or similar). Schema
// load errors abort the [pdf.Open] call so misconfiguration surfaces
// at startup rather than at validation time. The actual load runs
// inside [Open] with the caller's context, so a slow filesystem can
// be canceled.
func WithCIISchemas(fsys fs.FS, rootPath string) OpenOption {
	return func(o *openOpts) {
		o.ciiFS = fsys
		o.ciiRoot = rootPath
	}
}

// WithSchematron registers a Schematron schema set against which
// [Reader.ValidateFacturX] and [Reader.ValidateZUGFeRD] run a
// business-rule pass over the embedded CII XML. When phase is
// non-empty, only that phase's active patterns evaluate; pass "" to
// run every pattern. A fired assertion appears in the result under
// the CII_SCH clause; [FacturXReport.Structured], from
// [Reader.ValidateFacturXReport] or [Reader.ValidateZUGFeRDReport],
// returns it as a [Violation] value.
//
// fsys is any [io/fs.FS]: an embed.FS for bundled rule sets, an
// os.DirFS for a path on disk. rootPath is the Schematron root file
// (typically an EN16931-CII-validation.sch or XRechnung equivalent).
// Schema load errors abort the [pdf.Open] call so misconfiguration
// surfaces at startup rather than at validation time.
func WithSchematron(fsys fs.FS, rootPath string, phase string) OpenOption {
	return func(o *openOpts) {
		o.schFS = fsys
		o.schRoot = rootPath
		o.schPhase = phase
	}
}

// WithLenient relaxes the Factur-X / ZUGFeRD consumer-path tolerances
// that the specification does not sanction. By default litho validates
// strictly: a tolerated but non-spec /AFRelationship (e.g. Alternative
// carried over from ZUGFeRD 2.0), an application/xml embedded-stream
// subtype, or a non-spec XMP Version surfaces as a [SeverityWarning]
// [Violation] from [Reader.ValidateFacturX] / [Reader.ValidateZUGFeRD]
// (see [FacturXReport.Warnings]). WithLenient accepts those values
// silently, matching the behaviour of producers that carry them over
// from earlier ZUGFeRD generations. It does not relax fatal structural
// rules.
func WithLenient() OpenOption {
	return func(o *openOpts) {
		o.lenient = true
	}
}

// WithStrictStreams refuses stream data litho would otherwise salvage. By
// default litho reads a damaged stream as a viewer renders it: the bytes a
// filter decoded before damaged data stand for the stream, and data that
// breaks a rule of its format that does not delimit it, a zlib checksum
// missing or wrong, a damaged zlib header, deflate data stopped at a sync
// flush, LZWDecode data without its EOD code, decodes whole.
// [Reader.SalvagedStreams] lists those streams. With WithStrictStreams, every
// method that decodes such a stream for the caller fails, or leaves it out
// where it already leaves out a stream it cannot decode, with an error
// wrapping [ErrDamagedStream], so a damaged stream cannot pass for a whole
// one.
//
// It governs the streams of the document's content: pages, fonts, images,
// embedded files and the like. The cross-reference and object streams that
// make up the file's structure are read as by default: they decode through
// the built-in decoders alone, as [WithFilterPlugin] leaves them, and a
// damaged one is repaired as the file's structure is.
func WithStrictStreams() OpenOption {
	return func(o *openOpts) {
		o.strict = true
	}
}

// WithDefaultCMYKProfile sets the ICC profile DeviceCMYK colours are read in
// when the document states no output intent for them, such as the profile of
// the press a document was prepared for. It governs how [Reader.DecodeImage]
// and the Decode function of each [Reader.ExtractImages] entry turn CMYK
// samples into RGB. Without it, litho reads DeviceCMYK through its built-in
// profile of the CGATS TR 001 (SWOP) printing condition.
//
// profile holds the bytes of a CMYK ICC profile, and is copied. [Open] fails
// with [ErrInvalidCMYKProfile] when litho cannot convert colours through it.
func WithDefaultCMYKProfile(profile []byte) OpenOption {
	return func(o *openOpts) {
		o.cmyk = bytes.Clone(profile)
	}
}

// checkCMYKProfile reports why litho cannot read CMYK colours through
// profile, or nil when it can.
func checkCMYKProfile(profile []byte) error {
	p, err := icc.Parse(profile)
	if err != nil {
		return err
	}
	if p.Components() != 4 {
		return fmt.Errorf("profile of the %q colour space", p.Space)
	}
	_, err = p.NewTransform(icc.RelativeColorimetric)
	return err
}

// Reader is the high-level API facade for the PDF parsing engine.
// When opened via [OpenFile], the Reader holds a reference to the underlying
// file; call [Reader.Close] to release it.
//
// Reader is safe for concurrent use by multiple goroutines. All extraction
// methods ([Reader.ExtractText], [Reader.Metadata], etc.) may be called
// concurrently on the same Reader. [Reader.Close] and [Reader.ClearCache]
// must not be called concurrently with other Reader methods.
type Reader struct {
	doc         *document.Document
	ocr         models.OCREngine
	closer      io.Closer // non-nil when opened via OpenFile
	pagesOnce   sync.Once
	cachedPages []*document.Page
	pagesErr    error
	ciiSchema   *xsd.Schema        // non-nil when WithCIISchemas was set
	schSchema   *schematron.Schema // non-nil when WithSchematron was set
	schPhase    string             // phase argument to WithSchematron
	lenient     bool               // relax Factur-X consumer-path tolerances (WithLenient)
	// encryptedOrigin is set on a Reader a [Pipeline] opened over an
	// intermediate file it wrote from an encrypted document, directly or
	// through earlier intermediate files (see [Reader.derivesFromEncrypted]).
	// It is set once, before concurrent use begins.
	encryptedOrigin bool
}

// Close releases any resources held by the [Reader]. When the Reader
// was created via [OpenFile], Close closes the underlying file. For
// Readers created via [Open], Close is a no-op.
func (r *Reader) Close() error {
	if r.closer != nil {
		return r.closer.Close()
	}
	return nil
}

// ClearCache releases the in-memory object cache, font cache, and memoized
// page tree. This is useful in batch-processing scenarios where a single
// Reader is used to extract data from many pages sequentially and the caller
// wants to bound memory usage between pages. The caches are transparently
// rebuilt on the next access.
//
// ClearCache must not be called concurrently with other Reader methods.
func (r *Reader) ClearCache() {
	r.pagesOnce = sync.Once{} // zero value is a valid, unlocked Once
	r.cachedPages = nil
	r.pagesErr = nil
	r.doc.ClearCaches()
}

// ValidatePDFA audits the document against a specific PDF/A profile,
// returning all compliance violations found. An empty slice means the
// document passes.
func (r *Reader) ValidatePDFA(ctx context.Context, profile models.PDFAProfile) (_ []error, err error) {
	defer recoverToError(r.logger(), "Reader.ValidatePDFA", &err)
	return compliance.ValidatePDFA(ctx, r.doc, profile)
}

// ValidatePDFUA audits the document against a specific PDF/UA profile,
// returning all compliance violations found. An empty slice means the
// document passes.
func (r *Reader) ValidatePDFUA(ctx context.Context, profile models.PDFUAProfile) (_ []error, err error) {
	defer recoverToError(r.logger(), "Reader.ValidatePDFUA", &err)
	return compliance.ValidatePDFUA(ctx, r.doc, profile)
}

// ValidateWTPDF audits the document against a Well-Tagged PDF 1.0 conformance
// level and returns all compliance violations found. An empty slice means the
// document passes.
//
// WTPDF adopts the ISO 14289-2 (PDF/UA-2) requirements, so the violations
// report those clauses. They leave out the rules the level does not state. They
// add the PDF Declaration WTPDF requires of its own.
func (r *Reader) ValidateWTPDF(ctx context.Context, profile models.WTPDFProfile) (_ []error, err error) {
	defer recoverToError(r.logger(), "Reader.ValidateWTPDF", &err)
	return compliance.ValidateWTPDF(ctx, r.doc, profile)
}

// ValidatePDFAReport audits the document against a PDF/A profile and
// returns structured [Violation] values carrying the clause, test
// number, and severity that [Reader.ValidatePDFA] stringifies away.
// Every PDF/A violation is [SeverityFatal]: ISO 19005 conformance is
// binary. Use [Reader.ValidatePDFA] for the flat error form.
func (r *Reader) ValidatePDFAReport(ctx context.Context, profile models.PDFAProfile) (_ []Violation, err error) {
	defer recoverToError(r.logger(), "Reader.ValidatePDFAReport", &err)
	errs, err := compliance.ValidatePDFA(ctx, r.doc, profile)
	if err != nil {
		return nil, err
	}
	return toViolations(errs), nil
}

// ValidatePDFUAReport mirrors [Reader.ValidatePDFAReport] for PDF/UA.
// Every PDF/UA violation is [SeverityFatal]: ISO 14289 conformance is
// binary.
func (r *Reader) ValidatePDFUAReport(ctx context.Context, profile models.PDFUAProfile) (_ []Violation, err error) {
	defer recoverToError(r.logger(), "Reader.ValidatePDFUAReport", &err)
	errs, err := compliance.ValidatePDFUA(ctx, r.doc, profile)
	if err != nil {
		return nil, err
	}
	return toViolations(errs), nil
}

// ValidateWTPDFReport mirrors [Reader.ValidatePDFAReport] for WTPDF.
// Every WTPDF violation is [SeverityFatal]: conformance is binary.
func (r *Reader) ValidateWTPDFReport(ctx context.Context, profile models.WTPDFProfile) (_ []Violation, err error) {
	defer recoverToError(r.logger(), "Reader.ValidateWTPDFReport", &err)
	errs, err := compliance.ValidateWTPDF(ctx, r.doc, profile)
	if err != nil {
		return nil, err
	}
	return toViolations(errs), nil
}

// ValidateFacturX audits the document against the joint
// Factur-X 1.0+ / ZUGFeRD 2.1+ specification. The returned slice
// contains the PDF/A-3 violations of the archival base plus any
// hybrid-invoice rule violations.
//
// Schematron rules whose XPath the bundled engine could not compile
// or evaluate appear in the slice as advisories wrapping
// [ErrSchematronRuleSkipped]; use [errors.Is] to filter them out or
// [Reader.ValidateFacturXReport] for a pre-partitioned view.
//
// Use [Reader.ValidateZUGFeRD] when the producer claims an earlier
// ZUGFeRD generation (1.0 or 2.0) since those use different filenames
// and XMP namespaces.
func (r *Reader) ValidateFacturX(ctx context.Context) (_ []error, err error) {
	defer recoverToError(r.logger(), "Reader.ValidateFacturX", &err)
	return compliance.ValidateFacturX(ctx, r.doc, r.facturXValidateOpts(ctx)...)
}

// FacturXReport partitions the output of a [Reader.ValidateFacturXReport]
// call into hard violations and Schematron advisories. Violations are
// the PDF/A-3 plus hybrid-invoice rule failures that callers must act
// on; Advisories list Schematron rules whose XPath the bundled engine
// could not evaluate and whose verdict is therefore unknown.
//
// Values are immutable once returned; callers may share a FacturXReport
// across goroutines without synchronisation.
type FacturXReport struct {
	// Violations are hard rule failures: PDF/A-3 base, hybrid-invoice
	// AF/XMP/CII checks, and Schematron assertions that fired.
	Violations []error
	// Advisories list Schematron rules skipped because the bundled
	// XPath engine does not support the construct the rule uses.
	// Each entry wraps [ErrSchematronRuleSkipped] and names the rule
	// id plus the unsupported construct in its error message.
	Advisories []error
}

// ValidateFacturXReport runs the same checks as [Reader.ValidateFacturX]
// and returns a [FacturXReport] that pre-partitions the result into
// hard violations and Schematron advisories. Callers that only want
// the hard violations can use [Reader.ValidateFacturX] directly.
func (r *Reader) ValidateFacturXReport(ctx context.Context) (FacturXReport, error) {
	errs, err := r.ValidateFacturX(ctx)
	if err != nil {
		return FacturXReport{}, err
	}
	return partitionFacturXErrors(errs), nil
}

// ValidateZUGFeRDReport mirrors [Reader.ValidateFacturXReport] for the
// ZUGFeRD entry point. See that function's docs for how the report
// partitions errors.
func (r *Reader) ValidateZUGFeRDReport(ctx context.Context, version models.ZUGFeRDVersion) (FacturXReport, error) {
	errs, err := r.ValidateZUGFeRD(ctx, version)
	if err != nil {
		return FacturXReport{}, err
	}
	return partitionFacturXErrors(errs), nil
}

func partitionFacturXErrors(errs []error) FacturXReport {
	var rep FacturXReport
	for _, e := range errs {
		if errors.Is(e, ErrSchematronRuleSkipped) {
			rep.Advisories = append(rep.Advisories, e)
			continue
		}
		rep.Violations = append(rep.Violations, e)
	}
	return rep
}

// Structured returns the hard violations as structured [Violation]
// values carrying clause, test number, and severity. Unlike PDF/A and
// PDF/UA, a Factur-X result mixes [SeverityFatal] (PDF/A-3 base and
// fired Schematron asserts) with [SeverityWarning] (soft Schematron
// rules and report notices).
func (rep FacturXReport) Structured() []Violation {
	return toViolations(rep.Violations)
}

// Fatals returns the structured violations whose severity is
// [SeverityFatal]: the failures that make the document non-conformant.
func (rep FacturXReport) Fatals() []Violation {
	return filterBySeverity(rep.Violations, SeverityFatal)
}

// Warnings returns the structured violations whose severity is
// [SeverityWarning]: soft Schematron findings that do not by themselves
// fail conformance.
func (rep FacturXReport) Warnings() []Violation {
	return filterBySeverity(rep.Violations, SeverityWarning)
}

// facturXValidateOpts assembles the compliance options threaded into
// the validator entry points. The XSD pass uses, in order:
//
//  1. The schema set passed via [WithCIISchemas] when the caller
//     overrode the default.
//  2. The bundled D16B set from [cii_schemas] otherwise.
//
// A bundle load error is logged at debug and the XSD pass is skipped
// rather than failing the validation call, so a botched bump in the
// schemas directory does not break callers that rely on the spine
// rules alone.
func (r *Reader) facturXValidateOpts(ctx context.Context) []compliance.FacturXValidateOption {
	var opts []compliance.FacturXValidateOption

	// Strict by default: relax the consumer-path tolerances only when the
	// caller opted in via WithLenient.
	opts = append(opts, compliance.WithFacturXLenient(r.lenient))

	// XSD layer: caller-supplied override first, bundled default
	// otherwise. A bundle load error degrades gracefully to spine
	// rules without aborting the validation call.
	if r.ciiSchema != nil {
		opts = append(opts, compliance.WithFacturXXSD(r.ciiSchema))
	} else if schema, err := cii_schemas.LoadDefault(ctx); err == nil {
		opts = append(opts, compliance.WithFacturXXSD(schema))
	} else {
		r.doc.Logger.Debug("xsd: bundled CII schemas unavailable, falling back to spine rules", "err", err)
	}
	// Per-Factur-X-profile XSDs (MINIMUM / BASIC WL / BASIC / EN 16931
	// / EXTENDED) tighten the cross-profile D16B schema with profile-
	// specific cardinalities. Bundle load failures degrade silently
	// to the D16B fallback configured above.
	if r.ciiSchema == nil {
		profileXSDs := map[string]*xsd.Schema{}
		for _, level := range []string{"MINIMUM", "BASIC WL", "BASIC", "EN 16931", "EXTENDED"} {
			s, err := cii_schemas.LoadFacturXProfile(ctx, level)
			if err != nil {
				r.doc.Logger.Debug("xsd: bundled Factur-X profile XSD unavailable", "level", level, "err", err)
				continue
			}
			if s != nil {
				profileXSDs[level] = s
			}
		}
		if len(profileXSDs) > 0 {
			opts = append(opts, compliance.WithFacturXProfileXSDBundle(profileXSDs))
		}
		// Legacy ZUGFeRD 1.0 XSD set lives outside the v100 family.
		if s, err := cii_schemas.LoadZUGFeRD1p0(ctx); err == nil && s != nil {
			opts = append(opts, compliance.WithZUGFeRD1XSD(s))
		} else if err != nil {
			r.doc.Logger.Debug("xsd: bundled ZUGFeRD 1.0 XSD unavailable", "err", err)
		}
	}

	// Schematron layer: caller-supplied override first, bundled
	// EN 16931 + XRechnung otherwise. The bundle route lets the
	// validator pick between the two rule sets based on the XMP
	// fx:ConformanceLevel of the document. Bundle load failures
	// log at debug and skip; the validation call does not abort.
	if r.schSchema != nil {
		opts = append(opts, compliance.WithFacturXSchematron(r.schSchema, r.schPhase))
	} else {
		var en16931Sch, xrechnungSch *schematron.Schema
		if s, err := cii_schematron.LoadDefault(ctx); err == nil {
			en16931Sch = s
		} else {
			r.doc.Logger.Debug("schematron: bundled EN 16931 rules unavailable", "err", err)
		}
		if s, err := cii_schematron.LoadXRechnung(ctx); err == nil {
			xrechnungSch = s
		} else {
			r.doc.Logger.Debug("schematron: bundled XRechnung rules unavailable", "err", err)
		}
		if en16931Sch != nil || xrechnungSch != nil {
			opts = append(opts, compliance.WithFacturXSchematronBundle(en16931Sch, xrechnungSch))
		}
		// Factur-X profile schematrons roll the CEN baseline,
		// PEPPOL-EN16931, and BR-FX-EN-* rules into one per-profile
		// rule set. The upstream sources reference a code database
		// through XPath document(); the generator at
		// cmd/gen-facturx-schematron pre-substitutes those lookups
		// with inline contains() membership tests so the bundle
		// runs cleanly under antchfx/xpath.
		profileSchematrons := map[string]*schematron.Schema{}
		for _, level := range []string{"MINIMUM", "BASIC WL", "BASIC", "EN 16931", "EXTENDED"} {
			s, err := cii_schematron.LoadFacturXProfile(ctx, level)
			if err != nil {
				r.doc.Logger.Debug("schematron: bundled Factur-X profile unavailable", "level", level, "err", err)
				continue
			}
			if s != nil {
				profileSchematrons[level] = s
			}
		}
		if len(profileSchematrons) > 0 {
			opts = append(opts, compliance.WithFacturXProfileSchematronBundle(profileSchematrons))
		}
		// Legacy ZUGFeRD 1.0 documents validate against a separate
		// schematron because their CII payload uses the
		// urn:ferd:CrossIndustryDocument:invoice:1p0 namespace the
		// v100-family bundles do not cover.
		if s, err := cii_schematron.LoadZUGFeRD1p0(ctx); err == nil && s != nil {
			opts = append(opts, compliance.WithZUGFeRD1Schematron(s))
		} else if err != nil {
			r.doc.Logger.Debug("schematron: bundled ZUGFeRD 1.0 rules unavailable", "err", err)
		}
		// PEPPOL BIS 3.0 stays opt-in via
		// compliance.WithPeppolSchematron: the rule set is scoped
		// to documents declaring a PEPPOL business process
		// (R001 "Business process MUST be provided", R010/R020
		// electronic address checks), so wiring it as a default
		// overlay would over-fire on the many Factur-X-style
		// invoices that legitimately omit those fields.
	}
	// Always wire the bundled Go rule overrides so rules that the
	// XPath engine cannot handle (BR-DE-19's IBAN checksum is the
	// load-bearing example) evaluate through their Go implementation
	// instead of landing in the advisory slice.
	if overrides := cii_schematron.BuiltinRuleOverrides(); len(overrides) > 0 {
		opts = append(opts, compliance.WithFacturXSchematronOverrides(overrides))
	}
	return opts
}

// ValidateZUGFeRD audits the document against the given ZUGFeRD
// version. For [models.ZUGFeRD21] this is equivalent to
// [Reader.ValidateFacturX] because the joint specification merges
// both names under the same on-disk layout.
//
// Returns [ErrInvalidZUGFeRDVersion] wrapped with the offending value
// when version is not a documented constant.
func (r *Reader) ValidateZUGFeRD(ctx context.Context, version models.ZUGFeRDVersion) (_ []error, err error) {
	defer recoverToError(r.logger(), "Reader.ValidateZUGFeRD", &err)
	if !version.IsValid() {
		return nil, fmt.Errorf("%w: %q", ErrInvalidZUGFeRDVersion, version)
	}
	return compliance.ValidateZUGFeRD(ctx, r.doc, version, r.facturXValidateOpts(ctx)...)
}

// Open initializes a new [Reader] from an [io.ReaderAt] and its total size.
// Pass functional options (e.g., [WithLogger], [WithPassword]) to customize behavior.
func Open(ctx context.Context, r io.ReaderAt, size int64, opts ...OpenOption) (_ *Reader, err error) {
	var o openOpts
	for _, opt := range opts {
		opt(&o)
	}
	defer recoverToError(o.logger, "pdf.Open", &err)
	if err := o.limits.Validate(); err != nil {
		return nil, err
	}
	lim := o.limits.internal()
	if o.ciiFS != nil {
		schema, err := xsd.Load(ctx, o.ciiFS, o.ciiRoot)
		if err != nil {
			return nil, fmt.Errorf("loading CII schemas: %w", err)
		}
		o.ciiSchema = schema
	}
	if o.cmyk != nil {
		if err := checkCMYKProfile(o.cmyk); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrInvalidCMYKProfile, err)
		}
	}
	if o.schFS != nil {
		schSchema, err := schematron.Load(ctx, o.schFS, o.schRoot)
		if err != nil {
			return nil, fmt.Errorf("loading Schematron schema: %w", err)
		}
		o.schSchema = schSchema
	}

	doc, err := document.NewDocument(ctx, r, size, o.logger, document.WithLimits(lim))
	if err != nil {
		switch {
		case errors.Is(err, document.ErrMissingHeader):
			return nil, ErrNotAPDF
		case errors.Is(err, document.ErrDamagedXRef):
			return nil, fmt.Errorf("%w: %v", ErrDamagedXRef, err)
		default:
			return nil, fmt.Errorf("failed to open PDF document: %w", err)
		}
	}

	if doc.IsEncrypted {
		if !doc.Authenticated {
			err = doc.Authenticate(o.password)
			if err != nil {
				if errors.Is(err, crypto.ErrInvalidPassword) {
					return nil, ErrInvalidPassword
				}
				if errors.Is(err, crypto.ErrUnsupportedEncryption) {
					return nil, fmt.Errorf("%w: %v", ErrUnsupportedEncryption, err)
				}
				return nil, fmt.Errorf("authentication failed: %w", err)
			}
			doc.Logger.Debug("password authentication succeeded")
		}
	}

	// Every operation starts from the catalog (ISO 32000-1, 7.7.2), and a
	// document with none reachable is no document: refuse it here rather
	// than let each method fail, or answer empty, its own way. The catalog
	// resolves after authentication, since an encrypted one decrypts.
	if _, err := document.ResolveCatalog(ctx, doc); err != nil {
		return nil, err
	}

	if len(o.filters) > 0 {
		doc.Filters = filter.NewDecoder(o.filters, doc.Limits())
	}
	if o.strict {
		doc.Filters = doc.Filters.RefuseSalvaged()
	}
	doc.CMYKProfile = o.cmyk

	return &Reader{
		doc:       doc,
		ocr:       o.ocr,
		ciiSchema: o.ciiSchema,
		schSchema: o.schSchema,
		schPhase:  o.schPhase,
		lenient:   o.lenient,
	}, nil
}

// adoptConfiguration gives r, a reader just opened on a rewrite of src's
// document, the reading configuration src was opened with: its filter
// plugins and [WithStrictStreams], default CMYK profile, OCR engine, loaded
// schemas and leniency. A
// [Pipeline] reads back every intermediate file it writes, and a stage after
// that must read the document as the caller asked. The password is not
// carried: every file read back this way is written in the clear, the
// remediation's temp files (see [Writer.writeTempFile]) and a Pipeline's
// intermediate files alike, which carry an encryption a stage asks for to the
// pipeline's output instead (see [executor.carryEncryption]). r must not be
// in use yet: these fields are set once, before concurrent use begins.
//
// The resource budgets are not adopted here: they govern the parse itself,
// which is over by now, so r must be opened with [Reader.reopenOptions].
func (r *Reader) adoptConfiguration(src *Reader) {
	r.doc.Filters = src.doc.Filters
	r.doc.CMYKProfile = src.doc.CMYKProfile
	r.ocr = src.ocr
	r.ciiSchema = src.ciiSchema
	r.schSchema = src.schSchema
	r.schPhase = src.schPhase
	r.lenient = src.lenient
}

// fork returns a Reader over r's document whose mutable state is its own (see
// [document.Document.Fork]), read with the configuration r was opened with. A
// [Writer] edits a fork, and [Split] and [Merge] read their sources through
// one, so what they stage in the trailer or in a cached object, and the logger
// [WithWriteLogger] swaps in, never reach r, which other goroutines may be
// reading (see [Reader]). The fork does not own r's file: closing it releases
// nothing, and r must stay open while the fork is in use.
func (r *Reader) fork() *Reader {
	return &Reader{
		doc:       r.doc.Fork(),
		ocr:       r.ocr,
		ciiSchema: r.ciiSchema,
		schSchema: r.schSchema,
		schPhase:  r.schPhase,
		lenient:   r.lenient,
		// The fork is the same document: one opened over a Pipeline's
		// intermediate still derives from an encrypted source, and
		// [Writer.Sign] must refuse it as it refuses the Reader.
		encryptedOrigin: r.encryptedOrigin,
	}
}

// reopenFile opens path, a file litho wrote from r's document, with the
// reading configuration r was opened with (see adoptConfiguration). The
// remediation gates judge their output through it, and a judge that dropped
// the caller's schemas, leniency or filter plugins would report residuals the
// caller's own reader does not see.
func (r *Reader) reopenFile(ctx context.Context, path string) (*Reader, error) {
	next, err := OpenFile(ctx, path, r.reopenOptions()...)
	if err != nil {
		return nil, err
	}
	next.adoptConfiguration(r)
	return next, nil
}

// reopenOptions returns the options a document litho wrote from r's is opened
// with before [Reader.adoptConfiguration] completes it: r's logger, and the
// resource budgets r was opened with. The budgets bound the parse, the object
// cache and the construction-time decodes, so they cannot be adopted after the
// open the way the other settings are, and a re-read that fell back to the
// defaults would ignore a budget the caller lowered.
func (r *Reader) reopenOptions() []OpenOption {
	return []OpenOption{WithLogger(r.doc.Logger), WithLimits(limitsFromInternal(r.doc.Limits()))}
}

// OpenFile opens a PDF directly from the filesystem. The returned [Reader]
// holds a reference to the underlying file; the caller must call
// [Reader.Close] when done.
func OpenFile(ctx context.Context, path string, opts ...OpenOption) (*Reader, error) {
	f, err := os.Open(filepath.Clean(path))
	if err != nil {
		return nil, err
	}

	stat, err := f.Stat()
	if err != nil {
		if closeErr := f.Close(); closeErr != nil {
			return nil, fmt.Errorf("failed to close file: %w", closeErr)
		}
		return nil, err
	}

	r, err := Open(ctx, f, stat.Size(), opts...)
	if err != nil {
		if closeErr := f.Close(); closeErr != nil {
			return nil, fmt.Errorf("failed to close file: %w", closeErr)
		}
		return nil, err
	}
	r.closer = f
	return r, nil
}

// Version returns the PDF version the document declares, e.g. "1.4" or "2.0".
//
// This is the RESOLVED version, not the header. Per ISO 32000-1, 7.5.2 a
// catalog /Version entry is used instead of the version in the header. The
// reader applies that when it opens the file, so a document whose header reads
// %PDF-1.4 and whose catalog says /2.0 reports "2.0" here.
//
// The distinction is not academic. An incremental update cannot rewrite the
// header, since that is byte zero of the bytes it preserves, so the catalog is
// the only place a later version can be declared. Read this rather than the
// leading bytes when you want what the document claims to be.
func (r *Reader) Version() string {
	return r.doc.Version
}

// IsEncrypted reports whether the document uses password-based encryption.
func (r *Reader) IsEncrypted() bool {
	return r.doc.IsEncrypted
}

// derivesFromEncrypted reports whether r's document is encrypted, or is one a
// [Pipeline] wrote in the clear from an encrypted document. A Split or a Merge
// stage writes its output to an intermediate file and reopens it, so the
// Reader over that file reads a decrypted copy of an encrypted source.
func (r *Reader) derivesFromEncrypted() bool {
	return r.doc.IsEncrypted || r.encryptedOrigin
}

// PageCount returns the total number of pages in the document.
func (r *Reader) PageCount(ctx context.Context) (_ int, err error) {
	defer recoverToError(r.logger(), "Reader.PageCount", &err)
	pages, err := r.resolvePages(ctx)
	if err != nil {
		return 0, err
	}
	return len(pages), nil
}

// ExtractTextOption configures the behavior of [Reader.ExtractText].
// ExtractTextOption closures must be safe to call from any goroutine.
type ExtractTextOption func(*extractTextOpts)

type extractTextOpts struct {
	includeHidden    bool
	includeInvisible bool
	includeClipPath  bool
	includeClipped   bool
	includeArtifacts bool
	// includeAnnotations reads annotation appearances ([WithAnnotationText]).
	includeAnnotations bool
	// markUnvalued reads every glyph whose code has no Unicode value as
	// U+FFFD ([withUnvaluedMarked]).
	markUnvalued bool
}

// withUnvaluedMarked reads as U+FFFD every code of a Type 0 font that no
// mapping gives a character, which ISO 32000-1, 9.10.2 gives no Unicode
// value, where the default extraction reads the code's own value while its
// CID is unknown and nothing once the code is known to select .notdef
// (9.7.6.3). Remediation's integrity probe uses it, see [probeIntegrity]. It
// is unexported: what a caller reads for such a code stays the default
// reading.
func withUnvaluedMarked() ExtractTextOption {
	return func(o *extractTextOpts) {
		o.markUnvalued = true
	}
}

// WithHiddenText includes every category of normally-stripped text: invisible
// text, text excluded by the graphics-state clipping path, text outside the
// CropBox, and /Artifact content. It is the shortcut for passing
// [WithInvisibleText], [WithClipPathText], [WithClippedText] and
// [WithArtifacts] together.
func WithHiddenText() ExtractTextOption {
	return func(o *extractTextOpts) {
		o.includeHidden = true
	}
}

// WithInvisibleText includes text that uses rendering mode 3 (invisible) or
// white-on-white colors. Useful for forensic analysis of hidden content, and
// for reading the OCR layer a scanned page carries.
//
// It covers that category alone. Text the graphics-state clipping path
// excludes is [WithClipPathText]; text outside the CropBox is
// [WithClippedText].
func WithInvisibleText() ExtractTextOption {
	return func(o *extractTextOpts) {
		o.includeInvisible = true
	}
}

// WithClipPathText includes text that the graphics-state clipping path (W/W*,
// ISO 32000-1, 8.5.4) excludes from the painted page.
//
// This is a different category from [WithClippedText], which is about the
// CropBox: a producer can clip text away with a path while leaving it well
// inside the page box, so reaching it needs an option of its own.
func WithClipPathText() ExtractTextOption {
	return func(o *extractTextOpts) {
		o.includeClipPath = true
	}
}

// WithClippedText includes text that falls outside the page CropBox.
// Useful for detecting overset content or debugging layout issues.
func WithClippedText() ExtractTextOption {
	return func(o *extractTextOpts) {
		o.includeClipped = true
	}
}

// WithAnnotationText includes the text of annotation appearances: a FreeText
// comment, a stamp, a filled form field. It reads the normal appearance stream
// of every annotation a viewer shows (ISO 32000-1, 12.5.5), after the page's
// own content, and places it on the page as a viewer draws it.
//
// By default annotations are left out: they overlay the page rather than form
// part of its content. [WithHiddenText] does not include them. An annotation
// that is hidden or has no appearance stream contributes nothing; no
// appearance is synthesized from its dictionary.
func WithAnnotationText() ExtractTextOption {
	return func(o *extractTextOpts) {
		o.includeAnnotations = true
	}
}

// WithArtifacts includes text inside /Artifact marked content blocks
// (headers, footers, page numbers, watermarks) that is normally stripped.
func WithArtifacts() ExtractTextOption {
	return func(o *extractTextOpts) {
		o.includeArtifacts = true
	}
}

// ExtractText cleanly extracts text from a given 1-based page number. It
// orchestrates the content lexer, graphics state machine, unicode mapping,
// optional content layer rules, and spatial whitespace inference logic.
//
// By default, invisible text (rendering mode 3, white-on-white colors), text
// outside the clipping path and CropBox, and artifact text (headers, footers,
// page numbers) are silently dropped. Pass [WithHiddenText] to include all text
// regardless of visibility.
//
// Text whose every paint is device white is invisible only where it lies on
// white. The paints are the fill, the stroke or both, as the rendering mode
// applies them (ISO 32000-1, 9.3.6, Table 106). A white glyph outlined in black
// is not white.
//
// A page holding such text is drawn, the part of it the text lies in, with and
// without its text. The white text that changes what the page shows is kept, a
// white heading on a coloured bar among it. Text in rendering mode 3 paints
// nothing and is dropped without a drawing. Text in mode 7 is read: what the
// page paints next shows through it. A page that cannot be drawn, past
// [Limits.MaxRenderPixels] for one, drops its white text as white on white.
//
// The judgement is cached per page. [Reader.ExtractTextElements],
// [Reader.ExtractTables] and [Reader.GenerateBookmarks] read it too, so they
// draw a page once.
//
// By default, text the page draws again over itself for an effect is read once,
// where the content stream first draws it. A drop shadow or a fake bold drawn a
// few hundredths of an em apart is such an effect. [WithInvisibleText] and
// [WithHiddenText] read every copy, as [Reader.ExtractTextElements] returns
// every glyph.
func (r *Reader) ExtractText(ctx context.Context, pageNum int, opts ...ExtractTextOption) (_ string, err error) {
	defer pageError(pageNum, &err)
	defer recoverToError(r.logger(), "Reader.ExtractText", &err)
	var o extractTextOpts
	for _, opt := range opts {
		opt(&o)
	}

	targetPage, err := r.resolvePage(ctx, pageNum)
	if err != nil {
		return "", err
	}

	ops, err := content.ParsePageContent(ctx, r.doc, targetPage.Dict, content.SplitGluedOperators())
	if err != nil {
		return "", err
	}

	machine, config := r.textExtraction(targetPage, o)
	text, err := typography.ExtractText(ctx, r.doc, machine, targetPage, ops, config)
	if err != nil {
		if errors.Is(err, typography.ErrFontNotFound) {
			return "", fmt.Errorf("text extraction halted: %w", ErrFontMissing)
		}
		return "", err
	}

	r.doc.Logger.Debug("text extracted",
		slog.Int("page", pageNum),
		slog.Int("text_length", len(text)),
		slog.Int("operators", len(ops)),
		slog.Bool("include_hidden", o.includeHidden),
	)

	// OCR triage: if no text was extracted, check whether the page looks
	// like a scanned image and either hand off to the OCR engine or return
	// the sentinel error.
	if strings.TrimSpace(text) == "" {
		pageW, pageH := mediaBoxDimensions(targetPage.MediaBox)
		images := pdfimage.ExtractImages(ctx, r.doc, targetPage)
		if heuristics.RequiresOCR(nil, images, pageW, pageH) {
			if r.ocr != nil {
				return r.runOCR(ctx, targetPage, images)
			}
			return "", ErrRequiresOCR
		}
	}

	return text, nil
}

// textExtraction returns the graphics state machine and the configuration
// that read the text of page as o asks, the reading [Reader.ExtractText] and
// [Reader.ExtractMarkdown] share.
func (r *Reader) textExtraction(page *document.Page, o extractTextOpts) (*graphics.Machine, typography.ExtractionConfig) {
	// Initialize the graphics state machine with the CropBox as the visible region.
	machine := graphics.NewMachine(boxToRect(page.CropBox))
	// Extract text from every optional-content layer regardless of the
	// /OCProperties visibility flags. Visibility belongs in the viewer's
	// viewport; callers asking for textual content should get it without
	// having to pre-configure OCs.
	machine.IgnoreOCVisibility = true
	machine.MarkUnvaluedText = o.markUnvalued

	// Build the extraction config. WithHiddenText disables all stripping;
	// the granular options override individual flags.
	config := typography.ExtractionConfig{
		StripInvisible: !o.includeHidden && !o.includeInvisible,
		StripHidden:    !o.includeHidden && !o.includeClipPath,
		StripClipped:   !o.includeHidden && !o.includeClipped,
		StripArtifacts: !o.includeHidden && !o.includeArtifacts,
		Annotations:    o.includeAnnotations,
	}
	// The reading of what the page shows reads text drawn again over
	// itself, a shadow or a fake bold, once; one asking for invisible text
	// asks for every glyph the content stream draws, and keeps every copy.
	config.DropOverdrawn = config.StripInvisible
	if config.StripInvisible {
		machine.RecordWhiteFills = true
		config.Reveal = func(ctx context.Context, elements []models.TextElement, whiteFills []bool) error {
			return r.revealWhiteText(ctx, page, elements, whiteFills)
		}
	}

	return machine, config
}

// ExtractAllText extracts and concatenates text from every page in the
// document, separated by newlines. This is a convenience wrapper around
// [Reader.ExtractText] for the common "give me all the text" use case.
func (r *Reader) ExtractAllText(ctx context.Context, opts ...ExtractTextOption) (_ string, err error) {
	defer recoverToError(r.logger(), "Reader.ExtractAllText", &err)
	pages, err := r.resolvePages(ctx)
	if err != nil {
		return "", err
	}

	var sb strings.Builder
	for i := range pages {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		text, err := r.ExtractText(ctx, i+1, opts...)
		if err != nil {
			return "", err
		}
		if i > 0 {
			sb.WriteString("\n")
		}
		sb.WriteString(text)
	}
	return sb.String(), nil
}

// Permissions represents the document's permission flags as defined by
// ISO 32000-2, Table 22. For unencrypted documents, all flags are true.
// Concurrent reads of a value are safe; a write needs synchronization.
type Permissions struct {
	Print             bool // Bit 3: Print the document.
	ModifyContent     bool // Bit 4: Modify document contents.
	ExtractText       bool // Bit 5: Copy or extract text and graphics.
	ModifyAnnotations bool // Bit 6: Add or modify annotations, fill form fields.
	FillForms         bool // Bit 9: Fill form fields (even if bit 6 is clear).
	Assemble          bool // Bit 11: Assemble the document.
	PrintHighQuality  bool // Bit 12: Print high-quality (bit 3 must also be set).
}

// Permissions returns the document's permission flags. For unencrypted
// documents, all permissions are granted.
func (r *Reader) Permissions() Permissions {
	if !r.IsEncrypted() {
		return Permissions{
			Print:             true,
			ModifyContent:     true,
			ExtractText:       true,
			ModifyAnnotations: true,
			FillForms:         true,
			Assemble:          true,
			PrintHighQuality:  true,
		}
	}
	p := r.doc.Crypto.PermissionFlags()
	return Permissions{
		Print:             p&4 != 0,
		ModifyContent:     p&8 != 0,
		ExtractText:       p&16 != 0,
		ModifyAnnotations: p&32 != 0,
		FillForms:         p&256 != 0,
		Assemble:          p&1024 != 0,
		PrintHighQuality:  p&2048 != 0,
	}
}

// Mask builds the 32-bit /P permission value for these flags, suitable
// for [EncryptConfig.Permissions], and the inverse of the decoding in
// [Reader.Permissions]. It sets the reserved bits ISO 32000-2, Table 22
// requires to be 1: bits 7-8, and bits 13-32 for security handlers of
// revision 3 or greater. The table names no value of bits 13-32 for the
// revision 2 handler, whose mask gets them set as well. It clears the
// reserved low bits 1-2, and sets each named permission bit only when its
// flag is true. Bit 10, the permission to extract content for
// accessibility, has no flag here and stays set. The writer sets the
// reserved bits of any mask the same way (see [EncryptConfig.Permissions]),
// so -1 grants what a Mask with every flag true grants.
func (p Permissions) Mask() int32 {
	// Start from all bits set, then clear the reserved low bits and any
	// denied permission. The high reserved bits stay 1 as the spec wants.
	var m int32 = -1
	m &^= 0b11 // reserved bits 1-2 must be 0
	clear := func(bit int32, granted bool) {
		if !granted {
			m &^= bit
		}
	}
	clear(4, p.Print)
	clear(8, p.ModifyContent)
	clear(16, p.ExtractText)
	clear(32, p.ModifyAnnotations)
	clear(256, p.FillForms)
	clear(1024, p.Assemble)
	clear(2048, p.PrintHighQuality)
	return m
}

// XMPMetadata returns a lazy Open function for the catalog /Metadata
// XMP stream, or nil when the document has no XMP packet. The stream
// data is not read until the caller invokes the returned function.
//
// Most applications want [Reader.Metadata] instead; reach for
// XMPMetadata only when you need custom XMP namespaces, PDF/A
// identification fields, or full RDF/XML access.
// Values must not be shared across goroutines without synchronization.
func (r *Reader) XMPMetadata(ctx context.Context) (_ func(context.Context) (io.ReadCloser, error), err error) {
	defer recoverToError(r.logger(), "Reader.XMPMetadata", &err)
	return semantics.XMPOpen(ctx, r.doc)
}

// Metadata returns the document-level metadata as a flat
// name-to-value map: Title, Author, Subject, Keywords, Creator,
// Producer, CreationDate, ModDate. This is the recommended entry
// point for most applications.
//
// For PDF/A-compliant documents with custom XMP namespaces or extended
// rights/history metadata, use [Reader.XMPMetadata] to read the raw
// XMP packet.
func (r *Reader) Metadata(ctx context.Context) (_ map[string]string, err error) {
	defer recoverToError(r.logger(), "Reader.Metadata", &err)
	return semantics.Metadata(ctx, r.doc)
}

// DeclaredPDFX reports the PDF/X conformance level the document DECLARES, or
// the empty profile when it declares none. Absence is not an error.
//
// This reads an identifier; it does not validate. litho has no PDF/X validator,
// so a returned profile says what the file claims, never whether the claim
// holds. Do not treat it as a verdict.
//
// The identifier lives in the Info dictionary for PDF/X-1a and PDF/X-3
// (/GTS_PDFXVersion with /GTS_PDFXConformance) and in XMP for PDF/X-4 and later
// (pdfxid:GTS_PDFXVersion), where an Info key left behind is itself a
// non-conformance, so XMP wins when a document carries both. Sub-levels such as
// X-4p or X-5n are never inferred from the identifier alone.
func (r *Reader) DeclaredPDFX(ctx context.Context) (_ models.PDFXProfile, err error) {
	defer recoverToError(r.logger(), "Reader.DeclaredPDFX", &err)
	return semantics.DeclaredPDFX(ctx, r.doc), nil
}

// DeclaredPDFAPart reports the part of ISO 19005 the document DECLARES
// through the pdfaid:part of its catalog XMP packet, 1 to 4, or 0 when it
// declares none. Absence is not an error.
//
// This reads an identifier; it does not validate. Use [Reader.ValidatePDFA]
// for a verdict. A caller that writes the document can read it to keep what
// the declared part forbids out of the output: ISO 19005-1, 6.1.4 forbids
// the cross-reference stream [WithObjectStreams] writes.
func (r *Reader) DeclaredPDFAPart(ctx context.Context) (_ int, err error) {
	defer recoverToError(r.logger(), "Reader.DeclaredPDFAPart", &err)
	return semantics.DeclaredPDFAPart(ctx, r.doc), nil
}

// Bookmarks extracts the hierarchical outline (table of contents) from the document.
func (r *Reader) Bookmarks(ctx context.Context) (_ []models.Bookmark, err error) {
	defer recoverToError(r.logger(), "Reader.Bookmarks", &err)
	return semantics.ResolveOutline(ctx, r.doc)
}

// BookmarkGenerationOptions controls auto-generated bookmark behavior.
// See [Reader.GenerateBookmarks] and [Writer.GenerateBookmarks].
// Values must not be shared across goroutines without synchronization.
type BookmarkGenerationOptions struct {
	// MaxDepth limits how many heading levels are included. Zero selects the
	// default 3, and a negative value is refused.
	MaxDepth int
	// MinFontSizeRatio sets the minimum font size (relative to body text)
	// for an element to be considered a heading. Zero selects the default 1.15
	// (15% larger), and a negative or non-finite value is refused.
	MinFontSizeRatio float64
	// SkipHeaderFooter filters out text that appears as a running header or
	// footer on many pages. Default true.
	SkipHeaderFooter bool
	// MaxTitleLength truncates a heading longer than this many characters and
	// appends an ellipsis. Zero selects the default 200, and a negative value
	// is refused.
	MaxTitleLength int
	// PreferStructureTree uses the PDF's structure tree (tagged PDFs) when
	// available, falling back to font heuristics otherwise. Default true.
	PreferStructureTree bool
	// DetectNumbering parses section number prefixes (1.1, A.1, IV, §2.3,
	// Chapter 5) to improve detection and override font-size depth with
	// the numbering depth. Default true.
	DetectNumbering bool
	// StripNumberingFromTitle removes the numeric prefix from generated
	// titles (e.g., "1.1 Overview" becomes "Overview"). Default false.
	StripNumberingFromTitle bool
	// HeadingScorer scores heading candidates. When nil, the default
	// heuristic scorer is used. Replace this for ML-based or custom
	// heading detection.
	HeadingScorer HeadingScorer
	// HeadingScoreThreshold is the minimum score for a candidate to be
	// included as a heading, from 0 to 1. Zero selects the default 0.5.
	HeadingScoreThreshold float64
}

// HeadingScorer assigns a heading-likelihood score to a candidate line.
// Scores are in [0, 1]; values >= 0.5 are treated as headings.
// Implementations may use any algorithm (rule-based, statistical, ML).
//
// The interface is owned by the [pdf] package so callers never have to
// import an internal path. An internal adapter translates candidates
// from the engine's shape to [HeadingCandidate] before each Score call.
// Implementations must be safe for concurrent use.
type HeadingScorer interface {
	// Score returns the heading likelihood of candidate, in [0, 1].
	Score(candidate HeadingCandidate) float64
}

// HeadingScript classifies a candidate's dominant script. Scorers can
// use it to pick script-specific heuristics (for example, CJK headings
// have different length and punctuation conventions than Latin).
// HeadingScript values are immutable and safe for concurrent use.
type HeadingScript string

// Heading-script constants mirror the engine's detected script set.
const (
	HeadingScriptLatin      HeadingScript = "Latin"
	HeadingScriptCJK        HeadingScript = "CJK"
	HeadingScriptCyrillic   HeadingScript = "Cyrillic"
	HeadingScriptArabic     HeadingScript = "Arabic"
	HeadingScriptDevanagari HeadingScript = "Devanagari"
	HeadingScriptThai       HeadingScript = "Thai"
	HeadingScriptOther      HeadingScript = "Other"
)

// HeadingCandidate is the input passed to a [HeadingScorer]. It holds
// the reconstructed line text plus structural features that distinguish
// headings from body text.
// Concurrent reads of a value are safe; a write needs synchronization.
type HeadingCandidate struct {
	// Text is the reconstructed line text.
	Text string
	// FontSize is the page-space font size of the line.
	FontSize float64
	// BodySize is the detected body text size for the document (or 0
	// if unknown).
	BodySize float64
	// PageNum is the 1-based page number where the line appears.
	PageNum int
	// CharCount is the number of characters in Text after normalization.
	CharCount int
	// IsBold indicates the line uses a bold font.
	IsBold bool
	// HasNumbering indicates the line starts with a section-number prefix.
	HasNumbering bool
	// NumberingDepth is the depth implied by the numbering (1 for "1",
	// 2 for "1.1", etc.). 0 if no numbering.
	NumberingDepth int
	// Script is the dominant script of the text.
	Script HeadingScript
}

// headingScorerAdapter wraps a public [HeadingScorer] so it satisfies
// the internal [bookmarks.HeadingScorer] interface. Each Score call
// translates the internal candidate shape to the public one, so the
// user's scorer never sees an internal type.
type headingScorerAdapter struct{ inner HeadingScorer }

func (a headingScorerAdapter) Score(c bookmarks.HeadingCandidate) float64 {
	return a.inner.Score(HeadingCandidate{
		Text:           c.Text,
		FontSize:       c.FontSize,
		BodySize:       c.BodySize,
		PageNum:        c.PageNum,
		CharCount:      c.CharCount,
		IsBold:         c.IsBold,
		HasNumbering:   c.HasNumbering,
		NumberingDepth: c.NumberingDepth,
		Script:         HeadingScript(bookmarks.ScriptName(c.Script)),
	})
}

// adaptHeadingScorer returns the internal scorer interface, or nil if
// the public scorer is nil so downstream callers fall back to the
// default heuristic.
func adaptHeadingScorer(s HeadingScorer) bookmarks.HeadingScorer {
	if s == nil {
		return nil
	}
	return headingScorerAdapter{inner: s}
}

// GenerateBookmarks analyzes the document content and returns an
// auto-generated bookmark tree based on heading detection. This is a
// read-only operation that does not modify the document; use
// [Writer.GenerateBookmarks] to apply the result.
//
// When the document has a structure tree and PreferStructureTree is true
// (default), bookmarks are extracted from tagged H1-H6 elements. Otherwise,
// bookmarks are inferred from font size relative to body text.
//
// It returns [ErrInvalidBookmarkOptions] when a field of opts is out of range.
func (r *Reader) GenerateBookmarks(ctx context.Context, opts BookmarkGenerationOptions) (_ []models.Bookmark, err error) {
	defer recoverToError(r.logger(), "Reader.GenerateBookmarks", &err)
	if err := opts.validate(); err != nil {
		return nil, err
	}
	input, err := r.buildBookmarkInput(ctx)
	if err != nil {
		return nil, err
	}
	return bookmarks.Generate(ctx, input, generationToInternal(opts))
}

// validate refuses a field out of range with [ErrInvalidBookmarkOptions].
// Zero selects the default of every numeric field, so only a negative or
// non-finite value is refused, and a HeadingScoreThreshold above 1, since a
// [HeadingScorer] scores in [0, 1] and no candidate could reach it.
func (o BookmarkGenerationOptions) validate() error {
	switch {
	case o.MaxDepth < 0:
		return fmt.Errorf("%w: MaxDepth %d is negative", ErrInvalidBookmarkOptions, o.MaxDepth)
	case o.MaxTitleLength < 0:
		return fmt.Errorf("%w: MaxTitleLength %d is negative", ErrInvalidBookmarkOptions, o.MaxTitleLength)
	case math.IsNaN(o.MinFontSizeRatio) || math.IsInf(o.MinFontSizeRatio, 0) || o.MinFontSizeRatio < 0:
		return fmt.Errorf("%w: MinFontSizeRatio %v is not a non-negative finite number", ErrInvalidBookmarkOptions, o.MinFontSizeRatio)
	case math.IsNaN(o.HeadingScoreThreshold) || o.HeadingScoreThreshold < 0 || o.HeadingScoreThreshold > 1:
		return fmt.Errorf("%w: HeadingScoreThreshold %v is outside 0 to 1", ErrInvalidBookmarkOptions, o.HeadingScoreThreshold)
	}
	return nil
}

// buildBookmarkInput prepares the data needed by the bookmarks package:
// resolved pages, page ref → page number map, and per-page text elements.
func (r *Reader) buildBookmarkInput(ctx context.Context) (bookmarks.Input, error) {
	resolvedPages, err := r.resolvePages(ctx)
	if err != nil {
		return bookmarks.Input{}, err
	}

	pageRefToNum := make(map[ast.PdfIndirectRef]int, len(resolvedPages))
	pageTexts := make([]bookmarks.PageTextElements, 0, len(resolvedPages))

	for i, p := range resolvedPages {
		pageNum := i + 1
		pageRefToNum[p.Ref] = pageNum

		elements, err := r.ExtractTextElements(ctx, pageNum)
		if err != nil {
			// Skip pages that fail to extract; don't abort the whole operation.
			continue
		}
		pageTexts = append(pageTexts, bookmarks.PageTextElements{
			PageNum:  pageNum,
			Elements: elements,
		})
	}

	return bookmarks.Input{
		Doc:          r.doc,
		PageRefToNum: pageRefToNum,
		Pages:        pageTexts,
	}, nil
}

// FormData returns filled-in AcroForm values as a name-to-value map,
// evaluating any PDF JavaScript calculation scripts. Use this when all
// you need is "what did the user type".
//
// The calculation scripts run as [Reader.FormFields] describes.
//
// Use [Reader.FormFields] to list every field, including the ones nobody
// filled in.
func (r *Reader) FormData(ctx context.Context) (_ map[string]string, err error) {
	defer recoverToError(r.logger(), "Reader.FormData", &err)
	fields, err := annotation.ExtractFormData(ctx, r.doc)
	if err != nil {
		return nil, err
	}

	data := make(map[string]string)
	for _, f := range fields {
		data[f.Name] = f.Value
	}
	return data, nil
}

// FormFields lists every named field of the interactive form, in the order the
// field tree gives them, evaluating any PDF JavaScript calculation scripts. A
// field nobody filled in is reported with an empty value.
//
// A field's calculation script (ISO 32000-1, 12.6.3) sets the value reported
// for it, best effort: a script that fails leaves the value the document
// stores. The scripts run in document order, under ctx and a budget of one
// second a document. A ctx done while they run returns its error. A budget
// spent leaves every field with the value the document stores: a script that
// never ends costs a second, not the call.
//
// Use [Reader.FormData] for the flat name-to-value mapping of the fields that
// actually carry a value.
func (r *Reader) FormFields(ctx context.Context) (_ []models.FormField, err error) {
	defer recoverToError(r.logger(), "Reader.FormFields", &err)
	return annotation.ExtractFormFields(ctx, r.doc)
}

// ExtractTables detects tables on the given 1-based page number by analysing
// stroked line segments (physical grid) and, when no lines are found, by
// spatially clustering text elements into rows and inferring column boundaries
// from consistent X-gaps.
func (r *Reader) ExtractTables(ctx context.Context, pageNum int) (_ []models.Table, err error) {
	defer pageError(pageNum, &err)
	defer recoverToError(r.logger(), "Reader.ExtractTables", &err)
	targetPage, err := r.resolvePage(ctx, pageNum)
	if err != nil {
		return nil, err
	}

	ops, err := content.ParsePageContent(ctx, r.doc, targetPage.Dict, content.SplitGluedOperators())
	if err != nil {
		return nil, err
	}

	// Extract text elements via the graphics state machine.
	machine := graphics.NewMachine(boxToRect(targetPage.CropBox))
	machine.IgnoreOCVisibility = true
	machine.RecordWhiteFills = true
	elements, err := typography.ExtractElements(ctx, r.doc, machine, targetPage, ops)
	if err != nil {
		if errors.Is(err, typography.ErrFontNotFound) {
			return nil, fmt.Errorf("table extraction halted: %w", ErrFontMissing)
		}
		return nil, err
	}
	if err := r.revealWhiteText(ctx, targetPage, elements, machine.WhiteFills()); err != nil {
		return nil, err
	}

	// Extract stroked line segments from the same content stream.
	lines := graphics.ExtractLines(ops)

	return heuristics.DetectTables(elements, lines)
}

// HasAcroForm reports whether the document exposes an interactive
// AcroForm with at least one field. Catalog-level /NeedsRendering true
// marks the document as an XFA-rendered form; the AcroForm dictionary
// on such documents is a vestigial wrapper around XFA data, so
// HasAcroForm returns false for them. Hybrid documents that declare
// both /XFA and real widget fields keep returning true, since the
// widget fields are genuinely interactive under a standard reader.
func (r *Reader) HasAcroForm(ctx context.Context) (has bool) {
	// This entry point resolves the catalog out of file-controlled bytes like
	// any other, so it needs the same panic boundary, but its signature carries
	// no error to report one through. Recover with a nil error pointer: the
	// panic is still logged at Error with a stack, and the answer falls back to
	// false, which is what an unreadable catalog means to a caller anyway.
	defer recoverToError(r.logger(), "Reader.HasAcroForm", nil)

	resolved, err := document.ResolveCatalog(ctx, r.doc)
	if err != nil || resolved == nil || resolved.Dict == nil {
		return false
	}
	catalog := resolved.Dict
	if nrObj, ok := catalog["NeedsRendering"]; ok {
		if nr, err := document.ResolveBool(ctx, r.doc, nrObj); err == nil && nr {
			return false
		}
	}
	acroFormObj, ok := catalog["AcroForm"]
	if !ok {
		return false
	}
	acroForm, err := document.ResolveDict(ctx, r.doc, acroFormObj)
	if err != nil || acroForm == nil {
		return false
	}
	fieldsArr, err := document.ResolveArray(ctx, r.doc, acroForm["Fields"])
	return err == nil && len(fieldsArr) > 0
}

// HasXFAForm reports whether the document carries XFA form data, the XML
// form description of ISO 32000-1, 12.7.8 held in /AcroForm /XFA.
//
// [Reader.HasAcroForm] cannot answer this: it returns false for a document
// whose catalog sets /NeedsRendering, because the AcroForm there wraps XFA
// rather than describing widgets, so "no AcroForm" and "an XFA form" are
// indistinguishable through it. Callers that rebuild a document need the
// difference, since the page operations copy widgets and carry no XFA: the
// form data of a dynamic XFA document does not survive them.
//
// True for a hybrid document too, which carries both /XFA and real widget
// fields. Such a document keeps its widgets through a rebuild and loses only
// the XFA layer.
func (r *Reader) HasXFAForm(ctx context.Context) (has bool) {
	// Resolves the catalog out of file-controlled bytes, so it needs the same
	// panic boundary as Reader.HasAcroForm, and like that method its
	// signature carries no error to report one through. Recover with a nil
	// error pointer: the panic is still logged at Error with a stack, and the
	// answer falls back to false.
	defer recoverToError(r.logger(), "Reader.HasXFAForm", nil)

	resolved, err := document.ResolveCatalog(ctx, r.doc)
	if err != nil || resolved == nil || resolved.Dict == nil {
		return false
	}
	acroFormObj, ok := resolved.Dict["AcroForm"]
	if !ok {
		return false
	}
	acroForm, err := document.ResolveDict(ctx, r.doc, acroFormObj)
	if err != nil || acroForm == nil {
		return false
	}
	_, hasXFA := acroForm["XFA"]
	return hasXFA
}

// HasFormFields reports whether the document carries any interactive form
// field, whether the interactive form lists it or only a page presents it.
//
// [Reader.HasAcroForm] answers the narrower question its name states, and keeps
// the XFA handling that goes with it, so it is asked first and its answer is
// taken as final when it says yes. The page scan only adds the fields no
// /AcroForm lists: a document can present widget fields on its pages with no
// /AcroForm at all, and the narrower answer reads "no" for it.
func (r *Reader) HasFormFields(ctx context.Context) (_ bool, err error) {
	defer recoverToError(r.logger(), "Reader.HasFormFields", &err)
	if r.HasAcroForm(ctx) {
		return true, nil
	}
	return annotation.HasPageWidgetField(ctx, r.doc), nil
}

// IsPortfolio reports whether the document is a PDF Portfolio (Collection).
// Portfolio PDFs are containers whose visible pages are merely a cover sheet;
// the real payload is a set of embedded files.
func (r *Reader) IsPortfolio(ctx context.Context) (_ bool, err error) {
	defer recoverToError(r.logger(), "Reader.IsPortfolio", &err)
	return semantics.IsPortfolio(ctx, r.doc)
}

// IsTagged reports whether the document declares itself a Tagged PDF: its
// catalog holds a structure tree root and a mark information dictionary whose
// Marked entry is true (ISO 32000-1, 14.8.1). It reads the declaration only;
// [Reader.ValidatePDFUA] checks the structure against the content.
func (r *Reader) IsTagged(ctx context.Context) (_ bool, err error) {
	defer recoverToError(r.logger(), "Reader.IsTagged", &err)
	return semantics.IsTagged(ctx, r.doc)
}

// EmbeddedFiles returns every file embedded in the document: the /EmbeddedFiles
// name tree plus the files carried by FileAttachment annotations, which readers
// list alongside them. Each item includes the original filename, MIME type, and
// a lazy Open accessor. Callers can recursively pass embedded PDFs back into
// [Open]. A file reached from both places is returned once.
func (r *Reader) EmbeddedFiles(ctx context.Context) (_ []models.EmbeddedFile, err error) {
	defer recoverToError(r.logger(), "Reader.EmbeddedFiles", &err)
	return semantics.ExtractEmbeddedFiles(ctx, r.doc)
}

// ExtractAnnotations extracts annotations from the given 1-based page number.
func (r *Reader) ExtractAnnotations(ctx context.Context, pageNum int) (_ []models.Annotation, err error) {
	defer pageError(pageNum, &err)
	defer recoverToError(r.logger(), "Reader.ExtractAnnotations", &err)
	pages, err := r.resolvePages(ctx)
	if err != nil {
		return nil, err
	}

	if pageNum < 1 || pageNum > len(pages) {
		return nil, fmt.Errorf("%w: the document has %d pages", ErrInvalidPageNumber, len(pages))
	}

	pageMap := document.BuildPageMap(pages)
	return annotation.ExtractAnnotations(ctx, r.doc, pages[pageNum-1], pageMap)
}

// IsLinearized reports whether the document is linearized (optimised
// for fast web view / byte-serving). Linearized PDFs place page 1
// data at the beginning of the file so it can be rendered before the
// rest of the document has downloaded.
func (r *Reader) IsLinearized() bool {
	return r.doc.IsLinearized()
}

// LinearizationInfo returns the parameters and per-page hint entries
// decoded from a linearized PDF, or nil when the document is not
// linearized.
func (r *Reader) LinearizationInfo() *models.LinearizationParams {
	lp := r.doc.Linearization
	if lp == nil {
		return nil
	}
	params := &models.LinearizationParams{
		FileLength:          lp.FileLength,
		HintStreamOffset:    lp.HintStreamOffset,
		HintStreamLength:    lp.HintStreamLength,
		FirstPageObjNum:     lp.FirstPageObjNum,
		NumPages:            lp.NumPages,
		FirstPageEndOffset:  lp.FirstPageEndOffset,
		FirstPageXRefOffset: lp.FirstPageXRefOffset,
	}
	if ht := r.doc.HintTable; ht != nil {
		params.Hints = make([]models.PageOffsetEntry, len(ht))
		for i, e := range ht {
			params.Hints[i] = models.PageOffsetEntry{
				ObjCount:            e.ObjCount,
				PageLength:          e.PageLength,
				ContentStreamOffset: e.ContentStreamOffset,
			}
		}
	}
	return params
}

// ExtractSignatures returns the digital signatures present in the document
// without performing chain validation.
func (r *Reader) ExtractSignatures(ctx context.Context) (_ []models.Signature, err error) {
	defer recoverToError(r.logger(), "Reader.ExtractSignatures", &err)
	return signature.ExtractSignatures(ctx, r.doc)
}

// HasSignatures reports whether the document carries a digital signature: a
// signature field with a value, so an empty signature field does not count. It
// answers yes exactly when [Reader.ExtractSignatures] returns a signature, but
// skips the digest of the bytes each one covers. It validates nothing; see
// [Reader.VerifySignatures].
func (r *Reader) HasSignatures(ctx context.Context) (_ bool, err error) {
	defer recoverToError(r.logger(), "Reader.HasSignatures", &err)
	return signature.HasSignatures(ctx, r.doc)
}

// VerifySignatures validates every digital signature in the document by
// parsing the embedded PKCS#7/CMS block, extracting the X.509 signer
// certificates, and verifying the chain against the provided trusted root
// certificate pool. Pass nil for roots to use the system root certificates.
//
// When a Document Security Store (DSS) is present, embedded OCSP responses,
// CRLs, and RFC 3161 timestamp tokens are used for Long-Term Validation
// (LTV), enabling offline verification of signatures with expired certificates.
//
// An RFC 3161 token counts as the signing time only once it verifies over
// what it timestamps: a signature timestamp over the SignerInfo's signature
// value (RFC 3161, Appendix A), a document timestamp, whose SubFilter is
// ETSI.RFC3161, over the bytes its /ByteRange covers (ISO 32000-2, 12.8.5).
// A token that does not is reported in TimestampError, and the /M entry
// stands in for it. A document timestamp is reported like a signature, its
// signer the timestamp authority and HashValid whether its token verifies.
//
// A signature with a DocMDP or FieldMDP transform also reports its access
// permissions as MDPPolicy, the /P of ISO 32000-1, 12.8.2.2, Table 254: P=1
// permits no change, P=2 permits filling in forms, instantiating page
// templates and signing, and P=3 also permits annotation changes. MDPValid
// reports whether what was appended after signing stays within that policy,
// and MDPInfo names the first object that does not, or why the appended data
// could not be read.
//
// The policy is read from the signature dictionary's /Reference and checked
// against the file itself, not taken from the PKCS#7 data, so it is reported
// whatever the cryptographic checks conclude. A signature whose PKCS#7 data
// does not parse still carries MDPPolicy, MDPValid and MDPInfo, beside an
// ErrorMessage that says why HashValid and CertChainValid are false.
//
// The check classifies each appended object by type, so a forbidden change
// made through a permitted object type goes unreported unless one of the
// comparisons with the signed revision below finds it. An appended object
// stream is not itself a change: the objects it holds are classified as if
// written outside it, and one whose objects cannot be read is reported.
//
// Where the type cannot decide, the check compares the revision the signature
// covers with the current one. Following ISO 32000-2, 12.8.2.2, Table 257,
// objects that only add a document security store or a document timestamp are
// not changes at any P: the DSS and what it names, a timestamp field with its
// widget and value and, at P=1, the catalog, form and page updates that list
// them, provided nothing else in those changed. An object an earlier update
// added as such and a later update dropped is no change either, unless an
// update rewrote it once it no longer served as such.
//
// From P=2 two kinds of objects serve a form fill or a signature whatever their
// type. A stream the /XFA array names as the XFA datasets packet holds form
// data when the signed revision's array names it, or when it is new and the
// current array names it; the other XFA packets get no such allowance. An
// XObject, a font or another object an appearance stream draws with is part of
// redrawing an annotation the update rewrote within the policy (a form field
// widget or a new signature's widget at P=2, any annotation at P=3) when that
// annotation's /AP reaches it and it is new, or was that annotation's own
// appearance stream in the signed revision. A font or another resource the
// update adds to the form's default resources (/DR) passes the same way when
// the default appearance (/DA) of such a widget names it. A later form fill that redraws the
// same widget leaves the earlier appearance unreferenced, so such an object is
// also judged in the revision the update that wrote it made, against the
// revision before that update: it passes when the /AP of an annotation that
// update changed within the policy reaches it there.
//
// In a tagged document, the structure tree additions that tag such an
// annotation are part of the change too, as ISO 14289-1, 7.18 requires of a
// PDF/UA writer: a new structure element whose only kids are object
// references to annotations the update wrote within the policy, a Form element
// for a widget, an Annot or Link element for another annotation at P=3; the
// parent tree entries that key those annotations' /StructParent to it; and the
// element or structure tree root that gains it as a kid. Any other change to
// the structure tree is reported: an existing element's other kids or entries,
// its /Alt or /ActualText among them, the role map, a signed parent tree
// entry, or a new element that claims page content.
//
// An object is new, for these allowances and for validation data, only when
// the signed revision neither defines it nor refers to it from an object its
// trailer reaches. A reference to an undefined object reads as null (ISO
// 32000-1, 7.3.10), so an update that defines one the signed revision already
// refers to changes the signed document rather than adding to it. When those
// references cannot be collected, no object counts as new and MDPInfo says so.
//
// A page of the signed revision that the current page tree no longer holds is
// reported as removed at every P, and at P=2 so is an annotation other than a
// form field widget that a page of the signed revision lists and the current
// page no longer does. The pages of the signed revision must also keep their
// order at every P: a template instantiation may add a page anywhere, but no
// P permits moving a signed page before another.
//
// No P permits changing what a signed page draws. Each page of the signed
// revision must keep every entry but /Annots and /Parent, and the resources,
// boxes and rotation it inherits. No appended object may redefine an object
// the page reaches through anything else, its content streams, resources and
// actions among them, unless it writes the same definition again. At P=2 an
// annotation a page lists and did not list when signed must be a form field
// widget.
//
// From P=2 the catalog is compared with its signed version entry by entry, and
// only the entries that filling in forms, instantiating page templates, signing
// and validation data need may change: /AcroForm, /Pages, /DSS, /Version, the
// /ESIC, /ADBE and /ISO_ entries of /Extensions, the /UR3 entry of /Perms, and
// the /Pages and /Templates entries of /Names. Any other change is reported,
// an added /OpenAction or /AA, document JavaScript or an embedded file in
// /Names, a changed /OCProperties or a replaced /Metadata among them. So is an
// appended object without /Type, written differently from its signed
// definition, that the current document reaches through one of those other
// entries, through an XFA packet other than the datasets packet, or at P=2
// through an annotation other than a form field widget, or through the
// trailer's /Info.
//
// At every P, an incremental update that makes another change may also
// rewrite the document information dictionary and the XMP metadata stream the
// catalog names, each in its own object, since the producers that sign, fill
// in forms or add validation data rewrite both on every save. Where the signed
// revision had none, the update may add them in new objects, as those
// producers do, and name them in the trailer and the catalog. The other change
// is judged as any other, so at P=1 it must be validation data. An update that
// writes only the metadata is reported, and so is one that points the
// trailer's /Info or the catalog's /Metadata at another object than the signed
// one.
//
// From P=2 the interactive form is compared with its signed version too, since
// filling in a field and signing change only a field's value and the
// appearance of its widgets. The form dictionary may change in every entry but
// /CO. A field or widget the update rewrote may change only in its value and
// appearance entries, and at P=3 a widget also in the other entries of an
// annotation but its /A and /AA actions and its /Parent, since P=3 adds
// annotation changes and not changes to the form. A signature field may gain a
// /V but not replace one, /Ff may gain only the ReadOnly flag a signature's
// /Lock sets, and /Kids may gain only new fields. A field or widget the update
// added must belong to a signature field and carry no /A or /AA action, unless
// it arrives with a template instantiation: its widgets sit on a page the
// update added and copy, in place, field type, partial name and actions, the
// widgets of a page the signed revision names in /Names /Templates or /Pages.
// No object the actions of another field or widget reach may be written
// differently from its signed definition. When the signed revision cannot be read, MDPInfo
// says what was not checked.
func (r *Reader) VerifySignatures(ctx context.Context, roots *x509.CertPool) (_ []models.SignatureValidation, err error) {
	defer recoverToError(r.logger(), "Reader.VerifySignatures", &err)
	return signature.VerifySignatures(ctx, r.doc, roots)
}

// DSSInfo returns a summary of the Document Security Store (/DSS)
// contents. The DSS holds the embedded validation materials (certificates,
// CRLs, OCSP responses) needed for Long-Term Validation. Returns nil if
// no DSS exists.
func (r *Reader) DSSInfo(ctx context.Context) (_ *models.DSSInfo, err error) {
	defer recoverToError(r.logger(), "Reader.DSSInfo", &err)
	return signature.ResolveDSSInfo(ctx, r.doc)
}

// Page returns the geometry and metadata for the given 1-based page number.
//
// Width and Height are effective dimensions in PDF points, derived from the
// CropBox (the visible area) and accounting for /Rotate and /UserUnit. They are
// the size a viewer shows the page at. A box that is not four numbers enclosing
// an area is no box to a viewer. A page whose crop box and media box are
// missing or no box reports the US Letter size they substitute, 612 x 792
// before /UserUnit and /Rotate apply.
//
// Every rewrite writes a page's boxes as Page reads them, so no rewrite changes
// the size Page reports. The exception is a page with no media box a viewer
// uses. Page reports what a viewer shows for the source. A write may give that
// page the size of the document's other pages when it holds everything the page
// paints (see [WithDefaultPageSize]), since ISO 32000-1, Table 30 gives the
// media box no default and the other pages are the best evidence of the size
// the producer meant. Page then reports that size on the output.
//
// No box field reports that fallback as a box. MediaBox reports the media box
// the file declares. CropBox, BleedBox, TrimBox and ArtBox report the effective
// boundaries:
//
//   - A box that is no rectangle enclosing an area reads as absent.
//   - An absent box takes its default from ISO 32000-1, Table 30, the declared
//     media box for the crop box.
//   - A box extending beyond the page is reduced to its intersection with it
//     (ISO 32000-1, 14.11.2.1): with the media box, or with US Letter where the
//     media box is no box.
//
// DeclaredCropBox, DeclaredBleedBox, DeclaredTrimBox and DeclaredArtBox report
// the entries those four are derived from, as written, and nil when absent. See
// [models.Page] for the exact rules.
func (r *Reader) Page(ctx context.Context, pageNum int) (_ models.Page, err error) {
	defer pageError(pageNum, &err)
	defer recoverToError(r.logger(), "Reader.Page", &err)
	p, err := r.resolvePage(ctx, pageNum)
	if err != nil {
		return models.Page{}, err
	}

	// A page whose box is absent or no box a viewer uses has no renderable
	// size. ISO 32000-1, Table 30 makes /MediaBox a required page entry, so
	// the spec says nothing about what to report when it is missing, and
	// answering 0 by 0 describes a page no viewer would draw. Substitute the
	// size every mainstream reader uses: pdf.js falls back to its
	// LETTER_SIZE_MEDIABOX and poppler reports 612 x 792 (see
	// [document.Page.ViewedBox]).
	//
	// Only the effective dimensions gain the fallback: MediaBox still reports
	// what the file declares.
	w, h := mediaBoxDimensions(p.ViewedBox())

	// /UserUnit (PDF 1.6+): scale raw coordinates to standard points.
	if p.UserUnit > 0 && p.UserUnit != 1.0 {
		w *= p.UserUnit
		h *= p.UserUnit
	}

	// /Rotate swaps the effective dimensions for 90° and 270°.
	rot := p.Rotate % 360
	if rot < 0 {
		rot += 360
	}
	if rot == 90 || rot == 270 {
		w, h = h, w
	}

	return models.Page{
		PageNumber:  pageNum,
		Width:       w,
		Height:      h,
		Rotate:      p.Rotate,
		UserUnit:    p.UserUnit,
		IsLandscape: w > h,
		DPM:         p.DPM,
		MediaBox:    boxToRect(p.MediaBox),
		CropBox:     boxToRect(p.CropBox),
		BleedBox:    boxToRect(p.BleedBox),
		TrimBox:     boxToRect(p.TrimBox),
		ArtBox:      boxToRect(p.ArtBox),

		DeclaredCropBox:  declaredRect(p.DeclaredCropBox),
		DeclaredBleedBox: declaredRect(p.DeclaredBleedBox),
		DeclaredTrimBox:  declaredRect(p.DeclaredTrimBox),
		DeclaredArtBox:   declaredRect(p.DeclaredArtBox),
	}, nil
}

// ExtractTextElements extracts spatially positioned text elements from
// the given 1-based page number. An element's Invisible reports rendering
// mode 3 or white paint on white, judged as [Reader.ExtractText] judges it.
func (r *Reader) ExtractTextElements(ctx context.Context, pageNum int) (_ []models.TextElement, err error) {
	defer pageError(pageNum, &err)
	defer recoverToError(r.logger(), "Reader.ExtractTextElements", &err)
	targetPage, err := r.resolvePage(ctx, pageNum)
	if err != nil {
		return nil, err
	}

	ops, err := content.ParsePageContent(ctx, r.doc, targetPage.Dict, content.SplitGluedOperators())
	if err != nil {
		return nil, err
	}

	machine := graphics.NewMachine(boxToRect(targetPage.CropBox))
	machine.IgnoreOCVisibility = true
	machine.RecordWhiteFills = true
	elements, err := typography.ExtractElements(ctx, r.doc, machine, targetPage, ops)
	if err != nil {
		if errors.Is(err, typography.ErrFontNotFound) {
			return nil, fmt.Errorf("text element extraction halted: %w", ErrFontMissing)
		}
		return nil, err
	}
	if err := r.revealWhiteText(ctx, targetPage, elements, machine.WhiteFills()); err != nil {
		return nil, err
	}

	return typography.CoalesceElements(ctx, elements), nil
}

// ExtractImages returns metadata for the images the given 1-based page shows,
// without decoding pixel data.
//
// An image drawn through a form XObject counts (ISO 32000-1, 8.10.1), so the
// listing reaches past the page's own resources into the forms the page draws.
// An image reached from more than one place is reported once. An image named
// twice in one resource dictionary stays two entries.
//
// Each entry's Decode decodes that image's pixels as [Reader.DecodeImage]
// does, with the same errors. Two form XObjects may each name an image Im0, so
// a Filename can repeat on a page: Decode decodes the entry it belongs to.
func (r *Reader) ExtractImages(ctx context.Context, pageNum int) (_ []models.ImageMeta, err error) {
	defer pageError(pageNum, &err)
	defer recoverToError(r.logger(), "Reader.ExtractImages", &err)
	targetPage, err := r.resolvePage(ctx, pageNum)
	if err != nil {
		return nil, err
	}
	metas := pdfimage.ExtractImagesRecursive(ctx, r.doc, targetPage)
	for i := range metas {
		metas[i].Decode = r.imageDecoder(pageNum, metas[i].Filename, metas[i].Decode)
	}
	return metas, nil
}

// imageDecoder wraps the Decode function of an image [Reader.ExtractImages]
// lists in the panic boundary and the error contract of [Reader.DecodeImage].
func (r *Reader) imageDecoder(pageNum int, name string, decode func(context.Context) (image.Image, error)) func(context.Context) (image.Image, error) {
	return func(ctx context.Context) (_ image.Image, err error) {
		// Decode runs after ExtractImages returned, so it names its page itself.
		defer pageError(pageNum, &err)
		defer recoverToError(r.logger(), "ImageMeta.Decode", &err)
		img, err := decode(ctx)
		if err != nil {
			return nil, imageDecodeError(name, err)
		}
		return img, nil
	}
}

// DecodeImage decodes the image the given 1-based page shows under name into
// pixels: its samples through the stream's filters, read in its colour space
// with its /Decode array applied. name is the Filename [Reader.ExtractImages]
// reports; a name the page's own resources hold names that image, and
// otherwise the first image of that name the listing holds, since an image
// drawn through a form XObject is not in the page's own resources. To decode
// an entry whose Filename repeats on the page, call its Decode function.
//
// The pixels are the image's colour: an /SMask or /Mask is an image of its
// own and is left out. A JPEG 2000 image that carries its soft mask in its
// data (ISO 32000-1, Table 89 /SMaskInData 1 or 2, with no /SMask) comes back
// as an *image.NRGBA holding that opacity as alpha beside straight colour,
// premultiplied colour undone.
//
// The colours are converted under the image's own /Intent, or relative
// colorimetric when it states none: decoding reads the image apart from the
// graphics state that paints it, so the rendering intent ri or an ExtGState
// /RI sets (ISO 32000-1, 8.6.5.8) does not reach it, as it does in
// [Reader.RenderPage].
//
// It returns [ErrImageNotFound] when the page shows no image of that name and
// [ErrImageNotDecodable] when litho cannot decode its samples.
func (r *Reader) DecodeImage(ctx context.Context, pageNum int, name string) (_ image.Image, err error) {
	defer pageError(pageNum, &err)
	defer recoverToError(r.logger(), "Reader.DecodeImage", &err)
	targetPage, err := r.resolvePage(ctx, pageNum)
	if err != nil {
		return nil, err
	}
	img, err := pdfimage.DecodeImage(ctx, r.doc, targetPage, ast.PdfName(name))
	if err != nil {
		return nil, imageDecodeError(name, err)
	}
	return img, nil
}

// imageDecodeError translates an image decoding error into the public contract
// of [Reader.DecodeImage].
func imageDecodeError(name string, err error) error {
	switch {
	case errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("image %q: %w", name, err)
	case errors.Is(err, pdfimage.ErrImageNotFound):
		return fmt.Errorf("image %q: %w", name, ErrImageNotFound)
	case errors.Is(err, ErrImageTooLarge) || errors.Is(err, ErrStreamTooLarge) || errors.Is(err, ErrDamagedStream) || errors.Is(err, ErrInternalPanic):
		// A budget the caller can raise ([Limits]), or [WithStrictStreams],
		// refused the image, or a decoding worker panicked, and its sentinel
		// is public, so the cause is wrapped alongside the contract.
		return fmt.Errorf("image %q: %w: %w", name, ErrImageNotDecodable, err)
	}
	// The cause is formatted rather than wrapped: its sentinels are internal,
	// and the public contract is ErrImageNotDecodable.
	return fmt.Errorf("image %q: %w: %v", name, ErrImageNotDecodable, err)
}

// ExtractLines extracts stroked line segments from the content stream of
// the given 1-based page number.
func (r *Reader) ExtractLines(ctx context.Context, pageNum int) (_ []models.Line, err error) {
	defer pageError(pageNum, &err)
	defer recoverToError(r.logger(), "Reader.ExtractLines", &err)
	targetPage, err := r.resolvePage(ctx, pageNum)
	if err != nil {
		return nil, err
	}

	ops, err := content.ParsePageContent(ctx, r.doc, targetPage.Dict, content.SplitGluedOperators())
	if err != nil {
		return nil, err
	}

	return graphics.ExtractLines(ops), nil
}

// ExtractGeoData extracts geospatial metadata from the given 1-based
// page. Scans the page's /VP (Viewport) array and Image XObjects for
// /Measure dictionaries with /Subtype /GEO, returning tie points that
// map PDF coordinates to GPS (latitude/longitude). Returns nil when the
// page declares no geospatial data.
func (r *Reader) ExtractGeoData(ctx context.Context, pageNum int) (_ []models.GeoData, err error) {
	defer pageError(pageNum, &err)
	defer recoverToError(r.logger(), "Reader.ExtractGeoData", &err)
	page, err := r.resolvePage(ctx, pageNum)
	if err != nil {
		return nil, err
	}
	return geospatial.ExtractGeoData(ctx, r.doc, page)
}

// ExtractMeasurements extracts 2D rectilinear measurement scales from
// the given 1-based page. Scans the page's /VP (Viewport) array and
// Line/PolyLine annotations for /Measure dictionaries with
// /Subtype /RL, returning scale axes that map PDF coordinates to
// real-world units.
func (r *Reader) ExtractMeasurements(ctx context.Context, pageNum int) (_ []models.Measurement, err error) {
	defer pageError(pageNum, &err)
	defer recoverToError(r.logger(), "Reader.ExtractMeasurements", &err)
	page, err := r.resolvePage(ctx, pageNum)
	if err != nil {
		return nil, err
	}
	return annotation.ExtractMeasurements(ctx, r.doc, page)
}

// Extract3DModels extracts 3D model streams (U3D or PRC) from /3D
// annotations on the given 1-based page. Each returned Model3D carries
// a lazy Open accessor; the stream data is not decoded until the caller
// invokes Open. The caller must close the reader returned by Open.
func (r *Reader) Extract3DModels(ctx context.Context, pageNum int) (_ []models.Model3D, err error) {
	defer pageError(pageNum, &err)
	defer recoverToError(r.logger(), "Reader.Extract3DModels", &err)
	page, err := r.resolvePage(ctx, pageNum)
	if err != nil {
		return nil, err
	}
	return semantics.Extract3DModels(ctx, r.doc, page)
}

// ExtractPronunciationLexicons returns the W3C PLS (Pronunciation
// Lexicon Specification) XML documents referenced from the catalog's
// /PronunciationLexicon array (PDF 2.0). Returns nil when none are
// present.
func (r *Reader) ExtractPronunciationLexicons(ctx context.Context) (_ []models.PronunciationLexicon, err error) {
	defer recoverToError(r.logger(), "Reader.ExtractPronunciationLexicons", &err)
	return semantics.ExtractPronunciationLexicons(ctx, r.doc)
}

// ExtractFormulas walks the document structure tree and returns MathML
// from /Formula elements that carry an /AF entry with /AFRelationship
// /Supplement and MIME type application/mathml+xml (PDF 2.0). Each formula
// lists the marked content that draws it with the page that holds it, so its
// text is the [models.TextElement] values of that page with a matching MCID.
func (r *Reader) ExtractFormulas(ctx context.Context) (_ []models.FormulaElement, err error) {
	defer recoverToError(r.logger(), "Reader.ExtractFormulas", &err)
	return structure.ExtractFormulas(ctx, r.doc)
}

// ExtractRedactedText extracts text elements from the given 1-based page and
// flags every element whose ink overlaps an unapplied /Redact annotation. Use
// this to detect redactions applied visually but not committed to content
// streams.
//
// Every element on the page is returned, covered or not: read
// [models.TextElement.Redacted] to tell them apart. Overlap is geometric, so
// an element counts when any part of it meets the mark, not only when it
// starts underneath.
func (r *Reader) ExtractRedactedText(ctx context.Context, pageNum int) (_ []models.TextElement, err error) {
	defer recoverToError(r.logger(), "Reader.ExtractRedactedText", &err)
	// Its errors come from per-page methods, which name the page already.
	elements, err := r.ExtractTextElements(ctx, pageNum)
	if err != nil {
		return nil, err
	}
	annots, err := r.ExtractAnnotations(ctx, pageNum)
	if err != nil {
		return nil, err
	}
	return heuristics.DetectUnappliedRedactions(elements, annots), nil
}

// UndecodableStreams reports in-use stream objects whose /Filter chain
// contains a filter litho cannot decode: one neither a built-in decoder nor a
// registered plugin (see [WithFilterPlugin]) handles, such as an unknown
// filter, or one whose built-in decoder refuses a feature the stream uses,
// such as a JPEG 2000 codestream that needs ISO/IEC 15444-2 or an
// arithmetic-coded JPEG. Text, image, and
// validation results for those objects are necessarily incomplete, and
// [Reader.DecodeImage] refuses such an image with [ErrImageNotDecodable];
// registering a plugin for the filter makes them decodable. Returns an empty
// slice when every stream is decodable.
//
// The filter names settle most streams. For a stream behind JPXDecode,
// JBIG2Decode, CCITTFaxDecode, DCTDecode or Crypt, the call reads what its
// decoder reads before the image data, the JPEG 2000 headers, the JBIG2
// segment headers, the first CCITT row, the JPEG marker segments before the
// first scan or the Crypt parameters, to find out whether the decoder refuses
// it, and decodes no image. The rare stream those cannot settle, a JPEG 2000
// region of interest past the decoder's bit-planes, a JPEG with a frame marker
// past its first scan, or one of those five filters chained after an image
// codec, is decoded. A refused stream whose image data also fails decoding,
// damaged or past a decoding limit, is listed all the same.
func (r *Reader) UndecodableStreams(ctx context.Context) (_ []models.StreamDiagnostic, err error) {
	defer recoverToError(r.logger(), "Reader.UndecodableStreams", &err)
	diags, err := r.doc.UndecodableStreams(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]models.StreamDiagnostic, 0, len(diags))
	for _, d := range diags {
		out = append(out, models.StreamDiagnostic{ObjectNum: d.ObjectNum, Filters: d.Filters})
	}
	return out, nil
}

// SalvagedStreams reports in-use stream objects whose data litho salvages,
// listing for each the filters of its /Filter chain that do: a filter that met
// damaged data and kept what it decoded before the damage, and one whose data
// breaks a rule of its format that does not delimit it and decodes whole all
// the same, such as a zlib checksum missing or wrong, a damaged zlib header,
// deflate data stopped at a sync flush, or LZWDecode data without its EOD
// code. Text, image and validation results read such a stream as a viewer
// renders it, and may lack content its producer wrote. [WithStrictStreams]
// refuses them instead. Returns an empty slice when every stream decodes
// sound.
//
// The call decodes each stream's chain up to its first image codec
// (DCTDecode, JPXDecode, JBIG2Decode) or its first filter a plugin claims, so
// it decodes the content, fonts and other streams of the document, and the
// filters in front of its images, but no image itself. A cross-reference or
// object stream is listed too, although [WithStrictStreams] does not refuse
// it.
func (r *Reader) SalvagedStreams(ctx context.Context) (_ []models.StreamDiagnostic, err error) {
	defer recoverToError(r.logger(), "Reader.SalvagedStreams", &err)
	diags, err := r.doc.SalvagedStreams(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]models.StreamDiagnostic, 0, len(diags))
	for _, d := range diags {
		out = append(out, models.StreamDiagnostic{ObjectNum: d.ObjectNum, Filters: d.Filters})
	}
	return out, nil
}

// resolvePages retrieves the catalog and resolves all pages. The result is
// memoized after the first successful call since the document is read-only
// after Open. Safe for concurrent use.
func (r *Reader) resolvePages(ctx context.Context) ([]*document.Page, error) {
	r.pagesOnce.Do(func() {
		catalog, err := document.ResolveCatalog(ctx, r.doc)
		if err != nil {
			r.pagesErr = err
			return
		}
		r.cachedPages, r.pagesErr = document.ResolvePages(ctx, r.doc, catalog)
	})
	return r.cachedPages, r.pagesErr
}

// resolvePage resolves the page tree and returns the page at the given
// 1-based page number.
func (r *Reader) resolvePage(ctx context.Context, pageNum int) (*document.Page, error) {
	pages, err := r.resolvePages(ctx)
	if err != nil {
		return nil, err
	}
	if pageNum < 1 || pageNum > len(pages) {
		return nil, fmt.Errorf("%w: the document has %d pages", ErrInvalidPageNumber, len(pages))
	}
	return pages[pageNum-1], nil
}

// mediaBoxDimensions extracts page width and height from a MediaBox array
// [llx lly urx ury].
func mediaBoxDimensions(mb ast.PdfArray) (float64, float64) {
	if len(mb) < 4 {
		return 0, 0
	}
	llx := document.Float(mb[0])
	lly := document.Float(mb[1])
	urx := document.Float(mb[2])
	ury := document.Float(mb[3])

	w := urx - llx
	h := ury - lly
	if w < 0 {
		w = -w
	}
	if h < 0 {
		h = -h
	}
	return w, h
}

// boxToRect converts a PDF rectangle array [llx, lly, urx, ury] to [4]float64.
func boxToRect(arr ast.PdfArray) [4]float64 {
	if len(arr) < 4 {
		return [4]float64{}
	}
	return [4]float64{document.Float(arr[0]), document.Float(arr[1]), document.Float(arr[2]), document.Float(arr[3])}
}

// declaredRect converts a page boundary as the file declares it to the
// rectangle [models.Page] reports, or nil when the entry is absent or does not
// have the four numbers of a rectangle (ISO 32000-1, 7.9.5). The effective
// boxes read such an entry as absent too (see [document.UsableBox]), so a nil
// declared box always means its effective box took its ISO 32000-1, Table 30
// default.
func declaredRect(arr ast.PdfArray) *[4]float64 {
	if len(arr) != 4 {
		return nil
	}
	for _, v := range arr {
		if _, isNumber := document.Number(v); !isNumber {
			return nil
		}
	}
	rect := boxToRect(arr)
	return &rect
}

// runOCR extracts the largest image from the page, decodes it, and passes it
// to the injected OCR engine.
func (r *Reader) runOCR(ctx context.Context, page *document.Page, images []models.ImageMeta) (string, error) {
	// Find the largest image by pixel area.
	bestArea := 0
	bestName := ""
	for _, img := range images {
		area := img.Width * img.Height
		if area > bestArea {
			bestArea = area
			bestName = img.Filename
		}
	}
	if bestName == "" {
		return "", ErrRequiresOCR
	}

	img, err := pdfimage.DecodeImage(ctx, r.doc, page, ast.PdfName(bestName))
	if err != nil {
		return "", fmt.Errorf("%w: image decode failed: %v", ErrOCRFailed, err)
	}

	text, err := r.ocr.Extract(img)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrOCRFailed, err)
	}
	return text, nil
}
