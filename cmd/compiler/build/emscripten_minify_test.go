package build

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/cmd/compiler/clang"
	"github.com/xgo-dev/llgo/cmd/compiler/crosscompile"
	"github.com/xgo-dev/llgo/cmd/compiler/lto"
	"github.com/xgo-dev/llgo/cmd/compiler/optlevel"
)

func TestEmscriptenMinifierDriver(t *testing.T) {
	if mode := os.Getenv("LLGO_TEST_CLOSURE_DRIVER"); mode != "" {
		closure := slices.Contains(os.Args, "--closure")
		if closure && os.Getenv(emccClosureArgs) != closureSimpleArgs {
			fmt.Fprintln(os.Stderr, "missing SIMPLE optimization")
			os.Exit(2)
		}
		if closure && mode == "missing" {
			fmt.Fprintln(os.Stderr, "emcc: error: google-closure-compiler was not found!")
			os.Exit(1)
		}
		if mode == "link-error" {
			fmt.Fprintln(os.Stderr, "wasm-ld: error: undefined symbol")
			os.Exit(1)
		}
		fmt.Fprintln(os.Stdout, closure)
		os.Exit(0)
	}

	conf := &Config{Mode: ModeBuild, BuildMode: BuildModeExe, Target: "emscripten",
		Goos: "js", Goarch: "wasm", OptLevel: optlevel.Oz, LTO: lto.Full,
		DeadcodeDrop: true, DisableGoGlobalDCE: true, DebugArtifactMode: DebugArtifactNone, WasmOpt: WasmOptSize}
	if !conf.deadcodeDropEnabled() {
		t.Skip("development DCE is unavailable")
	}
	t.Setenv("CCFLAGS", "")
	t.Setenv("LDFLAGS", "")
	for _, tt := range []struct {
		name        string
		mode        string
		override    []string
		environment []string
		sdk         string
		minifier    string
		want        string
	}{
		{name: "success", mode: "success", minifier: "closure-simple", want: "true\n"},
		{name: "fallback", mode: "missing", want: "false\n"},
		{name: "link-error", mode: "link-error"},
		{name: "user setting", mode: "success", override: []string{"--closure=0"}, want: "false\n"},
		{name: "user environment", mode: "success", environment: []string{emccClosureArgs + "=--debug"}, want: "false\n"},
		{name: "driver not found", mode: "success", sdk: "missing-driver", minifier: "closure-simple", want: "true\n"},
		{name: "config not found", mode: "success", sdk: "missing-config", minifier: "closure-simple", want: "true\n"},
		{name: "missing SDK Closure", mode: "success", sdk: "missing-closure", want: "false\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if tt.sdk != "" && runtime.GOOS == "windows" {
				t.Skip("mock SDK uses a shell script")
			}
			ctx := &context{buildConf: conf, crossCompile: crosscompile.Export{
				WasmProfile: crosscompile.WasmProfileJ32, WasmProvider: crosscompile.WasmProviderEmscripten,
			}}
			target := filepath.Join(t.TempDir(), "app.mjs")
			args := append([]string{"-o", target}, tt.override...)
			cmd := clang.NewLinker(clang.Config{Linker: os.Args[0], LinkerArgs: []string{"-test.run=^TestEmscriptenMinifierDriver$", "--"}})
			cmd.Env = withEnv(os.Environ(), "LLGO_TEST_CLOSURE_DRIVER="+tt.mode,
				"LDFLAGS=", "EMCC_CFLAGS=", emccClosureArgs+"=")
			cmd.Env = withEnv(cmd.Env, tt.environment...)
			var readStderr func() string
			if tt.sdk != "" {
				sdk := t.TempDir()
				driver := filepath.Join(sdk, "emcc")
				ctx.crossCompile.Linker = driver
				if tt.sdk != "missing-driver" {
					if err := os.WriteFile(driver, nil, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				if tt.sdk == "missing-closure" {
					config := filepath.Join(sdk, "em-config")
					script := `#!/bin/sh
case "$1" in
	CLOSURE_COMPILER) printf 'None\n';;
	EMSCRIPTEN_ROOT) printf '%s\n' "$LLGO_TEST_CLOSURE_SDK";;
esac
`
					if err := os.WriteFile(config, []byte(script), 0o755); err != nil {
						t.Fatal(err)
					}
					cmd.Env = withEnv(cmd.Env, "LLGO_TEST_CLOSURE_SDK="+sdk)
					cmd.Verbose = true
					readStderr = captureStderr(t)
				}
			}
			var out, diagnostics bytes.Buffer
			cmd.Stdout, cmd.Stderr = &out, &diagnostics
			err := linkWithOptionalClosure(ctx, cmd, target, args)
			if readStderr != nil && !strings.Contains(readStderr(), "Closure is not installed") {
				t.Fatal("missing Closure diagnostic")
			}
			if tt.mode == "link-error" {
				if err == nil || diagnostics.String() != "wasm-ld: error: undefined symbol\n" || ctx.skipEmscriptenMinifier {
					t.Fatalf("ordinary linker error changed: %v; %s", err, &diagnostics)
				}
				return
			}
			if err != nil || out.String() != tt.want || diagnostics.Len() != 0 {
				t.Fatalf("link result: %v, stdout=%q, stderr=%q", err, out.String(), diagnostics.String())
			}
			if ctx.wasmJSMinifier != tt.minifier || slices.Contains(ctx.effectiveLinkArgs, "--closure") != (tt.minifier != "") {
				t.Fatalf("unexpected manifest state: %q, %q", ctx.wasmJSMinifier, ctx.effectiveLinkArgs)
			}
			next := newLinkExecutionContext(ctx, &mainLinkPlan{})
			if next.skipEmscriptenMinifier != (tt.mode == "missing" || tt.sdk == "missing-closure") {
				t.Fatal("retry policy did not persist to subsequent links")
			}
		})
	}
}

func TestEmscriptenDefaultClosureAvailability(t *testing.T) {
	root := t.TempDir()
	for _, profile := range []struct{ goos, name string }{
		{"linux", "google-closure-compiler"}, {"windows", "google-closure-compiler.cmd"},
	} {
		dir := filepath.Join(root, "node_modules", ".bin")
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		if !emscriptenDefaultClosureMissing("None", root, profile.goos) {
			t.Fatal("missing Closure installation was not detected")
		}
		if emscriptenDefaultClosureMissing("['global-closure']", root, profile.goos) ||
			emscriptenDefaultClosureMissing("None", "", profile.goos) {
			t.Fatal("overrode an explicit or unknown Closure installation")
		}
		if err := os.WriteFile(filepath.Join(dir, profile.name), nil, 0755); err != nil {
			t.Fatal(err)
		}
		if emscriptenDefaultClosureMissing("None", root, profile.goos) {
			t.Fatal("skipped the installed Closure compiler")
		}
	}
}
