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
		var boxed []string
		if callMethodByName {
			boxed = []string{`*N("example.com/lib.Config")`}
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
					BoxedTypes:       boxed,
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
				{
					Sym:           "(*example.com/lib.UnboxedOnly).Dead",
					MethodSlotKey: "Dead()()",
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
		t.Fatal("UsesReflect=true must retain all methods of boxed types")
	}
	if pfReflect.Func("(*example.com/lib.UnboxedOnly).Dead").Reachable() {
		t.Fatal("UsesReflect=true in closed type domain must prune unboxed types' methods")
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
	_, m5nb := b0.AddMemOp(goir.OpChanSend, m5.ID(), 0, 0, 0, nil, fb.Param(2), cZero.ID())
	m5nb.AddFlags(goir.FlagNonBlock)
	selBlk, m5s := b0.AddMemOp(goir.OpChanSelect, m5nb.ID(), 0, 0, 0, []goir.TypeID{vIntT}, fb.Param(2))
	_ = selBlk
	selNB, m5snb := b0.AddMemOp(goir.OpChanSelect, m5s.ID(), 0, 0, 0, []goir.TypeID{vIntT}, fb.Param(2))
	selNB[0].Arg(0).AddFlags(goir.FlagNonBlock)
	pc := b0.AddOp(goir.OpPreemptCheck, vpkg.MemType(), m5snb.ID(), 0, 0, 0)
	dr := b0.AddOp(goir.OpDeferRun, vpkg.MemType(), pc.ID(), 0, 0, 0)
	b0.Set(goir.Ret())
	vpkg.AddFunc(fb)
	vpkg.Freeze()
	_ = ifaceT
	_ = fnSig

	fn := vpkg.Func("example.com/vsusp.Check")
	blk := fn.BlockAt(0)
	var seenNBChan, seenBlkSelect, seenNBSelect bool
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
			if v.HasFlag(goir.FlagNonBlock) {
				seenNBChan = true
				if ValueMaySuspend(vpkg, fn, v, pf, nil, false) {
					t.Fatal("non-blocking OpChanSend must not suspend")
				}
			} else if !ValueMaySuspend(vpkg, fn, v, pf, nil, false) {
				t.Fatal("blocking OpChanSend must suspend")
			}
		case goir.OpChanSelect:
			if v.HasFlag(goir.FlagNonBlock) {
				seenNBSelect = true
				if ValueMaySuspend(vpkg, fn, v, pf, nil, false) {
					t.Fatal("non-blocking OpChanSelect must not suspend")
				}
			} else {
				seenBlkSelect = true
				if !ValueMaySuspend(vpkg, fn, v, pf, nil, false) {
					t.Fatal("blocking OpChanSelect must suspend")
				}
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
	if !seenNBChan || !seenBlkSelect || !seenNBSelect {
		t.Fatalf("missing non-blocking channel/select assertions: nbChan=%v blkSel=%v nbSel=%v", seenNBChan, seenBlkSelect, seenNBSelect)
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

func TestAnalyzeNoReturnTrapsDoNotPropagateMaySuspend(t *testing.T) {
	salt := sha256.Sum256([]byte("noreturn-trap-nosuspend"))
	mainSum := &goir.RawSummary{
		PkgPath: "main",
		Reach:   &goir.ReachSummary{InitPure: true, Imports: []string{"runtime", "internal/runtime/maps"}},
		Funcs: []goir.FuncSummary{
			{
				Sym:         "main.main",
				IsRoot:      true,
				DirectCalls: []string{"main.rangeYield", "main.mapCheck"},
			},
			{
				Sym:         "main.rangeYield",
				DirectCalls: []string{"runtime.rtRangeFuncPanic"},
			},
			{
				Sym:         "main.mapCheck",
				DirectCalls: []string{"internal/runtime/maps.fatal"},
			},
		},
	}
	rtSum := &goir.RawSummary{
		PkgPath: "runtime",
		Reach:   &goir.ReachSummary{InitPure: true},
		Funcs: []goir.FuncSummary{
			{
				Sym:           "runtime.rtRangeFuncPanic",
				LocalMayPanic: true,
				DirectCalls:   []string{"runtime.gopanic"},
			},
			{
				Sym:           "runtime.gopanic",
				LocalMayPanic: true,
				DirectCalls:   []string{"C._Unwind_ForcedUnwind"},
			},
		},
	}
	mapsSum := &goir.RawSummary{
		PkgPath: "internal/runtime/maps",
		Reach:   &goir.ReachSummary{InitPure: true},
		Funcs: []goir.FuncSummary{
			{
				Sym:         "internal/runtime/maps.fatal",
				DirectCalls: []string{"C.abort"},
			},
		},
	}

	pf := Analyze([]*goir.RawSummary{mainSum, rtSum, mapsSum}, PlanOptions{EntryID: "main", BuildConfigSalt: salt})

	for _, tc := range []struct {
		sym     string
		wantPan bool
	}{
		{"main.rangeYield", true},
		{"main.mapCheck", false},
		{"main.main", true},
	} {
		ff := pf.Func(tc.sym)
		if !ff.Reachable() {
			t.Fatalf("%s must be reachable", tc.sym)
		}
		if ff.MaySuspend() {
			t.Fatalf("%s must not inherit MaySuspend from noreturn trap", tc.sym)
		}
		if !ff.MaySafepoint() {
			t.Fatalf("%s must keep MaySafepoint=true across noreturn trap call", tc.sym)
		}
		if ff.MayPanic() != tc.wantPan {
			t.Fatalf("%s MayPanic = %v, want %v", tc.sym, ff.MayPanic(), tc.wantPan)
		}
	}
	if !pf.Func("runtime.rtRangeFuncPanic").Reachable() || !pf.Func("internal/runtime/maps.fatal").Reachable() {
		t.Fatal("noreturn traps must remain reachable for linking")
	}
}
