package reflectdata_test

import (
	"encoding/binary"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/reflectdata"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

func buildRel32AndDemandTestPkg(wordSize int64) (*goir.Package, goir.TypeID, goir.TypeID, goir.TypeID) {
	pkg := goir.NewPackage("example.com/rttiopt", wordSize, wordSize)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	anyT := pkg.AddInterfaceType("", nil)

	liveT := pkg.AddStructType("example.com/rttiopt.Live", []goir.FieldDesc{
		{Name: "V", TypeID: i64, Offset: 0},
	})
	deadT := pkg.AddStructType("example.com/rttiopt.Dead", []goir.FieldDesc{
		{Name: "W", TypeID: i64, Offset: 0},
	})
	mSig := pkg.AddFuncType([]goir.TypeID{liveT}, []goir.TypeID{i64}, directive.CallConvGo, false)
	ifaceT := pkg.AddInterfaceType("example.com/rttiopt.Getter", []goir.MethodDesc{
		{Name: "Get", SigID: pkg.AddFuncType(nil, []goir.TypeID{i64}, directive.CallConvGo, false)},
	})

	fbM := pkg.NewFuncBuilder("(example.com/rttiopt.Live).Get", mSig)
	mb0 := fbM.NewBlock()
	c0 := mb0.AddOp(goir.OpConstInt, i64, ssa.NoValue, 7, 0, 0)
	mb0.Set(goir.Ret(c0.ID()))
	pkg.AddFunc(fbM)

	// Dead method on Dead type.
	deadSig := pkg.AddFuncType([]goir.TypeID{deadT}, []goir.TypeID{i64}, directive.CallConvGo, false)
	fbD := pkg.NewFuncBuilder("(example.com/rttiopt.Dead).Get", deadSig)
	db0 := fbD.NewBlock()
	cd := db0.AddOp(goir.OpConstInt, i64, ssa.NoValue, 9, 0, 0)
	db0.Set(goir.Ret(cd.ID()))
	pkg.AddFunc(fbD)

	// Live function boxes Live into Getter and any, never touching Dead.
	fnSig := pkg.AddFuncType(nil, []goir.TypeID{anyT}, directive.CallConvGo, false)
	fb := pkg.NewFuncBuilder("example.com/rttiopt.BoxLive", fnSig)
	b0 := fb.NewBlock()
	zv := b0.AddOp(goir.OpConstZero, liveT, ssa.NoValue, 0, 0, 0)
	gi := b0.AddOp(goir.OpMakeIface, ifaceT, ssa.NoValue, 0, 0, liveT, zv.ID())
	ai := b0.AddOp(goir.OpMakeIface, anyT, ssa.NoValue, 0, 0, ifaceT, gi.ID())
	b0.Set(goir.Ret(ai.ID()))
	pkg.AddFunc(fb)

	pkg.Freeze()
	return pkg, liveT, deadT, ifaceT
}

func TestRel32RTTIRelocationsAndTypelinksAcrossTargets(t *testing.T) {
	cases := []struct {
		name      string
		goos      string
		goarch    string
		wordSize  int64
		hideSyms  bool
		wantRel32 bool
	}{
		{"darwin_arm64", "darwin", "arm64", 8, true, true},
		{"darwin_amd64", "darwin", "amd64", 8, true, false},
		{"linux_arm64", "linux", "arm64", 8, true, true},
		{"linux_amd64", "linux", "amd64", 8, true, true},
		{"linux_386", "linux", "386", 4, true, true},
		{"windows_amd64", "windows", "amd64", 8, true, true},
		{"darwin_shared_fallback", "darwin", "arm64", 8, false, false},
		{"wasip1_wasm", "wasip1", "wasm", 4, true, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pkg, liveT, _, ifaceT := buildRel32AndDemandTestPkg(tc.wordSize)
			spec, err := target.Resolve(tc.goos, tc.goarch, "")
			if err != nil {
				t.Fatalf("target.Resolve(%s/%s): %v", tc.goos, tc.goarch, err)
			}
			cgu := lir.NewCGU("example.com/rttiopt", tc.wordSize)
			if err := reflectdata.Lower(pkg, cgu, reflectdata.Options{
				GoVersion:           "go1.27",
				Target:              spec,
				HideInternalSymbols: tc.hideSyms,
			}); err != nil {
				t.Fatalf("reflectdata.Lower: %v", err)
			}

			liveSym := reflectdata.TypeSymbol("example.com/rttiopt", pkg.Type(liveT))
			liveG := findLIRGlobal(cgu, liveSym)
			if liveG == nil {
				t.Fatalf("missing descriptor %s", liveSym)
			}
			hasBaseRel32 := false
			hasBaseRel32Func := false
			for _, r := range liveG.Relocs {
				if r.Kind == lir.RelocBaseRel32 {
					hasBaseRel32 = true
				}
				if r.Kind == lir.RelocBaseRel32Func {
					hasBaseRel32Func = true
				}
			}
			if tc.wantRel32 && (!hasBaseRel32 || !hasBaseRel32Func) {
				t.Fatalf("%s: expected RelocBaseRel32 and RelocBaseRel32Func on %s, got relocs %+v", tc.name, liveSym, liveG.Relocs)
			}
			if !tc.wantRel32 && (hasBaseRel32 || hasBaseRel32Func) {
				t.Fatalf("%s: unexpected RelocBaseRel32 on %s: %+v", tc.name, liveSym, liveG.Relocs)
			}

			// Interface Imethods are inlined with RelocBaseRel32 on Rel32 targets.
			ifaceSym := reflectdata.TypeSymbol("example.com/rttiopt", pkg.Type(ifaceT))
			ifaceG := findLIRGlobal(cgu, ifaceSym)
			if ifaceG == nil {
				t.Fatalf("missing interface descriptor %s", ifaceSym)
			}
			separateImethods := findLIRGlobal(cgu, ifaceSym+"$imethods")
			if tc.wantRel32 && separateImethods != nil {
				t.Fatalf("%s: expected inline Imethods without separate %s$imethods global", tc.name, ifaceSym)
			}

			// Compact 4-byte $typelinks with high-bit flag on $typelinkNode on Rel32 targets.
			tlG := findLIRGlobal(cgu, "example.com/rttiopt.$typelinks")
			nodeG := findLIRGlobal(cgu, "example.com/rttiopt.$typelinkNode")
			if tlG == nil || nodeG == nil {
				t.Fatalf("missing $typelinks (%v) or $typelinkNode (%v) global", tlG != nil, nodeG != nil)
			}
			var countWord uint64
			if tc.wordSize == 8 {
				countWord = binary.LittleEndian.Uint64(nodeG.Data[16:24])
			} else {
				countWord = uint64(binary.LittleEndian.Uint32(nodeG.Data[8:12]))
			}
			highBit := uint64(1) << (uint(tc.wordSize)*8 - 1)
			if tc.wantRel32 {
				if (countWord & highBit) == 0 {
					t.Fatalf("%s: $typelinkNode missing Rel32 flag bit, got 0x%x", tc.name, countWord)
				}
				if !tlG.Const || len(tlG.Relocs) == 0 || tlG.Relocs[0].Kind != lir.RelocBaseRel32 {
					t.Fatalf("%s: $typelinks expected Const RelocBaseRel32 entries, got const=%v relocs=%+v", tc.name, tlG.Const, tlG.Relocs)
				}
			} else if (countWord & highBit) != 0 {
				t.Fatalf("%s: unexpected Rel32 flag bit on non-Rel32 target: 0x%x", tc.name, countWord)
			}
		})
	}
}

func TestDemandDrivenRTTIPrunesUnreferencedTypes(t *testing.T) {
	pkg, liveT, deadT, _ := buildRel32AndDemandTestPkg(8)
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	liveKey := goir.CanonicalTypeKey(pkg.Type(liveT))
	cgu := lir.NewCGU("example.com/rttiopt", 8)
	if err := reflectdata.Lower(pkg, cgu, reflectdata.Options{
		GoVersion:    "go1.27",
		Target:       spec,
		DemandDriven: true,
		LiveFuncs: map[string]bool{
			"example.com/rttiopt.BoxLive":    true,
			"(example.com/rttiopt.Live).Get": true,
		},
		TypelinkVisible: func(tk string) bool {
			return tk == liveKey || tk == "*"+liveKey
		},
	}); err != nil {
		t.Fatalf("reflectdata.Lower: %v", err)
	}

	liveSym := reflectdata.TypeSymbol("example.com/rttiopt", pkg.Type(liveT))
	deadSym := reflectdata.TypeSymbol("example.com/rttiopt", pkg.Type(deadT))
	if findLIRGlobal(cgu, liveSym) == nil {
		t.Fatalf("expected live descriptor %s to be emitted", liveSym)
	}
	if findLIRGlobal(cgu, deadSym) != nil {
		t.Fatalf("expected dead unboxed type %s to be omitted under DemandDriven", deadSym)
	}
	for _, g := range cgu.Globals {
		if strings.Contains(g.Sym, ".Dead.") {
			t.Fatalf("unexpected dead RTTI global emitted under DemandDriven: %s", g.Sym)
		}
	}
}
