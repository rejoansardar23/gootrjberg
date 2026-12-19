package summaryfont

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/pdf"
)

func TestSummaryFontScope(t *testing.T) {
	program := []byte("known fixture")
	provide := helvetica(program)
	req := pdf.FontRequest{BaseFont: "Helvetica"}
	if got, err := provide(t.Context(), req); err != nil || !bytes.Equal(got, program) {
		t.Fatalf("Helvetica match returned %d bytes: %v", len(got), err)
	}
	if got, err := provide(t.Context(), pdf.FontRequest{BaseFont: "Helvetica-Bold"}); err != nil || got != nil {
		t.Fatalf("unexpected face substitution: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got, err := provide(ctx, req); !errors.Is(err, context.Canceled) || got != nil {
		t.Fatalf("ignored cancellation: %v", err)
	}
}
