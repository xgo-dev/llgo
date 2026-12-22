package goir_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
)

// TestExternalCloneIntoDerivedPackageAndImmutableTypeHandle verifies from outside
// package goir that:
//  1. A signature allocated exclusively in dst (out of range in src) resolves
//     cleanly through clone.Sig() because CloneInto explicitly binds dst.
//  2. Reassigning a retrieved Type handle (even via pointer to a local copy) can
//     never write back into src or dst's underlying type table.
func TestExternalCloneIntoDerivedPackageAndImmutableTypeHandle(t *testing.T) {
	src := &goir.Package{PkgPath: "example.com/demo"}
	_ = src.AddBasicType(goir.TypeVoid, 0, 1)
	i32 := src.AddBasicType(goir.TypeInt32, 4, 4)
	i64 := src.AddBasicType(goir.TypeInt64, 8, 8)
	origSig := src.AddFuncType([]goir.TypeID{i32}, []goir.TypeID{i32}, directive.CallConvGo, false)
	orig := src.NewFunc("example.com/demo.F", origSig)

	dst := src.Derive()
	// Allocate a new signature ONLY in dst so its TypeID is out of range for src.
	dstOnlySig := dst.AddFuncType([]goir.TypeID{i64, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	if int(dstOnlySig) < src.NumTypes() {
		t.Fatalf("dstOnlySig (%d) must not exist in src (NumTypes=%d)", dstOnlySig, src.NumTypes())
	}

	clone := orig.CloneInto(dst)
	clone.SigID = dstOnlySig
	dst.AddFunc(clone)

	if clone.Sig().ID() != dstOnlySig || clone.Sig().NumParams() != 2 || clone.Sig().ParamID(0) != i64 {
		t.Fatalf("clone.Sig() failed to resolve dst-only type %d: got id=%d params=%d",
			dstOnlySig, clone.Sig().ID(), clone.Sig().NumParams())
	}
	if orig.Sig().ID() != origSig || orig.Sig().NumParams() != 1 || orig.Sig().ParamID(0) != i32 {
		t.Fatalf("orig.Sig() changed unexpectedly: got id=%d params=%d p0=%d",
			orig.Sig().ID(), orig.Sig().NumParams(), orig.Sig().ParamID(0))
	}

	// Overwriting a local Type handle value (or pointer to it) cannot affect src or dst.
	localSig := clone.Sig()
	ptr := &localSig
	*ptr = dst.Type(0)
	if clone.Sig().ID() != dstOnlySig || orig.Sig().ID() != origSig {
		t.Fatalf("local Type handle assignment mutated package type tables")
	}
}
