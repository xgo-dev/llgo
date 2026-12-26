package lir_test

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func buildSampleValidCGU(id string) *lir.CGU {
	cgu := lir.NewCGU(id, 8)
	i8 := cgu.AddType(lir.PhysI8, 1, 1)
	i64 := cgu.AddType(lir.PhysI64, 8, 8)
	ptr := cgu.AddType(lir.PhysPtr, 8, 8)
	arr4 := cgu.AddArrayType(i8, 4)

	fIdx := cgu.InternSrcFile("/src/sample/main.go")
	dtI64 := cgu.AddDebugType(lir.DebugType{
		Kind:       lir.DebugTypeBasic,
		Name:       "int64",
		SizeBytes:  8,
		AlignBytes: 8,
		Encoding:   lir.DWATESigned,
	})
	dtStruct := cgu.AddDebugType(lir.DebugType{
		Kind:       lir.DebugTypeStruct,
		Name:       "Box",
		SizeBytes:  8,
		AlignBytes: 8,
		Fields:     []lir.DebugField{{Name: "V", Type: dtI64, OffsetBytes: 0}},
	})

	cgu.Globals = append(cgu.Globals, lir.Global{
		Sym:     id + ".G",
		TypeID:  arr4,
		Linkage: lir.LinkExternal,
		Const:   true,
		Align:   1,
		Data:    []byte("test"),
	})

	cgu.AddFunc(lir.FuncSpec{
		Sym:     "ext.Sink",
		Linkage: lir.LinkExternal,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: i64}}, Results: []lir.TypeID{i64}},
	})

	fn := cgu.AddFunc(lir.FuncSpec{
		Sym:     id + ".Compute",
		Linkage: lir.LinkExternal,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: i64}}, Results: []lir.TypeID{i64}},
		Platform: lir.PlatformAttr{
			TargetFeatures: "+avx2",
		},
	})
	b0 := fn.AddBlock()
	param0 := fn.AddValue(b0, lir.OpParam, i64, 0, "")
	_ = fn.AddValue(b0, lir.OpSymAddr, ptr, 0, id+".G")
	c1 := fn.AddValue(b0, lir.OpConstInt, i64, 42, "")
	sum := fn.AddValue(b0, lir.OpIAdd, i64, 0, "", param0, c1)
	call := fn.AddValue(b0, lir.OpCall, i64, 0, "ext.Sink", sum)
	fn.SetCallSig(call, lir.FuncSig{
		Params:  []lir.ParamSpec{{TypeID: i64}},
		Results: []lir.TypeID{i64},
	})
	fn.Value(sum).SetLoc(lir.SrcLoc{FileIdx: fIdx, Line: 10, Col: 3})
	fn.Block(b0).SetTermLoc(lir.SrcLoc{FileIdx: fIdx, Line: 11, Col: 1})
	fn.SetBlock(b0, lir.BlockRet, []ssa.ValueID{call}, nil)

	cgu.Debug = &lir.DebugInfo{
		Producer:     "llgo-test",
		UnitName:     id,
		Triple:       "x86_64-unknown-linux-gnu",
		GOOS:         "linux",
		GOARCH:       "amd64",
		AddrSize:     8,
		DWARFVersion: 5,
		Files:        []string{cgu.SrcFile(fIdx)},
		Types:        []lir.DebugType{cgu.DebugTypes[dtI64-1], cgu.DebugTypes[dtStruct-1]},
		Subprograms: []lir.DebugSubprogram{
			{
				Sym:          id + ".Compute",
				Name:         "Compute",
				LinkageName:  id + ".Compute",
				IsDefined:    true,
				Loc:          lir.SrcLoc{FileIdx: fIdx, Line: 9, Col: 1},
				Line:         9,
				RetDebugType: dtI64,
			},
		},
	}
	return cgu
}

func assertPanicsLIR(t *testing.T, name string, fn func()) {
	t.Helper()
	defer func() {
		if r := recover(); r == nil {
			t.Fatalf("%s did not panic on frozen CGU", name)
		}
	}()
	fn()
}

func TestCGUVerifyAndFreezeImmutabilityAndViews(t *testing.T) {
	// Nil CGU checks.
	var nilCGU *lir.CGU
	if nilCGU.IsFrozen() {
		t.Fatal("nil CGU must not be frozen")
	}
	if err := nilCGU.VerifyAndFreeze(); err == nil {
		t.Fatal("nil CGU VerifyAndFreeze must fail")
	}
	if _, err := nilCGU.FrozenView(); err == nil {
		t.Fatal("nil CGU FrozenView must fail")
	}
	if _, err := nilCGU.VerifyForRead(); err == nil {
		t.Fatal("nil CGU VerifyForRead must fail")
	}

	// Invalid CGU fails VerifyAndFreeze and stays mutable.
	bad := lir.NewCGU("example.com/bad", 8)
	bad.Globals = append(bad.Globals, lir.Global{Sym: "bad.g", TypeID: lir.TypeID(99)})
	if err := bad.VerifyAndFreeze(); err == nil {
		t.Fatal("invalid CGU VerifyAndFreeze must fail")
	}
	if bad.IsFrozen() {
		t.Fatal("failed VerifyAndFreeze must leave CGU unfrozen")
	}
	assertPanicsLIR(t, "Freeze invalid CGU", func() { bad.Freeze() })

	// Valid CGU freezes cleanly, sets Hash, and blocks all API mutations.
	cgu := buildSampleValidCGU("example.com/frozen")
	if cgu.IsFrozen() {
		t.Fatal("fresh CGU must not be frozen")
	}
	if _, err := cgu.FrozenView(); err == nil {
		t.Fatal("unfrozen CGU FrozenView must return error")
	}

	// VerifyForRead on unfrozen CGU verifies once without freezing.
	before := lir.SnapshotVerifyStats()
	fcUnfrozen, err := cgu.VerifyForRead()
	if err != nil {
		t.Fatalf("VerifyForRead(unfrozen): %v", err)
	}
	after := lir.SnapshotVerifyStats()
	if after.CGUsVerified-before.CGUsVerified != 1 {
		t.Fatalf("unfrozen VerifyForRead CGUsVerified delta = %d, want 1", after.CGUsVerified-before.CGUsVerified)
	}
	if cgu.IsFrozen() || fcUnfrozen.IsFrozen() {
		t.Fatal("VerifyForRead must not mutate frozen state")
	}

	// Freeze via VerifyAndFreeze (idempotent).
	if err := cgu.VerifyAndFreeze(); err != nil {
		t.Fatalf("VerifyAndFreeze: %v", err)
	}
	if !cgu.IsFrozen() {
		t.Fatal("CGU must be frozen after VerifyAndFreeze")
	}
	if cgu.Hash == ([32]byte{}) || cgu.Hash != cgu.ComputeHash() {
		t.Fatal("VerifyAndFreeze must populate canonical Hash")
	}

	// Second VerifyAndFreeze and VerifyForRead must take the O(1) fast path (0 Verify calls).
	beforeFast := lir.SnapshotVerifyStats()
	if err := cgu.VerifyAndFreeze(); err != nil {
		t.Fatalf("idempotent VerifyAndFreeze: %v", err)
	}
	cgu.Freeze()
	fc, err := cgu.VerifyForRead()
	if err != nil {
		t.Fatalf("VerifyForRead(frozen): %v", err)
	}
	afterFast := lir.SnapshotVerifyStats()
	if afterFast.CGUsVerified-beforeFast.CGUsVerified != 0 {
		t.Fatalf("frozen VerifyForRead triggered redundant Verify (delta=%d)", afterFast.CGUsVerified-beforeFast.CGUsVerified)
	}

	// FrozenView read-only accessors must return accurate data and isolated copies.
	fc2, err := cgu.FrozenView()
	if err != nil {
		t.Fatalf("FrozenView(frozen): %v", err)
	}
	if !fc.Valid() || !fc2.Valid() || fc.ID() != cgu.ID || fc.AddrSize() != 8 || fc.Hash() != cgu.Hash || !fc.IsFrozen() {
		t.Fatalf("FrozenCGU metadata mismatch: id=%q addr=%d frozen=%v", fc.ID(), fc.AddrSize(), fc.IsFrozen())
	}
	if fc.NumTypes() != cgu.NumTypes() || !fc.ValidTypeID(0) || fc.Type(0).Kind() != lir.PhysI8 {
		t.Fatalf("FrozenCGU type access mismatch")
	}
	if !fc.HasDebug() || fc.NumSrcFiles() != 1 || fc.SrcFile(1) != "/src/sample/main.go" || fc.NumDebugTypes() != 2 {
		t.Fatalf("FrozenCGU debug access mismatch")
	}
	dtCopy, ok := fc.DebugType(2)
	if !ok || dtCopy.Name != "Box" || len(dtCopy.Fields) != 1 {
		t.Fatalf("FrozenCGU.DebugType(2) mismatch: %+v, %v", dtCopy, ok)
	}
	dtCopy.Fields[0].Name = "MUTATED"
	if cgu.DebugTypes[1].Fields[0].Name != "V" {
		t.Fatal("mutating DebugType copy aliased underlying CGU.DebugTypes")
	}
	if _, ok := fc.DebugType(0); ok {
		t.Fatal("DebugType(0) must return false")
	}

	// FrozenGlobal copy isolation.
	if fc.NumGlobals() != 1 {
		t.Fatalf("NumGlobals = %d, want 1", fc.NumGlobals())
	}
	var globVisited int
	for idx, g := range fc.Globals() {
		globVisited++
		if idx != 0 || !g.Valid() || g.Sym() != cgu.ID+".G" || g.DataLen() != 4 || g.DataByte(0) != 't' || !g.Const() || g.IsTLS() || g.TLSModel() != lir.TLSNone || g.ExternDecl() || g.UnnamedAddr() {
			t.Fatalf("FrozenGlobal mismatch: sym=%q len=%d", g.Sym(), g.DataLen())
		}
		if g.TypeID() != cgu.Globals[0].TypeID || g.Type().Kind() != lir.PhysArray || g.Linkage() != lir.LinkExternal || g.Vis() != lir.VisDefault || g.Align() != 1 || g.Section() != "" || g.NumRelocs() != 0 {
			t.Fatalf("FrozenGlobal field mismatch")
		}
		for range g.Relocs() {
			t.Fatal("unexpected reloc on test global")
		}
		dCopy := g.DataCopy()
		dCopy[0] = 'X'
		if cgu.Globals[0].Data[0] != 't' {
			t.Fatal("FrozenGlobal.DataCopy aliased underlying Global.Data")
		}
		gClone := g.Clone()
		gClone.Data[1] = 'Y'
		if cgu.Globals[0].Data[1] != 'e' {
			t.Fatal("FrozenGlobal.Clone aliased underlying Global.Data")
		}
	}
	if globVisited != 1 {
		t.Fatalf("Globals iterator visited %d, want 1", globVisited)
	}

	// FrozenFunc / FrozenBlock / FrozenValue copy isolation.
	if fc.NumFuncs() != 2 {
		t.Fatalf("NumFuncs = %d, want 2", fc.NumFuncs())
	}
	var funcVisited int
	for range fc.Funcs() {
		funcVisited++
	}
	if funcVisited != 2 {
		t.Fatalf("Funcs iterator visited %d, want 2", funcVisited)
	}
	if _, ok := fc.Func("missing.sym"); ok {
		t.Fatal("missing func lookup must return false")
	}
	ff, ok := fc.Func(cgu.ID + ".Compute")
	if !ok || !ff.Valid() || ff.IsDecl() || ff.Sym() != cgu.ID+".Compute" || ff.Linkage() != lir.LinkExternal || ff.Vis() != lir.VisDefault || ff.Attr() != 0 || ff.Section().Kind != 0 || ff.Platform().TargetFeatures != "+avx2" || ff.Weight() <= 0 {
		t.Fatalf("FrozenFunc mismatch")
	}
	specCopy := ff.SpecCopy()
	specCopy.Sig.Params[0].TypeID = 99
	if cgu.Func(cgu.ID + ".Compute").Spec.Sig.Params[0].TypeID == 99 {
		t.Fatal("FrozenFunc.SpecCopy aliased underlying FuncSpec.Sig.Params")
	}
	if ff.NumBlocks() != 1 || ff.NumCallSigs() != 1 || ff.NumValues() < 5 {
		t.Fatalf("FrozenFunc counts mismatch: blocks=%d callSigs=%d values=%d", ff.NumBlocks(), ff.NumCallSigs(), ff.NumValues())
	}
	blk := ff.Block(0)
	if blk.ID() != 0 || blk.Kind() != lir.BlockRet || blk.NumPreds() != 0 || blk.NumSuccs() != 0 || blk.NumControls() != 1 || blk.Control(0) == ssa.NoValue || blk.NumSwitchCases() != 0 || blk.TermLoc().Line != 11 || blk.TermInlSite() != 0 {
		t.Fatalf("FrozenBlock mismatch")
	}
	var blockCount int
	for range ff.Blocks() {
		blockCount++
	}
	if blockCount != 1 {
		t.Fatalf("Blocks iterator visited %d, want 1", blockCount)
	}
	callVal := blk.Value(blk.NumValues() - 1)
	if callVal.Op() != lir.OpCall || callVal.AuxInt() != 0 || callVal.AuxSym() != "ext.Sink" || callVal.Loc().Line != 0 || callVal.NumArgs() != 1 || callVal.Arg(0).Op() != lir.OpIAdd || callVal.BlockID() != 0 || callVal.Type().Kind() != lir.PhysI64 || callVal.Flags() != 0 || callVal.HasFlag(lir.FlagVolatile) || callVal.InlSite() != 0 {
		t.Fatalf("FrozenValue mismatch: op=%v sym=%q", callVal.Op(), callVal.AuxSym())
	}
	if _, ok := ff.CallSig(ssa.ValueID(1)); ok {
		t.Fatal("unexpected CallSig on OpParam")
	}
	if csig, ok := ff.CallSig(callVal.ID()); !ok || len(csig.Params) != 1 {
		t.Fatalf("FrozenFunc.CallSig failed")
	} else {
		csig.Params[0].TypeID = 77
		if origSig, _ := cgu.Func(cgu.ID + ".Compute").CallSig(callVal.ID()); origSig.Params[0].TypeID == 77 {
			t.Fatal("FrozenFunc.CallSig aliased underlying callSigs")
		}
	}

	// Verify switch/CFG/reloc read-only accessors on a second frozen CGU.
	swCGU := lir.NewCGU("example.com/sw", 8)
	swI64 := swCGU.AddType(lir.PhysI64, 8, 8)
	swPtr := swCGU.AddType(lir.PhysPtr, 8, 8)
	swCGU.Globals = append(swCGU.Globals, lir.Global{
		Sym: "example.com/sw.Tab", TypeID: swPtr, Linkage: lir.LinkExternal, Align: 8,
		Data: make([]byte, 8), Relocs: []lir.Reloc{{Offset: 0, Sym: "example.com/sw.Sw", Kind: lir.RelocAbsPtr}},
	})
	swFn := swCGU.AddFunc(lir.FuncSpec{
		Sym: "example.com/sw.Sw", Linkage: lir.LinkExternal,
		Sig: lir.FuncSig{Params: []lir.ParamSpec{{TypeID: swI64}}, Results: []lir.TypeID{swI64}},
	})
	sb0 := swFn.AddBlock()
	sb1 := swFn.AddBlock()
	sb2 := swFn.AddBlock()
	sp0 := swFn.AddValue(sb0, lir.OpParam, swI64, 0, "")
	swFn.SetBlock(sb0, lir.BlockSwitch, []ssa.ValueID{sp0}, []ssa.BlockID{sb1, sb2}, 7)
	sc1 := swFn.AddValue(sb1, lir.OpConstInt, swI64, 1, "")
	swFn.SetBlock(sb1, lir.BlockRet, []ssa.ValueID{sc1}, nil)
	sc2 := swFn.AddValue(sb2, lir.OpConstInt, swI64, 2, "")
	swFn.SetBlock(sb2, lir.BlockRet, []ssa.ValueID{sc2}, nil)
	swCGU.Freeze()
	swFC, err := swCGU.FrozenView()
	if err != nil {
		t.Fatalf("swCGU.FrozenView: %v", err)
	}
	if swFC.Global(0).Reloc(0).Sym != "example.com/sw.Sw" {
		t.Fatal("FrozenGlobal.Reloc mismatch")
	}
	swFF := swFC.FuncAt(0)
	if swFF.Block(sb0).Succ(1) != sb2 || swFF.Block(sb0).SwitchCase(0) != 7 || swFF.Block(sb1).Pred(0) != sb0 {
		t.Fatal("FrozenBlock CFG/switch accessors mismatch")
	}

	// Every mutator method on CGU, Func, Block, Value MUST panic on a frozen CGU.
	fn := cgu.Func(cgu.ID + ".Compute")
	b0 := fn.Block(0)
	v1 := fn.Value(1)
	assertPanicsLIR(t, "CGU.AddType", func() { cgu.AddType(lir.PhysI32, 4, 4) })
	assertPanicsLIR(t, "CGU.AddArrayType", func() { cgu.AddArrayType(0, 2) })
	assertPanicsLIR(t, "CGU.AddVecType", func() { cgu.AddVecType(0, 4) })
	assertPanicsLIR(t, "CGU.AddStructType", func() { cgu.AddStructType(8, 8, false, 1) })
	assertPanicsLIR(t, "CGU.AddFunc", func() { cgu.AddFunc(lir.FuncSpec{Sym: "x"}) })
	assertPanicsLIR(t, "CGU.NewDetachedFunc", func() { cgu.NewDetachedFunc(lir.FuncSpec{Sym: "x"}) })
	assertPanicsLIR(t, "CGU.InternSrcFile", func() { cgu.InternSrcFile("/new.go") })
	assertPanicsLIR(t, "CGU.AddDebugType", func() { cgu.AddDebugType(lir.DebugType{Kind: lir.DebugTypeBasic}) })
	assertPanicsLIR(t, "CGU.SetDebugType", func() { cgu.SetDebugType(1, lir.DebugType{Kind: lir.DebugTypeBasic}) })
	assertPanicsLIR(t, "Func.Reserve", func() { fn.Reserve(2, 10, 10) })
	assertPanicsLIR(t, "Func.AddBlock", func() { fn.AddBlock() })
	assertPanicsLIR(t, "Func.AddValue", func() { fn.AddValue(0, lir.OpConstInt, 1, 0, "") })
	assertPanicsLIR(t, "Func.SetValueArgs", func() { fn.SetValueArgs(1) })
	assertPanicsLIR(t, "Func.SetCallSig", func() { fn.SetCallSig(callVal.ID(), lir.FuncSig{}) })
	assertPanicsLIR(t, "Func.SetBlock", func() { fn.SetBlock(0, lir.BlockUnreachable, nil, nil) })
	assertPanicsLIR(t, "Block.SetTermLoc", func() { b0.SetTermLoc(lir.SrcLoc{Line: 99}) })
	assertPanicsLIR(t, "Block.SetTermInlSite", func() { b0.SetTermInlSite(1) })
	assertPanicsLIR(t, "Value.SetFlags", func() { v1.SetFlags(lir.FlagVolatile) })
	assertPanicsLIR(t, "Value.AddFlags", func() { v1.AddFlags(lir.FlagVolatile) })
	assertPanicsLIR(t, "Value.ClearFlags", func() { v1.ClearFlags(lir.FlagVolatile) })
	assertPanicsLIR(t, "Value.SetLoc", func() { v1.SetLoc(lir.SrcLoc{Line: 99}) })
	assertPanicsLIR(t, "Value.SetInlSite", func() { v1.SetInlSite(1) })
	assertPanicsLIR(t, "Value.SetArgs", func() { v1.SetArgs() })

	// Direct exported-field tamper detection: structural header, slice-length,
	// and Debug-pointer tampering invalidate IsFrozen().
	origDebug := cgu.Debug
	cgu.Debug = &lir.DebugInfo{}
	if cgu.IsFrozen() {
		t.Fatal("IsFrozen must detect post-freeze Debug pointer replacement")
	}
	cgu.Debug = origDebug
	if !cgu.IsFrozen() {
		t.Fatal("restoring Debug pointer should restore structural tamper check")
	}

	origSrcFiles := cgu.SrcFiles
	cgu.SrcFiles = append(cgu.SrcFiles, "/tampered.go")
	if cgu.IsFrozen() {
		t.Fatal("IsFrozen must detect post-freeze SrcFiles slice length tamper")
	}
	cgu.SrcFiles = origSrcFiles

	origDebugTypes := cgu.DebugTypes
	cgu.DebugTypes = append(cgu.DebugTypes, lir.DebugType{Kind: lir.DebugTypeBasic})
	if cgu.IsFrozen() {
		t.Fatal("IsFrozen must detect post-freeze DebugTypes slice length tamper")
	}
	cgu.DebugTypes = origDebugTypes

	// Documented boundary of the O(1) structural tamper check: in-place mutation
	// of exported backing slice elements violates the post-freeze ownership
	// contract and is intentionally not detected in O(1).
	cgu.Globals[0].Data[0] ^= 0xff
	if !cgu.IsFrozen() {
		t.Fatal("expected O(1) structural check not to deep-hash in-place Data byte edits")
	}
	cgu.Globals[0].Data[0] ^= 0xff

	cgu.Globals = append(cgu.Globals, lir.Global{Sym: "bad.tampered", TypeID: lir.TypeID(999)})
	if cgu.IsFrozen() {
		t.Fatal("IsFrozen must detect post-freeze exported slice length tamper")
	}
	if err := cgu.VerifyAndFreeze(); err == nil {
		t.Fatal("VerifyAndFreeze must fail on tampered frozen CGU")
	}
	if _, err := cgu.VerifyForRead(); err == nil {
		t.Fatal("VerifyForRead must re-verify and reject tampered CGU")
	}
}
