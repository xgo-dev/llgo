package goir_test

import (
	"encoding/binary"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
)

func TestExportedBodiesRoundTripMatchesFuncBodyHash(t *testing.T) {
	src := `package dep

type Node struct {
	Val  int
	Next *Node
}

func (n *Node) Value() int {
	if n == nil {
		return 0
	}
	return n.Val
}

func Add(a, b int) int {
	return a + b
}

func Heavy(n int) int {
	sum := 0
	for i := 0; i < n; i++ {
		if i%2 == 0 {
			sum += i * 3
		} else {
			sum -= i
		}
	}
	return sum
}
`
	pkg := buildFromSource(t, "example.com/dep", src, nil, directive.ScopeUser, nil, nil)
	summary := pkg.Summary()

	inlineSyms := make(map[string]bool)
	for _, fs := range summary.Funcs {
		if fs.InlineCandidate {
			inlineSyms[fs.Sym] = true
		}
	}
	if !inlineSyms["example.com/dep.Add"] {
		t.Fatalf("expected Add to be an inline candidate; got %v", inlineSyms)
	}

	raw, err := goir.EncodeExportedBodies(pkg, inlineSyms)
	if err != nil {
		t.Fatalf("EncodeExportedBodies: %v", err)
	}

	dec, err := goir.DecodeExportedBodies(raw)
	if err != nil {
		t.Fatalf("DecodeExportedBodies: %v", err)
	}
	if !dec.IsFrozen() {
		t.Fatal("decoded exported package must be frozen")
	}
	if dec.PkgPath() != pkg.PkgPath() {
		t.Fatalf("PkgPath=%q, want %q", dec.PkgPath(), pkg.PkgPath())
	}

	// Inline candidates preserve full SSA body and exact FuncBodyHash.
	for sym := range inlineSyms {
		origFn := pkg.Func(sym)
		decFn := dec.Func(sym)
		if !decFn.Valid() || !decFn.IsDefined() {
			t.Fatalf("decoded inline candidate %s missing body", sym)
		}
		if got, want := goir.FuncBodyHash(decFn), goir.FuncBodyHash(origFn); got != want {
			t.Fatalf("FuncBodyHash mismatch for %s:\ngot  %x\nwant %x", sym, got, want)
		}
		if !decFn.Sig().Identical(origFn.Sig()) {
			t.Fatalf("Sig mismatch for %s: %s vs %s", sym, decFn.Sig(), origFn.Sig())
		}
	}

	// Non-inline defined functions are preserved as signature-only declarations.
	heavyOrig := pkg.Func("example.com/dep.Heavy")
	heavyDec := dec.Func("example.com/dep.Heavy")
	if !heavyDec.Valid() {
		t.Fatal("expected non-inline Heavy signature declaration in exported IR")
	}
	if !heavyDec.Sig().Identical(heavyOrig.Sig()) {
		t.Fatalf("Heavy Sig mismatch: %s vs %s", heavyDec.Sig(), heavyOrig.Sig())
	}

	// Validate recursive Node type identity across packages.
	valOrig := pkg.Func("(*example.com/dep.Node).Value")
	valDec := dec.Func("(*example.com/dep.Node).Value")
	if !valDec.Valid() || !valDec.Sig().Identical(valOrig.Sig()) {
		t.Fatalf("recursive Node method signature failed round-trip")
	}
}

func TestExportedBodiesRejectsCorruptInput(t *testing.T) {
	p := goir.NewPackage("example.com/p", 8, 8)
	i64 := p.AddBasicType(goir.TypeInt64)
	sig := p.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	fb := p.NewFuncBuilder("example.com/p.Id", sig)
	b0 := fb.NewBlock()
	b0.Set(goir.Ret(fb.Param(0)))
	_ = p.AddFunc(fb)
	p.Freeze()

	raw, err := goir.EncodeExportedBodies(p, map[string]bool{"example.com/p.Id": true})
	if err != nil {
		t.Fatalf("EncodeExportedBodies: %v", err)
	}
	if _, err := goir.DecodeExportedBodies(raw[:4]); err == nil {
		t.Fatal("expected error for truncated header")
	}
	badMagic := append([]byte(nil), raw...)
	badMagic[0] ^= 0xff
	if _, err := goir.DecodeExportedBodies(badMagic); err == nil {
		t.Fatal("expected error for invalid magic")
	}
	for cut := len(raw) - 1; cut >= 8; cut -= max(len(raw)/16, 1) {
		if _, err := goir.DecodeExportedBodies(raw[:cut]); err == nil {
			t.Fatalf("expected error for truncated snapshot at %d/%d bytes", cut, len(raw))
		}
	}
}

func TestExportedBodiesRejectsHugeCountInSmallBuffer(t *testing.T) {
	// Construct a tiny snapshot with valid magic, empty pkgPath, widths (8, 8),
	// and nTypes = 1<<20 to ensure DecodeExportedBodies rejects it against
	// remaining input bytes before allocating slice backing storage.
	buf := []byte{'L', 'L', 'G', 'O', 'X', 'I', 'R', 3}
	buf = append(buf, 0, 8, 8) // empty pkgPath, wordSize=8, align=8
	buf = binary.AppendUvarint(buf, 1<<20)
	_, err := goir.DecodeExportedBodies(buf)
	if err == nil {
		t.Fatal("expected error for huge nTypes in tiny buffer")
	}
	if !strings.Contains(err.Error(), "exceeds remaining input") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestExportedBodiesRoundTripPreservesDeclaredPkgNames(t *testing.T) {
	// Declared package name ("gotest") intentionally differs from the import path
	// directory ("go").
	src := `package gotest

type Box struct {
	V int
}

func Make(v int) Box {
	return Box{V: v}
}
`
	pkg := buildFromSource(t, "example.com/test/go", src, nil, directive.ScopeUser, nil, nil)
	if got, ok := pkg.PkgName("example.com/test/go"); !ok || got != "gotest" {
		t.Fatalf("BuildPackage PkgName = (%q, %v), want (%q, true)", got, ok, "gotest")
	}

	derived := pkg.Derive()
	derived.SetPkgName("example.com/weird", "other")
	fb := pkg.Func("example.com/test/go.Make").CloneInto(derived)
	derived.ReplaceFunc(fb)
	derived.Freeze()
	if got, ok := derived.PkgName("example.com/test/go"); !ok || got != "gotest" {
		t.Fatalf("Derive PkgName = (%q, %v), want (%q, true)", got, ok, "gotest")
	}

	raw, err := goir.EncodeExportedBodies(derived, map[string]bool{"example.com/test/go.Make": true})
	if err != nil {
		t.Fatalf("EncodeExportedBodies: %v", err)
	}
	dec, err := goir.DecodeExportedBodies(raw)
	if err != nil {
		t.Fatalf("DecodeExportedBodies: %v", err)
	}
	for path, want := range map[string]string{
		"example.com/test/go": "gotest",
		"example.com/weird":   "other",
	} {
		if got, ok := dec.PkgName(path); !ok || got != want {
			t.Fatalf("decoded PkgName(%q) = (%q, %v), want (%q, true)", path, got, ok, want)
		}
	}

	// Cross-package TypeMapper.MapType propagates declared package names for
	// types actually mapped from decoded dependency packages without copying
	// unrelated entries from the source package's pkgNames table.
	dst := goir.NewPackage("example.com/consumer", 8, 8)
	tm := goir.NewTypeMapper(dst)
	makeSig := dec.Func("example.com/test/go.Make").Sig()
	if _, err := tm.MapType(makeSig.Result(0), true, nil); err != nil {
		t.Fatalf("TypeMapper.MapType: %v", err)
	}
	if got, ok := dst.PkgName("example.com/test/go"); !ok || got != "gotest" {
		t.Fatalf("TypeMapper propagated PkgName = (%q, %v), want (%q, true)", got, ok, "gotest")
	}
	if got, ok := dst.PkgName("example.com/weird"); ok {
		t.Fatalf("TypeMapper unexpectedly copied unrelated PkgName(%q) = %q", "example.com/weird", got)
	}
}
