package lower_test

import (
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
