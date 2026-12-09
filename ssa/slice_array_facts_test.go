package ssa_test

import (
	"go/token"
	"go/types"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/optlevel"
	"github.com/xgo-dev/llgo/ssa"
	"github.com/xgo-dev/llgo/ssa/ssatest"
	"github.com/xgo-dev/llvm"
)

// Use ordinary Go slice operations so the regression test also covers callers
// outside SIMD. The unchecked path cannot rely on len <= cap.
func TestFixedWidthSliceFacts(t *testing.T) {
	for _, tc := range []struct {
		name      string
		level     optlevel.Level
		unchecked bool
	}{
		{"O2", optlevel.O2, false},
		{"O3", optlevel.O3, false},
		{"O2_unchecked", optlevel.O2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prog := ssatest.NewProgram(t, &ssa.Target{OptLevel: tc.level})
			t.Cleanup(prog.Dispose)
			prog.DisableBoundsChecks(tc.unchecked)
			pkg := prog.NewPackage("bounds", "example.com/bounds")
			elem := types.Typ[types.Byte]
			params := types.NewTuple(
				types.NewVar(0, nil, "s", types.NewSlice(elem)),
				types.NewVar(0, nil, "i", types.Typ[types.Int]),
			)
			for _, probe := range []struct {
				name            string
				width, arrayLen int64
			}{
				{"nonNil", 4, 4}, // (*[4]byte)(s[i:i+4]) == nil
				{"block", 4, 0},  // address of a nonempty block
				{"empty", 0, 0},  // an empty block may have residual capacity
			} {
				arrayPtr := types.NewPointer(types.NewArray(elem, probe.arrayLen))
				var result types.Type = arrayPtr
				if probe.name == "nonNil" {
					result = types.Typ[types.Bool]
				}
				results := types.NewTuple(types.NewVar(0, nil, "", result))
				fn := pkg.NewFunc(probe.name, types.NewSignatureType(nil, nil, nil, params, results, false), ssa.GoDecl)
				b := fn.MakeBody(1)
				s, i := fn.Param(0), fn.Param(1)
				hi := b.BinOp(token.ADD, i, prog.IntVal(uint64(probe.width), prog.Int()))
				sub := b.Slice(s, i, hi, ssa.Nil)
				ptr := b.SliceToArrayPointer(sub, prog.Type(arrayPtr, ssa.GoDecl))
				if probe.name == "nonNil" {
					ptr = b.BinOp(token.EQL, ptr, prog.Nil(ptr.Type))
				}
				b.Return(ptr)
				b.EndBuild()
			}
			mod := pkg.Module()
			pbo := llvm.NewPassBuilderOptions()
			defer pbo.Dispose()
			if err := mod.RunPasses("default<O2>", prog.TargetMachine(), pbo); err != nil {
				t.Fatal(err)
			}
			nonNil := mod.NamedFunction("nonNil").String()
			if got := strings.Contains(nonNil, "icmp eq ptr") || strings.Contains(nonNil, "icmp ne ptr"); got != tc.unchecked {
				t.Errorf("unexpected nil check:\n%s", nonNil)
			}
			for _, name := range []string{"block", "empty"} {
				ir := mod.NamedFunction(name).String()
				if got := strings.Contains(ir, "select i1"); got != (name == "empty" || tc.unchecked) {
					t.Errorf("unexpected address selection in %s:\n%s", name, ir)
				}
			}
		})
	}
}
