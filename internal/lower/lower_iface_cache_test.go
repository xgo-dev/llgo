package lower_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/target"
)

// TestTypeAssertInlineItabCache verifies that OpTypeAssert targeting a
// non-empty interface emits a per-call-site 1-word tagged atomic inline cache
// on hosted targets (with acquire/release atomics and cold runtime.assertI2ITab
// miss path), wraps the cold miss call in BlockInvoke when defer is active,
// and omits the cache on freestanding/wasm targets.
func TestTypeAssertInlineItabCache(t *testing.T) {
	cases := []struct {
		name      string
		goos      string
		goarch    string
		board     string
		wordSize  int64
		addrSize  int64
		wantCache bool
	}{
		{"darwin_arm64", "darwin", "arm64", "", 8, 8, true},
		{"linux_amd64", "linux", "amd64", "", 8, 8, true},
		{"wasip1_wasm", "wasip1", "wasm", "", 8, 4, false},
		{"baremetal_atmega328p", "", "", "atmega328p", 4, 2, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec, err := target.Resolve(tc.goos, tc.goarch, tc.board)
			if err != nil {
				t.Fatalf("target.Resolve: %v", err)
			}
			pkg := goir.NewPackage("example.com/itabcache", tc.wordSize, tc.addrSize)
			tInt := pkg.AddBasicType(goir.TypeInt)
			tBool := pkg.AddBasicType(goir.TypeBool)
			tAny := pkg.AddInterfaceType("any", nil)
			mSig := pkg.AddFuncType(nil, []goir.TypeID{tInt}, directive.CallConvGo, false)
			tIfaceA := pkg.AddInterfaceType("example.com/itabcache.A", []goir.MethodDesc{
				{Name: "F", SigID: mSig},
			})
			tIfaceB := pkg.AddInterfaceType("example.com/itabcache.B", []goir.MethodDesc{
				{Name: "F", SigID: mSig},
				{Name: "G", SigID: mSig},
			})

			// 1. eface -> non-empty interface (comma-ok)
			sigE := pkg.AddFuncType([]goir.TypeID{tAny}, []goir.TypeID{tBool}, directive.CallConvGo, false)
			fbE := pkg.NewFuncBuilder("example.com/itabcache.AssertE2I", sigE)
			bE := fbE.NewBlock()
			resE, _ := bE.AddMemOp(goir.OpTypeAssert, fbE.InitMem(), 0, 0, tIfaceA, []goir.TypeID{tIfaceA, tBool}, fbE.Param(0))
			bE.Set(goir.Ret(resE[1].ID()))
			pkg.AddFunc(fbE)

			// 2. non-empty interface -> different non-empty interface (comma-ok)
			sigI := pkg.AddFuncType([]goir.TypeID{tIfaceB}, []goir.TypeID{tBool}, directive.CallConvGo, false)
			fbI := pkg.NewFuncBuilder("example.com/itabcache.AssertI2I", sigI)
			bI := fbI.NewBlock()
			resI, _ := bI.AddMemOp(goir.OpTypeAssert, fbI.InitMem(), 0, 0, tIfaceA, []goir.TypeID{tIfaceA, tBool}, fbI.Param(0))
			bI.Set(goir.Ret(resI[1].ID()))
			pkg.AddFunc(fbI)

			// 3. eface -> non-empty interface with active defer (BlockInvoke on cold miss)
			voidSig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
			cleanupFn := pkg.NewFunc("example.com/itabcache.cleanup", voidSig)
			_ = cleanupFn
			symCleanup := pkg.AddSymbol("example.com/itabcache.cleanup")
			fbD := pkg.NewFuncBuilder("example.com/itabcache.AssertWithDefer", sigE)
			bD := fbD.NewBlock()
			_, mD1 := bD.AddMemOp(goir.OpDeferPush, fbD.InitMem(), 0, symCleanup, 0, nil)
			resD, mD2 := bD.AddMemOp(goir.OpTypeAssert, mD1.ID(), 0, 0, tIfaceA, []goir.TypeID{tIfaceA, tBool}, fbD.Param(0))
			_, _ = bD.AddMemOp(goir.OpDeferRun, mD2.ID(), 0, 0, 0, nil)
			bD.Set(goir.Ret(resD[1].ID()))
			pkg.AddFunc(fbD)

			pkg.Freeze()
			cgu, err := lower.Run(pkg, nil, lower.Options{
				Target: spec,
				GCCaps: gc.ProfilePrecise.Caps(),
			})
			if err != nil {
				t.Fatalf("lower.Run(%s): %v", tc.name, err)
			}
			if err := cgu.Verify(); err != nil {
				t.Fatalf("cgu.Verify(%s): %v", tc.name, err)
			}

			cacheGlobals := 0
			for _, g := range cgu.Globals {
				if strings.Contains(g.Sym, ".$itabCache.") {
					cacheGlobals++
					if g.Linkage != lir.LinkInternal || g.Const {
						t.Errorf("%s: cache global %s has linkage=%v const=%v, want LinkInternal mutable", tc.name, g.Sym, g.Linkage, g.Const)
					}
				}
			}
			if tc.wantCache && cacheGlobals != 3 {
				t.Fatalf("%s: expected 3 internal itab cache globals, got %d", tc.name, cacheGlobals)
			}
			if !tc.wantCache && cacheGlobals != 0 {
				t.Fatalf("%s: expected 0 itab cache globals, got %d", tc.name, cacheGlobals)
			}

			for _, sym := range []string{
				"example.com/itabcache.AssertE2I",
				"example.com/itabcache.AssertI2I",
				"example.com/itabcache.AssertWithDefer",
			} {
				fn := cgu.Func(sym)
				if fn == nil {
					t.Fatalf("%s: missing %s", tc.name, sym)
				}
				var loads, stores, calls int
				for vi := range fn.NumValues() {
					v := fn.Value(lir.ValueID(vi))
					switch v.Op {
					case lir.OpAtomicLoad:
						if v.AuxInt == lir.AtomicAcquire {
							loads++
						}
					case lir.OpAtomicStore:
						if v.AuxInt == lir.AtomicRelease {
							stores++
						}
					case lir.OpCall:
						if v.AuxSym == "runtime.assertI2ITab" {
							calls++
						}
					}
				}
				if calls != 1 {
					t.Errorf("%s %s: expected 1 runtime.assertI2ITab miss call, got %d", tc.name, sym, calls)
				}
				if tc.wantCache && (loads != 1 || stores != 1) {
					t.Errorf("%s %s: expected 1 acquire load + 1 release store, got loads=%d stores=%d", tc.name, sym, loads, stores)
				}
				if !tc.wantCache && (loads != 0 || stores != 0) {
					t.Errorf("%s %s: expected 0 cache atomics, got loads=%d stores=%d", tc.name, sym, loads, stores)
				}
			}
		})
	}
}
