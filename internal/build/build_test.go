package build

import (
	"bytes"
	"debug/macho"
	"encoding/json"
	"fmt"
	"go/ast"
	gobuild "go/build"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/cl"
	"github.com/xgo-dev/llgo/internal/buildenv"
	"github.com/xgo-dev/llgo/internal/crosscompile"
	"github.com/xgo-dev/llgo/internal/env"
	"github.com/xgo-dev/llgo/internal/lto"
	"github.com/xgo-dev/llgo/internal/meta"
	"github.com/xgo-dev/llgo/internal/mockable"
	"github.com/xgo-dev/llgo/internal/optlevel"
	"github.com/xgo-dev/llgo/internal/packages"
	llssa "github.com/xgo-dev/llgo/ssa"
	"github.com/xgo-dev/llvm"
)

func TestMain(m *testing.M) {
	if os.Getenv("LLGO_TEST_GODEBUG_METADATA") != "" {
		runDefaultGODEBUGMetadataHelper()
		os.Exit(0)
	}
	if mode := os.Getenv("LLGO_TEST_GO_CONFIG_HELPER"); mode != "" {
		runGoConfigHelper(mode)
		os.Exit(0)
	}
	if mode := os.Getenv("LLGO_TEST_FAKE_CC_HELPER"); mode != "" {
		runFakeCCHelper(mode)
		os.Exit(0)
	}
	if os.Getenv("LLGO_TEST_NODE_HELPER") == "1" && strings.TrimSuffix(strings.ToLower(filepath.Base(os.Args[0])), ".exe") == "node" {
		os.Exit(0)
	}
	if mode := os.Getenv("LLGO_TEST_WASM_OPT_HELPER"); mode != "" && (os.Getenv("LLGO_TEST_FINAL_WASM") != "1" || strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe") == "wasm-opt") {
		if len(os.Args) == 2 && os.Args[1] == "--version" {
			if mode == "fail-version" {
				os.Exit(7)
			}
			if os.Getenv("LLGO_TEST_FINAL_WASM") == "1" && mode != "wrong-version" {
				fmt.Println("wasm-opt version 132")
			} else {
				fmt.Println("wasm-opt version 132 (test helper)")
			}
			os.Exit(0)
		}
		if argsFile := os.Getenv("ARGS_FILE"); argsFile != "" {
			file, err := os.OpenFile(argsFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o666)
			if err == nil {
				_, err = fmt.Fprintln(file, "---\n"+strings.Join(os.Args[1:], "\n"))
				if closeErr := file.Close(); err == nil {
					err = closeErr
				}
			}
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(9)
			}
		}
		if mode == "fail" {
			os.Exit(7)
		}
		if mode == "missing-output" {
			os.Exit(0)
		}
		var input, output string
		for i := 1; i < len(os.Args); i++ {
			if os.Args[i] == "-o" && i+1 < len(os.Args) {
				output = os.Args[i+1]
				if i > 1 {
					input = os.Args[i-1]
				}
				break
			}
		}
		data, err := os.ReadFile(input)
		for _, arg := range os.Args[1:] {
			if strings.HasPrefix(arg, "--output-source-map=") && mode != "missing-output-map" {
				mapping := []byte(`{"version":3,"sources":["../input.go"],"names":[],"mappings":"AAAA"}`)
				if mode == "invalid-output-map" {
					mapping = []byte("invalid map")
				}
				if err := os.WriteFile(strings.TrimPrefix(arg, "--output-source-map="), mapping, 0600); err != nil {
					os.Exit(8)
				}
			}
		}
		if mode == "rewrite-wasm" {
			data = []byte("\x00asm\x01\x00\x00\x00\x0a\x01\x00")
		}
		if mode == "write-size-fixture" || mode == "write-invalid-size-fixture" {
			// Add a function name that is only present in the optimizer output.
			data = append(sizeWasmFixture(), "\x00\x13\x04name\x01\x0c\x01\x00\x09main.live"...)
			if mode == "write-invalid-size-fixture" {
				data[len(data)-1] = 0xff // Invalid UTF-8 in the function name.
			}
		}
		if mode == "invalid-wasm" {
			data = []byte("invalid Wasm")
		}
		if err == nil {
			err = os.WriteFile(output, data, 0o666)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(8)
		}
		os.Exit(0)
	}
	if os.Getenv("LLGO_TEST_PKG_CONFIG_HELPER") == "1" {
		if len(os.Args) > 1 && os.Args[1] == "--libs" {
			fmt.Print("-L/request/lib -lrequest")
		} else {
			fmt.Print(`-I/request/include -DREQUEST="request value"`)
		}
		os.Exit(0)
	}
	if os.Getenv("LLGO_TEST_FAILING_ARCHIVER") == "1" {
		_, _ = io.Copy(io.Discard, os.Stdin)
		fmt.Fprintln(os.Stderr, "merge failed")
		os.Exit(7)
	}
	if mode := os.Getenv("LLGO_TEST_LINKER_HELPER"); mode != "" {
		if argsFile := os.Getenv("LINK_ARGS_FILE"); argsFile != "" {
			if err := os.WriteFile(argsFile, []byte(strings.Join(os.Args[1:], "\n")+"\n"), 0o666); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(11)
			}
		}
		if mode == "fail" {
			fmt.Fprintln(os.Stderr, "link failed")
			os.Exit(8)
		}
		if symbol, ok := strings.CutPrefix(mode, "undefined:"); ok {
			fmt.Fprintln(os.Stderr, "undefined symbol:", symbol)
			os.Exit(8)
		}
		if mode == "require-compact-float" {
			if !slices.Contains(os.Args, "float-marker.o") {
				fmt.Fprintln(os.Stderr, "undefined symbol:", espPrintfFloatMarker)
				os.Exit(8)
			}
			if !slices.Contains(os.Args, "compact-entry.o") || !slices.Contains(os.Args, espPrintfFloatRoot) {
				fmt.Fprintln(os.Stderr, "retry lost compact startup or the float root")
				os.Exit(8)
			}
		}
		if mode == "missing-output" {
			os.Exit(0)
		}
		var output string
		for i := 1; i+1 < len(os.Args); i++ {
			if os.Args[i] == "-o" {
				output = os.Args[i+1]
				break
			}
		}
		if output == "" {
			fmt.Fprintln(os.Stderr, "missing -o")
			os.Exit(9)
		}
		if mode == "require-embind" && slices.Contains(os.Args, "-sERROR_ON_UNDEFINED_SYMBOLS=1") && !slices.Contains(os.Args, "-lembind") {
			fmt.Fprintln(os.Stderr, "undefined symbol: _emval_get_global")
			os.Exit(8)
		}
		if mode == "require-embind" {
			mode = "write-wasm"
		}
		if mode == "require-fs" && slices.Contains(os.Args, "-sFILESYSTEM=0") {
			fmt.Fprintln(os.Stderr, "undefined symbol: __syscall_openat")
			os.Exit(8)
		}
		if mode == "require-fs" {
			mode = "write-wasm"
		}
		if mode == "reject-direct-only" && slices.Contains(os.Args, "direct.o") {
			fmt.Fprintln(os.Stderr, "undefined symbol:", emscriptenSchedulerMarker)
			os.Exit(8)
		}
		if mode == "reject-direct-only" {
			mode = "write-wasm"
		}
		if mode == "reject-direct-wasm" && slices.Contains(os.Args, "-sERROR_ON_UNDEFINED_SYMBOLS=1") {
			if err := os.WriteFile(filepath.Join(filepath.Dir(output), "failed-probe.js"), nil, 0o666); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(10)
			}
			fmt.Fprintln(os.Stderr, "undefined symbol:", emscriptenSchedulerMarker)
			os.Exit(8)
		}
		if mode == "reject-direct-wasm" {
			mode = "write-wasm"
		}
		payload := "linked"
		if mode == "write-wasm" {
			payload = "\x00asm\x01\x00\x00\x00"
		}
		if mode == "write-debug-wasm" {
			payload = "\x00asm\x01\x00\x00\x00\x00\x0d\x0b.debug_info\x00"
		}
		if mode == "write-emscripten" || mode == "write-emscripten-map" {
			payload = "export default async function () {}"
			module := strings.TrimSuffix(output, filepath.Ext(output)) + ".wasm"
			data := []byte("\x00asm\x01\x00\x00\x00")
			if mode == "write-emscripten-map" {
				name, url := "sourceMappingURL", "https://debug.example/app.wasm.map"
				custom := append([]byte{byte(len(name))}, name...)
				custom = append(custom, byte(len(url)))
				custom = append(custom, url...)
				data = append(data, 0, byte(len(custom)))
				data = append(data, custom...)
				if err := os.WriteFile(module+".map", []byte("original map"), 0600); err != nil {
					os.Exit(10)
				}
			}
			if err := os.WriteFile(module, data, 0o666); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(10)
			}
		}
		if mode == "write-padded-wasm" {
			payload = "\x00asm\x01\x00\x00\x00\x0a\x81\x80\x80\x80\x00\x00"
		}
		if mode == "write-html" {
			payload = `<html><script type=module>import init from"./main.js"</script></html>`
		}
		if err := os.WriteFile(output, []byte(payload), 0o666); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(10)
		}
		os.Exit(0)
	}
	old := cacheRootFunc
	td, _ := os.MkdirTemp("", "llgo-cache-*")
	cacheRootFunc = func() string { return td }
	code := m.Run()
	cacheRootFunc = old
	_ = os.RemoveAll(td)
	os.Exit(code)
}

func TestConfigCloneDoesNotAliasInput(t *testing.T) {
	input := &Config{
		RunArgs:          []string{"run"},
		Exec:             []string{"wrapper", "argument"},
		GoBuildFlags:     []string{"-tags=custom"},
		LoaderBuildFlags: []string{"-tags=custom", "-gcflags="},
		Overlay:          map[string][]byte{"input.go": []byte("package input")},
		Coverage:         &CoverageConfig{Mode: "count"},
		coverage:         &coverageBuild{},
		GlobalRewrites: map[string]Rewrites{
			"example.com/p": {"value": "input"},
			"nil":           nil,
		},
	}
	cloned := input.clone()
	cloned.RunArgs[0] = "changed"
	cloned.Exec[0] = "changed"
	cloned.GoBuildFlags[0] = "-tags=changed"
	cloned.LoaderBuildFlags[0] = "-tags=changed"
	cloned.Overlay["input.go"][0] = 'P'
	cloned.GlobalRewrites["example.com/p"]["value"] = "changed"
	cloned.GlobalRewrites["new"] = Rewrites{"value": "new"}
	cloned.Coverage.Mode = "atomic"

	if got := input.RunArgs[0]; got != "run" {
		t.Fatalf("input RunArgs changed to %q", got)
	}
	if got := input.Exec[0]; got != "wrapper" {
		t.Fatalf("input execution wrapper changed to %q", got)
	}
	if got := input.GoBuildFlags[0]; got != "-tags=custom" {
		t.Fatalf("input GoBuildFlags changed to %q", got)
	}
	if got := input.LoaderBuildFlags[0]; got != "-tags=custom" {
		t.Fatalf("input LoaderBuildFlags changed to %q", got)
	}
	if got := string(input.Overlay["input.go"]); got != "package input" {
		t.Fatalf("input overlay changed to %q", got)
	}
	if got := input.GlobalRewrites["example.com/p"]["value"]; got != "input" {
		t.Fatalf("input rewrite changed to %q", got)
	}
	if _, ok := input.GlobalRewrites["new"]; ok {
		t.Fatal("cloned rewrite map aliases input map")
	}
	if input.Coverage.Mode != "count" || cloned.coverage != nil {
		t.Fatalf("coverage clone = input %q, transient %#v", input.Coverage.Mode, cloned.coverage)
	}
	if rewrites, ok := cloned.GlobalRewrites["nil"]; !ok || rewrites != nil {
		t.Fatalf("nil rewrite entry was not preserved: %#v", rewrites)
	}
	if got := (*Config)(nil).clone(); got != nil {
		t.Fatalf("nil Config clone = %#v", got)
	}
}

func TestConfigCloneDropsGeneratedCoverageOverlay(t *testing.T) {
	base := map[string][]byte{"source.go": []byte("package source")}
	input := &Config{
		Overlay: map[string][]byte{
			"source.go":            []byte("package source // covered"),
			"z_llgo_cover_main.go": []byte("package main"),
		},
		Coverage: &CoverageConfig{},
		coverage: &coverageBuild{
			inputOverlay:    base,
			inputOverlaySet: true,
		},
	}
	cloned := input.clone()
	if got := len(cloned.Overlay); got != 1 || string(cloned.Overlay["source.go"]) != "package source" {
		t.Fatalf("cloned coverage overlay = %#v, want only the pre-instrumentation source", cloned.Overlay)
	}
	cloned.Overlay["source.go"][0] = 'P'
	if got := string(base["source.go"]); got != "package source" {
		t.Fatalf("cloned coverage overlay aliases its snapshot: %q", got)
	}
}

func TestResolveBuildConfigDefaultsAndValidation(t *testing.T) {
	resolved, err := resolveBuildConfig(&Config{
		BuildMode:    BuildModeCArchive,
		DeadcodeDrop: true,
		SizeReport:   true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if resolved.DeadcodeDrop {
		t.Fatal("non-executable build retained dead-code dropping")
	}
	if resolved.SizeFormat != "text" || resolved.SizeLevel != "module" {
		t.Fatalf("size report defaults = %q, %q", resolved.SizeFormat, resolved.SizeLevel)
	}
	if resolved.OptLevel != optlevel.Os {
		t.Fatalf("default optimization level = %v, want %v", resolved.OptLevel, optlevel.Os)
	}
	windows, err := resolveBuildConfig(&Config{Goos: "windows"})
	if err != nil {
		t.Fatal(err)
	}
	if windows.BuildMode != BuildModeExe || windows.AppExt != ".exe" {
		t.Fatalf("Windows defaults = buildmode %q, app extension %q", windows.BuildMode, windows.AppExt)
	}
	if _, err := resolveBuildConfig(&Config{SizeReport: true, SizeLevel: "invalid"}); err == nil {
		t.Fatal("invalid size-reporting level succeeded")
	}
	if _, err := resolveBuildConfig(nil); err == nil {
		t.Fatal("nil build config succeeded")
	}
}

// Direct build.Do/Build callers do not pass through the command-line flags.
// They must invalidate archives from a different development compiler too.
func TestResolveBuildConfigCompilerIdentity(t *testing.T) {
	if !env.Devel() {
		t.Skip("development compiler identity")
	}
	input := NewDefaultConf(ModeBuild)
	resolved, err := resolveBuildConfig(input)
	if err != nil {
		t.Fatal(err)
	}
	if resolved.CompilerHash == "" {
		t.Fatal("direct build config has no development compiler identity")
	}
	if input.CompilerHash != "" {
		t.Fatal("resolving compiler identity mutated the caller's config")
	}
	stable, err := resolveBuildConfig(input)
	if err != nil || stable.CompilerHash != resolved.CompilerHash {
		t.Fatalf("compiler identity changed between invocations: %v", err)
	}
	input.CompilerHash = "explicit-compiler"
	explicit, err := resolveBuildConfig(input)
	if err != nil || explicit.CompilerHash != input.CompilerHash {
		t.Fatalf("explicit compiler identity was overwritten: %v", err)
	}
	fingerprint := func(conf *Config) string {
		m := newManifestBuilder()
		(&context{buildConf: conf}).collectEnvInputs(m)
		return m.Fingerprint()
	}
	unidentified := resolved.clone()
	unidentified.CompilerHash = ""
	if fingerprint(unidentified) == fingerprint(resolved) {
		t.Fatal("unidentified old artifacts share the current compiler fingerprint")
	}
	if fingerprint(explicit) == fingerprint(resolved) {
		t.Fatal("different compilers share an artifact fingerprint")
	}
}

func TestNewDefaultConfDoesNotCreateBinDir(t *testing.T) {
	binDir := filepath.Join(t.TempDir(), "not-created", "bin")
	t.Setenv("GOBIN", binDir)
	conf := NewDefaultConf(ModeBuild)
	if conf.BinPath != binDir {
		t.Fatalf("BinPath = %q, want %q", conf.BinPath, binDir)
	}
	if _, err := os.Stat(binDir); !os.IsNotExist(err) {
		t.Fatalf("NewDefaultConf created bin directory: %v", err)
	}
}

func TestNewDefaultConfPthreadStackSize(t *testing.T) {
	t.Setenv("GOBIN", t.TempDir())
	if got := NewDefaultConf(ModeTest).PthreadStackSize; got != defaultTestPthreadStackSize {
		t.Fatalf("test PthreadStackSize = %d, want %d", got, defaultTestPthreadStackSize)
	}
	if got := NewDefaultConf(ModeBuild).PthreadStackSize; got != 0 {
		t.Fatalf("build PthreadStackSize = %d, want 0", got)
	}
}

func TestResolveTestPthreadStackSize(t *testing.T) {
	tests := []struct {
		name string
		conf Config
		want int64
	}{
		{
			name: "native default",
			conf: Config{Mode: ModeTest, Goos: runtime.GOOS, Goarch: runtime.GOARCH, PthreadStackSize: defaultTestPthreadStackSize},
			want: defaultTestPthreadStackSize,
		},
		{
			name: "named target",
			conf: Config{Mode: ModeTest, Goos: runtime.GOOS, Goarch: runtime.GOARCH, Target: "emscripten", PthreadStackSize: defaultTestPthreadStackSize},
		},
		{
			name: "raw wasm target",
			conf: Config{Mode: ModeTest, Goos: "js", Goarch: "wasm", PthreadStackSize: defaultTestPthreadStackSize},
		},
		{
			name: "explicit named target",
			conf: Config{Mode: ModeTest, Goos: runtime.GOOS, Goarch: runtime.GOARCH, Target: "emscripten", PthreadStackSize: defaultTestPthreadStackSize, PthreadStackSizeSet: true},
			want: defaultTestPthreadStackSize,
		},
		{
			name: "build mode",
			conf: Config{Mode: ModeBuild, Goos: "js", Goarch: "wasm", PthreadStackSize: defaultTestPthreadStackSize},
			want: defaultTestPthreadStackSize,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			resolveTestPthreadStackSize(&test.conf)
			if test.conf.PthreadStackSize != test.want {
				t.Fatalf("PthreadStackSize = %d, want %d", test.conf.PthreadStackSize, test.want)
			}
		})
	}
}

func TestDoDoesNotModifyConfigOnValidationError(t *testing.T) {
	input := &Config{
		RunArgs: []string{"arg"},
		GlobalRewrites: map[string]Rewrites{
			"example.com/p": {"value": "input"},
		},
		LinkOptions: LinkOptions{DWARF: DWARFMode(255)},
	}
	before := input.clone()
	if _, err := Do(nil, input); err == nil {
		t.Fatal("Do() succeeded with invalid DWARF mode")
	}
	if !reflect.DeepEqual(input, before) {
		t.Fatalf("Do() modified input config:\n got: %#v\nwant: %#v", input, before)
	}
	if _, err := Do(nil, nil); err == nil {
		t.Fatal("Do() succeeded with nil config")
	}
}

func TestInvocationUsesExplicitWorkingDirectory(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/requestdir\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "requestdir.go"), []byte("package requestdir\n\nfunc F() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	conf := NewDefaultConf(ModeGen)
	t.Setenv(llgoBuildCache, "0")
	ambientPath := os.Getenv("PATH")
	pkgs, err := Build(Invocation{
		Args:   []string{"."},
		Config: conf,
		Dir:    dir,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(pkgs) != 1 || pkgs[0].PkgPath != "example.com/requestdir" {
		t.Fatalf("Build returned packages = %+v, want example.com/requestdir", pkgs)
	}
	if got := os.Getenv("PATH"); got != ambientPath {
		t.Fatalf("Build changed process PATH from %q to %q", ambientPath, got)
	}
	pkgs[0].LPkg.Prog.Dispose()
}

func TestBuildUsesSyntheticPythonPackage(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/pythonfixture\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "fixture.go"), []byte("package pythonfixture\n\nfunc F() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	conf := NewDefaultConf(ModeGen)
	calls := 0
	conf.TestPythonPackage = func() *types.Package {
		calls++
		return types.NewPackage(llssa.PkgPython, "py")
	}
	t.Setenv(llgoBuildCache, "0")
	pkgs, err := Build(Invocation{Args: []string{"."}, Config: conf, Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("TestPythonPackage called %d times, want 1", calls)
	}
	for _, pkg := range pkgs {
		pkg.LPkg.Prog.Dispose()
	}
}

func TestConcurrentInvocationsIsolateFrontendOptions(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/frontend\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "frontend.go"), []byte("package frontend\n\nfunc F(v int) int { return v + 1 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv(llgoBuildCache, "0")

	type result struct {
		debug bool
		pkgs  []Package
		err   error
	}
	results := make(chan result, 2)
	for _, debug := range []bool{false, true} {
		conf := NewDefaultConf(ModeGen)
		conf.LinkOptions.DWARF = DWARFOmit
		if debug {
			conf.LinkOptions.DWARF = DWARFPreserve
			conf.Verbose = true
		}
		go func() {
			pkgs, err := Build(Invocation{
				Args:   []string{"."},
				Config: conf,
				Dir:    dir,
			})
			results <- result{debug: debug, pkgs: pkgs, err: err}
		}()
	}
	for range 2 {
		got := <-results
		if got.err != nil {
			t.Fatal(got.err)
		}
		if len(got.pkgs) != 1 || got.pkgs[0].LPkg == nil {
			t.Fatalf("Build returned packages = %+v, want one compiled package", got.pkgs)
		}
		t.Cleanup(got.pkgs[0].LPkg.Prog.Dispose)
		hasDebugInfo := strings.Contains(got.pkgs[0].LPkg.String(), "!llvm.dbg.cu")
		if hasDebugInfo != got.debug {
			t.Fatalf("debug=%v produced hasDebugInfo=%v", got.debug, hasDebugInfo)
		}
	}
}

func TestConcurrentDeadcodeBuildsUseIndependentWorkerContexts(t *testing.T) {
	if !buildenv.Dev {
		t.Skip("deadcode drop requires a development build")
	}
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	fixture := filepath.Join(repoRoot, "cl", "_testdrop", "direct_method")
	t.Setenv("LLGO_ROOT", repoRoot)
	t.Setenv(llgoBuildCache, "0")

	type result struct {
		output string
		err    error
	}
	results := make(chan result, 2)
	for i := range 2 {
		output := filepath.Join(t.TempDir(), fmt.Sprintf("direct-method-%d", i))
		conf := NewDefaultConf(ModeBuild)
		conf.DeadcodeDrop = true
		conf.PCLNMode = PCLNNone
		conf.BuildParallelism = 2
		conf.OutFile = output
		go func() {
			_, err := Build(Invocation{Args: []string{"."}, Config: conf, Dir: fixture})
			results <- result{output: output, err: err}
		}()
	}

	for range 2 {
		got := <-results
		if got.err != nil {
			t.Fatal(got.err)
		}
		data, err := exec.Command(got.output).CombinedOutput()
		if err != nil {
			t.Fatalf("run %s: %v\n%s", got.output, err, data)
		}
		if strings.TrimSpace(string(data)) != "42" {
			t.Fatalf("run %s output = %q, want 42", got.output, data)
		}
	}
}

func TestDeadcodeBuildColdAndHotPackageCache(t *testing.T) {
	if !buildenv.Dev {
		t.Skip("deadcode drop requires a development build")
	}
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	fixture := filepath.Join(repoRoot, "cl", "_testdrop", "direct_method")
	t.Setenv("LLGO_ROOT", repoRoot)
	t.Setenv(llgoBuildCache, "1")

	for _, parallelism := range []int{1, 8} {
		t.Run(fmt.Sprintf("p%d", parallelism), func(t *testing.T) {
			oldCacheRoot := cacheRootFunc
			cacheDir := t.TempDir()
			cacheRootFunc = func() string { return cacheDir }
			defer func() { cacheRootFunc = oldCacheRoot }()

			build := func(name string) []Package {
				output := filepath.Join(t.TempDir(), name)
				conf := NewDefaultConf(ModeBuild)
				conf.DeadcodeDrop = true
				conf.PCLNMode = PCLNNone
				conf.BuildParallelism = parallelism
				conf.OutFile = output
				pkgs, err := Build(Invocation{Args: []string{"."}, Config: conf, Dir: fixture})
				if err != nil {
					t.Fatal(err)
				}
				data, err := exec.Command(output).CombinedOutput()
				if err != nil {
					t.Fatalf("run %s: %v\n%s", output, err, data)
				}
				if strings.TrimSpace(string(data)) != "42" {
					t.Fatalf("run %s output = %q, want 42", output, data)
				}
				return pkgs
			}

			first := build("cold")
			for _, pkg := range first {
				if pkg.CacheHit {
					t.Fatalf("cold build unexpectedly hit package cache for %s", pkg.PkgPath)
				}
			}
			second := build("hot")
			cacheHits := 0
			for _, pkg := range second {
				if pkg.CacheHit {
					cacheHits++
				}
			}
			if cacheHits == 0 {
				t.Fatal("hot build did not reuse any package archives")
			}
		})
	}
}

func TestGenericLocalTypeColdAndHotPackageCache(t *testing.T) {
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	fixture := filepath.Join(repoRoot, "internal", "build", "testdata", "genericlocalcache")
	const (
		cacheRootEnv  = "LLGO_TEST_GENERIC_LOCAL_CACHE_ROOT"
		cachePhaseEnv = "LLGO_TEST_GENERIC_LOCAL_CACHE_PHASE"
	)
	if cacheRoot := os.Getenv(cacheRootEnv); cacheRoot != "" {
		cacheRootFunc = func() string { return cacheRoot }
		t.Setenv("LLGO_ROOT", repoRoot)
		t.Setenv(llgoBuildCache, "1")

		conf := NewDefaultConf(ModeTest)
		conf.OutFile = filepath.Join(t.TempDir(), os.Getenv(cachePhaseEnv))
		conf.RunArgs = []string{"-test.run=^TestLocalRuntimeType$"}
		pkgs, err := Build(Invocation{Args: []string{"."}, Config: conf, Dir: fixture})
		if err != nil {
			t.Fatal(err)
		}
		switch phase := os.Getenv(cachePhaseEnv); phase {
		case "cold":
			for _, pkg := range pkgs {
				if pkg.CacheHit {
					t.Fatalf("cold build unexpectedly hit package cache for %s", pkg.PkgPath)
				}
			}
		case "hot":
			for _, pkg := range pkgs {
				if pkg.CacheHit {
					return
				}
			}
			t.Fatal("hot build did not reuse any package archives")
		default:
			t.Fatalf("unknown cache phase %q", phase)
		}
		return
	}

	cacheRoot := t.TempDir()
	for _, phase := range []string{"cold", "hot"} {
		cmd := exec.Command(os.Args[0], "-test.run=^TestGenericLocalTypeColdAndHotPackageCache$", "-test.count=1")
		cmd.Env = append(os.Environ(), cacheRootEnv+"="+cacheRoot, cachePhaseEnv+"="+phase)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s cache build: %v\n%s", phase, err, out)
		}
	}
}

func TestResolveOutputsUsesInvocationDirectory(t *testing.T) {
	dir := t.TempDir()
	out := &OutFmtDetails{
		Out: "app",
		Bin: filepath.Join("firmware", "app.bin"),
		Hex: filepath.Join(dir, "app.hex"),
	}
	resolveOutputs(dir, out)
	if out.Out != filepath.Join(dir, "app") {
		t.Fatalf("Out = %q", out.Out)
	}
	if out.Bin != filepath.Join(dir, "firmware", "app.bin") {
		t.Fatalf("Bin = %q", out.Bin)
	}
	if out.Hex != filepath.Join(dir, "app.hex") {
		t.Fatalf("absolute Hex changed to %q", out.Hex)
	}
}

func TestConfigureCommandUsesBuildSnapshot(t *testing.T) {
	dir := t.TempDir()
	commands := commandEnv{dir: dir, environ: []string{"BUILD_MARKER=before"}}
	cmd := commands.configure(exec.Command("unused"))
	commands.environ[0] = "BUILD_MARKER=after"
	if cmd.Dir != dir {
		t.Fatalf("command Dir = %q, want %q", cmd.Dir, dir)
	}
	if got, want := cmd.Env, []string{"BUILD_MARKER=before"}; !slices.Equal(got, want) {
		t.Fatalf("command Env = %q, want %q", got, want)
	}
}

func TestLinkObjFilesReportsOutputDirectoryError(t *testing.T) {
	parent := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(parent, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	ctx := &context{buildConf: &Config{BuildMode: BuildModeExe}}
	if err := linkObjFiles(ctx, filepath.Join(parent, "app"), nil, nil, false); err == nil {
		t.Fatal("linkObjFiles succeeded below a regular file")
	}
}

func TestWindowsLinkObjFilesExactOutput(t *testing.T) {
	newContext := func(mode Mode) *context {
		return &context{
			mode: mode,
			buildConf: &Config{
				Goos:      "windows",
				Goarch:    "amd64",
				Mode:      mode,
				BuildMode: BuildModeExe,
				LinkOptions: LinkOptions{
					DWARF: DWARFOmit,
				},
			},
			crossCompile: crosscompile.Export{
				CC: os.Args[0],
				Toolchain: crosscompile.NativeToolchain{
					ObjectFormat: crosscompile.ObjectFormatCOFF,
				},
			},
		}
	}

	t.Run("build renames driver output", func(t *testing.T) {
		t.Setenv("LLGO_TEST_LINKER_HELPER", "write")
		app := filepath.Join(t.TempDir(), "app")
		if err := linkObjFiles(newContext(ModeBuild), app, nil, nil, false); err != nil {
			t.Fatal(err)
		}
		if data, err := os.ReadFile(app); err != nil || string(data) != "linked" {
			t.Fatalf("exact output = %q, %v", data, err)
		}
		if _, err := os.Stat(app + ".exe"); !os.IsNotExist(err) {
			t.Fatalf("intermediate executable still exists: %v", err)
		}
	})

	t.Run("test keeps executable sibling", func(t *testing.T) {
		t.Setenv("LLGO_TEST_LINKER_HELPER", "write")
		app := filepath.Join(t.TempDir(), "test-output")
		if err := linkObjFiles(newContext(ModeTest), app, nil, nil, false); err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{app, app + ".exe"} {
			if data, err := os.ReadFile(path); err != nil || string(data) != "linked" {
				t.Fatalf("output %s = %q, %v", path, data, err)
			}
		}
	})

	t.Run("link error", func(t *testing.T) {
		t.Setenv("LLGO_TEST_LINKER_HELPER", "fail")
		if err := linkObjFiles(newContext(ModeBuild), filepath.Join(t.TempDir(), "app"), nil, nil, false); err == nil {
			t.Fatal("linkObjFiles succeeded with a failing linker")
		}
	})

	for _, test := range []struct {
		name string
		mode Mode
	}{
		{name: "copy error", mode: ModeTest},
		{name: "rename error", mode: ModeBuild},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("LLGO_TEST_LINKER_HELPER", "write")
			app := filepath.Join(t.TempDir(), "occupied")
			if err := os.Mkdir(app, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := linkObjFiles(newContext(test.mode), app, nil, nil, false); err == nil {
				t.Fatal("linkObjFiles published an exact output over a directory")
			}
		})
	}
}

func TestRewritePrebuiltFuncTabEligibilityAndDiagnostic(t *testing.T) {
	rewritePrebuiltFuncTab(nil, "missing", true)
	rewritePrebuiltFuncTab(&context{}, "missing", true)

	prog := llssa.NewProgram(&llssa.Target{GOOS: "linux", GOARCH: "amd64"})
	defer prog.Dispose()
	ctx := &context{prog: prog, buildConf: &Config{
		BuildMode: BuildModeExe,
		Goos:      "linux",
		Goarch:    "amd64",
	}}
	rewritePrebuiltFuncTab(ctx, "missing", true) // sites disabled

	prog.EnableFuncInfoSites(true)
	ctx.buildConf.Target = "wasi"
	rewritePrebuiltFuncTab(ctx, "missing", true)
	ctx.buildConf.Target = ""
	ctx.buildConf.BuildMode = BuildModeCShared
	rewritePrebuiltFuncTab(ctx, "missing", true)
	ctx.buildConf.BuildMode = BuildModeExe

	t.Setenv("LLGO_PCLNPOST", "0")
	rewritePrebuiltFuncTab(ctx, "missing", true)
	t.Setenv("LLGO_PCLNPOST", "1")
	rewritePrebuiltFuncTab(ctx, "missing", false)

	stderr, err := os.CreateTemp(t.TempDir(), "stderr")
	if err != nil {
		t.Fatal(err)
	}
	oldStderr := os.Stderr
	os.Stderr = stderr
	t.Cleanup(func() { os.Stderr = oldStderr })
	rewritePrebuiltFuncTab(ctx, filepath.Join(t.TempDir(), "missing"), true)
	os.Stderr = oldStderr
	if err := stderr.Close(); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(stderr.Name())
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(got, []byte("prebuilt functab rewrite skipped")) {
		t.Fatalf("rewrite diagnostic = %q", got)
	}
}

func TestWithEnvLastValueWins(t *testing.T) {
	got := withEnv([]string{"A=old", "B=keep", "malformed", "A=older"}, "A=new", "C=value")
	want := []string{"B=keep", "A=new", "C=value"}
	if !slices.Equal(got, want) {
		t.Fatalf("withEnv = %q, want %q", got, want)
	}
}

func TestWithResolvedGoToolchain(t *testing.T) {
	tests := []struct {
		name      string
		environ   []string
		goversion string
		want      []string
	}{
		{"replace existing", []string{"PATH=/bin", "GOTOOLCHAIN=auto"}, "go1.25.0", []string{"PATH=/bin", "GOTOOLCHAIN=go1.25.0"}},
		{"append missing", []string{"PATH=/bin"}, "go1.25.0", []string{"PATH=/bin", "GOTOOLCHAIN=go1.25.0"}},
		{"preserve local language version", []string{"GOTOOLCHAIN=local"}, "go1.27", []string{"GOTOOLCHAIN=local"}},
		{"initial pre-1.21 release", nil, "go1.20", []string{"GOTOOLCHAIN=go1.20"}},
		{"release candidate", nil, "go1.27rc1", []string{"GOTOOLCHAIN=go1.27rc1"}},
		{"preserve development version", []string{"PATH=/bin"}, "devel go1.26-deadbeef", []string{"PATH=/bin"}},
		{"preserve empty version", []string{"PATH=/bin"}, "", []string{"PATH=/bin"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := withResolvedGoToolchain(tt.environ, tt.goversion)
			if !slices.Equal(got, tt.want) {
				t.Fatalf("withResolvedGoToolchain = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestNewLinkExecutionContextPropagatesGoVersion(t *testing.T) {
	ctx := &context{
		mode:      ModeBuild,
		buildConf: &Config{BuildMode: BuildModeExe},
		commands:  commandEnv{dir: t.TempDir()},
		goVersion: "go1.21.13",
	}
	linkCtx := newLinkExecutionContext(ctx, &mainLinkPlan{})
	if linkCtx == ctx {
		t.Fatal("link context aliases coordinator")
	}
	if linkCtx.goVersion != ctx.goVersion {
		t.Fatalf("link context goVersion = %q, want source GOROOT GOVERSION %q", linkCtx.goVersion, ctx.goVersion)
	}
	if got := linkCtx.sourceGoVersion(); got != ctx.goVersion {
		t.Fatalf("link context sourceGoVersion() = %q, want %q", got, ctx.goVersion)
	}
}

func TestClosePackageMetas(t *testing.T) {
	b := meta.NewBuilder()
	b.Sym("pkg.main")
	written, err := b.Build()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "pkg.meta")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := written.WriteTo(f); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	loaded, err := readMeta(path)
	if err != nil {
		t.Fatal(err)
	}
	pkg := &aPackage{Package: &packages.Package{}, Meta: loaded}
	ctx := &context{pkgs: map[*packages.Package]Package{pkg.Package: pkg}}
	ctx.closePackageMetas()
	if pkg.Meta != nil {
		t.Fatal("package metadata was not cleared")
	}
	if n, err := loaded.WriteTo(io.Discard); err != nil || n != 0 {
		t.Fatalf("closed metadata still has mapped bytes: n=%d err=%v", n, err)
	}
}

func TestNeedsLinuxNoPIE(t *testing.T) {
	ctx := &context{buildConf: &Config{Goos: "linux"}}
	if !needsLinuxNoPIE(ctx, nil) {
		t.Fatal("linux executable link should default to -no-pie")
	}
	for _, flag := range []string{"-pie", "-static-pie", "-no-pie", "-nopie"} {
		if needsLinuxNoPIE(ctx, []string{flag}) {
			t.Fatalf("explicit %s should not be overridden", flag)
		}
	}
	ctx.buildConf.Goos = "darwin"
	if needsLinuxNoPIE(ctx, nil) {
		t.Fatal("non-linux executable link should not force -no-pie")
	}
	ctx.buildConf.Goos = "linux"
	ctx.buildConf.Target = "wasi"
	if needsLinuxNoPIE(ctx, nil) {
		t.Fatal("named targets should not force host linux -no-pie")
	}
}

func TestDefaultBuildTags(t *testing.T) {
	const base = "llgo,math_big_pure_go,purego"
	if got := DefaultBuildTags(); got != base {
		t.Fatalf("DefaultBuildTags() = %q, want %q", got, base)
	}
}

func TestConfigureWasmGC(t *testing.T) {
	t.Setenv("LLGO_WASI_THREADS", "0")
	tests := []struct {
		name    string
		conf    Config
		profile crosscompile.WasmProfile
		wantGC  bool
		err     bool
	}{
		{name: "J32", conf: Config{Goos: "js", Goarch: "wasm"}, profile: crosscompile.WasmProfileJ32, wantGC: true},
		{name: "J64", conf: Config{Goos: "js", Goarch: "wasm"}, profile: crosscompile.WasmProfileJ64, wantGC: true},
		{name: "W32", conf: Config{Goos: "wasip1", Goarch: "wasm"}, profile: crosscompile.WasmProfileW32, wantGC: true},
		{name: "native", conf: Config{Goos: "linux", Goarch: "amd64"}},
		{name: "native explicit", conf: Config{Goos: "linux", Goarch: "amd64", Tags: "llgo.wasm.gc.linear"}, err: true},
		{name: "missing profile", conf: Config{Goos: "js", Goarch: "wasm", Tags: "llgo.wasm.gc.linear"}, err: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			export := crosscompile.Export{WasmProfile: test.profile}
			enabled, err := configureWasmGC(&test.conf, &export)
			if (err != nil) != test.err {
				t.Fatalf("configureWasmGC error = %v, want error %v", err, test.err)
			}
			if enabled != test.wantGC {
				t.Fatalf("configureWasmGC enabled = %v, want %v", enabled, test.wantGC)
			}
			applyWasmGCLinkFlags(&test.conf, &export)
			if got := slices.Contains(export.LDFLAGS, "-sMALLOC=none"); got != (test.wantGC && test.conf.Goos == "js") {
				t.Fatalf("MALLOC=none present = %v", got)
			}
			if test.wantGC && !slices.Contains(splitSourcePatchBuildTags(test.conf.Tags), "llgo.wasm.gc.linear") {
				t.Fatalf("internal GC tag missing from %q", test.conf.Tags)
			}
		})
	}
}

func TestConfigureWasmGCWASIThreads(t *testing.T) {
	t.Setenv("LLGO_WASI_THREADS", "1")
	conf := Config{Goos: "wasip1", Goarch: "wasm", Tags: "llgo.wasm.gc.linear"}
	if enabled, err := configureWasmGC(&conf, &crosscompile.Export{WasmProfile: crosscompile.WasmProfileW32}); err != nil || !enabled {
		t.Fatalf("explicit WASI threaded GC = %v, %v; want true, nil", enabled, err)
	}
	conf.Tags = ""
	if enabled, err := configureWasmGC(&conf, &crosscompile.Export{WasmProfile: crosscompile.WasmProfileW32}); err != nil || !enabled || !slices.Contains(splitSourcePatchBuildTags(conf.Tags), "llgo.wasm.gc.linear") {
		t.Fatalf("default WASI threaded GC = %v, %v, tags %q; want enabled", enabled, err, conf.Tags)
	}
	conf.Tags = "nogc"
	if enabled, err := configureWasmGC(&conf, &crosscompile.Export{WasmProfile: crosscompile.WasmProfileW32}); err != nil || enabled {
		t.Fatalf("WASI threads with nogc = %v, %v; want false, nil", enabled, err)
	}
	conf.Tags = "nogc,llgo.wasm.gc.linear"
	if _, err := configureWasmGC(&conf, &crosscompile.Export{WasmProfile: crosscompile.WasmProfileW32}); err == nil {
		t.Fatal("WASI threads accepted conflicting collector tags")
	}
}

func TestNeedStartWASITargetAliases(t *testing.T) {
	if needStart(&context{
		buildConf:    &Config{Target: "wasi-small"},
		crossCompile: crosscompile.Export{WasmProvider: crosscompile.WasmProviderWASI},
	}) {
		t.Fatal("inherited WASI target must use libc startup")
	}
	for _, target := range []string{"wasi", "wasip1"} {
		if needStart(&context{buildConf: &Config{Target: target}}) {
			t.Errorf("target %q unexpectedly requested LLGo's generic _start", target)
		}
	}
}

func TestUsesSingleWorkerWasmScheduler(t *testing.T) {
	tests := []struct {
		name, goos, goarch string
		wasiThreads        bool
		want               bool
	}{
		{"Emscripten", "js", "wasm", false, true},
		{"Emscripten ignores WASI setting", "js", "wasm", true, true},
		{"WASI always uses pthreads", "wasip1", "wasm", false, false},
		{"WASI threads", "wasip1", "wasm", true, false},
		{"unsupported wasm host", "plan9", "wasm", false, false},
		{"native", "linux", "amd64", false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(llgoWasiThreads, strconv.FormatBool(tt.wasiThreads))
			conf := &Config{Goos: tt.goos, Goarch: tt.goarch}
			if got := usesSingleWorkerWasmScheduler(conf); got != tt.want {
				t.Fatalf("usesSingleWorkerWasmScheduler(%s/%s) = %v, want %v", tt.goos, tt.goarch, got, tt.want)
			}
		})
	}
	if usesSingleWorkerWasmScheduler(nil) {
		t.Fatal("nil configuration selected the single-worker scheduler")
	}
}

func TestConfigureWasmAsyncifyExports(t *testing.T) {
	t.Setenv(llgoWasmWorkers, "1")
	for _, tc := range []struct {
		name     string
		provider crosscompile.WasmProvider
		flags    []string
		want     bool
	}{
		{"Emscripten Asyncify", crosscompile.WasmProviderEmscripten, []string{"-sASYNCIFY=1"}, true},
		{"GoJS Asyncify", crosscompile.WasmProviderGoJS, []string{"-sASYNCIFY=1"}, true},
		{"Emscripten without Asyncify", crosscompile.WasmProviderEmscripten, nil, false},
		{"GoJS without Asyncify", crosscompile.WasmProviderGoJS, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conf := &Config{Goos: "js", Goarch: "wasm"}
			export := crosscompile.Export{WasmProfile: crosscompile.WasmProfileJ32, WasmProvider: tc.provider, LDFLAGS: tc.flags}
			if _, err := configureWasmWorkers(conf, &export); err != nil {
				t.Fatal(err)
			}
			shim := filepath.Join(env.LLGoROOT(), "targets", "emscripten-asyncify-exports.js")
			if got := slices.Contains(export.LDFLAGS, shim); got != tc.want {
				t.Fatalf("Asyncify shim present = %v, want %v; flags %v", got, tc.want, export.LDFLAGS)
			}
		})
	}
}

func TestConfigureWasmWorkers(t *testing.T) {
	t.Setenv(llgoWasmWorkers, "2")
	conf := Config{Goos: "js", Goarch: "wasm"}
	export := crosscompile.Export{WasmProfile: crosscompile.WasmProfileJ32, WasmProvider: crosscompile.WasmProviderEmscripten}
	config, err := configureWasmWorkers(&conf, &export)
	if err != nil {
		t.Fatal(err)
	}
	if config.Count != 2 || !config.Enabled() {
		t.Fatalf("worker config = %+v", config)
	}
	if !slices.Contains(export.BuildTags, "llgo.wasm.workers") {
		t.Fatalf("worker build tag missing from %q", export.BuildTags)
	}
	for _, want := range []string{"-pthread", "-DLLGO_WASM_WORKERS=2"} {
		if !slices.Contains(export.CCFLAGS, want) {
			t.Fatalf("CCFLAGS %q missing %q", export.CCFLAGS, want)
		}
	}
	for _, want := range []string{
		"-pthread",
		"-sPTHREAD_POOL_SIZE=2",
		"-sPROXY_TO_PTHREAD=1",
		"-sEXIT_RUNTIME=1",
		"-sEXPORT_ALL=0",
	} {
		if !slices.Contains(export.LDFLAGS, want) {
			t.Fatalf("LDFLAGS %q missing %q", export.LDFLAGS, want)
		}
	}
	if !export.WasmRuntime.RunMainTask {
		t.Fatal("worker runtime did not select the host-owned main entry")
	}
	if enabled, err := configureWasmGC(&conf, &export); err != nil {
		t.Fatalf("default worker GC selection failed: %v", err)
	} else if !enabled {
		t.Fatal("worker runtime did not enable the wasm collector")
	}
	if !slices.Contains(splitSourcePatchBuildTags(conf.Tags), "llgo.wasm.gc.linear") {
		t.Fatalf("worker GC tag missing from %q", conf.Tags)
	}
}

func TestConfigureWasmWorkersReportsInvalidConfiguration(t *testing.T) {
	t.Setenv(llgoWasmWorkers, "invalid")
	conf := &Config{Goos: "js", Goarch: "wasm"}
	export := &crosscompile.Export{WasmProfile: crosscompile.WasmProfileJ32, WasmProvider: crosscompile.WasmProviderEmscripten}
	if _, err := configureWasmWorkers(conf, export); err == nil {
		t.Fatal("invalid worker count was accepted")
	}
	if _, err := Do(nil, conf); err == nil || !strings.Contains(err.Error(), llgoWasmWorkers) {
		t.Fatalf("build error = %v, want invalid worker configuration", err)
	}
}

func TestConfigureWasmWorkersReportsMissingHostShim(t *testing.T) {
	root := t.TempDir()
	runtimeDir := filepath.Join(root, env.LLGoRuntimePkgName)
	if err := os.MkdirAll(runtimeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runtimeDir, "go.mod"), []byte("module "+env.LLGoRuntimePkg+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LLGO_ROOT", root)
	t.Setenv(llgoWasmWorkers, "2")
	conf := &Config{Goos: "js", Goarch: "wasm"}
	export := &crosscompile.Export{WasmProfile: crosscompile.WasmProfileJ32, WasmProvider: crosscompile.WasmProviderEmscripten}
	if _, err := configureWasmWorkers(conf, export); err == nil || !strings.Contains(err.Error(), "worker host shim") {
		t.Fatalf("worker configuration error = %v, want missing host shim", err)
	}
}

func TestConfigureWasmWorkersRejectsUnsupportedTargets(t *testing.T) {
	t.Setenv(llgoWasmWorkers, "2")
	for _, test := range []struct {
		name   string
		conf   Config
		export crosscompile.Export
	}{
		{name: "raw js wasm", conf: Config{Goos: "js", Goarch: "wasm"}},
		{name: "WASI", conf: Config{Goos: "wasip1", Goarch: "wasm"}, export: crosscompile.Export{WasmProfile: crosscompile.WasmProfileW32, WasmProvider: crosscompile.WasmProviderWASI}},
		{name: "native", conf: Config{Goos: "linux", Goarch: "amd64"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := configureWasmWorkers(&test.conf, &test.export); err == nil {
				t.Fatal("worker configuration unexpectedly succeeded")
			}
		})
	}
}

func TestConfigureWasmWorkersDisabledOutsideWasm(t *testing.T) {
	t.Setenv(llgoWasmWorkers, "1")
	conf := Config{Goos: "linux", Goarch: "amd64"}
	config, err := configureWasmWorkers(&conf, &crosscompile.Export{})
	if err != nil {
		t.Fatal(err)
	}
	if config.Enabled() {
		t.Fatalf("worker config = %+v, want disabled", config)
	}
}

func TestWasmRuntimeAvoidsNativeHostDependencies(t *testing.T) {
	runtimeDir := filepath.Join(env.LLGoRuntimeDir(), "internal", "lib", "runtime")
	for _, goos := range []string{"js", "wasip1"} {
		t.Run(goos, func(t *testing.T) {
			ctx := gobuild.Default
			ctx.GOOS = goos
			ctx.GOARCH = "wasm"
			ctx.BuildTags = []string{"llgo", "nogc", "llgo.wasm.gc.linear"}
			pkg, err := ctx.ImportDir(runtimeDir, 0)
			if err != nil {
				t.Fatal(err)
			}

			selected := make(map[string]bool)
			for _, name := range append(pkg.GoFiles, pkg.CgoFiles...) {
				selected[name] = true
				file, err := parser.ParseFile(token.NewFileSet(), filepath.Join(runtimeDir, name), nil, parser.ImportsOnly)
				if err != nil {
					t.Fatal(err)
				}
				for _, spec := range file.Imports {
					path, err := strconv.Unquote(spec.Path.Value)
					if err != nil {
						t.Fatal(err)
					}
					switch path {
					case "github.com/xgo-dev/llgo/runtime/internal/clite/libuv",
						"github.com/xgo-dev/llgo/runtime/internal/clite/bdwgc":
						t.Fatalf("wasm selected %s, which imports native host dependency %s", name, path)
					}
				}
			}

			for _, name := range []string{
				"mfinal_wasm.go",
				"runtime_baremetal.go",
				"runtime_gc_nonmoving.go",
				"signal_baremetal_llgo.go",
				"time_wasm_llgo.go",
				"unwind_wasm_llgo.go",
			} {
				if !selected[name] {
					t.Errorf("wasm runtime did not select %s", name)
				}
			}
		})
	}
}

func TestEffectiveWasmTypeSizes(t *testing.T) {
	base := &types.StdSizes{WordSize: 16, MaxAlign: 16}
	for _, test := range []struct {
		name    string
		profile crosscompile.WasmProfile
		want    int64
	}{
		{"unresolved", crosscompile.WasmProfileNone, 16},
		{"J32", crosscompile.WasmProfileJ32, 8},
		{"J64", crosscompile.WasmProfileJ64, 8},
		{"W32", crosscompile.WasmProfileW32, 8},
		{"unknown profile", crosscompile.WasmProfile("unknown"), 16},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := effectiveTypeSizes(base, test.profile).Sizeof(types.Typ[types.Uintptr])
			if got != test.want {
				t.Fatalf("uintptr size = %d, want %d", got, test.want)
			}
		})
	}
}

func TestTargetTypeSizesMatchNative64BitAlignment(t *testing.T) {
	// A 32-bit target whose ABI aligns 64-bit scalars to eight bytes keeps
	// LLVM's natural aggregate layout, so the go/types sizes must agree with it.
	structType := types.NewStruct([]*types.Var{
		types.NewField(token.NoPos, nil, "B", types.Typ[types.Uint8], false),
		types.NewField(token.NoPos, nil, "U", types.Typ[types.Uint64], false),
		types.NewField(token.NoPos, nil, "S", types.NewSlice(types.Typ[types.Byte]), false),
	}, nil)
	fields := []*types.Var{structType.Field(0), structType.Field(1), structType.Field(2)}

	arm := llssa.NewProgram(&llssa.Target{GOOS: "linux", GOARCH: "arm"})
	defer arm.Dispose()
	got := targetTypeSizes(arm, types.SizesFor("gc", "arm"))
	if got == nil || got.Sizeof(structType) != 32 {
		t.Fatalf("arm struct size = %d, want 32", got.Sizeof(structType))
	}
	if offs := got.Offsetsof(fields); !reflect.DeepEqual(offs, []int64{0, 8, 16}) {
		t.Fatalf("arm struct offsets = %v, want [0 8 16]", offs)
	}

	amd64 := llssa.NewProgram(&llssa.Target{GOOS: "linux", GOARCH: "amd64"})
	defer amd64.Dispose()
	base := types.SizesFor("gc", "amd64")
	if got := targetTypeSizes(amd64, base); got != base {
		t.Fatal("64-bit target sizes were replaced")
	}
	if got := targetTypeSizes(arm, nil); got != nil {
		t.Fatal("nil sizes were replaced")
	}
}

func TestWasmNestedStructTypeSizes(t *testing.T) {
	common := types.NewStruct([]*types.Var{
		types.NewField(token.NoPos, nil, "Name", types.Typ[types.String], false),
		types.NewField(token.NoPos, nil, "ID", types.Typ[types.Int32], false),
	}, nil)
	fields := []*types.Var{
		types.NewField(token.NoPos, nil, "Common", common, false),
		types.NewField(token.NoPos, nil, "Elem", types.Typ[types.Int32], false),
	}
	for _, profile := range []crosscompile.WasmProfile{
		crosscompile.WasmProfileJ32,
		crosscompile.WasmProfileJ64,
		crosscompile.WasmProfileW32,
	} {
		t.Run(string(profile), func(t *testing.T) {
			sizes := effectiveTypeSizes(nil, profile)
			if got := sizes.Sizeof(common); got != 24 {
				t.Errorf("nested struct size = %d, want 24 including tail padding", got)
			}
			if got := sizes.Offsetsof(fields)[1]; got != 24 {
				t.Errorf("following field offset = %d, want 24", got)
			}
			outer := types.NewStruct(fields, nil)
			if got := sizes.Sizeof(outer); got != 32 {
				t.Errorf("outer struct size = %d, want 32", got)
			}
			if got := sizes.Sizeof(types.NewArray(outer, 2)); got != 64 {
				t.Errorf("outer struct array size = %d, want 64", got)
			}
		})
	}
}

func TestEmscriptenCTypeSourceSelection(t *testing.T) {
	runtimeDir := filepath.Join(env.LLGoRuntimeDir(), "internal", "clite")
	for _, test := range []struct {
		name, tag, want, omit string
	}{
		{"wasm32", "llgo.wasm.emscripten", "ctypes_wasm.go", "ctypes_wasm_memory64.go"},
		{"Memory64", "llgo.wasm.emscripten.memory64", "ctypes_wasm_memory64.go", "ctypes_wasm.go"},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := gobuild.Default
			ctx.GOOS = "js"
			ctx.GOARCH = "wasm"
			ctx.BuildTags = []string{"llgo", test.tag}
			pkg, err := ctx.ImportDir(runtimeDir, 0)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Contains(pkg.GoFiles, test.want) {
				t.Errorf("GoFiles %v do not contain %s", pkg.GoFiles, test.want)
			}
			if slices.Contains(pkg.GoFiles, test.omit) {
				t.Errorf("GoFiles %v unexpectedly contain %s", pkg.GoFiles, test.omit)
			}
		})
	}
}

func TestWasmRuntimeBackendSelection(t *testing.T) {
	runtimeDir := filepath.Join(env.LLGoRuntimeDir(), "internal", "runtime")
	for _, test := range []struct {
		name, goos, goarch string
		tags               []string
		want, omit         []string
	}{
		{
			name: "raw JS and Emscripten profiles", goos: "js", goarch: "wasm", tags: []string{"llgo", "nogc"},
			want: []string{"g_wasm.go", "os_wasm.go", "proc_wasm.go", "runqueue_wasm.go", "fatal_emscripten.go", "local_context_baremetal.go"},
			omit: []string{"g_tls.go", "os_pthread.go", "proc_pthread.go", "fatal_default.go", "local_context_tls.go"},
		},
		{
			name: "multi-worker WASI", goos: "wasip1", goarch: "wasm", tags: []string{"llgo", "nogc", "llgo.wasi_threads"},
			want: []string{"g_tls.go", "os_pthread.go", "proc_pthread.go", "fatal_default.go", "local_context_tls.go"},
			omit: []string{"g_wasm.go", "os_wasm.go", "proc_wasip1.go", "runqueue_wasm.go", "fatal_wasip1.go", "local_context_baremetal.go"},
		},
		{
			// The esp32c3/esp32s31 target configs resolve to GOOS=linux GOARCH=arm
			// with the TinyGo-heritage target tags; the fiber scheduler owns it.
			name: "riscv32 baremetal fiber", goos: "linux", goarch: "arm",
			tags: []string{"llgo", "baremetal", "tinygo.riscv", "tinygo.riscv32"},
			want: []string{
				"proc_fiber_baremetal.go", "chan_sync_baremetal.go", "proc_baremetal.go",
				"proc.go", "g_global.go", "z_baremetal.go",
			},
			omit: []string{
				"proc_pthread.go", "os_pthread.go", "chan_sync_hosted.go", "chan_sync_darwin.go",
				"proc_baremetal_count.go", "goexit_baremetal_pthread.go", "proc_wasm.go",
			},
		},
		{
			// nogc keeps the riscv32 target on the single-context pthread path;
			// the fallback counting and Goexit files must cover this combination.
			name: "riscv32 baremetal fiber nogc", goos: "linux", goarch: "arm",
			tags: []string{"llgo", "baremetal", "tinygo.riscv", "tinygo.riscv32", "nogc"},
			want: []string{
				"proc_pthread.go", "os_pthread.go", "chan_sync_hosted.go", "proc_baremetal.go",
				"proc_baremetal_count.go", "goexit_baremetal_pthread.go", "g_global.go", "z_baremetal.go",
			},
			omit: []string{"proc_fiber_baremetal.go", "chan_sync_baremetal.go", "proc_wasm.go"},
		},
		{
			// Without the llgo tag the plain-Go hosted selection must still
			// compile: the fiber files stay out and the fallback files cover
			// the baremetal-tagged build.
			name: "riscv32 baremetal without llgo", goos: "linux", goarch: "arm",
			tags: []string{"baremetal", "tinygo.riscv", "tinygo.riscv32"},
			want: []string{
				"proc_pthread.go", "proc_baremetal.go", "proc_baremetal_count.go",
				"goexit_baremetal_pthread.go", "g_global.go", "z_baremetal.go",
			},
			omit: []string{"proc_fiber_baremetal.go", "chan_sync_baremetal.go", "proc_wasm.go"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := gobuild.Default
			ctx.GOOS = test.goos
			ctx.GOARCH = test.goarch
			ctx.BuildTags = test.tags
			pkg, err := ctx.ImportDir(runtimeDir, 0)
			if err != nil {
				t.Fatal(err)
			}
			selected := make(map[string]bool, len(pkg.GoFiles)+len(pkg.CgoFiles))
			for _, name := range append(pkg.GoFiles, pkg.CgoFiles...) {
				selected[name] = true
			}
			for _, name := range test.want {
				if !selected[name] {
					t.Errorf("%s was not selected; GoFiles=%v", name, pkg.GoFiles)
				}
			}
			for _, name := range test.omit {
				if selected[name] {
					t.Errorf("%s was unexpectedly selected", name)
				}
			}
		})
	}
}

func TestWasmStandardRuntimeBackendSelection(t *testing.T) {
	runtimeDir := filepath.Join(env.LLGoRuntimeDir(), "internal", "lib", "runtime")
	ctx := gobuild.Default
	ctx.GOOS = "wasip1"
	ctx.GOARCH = "wasm"
	ctx.BuildTags = []string{"llgo", "nogc"}
	pkg, err := ctx.ImportDir(runtimeDir, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"link_wasm_llgo.go", "nanotime_wasm_llgo.go", "poll_wasip1_llgo.go", "time_wasm_llgo.go"} {
		if !slices.Contains(pkg.GoFiles, want) {
			t.Errorf("%s was not selected; GoFiles=%v", want, pkg.GoFiles)
		}
	}
}

// TestBaremetalSyncBackendSelection pins the sync and time backend file sets
// for every target combination: the fiber scheduler compiles the fiber-backed
// semaphore, pool and time hooks, while nogc, non-llgo, xtensa, wasip1 and
// hosted builds keep their existing backends — the pthread fallback whose
// pthread_once is a libnosys stub only on the fiber targets, or the wasm wait
// queues.
func TestBaremetalSyncBackendSelection(t *testing.T) {
	runtimeDir := filepath.Join(env.LLGoRuntimeDir(), "internal", "lib", "runtime")
	for _, test := range []struct {
		name, goos, goarch string
		tags               []string
		releaseMinor       int // when nonzero, pin gobuild release tags at go1.<N>
		want, omit         []string
	}{
		{
			name: "riscv32 baremetal fiber", goos: "linux", goarch: "arm",
			tags: []string{"llgo", "baremetal", "tinygo.riscv", "tinygo.riscv32", "esp32c3", "esp"},
			want: []string{
				"sema_baremetal_llgo.go", "sync_pool_baremetal_llgo.go",
				// The synctest semaphore wrapper and pool cleanup registration
				// stay on the fiber targets and bind to the fiber backend.
				"synctest_sema_llgo.go", "sync_runtime_llgo.go",
			},
			omit: []string{
				"sema_llgo.go", "sema_cond_llgo.go", "sync_pool_llgo.go",
				"sema_wasm_llgo.go", "sema_wasm_single_llgo.go", "sema_address_llgo.go",
			},
		},
		{
			name: "riscv32 baremetal fiber nogc", goos: "linux", goarch: "arm",
			tags: []string{"llgo", "baremetal", "tinygo.riscv", "tinygo.riscv32", "nogc"},
			want: []string{"sema_llgo.go", "sema_cond_llgo.go", "sync_pool_llgo.go"},
			omit: []string{"sema_baremetal_llgo.go", "sync_pool_baremetal_llgo.go", "sema_wasm_llgo.go"},
		},
		{
			name: "riscv32 baremetal without llgo", goos: "linux", goarch: "arm",
			tags: []string{"baremetal", "tinygo.riscv", "tinygo.riscv32"},
			want: []string{"sema_llgo.go", "sema_cond_llgo.go", "sync_pool_llgo.go"},
			omit: []string{"sema_baremetal_llgo.go", "sync_pool_baremetal_llgo.go"},
		},
		{
			name: "xtensa baremetal keeps pthread fallback", goos: "linux", goarch: "arm",
			tags: []string{"llgo", "baremetal", "tinygo.xtensa", "esp32"},
			want: []string{"sema_llgo.go", "sema_cond_llgo.go", "sync_pool_llgo.go"},
			omit: []string{"sema_baremetal_llgo.go", "sync_pool_baremetal_llgo.go"},
		},
		{
			name: "hosted darwin keeps pthread fallback", goos: "darwin", goarch: "arm64",
			tags: []string{"llgo"},
			want: []string{"sema_llgo.go", "sema_cond_llgo.go", "sync_pool_llgo.go"},
			omit: []string{"sema_baremetal_llgo.go", "sync_pool_baremetal_llgo.go", "sema_wasm_llgo.go"},
		},
		{
			name: "hosted linux keeps pthread fallback", goos: "linux", goarch: "amd64",
			tags: []string{"llgo"},
			want: []string{"sema_llgo.go", "sync_pool_llgo.go"},
			omit: []string{"sema_cond_llgo.go", "sema_baremetal_llgo.go", "sync_pool_baremetal_llgo.go"},
		},
		{
			name: "wasm single worker keeps wasm backend", goos: "js", goarch: "wasm",
			tags: []string{"llgo"},
			want: []string{"sema_wasm_llgo.go", "sema_wasm_single_llgo.go", "sync_pool_llgo.go"},
			omit: []string{"sema_llgo.go", "sema_cond_llgo.go", "sema_baremetal_llgo.go", "sync_pool_baremetal_llgo.go"},
		},
		{
			// With wasi threads the pthread-backed sema and its address map stay
			// selected and the wasm wait queues stay out.
			name: "wasi threads keeps pthread fallback", goos: "wasip1", goarch: "wasm",
			tags: []string{"llgo", "llgo.wasi_threads"},
			want: []string{"sema_llgo.go", "sema_address_llgo.go", "sync_pool_llgo.go"},
			omit: []string{"sema_wasm_llgo.go", "sema_wasm_single_llgo.go", "sema_baremetal_llgo.go", "sync_pool_baremetal_llgo.go"},
		},
		{
			name: "wasip1 without threads keeps wasm backend", goos: "wasip1", goarch: "wasm",
			tags: []string{"llgo"},
			want: []string{"sema_wasm_llgo.go", "sema_wasm_single_llgo.go", "sync_pool_llgo.go"},
			omit: []string{"sema_llgo.go", "sema_address_llgo.go", "sema_cond_llgo.go", "sema_baremetal_llgo.go", "sync_pool_baremetal_llgo.go"},
		},
		{
			// go1.24 stdlib WaitGroup still waits through runtime_Semacquire; the
			// dedicated WaitGroup semaphore hooks appear from go1.25.
			name: "go1.24 keeps pre-waitgroup sema hooks", goos: "js", goarch: "wasm",
			tags:         []string{"llgo"},
			releaseMinor: 24,
			want:         []string{"sema_wasm_llgo.go", "sema_waitgroup_go124_wasm_llgo.go"},
			omit:         []string{"sema_waitgroup_go125_wasm_llgo.go"},
		},
		{
			name: "go1.25 selects waitgroup sema hooks", goos: "js", goarch: "wasm",
			tags:         []string{"llgo"},
			releaseMinor: 25,
			want:         []string{"sema_wasm_llgo.go", "sema_waitgroup_go125_wasm_llgo.go"},
			omit:         []string{"sema_waitgroup_go124_wasm_llgo.go"},
		},
		{
			// The fiber targets run the cycle-clock time hooks: a scheduler-
			// parked time.Sleep and a real monotonic nanotime.
			name: "riscv32 baremetal fiber time hooks", goos: "linux", goarch: "arm",
			tags: []string{"llgo", "baremetal", "tinygo.riscv", "tinygo.riscv32", "esp32c3", "esp"},
			want: []string{"time_fiber_baremetal_llgo.go"},
			omit: []string{"time_baremetal_llgo.go"},
		},
		{
			// Before go1.23 the baremetal time hooks are the legacy timer
			// stubs; the fiber hooks require the go1.23+ timer shape.
			name: "pre-go1.23 baremetal keeps legacy timer hooks", goos: "linux", goarch: "arm",
			tags:         []string{"llgo", "baremetal", "tinygo.riscv", "tinygo.riscv32", "esp32c3", "esp"},
			releaseMinor: 22,
			want:         []string{"time_baremetal_legacy_llgo.go"},
			omit:         []string{"time_baremetal_llgo.go", "time_fiber_baremetal_llgo.go"},
		},
		{
			// Every other baremetal combination keeps the degenerate time
			// hooks (zero wall clock, no-op Sleep, constant nanotime).
			name: "riscv32 baremetal nogc keeps degenerate time hooks", goos: "linux", goarch: "arm",
			tags: []string{"llgo", "baremetal", "tinygo.riscv", "tinygo.riscv32", "nogc"},
			want: []string{"time_baremetal_llgo.go"},
			omit: []string{"time_fiber_baremetal_llgo.go"},
		},
		{
			name: "xtensa baremetal keeps degenerate time hooks", goos: "linux", goarch: "arm",
			tags: []string{"llgo", "baremetal", "tinygo.xtensa", "esp32"},
			want: []string{"time_baremetal_llgo.go"},
			omit: []string{"time_fiber_baremetal_llgo.go"},
		},
		{
			name: "hosted darwin keeps degenerate baremetal time hooks out", goos: "darwin", goarch: "arm64",
			tags: []string{"llgo"},
			omit: []string{"time_baremetal_llgo.go", "time_fiber_baremetal_llgo.go"},
		},
		{
			name: "wasm keeps degenerate baremetal time hooks out", goos: "js", goarch: "wasm",
			tags: []string{"llgo"},
			omit: []string{"time_baremetal_llgo.go", "time_fiber_baremetal_llgo.go"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := gobuild.Default
			ctx.GOOS = test.goos
			ctx.GOARCH = test.goarch
			ctx.BuildTags = test.tags
			if test.releaseMinor != 0 {
				tags := make([]string, 0, test.releaseMinor)
				for minor := 1; minor <= test.releaseMinor; minor++ {
					tags = append(tags, fmt.Sprintf("go1.%d", minor))
				}
				ctx.ReleaseTags = tags
			}
			pkg, err := ctx.ImportDir(runtimeDir, 0)
			if err != nil {
				t.Fatal(err)
			}
			selected := make(map[string]bool, len(pkg.GoFiles))
			for _, name := range pkg.GoFiles {
				selected[filepath.Base(name)] = true
			}
			for _, name := range test.want {
				if !selected[name] {
					t.Errorf("%s was not selected; GoFiles=%v", name, pkg.GoFiles)
				}
			}
			for _, name := range test.omit {
				if selected[name] {
					t.Errorf("%s was unexpectedly selected", name)
				}
			}
		})
	}

	// The cycle clock's calibration files live in internal/runtime, one ring
	// per chip next to the clock and sleeper implementations. Selecting the
	// file is the BaremetalCycleClock gate: esp32s31 = true (esp-emu models
	// its cycle CSR), esp32c3/default = false (no emulated clock), and the
	// whole ring disappears under nogc.
	coreDir := filepath.Join(env.LLGoRuntimeDir(), "internal", "runtime")
	for _, test := range []struct {
		name, goos, goarch string
		tags               []string
		want, omit         []string
	}{
		{
			name: "esp32s31 clock ring with live cycle clock", goos: "linux", goarch: "arm",
			tags: []string{"llgo", "baremetal", "tinygo.riscv", "tinygo.riscv32", "esp32s31", "esp"},
			want: []string{
				"clock_fiber_baremetal.go", "sleep_fiber_baremetal.go",
				"timer_fiber_baremetal.go",
				"z_clock_files_fiber.go", "z_clock_freq_esp32s31.go",
			},
			omit: []string{
				"z_clock_files_default.go", "z_clock_freq_esp32c3.go", "z_clock_freq_default.go",
			},
		},
		{
			// Same file ring as esp32s31, but the chip gate (BaremetalCycleClock
			// = false) keeps the callback timer list empty: the time hooks stay
			// on the degenerate stubs and only the sleeper path engages.
			name: "esp32c3 clock ring gates the CSR feed off", goos: "linux", goarch: "arm",
			tags: []string{"llgo", "baremetal", "tinygo.riscv", "tinygo.riscv32", "esp32c3", "esp"},
			want: []string{
				"clock_fiber_baremetal.go", "sleep_fiber_baremetal.go",
				"timer_fiber_baremetal.go",
				"z_clock_files_fiber.go", "z_clock_freq_esp32c3.go",
			},
			omit: []string{
				"z_clock_files_default.go", "z_clock_freq_esp32s31.go", "z_clock_freq_default.go",
			},
		},
		{
			name: "generic riscv32 fiber takes default clock ring", goos: "linux", goarch: "arm",
			tags: []string{"llgo", "baremetal", "tinygo.riscv", "tinygo.riscv32"},
			want: []string{
				"clock_fiber_baremetal.go", "sleep_fiber_baremetal.go",
				"timer_fiber_baremetal.go",
				"z_clock_files_fiber.go", "z_clock_freq_default.go",
			},
			omit: []string{
				"z_clock_files_default.go", "z_clock_freq_esp32c3.go", "z_clock_freq_esp32s31.go",
			},
		},
		{
			name: "nogc compiles no cycle clock", goos: "linux", goarch: "arm",
			tags: []string{"llgo", "baremetal", "tinygo.riscv", "tinygo.riscv32", "nogc"},
			want: []string{"z_clock_files_default.go"},
			omit: []string{
				"clock_fiber_baremetal.go", "sleep_fiber_baremetal.go", "timer_fiber_baremetal.go",
				"z_clock_files_fiber.go",
				"z_clock_freq_default.go", "z_clock_freq_esp32c3.go", "z_clock_freq_esp32s31.go",
			},
		},
	} {
		t.Run("clock/"+test.name, func(t *testing.T) {
			ctx := gobuild.Default
			ctx.GOOS = test.goos
			ctx.GOARCH = test.goarch
			ctx.BuildTags = test.tags
			pkg, err := ctx.ImportDir(coreDir, 0)
			if err != nil {
				t.Fatal(err)
			}
			selected := make(map[string]bool, len(pkg.GoFiles))
			for _, name := range pkg.GoFiles {
				selected[filepath.Base(name)] = true
			}
			for _, name := range test.want {
				if !selected[name] {
					t.Errorf("%s was not selected; GoFiles=%v", name, pkg.GoFiles)
				}
			}
			for _, name := range test.omit {
				if selected[name] {
					t.Errorf("%s was unexpectedly selected", name)
				}
			}
		})
	}
}

func TestWindowsRuntimeSyscallVersionSelection(t *testing.T) {
	runtimeDir := filepath.Join(env.LLGoRuntimeDir(), "internal", "lib", "runtime")
	releaseTags := func(lastMinor int) []string {
		tags := make([]string, lastMinor)
		for minor := 1; minor <= lastMinor; minor++ {
			tags[minor-1] = fmt.Sprintf("go1.%d", minor)
		}
		return tags
	}

	for _, test := range []struct {
		name         string
		lastMinor    int
		wantPreGo126 bool
	}{
		{name: "go1.25", lastMinor: 25, wantPreGo126: true},
		{name: "go1.26", lastMinor: 26, wantPreGo126: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := gobuild.Default
			ctx.GOOS = "windows"
			ctx.GOARCH = "amd64"
			ctx.BuildTags = []string{"llgo"}
			ctx.ReleaseTags = releaseTags(test.lastMinor)

			for name, want := range map[string]bool{
				"syscall_windows_llgo.go":           true,
				"syscall_windows_pre_go126_llgo.go": test.wantPreGo126,
			} {
				got, err := ctx.MatchFile(runtimeDir, name)
				if err != nil {
					t.Fatal(err)
				}
				if got != want {
					t.Errorf("MatchFile(%q) = %v, want %v", name, got, want)
				}
			}
		})
	}
}

func TestBaremetalRuntimeAvoidsLocalityDirectives(t *testing.T) {
	for _, relative := range []string{
		filepath.Join("internal", "runtime"),
		filepath.Join("internal", "lib", "runtime"),
	} {
		t.Run(relative, func(t *testing.T) {
			dir := filepath.Join(env.LLGoRuntimeDir(), relative)
			ctx := gobuild.Default
			ctx.BuildTags = []string{"llgo", "baremetal"}
			pkg, err := ctx.ImportDir(dir, 0)
			if err != nil {
				t.Fatal(err)
			}
			for _, name := range append(pkg.GoFiles, pkg.CgoFiles...) {
				content, err := os.ReadFile(filepath.Join(dir, name))
				if err != nil {
					t.Fatal(err)
				}
				if bytes.Contains(content, []byte("//llgointernal:tls")) || bytes.Contains(content, []byte("//llgointernal:gls")) {
					t.Fatalf("bare-metal runtime selected locality directive in %s", name)
				}
			}
		})
	}
}

func TestBaremetalRuntimeKeepsSchedulerFreeLifecycleStubs(t *testing.T) {
	runtimeDir := filepath.Join(env.LLGoRuntimeDir(), "internal", "runtime")
	ctx := gobuild.Default
	ctx.GOOS = "linux"
	ctx.GOARCH = "arm"
	ctx.BuildTags = []string{"llgo", "baremetal"}
	pkg, err := ctx.ImportDir(runtimeDir, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(pkg.GoFiles, "cleanup_baremetal.go") {
		t.Fatalf("bare-metal runtime did not select lifecycle stubs; GoFiles=%v", pkg.GoFiles)
	}
	if slices.Contains(pkg.GoFiles, "cleanup_wasm.go") {
		t.Fatalf("bare-metal runtime selected WebAssembly lifecycle implementation; GoFiles=%v", pkg.GoFiles)
	}
}

func TestNeedsLinuxExportDynamic(t *testing.T) {
	t.Setenv(llgoFuncInfo, "")
	ctx := &context{buildConf: &Config{Goos: "linux", BuildMode: BuildModeExe}}
	if !needsLinuxExportDynamic(ctx) {
		t.Fatal("linux funcinfo executable should export dynamic symbols")
	}
	if got := linuxExportDynamicArgs(ctx); strings.Join(got, " ") != "-Wl,--export-dynamic-symbol=main.* -Wl,--export-dynamic-symbol=command-line-arguments.*" {
		t.Fatalf("linuxExportDynamicArgs = %v", got)
	}
	sites := true
	ctx.linkRuntimeSites = &sites
	if got := linuxExportDynamicArgs(ctx); got != nil {
		t.Fatalf("entry sites should not need dynamic exports: %v", got)
	}
	ctx.buildConf.PCLNMode = PCLNExternal
	if needsLinuxExportDynamic(ctx) {
		t.Fatal("external PCLN should not need dynamic exports")
	}
	ctx.buildConf.PCLNMode = PCLNEmbedded
	sites = false
	t.Setenv(llgoFuncInfo, "0")
	if needsLinuxExportDynamic(ctx) {
		t.Fatal("LLGO_FUNCINFO=0 should disable dynamic symbol export")
	}
	if got := linuxExportDynamicArgs(ctx); got != nil {
		t.Fatalf("disabled linuxExportDynamicArgs = %v, want nil", got)
	}
	t.Setenv(llgoFuncInfo, "1")
	ctx.buildConf.Goos = "darwin"
	if needsLinuxExportDynamic(ctx) {
		t.Fatal("non-linux executable should not export dynamic symbols for funcinfo")
	}
	ctx.buildConf.Goos = "linux"
	ctx.buildConf.Target = "wasi"
	if needsLinuxExportDynamic(ctx) {
		t.Fatal("named targets should not force host linux dynamic symbol export")
	}
	ctx.buildConf.Target = ""
	for _, mode := range []BuildMode{BuildModeCShared, BuildModeCArchive} {
		ctx.buildConf.BuildMode = mode
		if needsLinuxExportDynamic(ctx) {
			t.Fatalf("%s should not use executable export policy", mode)
		}
	}
}

func TestIsFuncInfoEnabled(t *testing.T) {
	t.Setenv(llgoFuncInfo, "")
	if !IsFuncInfoEnabled() {
		t.Fatal("funcinfo should be enabled by default")
	}
	t.Setenv(llgoFuncInfo, "0")
	if IsFuncInfoEnabled() {
		t.Fatal("LLGO_FUNCINFO=0 should disable funcinfo")
	}
	t.Setenv(llgoFuncInfo, "1")
	if !IsFuncInfoEnabled() {
		t.Fatal("LLGO_FUNCINFO=1 should enable funcinfo")
	}
}

func TestLinkedModuleGlobalsSkipsDeclarations(t *testing.T) {
	if got := linkedModuleGlobals(nil); got != nil {
		t.Fatalf("empty linked globals = %#v, want nil", got)
	}
	if got := linkedModuleGlobals([]Package{&aPackage{}}); len(got) != 0 {
		t.Fatalf("backend-free linked globals = %#v, want empty", got)
	}

	prog := llssa.NewProgram(nil)
	lpkg := prog.NewPackage("example.com/p", "example.com/p")
	mod := lpkg.Module()
	i32 := mod.Context().Int32Type()

	defined := llvm.AddGlobal(mod, i32, "example.com/p.defined")
	defined.SetInitializer(llvm.ConstInt(i32, 1, false))
	llvm.AddGlobal(mod, i32, "example.com/p.declared")

	got := linkedModuleGlobals([]Package{{LPkg: lpkg}})
	if _, ok := got["example.com/p.defined"]; !ok {
		t.Fatalf("linkedModuleGlobals missing defined global: %#v", got)
	}
	if _, ok := got["example.com/p.declared"]; ok {
		t.Fatalf("linkedModuleGlobals should skip external declarations: %#v", got)
	}
}

func mockRun(args []string, cfg *Config) {
	defer mockable.DisableMock()
	mockable.EnableMock()

	var panicVal interface{}
	defer func() {
		if r := recover(); r != nil {
			// Ignore mocked os.Exit
			if s, ok := r.(string); ok && s == "exit" {
				return
			}
			panicVal = r
		}
		if panicVal != nil {
			panic(panicVal)
		}
	}()

	// Only set OutFile for modes that don't support multiple packages,
	// or when OutFile is not already set
	if cfg.OutFile == "" && (cfg.Mode == ModeBuild || cfg.Mode == ModeRun) {
		file, _ := os.CreateTemp("", "llgo-*")
		cfg.OutFile = file.Name()
		file.Close()
		defer os.Remove(cfg.OutFile)
	}

	if _, err := Do(args, cfg); err != nil {
		panic(err)
	}
}

func TestRun(t *testing.T) {
	mockRun([]string{"../../cl/_testgo/print"}, &Config{Mode: ModeRun})
}

func TestTest(t *testing.T) {
	// FIXME(zzy): with builtin package test in a llgo test ./... will cause duplicate symbol error
	mockRun([]string{"../../cl/_testgo/runtest"}, &Config{Mode: ModeTest})
}

func TestExtest(t *testing.T) {
	originalStdout := os.Stdout
	defer func() { os.Stdout = originalStdout }()

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe failed: %v", err)
	}
	os.Stdout = w
	outputChan := make(chan string)
	go func() {
		var data bytes.Buffer
		io.Copy(&data, r)
		outputChan <- data.String()
	}()

	// ModuleHook forces the coordinator backend. Count the shared package
	// through tracing so the same build also exercises the native parallel DAG.
	trace := filepath.Join(t.TempDir(), "build.json")
	conf := &Config{Mode: ModeTest, BuildParallelism: 2, BuildTrace: trace}
	mockRun([]string{"../../cl/_testgo/runextest/..."}, conf)

	w.Close()
	got := <-outputChan
	data, err := os.ReadFile(trace)
	if err != nil {
		t.Fatal(err)
	}
	var events []buildTraceEvent
	if err := json.Unmarshal(data, &events); err != nil {
		t.Fatal(err)
	}
	var testingBuilds int
	var isolated bool
	for _, event := range events {
		if event.Phase != "X" {
			continue
		}
		if event.Name == "backend+publish testing" {
			testingBuilds++
		}
		if event.Args["class"] == "isolated" {
			isolated = true
		}
	}
	if !isolated {
		t.Error("native test DAG did not use the isolated backend")
	}
	if testingBuilds != 1 {
		t.Errorf("testing package builds = %d, want 1 shared build", testingBuilds)
	}
	if strings.Contains(got, "PASS\n") {
		t.Errorf("non-verbose package-list mode exposed successful test output:\n%s", got)
	}
	for _, pkg := range []string{
		"github.com/xgo-dev/llgo/cl/_testgo/runextest",
		"github.com/xgo-dev/llgo/cl/_testgo/runextest/bar",
		"github.com/xgo-dev/llgo/cl/_testgo/runextest/bar/barinner",
		"github.com/xgo-dev/llgo/cl/_testgo/runextest/foo",
	} {
		if !strings.Contains(got, "ok  \t"+pkg+"\t") {
			t.Errorf("output does not contain result for %s:\n%s", pkg, got)
		}
	}
}

func TestExtestNativeTestDAGFailFast(t *testing.T) {
	mockRun([]string{"../../cl/_testgo/runextest/..."}, &Config{
		Mode:              ModeTest,
		BuildParallelism:  2,
		RunArgs:           []string{"-test.not-a-real-flag"},
		TestRunSequential: true,
		TestFailFast:      true,
	})
	if got := mockable.ExitCode(); got != 1 {
		t.Fatalf("mocked exit code = %d, want 1", got)
	}
}

func TestCmpTest(t *testing.T) {
	mockRun([]string{"../../cl/_testgo/runtest"}, &Config{Mode: ModeCmpTest})
}

func TestFilterTestPackages(t *testing.T) {
	pkg := func(id string) *packages.Package {
		return &packages.Package{ID: id}
	}

	t.Run("empty after filtering", func(t *testing.T) {
		initial := []*packages.Package{
			pkg("github.com/xgo-dev/llgo/chore/ardump"),
			pkg("github.com/xgo-dev/llgo/chore/ardump [github.com/xgo-dev/llgo/chore/ardump.test]"),
		}
		filtered, err := filterTestPackages(initial, "")
		if err != nil {
			t.Fatalf("filterTestPackages returned unexpected error: %v", err)
		}
		if len(filtered) != 0 {
			t.Fatalf("len(filtered) = %d, want 0", len(filtered))
		}
	})

	t.Run("retain test packages", func(t *testing.T) {
		initial := []*packages.Package{
			pkg("foo"),
			pkg("foo.test"),
		}
		filtered, err := filterTestPackages(initial, "")
		if err != nil {
			t.Fatalf("filterTestPackages returned unexpected error: %v", err)
		}
		if len(filtered) != 1 {
			t.Fatalf("len(filtered) = %d, want 1", len(filtered))
		}
		if filtered[0].ID != "foo.test" {
			t.Fatalf("filtered[0].ID = %q, want %q", filtered[0].ID, "foo.test")
		}
	})

	t.Run("multiple test packages with output file", func(t *testing.T) {
		initial := []*packages.Package{
			pkg("a.test"),
			pkg("b.test"),
		}
		_, err := filterTestPackages(initial, "/tmp/out")
		if err == nil {
			t.Fatal("expected error for -o with multiple test packages, got nil")
		}
		if !strings.Contains(err.Error(), "cannot use -o flag with multiple packages") {
			t.Fatalf("unexpected error: %v", err)
		}
	})
}

const (
	rewriteMainPkg = "github.com/xgo-dev/llgo/cl/_testgo/rewrite"
	rewriteDepPkg  = rewriteMainPkg + "/dep"
	rewriteDirPath = "../../cl/_testgo/rewrite"
)

func TestAddDefaultRuntimeGlobalsUsesSourceGOROOTVersion(t *testing.T) {
	conf := &Config{}
	addDefaultRuntimeGlobals(conf, "/go/root", "go1.21.13")
	runtimeVars := conf.GlobalRewrites["runtime"]
	if got := runtimeVars["defaultGOROOT"]; got != "/go/root" {
		t.Fatalf("defaultGOROOT = %q, want source GOROOT", got)
	}
	if got := runtimeVars["buildVersion"]; got != "go1.21.13" {
		t.Fatalf("buildVersion = %q, want source GOROOT GOVERSION", got)
	}
}

func TestAddDefaultRuntimeGlobalsKeepsExistingRewrites(t *testing.T) {
	conf := &Config{}
	addGlobalString(conf, "runtime.defaultGOROOT=custom-root", nil)
	addGlobalString(conf, "runtime.buildVersion=custom-version", nil)
	addDefaultRuntimeGlobals(conf, "/go/root", "go1.21.13")
	runtimeVars := conf.GlobalRewrites["runtime"]
	if got := runtimeVars["defaultGOROOT"]; got != "custom-root" {
		t.Fatalf("defaultGOROOT = %q, want existing rewrite", got)
	}
	if got := runtimeVars["buildVersion"]; got != "custom-version" {
		t.Fatalf("buildVersion = %q, want existing rewrite", got)
	}
}

func TestLdFlagsRewriteVars(t *testing.T) {
	buildRewriteBinary(t, false, "build-main", "build-pkg")
	buildRewriteBinary(t, false, "rerun-main", "rerun-pkg")
}

func TestLdFlagsRewriteVarsMainAlias(t *testing.T) {
	buildRewriteBinary(t, true, "alias-main", "alias-pkg")
}

func TestLinkOptionsOmitDWARFPreservesPclntab(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("initial -s/-w backend coverage is limited to native Mach-O and ELF")
	}
	t.Setenv(llgoFuncInfo, "1")

	type linkCase struct {
		name    string
		options LinkOptions
		level   optlevel.Level
		lto     lto.Mode
	}
	tests := []linkCase{
		{name: "w", options: LinkOptions{DWARF: DWARFOmit}},
		{name: "s", options: LinkOptions{OmitSymbolTable: true}},
		{name: "s_w_false", options: LinkOptions{OmitSymbolTable: true, DWARF: DWARFPreserve}},
	}
	if runtime.GOOS == "darwin" {
		t.Setenv("LLGO_PCLNPOST", "1")
		tests = append(tests, linkCase{name: "s_oz_full", options: LinkOptions{OmitSymbolTable: true}, level: optlevel.Oz, lto: lto.Full})
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			binPath := filepath.Join(t.TempDir(), "ldflagsstrip")
			cfg := &Config{
				Mode:        ModeBuild,
				OutFile:     binPath,
				LinkOptions: tt.options,
				OptLevel:    tt.level,
				LTO:         tt.lto,
			}
			if _, err := Do([]string{"./testdata/ldflagsstrip"}, cfg); err != nil {
				t.Fatalf("ModeBuild with LinkOptions %+v failed: %v", tt.options, err)
			}
			if got, want := runBinary(t, binPath), "main.caller main.go true\n"; got != want {
				t.Fatalf("runtime symbolization with LinkOptions %+v:\nwant %q\ngot  %q", tt.options, want, got)
			}
			if runtime.GOOS == "darwin" {
				if out, err := exec.Command("codesign", "--verify", "--verbose=4", binPath).CombinedOutput(); err != nil {
					t.Fatalf("codesign verification with LinkOptions %+v: %v\n%s", tt.options, err, out)
				}
			}
			if tt.level == optlevel.Oz {
				file, err := macho.Open(binPath)
				if err != nil {
					t.Fatal(err)
				}
				defer file.Close()
				if section := file.Section("__llgo_fie"); section == nil || section.Seg != "__DATA" {
					t.Fatal("compact entry table does not share __DATA")
				}
			}
		})
	}
}

func TestLinkOptionsControlELFDWARF(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("ELF DWARF integration test")
	}
	tests := []struct {
		name      string
		options   LinkOptions
		wantDWARF bool
	}{
		{name: "omit", options: LinkOptions{DWARF: DWARFOmit}},
		{name: "preserve", options: LinkOptions{DWARF: DWARFPreserve}, wantDWARF: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			binPath := filepath.Join(t.TempDir(), "ldflagsstrip")
			cfg := &Config{Mode: ModeBuild, OutFile: binPath, LinkOptions: tt.options}
			if _, err := Do([]string{"./testdata/ldflagsstrip"}, cfg); err != nil {
				t.Fatalf("ModeBuild with LinkOptions %+v failed: %v", tt.options, err)
			}
			if got := elfHasDebugInfo(t, binPath); got != tt.wantDWARF {
				t.Fatalf("ELF DWARF with LinkOptions %+v = %v, want %v", tt.options, got, tt.wantDWARF)
			}
			_ = runBinary(t, binPath)
		})
	}
}

func TestLinkOptionsControlDarwinDebugSymbols(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Mach-O debug-symbol integration test")
	}
	tests := []struct {
		name      string
		options   LinkOptions
		wantSTABS bool
	}{
		{name: "omit", options: LinkOptions{DWARF: DWARFOmit}},
		{name: "preserve", options: LinkOptions{DWARF: DWARFPreserve}, wantSTABS: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			binPath := filepath.Join(t.TempDir(), "ldflagsstrip")
			cfg := &Config{Mode: ModeBuild, OutFile: binPath, LinkOptions: tt.options}
			if _, err := Do([]string{"./testdata/ldflagsstrip"}, cfg); err != nil {
				t.Fatalf("ModeBuild with LinkOptions %+v failed: %v", tt.options, err)
			}
			if got := machoHasStabs(t, binPath); got != tt.wantSTABS {
				t.Fatalf("Mach-O STABS with LinkOptions %+v = %v, want %v", tt.options, got, tt.wantSTABS)
			}
			_ = runBinary(t, binPath)
			if out, err := exec.Command("codesign", "--verify", "--verbose=4", binPath).CombinedOutput(); err != nil {
				t.Fatalf("codesign verification with LinkOptions %+v: %v\n%s", tt.options, err, out)
			}
		})
	}
}

func TestDarwinDWARFCacheUsesStableArchivePaths(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Mach-O debug-map integration test")
	}

	cacheDir := t.TempDir()
	oldCacheRootFunc := cacheRootFunc
	cacheRootFunc = func() string { return cacheDir }
	t.Cleanup(func() { cacheRootFunc = oldCacheRootFunc })

	binPath := filepath.Join(t.TempDir(), "ldflagsstrip")
	buildCachedArchivePaths := func() []string {
		cfg := &Config{
			Mode:        ModeBuild,
			OutFile:     binPath,
			LinkOptions: LinkOptions{DWARF: DWARFPreserve},
		}
		if _, err := Do([]string{"./testdata/ldflagsstrip"}, cfg); err != nil {
			t.Fatalf("ModeBuild with DWARF failed: %v", err)
		}
		f, err := macho.Open(binPath)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if f.Symtab == nil {
			t.Fatal("Mach-O has no symbol table")
		}

		const nOSO = 0x66
		cachePrefix := filepath.Join(cacheDir, cacheBuildDirName) + string(os.PathSeparator)
		var paths []string
		for _, sym := range f.Symtab.Syms {
			if sym.Type == nOSO && strings.HasPrefix(sym.Name, cachePrefix) {
				paths = append(paths, sym.Name)
			}
		}
		return paths
	}

	coldPaths := buildCachedArchivePaths()
	warmPaths := buildCachedArchivePaths()
	if len(coldPaths) == 0 {
		t.Fatal("cold build has no cache-backed N_OSO paths")
	}
	if !slices.Equal(coldPaths, warmPaths) {
		t.Fatalf("cold and warm N_OSO paths differ:\ncold: %q\nwarm: %q", coldPaths, warmPaths)
	}
}

func machoHasStabs(t *testing.T, path string) bool {
	t.Helper()
	f, err := macho.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if f.Symtab == nil {
		return false
	}
	const nStab = 0xe0
	for _, symbol := range f.Symtab.Syms {
		// Apple strip emits an N_OPT radr marker even without any DWARF.
		if symbol.Type&nStab != 0 && symbol.Type != 0x3c {
			return true
		}
	}
	return false
}

func TestDoRejectsInvalidLinkOptions(t *testing.T) {
	_, err := Do(nil, &Config{LinkOptions: LinkOptions{DWARF: DWARFMode(255)}})
	if err == nil || !strings.Contains(err.Error(), "invalid DWARF mode 255") {
		t.Fatalf("Do() error = %v, want invalid DWARF mode", err)
	}
}

func buildRewriteBinary(t *testing.T, useMainAlias bool, mainVal, depVal string) {
	t.Helper()
	binPath := filepath.Join(t.TempDir(), "rewrite")
	if runtime.GOOS == "windows" {
		binPath += ".exe"
	}

	cfg := &Config{Mode: ModeBuild, OutFile: binPath}
	mainKey := rewriteMainPkg
	var mainPkgs []string
	if useMainAlias {
		mainKey = "main"
		mainPkgs = []string{rewriteMainPkg}
	}
	mainPlain := mainVal + "-plain"
	depPlain := depVal + "-plain"
	gorootVal := "goroot-" + mainVal
	versionVal := "version-" + mainVal
	addGlobalString(cfg, mainKey+".VarName="+mainVal, mainPkgs)
	addGlobalString(cfg, mainKey+".VarPlain="+mainPlain, mainPkgs)
	addGlobalString(cfg, rewriteDepPkg+".VarName="+depVal, nil)
	addGlobalString(cfg, rewriteDepPkg+".VarPlain="+depPlain, nil)
	addGlobalString(cfg, "runtime.defaultGOROOT="+gorootVal, nil)
	addGlobalString(cfg, "runtime.buildVersion="+versionVal, nil)

	if _, err := Do([]string{rewriteDirPath}, cfg); err != nil {
		t.Fatalf("ModeBuild failed: %v", err)
	}
	got := runBinary(t, binPath)
	want := fmt.Sprintf(
		"main.VarName: %s\nmain.VarPlain: %s\ndep.VarName: %s\ndep.VarPlain: %s\nruntime.GOROOT(): %s\nruntime.Version(): %s\n",
		mainVal, mainPlain, depVal, depPlain, gorootVal, versionVal,
	)
	if got != want {
		t.Fatalf("unexpected binary output:\nwant %q\ngot  %q", want, got)
	}
}

func runBinary(t *testing.T, path string, args ...string) string {
	t.Helper()
	cmd := exec.Command(path, args...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("failed to run %s: %v\n%s", path, err, output)
	}
	return string(output)
}

func TestRunStdioNobuf(t *testing.T) {
	t.Setenv(llgoStdioNobuf, "1")
	// allocstr owns the consolidated C string/printf integration fixture.
	mockRun([]string{"../../cl/_testrt/allocstr"}, &Config{Mode: ModeRun})
}

func TestTestOutputFileLogic(t *testing.T) {
	// Test output file path determination logic for test mode
	outputDir := filepath.Join(t.TempDir(), "output")
	outputFile := filepath.Join(outputDir, "mytest.test")
	directoryOutput := outputDir + string(filepath.Separator)
	tests := []struct {
		name        string
		pkgName     string
		conf        *Config
		multiPkg    bool
		wantBase    string
		wantDir     string
		description string
	}{
		{
			name:        "compile only without -o",
			pkgName:     "mypackage.test",
			conf:        &Config{Mode: ModeTest, CompileOnly: true},
			multiPkg:    false,
			wantBase:    "mypackage.test",
			wantDir:     ".",
			description: "-c without -o: write pkg.test in current directory",
		},
		{
			name:        "with -o absolute file path",
			pkgName:     "mypackage",
			conf:        &Config{Mode: ModeTest, OutFile: outputFile, AppExt: ".test"},
			multiPkg:    false,
			wantBase:    "mytest",
			wantDir:     outputDir,
			description: "-o with absolute file path: use specified file",
		},
		{
			name:        "with -o relative file path",
			pkgName:     "mypackage",
			conf:        &Config{Mode: ModeTest, OutFile: "my.test", AppExt: ".test"},
			multiPkg:    false,
			wantBase:    "my",
			wantDir:     ".",
			description: "-o with relative file path: use specified file in current dir",
		},
		{
			name:        "with -o directory",
			pkgName:     "mypackage.test",
			conf:        &Config{Mode: ModeTest, OutFile: directoryOutput, AppExt: ".test"},
			multiPkg:    false,
			wantBase:    "mypackage.test",
			wantDir:     directoryOutput,
			description: "-o with directory: write pkg.test in that directory",
		},
		{
			name:        "default test mode",
			pkgName:     "mypackage",
			conf:        &Config{Mode: ModeTest, AppExt: ".test"},
			multiPkg:    false,
			wantBase:    "mypackage",
			wantDir:     "",
			description: "default test mode: use temp file",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			baseName, dir := determineBaseNameAndDir(tt.pkgName, tt.conf, tt.multiPkg)
			if baseName != tt.wantBase {
				t.Errorf("%s: got baseName=%q, want %q", tt.description, baseName, tt.wantBase)
			}
			if dir != tt.wantDir {
				t.Errorf("%s: got dir=%q, want %q", tt.description, dir, tt.wantDir)
			}
		})
	}
}

func TestNamedTargetCompileOnlyUsesEmulatorPath(t *testing.T) {
	tests := []struct {
		name string
		conf *Config
		want bool
	}{
		{
			name: "normal target run uses device path",
			conf: &Config{Mode: ModeRun},
		},
		{
			name: "test run without -c uses device path",
			conf: &Config{Mode: ModeTest},
		},
		{
			name: "explicit emulator uses emulator path",
			conf: &Config{Mode: ModeRun, Emulator: true},
			want: true,
		},
		{
			name: "compile only test uses non executing emulator path",
			conf: &Config{Mode: ModeTest, CompileOnly: true},
			want: true,
		},
		{
			name: "compile only is ignored outside test mode",
			conf: &Config{Mode: ModeBuild, CompileOnly: true},
		},
	}
	for _, test := range tests {
		if got := namedTargetUsesEmulatorPath(test.conf); got != test.want {
			t.Errorf("%s: namedTargetUsesEmulatorPath() = %v, want %v", test.name, got, test.want)
		}
	}
}

func TestExecuteInitialPackageLinkCompileOnlyNamedTargetDoesNotExecute(t *testing.T) {
	// Exercise the production dispatch after a successful link. A named target
	// without -emulator normally enters the flash/serial-monitor path; -c must
	// instead stop with the linked artifact in place.
	t.Setenv("LLGO_TEST_LINKER_HELPER", "write")
	output := filepath.Join(t.TempDir(), "wasm-test.mjs")
	conf := &Config{
		Mode:        ModeTest,
		Target:      "emscripten",
		CompileOnly: true,
		BuildMode:   BuildModeExe,
		Goos:        runtime.GOOS,
		Goarch:      runtime.GOARCH,
		PCLNMode:    PCLNNone,
		// This post-link test bypasses config resolution. Its linker helper
		// writes an opaque fixture, so use the resolved no-DWARF artifact mode.
		DebugArtifactMode: DebugArtifactNone,
	}
	ctx := &context{
		mode:      ModeTest,
		buildConf: conf,
		crossCompile: crosscompile.Export{
			CC: os.Args[0],
		},
	}
	link := &initialPackageLink{
		pkg: &packages.Package{
			Dir:     t.TempDir(),
			PkgPath: "example.com/wasm-test.test",
		},
		conf:    conf,
		outFmts: &OutFmtDetails{Out: output},
		plan:    &mainLinkPlan{outputPath: output},
	}

	program, err := executeInitialPackageLink(ctx, link, false, false)
	if err != nil {
		t.Fatalf("compile-only named target tried to execute: %v", err)
	}
	if program != nil {
		t.Fatalf("compile-only named target returned runnable program: %+v", program)
	}
	if data, err := os.ReadFile(output); err != nil || string(data) != "linked" {
		t.Fatalf("linked output = %q, %v", data, err)
	}
	// Executed emulator tests must join the same output-aware test batch as
	// native programs. The linker helper writes an opaque artifact, so any
	// attempt to launch it here would fail this assertion.
	conf.CompileOnly, conf.Emulator = false, true
	ctx.crossCompile.Emulator = "host-runner {}"
	link.plan = &mainLinkPlan{outputPath: output}
	program, err = executeInitialPackageLink(ctx, link, false, false)
	if err != nil || program == nil || program.runner != ctx.crossCompile.Emulator || program.pkgName != "example.com/wasm-test" {
		t.Fatalf("emulator test did not return a deferred test program: %+v, %v", program, err)
	}
}

func TestExecuteInitialPackageLinkRawWasmRunUsesHostRunner(t *testing.T) {
	t.Setenv("LLGO_TEST_LINKER_HELPER", "write")
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "runtime"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "runtime", "go.mod"), []byte("module github.com/xgo-dev/llgo/runtime\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LLGO_ROOT", root)

	// Shadow Node with a successful host runner. The test is for post-link
	// dispatch; JavaScript execution itself is covered by the wasm CI fixture.
	binDir := t.TempDir()
	nodeName := "node"
	if runtime.GOOS == "windows" {
		nodeName += ".exe"
	}
	if err := os.Link(os.Args[0], filepath.Join(binDir, nodeName)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LLGO_TEST_NODE_HELPER", "1")
	pathEnv := binDir + string(os.PathListSeparator) + os.Getenv("PATH")
	t.Setenv("PATH", pathEnv)
	commands := commandEnv{environ: withEnv(os.Environ(), "PATH="+pathEnv)}
	output := filepath.Join(t.TempDir(), "raw-gojs.wasm")
	conf := &Config{
		Mode:      ModeRun,
		BuildMode: BuildModeExe,
		Goos:      "js",
		Goarch:    "wasm",
		PCLNMode:  PCLNNone,
	}
	ctx := &context{
		mode:      ModeRun,
		buildConf: conf,
		commands:  commands,
		crossCompile: crosscompile.Export{
			CC: os.Args[0],
		},
	}
	link := &initialPackageLink{
		pkg: &packages.Package{
			Dir:     t.TempDir(),
			PkgPath: "example.com/raw-gojs",
		},
		conf:    conf,
		outFmts: &OutFmtDetails{Out: output},
		plan:    &mainLinkPlan{outputPath: output},
	}

	program, err := executeInitialPackageLink(ctx, link, true, false)
	if err != nil {
		t.Fatalf("raw GoJS run: %v", err)
	}
	if program != nil {
		t.Fatalf("raw GoJS run returned test program: %+v", program)
	}
}

func TestExecuteMainLinkNilPlan(t *testing.T) {
	if err := executeMainLink(&context{buildConf: &Config{BuildMode: BuildModeExe}}, nil, false); err == nil {
		t.Fatal("nil plan succeeded")
	}
}

func TestExecuteMainLinkPublishesEmscriptenBrowserHost(t *testing.T) {
	t.Setenv("LLGO_TEST_LINKER_HELPER", "write-html")
	root := writeFakeLLGoRoot(t, true)
	t.Setenv("LLGO_ROOT", root)
	output := filepath.Join(t.TempDir(), "main.html")
	ctx := &context{
		mode: ModeBuild,
		buildConf: &Config{
			Mode:      ModeBuild,
			BuildMode: BuildModeExe,
			Target:    "emscripten",
			Goos:      "js",
			Goarch:    "wasm",
			PCLNMode:  PCLNNone,
		},
		crossCompile: crosscompile.Export{CC: os.Args[0]},
	}
	stale := filepath.Join(filepath.Dir(output), "main.mjs")
	if err := os.WriteFile(stale, []byte("stale-wasm64-glue"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := executeMainLink(ctx, &mainLinkPlan{outputPath: output}, true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("stale main.mjs still present: %v", err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(output), wasmFSScriptName)); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(output)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), `<script src="./wasm_fs.js"></script>`) {
		t.Fatalf("HTML = %q", got)
	}
}

func TestExecuteMainLinkReportsStaleGlueError(t *testing.T) {
	t.Setenv("LLGO_TEST_LINKER_HELPER", "write-html")
	dir := t.TempDir()
	output := filepath.Join(dir, "main.html")
	stale := filepath.Join(dir, "main.mjs")
	if err := os.Mkdir(stale, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stale, "keep.txt"), []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx := &context{
		mode: ModeBuild,
		buildConf: &Config{
			Mode:      ModeBuild,
			BuildMode: BuildModeExe,
			Target:    "emscripten",
			Goos:      "js",
			Goarch:    "wasm",
			PCLNMode:  PCLNNone,
		},
		crossCompile: crosscompile.Export{CC: os.Args[0]},
	}
	err := executeMainLink(ctx, &mainLinkPlan{outputPath: output}, false)
	if err == nil || !strings.Contains(err.Error(), "stale Emscripten glue") {
		t.Fatalf("stale glue error = %v", err)
	}
}

func TestExecuteMainLinkNativeJSOutputKeepsSiblingMjs(t *testing.T) {
	t.Setenv("LLGO_TEST_LINKER_HELPER", "write")
	dir := t.TempDir()
	output := filepath.Join(dir, "app.js")
	sibling := filepath.Join(dir, "app.mjs")
	if err := os.WriteFile(sibling, []byte("unrelated"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx := &context{
		mode: ModeBuild,
		buildConf: &Config{
			Mode:      ModeBuild,
			BuildMode: BuildModeExe,
			Goos:      runtime.GOOS,
			Goarch:    runtime.GOARCH,
			PCLNMode:  PCLNNone,
		},
		crossCompile: crosscompile.Export{CC: os.Args[0]},
	}
	if err := executeMainLink(ctx, &mainLinkPlan{outputPath: output}, false); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(sibling); err != nil || string(got) != "unrelated" {
		t.Fatalf("unrelated sibling app.mjs = %q, %v", got, err)
	}
	if got, err := os.ReadFile(output); err != nil || string(got) != "linked" {
		t.Fatalf("native app.js = %q, %v", got, err)
	}
}

func TestExecuteMainLinkRejectsWasmFSJSCollision(t *testing.T) {
	t.Setenv("LLGO_TEST_LINKER_HELPER", "write")
	root := writeFakeLLGoRoot(t, true)
	t.Setenv("LLGO_ROOT", root)
	output := filepath.Join(t.TempDir(), wasmFSScriptName)
	ctx := &context{
		mode: ModeBuild,
		buildConf: &Config{
			Mode:      ModeBuild,
			BuildMode: BuildModeExe,
			Target:    "emscripten",
			Goos:      "js",
			Goarch:    "wasm",
			PCLNMode:  PCLNNone,
		},
		crossCompile: crosscompile.Export{CC: os.Args[0]},
	}
	err := executeMainLink(ctx, &mainLinkPlan{outputPath: output}, false)
	if err == nil || !strings.Contains(err.Error(), "collides") {
		t.Fatalf("collision error = %v", err)
	}
	got, readErr := os.ReadFile(output)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if string(got) == "/* shim */\n" {
		t.Fatal("colliding copy replaced the generated module with the shim")
	}
	if string(got) != "linked" {
		t.Fatalf("output = %q, want the generated module", got)
	}
}

func TestExecuteMainLinkReportsEmscriptenBrowserHostError(t *testing.T) {
	t.Setenv("LLGO_TEST_LINKER_HELPER", "write-html")
	root := writeFakeLLGoRoot(t, false)
	t.Setenv("LLGO_ROOT", root)
	output := filepath.Join(t.TempDir(), "main.html")
	ctx := &context{
		mode: ModeBuild,
		buildConf: &Config{
			Mode:      ModeBuild,
			BuildMode: BuildModeExe,
			Target:    "emscripten",
			Goos:      "js",
			Goarch:    "wasm",
			PCLNMode:  PCLNNone,
		},
		crossCompile: crosscompile.Export{CC: os.Args[0]},
	}
	if err := executeMainLink(ctx, &mainLinkPlan{outputPath: output}, false); err == nil {
		t.Fatal("missing wasm_fs.js succeeded")
	}
}

func TestExecuteMainLinkReportsLinkError(t *testing.T) {
	t.Setenv("LLGO_TEST_LINKER_HELPER", "fail")
	ctx := &context{
		mode:         ModeBuild,
		buildConf:    &Config{Mode: ModeBuild, BuildMode: BuildModeExe, PCLNMode: PCLNNone},
		crossCompile: crosscompile.Export{CC: os.Args[0]},
	}
	if err := executeMainLink(ctx, &mainLinkPlan{outputPath: filepath.Join(t.TempDir(), "app")}, false); err == nil {
		t.Fatal("link failure succeeded")
	}
}

func TestExecuteMainLinkReportsPrepareOutputError(t *testing.T) {
	parent := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(parent, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	ctx := &context{
		buildConf:    &Config{BuildMode: BuildModeExe, Goos: "wasip1", Goarch: "wasm", PCLNMode: PCLNNone},
		crossCompile: crosscompile.Export{WasmPostLink: crosscompile.WasmPostLink{Asyncify: true}},
	}
	if err := executeMainLink(ctx, &mainLinkPlan{outputPath: filepath.Join(parent, "app.wasm")}, false); err == nil {
		t.Fatal("prepare output below a regular file succeeded")
	}
}

func TestExecuteMainLinkReportsWasmPostLinkError(t *testing.T) {
	t.Setenv("LLGO_TEST_LINKER_HELPER", "write")
	t.Setenv("WASMOPT", filepath.Join(t.TempDir(), "missing-wasm-opt"))
	output := filepath.Join(t.TempDir(), "app.wasm")
	conf := &Config{
		Mode:      ModeBuild,
		BuildMode: BuildModeExe,
		Goos:      "wasip1",
		Goarch:    "wasm",
		PCLNMode:  PCLNNone,
	}
	ctx := &context{
		mode:      ModeBuild,
		buildConf: conf,
		crossCompile: crosscompile.Export{
			CC:           os.Args[0],
			WasmPostLink: crosscompile.WasmPostLink{Asyncify: true},
		},
	}
	err := executeMainLink(ctx, &mainLinkPlan{outputPath: output}, false)
	if err == nil {
		t.Fatal("expected wasm-opt failure")
	}
	if !strings.Contains(err.Error(), "wasm-opt") {
		t.Fatalf("error = %v, want wasm-opt failure", err)
	}
}

func TestShouldDisableClangImplicitWasmOptOnlyForWasmClang(t *testing.T) {
	ctx := &context{
		buildConf: &Config{Goarch: "wasm"},
		crossCompile: crosscompile.Export{
			WasmPostLink: crosscompile.WasmPostLink{Asyncify: true},
		},
	}
	if !ctx.shouldDisableClangImplicitWasmOpt("clang++") {
		t.Fatal("wasm Asyncify clang link did not disable clang's implicit wasm-opt")
	}
	if ctx.shouldDisableClangImplicitWasmOpt("emcc") {
		t.Fatal("Emscripten driver should retain its own wasm-opt pipeline")
	}
	ctx.buildConf.Goarch = "arm"
	if ctx.shouldDisableClangImplicitWasmOpt("clang++") {
		t.Fatal("non-wasm clang link disabled wasm-opt")
	}
	ctx.buildConf.Goarch = "wasm"
	ctx.crossCompile.WasmPostLink.Asyncify = false
	if !ctx.shouldDisableClangImplicitWasmOpt("clang++") {
		t.Fatal("WASI threads clang link did not disable implicit wasm-opt")
	}
	ctx.crossCompile.WasmPostLink.Asyncify = true
	ctx.crossCompile.Linker = "custom-linker"
	if ctx.shouldDisableClangImplicitWasmOpt("clang++") {
		t.Fatal("explicit external linker disabled wasm-opt")
	}
	if (*context)(nil).shouldDisableClangImplicitWasmOpt("clang++") {
		t.Fatal("nil context disabled wasm-opt")
	}
}

func TestLinkerDisablesClangImplicitWasmOpt(t *testing.T) {
	for _, asyncify := range []bool{false, true} {
		t.Run(fmt.Sprintf("asyncify=%v", asyncify), func(t *testing.T) {
			for _, driver := range []string{"clang", "clang++"} {
				t.Run(driver, func(t *testing.T) {
					dir := t.TempDir()
					tool := writeBuildTestTool(t, dir, driver)
					argsFile := filepath.Join(dir, "args")
					output := filepath.Join(dir, "linked.wasm")
					t.Setenv("LLGO_TEST_LINKER_HELPER", "write")
					t.Setenv("LINK_ARGS_FILE", argsFile)

					target := crosscompile.Export{
						CC:           tool,
						WasmPostLink: crosscompile.WasmPostLink{Asyncify: asyncify},
					}
					if driver == "clang++" {
						target.CXX = tool
					}
					ctx := &context{
						buildConf:    &Config{Goarch: "wasm"},
						crossCompile: target,
					}
					if err := ctx.linker().Link("-o", output); err != nil {
						t.Fatal(err)
					}
					args, err := os.ReadFile(argsFile)
					if err != nil {
						t.Fatal(err)
					}
					if !slices.Contains(strings.Split(strings.TrimSpace(string(args)), "\n"), "--no-wasm-opt") {
						t.Fatalf("%s link args did not disable implicit wasm-opt: %q", driver, args)
					}
				})
			}
		})
	}
}

func TestClangDriverMayRunWasmOpt(t *testing.T) {
	tests := map[string]bool{
		"clang":                  true,
		"clang++":                true,
		"wasm32-unknown-clang":   true,
		"wasm32-unknown-clang++": true,
		"clang.exe":              true,
		"emcc":                   false,
		"wasm-ld":                false,
	}
	for program, want := range tests {
		if got := clangDriverMayRunWasmOpt(program); got != want {
			t.Errorf("clangDriverMayRunWasmOpt(%q) = %v, want %v", program, got, want)
		}
	}
}

func TestTestMultiplePackagesWithOutputFile(t *testing.T) {
	// Test that -o flag errors with multiple test packages
	cfg := &Config{
		Mode:    ModeTest,
		OutFile: "/tmp/output",
	}

	// Create a scenario that would have multiple test packages
	// This should error during Do() validation
	args := []string{"../../cl/_testgo/runextest/..."}
	_, err := Do(args, cfg)
	if err == nil {
		t.Fatal("Expected error when using -o flag with multiple packages, got nil")
	}
	if !strings.Contains(err.Error(), "cannot use -o flag with multiple packages") {
		t.Errorf("Expected error about -o with multiple packages, got: %v", err)
	}
}

func TestCmpTestNonexistentPatternReturnsError(t *testing.T) {
	cfg := &Config{Mode: ModeCmpTest}
	const pattern = "./this/path/does/not/exist/..."
	_, err := Do([]string{pattern}, cfg)
	if err == nil {
		t.Fatal("expected error for nonexistent cmptest pattern")
	}
	if !strings.Contains(err.Error(), pattern) {
		t.Fatalf("package diagnostic lost the requested pattern: %v", err)
	}
}

func TestParsePkgSyntaxCollectsRuntimeLinknames(t *testing.T) {
	prog := llssa.NewProgram(nil)
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "runtime.go", `package runtime
import _ "unsafe"
//go:linkname Sigsetjmp C.sigsetjmp
func Sigsetjmp()
`, parser.ParseComments)
	if err != nil {
		t.Fatalf("ParseFile failed: %v", err)
	}
	pkg := types.NewPackage(llssa.PkgRuntime, "runtime")
	if err := cl.ParsePkgSyntax(prog, fset, pkg, []*ast.File{file}); err != nil {
		t.Fatal(err)
	}
	if got, ok := prog.Linkname(llssa.PkgRuntime + ".Sigsetjmp"); !ok || got != "C.sigsetjmp" {
		t.Fatalf("pre-collected runtime linkname = (%q,%v), want (%q,%v)", got, ok, "C.sigsetjmp", true)
	}
}

func TestPrepareLocalVariables(t *testing.T) {
	newLocalPackage := func(path string, withSyntax bool) (*packages.Package, *ast.File) {
		pkg := types.NewPackage(path, "local")
		value := types.NewVar(token.NoPos, pkg, "value", types.Typ[types.Int])
		pkg.Scope().Insert(value)
		info := &types.Info{
			Defs:      make(map[*ast.Ident]types.Object),
			Uses:      make(map[*ast.Ident]types.Object),
			InitOrder: []*types.Initializer{{Lhs: []*types.Var{value}, Rhs: ast.NewIdent("rhs")}},
		}
		loaded := &packages.Package{Types: pkg, TypesInfo: info}
		var file *ast.File
		if withSyntax {
			file = &ast.File{Name: ast.NewIdent("local")}
			loaded.Syntax = []*ast.File{file}
		}
		return loaded, file
	}

	t.Run("accepts no package groups", func(t *testing.T) {
		if err := prepareLocalVariables(llssa.NewProgram(nil)); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("filters and deduplicates packages", func(t *testing.T) {
		prog := llssa.NewProgram(nil)
		loaded, file := newLocalPackage("example.com/local", true)
		prog.SetLocalityInfo("example.com/local.value", llssa.LocalityInfo{Locality: llssa.ThreadLocal, HasInitializer: true})
		duplicate := *loaded

		err := prepareLocalVariables(prog,
			[]*packages.Package{{}, {Types: types.NewPackage("example.com/bad", "bad"), IllTyped: true}, loaded},
			[]*packages.Package{&duplicate},
		)
		if err != nil {
			t.Fatal(err)
		}
		if got := len(file.Decls); got != 1 {
			t.Fatalf("generated initializer declarations = %d, want 1", got)
		}
	})

	t.Run("returns dependency error", func(t *testing.T) {
		prog := llssa.NewProgram(nil)
		dependency, _ := newLocalPackage("example.com/dependency", false)
		prog.SetLocalityInfo("example.com/dependency.value", llssa.LocalityInfo{Locality: llssa.GoroutineLocal, HasInitializer: true})
		root := &packages.Package{
			Types:   types.NewPackage("example.com/root", "root"),
			Imports: map[string]*packages.Package{"example.com/dependency": dependency},
		}

		err := prepareLocalVariables(prog, []*packages.Package{root})
		if err == nil || !strings.Contains(err.Error(), "without syntax files") {
			t.Fatalf("prepareLocalVariables error = %v", err)
		}
	})

	t.Run("skips inactive alternate roots", func(t *testing.T) {
		prog := llssa.NewProgram(nil)
		active := &packages.Package{Types: types.NewPackage("example.com/active", "active")}
		inactive := &packages.Package{Types: types.NewPackage("example.com/inactive", "inactive")}
		err := prepareLocalVariables(prog,
			[]*packages.Package{active},
			[]*packages.Package{{}, inactive},
		)
		if err != nil {
			t.Fatal(err)
		}
	})
}

func TestPrepareLocalVariablesKeepsAltDeclarationOwners(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "runtime.go", `package runtime

//llgointernal:gls
var goroutineState *uint32

//llgointernal:tls
var threadState uintptr
`, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	info := &types.Info{
		Types:      make(map[ast.Expr]types.TypeAndValue),
		Defs:       make(map[*ast.Ident]types.Object),
		Uses:       make(map[*ast.Ident]types.Object),
		Implicits:  make(map[ast.Node]types.Object),
		Selections: make(map[*ast.SelectorExpr]*types.Selection),
		Scopes:     make(map[ast.Node]*types.Scope),
		Instances:  make(map[*ast.Ident]types.Instance),
	}
	alt, err := (&types.Config{}).Check(altPkgPathPrefix+"runtime", fset, []*ast.File{file}, info)
	if err != nil {
		t.Fatal(err)
	}

	prog := llssa.NewProgram(nil)
	if err := cl.ParsePkgSyntax(prog, fset, alt, []*ast.File{file}); err != nil {
		t.Fatal(err)
	}
	std := types.NewPackage("runtime", "runtime")
	err = prepareLocalVariables(prog,
		[]*packages.Package{{Types: std, TypesInfo: &types.Info{}}},
		[]*packages.Package{{Types: alt, TypesInfo: info, Syntax: []*ast.File{file}, Fset: fset}},
	)
	if err != nil {
		t.Fatalf("prepareLocalVariables confused standard and alternate runtime packages: %v", err)
	}
	for name, want := range map[string]llssa.VariableLocality{
		"runtime.goroutineState": {
			Info:         llssa.LocalityInfo{Locality: llssa.GoroutineLocal},
			LocalStorage: llssa.LocalStoragePackage,
		},
		"runtime.threadState": {
			Info:         llssa.LocalityInfo{Locality: llssa.ThreadLocal},
			LocalStorage: llssa.LocalStorageNativeTLS,
		},
	} {
		got, ok := prog.VariableLocality(name)
		if !ok || got.Locality != want.Locality || got.LocalStorage != want.LocalStorage {
			t.Fatalf("%s locality = %+v, %v", name, got, ok)
		}
	}
	if !prog.NeedsLocalContext() {
		t.Fatal("active alternate runtime package did not require a local context")
	}
}

func TestLTOEnabledDefault(t *testing.T) {
	host := &Config{Target: ""}
	if host.ltoEnabled() {
		t.Fatal("expected LTO disabled by default for non-target builds")
	}

	target := &Config{Target: "rp2040"}
	if target.ltoEnabled() {
		t.Fatal("expected LTO disabled by default for target builds")
	}
}

func TestLTOEnabledExplicitOverride(t *testing.T) {
	hostOn := &Config{Target: "", LTO: lto.Thin}
	if !hostOn.ltoEnabled() {
		t.Fatal("expected explicit LTO=thin to enable LTO for non-target build")
	}

	hostFull := &Config{Target: "", LTO: lto.Full}
	if !hostFull.ltoEnabled() {
		t.Fatal("expected explicit LTO=full to enable LTO for non-target build")
	}

	targetOff := &Config{Target: "rp2040", LTO: lto.Off}
	if targetOff.ltoEnabled() {
		t.Fatal("expected LTO=off to disable LTO for target build")
	}
}

func TestArchiverPrefersLLVMArForLTOAndCOFF(t *testing.T) {
	td := t.TempDir()
	llvmAr := testToolPath(td, "llvm-ar")
	if err := os.WriteFile(llvmAr, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", td)
	t.Setenv("LLGO_AR", "")

	ctx := &context{buildConf: &Config{LTO: lto.Off}}
	if got := ctx.archiver(); got != "ar" {
		t.Fatalf("archiver without lto = %q, want ar", got)
	}
	ctx.buildConf.LTO = lto.Full
	if got := ctx.archiver(); got != llvmAr {
		t.Fatalf("archiver with full lto = %q, want %q", got, llvmAr)
	}
	ctx.buildConf.LTO = lto.Off
	ctx.crossCompile.CC = "clang"
	ctx.crossCompile.Toolchain.ObjectFormat = crosscompile.ObjectFormatCOFF
	if got := ctx.archiver(); got != llvmAr {
		t.Fatalf("archiver for COFF = %q, want %q", got, llvmAr)
	}
}

func TestArchiverAllowsLLGOAROverrideForLTO(t *testing.T) {
	t.Setenv("LLGO_AR", "custom-ar")

	if got := (&context{buildConf: &Config{LTO: lto.Full}}).archiver(); got != "custom-ar" {
		t.Fatalf("archiver with LLGO_AR = %q, want custom-ar", got)
	}
}

func TestCSharedExportArgs(t *testing.T) {
	if got := cSharedExportArgs(nil, nil); got != nil {
		t.Fatalf("nil cSharedExportArgs = %v, want nil", got)
	}
	prog := llssa.NewProgram(nil)
	lpkg := prog.NewPackage("example.com/p", "example.com/p")
	lpkg.SetExport("example.com/p.Z", "Zed")
	lpkg.SetExport("example.com/p.A", "Add")
	pkgs := []*aPackage{{LPkg: lpkg}}

	ctx := &context{
		buildConf:    &Config{BuildMode: BuildModeCShared, Goos: "linux"},
		crossCompile: crosscompile.Export{Toolchain: crosscompile.NativeToolchain{ObjectFormat: crosscompile.ObjectFormatELF}},
	}
	if got, want := strings.Join(cSharedExportArgs(ctx, pkgs), " "), "-Wl,--undefined=Add -Wl,--undefined=Zed"; got != want {
		t.Fatalf("linux cSharedExportArgs = %q, want %q", got, want)
	}
	ctx.buildConf.Goos = "darwin"
	ctx.crossCompile.Toolchain.ObjectFormat = crosscompile.ObjectFormatMachO
	if got, want := strings.Join(cSharedExportArgs(ctx, pkgs), " "), "-Wl,-u,_Add -Wl,-u,_Zed"; got != want {
		t.Fatalf("darwin cSharedExportArgs = %q, want %q", got, want)
	}
	ctx.buildConf.Goos = "windows"
	ctx.crossCompile.Toolchain.ObjectFormat = crosscompile.ObjectFormatCOFF
	if got, want := strings.Join(cSharedExportArgs(ctx, pkgs), " "), "-Wl,/export:Add -Wl,/export:Zed"; got != want {
		t.Fatalf("windows cSharedExportArgs = %q, want %q", got, want)
	}
	ctx.buildConf.BuildMode = BuildModeExe
	if got := cSharedExportArgs(ctx, pkgs); got != nil {
		t.Fatalf("executable cSharedExportArgs = %v, want nil", got)
	}
}

func TestCSharedExportArgsKeepsTestMain(t *testing.T) {
	prog := llssa.NewProgram(nil)
	defer prog.Dispose()
	lpkg := prog.NewPackage("example.com/p.test", "example.com/p.test")
	pkgs := []*aPackage{{
		Package: &packages.Package{
			Name:    "main",
			PkgPath: "example.com/p.test",
		},
		LPkg: lpkg,
	}}
	ctx := &context{
		mode:      ModeTest,
		buildConf: &Config{BuildMode: BuildModeCShared, Goos: "linux"},
	}
	if got, want := strings.Join(cSharedExportArgs(ctx, pkgs), " "), "-Wl,--undefined=main.init -Wl,--undefined=main.main"; got != want {
		t.Fatalf("test main cSharedExportArgs = %q, want %q", got, want)
	}
}

func TestApplyBuildModeCompileFlags(t *testing.T) {
	tests := []struct {
		name       string
		mode       BuildMode
		objectType crosscompile.ObjectFormat
		in         []string
		want       string
	}{
		{name: "ELF shared adds PIC", mode: BuildModeCShared, objectType: crosscompile.ObjectFormatELF, want: "-fPIC"},
		{name: "Mach-O shared preserves flags", mode: BuildModeCShared, objectType: crosscompile.ObjectFormatMachO, in: []string{"-O2"}, want: "-O2 -fPIC"},
		{name: "ELF shared does not duplicate PIC", mode: BuildModeCShared, objectType: crosscompile.ObjectFormatELF, in: []string{"-fPIC"}, want: "-fPIC"},
		{name: "COFF shared omits PIC", mode: BuildModeCShared, objectType: crosscompile.ObjectFormatCOFF, in: []string{"-O2"}, want: "-O2"},
		{name: "archive remains unchanged", mode: BuildModeCArchive, objectType: crosscompile.ObjectFormatELF, in: []string{"-O2"}, want: "-O2"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			export := crosscompile.Export{CCFLAGS: slices.Clone(tt.in)}
			toolchain := crosscompile.NativeToolchain{ObjectFormat: tt.objectType}
			applyBuildModeCompileFlags(tt.mode, toolchain, &export)
			if got := strings.Join(export.CCFLAGS, " "); got != tt.want {
				t.Fatalf("CCFLAGS = %q, want %q", got, tt.want)
			}
		})
	}

	applyBuildModeCompileFlags(BuildModeCShared, crosscompile.NativeToolchain{}, nil)
}

func TestCSharedLinkArgs(t *testing.T) {
	for _, test := range []struct {
		name       string
		objectType crosscompile.ObjectFormat
		want       string
	}{
		{name: "ELF", objectType: crosscompile.ObjectFormatELF, want: "-shared -fPIC"},
		{name: "Mach-O", objectType: crosscompile.ObjectFormatMachO, want: "-shared -fPIC"},
		{name: "COFF", objectType: crosscompile.ObjectFormatCOFF, want: "-shared"},
	} {
		t.Run(test.name, func(t *testing.T) {
			toolchain := crosscompile.NativeToolchain{ObjectFormat: test.objectType}
			if got := strings.Join(cSharedLinkArgs(toolchain), " "); got != test.want {
				t.Fatalf("cSharedLinkArgs() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestCSharedImportLibraryArgs(t *testing.T) {
	output := filepath.Join("tmp", "native-shared.dll")
	gnu := crosscompile.NativeToolchain{
		ObjectFormat: crosscompile.ObjectFormatCOFF,
		ABI:          crosscompile.PlatformABIGNU,
	}
	want := strings.Join([]string{"-Xlinker", "--out-implib", "-Xlinker", filepath.Join("tmp", "native-shared.lib")}, " ")
	if got := strings.Join(cSharedImportLibraryArgs(gnu, output), " "); got != want {
		t.Fatalf("GNU COFF import-library arguments = %q, want %q", got, want)
	}
	for _, toolchain := range []crosscompile.NativeToolchain{
		{ObjectFormat: crosscompile.ObjectFormatCOFF, ABI: crosscompile.PlatformABIMsvc},
		{ObjectFormat: crosscompile.ObjectFormatELF, ABI: crosscompile.PlatformABIGNU},
	} {
		if got := cSharedImportLibraryArgs(toolchain, output); got != nil {
			t.Fatalf("toolchain %+v import-library arguments = %q, want none", toolchain, got)
		}
	}
}

func TestFullRpathArgs(t *testing.T) {
	linkArgs := []string{"-L/first", "-lfoo", "-L/second", "-L/first"}
	coff := crosscompile.NativeToolchain{ObjectFormat: crosscompile.ObjectFormatCOFF}
	if got := fullRpathArgs(coff, linkArgs); got != nil {
		t.Fatalf("COFF rpath arguments = %q, want none", got)
	}
	elf := crosscompile.NativeToolchain{ObjectFormat: crosscompile.ObjectFormatELF}
	want := []string{"-rpath", "/first", "-rpath", "/second"}
	if got := fullRpathArgs(elf, linkArgs); !slices.Equal(got, want) {
		t.Fatalf("ELF rpath arguments = %q, want %q", got, want)
	}
}

func TestWASIThreadsRequired(t *testing.T) {
	for _, value := range []string{"", "1", "true", "on", "0", "false", "off", "invalid"} {
		t.Setenv(llgoWasiThreads, value)
		wantError := value == "0" || value == "false" || value == "off" || value == "invalid"
		if err := validateWASIThreads(&Config{Goos: "wasip1", Goarch: "wasm"}); (err != nil) != wantError {
			t.Fatalf("LLGO_WASI_THREADS=%q: %v", value, err)
		}
		if err := validateWASIThreads(&Config{Goos: "linux", Goarch: "amd64"}); err != nil {
			t.Fatalf("WASI setting affected native target: %v", err)
		}
	}
}

func TestCHeaderPackagesExcludesStandardRuntime(t *testing.T) {
	prog := llssa.NewProgram(nil)
	defer prog.Dispose()
	userLPkg := prog.NewPackage("example.com/p", "example.com/p")
	userLPkg.SetExport("example.com/p.Export", "Export")
	runtimeLPkg := prog.NewPackage("runtime", "runtime")
	llgoRuntimeLPkg := prog.NewPackage("github.com/xgo-dev/llgo/runtime/internal/lib/runtime", "github.com/xgo-dev/llgo/runtime/internal/lib/runtime")
	dependencyLPkg := prog.NewPackage("example.com/dep", "example.com/dep")
	pkgs := []*aPackage{
		{Package: &packages.Package{PkgPath: "example.com/p"}, LPkg: userLPkg},
		{Package: &packages.Package{PkgPath: "runtime"}, LPkg: runtimeLPkg},
		{Package: &packages.Package{PkgPath: "github.com/xgo-dev/llgo/runtime/internal/lib/runtime"}, LPkg: llgoRuntimeLPkg},
		{Package: &packages.Package{PkgPath: "example.com/dep"}, LPkg: dependencyLPkg},
		nil,
	}
	got := cHeaderPackages(pkgs)
	if len(got) != 1 || got[0] != userLPkg {
		t.Fatalf("cHeaderPackages = %v, want only user package", got)
	}

	if hasLocalCExports(nil) {
		t.Fatal("hasLocalCExports(nil) = true, want false")
	}
	unqualifiedLPkg := prog.NewPackage("example.com/unqualified", "example.com/unqualified")
	unqualifiedLPkg.SetExport("Export", "Export")
	if !hasLocalCExports(unqualifiedLPkg) {
		t.Fatal("hasLocalCExports(unqualified) = false, want true")
	}
	foreignOnlyLPkg := prog.NewPackage("example.com/foreign", "example.com/foreign")
	foreignOnlyLPkg.SetExport("runtime.Export", "Export")
	if hasLocalCExports(foreignOnlyLPkg) {
		t.Fatal("hasLocalCExports(foreign only) = true, want false")
	}
}

func TestArchiveMergerSelection(t *testing.T) {
	t.Run("override", func(t *testing.T) {
		t.Setenv("LLGO_AR", "custom-llvm-ar")
		got, err := (&context{}).archiveMerger()
		if err != nil || got != "custom-llvm-ar" {
			t.Fatalf("archiveMerger() = %q, %v, want custom-llvm-ar", got, err)
		}
	})

	t.Run("next to compiler", func(t *testing.T) {
		t.Setenv("LLGO_AR", "")
		t.Setenv("PATH", "")
		td := t.TempDir()
		llvmAr := testToolPath(td, "llvm-ar")
		if err := os.WriteFile(llvmAr, nil, 0o755); err != nil {
			t.Fatal(err)
		}
		ctx := &context{}
		ctx.crossCompile.CC = filepath.Join(td, "clang")
		got, err := ctx.archiveMerger()
		if err != nil || got != llvmAr {
			t.Fatalf("archiveMerger() = %q, %v, want %q", got, err, llvmAr)
		}
	})

	t.Run("path", func(t *testing.T) {
		t.Setenv("LLGO_AR", "")
		td := t.TempDir()
		llvmAr := testToolPath(td, "llvm-ar")
		if err := os.WriteFile(llvmAr, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", td)
		got, err := (&context{}).archiveMerger()
		if err != nil || got != llvmAr {
			t.Fatalf("archiveMerger() = %q, %v, want %q", got, err, llvmAr)
		}
	})

	t.Run("missing", func(t *testing.T) {
		t.Setenv("LLGO_AR", "")
		t.Setenv("PATH", "")
		if got, err := (&context{}).archiveMerger(); err == nil || got != "" {
			t.Fatalf("archiveMerger() = %q, %v, want missing-tool error", got, err)
		}
	})
}

func TestCreateMergedArchiveFileFlattensInputs(t *testing.T) {
	llvmAr, err := exec.LookPath("llvm-ar")
	if err != nil {
		t.Skip("llvm-ar is not installed")
	}
	t.Setenv("LLGO_AR", llvmAr)

	td := filepath.Join(t.TempDir(), "archive with spaces")
	if err := os.MkdirAll(td, 0o755); err != nil {
		t.Fatal(err)
	}
	direct := filepath.Join(td, "direct.o")
	nestedOne := filepath.Join(td, "nested-one.o")
	nestedTwo := filepath.Join(td, "nested-two.o")
	for path, content := range map[string]string{
		direct:    "direct",
		nestedOne: "nested one",
		nestedTwo: "nested two",
	} {
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	nested := filepath.Join(td, "nested.a")
	if output, err := exec.Command(llvmAr, "rcs", nested, nestedOne, nestedTwo).CombinedOutput(); err != nil {
		t.Fatalf("create nested archive: %v\n%s", err, output)
	}

	out := filepath.Join(td, "combined.a")
	ctx := &context{buildConf: &Config{}}
	if err := ctx.createMergedArchiveFile(out, []string{direct, nested}, true); err != nil {
		t.Fatal(err)
	}
	output, err := exec.Command(llvmAr, "t", out).CombinedOutput()
	if err != nil {
		t.Fatalf("list merged archive: %v\n%s", err, output)
	}
	members := strings.Fields(string(output))
	slices.Sort(members)
	if got, want := strings.Join(members, " "), "direct.o nested-one.o nested-two.o"; got != want {
		t.Fatalf("merged archive members = %q, want %q", got, want)
	}
}

func TestIsArchiveInput(t *testing.T) {
	for _, test := range []struct {
		path string
		want bool
	}{
		{path: "package.a", want: true},
		{path: "package.LIB", want: true},
		{path: "package.o"},
		{path: "archive.a.tmp"},
	} {
		if got := isArchiveInput(test.path); got != test.want {
			t.Errorf("isArchiveInput(%q) = %v, want %v", test.path, got, test.want)
		}
	}
}

func TestCreateMergedArchiveFileErrors(t *testing.T) {
	ctx := &context{buildConf: &Config{}}
	if err := ctx.createMergedArchiveFile(filepath.Join(t.TempDir(), "empty.a"), nil); err == nil {
		t.Fatal("createMergedArchiveFile with no inputs succeeded")
	}

	td := t.TempDir()
	failingAr, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("LLGO_AR", failingAr)
	t.Setenv("LLGO_TEST_FAILING_ARCHIVER", "1")
	input := filepath.Join(td, "input.o")
	if err := os.WriteFile(input, []byte("object"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ctx.createMergedArchiveFile(filepath.Join(td, "failed.a"), []string{input}); err == nil || !strings.Contains(err.Error(), "merge failed") {
		t.Fatalf("createMergedArchiveFile error = %v, want archiver output", err)
	}
}

func testToolPath(dir, name string) string {
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return filepath.Join(dir, name)
}

func TestDevLTOGlobalDCEDefaultsToFullLTO(t *testing.T) {
	tests := []struct {
		name string
		conf *Config
		want bool
	}{
		{name: "lto off", conf: &Config{LTO: lto.Off}, want: false},
		{name: "thin lto", conf: &Config{LTO: lto.Thin}, want: false},
		{name: "full lto", conf: &Config{LTO: lto.Full}, want: buildenv.Dev},
		{name: "full lto disabled", conf: &Config{LTO: lto.Full, DisableGoGlobalDCE: true}, want: false},
		{name: "disabled without full lto", conf: &Config{LTO: lto.Off, DisableGoGlobalDCE: true}, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.conf.goGlobalDCEEnabled(); got != tt.want {
				t.Fatalf("goGlobalDCEEnabled() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestDevLTOGlobalDCERejectsParallelDeadcodeEntry(t *testing.T) {
	if !buildenv.Dev {
		t.Skip("deadcode drop requires a development build")
	}
	ctx := &context{buildConf: &Config{DeadcodeDrop: true}}
	link := &initialPackageLink{preparation: &mainLinkPreparation{}}
	if err := buildInitialPackageEntry(ctx, link, false, true); err == nil ||
		!strings.Contains(err.Error(), "does not support dead-code drop") {
		t.Fatalf("parallel deadcode entry error = %v", err)
	}
	if link.preparation != nil {
		t.Fatal("failed entry retained its consumed preparation")
	}
}

func TestDeadcodeDropEnabled(t *testing.T) {
	tests := []struct {
		name string
		conf *Config
		want bool
	}{
		{name: "not requested", conf: &Config{LTO: lto.Off}, want: false},
		{name: "requested", conf: &Config{DeadcodeDrop: true, LTO: lto.Off}, want: buildenv.Dev},
		{name: "disabled by go global dce", conf: &Config{DeadcodeDrop: true, LTO: lto.Full}, want: false},
		{name: "enabled when go global dce disabled", conf: &Config{DeadcodeDrop: true, LTO: lto.Full, DisableGoGlobalDCE: true}, want: buildenv.Dev},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.conf.deadcodeDropEnabled(); got != tt.want {
				t.Fatalf("deadcodeDropEnabled() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestPackageMetaEnabled(t *testing.T) {
	tests := []struct {
		name string
		conf *Config
		want bool
	}{
		{name: "disabled", conf: &Config{}, want: false},
		{name: "explicit collection", conf: &Config{CollectPackageMeta: true}, want: true},
		{name: "deadcode drop", conf: &Config{DeadcodeDrop: true}, want: buildenv.Dev},
		{name: "collection with global dce", conf: &Config{CollectPackageMeta: true, LTO: lto.Full}, want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.conf.packageMetaEnabled(); got != tt.want {
				t.Fatalf("packageMetaEnabled() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestAllowMissingFunctionBodies(t *testing.T) {
	pkg := &packages.Package{
		Errors: []packages.Error{
			{Msg: "# command-line-arguments"},
			{Msg: "missing function body"},
		},
		IllTyped: true,
	}
	allowMissingFunctionBodies([]*packages.Package{pkg})
	if pkg.IllTyped || len(pkg.Errors) != 0 || len(pkg.TypeErrors) != 0 {
		t.Fatalf("package remains ill-typed: %+v", pkg.Errors)
	}

	pkg = &packages.Package{
		Errors: []packages.Error{
			{Msg: "missing function body"},
			{Msg: "undefined: missing"},
		},
		IllTyped: true,
	}
	allowMissingFunctionBodies([]*packages.Package{pkg})
	if !pkg.IllTyped || len(pkg.Errors) != 2 {
		t.Fatalf("mixed errors were incorrectly suppressed: %+v", pkg.Errors)
	}

	unchanged := &packages.Package{Errors: []packages.Error{{Msg: "# command-line-arguments"}}, IllTyped: true}
	allowMissingFunctionBodies([]*packages.Package{unchanged})
	if !unchanged.IllTyped || len(unchanged.Errors) != 1 {
		t.Fatalf("package without a missing-body diagnostic was changed: %+v", unchanged)
	}
}

func TestDoAllowsMissingFunctionBodies(t *testing.T) {
	file := filepath.Join(t.TempDir(), "nobody.go")
	if err := os.WriteFile(file, []byte(`package nobody

func External()

func F() {}
`), 0o644); err != nil {
		t.Fatal(err)
	}
	conf := NewDefaultConf(ModeGen)
	conf.AllowNoBody = true
	pkgs, err := Do([]string{file}, conf)
	if err != nil {
		t.Fatal(err)
	}
	if len(pkgs) != 1 || pkgs[0].LPkg == nil {
		t.Fatalf("Do returned packages = %+v, want one compiled package", pkgs)
	}
	pkgs[0].LPkg.Prog.Dispose()
}

func TestDoOptimizesUnreachableBodylessCalls(t *testing.T) {
	conf := NewDefaultConf(ModeGen)
	conf.AllowNoBody = true
	pkgs, err := Do([]string{"./testdata/unreachablebodyless/main.go"}, conf)
	if err != nil {
		t.Fatal(err)
	}
	if len(pkgs) != 1 || pkgs[0].LPkg == nil {
		t.Fatalf("Do returned packages = %+v, want one compiled package", pkgs)
	}
	defer pkgs[0].LPkg.Prog.Dispose()
	mod := pkgs[0].LPkg.Module()
	mod.SetDataLayout(pkgs[0].LPkg.Prog.DataLayout())
	mod.SetTarget(pkgs[0].LPkg.Prog.Target().Spec().Triple)
	pbo := llvm.NewPassBuilderOptions()
	defer pbo.Dispose()
	if err := mod.RunPasses("default<O2>", pkgs[0].LPkg.Prog.TargetMachine(), pbo); err != nil {
		t.Fatalf("optimize generated module: %v", err)
	}
	if ir := mod.String(); strings.Contains(ir, "call void @main.fail") {
		t.Fatalf("unreachable bodyless call remains after optimization:\n%s", ir)
	}
}

func TestDoRejectsInternalDirectiveOutsideRuntime(t *testing.T) {
	file := filepath.Join(t.TempDir(), "invalid_locality.go")
	if err := os.WriteFile(file, []byte(`package invalidlocality

//llgointernal:tls
func Invalid() {}
`), 0o644); err != nil {
		t.Fatal(err)
	}
	conf := NewDefaultConf(ModeGen)
	if _, err := Do([]string{file}, conf); err == nil || !strings.Contains(err.Error(), "only allowed in the Go standard library or "+env.LLGoRuntimePkg) {
		t.Fatalf("Do error = %v, want internal-directive scope diagnostic", err)
	}
}

func TestDoRejectsMisspelledMethodLink(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "invalid_link.go")
	if err := os.WriteFile(file, []byte(`package main

type Data struct{}
type Ptr = *Data
// llgo:link Ptr.Curosr C.test_cursor
func (Ptr) Cursor() int32 { return -1 }
func main() { println(Ptr(nil).Cursor()) }
`), 0o644); err != nil {
		t.Fatal(err)
	}
	conf := NewDefaultConf(ModeBuild)
	conf.OutFile = filepath.Join(dir, "invalid_link")
	_, err := Do([]string{file}, conf)
	if err == nil || !strings.Contains(err.Error(), "invalid_link.go:5:1:") || !strings.Contains(err.Error(), `local name "Ptr.Curosr" does not match declaration "Ptr.Cursor"`) {
		t.Fatalf("Do error = %v, want positioned method-link diagnostic", err)
	}
	if _, err := os.Stat(conf.OutFile); !os.IsNotExist(err) {
		t.Fatalf("invalid link produced an output file: %v", err)
	}
}

func TestIsStandardLibraryPackage(t *testing.T) {
	goroot := t.TempDir()
	src := filepath.Join(goroot, "src")
	for _, test := range []struct {
		pkg  *packages.Package
		want bool
	}{
		{pkg: &packages.Package{PkgPath: "fmt", Dir: filepath.Join(src, "fmt")}, want: true},
		{pkg: &packages.Package{PkgPath: "example.com/pkg", Dir: filepath.Join(src, "example.com", "pkg")}},
		{pkg: &packages.Package{PkgPath: "fmt", Dir: filepath.Join(goroot, "elsewhere", "fmt")}},
	} {
		if got := isStandardLibraryPackage(test.pkg, goroot); got != test.want {
			t.Fatalf("isStandardLibraryPackage(%+v, %q) = %v, want %v", test.pkg, goroot, got, test.want)
		}
	}
}

func TestDoReportsInvalidMethodReceiver(t *testing.T) {
	for _, test := range []struct {
		name, source, want string
	}{
		{"nonlocal", "import \"bufio\"\nfunc (b bufio.Reader) Buffered() int { return -1 }", "cannot define new methods on non-local type bufio.Reader"},
		{"nonlocal pointer", "import \"bufio\"\nfunc (b *bufio.Reader) Buffered() int { return -1 }", "cannot define new methods on non-local type bufio.Reader"},
		{"nested pointer", "type T struct{}\nfunc (**T) M() {}", "invalid receiver type **T"},
	} {
		t.Run(test.name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "invalid.go")
			if err := os.WriteFile(file, []byte("package p\n"+test.source+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			readStderr := captureStderr(t)
			_, err := Do([]string{file}, NewDefaultConf(ModeGen))
			output := readStderr()
			if err == nil || !strings.Contains(output, test.want) {
				t.Fatalf("Do error = %v, diagnostics = %q, want %q", err, output, test.want)
			}
		})
	}
}

func TestDoRejectsLocalityLinkname(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module "+env.LLGoRuntimePkg+"/_test/invalidalias\n\ngo 1.27.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "invalid_locality_alias.go")
	if err := os.WriteFile(file, []byte(`package invalidlocalityalias

import _ "unsafe"

//llgointernal:tls
var target int

//go:linkname alias example.com/target.value
//llgointernal:tls
var alias = 1
`), 0o644); err != nil {
		t.Fatal(err)
	}
	conf := NewDefaultConf(ModeGen)
	if _, err := Build(Invocation{Args: []string{"."}, Config: conf, Dir: dir}); err == nil || !strings.Contains(err.Error(), "cannot apply to a //go:linkname variable") {
		t.Fatalf("Do error = %v, want locality linkname diagnostic", err)
	}
}

func TestDoReportsAltPackageLocalityDirectiveError(t *testing.T) {
	root := t.TempDir()
	runtimeDir := filepath.Join(root, "runtime")
	runtimePkgDir := filepath.Join(runtimeDir, "internal", "runtime")
	if err := os.MkdirAll(runtimePkgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Keep the source-reuse entry points so this minimal runtime reaches the
	// invalid locality directive below instead of failing source selection.
	for _, name := range []string{"utf8.go", "utf8_index.go", "utf8_index_go127.go"} {
		data, err := os.ReadFile(filepath.Join(env.LLGoRuntimeDir(), "internal", "runtime", name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(runtimePkgDir, name), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(runtimeDir, "go.mod"), []byte("module github.com/xgo-dev/llgo/runtime\n\ngo 1.24.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runtimePkgDir, "runtime.go"), []byte(`package runtime

//llgointernal:gls
func Invalid() {}
`), 0o644); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(root, "main.go")
	if err := os.WriteFile(file, []byte("package main\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LLGO_ROOT", root)
	conf := NewDefaultConf(ModeGen)
	if _, err := Do([]string{file}, conf); err == nil || !strings.Contains(err.Error(), "applies only to package-level var declarations") {
		t.Fatalf("Do error = %v, want alternate-package locality directive diagnostic", err)
	}
}

func TestFormatPackageError(t *testing.T) {
	tests := []struct {
		name     string
		err      packages.Error
		noColumn bool
		want     string
	}{
		{name: "keep columns", err: packages.Error{Pos: "case.go:2:3", Msg: "bad"}, want: "case.go:2:3: bad"},
		{name: "remove column", err: packages.Error{Pos: "case.go:2:3", Msg: "bad"}, noColumn: true, want: "case.go:2: bad"},
		{name: "driver diagnostic", err: packages.Error{Pos: "-", Msg: "# command-line-arguments\ndriver detail\ncase.go:2:3: bad"}, noColumn: true, want: "-: # command-line-arguments\ndriver detail\ncase.go:2: bad"},
		{name: "empty position", err: packages.Error{Msg: "bad"}, noColumn: true, want: "-: bad"},
		{name: "dash position", err: packages.Error{Pos: "-", Msg: "bad"}, noColumn: true, want: "-: bad"},
		{name: "missing separators", err: packages.Error{Pos: "case.go", Msg: "bad"}, noColumn: true, want: "case.go: bad"},
		{name: "invalid column", err: packages.Error{Pos: "case.go:2:x", Msg: "bad"}, noColumn: true, want: "case.go:2:x: bad"},
		{name: "missing line separator", err: packages.Error{Pos: "2:3", Msg: "bad"}, noColumn: true, want: "2:3: bad"},
		{name: "invalid line", err: packages.Error{Pos: "case.go:x:3", Msg: "bad"}, noColumn: true, want: "case.go:x:3: bad"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := formatPackageError(tt.err, tt.noColumn); got != tt.want {
				t.Fatalf("formatPackageError() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestLinkExecutionKeepsSitePolicyAfterBackendDisposal(t *testing.T) {
	t.Setenv("LLGO_PCLNPOST", "1")
	for _, test := range []struct {
		mode       Mode
		goos       string
		dwarf      bool
		entrySites bool
	}{
		{mode: ModeBuild, goos: "linux", entrySites: true},
		{mode: ModeBuild, goos: "linux", dwarf: true, entrySites: true},
		{mode: ModeBuild, goos: "darwin", entrySites: true},
		{mode: ModeBuild, goos: "darwin", dwarf: true},
		{mode: ModeTest, goos: "linux", entrySites: true},
		{mode: ModeTest, goos: "linux", dwarf: true, entrySites: true},
		{mode: ModeTest, goos: "darwin", entrySites: true},
		{mode: ModeTest, goos: "darwin", dwarf: true},
	} {
		for _, enabled := range []bool{false, true} {
			t.Run(fmt.Sprintf("mode=%d/%s/dwarf=%v/sites=%v", test.mode, test.goos, test.dwarf, enabled), func(t *testing.T) {
				prog := llssa.NewProgram(nil)
				defer prog.Dispose()
				prog.EnableFuncInfoSites(enabled)
				ctx := &context{
					prog: prog,
					buildConf: &Config{Mode: test.mode, BuildMode: BuildModeExe,
						Goos: test.goos, Goarch: "amd64", PCLNMode: PCLNEmbedded,
						OmitDWARFByDefault: !test.dwarf},
					initial: []*packages.Package{{}},
				}
				plan := &mainLinkPlan{runtimeSites: shouldEmitRuntimeSites(ctx)}
				ctx.releaseSingleExecutableBackend()
				if ctx.prog != nil {
					t.Fatal("released context still exposes the backend Program")
				}
				linkCtx := newLinkExecutionContext(ctx, plan)
				if got := shouldEmitRuntimeSites(linkCtx); got != enabled {
					t.Fatalf("runtime sites = %v, want %v", got, enabled)
				}
				out := filepath.Join(t.TempDir(), "missing")
				args, cleanup, err := funcInfoSiteLayoutArgs(linkCtx, out)
				cleanup()
				if err != nil {
					t.Fatal(err)
				}
				if (len(args) != 0) != (enabled && test.goos == "linux") {
					t.Fatalf("sites enabled=%v: linker args = %v", enabled, args)
				}
				wantEntrySites := enabled && test.entrySites
				if got := shouldEmitRuntimeEntrySites(linkCtx); got != wantEntrySites {
					t.Fatalf("entry sites = %v, want %v", got, wantEntrySites)
				}
				if got, want := needsLinuxExportDynamic(linkCtx), test.goos == "linux" && !enabled; got != want {
					t.Fatalf("legacy dynamic exports after backend disposal = %v, want %v", got, want)
				}
				// A missing output must reach the rewriter when entry sites are enabled.
				// Checking the diagnostic also catches silently skipping the rewrite
				// because the released context no longer has a Program.
				stderr, err := os.CreateTemp(t.TempDir(), "stderr")
				if err != nil {
					t.Fatal(err)
				}
				defer stderr.Close()
				oldStderr := os.Stderr
				func() {
					os.Stderr = stderr
					defer func() { os.Stderr = oldStderr }()
					rewritePrebuiltFuncTab(linkCtx, out, true)
				}()
				got, err := os.ReadFile(stderr.Name())
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(string(got), "prebuilt functab rewrite skipped:") != wantEntrySites {
					t.Fatalf("sites enabled=%v: rewrite diagnostic = %q", enabled, got)
				}
			})
		}
	}
}
