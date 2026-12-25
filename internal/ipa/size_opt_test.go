package ipa

import (
	"crypto/sha256"
	"slices"
	"testing"

	"github.com/xgo-dev/llgo/internal/goir"
)

func TestSignatureAwareMethodPruningAndReflectFallback(t *testing.T) {
	const (
		cloneHashKey = "Clone()(hash.Cloner,error)"
		cloneCfgKey  = "Clone()(*example.com/lib.Config)"
	)

	makeSummaries := func(callMethodByName bool, extraLiveKey string) []*goir.RawSummary {
		mainNames := []string{cloneHashKey}
		if extraLiveKey != "" {
			mainNames = append(mainNames, extraLiveKey)
		}
		mainSum := &goir.RawSummary{
			PkgPath: "main",
			Reach:   &goir.ReachSummary{InitPure: true, Imports: []string{"example.com/lib"}},
			Funcs: []goir.FuncSummary{
				{
					Sym:              "main.main",
					IsRoot:           true,
					DirectCalls:      []string{"example.com/lib.Touch"},
					IfaceMethodNames: mainNames,
					ReachUses: goir.ReachUses{
						UsesReflect:            callMethodByName,
						UsesDynamicIfaceAssert: true,
					},
				},
			},
		}
		libSum := &goir.RawSummary{
			PkgPath: "example.com/lib",
			Reach:   &goir.ReachSummary{InitPure: true},
			Funcs: []goir.FuncSummary{
				{Sym: "example.com/lib.Touch"},
				{
					Sym:           "(*example.com/lib.Digest).Clone",
					MethodSlotKey: cloneHashKey,
					DirectCalls:   []string{"example.com/lib.digestHelper"},
				},
				{Sym: "example.com/lib.digestHelper"},
				{
					Sym:           "(*example.com/lib.Config).Clone",
					MethodSlotKey: cloneCfgKey,
					DirectCalls:   []string{"example.com/lib.configHelper"},
				},
				{Sym: "example.com/lib.configHelper"},
				{
					Sym:           "(*example.com/lib.Config).Unused",
					MethodSlotKey: "Unused()()",
				},
			},
		}
		return []*goir.RawSummary{mainSum, libSum}
	}

	salt := sha256.Sum256([]byte("sig-method-prune-salt"))

	// 1. Bounded dynamic interface assert without MethodByName:
	//    only (*Digest).Clone matches cloneHashKey; (*Config).Clone (same name,
	//    different signature) and (*Config).Unused stay unreachable.
	sumsBounded := makeSummaries(false, "")
	pfBounded := Analyze(sumsBounded, PlanOptions{EntryID: "main", BuildConfigSalt: salt})
	if pfBounded.NeedsAllMethodTablesForPkg("example.com/lib") {
		t.Fatal("NeedsAllMethodTablesForPkg = true for bounded interface assert, want false")
	}
	live := pfBounded.LiveMethodNamesForPkg("example.com/lib")
	if !slices.Equal(live, []string{cloneHashKey}) {
		t.Fatalf("LiveMethodNamesForPkg = %v, want [%q]", live, cloneHashKey)
	}
	if !pfBounded.Func("(*example.com/lib.Digest).Clone").Reachable() {
		t.Fatal("matching-signature (*Digest).Clone must be reachable")
	}
	if !pfBounded.Func("example.com/lib.digestHelper").Reachable() {
		t.Fatal("callee of matching-signature method must be reachable")
	}
	if pfBounded.Func("(*example.com/lib.Config).Clone").Reachable() {
		t.Fatal("mismatched-signature (*Config).Clone must stay unreachable")
	}
	if pfBounded.Func("example.com/lib.configHelper").Reachable() {
		t.Fatal("callee of mismatched-signature method must stay unreachable")
	}
	if pfBounded.Func("(*example.com/lib.Config).Unused").Reachable() {
		t.Fatal("(*Config).Unused must stay unreachable")
	}

	// 2. Adding another live signature must invalidate SliceHash for example.com/lib.
	h1 := pfBounded.ComputeSliceHash(sumsBounded[1], salt)
	sumsExtra := makeSummaries(false, "Unused()()")
	pfExtra := Analyze(sumsExtra, PlanOptions{EntryID: "main", BuildConfigSalt: salt})
	h2 := pfExtra.ComputeSliceHash(sumsExtra[1], salt)
	if h1 == h2 {
		t.Fatal("ComputeSliceHash did not invalidate when LiveMethodNames changed")
	}
	if !pfExtra.Func("(*example.com/lib.Config).Unused").Reachable() {
		t.Fatal("(*Config).Unused must become reachable when its slot key is live")
	}

	// 3. Binary codec must preserve LiveMethodNamesForPkg and inline MethodSlotKey.
	raw, err := pfBounded.MarshalBinary()
	if err != nil {
		t.Fatalf("MarshalBinary: %v", err)
	}
	decoded, err := UnmarshalProgramFacts(raw)
	if err != nil {
		t.Fatalf("UnmarshalProgramFacts: %v", err)
	}
	if got := decoded.LiveMethodNamesForPkg("example.com/lib"); !slices.Equal(got, live) {
		t.Fatalf("decoded LiveMethodNamesForPkg = %v, want %v", got, live)
	}

	// 4. MethodByName (UsesReflect=true) flips NeedsAllMethodTables=true and retains all methods.
	pfReflect := Analyze(makeSummaries(true, ""), PlanOptions{EntryID: "main", BuildConfigSalt: salt})
	if !pfReflect.NeedsAllMethodTablesForPkg("example.com/lib") {
		t.Fatal("NeedsAllMethodTablesForPkg = false with UsesReflect=true, want true")
	}
	if got := pfReflect.LiveMethodNamesForPkg("example.com/lib"); got != nil {
		t.Fatalf("LiveMethodNamesForPkg with UsesReflect=true = %v, want nil", got)
	}
	if !pfReflect.Func("(*example.com/lib.Config).Clone").Reachable() ||
		!pfReflect.Func("(*example.com/lib.Config).Unused").Reachable() {
		t.Fatal("UsesReflect=true must retain all methods in reachable packages")
	}
}

func TestMultiMethodIfaceSlotCoroColoringAndMayPanic(t *testing.T) {
	const (
		bareWrite = "Write([]uint8)(int,error)"
		bareSum   = "Sum([]uint8)([]uint8)"
		bareClose = "Close()(error)"
		hashWrite = "Write([]uint8)(int,error)#hash0001"
		connWrite = "Write([]uint8)(int,error)#conn0002"
	)

	mainSum := &goir.RawSummary{
		PkgPath:           "main",
		HasFuncBoxedImpls: true,
		Reach:             &goir.ReachSummary{InitPure: true, Imports: []string{"example.com/io"}},
		IfaceMethodSets: map[string][]string{
			hashWrite: {bareSum, bareWrite},
			connWrite: {bareClose, bareWrite},
		},
		Funcs: []goir.FuncSummary{
			{
				Sym:         "main.main",
				IsRoot:      true,
				DirectCalls: []string{"example.com/io.UseHash", "example.com/io.UseConn", "example.com/io.PureLeaf", "example.com/io.MayFail"},
				BoxedImpls: []goir.IfaceImpl{
					{SlotKey: bareWrite, ConcreteMethod: "(*example.com/io.SHA).Write", Receiver: "*example.com/io.SHA"},
					{SlotKey: bareSum, ConcreteMethod: "(*example.com/io.SHA).Sum", Receiver: "*example.com/io.SHA"},
					{SlotKey: bareWrite, ConcreteMethod: "(*example.com/io.TCP).Write", Receiver: "*example.com/io.TCP"},
					{SlotKey: bareClose, ConcreteMethod: "(*example.com/io.TCP).Close", Receiver: "*example.com/io.TCP"},
				},
			},
		},
	}
	ioSum := &goir.RawSummary{
		PkgPath:           "example.com/io",
		HasFuncBoxedImpls: true,
		Reach:             &goir.ReachSummary{InitPure: true},
		IfaceMethodSets: map[string][]string{
			hashWrite: {bareSum, bareWrite},
			connWrite: {bareClose, bareWrite},
		},
		Funcs: []goir.FuncSummary{
			{Sym: "example.com/io.UseHash", IfaceCallSlots: []string{hashWrite}},
			{Sym: "example.com/io.UseConn", IfaceCallSlots: []string{connWrite}},
			{Sym: "(*example.com/io.SHA).Write"},
			{Sym: "(*example.com/io.SHA).Sum"},
			{Sym: "(*example.com/io.TCP).Write", LocalSuspend: true, LocalSafepoint: true},
			{Sym: "(*example.com/io.TCP).Close"},
			{Sym: "example.com/io.PureLeaf"},
			{Sym: "example.com/io.MayFail", DirectCalls: []string{"example.com/io.DoPanic"}},
			{Sym: "example.com/io.DoPanic", LocalMayPanic: true},
		},
	}

	pf := Analyze([]*goir.RawSummary{mainSum, ioSum}, PlanOptions{EntryID: "main"})

	// Multi-method qualification keeps hash.Hash.Write separate from net.Conn.Write.
	if pf.Func("example.com/io.UseHash").MaySuspend() {
		t.Fatal("UseHash falsely colored MaySuspend by unrelated suspending TCP.Write")
	}
	if !pf.Func("example.com/io.UseConn").MaySuspend() {
		t.Fatal("UseConn must be colored MaySuspend because TCP.Write suspends")
	}

	// MayPanic precision.
	if pf.Func("example.com/io.PureLeaf").MayPanic() {
		t.Fatal("PureLeaf should have MayPanic=false")
	}
	if !pf.Func("example.com/io.MayFail").MayPanic() {
		t.Fatal("MayFail calling DoPanic must have MayPanic=true")
	}
}

func TestThreeLevelReachabilityMethodMetadataObservable(t *testing.T) {
	makeSums := func(observeMeta bool) []*goir.RawSummary {
		mainSum := &goir.RawSummary{
			PkgPath:           "main",
			HasFuncBoxedImpls: true,
			Reach:             &goir.ReachSummary{InitPure: true, Imports: []string{"example.com/lib"}},
			Funcs: []goir.FuncSummary{
				{
					Sym:    "main.main",
					IsRoot: true,
					ReachUses: goir.ReachUses{
						UsesMethodMetadata: observeMeta,
					},
					BoxedImpls: []goir.IfaceImpl{
						{SlotKey: "Alpha()()", ConcreteMethod: "(example.com/lib.Widget).Alpha", Receiver: "example.com/lib.Widget"},
						{SlotKey: "Beta()()", ConcreteMethod: "(example.com/lib.Widget).Beta", Receiver: "example.com/lib.Widget"},
					},
				},
			},
		}
		libSum := &goir.RawSummary{
			PkgPath: "example.com/lib",
			Reach:   &goir.ReachSummary{InitPure: true},
			Funcs: []goir.FuncSummary{
				{
					Sym:           "(example.com/lib.Widget).Alpha",
					MethodSlotKey: "Alpha()()",
					LocalSuspend:  true,
				},
				{
					Sym:           "(example.com/lib.Widget).Beta",
					MethodSlotKey: "Beta()()",
				},
			},
		}
		return []*goir.RawSummary{mainSum, libSum}
	}

	salt := sha256.Sum256([]byte("three-level-reach-salt"))
	sumsNoMeta := makeSums(false)
	pfNoMeta := Analyze(sumsNoMeta, PlanOptions{EntryID: "main", BuildConfigSalt: salt})
	if pfNoMeta.MethodMetadataObservableForPkg("example.com/lib") {
		t.Fatal("MethodMetadataObservableForPkg = true without UsesMethodMetadata")
	}

	sumsMeta := makeSums(true)
	pfMeta := Analyze(sumsMeta, PlanOptions{EntryID: "main", BuildConfigSalt: salt})

	// Level 1: MethodMetadataObservable is active and owning pkg is reachable for RTTI.
	if !pfMeta.MethodMetadataObservableForPkg("main") || !pfMeta.MethodMetadataObservableForPkg("example.com/lib") {
		t.Fatal("MethodMetadataObservableForPkg = false when UsesMethodMetadata=true")
	}
	libFacts, ok := pfMeta.PkgFacts("example.com/lib")
	if !ok || !libFacts.Reachable {
		t.Fatalf("owning package of boxed type must be pkgReachable for RTTI metadata, got %+v", libFacts)
	}

	// Level 2: NeedsAllMethodTables stays false and dead method bodies stay uncallable.
	if pfMeta.NeedsAllMethodTablesForPkg("main") || pfMeta.NeedsAllMethodTablesForPkg("example.com/lib") {
		t.Fatal("Level 1 UsesMethodMetadata must NOT trigger Level 2 NeedsAllMethodTables")
	}
	if pfMeta.MethodBodyCallable("(example.com/lib.Widget).Alpha") || pfMeta.MethodBodyCallable("(example.com/lib.Widget).Beta") {
		t.Fatal("Level 1 UsesMethodMetadata must NOT mark dead method bodies callable")
	}

	// Level 3: Dead suspending method must NOT taint main.main with MaySuspend.
	if pfMeta.Func("main.main").MaySuspend() {
		t.Fatal("dead metadata-only suspending method tainted main.main with MaySuspend")
	}

	// SliceHash must invalidate when MethodMetadataObservable flips.
	if pfNoMeta.ComputeSliceHash(sumsNoMeta[0], salt) == pfMeta.ComputeSliceHash(sumsMeta[0], salt) {
		t.Fatal("ComputeSliceHash did not invalidate when MethodMetadataObservable changed")
	}

	// Binary PlanCache codec must preserve UsesMethodMetadata / MethodMetadataObservable.
	raw, err := pfMeta.MarshalBinary()
	if err != nil {
		t.Fatalf("MarshalBinary: %v", err)
	}
	decoded, err := UnmarshalProgramFacts(raw)
	if err != nil {
		t.Fatalf("UnmarshalProgramFacts: %v", err)
	}
	if !decoded.MethodMetadataObservableForPkg("example.com/lib") || decoded.NeedsAllMethodTablesForPkg("example.com/lib") {
		t.Fatalf("decoded caps mismatch: meta=%v allMT=%v",
			decoded.MethodMetadataObservableForPkg("example.com/lib"),
			decoded.NeedsAllMethodTablesForPkg("example.com/lib"))
	}
}

func TestLiveDefinedFuncsValueMaySuspendAndDerivedOverlay(t *testing.T) {
	// 1. LiveDefinedFuncsForPkg retains Level 2 callable + extraLive + transitive
	//    intra-pkg callees, while pruning Level 1 metadata-only dead methods.
	pkg := goir.NewPackage("example.com/livepkg", 8, 8)
	voidSig := pkg.AddFuncType(nil, nil, 0, false)
	intT := pkg.AddBasicType(goir.TypeInt)
	ifaceSig := pkg.AddFuncType(nil, []goir.TypeID{intT}, 0, false)
	ifaceT := pkg.AddInterfaceType("example.com/livepkg.Counter", []goir.MethodDesc{
		{Name: "A", SigID: ifaceSig},
		{Name: "B", SigID: ifaceSig},
	})
	fnSig := pkg.AddFuncType(nil, nil, 0, false)

	addBody := func(sym string, callSym string) {
		fb := pkg.NewFuncBuilder(sym, voidSig)
		b0 := fb.NewBlock()
		if callSym != "" {
			_, _ = b0.AddCall(fb.InitMem(), pkg.InternSymbol(callSym), nil)
		}
		b0.Set(goir.Ret())
		pkg.AddFunc(fb)
	}
	addBody("example.com/livepkg.Entry", "example.com/livepkg.Helper")
	addBody("example.com/livepkg.Helper", "")
	addBody("example.com/livepkg.RelocTarget", "example.com/livepkg.RelocCallee")
	addBody("example.com/livepkg.RelocCallee", "")
	addBody("(*example.com/livepkg.T).DeadMetaOnly", "")
	pkg.SetSummary(goir.ComputeSummary(pkg))
	pkg.Freeze()

	mainSum := &goir.RawSummary{
		PkgPath: "main",
		Reach:   &goir.ReachSummary{InitPure: true, Imports: []string{"example.com/livepkg"}},
		Funcs: []goir.FuncSummary{{
			Sym:         "main.main",
			IsRoot:      true,
			DirectCalls: []string{"example.com/livepkg.Entry"},
			ReachUses:   goir.ReachUses{UsesMethodMetadata: true},
		}},
	}
	pf := Analyze([]*goir.RawSummary{mainSum, pkg.Summary()}, PlanOptions{EntryID: "main"})
	live := pf.LiveDefinedFuncsForPkg(pkg, map[string]bool{"example.com/livepkg.RelocTarget": true})
	if !live["example.com/livepkg.Entry"] || !live["example.com/livepkg.Helper"] ||
		!live["example.com/livepkg.RelocTarget"] || !live["example.com/livepkg.RelocCallee"] {
		t.Fatalf("LiveDefinedFuncsForPkg missed expected live/extraLive closure: %v", live)
	}
	if live["(*example.com/livepkg.T).DeadMetaOnly"] {
		t.Fatal("LiveDefinedFuncsForPkg must NOT retain Level 1 metadata-only dead method")
	}

	// Open-world / shared-std returns nil (conservative full-package lowering).
	pfOpen := Analyze([]*goir.RawSummary{mainSum, pkg.Summary()}, PlanOptions{EntryID: "main", PluginHostOpenWorld: true})
	if got := pfOpen.LiveDefinedFuncsForPkg(pkg, nil); got != nil {
		t.Fatalf("open-world LiveDefinedFuncsForPkg = %v, want nil", got)
	}
	pfShared := Analyze([]*goir.RawSummary{mainSum, pkg.Summary()}, PlanOptions{EntryID: "main", KeepAllSafeStd: []string{"example.com/livepkg"}})
	if got := pfShared.LiveDefinedFuncsForPkg(pkg, nil); got != nil {
		t.Fatalf("shared-std LiveDefinedFuncsForPkg = %v, want nil", got)
	}

	// 2. ValueMaySuspend across OpCall, OpIfaceCall, OpCallIndirect, OpChanSend,
	//    OpPreemptCheck, and OpDeferRun.
	vpkg := goir.NewPackage("example.com/vsusp", 8, 8)
	vIntT := vpkg.AddBasicType(goir.TypeInt)
	vIfaceSig := vpkg.AddFuncType(nil, []goir.TypeID{vIntT}, 0, false)
	vIfaceT := vpkg.AddInterfaceType("example.com/vsusp.I", []goir.MethodDesc{
		{Name: "A", SigID: vIfaceSig},
		{Name: "B", SigID: vIfaceSig},
	})
	vFnSig := vpkg.AddFuncType(nil, nil, 0, false)
	vChanT := vpkg.AddChanType(vIntT, 3)
	testSig := vpkg.AddFuncType([]goir.TypeID{vIfaceT, vFnSig, vChanT}, nil, 0, false)
	fb := vpkg.NewFuncBuilder("example.com/vsusp.Check", testSig)
	b0 := fb.NewBlock()
	mem := fb.InitMem()
	tlsCall, m1 := b0.AddCall(mem, vpkg.InternSymbol("runtime.tlsPtr"), nil)
	_ = tlsCall
	regCall, m2 := b0.AddCall(m1.ID(), vpkg.InternSymbol("example.com/vsusp.Callee"), nil)
	_ = regCall
	ifcCall, m3 := b0.AddMemOp(goir.OpIfaceCall, m2.ID(), 0, vpkg.InternSymbol("A()(int)"), 0, []goir.TypeID{vIntT}, fb.Param(0))
	indCall, m4 := b0.AddMemOp(goir.OpCallIndirect, m3.ID(), 0, 0, 0, nil, fb.Param(1))
	_ = indCall
	cZero := b0.AddConstInt(vIntT, 0)
	_, m5 := b0.AddMemOp(goir.OpChanSend, m4.ID(), 0, 0, 0, nil, fb.Param(2), cZero.ID())
	pc := b0.AddOp(goir.OpPreemptCheck, vpkg.MemType(), m5.ID(), 0, 0, 0)
	dr := b0.AddOp(goir.OpDeferRun, vpkg.MemType(), pc.ID(), 0, 0, 0)
	b0.Set(goir.Ret())
	vpkg.AddFunc(fb)
	vpkg.Freeze()
	_ = ifaceT
	_ = fnSig

	fn := vpkg.Func("example.com/vsusp.Check")
	blk := fn.BlockAt(0)
	for vi := range blk.NumValues() {
		v := blk.Value(vi)
		switch v.Op() {
		case goir.OpCall:
			if v.SymName() == "runtime.tlsPtr" && ValueMaySuspend(vpkg, fn, v, pf, nil, false) {
				t.Fatal("runtime.tlsPtr must not suspend")
			}
			if v.SymName() == "example.com/vsusp.Callee" && ValueMaySuspend(vpkg, fn, v, pf, func(string) bool { return false }, false) {
				t.Fatal("custom non-suspending callback must return false")
			}
		case goir.OpIfaceCall:
			_ = ifcCall
			if !ValueMaySuspend(vpkg, fn, v, nil, nil, false) {
				t.Fatal("nil facts OpIfaceCall must conservatively suspend")
			}
		case goir.OpCallIndirect:
			if !ValueMaySuspend(vpkg, fn, v, nil, nil, false) {
				t.Fatal("nil facts OpCallIndirect must conservatively suspend")
			}
		case goir.OpChanSend:
			if !ValueMaySuspend(vpkg, fn, v, pf, nil, false) {
				t.Fatal("OpChanSend must suspend")
			}
		case goir.OpPreemptCheck:
			if !ValueMaySuspend(vpkg, fn, v, pf, nil, false) {
				t.Fatal("OpPreemptCheck must suspend when loop preempt enabled")
			}
		case goir.OpDeferRun:
			if ValueMaySuspend(vpkg, fn, v, pf, nil, false) || !ValueMaySuspend(vpkg, fn, v, pf, nil, true) {
				t.Fatal("OpDeferRun must reflect anyDeferMaySuspend")
			}
		}
	}
	_ = dr

	// 3. FuncFactsFromDerived overlay conversion.
	df := FuncFactsFromDerived(goir.DerivedFuncFacts{
		MaySuspend:   false,
		MaySafepoint: true,
		IsPureLeaf:   false,
		HasEscape:    true,
		Escape:       goir.LocalEscape{NoEscapeParamMask: 1, ReadOnlyParamMask: 1},
	})
	if !df.Reachable() || df.MaySuspend() || !df.MaySafepoint() || df.Escape().ParamEscapes(0) || !df.Escape().ParamReadOnly(0) {
		t.Fatalf("FuncFactsFromDerived mismatch: %+v", df)
	}
}

func TestPlanCodecRoundTripAndTruncatedDecodeErrors(t *testing.T) {
	salt := sha256.Sum256([]byte("codec-fuzz-salt"))
	const (
		bareA   = "A()(int)"
		bareB   = "B()(int)"
		qualA   = "A()(int)#12345678"
		fnSig   = "func()(int)"
		pureSig = "func(int)"
	)
	mainSum := &goir.RawSummary{
		PkgPath:           "main",
		HasFuncBoxedImpls: true,
		HasCCallback:      true,
		Reach: &goir.ReachSummary{
			InitPure: false,
			Imports:  []string{"example.com/dep"},
			SymbolRefs: map[string][]string{
				"main.G": {"example.com/dep.Helper"},
			},
			InitStmts: []goir.InitStmtSummary{
				{Defines: []string{"main.G"}, Refs: []string{"example.com/dep.Helper"}, Pure: true},
			},
		},
		IfaceMethodSets: map[string][]string{
			qualA: {bareA, bareB},
		},
		Funcs: []goir.FuncSummary{
			{
				Sym:              "main.main",
				IsRoot:           true,
				DirectCalls:      []string{"example.com/dep.Helper", "example.com/dep.RunIface"},
				DataRefs:         []string{"main.G", "example.com/dep.Callback", "example.com/dep.Leaf"},
				IfaceCallSlots:   []string{qualA},
				IfaceMethodNames: []string{bareA, "example.com/dep.secret"},
				IndirectCallSigs: []string{fnSig, pureSig},
				FuncValSigs: []goir.FuncSigTarget{
					{SigKey: fnSig, TargetSym: "example.com/dep.Callback"},
					{SigKey: pureSig, TargetSym: "example.com/dep.Leaf"},
				},
				BoxedImpls: []goir.IfaceImpl{
					{SlotKey: bareA, ConcreteMethod: "(*example.com/dep.Box[int]).A", Receiver: "*example.com/dep.Box[int]"},
					{SlotKey: bareB, ConcreteMethod: "(*example.com/dep.Box[int]).B", Receiver: "*example.com/dep.Box[int]"},
					{SlotKey: "example.com/dep.secret()()", ConcreteMethod: "(struct{x int}).secret", Receiver: "struct{x int}"},
				},
				ReachUses: goir.ReachUses{
					UsesMethodMetadata:     true,
					UsesDynamicIfaceAssert: true,
					RuntimeInit:            goir.UsesAlloc | goir.UsesPanic,
				},
			},
		},
	}
	depSum := &goir.RawSummary{
		PkgPath:           "example.com/dep",
		HasFuncBoxedImpls: true,
		Reach:             &goir.ReachSummary{InitPure: true},
		IfaceMethodSets: map[string][]string{
			qualA: {bareA, bareB},
		},
		Funcs: []goir.FuncSummary{
			{
				Sym:               "example.com/dep.Helper",
				InlineCandidate:   true,
				InlineCost:        10,
				InlineBodyHash:    sha256.Sum256([]byte("helper-body")),
				FactoryReturnType: "*example.com/dep.Box[int]",
				Escape: goir.LocalEscape{
					NoEscapeParamMask:    1,
					ReadOnlyParamMask:    1,
					RetAliasParamMask:    2,
					RetSlotParamMasks:    []uint64{2},
					EnvFieldNoEscapeMask: 1,
					BaseNoEscapeMask:     1,
					BaseReadOnlyMask:     1,
					BaseRetAliasMask:     2,
					BaseRetSlotMasks:     []uint64{2},
					CallEdges: []goir.EscapeCallEdge{
						{Callee: "example.com/dep.Leaf", ArgParamMasks: []uint64{1}, RetEscapes: false, RetMutated: false, RetSlotMask: 1},
					},
				},
			},
			{Sym: "example.com/dep.Leaf"},
			{Sym: "example.com/dep.RunIface", IfaceCallSlots: []string{qualA}, IndirectCallSigs: []string{fnSig, pureSig}},
			{Sym: "example.com/dep.Callback", LocalSuspend: true, LocalMayPanic: true},
			{Sym: "(*example.com/dep.Box[int]).A", MethodSlotKey: bareA},
			{Sym: "(*example.com/dep.Box[int]).B", MethodSlotKey: bareB},
			{Sym: "(*example.com/dep.Box[int]).secret", MethodSlotKey: "example.com/dep.secret()()"},
			{Sym: "(struct{x int}).secret", MethodSlotKey: "example.com/dep.secret()()"},
		},
	}

	pf := Analyze([]*goir.RawSummary{mainSum, depSum}, PlanOptions{
		EntryID:         "main",
		BuildConfigSalt: salt,
	})
	if !pf.FuncSigMaySuspendForPkg("example.com/dep", fnSig) || !pf.FuncSigMayPanicForPkg("example.com/dep", fnSig) {
		t.Fatal("expected Callback to mark fnSig MaySuspend and MayPanic")
	}
	if pf.FuncSigMaySuspendForPkg("example.com/dep", pureSig) || pf.FuncSigMayPanicForPkg("example.com/dep", pureSig) {
		t.Fatal("expected pure Leaf target to prove pureSig !MaySuspend and !MayPanic")
	}
	if !pf.FuncSigMaySuspendForPkg("example.com/dep", "func(string)") {
		t.Fatal("unknown signature should conservatively report MaySuspend=true")
	}
	if pf.IfaceSlotForPkg("example.com/dep", qualA).MaySuspend() {
		t.Fatal("non-suspending qualA should have MaySuspend=false")
	}
	// Verify SliceHash includes FuncSig/IfaceSlot/MayPanic/MethodMetadata facts.
	if h := pf.ComputeSliceHash(depSum, salt); h == ([32]byte{}) {
		t.Fatal("zero SliceHash for example.com/dep")
	}

	// Marshal + full unmarshal roundtrip.
	raw, err := pf.MarshalBinary()
	if err != nil {
		t.Fatalf("MarshalBinary: %v", err)
	}
	dec, err := UnmarshalProgramFacts(raw)
	if err != nil {
		t.Fatalf("UnmarshalProgramFacts: %v", err)
	}
	if !dec.FuncSigMaySuspendForPkg("example.com/dep", fnSig) || !dec.FuncSigMayPanicForPkg("example.com/dep", fnSig) {
		t.Fatal("decoded ProgramFacts lost FuncSig MaySuspend/MayPanic")
	}
	if dec.FuncSigMaySuspendForPkg("example.com/dep", pureSig) || dec.FuncSigMayPanicForPkg("example.com/dep", pureSig) {
		t.Fatal("decoded ProgramFacts lost funcSigNoSuspend/funcSigNoPanic")
	}
	if !dec.MethodMetadataObservableForPkg("example.com/dep") {
		t.Fatal("decoded ProgramFacts lost MethodMetadataObservable")
	}

	// Every strict prefix of raw must fail cleanly with an error (no panics),
	// exercising all truncated-stream guards in plan_codec.go and plan_codec_io.go.
	for cut := 0; cut < len(raw); cut++ {
		if _, err := UnmarshalProgramFacts(raw[:cut]); err == nil {
			t.Fatalf("UnmarshalProgramFacts(raw[:%d]) unexpectedly succeeded", cut)
		}
	}
	// Trailing garbage and bad magic/version must also error.
	if _, err := UnmarshalProgramFacts(append(slices.Clone(raw), 0)); err == nil {
		t.Fatal("expected error on trailing bytes")
	}
	badMagic := slices.Clone(raw)
	badMagic[0] ^= 0xff
	if _, err := UnmarshalProgramFacts(badMagic); err == nil {
		t.Fatal("expected error on corrupt magic")
	}
	badVer := slices.Clone(raw)
	badVer[8] ^= 0x01
	if _, err := UnmarshalProgramFacts(badVer); err == nil {
		t.Fatal("expected error on unsupported codec version")
	}

	// Exercise ValueMaySuspend with non-nil ProgramFacts on multi-method OpIfaceCall
	// and typed OpCallIndirect.
	vpkg := goir.NewPackage("example.com/dep", 8, 8)
	intT := vpkg.AddBasicType(goir.TypeInt)
	mSig := vpkg.AddFuncType(nil, []goir.TypeID{intT}, 0, false)
	ifT := vpkg.AddInterfaceType("example.com/dep.AB", []goir.MethodDesc{
		{Name: "A", SigID: mSig},
		{Name: "B", SigID: mSig},
	})
	callSig := vpkg.AddFuncType([]goir.TypeID{ifT, mSig}, nil, 0, false)
	fb := vpkg.NewFuncBuilder("example.com/dep.Probe", callSig)
	b0 := fb.NewBlock()
	_, m1 := b0.AddMemOp(goir.OpIfaceCall, fb.InitMem(), 0, vpkg.InternSymbol(bareA), 0, []goir.TypeID{intT}, fb.Param(0))
	_, _ = b0.AddMemOp(goir.OpCallIndirect, m1.ID(), 0, 0, 0, []goir.TypeID{intT}, fb.Param(1))
	b0.Set(goir.Ret())
	vpkg.AddFunc(fb)
	vpkg.Freeze()
	probeFn := vpkg.Func("example.com/dep.Probe")
	for vi := range probeFn.BlockAt(0).NumValues() {
		v := probeFn.BlockAt(0).Value(vi)
		if v.Op() == goir.OpIfaceCall || v.Op() == goir.OpCallIndirect {
			_ = ValueMaySuspend(vpkg, probeFn, v, pf, nil, false)
		}
	}
}
