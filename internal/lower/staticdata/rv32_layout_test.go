package staticdata_test

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/staticdata"
	"github.com/xgo-dev/llgo/target"
)

func TestLowerTargetAwareMapperWhenTypesNil(t *testing.T) {
	spec, err := target.Resolve("", "", "riscv32-none")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	pkg := goir.NewPackage("example.com/staticrv32", spec.WordSize(), spec.PtrSize())
	u8 := pkg.AddBasicType(goir.TypeUint8)
	ptr := pkg.AddPointerType(u8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	pair := pkg.AddStructType("Pair", []goir.FieldDesc{
		{Name: "P", TypeID: ptr},
		{Name: "N", TypeID: i64},
	})
	g := goir.Global{Sym: "example.com/staticrv32.PairGlobal", TypeID: pair, Align: 4}
	g.SetData(make([]byte, 12))
	pkg.AddGlobal(g)
	pkg.Freeze()

	cgu := lir.NewCGU("example.com/staticrv32", spec.PtrSize())
	if err := staticdata.Lower(pkg, cgu, staticdata.Options{Target: spec}); err != nil {
		t.Fatalf("staticdata.Lower: %v", err)
	}
	out := findGlobal(cgu, "example.com/staticrv32.PairGlobal")
	if out == nil {
		t.Fatal("PairGlobal not lowered")
	}
	pt := cgu.Type(out.TypeID)
	if pt.Size() != 12 || pt.Align() != 4 || !pt.IsPacked() {
		t.Fatalf("global physical type = size %d align %d packed %v, want 12/4/true",
			pt.Size(), pt.Align(), pt.IsPacked())
	}
	if len(out.Data) != 12 {
		t.Fatalf("global data = %d bytes, want 12", len(out.Data))
	}
}
