package llvm_test

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func buildValidFrozenTestCGU(id string) *lir.CGU {
	cgu := lir.NewCGU(id, hostAddrSize())
	i64 := cgu.AddType(lir.PhysI64, 8, 8)
	fn := cgu.AddFunc(lir.FuncSpec{
		Sym:     id + ".AddOne",
		Linkage: lir.LinkExternal,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: i64}}, Results: []lir.TypeID{i64}},
	})
	b0 := fn.AddBlock()
	param0 := fn.AddValue(b0, lir.OpParam, i64, 0, "")
	c1 := fn.AddValue(b0, lir.OpConstInt, i64, 1, "")
	s := fn.AddValue(b0, lir.OpIAdd, i64, 0, "", param0, c1)
	fn.SetBlock(b0, lir.BlockRet, []ssa.ValueID{s}, nil)
	return cgu
}

func TestBackendCompileCGUFrozenSkipsDoubleVerifyAndRejectsUnfrozenOrMutated(t *testing.T) {
	be, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	defer be.Close()

	opts := backend.Options{
		Target: hostTargetSpec(),
		EmitIR: true,
	}

	// 1. Frozen CGU skips redundant CGU.Verify() inside CompileCGU.
	frozenCGU := buildValidFrozenTestCGU("example.com/frozenok")
	if err := frozenCGU.VerifyAndFreeze(); err != nil {
		t.Fatalf("VerifyAndFreeze: %v", err)
	}
	before := lir.SnapshotVerifyStats()
	outFrozen, err := be.CompileCGU(frozenCGU, opts)
	if err != nil {
		t.Fatalf("CompileCGU(frozen): %v", err)
	}
	after := lir.SnapshotVerifyStats()
	if after.CGUsVerified-before.CGUsVerified != 0 {
		t.Fatalf("CompileCGU on frozen CGU re-ran Verify (delta=%d, want 0)", after.CGUsVerified-before.CGUsVerified)
	}
	if outFrozen.IR == "" {
		t.Fatal("CompileCGU(frozen) emitted empty IR")
	}

	// 1b. EmitIR also takes the O(1) frozen fast path without re-verifying.
	beforeEmit := lir.SnapshotVerifyStats()
	emittedIR, err := llvm.EmitIR(frozenCGU, opts)
	if err != nil {
		t.Fatalf("EmitIR(frozen): %v", err)
	}
	afterEmit := lir.SnapshotVerifyStats()
	if afterEmit.CGUsVerified-beforeEmit.CGUsVerified != 0 {
		t.Fatalf("EmitIR on frozen CGU re-ran Verify (delta=%d, want 0)", afterEmit.CGUsVerified-beforeEmit.CGUsVerified)
	}
	if emittedIR != outFrozen.IR {
		t.Fatal("EmitIR(frozen) and CompileCGU(frozen) emitted different LLVM IR")
	}

	// 2. Unfrozen valid CGU STILL runs Verify() and emits identical IR.
	unfrozenCGU := buildValidFrozenTestCGU("example.com/frozenok")
	beforeUnf := lir.SnapshotVerifyStats()
	outUnfrozen, err := be.CompileCGU(unfrozenCGU, opts)
	if err != nil {
		t.Fatalf("CompileCGU(unfrozen): %v", err)
	}
	afterUnf := lir.SnapshotVerifyStats()
	if afterUnf.CGUsVerified-beforeUnf.CGUsVerified != 1 {
		t.Fatalf("CompileCGU on unfrozen CGU CGUsVerified delta = %d, want 1", afterUnf.CGUsVerified-beforeUnf.CGUsVerified)
	}
	if outUnfrozen.IR != outFrozen.IR {
		t.Fatal("frozen and unfrozen CompileCGU emitted different LLVM IR")
	}

	// 3. Negative test: verified-then-mutated unfrozen CGU MUST be verified and rejected.
	t.Run("VerifiedThenMutatedUnfrozenRejected", func(t *testing.T) {
		mutCGU := buildValidFrozenTestCGU("example.com/mutunfrozen")
		if err := mutCGU.Verify(); err != nil {
			t.Fatalf("initial Verify: %v", err)
		}
		mutCGU.Globals = append(mutCGU.Globals, lir.Global{Sym: "bad.g", TypeID: lir.TypeID(999)})
		if _, err := be.CompileCGU(mutCGU, opts); err == nil {
			t.Fatal("CompileCGU accepted mutated unfrozen CGU with invalid global TypeID")
		}
	})

	// 4. Negative test: frozen CGU tampered via exported slice mutation MUST lose
	// IsFrozen() fast-path and be strictly verified and rejected.
	t.Run("FrozenThenTamperedSliceRejected", func(t *testing.T) {
		tampered := buildValidFrozenTestCGU("example.com/tampered")
		if err := tampered.VerifyAndFreeze(); err != nil {
			t.Fatalf("VerifyAndFreeze: %v", err)
		}
		tampered.Globals = append(tampered.Globals, lir.Global{Sym: "bad.tampered", TypeID: lir.TypeID(777)})
		if tampered.IsFrozen() {
			t.Fatal("tampered CGU must report IsFrozen() == false")
		}
		if _, err := be.CompileCGU(tampered, opts); err == nil {
			t.Fatal("CompileCGU accepted tampered frozen CGU with invalid global TypeID")
		}
	})

	// 5. Negative test: frozen CGU tampered with nil Func entry MUST be rejected.
	t.Run("FrozenThenTamperedNilFuncRejected", func(t *testing.T) {
		tampered := buildValidFrozenTestCGU("example.com/tamperedfunc")
		if err := tampered.VerifyAndFreeze(); err != nil {
			t.Fatalf("VerifyAndFreeze: %v", err)
		}
		tampered.Funcs = append(tampered.Funcs, nil)
		if _, err := be.CompileCGU(tampered, opts); err == nil {
			t.Fatal("CompileCGU accepted tampered frozen CGU with nil Func")
		}
	})
}
