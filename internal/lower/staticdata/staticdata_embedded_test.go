package staticdata_test

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/staticdata"
	"github.com/xgo-dev/llgo/types"
)

func TestStaticdataEmbeddedExternWeakDisableTLSAndRelocs(t *testing.T) {
	pkg := goir.NewPackage("example.com/emb", 4, 4)
	u8T := pkg.AddBasicType(goir.TypeUint8)
	u32T := pkg.AddBasicType(goir.TypeUint32)
	uptrT := pkg.AddBasicType(goir.TypeUintptr)
	vecT := pkg.AddArrayType(uptrT, 2)
	strT := pkg.AddBasicType(goir.TypeString)
	sliceT := pkg.AddSliceType(u8T)

	// 1. Weak external linker symbol (__heap_start).
	pkg.AddGlobal(goir.Global{
		Sym:      "__heap_start",
		TypeID:   u8T,
		External: true,
		Weak:     true,
	})
	// 2. Strong external C global symbol.
	pkg.AddGlobal(goir.Global{
		Sym:      "ext_mmio",
		TypeID:   u32T,
		External: true,
	})
	// 3. TLS global lowered with DisableTLS=true on bare-metal.
	pkg.AddGlobal(goir.Global{
		Sym:     "example.com/emb.tlsSlot",
		TypeID:  u32T,
		Storage: types.StorageTLS,
	})
	// 4. Flash vector table with static relocations and custom section.
	vecG := goir.Global{
		Sym:     "example.com/emb.vectors",
		TypeID:  vecT,
		Section: ".isr_vector",
		Const:   true,
	}
	vecG.SetData(make([]byte, 8))
	vecG.SetRelocs([]goir.GlobalReloc{
		{Offset: 0, Sym: "_estack"},
		{Offset: 4, Sym: "Reset_Handler"},
	})
	pkg.AddGlobal(vecG)
	// 5. Weak string and weak slice globals with section.
	ws := goir.Global{Sym: "example.com/emb.weakStr", TypeID: strT, Weak: true, Section: ".rodata.w"}
	ws.SetData([]byte("ok"))
	pkg.AddGlobal(ws)
	wsl := goir.Global{Sym: "example.com/emb.weakSlice", TypeID: sliceT, Weak: true, Section: ".data.w"}
	wsl.SetData([]byte{1, 2})
	pkg.AddGlobal(wsl)
	pkg.Freeze()

	cgu := lir.NewCGU("example.com/emb", 4)
	if err := staticdata.Lower(pkg, cgu, staticdata.Options{
		HideInternalSymbols: true,
		DisableTLS:          true,
	}); err != nil {
		t.Fatalf("staticdata.Lower: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	hs := findGlobal(cgu, "__heap_start")
	if hs == nil || hs.Linkage != lir.LinkExternWeak || !hs.ExternDecl {
		t.Fatalf("__heap_start = %+v, want LinkExternWeak + ExternDecl", hs)
	}
	ext := findGlobal(cgu, "ext_mmio")
	if ext == nil || ext.Linkage != lir.LinkExternal || !ext.ExternDecl {
		t.Fatalf("ext_mmio = %+v, want LinkExternal + ExternDecl", ext)
	}
	tlsG := findGlobal(cgu, "example.com/emb.tlsSlot")
	if tlsG == nil || tlsG.TLSModel != lir.TLSNone {
		t.Fatalf("tlsSlot with DisableTLS = %+v, want TLSNone", tlsG)
	}
	vec := findGlobal(cgu, "example.com/emb.vectors")
	if vec == nil || vec.Section != ".isr_vector" || vec.Vis != lir.VisDefault || len(vec.Relocs) != 2 {
		t.Fatalf("vectors = %+v", vec)
	}
	if g := findGlobal(cgu, "example.com/emb.weakStr"); g == nil || g.Linkage != lir.LinkWeak || g.Vis != lir.VisDefault {
		t.Fatalf("weakStr = %+v", g)
	}
	if g := findGlobal(cgu, "example.com/emb.weakSlice"); g == nil || g.Linkage != lir.LinkWeak || g.Vis != lir.VisDefault {
		t.Fatalf("weakSlice = %+v", g)
	}
}
