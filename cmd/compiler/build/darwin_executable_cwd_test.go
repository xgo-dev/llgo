package build

import (
	"github.com/xgo-dev/llgo/types"
	"go/token"
	"path/filepath"
	"slices"
	"testing"

	"github.com/xgo-dev/llgo/cmd/compiler/buildenv"
	llssa "github.com/xgo-dev/llgo/cmd/compiler/llvmgen"
	"github.com/xgo-dev/llgo/cmd/compiler/lto"
	"github.com/xgo-dev/llgo/cmd/compiler/optlevel"
	"github.com/xgo-dev/llgo/cmd/compiler/packages"

	"github.com/xgo-dev/llgo/callgraph/rta"
	"github.com/xgo-dev/llgo/ssa"
)

func TestConfigureDarwinExecutableCwd(t *testing.T) {
	const source = `package os

var getwdCache string
var initCwd, initCwdErr = Getwd()

func Getwd() (string, error) {
	getwdCache = "cached"
	return getwdCache, nil
}
func executable() (string, error) { return initCwd, initCwdErr }
func Executable() (string, error) { return executable() }
func ReadCache() string { return getwdCache }
func ReadCwd() string { return initCwd }
`
	updated := rewriteDarwinExecutableCwd([]byte(source))
	if updated == nil || rewriteDarwinExecutableCwd(updated) != nil {
		t.Fatal("cannot apply the startup rewrite exactly once")
	}
	for _, tt := range []struct {
		name, body, root string
		want             bool
	}{
		{name: "unused", body: `println("hello")`, want: true},
		{name: "getwd", body: `os.Getwd()`},
		{name: "indirect getwd", body: `run(os.Getwd)`},
		{name: "executable", body: `os.Executable()`},
		{name: "cache read", body: `println(os.ReadCache())`},
		{name: "startup directory read", body: `println(os.ReadCwd())`},
		{name: "external variable use", root: "os.initCwdErr"},
		{name: "external function use", root: "os.Getwd"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			prog := ssa.NewProgram(token.NewFileSet(), ssa.SanityCheckFunctions)
			dep := checkFormatTestPackage(t, prog.Fset, "os", string(updated), types.Config{})
			main := checkFormatTestPackage(t, prog.Fset, "main", `package main
import "os"
func run(fn func() (string, error)) { fn() }
func main() { `+tt.body+` }
`, types.Config{Importer: codecInitTestImporter{"os": dep.Types}, DisableUnusedImportCheck: true})
			osPkg := prog.CreatePackage(dep.Types, dep.Syntax, dep.TypesInfo, true)
			mainPkg := prog.CreatePackage(main.Types, main.Syntax, main.TypesInfo, true)
			prog.Build()

			ctx := &context{buildConf: &Config{Verbose: true}}
			init := osPkg.Func(darwinExecutableCwdInitializer)
			blockCount := len(init.Blocks)
			blocks := init.Blocks
			init.Blocks = nil
			result := rta.Analyze([]*ssa.Function{mainPkg.Func("init"), mainPkg.Func("main")}, false)
			init.Blocks = blocks
			configureDarwinExecutableCwd(ctx, osPkg, result,
				func(name string) bool { return name == tt.root })
			if len(init.Blocks) != blockCount {
				t.Fatal("startup body changed in the shared package")
			}
			if got := slices.Contains(ctx.initializerGuardsOff, darwinExecutableCwdGuard); got != tt.want {
				t.Fatalf("omit initial working directory = %v, want %v", got, tt.want)
			}

			if !buildenv.Dev {
				return
			}
			// Run the closed-link coordinator on every CI host, even if the
			// Go test itself is running on Linux.
			goroot := t.TempDir()
			dep.Dir = filepath.Join(goroot, "src", "os")
			backend := llssa.NewProgram(&llssa.Target{GOOS: "darwin", GOARCH: "arm64"})
			defer backend.Dispose()
			ctx = &context{
				prog: backend, progSSA: prog, initial: []*packages.Package{main},
				pkgByID:             map[string]*aPackage{"os": {Package: dep}, "main": {Package: main}},
				nativeClosedProgram: true,
				buildConf: &Config{
					Mode: ModeBuild, BuildMode: BuildModeExe, Goos: "darwin", Goarch: "arm64",
					LTO: lto.Full, OptLevel: optlevel.Oz, DeadcodeDrop: true, DisableGoGlobalDCE: true,
				},
			}
			if tt.root != "" {
				ctx.sizePruningRoots = []string{tt.root}
			}
			configureOptionalInitializers(ctx, goroot, nil)
			if got := slices.Contains(ctx.initializerGuardsOff, darwinExecutableCwdGuard); got != tt.want {
				t.Fatalf("closed-link omit initial working directory = %v, want %v", got, tt.want)
			}
			if !slices.Equal(init.Blocks, blocks) {
				t.Fatal("closed-link analysis changed the shared startup body")
			}
		})
	}
}
