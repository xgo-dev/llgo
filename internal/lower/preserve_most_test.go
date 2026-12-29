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
