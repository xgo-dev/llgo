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

	t.Run("TypeAssertScalarVsPointerReadOnlyParam", func(t *testing.T) {
		t.Parallel()
		pkg := goir.NewPackage("example.com/escta", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		boolT := pkg.AddBasicType(goir.TypeBool)
		uptrT := pkg.AddBasicType(goir.TypeUintptr)
		unsafePtrT := pkg.AddBasicType(goir.TypeUnsafePtr)
		pi64 := pkg.AddPointerType(i64)
		ifaceT := pkg.AddInterfaceType("example.com/escta.Sig", nil)

		sysSig := pkg.AddFuncType([]goir.TypeID{uptrT}, []goir.TypeID{uptrT}, directive.CallConvGo, false)
		sysSym := pkg.AddSymbol("syscall.Syscall")
		sysDecl := pkg.NewFuncBuilder("syscall.Syscall", sysSig)
		sysDecl.SetPolicy(goir.PolicyUintptrEscapes)
		pkg.AddFunc(sysDecl)

		// Positive: (*os.Process).Signal pattern on Linux after inlining syscall.Kill.
		// Extracting a non-pointer scalar int64 via OpTypeAssert and converting int64->uintptr
		// for syscall.Syscall cannot mutate caller memory through the interface param.
		sigScalar := pkg.AddFuncType([]goir.TypeID{ifaceT}, []goir.TypeID{uptrT}, directive.CallConvGo, false)
		fbOK := pkg.NewFuncBuilder("example.com/escta.ScalarAssertToSyscall", sigScalar)
		bOK := fbOK.NewBlock()
		taOK, m1 := bOK.AddMemOp(goir.OpTypeAssert, fbOK.InitMem(), 0, 0, i64, []goir.TypeID{i64, boolT}, fbOK.Param(0))
		asUptr := bOK.AddOp(goir.OpConvert, uptrT, ssa.NoValue, 0, 0, uptrT, taOK[0].ID())
		callOK, _ := bOK.AddCall(m1.ID(), sysSym, []goir.TypeID{uptrT}, asUptr.ID())
		bOK.Set(goir.Ret(callOK[0].ID()))
		fnOK := pkg.AddFunc(fbOK)

		if err := escape.VerifyFuncReadOnlyParamMask(pkg, fnOK, 1, nil, nil); err != nil {
			t.Fatalf("scalar TypeAssert + int->uintptr syscall must pass ReadOnlyParamMask: %v", err)
		}

		// Negative 1: extracting a pointer *int64 via OpTypeAssert and converting ptr->uintptr
		// for syscall.Syscall MUST fail ReadOnlyParamMask verification.
		fbBadPtrSys := pkg.NewFuncBuilder("example.com/escta.PtrAssertToSyscall", sigScalar)
		bBad1 := fbBadPtrSys.NewBlock()
		taPtr1, m2 := bBad1.AddMemOp(goir.OpTypeAssert, fbBadPtrSys.InitMem(), 0, 0, pi64, []goir.TypeID{pi64, boolT}, fbBadPtrSys.Param(0))
		asUnsafe := bBad1.AddOp(goir.OpConvert, unsafePtrT, ssa.NoValue, 0, 0, unsafePtrT, taPtr1[0].ID())
		ptrAsUptr := bBad1.AddOp(goir.OpConvert, uptrT, ssa.NoValue, 0, 0, uptrT, asUnsafe.ID())
		callBad, _ := bBad1.AddCall(m2.ID(), sysSym, []goir.TypeID{uptrT}, ptrAsUptr.ID())
		bBad1.Set(goir.Ret(callBad[0].ID()))
		fnBadPtrSys := pkg.AddFunc(fbBadPtrSys)

		if err := escape.VerifyFuncReadOnlyParamMask(pkg, fnBadPtrSys, 1, nil, nil); err == nil || !strings.Contains(err.Error(), "non-readonly param 0 of syscall.Syscall") {
			t.Fatalf("expected pointer TypeAssert -> uintptr -> syscall.Syscall violation, got: %v", err)
		}

		// Negative 2: extracting a pointer *int64 via OpTypeAssert and mutating via OpStore MUST fail.
		sigVoid := pkg.AddFuncType([]goir.TypeID{ifaceT}, nil, directive.CallConvGo, false)
		fbBadStore := pkg.NewFuncBuilder("example.com/escta.PtrAssertStore", sigVoid)
		bBad2 := fbBadStore.NewBlock()
		taPtr2, m3 := bBad2.AddMemOp(goir.OpTypeAssert, fbBadStore.InitMem(), 0, 0, pi64, []goir.TypeID{pi64, boolT}, fbBadStore.Param(0))
		c9 := bBad2.AddConstInt(i64, 9)
		_, _ = bBad2.AddMemOp(goir.OpStore, m3.ID(), 0, 0, 0, nil, taPtr2[0].ID(), c9.ID())
		bBad2.Set(goir.Ret())
		fnBadStore := pkg.AddFunc(fbBadStore)

		if err := escape.VerifyFuncReadOnlyParamMask(pkg, fnBadStore, 1, nil, nil); err == nil || !strings.Contains(err.Error(), "mutates ReadOnlyParamMask param 0") {
			t.Fatalf("expected pointer TypeAssert -> OpStore violation, got: %v", err)
		}

		// Positive: returning bool ok flag extracted via OpTypeAssert from local stack-tainted iface.
		sigBool := pkg.AddFuncType(nil, []goir.TypeID{boolT}, directive.CallConvGo, false)
		fbBool := pkg.NewFuncBuilder("example.com/escta.StackIfaceTypeAssertBoolOK", sigBool)
		bBool := fbBool.NewBlock()
		loc, m4 := bBool.AddMemOp(goir.OpAlloc, fbBool.InitMem(), 0, 0, i64, []goir.TypeID{pi64})
		loc[0].Arg(0).AddFlags(goir.FlagNoScan)
		mkIface := bBool.AddOp(goir.OpMakeIface, ifaceT, ssa.NoValue, 0, 0, pi64, loc[0].ID())
		taBool, _ := bBool.AddMemOp(goir.OpTypeAssert, m4.ID(), 0, 0, pi64, []goir.TypeID{pi64, boolT}, mkIface.ID())
		bBool.Set(goir.Ret(taBool[1].ID()))
		pkg.AddFunc(fbBool)

		if err := escape.VerifySoundness(pkg, nil, nil); err != nil {
			t.Fatalf("returning bool ok flag from local stack-iface TypeAssert must pass VerifySoundness: %v", err)
		}
	})

	t.Run("SliceAppendAndCopyScalarVsPointerElements", func(t *testing.T) {
		t.Parallel()
		pkg := goir.NewPackage("example.com/escapp", 8, 8)
		u8 := pkg.AddBasicType(goir.TypeUint8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		pi64 := pkg.AddPointerType(i64)
		arr32 := pkg.AddArrayType(u8, 32)
		pArr32 := pkg.AddPointerType(arr32)
		slU8 := pkg.AddSliceType(u8)
		slPtr := pkg.AddSliceType(pi64)

		// Positive: hmac.New pattern -- append(nil, stackByteArr[:]...) then copy(paramDst, appended)
		// copies only scalar uint8 values and must NOT false-trigger stack escape.
		sigScalar := pkg.AddFuncType([]goir.TypeID{slU8, slU8}, nil, directive.CallConvGo, false)
		fbOK := pkg.NewFuncBuilder("example.com/escapp.CopyScalarStackAppend", sigScalar)
		bOK := fbOK.NewBlock()
		locArr, m1 := bOK.AddMemOp(goir.OpAlloc, fbOK.InitMem(), 0, 0, arr32, []goir.TypeID{pArr32})
		locArr[0].Arg(0).AddFlags(goir.FlagNoScan)
		c0 := bOK.AddConstInt(i64, 0)
		c32 := bOK.AddConstInt(i64, 32)
		sub := bOK.AddOp(goir.OpSliceSub, slU8, ssa.NoValue, 0, 0, 0, locArr[0].ID(), c0.ID(), c32.ID(), c32.ID())
		app, m2 := bOK.AddMemOp(goir.OpSliceAppend, m1.ID(), 1, 0, 0, []goir.TypeID{slU8}, fbOK.Param(0), sub.ID())
		_, _ = bOK.AddMemOp(goir.OpSliceCopy, m2.ID(), 0, 0, 0, []goir.TypeID{i64}, fbOK.Param(1), app[0].ID())
		bOK.Set(goir.Ret())
		pkg.AddFunc(fbOK)

		if err := escape.VerifySoundness(pkg, nil, nil); err != nil {
			t.Fatalf("scalar stack []uint8 append+copy must pass VerifySoundness: %v", err)
		}

		// Negative: appending a stack *int64 element into a []*int64 slice and copying into a param []*int64 MUST fail.
		pkgBad := goir.NewPackage("example.com/escappbad", 8, 8)
		i64b := pkgBad.AddBasicType(goir.TypeInt64)
		pi64b := pkgBad.AddPointerType(i64b)
		slPtrB := pkgBad.AddSliceType(pi64b)
		sigPtr := pkgBad.AddFuncType([]goir.TypeID{slPtrB, slPtrB}, nil, directive.CallConvGo, false)
		fbBad := pkgBad.NewFuncBuilder("example.com/escappbad.CopyPtrStackAppend", sigPtr)
		bBad := fbBad.NewBlock()
		locI, mb1 := bBad.AddMemOp(goir.OpAlloc, fbBad.InitMem(), 0, 0, i64b, []goir.TypeID{pi64b})
		locI[0].Arg(0).AddFlags(goir.FlagNoScan)
		appBad, mb2 := bBad.AddMemOp(goir.OpSliceAppend, mb1.ID(), 0, 0, 0, []goir.TypeID{slPtrB}, fbBad.Param(0), locI[0].ID())
		_, _ = bBad.AddMemOp(goir.OpSliceCopy, mb2.ID(), 0, 0, 0, []goir.TypeID{i64b}, fbBad.Param(1), appBad[0].ID())
		bBad.Set(goir.Ret())
		pkgBad.AddFunc(fbBad)
		_ = slPtr

		if err := escape.VerifySoundness(pkgBad, nil, nil); err == nil || !strings.Contains(err.Error(), "escaping target") {
			t.Fatalf("expected stack *int64 append+copy escape error, got: %v", err)
		}
	})

	t.Run("BlockingSelectCas0SelfInteriorVsExternalPayload", func(t *testing.T) {
		t.Parallel()
		pkg := goir.NewPackage("example.com/escsel", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		pi64 := pkg.AddPointerType(i64)
		uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
		bufT := pkg.AddStructType("casBuf", []goir.FieldDesc{
			{Name: "casElem", TypeID: uptr, Offset: 0},
			{Name: "slot", TypeID: i64, Offset: 8},
			{Name: "payload", TypeID: pi64, Offset: 16},
		})
		pBufT := pkg.AddPointerType(bufT)
		pUptr := pkg.AddPointerType(uptr)
		pPi64 := pkg.AddPointerType(pi64)
		sig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)

		// Positive: blocking OpChanSelect cas0 tagged FlagCrossSuspend holding a
		// self-interior pointer (&buf.slot stored into buf.casElem) is sound.
		fbOK := pkg.NewFuncBuilder("example.com/escsel.BlockingSelfInteriorOK", sig)
		bOK := fbOK.NewBlock()
		c1 := bOK.AddConstInt(i64, 1)
		bufOK, m1 := bOK.AddMemOp(goir.OpHeapAlloc, fbOK.InitMem(), 0, 0, bufT, []goir.TypeID{pBufT})
		bufOK[0].Arg(0).AddFlags(goir.FlagCrossSuspend)
		elemFld := bOK.AddOp(goir.OpFieldAddr, pUptr, ssa.NoValue, 0, 0, 0, bufOK[0].ID())
		slotFld := bOK.AddOp(goir.OpFieldAddr, pi64, ssa.NoValue, 1, 0, 0, bufOK[0].ID())
		slotUptr := bOK.AddOp(goir.OpConvert, uptr, ssa.NoValue, 0, 0, uptr, slotFld.ID())
		_, m2 := bOK.AddMemOp(goir.OpStore, m1.ID(), 0, 0, 0, nil, elemFld.ID(), slotUptr.ID())
		casUptr := bOK.AddOp(goir.OpConvert, uptr, ssa.NoValue, 0, 0, uptr, elemFld.ID())
		_, _ = bOK.AddMemOp(goir.OpChanSelect, m2.ID(), 0, 0, 0, nil, casUptr.ID(), c1.ID())
		bOK.Set(goir.Ret())
		pkg.AddFunc(fbOK)

		if err := escape.VerifySoundness(pkg, nil, nil); err != nil {
			t.Fatalf("blocking OpChanSelect with self-interior FlagCrossSuspend cas0 must pass: %v", err)
		}

		// Negative: blocking OpChanSelect cas0 holding an external non-escaping
		// stack/dstack payload MUST fail VerifySoundness.
		pkgBad := goir.NewPackage("example.com/escselbad", 8, 8)
		i64b := pkgBad.AddBasicType(goir.TypeInt64)
		pi64b := pkgBad.AddPointerType(i64b)
		uptrb := pkgBad.AddBasicType(goir.TypeUnsafePtr)
		bufTb := pkgBad.AddStructType("casBuf", []goir.FieldDesc{
			{Name: "casElem", TypeID: uptrb, Offset: 0},
			{Name: "slot", TypeID: i64b, Offset: 8},
			{Name: "payload", TypeID: pi64b, Offset: 16},
		})
		pBufTb := pkgBad.AddPointerType(bufTb)
		pUptrb := pkgBad.AddPointerType(uptrb)
		pPi64b := pkgBad.AddPointerType(pi64b)
		sigb := pkgBad.AddFuncType(nil, nil, directive.CallConvGo, false)
		fbBad := pkgBad.NewFuncBuilder("example.com/escselbad.BlockingExternalPayloadBad", sigb)
		bBad := fbBad.NewBlock()
		c1b := bBad.AddConstInt(i64b, 1)
		bufBad, mb1 := bBad.AddMemOp(goir.OpHeapAlloc, fbBad.InitMem(), 0, 0, bufTb, []goir.TypeID{pBufTb})
		bufBad[0].Arg(0).AddFlags(goir.FlagCrossSuspend)
		extLocal, mb2 := bBad.AddMemOp(goir.OpAlloc, mb1.ID(), 0, 0, i64b, []goir.TypeID{pi64b})
		payFld := bBad.AddOp(goir.OpFieldAddr, pPi64b, ssa.NoValue, 2, 0, 0, bufBad[0].ID())
		_, mb3 := bBad.AddMemOp(goir.OpStore, mb2.ID(), 0, 0, 0, nil, payFld.ID(), extLocal[0].ID())
		elemFldb := bBad.AddOp(goir.OpFieldAddr, pUptrb, ssa.NoValue, 0, 0, 0, bufBad[0].ID())
		casUptrb := bBad.AddOp(goir.OpConvert, uptrb, ssa.NoValue, 0, 0, uptrb, elemFldb.ID())
		_, _ = bBad.AddMemOp(goir.OpChanSelect, mb3.ID(), 0, 0, 0, nil, casUptrb.ID(), c1b.ID())
		bBad.Set(goir.Ret())
		pkgBad.AddFunc(fbBad)
		_ = pPi64

		if err := escape.VerifySoundness(pkgBad, nil, nil); err == nil || !strings.Contains(err.Error(), "holding external non-escaping payload") {
			t.Fatalf("expected external non-escaping payload in OpChanSelect error, got: %v", err)
		}
	})
}
