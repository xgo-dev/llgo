package escape_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/opt/escape"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func TestFormalEscapeVerifySoundnessAndBugInjection(t *testing.T) {
	t.Parallel()

	t.Run("PositiveValidStackAndReadOnly", func(t *testing.T) {
		t.Parallel()
		pkg := goir.NewPackage("example.com/escok", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		pi64 := pkg.AddPointerType(i64)
		sig := pkg.AddFuncType([]goir.TypeID{pi64}, []goir.TypeID{i64}, directive.CallConvGo, false)

		fb := pkg.NewFuncBuilder("example.com/escok.ReadAndLocal", sig)
		b0 := fb.NewBlock()
		m0 := fb.InitMem()
		p := fb.Param(0)
		// Local stack alloc storing a loaded int64, never escaping.
		locRes, m1 := b0.AddMemOp(goir.OpAlloc, m0, 0, 0, i64, []goir.TypeID{pi64})
		locRes[0].Arg(0).AddFlags(goir.FlagNoScan)
		valRes, m2 := b0.AddMemOp(goir.OpLoad, m1.ID(), 0, 0, 0, []goir.TypeID{i64}, p)
		_, m3 := b0.AddMemOp(goir.OpStore, m2.ID(), 0, 0, 0, nil, locRes[0].ID(), valRes[0].ID())
		outRes, _ := b0.AddMemOp(goir.OpLoad, m3.ID(), 0, 0, 0, []goir.TypeID{i64}, locRes[0].ID())
		b0.Set(goir.Ret(outRes[0].ID()))
		fn := pkg.AddFunc(fb)

		if err := escape.VerifySoundness(pkg, nil, nil); err != nil {
			t.Fatalf("valid function failed VerifySoundness: %v", err)
		}
		if err := escape.VerifyFuncReadOnlyParamMask(pkg, fn, 0b1, nil, nil); err != nil {
			t.Fatalf("valid read-only function failed VerifyFuncReadOnlyParamMask: %v", err)
		}
	})

	t.Run("BugInject_StackAllocReturned", func(t *testing.T) {
		t.Parallel()
		pkg := goir.NewPackage("example.com/escret", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		pi64 := pkg.AddPointerType(i64)
		sig := pkg.AddFuncType(nil, []goir.TypeID{pi64}, directive.CallConvGo, false)

		fb := pkg.NewFuncBuilder("example.com/escret.BadRet", sig)
		b0 := fb.NewBlock()
		locRes, _ := b0.AddMemOp(goir.OpAlloc, fb.InitMem(), 0, 0, i64, []goir.TypeID{pi64})
		b0.Set(goir.Ret(locRes[0].ID()))
		pkg.AddFunc(fb)

		err := escape.VerifySoundness(pkg, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "escapes non-escaping stack/dstack pointer") {
			t.Fatalf("expected stack return escape error, got: %v", err)
		}
	})

	t.Run("BugInject_StackAllocStoredToGlobal", func(t *testing.T) {
		t.Parallel()
		pkg := goir.NewPackage("example.com/escglob", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		pi64 := pkg.AddPointerType(i64)
		ppi64 := pkg.AddPointerType(pi64)
		gSym := pkg.AddSymbol("example.com/escglob.sink")
		pkg.AddGlobal(goir.Global{Sym: "example.com/escglob.sink", TypeID: pi64})
		sig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)

		fb := pkg.NewFuncBuilder("example.com/escglob.BadGlobal", sig)
		b0 := fb.NewBlock()
		locRes, m1 := b0.AddMemOp(goir.OpAlloc, fb.InitMem(), 0, 0, i64, []goir.TypeID{pi64})
		gAddr := b0.AddOp(goir.OpGlobalAddr, ppi64, ssa.NoValue, 0, gSym, 0)
		_, _ = b0.AddMemOp(goir.OpStore, m1.ID(), 0, 0, 0, nil, gAddr.ID(), locRes[0].ID())
		b0.Set(goir.Ret())
		pkg.AddFunc(fb)

		err := escape.VerifySoundness(pkg, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "escaping target") {
			t.Fatalf("expected global store escape error, got: %v", err)
		}
	})

	t.Run("BugInject_StackAllocStoredToHeap", func(t *testing.T) {
		t.Parallel()
		pkg := goir.NewPackage("example.com/escheap", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		pi64 := pkg.AddPointerType(i64)
		ppi64 := pkg.AddPointerType(pi64)
		sig := pkg.AddFuncType(nil, []goir.TypeID{ppi64}, directive.CallConvGo, false)

		fb := pkg.NewFuncBuilder("example.com/escheap.BadHeapStore", sig)
		b0 := fb.NewBlock()
		locRes, m1 := b0.AddMemOp(goir.OpAlloc, fb.InitMem(), 0, 0, i64, []goir.TypeID{pi64})
		heapRes, m2 := b0.AddMemOp(goir.OpHeapAlloc, m1.ID(), 0, 0, pi64, []goir.TypeID{ppi64})
		_, _ = b0.AddMemOp(goir.OpStore, m2.ID(), 0, 0, 0, nil, heapRes[0].ID(), locRes[0].ID())
		b0.Set(goir.Ret(heapRes[0].ID()))
		pkg.AddFunc(fb)

		err := escape.VerifySoundness(pkg, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "heap root") {
			t.Fatalf("expected heap store escape error, got: %v", err)
		}
	})

	t.Run("BugInject_StackAllocSentOnChan", func(t *testing.T) {
		t.Parallel()
		pkg := goir.NewPackage("example.com/escchan", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		pi64 := pkg.AddPointerType(i64)
		chT := pkg.AddChanType(pi64, 3)
		sig := pkg.AddFuncType([]goir.TypeID{chT}, nil, directive.CallConvGo, false)

		fb := pkg.NewFuncBuilder("example.com/escchan.BadChan", sig)
		b0 := fb.NewBlock()
		locRes, m1 := b0.AddMemOp(goir.OpAlloc, fb.InitMem(), 0, 0, i64, []goir.TypeID{pi64})
		_, _ = b0.AddMemOp(goir.OpChanSend, m1.ID(), 0, 0, 0, nil, fb.Param(0), locRes[0].ID())
		b0.Set(goir.Ret())
		pkg.AddFunc(fb)

		err := escape.VerifySoundness(pkg, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "on channel") {
			t.Fatalf("expected channel send escape error, got: %v", err)
		}
	})

	t.Run("BugInject_AliasedLoadFromLocalContainerReturned", func(t *testing.T) {
		t.Parallel()
		pkg := goir.NewPackage("example.com/escalias", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		pi64 := pkg.AddPointerType(i64)
		ppi64 := pkg.AddPointerType(pi64)
		sig := pkg.AddFuncType(nil, []goir.TypeID{pi64}, directive.CallConvGo, false)

		fb := pkg.NewFuncBuilder("example.com/escalias.BadAliasRet", sig)
		b0 := fb.NewBlock()
		xRes, m1 := b0.AddMemOp(goir.OpAlloc, fb.InitMem(), 0, 0, i64, []goir.TypeID{pi64})
		boxRes, m2 := b0.AddMemOp(goir.OpAlloc, m1.ID(), 0, 0, pi64, []goir.TypeID{ppi64})
		_, m3 := b0.AddMemOp(goir.OpStore, m2.ID(), 0, 0, 0, nil, boxRes[0].ID(), xRes[0].ID())
		loaded, _ := b0.AddMemOp(goir.OpLoad, m3.ID(), 0, 0, 0, []goir.TypeID{pi64}, boxRes[0].ID())
		b0.Set(goir.Ret(loaded[0].ID()))
		pkg.AddFunc(fb)

		err := escape.VerifySoundness(pkg, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "escapes non-escaping stack/dstack pointer") {
			t.Fatalf("expected aliased load return escape error, got: %v", err)
		}
	})

	t.Run("BugInject_DStackSlotSliceEscapesReturn", func(t *testing.T) {
		t.Parallel()
		pkg := goir.NewPackage("example.com/escdstack", 8, 8)
		u8 := pkg.AddBasicType(goir.TypeUint8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
		slT := pkg.AddSliceType(u8)
		sig := pkg.AddFuncType([]goir.TypeID{uptr}, []goir.TypeID{slT}, directive.CallConvGo, false)

		fb := pkg.NewFuncBuilder("example.com/escdstack.BadDStackRet", sig)
		b0 := fb.NewBlock()
		c4 := b0.AddConstInt(i64, 4)
		sl := b0.AddOp(goir.OpSliceMake, slT, ssa.NoValue, 0, 0, 0, fb.Param(0), c4.ID(), c4.ID())
		sl.AddFlags(goir.FlagDStackSlot)
		b0.Set(goir.Ret(sl.ID()))
		pkg.AddFunc(fb)

		err := escape.VerifySoundness(pkg, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "escapes non-escaping stack/dstack pointer") {
			t.Fatalf("expected FlagDStackSlot escape error, got: %v", err)
		}
	})

	t.Run("BugInject_NoScanOnPointerAlloc", func(t *testing.T) {
		t.Parallel()
		pkg := goir.NewPackage("example.com/escnoscan", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		pi64 := pkg.AddPointerType(i64)
		ppi64 := pkg.AddPointerType(pi64)
		sig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)

		fb := pkg.NewFuncBuilder("example.com/escnoscan.BadNoScan", sig)
		b0 := fb.NewBlock()
		res, _ := b0.AddMemOp(goir.OpAlloc, fb.InitMem(), 0, 0, pi64, []goir.TypeID{ppi64})
		res[0].Arg(0).AddFlags(goir.FlagNoScan)
		b0.Set(goir.Ret())
		pkg.AddFunc(fb)

		err := escape.VerifySoundness(pkg, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "FlagNoScan on pointer-bearing") {
			t.Fatalf("expected FlagNoScan pointer error, got: %v", err)
		}
	})

	t.Run("BugInject_ZeroCopyStringToBytesMutated", func(t *testing.T) {
		t.Parallel()
		pkg := goir.NewPackage("example.com/esczc", 8, 8)
		strT := pkg.AddBasicType(goir.TypeString)
		u8 := pkg.AddBasicType(goir.TypeUint8)
		pu8 := pkg.AddPointerType(u8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		slT := pkg.AddSliceType(u8)
		sig := pkg.AddFuncType([]goir.TypeID{strT}, nil, directive.CallConvGo, false)

		fb := pkg.NewFuncBuilder("example.com/esczc.BadMutZC", sig)
		b0 := fb.NewBlock()
		convRes, m1 := b0.AddMemOp(goir.OpConvert, fb.InitMem(), 0, 0, slT, []goir.TypeID{slT}, fb.Param(0))
		convRes[0].Arg(0).AddFlags(goir.FlagDStack)
		c0 := b0.AddConstInt(i64, 0)
		c9 := b0.AddConstInt(u8, 9)
		ep := b0.AddOp(goir.OpIndexAddr, pu8, ssa.NoValue, 0, 0, 0, convRes[0].ID(), c0.ID())
		_, _ = b0.AddMemOp(goir.OpStore, m1.ID(), 0, 0, 0, nil, ep.ID(), c9.ID())
		b0.Set(goir.Ret())
		pkg.AddFunc(fb)

		err := escape.VerifySoundness(pkg, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "mutates zero-copy read-only []byte(s)") {
			t.Fatalf("expected zero-copy mutation error, got: %v", err)
		}
	})

	t.Run("BugInject_ReadOnlyParamMutatedDirectlyAndIndirectly", func(t *testing.T) {
		t.Parallel()
		pkg := goir.NewPackage("example.com/escro", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		pi64 := pkg.AddPointerType(i64)
		ppi64 := pkg.AddPointerType(pi64)

		// Direct write through ReadOnly param 0.
		sigDirect := pkg.AddFuncType([]goir.TypeID{pi64}, nil, directive.CallConvGo, false)
		fb1 := pkg.NewFuncBuilder("example.com/escro.MutDirect", sigDirect)
		b1 := fb1.NewBlock()
		c7 := b1.AddConstInt(i64, 7)
		_, _ = b1.AddMemOp(goir.OpStore, fb1.InitMem(), 0, 0, 0, nil, fb1.Param(0), c7.ID())
		b1.Set(goir.Ret())
		fnDirect := pkg.AddFunc(fb1)

		// Indirect write through loaded nested pointer (*param0) = 7.
		sigNested := pkg.AddFuncType([]goir.TypeID{ppi64}, nil, directive.CallConvGo, false)
		fb2 := pkg.NewFuncBuilder("example.com/escro.MutNested", sigNested)
		b2 := fb2.NewBlock()
		inner, m1 := b2.AddMemOp(goir.OpLoad, fb2.InitMem(), 0, 0, 0, []goir.TypeID{pi64}, fb2.Param(0))
		c8 := b2.AddConstInt(i64, 8)
		_, _ = b2.AddMemOp(goir.OpStore, m1.ID(), 0, 0, 0, nil, inner[0].ID(), c8.ID())
		b2.Set(goir.Ret())
		fnNested := pkg.AddFunc(fb2)

		// Passing ReadOnly param 0 to a mutating callee.
		mutSym := pkg.AddSymbol("example.com/escro.MutDirect")
		fb3 := pkg.NewFuncBuilder("example.com/escro.MutViaCall", sigDirect)
		b3 := fb3.NewBlock()
		_, _ = b3.AddCall(fb3.InitMem(), mutSym, nil, fb3.Param(0))
		b3.Set(goir.Ret())
		fnCall := pkg.AddFunc(fb3)

		// Also verify via IPA ProgramFacts claiming bogus ReadOnlyParamMask=1.
		facts := ipa.Analyze([]*goir.RawSummary{
			{
				PkgPath: "example.com/escro",
				Funcs: []goir.FuncSummary{
					{Sym: "example.com/escro.MutDirect", IsRoot: true, Escape: goir.LocalEscape{NoEscapeParamMask: 1, ReadOnlyParamMask: 1}},
					{Sym: "example.com/escro.MutNested", IsRoot: true, Escape: goir.LocalEscape{NoEscapeParamMask: 1, ReadOnlyParamMask: 1}},
					{Sym: "example.com/escro.MutViaCall", IsRoot: true, Escape: goir.LocalEscape{NoEscapeParamMask: 1, ReadOnlyParamMask: 1}},
				},
			},
		}, ipa.PlanOptions{EntryID: "example.com/escro"})

		if err := escape.VerifyFuncReadOnlyParamMask(pkg, fnDirect, 1, nil, nil); err == nil || !strings.Contains(err.Error(), "mutates ReadOnlyParamMask param 0") {
			t.Fatalf("expected direct ReadOnlyParamMask violation, got: %v", err)
		}
		if err := escape.VerifyFuncReadOnlyParamMask(pkg, fnNested, 1, nil, nil); err == nil || !strings.Contains(err.Error(), "mutates ReadOnlyParamMask param 0") {
			t.Fatalf("expected nested ReadOnlyParamMask violation, got: %v", err)
		}
		if err := escape.VerifyFuncReadOnlyParamMask(pkg, fnCall, 1, nil, nil); err == nil || !strings.Contains(err.Error(), "non-readonly param 0") {
			t.Fatalf("expected callee ReadOnlyParamMask violation, got: %v", err)
		}
		if err := escape.VerifySoundness(pkg, facts, nil); err == nil || !strings.Contains(err.Error(), "ReadOnlyParamMask") {
			t.Fatalf("expected VerifySoundness with bogus IPA ReadOnlyParamMask to fail, got: %v", err)
		}
	})
}
