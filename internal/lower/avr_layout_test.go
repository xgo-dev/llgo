package lower_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/lower/typelayout"
	"github.com/xgo-dev/llgo/target"
)

func TestAVRLowerAndEmitIRWord4Addr2(t *testing.T) {
	spec, err := target.Resolve("", "", "atmega328p")
	if err != nil {
		t.Fatalf("target.Resolve atmega328p: %v", err)
	}
	if spec.PtrSize() != 2 || spec.WordSize() != 4 || spec.Info().I64Align != 1 {
		t.Fatalf("atmega328p ABI = ptr:%d word:%d i64Align:%d, want 2/4/1",
			spec.PtrSize(), spec.WordSize(), spec.Info().I64Align)
	}

	const src = `package main

import "unsafe"

const bigInt int = 65536

var (
	_ [4]byte  = [unsafe.Sizeof(int(0))]byte{}
	_ [4]byte  = [unsafe.Sizeof(uint(0))]byte{}
	_ [4]byte  = [unsafe.Sizeof(uintptr(0))]byte{}
	_ [4]byte  = [unsafe.Sizeof((*int)(nil))]byte{}
	_ [8]byte  = [unsafe.Sizeof("")]byte{}
	_ [12]byte = [unsafe.Sizeof([]int(nil))]byte{}
	_ [8]byte  = [unsafe.Sizeof(any(nil))]byte{}
)

func id(x int) int { return x }

func entry(xs []int, p *int, fn func(int) int) int {
	u := uintptr(unsafe.Pointer(p))
	q := (*int)(unsafe.Pointer(u))
	var box any = q
	_ = box
	s := "avr"
	return fn(bigInt + len(s) + len(xs) + cap(xs))
}

func indirect(xs []int, p *int) int {
	return entry(xs, p, id)
}
`
	pkg := buildGoIRFromSourceForLower(t, "main", src, spec)
	if pkg.WordSize() != 4 || pkg.AddrSize() != 2 {
		t.Fatalf("GoIR pkg WordSize=%d AddrSize=%d, want 4/2", pkg.WordSize(), pkg.AddrSize())
	}

	cgu, err := lower.Run(pkg, nil, lower.Options{Target: spec})
	if err != nil {
		t.Fatalf("lower.Run AVR: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify AVR: %v", err)
	}

	// Verify typelayout header shapes for AVR (ws=4, as=2, i64Align=1).
	checkCGU := lir.NewCGU("check", 2)
	tm := typelayout.NewMapper(pkg, checkCGU, spec)
	if tm.StrLenFieldIdx != 2 || tm.SliceLenFieldIdx != 2 || tm.SliceCapFieldIdx != 3 || tm.IfaceDataFieldIdx != 2 {
		t.Fatalf("unexpected AVR header field indices: strLen=%d sliceLen=%d sliceCap=%d ifaceData=%d",
			tm.StrLenFieldIdx, tm.SliceLenFieldIdx, tm.SliceCapFieldIdx, tm.IfaceDataFieldIdx)
	}
	if sz := checkCGU.Type(tm.GoPtrMemT).Size(); sz != 4 {
		t.Fatalf("GoPtrMemT size = %d, want 4", sz)
	}
	if sz := checkCGU.Type(tm.StrHdrT).Size(); sz != 8 {
		t.Fatalf("StrHdrT size = %d, want 8", sz)
	}
	if sz := checkCGU.Type(tm.SliceHdrT).Size(); sz != 12 {
		t.Fatalf("SliceHdrT size = %d, want 12", sz)
	}
	if sz := checkCGU.Type(tm.IfaceHdrT).Size(); sz != 8 {
		t.Fatalf("IfaceHdrT size = %d, want 8", sz)
	}

	ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec})
	if err != nil {
		t.Fatalf("llvm.EmitIR AVR: %v", err)
	}
	for _, want := range []string{
		`target datalayout = "e-P1-p:16:8-i8:8-i16:8-i32:8-i64:8-f32:8-f64:8-n8:16-a:8"`,
		`target triple = "avr"`,
		"addrspacecast (ptr addrspace(1)",
		"call addrspace(1)",
		"ptrtoint ptr",
		"to i16",
		"trunc i32",
		"inttoptr i16",
	} {
		if !strings.Contains(ir, want) {
			t.Errorf("AVR LLVM IR missing %q", want)
		}
	}
}
