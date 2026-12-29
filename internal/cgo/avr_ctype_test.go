package cgo_test

import (
	"context"
	gotypes "go/types"
	"slices"
	"testing"

	"github.com/xgo-dev/llgo/internal/cgo"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types"
)

type captureProbeRunner struct {
	gotArgs []string
}

func (r *captureProbeRunner) Run(_ context.Context, _ string, _ []string, _ string, args ...string) ([]byte, []byte, error) {
	r.gotArgs = append([]string(nil), args...)
	return nil, nil, nil
}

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

	// Verify C `struct { char tag; int *p; }` represented with structs.HostLayout
	// has native AVR pointer width=2 and alignment=1 (offset 1, size 3, align 1),
	// matching Clang `--target=avr -mmcu=atmega328p`, while an ordinary Go struct
	// keeps 4-byte word-aligned pointer storage (offset 4, size 8, align 4).
	structsPkg := gotypes.NewPackage("structs", "structs")
	hlName := gotypes.NewTypeName(0, structsPkg, "HostLayout", nil)
	hlType := gotypes.NewNamed(hlName, gotypes.NewStruct(nil, nil), nil)
	ptrInt16 := gotypes.NewPointer(gotypes.Typ[gotypes.Int16])

	hostFields := []*gotypes.Var{
		gotypes.NewField(0, nil, "_", hlType, false),
		gotypes.NewField(0, nil, "tag", gotypes.Typ[gotypes.Int8], false),
		gotypes.NewField(0, nil, "p", ptrInt16, false),
	}
	hostStruct := gotypes.NewStruct(hostFields, nil)
	hostOffs := sizes.Offsetsof(hostFields)
	if hostOffs[1] != 0 || hostOffs[2] != 1 {
		t.Errorf("AVR HostLayout struct{tag int8; p *int16} offsets = %v, want [0 0 1]", hostOffs)
	}
	if sz := sizes.Sizeof(hostStruct); sz != 3 {
		t.Errorf("AVR HostLayout struct{tag int8; p *int16} sizeof = %d, want 3", sz)
	}
	if al := sizes.Alignof(hostStruct); al != 1 {
		t.Errorf("AVR HostLayout struct{tag int8; p *int16} alignof = %d, want 1", al)
	}

	goFields := []*gotypes.Var{
		gotypes.NewField(0, nil, "tag", gotypes.Typ[gotypes.Int8], false),
		gotypes.NewField(0, nil, "p", ptrInt16, false),
	}
	goStruct := gotypes.NewStruct(goFields, nil)
	goOffs := sizes.Offsetsof(goFields)
	if goOffs[0] != 0 || goOffs[1] != 4 {
		t.Errorf("AVR ordinary Go struct{tag int8; p *int16} offsets = %v, want [0 4]", goOffs)
	}
	if sz := sizes.Sizeof(goStruct); sz != 8 || sizes.Alignof(goStruct) != 4 {
		t.Errorf("AVR ordinary Go struct{tag int8; p *int16} size/align = %d/%d, want 8/4",
			sizes.Sizeof(goStruct), sizes.Alignof(goStruct))
	}

	// Verify ClangHeaderProbe passes --target=avr, -mmcu=atmega328p, and -ffreestanding.
	rec := &captureProbeRunner{}
	probe := &cgo.ClangHeaderProbe{Runner: rec}
	if _, err := probe.Probe(context.Background(), cgo.HeaderProbeRequest{
		Target:   spec,
		Includes: []string{"<stdint.h>"},
	}); err != nil {
		t.Fatalf("ClangHeaderProbe.Probe(atmega328p): %v", err)
	}
	for _, wantFlag := range []string{"--target=avr", "-mmcu=atmega328p", "-ffreestanding"} {
		if !slices.Contains(rec.gotArgs, wantFlag) {
			t.Errorf("ClangHeaderProbe(atmega328p) args %v missing %q", rec.gotArgs, wantFlag)
		}
	}
}
