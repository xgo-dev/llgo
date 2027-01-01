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
	pkg := goir.NewPackage("example.com/fseh", spec.WordSize(), spec.PtrSize())
	i32T := pkg.AddBasicType(goir.TypeInt32)
	anyT := pkg.AddInterfaceType("any", nil)
	leafSig := pkg.AddFuncType([]goir.TypeID{i32T}, []goir.TypeID{i32T}, directive.CallConvGo, false)
	recSig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	callerSig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)

	// Pure leaf function (no panic, no defer, no recover).
	leaf := pkg.NewFuncBuilder("example.com/fseh.PureAdd", leafSig)
	lb := leaf.NewBlock()
	c1 := lb.AddConstInt(i32T, 1)
	sum := lb.AddOp(goir.OpAdd, i32T, ssa.NoValue, 0, 0, 0, leaf.Param(0), c1.ID())
	lb.Set(goir.Ret(sum.ID()))
	pkg.AddFunc(leaf)

	// Deferred handler calling recover().
	handler := pkg.NewFuncBuilder("example.com/fseh.Handler", recSig)
	hb := handler.NewBlock()
	_, _ = hb.AddMemOp(goir.OpRecover, handler.InitMem(), 0, 0, 0, []goir.TypeID{anyT})
	hb.Set(goir.Ret())
	pkg.AddFunc(handler)

	// Caller pushing defer Handler() and invoking panic(nil).
	caller := pkg.NewFuncBuilder("example.com/fseh.DoPanic", callerSig)
	cb := caller.NewBlock()
	handlerSym := pkg.AddSymbol("example.com/fseh.Handler")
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

func TestFreestandingEHLoweringEliminatesDwarfEHAndLeavesDarwinUntouched(t *testing.T) {
	t.Run("WasmAndBareMetal", func(t *testing.T) {
		specs := []*target.Spec{}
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
		specs = append(specs, wasi, cm3, win386, winArm64)

		for _, spec := range specs {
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
					t.Fatalf("%s: %s must carry AttrNoUnwind after freestanding EH lowering", spec.Triple, fn.Spec.Sym)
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

			// PureAdd must have zero references to ehUnwindPtr or ehCallDepth.
			pureFn := cgu.Func("example.com/fseh.PureAdd")
			if pureFn == nil {
				t.Fatalf("%s: missing PureAdd", spec.Triple)
			}
			for bi := range pureFn.NumBlocks() {
				b := pureFn.BlockAt(bi)
				for vi := range b.NumValues() {
					v := pureFn.Value(b.ValueID(vi))
					if v.Op == lir.OpSymAddr && (v.AuxSym == "runtime.ehUnwindPtr" || v.AuxSym == "runtime.ehCallDepth") {
						t.Fatalf("%s: pure leaf PureAdd must not touch %s", spec.Triple, v.AuxSym)
					}
				}
			}

			// Emit LLVM IR and confirm zero invoke/landingpad/resume/personality.
			ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec, EmitIR: true})
			if err != nil {
				t.Fatalf("llvm.EmitIR(%s): %v", spec.Triple, err)
			}
			for _, forbid := range []string{"invoke ", "landingpad ", "resume ", "personality "} {
				if strings.Contains(ir, forbid) {
					t.Fatalf("%s: LLVM IR must not contain %q:\n%s", spec.Triple, forbid, ir)
				}
			}
			for _, want := range []string{`@"runtime.ehUnwindPtr"`, `@"runtime.ehCallDepth"`} {
				if !strings.Contains(ir, want) {
					t.Fatalf("%s: LLVM IR missing %s:\n%s", spec.Triple, want, ir)
				}
			}
		}
	})

	t.Run("DarwinRemainsDwarfEH", func(t *testing.T) {
		darwinSpec, err := target.Resolve("darwin", "arm64", "")
		if err != nil {
			t.Fatal(err)
		}
		pkg := buildDeferRecoverTestPkg(t, darwinSpec)
		cgu, err := lower.Run(pkg, nil, lower.Options{
			Target: darwinSpec,
			GCCaps: gc.GCModeCaps{},
		})
		if err != nil {
			t.Fatalf("lower.Run(darwin/arm64): %v", err)
		}
		doPanic := cgu.Func("example.com/fseh.DoPanic")
		if doPanic == nil {
			t.Fatal("missing DoPanic")
		}
		hasInvoke := false
		for bi := range doPanic.NumBlocks() {
			if doPanic.BlockAt(bi).Kind() == lir.BlockInvoke {
				hasInvoke = true
				break
			}
		}
		if !hasInvoke {
			t.Fatal("darwin/arm64 DoPanic must keep BlockInvoke for DWARF EH")
		}
	})
}
