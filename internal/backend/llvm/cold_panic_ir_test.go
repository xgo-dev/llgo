package llvm_test

import (
	"regexp"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// TestEmitColdCallAttrAndBranchWeightsMD verifies that FlagCold emits the LLVM
// cold call-site attribute on direct calls, indirect calls, and invokes, and
// that FlagLikely/FlagUnlikely and llvm.expect.i1 branches attach !prof
// branch_weights metadata without colliding with DWARF debug metadata IDs.
func TestEmitColdCallAttrAndBranchWeightsMD(t *testing.T) {
	buildCGU := func(withDebug bool) *lir.CGU {
		cgu := lir.NewCGU("demo.coldpanic", 8)
		voidT := cgu.AddType(lir.PhysVoid, 0, 1)
		ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
		i1T := cgu.AddType(lir.PhysI1, 1, 1)
		i64T := cgu.AddType(lir.PhysI64, 8, 8)

		if withDebug {
			cgu.Debug = &lir.DebugInfo{
				Producer:     "llgo-test",
				UnitName:     "demo.coldpanic",
				AddrSize:     8,
				DWARFVersion: 4,
				Files:        []string{"/tmp/cold.go"},
				Subprograms: []lir.DebugSubprogram{
					{
						Sym:         "demo.ColdBranches",
						LinkageName: "demo.ColdBranches",
						IsDefined:   true,
						Loc:         lir.SrcLoc{FileIdx: 1, Line: 10, Col: 1},
						Line:        10,
					},
				},
			}
		}

		fn := cgu.AddFunc(lir.FuncSpec{
			Sym: "demo.ColdBranches",
			Sig: lir.FuncSig{
				Params:  []lir.ParamSpec{{TypeID: i64T}, {TypeID: ptrT}},
				Results: []lir.TypeID{i64T},
			},
		})
		bEntry := fn.AddBlock()
		bColdDirect := fn.AddBlock()
		bCheck2 := fn.AddBlock()
		bColdInvoke := fn.AddBlock()
		bInvokeNorm := fn.AddBlock()
		bLPad := fn.AddBlock()
		bRet := fn.AddBlock()

		argX := fn.AddValue(bEntry, lir.OpParam, i64T, 0, "")
		argFn := fn.AddValue(bEntry, lir.OpParam, ptrT, 1, "")
		c0 := fn.AddValue(bEntry, lir.OpConstInt, i64T, 0, "")
		c100 := fn.AddValue(bEntry, lir.OpConstInt, i64T, 100, "")

		// Guard 1: FlagUnlikely branch (x < 0 is cold).
		isNeg := fn.AddValue(bEntry, lir.OpICmp, i1T, lir.ICmpSLT, "", argX, c0)
		fn.Value(isNeg).AddFlags(lir.FlagUnlikely)
		if withDebug {
			fn.Value(isNeg).SetLoc(lir.SrcLoc{FileIdx: 1, Line: 11, Col: 5})
		}
		fn.SetBlock(bEntry, lir.BlockIf, []ssa.ValueID{isNeg}, []ssa.BlockID{bColdDirect, bCheck2})

		// Cold block 1: direct + indirect cold calls.
		cDir := fn.AddValue(bColdDirect, lir.OpCall, voidT, 0, "ext.cold_panic", argX)
		fn.Value(cDir).AddFlags(lir.FlagCold)
		cInd := fn.AddValue(bColdDirect, lir.OpCallIndirect, voidT, 0, "", argFn, argX)
		fn.Value(cInd).AddFlags(lir.FlagCold)
		fn.SetBlock(bColdDirect, lir.BlockUnreachable, nil, nil)

		// Guard 2: llvm.expect.i1 expecting true (x < 100 is likely).
		inRange := fn.AddValue(bCheck2, lir.OpICmp, i1T, lir.ICmpSLT, "", argX, c100)
		cTrue := fn.AddValue(bCheck2, lir.OpConstInt, i1T, 1, "")
		expTrue := fn.AddValue(bCheck2, lir.OpLLVMIntrinsic, i1T, 0, "llvm.expect.i1", inRange, cTrue)
		fn.SetBlock(bCheck2, lir.BlockIf, []ssa.ValueID{expTrue}, []ssa.BlockID{bRet, bColdInvoke})

		// Cold block 2: cold invoke with cleanup landingpad.
		cInv := fn.AddValue(bColdInvoke, lir.OpCall, voidT, 0, "ext.cold_invoke", argX)
		fn.Value(cInv).AddFlags(lir.FlagCold)
		fn.SetBlock(bColdInvoke, lir.BlockInvoke, []ssa.ValueID{cInv}, []ssa.BlockID{bInvokeNorm, bLPad})
		fn.SetBlock(bInvokeNorm, lir.BlockUnreachable, nil, nil)

		lp := fn.AddValue(bLPad, lir.OpLandingPad, ptrT, 0, "__llgo_eh_personality")
		fn.Value(lp).AddFlags(lir.FlagCleanup)
		_ = fn.AddValue(bLPad, lir.OpResume, voidT, 0, "", lp)
		fn.SetBlock(bLPad, lir.BlockUnreachable, nil, nil)

		c1 := fn.AddValue(bRet, lir.OpConstInt, i64T, 1, "")
		res := fn.AddValue(bRet, lir.OpIAdd, i64T, 0, "", argX, c1)
		fn.SetBlock(bRet, lir.BlockRet, []ssa.ValueID{res}, nil)

		if err := cgu.Verify(); err != nil {
			t.Fatalf("cgu.Verify(debug=%t): %v", withDebug, err)
		}
		return cgu
	}

	host := hostTargetSpec()
	be, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	defer be.Close()

	mdDefRE := regexp.MustCompile(`(?m)^!(\d+) = `)

	for _, tc := range []struct {
		name      string
		withDebug bool
	}{
		{"NoDebug", false},
		{"WithDWARF", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cgu := buildCGU(tc.withDebug)
			opts := backend.Options{
				Target:    host,
				DebugInfo: tc.withDebug,
			}
			ir, err := llvm.EmitIR(cgu, opts)
			if err != nil {
				t.Fatalf("EmitIR: %v", err)
			}
			assertContainsAll(t, ir,
				`call void @"ext.cold_panic"(i64 %`,
				`) cold`,
				`invoke void @"ext.cold_invoke"(i64 %`,
				`, !prof !`,
				`!{!"branch_weights", i32 1, i32 2000}`,
				`!{!"branch_weights", i32 2000, i32 1}`,
			)
			for _, re := range []*regexp.Regexp{
				regexp.MustCompile(`call void @"ext\.cold_panic"\(i64 %[^)]+\) cold\b`),
				regexp.MustCompile(`call void \(i64\) %[^(]+\(i64 %[^)]+\) cold\b`),
				regexp.MustCompile(`invoke void @"ext\.cold_invoke"\(i64 %[^)]+\) cold\b`),
			} {
				if !re.MatchString(ir) {
					t.Fatalf("IR missing cold call pattern %s:\n%s", re.String(), ir)
				}
			}
			if tc.withDebug {
				assertContainsAll(t, ir, "!llvm.dbg.cu", "!DICompileUnit")
			}

			// Verify every numeric metadata node ID is defined at most once.
			seen := make(map[string]bool)
			for _, m := range mdDefRE.FindAllStringSubmatch(ir, -1) {
				if seen[m[1]] {
					t.Fatalf("duplicate metadata node ID !%s in IR:\n%s", m[1], ir)
				}
				seen[m[1]] = true
			}

			if be.ClangPath() != "" && (be.ClangMajorVersion() == 0 || be.ClangMajorVersion() >= 16) {
				out, err := be.CompileIR(ir, backend.Options{
					Target:     host,
					OptLevel:   backend.OptO2,
					DebugInfo:  tc.withDebug,
					EmitObject: true,
				})
				if err != nil {
					t.Fatalf("clang -O2 rejected IR (debug=%t): %v\nIR:\n%s", tc.withDebug, err, ir)
				}
				if len(out.Object) == 0 {
					t.Fatalf("expected non-empty compiled object (debug=%t)", tc.withDebug)
				}
			}
		})
	}
}
