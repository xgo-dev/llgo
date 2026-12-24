package goir_test

import (
	"slices"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
)

func TestCoroFrameMetaAndDerivedFuncFactsImmutability(t *testing.T) {
	pkg := goir.NewPackage("example.com/meta", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	sig := pkg.AddFuncType(nil, []goir.TypeID{i64}, directive.CallConvGo, false)
	fb := pkg.NewFuncBuilder("example.com/meta.F", sig)
	b0 := fb.NewBlock()
	c := b0.AddConstInt(i64, 1)
	b0.Set(goir.Ret(c.ID()))
	fn := pkg.AddFunc(fb)

	if fn.PkgPath() != "example.com/meta" {
		t.Fatalf("Func.PkgPath() = %q, want example.com/meta", fn.PkgPath())
	}
	if (goir.Func{}).PkgPath() != "" {
		t.Fatal("invalid Func.PkgPath() must be empty")
	}

	bm := []byte{0x09}
	pkg.SetCoroFrameMeta("example.com/meta.F", goir.CoroFrameMeta{
		ResumeSym:   "example.com/meta.F$resume",
		HeaderBytes: 24,
		Size:        32,
		Align:       8,
		PtrData:     32,
		PtrBitmap:   bm,
		UseCFrame:   true,
		NumSites:    1,
	})
	bm[0] = 0 // Mutating caller slice must not affect stored meta.

	slots := []uint64{0b01}
	pkg.SetDerivedFuncFacts("example.com/meta.$spec.H", goir.DerivedFuncFacts{
		MaySuspend:   false,
		MaySafepoint: false,
		IsPureLeaf:   true,
		HasEscape:    true,
		Escape: goir.LocalEscape{
			NoEscapeParamMask: 0b01,
			ReadOnlyParamMask: 0b01,
			RetAliasParamMask: 0b01,
			RetSlotParamMasks: slots,
		},
	})
	slots[0] = 0 // Mutating caller slice must not affect stored facts.

	pkg.Freeze()

	meta, ok := pkg.CoroFrameMeta("example.com/meta.F")
	if !ok || meta.OrigSym != "example.com/meta.F" || !slices.Equal(meta.PtrBitmap, []byte{0x09}) {
		t.Fatalf("unexpected CoroFrameMeta: ok=%v meta=%+v", ok, meta)
	}
	df, ok := pkg.DerivedFuncFacts("example.com/meta.$spec.H")
	if !ok || df.MaySuspend || !df.HasEscape || !slices.Equal(df.Escape.RetSlotParamMasks, []uint64{0b01}) {
		t.Fatalf("unexpected DerivedFuncFacts: ok=%v df=%+v", ok, df)
	}

	// Derive isolates mutations from frozen parent.
	child := pkg.Derive()
	child.SetCoroFrameMeta("example.com/meta.G", goir.CoroFrameMeta{ResumeSym: "example.com/meta.G$resume", Size: 24})
	if pkg.NumCoroFrames() != 1 || child.NumCoroFrames() != 2 {
		t.Fatalf("Derive isolation broken: parent=%d child=%d", pkg.NumCoroFrames(), child.NumCoroFrames())
	}
	if !slices.Equal(child.CoroFrameSyms(), []string{"example.com/meta.F", "example.com/meta.G"}) {
		t.Fatalf("unexpected sorted CoroFrameSyms: %v", child.CoroFrameSyms())
	}

	// Mutation after Freeze must panic.
	assertPanics := func(name string, f func()) {
		t.Helper()
		defer func() {
			if recover() == nil {
				t.Fatalf("%s did not panic on frozen Package", name)
			}
		}()
		f()
	}
	assertPanics("SetCoroFrameMeta", func() {
		pkg.SetCoroFrameMeta("example.com/meta.X", goir.CoroFrameMeta{})
	})
	assertPanics("SetDerivedFuncFacts", func() {
		pkg.SetDerivedFuncFacts("example.com/meta.X", goir.DerivedFuncFacts{})
	})
}
