package build

import (
	"bytes"
	"github.com/xgo-dev/llgo/types"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/cmd/compiler/build/fmtspecialize"
	buildenv "github.com/xgo-dev/llgo/cmd/compiler/buildenv"
	"github.com/xgo-dev/llgo/cmd/compiler/cl"
	"github.com/xgo-dev/llgo/cmd/compiler/crosscompile"
	"github.com/xgo-dev/llgo/cmd/compiler/llvmgen"
	"github.com/xgo-dev/llgo/cmd/compiler/lto"
	"github.com/xgo-dev/llgo/cmd/compiler/optlevel"
	"github.com/xgo-dev/llgo/cmd/compiler/packages"
	"github.com/xgo-dev/llgo/ssa"
)

func TestHostedValueFormatSupport(t *testing.T) {
	native := Config{
		Mode: ModeBuild, BuildMode: BuildModeExe, Goos: "darwin", Goarch: "arm64",
		LTO: lto.Full, OptLevel: optlevel.Oz, DisableGoGlobalDCE: true, DeadcodeDrop: true,
	}
	for _, tc := range []struct {
		name   string
		change func(*Config, *crosscompile.Export)
		want   bool
	}{
		{name: "darwin arm64", want: true},
		{name: "linux amd64", want: true, change: func(c *Config, _ *crosscompile.Export) { c.Goos, c.Goarch = "linux", "amd64" }},
		{name: "linux arm64", want: true, change: func(c *Config, _ *crosscompile.Export) { c.Goos = "linux" }},
		{name: "disabled specialization", change: func(c *Config, _ *crosscompile.Export) { c.disableSizeSpecialization = true }},
		{name: "shared library", change: func(c *Config, _ *crosscompile.Export) { c.BuildMode = BuildModeCShared }},
		{name: "ordinary build", change: func(c *Config, _ *crosscompile.Export) { c.DeadcodeDrop = false }},
		{name: "thin LTO", change: func(c *Config, _ *crosscompile.Export) { c.LTO = lto.Thin }},
		{name: "extra link files", change: func(_ *Config, x *crosscompile.Export) { x.ExtraFiles = []string{"bridge.o"} }},
		{name: "emscripten wasm32", want: true, change: func(c *Config, x *crosscompile.Export) {
			c.Goos, c.Goarch, c.WasmOpt = "js", "wasm", WasmOptSize
			x.WasmProfile, x.WasmProvider = crosscompile.WasmProfileJ32, crosscompile.WasmProviderEmscripten
		}},
		{name: "emscripten memory64", want: true, change: func(c *Config, x *crosscompile.Export) {
			c.Goos, c.Goarch, c.WasmOpt = "js", "wasm", WasmOptSize
			x.WasmProfile, x.WasmProvider = crosscompile.WasmProfileJ64, crosscompile.WasmProviderEmscripten
		}},
		{name: "raw js wasm", change: func(c *Config, x *crosscompile.Export) {
			c.Goos, c.Goarch, c.WasmOpt = "js", "wasm", WasmOptSize
			x.WasmProfile = crosscompile.WasmProfileJ32
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conf, target := native, crosscompile.Export{}
			if tc.change != nil {
				tc.change(&conf, &target)
			}
			if got := hostedValueFormatSupport(&conf, target, cl.Options{}); got != (tc.want && buildenv.Dev) {
				t.Fatalf("hosted formatter enabled = %v", got)
			}
		})
	}
}

func TestNativeFormatImports(t *testing.T) {
	root := t.TempDir()
	for _, tc := range []struct {
		name, pkg, lib, symbol, flag string
		replaced                     bool
		want                         bool
	}{
		{name: "Darwin runtime", pkg: "runtime", lib: "/usr/lib/libSystem.B.dylib", symbol: "libc_write", want: true},
		{name: "Darwin syscall alias", pkg: "syscall", symbol: "libc_write", want: true},
		{name: "resolver", pkg: "internal/syscall/unix", lib: "/usr/lib/libresolv.9.dylib", symbol: "libresolv_res_init", flag: "-lresolv", want: true},
		{name: "unexpected flag", pkg: "syscall", lib: "/usr/lib/libSystem.B.dylib", symbol: "libc_write", flag: "-ldylib"},
		{name: "unexpected import", pkg: "syscall", lib: "/opt/vendor/libfoo.dylib", symbol: "libc_write"},
		{name: "user package", pkg: "user", lib: "/usr/lib/libSystem.B.dylib", symbol: "libc_write"},
		{name: "source overlay", pkg: "runtime", lib: "/usr/lib/libSystem.B.dylib", symbol: "libc_write", replaced: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(root, "src", tc.pkg)
			path := filepath.Join(dir, "sys.go")
			pkg := &packages.Package{PkgPath: tc.pkg, Dir: dir, GoFiles: []string{path}}
			ctx := &context{buildConf: &Config{Goos: "darwin"}}
			if tc.replaced {
				ctx.buildConf.SourceOverlay = map[string]SourceOverlayFile{path: {}}
			}
			var flags []string
			if tc.flag != "" {
				flags = []string{tc.flag}
			}
			imports := []cgoImportDynamicDecl{{local: tc.symbol, library: tc.lib}}
			if got := allowsNativeFormatImports(ctx, &linkPruningInputs{goroot: root, nativeFormat: true}, pkg, flags, imports); got != tc.want {
				t.Fatalf("allowsNativeFormatImports = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestClosedLinkExportRoots(t *testing.T) {
	for _, tc := range []struct {
		name, declarations    string
		trusted, root, opaque bool
	}{
		{name: "exported function", declarations: "//export foreignMain\nfunc Entry() {}", root: true},
		{name: "exported method", declarations: "type T int\n//export foreignMain\nfunc (T) Entry() {}", opaque: true},
		{name: "trusted link", declarations: "//llgo:link C.entry\nfunc Entry() {}", trusted: true},
		{name: "foreign link", declarations: "//llgo:link C.entry\nfunc Entry() {}", opaque: true},
		{name: "wasm export", declarations: "//go:wasmexport entry\nfunc Entry() {}", opaque: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prog := ssa.NewProgram(token.NewFileSet(), ssa.SanityCheckFunctions)
			pkg := checkFormatTestPackage(t, prog.Fset, "dep", "package dep\n"+tc.declarations+"\n", types.Config{})
			goroot := t.TempDir()
			if tc.trusted {
				pkg.Dir = filepath.Join(goroot, "src", pkg.PkgPath)
			}
			dep := prog.CreatePackage(pkg.Types, pkg.Syntax, pkg.TypesInfo, true)
			prog.Build()
			roots, opaque := formatExportRoots(prog, nil, pkg, goroot)
			if opaque != tc.opaque || (len(roots) != 0) != tc.root || tc.root && (len(roots) != 1 || roots[0] != dep.Func("Entry")) {
				t.Fatalf("roots=%v opaque=%v", roots, opaque)
			}
			if tc.root {
				// Other linker inputs may contain external symbols without a Go package.
				got := fmtspecialize.AppendSymbolRoots(prog, nil, []string{"C.external", "bare", "dep.Entry", "dep.absent"})
				if len(got) != 1 || got[0] != roots[0] {
					t.Fatalf("assembly roots=%v", got)
				}
			}
		})
	}
}

func TestClosedLinkDarwinSourceOverlay(t *testing.T) {
	root, patches := t.TempDir(), t.TempDir()
	dir := filepath.Join(root, "src", "os")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "executable_darwin.go")
	source := []byte("package os\nvar initCwd, initCwdErr = Getwd()\n")
	if err := os.WriteFile(path, source, 0644); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, goos string
		tags       []string
		base       map[string][]byte
		rewrite    bool
	}{
		{"release", "darwin", []string{"llgo.size.native"}, nil, true},
		{"other overlay", "darwin", []string{"llgo.size.native"}, map[string][]byte{"keep.go": []byte("package keep")}, true},
		{"source replaced", "darwin", []string{"llgo.size.native"}, map[string][]byte{path: []byte("package replacement")}, false},
		{"other OS", "linux", []string{"llgo.size.native"}, nil, false},
		{"regular build", "darwin", nil, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, _, err := buildSourcePatchOverlayForGOROOT(tc.base, patches, root, sourcePatchBuildContext{goos: tc.goos, targetTags: tc.tags})
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(out[path]), darwinExecutableCwdInitializer) != tc.rewrite {
				t.Fatalf("overlay: %s", out[path])
			}
			for name, data := range tc.base {
				if !bytes.Equal(out[name], data) {
					t.Fatalf("input overlay %s was overwritten", name)
				}
			}
			if tc.rewrite && tc.base[path] != nil {
				t.Fatal("mutated the input overlay")
			}
		})
	}
}

func TestClosedLinkPruningBoundaries(t *testing.T) {
	if !buildenv.Dev {
		t.Skip("closed-link pruning requires DCE")
	}
	t.Setenv("CCFLAGS", "")
	t.Setenv("LDFLAGS", "")
	for _, tc := range []struct {
		name, target                         string
		foreignObject, altExport, opaqueAsm  bool
		change                               func(*context)
		wantInputs, wantNative, wantEmbedded bool
	}{
		{name: "closed native", wantInputs: true, wantNative: true},
		{name: "foreign object", foreignObject: true},
		{name: "command CCFLAGS response file", change: func(c *context) {
			c.commands.environ = []string{"CCFLAGS=-Wl,@imports.rsp"}
		}},
		{name: "driver prefix with object", change: func(c *context) {
			c.crossCompile.CXXArgs = []string{"foreign.o"}
		}},
		{name: "explicit linker flag", change: func(c *context) {
			c.buildConf.LinkOptions.ExternalLinkerFlags = "-Wl,-u,main.value"
		}},
		{name: "alternate source exports an entry", altExport: true, wantInputs: true},
		{name: "closed firmware", target: "esp32c3-basic", wantInputs: true, wantEmbedded: true},
		{name: "unmodeled firmware assembly", target: "esp32c3-basic", opaqueAsm: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			goroot := t.TempDir()
			prog := ssa.NewProgram(token.NewFileSet(), ssa.SanityCheckFunctions)
			pkg := checkFormatTestPackage(t, prog.Fset, "main", "package main;func main() {}", types.Config{})
			pkg.Dir = t.TempDir()
			prog.CreatePackage(pkg.Types, pkg.Syntax, pkg.TypesInfo, true)
			entry := &aPackage{Package: pkg}
			if tc.foreignObject {
				pkg.OtherFiles = []string{filepath.Join(pkg.Dir, "foreign.o")}
			}
			if tc.altExport {
				alt := checkFormatTestPackage(t, prog.Fset, "alt", "package alt\n//go:wasmexport start\nfunc Start() {}", types.Config{})
				alt.Dir = t.TempDir()
				prog.CreatePackage(alt.Types, alt.Syntax, alt.TypesInfo, true)
				entry.AltPkg = &packages.Cached{Package: alt, Types: alt.Types, Syntax: alt.Syntax}
			}
			prog.Build()
			conf := &Config{Mode: ModeBuild, BuildMode: BuildModeExe, Goos: "linux", Goarch: "amd64",
				LTO: lto.Full, OptLevel: optlevel.Oz, DeadcodeDrop: true, DisableGoGlobalDCE: true, Verbose: true, Target: tc.target}
			if tc.target != "" {
				conf.Goarch = "riscv32"
			}
			backend := llvmgen.NewProgram(&llvmgen.Target{GOOS: conf.Goos, GOARCH: conf.Goarch})
			defer backend.Dispose()
			ctx := &context{progSSA: prog, prog: backend, buildConf: conf, initial: []*packages.Package{pkg}, pkgByID: map[string]*aPackage{"main": entry}}
			if tc.change != nil {
				tc.change(ctx)
			}
			inputs := ctx.sizePruningInputs(goroot, false)
			if tc.opaqueAsm {
				inputs.opaqueAsmPkg = "main"
			}
			got := configureFormattingAndInits(ctx, goroot, inputs)
			if (got != nil) != tc.wantInputs || ctx.nativeClosedProgram != tc.wantNative || ctx.embeddedClosedProgram != tc.wantEmbedded {
				t.Fatalf("inputs=%v native=%t embedded=%t", got, ctx.nativeClosedProgram, ctx.embeddedClosedProgram)
			}
		})
	}
}

func TestClosedLinkNativeObjectInputs(t *testing.T) {
	if !buildenv.Dev || (runtime.GOOS != "linux" || runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64") &&
		(runtime.GOOS != "darwin" || runtime.GOARCH != "arm64") {
		t.Skip("requires a hosted native size build")
	}
	dir := t.TempDir()
	probe := filepath.Join(dir, "probe.c")
	object := filepath.Join(dir, "probe.o")
	source := filepath.Join(dir, "main.go")
	if err := os.WriteFile(probe, []byte(`#include <stdio.h>
#include <stdlib.h>
#ifdef __APPLE__
extern void *go_stdout __asm__("_os.Stdout");
#else
extern void *go_stdout __asm__("os.Stdout");
#endif
__attribute__((destructor)) static void check_stdout(void) {
    if (go_stdout == NULL) _Exit(77);
    puts("native stdout initialized");
}
`), 0600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("clang", "-c", probe, "-o", object).CombinedOutput(); err != nil {
		t.Fatalf("compile native observer: %v\n%s", err, out)
	}
	if err := os.WriteFile(source, []byte(`package main
import "os"
func main() { if len(os.Args) == 0 { panic("argv missing") } }
`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CCFLAGS", "")
	t.Setenv("LDFLAGS", "")
	for _, name := range []string{"CCFLAGS", "LDFLAGS"} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(name, "-Wl,"+object)
			conf := NewDefaultConf(ModeBuild)
			conf.OutFile = filepath.Join(dir, "app-"+name)
			conf.OptLevel, conf.LTO = optlevel.Oz, lto.Full
			conf.DeadcodeDrop, conf.DisableGoGlobalDCE = true, true
			conf.DebugArtifactMode, conf.LinkOptions.DWARF = DebugArtifactNone, DWARFOmit
			if _, err := Do([]string{source}, conf); err != nil {
				t.Fatal(err)
			}
			if out := runPCLNIntegrationBinary(t, conf.OutFile); out != "native stdout initialized\n" {
				t.Fatalf("native observer output: %q", out)
			}
		})
	}
}

func TestClosedLinkNativeInitializerObservers(t *testing.T) {
	if !buildenv.Dev || (runtime.GOOS != "linux" || runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64") &&
		(runtime.GOOS != "darwin" || runtime.GOARCH != "arm64") {
		t.Skip("requires a hosted native size build")
	}
	for _, tc := range []struct {
		name, program, output string
	}{
		{name: "TLS init PHI", output: "TLS 1.3\n", program: `package main
import "crypto/tls"
func main() { println(tls.VersionName(tls.VersionTLS13)) }
`},
		{name: "finalizer", output: "finalizer sees stdout true\n", program: `package main
import ("os"; "runtime"; "time")
type marker struct { pad [257]byte }
var finished = make(chan bool, 16)
func observe(p *marker) {
	if p.pad[0] != 19 { panic("corrupt finalizer payload") }
	finished <- os.Stdout != nil
}
//go:noinline
func install() {
	p := new(marker)
	p.pad[0] = 19
	runtime.SetFinalizer(p, observe)
}
func main() {
	for i := 0; i < 8; i++ { install() }
	deadline := time.Now().Add(3*time.Second)
	for time.Now().Before(deadline) {
		runtime.GC()
		runtime.Gosched()
		select {
		case ok := <-finished:
			println("finalizer sees stdout", ok)
			return
		default:
		}
	}
	panic("finalizer did not run")
}
`},
		{name: "errors linkname", output: "error descriptor initialized\n", program: `package main
import ("errors"; "unsafe")
//go:linkname descriptor errors.errorType
var descriptor [2]unsafe.Pointer
func main() {
	if errors.New("live") == nil || descriptor[0] == nil || descriptor[1] == nil {
		panic("error descriptor is uninitialized")
	}
	println("error descriptor initialized")
}
`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			source := filepath.Join(dir, "main.go")
			if err := os.WriteFile(source, []byte(tc.program), 0600); err != nil {
				t.Fatal(err)
			}
			conf := NewDefaultConf(ModeBuild)
			conf.OutFile = filepath.Join(dir, "app")
			conf.OptLevel, conf.LTO = optlevel.Oz, lto.Full
			conf.DeadcodeDrop, conf.DisableGoGlobalDCE = true, true
			conf.DebugArtifactMode, conf.LinkOptions.DWARF = DebugArtifactNone, DWARFOmit
			if _, err := Do([]string{source}, conf); err != nil {
				t.Fatal(err)
			}
			if out := runPCLNIntegrationBinary(t, conf.OutFile); out != tc.output {
				t.Fatalf("observer output = %q, want %q", out, tc.output)
			}
		})
	}
}
