package lower_test

import (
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

func TestLowerZeroSizedInterfaceBoxingElision(t *testing.T) {
	for _, tc := range []struct {
		goos, goarch, preset string
	}{
		{"darwin", "arm64", ""},
		{"linux", "amd64", ""},
		{"linux", "386", ""},
		{"wasip1", "wasm", ""},
		{"", "", "riscv32-none"},
	} {
		name := tc.goos + "_" + tc.goarch
		if tc.preset != "" {
			name = tc.preset
		}
		t.Run(name, func(t *testing.T) {
			spec, err := target.Resolve(tc.goos, tc.goarch, tc.preset)
			if err != nil {
				t.Fatalf("target.Resolve: %v", err)
			}
			pkg := goir.NewPackage("example.com/zbox", spec.WordSize(), spec.PtrSize())
			i64 := pkg.AddBasicType(goir.TypeInt64)
			emptyStructT := pkg.AddStructType("", nil)
			zeroArrT := pkg.AddArrayType(i64, 0)
			namedEmptyT := pkg.AddStructType("example.com/zbox.EmptyImpl", nil)
			nestedEmptyT := pkg.AddStructType("example.com/zbox.NestedEmpty", []goir.FieldDesc{
				{Name: "A", TypeID: emptyStructT},
				{Name: "B", TypeID: zeroArrT},
			})
			anyT := pkg.AddInterfaceType("", nil)
			mSig := pkg.AddFuncType(nil, []goir.TypeID{i64}, directive.CallConvGo, false)
			valuerT := pkg.AddInterfaceType("example.com/zbox.Valuer", []goir.MethodDesc{
				{Name: "Val", PkgPath: "example.com/zbox", SigID: mSig},
			})

			// Concrete method (example.com/zbox.EmptyImpl).Val() int64
			methSig := pkg.AddFuncType([]goir.TypeID{namedEmptyT}, []goir.TypeID{i64}, directive.CallConvGo, false)
			fbMeth := pkg.NewFuncBuilder("(example.com/zbox.EmptyImpl).Val", methSig)
			mb0 := fbMeth.NewBlock()
			mb0.Set(goir.Ret(mb0.AddConstInt(i64, 42).ID()))
			pkg.AddFunc(fbMeth)

			// 1. Escaping struct{} -> any (no FlagDStack)
			sigAny := pkg.AddFuncType(nil, []goir.TypeID{anyT}, directive.CallConvGo, false)
			fb1 := pkg.NewFuncBuilder("example.com/zbox.BoxEmptyStruct", sigAny)
			b1 := fb1.NewBlock()
			z1 := b1.AddOp(goir.OpConstZero, emptyStructT, ssa.NoValue, 0, 0, 0)
			r1, _ := b1.AddMemOp(goir.OpMakeIface, fb1.InitMem(), 0, 0, emptyStructT, []goir.TypeID{anyT}, z1.ID())
			b1.Set(goir.Ret(r1[0].ID()))
			pkg.AddFunc(fb1)

			// 2. Escaping [0]int64 -> any
			fb2 := pkg.NewFuncBuilder("example.com/zbox.BoxZeroArray", sigAny)
			b2 := fb2.NewBlock()
			z2 := b2.AddOp(goir.OpConstZero, zeroArrT, ssa.NoValue, 0, 0, 0)
			r2, _ := b2.AddMemOp(goir.OpMakeIface, fb2.InitMem(), 0, 0, zeroArrT, []goir.TypeID{anyT}, z2.ID())
			b2.Set(goir.Ret(r2[0].ID()))
			pkg.AddFunc(fb2)

			// 3. Escaping EmptyImpl{} -> non-empty interface Valuer
			sigValuer := pkg.AddFuncType(nil, []goir.TypeID{valuerT}, directive.CallConvGo, false)
			fb3 := pkg.NewFuncBuilder("example.com/zbox.BoxEmptyImpl", sigValuer)
			b3 := fb3.NewBlock()
			z3 := b3.AddOp(goir.OpConstZero, namedEmptyT, ssa.NoValue, 0, 0, 0)
			r3, _ := b3.AddMemOp(goir.OpMakeIface, fb3.InitMem(), 0, 0, namedEmptyT, []goir.TypeID{valuerT}, z3.ID())
			b3.Set(goir.Ret(r3[0].ID()))
			pkg.AddFunc(fb3)

			// 4. Non-escaping (FlagDStack) nested zero-sized struct -> any
			fb4 := pkg.NewFuncBuilder("example.com/zbox.BoxNestedEmptyStackFlag", sigAny)
			b4 := fb4.NewBlock()
			z4 := b4.AddOp(goir.OpConstZero, nestedEmptyT, ssa.NoValue, 0, 0, 0)
			r4, _ := b4.AddMemOp(goir.OpMakeIface, fb4.InitMem(), 0, 0, nestedEmptyT, []goir.TypeID{anyT}, z4.ID())
			r4[0].Arg(0).AddFlags(goir.FlagDStack)
			b4.Set(goir.Ret(r4[0].ID()))
			pkg.AddFunc(fb4)

			// 4b. Zero-sized OpMakeIface with AuxType==0 falls back to Arg(0).Type().
			fb4b := pkg.NewFuncBuilder("example.com/zbox.BoxEmptyNoAux", sigAny)
			b4b := fb4b.NewBlock()
			z4b := b4b.AddOp(goir.OpConstZero, emptyStructT, ssa.NoValue, 0, 0, 0)
			r4b, _ := b4b.AddMemOp(goir.OpMakeIface, fb4b.InitMem(), 0, 0, 0, []goir.TypeID{anyT}, z4b.ID())
			b4b.Set(goir.Ret(r4b[0].ID()))
			pkg.AddFunc(fb4b)

			// 5. Control: escaping non-zero int64 -> any MUST still call runtime.convT.
			sigInt := pkg.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{anyT}, directive.CallConvGo, false)
			fb5 := pkg.NewFuncBuilder("example.com/zbox.BoxInt64", sigInt)
			b5 := fb5.NewBlock()
			r5, _ := b5.AddMemOp(goir.OpMakeIface, fb5.InitMem(), 0, 0, i64, []goir.TypeID{anyT}, fb5.Param(0))
			b5.Set(goir.Ret(r5[0].ID()))
			pkg.AddFunc(fb5)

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
			if _, err := llvm.EmitIR(cgu, backend.Options{Target: spec}); err != nil {
				t.Fatalf("llvm.EmitIR: %v", err)
			}

			for _, sym := range []string{
				"example.com/zbox.BoxEmptyStruct",
				"example.com/zbox.BoxZeroArray",
				"example.com/zbox.BoxEmptyImpl",
				"example.com/zbox.BoxNestedEmptyStackFlag",
				"example.com/zbox.BoxEmptyNoAux",
			} {
				fn := cgu.Func(sym)
				if fn == nil {
					t.Fatalf("missing %s", sym)
				}
				if got := countLIRCalls(fn, "runtime.convT"); got != 0 {
					t.Fatalf("%s must not call runtime.convT, got %d", sym, got)
				}
				if got := countLIRCalls(fn, "runtime.gcAlloc") + countLIRCalls(fn, "runtime.gcAllocNoScan"); got != 0 {
					t.Fatalf("%s must not call gcAlloc*, got %d", sym, got)
				}
				if got := countLIROp(fn, lir.OpStackAlloc); got != 0 {
					t.Fatalf("%s must not allocate stack slots, got %d", sym, got)
				}
				if got := countCallPrefix(fn, "runtime.gcPush"); got != 0 {
					t.Fatalf("%s must not push GC shadow frame, got %d", sym, got)
				}
				sawZeroBase := false
				for bi := range fn.NumBlocks() {
					b := fn.Block(ssa.BlockID(bi))
					for vi := range b.NumValues() {
						v := b.Value(vi)
						if v.Op == lir.OpSymAddr && v.AuxSym == "runtime.gcZeroBase" {
							sawZeroBase = true
						}
					}
				}
				if !sawZeroBase {
					t.Fatalf("%s expected OpSymAddr runtime.gcZeroBase as interface data pointer", sym)
				}
			}

			fnInt := cgu.Func("example.com/zbox.BoxInt64")
			if got := countLIRCalls(fnInt, "runtime.convT"); got != 1 {
				t.Fatalf("BoxInt64 control must call runtime.convT once, got %d", got)
			}
		})
	}
}
