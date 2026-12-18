// Package summaryfont supplies the single Helvetica face used by degraded PDF summaries.
package summaryfont

import (
	"context"
	"os"
	"sync"

	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/pdf"
)

// Option supplies the summary's metric-compatible font without an unbounded
// directory scan on the first degraded request. Other layouts retain the
// normal system resolver. User-provided documents use their own resolver.
func Option() pdf.RemediateOption {
	return load()
}

var load = sync.OnceValue(func() pdf.RemediateOption {
	data, err := os.ReadFile("/usr/share/fonts/truetype/liberation2/LiberationSans-Regular.ttf")
	if err != nil {
		data, err = os.ReadFile("/usr/share/fonts/truetype/liberation/LiberationSans-Regular.ttf")
	}
	if err != nil || len(data) == 0 {
		return pdf.WithSystemFonts()
	}
	return pdf.WithFontProvider(helvetica(data))
})

func helvetica(data []byte) pdf.FontProviderFunc {
	return func(ctx context.Context, req pdf.FontRequest) ([]byte, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if req.BaseFont != "Helvetica" {
			return nil, nil
		}
		// The program remains read-only and is shared by concurrent remediations.
		return data, nil
	}
}
