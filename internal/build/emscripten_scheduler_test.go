package build

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/xgo-dev/llgo/internal/crosscompile"
	"github.com/xgo-dev/llgo/internal/lto"
	"github.com/xgo-dev/llgo/internal/optlevel"
	"github.com/xgo-dev/llgo/internal/packages"
)

func TestEmscriptenSchedulerProofProfile(t *testing.T) {
	conf := Config{Mode: ModeBuild, BuildMode: BuildModeExe, Target: "emscripten",
		Goos: "js", Goarch: "wasm", OptLevel: optlevel.Oz, LTO: lto.Full,
		DeadcodeDrop: true, DisableGoGlobalDCE: true, DebugArtifactMode: DebugArtifactNone, WasmOpt: WasmOptSize}
	if !conf.deadcodeDropEnabled() {
		t.Skip("development DCE is unavailable")
	}
	target := crosscompile.Export{LDFLAGS: []string{"-sASYNCIFY=1"}}
	if !emscriptenSchedulerProofProfile(&conf, &target) {
		t.Fatal("single-worker size executable did not enable the proof")
	}
	workers := target
	workers.BuildTags = []string{"llgo.wasm.workers"}
	if emscriptenSchedulerProofProfile(&conf, &workers) {
		t.Fatal("worker build enabled the proof")
	}
	conf.WasmOpt = WasmOptOff
	if emscriptenSchedulerProofProfile(&conf, &target) {
		t.Fatal("build without staged Wasm finalization enabled the proof")
	}
}

func TestEmscriptenSchedulerProofPackage(t *testing.T) {
	for _, directive := range []string{"", "//export f", "//go:wasmexport f", "//go:wasmimport env f", "//go:linkname f p.f", "//llgo:export f", "//llgo:link f C.f"} {
		t.Run(directive, func(t *testing.T) {
			src, err := parser.ParseFile(token.NewFileSet(), "p.go", "package p\n"+directive+"\nfunc f() {}", parser.ParseComments)
			if err != nil {
				t.Fatal(err)
			}
			pkg := &packages.Package{Name: "p", Dir: t.TempDir(), Syntax: []*ast.File{src}}
			if got := wasmSchedulerProbePackage(pkg, ""); got != (directive == "") {
				t.Fatalf("package accepted = %t", got)
			}
		})
	}
	pkg := &packages.Package{Name: "p", Dir: t.TempDir(), OtherFiles: []string{"bridge.c"}}
	if wasmSchedulerProbePackage(pkg, "") {
		t.Fatal("accepted an external object")
	}
	pkg.OtherFiles = nil
	if err := os.Mkdir(filepath.Join(pkg.Dir, "_wrap"), 0o700); err != nil {
		t.Fatal(err)
	}
	if wasmSchedulerProbePackage(pkg, "") {
		t.Fatal("accepted a wrapper directory")
	}
}

func TestEmscriptenSchedulerLinkFallback(t *testing.T) {
	for _, mode := range []string{"write-wasm", "reject-direct-wasm", "fail"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("LLGO_TEST_FINAL_WASM", "1")
			t.Setenv("LLGO_TEST_LINKER_HELPER", mode)
			dir := t.TempDir()
			ctx := &context{
				buildConf: &Config{Mode: ModeBuild, BuildMode: BuildModeExe, Goos: "js", Goarch: "wasm",
					Target: "emscripten", WasmStrip: WasmStripAll, DebugArtifactMode: DebugArtifactNone, PCLNMode: PCLNNone},
				crossCompile: crosscompile.Export{
					WasmProvider: crosscompile.WasmProviderEmscripten, CC: os.Args[0],
					LDFLAGS: []string{"-sASYNCIFY=1"},
				},
			}
			// Use an extension without browser sidecars to exercise only link selection.
			name := "app"
			plan := &mainLinkPlan{linkInputs: []string{"normal.o"}, directWasmInputs: []string{"direct.o"}}
			result, stage, err := linkStagedWasm(ctx, plan, name, dir, true)
			if mode == "fail" {
				if err == nil {
					t.Fatal("normal link error was swallowed")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Join(stage, name)); err != nil {
				t.Fatal(err)
			}
			direct := mode == "write-wasm"
			if (result != ctx) != direct || (stage != dir) != direct ||
				slices.Contains(result.effectiveLinkArgs, "-sASYNCIFY=1") == direct ||
				slices.Contains(result.effectiveLinkArgs, "-sERROR_ON_UNDEFINED_SYMBOLS=1") != direct {
				t.Fatalf("stage %q selected with %q", stage, result.effectiveLinkArgs)
			}
			if !direct {
				files, err := os.ReadDir(dir)
				if err != nil {
					t.Fatal(err)
				}
				if len(files) != 1 || files[0].Name() != name {
					t.Fatalf("failed candidate left files in staging: %v", files)
				}
			}
		})
	}
}

func TestEmscriptenSchedulerStageCreationError(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "missing")
	ctx := &context{}
	plan := &mainLinkPlan{directWasmInputs: []string{"direct.o"}}
	if out, stage, err := linkStagedWasm(ctx, plan, "app", dir, false); !os.IsNotExist(err) || out != ctx || stage != dir {
		t.Fatalf("unexpected staging result: %p %q %v", out, stage, err)
	}
}

func TestEmscriptenSchedulerCollectorFallback(t *testing.T) {
	t.Setenv("LLGO_TEST_FINAL_WASM", "1")
	t.Setenv("LLGO_TEST_LINKER_HELPER", "reject-direct-wasm")
	dir := t.TempDir()
	ctx := &context{
		buildConf: &Config{Mode: ModeBuild, BuildMode: BuildModeExe, Goos: "js", Goarch: "wasm",
			Target: "emscripten", WasmStrip: WasmStripAll, DebugArtifactMode: DebugArtifactNone, PCLNMode: PCLNNone},
		crossCompile: crosscompile.Export{
			WasmProvider: crosscompile.WasmProviderEmscripten, CC: os.Args[0],
			LDFLAGS: []string{"-sMALLOC=none", emscriptenBrowserFSRoot},
		},
	}
	plan := &mainLinkPlan{
		linkInputs: []string{"normal.o"}, directWasmInputs: []string{"direct.o"}, directWasmAllocator: true,
	}
	result, stage, err := linkStagedWasm(ctx, plan, "app", dir, true)
	if err != nil || result != ctx || stage != dir {
		t.Fatalf("collector fallback failed: %p %q %v", result, stage, err)
	}
	if !slices.Contains(result.effectiveLinkArgs, "-sMALLOC=none") ||
		slices.Contains(result.effectiveLinkArgs, "-sMALLOC=emmalloc") ||
		!slices.Contains(result.effectiveLinkArgs, emscriptenBrowserFSRoot) || result.omitEmscriptenBrowserHost {
		t.Fatalf("fallback allocator flags = %q", result.effectiveLinkArgs)
	}
}

func TestEmscriptenSchedulerLibcAllocatorFlags(t *testing.T) {
	shared := []string{"--pre-js", "foo.js", "-sEXPORTED_RUNTIME_METHODS=FS"}
	browserHost := []string{"--pre-js", wasmFSScriptName, "--js-library", "browser_fs.js",
		"--js-library", "browser_fs_snapshot.js", emscriptenBrowserFSRoot}
	flags := slices.Concat([]string{"-sASYNCIFY=1", "-sMALLOC=none"}, shared, browserHost)
	ctx := &context{emscriptenDirectMain: true, crossCompile: crosscompile.Export{
		LDFLAGS: slices.Clone(flags),
	}}
	normal := newLinkExecutionContext(ctx, &mainLinkPlan{})
	libc := newLinkExecutionContext(ctx, &mainLinkPlan{emscriptenUseLibcAllocator: true})
	if !slices.Equal(normal.crossCompile.LDFLAGS, flags[1:]) || normal.omitEmscriptenBrowserHost ||
		!slices.Equal(libc.crossCompile.LDFLAGS, slices.Concat([]string{"-sMALLOC=emmalloc"}, shared)) ||
		!libc.omitEmscriptenBrowserHost || !slices.Equal(ctx.crossCompile.LDFLAGS, flags) {
		t.Fatal("allocator selection changed the profile or selected the wrong link flags")
	}
}

func TestEmscriptenSchedulerEntryPackageFingerprint(t *testing.T) {
	section := packageSection{EmscriptenRuntimeFree: true}
	if section.empty() {
		t.Fatal("allocation-free entry must participate in the archive fingerprint")
	}
}

func TestEmscriptenSchedulerEmbindAndBrowserHostFallback(t *testing.T) {
	browserHost := []string{
		"--pre-js", wasmFSScriptName,
		"--extern-pre-js", "wasm_fs_import.mjs",
		"--js-library", "browser_fs.js",
		"--js-library", "browser_fs_snapshot.js",
		emscriptenBrowserFSRoot,
	}
	for _, tc := range []struct {
		name         string
		mode         string
		wantDirect   bool
		wantEmbind   bool
		wantOmitHost bool
		asyncStdout  bool
		wantAsyncify bool
	}{
		{name: "direct startup with asynchronous host stdout", mode: "write-wasm", asyncStdout: true, wantDirect: true, wantOmitHost: true, wantAsyncify: true},
		{name: "trim embind and host", mode: "write-wasm", wantDirect: true, wantEmbind: false, wantOmitHost: true, wantAsyncify: false},
		{name: "retry keeping embind", mode: "require-embind", wantDirect: true, wantEmbind: true, wantOmitHost: false, wantAsyncify: false},
		{name: "scheduler marker skips retry", mode: "reject-direct-wasm", wantDirect: false, wantEmbind: true, wantOmitHost: false, wantAsyncify: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("LLGO_TEST_FINAL_WASM", "1")
			t.Setenv("LLGO_TEST_LINKER_HELPER", tc.mode)
			dir := t.TempDir()
			ctx := &context{
				buildConf: &Config{Mode: ModeBuild, BuildMode: BuildModeExe, Goos: "js", Goarch: "wasm",
					Target: "emscripten", WasmStrip: WasmStripAll, DebugArtifactMode: DebugArtifactNone, PCLNMode: PCLNNone},
				crossCompile: crosscompile.Export{
					WasmProvider: crosscompile.WasmProviderEmscripten, CC: os.Args[0],
					LDFLAGS: slices.Concat([]string{"-sASYNCIFY=1"}, browserHost),
				},
			}
			plan := &mainLinkPlan{
				linkInputs:                []string{"normal.o", "embind.a"},
				directWasmInputs:          []string{"direct.o", "embind.a"},
				linkArgs:                  []string{"-lembind", "-sDEFAULT_TO_CXX"},
				directWasmEmbindArchive:   "embind.a",
				directWasmAsyncStdout:     tc.asyncStdout,
				directWasmOmitBrowserHost: true,
			}
			result, stage, err := linkStagedWasm(ctx, plan, "app", dir, true)
			if err != nil {
				t.Fatal(err)
			}
			if (result != ctx) != tc.wantDirect || (stage != dir) != tc.wantDirect {
				t.Fatalf("direct = %v, want %v", result != ctx, tc.wantDirect)
			}
			if got := slices.Contains(result.effectiveLinkArgs, "-lembind"); got != tc.wantEmbind {
				t.Fatalf("-lembind present = %v, want %v (args=%q)", got, tc.wantEmbind, result.effectiveLinkArgs)
			}
			if got := slices.Contains(result.effectiveLinkArgs, "embind.a"); got != tc.wantEmbind {
				t.Fatalf("embind.a present = %v, want %v (args=%q)", got, tc.wantEmbind, result.effectiveLinkArgs)
			}
			if got := slices.Contains(result.effectiveLinkArgs, emscriptenBrowserFSRoot); got == tc.wantOmitHost {
				t.Fatalf("browser host root present = %v, want omit=%v (args=%q)", got, tc.wantOmitHost, result.effectiveLinkArgs)
			}
			if result.omitEmscriptenBrowserHost != tc.wantOmitHost {
				t.Fatalf("omitEmscriptenBrowserHost = %v, want %v", result.omitEmscriptenBrowserHost, tc.wantOmitHost)
			}
			if got := slices.Contains(result.effectiveLinkArgs, "-sASYNCIFY=1"); got != tc.wantAsyncify {
				t.Fatalf("-sASYNCIFY=1 present = %v, want %v (args=%q)", got, tc.wantAsyncify, result.effectiveLinkArgs)
			}
		})
	}
}

func TestEmscriptenNoFilesystemFlags(t *testing.T) {
	in := []string{
		"--pre-js", wasmFSScriptName,
		"--extern-pre-js", "wasm_fs_import.mjs",
		"--js-library", "browser_fs.js",
		emscriptenBrowserFSRoot,
		"-sFILESYSTEM=1",
		"-sEXPORTED_RUNTIME_METHODS=cwrap,FS,UTF8ToString,ENV",
		"-sEXPORTED_RUNTIME_METHODS=['FS','callMain']",
		"-sEXPORTED_RUNTIME_METHODS=FS",
		"-sALLOW_MEMORY_GROWTH=1",
	}
	got := stripEmscriptenFilesystemFlags(in)
	want := []string{
		"-sEXPORTED_RUNTIME_METHODS=cwrap,UTF8ToString,ENV",
		"-sEXPORTED_RUNTIME_METHODS=['callMain']",
		"-sALLOW_MEMORY_GROWTH=1",
		"-sFILESYSTEM=0",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("stripEmscriptenFilesystemFlags = %q, want %q", got, want)
	}

	syscallPkg := []*aPackage{{Package: &packages.Package{PkgPath: "syscall"}}}
	fmtPkg := []*aPackage{{Package: &packages.Package{PkgPath: "fmt"}}}
	if err := validateEmscriptenWasmFS(nil, syscallPkg); err != nil {
		t.Fatal(err)
	}
	if err := validateEmscriptenWasmFS(&context{buildConf: &Config{WasmFS: WasmFSFull}}, syscallPkg); err != nil {
		t.Fatal(err)
	}
	if err := validateEmscriptenWasmFS(&context{buildConf: &Config{WasmFS: WasmFSNone}}, syscallPkg); err == nil {
		t.Fatal("expected -wasm-fs=none to reject unobserved-unproven syscall")
	}
	if err := validateEmscriptenWasmFS(&context{buildConf: &Config{WasmFS: WasmFSNone}, emscriptenOmitBrowserFS: true}, syscallPkg); err != nil {
		t.Fatal(err)
	}
	if err := validateEmscriptenWasmFS(&context{buildConf: &Config{WasmFS: WasmFSNone}, emscriptenDirectMain: true}, syscallPkg); err != nil {
		t.Fatal(err)
	}
	if err := validateEmscriptenWasmFS(&context{buildConf: &Config{WasmFS: WasmFSNone}}, fmtPkg); err != nil {
		t.Fatal(err)
	}
}

func TestEmscriptenWasmFSStagedLinks(t *testing.T) {
	baseFlags := []string{
		"-sASYNCIFY=1",
		"-sMALLOC=none",
		"-sEXPORTED_RUNTIME_METHODS=cwrap,FS,ENV",
		"--pre-js", wasmFSScriptName,
		emscriptenBrowserFSRoot,
	}
	for _, tc := range []struct {
		name              string
		wasmFS            WasmFSMode
		helperMode        string
		directInputs      []string
		directAllocator   bool
		directEmbind      string
		directOmitHost    bool
		planOmitHost      bool
		ctxOmitHost       bool
		wantErr           bool
		wantOmitFS        bool
		wantOmitHost      bool
		wantEmbind        bool
		wantRuntimeExport string
	}{
		{
			name:              "auto omits FS on direct fmt link",
			wasmFS:            WasmFSAuto,
			helperMode:        "write-wasm",
			directInputs:      []string{"direct.o", "embind.a"},
			directEmbind:      "embind.a",
			directOmitHost:    true,
			planOmitHost:      true,
			wantOmitFS:        true,
			wantOmitHost:      true,
			wantRuntimeExport: "-sEXPORTED_RUNTIME_METHODS=cwrap,ENV",
		},
		{
			name:              "auto retries keeping FS when C requires FS on direct link",
			wasmFS:            WasmFSAuto,
			helperMode:        "require-fs",
			directInputs:      []string{"direct.o", "embind.a"},
			directEmbind:      "embind.a",
			directOmitHost:    true,
			planOmitHost:      true,
			wantOmitFS:        false,
			wantOmitHost:      true,
			wantRuntimeExport: "-sEXPORTED_RUNTIME_METHODS=cwrap,FS,ENV",
		},
		{
			name:              "auto omits FS on scheduler fallback when browser host unused",
			wasmFS:            WasmFSAuto,
			helperMode:        "reject-direct-only",
			directInputs:      []string{"direct.o", "embind.a"},
			directEmbind:      "embind.a",
			directOmitHost:    true,
			planOmitHost:      true,
			wantOmitFS:        true,
			wantOmitHost:      true,
			wantEmbind:        true,
			wantRuntimeExport: "-sEXPORTED_RUNTIME_METHODS=cwrap,ENV",
		},
		{
			name:              "auto omits FS on direct allocator link",
			wasmFS:            WasmFSAuto,
			helperMode:        "write-wasm",
			directInputs:      []string{"direct.o"},
			directAllocator:   true,
			wantOmitFS:        true,
			wantOmitHost:      true,
			wantRuntimeExport: "-sEXPORTED_RUNTIME_METHODS=cwrap,ENV",
		},
		{
			name:              "auto retries direct allocator link keeping FS on require-fs",
			wasmFS:            WasmFSAuto,
			helperMode:        "require-fs",
			directInputs:      []string{"direct.o"},
			directAllocator:   true,
			wantOmitFS:        false,
			wantOmitHost:      true,
			wantRuntimeExport: "-sEXPORTED_RUNTIME_METHODS=cwrap,FS,ENV",
		},
		{
			name:              "auto omits FS on libc-only link without direct inputs",
			wasmFS:            WasmFSAuto,
			helperMode:        "write-wasm",
			planOmitHost:      true,
			ctxOmitHost:       true,
			wantOmitFS:        true,
			wantOmitHost:      true,
			wantRuntimeExport: "-sEXPORTED_RUNTIME_METHODS=cwrap,ENV",
		},
		{
			name:              "auto retains FS on libc-only link when require-fs",
			wasmFS:            WasmFSAuto,
			helperMode:        "require-fs",
			planOmitHost:      true,
			ctxOmitHost:       true,
			wantOmitFS:        false,
			wantOmitHost:      true,
			wantRuntimeExport: "-sEXPORTED_RUNTIME_METHODS=cwrap,FS,ENV",
		},
		{
			name:           "none forces FS=0 and errors when require-fs",
			wasmFS:         WasmFSNone,
			helperMode:     "require-fs",
			directInputs:   []string{"direct.o"},
			directOmitHost: true,
			planOmitHost:   true,
			wantErr:        true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("LLGO_TEST_FINAL_WASM", "1")
			t.Setenv("LLGO_TEST_LINKER_HELPER", tc.helperMode)
			dir := t.TempDir()
			ctx := &context{
				buildConf: &Config{Mode: ModeBuild, BuildMode: BuildModeExe, Goos: "js", Goarch: "wasm",
					Target: "emscripten", WasmStrip: WasmStripAll, WasmFS: tc.wasmFS,
					DebugArtifactMode: DebugArtifactNone, PCLNMode: PCLNNone},
				omitEmscriptenBrowserHost: tc.ctxOmitHost,
				crossCompile: crosscompile.Export{
					WasmProvider: crosscompile.WasmProviderEmscripten, CC: os.Args[0],
					LDFLAGS: slices.Clone(baseFlags),
				},
			}
			plan := &mainLinkPlan{
				linkInputs:                []string{"normal.o"},
				directWasmInputs:          tc.directInputs,
				directWasmAllocator:       tc.directAllocator,
				directWasmEmbindArchive:   tc.directEmbind,
				directWasmOmitBrowserHost: tc.directOmitHost,
				emscriptenOmitBrowserHost: tc.planOmitHost,
			}
			if tc.directEmbind != "" {
				plan.linkInputs = append(plan.linkInputs, tc.directEmbind)
				plan.linkArgs = []string{"-lembind", "-sDEFAULT_TO_CXX"}
			}
			if tc.wasmFS == WasmFSNone {
				configureEmscriptenNoFilesystemLink(ctx)
			}
			result, _, err := linkStagedWasm(ctx, plan, "app", dir, true)
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected link error under -wasm-fs=none")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if result.omitEmscriptenFilesystem != tc.wantOmitFS {
				t.Fatalf("omitEmscriptenFilesystem = %v, want %v (args=%q)", result.omitEmscriptenFilesystem, tc.wantOmitFS, result.effectiveLinkArgs)
			}
			if result.omitEmscriptenBrowserHost != tc.wantOmitHost {
				t.Fatalf("omitEmscriptenBrowserHost = %v, want %v", result.omitEmscriptenBrowserHost, tc.wantOmitHost)
			}
			if got := slices.Contains(result.effectiveLinkArgs, "-sFILESYSTEM=0"); got != tc.wantOmitFS {
				t.Fatalf("-sFILESYSTEM=0 present = %v, want %v (args=%q)", got, tc.wantOmitFS, result.effectiveLinkArgs)
			}
			if !slices.Contains(result.effectiveLinkArgs, tc.wantRuntimeExport) {
				t.Fatalf("missing %q in %q", tc.wantRuntimeExport, result.effectiveLinkArgs)
			}
			if tc.directEmbind != "" {
				if got := slices.Contains(result.effectiveLinkArgs, "-lembind"); got != tc.wantEmbind {
					t.Fatalf("-lembind present = %v, want %v (args=%q)", got, tc.wantEmbind, result.effectiveLinkArgs)
				}
			}
		})
	}
}
