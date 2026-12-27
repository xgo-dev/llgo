package lower_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/lower/reflectdata"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

func buildStackMapPkg(flag goir.ValueFlags, wordSize, addrSize int64, ptrVal bool) *goir.Package {
	p := goir.NewPackage("example.com/smap", wordSize, addrSize)
	keyT := p.AddBasicType(goir.TypeInt64)
	if wordSize == 4 {
		keyT = p.AddBasicType(goir.TypeInt32)
	}
	valT := keyT
	if ptrVal {
		valT = p.AddPointerType(keyT)
	}
	mapT := p.AddMapType(keyT, valT)

	sig := p.AddFuncType([]goir.TypeID{keyT, valT}, []goir.TypeID{valT}, directive.CallConvGo, false)
	fb := p.NewFuncBuilder("example.com/smap.UseLocalMap", sig)
	b0 := fb.NewBlock()
	c4 := b0.AddConstInt(keyT, 4)
	mRes, m1 := b0.AddMemOp(goir.OpMapMake, fb.InitMem(), 0, 0, mapT, []goir.TypeID{mapT}, c4.ID())
	mRes[0].Arg(0).AddFlags(flag)
	_, m2 := b0.AddMemOp(goir.OpMapAssign, m1.ID(), 0, 0, mapT, nil, mRes[0].ID(), fb.Param(0), fb.Param(1))
	lRes, _ := b0.AddMemOp(goir.OpMapLookup, m2.ID(), 0, 0, mapT, []goir.TypeID{valT}, mRes[0].ID(), fb.Param(0))
	b0.Set(goir.Ret(lRes[0].ID()))
	_ = p.AddFunc(fb)
	p.Freeze()
	return p
}

func collectShadowRangeRTTIs(fn *lir.Func) []string {
	var out []string
	for bi := range fn.NumBlocks() {
		b := fn.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op == lir.OpStore && v.NumArgs() == 2 {
				dst := fn.Value(v.ArgID(0))
				src := fn.Value(v.ArgID(1))
				if dst.Op == lir.OpFieldPtr && dst.AuxSym == "shadow.range.rtti" && src.Op == lir.OpSymAddr {
					out = append(out, src.AuxSym)
				}
			}
		}
	}
	return out
}

func TestLowerFlagStackMapNativeAndWasm(t *testing.T) {
	// 1. Native 64-bit & 32-bit with FlagStackMap: combined header + 8-slot inline
	//    group OpStackAlloc, ctrlEmpty (0x8080808080808080) init, m.dirPtr store,
	//    header + group ShadowFrame.Ranges rooting, and clean LLVM IR emission.
	for _, tc := range []struct {
		goos, goarch string
		wantTotalSz  int64
		wantHdrOff   int64
		wantGroupOff int64
		wantMaskByte byte
		wantABISize  int
		wantGCOff    int64
	}{
		{"darwin", "arm64", 48 + 136, 16, 48, 0x04, 48, 32},
		{"linux", "amd64", 48 + 136, 16, 48, 0x04, 48, 32},
		{"linux", "386", 32 + 72, 12, 32, 0x08, 32, 20},
		{"linux", "arm", 32 + 72, 12, 32, 0x08, 32, 20},
	} {
		t.Run(tc.goos+"_"+tc.goarch+"_ptrVal", func(t *testing.T) {
			spec, err := target.Resolve(tc.goos, tc.goarch, "")
			if err != nil {
				t.Fatalf("target.Resolve: %v", err)
			}
			pkg := buildStackMapPkg(goir.FlagStackMap, spec.WordSize(), spec.PtrSize(), true)
			cgu, err := lower.Run(pkg, nil, lower.Options{
				Target: spec,
				GCCaps: gc.ProfilePrecise.Caps(),
			})
			if err != nil {
				t.Fatalf("lower.Run: %v", err)
			}
			if err := cgu.Verify(); err != nil {
				t.Fatalf("cgu.Verify: %v", err)
			}
			if _, err := llvm.EmitIR(cgu, backend.Options{Target: spec}); err != nil {
				t.Fatalf("llvm.EmitIR: %v", err)
			}
			gcDataG := findGlobal(cgu, "rtti.llgo.stackmap_hdr.gcdata")
			if gcDataG == nil || len(gcDataG.Data) != 1 || gcDataG.Data[0] != tc.wantMaskByte {
				t.Fatalf("expected rtti.llgo.stackmap_hdr.gcdata = [%#x], got %+v", tc.wantMaskByte, gcDataG)
			}
			hdrG := findGlobal(cgu, "rtti.llgo.stackmap_hdr")
			if hdrG == nil || len(hdrG.Data) != tc.wantABISize || len(hdrG.Relocs) != 1 || hdrG.Relocs[0].Offset != tc.wantGCOff {
				t.Fatalf("unexpected rtti.llgo.stackmap_hdr: %+v", hdrG)
			}

			fn := cgu.Func("example.com/smap.UseLocalMap")
			if fn == nil {
				t.Fatal("missing UseLocalMap")
			}
			var stackSlotID ssa.ValueID
			sawCtrlStore := false
			sawDirPtrStore := false
			const wantCtrl int64 = -0x7f7f7f7f7f7f7f80
			wantMakeArgs := 3
			if lower.TargetSupportsSwiftSelfTLS(spec) {
				wantMakeArgs = 4
			}
			for bi := range fn.NumBlocks() {
				b := fn.BlockAt(bi)
				for vi := range b.NumValues() {
					v := b.Value(vi)
					if v.Op == lir.OpCall && v.AuxSym == "runtime.makemap" && v.NumArgs() == wantMakeArgs {
						arg2 := fn.Value(v.ArgID(2))
						if arg2.Op == lir.OpStackAlloc && arg2.AuxInt == tc.wantTotalSz {
							stackSlotID = arg2.ID
						}
					}
					if v.Op == lir.OpStore && v.NumArgs() == 2 {
						dst := fn.Value(v.ArgID(0))
						src := fn.Value(v.ArgID(1))
						if dst.Op == lir.OpFieldPtr && dst.AuxSym == "stackmap.group" && dst.AuxInt == tc.wantGroupOff &&
							src.Op == lir.OpConstInt && src.AuxInt == wantCtrl {
							sawCtrlStore = true
						}
						if dst.Op == lir.OpFieldPtr && dst.AuxSym == "stackmap.dirPtr" && dst.AuxInt == tc.wantHdrOff &&
							src.Op == lir.OpFieldPtr && src.AuxSym == "stackmap.group" {
							sawDirPtrStore = true
						}
					}
				}
			}
			if stackSlotID == ssa.NoValue {
				t.Fatalf("expected runtime.makemap arg 2 to be %dB combined OpStackAlloc", tc.wantTotalSz)
			}
			if !sawCtrlStore {
				t.Fatal("expected ctrlEmpty (0x8080808080808080) store at stackmap.group")
			}
			if !sawDirPtrStore {
				t.Fatal("expected stackmap.dirPtr initialized to stackmap.group")
			}
			if countCallSym(fn, "runtime.gcPushN") == 0 {
				t.Fatal("expected runtime.gcPushN to root stackmap header+group ShadowFrame.Ranges")
			}
			rttis := collectShadowRangeRTTIs(fn)
			var mapT goir.Type
			for ti := range pkg.NumTypes() {
				if ct := pkg.Type(goir.TypeID(ti)); ct.Valid() && ct.Kind() == goir.TypeMap {
					mapT = ct
					break
				}
			}
			wantGrpRTTI := reflectdata.MapGroupTypeSymbol(pkg.PkgPath(), mapT)
			sawHdrRTTI, sawGrpRTTI := false, false
			for _, sym := range rttis {
				if sym == "rtti.llgo.stackmap_hdr" {
					sawHdrRTTI = true
				}
				if sym == wantGrpRTTI {
					sawGrpRTTI = true
				}
			}
			if !sawHdrRTTI || !sawGrpRTTI {
				t.Fatalf("expected both stackmap_hdr and group RTTI (%s) in ShadowFrame.Ranges, got %v", wantGrpRTTI, rttis)
			}
		})
	}

	// 2. Non-pointer map[int64]int64 registers ONLY stackmap_hdr (not group RTTI).
	spec64, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatalf("target.Resolve darwin/arm64: %v", err)
	}
	pNoPtr := buildStackMapPkg(goir.FlagStackMap, 8, 8, false)
	cguNoPtr, err := lower.Run(pNoPtr, nil, lower.Options{
		Target: spec64,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run no-ptr FlagStackMap: %v", err)
	}
	if rttis := collectShadowRangeRTTIs(cguNoPtr.Func("example.com/smap.UseLocalMap")); len(rttis) != 1 || rttis[0] != "rtti.llgo.stackmap_hdr" {
		t.Fatalf("non-pointer stack map expected strictly [rtti.llgo.stackmap_hdr], got %v", rttis)
	}

	// 3. Wasm & baremetal freestanding targets with FlagStackMap skip stack SwissMap and pass null.
	for _, tc := range []struct {
		name, goos, goarch, preset string
	}{
		{"wasm", "wasip1", "wasm", ""},
		{"baremetal", "", "", "riscv32-none"},
	} {
		specFS, err := target.Resolve(tc.goos, tc.goarch, tc.preset)
		if err != nil {
			t.Fatalf("target.Resolve %s: %v", tc.name, err)
		}
		pFS := buildStackMapPkg(goir.FlagStackMap, specFS.WordSize(), specFS.PtrSize(), true)
		cguFS, err := lower.Run(pFS, nil, lower.Options{
			Target: specFS,
			GCCaps: gc.ProfilePrecise.Caps(),
		})
		if err != nil {
			t.Fatalf("lower.Run %s FlagStackMap: %v", tc.name, err)
		}
		if err := cguFS.Verify(); err != nil {
			t.Fatalf("cguFS.Verify %s: %v", tc.name, err)
		}
		if findGlobal(cguFS, "rtti.llgo.stackmap_hdr") != nil {
			t.Fatalf("%s freestanding target must not emit rtti.llgo.stackmap_hdr", tc.name)
		}
	}

	// 4. Heap map (no FlagStackMap): passes OpConstNull and does not emit stackmap_hdr RTTI.
	pHeap := buildStackMapPkg(0, 8, 8, true)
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

	// 5. Oversized map group (>2048B) or indirect elem (>128B) falls back to heap even if FlagStackMap is forced.
	pBig := goir.NewPackage("example.com/smapbig", 8, 8)
	u8 := pBig.AddBasicType(goir.TypeUint8)
	i64 := pBig.AddBasicType(goir.TypeInt64)
	arr128 := pBig.AddArrayType(u8, 128)
	bigMapT := pBig.AddMapType(arr128, arr128)
	sigBig := pBig.AddFuncType(nil, []goir.TypeID{i64}, directive.CallConvGo, false)
	fbBig := pBig.NewFuncBuilder("example.com/smapbig.BigLocalMap", sigBig)
	bb0 := fbBig.NewBlock()
	bmRes, bm1 := bb0.AddMemOp(goir.OpMapMake, fbBig.InitMem(), 0, 0, bigMapT, []goir.TypeID{bigMapT})
	bmRes[0].Arg(0).AddFlags(goir.FlagStackMap)
	blen, _ := bb0.AddMemOp(goir.OpMapLen, bm1.ID(), 0, 0, 0, []goir.TypeID{i64}, bmRes[0].ID())
	bb0.Set(goir.Ret(blen[0].ID()))
	pBig.AddFunc(fbBig)
	pBig.Freeze()
	cguBig, err := lower.Run(pBig, nil, lower.Options{
		Target: spec64,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run big map: %v", err)
	}
	if findGlobal(cguBig, "rtti.llgo.stackmap_hdr") != nil {
		t.Fatal("oversized >2048B map must fall back to heap and not emit rtti.llgo.stackmap_hdr")
	}
}
