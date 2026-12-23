package goir

import (
	"slices"
	"testing"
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
