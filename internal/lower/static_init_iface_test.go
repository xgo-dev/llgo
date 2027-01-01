package lower_test

import (
	"bytes"
	"encoding/binary"
	"go/ast"
	"go/token"
	gotypes "go/types"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/parser"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types"
)

func TestStaticInterfaceSliceClosedWorldIPAAndLowering(t *testing.T) {
	const liveColorSrc = `package colorlive

type Color interface {
	RGBA() uint32
}

type LiveRGBA struct {
	R, G, B, A uint8
}

func (c LiveRGBA) RGBA() uint32 {
	return uint32(c.R)<<24 | uint32(c.G)<<16 | uint32(c.B)<<8 | uint32(c.A)
}
`
	const deadColorSrc = `package colordead

type DeadRGBA struct {
	V uint8
}

func (c DeadRGBA) RGBA() uint32 {
	return uint32(c.V)
}
`
	const palSrc = `package pal

import (
	"example.com/colordead"
	"example.com/colorlive"
)

var Plan9 = []colorlive.Color{
	colorlive.LiveRGBA{1, 2, 3, 4},
	colorlive.LiveRGBA{5, 6, 7, 8},
}

var DeadPalette = []colorlive.Color{
	colordead.DeadRGBA{9},
}
`
	const mainSrc = `package main

import "example.com/pal"

func main() {
	_ = pal.Plan9[0].RGBA()
}
`
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	rawByPath := make(map[string]*gotypes.Package)
	imp := importerFunc(func(path string) (*gotypes.Package, error) {
		return rawByPath[path], nil
	})
	buildPkg := func(pkgPath, fileName, src string) *goir.Package {
		t.Helper()
		pf, err := parser.ParseFile(fset, fileName, []byte(src), spec.GOOS, spec.GOARCH, directive.ScopeUser)
		if err != nil {
			t.Fatalf("parse %s: %v", pkgPath, err)
		}
		info := &gotypes.Info{
			Types:      make(map[ast.Expr]gotypes.TypeAndValue),
			Instances:  make(map[*ast.Ident]gotypes.Instance),
			Defs:       make(map[*ast.Ident]gotypes.Object),
			Uses:       make(map[*ast.Ident]gotypes.Object),
			Implicits:  make(map[ast.Node]gotypes.Object),
			Selections: make(map[*ast.SelectorExpr]*gotypes.Selection),
			Scopes:     make(map[ast.Node]*gotypes.Scope),
		}
		tpkg, err := (&types.Config{
			Target:    spec,
			GoVersion: "go1.25",
			Scope:     directive.ScopeUser,
			Importer:  imp,
		}).Check(fset, pkgPath, []*ast.File{pf.AST}, []*directive.FileDirectives{pf.Directives}, info)
		if err != nil {
			t.Fatalf("typecheck %s: %v", pkgPath, err)
		}
		gpkg, err := goir.BuildPackage(goir.BuildConfig{
			Dirs:         []*directive.FileDirectives{pf.Directives},
			GOOS:         spec.GOOS,
			GOARCH:       spec.GOARCH,
			Scope:        directive.ScopeUser,
			GoWordSize:   spec.WordSize(),
			PhysAddrSize: spec.PtrSize(),
		}, tpkg, fset, []*ast.File{pf.AST}, info)
		if err != nil {
			t.Fatalf("goir.BuildPackage(%s): %v", pkgPath, err)
		}
		if err := gpkg.Verify(); err != nil {
			t.Fatalf("gpkg.Verify(%s): %v", pkgPath, err)
		}
		rawByPath[pkgPath] = tpkg.GoPackage()
		return gpkg
	}

	liveColorPkg := buildPkg("example.com/colorlive", "live.go", liveColorSrc)
	deadColorPkg := buildPkg("example.com/colordead", "dead.go", deadColorSrc)
	palPkg := buildPkg("example.com/pal", "pal.go", palSrc)
	mainPkg := buildPkg("main", "main.go", mainSrc)

	// Closed-world IPA: main only reads pal.Plan9[0].RGBA() (no OpMakeIface anywhere
	// and main does not import colorlive or colordead directly).
	facts := ipa.Analyze([]*goir.RawSummary{
		liveColorPkg.Summary(),
		deadColorPkg.Summary(),
		palPkg.Summary(),
		mainPkg.Summary(),
	}, ipa.PlanOptions{
		EntryID: "main",
	})
	if !facts.Func("(example.com/colorlive.LiveRGBA).RGBA").Reachable() {
		t.Fatal("IPA failed to mark statically boxed (example.com/colorlive.LiveRGBA).RGBA reachable")
	}
	if facts.Func("(example.com/colordead.DeadRGBA).RGBA").Reachable() {
		t.Fatal("IPA unsoundly kept unreferenced DeadPalette's (example.com/colordead.DeadRGBA).RGBA reachable")
	}

	cgu, err := lower.Run(palPkg, facts, lower.Options{
		Target:              spec,
		GCCaps:              gc.ProfilePrecise.Caps(),
		HideInternalSymbols: true,
	})
	if err != nil {
		t.Fatalf("lower.Run(pal): %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify(pal): %v", err)
	}

	// Verify Plan9 emitted its backing global with itab + box relocs, itab + thunk exist,
	// and DeadPalette was pruned.
	var foundLiveItab, foundLiveThunk, foundDeadPalette bool
	for _, g := range cgu.Globals {
		if g.Sym == "example.com/pal.DeadPalette" {
			foundDeadPalette = true
		}
		if strings.HasPrefix(g.Sym, "rtti.itab.") && strings.Contains(g.Sym, "LiveRGBA") {
			foundLiveItab = true
		}
	}
	for _, fn := range cgu.Funcs {
		if fn.Spec.Sym == "rtti.thunk.(example.com/colorlive.LiveRGBA).RGBA" {
			foundLiveThunk = true
		}
	}
	if !foundLiveItab {
		t.Fatal("expected Stage 6 reflectdata to emit rtti.itab for statically boxed LiveRGBA")
	}
	if !foundLiveThunk {
		t.Fatal("expected Stage 6 reflectdata to synthesize value-receiver thunk for LiveRGBA.RGBA")
	}
	if foundDeadPalette {
		t.Fatal("expected Stage 6 staticdata to prune unreferenced DeadPalette")
	}
	var sawPrivateConstBox bool
	for _, g := range cgu.Globals {
		if strings.HasPrefix(g.Sym, "example.com/pal.$static.") && g.Const && g.Linkage == lir.LinkPrivate {
			sawPrivateConstBox = true
		}
	}
	if !sawPrivateConstBox {
		t.Fatal("expected LinkPrivate Const rodata box globals for Plan9 RGBA values")
	}
}

type importerFunc func(path string) (*gotypes.Package, error)

func (f importerFunc) Import(path string) (*gotypes.Package, error) { return f(path) }

func TestStaticBoxedErrorStringAndUnnamedStructTypeChildren(t *testing.T) {
	const src = `package iboxreg

type errorString string

func (e errorString) Error() string { return string(e) }

type Payload struct {
	Msg  string
	Nums []int
	Ptr  *int
}

type NamedInner struct {
	B byte
	P *byte
}

var Anchor = 7
var ErrClosed error = errorString("send on closed channel")
var ErrEmpty error = errorString("")
var BoxedPayload any = Payload{
	Msg:  "ok",
	Nums: []int{1, 2},
	Ptr:  &Anchor,
}

func Inspect() []any {
	return []any{
		1,
		2,
		3,
		struct {
			Inner NamedInner
			Tail  byte
		}{},
	}
}
`
	pkg, cgu := buildLowerFromGoSrc(t, "example.com/iboxreg", src, gc.ProfilePrecise)
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}
	findLIRGlobal := func(sym string) *lir.Global {
		for i := range cgu.Globals {
			if cgu.Globals[i].Sym == sym {
				return &cgu.Globals[i]
			}
		}
		return nil
	}

	// 1. ErrClosed must point to a LinkPrivate Const StrHdrT box relocating to
	//    the exact UTF-8 byte array "send on closed channel" (len=22), never a
	//    re-wrapped $strdata global.
	errClosed := findLIRGlobal("example.com/iboxreg.ErrClosed")
	if errClosed == nil || len(errClosed.Relocs) != 2 {
		t.Fatalf("ErrClosed expected 2 relocs (itab + box), got %+v", errClosed)
	}
	boxSym := errClosed.Relocs[1].Sym
	boxG := findLIRGlobal(boxSym)
	if boxG == nil || boxG.Linkage != lir.LinkPrivate || !boxG.Const || len(boxG.Data) != 16 || len(boxG.Relocs) != 1 {
		t.Fatalf("ErrClosed box global mismatch: %+v", boxG)
	}
	if gotLen := binary.LittleEndian.Uint64(boxG.Data[8:16]); gotLen != uint64(len("send on closed channel")) {
		t.Fatalf("ErrClosed box string len = %d, want %d", gotLen, len("send on closed channel"))
	}
	strDataG := findLIRGlobal(boxG.Relocs[0].Sym)
	if strDataG == nil || string(strDataG.Data) != "send on closed channel" {
		t.Fatalf("ErrClosed backing bytes = %+v, want %q", strDataG, "send on closed channel")
	}
	if findLIRGlobal(boxSym+"$strdata") != nil {
		t.Fatalf("ErrClosed box %q must not emit $strdata wrapper", boxSym)
	}

	// 2. ErrEmpty must point to a 16-byte all-zero box with 0 relocs.
	errEmpty := findLIRGlobal("example.com/iboxreg.ErrEmpty")
	if errEmpty == nil || len(errEmpty.Relocs) != 2 {
		t.Fatalf("ErrEmpty expected 2 relocs (itab + box), got %+v", errEmpty)
	}
	emptyBox := findLIRGlobal(errEmpty.Relocs[1].Sym)
	if emptyBox == nil || len(emptyBox.Data) != 16 || len(emptyBox.Relocs) != 0 || !bytes.Equal(emptyBox.Data, make([]byte, 16)) {
		t.Fatalf("ErrEmpty box mismatch: %+v", emptyBox)
	}

	// 3. BoxedPayload must keep its nested string, slice, and pointer relocations.
	boxedPayload := findLIRGlobal("example.com/iboxreg.BoxedPayload")
	if boxedPayload == nil || len(boxedPayload.Relocs) != 2 {
		t.Fatalf("BoxedPayload expected 2 relocs (typeDesc + box), got %+v", boxedPayload)
	}
	payloadBox := findLIRGlobal(boxedPayload.Relocs[1].Sym)
	if payloadBox == nil || len(payloadBox.Relocs) != 3 {
		t.Fatalf("BoxedPayload backing struct expected 3 relocs (Msg, Nums, Ptr), got %+v", payloadBox)
	}

	// 4. RawSummary.TypeChildren must include unnamed struct -> NamedInner so
	//    closed-world IPA keeps NamedInner's struct fields for reflect.StructOf.
	sum := pkg.Summary()
	if sum == nil {
		t.Fatal("missing RawSummary")
	}
	const wantInnerKey = `N("example.com/iboxreg.NamedInner")`
	foundEdge := false
	for parent, children := range sum.TypeChildren {
		if strings.HasPrefix(parent, "struct{") && strings.Contains(parent, wantInnerKey) {
			for _, ch := range children {
				if ch == wantInnerKey {
					foundEdge = true
					break
				}
			}
		}
	}
	if !foundEdge {
		t.Fatalf("RawSummary.TypeChildren missing unnamed-struct -> %s edge: %+v", wantInnerKey, sum.TypeChildren)
	}
}
