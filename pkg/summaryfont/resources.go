package summaryfont

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"strconv"
	"sync"
	"time"
)

// Resources holds the static objects in our single-page Litho summaries.
// No request, job metadata, document ID or page contents are cached.
type Resources struct {
	objects [11][]byte
}

// Prepare runs the supplied internal PDF/A generator once on the printable
// alphabet. Summaries only emit these glyphs. An unfamiliar writer layout
// disables reuse and leaves per-document remediation available.
func Prepare(seed func(context.Context, string) []byte) func() *Resources {
	return sync.OnceValue(func() *Resources {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var alphabet bytes.Buffer
		for ch := byte(' '); ch <= '~'; ch++ {
			alphabet.WriteByte(ch)
		}
		return resourcesFromSeed(seed(ctx, alphabet.String()))
	})
}

// Read only the classic xref layout of our trusted, internally generated
// seed. Never search binary font data for object boundaries.
func resourcesFromSeed(seed []byte) *Resources {
	const marker = "\nstartxref\n"
	pos := bytes.LastIndex(seed, []byte(marker))
	if pos < 0 {
		return nil
	}
	offset, _, ok := bytes.Cut(seed[pos+len(marker):], []byte("\n"))
	end, err := strconv.Atoi(string(offset))
	if !ok || err != nil || end <= 0 || end >= pos {
		return nil
	}
	rows := bytes.SplitN(seed[end:pos], []byte("\n"), 14)
	if len(rows) != 14 || string(rows[0]) != "xref" || string(rows[1]) != "0 11" || !bytes.HasPrefix(rows[13], []byte("trailer\n")) {
		return nil
	}
	// These references and roles must match the objects emitted below.
	roles := [...]string{
		"", "/Type /Catalog", "/Type /Metadata", "/DestOutputProfile 4 0 R",
		"/N 3", "/Kids [6 0 R]", "/F1 8 0 R", "stream\n", "/FontDescriptor 9 0 R", "/FontFile2 10 0 R", "/Length1 ",
	}
	res := new(Resources)
	for i := len(roles) - 1; i > 0; i-- {
		off, state, found := bytes.Cut(rows[i+2], []byte(" "))
		start, parseErr := strconv.Atoi(string(off))
		if !found || string(bytes.TrimSpace(state)) != "00000 n" || parseErr != nil || start <= 0 || start >= end {
			return nil
		}
		obj := seed[start:end]
		if !bytes.HasPrefix(obj, []byte(fmt.Sprintf("%d 0 obj\n", i))) ||
			!bytes.HasSuffix(obj, []byte("\nendobj\n")) || !bytes.Contains(obj, []byte(roles[i])) {
			return nil
		}
		switch i {
		case 2, 6, 7: // Job metadata, page geometry and text are always rewritten.
		default:
			res.objects[i] = bytes.Clone(obj)
		}
		end = start
	}
	return res
}

// Render rebuilds the job-specific objects and xref. Callers must validate
// the serialized PDF/A before publishing it.
func (r *Resources) Render(content, xmp []byte, width, height float64, id string) []byte {
	if _, err := hex.DecodeString(id); err != nil || len(id) != 32 {
		return nil
	}
	var out bytes.Buffer
	var offsets [11]int
	out.WriteString("%PDF-1.7\n%\xe2\xe3\xcf\xd3\n")
	for i := 1; i < len(offsets); i++ {
		offsets[i] = out.Len()
		switch i {
		case 2:
			fmt.Fprintf(&out, "2 0 obj\n<< /Type /Metadata /Subtype /XML /Length %d >>\nstream\n%s\nendstream\nendobj\n", len(xmp), xmp)
		case 6:
			fmt.Fprintf(&out, "6 0 obj\n<< /Type /Page /Parent 5 0 R /MediaBox [0 0 %.2f %.2f] /Resources << /Font << /F1 8 0 R >> >> /Contents 7 0 R >>\nendobj\n", width, height)
		case 7:
			fmt.Fprintf(&out, "7 0 obj\n<< /Length %d >>\nstream\n%s\nendstream\nendobj\n", len(content), content)
		default:
			out.Write(r.objects[i])
		}
	}
	start := out.Len()
	out.WriteString("xref\n0 11\n0000000000 65535 f \n")
	for _, offset := range offsets[1:] {
		fmt.Fprintf(&out, "%010d 00000 n \n", offset)
	}
	fmt.Fprintf(&out, "trailer\n<< /Size 11 /Root 1 0 R /ID [<%s> <%s>] >>\nstartxref\n%d\n%%%%EOF\n", id, id, start)
	return out.Bytes()
}
