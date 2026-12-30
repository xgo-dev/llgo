package ssa_test

import (
	"go/types"
	"regexp"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/optlevel"
	"github.com/xgo-dev/llgo/ssa"
	"github.com/xgo-dev/llgo/ssa/ssatest"
	"github.com/xgo-dev/llvm"
)

func TestBoundsCheckModesIR(t *testing.T) {
	checked := boundsCheckModeIR(t, false)
	unchecked := boundsCheckModeIR(t, true)

	for _, helper := range []string{
		"PanicIndex",
		"StringSlice",
		"NewSlice2",
		"NewSlice3Bounds",
		"PanicSliceConvert",
	} {
		if !strings.Contains(checked, helper) {
			t.Errorf("checked IR does not contain %q", helper)
		}
		if strings.Contains(unchecked, helper) {
			t.Errorf("unchecked IR contains %q", helper)
		}
	}
	if !strings.Contains(unchecked, "AssertNilDeref") {
		t.Error("unchecked *array slice lost its nil check")
	}
	panicPath := regexp.MustCompile(`(?m)^[ \t]+br i1 %[0-9]+, label %(_llgo_[0-9]+), label %_llgo_[0-9]+\n\n(_llgo_[0-9]+):.*\n[ \t]+call void @"[^"]*PanicIndex(?:Site)?"\([^\n]*\)\n[ \t]+unreachable$`)
	match := panicPath.FindStringSubmatch(checked)
	if len(match) == 0 || match[1] != match[2] {
		t.Error("checked IR does not isolate PanicIndexSite in a non-returning failure branch")
	}
	if got := strings.Count(unchecked, "select i1"); got < 4 {
		t.Errorf("unchecked IR contains %d select operations, want at least 4", got)
	}
}

// A wide unsigned high bound on 386 can have a valid low word. The
// slicing fast path must compare the original i64 before using that word.
func TestTwoIndexSliceFastPath(t *testing.T) {
	for _, level := range []optlevel.Level{optlevel.O0, optlevel.O1, optlevel.O2, optlevel.O3, optlevel.Os, optlevel.Oz} {
		t.Run(level.String(), func(t *testing.T) {
			prog := ssatest.NewProgram(t, &ssa.Target{GOOS: "windows", GOARCH: "386", OptLevel: level})
			t.Cleanup(prog.Dispose)
			slice := types.NewSlice(types.Typ[types.Int32])
			params := types.NewTuple(
				types.NewVar(0, nil, "s", slice),
				types.NewVar(0, nil, "i", types.Typ[types.Int]),
				types.NewVar(0, nil, "j", types.Typ[types.Uint64]),
			)
			result := types.NewTuple(types.NewVar(0, nil, "", slice))
			pkg := prog.NewPackage("bounds", "example.com/bounds")
			fn := pkg.NewFunc("slice", types.NewSignatureType(nil, nil, nil, params, result, false), ssa.GoDecl)
			b := fn.MakeBody(1)
			b.Return(b.Slice(fn.Param(0), fn.Param(1), fn.Param(2), ssa.Expr{}))
			b.EndBuild()
			function := pkg.Module().NamedFunction(fn.Name())
			helper := pkg.Module().NamedFunction(ssa.PkgRuntime + ".NewSlice2")
			if helper.IsNil() || helper.FirstUse().IsNil() || !helper.FirstUse().NextUse().IsNil() {
				t.Fatalf("expected one NewSlice2 call:\n%s", function)
			}
			call := helper.FirstUse().User()
			block := call.InstructionParent()
			entry := function.EntryBasicBlock()
			if level != optlevel.O2 && level != optlevel.O3 {
				if block != entry {
					t.Fatalf("expected the runtime to construct the slice:\n%s", function)
				}
				return
			}
			branch := entry.LastInstruction()
			if branch.InstructionOpcode() != llvm.CondBr || branch.SuccessorsCount() != 2 ||
				branch.Successor(0) != block || block.LastInstruction().InstructionOpcode() != llvm.Ret {
				t.Fatalf("expected the failing bounds check to end at NewSlice2:\n%s", function)
			}
			// Check the branch's operands against the full-width index and the
			// values passed to the runtime, regardless of comparison order.
			failed := branch.Operand(0)
			if failed.IsABinaryOperator().IsNil() || failed.InstructionOpcode() != llvm.Or {
				t.Fatalf("expected a branch on either invalid bound:\n%s", function)
			}
			high := function.Param(2)
			var aboveCap, aboveHigh bool
			for i := 0; i < failed.OperandsCount(); i++ {
				cmp := failed.Operand(i)
				if cmp.IsAICmpInst().IsNil() || cmp.IntPredicate() != llvm.IntUGT {
					continue
				}
				left, right := cmp.Operand(0), cmp.Operand(1)
				if left == high && (!right.IsASExtInst().IsNil() || !right.IsAZExtInst().IsNil()) && right.Operand(0) == call.Operand(2) {
					aboveCap = true
				}
				if left == call.Operand(3) && right == high {
					aboveHigh = true
				}
			}
			if !aboveCap || !aboveHigh {
				t.Fatalf("expected unsigned high > cap or low > high with the original high bound:\n%s", function)
			}
		})
	}
}

func TestStringSliceIndexABI(t *testing.T) {
	for _, arch := range []string{"amd64", "386"} {
		t.Run(arch, func(t *testing.T) {
			t.Setenv("GOOS", "windows")
			t.Setenv("GOARCH", arch)
			prog := ssatest.NewProgram(t, &ssa.Target{GOOS: "windows", GOARCH: arch})
			t.Cleanup(prog.Dispose)
			for _, test := range []struct {
				name               string
				low, high          types.BasicKind
				omitLow, omitHigh  bool
				native32, native64 bool
			}{
				{"native", types.Int, types.Int, false, false, true, true},
				{"narrow", types.Int8, types.Int16, false, false, true, true},
				{"wideLow", types.Int64, types.Int, false, false, false, true},
				{"wideHigh", types.Int, types.Int64, false, false, false, true},
				{"unsignedLow", types.Uint, types.Int, false, false, false, false},
				{"unsignedHigh", types.Int, types.Uint, false, false, false, false},
				{"wideUnsignedLow", types.Uint64, types.Int, false, false, false, false},
				{"wideUnsignedHigh", types.Int, types.Uint64, false, false, false, false},
				{"omittedLow", types.Int64, types.Int, true, false, true, true},
				{"omittedHigh", types.Int, types.Int64, false, true, true, true},
				{"omittedBoth", types.Int64, types.Int64, true, true, true, true},
			} {
				t.Run(test.name, func(t *testing.T) {
					params := types.NewTuple(
						types.NewVar(0, nil, "s", types.Typ[types.String]),
						types.NewVar(0, nil, "low", types.Typ[test.low]),
						types.NewVar(0, nil, "high", types.Typ[test.high]),
					)
					results := types.NewTuple(types.NewVar(0, nil, "", types.Typ[types.String]))
					sig := types.NewSignatureType(nil, nil, nil, params, results, false)
					pkg := prog.NewPackage("bounds", "example.com/bounds/"+test.name)
					fn := pkg.NewFunc(test.name, sig, ssa.GoDecl)
					b := fn.MakeBody(1)
					low, high := fn.Param(1), fn.Param(2)
					if test.omitLow {
						low = ssa.Expr{}
					}
					if test.omitHigh {
						high = ssa.Expr{}
					}
					b.Return(b.Slice(fn.Param(0), low, high, ssa.Expr{}))
					b.EndBuild()
					want, other := "StringSlice2", "StringSlice"
					if (arch == "386" && test.native32) || (arch == "amd64" && test.native64) {
						want, other = other, want
					}
					ir := pkg.String()
					if !strings.Contains(ir, want+"\"(") || strings.Contains(ir, other+"\"(") {
						t.Fatalf("string slice must use %s without truncating or reinterpreting its indices:\n%s", want, ir)
					}
				})
			}
		})
	}
}

func TestSignedIndexUsesUnsignedCompare(t *testing.T) {
	prog := ssatest.NewProgram(t, nil)
	t.Cleanup(prog.Dispose)

	byteSlice := types.NewSlice(types.Typ[types.Byte])
	byteArray := types.NewArray(types.Typ[types.Byte], 4)
	byteArrayPtr := types.NewPointer(byteArray)
	params := types.NewTuple(
		types.NewVar(0, nil, "slice", byteSlice),
		types.NewVar(0, nil, "array", byteArrayPtr),
		types.NewVar(0, nil, "idx", types.Typ[types.Int]),
		types.NewVar(0, nil, "uidx", types.Typ[types.Uint]),
	)
	sig := types.NewSignatureType(nil, nil, nil, params, nil, false)
	pkg := prog.NewPackage("bounds", "example.com/bounds")
	fn := pkg.NewFunc("signedIndex", sig, ssa.GoDecl)
	b := fn.MakeBody(1)
	b.IndexAddr(fn.Param(0), fn.Param(2))
	b.IndexAddr(fn.Param(1), fn.Param(2))
	b.IndexAddr(fn.Param(0), fn.Param(3))
	b.Return()
	b.EndBuild()

	ir := pkg.String()
	if strings.Contains(ir, "icmp slt") {
		t.Errorf("signed index still emits a separate min check:\n%s", ir)
	}
	if strings.Contains(ir, "or i1") {
		t.Errorf("signed index still ors min and max checks:\n%s", ir)
	}
	// All three IndexAddr sites use function parameters, so indexNeedsCheck
	// cannot fold any of them away.
	if got := strings.Count(ir, "icmp uge"); got != 3 {
		t.Errorf("signed/unsigned index IR contains %d icmp uge, want 3:\n%s", got, ir)
	}
	// Both the signed and the unsigned site carry the fail block's address
	// through PanicIndexSite (see checkIndex's non-extended emit).
	if !strings.Contains(ir, "PanicIndexSite\"") {
		t.Errorf("index IR does not call PanicIndexSite:\n%s", ir)
	}
}

func TestSliceHighBoundIR(t *testing.T) {
	t.Setenv("GOOS", "windows")
	t.Setenv("GOARCH", "386")
	prog := ssatest.NewProgram(t, &ssa.Target{GOOS: "windows", GOARCH: "386"})
	t.Cleanup(prog.Dispose)

	sliceType := types.NewSlice(types.Typ[types.Byte])
	for _, kind := range []types.BasicKind{types.Int, types.Uint, types.Uint64} {
		highType := types.Typ[kind]
		t.Run(highType.Name(), func(t *testing.T) {
			params := types.NewTuple(
				types.NewVar(0, nil, "s", sliceType),
				types.NewVar(0, nil, "hi", highType),
			)
			results := types.NewTuple(types.NewVar(0, nil, "", sliceType))
			sig := types.NewSignatureType(nil, nil, nil, params, results, false)
			pkg := prog.NewPackage("bounds", "example.com/bounds/"+highType.Name())
			fn := pkg.NewFunc("reslice", sig, ssa.GoDecl)
			b := fn.MakeBody(1)
			const panicSite = ".Lreslice_panic_site:"
			b.PanicSite = func(b ssa.Builder) { b.InlineAsmNoDebug(panicSite) }
			slice, high := fn.Param(0).SetName("slice"), fn.Param(1).SetName("high")
			b.Return(b.Slice(slice, ssa.Expr{}, high, ssa.Expr{}))
			b.EndBuild()

			ir := pkg.String()
			if kind == types.Uint64 {
				if strings.Contains(ir, panicSite) {
					t.Fatalf("wide-index fallback unexpectedly emitted a reslice panic site:\n%s", ir)
				}
				if strings.Contains(ir, "icmp ugt i32") || !strings.Contains(ir, "i64 0, i64 %high, i1 true, i1 false") {
					t.Fatalf("wide bound must reach the runtime check without truncation:\n%s", ir)
				}
				return
			}
			if !strings.Contains(ir, "icmp ugt i32 %high,") || !strings.Contains(ir, `Slice" %slice, i32 %high, 1`) {
				t.Fatalf("native bound must be checked inline and only replace the length field:\n%s", ir)
			}
			branch := pkg.Module().NamedFunction("reslice").EntryBasicBlock().LastInstruction()
			if branch.SuccessorsCount() != 2 {
				t.Fatalf("expected a conditional reslice bounds check:\n%s", ir)
			}
			failureBlock := branch.Successor(0)
			if failureBlock.LastInstruction().InstructionOpcode() != llvm.Ret {
				t.Fatalf("native reslice failure must retain a formal return:\n%s", ir)
			}
			failure := failureBlock.AsValue().String()
			beforeCall, _, found := strings.Cut(failure, ".NewSlice2\"(")
			if !found || !strings.Contains(beforeCall, panicSite) || strings.Count(ir, panicSite) != 1 {
				t.Fatalf("expected one panic site before NewSlice2 in the failure block:\n%s", ir)
			}
		})
	}
}

func TestWideIndexBoundsCheck386(t *testing.T) {
	t.Setenv("GOOS", "windows")
	t.Setenv("GOARCH", "386")
	prog := ssatest.NewProgram(t, &ssa.Target{GOOS: "windows", GOARCH: "386"})
	t.Cleanup(prog.Dispose)

	byteSlice := types.NewSlice(types.Typ[types.Byte])
	params := types.NewTuple(
		types.NewVar(0, nil, "slice", byteSlice),
		types.NewVar(0, nil, "unsigned", types.Typ[types.Uint64]),
		types.NewVar(0, nil, "signed", types.Typ[types.Int64]),
	)
	sig := types.NewSignatureType(nil, nil, nil, params, nil, false)
	pkg := prog.NewPackage("bounds", "example.com/bounds")
	fn := pkg.NewFunc("wideIndex", sig, ssa.GoDecl)
	b := fn.MakeBody(1)
	b.IndexAddr(fn.Param(0), fn.Param(1))
	b.IndexAddr(fn.Param(0), fn.Param(2))
	b.Return()
	b.EndBuild()

	ir := pkg.String()
	for _, want := range []string{
		"icmp uge i64",
		"lshr i64",
		"PanicExtendIndexU\"",
		"PanicExtendIndex\"",
		"trunc i64",
		"getelementptr inbounds i8",
	} {
		if !strings.Contains(ir, want) {
			t.Errorf("386 wide-index IR does not contain %q:\n%s", want, ir)
		}
	}
	if strings.Index(ir, "icmp uge i64") > strings.Index(ir, "trunc i64") {
		t.Errorf("386 wide index is truncated before its bounds comparison:\n%s", ir)
	}
}

func boundsCheckModeIR(t *testing.T, disable bool) string {
	t.Helper()
	prog := ssatest.NewProgram(t, nil)
	t.Cleanup(prog.Dispose)
	prog.DisableBoundsChecks(disable)

	byteSlice := types.NewSlice(types.Typ[types.Byte])
	byteArray := types.NewArray(types.Typ[types.Byte], 4)
	byteArrayPtr := types.NewPointer(byteArray)
	params := types.NewTuple(
		types.NewVar(0, nil, "str", types.Typ[types.String]),
		types.NewVar(0, nil, "slice", byteSlice),
		types.NewVar(0, nil, "array", byteArrayPtr),
		types.NewVar(0, nil, "low", types.Typ[types.Int]),
		types.NewVar(0, nil, "high", types.Typ[types.Int]),
		types.NewVar(0, nil, "max", types.Typ[types.Int]),
	)
	sig := types.NewSignatureType(nil, nil, nil, params, nil, false)
	pkg := prog.NewPackage("bounds", "example.com/bounds")
	fn := pkg.NewFunc("modes", sig, ssa.GoDecl)
	b := fn.MakeBody(1)

	str := fn.Param(0)
	slice := fn.Param(1)
	array := fn.Param(2)
	low := fn.Param(3)
	high := fn.Param(4)
	max := fn.Param(5)
	none := ssa.Expr{}

	b.Index(str, low, nil)
	b.IndexAddr(slice, low)
	b.Slice(str, low, high, none)
	b.Slice(slice, none, high, none)
	b.Slice(slice, low, high, none)
	b.Slice(slice, low, high, max)
	b.Slice(array, none, none, none)
	b.SliceToArrayPointer(slice, prog.Type(byteArrayPtr, ssa.GoDecl))
	b.Return()
	b.EndBuild()
	return pkg.String()
}

func TestBoundsCheckFallbackWithoutPanicIndexSite(t *testing.T) {
	// Older runtime roots may not define the optional PanicIndexSite entry.
	// Bounds checks must still lower to the standard signed/unsigned panic
	// helpers instead of panicking during compilation.
	prog := ssa.NewProgram(&ssa.Target{GOOS: "linux", GOARCH: "386"})
	t.Cleanup(prog.Dispose)
	rt := types.NewPackage(ssa.PkgRuntime, "runtime")
	addPanic := func(name string, idxType types.Type) {
		params := types.NewTuple(
			types.NewVar(0, nil, "x", idxType),
			types.NewVar(0, nil, "y", types.Typ[types.Int]),
		)
		sig := types.NewSignatureType(nil, nil, nil, params, nil, false)
		rt.Scope().Insert(types.NewFunc(0, rt, name, sig))
	}
	addPanic("PanicIndex", types.Typ[types.Int])
	addPanic("PanicIndexU", types.Typ[types.Uint])
	nilSig := types.NewSignatureType(nil, nil, nil,
		types.NewTuple(types.NewVar(0, nil, "b", types.Typ[types.Bool])), nil, false)
	rt.Scope().Insert(types.NewFunc(0, rt, "AssertNilDeref", nilSig))
	prog.SetRuntime(rt)

	pkg := prog.NewPackage("bounds", "example.com/bounds")
	for _, tc := range []struct {
		name string
		idx  types.Type
		want string
	}{
		{"signed", types.Typ[types.Int], "PanicIndex\""},
		{"unsigned", types.Typ[types.Uint], "PanicIndexU\""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			params := types.NewTuple(
				types.NewVar(0, nil, "a", types.NewPointer(types.NewArray(types.Typ[types.Byte], 4))),
				types.NewVar(0, nil, "i", tc.idx),
			)
			sig := types.NewSignatureType(nil, nil, nil, params, nil, false)
			fn := pkg.NewFunc("check_"+tc.name, sig, ssa.GoDecl)
			b := fn.MakeBody(1)
			b.IndexAddr(fn.Param(0), fn.Param(1))
			b.Return()
			b.EndBuild()
			ir := pkg.String()
			if !strings.Contains(ir, tc.want) {
				t.Fatalf("fallback IR missing %s:\n%s", tc.want, ir)
			}
			if strings.Contains(ir, "PanicIndexSite") {
				t.Fatalf("fallback IR unexpectedly references PanicIndexSite:\n%s", ir)
			}
		})
	}
}
