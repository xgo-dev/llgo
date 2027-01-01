package lower_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

func buildDeferRecoverTestPkg(t *testing.T, spec *target.Spec) *goir.Package {
	t.Helper()
	pkg := goir.NewPackage("example.com/retflag", spec.WordSize(), spec.PtrSize())
	i32T := pkg.AddBasicType(goir.TypeInt32)
	anyT := pkg.AddInterfaceType("any", nil)
	leafSig := pkg.AddFuncType([]goir.TypeID{i32T}, []goir.TypeID{i32T}, directive.CallConvGo, false)
	recSig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	callerSig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)

	// Pure leaf function (no panic, no defer, no recover).
	leaf := pkg.NewFuncBuilder("example.com/retflag.PureAdd", leafSig)
	lb := leaf.NewBlock()
	c1 := lb.AddConstInt(i32T, 1)
	sum := lb.AddOp(goir.OpAdd, i32T, ssa.NoValue, 0, 0, 0, leaf.Param(0), c1.ID())
	lb.Set(goir.Ret(sum.ID()))
	pkg.AddFunc(leaf)

	// Deferred handler calling recover().
	handler := pkg.NewFuncBuilder("example.com/retflag.Handler", recSig)
	hb := handler.NewBlock()
	_, _ = hb.AddMemOp(goir.OpRecover, handler.InitMem(), 0, 0, 0, []goir.TypeID{anyT})
	hb.Set(goir.Ret())
	pkg.AddFunc(handler)

	// Caller pushing defer Handler() and invoking panic(nil).
	caller := pkg.NewFuncBuilder("example.com/retflag.DoPanic", callerSig)
	cb := caller.NewBlock()
	handlerSym := pkg.AddSymbol("example.com/retflag.Handler")
	_, m1 := cb.AddMemOp(goir.OpDeferPush, caller.InitMem(), 0, handlerSym, 0, nil)
	nilAny := cb.AddOp(goir.OpConstZero, anyT, ssa.NoValue, 0, 0, 0)
	_, _ = cb.AddMemOp(goir.OpPanic, m1.ID(), 0, 0, 0, nil, nilAny.ID())
	cb.Set(goir.Unreachable())
	pkg.AddFunc(caller)

	if err := pkg.VerifyAndFreeze(); err != nil {
		t.Fatalf("pkg.VerifyAndFreeze: %v", err)
	}
	return pkg
}

func TestReturnFlagEHLoweringAcrossAllTargets(t *testing.T) {
	t.Run("WasmAndBareMetal", func(t *testing.T) {
		wasi, err := target.Resolve("wasip1", "wasm", "")
		if err != nil {
			t.Fatal(err)
		}
		cm3, err := target.Resolve("", "", "cortex-m3")
		if err != nil {
			t.Fatal(err)
		}
		win386, err := target.Resolve("windows", "386", "")
		if err != nil {
			t.Fatal(err)
		}
		winArm64, err := target.Resolve("windows", "arm64", "")
		if err != nil {
			t.Fatal(err)
		}

		for _, spec := range []*target.Spec{wasi, cm3, win386, winArm64} {
			pkg := buildDeferRecoverTestPkg(t, spec)
			rawSum := goir.ComputeSummary(pkg)
			facts := ipa.Analyze([]*goir.RawSummary{rawSum}, ipa.PlanOptions{EntryID: pkg.PkgPath()})

			cgu, err := lower.Run(pkg, facts, lower.Options{
				Target: spec,
				GCCaps: gc.GCModeCaps{},
			})
			if err != nil {
				t.Fatalf("lower.Run(%s): %v", spec.Triple, err)
			}

			for _, fn := range cgu.Funcs {
				if fn == nil || fn.NumBlocks() == 0 {
					continue
				}
				if !fn.Spec.HasAttr(lir.AttrNoUnwind) {
					t.Fatalf("%s: %s must carry AttrNoUnwind", spec.Triple, fn.Spec.Sym)
				}
				for bi := range fn.NumBlocks() {
					b := fn.BlockAt(bi)
					if b.Kind() == lir.BlockInvoke {
						t.Fatalf("%s: %s still contains BlockInvoke", spec.Triple, fn.Spec.Sym)
					}
					for vi := range b.NumValues() {
						v := fn.Value(b.ValueID(vi))
						if v.Op == lir.OpLandingPad || v.Op == lir.OpResume {
							t.Fatalf("%s: %s still contains %v", spec.Triple, fn.Spec.Sym, v.Op)
						}
					}
				}
			}

			pureFn := cgu.Func("example.com/retflag.PureAdd")
			if pureFn == nil {
				t.Fatalf("%s: missing PureAdd", spec.Triple)
			}
			for bi := range pureFn.NumBlocks() {
				b := pureFn.BlockAt(bi)
				for vi := range b.NumValues() {
					v := pureFn.Value(b.ValueID(vi))
					if v.Op == lir.OpSymAddr && (v.AuxSym == "runtime.gTLS" || v.AuxSym == "runtime.ehCallDepth") {
						t.Fatalf("%s: pure leaf PureAdd must not touch %s", spec.Triple, v.AuxSym)
					}
				}
			}

			ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec, EmitIR: true})
			if err != nil {
				t.Fatalf("llvm.EmitIR(%s): %v", spec.Triple, err)
			}
			for _, forbid := range []string{"invoke ", "landingpad ", "resume ", "personality "} {
				if strings.Contains(ir, forbid) {
					t.Fatalf("%s: LLVM IR must not contain %q:\n%s", spec.Triple, forbid, ir)
				}
			}
			wantSyms := []string{`runtime.ehTakeUnwind`}
			if spec.IsFreestanding() {
				wantSyms = append(wantSyms, `@"runtime.gTLS"`, `@"runtime.ehCallDepth"`)
			} else if spec.PtrSize() == 4 {
				wantSyms = append(wantSyms, `@"runtime.gTLS"`)
			}
			for _, want := range wantSyms {
				if !strings.Contains(ir, want) {
					t.Fatalf("%s: LLVM IR missing %s:\n%s", spec.Triple, want, ir)
				}
			}
		}
	})

	t.Run("NativePureGoUsesReturnFlagAndZeroLandingPads", func(t *testing.T) {
		for _, tc := range []struct{ goos, goarch string }{
			{"darwin", "arm64"},
			{"linux", "amd64"},
			{"windows", "amd64"},
		} {
			spec, err := target.Resolve(tc.goos, tc.goarch, "")
			if err != nil {
				t.Fatal(err)
			}
			pkg := buildDeferRecoverTestPkg(t, spec)
			rawSum := goir.ComputeSummary(pkg)
			facts := ipa.Analyze([]*goir.RawSummary{rawSum}, ipa.PlanOptions{EntryID: pkg.PkgPath()})

			cgu, err := lower.Run(pkg, facts, lower.Options{
				Target: spec,
				GCCaps: gc.ProfilePrecise.Caps(),
			})
			if err != nil {
				t.Fatalf("lower.Run(%s/%s): %v", tc.goos, tc.goarch, err)
			}
			for _, sym := range []string{"example.com/retflag.PureAdd", "example.com/retflag.Handler", "example.com/retflag.DoPanic"} {
				fn := cgu.Func(sym)
				if fn == nil {
					t.Fatalf("%s/%s: missing %s", tc.goos, tc.goarch, sym)
				}
				if !fn.Spec.HasAttr(lir.AttrNoUnwind) {
					t.Fatalf("%s/%s: %s must carry AttrNoUnwind under pure-Go Tier-2 Return-Flag", tc.goos, tc.goarch, sym)
				}
				if countBlockKind(fn, lir.BlockInvoke) != 0 || countOp(fn, lir.OpLandingPad) != 0 || countOp(fn, lir.OpResume) != 0 {
					t.Fatalf("%s/%s: %s must emit 0 invoke/lpad/resume", tc.goos, tc.goarch, sym)
				}
			}
			ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec, EmitIR: true})
			if err != nil {
				t.Fatalf("llvm.EmitIR(%s/%s): %v", tc.goos, tc.goarch, err)
			}
			for _, forbid := range []string{"invoke ", "landingpad ", "resume ", "__llgo_eh_personality"} {
				if strings.Contains(ir, forbid) {
					t.Fatalf("%s/%s: pure-Go Tier-2 IR must not contain %q:\n%s", tc.goos, tc.goarch, forbid, ir)
				}
			}
			for _, want := range []string{"getelementptr i8, ptr %", "i64 60", "runtime.ehTakeUnwind", "runtime.ehSetUnwind"} {
				if !strings.Contains(ir, want) {
					t.Fatalf("%s/%s: pure-Go Tier-2 IR missing %q:\n%s", tc.goos, tc.goarch, want, ir)
				}
			}
		}
	})
}

// blockEndsWithRetFlagUnwind reports whether b ends with a Tier-2 Return-Flag
// unwind check (BlockIf testing ehPending != 0) or unconditional unwind branch
// routing into an ehTakeUnwind / defer-unwind block.
func blockEndsWithRetFlagUnwind(fn *lir.Func, b *lir.Block) bool {
	if b.Kind() == lir.BlockInvoke {
		return true
	}
	if b.Kind() == lir.BlockIf && b.NumControls() == 1 && b.NumSuccs() == 2 {
		cond := fn.Value(b.Control(0))
		if cond.Op == lir.OpICmp && cond.AuxInt == lir.ICmpNE && cond.NumArgs() == 2 {
			ld := fn.Value(cond.ArgID(0))
			if ld.Op == lir.OpLoad && ld.NumArgs() >= 1 {
				ptr := fn.Value(ld.ArgID(0))
				if (ptr.Op == lir.OpFieldPtr && (ptr.AuxInt == 60 || ptr.AuxInt == 32)) ||
					(ptr.Op == lir.OpSymAddr && ptr.AuxSym == "runtime.gTLS") {
					return true
				}
			}
		}
	}
	if b.Kind() == lir.BlockPlain && b.NumSuccs() == 1 {
		sb := fn.Block(b.Succ(0))
		for vi := range sb.NumValues() {
			sv := sb.Value(vi)
			if sv.Op == lir.OpCall && (sv.AuxSym == "runtime.ehTakeUnwind" || sv.AuxSym == "runtime.gcPop") {
				return true
			}
			if sv.Op == lir.OpSymAddr && sv.AuxSym == "runtime.ehFaultAnchorFlag" {
				return true
			}
		}
		if sb.Kind() == lir.BlockRet {
			return true
		}
	}
	return false
}
