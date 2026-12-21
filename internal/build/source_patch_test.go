package build

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"go/version"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/crosscompile"
	"github.com/xgo-dev/llgo/internal/env"
	"github.com/xgo-dev/llgo/internal/packages"
	llruntime "github.com/xgo-dev/llgo/runtime"
)

func TestLegacySHA256AMD64SourcePatch(t *testing.T) {
	goroot := t.TempDir()
	srcDir := filepath.Join(goroot, "src", "crypto", "sha256")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	decl := filepath.Join(srcDir, "sha256block_decl.go")
	asm := filepath.Join(srcDir, "sha256block_amd64.s")
	writeFile(t, decl, "package sha256\nfunc block(dig *digest, p []byte)\n")
	writeFile(t, asm, "TEXT ·block(SB), 0, $0-32\n\tRET\n")
	for _, tc := range []struct {
		version string
		arch    string
		want    bool
	}{
		{"go1.20.14", "amd64", true},
		{"go1.21.13", "amd64", true},
		{"go1.22.12", "amd64", true},
		{"go1.23.12", "amd64", false},
		{"go1.22.12", "arm64", false},
	} {
		t.Run(tc.version+"/"+tc.arch, func(t *testing.T) {
			ctx := sourcePatchBuildContext{goos: "linux", goarch: tc.arch, goversion: tc.version}
			changed, overlay, _, err := applySourcePatchForPkg(nil, nil, env.LLGoRuntimeDir(), goroot, "crypto/sha256", ctx)
			if err != nil || changed != tc.want {
				t.Fatalf("patch changed source = %v, want %v (err = %v)", changed, tc.want, err)
			}
			if !tc.want {
				return
			}
			if string(overlay[asm]) != "// replaced by LLGo source patch\n" {
				t.Fatalf("legacy block assembly still selected: %q", overlay[asm])
			}
			decls, err := parser.ParseFile(token.NewFileSet(), decl, overlay[decl], 0)
			if err != nil || len(decls.Decls) != 0 {
				t.Fatalf("legacy block declaration remained: %q (err = %v)", overlay[decl], err)
			}
			replacement := overlay[filepath.Join(srcDir, "z_llgo_patch_block_amd64.go")]
			if !strings.Contains(string(replacement), "blockGeneric(dig, p)") {
				t.Fatalf("generic block replacement is missing: %q", replacement)
			}
		})
	}
}

func TestSourcePatchBuiltinFormatter(t *testing.T) {
	if version.Lang(runtime.Version()) != "go1.27" {
		t.Skip("requires the Go 1.27 fmt source")
	}
	goroot := runtime.GOROOT()
	srcDir := filepath.Join(goroot, "src", "fmt")
	generated := filepath.Join(srcDir, "z_llgo_patch_builtin_format.go")
	for _, test := range []struct {
		name    string
		enabled bool
		base    map[string][]byte
		want    bool
	}{
		{name: "ordinary build"},
		{name: "size build", enabled: true, want: true},
		{name: "user source overlay", enabled: true, base: map[string][]byte{filepath.Join(srcDir, "print.go"): []byte("package fmt")}},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, overlay, files, err := applySourcePatchForPkg(test.base, nil, env.LLGoRuntimeDir(), goroot, "fmt", sourcePatchBuildContext{
				goos: runtime.GOOS, goarch: runtime.GOARCH, goversion: runtime.Version(), builtinFormats: test.enabled,
				buildFlags: []string{"-tags=llgo"},
			})
			if err != nil {
				t.Fatal(err)
			}
			if installed := slices.Contains(files, generated); installed != test.want {
				t.Fatalf("generated formatter listed = %v, want %v", installed, test.want)
			}
			if installed := len(overlay[generated]) != 0; installed != test.want {
				t.Fatalf("generated formatter in overlay = %v, want %v", installed, test.want)
			}
		})
	}
}

func TestWasmRuntimeSourcePatchTypeChecks(t *testing.T) {
	for _, test := range []struct {
		name       string
		goos       string
		profile    crosscompile.WasmProfile
		buildFlags []string
	}{
		{name: "raw js wasm32", goos: "js"},
		{name: "Emscripten wasm32", goos: "js", profile: crosscompile.WasmProfileJ32, buildFlags: []string{"-tags=llgo.wasm.emscripten,nogc"}},
		{name: "Emscripten GC wasm32", goos: "js", profile: crosscompile.WasmProfileJ32, buildFlags: []string{"-tags=llgo,llgo.wasm.emscripten,llgo.wasm.gc.linear"}},
		{name: "Emscripten Memory64", goos: "js", profile: crosscompile.WasmProfileJ64, buildFlags: []string{"-tags=llgo.wasm.emscripten,llgo.wasm.emscripten.memory64,nogc"}},
		{name: "Emscripten GC Memory64", goos: "js", profile: crosscompile.WasmProfileJ64, buildFlags: []string{"-tags=llgo,llgo.wasm.emscripten,llgo.wasm.emscripten.memory64,llgo.wasm.gc.linear"}},
		{name: "WASI wasm32", goos: "wasip1"},
		{name: "WASI GC wasm32", goos: "wasip1", profile: crosscompile.WasmProfileW32, buildFlags: []string{"-tags=llgo,llgo.wasm.wasi,llgo.wasm.gc.linear"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfgEnv := withEnv(os.Environ(), "GOOS="+test.goos, "GOARCH=wasm")
			sourceGo, err := resolveSourceGoConfig(commandEnv{environ: cfgEnv}, "", false)
			if err != nil {
				t.Fatal(err)
			}
			cfgEnv = sourceGo.apply(cfgEnv)
			overlay, llgoFiles, err := buildSourcePatchOverlayForGOROOT(nil, env.LLGoRuntimeDir(), sourceGo.GOROOT, sourcePatchBuildContext{
				goos:       test.goos,
				goarch:     "wasm",
				goversion:  sourceGo.GOVERSION,
				toolTags:   sourceGo.toolTags,
				buildFlags: test.buildFlags,
			})
			if err != nil {
				t.Fatal(err)
			}
			// Use the same source-patch path as Build. Passing these overlays
			// to cmd/go is invalid when a downloaded GOROOT is in GOMODCACHE.
			dedup := packages.NewDeduper()
			dedup.SetLLGoFiles(llgoFiles)
			pkgs, err := packages.LoadEx(dedup, func(sizes types.Sizes, _, _ string) types.Sizes {
				return effectiveTypeSizes(sizes, test.profile)
			}, &packages.Config{
				Mode:       loadSyntax | packages.NeedDeps | packages.NeedModule | packages.NeedExportFile,
				Env:        cfgEnv,
				Fset:       token.NewFileSet(),
				BuildFlags: test.buildFlags,
				ParseFile: func(fset *token.FileSet, filename string, src []byte) (*ast.File, error) {
					if data, ok := overlay[filename]; ok {
						src = data
					}
					return parser.ParseFile(fset, filename, src, parser.AllErrors|parser.ParseComments)
				},
			}, "runtime")
			if err != nil {
				t.Fatal(err)
			}
			if len(pkgs) != 1 {
				t.Fatalf("loaded %d runtime packages, want 1", len(pkgs))
			}
			if pkgs[0].IllTyped {
				logPackageErrors(t, pkgs[0], make(map[string]bool))
				t.Fatal("runtime did not type-check")
			}
		})
	}
}

func TestEmscriptenRuntimeHostImportsUseCABI(t *testing.T) {
	conf := NewDefaultConf(ModeGen)
	conf.Target = "emscripten"
	var runtimeIR string
	var sysrandIR string
	conf.ModuleHook = func(pkg Package) {
		if pkg.PkgPath == "runtime" {
			runtimeIR = pkg.LPkg.String()
		} else if pkg.PkgPath == "crypto/internal/sysrand" {
			sysrandIR = pkg.LPkg.String()
		}
	}
	pkgs, err := Do([]string{"./testdata/wasm-host"}, conf)
	if err != nil {
		t.Fatal(err)
	}
	if len(pkgs) != 1 {
		t.Fatalf("generated %d packages, want 1", len(pkgs))
	}
	if runtimeIR == "" {
		t.Fatal("runtime module was not observed")
	}
	if sysrandIR == "" {
		t.Fatal("crypto/internal/sysrand module was not observed")
	}
	marker := "@runtime.getRandomData"
	at := strings.Index(runtimeIR, marker)
	if at < 0 {
		t.Fatalf("runtime module does not contain %s", marker)
	}
	lineStart := strings.LastIndex(runtimeIR[:at], "\n") + 1
	lineEnd := strings.Index(runtimeIR[at:], "\n")
	if lineEnd < 0 {
		lineEnd = len(runtimeIR)
	} else {
		lineEnd += at
	}
	line := runtimeIR[lineStart:lineEnd]
	if !strings.HasPrefix(line, "define ") {
		t.Fatalf("runtime.getRandomData is not defined by the Emscripten C-ABI bridge: %s", line)
	}
	if !strings.Contains(sysrandIR, marker) {
		t.Fatalf("crypto/internal/sysrand does not call %s", marker)
	}
	if strings.Contains(sysrandIR, `"wasm-import-name"="runtime.getRandomData"`) {
		t.Fatal("crypto/internal/sysrand retains the official gojs host import in the Emscripten profile")
	}
}

func TestGoJSKeepsGOROOTSyscallJS(t *testing.T) {
	conf := NewDefaultConf(ModeGen)
	conf.Goos, conf.Goarch = "js", "wasm"
	if hasAltPkgForTarget(conf, "syscall/js") {
		t.Fatal("J32/GoJS still replaces syscall/js")
	}
	var jsIR string
	conf.ModuleHook = func(pkg Package) {
		if pkg.PkgPath == "syscall/js" {
			jsIR = pkg.LPkg.String()
		}
	}
	if _, err := Do([]string{"./testdata/wasm-callback"}, conf); err != nil {
		t.Fatal(err)
	}
	for _, symbol := range []string{"syscall/js.makeValue", "syscall/js.handleEvent", "syscall/js.hostEventHandler"} {
		if !strings.Contains(jsIR, symbol) {
			t.Errorf("missing GOROOT implementation or host hook %s", symbol)
		}
	}
	if strings.Contains(jsIR, "cEmval") || strings.Contains(jsIR, `"wasm-import-module"="gojs"`) {
		t.Fatal("J32/GoJS still uses an unadapted syscall/js backend")
	}
	conf.Target = "emscripten"
	if !hasAltPkgForTarget(conf, "syscall/js") {
		t.Fatal("named Emscripten profile lost its C-ABI backend")
	}
}

func logPackageErrors(t *testing.T, pkg *packages.Package, seen map[string]bool) {
	t.Helper()
	if pkg == nil || seen[pkg.ID] {
		return
	}
	seen[pkg.ID] = true
	for _, err := range pkg.Errors {
		t.Log(err)
	}
	for _, imported := range pkg.Imports {
		if imported.IllTyped {
			logPackageErrors(t, imported, seen)
		}
	}
}

func TestWasmKeepsStandardLibraryAssembly(t *testing.T) {
	for _, pkgPath := range []string{"internal/runtime/atomic", "crypto/internal/boring/sig", "math"} {
		if llruntime.SourcePatchReplacesAsmForGOARCH(pkgPath, "wasm") {
			t.Fatalf("%s should retain the Go wasm assembly implementation", pkgPath)
		}
		if llruntime.SourcePatchReplacesAsmForGOARCH(pkgPath, "arm64") {
			t.Fatalf("%s native assembly should remain enabled", pkgPath)
		}
	}

	overlay, files, err := buildSourcePatchOverlayForGOROOT(nil, env.LLGoRuntimeDir(), runtime.GOROOT(), sourcePatchBuildContext{
		goos:       "js",
		goarch:     "wasm",
		goversion:  runtime.Version(),
		buildFlags: []string{"-tags=llgo"},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, pkgPath := range []string{"internal/bytealg", "internal/chacha8rand"} {
		if len(files[pkgPath]) != 0 {
			t.Fatalf("%s should use its standard-library wasm implementation", pkgPath)
		}
	}
	for _, file := range []string{
		"internal/bytealg/compare_wasm.s",
		"internal/bytealg/equal_wasm.s",
		"internal/bytealg/indexbyte_wasm.s",
		"internal/chacha8rand/chacha8_stub.s",
		"internal/runtime/atomic/atomic_wasm.s",
	} {
		path := filepath.Join(runtime.GOROOT(), "src", filepath.FromSlash(file))
		if got, ok := overlay[path]; ok {
			t.Fatalf("overlay[%q] unexpectedly replaces standard-library assembly with %q", path, got)
		}
	}
}

func TestSyncAtomicSourcePatchReplacesAsm(t *testing.T) {
	for _, goarch := range []string{
		"386", "amd64", "arm", "arm64", "loong64", "mips", "mips64", "mips64le",
		"ppc64", "ppc64le", "riscv64", "s390x", "wasm",
	} {
		if !llruntime.SourcePatchReplacesAsmForGOARCH("sync/atomic", goarch) {
			t.Fatalf("sync/atomic assembly should be replaced on %s", goarch)
		}
	}

	overlay, _, err := buildSourcePatchOverlayForGOROOT(nil, env.LLGoRuntimeDir(), runtime.GOROOT(), sourcePatchBuildContext{
		goos:      runtime.GOOS,
		goarch:    runtime.GOARCH,
		goversion: runtime.Version(),
	})
	if err != nil {
		t.Fatal(err)
	}
	asmFile := filepath.Join(runtime.GOROOT(), "src", "sync", "atomic", "asm.s")
	if got := string(overlay[asmFile]); got != "// replaced by LLGo source patch\n" {
		t.Fatalf("overlay[%q] = %q, want assembly replacement", asmFile, got)
	}
	patchFile := filepath.Join(runtime.GOROOT(), "src", "sync", "atomic", "z_llgo_patch_atomic.go")
	if got := string(overlay[patchFile]); !strings.Contains(got, "//go:linkname LoadPointer llgo.atomicLoad") {
		t.Fatalf("overlay[%q] does not contain atomic intrinsic linkname:\n%s", patchFile, got)
	}
}

func TestSyncPoolSourcePatchUsesStdlibQueue(t *testing.T) {
	const pkgPath = "sync"
	if !llruntime.HasSourcePatchPkg(pkgPath) {
		t.Fatal("sync should be registered as a source patch package")
	}
	if llruntime.HasAltPkg(pkgPath) {
		t.Fatal("sync should not remain an alt package")
	}

	changed, overlay, files, err := applySourcePatchForPkg(nil, nil, env.LLGoRuntimeDir(), runtime.GOROOT(), pkgPath, sourcePatchBuildContext{
		goos:      runtime.GOOS,
		goarch:    runtime.GOARCH,
		goversion: runtime.Version(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !changed || len(files) != 1 {
		t.Fatalf("sync patch changed = %v, files = %v, want one selected patch", changed, files)
	}

	patchFile := filepath.Join(runtime.GOROOT(), "src", "sync", "z_llgo_patch_pool.go")
	patchSrc := string(overlay[patchFile])
	if !strings.Contains(patchSrc, "func runtime_poolLocalAlloc") {
		t.Fatalf("overlay[%q] does not contain the Pool TLS hooks:\n%s", patchFile, patchSrc)
	}
	if strings.Contains(patchSrc, "runtime/internal/clite/tls") {
		t.Fatalf("overlay[%q] adds a private TLS dependency", patchFile)
	}

	queueFile := filepath.Join(runtime.GOROOT(), "src", "sync", "poolqueue.go")
	if _, ok := overlay[queueFile]; ok {
		t.Fatalf("official Pool queue implementation should remain unchanged: %s", queueFile)
	}
}

func TestSyscallSourcePatchPreservesTargetImplementations(t *testing.T) {
	const pkgPath = "syscall"
	if !llruntime.HasSourcePatchPkg(pkgPath) {
		t.Fatal("syscall should be registered as a source patch package")
	}
	if llruntime.HasAltPkg(pkgPath) {
		t.Fatal("syscall should not remain an alt package")
	}

	for _, target := range []struct {
		goos   string
		goarch string
		asm    []string
	}{
		{goos: "darwin", goarch: "amd64", asm: []string{"asm_darwin_amd64.s", "zsyscall_darwin_amd64.s"}},
		{goos: "darwin", goarch: "arm64", asm: []string{"asm_darwin_arm64.s", "zsyscall_darwin_arm64.s"}},
		{goos: "linux", goarch: "amd64", asm: []string{"asm_linux_amd64.s"}},
		{goos: "linux", goarch: "arm64", asm: []string{"asm_linux_arm64.s"}},
	} {
		t.Run(target.goos+"-"+target.goarch, func(t *testing.T) {
			changed, overlay, files, err := applySourcePatchForPkg(nil, nil, env.LLGoRuntimeDir(), runtime.GOROOT(), pkgPath, sourcePatchBuildContext{
				goos:      target.goos,
				goarch:    target.goarch,
				goversion: runtime.Version(),
			})
			if err != nil {
				t.Fatal(err)
			}
			wantCount := 2
			if target.goos == "linux" {
				wantCount++ // owned-thread entry points and credential pointers
			}
			if !changed || len(files) != wantCount {
				t.Fatalf("syscall patch changed = %v, files = %v, want %d selected patches", changed, files, wantCount)
			}
			allThreads := false
			for _, file := range files {
				allThreads = allThreads || filepath.Base(file) == "allthreads_linux.go"
				patchFile := filepath.Join(runtime.GOROOT(), "src", "syscall", "z_llgo_patch_"+filepath.Base(file))
				if strings.Contains(string(overlay[patchFile]), "github.com/xgo-dev/llgo/runtime") {
					t.Fatalf("overlay[%q] adds a private runtime dependency", patchFile)
				}
			}
			if allThreads != (target.goos == "linux") {
				t.Fatalf("all-thread patch selected = %v for %s", allThreads, target.goos)
			}
			for _, name := range target.asm {
				asmFile := filepath.Join(runtime.GOROOT(), "src", "syscall", name)
				if got := string(overlay[asmFile]); got != "// replaced by LLGo source patch\n" {
					t.Fatalf("overlay[%q] = %q, want assembly replacement", asmFile, got)
				}
			}
		})
	}

	for _, wasm := range []struct {
		goos   string
		goarch string
	}{
		{goos: "wasip1", goarch: "wasm"},
		{goos: "js", goarch: "wasm"},
	} {
		changed, _, files, err := applySourcePatchForPkg(nil, nil, env.LLGoRuntimeDir(), runtime.GOROOT(), pkgPath, sourcePatchBuildContext{
			goos:      wasm.goos,
			goarch:    wasm.goarch,
			goversion: runtime.Version(),
		})
		if err != nil {
			t.Fatal(err)
		}
		if changed || len(files) != 0 {
			t.Fatalf("%s/%s syscall patch changed = %v, files = %v, want official implementation", wasm.goos, wasm.goarch, changed, files)
		}
	}

	changed, overlay, files, err := applySourcePatchForPkg(nil, nil, env.LLGoRuntimeDir(), runtime.GOROOT(), pkgPath, sourcePatchBuildContext{
		goos:       "js",
		goarch:     "wasm",
		goversion:  runtime.Version(),
		buildFlags: []string{"-tags=llgo.wasm.workers"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !changed || len(files) != 1 || filepath.Base(files[0]) != "fs_js_wasm_workers.go" {
		t.Fatalf("worker syscall patch changed = %v, files = %v, want only the worker handle patch", changed, files)
	}
	original := filepath.Join(runtime.GOROOT(), "src", "syscall", "fs_js.go")
	filtered := string(overlay[original])
	parsed, err := parser.ParseFile(token.NewFileSet(), original, filtered, parser.SkipObjectResolution)
	if err != nil {
		t.Fatalf("parse filtered syscall source: %v", err)
	}
	workerLocal := map[string]bool{
		"jsProcess": true, "jsPath": true, "jsFS": true, "constants": true, "uint8Array": true,
	}
	for _, decl := range parsed.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.VAR {
			continue
		}
		for _, spec := range gen.Specs {
			for _, name := range spec.(*ast.ValueSpec).Names {
				if workerLocal[name.Name] {
					t.Fatalf("official syscall source retained worker-local declaration %q:\n%s", name.Name, filtered)
				}
			}
		}
	}
	patchFile := filepath.Join(runtime.GOROOT(), "src", "syscall", "z_llgo_patch_fs_js_wasm_workers.go")
	if patch := string(overlay[patchFile]); !strings.Contains(patch, "//llgointernal:tls") {
		t.Fatalf("worker syscall patch does not make host handles physical TLS:\n%s", patch)
	}
}

func TestArmBaremetalAtomicSourcePatchReplacesAsm(t *testing.T) {
	const pkgPath = "internal/runtime/atomic"
	if !llruntime.HasSourcePatchPkg(pkgPath) {
		t.Fatal("internal/runtime/atomic should be registered as a source patch package")
	}
	if llruntime.HasAltPkg(pkgPath) {
		t.Fatal("internal/runtime/atomic should not remain an alt package")
	}
	if !llruntime.SourcePatchReplacesAsmForGOARCH(pkgPath, "arm") {
		t.Fatal("internal/runtime/atomic ARM assembly should be replaceable by its source patch")
	}

	runtimeDir := env.LLGoRuntimeDir()
	ctx := sourcePatchBuildContext{
		goos:       "linux",
		goarch:     "arm",
		goversion:  runtime.Version(),
		buildFlags: []string{"-tags=llgo,baremetal"},
	}
	changed, overlay, files, err := applySourcePatchForPkg(nil, nil, runtimeDir, runtime.GOROOT(), pkgPath, ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !changed || len(files) != 1 {
		t.Fatalf("baremetal ARM patch changed = %v, files = %v, want one selected patch", changed, files)
	}
	asmFile := filepath.Join(runtime.GOROOT(), "src", "internal", "runtime", "atomic", "atomic_arm.s")
	if got := string(overlay[asmFile]); got != "// replaced by LLGo source patch\n" {
		t.Fatalf("overlay[%q] = %q, want assembly replacement", asmFile, got)
	}

	ctx.buildFlags = []string{"-tags=llgo"}
	changed, _, files, err = applySourcePatchForPkg(nil, nil, runtimeDir, runtime.GOROOT(), pkgPath, ctx)
	if err != nil {
		t.Fatal(err)
	}
	if changed || len(files) != 0 {
		t.Fatalf("non-baremetal ARM patch changed = %v, files = %v, want no selected patch", changed, files)
	}
}

// TestArmBaremetalSyscallLinuxSourcePatchSelection pins the Syscall6 answer
// internal/runtime/syscall/linux gets for each arm build flavor: baremetal
// images must select the C-library write bridge (the fmt console depends on
// it), hosted arm images keep the portable ENOSYS replacement.
func TestArmBaremetalSyscallLinuxSourcePatchSelection(t *testing.T) {
	const pkgPath = "internal/runtime/syscall/linux"
	if !llruntime.HasSourcePatchPkg(pkgPath) {
		t.Fatal("internal/runtime/syscall/linux should be registered as a source patch package")
	}
	if !llruntime.SourcePatchReplacesAsmForGOARCH(pkgPath, "arm") {
		t.Fatal("internal/runtime/syscall/linux ARM assembly should be replaceable by its source patch")
	}

	runtimeDir := env.LLGoRuntimeDir()
	ctx := sourcePatchBuildContext{
		goos:       "linux",
		goarch:     "arm",
		goversion:  runtime.Version(),
		buildFlags: []string{"-tags=llgo,baremetal"},
	}
	changed, overlay, files, err := applySourcePatchForPkg(nil, nil, runtimeDir, runtime.GOROOT(), pkgPath, ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !changed || len(files) != 1 || filepath.Base(files[0]) != "syscall6_baremetal_arm.go" {
		t.Fatalf("baremetal ARM patch files = %v, want [syscall6_baremetal_arm.go]", files)
	}
	asmFile := filepath.Join(runtime.GOROOT(), "src", "internal", "runtime", "syscall", "linux", "asm_linux_arm.s")
	if got := string(overlay[asmFile]); got != "// replaced by LLGo source patch\n" {
		t.Fatalf("overlay[%q] = %q, want assembly replacement", asmFile, got)
	}

	ctx.buildFlags = []string{"-tags=llgo"}
	changed, _, files, err = applySourcePatchForPkg(nil, nil, runtimeDir, runtime.GOROOT(), pkgPath, ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !changed || len(files) != 1 || filepath.Base(files[0]) != "syscall6_arm.go" {
		t.Fatalf("non-baremetal ARM patch files = %v, want [syscall6_arm.go]", files)
	}
}

func TestUniqueSourcePatchUsesStdlibDependencyGraph(t *testing.T) {
	const pkgPath = "unique"
	if !llruntime.HasSourcePatchPkg(pkgPath) {
		t.Fatal("unique should be registered as a source patch package")
	}
	if llruntime.HasAltPkg(pkgPath) {
		t.Fatal("unique should not remain an alt package")
	}

	for _, tc := range []struct {
		version   string
		wantFiles int
	}{
		{version: "go1.24.0", wantFiles: 1},
		{version: "go1.25.0", wantFiles: 1},
		{version: "go1.26.0", wantFiles: 2},
	} {
		t.Run(tc.version, func(t *testing.T) {
			changed, overlay, files, err := applySourcePatchForPkg(nil, nil, env.LLGoRuntimeDir(), runtime.GOROOT(), pkgPath, sourcePatchBuildContext{
				goos:      runtime.GOOS,
				goarch:    runtime.GOARCH,
				goversion: tc.version,
			})
			if err != nil {
				t.Fatal(err)
			}
			if !changed || len(files) != tc.wantFiles {
				t.Fatalf("unique patch changed = %v, files = %v, want %d selected patches", changed, files, tc.wantFiles)
			}
			for _, file := range files {
				src := string(overlay[filepath.Join(runtime.GOROOT(), "src", "unique", "z_llgo_patch_"+filepath.Base(file))])
				if strings.Contains(src, "github.com/xgo-dev/llgo/runtime/abi") {
					t.Fatalf("source patch %s adds the private runtime/abi dependency", file)
				}
			}
			clonePatch := filepath.Join(runtime.GOROOT(), "src", "unique", "z_llgo_patch_clone.go")
			if got := string(overlay[clonePatch]); !strings.Contains(got, `"internal/abi"`) || !strings.Contains(got, "func clone") {
				t.Fatalf("overlay[%q] does not contain the clone replacement:\n%s", clonePatch, got)
			}
			if tc.wantFiles == 2 {
				handlePatch := filepath.Join(runtime.GOROOT(), "src", "unique", "z_llgo_patch_handle.go")
				if got := string(overlay[handlePatch]); !strings.Contains(got, "type Handle") {
					t.Fatalf("overlay[%q] does not contain the Handle replacement:\n%s", handlePatch, got)
				}
			}
		})
	}
}

func TestRuntimeMapsTypeStringPatchMatchesGo125(t *testing.T) {
	const pkgPath = "internal/runtime/maps"
	patchFile := filepath.Join(runtime.GOROOT(), "src", filepath.FromSlash(pkgPath), "z_llgo_patch_typestring_go125.go")
	for _, version := range []string{"go1.24.0", "go1.25.0", "go1.26.0"} {
		t.Run(version, func(t *testing.T) {
			_, overlay, _, err := applySourcePatchForPkg(nil, nil, env.LLGoRuntimeDir(), runtime.GOROOT(), pkgPath, sourcePatchBuildContext{
				goos:      runtime.GOOS,
				goarch:    runtime.GOARCH,
				goversion: version,
			})
			if err != nil {
				t.Fatal(err)
			}
			_, got := overlay[patchFile]
			if want := version == "go1.25.0"; got != want {
				t.Fatalf("Go 1.25 typeString patch present = %v, want %v", got, want)
			}
			if version == "go1.25.0" && !strings.Contains(string(overlay[patchFile]), "if typ == nil") {
				t.Fatal("Go 1.25 typeString patch should preserve the nil guard")
			}
			if version == "go1.26.0" {
				mapKeyPatch := filepath.Join(runtime.GOROOT(), "src", filepath.FromSlash(pkgPath), "z_llgo_patch_mapkey_go126.go")
				if !strings.Contains(string(overlay[mapKeyPatch]), "if typ == nil") {
					t.Fatal("Go 1.26 typeString patch should preserve the nil guard")
				}
			}
		})
	}
}

func TestCompilePkgSFilesSkipsSourcePatchedAssembly(t *testing.T) {
	got, err := compilePkgSFiles(
		&context{
			buildConf:  &Config{Goarch: "amd64"},
			patchFiles: map[string][]string{"sync/atomic": {"atomic.go"}},
		},
		nil,
		&packages.Package{PkgPath: "sync/atomic"},
		false,
	)
	if err != nil {
		t.Fatal(err)
	}
	if got != nil {
		t.Fatalf("compilePkgSFiles returned %v, want no object files", got)
	}
}

func TestBaremetalARMSourcePatchAssembly(t *testing.T) {
	for _, test := range []struct {
		pkg, filename, goversion string
	}{
		{"runtime/internal/atomic", "atomic_arm.s", "go1.20"},
		{"runtime/internal/syscall", "asm_linux_arm.s", "go1.20"},
		{"internal/bytealg", "compare_arm.s", "go1.20"},
		{"internal/chacha8rand", "chacha8_stub.s", "go1.22"},
		{"internal/runtime/syscall", "asm_linux_arm.s", "go1.23"},
		{"internal/runtime/syscall/linux", "asm_linux_arm.s", "go1.26"},
	} {
		t.Run(test.pkg, func(t *testing.T) {
			goroot := t.TempDir()
			target := sourcePatchBuildContext{goos: "linux", goarch: "arm", goversion: test.goversion}
			path := filepath.Join(goroot, "src", filepath.FromSlash(test.pkg), test.filename)
			mustWriteFile(t, path, "TEXT ·unused(SB),$0\n")
			for _, tags := range []struct {
				flags, targetTags []string
				baremetal         bool
			}{
				{[]string{"-tags=llgo"}, nil, false},
				{[]string{"-tags=llgo,baremetal,llgo.baremetal.stdio"}, nil, true},
				{[]string{"-tags=llgo"}, []string{"baremetal", "llgo.baremetal.stdio"}, true},
			} {
				target.buildFlags, target.targetTags = tags.flags, tags.targetTags
				_, overlay, files, err := applySourcePatchForPkg(nil, nil, env.LLGoRuntimeDir(), goroot, test.pkg, target)
				if err != nil {
					t.Fatal(err)
				}
				if _, replaced := overlay[path]; replaced != tags.baremetal {
					t.Fatalf("assembly replaced = %v with tags %+v", replaced, tags)
				}
				if tags.baremetal {
					ctx := &context{
						conf:         &packages.Config{BuildFlags: target.buildFlags},
						buildConf:    &Config{Goarch: "arm"},
						crossCompile: crosscompile.Export{BuildTags: target.targetTags},
						patchFiles:   map[string][]string{test.pkg: files},
						sfilesCache:  map[string][]string{test.pkg: {path}},
					}
					planned, err := compiledPkgSFiles(ctx, &packages.Package{ID: test.pkg, PkgPath: test.pkg})
					if err != nil || len(planned) != 0 {
						t.Fatalf("source-patched assembly planned = %v, error = %v", planned, err)
					}
				}
			}
		})
	}
}

func TestSourcePatchAssemblyMatchError(t *testing.T) {
	goroot := t.TempDir()
	runtimeDir := t.TempDir()
	const pkgPath = "sync/atomic"
	srcDir := filepath.Join(goroot, "src", filepath.FromSlash(pkgPath))
	patchDir := filepath.Join(runtimeDir, "_patch", filepath.FromSlash(pkgPath))

	if err := os.MkdirAll(filepath.Join(srcDir, "adir"), 0755); err != nil {
		t.Fatal(err)
	}
	mustWriteFile(t, filepath.Join(srcDir, "bad_amd64.s"), "//go:build (\n")
	mustWriteFile(t, filepath.Join(patchDir, "atomic.go"), "package atomic\n")

	_, _, _, err := applySourcePatchForPkg(nil, nil, runtimeDir, goroot, pkgPath, sourcePatchBuildContext{
		goos:   "linux",
		goarch: "amd64",
	})
	if err == nil || !strings.Contains(err.Error(), "match stdlib assembly file") {
		t.Fatalf("applySourcePatchForPkg error = %v, want assembly match error", err)
	}
}

func TestSourcePatchSourceMatchError(t *testing.T) {
	for _, directive := range []string{"//llgo:skipall", "//llgo:skip Target"} {
		t.Run(directive, func(t *testing.T) {
			goroot := t.TempDir()
			runtimeDir := t.TempDir()
			const pkgPath = "demo"
			srcDir := filepath.Join(goroot, "src", pkgPath)
			patchDir := filepath.Join(runtimeDir, "_patch", pkgPath)
			mustWriteFile(t, filepath.Join(srcDir, "bad_linux.go"), "//go:build (\n")
			mustWriteFile(t, filepath.Join(patchDir, "patch.go"), "package demo\n\n"+directive+"\nfunc Target() {}\n")

			_, _, _, err := applySourcePatchForPkg(nil, nil, runtimeDir, goroot, pkgPath, sourcePatchBuildContext{
				goos:   "linux",
				goarch: "amd64",
			})
			if err == nil || !strings.Contains(err.Error(), "match stdlib source file") {
				t.Fatalf("applySourcePatchForPkg error = %v, want source match error", err)
			}
		})
	}
}

func TestBuildSourcePatchOverlayForIter(t *testing.T) {
	overlay, _, err := buildSourcePatchOverlayForGOROOT(nil, env.LLGoRuntimeDir(), runtime.GOROOT(), sourcePatchBuildContext{})
	if err != nil {
		t.Fatal(err)
	}

	iterDir := filepath.Join(runtime.GOROOT(), "src", "iter")
	patchFile := filepath.Join(iterDir, "z_llgo_patch_iter.go")
	patchSrc, ok := overlay[patchFile]
	if !ok {
		t.Fatalf("missing source patch file %s", patchFile)
	}
	if !strings.Contains(string(patchSrc), "func Pull[V any]") {
		t.Fatalf("source patch file %s does not contain iter replacement", patchFile)
	}
	normalizedPatchSrc := strings.ReplaceAll(string(patchSrc), "\r\n", "\n")
	if !strings.HasPrefix(normalizedPatchSrc, sourcePatchLineDirective(filepath.Join(env.LLGoRuntimeDir(), "_patch", "iter", "iter.go"))) {
		t.Fatalf("source patch file %s is missing line directive, got:\n%s", patchFile, patchSrc)
	}

	stdFile := filepath.Join(iterDir, "iter.go")
	stdSrc, ok := overlay[stdFile]
	if !ok {
		t.Fatalf("missing stub overlay for %s", stdFile)
	}
	got := string(stdSrc)
	if !strings.Contains(got, "package iter") {
		t.Fatalf("stub overlay for %s lost package clause", stdFile)
	}
	if strings.Contains(got, "func Pull") {
		t.Fatalf("stub overlay for %s still contains original declarations", stdFile)
	}
}

func TestBuildInjectedSourcePatchFilePreservesNewlines(t *testing.T) {
	for _, test := range []struct {
		name    string
		src     string
		newline string
	}{
		{name: "LF", src: "package demo\n", newline: "\n"},
		{name: "CRLF", src: "package demo\r\n", newline: "\r\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := buildInjectedSourcePatchFile("patch.go", []byte(test.src))
			want := "//line patch.go:1" + test.newline + test.src
			if string(got) != want {
				t.Fatalf("buildInjectedSourcePatchFile() = %q, want %q", got, want)
			}
		})
	}
}

func TestIterUsesSourcePatchInsteadOfAltPkg(t *testing.T) {
	if !llruntime.HasSourcePatchPkg("iter") {
		t.Fatal("iter should be registered as a source patch package")
	}
	if llruntime.HasAltPkg("iter") {
		t.Fatal("iter should not remain an alt package")
	}
}

func TestBuildSourcePatchOverlayForGo126Payloads(t *testing.T) {
	goroot := t.TempDir()
	mustWriteFile(t, filepath.Join(goroot, "src", "internal", "sync", "hashtriemap.go"), `package sync

type HashTrieMap[K comparable, V any] struct{}
`)
	mustWriteFile(t, filepath.Join(goroot, "src", "internal", "sync", "mutex.go"), `package sync

type Mutex struct{}
`)
	mustWriteFile(t, filepath.Join(goroot, "src", "crypto", "internal", "constanttime", "constant_time.go"), `package constanttime

func boolToUint8(bool) uint8
`)

	overlay, _, err := buildSourcePatchOverlayForGOROOT(nil, env.LLGoRuntimeDir(), goroot, sourcePatchBuildContext{
		goos:      runtime.GOOS,
		goarch:    runtime.GOARCH,
		goversion: "go1.26.0",
	})
	if err != nil {
		t.Fatal(err)
	}

	syncDir := filepath.Join(goroot, "src", "internal", "sync")
	syncPatch := filepath.Join(syncDir, "z_llgo_patch_hashtriemap.go")
	if src, ok := overlay[syncPatch]; !ok {
		t.Fatalf("missing source patch file %s", syncPatch)
	} else if !strings.Contains(string(src), "type HashTrieMap") {
		t.Fatalf("source patch file %s does not contain HashTrieMap replacement", syncPatch)
	}
	if stdSrc := string(overlay[filepath.Join(syncDir, "hashtriemap.go")]); strings.Contains(stdSrc, "type HashTrieMap") {
		t.Fatalf("stub overlay for internal/sync still contains HashTrieMap: %s", stdSrc)
	}

	constanttimeDir := filepath.Join(goroot, "src", "crypto", "internal", "constanttime")
	constanttimePatch := filepath.Join(constanttimeDir, "z_llgo_patch_constant_time.go")
	if src, ok := overlay[constanttimePatch]; !ok {
		t.Fatalf("missing source patch file %s", constanttimePatch)
	} else if !strings.Contains(string(src), "//go:linkname boolToUint8 llgo.boolToUint8") {
		t.Fatalf("source patch file %s does not contain boolToUint8 linkname", constanttimePatch)
	}
}

func TestGo126PayloadsUseSourcePatchInsteadOfAltPkg(t *testing.T) {
	for _, pkgPath := range []string{"internal/sync", "crypto/internal/constanttime"} {
		if !llruntime.HasSourcePatchPkg(pkgPath) {
			t.Fatalf("%s should be registered as a source patch package", pkgPath)
		}
		if llruntime.HasAltPkg(pkgPath) {
			t.Fatalf("%s should not remain an alt package", pkgPath)
		}
	}
}

func TestRuntimeHooksUseSourcePatchesInsteadOfAltPkgs(t *testing.T) {
	for _, pkgPath := range []string{"internal/runtime/maps", "internal/runtime/sys", "sync/atomic", "unique"} {
		if !llruntime.HasSourcePatchPkg(pkgPath) {
			t.Fatalf("%s should be registered as a source patch package", pkgPath)
		}
		if llruntime.HasAltPkg(pkgPath) {
			t.Fatalf("%s should not remain an alt package", pkgPath)
		}
	}
}

func TestApplySourcePatchForPkg_Cases(t *testing.T) {
	for _, caseName := range []string{
		"default-override",
		"generic-constraints-and-interface",
		"generic-type-and-method",
		"multi-file-skipall",
		"multi-file-with-asm",
		"skip-and-override",
		"skipall",
		"type-alias-and-grouped-values",
	} {
		t.Run(caseName, func(t *testing.T) {
			runSourcePatchCase(t, caseName)
		})
	}
}

func TestApplySourcePatchForPkg_MissingStdlibPkg(t *testing.T) {
	goroot := t.TempDir()
	runtimeDir := t.TempDir()
	pkgPath := "iter"
	patchDir := filepath.Join(runtimeDir, "_patch", pkgPath)
	mustWriteFile(t, filepath.Join(patchDir, "iter.go"), `package iter

//llgo:skipall

func Pull[V any](seq func(func(V) bool)) {}
`)

	changed, overlay, _, err := applySourcePatchForPkg(nil, nil, runtimeDir, goroot, pkgPath, sourcePatchBuildContext{})
	if err != nil {
		t.Fatal(err)
	}
	if changed {
		t.Fatal("expected missing stdlib package to skip source patching")
	}
	if overlay != nil {
		t.Fatalf("expected no overlay for missing stdlib package, got %v entries", len(overlay))
	}
}

func TestApplySourcePatchForPkg_BuildTaggedPatch(t *testing.T) {
	goroot := t.TempDir()
	runtimeDir := t.TempDir()
	pkgPath := "demo"
	srcDir := filepath.Join(goroot, "src", pkgPath)
	patchDir := filepath.Join(runtimeDir, "_patch", pkgPath)
	mustWriteFile(t, filepath.Join(srcDir, "demo.go"), `package demo

func Old() string { return "old" }
`)
	mustWriteFile(t, filepath.Join(patchDir, "patch.go"), `//go:build go1.26
//llgo:skipall
package demo

const Only = "patched"
`)

	changed, overlay, _, err := applySourcePatchForPkg(nil, nil, runtimeDir, goroot, pkgPath, sourcePatchBuildContext{
		goos:      runtime.GOOS,
		goarch:    runtime.GOARCH,
		goversion: "go1.24.11",
	})
	if err != nil {
		t.Fatal(err)
	}
	if changed {
		t.Fatalf("expected go1.26-tagged patch to be ignored on go1.24, got overlay: %#v", overlay)
	}

	changed, overlay, _, err = applySourcePatchForPkg(nil, nil, runtimeDir, goroot, pkgPath, sourcePatchBuildContext{
		goos:      runtime.GOOS,
		goarch:    runtime.GOARCH,
		goversion: "go1.26.0",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("expected go1.26-tagged patch to apply on go1.26")
	}
}

func TestApplySourcePatchForPkg_FiltersOnlyTargetFiles(t *testing.T) {
	goroot := t.TempDir()
	runtimeDir := t.TempDir()
	pkgPath := "demo"
	srcDir := filepath.Join(goroot, "src", pkgPath)
	patchDir := filepath.Join(runtimeDir, "_patch", pkgPath)
	mustWriteFile(t, filepath.Join(srcDir, "demo_linux.go"), `package demo

func Target() string { return "linux" }
`)
	mustWriteFile(t, filepath.Join(srcDir, "demo_windows.go"), `package demo

func Target() string { return "windows" }
`)
	mustWriteFile(t, filepath.Join(srcDir, "demo_experiment.go"), `//go:build goexperiment.future

package demo

func Experiment() string { return "experiment" }
`)
	mustWriteFile(t, filepath.Join(patchDir, "patch.go"), `package demo

//llgo:skip Target Experiment
func Target() string { return "patched" }
func Experiment() string { return "patched" }
`)

	changed, overlay, _, err := applySourcePatchForPkg(nil, nil, runtimeDir, goroot, pkgPath, sourcePatchBuildContext{
		goos:   "linux",
		goarch: "amd64",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("expected source patch overlay to change package")
	}
	if _, ok := overlay[filepath.Join(srcDir, "demo_linux.go")]; !ok {
		t.Fatal("active target source was not filtered")
	}
	if _, ok := overlay[filepath.Join(srcDir, "demo_experiment.go")]; !ok {
		t.Fatal("target source with a different tool tag was not filtered")
	}
	if _, ok := overlay[filepath.Join(srcDir, "demo_windows.go")]; ok {
		t.Fatal("source for a different target should not be parsed or overlaid")
	}
}

func TestApplySourcePatchForPkg_SkipAllFiltersTargetFiles(t *testing.T) {
	goroot := t.TempDir()
	runtimeDir := t.TempDir()
	const pkgPath = "demo"
	srcDir := filepath.Join(goroot, "src", pkgPath)
	patchDir := filepath.Join(runtimeDir, "_patch", pkgPath)
	mustWriteFile(t, filepath.Join(srcDir, "demo_linux.go"), "package demo\n")
	mustWriteFile(t, filepath.Join(srcDir, "demo_windows.go"), "package demo\n")
	mustWriteFile(t, filepath.Join(patchDir, "patch.go"), `package demo

//llgo:skipall
`)

	changed, overlay, _, err := applySourcePatchForPkg(nil, nil, runtimeDir, goroot, pkgPath, sourcePatchBuildContext{
		goos:   "linux",
		goarch: "amd64",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("expected source patch overlay to change package")
	}
	if _, ok := overlay[filepath.Join(srcDir, "demo_linux.go")]; !ok {
		t.Fatal("active target source was not stubbed")
	}
	if _, ok := overlay[filepath.Join(srcDir, "demo_windows.go")]; ok {
		t.Fatal("source for a different target should not be stubbed")
	}
}

func TestSourcePatchMayContainSkip(t *testing.T) {
	tests := []struct {
		name  string
		src   string
		skips []string
		want  bool
	}{
		{"function", "package p\nfunc Target() {}\n", []string{"Target"}, true},
		{"qualified function", "package p\nfunc Target() {}\n", []string{"p.Target"}, true},
		{"method", "package p\nfunc (*T) Method() {}\n", []string{"(*T).Method"}, true},
		{"absent", "package p\nfunc Other() {}\n", []string{"Target"}, false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			skips := make(map[string]struct{}, len(test.skips))
			for _, name := range test.skips {
				skips[name] = struct{}{}
			}
			if got := sourcePatchMayContainSkip([]byte(test.src), skips); got != test.want {
				t.Fatalf("sourcePatchMayContainSkip() = %v, want %v", got, test.want)
			}
		})
	}
}

func TestApplySourcePatchForPkg_UnreadableStdlibPkg(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("chmod-based permission test is Unix-only")
	}
	goroot := t.TempDir()
	runtimeDir := t.TempDir()
	pkgPath := "iter"
	srcDir := filepath.Join(goroot, "src", pkgPath)
	patchDir := filepath.Join(runtimeDir, "_patch", pkgPath)
	if err := os.MkdirAll(srcDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(srcDir, 0); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(srcDir, 0755)
	mustWriteFile(t, filepath.Join(patchDir, "iter.go"), `package iter

//llgo:skipall

func Pull[V any](seq func(func(V) bool)) {}
`)

	changed, overlay, _, err := applySourcePatchForPkg(nil, nil, runtimeDir, goroot, pkgPath, sourcePatchBuildContext{})
	if err != nil {
		t.Fatal(err)
	}
	if changed {
		t.Fatal("expected unreadable stdlib package to skip source patching")
	}
	if overlay != nil {
		t.Fatalf("expected no overlay for unreadable stdlib package, got %v entries", len(overlay))
	}
}

func runSourcePatchCase(t *testing.T, caseName string) {
	t.Helper()

	assetRoot := filepath.Join(env.LLGoRuntimeDir(), "_patch", "_test", caseName)
	goroot := t.TempDir()
	runtimeDir := t.TempDir()
	const pkgPath = "demo"
	srcDir := filepath.Join(goroot, "src", pkgPath)
	patchDir := filepath.Join(runtimeDir, "_patch", pkgPath)

	copyTree(t, filepath.Join(assetRoot, "pkg"), srcDir)
	copyTree(t, filepath.Join(assetRoot, "patch"), patchDir)

	changed, overlay, _, err := applySourcePatchForPkg(nil, nil, runtimeDir, goroot, pkgPath, sourcePatchBuildContext{})
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("expected source patch overlay to change package")
	}

	assertOverlayMatchesOutput(t, overlay, srcDir, filepath.Join(assetRoot, "output"), runtimeDir)
	assertGeneratedPatchPositions(t, overlay, srcDir, patchDir)
}

func copyTree(t *testing.T, srcRoot, dstRoot string) {
	t.Helper()
	err := filepath.WalkDir(srcRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(srcRoot, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dstRoot, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0755)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0644)
	})
	if err != nil {
		t.Fatal(err)
	}
}

func assertOverlayMatchesOutput(t *testing.T, overlay map[string][]byte, srcRoot, outputRoot, runtimeDir string) {
	t.Helper()

	got := overlayFilesUnderRoot(t, overlay, srcRoot)
	want := readTextFiles(t, outputRoot, runtimeDir)

	gotNames := sortedMapKeys(got)
	wantNames := sortedMapKeys(want)
	assertExactString(t, "overlay file list", strings.Join(gotNames, "\n"), strings.Join(wantNames, "\n"))

	for _, name := range wantNames {
		assertExactString(t, "overlay file "+name, got[name], want[name])
	}
}

func overlayFilesUnderRoot(t *testing.T, overlay map[string][]byte, root string) map[string]string {
	t.Helper()
	out := make(map[string]string)
	for filename, src := range overlay {
		rel, err := filepath.Rel(root, filename)
		if err != nil {
			t.Fatal(err)
		}
		if rel == "." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || rel == ".." {
			continue
		}
		out[filepath.ToSlash(rel)] = string(src)
	}
	return out
}

func readTextFiles(t *testing.T, root, runtimeDir string) map[string]string {
	t.Helper()
	out := make(map[string]string)
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		key := filepath.ToSlash(rel)
		if strings.HasSuffix(key, ".txt") {
			key = strings.TrimSuffix(key, ".txt")
		}
		out[key] = expandSourcePatchOutputTemplate(string(data), runtimeDir)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func expandSourcePatchOutputTemplate(src, runtimeDir string) string {
	patchRoot := filepath.ToSlash(filepath.Join(runtimeDir, "_patch"))
	return strings.ReplaceAll(src, "{{PATCH_ROOT}}", patchRoot)
}

func sortedMapKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func assertGeneratedPatchPositions(t *testing.T, overlay map[string][]byte, srcRoot, patchRoot string) {
	t.Helper()
	for rel, src := range overlayFilesUnderRoot(t, overlay, srcRoot) {
		base := filepath.Base(rel)
		if !strings.HasPrefix(base, "z_llgo_patch_") {
			continue
		}
		original := strings.TrimPrefix(base, "z_llgo_patch_")
		patchFile := filepath.Join(patchRoot, filepath.Dir(rel), original)
		for _, target := range patchedTargetsOfFile(t, patchFile) {
			assertPatchedPosition(t, src, filepath.Join(srcRoot, filepath.FromSlash(rel)), patchFile, target.key, target.line)
		}
	}
}

type patchedTarget struct {
	key  string
	line int
}

func patchedTargetsOfFile(t *testing.T, filename string) []patchedTarget {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filename, nil, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	targets := []patchedTarget{{
		key:  "package",
		line: fset.Position(file.Package).Line,
	}}
	for _, decl := range file.Decls {
		switch decl := decl.(type) {
		case *ast.FuncDecl:
			key := "func:" + decl.Name.Name
			if decl.Recv != nil && len(decl.Recv.List) != 0 {
				key = "method:" + recvPatchKey(decl.Recv.List[0].Type) + "." + decl.Name.Name
			}
			targets = append(targets, patchedTarget{
				key:  key,
				line: fset.Position(decl.Name.Pos()).Line,
			})
		case *ast.GenDecl:
			kind := strings.ToLower(decl.Tok.String())
			for _, spec := range decl.Specs {
				switch spec := spec.(type) {
				case *ast.TypeSpec:
					targets = append(targets, patchedTarget{
						key:  "type:" + spec.Name.Name,
						line: fset.Position(spec.Name.Pos()).Line,
					})
				case *ast.ValueSpec:
					for _, name := range spec.Names {
						targets = append(targets, patchedTarget{
							key:  kind + ":" + name.Name,
							line: fset.Position(name.Pos()).Line,
						})
					}
				}
			}
		}
	}
	return targets
}

func mustWriteFile(t *testing.T, filename, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(filename), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filename, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

func sourcePatchLineDirective(filename string) string {
	return "//line " + filepath.ToSlash(filename) + ":1\n"
}

func assertExactString(t *testing.T, label, got, want string) {
	t.Helper()
	if got != want {
		t.Fatalf("%s mismatch\nwant:\n%q\n\ngot:\n%q", label, want, got)
	}
}

func assertPatchedPosition(t *testing.T, src, generatedFilename, wantFilename, target string, wantLine int) {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, generatedFilename, src, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	pos, ok := findPatchedPosition(file, target)
	if !ok {
		t.Fatalf("target %q not found", target)
	}
	got := fset.Position(pos)
	if filepath.ToSlash(got.Filename) != filepath.ToSlash(wantFilename) || got.Line != wantLine {
		t.Fatalf("target %q position mismatch: want %s:%d, got %s:%d", target, filepath.ToSlash(wantFilename), wantLine, filepath.ToSlash(got.Filename), got.Line)
	}
}

func findPatchedPosition(file *ast.File, target string) (token.Pos, bool) {
	if target == "package" {
		return file.Package, true
	}
	for _, decl := range file.Decls {
		switch decl := decl.(type) {
		case *ast.FuncDecl:
			key := "func:" + decl.Name.Name
			if decl.Recv != nil && len(decl.Recv.List) != 0 {
				key = "method:" + recvPatchKey(decl.Recv.List[0].Type) + "." + decl.Name.Name
			}
			if key == target {
				return decl.Name.Pos(), true
			}
		case *ast.GenDecl:
			for _, spec := range decl.Specs {
				switch spec := spec.(type) {
				case *ast.TypeSpec:
					if "type:"+spec.Name.Name == target {
						return spec.Name.Pos(), true
					}
				case *ast.ValueSpec:
					kind := strings.ToLower(decl.Tok.String())
					for _, name := range spec.Names {
						if kind+":"+name.Name == target {
							return name.Pos(), true
						}
					}
				}
			}
		}
	}
	return token.NoPos, false
}

func TestLLVMAESPatchPreservesCAST(t *testing.T) {
	const pkg = "crypto/internal/fips140/aes"
	goroot := runtime.GOROOT()
	overlay, files, err := buildSourcePatchOverlayForGOROOT(nil, env.LLGoRuntimeDir(), goroot, sourcePatchBuildContext{
		goos: "linux", goarch: "arm64", goversion: "go1.27.0", buildFlags: []string{"-tags=llgo,purego"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(files[pkg]) == 0 {
		t.Fatal("AES hardware patch was not selected")
	}
	castFile := filepath.Join(goroot, "src", filepath.FromSlash(pkg), "cast.go")
	source, ok := overlay[castFile]
	if !ok {
		source, err = os.ReadFile(castFile)
		if err != nil {
			t.Fatal(err)
		}
	}
	file, err := parser.ParseFile(token.NewFileSet(), castFile, source, 0)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "init" {
			continue
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) == 0 {
				return true
			}
			selector, ok := call.Fun.(*ast.SelectorExpr)
			name, literal := call.Args[0].(*ast.BasicLit)
			if ok && selector.Sel.Name == "CAST" && literal && name.Value == `"AES-CBC"` {
				found = true
			}
			return true
		})
	}
	if !found {
		t.Fatal("source patch removed the AES-CBC self-test initializer")
	}
	for _, arch := range []string{"arm64", "amd64", "386", "arm", "ppc64", "ppc64le", "riscv64"} {
		if !llruntime.SourcePatchReplacesAsmForGOARCH(pkg, arch) {
			t.Fatalf("AES LLVM implementation missing for %s", arch)
		}
	}
	for _, version := range []string{"go1.26.0", "go1.28.0"} {
		_, files, err := buildSourcePatchOverlayForGOROOT(nil, env.LLGoRuntimeDir(), goroot, sourcePatchBuildContext{
			goos: "linux", goarch: "arm64", goversion: version, buildFlags: []string{"-tags=llgo,purego"},
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(files[pkg]) != 0 {
			t.Fatalf("AES patch selected for unvalidated %s", version)
		}
	}
}

// Exercise the package loader as well as file selection: source patches add
// target-specific CPU-probe imports which must reach the dependency graph.
func TestLLVMAESPatchTypeChecks(t *testing.T) {
	for _, target := range []string{
		"linux/amd64", "linux/386", "linux/arm64", "linux/arm",
		"linux/ppc64", "linux/ppc64le", "linux/riscv64",
		"darwin/arm64", "windows/amd64", "windows/arm64",
		"freebsd/arm", "freebsd/riscv64",
	} {
		t.Run(target, func(t *testing.T) {
			parts := strings.Split(target, "/")
			cfgEnv := withEnv(os.Environ(), "GOOS="+parts[0], "GOARCH="+parts[1])
			sourceGo, err := resolveSourceGoConfig(commandEnv{environ: cfgEnv}, "", false)
			if err != nil {
				t.Fatal(err)
			}
			cfgEnv = sourceGo.apply(cfgEnv)
			flags := []string{"-tags=llgo,purego"}
			overlay, files, err := buildSourcePatchOverlayForGOROOT(nil, env.LLGoRuntimeDir(), sourceGo.GOROOT, sourcePatchBuildContext{
				goos: parts[0], goarch: parts[1], goversion: sourceGo.GOVERSION,
				toolTags: sourceGo.toolTags, buildFlags: flags,
			})
			if err != nil {
				t.Fatal(err)
			}
			dedup := packages.NewDeduper()
			dedup.SetLLGoFiles(files)
			pkgs, err := packages.LoadEx(dedup, nil, &packages.Config{
				Mode: loadSyntax | packages.NeedDeps | packages.NeedModule | packages.NeedExportFile,
				Env:  cfgEnv, Fset: token.NewFileSet(), BuildFlags: flags,
				ParseFile: func(fset *token.FileSet, filename string, src []byte) (*ast.File, error) {
					if data, ok := overlay[filename]; ok {
						src = data
					}
					return parser.ParseFile(fset, filename, src, parser.AllErrors|parser.ParseComments)
				},
			}, "crypto/aes")
			if err != nil {
				t.Fatal(err)
			}
			if len(pkgs) != 1 {
				t.Fatalf("loaded %d packages, want 1", len(pkgs))
			}
			if pkgs[0].IllTyped {
				logPackageErrors(t, pkgs[0], make(map[string]bool))
				t.Fatal("AES source patch did not type-check")
			}
		})
	}
}

func TestHashTrieMapNonReflexiveCompaction(t *testing.T) {
	source, err := os.ReadFile(filepath.Join(env.LLGoRuntimeDir(), "_patch", "internal", "sync", "hashtriemap.go"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	// Exercise the actual patch with a public mutex so its private index is testable.
	code := strings.Replace(string(source), "package sync", "package hashmap", 1)
	code = strings.Replace(code, "\"sync/atomic\"", "\"sync/atomic\"\n\"sync\"", 1)
	code += "\ntype Mutex = sync.Mutex\n"
	mustWriteFile(t, filepath.Join(dir, "go.mod"), "module hashmap\n\ngo 1.26\n")
	mustWriteFile(t, filepath.Join(dir, "hashtriemap.go"), code)
	mustWriteFile(t, filepath.Join(dir, "hashtriemap_test.go"), `package hashmap
import ("math"; "testing")
func TestCompaction(t *testing.T) {
 for _, key := range []any{math.NaN(), complex(math.NaN(), 0), [1]float64{math.NaN()}, struct{ F float64 }{math.NaN()}} {
  var ht HashTrieMap[any, int]
  for batch := 0; batch < 32; batch++ {
   for k := 0; k < 256; k++ { ht.Store(k, k) }
   ht.Store(key, batch)
   for k := 255; k >= 0; k-- { ht.Delete(k) }
   if len(ht.entries) != batch+1 || len(ht.m) != batch+1 { t.Fatalf("%T batch %d: entries=%d index=%d", key, batch, len(ht.entries), len(ht.m)) }
  }
  ht.Store("regular", 42)
  if got, ok := ht.LoadAndDelete("regular"); !ok || got != 42 { t.Fatal(got, ok) }
  count := 0
  ht.Range(func(_ any, _ int) bool { count++; return true })
  if count != 32 { t.Fatal(count) }
  ht.Clear()
  if len(ht.entries) != 0 || len(ht.m) != 0 { t.Fatal("Clear retained entries") }
 }
}
`)
	cmd := exec.Command("go", "test", "-count=1", ".")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOWORK=off")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("hashtriemap regression: %v\n%s", err, output)
	}
}

// TestDriverPatchOverlayForRuntime pins the //llgo:driver contract: marked
// runtime patch files join the Go driver's -overlay view under their
// z_llgo_patch_ name (so user code calling a patch-added runtime API
// type-checks against the source toolchain's export view), unmarked and
// tag-mismatched files stay out of it, and the delivered list lets the
// caller drop those files from the LLGo-only llgoFiles list.
func TestDriverPatchOverlayForRuntime(t *testing.T) {
	dir := t.TempDir()
	goroot := t.TempDir()
	patchDir := filepath.Join(dir, "_patch", "runtime")
	if err := os.MkdirAll(patchDir, 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(name, src string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(patchDir, name), []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("lockcore.go", "package runtime\n\n//llgo:driver\nfunc LockCore(id int) error {\n\tpanic(\"unimplemented\")\n}\n")
	write("private.go", "package runtime\n\nfunc hiddenRuntimeHelper() {}\n")
	write("idfonly.go", "//go:build llgo.idf\n\npackage runtime\n\n//llgo:driver\nfunc lockCoreIdfOnly() {}\n")

	entries, delivered, err := driverPatchOverlayForRuntime(dir, goroot, sourcePatchBuildContext{
		goos:       "linux",
		goarch:     "arm",
		targetTags: []string{"llgo", "baremetal"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("driver entries = %v, want exactly the marked, tag-matching file", entries)
	}
	target := filepath.Join(goroot, "src", "runtime", "z_llgo_patch_lockcore.go")
	file, ok := entries[target]
	if !ok {
		t.Fatalf("entry %s missing; got %v", target, entries)
	}
	if file.BackingFile != filepath.Join(patchDir, "lockcore.go") {
		t.Fatalf("backing file = %s, want the patch source", file.BackingFile)
	}
	if !strings.Contains(string(file.Contents), "//line "+filepath.ToSlash(filepath.Join(patchDir, "lockcore.go"))) {
		t.Fatalf("contents lost the //line injection: %q", file.Contents)
	}
	if len(delivered) != 1 || delivered[0] != file.BackingFile {
		t.Fatalf("delivered = %v, want [%s]", delivered, file.BackingFile)
	}
}

func TestFilterSourcePatchFileKeepsVersionedImport(t *testing.T) {
	src := []byte(`package demo

import (
	"math/rand/v2"
	"strings"
)

func keep() int {
	return rand.IntN(10)
}

func drop() string {
	return strings.ToUpper("a")
}
`)
	filtered, changed, err := filterSourcePatchFile(src, map[string]struct{}{"drop": {}})
	if err != nil {
		t.Fatalf("filterSourcePatchFile failed: %v", err)
	}
	if !changed {
		t.Fatal("expected file to change")
	}
	got := string(filtered)
	if !strings.Contains(got, "\t\"math/rand/v2\"\n") {
		t.Fatalf("expected versioned math/rand/v2 import to remain active, got:\n%s", got)
	}
	if !strings.Contains(got, "// \"strings\"") {
		t.Fatalf("expected unused strings import to be commented out, got:\n%s", got)
	}
}

func TestNetHTTPSourcePatchTypeChecks(t *testing.T) {
	for _, target := range []string{
		"linux/amd64", "linux/386", "linux/arm64",
		"darwin/arm64", "windows/amd64",
	} {
		t.Run(target, func(t *testing.T) {
			parts := strings.Split(target, "/")
			cfgEnv := withEnv(os.Environ(), "GOOS="+parts[0], "GOARCH="+parts[1], "CGO_ENABLED=0")
			sourceGo, err := resolveSourceGoConfig(commandEnv{environ: cfgEnv}, "", false)
			if err != nil {
				t.Fatal(err)
			}
			cfgEnv = sourceGo.apply(cfgEnv)
			flags := []string{"-tags=llgo"}
			overlay, files, err := buildSourcePatchOverlayForGOROOT(nil, env.LLGoRuntimeDir(), sourceGo.GOROOT, sourcePatchBuildContext{
				goos: parts[0], goarch: parts[1], goversion: sourceGo.GOVERSION,
				toolTags: sourceGo.toolTags, buildFlags: flags,
			})
			if err != nil {
				t.Fatal(err)
			}
			if parts[0] == "windows" {
				if len(files["net/http"]) != 0 {
					t.Fatalf("expected no net/http source patch on windows, got %v", files["net/http"])
				}
			} else if len(files["net/http"]) == 0 {
				t.Fatalf("expected net/http source patch on %s", target)
			}
			dedup := packages.NewDeduper()
			dedup.SetLLGoFiles(files)
			pkgs, err := packages.LoadEx(dedup, nil, &packages.Config{
				Mode: loadSyntax | packages.NeedDeps | packages.NeedModule | packages.NeedExportFile,
				Env:  cfgEnv, Fset: token.NewFileSet(), BuildFlags: flags,
				ParseFile: func(fset *token.FileSet, filename string, src []byte) (*ast.File, error) {
					if data, ok := overlay[filename]; ok {
						src = data
					}
					return parser.ParseFile(fset, filename, src, parser.AllErrors|parser.ParseComments)
				},
			}, "net/http")
			if err != nil {
				t.Fatal(err)
			}
			if len(pkgs) != 1 {
				t.Fatalf("loaded %d packages, want 1", len(pkgs))
			}
			if pkgs[0].IllTyped {
				logPackageErrors(t, pkgs[0], make(map[string]bool))
				t.Fatal("net/http source patch did not type-check")
			}
		})
	}
}
