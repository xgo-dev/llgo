package build

import (
	"go/token"
	"go/types"
	"path/filepath"
	"slices"
	"testing"

	"github.com/xgo-dev/llgo/internal/buildenv"
	"github.com/xgo-dev/llgo/internal/crosscompile"
	"github.com/xgo-dev/llgo/internal/lto"
	"github.com/xgo-dev/llgo/internal/optlevel"
	"github.com/xgo-dev/llgo/internal/packages"
	llssa "github.com/xgo-dev/llgo/ssa"
	"golang.org/x/tools/go/ssa"
)

func TestOptionalInitializersMaps(t *testing.T) {
	if !buildenv.Dev {
		t.Skip("native size profile requires DCE")
	}
	const data = `package data
var value = &struct{ N int }{N: 17}
var Table = map[string]*struct{ N int }{"key":value}
func Lookup() int { return Table["key"].N }
`
	const mixed = `package data
var value = &struct{ N int }{N: 17}
var First = []*struct{ N int }{value}
var Table = map[string]*struct{ N int }{"key":value}
var Second = []*struct{ N int }{value}
func Lookup() int { return value.N }
`
	const retained = `package data
type Cell struct{ N int }
func makeCell() *Cell { return &Cell{N: 17} }
var value = makeCell()
var Table = map[int]*Cell{0: value}
func init() { value = nil }
func Touch() {}
`
	for _, tc := range []struct {
		name, source, entry     string
		asmRoot, aliasTarget    string
		open                    bool
		embedded, wasi, browser bool
		wantGuard, wantDrop     bool
		wantOrder               []string
	}{
		{name: "unused table", entry: `import "data"; func main() {}`, wantGuard: true, wantDrop: true},
		{name: "lookup", entry: `import "data"; func main() { println(data.Lookup()) }`, wantGuard: true},
		{name: "address", entry: `import "data"; func main() { println(&data.Table) }`, wantGuard: true},
		{name: "blank import", entry: `import _ "data"; func main() {}`, wantGuard: true},
		{name: "unknown foreign input", entry: `import "data"; func main() {}`, open: true, wantGuard: true},
		{name: "assembly global", entry: `import "data"; func main() {}`, asmRoot: "data.Table", wantGuard: true},
		{name: "assembly caller", entry: `import "data"; func main() {}`, asmRoot: "data.Lookup", wantGuard: true},
		{name: "linkname caller", entry: `import "data"; func main() {}`, aliasTarget: "data.Lookup", wantGuard: true},
		{name: "independent initialization", source: data + `func init() { println("effect") }`, entry: `import "data"; func main() {}`, wantGuard: true, wantDrop: true},
		{name: "map retains dynamic pointer after source is cleared", source: retained, entry: `import "data"; func main() { data.Touch() }`, wantGuard: true},
		{name: "map retains externally observed source", asmRoot: "data.value", entry: `import "data"; func main() {}`, wantGuard: true},
		{name: "map retains linkname-observed source", aliasTarget: "data.value", entry: `import "data"; func main() {}`, wantGuard: true},
		{name: "native lookup during init", source: data + `func init() { println(Lookup()) }`, entry: `import "data"; func main() {}`, wantGuard: true},
		{name: "interface key", source: `package data; var Table = map[any]int{"key":17}`, entry: `import "data"; func main() {}`},
		{name: "computed value", source: `package data; func n() int { return 17 }; var Table = map[string]int{"key":n()}`, entry: `import "data"; func main() {}`},
		{name: "observable slice backing data keeps slices only", source: mixed, entry: `import "data"; func main() { println(data.Lookup()) }`, wantGuard: true, wantDrop: true, wantOrder: []string{"First", "Table", "Second"}},
		{name: "closed firmware", embedded: true, entry: `import "data"; func main() {}`, wantGuard: true, wantDrop: true},
		{name: "firmware with independent init", embedded: true, source: data + `func init() { println("effect") }`, entry: `import "data"; func main() {}`, wantGuard: true, wantDrop: true},
		{name: "firmware lookup during init", embedded: true, source: data + `func init() { println(Lookup()) }`, entry: `import "data"; func main() {}`, wantGuard: true},
		{name: "open firmware", embedded: true, open: true, entry: `import "data"; func main() {}`, wantGuard: true},
		{name: "closed WASI with independent init", wasi: true, source: data + `func init() { println("effect") }`, entry: `import "data"; func main() {}`, wantGuard: true, wantDrop: true},
		{name: "WASI lookup during init", wasi: true, source: data + `func init() { println(Lookup()) }`, entry: `import "data"; func main() {}`, wantGuard: true},
		{name: "WASI assembly root", wasi: true, entry: `import "data"; func main() {}`, asmRoot: "data.Table", wantGuard: true},
		{name: "open WASI", wasi: true, open: true, entry: `import "data"; func main() {}`, wantGuard: true},
		{name: "unused browser map", browser: true, entry: `import "data"; func main() {}`, wantGuard: true, wantDrop: true},
		{name: "browser with independent init", browser: true, source: data + `func init() { println("effect") }`, entry: `import "data"; func main() {}`, wantGuard: true, wantDrop: true},
		{name: "browser lookup during init", browser: true, source: data + `func init() { println(Lookup()) }`, entry: `import "data"; func main() {}`, wantGuard: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prog := ssa.NewProgram(token.NewFileSet(), ssa.SanityCheckFunctions)
			imports := make(codecInitTestImporter)
			goroot := t.TempDir()
			pkgs := make(map[string]*aPackage)
			add := func(path, source string) *packages.Package {
				pkg := checkFormatTestPackage(t, prog.Fset, path, source, types.Config{
					Importer: imports, DisableUnusedImportCheck: true,
				})
				pkg.ID = path
				pkg.Dir = filepath.Join(goroot, "src", path)
				imports[path] = pkg.Types
				pkgs[path] = &aPackage{Package: pkg}
				prog.CreatePackage(pkg.Types, pkg.Syntax, pkg.TypesInfo, true)
				return pkg
			}
			source := tc.source
			if source == "" {
				source = data
			}
			add("data", source)
			entry := add("main", "package main\n"+tc.entry)
			prog.Build()
			backend := llssa.NewProgram(&llssa.Target{GOOS: "darwin", GOARCH: "arm64"})
			defer backend.Dispose()
			ctx := &context{
				prog: backend, progSSA: prog, pkgByID: pkgs, initial: []*packages.Package{entry},
				nativeClosedProgram: !tc.open,
				buildConf: &Config{
					Mode: ModeBuild, BuildMode: BuildModeExe, Goos: "darwin", Goarch: "arm64",
					LTO: lto.Full, OptLevel: optlevel.Oz, DeadcodeDrop: true, DisableGoGlobalDCE: true,
				},
			}
			if tc.asmRoot != "" {
				ctx.sizePruningRoots = []string{tc.asmRoot}
			}
			if tc.aliasTarget != "" {
				backend.SetLinkname("other.alias", tc.aliasTarget)
			}
			var inputs *linkPruningInputs
			if tc.embedded {
				ctx.buildConf.Target = "cortex-m-mps2"
				ctx.buildConf.Goos = "linux"
				ctx.buildConf.Goarch = "arm"
				ctx.crossCompile.ExtraFiles = embeddedBootFiles(ctx.buildConf.Target)
				ctx.nativeClosedProgram = false
				ctx.embeddedClosedProgram = !tc.open
				inputs = &linkPruningInputs{goroot: goroot}
			}
			if tc.wasi || tc.browser {
				ctx.buildConf.Goos, ctx.buildConf.Goarch = "js", "wasm"
				ctx.buildConf.WasmOpt = WasmOptSize
				ctx.crossCompile.WasmProvider = crosscompile.WasmProviderEmscripten
				ctx.crossCompile.WasmProfile = crosscompile.WasmProfileJ32
				if tc.wasi {
					ctx.buildConf.Goos = "wasip1"
					ctx.crossCompile.WasmProvider = crosscompile.WasmProviderWASI
					ctx.crossCompile.WasmProfile = crosscompile.WasmProfileW32
				}
				ctx.nativeClosedProgram = false
				ctx.wasmClosedProgram = !tc.open
				inputs = &linkPruningInputs{goroot: goroot, roots: ctx.sizePruningRoots}
			}
			configureOptionalInitializers(ctx, goroot, inputs)
			if got := len(pkgs["data"].guardedInitializers) != 0; got != tc.wantGuard {
				t.Fatalf("archive guard = %v, want %v", got, tc.wantGuard)
			}
			if tc.wantOrder != nil {
				var order []string
				for _, block := range prog.Package(pkgs["data"].Types).Func("init").Blocks {
					for _, group := range pkgs["data"].guardedInitializers[block] {
						order = append(order, group.Global.Name())
					}
				}
				if !slices.Equal(order, tc.wantOrder) {
					t.Fatalf("guard order = %v, want %v", order, tc.wantOrder)
				}
			}
			var want []string
			if tc.wantDrop {
				want = []string{"_llgo_init_var.data.Table"}
			}
			if !slices.Equal(ctx.initializerGuardsOff, want) {
				t.Fatalf("link overrides = %v, want %v", ctx.initializerGuardsOff, want)
			}
		})
	}
}

func TestOptionalInitializersStandardFiles(t *testing.T) {
	const source = `package os
type File struct{}
func NewFile(uintptr, string) *File { return new(File) }
func other(uintptr, string) *File { return new(File) }
func filename() string { return "/dev/stderr" }
var Stdin = NewFile(0, "/dev/stdin")
var Stdout = NewFile(2, "/dev/stdout")
var Stderr = NewFile(2, filename())
var Other = NewFile(0, "/dev/stdin")
var OtherCall = other(1, "/dev/stdout")
`
	prog := ssa.NewProgram(token.NewFileSet(), ssa.SanityCheckFunctions)
	pkg := checkFormatTestPackage(t, prog.Fset, "os", source, types.Config{})
	ssapkg := prog.CreatePackage(pkg.Types, pkg.Syntax, pkg.TypesInfo, true)
	prog.Build()
	groups := optionalStandardFileInitializers(ssapkg.Func("init"))
	if len(groups) != 1 || groups[0].Global.Name() != "Stdin" {
		t.Fatalf("wanted exactly the matching standard file initializer, got %v", groups)
	}
	if groups := optionalStandardFileInitializers(ssapkg.Func("NewFile")); len(groups) != 0 {
		t.Fatalf("matched initialization in an ordinary function: %v", groups)
	}
	goroot := t.TempDir()
	pkg.Dir = filepath.Join(goroot, "src", "os")
	archive := &aPackage{Package: pkg}
	ctx := &context{
		progSSA: prog, pkgByID: map[string]*aPackage{"os": archive}, wasmClosedProgram: true,
		crossCompile: crosscompile.Export{WasmProvider: crosscompile.WasmProviderWASI, WasmProfile: crosscompile.WasmProfileW32},
		buildConf: &Config{
			Mode: ModeBuild, BuildMode: BuildModeExe, Goos: "wasip1", Goarch: "wasm", WasmOpt: WasmOptSize,
			LTO: lto.Full, OptLevel: optlevel.Oz, DeadcodeDrop: true, DisableGoGlobalDCE: true,
		},
	}
	configureOptionalInitializers(ctx, goroot, &linkPruningInputs{})
	if len(archive.guardedInitializers) != 0 {
		t.Fatal("WASI requires the full standard descriptor initializers")
	}
}

func TestOptionalInitializersStaticSlices(t *testing.T) {
	if !buildenv.Dev {
		t.Skip("Wasm size profile requires DCE")
	}
	const data = `package data
var Element = &struct{ N int }{N: 17}
var Table = []*struct{ N int }{Element}
`
	for _, tt := range []struct {
		name, entry, assembly string
		linkAlias, wantDrop   bool
	}{
		{name: "unobserved", entry: "func main() {}", wantDrop: true},
		{name: "table read", entry: "func main() { println(data.Table[0].N) }"},
		{name: "other alias read", entry: "func main() { println(data.Element.N) }"},
		{name: "init read", entry: "var external = data.Element; func main() {}"},
		{name: "assembly alias", entry: "func main() {}", assembly: "data.Element"},
		{name: "linkname alias", entry: "func main() {}", linkAlias: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			prog := ssa.NewProgram(token.NewFileSet(), ssa.SanityCheckFunctions)
			pkg := checkFormatTestPackage(t, prog.Fset, "data", data, types.Config{})
			entry := checkFormatTestPackage(t, prog.Fset, "main", "package main\nimport \"data\"\n"+tt.entry,
				types.Config{Importer: codecInitTestImporter{"data": pkg.Types}, DisableUnusedImportCheck: true})
			prog.CreatePackage(pkg.Types, pkg.Syntax, pkg.TypesInfo, true)
			prog.CreatePackage(entry.Types, entry.Syntax, entry.TypesInfo, true)
			prog.Build()
			root := t.TempDir()
			pkg.Dir = filepath.Join(root, "src", "data")
			backend := llssa.NewProgram(&llssa.Target{GOOS: "wasip1", GOARCH: "wasm"})
			defer backend.Dispose()
			if tt.linkAlias {
				backend.SetLinkname("other.element", "data.Element")
			}
			archive := &aPackage{Package: pkg}
			ctx := &context{
				prog: backend, progSSA: prog, initial: []*packages.Package{entry}, wasmClosedProgram: true,
				pkgByID:      map[string]*aPackage{"data": archive},
				crossCompile: crosscompile.Export{WasmProvider: crosscompile.WasmProviderWASI, WasmProfile: crosscompile.WasmProfileW32},
				buildConf: &Config{
					Mode: ModeBuild, BuildMode: BuildModeExe, Goos: "wasip1", Goarch: "wasm", WasmOpt: WasmOptSize,
					LTO: lto.Full, OptLevel: optlevel.Oz, DeadcodeDrop: true, DisableGoGlobalDCE: true, Verbose: true,
				},
			}
			inputs := &linkPruningInputs{goroot: root}
			if tt.assembly != "" {
				inputs.roots = []string{tt.assembly}
			}
			configureOptionalInitializers(ctx, root, inputs)
			if len(archive.guardedInitializers) != 1 {
				t.Fatal("archive must expose the same slice guard for every entry")
			}
			var want []string
			if tt.wantDrop {
				want = []string{"_llgo_init_var.data.Table"}
			}
			if !slices.Equal(ctx.initializerGuardsOff, want) {
				t.Fatalf("disabled guards = %v, want %v", ctx.initializerGuardsOff, want)
			}
		})
	}
}

func TestOptionalInitializersWasmBoundaries(t *testing.T) {
	if !buildenv.Dev {
		t.Skip("browser size profile requires DCE")
	}
	prog := ssa.NewProgram(token.NewFileSet(), ssa.SanityCheckFunctions)
	osPkg := checkFormatTestPackage(t, prog.Fset, "os", `package os
type File struct{}
func NewFile(uintptr, string) *File { return new(File) }
var Stdin = NewFile(0, "/dev/stdin")
var Stdout = NewFile(1, "/dev/stdout")
var Stderr = NewFile(2, "/dev/stderr")
`, types.Config{})
	entry := checkFormatTestPackage(t, prog.Fset, "main", "package main; func main() {}", types.Config{})
	prog.CreatePackage(osPkg.Types, osPkg.Syntax, osPkg.TypesInfo, true)
	prog.CreatePackage(entry.Types, entry.Syntax, entry.TypesInfo, true)
	prog.Build()

	goroot := t.TempDir()
	osPkg.Dir = filepath.Join(goroot, "src", "os")
	backend := llssa.NewProgram(&llssa.Target{GOOS: "js", GOARCH: "wasm"})
	defer backend.Dispose()
	all := []string{"_llgo_init_var.os.Stderr", "_llgo_init_var.os.Stdin", "_llgo_init_var.os.Stdout"}
	for _, tc := range []struct {
		name    string
		inputs  *linkPruningInputs
		closed  bool
		wasi    bool
		workers bool
		wantOff []string
	}{
		{name: "closed", inputs: &linkPruningInputs{}, closed: true, wantOff: all},
		{name: "open", inputs: &linkPruningInputs{}},
		{name: "unknown inputs", closed: true},
		{name: "opaque assembly", inputs: &linkPruningInputs{opaqueAsmPkg: "unknown"}, closed: true},
		{name: "assembly reads stdout", inputs: &linkPruningInputs{roots: []string{"os.Stdout"}}, closed: true},
		{name: "workers assembly reads stdout", inputs: &linkPruningInputs{roots: []string{"os.Stdout"}}, closed: true, workers: true, wantOff: all[:2]},
		{name: "wasi closed", inputs: &linkPruningInputs{}, closed: true, wasi: true, wantOff: all},
		{name: "wasi open", inputs: &linkPruningInputs{}, wasi: true},
		{name: "wasi assembly reads stdout", inputs: &linkPruningInputs{roots: []string{"os.Stdout"}}, closed: true, wasi: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			archive := &aPackage{Package: osPkg}
			goos := "js"
			profile := crosscompile.Export{WasmProvider: crosscompile.WasmProviderEmscripten, WasmProfile: crosscompile.WasmProfileJ32}
			if tc.workers {
				profile.BuildTags = []string{"llgo.wasm.workers"}
			}
			if tc.wasi {
				goos = "wasip1"
				profile = crosscompile.Export{WasmProvider: crosscompile.WasmProviderWASI, WasmProfile: crosscompile.WasmProfileW32}
			}
			ctx := &context{
				prog: backend, progSSA: prog, initial: []*packages.Package{entry},
				pkgByID: map[string]*aPackage{"os": archive}, wasmClosedProgram: tc.closed,
				crossCompile: profile,
				buildConf: &Config{
					Mode: ModeBuild, BuildMode: BuildModeExe, Goos: goos, Goarch: "wasm", WasmOpt: WasmOptSize,
					LTO: lto.Full, OptLevel: optlevel.Oz, DeadcodeDrop: true, DisableGoGlobalDCE: true,
				},
			}
			configureOptionalInitializers(ctx, goroot, tc.inputs)
			if len(archive.guardedInitializers) != 1 {
				t.Fatal("archive must provide the same initializer guard in every link")
			}
			if !slices.Equal(ctx.initializerGuardsOff, tc.wantOff) {
				t.Fatalf("link guards disabled = %v, want %v", ctx.initializerGuardsOff, tc.wantOff)
			}
		})
	}
}

func TestOptionalInitializersStdout(t *testing.T) {
	if !buildenv.Dev {
		t.Skip("stdout specialization requires DCE")
	}
	for _, tc := range []struct {
		name, body        string
		assembly          []string
		reflectiveMethods bool
		embedded          bool
		native            bool
		writer            string
		compact           bool
		rawAlias          bool
		externalFlags     bool
		cgoEnabled        bool
	}{
		{name: "literal", body: `fmt.Printf("hello")`, writer: "llgoWriteStdoutDescriptor"},
		{name: "deferred", body: `defer fmt.Printf("hello")`, writer: "llgoWriteStdoutDescriptor"},
		{name: "file writer", body: `os.WriteFile(); fmt.Printf("hello")`, writer: "llgoWriteClosedStdout"},
		{name: "assembly file writer", body: `fmt.Printf("hello")`, assembly: []string{pollWriteSymbol}, writer: "llgoWriteClosedStdout"},
		{name: "reflective file writer", body: `fmt.Printf("hello")`, reflectiveMethods: true, writer: "llgoWriteClosedStdout"},
		{name: "redirected", body: `os.Stdout = nil; fmt.Printf("hello")`},
		{name: "other descriptor", body: `println(os.Stderr); fmt.Printf("hello")`},
		{name: "assembly reference", body: `fmt.Printf("hello")`, assembly: []string{"os.Stdout"}},
		{name: "no literal calls", body: `fmt.Printf(os.Dynamic())`},
		{name: "embedded literal", embedded: true, body: `fmt.Printf("hello")`, writer: "llgoWriteStdoutDescriptor", compact: true},
		{name: "embedded observed result", embedded: true, body: `n, err := fmt.Printf("hello"); if err != nil || n != 5 { panic("failed") }`, writer: "llgoWriteStdoutDescriptor"},
		{name: "embedded raw alias", embedded: true, rawAlias: true, body: `fmt.Printf("hello")`},
		{name: "embedded linker flags", embedded: true, externalFlags: true, body: `fmt.Printf("hello")`, writer: "llgoWriteStdoutDescriptor"},
		{name: "embedded cgo flags", embedded: true, cgoEnabled: true, body: `fmt.Printf("hello")`, writer: "llgoWriteStdoutDescriptor"},
		{name: "embedded descriptor read", embedded: true, body: `println(syscall.Stdout); fmt.Printf("hello")`, writer: "llgoWriteStdoutDescriptor"},
		{name: "embedded file writer", embedded: true, body: `os.WriteFile(); fmt.Printf("hello")`, writer: "llgoWriteClosedStdout"},
		{name: "embedded descriptor write", embedded: true, body: `syscall.Stdout = 2; fmt.Printf("hello")`},
		{name: "embedded descriptor escape", embedded: true, body: `fmt.Printf("hello"); save(&syscall.Stdout)`},
		{name: "embedded descriptor symbol", embedded: true, body: `fmt.Printf("hello")`, assembly: []string{"syscall.Stdout"}},
		{name: "native literal", native: true, body: `fmt.Printf("hello")`, writer: "llgoWriteStdoutDescriptor"},
		{name: "native file writer", native: true, body: `os.WriteFile(); fmt.Printf("hello")`},
		{name: "native assembly file writer", native: true, body: `fmt.Printf("hello")`, assembly: []string{pollWriteSymbol}},
		{name: "native descriptor escape", native: true, body: `fmt.Printf("hello"); save(&syscall.Stdout)`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prog := ssa.NewProgram(token.NewFileSet(), ssa.SanityCheckFunctions)
			imports := make(codecInitTestImporter)
			goroot := t.TempDir()
			pkgs := make(map[string]*aPackage)
			add := func(path, source string) *packages.Package {
				pkg := checkFormatTestPackage(t, prog.Fset, path, source, types.Config{
					Importer: imports, DisableUnusedImportCheck: true,
				})
				pkg.Dir = filepath.Join(goroot, "src", path)
				imports[path] = pkg.Types
				pkgs[path] = &aPackage{Package: pkg}
				prog.CreatePackage(pkg.Types, pkg.Syntax, pkg.TypesInfo, true)
				return pkg
			}
			add("internal/poll", `package poll
type FD struct{}
func (*FD) Write(s string) (int, error) { println(s); return len(s), nil }
`)
			add("syscall", "package syscall; var Stdin, Stdout, Stderr = 0, 1, 2")
			files := `var Stdin = NewFile(0, "/dev/stdin")
var Stdout = NewFile(1, "/dev/stdout")
var Stderr = NewFile(2, "/dev/stderr")
`
			if tc.embedded || tc.native {
				files = `var Stdin = NewFile(uintptr(syscall.Stdin), "/dev/stdin")
var Stdout = NewFile(uintptr(syscall.Stdout), "/dev/stdout")
var Stderr = NewFile(uintptr(syscall.Stderr), "/dev/stderr")
`
			}
			var fileWriter string
			if !tc.native {
				fileWriter = `func llgoWriteClosedStdout(s string) (int, error) { return new(poll.FD).Write(s) }`
			}
			add("os", `package os
import ("internal/poll"; "syscall")
type File struct{}
func NewFile(uintptr, string) *File { return new(File) }
func Dynamic() string { return "runtime format" }
func WriteFile() { new(poll.FD).Write("file") }
func llgoWriteStdoutDescriptor(s string) (int, error) { println(s); return len(s), nil }
func llgoWriteStdoutDiscard(s string) (int, error) { return len(s), nil }
`+files+fileWriter)
			add("fmt", `package fmt
import "os"
func Printf(s string, a ...any) (int, error) { return llgoPrintfLiteral(s) }
func llgoPrintfLiteral(s string) (int, error) { println(os.Stdout, s); return len(s), nil }
`)
			var rawAlias string
			if tc.rawAlias {
				rawAlias = "\n//go:linkname escaped syscall.Stdout\n"
			}
			entry := add("main", `package main
import ("fmt"; "os"; "syscall")
var escaped *int
func save(p *int) { escaped = p }
func main() {`+tc.body+"}"+rawAlias)
			if tc.embedded {
				entry.Dir = filepath.Join(goroot, "app")
			}
			prog.Build()
			goos, goarch := "wasip1", "wasm"
			if tc.native {
				goos, goarch = "darwin", "arm64"
			}
			backend := llssa.NewProgram(&llssa.Target{GOOS: goos, GOARCH: goarch, WasmReflectBridges: tc.reflectiveMethods})
			defer backend.Dispose()
			ctx := &context{
				prog: backend, progSSA: prog, initial: []*packages.Package{entry}, pkgByID: pkgs,
				wasmClosedProgram: true,
				crossCompile: crosscompile.Export{
					WasmProvider: crosscompile.WasmProviderWASI, WasmProfile: crosscompile.WasmProfileW32,
				},
				buildConf: &Config{
					Mode: ModeBuild, BuildMode: BuildModeExe, Goos: goos, Goarch: goarch, WasmOpt: WasmOptSize,
					LTO: lto.Full, OptLevel: optlevel.Oz, DeadcodeDrop: true, DisableGoGlobalDCE: true, Verbose: true,
				},
			}
			if tc.embedded {
				ctx.buildConf.Goos, ctx.buildConf.Goarch, ctx.buildConf.Target = "linux", "arm", "cortex-m-mps2"
				ctx.crossCompile = crosscompile.Export{ExtraFiles: embeddedBootFiles(ctx.buildConf.Target)}
				ctx.wasmClosedProgram, ctx.embeddedClosedProgram = false, true
			}
			if tc.native {
				ctx.crossCompile = crosscompile.Export{}
				ctx.wasmClosedProgram, ctx.nativeClosedProgram = false, true
				ctx.sizePruningRoots = tc.assembly
			}
			if err := recordPackageSSAInstructions(ctx); err != nil {
				t.Fatal(err)
			}
			plan := ctx.stdout
			if plan == nil {
				t.Fatal("missing stdout plan")
			}
			omitted := configureOptionalInitializers(ctx, goroot, &linkPruningInputs{roots: tc.assembly})
			callee := plan.regular
			if tc.writer != "" {
				callee = prog.ImportedPackage("os").Func(tc.writer)
			}
			if want := tc.writer != ""; (plan.selected != nil) != want {
				t.Fatalf("selected = %v, want specialization %v", plan.selected, want)
			}
			if tc.writer != "" {
				want := 3
				if tc.native {
					want++
				}
				if len(ctx.initializerGuardsOff) != want {
					t.Fatalf("specialization selected unexpected initializers: %v", ctx.initializerGuardsOff)
				}
			}
			for _, call := range plan.calls {
				if got := call.call.Common().StaticCallee(); got != callee {
					t.Fatalf("callee = %v, want %v", got, callee)
				}
			}
			if tc.embedded {
				ctx.commands.environ = []string{"CGO_ENABLED=0", "CGO_CFLAGS=-O2 -g", "CGO_LDFLAGS=-O2 -g"}
				if tc.cgoEnabled {
					ctx.commands.environ = withEnv(ctx.commands.environ, "CGO_ENABLED=1")
				}
				if tc.externalFlags {
					ctx.commands.environ = withEnv(ctx.commands.environ, "CCFLAGS=-DEXTERNAL")
				}
				configureEmbeddedStartup(ctx, goroot, &linkPruningInputs{roots: tc.assembly}, omitted)
				if ctx.probeEmbeddedStartup != tc.compact {
					t.Fatalf("compact startup=%t, want %t", ctx.probeEmbeddedStartup, tc.compact)
				}
			}
		})
	}
}

func TestOptionalInitializersStandardFileDescriptorSource(t *testing.T) {
	for _, tc := range []struct {
		name, decl, init string
		match            bool
	}{
		{"system descriptor", "", `NewFile(uintptr(syscall.Stdout), "/dev/stdout")`, true},
		{"wrong system descriptor", "", `NewFile(uintptr(syscall.Stdin), "/dev/stdout")`, false},
		{"local descriptor", "var fd = 1", `NewFile(uintptr(fd), "/dev/stdout")`, false},
		{"computed descriptor", "func fd() int { return syscall.Stdout }", `NewFile(uintptr(fd()), "/dev/stdout")`, false},
		{"different constructor signature", "", `NewFile(uintptr(syscall.Stdout), "/dev/stdout", true)`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prog := ssa.NewProgram(token.NewFileSet(), ssa.SanityCheckFunctions)
			sys := checkFormatTestPackage(t, prog.Fset, "syscall", "package syscall; var Stdout, Stdin = 1, 0", types.Config{})
			prog.CreatePackage(sys.Types, sys.Syntax, sys.TypesInfo, true)
			args := "uintptr, string"
			if tc.name == "different constructor signature" {
				args += ", bool"
			}
			src := "package os\nimport \"syscall\"\ntype File struct{}\nfunc NewFile(" + args + ") *File {return new(File)}\n" + tc.decl + "\nvar Stdout = " + tc.init
			pkg := checkFormatTestPackage(t, prog.Fset, "os", src, types.Config{Importer: codecInitTestImporter{"syscall": sys.Types}, DisableUnusedImportCheck: true})
			osPkg := prog.CreatePackage(pkg.Types, pkg.Syntax, pkg.TypesInfo, true)
			prog.Build()
			groups := optionalStandardFileInitializers(osPkg.Func("init"))
			if tc.match && (len(groups) != 1 || groups[0].Global.Name() != "Stdout") || !tc.match && len(groups) != 0 {
				t.Fatalf("standard file groups = %v", groups)
			}
		})
	}
}

func TestOptionalInitializersEmscriptenStdoutAndSyscallFS(t *testing.T) {
	if !(&Config{DeadcodeDrop: true}).deadcodeDropEnabled() {
		t.Skip("development DCE is unavailable")
	}
	for _, tc := range []struct {
		name           string
		body           string
		importNet      bool
		extraLinkname  string
		wantDescriptor bool
		wantOmitFS     bool
	}{
		{
			name:           "closed literal stdout omits standard files and fs snapshot",
			body:           `fmt.Printf("ok\n")`,
			wantDescriptor: true,
			wantOmitFS:     true,
		},
		{
			name:           "syscall.Close observes syscall.files and rejects descriptor writer",
			body:           `fmt.Printf("ok\n"); syscall.Close(1)`,
			wantDescriptor: false,
			wantOmitFS:     false,
		},
		{
			name:           "redirected os.Stdout rejects descriptor writer and retains fs snapshot",
			body:           `fmt.Printf("ok\n"); _ = os.Stdout`,
			wantDescriptor: false,
			wantOmitFS:     false,
		},
		{
			name:           "other file write rejects descriptor writer and retains fs snapshot",
			body:           `fmt.Printf("ok\n"); os.WriteFile()`,
			wantDescriptor: false,
			wantOmitFS:     false,
		},
		{
			name:           "syscall.Getpid keeps fs snapshot while allowing stdout descriptor",
			body:           `fmt.Printf("ok\n"); _ = syscall.Getpid()`,
			wantDescriptor: true,
			wantOmitFS:     false,
		},
		{
			name:           "imported net retains os.net_newUnixFile and fs snapshot",
			body:           `fmt.Printf("ok\n"); net.Touch()`,
			importNet:      true,
			wantDescriptor: true,
			wantOmitFS:     false,
		},
		{
			name:           "external linkname to net.newUnixFile retains fs snapshot",
			body:           `fmt.Printf("ok\n")`,
			extraLinkname:  "net.newUnixFile",
			wantDescriptor: true,
			wantOmitFS:     false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			goroot := t.TempDir()
			prog := ssa.NewProgram(token.NewFileSet(), ssa.SanityCheckFunctions)
			imports := make(codecInitTestImporter)
			pkgs := make(map[string]*aPackage)
			add := func(path, source string) *packages.Package {
				pkg := checkFormatTestPackage(t, prog.Fset, path, source, types.Config{
					Importer: imports, DisableUnusedImportCheck: true,
				})
				pkg.Dir = filepath.Join(goroot, "src", path)
				imports[path] = pkg.Types
				pkgs[path] = &aPackage{Package: pkg}
				prog.CreatePackage(pkg.Types, pkg.Syntax, pkg.TypesInfo, true)
				return pkg
			}
			add("internal/poll", `package poll
type FD struct{}
func (*FD) Write(s string) (int, error) { println(s); return len(s), nil }
`)
			add("syscall", `package syscall
var llgoWasmFSNeeded bool
type llgoFSValue uint32
type llgoFSConstants struct{}
func llgoCaptureFSValue(slot uint32) llgoFSValue { if llgoWasmFSNeeded { println(slot) }; return llgoFSValue(slot) }
func llgoCaptureFSConstants(fs llgoFSValue) llgoFSConstants { if llgoWasmFSNeeded { println(fs) }; return llgoFSConstants{} }
func (llgoFSConstants) intFlag(flag uint32) int { if !llgoWasmFSNeeded { return 0 }; return int(flag) }
var jsProcess = llgoCaptureFSValue(0)
var jsFS = llgoCaptureFSValue(2)
var constants = llgoCaptureFSConstants(jsFS)
var nodeDIRECTORY = -1
func init() { nodeDIRECTORY = constants.intFlag(6) }
var files = map[int]bool{0: true, 1: true, 2: true}
func Close(fd int) { delete(files, fd) }
func Getpid() int { return int(jsProcess) }
func Fstat() { println(jsFS) }
`)
			add("os", `package os
import ("internal/poll"; "syscall")
type File struct{}
func NewFile(uintptr, string) *File { syscall.Fstat(); return new(File) }
func net_newUnixFile(fd int, name string) *File { return NewFile(uintptr(fd), name) }
func WriteFile() { new(poll.FD).Write("file") }
func llgoWriteStdoutDescriptor(s string) (int, error) { println(s); return len(s), nil }
var Stdin = NewFile(0, "/dev/stdin")
var Stdout = NewFile(1, "/dev/stdout")
var Stderr = NewFile(2, "/dev/stderr")
`)
			add("fmt", `package fmt
import "os"
func Printf(s string, a ...any) (int, error) { return llgoPrintfLiteral(s) }
func llgoPrintfLiteral(s string) (int, error) { println(os.Stdout, s); return len(s), nil }
`)
			mainImport := `import ("fmt"; "os"; "syscall")`
			if tc.importNet {
				add("net", `package net
func Touch() {}
`)
				mainImport = `import ("fmt"; "net"; "os"; "syscall")`
			}
			entry := add("main", "package main\n"+mainImport+"\nfunc main() {"+tc.body+"}")
			entry.Dir = filepath.Join(goroot, "app")
			prog.Build()
			backend := llssa.NewProgram(&llssa.Target{GOOS: "js", GOARCH: "wasm"})
			defer backend.Dispose()
			backend.SetLinkname("os.net_newUnixFile", "net.newUnixFile")
			if tc.extraLinkname != "" {
				backend.SetLinkname("main.customNewUnixFile", tc.extraLinkname)
			}
			ctx := &context{
				prog: backend, progSSA: prog, initial: []*packages.Package{entry}, pkgByID: pkgs,
				wasmClosedProgram: true,
				crossCompile: crosscompile.Export{
					WasmProvider: crosscompile.WasmProviderEmscripten,
					WasmProfile:  crosscompile.WasmProfileJ32,
				},
				buildConf: &Config{
					Mode: ModeBuild, BuildMode: BuildModeExe, Goos: "js", Goarch: "wasm", WasmOpt: WasmOptSize,
					LTO: lto.Full, OptLevel: optlevel.Oz, DeadcodeDrop: true, DisableGoGlobalDCE: true, Verbose: true,
				},
			}
			if err := recordPackageSSAInstructions(ctx); err != nil {
				t.Fatal(err)
			}
			if ctx.stdout == nil {
				t.Fatal("missing Emscripten stdout plan")
			}
			configureOptionalInitializers(ctx, goroot, &linkPruningInputs{})
			wantSelected := tc.wantDescriptor
			if (ctx.stdout.selected == ctx.stdout.descriptor) != wantSelected {
				t.Fatalf("selected descriptor = %v, want %v", ctx.stdout.selected == ctx.stdout.descriptor, wantSelected)
			}
			gotOmitFS := slices.Contains(ctx.initializerGuardsOff, wasmFSNeededGuard)
			if gotOmitFS != tc.wantOmitFS || ctx.emscriptenOmitBrowserFS != tc.wantOmitFS {
				t.Fatalf("omit FS guard=%v ctx=%v, want %v (guards=%v)", gotOmitFS, ctx.emscriptenOmitBrowserFS, tc.wantOmitFS, ctx.initializerGuardsOff)
			}
		})
	}
}

func TestOptionalInitializersEmscriptenSyscallFSEdgeCases(t *testing.T) {
	noRoot := func(string) bool { return false }
	if emscriptenStdoutUnobserved(nil, nil, nil, false, noRoot) {
		t.Fatal("nil program should not prove unobserved stdout")
	}

	buildProg := func(syscallSrc string, extraPkgs map[string]string) (*ssa.Program, *ssa.Package, []*ssa.Function) {
		t.Helper()
		prog := ssa.NewProgram(token.NewFileSet(), ssa.SanityCheckFunctions|ssa.GlobalDebug)
		imports := make(codecInitTestImporter)
		add := func(path, src string) *ssa.Package {
			pkg := checkFormatTestPackage(t, prog.Fset, path, src, types.Config{
				Importer: imports, DisableUnusedImportCheck: true,
			})
			imports[path] = pkg.Types
			return prog.CreatePackage(pkg.Types, pkg.Syntax, pkg.TypesInfo, true)
		}
		var sysPkg *ssa.Package
		if syscallSrc != "" {
			sysPkg = add("syscall", syscallSrc)
		}
		for path, src := range extraPkgs {
			add(path, src)
		}
		mainPkg := add("main", `package main
func value() int { return 1 }
func main() {
	v := value()
	println(v)
}
`)
		prog.Build()
		return prog, sysPkg, []*ssa.Function{mainPkg.Func("init"), mainPkg.Func("main")}
	}

	// Missing syscall package and missing files global.
	progNoSys, _, rootsNoSys := buildProg("", nil)
	if emscriptenStdoutUnobserved(progNoSys, rootsNoSys, nil, false, noRoot) {
		t.Fatal("missing syscall package should fail")
	}
	progNoFiles, sysNoGuard, rootsNoFiles := buildProg(`package syscall
var other int
`, nil)
	if emscriptenStdoutUnobserved(progNoFiles, rootsNoFiles, nil, false, noRoot) {
		t.Fatal("missing syscall.files should fail")
	}
	if emscriptenStdoutUnobserved(progNoFiles, rootsNoFiles, nil, false, func(s string) bool { return s == "syscall.files" }) {
		t.Fatal("symbol-rooted syscall.files should fail")
	}

	backend := llssa.NewProgram(&llssa.Target{GOOS: "js", GOARCH: "wasm"})
	defer backend.Dispose()
	ctx := &context{prog: backend, progSSA: progNoFiles, buildConf: &Config{}}
	if configureEmscriptenSyscallFS(ctx, sysNoGuard, rootsNoFiles, nil, nil, nil, noRoot) {
		t.Fatal("missing llgoWasmFSNeeded should not omit FS")
	}

	// Guard exists but no watched globals exist.
	progNoWatched, sysNoWatched, rootsNoWatched := buildProg(`package syscall
var llgoWasmFSNeeded bool
`, nil)
	ctx.progSSA = progNoWatched
	if configureEmscriptenSyscallFS(ctx, sysNoWatched, rootsNoWatched, nil, nil, nil, noRoot) {
		t.Fatal("missing watched globals should not omit FS")
	}

	// Full syscall fixture with DebugRef (GlobalDebug) and directory init edge cases.
	const fullSyscall = `package syscall
var llgoWasmFSNeeded bool
type llgoFSConstants struct{}
func (llgoFSConstants) intFlag(flag uint32) int { return int(flag) }
func (llgoFSConstants) otherFlag(flag uint32) int { return int(flag) }
var constants = llgoFSConstants{}
var jsFS int
var nodeDIRECTORY = -1
var files = map[int]bool{1: true}
func init() { nodeDIRECTORY = constants.intFlag(6) }
`
	progFull, sysFull, rootsFull := buildProg(fullSyscall, map[string]string{
		"os": `package os
func net_newUnixFile(fd int, name string) int { return fd }
`,
	})
	ctx.progSSA = progFull
	if emscriptenStdoutUnobserved(progFull, nil, nil, false, noRoot) {
		t.Fatal("missing entry roots should not prove unobserved stdout")
	}
	if configureEmscriptenSyscallFS(ctx, sysFull, nil, nil, nil, nil, noRoot) {
		t.Fatal("missing entry roots should not omit FS snapshot")
	}
	if !emscriptenStdoutUnobserved(progFull, rootsFull, nil, false, noRoot) {
		t.Fatal("unobserved syscall.files under GlobalDebug should succeed")
	}
	for _, rooted := range []string{wasmFSNeededGuard, "syscall.jsFS", "syscall.init#1"} {
		if configureEmscriptenSyscallFS(ctx, sysFull, rootsFull, nil, nil, nil, func(s string) bool { return s == rooted }) {
			t.Fatalf("symbol root %q should retain FS snapshot", rooted)
		}
	}
	if configureEmscriptenSyscallFS(ctx, sysFull, rootsFull, nil, nil, map[string]bool{"syscall": true}, noRoot) {
		t.Fatal("blank import of syscall should retain FS snapshot")
	}
	if !configureEmscriptenSyscallFS(ctx, sysFull, rootsFull, nil, nil, nil, noRoot) {
		t.Fatal("unobserved FS snapshot under GlobalDebug should be omitted")
	}

	// filterUnreferencedNetNewUnixFile edge cases.
	osNewUnix := progFull.ImportedPackage("os").Func("net_newUnixFile")
	withUnixRoot := append(slices.Clone(rootsFull), osNewUnix)
	if got := filterUnreferencedNetNewUnixFile(ctx, withUnixRoot, nil); len(got) != len(withUnixRoot) {
		t.Fatal("missing linkname for os.net_newUnixFile should keep root")
	}
	backend.SetLinkname("os.net_newUnixFile", "net.newUnixFile")
	if got := filterUnreferencedNetNewUnixFile(ctx, withUnixRoot, []string{"os.net_newUnixFile"}); len(got) != len(withUnixRoot) {
		t.Fatal("assembly reference to os.net_newUnixFile should keep root")
	}
	backend.SetLinkname("main.alias", "os.net_newUnixFile")
	if got := filterUnreferencedNetNewUnixFile(ctx, withUnixRoot, nil); len(got) != len(withUnixRoot) {
		t.Fatal("external linkname targeting os.net_newUnixFile should keep root")
	}

	// emscriptenFSDirectoryInit / isEmscriptenFSDirectoryInit rejection branches.
	if emscriptenFSDirectoryInit(sysFull, nil, nil) != nil {
		t.Fatal("nil globals should return nil directory init")
	}
	const multiInitSyscall = `package syscall
type llgoFSConstants struct{}
func (llgoFSConstants) intFlag(flag uint32) int { return int(flag) }
func (llgoFSConstants) otherFlag(flag uint32) int { return int(flag) }
var constants = llgoFSConstants{}
var otherConst = llgoFSConstants{}
var nodeDIRECTORY = -1
var otherDir = -1
func init() { if nodeDIRECTORY < 0 { nodeDIRECTORY = 1 } }
func init() { nodeDIRECTORY = otherConst.intFlag(1) }
func init() { nodeDIRECTORY = constants.otherFlag(1) }
func init() { otherDir = constants.intFlag(1) }
func init() { nodeDIRECTORY = constants.intFlag(1) + 1 }
func init() { nodeDIRECTORY = constants.intFlag(6) }
func init() { nodeDIRECTORY = constants.intFlag(7) }
`
	_, sysMulti, _ := buildProg(multiInitSyscall, nil)
	cg := sysMulti.Members["constants"].(*ssa.Global)
	ng := sysMulti.Members["nodeDIRECTORY"].(*ssa.Global)
	if got := emscriptenFSDirectoryInit(sysMulti, cg, ng); got != nil {
		t.Fatalf("ambiguous directory init should return nil, got %v", got)
	}
}

func TestInitializerGuardOverrides(t *testing.T) {
	for _, guards := range sourceInitializerGuards {
		for _, guard := range guards {
			if err := verifyInitializerGuardOverrides([]string{guard}, map[string]none{guard: {}}); err != nil {
				t.Error(err)
			}
			if err := verifyInitializerGuardOverrides([]string{guard}, nil); err == nil {
				t.Errorf("accepted initializer guard %s without a package definition", guard)
			}
		}
	}
}
