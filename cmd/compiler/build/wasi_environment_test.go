package build

import (
	"github.com/xgo-dev/llgo/types"
	"go/token"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/callgraph/rta"
	"github.com/xgo-dev/llgo/cmd/compiler/env"
	"github.com/xgo-dev/llgo/cmd/compiler/llvmgen"
	"github.com/xgo-dev/llgo/ssa"
)

func TestOptionalInitializersWASIEnvironmentSnapshot(t *testing.T) {
	const source = `package syscall
var llgoMutableEnvironment, llgoEnvironmentNeeded, llgoWASIPathStateNeeded bool
var envs = llgoLoadIndexedEnvironment()
var llgoEnvironmentSlots []uint32
var copyenv = llgoEnvironmentCopier()
var cwd string
var preopens []string
func llgoLoadEnvironment() []string { return nil }
func llgoLoadIndexedEnvironment() []string {
	entries := llgoLoadEnvironment()
	llgoEnvironmentSlots = []uint32{1}
	return entries
}
func llgoEnvironmentCopier() func() {
	if llgoEnvironmentNeeded && llgoMutableEnvironment { return llgoCopyEnvironmentIndex }
	return nil
}
func llgoCopyEnvironmentIndex() { println(len(envs)) }
func init() { if llgoWASIPathStateNeeded { cwd = Getenv("PWD") } }
func Getenv(key string) string { return envs[0] }
func Getwd() string { return cwd }
func Setenv() { envs = nil }
func Environ() []string { return envs }
func Write() {}
`
	for _, tc := range []struct {
		name, body, symbol, extra string
		wantDrop, mayReflect      bool
	}{
		{name: "unused", body: "syscall.Write()", wantDrop: true},
		{name: "getter", body: `println(syscall.Getenv("KEY"))`},
		{name: "setter", body: "syscall.Setenv()"},
		{name: "enumeration", body: "println(len(syscall.Environ()))"},
		{name: "startup getter", body: "syscall.Write()", extra: `func init() { println(Getenv("PWD")) }`},
		{name: "cwd", body: "println(syscall.Getwd())"},
		{name: "finalizer reads environment", body: `runtime.SetFinalizer(new(int), func(*int) { println(syscall.Getenv("KEY")) })`},
		{name: "finalizer reads path", body: `runtime.SetFinalizer(new(int), func(*int) { println(syscall.Getwd()) })`},
		{name: "finalizer without a reader", body: `runtime.SetFinalizer(new(int), func(*int) {})`, wantDrop: true},
		{name: "opaque finalizer", body: `runtime.SetFinalizer(new(int), callback)`},
		{name: "assembly observer", body: "syscall.Write()", symbol: "syscall.envs"},
		{name: "index observer", body: "syscall.Write()", symbol: "syscall.llgoEnvironmentSlots"},
		{name: "linked getter", body: "syscall.Write()", symbol: "syscall.Getenv"},
		{name: "initializer root", body: "syscall.Write()", symbol: "syscall.llgoLoadEnvironment"},
		{name: "possible reflection", body: "syscall.Write()", mayReflect: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prog := ssa.NewProgram(token.NewFileSet(), ssa.SanityCheckFunctions|ssa.GlobalDebug)
			p := buildFormatTestPackage(t, prog, "syscall", source+tc.extra, nil)
			runtimePkg := buildFormatTestPackage(t, prog, "runtime", "package runtime\nfunc SetFinalizer(any, any) {}", nil)
			imports := codecInitTestImporter{"runtime": runtimePkg.Pkg, "syscall": p.Pkg}
			main := checkFormatTestPackage(t, prog.Fset, "main", `package main
import ("runtime"; "syscall")
var callback = func(*int) {}
func main() {`+tc.body+`}
`, types.Config{Importer: imports, DisableUnusedImportCheck: true})
			entry := prog.CreatePackage(main.Types, main.Syntax, main.TypesInfo, true)
			prog.Build()
			backend := llvmgen.NewProgram(&llvmgen.Target{GOOS: "wasip1", GOARCH: "wasm", WasmReflectBridges: tc.mayReflect})
			defer backend.Dispose()
			ctx := &context{prog: backend, buildConf: &Config{Verbose: true}}
			roots := []*ssa.Function{entry.Func("init"), entry.Func("main")}
			configureWASISyscallState(ctx, p, roots, nil, func(name string) bool { return name == tc.symbol })
			if got := slices.Contains(ctx.initializerGuardsOff, wasiEnvironmentNeededGuard); got != tc.wantDrop {
				t.Fatalf("snapshot omitted = %v, want %v", got, tc.wantDrop)
			}
		})
	}
}

func TestOptionalInitializersWASIEnvironment(t *testing.T) {
	for _, tc := range []struct {
		name, body, symbol string
		want               bool
	}{
		{name: "lookup", body: `syscall.Getenv("key")`, want: true},
		{name: "unused", body: `println(1)`},
		{name: "set", body: `syscall.Getenv("key"); syscall.Setenv("key", "value")`},
		{name: "unset", body: `syscall.Getenv("key"); syscall.Unsetenv("key")`},
		{name: "clear", body: `syscall.Getenv("key"); syscall.Clearenv()`},
		{name: "enumerate", body: `syscall.Getenv("key"); syscall.Environ()`},
		{name: "assembly observation", body: `syscall.Getenv("key")`, symbol: "syscall.envs"},
		{name: "linked writer", body: `syscall.Getenv("key")`, symbol: "syscall.Setenv"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prog := ssa.NewProgram(token.NewFileSet(), ssa.SanityCheckFunctions)
			p := buildFormatTestPackage(t, prog, "syscall", `package syscall
var llgoMutableEnvironment bool
func Getenv(string) (string, bool) { return "", false }
func Setenv(string, string) error { return nil }
func Unsetenv(string) error { return nil }
func Clearenv() {}
func Environ() []string { return nil }
`, nil)
			entry := buildFormatTestPackage(t, prog, "main", `package main
import "syscall"
var _ = syscall.Getenv
func main() {`+tc.body+`}`, p.Pkg)
			prog.Build()
			ctx := &context{buildConf: &Config{Verbose: true}}
			result := rta.Analyze([]*ssa.Function{entry.Func("main")}, false)
			configureReadOnlyEnvironment(ctx, environmentSyscallPackage(prog), result, func(name string) bool { return name == tc.symbol })
			got := len(ctx.initializerGuardsOff) == 1 && ctx.initializerGuardsOff[0] == mutableEnvironmentGuard
			if got != tc.want {
				t.Fatalf("specialized = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestOptionalInitializersWASIEnvironmentSource(t *testing.T) {
	srcDir := filepath.Join(runtime.GOROOT(), "src", "syscall")
	name := filepath.Join(srcDir, "env_unix.go")
	source, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	updated := string(rewriteEnvironmentLookup(source))
	for _, fragment := range []string{"llgoLoadIndexedEnvironment()", "return llgoGetenvIndexed(key)", "func llgoGetenvWithLock(", "envLock.RLock()", "defer envLock.RUnlock()"} {
		if !strings.Contains(updated, fragment) {
			t.Fatalf("rewritten Getenv missing %q", fragment)
		}
	}
	if strings.Contains(string(source), "var copyenv = sync.OnceFunc(func() {") {
		for _, fragment := range []string{
			"var copyenv = llgoEnvironmentCopier()",
			"if !llgoEnvironmentNeeded || !llgoMutableEnvironment",
			"return sync.OnceFunc(llgoCopyEnvironmentIndex)",
			"func llgoGetenvWithLock(key string) (value string, found bool) {\n\tcopyenv()",
		} {
			if !strings.Contains(updated, fragment) {
				t.Fatalf("rewritten OnceFunc environment missing %q", fragment)
			}
		}
		for _, replacement := range []string{"existingCopier", "anotherOnce(func() {})", "sync.OnceFunc(copyEnvironment)"} {
			input := strings.Replace(string(source), "var copyenv = sync.OnceFunc(func() {", "var copyenv = "+replacement+"\n\nvar unrelated = sync.OnceFunc(func() {", 1)
			patched := string(rewriteEnvironmentLookup([]byte(input)))
			if !strings.Contains(patched, "return llgoGetenvWithoutLock(key)") || strings.Contains(patched, "llgoEnvironmentCopier") {
				t.Errorf("unexpected initializer rewrite with %s", replacement)
			}
		}
		input := strings.Replace(string(source), "func Getenv(key string) (value string, found bool) {\n\tcopyenv()",
			"func Getenv(key string) (value string, found bool) {\n\tif len(key) == 0 { return \"\", false }\n\tcopyenv()", 1)
		if patched := string(rewriteEnvironmentLookup([]byte(input))); !strings.Contains(patched, "return llgoGetenvWithoutLock(key)") || strings.Contains(patched, "llgoEnvironmentCopier") {
			t.Fatal("moved the environment initialization past a different Getenv entry")
		}
	}
	if strings.Contains(string(source), "envOnce.Do(copyenv)") &&
		!strings.Contains(updated, "func llgoGetenvWithLock(key string) (value string, found bool) {\n\tenvOnce.Do(copyenv)") {
		t.Fatal("legacy locked Getenv lost its lazy initialization")
	}
	for _, unsupported := range []string{"other package", "map[string]string", "differentLock.RLock"} {
		input := "package invalid"
		switch unsupported {
		case "map[string]string":
			input = strings.Replace(string(source), "map[string]int", unsupported, 1)
		case "differentLock.RLock":
			input = strings.Replace(string(source), "envLock.RLock", unsupported, 1)
		}
		if rewriteEnvironmentLookup([]byte(input)) != nil {
			t.Errorf("rewrote unsupported environment source %q", unsupported)
		}
	}
	pathSource := filepath.Join(srcDir, "fs_wasip1.go")
	for _, tc := range []struct {
		name, goos, goarch, tag string
		base                    map[string][]byte
		want                    bool
	}{
		{name: "WASI size profile", goos: "wasip1", goarch: "wasm", tag: "llgo.size.wasi", want: true},
		{name: "macOS size profile", goos: "darwin", goarch: "arm64", tag: "llgo.size.native", want: true},
		{name: "Linux size profile", goos: "linux", goarch: "amd64", tag: "llgo.size.native", want: true},
		{name: "native ordinary profile", goos: "linux", goarch: "amd64"},
		{name: "WASI user overlay", goos: "wasip1", goarch: "wasm", tag: "llgo.size.wasi", base: map[string][]byte{
			name: source, pathSource: []byte("package syscall\n"),
		}},
		{name: "native user overlay", goos: "darwin", goarch: "arm64", tag: "llgo.size.native", base: map[string][]byte{name: source}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tags := []string{"llgo"}
			if tc.tag != "" {
				tags = append(tags, tc.tag)
			}
			var readStderr func() string
			if len(tc.base) != 0 {
				readStderr = captureStderr(t)
			}
			_, overlay, _, err := applySourcePatchForPkg(tc.base, nil, env.LLGoRuntimeDir(), runtime.GOROOT(), "syscall", sourcePatchBuildContext{
				goos: tc.goos, goarch: tc.goarch, goversion: runtime.Version(), targetTags: tags, verbose: readStderr != nil,
			})
			if err != nil {
				t.Fatal(err)
			}
			_, installed := overlay[filepath.Join(srcDir, "z_llgo_patch_"+environmentSizePatch)]
			if installed != tc.want || strings.Contains(string(overlay[name]), "func llgoGetenvWithLock(") != tc.want {
				t.Fatalf("environment patch installed = %v, want %v", installed, tc.want)
			}
			if readStderr != nil {
				output := readStderr()
				for file, contents := range tc.base {
					if updated, ok := overlay[file]; ok && string(updated) != string(contents) {
						t.Fatalf("rewrote user overlay %s", file)
					}
				}
				if !strings.Contains(output, "retain standard environment initialization") {
					t.Fatalf("overlaid environment source should be retained: %s", output)
				}
				if tc.goos == "wasip1" && !strings.Contains(output, "retain WASI path state") {
					t.Fatalf("overlaid path source should be retained: %s", output)
				}
			}
		})
	}
}

func TestOptionalInitializersWASIEnvironmentLegacySource(t *testing.T) {
	const source = `package syscall
import "sync"
var envs []string = runtime_envs()
var env map[string]int
var envOnce sync.Once
var envLock sync.RWMutex
func copyenv() {}
func Getenv(key string) (string, bool) {
	envOnce.Do(copyenv)
	envLock.RLock()
	defer envLock.RUnlock()
	return "", false
}`
	indexed := string(rewriteEnvironmentLookup([]byte(source)))
	if !strings.Contains(indexed, "envs []string = llgoLoadIndexedEnvironment()") ||
		!strings.Contains(indexed, "return llgoGetenvIndexed(key)") ||
		!strings.Contains(indexed, "func llgoGetenvWithLock(key string) (string, bool) {\n\tenvOnce.Do(copyenv)") {
		t.Fatalf("legacy indexed lookup lost its mutable fallback:\n%s", indexed)
	}
	other := strings.Replace(source, "envOnce.Do(copyenv)", "envOnce.Do(other)", 1)
	fallback := string(rewriteEnvironmentLookup([]byte(other)))
	if !strings.Contains(fallback, "envs []string = llgoLoadEnvironment()") ||
		!strings.Contains(fallback, "return llgoGetenvWithoutLock(key)") ||
		!strings.Contains(fallback, "envOnce.Do(other)") {
		t.Fatalf("unrecognized initialization changed:\n%s", fallback)
	}
}

func TestEnvironmentLookupGOROOT(t *testing.T) {
	path := filepath.Join(runtime.GOROOT(), "src", "syscall", "env_unix.go")
	source, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if rewriteEnvironmentLookup(source) == nil {
		t.Fatalf("unrecognized environment lookup in %s", path)
	}
}
