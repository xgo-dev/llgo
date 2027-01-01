package goir

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func TestPackageClonePrunedRoundTrip(t *testing.T) {
	p := NewPackage("example.com/prune", 8, 8)
	intT := p.AddBasicType(TypeInt)
	voidSig := p.AddFuncType(nil, nil, directive.CallConvGo, false)
	intSig := p.AddFuncType(nil, []TypeID{intT}, directive.CallConvGo, false)

	addVoidFunc := func(sym string) {
		fb := p.NewFuncBuilder(sym, voidSig)
		b := fb.AddBlock()
		_ = fb.InitMem()
		fb.SetBlock(b, BlockSpec{Kind: BlockRet})
		p.AddFunc(fb)
	}
	addIntFunc := func(sym string, val int64) {
		fb := p.NewFuncBuilder(sym, intSig)
		b := fb.AddBlock()
		_ = fb.InitMem()
		c := fb.AddConstInt(b, intT, val)
		fb.SetBlock(b, BlockSpec{Kind: BlockRet, Controls: []ssa.ValueID{c}})
		p.AddFunc(fb)
	}

	addVoidFunc("example.com/prune.keep")
	addIntFunc("example.com/prune.hollow", 42)
	addVoidFunc("example.com/prune.drop")
	initID := p.AddSymbol("example.com/prune.drop")
	p.AddInitSym(initID)
	p.AddGlobal(Global{Sym: "example.com/prune.gKeep", TypeID: intT})
	p.AddGlobal(Global{Sym: "example.com/prune.gDrop", TypeID: intT})
	p.SetSummary(&RawSummary{
		PkgPath: "example.com/prune",
		Funcs: []FuncSummary{
			{Sym: "example.com/prune.keep", InlineCandidate: true},
			{Sym: "example.com/prune.hollow", InlineCandidate: true},
			{Sym: "example.com/prune.drop", InlineCandidate: true},
		},
	})
	p.Freeze()

	pruned, err := p.ClonePruned(PruneOptions{
		DropFuncs:      map[string]bool{"example.com/prune.drop": true},
		DropFuncBodies: map[string]bool{"example.com/prune.hollow": true},
		DropGlobals:    map[string]bool{"example.com/prune.gDrop": true},
	})
	if err != nil {
		t.Fatalf("ClonePruned: %v", err)
	}
	if !pruned.IsFrozen() {
		t.Fatal("pruned package must be frozen")
	}
	if pruned.NumFuncs() != 2 {
		t.Fatalf("NumFuncs = %d, want 2", pruned.NumFuncs())
	}
	if !pruned.Func("example.com/prune.keep").IsDefined() {
		t.Fatal("expected keep to remain defined")
	}
	if !pruned.Func("example.com/prune.hollow").IsDecl() {
		t.Fatal("expected hollow to become a bodyless declaration")
	}
	if pruned.Func("example.com/prune.drop").Valid() {
		t.Fatal("expected drop to be removed")
	}
	if pruned.NumGlobals() != 1 || pruned.Global(0).Sym != "example.com/prune.gKeep" {
		t.Fatalf("unexpected globals: count=%d", pruned.NumGlobals())
	}
	if pruned.NumInitSyms() != 0 {
		t.Fatalf("expected dropped init sym removed, got %d", pruned.NumInitSyms())
	}
	if pruned.IsSummaryInlineCandidate("example.com/prune.hollow") {
		t.Fatal("hollowed function should no longer be marked InlineCandidate")
	}
	if !pruned.IsSummaryInlineCandidate("example.com/prune.keep") {
		t.Fatal("kept function should remain InlineCandidate")
	}

	raw, err := EncodePackage(pruned)
	if err != nil {
		t.Fatalf("EncodePackage(pruned): %v", err)
	}
	decoded, err := DecodePackage(raw)
	if err != nil {
		t.Fatalf("DecodePackage(pruned): %v", err)
	}
	if decoded.NumFuncs() != 2 || decoded.NumGlobals() != 1 || !decoded.Func("example.com/prune.hollow").IsDecl() {
		t.Fatalf("decoded pruned package mismatch: funcs=%d globals=%d", decoded.NumFuncs(), decoded.NumGlobals())
	}
	// Original frozen package must be completely unaffected.
	if p.NumFuncs() != 3 || p.NumGlobals() != 2 || !p.Func("example.com/prune.hollow").IsDefined() {
		t.Fatalf("original package mutated: funcs=%d globals=%d", p.NumFuncs(), p.NumGlobals())
	}
}
