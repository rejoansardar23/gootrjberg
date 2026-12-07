package content

import (
	"context"
	"errors"
	"testing"

	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/core/ast"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/internal/core/parser"
)

// TestFormatViolationPlacement pins where [ParseStreamDataForCompliance]
// places each violation: on the operation whose operands hold it, at the
// operand holding it, with no operator for the operands none follows.
func TestFormatViolationPlacement(t *testing.T) {
	t.Parallel()

	type want struct {
		operator string
		operand  string // the operand's Go type, "" for none
		last     bool
	}
	for _, tc := range []struct {
		name    string
		content string
		want    []want
	}{
		{"the string Tj shows", "<414> Tj", []want{{"Tj", "ast.PdfString", true}}},
		{"an operand before the last", "<414> 5 Tj", []want{{"Tj", "ast.PdfString", false}}},
		{"inside a TJ array", "[(a) <4G>] TJ", []want{{"TJ", "ast.PdfArray", true}}},
		{"inside a property list", "/Span << /ActualText <414> >> BDC EMC", []want{{"BDC", "ast.PdfDict", true}}},
		{
			"inside an inline image dictionary", "BI /W 1 /H 1 /BPC 8 /CS /G /F <414> ID \x80 EI",
			[]want{{"BI", "ast.PdfDict", true}},
		},
		{"an operand an inline image drops", "<414> BI /W 1 /H 1 /BPC 8 /CS /G ID \x80 EI", []want{{"BI", "", false}}},
		{"operands no operator follows", "0 0 m <414>", []want{{"", "", false}}},
		{"one per operation", "<414> zz <434> Tj", []want{{"zz", "ast.PdfString", true}, {"Tj", "ast.PdfString", true}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, _, violations, err := ParseStreamDataForCompliance(context.Background(), []byte(tc.content))
			if err != nil {
				t.Fatalf("ParseStreamDataForCompliance: %v", err)
			}
			if len(violations) != len(tc.want) {
				t.Fatalf("got %d violations, want %d: %v", len(violations), len(tc.want), violations)
			}
			for i, v := range violations {
				if !errors.Is(v.Err, parser.ErrHexStringOddDigits) && !errors.Is(v.Err, parser.ErrHexStringInvalidChar) {
					t.Errorf("violation %d is %v, want a hex string violation", i, v.Err)
				}
				operand := ""
				switch v.Operand.(type) {
				case ast.PdfString:
					operand = "ast.PdfString"
				case ast.PdfArray:
					operand = "ast.PdfArray"
				case ast.PdfDict:
					operand = "ast.PdfDict"
				case nil:
				default:
					operand = "other"
				}
				got := want{v.Operator, operand, v.Last}
				if got != tc.want[i] {
					t.Errorf("violation %d placed at %+v, want %+v", i, got, tc.want[i])
				}
			}
		})
	}
}

// TestFormatViolationEntryKey pins that a violation placed on an operand
// dictionary names the entry whose value is the string holding it, and names
// none when the string lies deeper in the dictionary or the operand is no
// dictionary.
func TestFormatViolationEntryKey(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		content string
		want    ast.PdfName
	}{
		{"/Span << /ActualText <414> >> BDC EMC", "ActualText"},
		{"/Span << /Lang <4G> >> DP", "Lang"},
		{"/Span << /X << /ActualText <414> >> >> BDC EMC", ""},
		{"/Span << /X [<414>] >> BDC EMC", ""},
		{"BI /W 1 /H 1 /BPC 8 /CS /G /F <414> ID \x80 EI", "F"},
		{"<414> Tj", ""},
		{"[<414>] TJ", ""},
	} {
		t.Run(tc.content, func(t *testing.T) {
			t.Parallel()
			_, _, violations, err := ParseStreamDataForCompliance(context.Background(), []byte(tc.content))
			if err != nil {
				t.Fatalf("ParseStreamDataForCompliance: %v", err)
			}
			if len(violations) != 1 {
				t.Fatalf("got %d violations, want 1: %v", len(violations), violations)
			}
			if got := violations[0].Key; got != tc.want {
				t.Errorf("Key = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestComplianceReadingRecordsNoExponent pins that
// [ParseStreamDataForCompliance] records no [parser.ErrNumberExponent],
// wherever the number stands. It reads the stream as veraPDF does
// ([lexer.Lexer.WithVeraPDFTokens]), which ends a number at the exponent
// letter, so "1.5e1 w" is 1.5, the operator e ISO 32000-1 does not define, 1
// and w. The undefined-operator rule of ISO 19005 states the exponent from the
// operators, and no check of the compliance engine reads it from the format
// violations.
func TestComplianceReadingRecordsNoExponent(t *testing.T) {
	t.Parallel()
	for _, content := range []string{
		"1.5e1 w",
		"1e1 w",
		"-1.5E-1 w",
		"+2e+1 0 m",
		"1e999 w",
		"[2.5e1 3] 0 d",
		"/P << /MCID 1.5e1 >> BDC EMC",
		"BI /W 1 /H 1 /BPC 8 /CS /G /Foo 1.5e1 ID \x80 EI",
	} {
		t.Run(content, func(t *testing.T) {
			t.Parallel()
			ops, _, violations, err := ParseStreamDataForCompliance(context.Background(), []byte(content))
			if err != nil {
				t.Fatalf("ParseStreamDataForCompliance: %v", err)
			}
			for _, v := range violations {
				if errors.Is(v.Err, parser.ErrNumberExponent) {
					t.Errorf("recorded %q", v.Err)
				}
			}
			if content == "1.5e1 w" && (len(ops) != 2 || ops[0].Operator != "e" || ops[1].Operator != "w") {
				t.Errorf("operations = %v, want the undefined e, then w", ops)
			}
		})
	}
}
