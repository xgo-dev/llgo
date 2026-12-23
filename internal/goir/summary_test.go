package goir

import (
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

	// Recursive signature type (type Recur func(Recur)) must hash without non-termination.
	rp := NewPackage("example.com/rec", 8, 8)
	recID := rp.DeclareNamedType("example.com/rec.Recur")
	rp.CompleteFuncType(recID, []TypeID{recID}, nil, directive.CallConvGo, false)
	rfb := rp.NewFuncBuilder("example.com/rec.F", recID)
	rb0 := rfb.AddBlock()
	rfb.SetBlock(rb0, Ret())
	rfn := rp.AddFunc(rfb)
	rp.Freeze()
	if FuncBodyHash(rfn) == ([32]byte{}) {
		t.Fatal("recursive-type FuncBodyHash returned zero")
	}
}
