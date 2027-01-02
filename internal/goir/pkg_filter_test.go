package goir

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
)

func TestPackageFilterGlobalsAndFuncsPreservesFrozenParent(t *testing.T) {
	parent := NewPackage("runtime", 8, 8)
	intT := parent.AddBasicType(TypeInt)
	sigT := parent.AddFuncType(nil, nil, directive.CallConvGo, false)

	parent.AddGlobal(Global{Sym: "runtime.MemProfileRate", TypeID: intT})
	parent.AddGlobal(Global{Sym: "runtime.gcMProfBucketBoot", TypeID: intT})
	parent.AddGlobal(Global{Sym: "runtime.gcMProfObjBoot", TypeID: intT})

	addEmptyFunc := func(sym string) {
		fb := parent.NewFuncBuilder(sym, sigT)
		b0 := fb.AddBlock()
		fb.InitMem()
		fb.SetBlock(b0, Ret())
		parent.AddFunc(fb)
	}
	addEmptyFunc("runtime.gcAllocObject")
	addEmptyFunc("runtime.gcMProfSample")
	addEmptyFunc("runtime.gcMProfSweep")

	if err := parent.VerifyAndFreeze(); err != nil {
		t.Fatalf("parent.VerifyAndFreeze: %v", err)
	}

	child := parent.Derive()
	child.FilterGlobals(func(g Global) bool {
		return g.Sym == "runtime.MemProfileRate"
	})
	child.FilterFuncs(func(f Func) bool {
		return f.Sym() == "runtime.gcAllocObject"
	})
	if err := child.VerifyAndFreeze(); err != nil {
		t.Fatalf("child.VerifyAndFreeze: %v", err)
	}

	if child.NumGlobals() != 1 || child.Global(0).Sym != "runtime.MemProfileRate" {
		t.Fatalf("child globals = %d, want only runtime.MemProfileRate", child.NumGlobals())
	}
	if child.NumFuncs() != 1 || !child.Func("runtime.gcAllocObject").Valid() {
		t.Fatalf("child funcs = %d, want only runtime.gcAllocObject", child.NumFuncs())
	}
	if child.Func("runtime.gcMProfSample").Valid() || child.Func("runtime.gcMProfSweep").Valid() {
		t.Fatal("filtered functions still present in child funcIndex")
	}

	// Frozen parent must remain completely untouched.
	if parent.NumGlobals() != 3 {
		t.Fatalf("parent globals mutated: got %d, want 3", parent.NumGlobals())
	}
	if parent.NumFuncs() != 3 || !parent.Func("runtime.gcMProfSample").Valid() || !parent.Func("runtime.gcMProfSweep").Valid() {
		t.Fatalf("parent funcs mutated: got %d, want 3", parent.NumFuncs())
	}
}
