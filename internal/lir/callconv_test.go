package lir

import (
	"strings"
	"testing"
)

func TestCallConvSpecExhaustive(t *testing.T) {
	all := AllCallConvs()
	if len(all) != int(ccCount) {
		t.Fatalf("AllCallConvs() len = %d, want %d", len(all), ccCount)
	}
	if len(callConvSpecs) != int(ccCount) {
		t.Fatalf("callConvSpecs len = %d, want %d", len(callConvSpecs), ccCount)
	}

	seenNames := make(map[string]CallConv, len(all))
	seenAliases := make(map[string]CallConv, len(all))
	for idx, cc := range all {
		if int(cc) != idx {
			t.Fatalf("AllCallConvs()[%d] = %d, want contiguous enum order", idx, cc)
		}
		if !cc.Valid() {
			t.Fatalf("CallConv(%d) must be Valid()", cc)
		}
		spec, ok := cc.LookupSpec()
		if !ok {
			t.Fatalf("CallConv(%d).LookupSpec() returned ok=false", cc)
		}
		if spec != cc.Spec() {
			t.Fatalf("CallConv(%d).Spec() disagrees with LookupSpec()", cc)
		}
		if spec.Name == "" || spec.Name != strings.ToLower(strings.TrimSpace(spec.Name)) {
			t.Fatalf("CallConv(%d) has non-canonical Name %q", cc, spec.Name)
		}
		if cc.String() != spec.Name {
			t.Fatalf("CallConv(%d).String() = %q, want %q", cc, cc.String(), spec.Name)
		}
		if prev, dup := seenNames[spec.Name]; dup {
			t.Fatalf("duplicate CallConvSpec.Name %q on %d and %d", spec.Name, prev, cc)
		}
		seenNames[spec.Name] = cc

		gotByName, ok := ParseCallConv(spec.Name)
		if !ok || gotByName != cc {
			t.Fatalf("ParseCallConv(%q) = (%v, %v), want (%v, true)", spec.Name, gotByName, ok, cc)
		}
		gotUpper, ok := ParseCallConv("  " + strings.ToUpper(spec.Name) + "\t")
		if !ok || gotUpper != cc {
			t.Fatalf("ParseCallConv(upper %q) = (%v, %v), want (%v, true)", spec.Name, gotUpper, ok, cc)
		}

		if spec.DirectiveAlias != "" {
			if prev, dup := seenAliases[spec.DirectiveAlias]; dup {
				t.Fatalf("duplicate DirectiveAlias %q on %d and %d", spec.DirectiveAlias, prev, cc)
			}
			seenAliases[spec.DirectiveAlias] = cc
			gotAlias, ok := ParseCallConv(spec.DirectiveAlias)
			if !ok || gotAlias != cc {
				t.Fatalf("ParseCallConv(alias %q) = (%v, %v), want (%v, true)", spec.DirectiveAlias, gotAlias, ok, cc)
			}
		}

		// Semantic invariants across all calling conventions.
		if spec.NeedsCABI && !spec.IsForeign {
			t.Fatalf("CallConv %s has NeedsCABI=true but IsForeign=false", spec.Name)
		}
		if spec.NeedsCABI && !spec.RequiresExplicitCallSig {
			t.Fatalf("CallConv %s has NeedsCABI=true but RequiresExplicitCallSig=false", spec.Name)
		}
		if spec.CalleeCleanupOn386 && spec.SupportsVariadic {
			t.Fatalf("CallConv %s has CalleeCleanupOn386=true so SupportsVariadic must be false", spec.Name)
		}
		if spec.CalleeCleanupOn386 && spec.AllowTailCall {
			t.Fatalf("CallConv %s has CalleeCleanupOn386=true so AllowTailCall must be false", spec.Name)
		}
		if spec.IsForeign && spec.AllowNoSplitFastPath {
			t.Fatalf("foreign CallConv %s must not enable AllowNoSplitFastPath", spec.Name)
		}
	}

	// Verify exact expected semantic rows for all built-in conventions.
	if CCGo.Spec().NeedsCABI || CCGo.Spec().IsForeign || CCGo.Spec().RequiresExplicitCallSig || !CCGo.Spec().AllowTailCall || !CCGo.Spec().AllowNoSplitFastPath {
		t.Fatalf("unexpected CCGo spec: %+v", CCGo.Spec())
	}
	if !CCC.Spec().NeedsCABI || !CCC.Spec().SupportsVariadic || !CCC.Spec().IsForeign || CCC.Spec().CalleeCleanupOn386 || !CCC.Spec().AllowTailCall {
		t.Fatalf("unexpected CCC spec: %+v", CCC.Spec())
	}
	if !CCStdcall.Spec().NeedsCABI || CCStdcall.Spec().SupportsVariadic || !CCStdcall.Spec().IsForeign || !CCStdcall.Spec().CalleeCleanupOn386 || CCStdcall.Spec().AllowTailCall {
		t.Fatalf("unexpected CCStdcall spec: %+v", CCStdcall.Spec())
	}
	if CCWasm.Spec().NeedsCABI || !CCWasm.Spec().IsForeign || !CCWasm.Spec().RequiresExplicitCallSig {
		t.Fatalf("unexpected CCWasm spec: %+v", CCWasm.Spec())
	}
	if CCPreserveMost.Spec().NeedsCABI || CCPreserveMost.Spec().IsForeign || !CCPreserveMost.Spec().AllowNoSplitFastPath || !CCPreserveMost.Spec().RequiresExplicitCallSig {
		t.Fatalf("unexpected CCPreserveMost spec: %+v", CCPreserveMost.Spec())
	}
}

func TestCallConvInvalidAndVerifierRejection(t *testing.T) {
	for _, bad := range []CallConv{ccCount, CallConv(99), CallConv(255)} {
		if bad.Valid() {
			t.Fatalf("CallConv(%d).Valid() = true, want false", bad)
		}
		if spec, ok := bad.LookupSpec(); ok || spec != (CallConvSpec{}) {
			t.Fatalf("CallConv(%d).LookupSpec() = (%+v, %v), want zero/false", bad, spec, ok)
		}
		if spec := bad.Spec(); spec != (CallConvSpec{}) {
			t.Fatalf("CallConv(%d).Spec() = %+v, want zero", bad, spec)
		}
		if !strings.HasPrefix(bad.String(), "CallConv(") {
			t.Fatalf("CallConv(%d).String() = %q, want CallConv(...) fallback", bad, bad.String())
		}
	}

	for _, name := range []string{"", "   ", "unknown", "fastcall_not_defined"} {
		if got, ok := ParseCallConv(name); ok || got != CCGo {
			t.Fatalf("ParseCallConv(%q) = (%v, %v), want (CCGo, false)", name, got, ok)
		}
	}

	// Negative verifier checks: unknown CallConv in FuncSpec.Sig, CallSig,
	// OpCall.AuxInt, and unsupported variadic foreign CallConv (CCStdcall).
	t.Run("unknown_func_sig_callconv", func(t *testing.T) {
		cgu := NewCGU("bad.cc.sig", 8)
		fn := cgu.AddFunc(FuncSpec{Sym: "bad.sig", Sig: FuncSig{CallConv: CallConv(99)}})
		b0 := fn.AddBlock()
		fn.SetBlock(b0, BlockRet, nil, nil)
		if err := cgu.Verify(); err == nil {
			t.Fatal("expected Verify error for unknown FuncSpec.Sig.CallConv")
		}
	})

	t.Run("unknown_call_auxint_callconv", func(t *testing.T) {
		cgu := NewCGU("bad.cc.opcall", 8)
		voidT := cgu.AddType(PhysVoid, 0, 1)
		fn := cgu.AddFunc(FuncSpec{Sym: "bad.opcall"})
		b0 := fn.AddBlock()
		_ = fn.AddValue(b0, OpCall, voidT, 99, "ext.foo")
		fn.SetBlock(b0, BlockRet, nil, nil)
		if err := cgu.Verify(); err == nil {
			t.Fatal("expected Verify error for unknown OpCall AuxInt CallConv")
		}
	})

	t.Run("negative_call_auxint_callconv", func(t *testing.T) {
		cgu := NewCGU("bad.cc.neg", 8)
		voidT := cgu.AddType(PhysVoid, 0, 1)
		fn := cgu.AddFunc(FuncSpec{Sym: "bad.neg"})
		b0 := fn.AddBlock()
		_ = fn.AddValue(b0, OpCall, voidT, -1, "ext.foo")
		fn.SetBlock(b0, BlockRet, nil, nil)
		if err := cgu.Verify(); err == nil {
			t.Fatal("expected Verify error for negative OpCall AuxInt CallConv")
		}
	})

	t.Run("unknown_callsig_callconv", func(t *testing.T) {
		cgu := NewCGU("bad.cc.callsig", 8)
		voidT := cgu.AddType(PhysVoid, 0, 1)
		fn := cgu.AddFunc(FuncSpec{Sym: "bad.callsig"})
		b0 := fn.AddBlock()
		c := fn.AddValue(b0, OpCall, voidT, int64(CCGo), "ext.foo")
		fn.SetCallSig(c, FuncSig{CallConv: CallConv(99)})
		fn.SetBlock(b0, BlockRet, nil, nil)
		if err := cgu.Verify(); err == nil {
			t.Fatal("expected Verify error for unknown CallSig CallConv")
		}
	})

	t.Run("variadic_stdcall_rejected", func(t *testing.T) {
		cgu := NewCGU("bad.cc.stdcall.var", 4)
		i32T := cgu.AddType(PhysI32, 4, 4)
		fn := cgu.AddFunc(FuncSpec{
			Sym: "bad.stdcall_var",
			Sig: FuncSig{
				CallConv: CCStdcall,
				Variadic: true,
				Params:   []ParamSpec{{TypeID: i32T}},
			},
		})
		b0 := fn.AddBlock()
		_ = fn.AddValue(b0, OpParam, i32T, 0, "")
		fn.SetBlock(b0, BlockRet, nil, nil)
		if err := cgu.Verify(); err == nil {
			t.Fatal("expected Verify error for variadic CCStdcall signature")
		}
	})
}
