package pdfua

import (
	"bytes"
	"math"
	"testing"
	"time"
)

func TestUnverifiableSourceSpan(t *testing.T) {
	doc := untaggedMinimalPDF()
	base, err := AnalyzeDeterministicHeuristic(t.Context(), doc, AnalysisOptions{}, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	control, err := MergeR38Enrichment(base, &R38Enrichment{})
	if err != nil {
		t.Fatal(err)
	}
	span := SourceSpan{Page: 1, ByteOffset: len(doc) + 100, ByteLength: 5, CharStart: len(doc) + 100, CharEnd: len(doc) + 105, ObjectRef: "99 0 R", TagPath: "/Document", Excerpt: "other"}
	merged, err := MergeR38Enrichment(base, &R38Enrichment{AdditionalFindings: []AccessibilityFinding{{RuleID: "extra-review-rule", SourceSpan: span, Confidence: 0.9}}})
	if err != nil {
		t.Fatal(err)
	}
	if merged.Calibration.GroundedSpanCount > control.Calibration.GroundedSpanCount {
		t.Fatalf("PDF size %d, claimed offset %d, grounded count with empty enrichment %d, with invalid reference %d", len(doc), span.ByteOffset, control.Calibration.GroundedSpanCount, merged.Calibration.GroundedSpanCount)
	}

	if control.Calibration.GroundedSpanCount != base.Calibration.GroundedSpanCount {
		t.Fatal("empty response changed the evidence count")
	}
	off := bytes.Index(doc, []byte("/Catalog"))
	if off < 0 {
		t.Fatal("missing catalog fixture")
	}
	valid := SourceSpan{Page: 1, ByteOffset: off, ByteLength: 8, Excerpt: "/Catalog", ObjectRef: findEnclosingObjectRef(doc, off), TagPath: "/Document"}
	wrongText, wrongObject, tooLong, wrongPage := valid, valid, valid, valid
	wrongText.Excerpt = "/Unrelated"
	wrongObject.ObjectRef = "999 0 obj"
	tooLong.ByteLength = math.MaxInt
	wrongPage.Page = base.PageCount + 1
	for i, ref := range []SourceSpan{valid, span, wrongText, wrongObject, tooLong, wrongPage} {
		result, err := mergeR38Enrichment(base, &R38Enrichment{AdditionalFindings: []AccessibilityFinding{{RuleID: "provider-rule", SourceSpan: ref, Confidence: 0.9}}}, doc)
		if err != nil {
			t.Fatal(err)
		}
		want := 0
		if i == 0 {
			want = 1
		}
		if result.Calibration.GroundedSpanCount != base.Calibration.GroundedSpanCount+want || len(result.Findings) != len(base.Findings)+want {
			t.Fatalf("case %d incorrectly classified %v", i, ref)
		}
	}
}
