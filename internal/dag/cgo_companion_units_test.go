package dag

import (
	"bytes"
	"testing"

	"github.com/xgo-dev/llgo/internal/cgo"
)

func TestCompanionCUnitsEncodeDecode(t *testing.T) {
	t.Run("single_unit_raw_passthrough", func(t *testing.T) {
		rawC := []byte("static int f(void) { return 7; }\n")
		enc := encodeCompanionCUnits([]cgo.GeneratedFile{{Filename: "_llgo_cgo_preamble.c", Content: rawC}})
		if !bytes.Equal(enc, rawC) {
			t.Fatalf("single unit encoding changed raw C bytes: got %q, want %q", enc, rawC)
		}
		dec := decodeCompanionCUnits(enc)
		if len(dec) != 1 || dec[0].Filename != "cgo_preamble.c" || !bytes.Equal(dec[0].Content, rawC) {
			t.Fatalf("single unit decode mismatch: %+v", dec)
		}
	})

	t.Run("multi_unit_round_trip", func(t *testing.T) {
		in := []cgo.GeneratedFile{
			{Filename: "_llgo_cgo_preamble_0.c", Content: []byte("static int foo(void) { return 1; }\n")},
			{Filename: "_llgo_cgo_preamble_1.c", Content: []byte("static int foo(void) { return 2; }\n")},
		}
		enc := encodeCompanionCUnits(in)
		if !bytes.HasPrefix(enc, []byte(multiCompanionCMagic)) {
			t.Fatalf("expected multi-unit magic prefix, got %q", enc)
		}
		dec := decodeCompanionCUnits(enc)
		if len(dec) != len(in) {
			t.Fatalf("decoded %d units, want %d", len(dec), len(in))
		}
		for i := range in {
			if dec[i].Filename != in[i].Filename || !bytes.Equal(dec[i].Content, in[i].Content) {
				t.Fatalf("unit[%d] mismatch: got %+v, want %+v", i, dec[i], in[i])
			}
		}
	})
}
