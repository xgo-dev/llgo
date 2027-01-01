package goir_test

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/goir"
)

func TestStaticInitConstantInterfaceSlicesAndArrays(t *testing.T) {
	const src = `package pal

type Color interface {
	RGBA() (r, g, b, a uint32)
}

type RGBA struct {
	R, G, B, A uint8
}

func (c RGBA) RGBA() (r, g, b, a uint32) {
	r = uint32(c.R)
	r |= r << 8
	g = uint32(c.G)
	g |= g << 8
	b = uint32(c.B)
	b |= b << 8
	a = uint32(c.A)
	a |= a << 8
	return
}

type NoIfaceColor struct{ V uint8 }

//go:nointerface
func (c NoIfaceColor) RGBA() (uint32, uint32, uint32, uint32) { return uint32(c.V), 0, 0, 0 }

var Plan9 = []Color{
	RGBA{0x00, 0x00, 0x00, 0xff},
	RGBA{0x00, 0x00, 0x00, 0xff}, // Duplicate value should deduplicate Const box global
	RGBA{0xff, 0x80, 0x40, 0xff},
}

var Fixed = [2]Color{
	RGBA{0x00, 0x00, 0x00, 0xff},
	nil,
}

var MixedAny = []any{
	42,
	"hello",
	RGBA{0xff, 0x80, 0x40, 0xff},
	(*RGBA)(nil),
	nil,
}

var FallbackNoIface = []Color{
	NoIfaceColor{1},
}
`
	pkg := buildGoIRPkgFromSrc(t, "example.com/pal", src)

	// 1. Package snapshot codec round-trip must preserve GlobalRelocTypeDesc / GlobalRelocITab.
	raw, err := goir.EncodePackage(pkg)
	if err != nil {
		t.Fatalf("EncodePackage: %v", err)
	}
	decoded, err := goir.DecodePackage(raw)
	if err != nil {
		t.Fatalf("DecodePackage: %v", err)
	}

	findGlob := func(p *goir.Package, sym string) (goir.Global, bool) {
		for i := range p.NumGlobals() {
			if g := p.Global(i); g.Sym == sym {
				return g, true
			}
		}
		return goir.Global{}, false
	}

	// Plan9: static 3-word slice header relocating to backing array of 3 Color elements.
	plan9G, ok := findGlob(decoded, "example.com/pal.Plan9")
	if !ok || plan9G.RelocsLen() != 1 || plan9G.Reloc(0).Kind != goir.GlobalRelocAddr {
		t.Fatalf("Plan9 should be statically initialized slice header, got ok=%v relocs=%+v", ok, plan9G.RelocsCopy())
	}
	backingG, ok := findGlob(decoded, plan9G.Reloc(0).Sym)
	if !ok || backingG.ElemCount != 3 {
		t.Fatalf("Plan9 backing array mismatch: ok=%v elemCount=%d", ok, backingG.ElemCount)
	}
	var itabCount, boxCount int
	var boxSyms []string
	for ri := range backingG.RelocsLen() {
		r := backingG.Reloc(ri)
		switch r.Kind {
		case goir.GlobalRelocITab:
			itabCount++
		case goir.GlobalRelocAddr:
			boxCount++
			boxSyms = append(boxSyms, r.Sym)
		}
	}
	if itabCount != 3 || boxCount != 3 {
		t.Fatalf("Plan9 backing relocs = %+v, want 3 GlobalRelocITab + 3 GlobalRelocAddr", backingG.RelocsCopy())
	}
	if boxSyms[0] != boxSyms[1] || boxSyms[0] == boxSyms[2] {
		t.Fatalf("expected identical RGBA{0,0,0,255} boxes to deduplicate and distinct box to differ, got %v", boxSyms)
	}
	for _, bsym := range boxSyms {
		bg, ok := findGlob(decoded, bsym)
		if !ok || !bg.Const || !bg.Internal {
			t.Fatalf("box global %q expected Const+Internal, got ok=%v const=%v internal=%v", bsym, ok, bg.Const, bg.Internal)
		}
	}

	// Fixed [2]Color: 1 non-nil element (GlobalRelocITab + shared Const box) + 1 nil element.
	fixedG, ok := findGlob(decoded, "example.com/pal.Fixed")
	if !ok || fixedG.RelocsLen() != 2 || fixedG.Reloc(0).Kind != goir.GlobalRelocITab || fixedG.Reloc(1).Sym != boxSyms[0] {
		t.Fatalf("Fixed [2]Color relocs = %+v, want GlobalRelocITab + shared box %q", fixedG.RelocsCopy(), boxSyms[0])
	}

	// MixedAny: 4 non-nil elements (int, string, RGBA, (*RGBA)(nil)) => 4 GlobalRelocTypeDesc + 3 GlobalRelocAddr (direct-iface nil ptr has no box reloc).
	mixedG, ok := findGlob(decoded, "example.com/pal.MixedAny")
	if !ok || mixedG.RelocsLen() != 1 {
		t.Fatalf("MixedAny expected static slice header, got ok=%v relocs=%+v", ok, mixedG.RelocsCopy())
	}
	mixedBack, ok := findGlob(decoded, mixedG.Reloc(0).Sym)
	if !ok || mixedBack.ElemCount != 5 {
		t.Fatalf("MixedAny backing array mismatch: ok=%v elemCount=%d", ok, mixedBack.ElemCount)
	}
	var tdCount, addrCount int
	for ri := range mixedBack.RelocsLen() {
		switch mixedBack.Reloc(ri).Kind {
		case goir.GlobalRelocTypeDesc:
			tdCount++
		case goir.GlobalRelocAddr:
			addrCount++
		}
	}
	if tdCount != 4 || addrCount != 3 {
		t.Fatalf("MixedAny backing relocs = %+v, want 4 GlobalRelocTypeDesc + 3 GlobalRelocAddr", mixedBack.RelocsCopy())
	}

	// FallbackNoIface must decline static folding (RelocsLen == 0) because RGBA is //go:nointerface.
	fbG, ok := findGlob(decoded, "example.com/pal.FallbackNoIface")
	if !ok || fbG.RelocsLen() != 0 || fbG.DataLen() != 0 {
		t.Fatalf("FallbackNoIface with //go:nointerface must decline static folding, got dataLen=%d relocs=%+v", fbG.DataLen(), fbG.RelocsCopy())
	}

	// RawSummary must record GlobalBoxedTypeRoots and GlobalBoxedTypes for Plan9/Fixed/MixedAny.
	sum := decoded.Summary()
	if sum == nil || sum.Reach == nil {
		t.Fatal("decoded package missing RawSummary.Reach")
	}
	if len(sum.Reach.GlobalBoxedTypeRoots["example.com/pal.Plan9"]) == 0 {
		t.Fatalf("RawSummary.Reach.GlobalBoxedTypeRoots missing Plan9: %+v", sum.Reach.GlobalBoxedTypeRoots)
	}
	if len(sum.Reach.GlobalBoxedTypes["example.com/pal.Plan9"]) == 0 {
		t.Fatalf("RawSummary.Reach.GlobalBoxedTypes missing Plan9: %+v", sum.Reach.GlobalBoxedTypes)
	}
}
