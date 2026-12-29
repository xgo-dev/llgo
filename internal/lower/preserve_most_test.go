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
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

func TestPreserveMostWriteBarrierSlowPaths(t *testing.T) {
	t.Run("TargetGate", func(t *testing.T) {
		for _, tc := range []struct {
			goos, goarch, preset string
			want                 bool
		}{
			{"darwin", "arm64", "", true},
			{"linux", "arm64", "", true},
			{"linux", "amd64", "", true},
			{"darwin", "amd64", "", true},
			{"freebsd", "amd64", "", true},
			{"windows", "amd64", "", false},
			{"linux", "386", "", false},
			{"wasip1", "wasm", "", false},
			{"", "", "cortex-m3", false},
		} {
			spec, err := target.Resolve(tc.goos, tc.goarch, tc.preset)
			if err != nil {
				t.Fatalf("target.Resolve(%s,%s,%s): %v", tc.goos, tc.goarch, tc.preset, err)
			}
			if got := lower.TargetSupportsPreserveMostCC(spec); got != tc.want {
				t.Errorf("TargetSupportsPreserveMostCC(%s/%s/%s) = %v, want %v",
					tc.goos, tc.goarch, tc.preset, got, tc.want)
			}
		}
	})

	for _, tc := range []struct {
		goos, goarch string
		wantPM       bool
	}{
		{"darwin", "arm64", true},
		{"linux", "arm64", true},
		{"linux", "amd64", true},
		{"windows", "amd64", false},
	} {
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			spec, err := target.Resolve(tc.goos, tc.goarch, "")
			if err != nil {
				t.Fatal(err)
			}
			pkg := goir.NewPackage("example.com/pmwb", 8, 8)
			i64T := pkg.AddBasicType(goir.TypeInt64)
			ptrI64 := pkg.AddPointerType(i64T)
			ptrPtr := pkg.AddPointerType(ptrI64)
			sig := pkg.AddFuncType([]goir.TypeID{ptrPtr, ptrI64}, nil, directive.CallConvGo, false)

			fb := pkg.NewFuncBuilder("example.com/pmwb.StorePtr", sig)
			b0 := fb.NewBlock()
			_, _ = b0.AddMemOp(goir.OpStore, fb.InitMem(), 0, 0, 0, nil, fb.Param(0), fb.Param(1))
			b0.Set(goir.Ret())
			pkg.AddFunc(fb)
			pkg.Freeze()

			cgu, err := lower.Run(pkg, nil, lower.Options{
				Target:             spec,
				GCCaps:             gc.ProfilePrecise.Caps(),
				InlineRuntimeHooks: true,
			})
			if err != nil {
				t.Fatalf("lower.Run: %v", err)
			}
			if err := cgu.Verify(); err != nil {
				t.Fatalf("cgu.Verify: %v", err)
			}

			// runtime.gcWriteBarrier itself MUST keep CCGo so direct unguarded
			// callers (-Os/-Oz/cold funcs) never pay preserve_mostcc register saves.
			if wbDecl := cgu.Func("runtime.gcWriteBarrier"); wbDecl != nil && wbDecl.Spec.Sig.CallConv != lir.CCGo {
				t.Fatalf("runtime.gcWriteBarrier CallConv = %v, want CCGo", wbDecl.Spec.Sig.CallConv)
			}

			thunk := cgu.Func("__llgo.pm.gcWriteBarrier")
			if tc.wantPM {
				if thunk == nil || thunk.NumBlocks() == 0 {
					t.Fatal("missing __llgo.pm.gcWriteBarrier thunk")
				}
				if thunk.Spec.Sig.CallConv != lir.CCPreserveMost {
					t.Fatalf("__llgo.pm.gcWriteBarrier CallConv = %v, want CCPreserveMost", thunk.Spec.Sig.CallConv)
				}
				if thunk.Spec.Linkage != lir.LinkWeakODR || !thunk.Spec.HasAttr(lir.AttrCold) || !thunk.Spec.HasAttr(lir.AttrNoInline) {
					t.Fatalf("__llgo.pm.gcWriteBarrier unexpected linkage/attr: %v %#x", thunk.Spec.Linkage, thunk.Spec.Attr)
				}
				if lower.TargetSupportsSwiftSelfTLS(spec) {
					params := thunk.Spec.Sig.Params
					if len(params) == 0 || !params[len(params)-1].IsSwiftSelf() {
						t.Fatalf("__llgo.pm.gcWriteBarrier lost trailing swiftself param: %+v", params)
					}
				}
			} else if thunk != nil {
				t.Fatalf("unsupported target %s/%s must not emit __llgo.pm.gcWriteBarrier", tc.goos, tc.goarch)
			}

			hook := cgu.Func("__llgo.inline.gcWriteBarrier")
			if hook == nil {
				t.Fatal("missing __llgo.inline.gcWriteBarrier")
			}
			wantCallee := "runtime.gcWriteBarrier"
			if tc.wantPM {
				wantCallee = "__llgo.pm.gcWriteBarrier"
			}
			sawCall := false
			for bi := range hook.NumBlocks() {
				b := hook.Block(ssa.BlockID(bi))
				for vi := range b.NumValues() {
					v := b.Value(vi)
					if v.Op == lir.OpCall && v.AuxSym == wantCallee {
						sawCall = true
						if tc.wantPM && !v.HasFlag(lir.FlagCold) {
							t.Fatal("preserve_mostcc thunk call missing FlagCold")
						}
						if tc.wantPM && v.HasFlag(lir.FlagTail) {
							t.Fatal("preserve_mostcc thunk call must not carry FlagTail")
						}
					}
				}
			}
			if !sawCall {
				t.Fatalf("expected call to %s inside __llgo.inline.gcWriteBarrier", wantCallee)
			}

			ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec, EmitIR: true})
			if err != nil {
				t.Fatalf("llvm.EmitIR: %v", err)
			}
			hasPM := strings.Contains(ir, "preserve_mostcc")
			if hasPM != tc.wantPM {
				t.Fatalf("EmitIR preserve_mostcc present = %v, want %v", hasPM, tc.wantPM)
			}
		})
	}
}

func TestPreserveMostColdRuntimeHelpers(t *testing.T) {
	buildHelperPkg := func() *goir.Package {
		pkg := goir.NewPackage("example.com/pmhelpers", 8, 8)
		uptrT := pkg.AddBasicType(goir.TypeUnsafePtr)
		i64T := pkg.AddBasicType(goir.TypeInt64)
		u32T := pkg.AddBasicType(goir.TypeUint32)
		i8T := pkg.AddBasicType(goir.TypeInt8)
		ptrI64 := pkg.AddPointerType(i64T)
		ptrPtr := pkg.AddPointerType(ptrI64)
		slicePtr := pkg.AddSliceType(ptrI64)
		sliceI64 := pkg.AddSliceType(i64T)
		ifaceT := pkg.AddInterfaceType("any", nil)
		bigArr := pkg.AddArrayType(ptrI64, 4)
		ptrBig := pkg.AddPointerType(bigArr)

		// Declare cold runtime helpers called directly via GoIR OpCall.
		pkg.NewFunc("runtime.preemptPoll", pkg.AddFuncType(nil, nil, directive.CallConvGo, false))
		pkg.NewFunc("runtime.coroAllocFrame", pkg.AddFuncType([]goir.TypeID{u32T}, []goir.TypeID{uptrT}, directive.CallConvGo, false))
		symPoll := pkg.AddSymbol("runtime.preemptPoll")
		symCoro := pkg.AddSymbol("runtime.coroAllocFrame")

		sig := pkg.AddFuncType(
			[]goir.TypeID{ifaceT, slicePtr, sliceI64, ptrPtr, ptrI64, ptrBig, bigArr},
			[]goir.TypeID{i64T, slicePtr, sliceI64, uptrT},
			directive.CallConvGo,
			false,
		)
		fb := pkg.NewFuncBuilder("example.com/pmhelpers.Exercise", sig)
		b0 := fb.NewBlock()
		c48 := b0.AddConstInt(u32T, 48)
		_, m1 := b0.AddCall(fb.InitMem(), symPoll, nil)
		fr, m2 := b0.AddCall(m1.ID(), symCoro, []goir.TypeID{uptrT}, c48.ID())
		asRes, m3 := b0.AddMemOp(goir.OpTypeAssert, m2.ID(), 0, 0, i64T, []goir.TypeID{i64T, i8T}, fb.Param(0))
		ap1, m4 := b0.AddMemOp(goir.OpSliceAppend, m3.ID(), 0, 0, slicePtr, []goir.TypeID{slicePtr}, fb.Param(1), fb.Param(4))
		ap2, m5 := b0.AddMemOp(goir.OpSliceAppend, m4.ID(), 0, 0, sliceI64, []goir.TypeID{sliceI64}, fb.Param(2), asRes[0].ID())
		_, m6 := b0.AddMemOp(goir.OpStore, m5.ID(), 0, 0, 0, nil, fb.Param(3), fb.Param(4))
		_, _ = b0.AddMemOp(goir.OpStore, m6.ID(), 0, 0, 0, nil, fb.Param(5), fb.Param(6))
		b0.Set(goir.Ret(asRes[0].ID(), ap1[0].ID(), ap2[0].ID(), fr[0].ID()))
		pkg.AddFunc(fb)
		pkg.Freeze()
		return pkg
	}

	wantThunks := []struct {
		rtSym    string
		thunkSym string
	}{
		{"runtime.preemptPoll", "__llgo.pm.preemptPoll"},
		{"runtime.coroAllocFrame", "__llgo.pm.coroAllocFrame"},
		{"runtime.assertI2TCheck", "__llgo.pm.assertI2TCheck"},
		{"runtime.growslice", "__llgo.pm.growslice"},
		{"runtime.growsliceNoScan", "__llgo.pm.growsliceNoScan"},
		{"runtime.gcWriteBarrier", "__llgo.pm.gcWriteBarrier"},
		{"runtime.gcWriteBarrierRange", "__llgo.pm.gcWriteBarrierRange"},
	}

	for _, tc := range []struct {
		name       string
		goos       string
		goarch     string
		disableOpt bool
		minSize    bool
		wantPM     bool
		wantCheck  bool
	}{
		{"darwin_arm64_O2", "darwin", "arm64", false, false, true, false},
		{"linux_arm64_O2", "linux", "arm64", false, false, true, false},
		{"linux_amd64_O2", "linux", "amd64", false, false, true, false},
		{"darwin_arm64_Oz_checked_wb", "darwin", "arm64", false, true, true, true},
		{"darwin_arm64_O0_disabled", "darwin", "arm64", true, false, false, false},
		{"windows_amd64_unsupported", "windows", "amd64", false, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec, err := target.Resolve(tc.goos, tc.goarch, "")
			if err != nil {
				t.Fatal(err)
			}
			pkg := buildHelperPkg()
			cgu, err := lower.Run(pkg, nil, lower.Options{
				Target:             spec,
				GCCaps:             gc.ProfilePrecise.Caps(),
				InlineRuntimeHooks: !tc.disableOpt,
				DisableOpt:         tc.disableOpt,
				MinSize:            tc.minSize,
			})
			if err != nil {
				t.Fatalf("lower.Run: %v", err)
			}
			if err := cgu.Verify(); err != nil {
				t.Fatalf("cgu.Verify: %v", err)
			}

			for _, item := range wantThunks {
				if rtDecl := cgu.Func(item.rtSym); rtDecl != nil && rtDecl.Spec.Sig.CallConv != lir.CCGo {
					t.Fatalf("%s CallConv = %v, want CCGo", item.rtSym, rtDecl.Spec.Sig.CallConv)
				}
				if tc.wantCheck && (item.rtSym == "runtime.gcWriteBarrier" || item.rtSym == "runtime.gcWriteBarrierRange") {
					continue
				}
				thunk := cgu.Func(item.thunkSym)
				if tc.wantPM {
					if thunk == nil || thunk.NumBlocks() == 0 {
						t.Fatalf("missing %s thunk", item.thunkSym)
					}
					if thunk.Spec.Sig.CallConv != lir.CCPreserveMost {
						t.Fatalf("%s CallConv = %v, want CCPreserveMost", item.thunkSym, thunk.Spec.Sig.CallConv)
					}
					if thunk.Spec.Linkage != lir.LinkWeakODR || thunk.Spec.Vis != lir.VisHidden ||
						!thunk.Spec.HasAttr(lir.AttrCold) || !thunk.Spec.HasAttr(lir.AttrNoInline) {
						t.Fatalf("%s unexpected linkage/vis/attr: %v %v %#x",
							item.thunkSym, thunk.Spec.Linkage, thunk.Spec.Vis, thunk.Spec.Attr)
					}
				} else if thunk != nil {
					t.Fatalf("unexpected %s thunk when wantPM=false", item.thunkSym)
				}
			}

			if tc.wantCheck {
				for _, sym := range []string{"__llgo.pm.gcWriteBarrierCheck", "__llgo.pm.gcWriteBarrierRangeCheck"} {
					th := cgu.Func(sym)
					if th == nil || th.Spec.Sig.CallConv != lir.CCPreserveMost {
						t.Fatalf("missing or wrong CC on %s: %v", sym, th)
					}
					sawPhaseGuard := false
					for bi := range th.NumBlocks() {
						b := th.Block(ssa.BlockID(bi))
						for vi := range b.NumValues() {
							v := b.Value(vi)
							if v.Op == lir.OpSymAddr && v.AuxSym == "runtime.gcPhase" {
								sawPhaseGuard = true
							}
						}
					}
					if !sawPhaseGuard {
						t.Fatalf("%s missing runtime.gcPhase fast-return guard", sym)
					}
				}
			}

			ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec, EmitIR: true})
			if err != nil {
				t.Fatalf("llvm.EmitIR: %v", err)
			}
			if got := strings.Contains(ir, "preserve_mostcc"); got != tc.wantPM {
				t.Fatalf("EmitIR preserve_mostcc present = %v, want %v", got, tc.wantPM)
			}
		})
	}
}
