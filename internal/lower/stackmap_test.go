package lower_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/target"
)

func buildStackMapPkg(flag goir.ValueFlags, wordSize, addrSize int64) *goir.Package {
	p := goir.NewPackage("example.com/smap", wordSize, addrSize)
	i64 := p.AddBasicType(goir.TypeInt64)
	ptrI64 := p.AddPointerType(i64)
	mapT := p.AddMapType(i64, ptrI64)

	sig := p.AddFuncType([]goir.TypeID{i64, ptrI64}, []goir.TypeID{ptrI64}, directive.CallConvGo, false)
	fb := p.NewFuncBuilder("example.com/smap.UseLocalMap", sig)
	b0 := fb.NewBlock()
	c4 := b0.AddConstInt(i64, 4)
	mRes, m1 := b0.AddMemOp(goir.OpMapMake, fb.InitMem(), 0, 0, mapT, []goir.TypeID{mapT}, c4.ID())
	mRes[0].Arg(0).AddFlags(flag)
	_, m2 := b0.AddMemOp(goir.OpMapAssign, m1.ID(), 0, 0, mapT, nil, mRes[0].ID(), fb.Param(0), fb.Param(1))
	lRes, _ := b0.AddMemOp(goir.OpMapLookup, m2.ID(), 0, 0, mapT, []goir.TypeID{ptrI64}, mRes[0].ID(), fb.Param(0))
	b0.Set(goir.Ret(lRes[0].ID()))
	_ = p.AddFunc(fb)
	p.Freeze()
	return p
}

func TestLowerFlagStackMapNativeAndWasm(t *testing.T) {
	// 1. Native 64-bit with FlagStackMap: stack slot + memset + non-null arg 2 + stackmap_hdr RTTI + gcPushN.
	p64 := buildStackMapPkg(goir.FlagStackMap, 8, 8)
	spec64, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatalf("target.Resolve darwin/arm64: %v", err)
	}
	cgu64, err := lower.Run(p64, nil, lower.Options{
		Target: spec64,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run 64-bit FlagStackMap: %v", err)
	}
	if err := cgu64.Verify(); err != nil {
		t.Fatalf("cgu64.Verify: %v", err)
	}
	gcDataG := findGlobal(cgu64, "rtti.llgo.stackmap_hdr.gcdata")
	if gcDataG == nil || len(gcDataG.Data) != 1 || gcDataG.Data[0] != 0x04 {
		t.Fatalf("expected rtti.llgo.stackmap_hdr.gcdata = [0x04], got %+v", gcDataG)
	}
	hdrG := findGlobal(cgu64, "rtti.llgo.stackmap_hdr")
	if hdrG == nil || len(hdrG.Data) != 48 || len(hdrG.Relocs) != 1 || hdrG.Relocs[0].Offset != 32 {
		t.Fatalf("unexpected rtti.llgo.stackmap_hdr: %+v", hdrG)
	}

	var fn64 *lir.Func
	for _, f := range cgu64.Funcs {
		if f.Spec.Sym == "example.com/smap.UseLocalMap" {
			fn64 = f
			break
		}
	}
	if fn64 == nil {
		t.Fatal("missing UseLocalMap in cgu64")
	}
	sawStackArg := false
	for bi := range fn64.NumBlocks() {
		b := fn64.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op == lir.OpCall && v.AuxSym == "runtime.makemap" && v.NumArgs() == 3 {
				arg2 := fn64.Value(v.ArgID(2))
				if arg2.Op == lir.OpStackAlloc && arg2.AuxInt == 64 {
					sawStackArg = true
				}
			}
		}
	}
	if !sawStackArg {
		t.Fatal("expected runtime.makemap arg 2 to be 64B OpStackAlloc under FlagStackMap")
	}
	if countCallSym(fn64, "runtime.gcPushN") == 0 {
		t.Fatal("expected runtime.gcPushN to root stackmap header ShadowFrame.Ranges across mapassign safepoint")
	}

	// 2. Wasm target with FlagStackMap: skips stack maps.Map header and passes null.
	specWasm, err := target.Resolve("wasip1", "wasm", "")
	if err != nil {
		t.Fatalf("target.Resolve wasip1/wasm: %v", err)
	}
	pWasm := buildStackMapPkg(goir.FlagStackMap, specWasm.WordSize(), specWasm.PtrSize())
	cguWasm, err := lower.Run(pWasm, nil, lower.Options{
		Target: specWasm,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run wasm FlagStackMap: %v", err)
	}
	if err := cguWasm.Verify(); err != nil {
		t.Fatalf("cguWasm.Verify: %v", err)
	}
	if findGlobal(cguWasm, "rtti.llgo.stackmap_hdr") != nil {
		t.Fatal("wasm freestanding target must not emit rtti.llgo.stackmap_hdr")
	}

	// 3. Heap map (no FlagStackMap): passes OpConstNull and does not emit stackmap_hdr RTTI.
	pHeap := buildStackMapPkg(0, 8, 8)
	cguHeap, err := lower.Run(pHeap, nil, lower.Options{
		Target: spec64,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run heap map: %v", err)
	}
	if findGlobal(cguHeap, "rtti.llgo.stackmap_hdr") != nil {
		t.Fatal("heap map without FlagStackMap must not emit rtti.llgo.stackmap_hdr")
	}
}
