package build

import (
	"go/token"
	"github.com/xgo-dev/llgo/types"
	"path/filepath"
	"slices"
	"testing"

	"github.com/xgo-dev/llgo/cmd/compiler/buildenv"
	"github.com/xgo-dev/llgo/cmd/compiler/crosscompile"
	"github.com/xgo-dev/llgo/cmd/compiler/lto"
	"github.com/xgo-dev/llgo/cmd/compiler/optlevel"
	"github.com/xgo-dev/llgo/cmd/compiler/packages"
	llssa "github.com/xgo-dev/llgo/cmd/compiler/llvmgen"
	"github.com/xgo-dev/llgo/ssa"
)

func TestOptionalErrorTypeInitializer(t *testing.T) {
	if !buildenv.Dev {
		t.Skip("Wasm size profile requires DCE")
	}
	for _, tc := range []struct {
		name, use, descriptor, alias string
		drop, guard                  bool
	}{
		{name: "unused", guard: true, drop: true},
		{name: "read via As", use: "errors.As()", guard: true},
		{name: "incoming linkname", alias: "errors.errorType", guard: true},
		{name: "different descriptor", descriptor: "reflectlite.TypeOf((*int)(nil)).Elem()"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prog := ssa.NewProgram(token.NewFileSet(), ssa.SanityCheckFunctions|ssa.GlobalDebug)
			goroot := t.TempDir()
			pkgs := make(map[string]*aPackage)
			imports := make(codecInitTestImporter)
			add := func(path, source string) *packages.Package {
				pkg := checkFormatTestPackage(t, prog.Fset, path, source, types.Config{
					Importer: imports, DisableUnusedImportCheck: true,
				})
				pkg.Dir = filepath.Join(goroot, "src", path)
				pkgs[path] = &aPackage{Package: pkg}
				imports[path] = pkg.Types
				prog.CreatePackage(pkg.Types, pkg.Syntax, pkg.TypesInfo, true)
				return pkg
			}
			add("internal/reflectlite", `package reflectlite
type Type interface { Elem() Type }
type descriptor struct{}
func (descriptor) Elem() Type { return nil }
func TypeOf(any) Type { return descriptor{} }
`)
			descriptor := tc.descriptor
			if descriptor == "" {
				descriptor = "reflectlite.TypeOf((*error)(nil)).Elem()"
			}
			add("errors", `package errors
import "internal/reflectlite"
var errorType = `+descriptor+`
func As() bool { return errorType != nil }
`)
			entry := add("main", "package main; import \"errors\"; func main() { "+tc.use+" }")
			prog.Build()
			backend := llssa.NewProgram(&llssa.Target{GOOS: "wasip1", GOARCH: "wasm"})
			defer backend.Dispose()
			if tc.alias != "" {
				backend.SetLinkname("main.descriptor", tc.alias)
			}
			ctx := &context{
				prog: backend, progSSA: prog, initial: []*packages.Package{entry},
				pkgByID: pkgs, wasmClosedProgram: true,
				crossCompile: crosscompile.Export{WasmProvider: crosscompile.WasmProviderWASI, WasmProfile: crosscompile.WasmProfileW32},
				buildConf: &Config{
					Mode: ModeBuild, BuildMode: BuildModeExe, Goos: "wasip1", Goarch: "wasm", WasmOpt: WasmOptSize,
					LTO: lto.Full, OptLevel: optlevel.Oz, DeadcodeDrop: true, DisableGoGlobalDCE: true,
				},
			}
			configureOptionalInitializers(ctx, goroot, &linkPruningInputs{goroot: goroot})
			if got := len(pkgs["errors"].guardedInitializers) != 0; got != tc.guard {
				t.Fatalf("archive guard = %v, want %v", got, tc.guard)
			}
			if got := slices.Contains(ctx.initializerGuardsOff, "_llgo_init_var.errors.errorType"); got != tc.drop {
				t.Fatalf("initializer omitted = %v, want %v", got, tc.drop)
			}
		})
	}
}
