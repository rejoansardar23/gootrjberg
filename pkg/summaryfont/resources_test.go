package summaryfont

import (
	"bytes"
	"context"
	"strconv"
	"testing"
)

func TestUnsupportedSeedDisablesReuse(t *testing.T) {
	var calls int
	prepare := Prepare(func(_ context.Context, alphabet string) []byte {
		calls++
		for i := 0; i < 95; i++ {
			if alphabet[i] != byte(32+i) {
				t.Fatal("missing printable glyph")
			}
		}
		return []byte("unexpected format")
	})
	if prepare() != nil || prepare() != nil || calls != 1 {
		t.Fatal("unusable seed must disable reuse")
	}
	for _, test := range []string{"0", "1024", "-3", "not-a-number", "1"} {
		if resourcesFromSeed([]byte("%PDF\nxref\nstartxref\n"+test+"\n%%EOF")) != nil {
			t.Fatalf("accepted malformed xref %q", test)
		}
	}
}

func TestRejectChangedStaticObjectAndInvalidIdentifier(t *testing.T) {
	res := new(Resources)
	for i, role := range map[int]string{1: "/Type /Catalog", 3: "/DestOutputProfile 4 0 R", 4: "/N 3", 5: "/Kids [6 0 R]", 8: "/FontDescriptor 9 0 R", 9: "/FontFile2 10 0 R", 10: "/Length1 100"} {
		res.objects[i] = []byte(strconv.Itoa(i) + " 0 obj\n<< " + role + " >>\nendobj\n")
	}
	if res.Render(nil, nil, 1, 1, "bad") != nil {
		t.Fatal("accepted an unsafe trailer identifier")
	}
	seed := res.Render([]byte("job content"), []byte("metadata"), 612, 792, "00112233445566778899aabbccddeeff")
	if got := resourcesFromSeed(seed); got == nil || got.objects[2] != nil || got.objects[6] != nil || got.objects[7] != nil {
		t.Fatal("wrong resources retained")
	}
	for _, pair := range [][2]string{{"/FontFile2 10", "/FontFile2 11"}, {"00000 n", "00000 f"}, {"10 0 obj", "11 0 obj"}, {"xref\n0 11", "xref\n0 10"}} {
		if resourcesFromSeed(bytes.ReplaceAll(seed, []byte(pair[0]), []byte(pair[1]))) != nil {
			t.Fatalf("accepted change to %s", pair[0])
		}
	}
}
