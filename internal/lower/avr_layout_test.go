package lower_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/goir"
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

func TestAVRHostLayoutPtrStructVsGoPtrStruct(t *testing.T) {
	spec, err := target.Resolve("", "", "atmega328p")
	if err != nil {
		t.Fatalf("target.Resolve atmega328p: %v", err)
	}
	pkg := goir.NewPackage("main", 4, 2)
	tI8 := pkg.AddBasicType(goir.TypeInt8)
	tI16 := pkg.AddBasicType(goir.TypeInt16)
	tPtrI16 := pkg.AddPointerType(tI16)
	tHostMarker := pkg.AddStructType("structs.HostLayout", nil)

	// HostLayout C struct { char tag; int *p; } -> size 3, align 1, p at offset 1 (2B ptr).
	tHostPtrS := pkg.AddHostStructType("main.HostPtrS", 3, 1, []goir.FieldDesc{
		{Name: "_", TypeID: tHostMarker, Offset: 0},
		{Name: "tag", TypeID: tI8, Offset: 0},
		{Name: "p", TypeID: tPtrI16, Offset: 1},
	})
	// Ordinary Go struct { tag int8; p *int16 } -> size 8, align 4, p at offset 4 (4B word-aligned).
	tGoPtrS := pkg.AddStructType("main.GoPtrS", []goir.FieldDesc{
		{Name: "tag", TypeID: tI8},
		{Name: "p", TypeID: tPtrI16},
	})

	sig := pkg.AddFuncType([]goir.TypeID{pkg.AddPointerType(tHostPtrS)}, []goir.TypeID{tPtrI16}, directive.CallConvGo, false)
	fb := pkg.NewFuncBuilder("main.readHostPtr", sig)
	b0 := fb.NewBlock()
	fAddr := b0.AddOp(goir.OpFieldAddr, pkg.AddPointerType(tPtrI16), 0, 2, 0, 0, fb.Param(0))
	loaded, _ := b0.AddMemOp(goir.OpLoad, fb.InitMem(), 0, 0, 0, []goir.TypeID{tPtrI16}, fAddr.ID())
	b0.Set(goir.Ret(loaded[0].ID()))
	pkg.AddFunc(fb)

	pkg.Freeze()
	cgu, err := lower.Run(pkg, nil, lower.Options{Target: spec})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	checkCGU := lir.NewCGU("check", 2)
	tm := typelayout.NewMapper(pkg, checkCGU, spec)
	hostPhysID, err := tm.LowerMemType(tHostPtrS)
	if err != nil {
		t.Fatalf("LowerMemType(HostPtrS): %v", err)
	}
	hostPhys := checkCGU.Type(hostPhysID)
	if hostPhys.Size() != 3 || hostPhys.Align() != 1 {
		t.Fatalf("AVR HostPtrS physical size/align = %d/%d, want 3/1", hostPhys.Size(), hostPhys.Align())
	}
	goPhysID, err := tm.LowerMemType(tGoPtrS)
	if err != nil {
		t.Fatalf("LowerMemType(GoPtrS): %v", err)
	}
	goPhys := checkCGU.Type(goPhysID)
	if goPhys.Size() != 8 || goPhys.Align() != 4 {
		t.Fatalf("AVR GoPtrS physical size/align = %d/%d, want 8/4", goPhys.Size(), goPhys.Align())
	}

	// Verify GC word visitor finds GoPtrS.p at exact word index 1 and does not alias word 0 on HostPtrS.
	var goWords []int64
	goir.VisitPtrWords(pkg.Type(tGoPtrS), 0, 4, func(w int64) { goWords = append(goWords, w) })
	if len(goWords) != 1 || goWords[0] != 1 {
		t.Fatalf("VisitPtrWords(GoPtrS) = %v, want [1]", goWords)
	}

	// Verify load of offset-1 pointer field emits align 1 (never UB align 4) on AVR,
	// and rtti.hash.main.HostPtrS hashes exact 2 bytes (not OOB memhash32).
	ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec})
	if err != nil {
		t.Fatalf("llvm.EmitIR: %v", err)
	}
	if !strings.Contains(ir, "load ptr, ptr") || !strings.Contains(ir, ", align 1") {
		t.Fatalf("expected align 1 load of AVR HostLayout pointer field:\n%s", ir)
	}
	for _, line := range strings.Split(ir, "\n") {
		if strings.Contains(line, "load ptr,") && strings.Contains(line, "align 4") {
			t.Fatalf("AVR load must not emit UB align 4 on pointer field: %s", line)
		}
	}
	hashStart := strings.Index(ir, `define linkonce_odr hidden i32 @"rtti.hash.main.HostPtrS`)
	if hashStart < 0 {
		t.Fatalf("missing rtti.hash.main.HostPtrS in IR:\n%s", ir)
	}
	hashEnd := strings.Index(ir[hashStart:], "\n}\n")
	hashBody := ir[hashStart : hashStart+hashEnd]
	if !strings.Contains(hashBody, `call i32 @"runtime.memhash"(ptr %v6, i32 %v5, i32 2)`) || strings.Contains(hashBody, "memhash32") {
		t.Fatalf("rtti.hash.main.HostPtrS must hash 2-byte pointer (not 4-byte memhash32):\n%s", hashBody)
	}
}
