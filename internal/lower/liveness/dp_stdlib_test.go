package liveness_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"os"
	"runtime"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/lower/liveness"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/runtime/overlay"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/packages"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
	"github.com/xgo-dev/llgo/types"
)

type stdMapImporter map[string]*gotypes.Package

func (m stdMapImporter) Import(path string) (*gotypes.Package, error) {
	if p, ok := m[path]; ok {
		return p, nil
	}
	if p, ok := m["vendor/"+path]; ok {
		return p, nil
	}
	return nil, fmt.Errorf("missing imported package %q", path)
}

// buildStdlibRootInput extracts a comprehensive realistic RootInput from any
// real lowered *lir.Func: every PhysPtr definition is marked as a GC root,
// OpFieldPtr/OpGEP values map via BaseOf to their base operand, every
// OpCall/OpCallIndirect is a safepoint, and selected calls receive KeepAlives.
func buildStdlibRootInput(f *lir.Func) liveness.RootInput {
	gcRoots := make(map[ssa.ValueID]bool)
	baseOf := make(map[ssa.ValueID]ssa.ValueID)
	safepoints := make(map[ssa.ValueID]bool)
	keepAlives := make(map[ssa.ValueID][]ssa.ValueID)

	var firstPtr ssa.ValueID
	for bi := range f.NumBlocks() {
		b := f.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			vid := b.ValueID(vi)
			v := f.Value(vid)
			if v.Type().Kind() == lir.PhysPtr {
				if (v.Op == lir.OpFieldPtr || v.Op == lir.OpGEP) && v.NumArgs() > 0 {
					base := v.ArgID(0)
					if base != ssa.NoValue && f.Value(base).Type().Kind() == lir.PhysPtr {
						baseOf[vid] = base
						continue
					}
				}
				gcRoots[vid] = true
				if firstPtr == ssa.NoValue {
					firstPtr = vid
				}
			}
			if v.Op == lir.OpCall || v.Op == lir.OpCallIndirect {
				safepoints[vid] = true
				if firstPtr != ssa.NoValue && len(safepoints)%17 == 0 {
					keepAlives[vid] = []ssa.ValueID{firstPtr}
				}
			}
		}
	}
	return liveness.RootInput{
		GCRoots:    gcRoots,
		BaseOf:     baseOf,
		Safepoints: safepoints,
		KeepAlives: keepAlives,
	}
}

// TestFormalLivenessDPRealStdlibCFGs lowers real Go standard-library packages
// (encoding/json, regexp, text/template, net/http; or encoding/json under
// -short) through LLGo's GoIR and LIR lowering pipeline and verifies 100%
// bit-for-bit LiveIn / LiveOut / LiveAcross equivalence between the SCC-DP
// solver and the classic fixpoint reference oracle on every lowered function.
func TestFormalLivenessDPRealStdlibCFGs(t *testing.T) {
	goroot := runtime.GOROOT()
	if goroot == "" {
		t.Skip("runtime.GOROOT() is empty; skipping real-stdlib liveness test")
	}
	t.Setenv("CGO_ENABLED", "0")
	t.Setenv("GOWORK", "off")

	// Target linux/amd64 consistently across host OSes so net/http and its
	// dependencies type-check identically on Linux, macOS, and Windows.
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	goTC, err := toolchain.ResolveGo(toolchain.GoOptions{GOROOT: goroot})
	if err != nil {
		t.Fatalf("toolchain.ResolveGo: %v", err)
	}
	goVer := fmt.Sprintf("go1.%d", goTC.Minor)
	ov, err := overlay.BuildOverlayMap(overlay.Config{
		Target: spec, GOROOT: goroot, GoMinor: goTC.Minor, Freestanding: false,
	})
	if err != nil {
		t.Fatalf("overlay.BuildOverlayMap: %v", err)
	}

	pkgPaths := []string{"encoding/json", "regexp", "text/template", "net/http"}
	minFuncs := 100
	if testing.Short() {
		pkgPaths = []string{"encoding/json"}
		minFuncs = 20
	}
	targetPkgs := make(map[string]bool, len(pkgPaths))
	for _, p := range pkgPaths {
		targetPkgs[p] = true
	}
	graph, err := (&packages.Config{
		Target:      spec,
		GoToolchain: goTC,
		Overlay:     ov,
	}).LoadGraph(pkgPaths...)
	if err != nil {
		t.Fatalf("LoadGraph(stdlib): %v", err)
	}

	imp := make(stdMapImporter, len(graph.Nodes))
	checkedFuncs := 0
	checkedBlocks := 0
	checkedSPs := 0
	verifiedPkgs := 0

	for _, node := range graph.TopologicalOrder() {
		fset := token.NewFileSet()
		astFiles := make([]*ast.File, 0, len(node.GoFiles))
		fileDirs := make([]*directive.FileDirectives, 0, len(node.GoFiles))
		scope := directive.ScopeStdPatch
		if node.PkgPath == "runtime" {
			scope = directive.ScopeRuntime
		}
		for _, gf := range node.GoFiles {
			src, ok := node.SourceOverlay[gf]
			if !ok {
				src, ok = ov[gf]
			}
			if !ok {
				src, err = os.ReadFile(gf)
				if err != nil {
					t.Fatalf("read %s: %v", gf, err)
				}
			}
			af, perr := parser.ParseFile(fset, gf, src, parser.ParseComments)
			if perr != nil {
				t.Fatalf("parse %s: %v", gf, perr)
			}
			fd := directive.ParseFile(fset, af, spec.GOOS, spec.GOARCH, scope)
			astFiles = append(astFiles, af)
			fileDirs = append(fileDirs, fd)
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
		tpkg, terr := (&types.Config{
			Target: spec, Scope: scope, GoVersion: goVer, Importer: imp,
		}).Check(fset, node.PkgPath, astFiles, fileDirs, info)
		if terr != nil {
			t.Fatalf("types.Check(%s): %v", node.PkgPath, terr)
		}
		imp[node.PkgPath] = tpkg.GoPackage()

		if !targetPkgs[node.PkgPath] {
			continue
		}
		goPkg, berr := goir.BuildPackage(goir.BuildConfig{
			Dirs:         fileDirs,
			GOOS:         spec.GOOS,
			GOARCH:       spec.GOARCH,
			Scope:        scope,
			GoWordSize:   spec.WordSize(),
			PhysAddrSize: spec.PtrSize(),
		}, tpkg, fset, astFiles, info)
		if berr != nil {
			t.Fatalf("goir.BuildPackage(%s): %v", node.PkgPath, berr)
		}
		cgu, lerr := lower.Run(goPkg, nil, lower.Options{
			Target:    spec,
			GoVersion: goVer,
			GCCaps:    gc.ProfilePrecise.Caps(),
		})
		if lerr != nil {
			t.Fatalf("lower.Run(%s): %v", node.PkgPath, lerr)
		}

		verifiedPkgs++
		for _, fn := range cgu.Funcs {
			if fn.NumBlocks() == 0 {
				continue
			}
			in := buildStdlibRootInput(fn)
			if len(in.Safepoints) == 0 || len(in.GCRoots) == 0 {
				continue
			}
			assertBitExactEquivalence(t, fn.Spec.Sym, fn, in)
			checkedFuncs++
			checkedBlocks += fn.NumBlocks()
			checkedSPs += len(in.Safepoints)
		}
	}

	if verifiedPkgs != len(targetPkgs) {
		t.Fatalf("verified %d stdlib packages, want %d", verifiedPkgs, len(targetPkgs))
	}
	if checkedFuncs < minFuncs {
		t.Fatalf("expected >= %d lowered stdlib functions verified, got %d", minFuncs, checkedFuncs)
	}
	t.Logf("verified %d stdlib pkgs (%d funcs, %d blocks, %d safepoints) 100%% bit-exact",
		verifiedPkgs, checkedFuncs, checkedBlocks, checkedSPs)
}
