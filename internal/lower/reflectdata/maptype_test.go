package reflectdata_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lower/reflectdata"
)

func TestMapGroupLayoutAndSymbol(t *testing.T) {
	pkg := goir.NewPackage("example.com/mapgrp", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	u8 := pkg.AddBasicType(goir.TypeUint8)
	emptyT := pkg.AddStructType("", nil)
	arr256 := pkg.AddArrayType(u8, 256)

	mIntInt := pkg.AddMapType(i64, i64)
	mSet := pkg.AddMapType(i64, emptyT)
	mZZ := pkg.AddMapType(emptyT, emptyT)
	mIndir := pkg.AddMapType(i64, arr256)
	pkg.Freeze()

	if sz, align, indir := reflectdata.MapGroupLayout(pkg.Type(i64), 8, 8); sz != 0 || align != 1 || indir {
		t.Fatalf("non-map MapGroupLayout = (%d, %d, %v), want (0, 1, false)", sz, align, indir)
	}
	if sz, align, indir := reflectdata.MapGroupLayout(pkg.Type(mIntInt), 8, 8); sz != 136 || align != 8 || indir {
		t.Fatalf("map[int64]int64 layout = (%d, %d, %v), want (136, 8, false)", sz, align, indir)
	}
	if sz, align, indir := reflectdata.MapGroupLayout(pkg.Type(mSet), 8, 8); sz != 136 || align != 8 || indir {
		t.Fatalf("map[int64]struct{} layout = (%d, %d, %v), want (136, 8, false)", sz, align, indir)
	}
	if sz, align, indir := reflectdata.MapGroupLayout(pkg.Type(mZZ), 8, 8); sz != 16 || align != 8 || indir {
		t.Fatalf("map[struct{}]struct{} layout = (%d, %d, %v), want (16, 8, false)", sz, align, indir)
	}
	if sz, align, indir := reflectdata.MapGroupLayout(pkg.Type(mIndir), 8, 8); sz != 136 || align != 8 || !indir {
		t.Fatalf("map[int64][256]byte layout = (%d, %d, %v), want (136, 8, true)", sz, align, indir)
	}
	sym := reflectdata.MapGroupTypeSymbol("example.com/mapgrp", pkg.Type(mIntInt))
	if !strings.HasSuffix(sym, "$group") || !strings.HasPrefix(sym, "rtti.type.") {
		t.Fatalf("unexpected MapGroupTypeSymbol: %q", sym)
	}
}
