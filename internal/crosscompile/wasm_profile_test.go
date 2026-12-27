package crosscompile

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

const (
	sysrootPrefix     = "--sysroot="
	resourceDirPrefix = "-resource-dir="
	includePrefix     = "-I"
	libPrefix         = "-L"
)

func offlineWasmEnv(t *testing.T) EnvConfig {
	t.Helper()
	fakeRoot := t.TempDir()
	writeFakeWasiSDKDir(t, fakeRoot)
	return EnvConfig{
		CacheDir:   t.TempDir(),
		LLGORoot:   fakeRoot,
		TargetsDir: repoTargetsDir(t),
	}
}

func TestUseCrossCompileSDK(t *testing.T) {
	root := writeTestLLGORoot(t, "", "")
	writeFakeWasiSDKDir(t, root)
	if runtime.GOOS == "darwin" {
		t.Setenv("SDKROOT", writeMacOSSDK(t, filepath.Join(t.TempDir(), "MacOSX26.sdk"), "26.0"))
	}

	testCases := []struct {
		name          string
		goos          string
		goarch        string
		expectSDK     bool
		expectCCFlags bool
		expectCFlags  bool
		expectLDFlags bool
	}{
		{
			name:          "Same Platform",
			goos:          runtime.GOOS,
			goarch:        runtime.GOARCH,
			expectSDK:     true,
			expectCCFlags: true,
			expectCFlags:  false,
			expectLDFlags: false,
		},
		{
			name:          "WASM Target",
			goos:          "wasip1",
			goarch:        "wasm",
			expectSDK:     true,
			expectCCFlags: true,
			expectCFlags:  true,
			expectLDFlags: true,
		},
		{
			name:          "Unsupported Target",
			goos:          "plan9",
			goarch:        "amd64",
			expectSDK:     false,
			expectCCFlags: false,
			expectCFlags:  false,
			expectLDFlags: false,
		},
	}

	tempDir := t.TempDir()
	originalCacheRoot := cacheRoot
	cacheRoot = func() string { return tempDir }
	t.Cleanup(func() { cacheRoot = originalCacheRoot })

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "Same Platform" && runtime.GOOS == "windows" {
				t.Skip("Windows native probe requires clang on PATH")
			}
			export, err := use(tc.goos, tc.goarch, false, OptO2, LTOOff, false)
			if err != nil {
				t.Fatalf("Unexpected error: %v", err)
			}
			if tc.expectSDK {
				if tc.expectCCFlags && len(export.CCFLAGS) == 0 {
					t.Error("Expected CCFLAGS to be set")
				}
				if tc.expectCFlags && len(export.CFLAGS) == 0 {
					t.Error("Expected CFLAGS to be set")
				}
				if tc.expectLDFlags && len(export.LDFLAGS) == 0 {
					t.Error("Expected LDFLAGS to be set")
				}
				if tc.name == "WASM Target" {
					hasSysroot := slices.ContainsFunc(export.CCFLAGS, func(f string) bool { return strings.HasPrefix(f, sysrootPrefix) })
					hasResDir := slices.ContainsFunc(export.CCFLAGS, func(f string) bool { return strings.HasPrefix(f, resourceDirPrefix) })
					if !hasSysroot || !hasResDir {
						t.Errorf("Missing --sysroot or -resource-dir in CCFLAGS: %v", export.CCFLAGS)
					}
					if !slices.Contains(export.CCFLAGS, "-fwasm-exceptions") ||
						!hasMllvmOption(export.CCFLAGS, "-wasm-enable-sjlj") ||
						!hasMllvmOption(export.CCFLAGS, "-wasm-use-legacy-eh=false") {
						t.Errorf("CCFLAGS do not enable WebAssembly SjLj lowering: %v", export.CCFLAGS)
					}
					if export.WasmPostLink.Asyncify {
						t.Error("WASI threads unexpectedly request Asyncify")
					}
					if !slices.Contains(export.LDFLAGS, "-Wl,--import-memory") || !slices.Contains(export.LDFLAGS, "-Wl,--stack-first") {
						t.Errorf("WASI LDFLAGS missing shared memory / stack-first: %v", export.LDFLAGS)
					}
				}
				if tc.name == "Same Platform" && runtime.GOOS == "darwin" && !slices.Contains(export.CCFLAGS, "-isysroot") {
					t.Error("Missing -isysroot flag in CCFLAGS on macOS")
				}
				if tc.expectCFlags && !slices.ContainsFunc(export.CFLAGS, func(f string) bool { return strings.HasPrefix(f, includePrefix) }) {
					t.Error("Missing -I flag in CFLAGS")
				}
				if tc.expectLDFlags && !slices.ContainsFunc(export.LDFLAGS, func(f string) bool { return strings.HasPrefix(f, libPrefix) }) {
					t.Error("Missing -L flag in LDFLAGS")
				}
			} else if len(export.CFLAGS) != 0 {
				t.Errorf("Expected empty CFLAGS for unsupported target, got %v", export.CFLAGS)
			}
		})
	}
}

func TestUseWASIThreadsImportsMemory(t *testing.T) {
	envCfg := offlineWasmEnv(t)
	export, err := UseWithConfig(UseOptions{
		GOOS:     "wasip1",
		GOARCH:   "wasm",
		OptLevel: OptO2,
		LTO:      LTOOff,
		Env:      envCfg,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(export.CCFLAGS, "-pthread") {
		t.Fatalf("CCFLAGS do not enable WASI threads: %v", export.CCFLAGS)
	}
	if !hasFlagValue(export.CCFLAGS, "-target", "wasm32-wasip1-threads") ||
		!hasFlagValue(export.LDFLAGS, "-target", "wasm32-wasip1-threads") {
		t.Fatalf("WASI threads triple missing: CC=%v LD=%v", export.CCFLAGS, export.LDFLAGS)
	}
	if !slices.Contains(export.BuildTags, "llgo.wasi_threads") || !slices.Contains(export.BuildTags, "llgo.wasm.wasi") {
		t.Fatalf("BuildTags missing WASI threads tags: %v", export.BuildTags)
	}
	if !slices.Contains(export.LDFLAGS, "-Wl,--import-memory") || !slices.Contains(export.LDFLAGS, "-Wl,--max-memory=536870912") {
		t.Fatalf("WASI memory flags missing: %v", export.LDFLAGS)
	}
	if export.WasmPostLink.Asyncify {
		t.Fatal("WASI pthread mode unexpectedly requests Asyncify")
	}

	for _, name := range []string{"wasi", "wasip1"} {
		named, err := UseWithConfig(UseOptions{TargetName: name, OptLevel: OptO2, LTO: LTOOff, Env: envCfg})
		if err != nil {
			t.Fatal(err)
		}
		if named.Emulator != WASIThreadedEmulator {
			t.Fatalf("named %q emulator = %q, want %q", name, named.Emulator, WASIThreadedEmulator)
		}
		if named.WasmProfile != WasmProfileW32 || named.WasmProvider != WasmProviderWASI || named.LLVMTarget != "wasm32-unknown-wasip1" {
			t.Fatalf("named %q export = %q/%q triple=%q", name, named.WasmProfile, named.WasmProvider, named.LLVMTarget)
		}
	}
}

func TestUseWASILTOEnablesSjLjAtLink(t *testing.T) {
	envCfg := offlineWasmEnv(t)
	for _, mode := range []LTOMode{LTOOff, LTOThin, LTOFull} {
		t.Run(mode.String(), func(t *testing.T) {
			for _, tc := range []struct {
				level OptLevel
				want  string
			}{
				{OptO0, "--lto-O0"}, {OptO1, "--lto-O1"},
				{OptO2, "--lto-O2"}, {OptO3, "--lto-O3"},
				{OptOs, "--lto-O2"}, {OptOz, "--lto-O2"},
			} {
				export, err := UseWithConfig(UseOptions{
					GOOS:     "wasip1",
					GOARCH:   "wasm",
					OptLevel: tc.level,
					LTO:      mode,
					Env:      envCfg,
				})
				if err != nil {
					t.Fatal(err)
				}
				for _, flags := range [][]string{export.CCFLAGS, export.LDFLAGS} {
					for _, candidate := range []LTOMode{LTOThin, LTOFull} {
						if slices.Contains(flags, candidate.ClangFlag()) != (mode == candidate) {
							t.Fatalf("LTO mode %s: incorrect %s in %v", mode, candidate.ClangFlag(), flags)
						}
					}
				}
				if hasFlagValue(export.LDFLAGS, "-Xlinker", "--mllvm=-mattr=+atomics,+bulk-memory,+exception-handling") != mode.Enabled() {
					t.Fatalf("LTO mode %s: missing shared-memory features in %v", mode, export.LDFLAGS)
				}
				for _, flag := range []string{"-Wl,--mllvm=-wasm-enable-sjlj", "-Wl,--mllvm=-exception-model=wasm", "-Wl,--mllvm=-wasm-use-legacy-eh=false"} {
					if slices.Contains(export.LDFLAGS, flag) != mode.Enabled() {
						t.Fatalf("LTO mode %s: incorrect %s in %v", mode, flag, export.LDFLAGS)
					}
				}
				var optFlags []string
				for _, flag := range export.LDFLAGS {
					if strings.HasPrefix(flag, "-Wl,--lto-O") {
						optFlags = append(optFlags, flag)
					}
				}
				if mode.Enabled() {
					if len(optFlags) != 1 || optFlags[0] != "-Wl,"+tc.want {
						t.Fatalf("LTO optimizer flags = %v, want %s", optFlags, tc.want)
					}
				} else if len(optFlags) != 0 {
					t.Fatalf("LTO disabled but optimizer flags present: %v", optFlags)
				}
			}
		})
	}
}

func TestEmscriptenTargetProfilesAndLTO(t *testing.T) {
	envCfg := offlineWasmEnv(t)
	tests := []struct {
		name        string
		wantProfile WasmProfile
		wantTriple  string
		wantTags    []string
		memory64    bool
	}{
		{"emscripten", WasmProfileJ32, "wasm32-unknown-emscripten", []string{"llgo.wasm.emscripten"}, false},
		{"emscripten-memory64", WasmProfileJ64, "wasm64-unknown-emscripten", []string{"llgo.wasm.emscripten", "llgo.wasm.emscripten.memory64"}, true},
		{"wasm", WasmProfileJ32, "wasm32-unknown-emscripten", []string{"llgo.wasm.emscripten"}, false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			export, err := UseWithConfig(UseOptions{TargetName: test.name, OptLevel: OptO2, LTO: LTOOff, Env: envCfg})
			if err != nil {
				t.Fatal(err)
			}
			if export.WasmProfile != test.wantProfile || export.WasmProvider != WasmProviderEmscripten || export.LLVMTarget != test.wantTriple ||
				export.GOOS != "js" || export.GOARCH != "wasm" || export.CC != "emcc" {
				t.Fatalf("export = %q/%q LLVM=%q %s/%s CC=%q",
					export.WasmProfile, export.WasmProvider, export.LLVMTarget, export.GOOS, export.GOARCH, export.CC)
			}
			if !slices.Equal(export.DebugInfo.PreserveDriverFlags, []string{"-gdwarf-4"}) {
				t.Fatalf("Emscripten must retain linked DWARF: %+v", export.DebugInfo)
			}
			for _, tag := range test.wantTags {
				if !slices.Contains(export.BuildTags, tag) {
					t.Errorf("build tags %v missing %q", export.BuildTags, tag)
				}
			}
			if !slices.Contains(export.LDFLAGS, emscriptenNamedEnvironment) || !slices.Contains(export.LDFLAGS, "-sEXIT_RUNTIME=1") {
				t.Errorf("named Emscripten LDFLAGS missing Node env / exit runtime: %v", export.LDFLAGS)
			}
			wantLibDir := "-L" + filepath.Join(envCfg.LLGORoot, wasm32LibffiRelDir)
			if test.memory64 {
				wantLibDir = "-L" + filepath.Join(envCfg.LLGORoot, wasm64LibffiRelDir)
			}
			if !slices.Contains(export.LDFLAGS, wantLibDir) {
				t.Errorf("LDFLAGS missing libffi search path %q: %v", wantLibDir, export.LDFLAGS)
			}
			wantRunner := "emscripten-runner.mjs"
			if test.memory64 {
				wantRunner = "emscripten-memory64-runner.mjs"
			}
			if strings.Contains(export.Emulator, "{root}") || !strings.Contains(export.Emulator, wantRunner) || !strings.Contains(export.Emulator, "{}") {
				t.Errorf("named target emulator was not resolved: %q", export.Emulator)
			}
		})
	}

	for _, mode := range []LTOMode{LTOOff, LTOThin, LTOFull} {
		for _, level := range []OptLevel{OptO0, OptO2, OptO3, OptOs, OptOz} {
			export, err := UseWithConfig(UseOptions{GOOS: "js", GOARCH: "wasm", TargetName: "emscripten", OptLevel: level, LTO: mode, Env: envCfg})
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Contains(export.CCFLAGS, level.Flag()) || !slices.Contains(export.LDFLAGS, level.Flag()) {
				t.Fatalf("LTO=%s level=%s flags did not preserve %s", mode, level, level.Flag())
			}
			if mode.Enabled() && !slices.Contains(export.LDFLAGS, "-Wl,"+ltoLinkerOptFlag(level)) {
				t.Fatalf("missing LTO opt flag for %s/%s: %v", mode, level, export.LDFLAGS)
			}
		}
	}
}

func TestEnableWasmReflectLibffiAndAppendSearchPath(t *testing.T) {
	export, err := UseWithConfig(UseOptions{GOOS: "js", GOARCH: "wasm", OptLevel: OptO2, LTO: LTOOff, Env: offlineWasmEnv(t)})
	if err != nil {
		t.Fatal(err)
	}
	if err := EnableWasmReflectLibffi(&export); err != nil {
		t.Fatal(err)
	}
	flags := strings.Join(export.LDFLAGS, " ")
	for _, entry := range []string{"PushCallerLocationFrameWasm", "llgo_reflect_bind0_js", "llgo_reflect_bind1_js", "llgo_reflect_bindn_js"} {
		if !strings.Contains(flags, entry) {
			t.Errorf("missing Asyncify exclusion %q: %s", entry, flags)
		}
	}
	if err := EnableWasmReflectLibffi(&Export{}); err == nil {
		t.Fatal("libffi reflection accepted a target without Asyncify")
	}

	var empty Export
	appendEmscriptenLibffiSearchPath(&empty, "", WasmProfileJ32)
	if len(empty.LDFLAGS) != 0 {
		t.Fatalf("empty LLGO_ROOT appended %v", empty.LDFLAGS)
	}
}

func TestNamedWasmTargetInheritanceAndMemoryOverrides(t *testing.T) {
	root := writeTestLLGORoot(t, "base", `{
		"llvm-target":"wasm32-unknown-wasip1",
		"goos":"wasip1","goarch":"wasm","wasm-profile":"w32","wasm-provider":"wasi",
		"wasm-initial-memory":16777216,"wasm-max-memory":134217728,"wasm-stack-size":1048576
	}`)
	writeFakeWasiSDKDir(t, root)
	if err := os.WriteFile(filepath.Join(root, "targets", "child.json"),
		[]byte(`{"inherits":["base"],"wasm-stack-size":2097152}`), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, targetName := range []string{"base", "child", ""} {
		export, err := Use("wasip1", "wasm", targetName, false, OptOs, LTOOff, false)
		if err != nil {
			t.Fatal(err)
		}
		initial, stack, maximum := uint64(16<<20), "stack-size=1048576", "-Wl,--max-memory=134217728"
		if targetName == "child" {
			stack = "stack-size=2097152"
		} else if targetName == "" {
			initial, stack, maximum = 0, "stack-size=10485760", "-Wl,--max-memory=536870912"
		}
		if export.WASIInitialMemory != initial || !slices.Contains(export.LDFLAGS, stack) || !slices.Contains(export.LDFLAGS, maximum) {
			t.Fatalf("target %q: initial=%d flags=%v", targetName, export.WASIInitialMemory, export.LDFLAGS)
		}
	}
}

func TestWasmProfileValidationErrors(t *testing.T) {
	for _, test := range []struct {
		name     string
		profile  WasmProfile
		provider WasmProvider
	}{
		{"unknown profile", WasmProfile("invalid"), WasmProviderGoJS},
		{"unknown provider", WasmProfileJ32, WasmProvider("invalid")},
		{"missing profile", WasmProfileNone, WasmProviderGoJS},
		{"J64 GoJS", WasmProfileJ64, WasmProviderGoJS},
		{"W32 Emscripten", WasmProfileW32, WasmProviderEmscripten},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := useWithGOARMAndToolchain(
				EnvConfig{}, "js", "wasm", "", false, OptO2, LTOOff, false,
				NativeToolchainInput{}, "", nil, test.profile, test.provider,
			)
			if err == nil || !strings.Contains(err.Error(), "unsupported WebAssembly profile/provider") {
				t.Fatalf("invalid direct profile/provider error = %v", err)
			}
		})
	}

	t.Run("generic target", func(t *testing.T) {
		writeTestLLGORoot(t, "invalid-wasm", `{
			"llvm-target":"wasm32-unknown-unknown",
			"cpu":"generic",
			"goos":"linux",
			"goarch":"wasm",
			"wasm-profile":"invalid",
			"wasm-provider":"gojs"
		}`)
		_, err := UseTarget("invalid-wasm", OptO2, LTOOff)
		if err == nil || !strings.Contains(err.Error(), "unsupported WebAssembly profile/provider") {
			t.Fatalf("invalid target profile error = %v", err)
		}
	})

	t.Run("missing named target", func(t *testing.T) {
		writeTestLLGORoot(t, "", "")
		_, err := Use("", "", "emscripten", false, OptO2, LTOOff, false)
		if err == nil || !strings.Contains(err.Error(), "failed to resolve target emscripten") {
			t.Fatalf("missing named target error = %v", err)
		}
	})

	t.Run("invalid named profile", func(t *testing.T) {
		writeTestLLGORoot(t, "emscripten", `{
			"llvm-target":"wasm32-unknown-emscripten",
			"goos":"js",
			"goarch":"wasm",
			"wasm-profile":"invalid",
			"wasm-provider":"emscripten"
		}`)
		_, err := Use("", "", "emscripten", false, OptO2, LTOOff, false)
		if err == nil || !strings.Contains(err.Error(), "unsupported WebAssembly profile/provider") {
			t.Fatalf("invalid named profile error = %v", err)
		}
	})

	t.Run("invalid named platform", func(t *testing.T) {
		writeTestLLGORoot(t, "emscripten", `{
			"llvm-target":"wasm32-unknown-emscripten",
			"goos":"plan9",
			"goarch":"wasm",
			"wasm-profile":"j32",
			"wasm-provider":"emscripten"
		}`)
		_, err := Use("", "", "emscripten", false, OptO2, LTOOff, false)
		if err == nil || !strings.Contains(err.Error(), "unsupported GOOS for WebAssembly") {
			t.Fatalf("invalid named platform error = %v", err)
		}
	})

	t.Run("LLVM target mismatch", func(t *testing.T) {
		writeTestLLGORoot(t, "emscripten", `{
			"llvm-target":"wasm32-wrong-emscripten",
			"goos":"js",
			"goarch":"wasm",
			"wasm-profile":"j32",
			"wasm-provider":"emscripten"
		}`)
		_, err := Use("", "", "emscripten", false, OptO2, LTOOff, false)
		if err == nil || !strings.Contains(err.Error(), `requires "wasm32-unknown-emscripten"`) {
			t.Fatalf("mismatched target error = %v", err)
		}
	})
}
