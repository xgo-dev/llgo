package ipa

import (
	"bytes"
	"crypto/sha256"
	"reflect"
	"testing"

	"github.com/xgo-dev/llgo/internal/goir"
)

func TestProgramFactsBinaryRoundTrip(t *testing.T) {
	bodyHash := sha256.Sum256([]byte("dep.Add-body"))
	depSum := &goir.RawSummary{
		PkgPath: "example.com/dep",
		Funcs: []goir.FuncSummary{
			{
				Sym:             "example.com/dep.Add",
				InlineCost:      12,
				InlineCandidate: true,
				InlineBodyHash:  bodyHash,
				Escape: goir.LocalEscape{
					NoEscapeParamMask: 0b11,
					ReadOnlyParamMask: 0b01,
					RetAliasParamMask: 0b10,
					RetSlotParamMasks: []uint64{0b10, 0},
				},
			},
			{
				Sym:               "example.com/dep.NewReader",
				FactoryReturnType: "*example.com/dep.Buf",
				LocalSafepoint:    true,
			},
			{
				Sym: "(*example.com/dep.Buf).Read",
			},
		},
		BoxedImpls: []goir.IfaceImpl{
			{SlotKey: "Read([]byte)(int,error)", ConcreteMethod: "(*example.com/dep.Buf).Read"},
		},
		Reach: &goir.ReachSummary{
			InitPure: true,
			InitStmts: []goir.InitStmtSummary{
				{Pure: true, Defines: []string{"example.com/dep.tbl"}},
			},
		},
	}
	mainSum := &goir.RawSummary{
		PkgPath: "main",
		Funcs: []goir.FuncSummary{
			{
				Sym:            "main.main",
				IsRoot:         true,
				DirectCalls:    []string{"example.com/dep.Add", "example.com/dep.NewReader"},
				IfaceCallSlots: []string{"Read([]byte)(int,error)"},
				ReachUses: goir.ReachUses{
					RuntimeInit: goir.UsesAlloc | goir.UsesPanic,
				},
			},
		},
		Reach: &goir.ReachSummary{
			Imports: []string{"example.com/dep"},
		},
	}

	opts := PlanOptions{
		EntryID:         "main",
		BuildConfigSalt: sha256.Sum256([]byte("salt")),
	}
	orig := Analyze([]*goir.RawSummary{depSum, mainSum}, opts)

	bin1, err := orig.MarshalBinary()
	if err != nil {
		t.Fatalf("MarshalBinary: %v", err)
	}
	bin2, err := orig.MarshalBinary()
	if err != nil {
		t.Fatalf("MarshalBinary(2): %v", err)
	}
	if !bytes.Equal(bin1, bin2) {
		t.Fatalf("MarshalBinary is not deterministic")
	}

	decoded, err := UnmarshalProgramFacts(bin1)
	if err != nil {
		t.Fatalf("UnmarshalProgramFacts: %v", err)
	}
	bin3, err := decoded.MarshalBinary()
	if err != nil {
		t.Fatalf("MarshalBinary(decoded): %v", err)
	}
	if !bytes.Equal(bin1, bin3) {
		t.Fatalf("round-trip MarshalBinary mismatch")
	}

	if decoded.ProgramCaps() != orig.ProgramCaps() {
		t.Fatalf("ProgramCaps mismatch: got %+v want %+v", decoded.ProgramCaps(), orig.ProgramCaps())
	}
	if decoded.HasCCallback() != orig.HasCCallback() {
		t.Fatalf("HasCCallback mismatch")
	}
	for _, pkg := range []string{"main", "example.com/dep"} {
		pf1, ok1 := orig.PkgFacts(pkg)
		pf2, ok2 := decoded.PkgFacts(pkg)
		if ok1 != ok2 || !reflect.DeepEqual(pf1, pf2) {
			t.Fatalf("PkgFacts(%s) mismatch: got (%+v,%v) want (%+v,%v)", pkg, pf2, ok2, pf1, ok1)
		}
		if decoded.SliceHash(pkg) != orig.SliceHash(pkg) {
			t.Fatalf("SliceHash(%s) mismatch", pkg)
		}
	}
	for _, sym := range []string{"main.main", "example.com/dep.Add", "example.com/dep.NewReader", "(*example.com/dep.Buf).Read", "missing.Fn"} {
		f1 := orig.Func(sym)
		f2 := decoded.Func(sym)
		if !reflect.DeepEqual(f1, f2) {
			t.Fatalf("Func(%s) mismatch: got %+v want %+v", sym, f2, f1)
		}
	}
	s1 := orig.IfaceSlot("Read([]byte)(int,error)")
	s2 := decoded.IfaceSlot("Read([]byte)(int,error)")
	if !reflect.DeepEqual(s1, s2) {
		t.Fatalf("IfaceSlot mismatch: got %+v want %+v", s2, s1)
	}
	inl1, ok1 := orig.InlineCandidate("example.com/dep.Add")
	inl2, ok2 := decoded.InlineCandidate("example.com/dep.Add")
	if ok1 != ok2 || !reflect.DeepEqual(inl1, inl2) {
		t.Fatalf("InlineCandidate mismatch: got (%+v,%v) want (%+v,%v)", inl2, ok2, inl1, ok1)
	}
	if orig.ComputeSliceHash(mainSum, opts.BuildConfigSalt) != decoded.ComputeSliceHash(mainSum, opts.BuildConfigSalt) {
		t.Fatalf("recomputed SliceHash mismatch")
	}
}

func TestUnmarshalProgramFactsRejectsCorrupt(t *testing.T) {
	if _, err := UnmarshalProgramFacts(nil); err == nil {
		t.Fatalf("expected error on nil input")
	}
	if _, err := UnmarshalProgramFacts([]byte("BADMAGIC0000")); err == nil {
		t.Fatalf("expected error on bad magic")
	}
	f := Analyze([]*goir.RawSummary{{PkgPath: "main"}}, PlanOptions{EntryID: "main"})
	bin, err := f.MarshalBinary()
	if err != nil {
		t.Fatalf("MarshalBinary: %v", err)
	}
	if _, err := UnmarshalProgramFacts(bin[:len(bin)-1]); err == nil {
		t.Fatalf("expected error on truncated payload")
	}
	if _, err := UnmarshalProgramFacts(append(bytes.Clone(bin), 0x42)); err == nil {
		t.Fatalf("expected error on trailing bytes")
	}

	// Tiny payload claiming 1M packages must fail before pre-allocating a huge map.
	var hostile []byte
	hostile = append(hostile, planCodecMagic[:]...)
	hostile = append(hostile, 1, 0, 0, 0)    // version 1
	hostile = append(hostile, 0, 0, 0, 0, 0) // hasCCallback + ProgramCaps
	hostile = append(hostile, 0, 0, 0x10, 0) // nPkgs = 1<<20
	if _, err := UnmarshalProgramFacts(hostile); err == nil {
		t.Fatalf("expected error on hostile count exceeding remaining payload bytes")
	}
}
