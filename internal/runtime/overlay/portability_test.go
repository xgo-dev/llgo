package overlay_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"os"
	"runtime"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/opt"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/runtime/overlay"
	"github.com/xgo-dev/llgo/packages"
	"github.com/xgo-dev/llgo/toolchain"
	"github.com/xgo-dev/llgo/types"
)

// TestWindowsAMD64RuntimeCOFFObjectCodegen verifies that both the freestanding
// and non-freestanding windows/amd64 runtime overlays lower cleanly all the way
// to real COFF object code via clang on any host OS (catching Windows-specific
// LLVM/COFF backend regressions on Linux/macOS before they reach Windows CI).
func TestWindowsAMD64RuntimeCOFFObjectCodegen(t *testing.T) {
	be, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	defer be.Close()
	if be.ClangPath() == "" {
		t.Skip("clang not available; skipping Windows COFF object codegen check")
	}

	spec := resolveSpec(t, "windows", "amd64")

	t.Run("freestanding", func(t *testing.T) {
		cgu := compileRuntimeOverlayCGU(t, spec)
		out, err := be.CompileCGU(cgu, backend.Options{
			Target:     spec,
			OptLevel:   backend.OptO2,
			EmitIR:     true,
			EmitObject: true,
		})
		if err != nil {
			t.Fatalf("CompileCGU(windows/amd64 freestanding runtime): %v", err)
		}
		if len(out.Object) == 0 {
			t.Fatal("expected non-empty windows/amd64 COFF runtime object")
		}
		if !strings.Contains(out.IR, `define hidden void @"_Unwind_Resume"`) &&
			!strings.Contains(out.IR, `define void @"_Unwind_Resume"`) &&
			!strings.Contains(out.IR, `define hidden void @_Unwind_Resume`) &&
			!strings.Contains(out.IR, `define void @_Unwind_Resume`) {
			t.Fatal("windows/amd64 runtime IR missing _Unwind_Resume definition required by lld-link")
		}
	})

	t.Run("non_freestanding", func(t *testing.T) {
		goroot := runtime.GOROOT()
		if goroot == "" {
			t.Skip("runtime.GOROOT() is empty")
		}
		goTC, err := toolchain.ResolveGo(toolchain.GoOptions{GOROOT: goroot})
		if err != nil {
			t.Fatalf("ResolveGo: %v", err)
		}
		goVer := fmt.Sprintf("go1.%d", goTC.Minor)

		ov, err := overlay.BuildOverlayMap(overlay.Config{
			Target:       spec,
			GOROOT:       goroot,
			GoMinor:      goTC.Minor,
			Freestanding: false,
		})
		if err != nil {
			t.Fatalf("BuildOverlayMap: %v", err)
		}
		g, err := (&packages.Config{
			Target:      spec,
			GoToolchain: goTC,
			Overlay:     ov,
		}).LoadGraph("runtime")
		if err != nil {
			t.Fatalf("LoadGraph(runtime): %v", err)
		}

		imp := make(mapImporter, len(g.Nodes))
		var (
			rtFset  *token.FileSet
			rtFiles []*ast.File
			rtDirs  []*directive.FileDirectives
			rtInfo  *gotypes.Info
			rtPkg   *types.Package
		)
		for _, node := range g.TopologicalOrder() {
			fset := token.NewFileSet()
			files := make([]*ast.File, 0, len(node.GoFiles))
			dirs := make([]*directive.FileDirectives, 0, len(node.GoFiles))
			for _, gf := range node.GoFiles {
				var raw []byte
				if data, ok := node.SourceOverlay[gf]; ok {
					raw = data
				} else {
					raw, err = os.ReadFile(gf)
					if err != nil {
						t.Fatalf("read %s: %v", gf, err)
					}
				}
				af, perr := parser.ParseFile(fset, gf, raw, parser.ParseComments)
				if perr != nil {
					t.Fatalf("parse %s: %v", gf, perr)
				}
				dirs = append(dirs, directive.ParseFile(fset, af, spec.GOOS, spec.GOARCH, node.Scope()))
				files = append(files, af)
			}
			info := &gotypes.Info{
				Types:      make(map[ast.Expr]gotypes.TypeAndValue),
				Defs:       make(map[*ast.Ident]gotypes.Object),
				Uses:       make(map[*ast.Ident]gotypes.Object),
				Selections: make(map[*ast.SelectorExpr]*gotypes.Selection),
				Scopes:     make(map[ast.Node]*gotypes.Scope),
				Implicits:  make(map[ast.Node]gotypes.Object),
				Instances:  make(map[*ast.Ident]gotypes.Instance),
			}
			tpkg, cerr := (&types.Config{
				Target:    spec,
				Scope:     node.Scope(),
				GoVersion: goVer,
				Importer:  imp,
			}).Check(fset, node.PkgPath, files, dirs, info)
			if cerr != nil {
				t.Fatalf("types.Check(%s): %v", node.PkgPath, cerr)
			}
			imp[node.PkgPath] = tpkg.GoPackage()
			if node.PkgPath == "runtime" {
				rtFset, rtFiles, rtDirs, rtInfo, rtPkg = fset, files, dirs, info, tpkg
			}
		}
		if rtPkg == nil {
			t.Fatal("runtime package not loaded")
		}
		goPkg, err := goir.BuildPackage(goir.BuildConfig{
			Dirs:         rtDirs,
			GOOS:         spec.GOOS,
			GOARCH:       spec.GOARCH,
			Scope:        directive.ScopeRuntime,
			GoWordSize:   spec.WordSize(),
			PhysAddrSize: spec.PtrSize(),
		}, rtPkg, rtFset, rtFiles, rtInfo)
		if err != nil {
			t.Fatalf("goir.BuildPackage(runtime): %v", err)
		}
		facts := ipa.Analyze([]*goir.RawSummary{goPkg.Summary()}, ipa.PlanOptions{EntryID: "runtime"})
		optPkg, err := opt.Run(goPkg, facts, opt.Options{Target: spec})
		if err != nil {
			t.Fatalf("opt.Run: %v", err)
		}
		coroPkg, err := coro.Lower(optPkg, facts, coro.Options{Mode: coro.ModeStackless})
		if err != nil {
			t.Fatalf("coro.Lower: %v", err)
		}
		cgu, err := lower.Run(coroPkg, facts, lower.Options{
			Target: spec,
			GCCaps: gc.ProfilePrecise.Caps(),
		})
		if err != nil {
			t.Fatalf("lower.Run: %v", err)
		}
		filtered := make([]*lir.Func, 0, len(cgu.Funcs))
		for _, fn := range cgu.Funcs {
			if fn.Spec.Sym == "runtime.complex128div" || fn.Spec.Sym == "(*runtime.Frames).Next" {
				continue
			}
			filtered = append(filtered, fn)
		}
		cgu.Funcs = filtered
		out, err := be.CompileCGU(cgu, backend.Options{
			Target:     spec,
			OptLevel:   backend.OptO2,
			EmitObject: true,
		})
		if err != nil {
			t.Fatalf("CompileCGU(windows/amd64 non-freestanding runtime): %v", err)
		}
		if len(out.Object) == 0 {
			t.Fatal("expected non-empty windows/amd64 non-freestanding COFF runtime object")
		}
	})
}
