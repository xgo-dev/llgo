package cgo_test

import (
	gotypes "go/types"
	"testing"

	"github.com/xgo-dev/llgo/internal/cgo"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types"
)

func TestAVRPrimitiveAndStructOffsets(t *testing.T) {
	spec, err := target.Resolve("", "", "atmega328p")
	if err != nil {
		t.Fatalf("target.Resolve(atmega328p): %v", err)
	}
	if dm := cgo.DataModelForTarget(spec); dm != cgo.DataModelLP32 {
		t.Fatalf("DataModelForTarget(atmega328p) = %v, want LP32", dm)
	}

	cases := []struct {
		cName string
		want  string
	}{
		{"int", "int16"},
		{"uint", "uint16"},
		{"long", "int32"},
		{"ulong", "uint32"},
		{"size_t", "uint16"},
		{"ptrdiff_t", "int16"},
		{"intptr_t", "int16"},
		{"uintptr_t", "uint16"},
		{"double", "float32"},
		{"complexdouble", "complex64"},
		{"wchar_t", "int16"},
	}
	for _, tc := range cases {
		got, ok := cgo.PrimitiveGoType(tc.cName, spec)
		if !ok || got != tc.want {
			t.Errorf("PrimitiveGoType(%q, atmega328p) = (%q, %v), want (%q, true)", tc.cName, got, ok, tc.want)
		}
	}

	// Verify generated C struct field offsets on AVR (I64Align=1, int=2B,
	// uintptr_t=2B, double=4B) match Clang AVR layout: {u8@0, u16@1, f32@3} = 7B.
	sizes := types.SizesFor(spec)
	fields := []*gotypes.Var{
		gotypes.NewField(0, nil, "tag", gotypes.Typ[gotypes.Uint8], false),
		gotypes.NewField(0, nil, "ptrVal", gotypes.Typ[gotypes.Uint16], false),
		gotypes.NewField(0, nil, "dblVal", gotypes.Typ[gotypes.Float32], false),
	}
	offs := sizes.Offsetsof(fields)
	wantOffs := []int64{0, 1, 3}
	for i, w := range wantOffs {
		if offs[i] != w {
			t.Errorf("AVR C struct field[%d] offset = %d, want %d", i, offs[i], w)
		}
	}
	st := gotypes.NewStruct(fields, nil)
	if sz := sizes.Sizeof(st); sz != 7 {
		t.Errorf("AVR C struct sizeof = %d, want 7", sz)
	}
}
