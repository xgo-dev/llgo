package staticdata_test

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/staticdata"
)

// TestStaticdataSkipsDuplicateSyntheticInitTask verifies that when a user
// package defines its own `pkg..inittask` global (via //go:linkname as in
// GOROOT noinit.go), staticdata does not emit a colliding duplicate symbol.
func TestStaticdataSkipsDuplicateSyntheticInitTask(t *testing.T) {
	pkg := goir.NewPackage("example.com/noinit", 8, 8)
	u8T := pkg.AddBasicType(goir.TypeUint8)
	userTask := goir.Global{Sym: "example.com/noinit..inittask", TypeID: u8T}
	userTask.SetData([]byte{0})
	pkg.AddGlobal(userTask)
	pkg.Freeze()

	cgu := lir.NewCGU("example.com/noinit", 8)
	if err := staticdata.Lower(pkg, cgu, staticdata.Options{}); err != nil {
		t.Fatalf("staticdata.Lower: %v", err)
	}
	count := 0
	for i := range cgu.Globals {
		if cgu.Globals[i].Sym == "example.com/noinit..inittask" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("expected exactly 1 ..inittask symbol, got %d", count)
	}
}
