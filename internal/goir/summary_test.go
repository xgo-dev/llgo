package goir

import (
	"go/ast"
	"go/constant"
	gotypes "go/types"
	"slices"
	"testing"

	"github.com/xgo-dev/llgo/directive"
)

func TestRawSummaryDigestEmptyCollections(t *testing.T) {
	var missing *RawSummary
	if missing.Digest() != ([32]byte{}) || missing.Digest() == (&RawSummary{}).Digest() {
		t.Fatal("missing summary needs a distinct zero digest")
	}
	empty := &RawSummary{PkgPath: "p", Reach: &ReachSummary{}}
	allocated := &RawSummary{
		PkgPath: "p", Funcs: []FuncSummary{}, BoxedImpls: []IfaceImpl{},
		Reach: &ReachSummary{
			Imports: []string{}, AsmRefs: []string{}, SymbolRefs: map[string][]string{}, InitStmts: []InitStmtSummary{},
		},
	}
	if empty.Digest() != allocated.Digest() {
		t.Fatal("nil and allocated empty collections must share a digest")
	}
	allocated.Reach = nil
	if empty.Digest() == allocated.Digest() {
		t.Fatal("missing reach metadata must remain distinct from known empty metadata")
	}
}

func TestRawSummaryDigestSetsAndInitOrder(t *testing.T) {
	a := IfaceImpl{SlotKey: "Read", ConcreteMethod: "p.A.Read"}
	b := IfaceImpl{SlotKey: "Read", ConcreteMethod: "p.B.Read"}
	s := &RawSummary{
		PkgPath: "p", BoxedImpls: []IfaceImpl{b, a, b},
		Reach: &ReachSummary{
			SymbolRefs: map[string][]string{"p.x": nil},
			InitStmts:  []InitStmtSummary{{Defines: []string{"p.x"}}, {Refs: []string{"p.x"}}},
		},
	}
	digest := s.Digest()
	if !slices.Equal(s.BoxedImpls, []IfaceImpl{b, a, b}) {
		t.Fatal("Digest modified the source summary")
	}
	s.BoxedImpls = []IfaceImpl{a, b}
	s.Reach.SymbolRefs["p.x"] = []string{}
	s.Reach.InitStmts[0].Refs = []string{}
	if s.Digest() != digest {
		t.Fatal("equivalent sets must share a digest")
	}
	s.BoxedImpls = []IfaceImpl{a}
	if s.Digest() == digest {
		t.Fatal("removing a distinct implementation must change the digest")
	}
	s.BoxedImpls = []IfaceImpl{a, b}
	slices.Reverse(s.Reach.InitStmts)
	if s.Digest() == digest {
		t.Fatal("changing initializer order must change the digest")
	}
}

func TestFuncBodyHashCoversPolicyFeaturesAndRecursiveTypes(t *testing.T) {
	if got := FuncBodyHash(Func{}); got != ([32]byte{}) {
		t.Fatalf("invalid Func must produce zero FuncBodyHash, got %x", got)
	}

	build := func(policy FuncPolicy, feat string) Func {
		p := NewPackage("example.com/q", 8, 8)
		i64 := p.AddBasicType(TypeInt64)
		sig := p.AddFuncType([]TypeID{i64}, []TypeID{i64}, directive.CallConvGo, false)
		fb := p.NewFuncBuilder("example.com/q.Wrap", sig)
		fb.SetPolicy(policy)
		fb.SetTargetFeatures(feat)
		b0 := fb.AddBlock()
		c := fb.AddConstInt(b0, i64, 7)
		fb.SetBlock(b0, Ret(c))
		fn := p.AddFunc(fb)
		p.Freeze()
		return fn
	}

	plain := build(0, "")
	esc := build(PolicyUintptrEscapes, "")
	noInl := build(PolicyNoInline, "")
	skipCross := build(PolicySkipCrossInl, "")
	avx := build(0, "+avx2")

	// Func.String() is identical for plain and esc, proving FuncBodyHash does NOT
	// rely on human-readable debug formatting and distinguishes inline-relevant policy.
	if plain.String() != esc.String() {
		t.Fatalf("expected identical debug String() across policy toggle:\n%s\nvs\n%s", plain.String(), esc.String())
	}
	hPlain := FuncBodyHash(plain)
	for name, other := range map[string]Func{
		"PolicyUintptrEscapes": esc,
		"PolicyNoInline":       noInl,
		"PolicySkipCrossInl":   skipCross,
		"TargetFeatures":       avx,
	} {
		if FuncBodyHash(other) == hPlain {
			t.Fatalf("FuncBodyHash ignored %s change", name)
		}
	}

	// Recursive signature type (type Recur func(Recur)) must hash without non-termination
	// AND produce identical hashes across distinct equivalent TypeIDs.
	buildRec := func(dupTypes bool) Func {
		rp := NewPackage("example.com/rec", 8, 8)
		if dupTypes {
			_ = rp.AddBasicType(TypeInt64) // shift TypeIDs
		}
		recID := rp.DeclareNamedType("example.com/rec.Recur")
		rp.CompleteFuncType(recID, []TypeID{recID}, nil, directive.CallConvGo, false)
		rfb := rp.NewFuncBuilder("example.com/rec.F", recID)
		rb0 := rfb.AddBlock()
		rfb.SetBlock(rb0, Ret())
		rfn := rp.AddFunc(rfb)
		rp.Freeze()
		return rfn
	}
	hRec1 := FuncBodyHash(buildRec(false))
	hRec2 := FuncBodyHash(buildRec(true))
	if hRec1 == ([32]byte{}) || hRec1 != hRec2 {
		t.Fatalf("recursive-type FuncBodyHash failed stability: %x vs %x", hRec1, hRec2)
	}
}

func TestFuncBodyHashIgnoresUnrelatedSymbolsAndArenaTypeSharing(t *testing.T) {
	// 1. Editing an unrelated private function's string (occupying SymID(0))
	//    must NOT change q.Wrap's FuncBodyHash, while changing a real call target MUST.
	buildWithPrivateStr := func(privStr, callTarget string) Func {
		p := NewPackage("example.com/q", 8, 8)
		strT := p.AddBasicType(TypeString)
		i64 := p.AddBasicType(TypeInt64)
		privSig := p.AddFuncType(nil, []TypeID{strT}, directive.CallConvGo, false)
		pfb := p.NewFuncBuilder("example.com/q.privateHelper", privSig)
		pb0 := pfb.AddBlock()
		ps := pfb.AddConstString(pb0, strT, privStr) // registers SymID(0)!
		pfb.SetBlock(pb0, Ret(ps))
		_ = p.AddFunc(pfb)

		wrapSig := p.AddFuncType(nil, []TypeID{i64}, directive.CallConvGo, false)
		wfb := p.NewFuncBuilder("example.com/q.Wrap", wrapSig)
		wb0 := wfb.AddBlock()
		if callTarget != "" {
			sym := p.AddSymbol(callTarget)
			res, _ := wfb.AddCall(wb0, wfb.InitMem(), sym, []TypeID{i64})
			wfb.SetBlock(wb0, Ret(res[0]))
		} else {
			c7 := wfb.AddConstInt(wb0, i64, 7) // auxSym is unused 0!
			wfb.SetBlock(wb0, Ret(c7))
		}
		fn := p.AddFunc(wfb)
		p.Freeze()
		return fn
	}

	hAlpha := FuncBodyHash(buildWithPrivateStr("alpha", ""))
	hBeta := FuncBodyHash(buildWithPrivateStr("beta", ""))
	if hAlpha != hBeta {
		t.Fatal("editing an unrelated private function's string invalidated q.Wrap FuncBodyHash")
	}
	hCallA := FuncBodyHash(buildWithPrivateStr("alpha", "example.com/r.StepA"))
	hCallB := FuncBodyHash(buildWithPrivateStr("alpha", "example.com/r.StepB"))
	if hCallA == hCallB {
		t.Fatal("changing an actual call target symbol failed to change FuncBodyHash")
	}

	// 2. Sharing vs duplicating equivalent TypeID records (int64) in the arena
	//    must produce the exact same FuncBodyHash.
	buildTypeSharing := func(duplicateConstType bool) Func {
		p := NewPackage("example.com/q", 8, 8)
		i64Sig := p.AddBasicType(TypeInt64)
		i64Const := i64Sig
		if duplicateConstType {
			i64Const = p.AddBasicType(TypeInt64)
		}
		sig := p.AddFuncType(nil, []TypeID{i64Sig}, directive.CallConvGo, false)
		fb := p.NewFuncBuilder("example.com/q.Wrap", sig)
		b0 := fb.AddBlock()
		c7 := fb.AddConstInt(b0, i64Const, 7)
		fb.SetBlock(b0, Ret(c7))
		fn := p.AddFunc(fb)
		p.Freeze()
		return fn
	}

	fShared := buildTypeSharing(false)
	fDup := buildTypeSharing(true)
	if !fShared.Sig().Identical(fDup.Sig()) || fShared.String() != fDup.String() {
		t.Fatal("expected identical signatures and textual dumps")
	}
	if FuncBodyHash(fShared) != FuncBodyHash(fDup) {
		t.Fatal("duplicating equivalent TypeID record in arena changed FuncBodyHash")
	}

	// 3. Recursive named struct `type Node struct { Next *Node }` with `func Wrap(*Node)`:
	//    sharing vs duplicating the `*Node` pointer TypeID between Next and Wrap's parameter
	//    MUST produce identical FuncBodyHash, while changing Node's definition MUST invalidate it.
	buildRecursiveNode := func(duplicatePtr, addValField bool) Func {
		p := NewPackage("example.com/q", 8, 8)
		nodeID := p.DeclareNamedType("example.com/q.Node")
		nextPtr := p.AddPointerType(nodeID)
		fields := []FieldDesc{{Name: "Next", TypeID: nextPtr}}
		if addValField {
			i64 := p.AddBasicType(TypeInt64)
			fields = append(fields, FieldDesc{Name: "Val", TypeID: i64})
		}
		p.CompleteStructType(nodeID, fields)
		paramPtr := nextPtr
		if duplicatePtr {
			paramPtr = p.AddPointerType(nodeID)
		}
		sig := p.AddFuncType([]TypeID{paramPtr}, nil, directive.CallConvGo, false)
		fb := p.NewFuncBuilder("example.com/q.Wrap", sig)
		b0 := fb.AddBlock()
		fb.SetBlock(b0, Ret())
		fn := p.AddFunc(fb)
		p.Freeze()
		return fn
	}

	nShared := buildRecursiveNode(false, false)
	nDupPtr := buildRecursiveNode(true, false)
	nChanged := buildRecursiveNode(false, true)
	if !nShared.Sig().Identical(nDupPtr.Sig()) {
		t.Fatal("expected shared and duplicated *Node signatures to be identical")
	}
	if FuncBodyHash(nShared) != FuncBodyHash(nDupPtr) {
		t.Fatal("duplicating *Node TypeID for recursive struct changed FuncBodyHash")
	}
	if FuncBodyHash(nShared) == FuncBodyHash(nChanged) {
		t.Fatal("changing recursive Node struct definition must change FuncBodyHash")
	}
}

func TestEncodeStaticAddrOrFuncAVRTwoBytePointer(t *testing.T) {
	pkg := NewPackage("example.com/avr", 4, 4)
	u8TID := pkg.AddBasicType(TypeUint8)
	ptr2TID := TypeID(len(pkg.types))
	pkg.types = append(pkg.types, typeRecord{
		id: ptr2TID, kind: TypePointer, size: 2, align: 2, hasPtrs: true, hasAnyPtr: true, elemID: u8TID,
	})
	addrExpr := &ast.BasicLit{Value: "0x0025"}
	b := &pkgBuilder{
		pkg: pkg,
		info: &gotypes.Info{
			Types: map[ast.Expr]gotypes.TypeAndValue{
				addrExpr: {Value: constant.MakeUint64(0x0025)},
			},
		},
	}
	buf, relocs, ok := (&staticInitEncoder{b: b}).encodeAddrOrFunc(addrExpr, pkg.Type(ptr2TID))
	if !ok || len(relocs) != 0 || len(buf) != 2 || buf[0] != 0x25 || buf[1] != 0x00 {
		t.Fatalf("encodeAddrOrFunc(2B ptr) = (%x, %+v, %v), want (2500, nil, true)", buf, relocs, ok)
	}
}
