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

// TestLowerSwiftSelfTLS_AllCategoriesAndTargets verifies Stage 6.4e
// register-pinned TLS lowering across:
//   - Category 1 (CCC C-to-Go callback reloading &runtime.gTLS once in b0)
//   - Category 2 (runtime C/OS/asm entry points: rtWorkerEntry reloads gTLS;
//     rtSigHandler stays async-signal-safe with stack dummy and 0 gTLS refs)
//   - Category 3 (pure Go functions, closures, shadow GC frames, indirect Go
//     calls: trailing swiftself nonnull dereferenceable(64), 0 runtime.tlsPtr,
//     0 runtime.gTLS, 1-op inline tls.closureCtx)
//   - Non-swiftself targets (linux/386, wasip1/wasm, cortex-m3): untouched ABI.
func TestLowerSwiftSelfTLS_AllCategoriesAndTargets(t *testing.T) {
	t.Run("SwiftSelfTargets", func(t *testing.T) {
		for _, tc := range []struct {
			goos, goarch string
		}{
			{"darwin", "arm64"},
			{"linux", "amd64"},
			{"windows", "amd64"},
		} {
			t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
				spec, err := target.Resolve(tc.goos, tc.goarch, "")
				if err != nil {
					t.Fatal(err)
				}
				if !lower.TargetSupportsSwiftSelfTLS(spec) {
					t.Fatalf("%s/%s must support swiftself TLS", tc.goos, tc.goarch)
				}

				pkg := goir.NewPackage("example.com/sstls", 8, 8)
				i64T := pkg.AddBasicType(goir.TypeInt64)
				ptrI64 := pkg.AddPointerType(i64T)
				voidGoSig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
				goArgSig := pkg.AddFuncType([]goir.TypeID{ptrI64}, []goir.TypeID{ptrI64}, directive.CallConvGo, false)
				cSig := pkg.AddFuncType([]goir.TypeID{ptrI64}, []goir.TypeID{ptrI64}, directive.CallConvCdecl, false)
				cloCallSig := pkg.AddFuncType([]goir.TypeID{goArgSig, ptrI64}, []goir.TypeID{ptrI64}, directive.CallConvGo, false)

				pkg.NewFunc("example.com/sstls.safepoint", voidGoSig)
				symSP := pkg.AddSymbol("example.com/sstls.safepoint")

				// Category 3: pure Go func with shadow frame + indirect Go call.
				fbGo := pkg.NewFuncBuilder("example.com/sstls.GoWork", cloCallSig)
				b0 := fbGo.NewBlock()
				m0 := fbGo.InitMem()
				_, m1 := b0.AddCall(m0, symSP, nil)
				env := b0.AddOp(goir.OpClosureEnv, ptrI64, ssa.NoValue, 0, 0, 0)
				res, _ := b0.AddMemOp(goir.OpCallIndirect, m1.ID(), 0, 0, 0, []goir.TypeID{ptrI64}, fbGo.Param(0), env.ID())
				b0.Set(goir.Ret(res[0].ID()))
				pkg.AddFunc(fbGo)

				// Category 1: C-to-Go callback (CallConvC calling CCGo).
				symGoWork := pkg.AddSymbol("example.com/sstls.GoWork")
				fbC := pkg.NewFuncBuilder("c_callback", cSig)
				cb0 := fbC.NewBlock()
				cm0 := fbC.InitMem()
				nullFn := cb0.AddOp(goir.OpConstZero, goArgSig, ssa.NoValue, 0, 0, 0)
				cres, _ := cb0.AddCall(cm0, symGoWork, []goir.TypeID{ptrI64}, nullFn.ID(), fbC.Param(0))
				cb0.Set(goir.Ret(cres[0].ID()))
				pkg.AddFunc(fbC)

				// Category 2a: runtime C/OS entry point (rtWorkerEntry) reloads gTLS.
				fbW := pkg.NewFuncBuilder("runtime.rtWorkerEntry", voidGoSig)
				wb0 := fbW.NewBlock()
				_, _ = wb0.AddCall(fbW.InitMem(), symSP, nil)
				wb0.Set(goir.Ret())
				pkg.AddFunc(fbW)

				// Category 2b: async-signal-safe runtime.rtSigHandler uses stack dummy (0 gTLS).
				fbSig := pkg.NewFuncBuilder("runtime.rtSigHandler", voidGoSig)
				sb0 := fbSig.NewBlock()
				_, _ = sb0.AddCall(fbSig.InitMem(), symSP, nil)
				sb0.Set(goir.Ret())
				pkg.AddFunc(fbSig)

				// Category 2c: Plan 9 assembly-callable runtime.memmove / memclrNoHeapPointers
				// keep their C/ABI0 signatures without trailing swiftself (avoiding LTO arity
				// mismatch with CALL runtime.memmove(SB)).
				memmoveSig := pkg.AddFuncType([]goir.TypeID{ptrI64, ptrI64, i64T}, nil, directive.CallConvGo, false)
				fbMM := pkg.NewFuncBuilder("runtime.memmove", memmoveSig)
				fbMM.NewBlock().Set(goir.Ret())
				pkg.AddFunc(fbMM)
				memclrSig := pkg.AddFuncType([]goir.TypeID{ptrI64, i64T}, nil, directive.CallConvGo, false)
				fbMC := pkg.NewFuncBuilder("runtime.memclrNoHeapPointers", memclrSig)
				fbMC.NewBlock().Set(goir.Ret())
				pkg.AddFunc(fbMC)

				// Synthetic __llgo_simd_* helper must NOT receive swiftself.
				pkg.NewFunc("__llgo_simd_vzeroupper", voidGoSig)
				symSIMD := pkg.AddSymbol("__llgo_simd_vzeroupper")
				fbSIMD := pkg.NewFuncBuilder("example.com/sstls.CallSIMD", voidGoSig)
				simdb0 := fbSIMD.NewBlock()
				_, _ = simdb0.AddCall(fbSIMD.InitMem(), symSIMD, nil)
				simdb0.Set(goir.Ret())
				pkg.AddFunc(fbSIMD)

				pkg.Freeze()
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

				// Category 3 checks: trailing swiftself, 0 tlsPtr, 0 getClosureCtx, 0 gTLS.
				goFn := cgu.Func("example.com/sstls.GoWork")
				if n := len(goFn.Spec.Sig.Params); n == 0 || !goFn.Spec.Sig.Params[n-1].IsSwiftSelf() || !goFn.Spec.Sig.Params[n-1].IsNonNull() || goFn.Spec.Sig.Params[n-1].DerefBytes != 64 {
					t.Fatalf("GoWork missing swiftself nonnull dereferenceable(64): %+v", goFn.Spec.Sig.Params)
				}
				if countCallSym(goFn, "runtime.tlsPtr") != 0 || countCallSym(goFn, "runtime.getClosureCtx") != 0 {
					t.Fatal("GoWork must have 0 runtime.tlsPtr and 0 runtime.getClosureCtx calls")
				}
				if hasSymAddr(goFn, "runtime.gTLS") {
					t.Fatal("GoWork must NOT reload runtime.gTLS")
				}

				// Category 1 checks: c_callback keeps C signature (no swiftself) and reloads gTLS once.
				cFn := cgu.Func("c_callback")
				for _, p := range cFn.Spec.Sig.Params {
					if p.IsSwiftSelf() {
						t.Fatalf("C callback must not take swiftself param: %+v", cFn.Spec.Sig.Params)
					}
				}
				if !hasSymAddr(cFn, "runtime.gTLS") {
					t.Fatal("C callback calling Go must reload runtime.gTLS")
				}

				// Category 2a checks: rtWorkerEntry keeps 0-param C signature and reloads gTLS.
				wFn := cgu.Func("runtime.rtWorkerEntry")
				if len(wFn.Spec.Sig.Params) != 0 {
					t.Fatalf("rtWorkerEntry must keep 0 params, got %+v", wFn.Spec.Sig.Params)
				}
				if !hasSymAddr(wFn, "runtime.gTLS") {
					t.Fatal("rtWorkerEntry must reload runtime.gTLS")
				}

				// Category 2b checks: rtSigHandler keeps 0 params and NEVER touches runtime.gTLS.
				sigFn := cgu.Func("runtime.rtSigHandler")
				if len(sigFn.Spec.Sig.Params) != 0 {
					t.Fatalf("rtSigHandler must keep 0 params, got %+v", sigFn.Spec.Sig.Params)
				}
				if hasSymAddr(sigFn, "runtime.gTLS") {
					t.Fatal("async-signal-safe rtSigHandler must NOT reference runtime.gTLS")
				}
				sawZeroDummy := false
				for vi := range sigFn.BlockAt(0).NumValues() {
					v := sigFn.BlockAt(0).Value(vi)
					if v.Op == lir.OpMemset {
						sawZeroDummy = true
					}
				}
				if !sawZeroDummy {
					t.Fatal("async-signal-safe rtSigHandler must zero-initialize local_dummy_tls via OpMemset")
				}

				// Category 2c checks: runtime.memmove / memclrNoHeapPointers omit swiftself and gTLS reload.
				mmFn := cgu.Func("runtime.memmove")
				if len(mmFn.Spec.Sig.Params) != 3 {
					t.Fatalf("runtime.memmove must keep 3 params without swiftself, got %+v", mmFn.Spec.Sig.Params)
				}
				for _, p := range mmFn.Spec.Sig.Params {
					if p.IsSwiftSelf() {
						t.Fatalf("runtime.memmove must not take swiftself param: %+v", mmFn.Spec.Sig.Params)
					}
				}
				if hasSymAddr(mmFn, "runtime.gTLS") {
					t.Fatal("runtime.memmove must NOT reference runtime.gTLS")
				}
				mcFn := cgu.Func("runtime.memclrNoHeapPointers")
				if len(mcFn.Spec.Sig.Params) != 2 {
					t.Fatalf("runtime.memclrNoHeapPointers must keep 2 params without swiftself, got %+v", mcFn.Spec.Sig.Params)
				}
				for _, p := range mcFn.Spec.Sig.Params {
					if p.IsSwiftSelf() {
						t.Fatalf("runtime.memclrNoHeapPointers must not take swiftself param: %+v", mcFn.Spec.Sig.Params)
					}
				}

				// Synthetic __llgo_simd_* decl and call must NOT receive swiftself.
				simdDecl := cgu.Func("__llgo_simd_vzeroupper")
				if len(simdDecl.Spec.Sig.Params) != 0 {
					t.Fatalf("__llgo_simd_vzeroupper must keep 0 params without swiftself, got %+v", simdDecl.Spec.Sig.Params)
				}
				callSIMDFn := cgu.Func("example.com/sstls.CallSIMD")
				for bi := range callSIMDFn.NumBlocks() {
					b := callSIMDFn.BlockAt(bi)
					for vi := range b.NumValues() {
						v := b.Value(vi)
						if v.Op == lir.OpCall && v.AuxSym == "__llgo_simd_vzeroupper" && v.NumArgs() != 0 {
							t.Fatalf("__llgo_simd_vzeroupper call must pass 0 args, got %d", v.NumArgs())
						}
					}
				}

				ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec, EmitIR: true})
				if err != nil {
					t.Fatalf("llvm.EmitIR: %v", err)
				}
				if !strings.Contains(ir, `ptr swiftself nonnull dereferenceable(64)`) {
					t.Fatalf("emitted IR missing swiftself nonnull dereferenceable(64):\n%s", ir)
				}
			})
		}
	})

	t.Run("StandaloneLeafCExportNoRuntimeTLS", func(t *testing.T) {
		spec, err := target.Resolve("linux", "amd64", "")
		if err != nil {
			t.Fatal(err)
		}
		pkg := goir.NewPackage("example.com/leafc", 8, 8)
		i64T := pkg.AddBasicType(goir.TypeInt64)
		leafSig := pkg.AddFuncType([]goir.TypeID{i64T}, []goir.TypeID{i64T}, directive.CallConvGo, false)
		cLeafSig := pkg.AddFuncType([]goir.TypeID{i64T}, []goir.TypeID{i64T}, directive.CallConvCdecl, false)
		fbLeaf := pkg.NewFuncBuilder("example.com/leafc.LeafId", leafSig)
		lb0 := fbLeaf.NewBlock()
		lb0.Set(goir.Ret(fbLeaf.Param(0)))
		pkg.AddFunc(fbLeaf)
		symLeaf := pkg.AddSymbol("example.com/leafc.LeafId")
		fbCLeaf := pkg.NewFuncBuilder("c_leaf_export", cLeafSig)
		clb0 := fbCLeaf.NewBlock()
		clres, _ := clb0.AddCall(fbCLeaf.InitMem(), symLeaf, []goir.TypeID{i64T}, fbCLeaf.Param(0))
		clb0.Set(goir.Ret(clres[0].ID()))
		pkg.AddFunc(fbCLeaf)
		pkg.Freeze()
		cgu, err := lower.Run(pkg, nil, lower.Options{Target: spec})
		if err != nil {
			t.Fatalf("lower.Run: %v", err)
		}
		if err := cgu.Verify(); err != nil {
			t.Fatalf("cgu.Verify: %v", err)
		}
		cLeafFn := cgu.Func("c_leaf_export")
		if hasSymAddr(cLeafFn, "runtime.gTLS") {
			t.Fatal("standalone pure-leaf C export must NOT reference runtime.gTLS")
		}
		for i := range cgu.Globals {
			if cgu.Globals[i].Sym == "runtime.gTLS" {
				t.Fatal("standalone pure-leaf CGU must NOT declare extern runtime.gTLS")
			}
		}
	})

	t.Run("NonSwiftSelfTargetsUntouched", func(t *testing.T) {
		for _, tc := range []struct {
			goos, goarch, preset string
		}{
			{"linux", "386", ""},
			{"wasip1", "wasm", ""},
			{"", "", "cortex-m3"},
		} {
			name := tc.goos + "_" + tc.goarch + tc.preset
			t.Run(name, func(t *testing.T) {
				spec, err := target.Resolve(tc.goos, tc.goarch, tc.preset)
				if err != nil {
					t.Fatal(err)
				}
				if lower.TargetSupportsSwiftSelfTLS(spec) {
					t.Fatalf("%s must NOT enable swiftself TLS", name)
				}
				pkg := goir.NewPackage("example.com/nosstls", spec.WordSize(), spec.PtrSize())
				i32T := pkg.AddBasicType(goir.TypeInt32)
				sig := pkg.AddFuncType([]goir.TypeID{i32T}, []goir.TypeID{i32T}, directive.CallConvGo, false)
				fb := pkg.NewFuncBuilder("example.com/nosstls.Id", sig)
				b0 := fb.NewBlock()
				b0.Set(goir.Ret(fb.Param(0)))
				pkg.AddFunc(fb)
				pkg.Freeze()
				cgu, err := lower.Run(pkg, nil, lower.Options{Target: spec})
				if err != nil {
					t.Fatalf("lower.Run: %v", err)
				}
				fn := cgu.Func("example.com/nosstls.Id")
				if len(fn.Spec.Sig.Params) != 1 || fn.Spec.Sig.Params[0].IsSwiftSelf() {
					t.Fatalf("non-swiftself target unexpectedly altered params: %+v", fn.Spec.Sig.Params)
				}
			})
		}
	})
}

func hasSymAddr(fn *lir.Func, sym string) bool {
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op == lir.OpSymAddr && v.AuxSym == sym {
				return true
			}
		}
	}
	return false
}
