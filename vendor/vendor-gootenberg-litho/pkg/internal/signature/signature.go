package signature

import (
	"context"
	"encoding/hex"
	"log/slog"

	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/core/ast"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/core/document"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/models"
)

// maxFieldTreeDepth bounds the walk over a form field's /Kids. It is an
// anti-DoS guard, not spec-mandated: ISO 32000-1, 12.7.3 describes a field
// hierarchy only a few levels deep, and a crafted file whose /Kids points back
// at an ancestor would otherwise recurse until the stack is exhausted.
const maxFieldTreeDepth = 64

// ExtractSignatures locates signature fields, extracts the PKCS#7 payload,
// and computes the document hash based on the ByteRange.
//
// Fields are found in two places. The interactive form's /Fields array holds
// them for a conforming document (ISO 32000-1, 12.7.2), and the pages hold the
// widget annotations that present them (12.5.6.19). A producer that signs a
// document without registering the field in /AcroForm leaves the signature
// reachable only from the page, so both are walked.
func ExtractSignatures(ctx context.Context, doc *document.Document) ([]models.Signature, error) {
	return extractSignatures(ctx, doc, true)
}

// HasSignatures reports whether the document carries a signature: a signature
// field with a value, found where [ExtractSignatures] looks, so it answers yes
// exactly when ExtractSignatures returns a signature. An empty signature field
// does not count. It skips the digest of the signed bytes, which costs a read
// of the whole file per signature.
func HasSignatures(ctx context.Context, doc *document.Document) (bool, error) {
	signatures, err := extractSignatures(ctx, doc, false)
	return len(signatures) > 0, err
}

// extractSignatures is [ExtractSignatures], computing each DocumentHash only
// when hash is true.
func extractSignatures(ctx context.Context, doc *document.Document, hash bool) ([]models.Signature, error) {
	catalog, err := document.ResolveCatalog(ctx, doc)
	if err != nil {
		return nil, err
	}

	var signatures []models.Signature
	seen := make(map[int]bool)

	if acroFormObj, ok := catalog.Dict["AcroForm"]; ok {
		acroFormDict, err := document.ResolveDict(ctx, doc, acroFormObj)
		if err != nil {
			return nil, err
		}
		if acroFormDict != nil {
			if fieldsObj, ok := acroFormDict["Fields"]; ok {
				fieldsArr, err := document.ResolveArray(ctx, doc, fieldsObj)
				if err != nil {
					return nil, err
				}
				if fieldsArr != nil {
					markSignatureValues(ctx, doc, fieldsArr, seen, 0)
					extractSigsRecursive(ctx, doc, fieldsArr, "", &signatures, hash, 0)
				}
			}
		}
	}

	appendAnnotationSignatures(ctx, doc, catalog, seen, &signatures, hash)

	return signatures, nil
}

// markSignatureValues records the object number of every /V signature
// dictionary reachable from fields, so the page walk can tell an unregistered
// signature from one it has already reported.
func markSignatureValues(ctx context.Context, doc *document.Document, fields ast.PdfArray, seen map[int]bool, depth int) {
	markSignatureValuesAt(ctx, doc, fields, seen, make(map[int]bool), depth)
}

// markSignatureValuesAt is [markSignatureValues] carrying the fields already
// walked.
//
// visited is not seen. seen records the object number of each /V signature
// dictionary so the later page walk can tell an unreported signature from one
// already described; visited records the FIELDS this descent has entered, and
// the /Kids arrays written as objects of their own, so a /Kids array naming the
// same field twice, or reached again from the direct fields it holds, is walked
// once ([document.VisitedBefore]). Without it the bound caps nothing, because
// the walk fans out: a field whose /Kids names the same kid twice costs
// 2^depth.
func markSignatureValuesAt(ctx context.Context, doc *document.Document, fields ast.PdfArray, seen, visited map[int]bool, depth int) {
	if depth > maxFieldTreeDepth {
		return
	}
	for _, fieldObj := range fields {
		if ctx.Err() != nil {
			return
		}
		if ref, ok := fieldObj.(ast.PdfIndirectRef); ok {
			if visited[ref.ObjectNum] {
				continue
			}
			visited[ref.ObjectNum] = true
		}
		fieldDict, err := document.ResolveDict(ctx, doc, fieldObj)
		if err != nil || fieldDict == nil {
			continue
		}
		if ref, ok := fieldDict["V"].(ast.PdfIndirectRef); ok {
			seen[ref.ObjectNum] = true
		}
		if kidsObj, ok := fieldDict["Kids"]; ok && !document.VisitedBefore(kidsObj, visited) {
			kidsArr, err := document.ResolveArray(ctx, doc, kidsObj)
			if err == nil && kidsArr != nil {
				markSignatureValuesAt(ctx, doc, kidsArr, seen, visited, depth+1)
			}
		}
	}
}

// appendAnnotationSignatures reports the signature fields a page carries that
// the interactive form does not list. The annotations are handed to the same
// field walker, so a signature found this way is described exactly as a
// registered one would be.
func appendAnnotationSignatures(
	ctx context.Context,
	doc *document.Document,
	catalog *document.Catalog,
	seen map[int]bool,
	sigs *[]models.Signature,
	hash bool,
) {
	pages, err := document.ResolvePages(ctx, doc, catalog)
	if err != nil {
		doc.Logger.Debug("resolving pages for signature annotations", slog.Any("err", err))
		return
	}

	var unregistered ast.PdfArray
	for _, page := range pages {
		if ctx.Err() != nil {
			return
		}
		annotsObj, ok := page.Dict["Annots"]
		if !ok {
			continue
		}
		annotsArr, err := document.ResolveArray(ctx, doc, annotsObj)
		if err != nil {
			doc.Logger.Debug("resolving /Annots for signatures", slog.Any("err", err))
			continue
		}
		for _, annotObj := range annotsArr {
			annotDict, err := document.ResolveDict(ctx, doc, annotObj)
			if err != nil || annotDict == nil {
				continue
			}
			ftName, err := document.ResolveName(ctx, doc, annotDict["FT"])
			if err != nil || ftName != "Sig" {
				continue
			}
			ref, ok := annotDict["V"].(ast.PdfIndirectRef)
			if !ok || seen[ref.ObjectNum] {
				continue
			}
			seen[ref.ObjectNum] = true
			unregistered = append(unregistered, annotObj)
		}
	}

	if len(unregistered) > 0 {
		extractSigsRecursive(ctx, doc, unregistered, "", sigs, hash, 0)
	}
}

func extractSigsRecursive(ctx context.Context, doc *document.Document, fields ast.PdfArray, parentName string, sigs *[]models.Signature, hash bool, depth int) {
	extractSigsRecursiveAt(ctx, doc, fields, parentName, sigs, hash, make(map[int]bool), depth)
}

// extractSigsRecursiveAt is [extractSigsRecursive] carrying the fields already
// walked.
//
// visited keeps a field tree that names the same field twice from reporting its
// signature twice. It holds the /Kids arrays written as objects of their own as
// well ([document.VisitedBefore]): the direct fields such an array holds can
// each name it again, and walked anew wherever it is reached it would report
// their signatures again and fan out 2^depth. Nothing downstream removes the duplicate: this appends
// straight into sigs, and [ExtractSignatures] hands that slice to the caller as
// it stands, so the doubled entry reaches Reader.ExtractSignatures. The depth
// bound cannot stand in for it either, since the walk fans out over /Kids and a
// repeated kid costs 2^depth (ISO 32000-1, 12.7.3 puts no depth on a field
// tree, so the bound is an anti-DoS guard, not a spec limit).
func extractSigsRecursiveAt(ctx context.Context, doc *document.Document, fields ast.PdfArray, parentName string, sigs *[]models.Signature, hash bool, visited map[int]bool, depth int) {
	if depth > maxFieldTreeDepth {
		return
	}
	for _, fieldObj := range fields {
		if ctx.Err() != nil {
			return
		}
		if ref, ok := fieldObj.(ast.PdfIndirectRef); ok {
			if visited[ref.ObjectNum] {
				continue
			}
			visited[ref.ObjectNum] = true
		}
		fieldDict, err := document.ResolveDict(ctx, doc, fieldObj)
		if err != nil {
			continue
		}

		if fieldDict == nil {
			continue
		}

		// Extract partial name
		partialName := ""
		if tObj, ok := fieldDict["T"]; ok {
			tStr, err := document.ResolveString(ctx, doc, tObj)
			if err != nil {
				doc.Logger.Debug("resolving signature field name", slog.Any("err", err))
			}
			if tStr != "" {
				partialName = document.DecodePdfString(tStr)
			}
		}

		fullName := parentName
		if partialName != "" {
			if fullName != "" {
				fullName = fullName + "." + partialName
			} else {
				fullName = partialName
			}
		}

		// Field Type (/FT)
		if ftObj, ok := fieldDict["FT"]; ok {
			ftName, err := document.ResolveName(ctx, doc, ftObj)
			if err != nil {
				doc.Logger.Debug("resolving field type", slog.Any("err", err))
			}
			if ftName == "Sig" {
				if vObj, ok := fieldDict["V"]; ok {
					vDict, err := document.ResolveDict(ctx, doc, vObj)
					if err != nil {
						doc.Logger.Debug("resolving signature value dict", slog.Any("err", err))
					}
					if vDict != nil {
						sig := models.Signature{FieldName: fullName}

						// ByteRange
						if brObj, ok := vDict["ByteRange"]; ok {
							brArr, err := document.ResolveArray(ctx, doc, brObj)
							if err != nil {
								doc.Logger.Debug("resolving signature byte range", slog.Any("err", err))
							}
							if len(brArr) == 4 {
								for i := range 4 {
									if num, ok := brArr[i].(ast.PdfInt); ok {
										sig.ByteRange[i] = int64(num)
									}
								}
							}
						}

						// Contents (Hex string PKCS#7)
						if cObj, ok := vDict["Contents"]; ok {
							cStr, err := document.ResolveString(ctx, doc, cObj)
							if err != nil {
								doc.Logger.Debug("resolving signature contents", slog.Any("err", err))
							}
							if cStr != "" {
								sig.Contents = string(cStr)
							}
						}

						// /M signing time
						if mObj, ok := vDict["M"]; ok {
							mStr, err := document.ResolveString(ctx, doc, mObj)
							if err != nil {
								doc.Logger.Debug("resolving signature signing time", slog.Any("err", err))
							}
							if mStr != "" {
								sig.SigningTime = document.DecodePdfString(mStr)
							}
						}

						if sf, err := document.ResolveName(ctx, doc, vDict["SubFilter"]); err == nil {
							sig.SubFilter = string(sf)
						}

						// Extract MDP policy from /Reference array.
						sig.MDPPolicy = extractMDPPolicy(ctx, doc, vDict)

						// Calculate hash of the physical bytes defined by ByteRange
						if hash && sig.ByteRange[1] > 0 && sig.ByteRange[3] > 0 &&
							byteRangeReadable(sig.ByteRange, doc.FileSize()) {
							chunk1, err1 := doc.ReadFileBytes(ctx, sig.ByteRange[0], sig.ByteRange[1])
							chunk2, err2 := doc.ReadFileBytes(ctx, sig.ByteRange[2], sig.ByteRange[3])

							if err1 == nil && err2 == nil {
								// Use the digest algorithm the signature
								// actually declares rather than assuming
								// SHA-256, so DocumentHash is meaningful for
								// SHA-384/512 (and legacy) signatures.
								h := cmsDigestHash([]byte(sig.Contents)).New()
								h.Write(chunk1)
								h.Write(chunk2)
								sig.DocumentHash = hex.EncodeToString(h.Sum(nil))
							}
						}

						*sigs = append(*sigs, sig)
					}
				}
			}
		}

		// Traverse Kids
		if kidsObj, ok := fieldDict["Kids"]; ok && !document.VisitedBefore(kidsObj, visited) {
			kidsArr, err := document.ResolveArray(ctx, doc, kidsObj)
			if err != nil {
				doc.Logger.Debug("resolving signature field kids", slog.Any("err", err))
			}
			if kidsArr != nil {
				extractSigsRecursiveAt(ctx, doc, kidsArr, fullName, sigs, hash, visited, depth+1)
			}
		}
	}
}

// byteRangeReadable reports whether a signature's /ByteRange names bytes this
// file actually contains.
//
// ISO 32000-1, 12.8.1 defines /ByteRange as pairs of offsets and lengths into
// the file itself, so a pair naming more bytes than the file holds describes
// nothing readable. The four values are taken verbatim from the signature
// dictionary, and each length then sizes a make([]byte, n) inside
// [document.Document.ReadFileBytes]. Measured before this bound existed: a
// 609-byte file declaring /ByteRange [0 200000000 0 1] allocated 190 MB and
// returned no error, and both halves allocate, so naming the pair twice doubles
// it. The file size is the natural bound, not an arbitrary cap. Requiring each
// pair to fit also keeps offset+length from overflowing int64 in callers that
// add the two.
func byteRangeReadable(br [4]int64, size int64) bool {
	return byteRangePairReadable(br[0], br[1], size) &&
		byteRangePairReadable(br[2], br[3], size)
}

// byteRangePairReadable reports whether one offset and length pair lies inside
// a file of the given size. Testing the offset against the size before
// subtracting keeps size-offset from going negative, and refusing a negative
// length means no pair a caller adds can overflow int64.
func byteRangePairReadable(offset, length, size int64) bool {
	return offset >= 0 && length >= 0 && offset <= size && length <= size-offset
}
