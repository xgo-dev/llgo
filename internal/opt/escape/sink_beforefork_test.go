package escape_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/opt/escape"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// TestColdEntryAllocSplitSkipsBeforeFork verifies that escape analysis never
// sinks an escaping entry-block OpAlloc past a syscall.runtime_BeforeFork call
// (preserving Go stdlib forkAndExecInChild's contract that all heap allocations
// complete before runtime_BeforeFork acquires fork/heap locks and clones).
func TestColdEntryAllocSplitSkipsBeforeFork(t *testing.T) {
	buildPkg := func(withBeforeFork bool) (*goir.Package, *ipa.ProgramFacts) {
		p := goir.NewPackage("example.com/forksink", 8, 8)
		boolT := p.AddBasicType(goir.TypeBool)
		i64 := p.AddBasicType(goir.TypeInt64)
		ptrI64 := p.AddPointerType(i64)

		voidSig := p.AddFuncType(nil, nil, directive.CallConvGo, false)
		escSig := p.AddFuncType([]goir.TypeID{ptrI64}, nil, directive.CallConvGo, false)
		fnSig := p.AddFuncType([]goir.TypeID{boolT}, nil, directive.CallConvGo, false)

		p.NewFunc("syscall.runtime_BeforeFork", voidSig)
		p.NewFunc("example.com/forksink.sink", escSig)
		symBeforeFork := p.AddSymbol("syscall.runtime_BeforeFork")
		symSink := p.AddSymbol("example.com/forksink.sink")

		fb := p.NewFuncBuilder("example.com/forksink.Run", fnSig)
		b0 := fb.NewBlock()
		bCold := fb.NewBlock()
		bDone := fb.NewBlock()

		m := fb.InitMem()
		allocRes, m1 := b0.AddMemOp(goir.OpAlloc, m, 0, 0, i64, []goir.TypeID{ptrI64})
		m = m1.ID()
		c1 := b0.AddConstInt(i64, 1)
		if withBeforeFork {
			_, mf := b0.AddMemOp(goir.OpCall, m, 0, symBeforeFork, 0, nil)
			m = mf.ID()
		}
		_, ms := b0.AddMemOp(goir.OpStore, m, 0, 0, 0, nil, allocRes[0].ID(), c1.ID())
		b0.Set(goir.If(fb.Param(0), bCold.BlockID(), bDone.BlockID()))

		_, mc := bCold.AddMemOp(goir.OpCall, ms.ID(), 0, symSink, 0, nil, allocRes[0].ID())
		bCold.Set(goir.Plain(bDone.BlockID()))
		_ = mc

		bDone.Set(goir.Ret())
		_ = p.AddFunc(fb)

		facts := ipa.Analyze([]*goir.RawSummary{p.Summary()}, ipa.PlanOptions{EntryID: "example.com/forksink"})
		return p, facts
	}

	// Without BeforeFork, cold-entry split sinks allocation out of entry block 0.
	pPlain, fPlain := buildPkg(false)
	workPlain := pPlain.Derive()
	if err := escape.Run(workPlain, fPlain, escape.Options{}); err != nil {
		t.Fatalf("escape.Run(plain): %v", err)
	}
	fnPlain := workPlain.Func("example.com/forksink.Run")
	b0PlainAllocs := countHeapAllocsInBlock(fnPlain, 0)
	if b0PlainAllocs != 0 {
		t.Fatalf("baseline without BeforeFork expected entry-block OpHeapAlloc to sink out of b0, got %d:\n%s",
			b0PlainAllocs, fnPlain.String())
	}

	// With BeforeFork, escaping entry-block allocation MUST stay in b0 before BeforeFork.
	pFork, fFork := buildPkg(true)
	workFork := pFork.Derive()
	if err := escape.Run(workFork, fFork, escape.Options{}); err != nil {
		t.Fatalf("escape.Run(beforefork): %v", err)
	}
	fnFork := workFork.Func("example.com/forksink.Run")
	b0Fork := fnFork.Block(0)
	allocPos, forkPos := -1, -1
	for vi := range b0Fork.NumValues() {
		v := b0Fork.Value(vi)
		if v.Op() == goir.OpHeapAlloc && allocPos < 0 {
			allocPos = vi
		}
		if v.Op() == goir.OpCall && v.SymName() == "syscall.runtime_BeforeFork" && forkPos < 0 {
			forkPos = vi
		}
	}
	if allocPos < 0 || forkPos < 0 || allocPos >= forkPos {
		t.Fatalf("with BeforeFork, entry-block OpHeapAlloc (pos=%d) must remain strictly before syscall.runtime_BeforeFork (pos=%d):\n%s",
			allocPos, forkPos, fnFork.String())
	}
	for bi := 1; bi < fnFork.NumBlocks(); bi++ {
		if n := countHeapAllocsInBlock(fnFork, ssa.BlockID(bi)); n != 0 {
			t.Fatalf("with BeforeFork, unexpected sunk OpHeapAlloc in block %d:\n%s", bi, fnFork.String())
		}
	}
}

func countHeapAllocsInBlock(fn goir.Func, bid ssa.BlockID) int {
	b := fn.Block(bid)
	n := 0
	for vi := range b.NumValues() {
		if b.Value(vi).Op() == goir.OpHeapAlloc {
			n++
		}
	}
	return n
}
